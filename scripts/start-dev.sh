#!/usr/bin/env bash
set -euo pipefail

echo "Starting Observer local development services..."

mise run infra:mongo:up
mise run infra:postgres:up
mise run infra:nats:up

echo "Waiting for PostgreSQL..."
for attempt in $(seq 1 30); do
    if docker compose exec -T postgres pg_isready -U "${POSTGRES_USER:-observer}" -d "${POSTGRES_DB:-observer}" >/dev/null 2>&1; then
        break
    fi

    if [ "$attempt" -eq 30 ]; then
        echo "PostgreSQL did not become ready in time. Check docker compose logs postgres." >&2
        exit 1
    fi

    sleep 2
done

mise run build:all
mise run migrate:up

mise exec -- ./bin/ingestion >/tmp/observer-ingestion.log 2>&1 &
ingestion_pid=$!
mise exec -- ./bin/processor >/tmp/observer-processor.log 2>&1 &
processor_pid=$!
mise exec -- ./bin/api >/tmp/observer-api.log 2>&1 &
api_pid=$!

echo "Observer services started."
echo "  Ingestion gRPC: http://localhost:${INGESTION_PORT:-50051}"
echo "  API HTTP:       http://localhost:${API_PORT:-8080}"
echo "  PostgreSQL:     localhost:${POSTGRES_PORT:-5432}"
echo "  MongoDB:        localhost:${MONGO_PORT:-27017}"
echo "  NATS:           localhost:${NATS_PORT:-4222}"
echo
echo "Service PIDs: ingestion=${ingestion_pid}, processor=${processor_pid}, api=${api_pid}"
echo "Logs: /tmp/observer-{ingestion,processor,api}.log"
echo "Stop the services with: kill ${ingestion_pid} ${processor_pid} ${api_pid}"
echo "Stop infrastructure with mise run docker:down"
echo "Start Web UI with mise run //components/web:dev"
