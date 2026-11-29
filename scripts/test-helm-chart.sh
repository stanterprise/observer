#!/usr/bin/env bash

set -euo pipefail

ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
CHART_PATH="${ROOT_DIR}/charts/observer"
CHART_DEPS_PATH="${CHART_PATH}/charts"
CHART_INPUT="${1:-${CHART_PATH}}"
distributed_auth_args=(--set distributed.ingestion.auth.existingSecret=chart-test-ingestion-auth)

assert_render_fails() {
  local name="$1"
  local expected="$2"
  shift 2

  local output
  if output=$(helm template observer "${CHART_INPUT}" "$@" 2>&1); then
    echo "ERROR: ${name} unexpectedly rendered successfully"
    exit 1
  fi

  if [[ "${output}" != *"${expected}"* && "${output//\//.}" != *"${expected}"* ]]; then
    echo "ERROR: ${name} failed without the expected message: ${expected}"
    printf '%s\n' "${output}"
    exit 1
  fi
}

assert_render_count() {
  local name="$1"
  local text="$2"
  local expected="$3"
  local output="$4"
  local actual

  actual="$(grep -F -c -e "${text}" <<< "${output}" || true)"
  if [[ "${actual}" -ne "${expected}" ]]; then
    echo "ERROR: ${name} appeared ${actual} times; expected ${expected}"
    exit 1
  fi
}

