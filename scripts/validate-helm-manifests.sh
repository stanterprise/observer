#!/usr/bin/env bash
set -euo pipefail

auth_arg=--set-string=distributed.ingestion.auth.existingSecret=chart-test-ingestion-auth

render_and_validate() {
    local name=$1
    shift

    echo "Rendering and validating ${name}..."
    helm template observer charts/observer "$@" | kubeconform -summary -ignore-missing-schemas
}

render_and_validate default "$auth_arg"
render_and_validate aio -f charts/observer/values-aio.yaml
render_and_validate production -f charts/observer/values-production.yaml "$auth_arg"
render_and_validate query-custom \
    "$auth_arg" \
    --set fullnameOverride=custom-observer \
    --set runtime.existingSecret=observer-runtime-env \
    --set distributed.query.postgres.existingSecret=observer-query-db \
    --set distributed.query.service.port=8182 \
    --set distributed.query.metrics.port=9190 \
    --set distributed.query.metrics.serviceMonitor.enabled=true
render_and_validate aio-gateway -f charts/observer/values-aio-gateway.yaml
render_and_validate external-nats \
    "$auth_arg" \
    --set nats.enabled=false \
    --set externalNats.url=nats://nats.example.com:4222
render_and_validate external-postgres \
    "$auth_arg" \
    --set postgresql.enabled=false \
    --set postgres.host=postgres.example.com
render_and_validate external-mongodb \
    "$auth_arg" \
    --set mongodb.enabled=false \
    --set externalDatabase.host=mongo.example.com
render_and_validate all-external \
    "$auth_arg" \
    --set postgresql.enabled=false \
    --set postgres.host=postgres.example.com \
    --set mongodb.enabled=false \
    --set externalDatabase.host=mongo.example.com \
    --set nats.enabled=false \
    --set externalNats.url=nats://nats.example.com:4222
