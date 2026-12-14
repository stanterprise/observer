#!/usr/bin/env bash
set -euo pipefail

output_dir=$(mktemp -d)
trap 'rm -rf "$output_dir"' EXIT

auth_arg=--set-string=distributed.ingestion.auth.existingSecret=chart-test-ingestion-auth

render_and_validate() {
    local name=$1
    shift

    echo "Rendering ${name}..."
    helm template observer charts/observer "$@" >"${output_dir}/${name}.yaml"

    echo "Validating ${name} manifests with kubeconform..."
    kubeconform -summary -ignore-missing-schemas "${output_dir}/${name}.yaml"
}

render_and_validate default "$auth_arg"
render_and_validate aio -f charts/observer/values-aio.yaml
render_and_validate production -f charts/observer/values-production.yaml "$auth_arg"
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