test_nats_readiness() {
  local enabled disabled secret external explicit renamed component deployment init output option
  enabled="$(helm template observer "${CHART_INPUT}" "${distributed_auth_args[@]}")"
  assert_render_count "NATS health waits" 'name: wait-for-nats' 3 "${enabled}"
  assert_render_count "ingestion stream waits" 'name: wait-for-ingestion' 2 "${enabled}"
  assert_render_count "JetStream health targets" 'http://observer-nats:8222/healthz?js-server-only=true' 3 "${enabled}"
  assert_render_count "JetStream availability targets" 'value: "http://observer-nats:8222/jsz"' 3 "${enabled}"
  local service
  service="$(helm template observer "${CHART_INPUT}" "${distributed_auth_args[@]}" --show-only charts/nats/templates/service.yaml)"
  assert_render_count "internal monitoring Service port" 'name: monitor' 1 "${service}"
  if [[ "${service}" == *'type: LoadBalancer'* || "${service}" == *'type: NodePort'* ]]; then
    echo "ERROR: NATS monitoring must not be publicly exposed by default"
    exit 1
  fi
  for component in api processor ingestion; do
    deployment="$(helm template observer "${CHART_INPUT}" "${distributed_auth_args[@]}" \
      --show-only "templates/distributed/${component}/${component}-deployment.yaml")"
    init="$(sed -n '/^      initContainers:/,/^      containers:/p' <<< "${deployment}")"
    if [[ "${component}" == ingestion ]]; then
      assert_render_count "ingestion must not wait on itself" 'name: wait-for-ingestion' 0 "${init}"
    elif [[ "${init}" != *'name: wait-for-nats'*'name: wait-for-ingestion'* ]]; then
      echo "ERROR: ${component} must wait for NATS before ingestion"
      exit 1
    fi
    if [[ "${component}" == processor && "${init}" != *'name: wait-for-ingestion'*'name: wait-for-postgres'* ]]; then
      echo "ERROR: processor must retain its PostgreSQL wait"
      exit 1
    fi
  done
  disabled="$(helm template observer "${CHART_INPUT}" "${distributed_auth_args[@]}" --set distributed.natsReadiness.enabled=false)"
  secret="$(helm template observer "${CHART_INPUT}" "${distributed_auth_args[@]}" --set runtime.existingSecret=external-runtime)"
  external="$(helm template observer "${CHART_INPUT}" "${distributed_auth_args[@]}" \
    --set nats.enabled=false --set externalNats.url=nats://external.example.com:4222)"
  for output in "${disabled}" "${secret}" "${external}"; do
    assert_render_count "disabled or unknown-endpoint NATS waits" 'name: wait-for-nats' 0 "${output}"
    assert_render_count "disabled or unknown-endpoint ingestion waits" 'name: wait-for-ingestion' 0 "${output}"
    assert_render_count "preserved PostgreSQL wait" 'name: wait-for-postgres' 1 "${output}"
  done
  explicit="$(helm template observer "${CHART_INPUT}" "${distributed_auth_args[@]}" \
    --set runtime.existingSecret=external-runtime --set nats.enabled=false \
    --set externalNats.url=nats://external.example.com:4222 \
    --set distributed.natsReadiness.healthUrl=https://health.example.com/healthz)"
  assert_render_count "explicit endpoint NATS waits" 'name: wait-for-nats' 3 "${explicit}"
  assert_render_count "explicit endpoint targets" 'value: "https://health.example.com/healthz"' 3 "${explicit}"
  assert_render_count "explicit endpoint ingestion waits" 'name: wait-for-ingestion' 2 "${explicit}"

  renamed="$(helm template readiness-test "${CHART_INPUT}" "${distributed_auth_args[@]}" \
    --set fullnameOverride=custom-observer --set nats.service.name=custom-broker \
    --set nats.config.nats.port=4322 --set nats.config.monitor.port=8322 \
    --set distributed.ingestion.service.port=51051)"
  assert_render_count "overridden runtime NATS URL" 'NATS_URL: "nats://custom-broker:4322"' 1 "${renamed}"
  assert_render_count "overridden health target" 'http://custom-broker:8322/healthz?' 3 "${renamed}"
  assert_render_count "overridden ingestion target" 'nc -z -w 2 custom-observer-ingestion 51051' 2 "${renamed}"
  renamed="$(helm template readiness-test "${CHART_INPUT}" "${distributed_auth_args[@]}" \
    --set nats.fullnameOverride=renamed-nats --set nats.service.ports.nats.port=4422 \
    --set nats.service.ports.monitor.port=8422)"
  assert_render_count "dependency naming and Service client port" 'NATS_URL: "nats://renamed-nats:4422"' 1 "${renamed}"
  assert_render_count "dependency naming and Service monitoring port" 'http://renamed-nats:8422/healthz?' 3 "${renamed}"

  for option in config.jetstream.enabled config.monitor.enabled service.enabled service.ports.monitor.enabled; do
    assert_render_fails "invalid automatic readiness prerequisite ${option}" \
      "automatic NATS readiness requires" "${distributed_auth_args[@]}" --set "nats.${option}=false"
  done
  assert_render_fails "unsupported automatic monitoring TLS" \
    "automatic NATS readiness does not support monitoring TLS" \
    "${distributed_auth_args[@]}" --set nats.config.monitor.tls.enabled=true
  for component in api processor; do
    assert_render_fails "mismatched ${component} stream" "NATS readiness gating requires" \
      "${distributed_auth_args[@]}" --set "distributed.${component}.env.NATS_STREAM=other_stream"
  done
  helm template observer "${CHART_INPUT}" "${distributed_auth_args[@]}" \
    --set extraEnv.NATS_STREAM=shared_stream > /dev/null
  helm template observer "${CHART_INPUT}" "${distributed_auth_args[@]}" \
    --set nats.config.monitor.enabled=false \
    --set distributed.natsReadiness.healthUrl=https://health.example.com/healthz > /dev/null
}

