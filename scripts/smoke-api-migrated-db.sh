#!/usr/bin/env bash
set -euo pipefail

PORT=18080 ./bin/api >/tmp/observer-api.log 2>&1 &
api_pid=$!
trap 'kill "$api_pid" 2>/dev/null || true; wait "$api_pid" 2>/dev/null || true' EXIT

for attempt in $(seq 1 30); do
    if curl -fsS http://127.0.0.1:18080/health >/dev/null; then
        exit 0
    fi
    if [ "$attempt" -lt 30 ]; then
        sleep 1
    fi
done

cat /tmp/observer-api.log
echo "API did not become healthy against the migrated database" >&2
exit 1
