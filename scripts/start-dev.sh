#!/usr/bin/env bash
set -euo pipefail

echo "Starting Observer local development services..."

docker compose --profile infra up -d --wait --wait-timeout 120

export OBSERVER_MODE="${OBSERVER_MODE:-local}"
export POSTGRES_DSN="${POSTGRES_DSN:-${DATABASE_URL:-postgres://${POSTGRES_USER:-observer}:${POSTGRES_PASSWORD:-password}@127.0.0.1:${POSTGRES_PORT:-5432}/${POSTGRES_DB:-observer}?sslmode=disable}}"
export MONGODB_URI="${MONGODB_URI:-mongodb://${MONGO_USER:-root}:${MONGO_PASSWORD:-password}@127.0.0.1:${MONGO_PORT:-27017}/${MONGO_DATABASE:-observer}?authSource=admin}"
export NATS_URL="${NATS_URL:-nats://127.0.0.1:${NATS_PORT:-4222}}"

mise run build:all
mise run migrate:up

pids=()
cleanup() {
    if [ "${#pids[@]}" -gt 0 ]; then
        kill "${pids[@]}" 2>/dev/null || true
        wait "${pids[@]}" 2>/dev/null || true
    fi
}
trap cleanup EXIT

wait_ready() {
    local service=$1 url=$2 pid=$3 attempt
    for ((attempt=0; attempt<30; attempt++)); do
        kill -0 "$pid" 2>/dev/null || break
        if curl -fsS --max-time 1 -o /dev/null "$url" 2>/dev/null; then
            return 0
        fi
        sleep 1
    done
    echo "$service did not become ready. See /tmp/observer-${service}.log." >&2
    return 1
}

PORT=8082 QUERY_BIND_HOST=127.0.0.1 METRICS_PORT=127.0.0.1:9093 \
    QUERY_MAX_IN_FLIGHT="${QUERY_MAX_IN_FLIGHT:-5}" \
    POSTGRES_MAX_OPEN_CONNS="${QUERY_POSTGRES_MAX_OPEN_CONNS:-5}" \
    POSTGRES_MAX_IDLE_CONNS="${QUERY_POSTGRES_MAX_IDLE_CONNS:-2}" \
    ./bin/query >/tmp/observer-query.log 2>&1 &
query_pid=$!
pids+=("$query_pid")

PORT="${INGESTION_PORT:-50051}" HEALTH_PORT="${INGESTION_HEALTH_PORT:-8081}" METRICS_PORT=127.0.0.1:9091 \
    ./bin/ingestion >/tmp/observer-ingestion.log 2>&1 &
ingestion_pid=$!
pids+=("$ingestion_pid")
# Ingestion creates the stream before the processor and API attach consumers.
wait_ready ingestion "http://127.0.0.1:${INGESTION_HEALTH_PORT:-8081}/health" "$ingestion_pid"

METRICS_PORT=127.0.0.1:9090 ./bin/processor >/tmp/observer-processor.log 2>&1 &
processor_pid=$!
pids+=("$processor_pid")
PORT="${API_PORT:-8080}" METRICS_PORT=127.0.0.1:9092 \
    QUERY_BACKEND_URL="${QUERY_BACKEND_URL:-http://127.0.0.1:8082}" \
    ./bin/api >/tmp/observer-api.log 2>&1 &
api_pid=$!
pids+=("$api_pid")
wait_ready api "http://127.0.0.1:${API_PORT:-8080}/health" "$api_pid"
wait_ready query http://127.0.0.1:9093/readyz "$query_pid"
trap - EXIT

echo "Observer services started."
echo "  Ingestion gRPC: http://localhost:${INGESTION_PORT:-50051}"
echo "  API HTTP:       http://localhost:${API_PORT:-8080}"
echo "  Query (internal): http://127.0.0.1:8082 (readiness: http://127.0.0.1:9093/readyz)"
echo "  PostgreSQL:     localhost:${POSTGRES_PORT:-5432}"
echo "  MongoDB:        localhost:${MONGO_PORT:-27017}"
echo "  NATS:           localhost:${NATS_PORT:-4222}"
echo
echo "Service PIDs: ingestion=${ingestion_pid}, processor=${processor_pid}, api=${api_pid}, query=${query_pid}"
echo "Logs: /tmp/observer-{ingestion,processor,api,query}.log"
echo "Stop the services with: kill ${pids[*]}"
echo "Stop infrastructure with mise run docker:down"
echo "Start Web UI with mise run //components/web:dev"