render_matrix() {
  local chart_input="$1"
  local CHART_INPUT="$chart_input"
  local expected_image_tag
  local rendered_images
  local external_connection_output

  expected_image_tag="$(helm show chart "${chart_input}" | awk '$1 == "appVersion:" { gsub(/"/, "", $2); print $2 }')"
  rendered_images="$(helm template observer "${chart_input}" "${distributed_auth_args[@]}" | sed -n 's/.*image: ghcr.io\/stanterprise\/observer\/[^:]*:\([^" ]*\).*/\1/p' | sort -u)"
  if [[ -z "${expected_image_tag}" || "${rendered_images}" != "${expected_image_tag}" ]]; then
    echo "ERROR: rendered Observer image tags do not match appVersion"
    echo "Expected: ${expected_image_tag}"
    echo "Rendered: ${rendered_images}"
    exit 1
  fi

  echo "==> Helm lint (${chart_input})"
  helm lint "${chart_input}" "${distributed_auth_args[@]}"

  echo "==> Helm template matrix (${chart_input})"
  helm template observer "${chart_input}" "${distributed_auth_args[@]}" > /dev/null
  helm template observer "${chart_input}" --values "${CHART_PATH}/values-aio.yaml" > /dev/null
  helm template observer "${chart_input}" --values "${CHART_PATH}/values-production.yaml" "${distributed_auth_args[@]}" > /dev/null
  helm template observer "${chart_input}" --values "${CHART_PATH}/values-aio-gateway.yaml" > /dev/null
  test_nats_readiness
  local production_readiness
  production_readiness="$(helm template observer "${chart_input}" "${distributed_auth_args[@]}" \
    --values "${CHART_PATH}/values-production.yaml")"
  assert_render_count "production NATS waits" 'name: wait-for-nats' 3 "${production_readiness}"
  assert_render_count "production ingestion waits" 'name: wait-for-ingestion' 2 "${production_readiness}"

  local nats_default_config
  local nats_production_config
  local nats_override_config
  nats_default_config="$(helm template observer "${chart_input}" "${distributed_auth_args[@]}" \
    --show-only charts/nats/templates/config-map.yaml)"
  nats_production_config="$(helm template observer "${chart_input}" "${distributed_auth_args[@]}" \
    --values "${CHART_PATH}/values-production.yaml" \
    --show-only charts/nats/templates/config-map.yaml)"
  nats_override_config="$(helm template observer "${chart_input}" "${distributed_auth_args[@]}" \
    --set nats.config.merge.max_payload=25165824 \
    --show-only charts/nats/templates/config-map.yaml)"
  assert_render_count "default NATS maximum payload" '"max_payload": 16777216,' 1 "${nats_default_config}"
  assert_render_count "production NATS maximum payload" '"max_payload": 16777216,' 1 "${nats_production_config}"
  assert_render_count "overridden NATS maximum payload" '"max_payload": 25165824,' 1 "${nats_override_config}"
  assert_render_count "default NATS maximum payload after override" '"max_payload": 16777216,' 0 "${nats_override_config}"

  helm template observer "${chart_input}" \
    "${distributed_auth_args[@]}" \
    --set nats.enabled=false \
    --set externalNats.url=nats://nats.example.com:4222 > /dev/null
  helm template observer "${chart_input}" \
    "${distributed_auth_args[@]}" \
    --set postgresql.enabled=false \
    --set postgres.host=postgres.example.com > /dev/null
  helm template observer "${chart_input}" \
    "${distributed_auth_args[@]}" \
    --set mongodb.enabled=false \
    --set externalDatabase.host=mongo.example.com > /dev/null
  external_connection_output="$(helm template observer "${chart_input}" \
    "${distributed_auth_args[@]}" \
    --set nats.enabled=false \
    --set externalNats.url=nats://nats.example.com:4222 \
    --set postgresql.enabled=false \
    --set postgres.host=postgres.example.com \
    --set-string 'postgres.password=p@:/#%' \
    --set mongodb.enabled=false \
    --set externalDatabase.host=mongo.example.com \
    --set-string 'externalDatabase.password=p@:/#%')"
  if [[ "${external_connection_output}" != *'POSTGRES_DSN: "postgres://observer:p%40%3A%2F%23%25@postgres.example.com:5432/observer?sslmode=disable"'* ]]; then
    echo "ERROR: generated PostgreSQL DSN is malformed or does not escape credentials"
    exit 1
  fi
  if [[ "${external_connection_output}" != *'MONGODB_URI: "mongodb://observer:p%40%3A%2F%23%25@mongo.example.com:27017/observer?authSource=admin"'* ]]; then
    echo "ERROR: generated MongoDB URI is malformed or does not escape credentials"
    exit 1
  fi
  if [[ "${external_connection_output}" != *'NATS_URL: "nats://nats.example.com:4222"'* ]]; then
    echo "ERROR: generated NATS URL is malformed"
    exit 1
  fi
  assert_render_count "external NATS server configuration" '"max_payload"' 0 "${external_connection_output}"
  helm template observer "${chart_input}" \
    "${distributed_auth_args[@]}" \
    --set extraEnvFrom[0].configMapRef.name=chart-test-env \
    --set storage.s3.existingSecret=chart-test-storage > /dev/null

  local extension_values=(
    --set-string extraEnv.CHART_TEST_GLOBAL=present
    --set-json 'extraEnvFrom=[{"configMapRef":{"name":"chart-test-env"}}]'
    --set-json 'extraVolumes=[{"name":"chart-test-volume","emptyDir":{}}]'
    --set-json 'extraVolumeMounts=[{"name":"chart-test-volume","mountPath":"/chart-test"}]'
  )
  local distributed_extensions
  local aio_extensions
  distributed_extensions="$(helm template observer "${chart_input}" "${distributed_auth_args[@]}" "${extension_values[@]}")"
  aio_extensions="$(helm template observer "${chart_input}" --values "${CHART_PATH}/values-aio.yaml" "${extension_values[@]}")"
  for output in "${distributed_extensions}" "${aio_extensions}"; do
    if [[ "${output}" == "${distributed_extensions}" ]]; then
      expected_workloads=5
    else
      expected_workloads=1
    fi
    assert_render_count "global environment variable" 'name: CHART_TEST_GLOBAL' "${expected_workloads}" "${output}"
    assert_render_count "global envFrom reference" 'name: chart-test-env' "${expected_workloads}" "${output}"
    assert_render_count "global volume mount" 'mountPath: /chart-test' "${expected_workloads}" "${output}"
    assert_render_count "global volume declaration and mount" 'name: chart-test-volume' "$((expected_workloads * 2))" "${output}"
  done

  assert_render_count "MongoDB application password variables" '- name: MONGO_PASSWORD' 2 "${distributed_extensions}"
  assert_render_count "distributed ingestion authentication key" '- name: INGESTION_AUTH_KEY' 1 "${distributed_extensions}"
  assert_render_count "distributed mode setting" '- name: OBSERVER_MODE' 1 "${distributed_extensions}"
  if ! grep -A 4 -F -e '- name: INGESTION_AUTH_KEY' <<< "${distributed_extensions}" | grep -Fq -e 'name: chart-test-ingestion-auth'; then
    echo "ERROR: ingestion authentication key must come from the configured Secret"
    exit 1
  fi
  if ! grep -A 1 -F -e '- name: GRPC_REFLECTION' <<< "${distributed_extensions}" | grep -Fq -e 'value: "false"'; then
    echo "ERROR: gRPC reflection must be disabled in distributed mode"
    exit 1
  fi
  if [[ "${aio_extensions}" == *'name: INGESTION_AUTH_KEY'* || "${aio_extensions}" != *'name: OBSERVER_MODE
          value: "local"'* ]]; then
    echo "ERROR: AIO must remain keyless and explicitly use local mode"
    exit 1
  fi
  assert_render_count "AIO NATS subchart configuration" '"max_payload"' 0 "${aio_extensions}"
  assert_render_count "AIO NATS waits" 'name: wait-for-nats' 0 "${aio_extensions}"
  assert_render_count "AIO ingestion waits" 'name: wait-for-ingestion' 0 "${aio_extensions}"
  if ! grep -A 6 -F -e '- name: MONGO_PASSWORD' <<< "${distributed_extensions}" | grep -Fq -e 'key: mongodb-passwords'; then
    echo "ERROR: API and processor must use the MongoDB application-user password Secret"
    exit 1
  fi
  if [[ "${distributed_extensions}" != *'MONGO_AUTH_SOURCE'*'value: "observer"'* ]]; then
    echo "ERROR: embedded MongoDB application user must authenticate against its database"
    exit 1
  fi

  helm template observer "${chart_input}" \
    "${distributed_auth_args[@]}" \
    --set postgresql.auth.existingSecret=chart-test-postgres \
    --set postgresql.auth.secretKeys.userPasswordKey=custom-password \
    --set mongodb.auth.existingSecret=chart-test-mongodb \
    --set mongodb.auth.rootUser=chart-test-root > /dev/null
  helm template observer "${chart_input}" \
    "${distributed_auth_args[@]}" \
    --set-json 'distributed.web.env.API_BACKEND_PORT=null' > /dev/null

  echo "==> Expected external-dependency failures (${chart_input})"
  assert_render_fails "missing ingestion auth Secret" \
    "distributed.ingestion.auth.existingSecret"
  assert_render_fails "missing external NATS URL" \
    "externalNats.url" \
    "${distributed_auth_args[@]}" \
    --set nats.enabled=false
  assert_render_fails "missing external PostgreSQL host" \
    "postgres.host" \
    "${distributed_auth_args[@]}" \
    --set postgresql.enabled=false
  assert_render_fails "missing external MongoDB host" \
    "externalDatabase.host" \
    "${distributed_auth_args[@]}" \
    --set mongodb.enabled=false
  assert_render_fails "managed connection variables in extraEnv" \
    "extraEnv.NATS_URL" \
    "${distributed_auth_args[@]}" \
    --set-string extraEnv.NATS_URL=nats://not-allowed.example.com
  assert_render_fails "inline ingestion auth key in extraEnv" \
    "extraEnv.INGESTION_AUTH_KEY" \
    "${distributed_auth_args[@]}" \
    --set-string extraEnv.INGESTION_AUTH_KEY=not-allowed
  assert_render_fails "multiple embedded MongoDB app users" \
    "mongodb.auth.usernames must contain exactly one user" \
    "${distributed_auth_args[@]}" \
    --set-json 'mongodb.auth.usernames=["observer","observer-readonly"]' \
    --set-json 'mongodb.auth.databases=["observer","observer"]'
}

if [[ "${CHART_INPUT}" == *.tgz ]]; then
  echo "==> Inspect packaged chart"
  package_contents="$(tar -tzf "${CHART_INPUT}")"
  grep -Fxq 'observer/Chart.yaml' <<< "${package_contents}"
  grep -Fxq 'observer/charts/postgresql/Chart.yaml' <<< "${package_contents}"
  grep -Fxq 'observer/charts/mongodb/Chart.yaml' <<< "${package_contents}"
  grep -Fxq 'observer/charts/nats/Chart.yaml' <<< "${package_contents}"
  render_matrix "${CHART_INPUT}"
  echo "Packaged Helm chart tests completed."
  exit 0
fi

if [ ! -d "${CHART_DEPS_PATH}" ] || [ -z "$(find "${CHART_DEPS_PATH}" -mindepth 1 -maxdepth 1 2>/dev/null)" ]; then
  echo "==> Helm dependencies are missing; attempting to build chart dependencies"
  if ! helm dependency build "${CHART_PATH}"; then
    if [ "${HELM_REQUIRE_DEPENDENCIES:-false}" = "true" ]; then
      echo "ERROR: failed to fetch Helm dependencies and HELM_REQUIRE_DEPENDENCIES=true"
      exit 1
    fi
    echo "WARNING: skipping template rendering because dependencies could not be fetched"
    echo "         Re-run with network access or set HELM_REQUIRE_DEPENDENCIES=true to fail hard."
    exit 0
  fi
fi

render_matrix "${CHART_INPUT}"

package_dir="$(mktemp -d)"
trap 'rm -rf "${package_dir}"' EXIT

echo "==> Package chart for artifact validation"
helm package "${CHART_PATH}" --destination "${package_dir}" > /dev/null
package_path="${package_dir}/$(basename "${CHART_PATH}")-$(helm show chart "${CHART_PATH}" | awk '/^version:/ { print $2 }').tgz"
render_matrix "${package_path}"

echo "Helm chart source and packaged-artifact tests completed."
