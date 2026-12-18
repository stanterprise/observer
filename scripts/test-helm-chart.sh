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

# Like assert_render_fails, but the failure must come from values.schema.json: Helm reports
# schema violations before rendering any template, so a template-level fail that happens to
# mention the same key (for example a cross-field check) cannot satisfy it.
assert_schema_rejects() {
  local name="$1"
  local key="$2"
  shift 2

  local output
  if output=$(helm template observer "${CHART_INPUT}" "$@" 2>&1); then
    echo "ERROR: ${name} unexpectedly rendered successfully"
    exit 1
  fi

  if [[ "${output}" != *"values don't meet the specifications of the schema"* ]]; then
    echo "ERROR: ${name} was not rejected by values.schema.json"
    printf '%s\n' "${output}"
    exit 1
  fi

  if [[ "${output}" != *"${key}"* && "${output//\//.}" != *"${key}"* ]]; then
    echo "ERROR: ${name} was rejected by the schema without mentioning ${key}"
    printf '%s\n' "${output}"
    exit 1
  fi
}

assert_contains() {
  local name="$1"
  local text="$2"
  local output="$3"

  if [[ "${output}" != *"${text}"* ]]; then
    echo "ERROR: ${name} is missing: ${text}"
    exit 1
  fi
}

# Prints the value of the first environment variable called $1 in the manifest on stdin.
env_value() {
  awk -v name="$1" '
    found {
      if ($1 == "value:") {
        sub(/^[[:space:]]*value:[[:space:]]*/, "")
        gsub(/"/, "")
        print
        exit
      }
      found = 0
    }
    $0 ~ "^[[:space:]]*- name: " name "$" { found = 1 }
  '
}

assert_env_count() {
  local context="$1"
  local name="$2"
  local expected="$3"
  local rendered="$4"
  local actual

  actual="$(grep -c -E "^[[:space:]]*- name: ${name}\$" <<< "${rendered}" || true)"
  if [[ "${actual}" -ne "${expected}" ]]; then
    echo "ERROR: ${context}: environment variable ${name} appeared ${actual} times; expected ${expected}"
    exit 1
  fi
}

# Asserts that environment variable $2 renders exactly once with value $3.
assert_env() {
  local context="$1"
  local name="$2"
  local expected="$3"
  local rendered="$4"
  local actual

  actual="$(env_value "${name}" <<< "${rendered}")"
  if [[ "${actual}" != "${expected}" ]]; then
    echo "ERROR: ${context}: ${name} rendered as '${actual}'; expected '${expected}'"
    exit 1
  fi
  assert_env_count "${context}" "${name}" 1 "${rendered}"
}

# Renders one distributed Deployment: render_deployment component [helm args...].
render_deployment() {
  local component="$1"
  shift
  helm template observer "${CHART_INPUT}" "${distributed_auth_args[@]}" "$@" \
    --show-only "templates/distributed/${component}/${component}-deployment.yaml"
}

# Prints the NOTES.txt of a client-side dry-run install; helm template never prints it.
# Returns 2 when this environment cannot render it: Helm 3 builds Kubernetes objects even for
# --dry-run=client, so it needs a reachable cluster that knows every rendered kind (CI has
# none), whereas Helm 4 renders client-side. Any other failure is returned as 1.
render_notes() {
  local output
  if ! output="$(helm install observer "${CHART_INPUT}" --dry-run=client "${distributed_auth_args[@]}" "$@" 2>&1)"; then
    case "${output}" in
      *"cluster unreachable"* | *"resource mapping not found"* | *"no matches for kind"*)
        return 2
        ;;
    esac
    echo "ERROR: helm install --dry-run=client failed" >&2
    printf '%s\n' "${output}" >&2
    return 1
  fi
  awk '/^NOTES:/ { found = 1; next } found' <<< "${output}"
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

test_tuning_defaults() {
  local processor ingestion pair
  local processor_defaults=(
    NATS_PARTITIONS=64
    PROCESSOR_WORKERS=8
    NATS_ACK_WAIT=15s
    "NATS_NAK_SCHEDULE=250ms,1s,5s,15s"
    NATS_LEGACY_DRAIN=true
    PROCESSOR_SHUTDOWN_TIMEOUT=25s
    STATS_DEBOUNCE=1s
    RUN_END_BARRIER_TIMEOUT=2m
    HEAVY_FLUSH_CONCURRENCY=2
    POSTGRES_MAX_OPEN_CONNS=25
    POSTGRES_MAX_IDLE_CONNS=5
    POSTGRES_CONN_MAX_LIFETIME=30m
    MONGODB_MAX_POOL_SIZE=50
    MONGODB_MIN_POOL_SIZE=10
    MONGO_STEP_BUFFER_TTL=15m
    METRICS_PORT=9090
  )

  processor="$(render_deployment processor)"
  for pair in "${processor_defaults[@]}"; do
    assert_env "default processor" "${pair%%=*}" "${pair#*=}" "${processor}"
  done
  assert_env_count "default processor" OTEL_EXPORTER_OTLP_ENDPOINT 0 "${processor}"
  assert_env "default processor" NATS_STREAM tests_events "${processor}"
  assert_env "default processor" NATS_CONSUMER processor "${processor}"
  assert_render_count "default processor replicas" '  replicas: 1' 1 "${processor}"

  ingestion="$(render_deployment ingestion)"
  assert_env "default ingestion" NATS_PARTITIONS 64 "${ingestion}"
  assert_env "default ingestion" METRICS_PORT 9090 "${ingestion}"
  assert_env "default ingestion" PORT 50051 "${ingestion}"
  assert_env "default ingestion" NATS_STREAM tests_events "${ingestion}"
  assert_env_count "default ingestion" OTEL_EXPORTER_OTLP_ENDPOINT 0 "${ingestion}"
  assert_env_count "processor setting on ingestion" PROCESSOR_WORKERS 0 "${ingestion}"
  assert_env_count "processor setting on ingestion" NATS_LEGACY_DRAIN 0 "${ingestion}"
}

test_tuning_overrides() {
  local processor ingestion pair
  local processor_overrides=(
    NATS_PARTITIONS=32
    PROCESSOR_WORKERS=12
    NATS_ACK_WAIT=20s
    "NATS_NAK_SCHEDULE=100ms,500ms,2s"
    NATS_LEGACY_DRAIN=false
    PROCESSOR_SHUTDOWN_TIMEOUT=1m30s
    STATS_DEBOUNCE=500ms
    RUN_END_BARRIER_TIMEOUT=5m
    HEAVY_FLUSH_CONCURRENCY=3
    POSTGRES_MAX_OPEN_CONNS=40
    POSTGRES_MAX_IDLE_CONNS=10
    POSTGRES_CONN_MAX_LIFETIME=1h
    MONGODB_MAX_POOL_SIZE=80
    MONGODB_MIN_POOL_SIZE=20
    MONGO_STEP_BUFFER_TTL=30m
    METRICS_PORT=9191
    OTEL_EXPORTER_OTLP_ENDPOINT=http://otel-collector.monitoring.svc:4317
  )

  # Every structured processor value reaches its environment variable. The ingestion
  # partition count must follow the processor's unless ingestion stays on legacy subjects.
  processor="$(render_deployment processor \
    --set distributed.processor.nats.partitions=32 \
    --set distributed.ingestion.nats.partitions=32 \
    --set-string distributed.processor.nats.ackWait=20s \
    --set-string 'distributed.processor.nats.nakSchedule=100ms\,500ms\,2s' \
    --set distributed.processor.nats.legacyDrain=false \
    --set distributed.processor.workers=12 \
    --set-string distributed.processor.shutdownTimeout=1m30s \
    --set-string distributed.processor.statsDebounce=500ms \
    --set-string distributed.processor.runEndBarrierTimeout=5m \
    --set distributed.processor.heavyFlushConcurrency=3 \
    --set distributed.processor.postgres.maxOpenConns=40 \
    --set distributed.processor.postgres.maxIdleConns=10 \
    --set-string distributed.processor.postgres.connMaxLifetime=1h \
    --set distributed.processor.mongodb.maxPoolSize=80 \
    --set distributed.processor.mongodb.minPoolSize=20 \
    --set-string distributed.processor.mongodb.stepBufferTTL=30m \
    --set distributed.processor.metrics.port=9191 \
    --set-string distributed.processor.otlp.endpoint=http://otel-collector.monitoring.svc:4317)"
  for pair in "${processor_overrides[@]}"; do
    assert_env "overridden processor" "${pair%%=*}" "${pair#*=}" "${processor}"
  done
  assert_render_count "overridden processor metrics container port" 'containerPort: 9191' 1 "${processor}"
  assert_render_count "overridden processor grace period" 'terminationGracePeriodSeconds: 105' 1 "${processor}"

  # Ingestion: partitions=0 (legacy subjects) must render rather than be treated as unset.
  ingestion="$(render_deployment ingestion \
    --set distributed.ingestion.nats.partitions=0 \
    --set distributed.ingestion.metrics.port=9191 \
    --set-string distributed.ingestion.otlp.endpoint=http://otel-collector.monitoring.svc:4317)"
  assert_env "overridden ingestion" NATS_PARTITIONS 0 "${ingestion}"
  assert_env "overridden ingestion" METRICS_PORT 9191 "${ingestion}"
  assert_env "overridden ingestion" OTEL_EXPORTER_OTLP_ENDPOINT http://otel-collector.monitoring.svc:4317 "${ingestion}"
  assert_render_count "overridden ingestion metrics container port" 'containerPort: 9191' 1 "${ingestion}"
  assert_render_count "ingestion gRPC container port" 'containerPort: 50051' 1 "${ingestion}"

  # User-supplied env keeps working: it wins over, and suppresses, the generated variable.
  processor="$(render_deployment processor --set-string distributed.processor.env.PROCESSOR_WORKERS=16)"
  assert_env "processor env override" PROCESSOR_WORKERS 16 "${processor}"
  assert_env "processor env override" HEAVY_FLUSH_CONCURRENCY 2 "${processor}"
  processor="$(render_deployment processor \
    --set-string extraEnv.PROCESSOR_WORKERS=4 --set-string extraEnv.STATS_DEBOUNCE=3s)"
  assert_env "processor extraEnv override" PROCESSOR_WORKERS 4 "${processor}"
  assert_env "processor extraEnv override" STATS_DEBOUNCE 3s "${processor}"
  assert_env "processor extraEnv override" HEAVY_FLUSH_CONCURRENCY 2 "${processor}"
  processor="$(render_deployment processor --set-string distributed.processor.env.NATS_ACK_WAIT=45s)"
  assert_env "processor env override" NATS_ACK_WAIT 45s "${processor}"

  # Values from a release created before these settings existed (as with helm upgrade
  # --reuse-values) lack every new block; the chart must still render without them.
  processor="$(render_deployment processor \
    --set distributed.processor.nats=null --set distributed.processor.metrics=null \
    --set distributed.processor.keda=null --set distributed.processor.postgres=null \
    --set distributed.processor.mongodb=null --set distributed.processor.otlp=null \
    --set distributed.processor.workers=null --set distributed.processor.shutdownTimeout=null \
    --set distributed.processor.statsDebounce=null --set distributed.processor.runEndBarrierTimeout=null \
    --set distributed.processor.heavyFlushConcurrency=null \
    --set distributed.ingestion.nats=null --set distributed.ingestion.metrics=null \
    --set distributed.ingestion.otlp=null)"
  assert_env "legacy values processor" METRICS_PORT 9090 "${processor}"
  assert_env_count "legacy values processor" NATS_PARTITIONS 0 "${processor}"
  assert_render_count "legacy values processor probe port" 'port: metrics' 3 "${processor}"
  assert_render_count "legacy values processor grace period" 'terminationGracePeriodSeconds: 40' 1 "${processor}"
}

test_tuning_probes_and_shutdown() {
  local processor ingestion

  processor="$(render_deployment processor)"
  assert_render_count "processor startup probe" 'startupProbe:' 1 "${processor}"
  assert_render_count "processor liveness probe" 'livenessProbe:' 1 "${processor}"
  assert_render_count "processor readiness probe" 'readinessProbe:' 1 "${processor}"
  assert_render_count "processor startup and liveness path" 'path: /healthz' 2 "${processor}"
  assert_render_count "processor readiness path" 'path: /readyz' 1 "${processor}"
  assert_render_count "processor probes use the metrics port" 'port: metrics' 3 "${processor}"
  assert_render_count "processor metrics container port name" '- name: metrics' 1 "${processor}"
  assert_render_count "processor shell probes" 'kill -0 1' 0 "${processor}"
  assert_render_count "default processor grace period" 'terminationGracePeriodSeconds: 40' 1 "${processor}"

  # Ingestion keeps its native gRPC probes; the metrics port is additional.
  ingestion="$(render_deployment ingestion)"
  assert_render_count "ingestion gRPC probes" 'grpc:' 3 "${ingestion}"
  assert_render_count "ingestion gRPC probe port" 'port: 50051' 3 "${ingestion}"
  assert_render_count "ingestion HTTP probes" 'httpGet' 0 "${ingestion}"
  assert_render_count "ingestion metrics container port name" '- name: metrics' 1 "${ingestion}"
  assert_render_count "ingestion gRPC container port" 'containerPort: 50051' 1 "${ingestion}"

  # terminationGracePeriodSeconds follows PROCESSOR_SHUTDOWN_TIMEOUT plus 15 seconds.
  assert_render_count "1m shutdown grace period" 'terminationGracePeriodSeconds: 75' 1 \
    "$(render_deployment processor --set-string distributed.processor.shutdownTimeout=1m)"
  assert_render_count "1m30s shutdown grace period" 'terminationGracePeriodSeconds: 105' 1 \
    "$(render_deployment processor --set-string distributed.processor.shutdownTimeout=1m30s)"
  assert_render_count "overridden grace period" 'terminationGracePeriodSeconds: 90' 1 \
    "$(render_deployment processor --set distributed.processor.terminationGracePeriodSeconds=90)"
  assert_render_fails "grace period shorter than the drain" \
    "distributed.processor.terminationGracePeriodSeconds (20)" \
    "${distributed_auth_args[@]}" --set distributed.processor.terminationGracePeriodSeconds=20
  assert_schema_rejects "shutdown timeout without a unit" \
    "distributed.processor.shutdownTimeout" \
    "${distributed_auth_args[@]}" --set-string distributed.processor.shutdownTimeout=25
  assert_schema_rejects "shutdown timeout in milliseconds" \
    "distributed.processor.shutdownTimeout" \
    "${distributed_auth_args[@]}" --set-string distributed.processor.shutdownTimeout=500ms
  assert_render_fails "shutdown timeout of zero seconds" \
    "distributed.processor.shutdownTimeout" \
    "${distributed_auth_args[@]}" --set-string distributed.processor.shutdownTimeout=0s
}

test_tuning_telemetry_and_scaling() {
  local default scrape monitors keda exclusive hpa production
  local keda_args=(
    --set distributed.processor.keda.enabled=true
    --set-string distributed.processor.keda.prometheus.serverAddress=http://prometheus.monitoring.svc:9090
  )

  default="$(helm template observer "${CHART_INPUT}" "${distributed_auth_args[@]}")"
  assert_render_count "processor metrics Service" 'name: observer-processor-metrics' 1 "${default}"
  assert_render_count "ingestion metrics Service" 'name: observer-ingestion-metrics' 1 "${default}"
  assert_render_count "default ServiceMonitor" 'kind: ServiceMonitor' 0 "${default}"
  assert_render_count "default ScaledObject" 'kind: ScaledObject' 0 "${default}"
  assert_render_count "default scrape annotations" 'prometheus.io/scrape' 0 "${default}"
  assert_render_count "default HorizontalPodAutoscaler" 'kind: HorizontalPodAutoscaler' 0 "${default}"
  assert_render_count "default KEDA query" 'observer_processor_pending_messages' 0 "${default}"

  # Metrics Services can be disabled; a ServiceMonitor needs its Service.
  scrape="$(helm template observer "${CHART_INPUT}" "${distributed_auth_args[@]}" \
    --set distributed.processor.metrics.service.enabled=false \
    --set distributed.ingestion.metrics.service.enabled=false)"
  assert_render_count "disabled processor metrics Service" 'name: observer-processor-metrics' 0 "${scrape}"
  assert_render_count "disabled ingestion metrics Service" 'name: observer-ingestion-metrics' 0 "${scrape}"
  assert_render_fails "processor ServiceMonitor without its Service" \
    "distributed.processor.metrics.serviceMonitor.enabled=true requires" \
    "${distributed_auth_args[@]}" \
    --set distributed.processor.metrics.service.enabled=false \
    --set distributed.processor.metrics.serviceMonitor.enabled=true
  assert_render_fails "ingestion ServiceMonitor without its Service" \
    "distributed.ingestion.metrics.serviceMonitor.enabled=true requires" \
    "${distributed_auth_args[@]}" \
    --set distributed.ingestion.metrics.service.enabled=false \
    --set distributed.ingestion.metrics.serviceMonitor.enabled=true

  # Optional ServiceMonitors render only when enabled and select the metrics Services.
  monitors="$(helm template observer "${CHART_INPUT}" "${distributed_auth_args[@]}" \
    --set distributed.processor.metrics.serviceMonitor.enabled=true \
    --set distributed.ingestion.metrics.serviceMonitor.enabled=true \
    --set-string distributed.processor.metrics.serviceMonitor.labels.release=kube-prometheus-stack)"
  assert_render_count "enabled ServiceMonitors" 'kind: ServiceMonitor' 2 "${monitors}"
  assert_render_count "processor ServiceMonitor selector" 'app.kubernetes.io/component: processor-metrics' 2 "${monitors}"
  assert_render_count "ingestion ServiceMonitor selector" 'app.kubernetes.io/component: ingestion-metrics' 2 "${monitors}"
  assert_contains "ServiceMonitor extra label" 'release: kube-prometheus-stack' "${monitors}"
  assert_contains "ServiceMonitor endpoint" '- port: metrics' "${monitors}"
  monitors="$(helm template observer "${CHART_INPUT}" "${distributed_auth_args[@]}" \
    --set distributed.processor.metrics.serviceMonitor.enabled=true)"
  assert_render_count "processor-only ServiceMonitor" 'kind: ServiceMonitor' 1 "${monitors}"

  # Optional pod scrape annotations; user podAnnotations win over the generated ones.
  scrape="$(helm template observer "${CHART_INPUT}" "${distributed_auth_args[@]}" \
    --set distributed.processor.metrics.scrapeAnnotations=true)"
  assert_render_count "processor scrape annotation" 'prometheus.io/scrape: "true"' 1 "${scrape}"
  assert_render_count "processor scrape port annotation" 'prometheus.io/port: "9090"' 1 "${scrape}"
  assert_render_count "processor scrape path annotation" 'prometheus.io/path: /metrics' 1 "${scrape}"
  scrape="$(helm template observer "${CHART_INPUT}" "${distributed_auth_args[@]}" \
    --set distributed.processor.metrics.scrapeAnnotations=true \
    --set distributed.ingestion.metrics.scrapeAnnotations=true \
    --set-string 'podAnnotations.prometheus\.io/scrape=false')"
  assert_render_count "overridden scrape annotation" 'prometheus.io/scrape: "true"' 0 "${scrape}"
  assert_render_count "scrape port annotations" 'prometheus.io/port: "9090"' 2 "${scrape}"

  # KEDA replaces the HPA and renders only when enabled.
  assert_render_fails "KEDA without a Prometheus address" \
    "distributed.processor.keda.prometheus.serverAddress" \
    "${distributed_auth_args[@]}" --set distributed.processor.keda.enabled=true
  assert_render_fails "KEDA minimum above maximum" \
    "distributed.processor.keda.minReplicas (5)" \
    "${distributed_auth_args[@]}" "${keda_args[@]}" \
    --set distributed.processor.keda.minReplicas=5 --set distributed.processor.keda.maxReplicas=2
  keda="$(helm template observer "${CHART_INPUT}" "${distributed_auth_args[@]}" "${keda_args[@]}" \
    --set-string distributed.processor.keda.prometheus.extraMetadata.unsafeSsl=true \
    --set distributed.processor.keda.authenticationRef.name=prometheus-auth)"
  assert_render_count "KEDA ScaledObject" 'kind: ScaledObject' 1 "${keda}"
  assert_contains "KEDA query" 'query: sum(max by (partition) (observer_processor_pending_messages))' "${keda}"
  assert_contains "KEDA server address" 'serverAddress: http://prometheus.monitoring.svc:9090' "${keda}"
  assert_contains "KEDA threshold" 'threshold: "1000"' "${keda}"
  assert_contains "KEDA extra metadata" 'unsafeSsl: "true"' "${keda}"
  assert_contains "KEDA authentication" 'name: prometheus-auth' "${keda}"
  assert_contains "KEDA target" 'name: observer-processor' "${keda}"
  exclusive="$(helm template observer "${CHART_INPUT}" "${distributed_auth_args[@]}" "${keda_args[@]}" \
    --set distributed.processor.autoscaling.enabled=true)"
  assert_render_count "KEDA wins over the processor HPA" 'kind: HorizontalPodAutoscaler' 0 "${exclusive}"
  assert_render_count "ScaledObject with the HPA enabled" 'kind: ScaledObject' 1 "${exclusive}"
  assert_render_count "KEDA-managed processor replicas" '  replicas:' 0 \
    "$(render_deployment processor "${keda_args[@]}")"
  hpa="$(helm template observer "${CHART_INPUT}" "${distributed_auth_args[@]}" \
    --set distributed.processor.autoscaling.enabled=true)"
  assert_render_count "processor HPA without KEDA" 'kind: HorizontalPodAutoscaler' 1 "${hpa}"
  assert_render_count "ScaledObject without KEDA" 'kind: ScaledObject' 0 "${hpa}"
  production="$(helm template observer "${CHART_INPUT}" "${distributed_auth_args[@]}" \
    --values "${CHART_PATH}/values-production.yaml")"
  assert_render_count "production HPAs" 'kind: HorizontalPodAutoscaler' 4 "${production}"
  production="$(helm template observer "${CHART_INPUT}" "${distributed_auth_args[@]}" \
    --values "${CHART_PATH}/values-production.yaml" "${keda_args[@]}")"
  assert_render_count "production HPAs with KEDA" 'kind: HorizontalPodAutoscaler' 3 "${production}"
  assert_render_count "production ScaledObject" 'kind: ScaledObject' 1 "${production}"

  helm lint "${CHART_INPUT}" "${distributed_auth_args[@]}" "${keda_args[@]}" \
    --set distributed.processor.metrics.serviceMonitor.enabled=true \
    --set distributed.ingestion.metrics.serviceMonitor.enabled=true \
    --set distributed.processor.metrics.scrapeAnnotations=true \
    --set distributed.ingestion.metrics.scrapeAnnotations=true
}

test_tuning_rollout() {
  local ingestion processor

  # Two-step upgrade: the processor is partitioned first while ingestion still publishes to
  # the legacy subjects. The two partition counts are independent values.
  ingestion="$(render_deployment ingestion --set distributed.ingestion.nats.partitions=0)"
  processor="$(render_deployment processor --set distributed.ingestion.nats.partitions=0)"
  assert_env "rollout step 1 ingestion" NATS_PARTITIONS 0 "${ingestion}"
  assert_env "rollout step 1 processor" NATS_PARTITIONS 64 "${processor}"
  assert_env "rollout step 1 processor" NATS_LEGACY_DRAIN true "${processor}"
  processor="$(render_deployment processor --set distributed.processor.nats.legacyDrain=false)"
  assert_env "rollout final state processor" NATS_LEGACY_DRAIN false "${processor}"

  assert_render_fails "ingestion partitions differing from the processor" \
    "distributed.ingestion.nats.partitions (32) must be 0" \
    "${distributed_auth_args[@]}" --set distributed.ingestion.nats.partitions=32
  assert_render_fails "processor partitions differing from ingestion" \
    "distributed.ingestion.nats.partitions (64) must be 0" \
    "${distributed_auth_args[@]}" --set distributed.processor.nats.partitions=32
  assert_render_fails "legacy drain disabled while ingestion uses legacy subjects" \
    "distributed.processor.nats.legacyDrain=false requires" \
    "${distributed_auth_args[@]}" \
    --set distributed.ingestion.nats.partitions=0 --set distributed.processor.nats.legacyDrain=false
}

# The install notes describe the upgrade step that applies to the current values, and the
# rollback order. Template errors in NOTES.txt already fail every helm template and helm lint
# run above; this checks its text where helm install --dry-run=client can render it.
test_tuning_notes() {
  local notes status=0
  local rollback='Rollback to an unpartitioned processor, strictly in this order'
  local keda_notes_args=(
    --set distributed.processor.keda.enabled=true
    --set-string distributed.processor.keda.prometheus.serverAddress=http://prometheus.monitoring.svc:9090
  )

  notes="$(render_notes)" || status=$?
  if [[ "${status}" -eq 2 ]]; then
    echo "WARNING: skipping NOTES.txt text assertions: helm install --dry-run=client cannot run here (Helm 3 needs a reachable cluster)"
    return 0
  elif [[ "${status}" -ne 0 ]]; then
    exit 1
  fi
  assert_contains "default notes partitions" 'NATS_PARTITIONS: processor=64, ingestion=64; legacy consumer drain: on' "${notes}"
  assert_contains "default notes legacy drain" 'Legacy drain is on' "${notes}"
  assert_contains "default notes rollback order" "${rollback}" "${notes}"
  assert_contains "default notes rollback step" '--set distributed.ingestion.nats.partitions=0 --set distributed.processor.nats.legacyDrain=true' "${notes}"
  assert_contains "default notes metrics Service" 'svc/observer-processor-metrics 9090:9090' "${notes}"
  assert_contains "default notes connection budget" 'PostgreSQL connections: up to 25 (processor replicas: 1 x POSTGRES_MAX_OPEN_CONNS=25)' "${notes}"
  assert_render_count "default notes step 1" 'STEP 1 of 2 is active' 0 "${notes}"
  assert_render_count "default notes pool warning" 'WARNING: distributed.processor.workers' 0 "${notes}"

  notes="$(render_notes --set distributed.ingestion.nats.partitions=0)"
  assert_contains "step 1 notes partitions" 'NATS_PARTITIONS: processor=64, ingestion=0 (legacy subjects)' "${notes}"
  assert_contains "step 1 notes" 'STEP 1 of 2 is active' "${notes}"
  assert_contains "step 1 notes next action" '--set distributed.ingestion.nats.partitions=64' "${notes}"
  assert_contains "step 1 notes rollback order" "${rollback}" "${notes}"

  notes="$(render_notes --set distributed.processor.nats.legacyDrain=false)"
  assert_render_count "finished migration notes legacy drain" 'Legacy drain is on' 0 "${notes}"
  assert_render_count "finished migration notes step 1" 'STEP 1 of 2 is active' 0 "${notes}"
  assert_contains "finished migration notes rollback order" "${rollback}" "${notes}"

  notes="$(render_notes --set distributed.processor.workers=30)"
  assert_contains "workers above pool size warning" 'WARNING: distributed.processor.workers (30) exceeds' "${notes}"

  # KEDA renders a CRD kind that a Helm 3 cluster may not know; skip only these checks then.
  status=0
  notes="$(render_notes "${keda_notes_args[@]}")" || status=$?
  if [[ "${status}" -eq 2 ]]; then
    echo "WARNING: skipping KEDA NOTES.txt text assertions: the ScaledObject kind is unknown to the cluster"
  elif [[ "${status}" -ne 0 ]]; then
    exit 1
  else
    assert_contains "KEDA notes" 'managed by KEDA' "${notes}"
    assert_contains "KEDA connection budget notes" 'PostgreSQL connections: up to 200 (processor replicas: 8 x POSTGRES_MAX_OPEN_CONNS=25)' "${notes}"
  fi
}

test_tuning_rejections() {
  local key component

  # Schema: ranges, duration formats, types and unknown keys fail at helm template. These must
  # come from values.schema.json itself (see assert_schema_rejects), not from a later check.
  assert_schema_rejects "processor partitions below range" "distributed.processor.nats.partitions" \
    "${distributed_auth_args[@]}" --set distributed.processor.nats.partitions=0
  assert_schema_rejects "processor partitions above range" "distributed.processor.nats.partitions" \
    "${distributed_auth_args[@]}" --set distributed.processor.nats.partitions=2048
  assert_schema_rejects "processor partitions not a number" "distributed.processor.nats.partitions" \
    "${distributed_auth_args[@]}" --set-string distributed.processor.nats.partitions=many
  assert_schema_rejects "negative ingestion partitions" "distributed.ingestion.nats.partitions" \
    "${distributed_auth_args[@]}" --set distributed.ingestion.nats.partitions=-1
  assert_schema_rejects "ingestion partitions above range" "distributed.ingestion.nats.partitions" \
    "${distributed_auth_args[@]}" --set distributed.ingestion.nats.partitions=2048
  assert_schema_rejects "legacy drain not a boolean" "distributed.processor.nats.legacyDrain" \
    "${distributed_auth_args[@]}" --set-string distributed.processor.nats.legacyDrain=yes
  assert_schema_rejects "unknown processor nats key" "distributed.processor.nats" \
    "${distributed_auth_args[@]}" --set distributed.processor.nats.bogus=true
  assert_schema_rejects "processor workers below range" "distributed.processor.workers" \
    "${distributed_auth_args[@]}" --set distributed.processor.workers=0
  assert_schema_rejects "processor workers above range" "distributed.processor.workers" \
    "${distributed_auth_args[@]}" --set distributed.processor.workers=100000
  assert_schema_rejects "heavy flush concurrency below range" "distributed.processor.heavyFlushConcurrency" \
    "${distributed_auth_args[@]}" --set distributed.processor.heavyFlushConcurrency=0
  assert_schema_rejects "termination grace period below range" "distributed.processor.terminationGracePeriodSeconds" \
    "${distributed_auth_args[@]}" --set distributed.processor.terminationGracePeriodSeconds=0
  assert_schema_rejects "invalid ack wait" "distributed.processor.nats.ackWait" \
    "${distributed_auth_args[@]}" --set-string distributed.processor.nats.ackWait=fifteen
  assert_schema_rejects "invalid NAK schedule" "distributed.processor.nats.nakSchedule" \
    "${distributed_auth_args[@]}" --set-string 'distributed.processor.nats.nakSchedule=250ms\,soon'
  assert_schema_rejects "NAK schedule with spaces" "distributed.processor.nats.nakSchedule" \
    "${distributed_auth_args[@]}" --set-string 'distributed.processor.nats.nakSchedule=250ms\, 1s'
  assert_schema_rejects "stats debounce without a unit" "distributed.processor.statsDebounce" \
    "${distributed_auth_args[@]}" --set-string distributed.processor.statsDebounce=1
  assert_schema_rejects "run end barrier timeout without a unit" "distributed.processor.runEndBarrierTimeout" \
    "${distributed_auth_args[@]}" --set-string distributed.processor.runEndBarrierTimeout=120
  assert_schema_rejects "negative connection lifetime" "distributed.processor.postgres.connMaxLifetime" \
    "${distributed_auth_args[@]}" --set-string distributed.processor.postgres.connMaxLifetime=-1m
  assert_schema_rejects "PostgreSQL pool size below range" "distributed.processor.postgres.maxOpenConns" \
    "${distributed_auth_args[@]}" --set distributed.processor.postgres.maxOpenConns=0
  assert_schema_rejects "PostgreSQL pool size above range" "distributed.processor.postgres.maxOpenConns" \
    "${distributed_auth_args[@]}" --set distributed.processor.postgres.maxOpenConns=5000
  assert_schema_rejects "MongoDB maximum pool below range" "distributed.processor.mongodb.maxPoolSize" \
    "${distributed_auth_args[@]}" --set distributed.processor.mongodb.maxPoolSize=0
  assert_schema_rejects "MongoDB step buffer TTL without a unit" "distributed.processor.mongodb.stepBufferTTL" \
    "${distributed_auth_args[@]}" --set-string distributed.processor.mongodb.stepBufferTTL=15
  assert_render_fails "PostgreSQL idle connections above the pool size" \
    "distributed.processor.postgres.maxIdleConns (30)" \
    "${distributed_auth_args[@]}" --set distributed.processor.postgres.maxIdleConns=30
  assert_render_fails "MongoDB minimum pool above the maximum" \
    "distributed.processor.mongodb.minPoolSize (60)" \
    "${distributed_auth_args[@]}" --set distributed.processor.mongodb.minPoolSize=60
  assert_schema_rejects "privileged processor metrics port" "distributed.processor.metrics.port" \
    "${distributed_auth_args[@]}" --set distributed.processor.metrics.port=80
  assert_schema_rejects "ingestion metrics port above range" "distributed.ingestion.metrics.port" \
    "${distributed_auth_args[@]}" --set distributed.ingestion.metrics.port=70000
  assert_render_fails "ingestion metrics port on the gRPC port" \
    "distributed.ingestion.metrics.port (50051) collides" \
    "${distributed_auth_args[@]}" --set distributed.ingestion.metrics.port=50051
  assert_render_fails "ingestion metrics port on the health port" \
    "distributed.ingestion.metrics.port (8081) collides" \
    "${distributed_auth_args[@]}" --set distributed.ingestion.metrics.port=8081
  assert_schema_rejects "processor OTLP endpoint without a scheme" "distributed.processor.otlp.endpoint" \
    "${distributed_auth_args[@]}" --set-string distributed.processor.otlp.endpoint=otel-collector:4317
  assert_schema_rejects "ingestion OTLP endpoint without a scheme" "distributed.ingestion.otlp.endpoint" \
    "${distributed_auth_args[@]}" --set-string distributed.ingestion.otlp.endpoint=otel-collector:4317
  assert_schema_rejects "ServiceMonitor interval without a unit" \
    "distributed.processor.metrics.serviceMonitor.interval" \
    "${distributed_auth_args[@]}" --set-string distributed.processor.metrics.serviceMonitor.interval=30
  assert_schema_rejects "ServiceMonitor namespace that is not a DNS label" \
    "distributed.ingestion.metrics.serviceMonitor.namespace" \
    "${distributed_auth_args[@]}" --set-string distributed.ingestion.metrics.serviceMonitor.namespace=Bad_Namespace
  assert_schema_rejects "unknown processor metrics key" "distributed.processor.metrics" \
    "${distributed_auth_args[@]}" --set distributed.processor.metrics.bogus=true
  assert_schema_rejects "unknown ingestion metrics key" "distributed.ingestion.metrics" \
    "${distributed_auth_args[@]}" --set distributed.ingestion.metrics.bogus=true
  assert_schema_rejects "KEDA threshold below range" "distributed.processor.keda.threshold" \
    "${distributed_auth_args[@]}" --set distributed.processor.keda.threshold=0
  assert_schema_rejects "KEDA minimum replicas below range" "distributed.processor.keda.minReplicas" \
    "${distributed_auth_args[@]}" --set distributed.processor.keda.minReplicas=0
  assert_schema_rejects "KEDA scale-down window above range" "distributed.processor.keda.scaleDownStabilizationSeconds" \
    "${distributed_auth_args[@]}" --set distributed.processor.keda.scaleDownStabilizationSeconds=7200
  assert_schema_rejects "KEDA server address without a scheme" "distributed.processor.keda.prometheus.serverAddress" \
    "${distributed_auth_args[@]}" --set-string distributed.processor.keda.prometheus.serverAddress=prometheus:9090
  assert_schema_rejects "KEDA authentication kind" "distributed.processor.keda.authenticationRef.kind" \
    "${distributed_auth_args[@]}" --set-string distributed.processor.keda.authenticationRef.kind=Secret
  assert_schema_rejects "unknown KEDA key" "distributed.processor.keda" \
    "${distributed_auth_args[@]}" --set distributed.processor.keda.bogus=true

  # Variables the chart derives ports, probes, the grace period, and rollout checks from
  # must be set through the structured values.
  for key in NATS_PARTITIONS NATS_LEGACY_DRAIN METRICS_PORT PROCESSOR_SHUTDOWN_TIMEOUT; do
    assert_render_fails "managed processor variable ${key}" \
      "distributed.processor.env.${key} is managed by the chart" \
      "${distributed_auth_args[@]}" --set-string "distributed.processor.env.${key}=1"
    assert_render_fails "managed global variable ${key}" \
      "extraEnv.${key} is managed by the chart" \
      "${distributed_auth_args[@]}" --set-string "extraEnv.${key}=1"
  done
  for key in NATS_PARTITIONS METRICS_PORT; do
    assert_render_fails "managed ingestion variable ${key}" \
      "distributed.ingestion.env.${key} is managed by the chart" \
      "${distributed_auth_args[@]}" --set-string "distributed.ingestion.env.${key}=1"
  done

  # Connection variables stay rejected in every workload env block and in extraEnv.
  for key in NATS_URL POSTGRES_DSN MONGODB_URI; do
    for component in api ingestion processor; do
      assert_render_fails "${component} env ${key}" "distributed.${component}.env" \
        "${distributed_auth_args[@]}" --set-string "distributed.${component}.env.${key}=blocked"
    done
    assert_render_fails "extraEnv ${key}" "extraEnv.${key}" \
      "${distributed_auth_args[@]}" --set-string "extraEnv.${key}=blocked"
  done
}

test_tuning_aio() {
  local aio name

  # AIO runs every service in one container with one shared environment: the chart sets none
  # of the distributed tuning variables (and in particular no shared METRICS_PORT).
  aio="$(helm template observer "${CHART_INPUT}" --values "${CHART_PATH}/values-aio.yaml")"
  for name in METRICS_PORT NATS_PARTITIONS PROCESSOR_WORKERS NATS_LEGACY_DRAIN OTEL_EXPORTER_OTLP_ENDPOINT; do
    assert_env_count "AIO default" "${name}" 0 "${aio}"
  done
  assert_render_count "AIO ServiceMonitor" 'kind: ServiceMonitor' 0 "${aio}"
  assert_render_count "AIO ScaledObject" 'kind: ScaledObject' 0 "${aio}"
  assert_render_count "AIO metrics Services" '-metrics' 0 "${aio}"
  assert_render_count "AIO scrape annotations" 'prometheus.io/scrape' 0 "${aio}"

  # Raw variables set under aio.env still flow into the container.
  aio="$(helm template observer "${CHART_INPUT}" --values "${CHART_PATH}/values-aio.yaml" \
    --set-string aio.env.PROCESSOR_WORKERS=4)"
  assert_env "AIO raw tuning variable" PROCESSOR_WORKERS 4 "${aio}"
}

test_processor_tuning() {
  echo "==> Processor and ingestion tuning (${CHART_INPUT})"
  test_tuning_defaults
  test_tuning_overrides
  test_tuning_probes_and_shutdown
  test_tuning_telemetry_and_scaling
  test_tuning_rollout
  test_tuning_notes
  test_tuning_rejections
  test_tuning_aio
}

test_query() {
  local query api init services output aio key
  local overrides=(
    --set fullnameOverride=custom-observer
    --set image.tag=sha-test
    --set distributed.query.replicaCount=2
    --set distributed.query.service.port=8182
    --set distributed.query.metrics.port=9190
    --set distributed.query.metrics.scrapeAnnotations=true
    --set distributed.query.metrics.serviceMonitor.enabled=true
    --set distributed.query.maxInFlight=7
    --set distributed.query.postgres.maxOpenConns=9
    --set distributed.query.postgres.maxIdleConns=0
    --set-string distributed.query.postgres.connMaxLifetime=0
    --set extraEnv.POSTGRES_MAX_OPEN_CONNS=40
    --set-string extraEnv.CHART_TEST_GLOBAL=present
    --set-string extraEnv.OTEL_EXPORTER_OTLP_ENDPOINT=http://global-collector:4317
    --set-string distributed.query.env.OTEL_EXPORTER_OTLP_ENDPOINT=http://query-collector:4317
    --set-json 'extraEnvFrom=[{"secretRef":{"name":"shared-workload-env"}}]'
  )

  echo "==> Distributed Query (${CHART_INPUT})"
  query="$(render_deployment query)"
  assert_contains "Query image" "ghcr.io/stanterprise/observer/query:$1" "${query}"
  for key in PORT=8082 METRICS_PORT=9090 QUERY_MAX_IN_FLIGHT=5 POSTGRES_MAX_OPEN_CONNS=5 \
    POSTGRES_MAX_IDLE_CONNS=2 POSTGRES_CONN_MAX_LIFETIME=30m POSTGRES_HOST=observer-postgresql; do
    assert_env "default Query" "${key%%=*}" "${key#*=}" "${query}"
  done
  assert_env_count "embedded PostgreSQL" POSTGRES_DSN 0 "${query}"
  assert_contains "embedded PostgreSQL Secret" $'name: observer-postgresql\n              key: password' "${query}"
  for key in NATS_URL MONGODB_URI MONGO_HOST; do
    assert_env_count "Query only uses PostgreSQL" "${key}" 0 "${query}"
  done
  assert_render_count "no Query init dependencies or migrations" 'initContainers:' 0 "${query}"
  assert_render_count "Query startup and liveness probes" $'path: /healthz' 2 "${query}"
  assert_render_count "Query readiness probe" 'path: /readyz' 1 "${query}"
  assert_render_count "Query probes use named metrics port" 'port: metrics' 3 "${query}"

  api="$(render_deployment api)"
  assert_env "API routes to Query" QUERY_BACKEND_URL http://observer-query:8082 "${api}"
  init="$(sed -n '/^      initContainers:/,/^      containers:/p' <<< "${api}")"
  assert_render_count "no API init wait for Query" 'query' 0 "${init}"
  assert_render_count "API retains its own health probes" 'path: /health' 2 "${api}"

  query="$(render_deployment query "${overrides[@]}" --set runtime.existingSecret=custom-runtime)"
  assert_contains "Query replica count" 'replicas: 2' "${query}"
  assert_contains "Query image override" 'ghcr.io/stanterprise/observer/query:sha-test' "${query}"
  assert_contains "Query runtime Secret" $'name: "custom-runtime"\n              key: POSTGRES_DSN' "${query}"
  assert_env_count "Query runtime Secret" POSTGRES_HOST 0 "${query}"
  for key in PORT=8182 METRICS_PORT=9190 QUERY_MAX_IN_FLIGHT=7 POSTGRES_MAX_OPEN_CONNS=9 \
    POSTGRES_MAX_IDLE_CONNS=0 POSTGRES_CONN_MAX_LIFETIME=0; do
    assert_env "overridden Query" "${key%%=*}" "${key#*=}" "${query}"
  done
  assert_contains "Query HTTP container port" 'containerPort: 8182' "${query}"
  assert_contains "Query telemetry container port" 'containerPort: 9190' "${query}"
  assert_contains "Query scrape annotation" 'prometheus.io/port: "9190"' "${query}"
  assert_env "Query-specific telemetry" OTEL_EXPORTER_OTLP_ENDPOINT http://query-collector:4317 "${query}"
  assert_env_count "Query does not inherit global env" CHART_TEST_GLOBAL 0 "${query}"
  assert_render_count "Query does not inherit global envFrom" 'envFrom:' 0 "${query}"
  api="$(render_deployment api "${overrides[@]}")"
  assert_env "API routes to renamed Query" QUERY_BACKEND_URL http://custom-observer-query:8182 "${api}"
  assert_env "API retains global env" CHART_TEST_GLOBAL present "${api}"
  assert_render_count "API retains global Secret envFrom" 'name: shared-workload-env' 1 "${api}"
  services="$(helm template observer "${CHART_INPUT}" "${distributed_auth_args[@]}" "${overrides[@]}" \
    --show-only templates/distributed/query/query-service.yaml \
    --show-only templates/distributed/query/query-metrics-service.yaml \
    --show-only templates/distributed/query/query-servicemonitor.yaml)"
  assert_render_count "both Query Services are private" 'type: ClusterIP' 2 "${services}"
  assert_contains "Query HTTP Service" $'port: 8182\n    targetPort: http' "${services}"
  assert_contains "Query telemetry Service" $'port: 9190\n    targetPort: metrics' "${services}"
  assert_contains "Query ServiceMonitor" 'kind: ServiceMonitor' "${services}"
  assert_render_count "Query metrics ServiceMonitor selector" 'app.kubernetes.io/component: query-metrics' 2 "${services}"

  query="$(render_deployment query --set postgresql.enabled=false --set postgres.host=pg.example.com)"
  assert_contains "generated external PostgreSQL Secret" $'name: "observer-runtime-env"\n              key: POSTGRES_DSN' "${query}"
  output="$(helm template observer "${CHART_INPUT}" "${distributed_auth_args[@]}" \
    --set distributed.query.metrics.service.enabled=false)"
  assert_render_count "Query HTTP Service remains" 'targetPort: http' 1 \
    "$(sed -n '/^# Source: .*\/query\/query-service.yaml/,/^---$/p' <<< "${output}")"
  assert_render_count "Query metrics Service can be disabled" 'name: observer-query-metrics' 0 "${output}"
  assert_render_count "embedded PostgreSQL migration remains a post hook" \
    'helm.sh/hook: "post-install,post-upgrade"' 1 "${output}"
  output="$(helm template observer "${CHART_INPUT}" "${distributed_auth_args[@]}" \
    --set postgresql.enabled=false --set postgres.host=pg.example.com \
    --show-only templates/distributed/migration/migration-job.yaml)"
  assert_render_count "external PostgreSQL migration runs before Query" \
    'helm.sh/hook: "pre-install,pre-upgrade"' 1 "${output}"

  for aio in values-aio.yaml values-aio-gateway.yaml; do
    output="$(helm template observer "${CHART_INPUT}" -f "${CHART_PATH}/${aio}")"
    assert_render_count "${aio} has no Query resources" '/templates/distributed/query/' 0 "${output}"
    assert_env_count "${aio} has no Query backend override" QUERY_BACKEND_URL 0 "${output}"
  done

  assert_schema_rejects "Query cannot be disabled" "distributed.query" \
    "${distributed_auth_args[@]}" --set distributed.query.enabled=false
  assert_schema_rejects "Query cannot be exposed publicly" "distributed.query.service" \
    "${distributed_auth_args[@]}" --set distributed.query.service.type=LoadBalancer
  assert_schema_rejects "Query requires a positive concurrency cap" "distributed.query.maxInFlight" \
    "${distributed_auth_args[@]}" --set distributed.query.maxInFlight=0
  assert_render_fails "Query listener collision" "distributed.query.service.port must differ" \
    "${distributed_auth_args[@]}" --set distributed.query.metrics.port=8082
  assert_render_fails "Query pool limits" "distributed.query.postgres.maxIdleConns must not exceed" \
    "${distributed_auth_args[@]}" --set distributed.query.postgres.maxIdleConns=6
  assert_render_fails "Query listener must use structured values" "distributed.query.env.PORT is managed" \
    "${distributed_auth_args[@]}" --set-string distributed.query.env.PORT=8182
  assert_render_fails "Query metrics monitor requires a Service" "distributed.query.metrics.serviceMonitor.enabled=true requires" \
    "${distributed_auth_args[@]}" --set distributed.query.metrics.service.enabled=false \
    --set distributed.query.metrics.serviceMonitor.enabled=true
  for key in distributed.api.env extraEnv; do
    assert_render_fails "managed Query URL" "${key}.QUERY_BACKEND_URL is managed" \
      "${distributed_auth_args[@]}" --set-string "${key}.QUERY_BACKEND_URL=http://elsewhere:8082"
  done
}

test_query_postgres_secret() {
  local query rendered mode key
  local secret_arg=--set-string=distributed.query.postgres.existingSecret=query-db
  local external_args=(--set postgresql.enabled=false --set postgres.host=pg.example.com)
  local shared_arg=--set-string=runtime.existingSecret=shared-runtime

  for mode in bundled external external-with-shared-secret; do
    local args=("${secret_arg}")
    if [[ "${mode}" != bundled ]]; then
      args+=("${external_args[@]}")
    fi
    if [[ "${mode}" == external-with-shared-secret ]]; then
      args+=("${shared_arg}")
    fi
    query="$(render_deployment query "${args[@]}")"
    assert_contains "${mode} dedicated Query Secret" $'name: "query-db"\n              key: POSTGRES_DSN' "${query}"
    assert_env_count "${mode} dedicated Query Secret" POSTGRES_DSN 1 "${query}"
    for key in POSTGRES_HOST POSTGRES_PORT POSTGRES_USER POSTGRES_PASSWORD POSTGRES_DB POSTGRES_SSLMODE DATABASE_URL; do
      assert_env_count "${mode} omits fallback credentials" "${key}" 0 "${query}"
    done
  done

  rendered="$(helm template observer "${CHART_INPUT}" "${distributed_auth_args[@]}" \
    "${secret_arg}" "${shared_arg}")"
  assert_render_count "only Query uses the dedicated Secret" 'name: "query-db"' 1 "${rendered}"
  assert_render_count "API, processor and migration keep the shared DSN" 'key: POSTGRES_DSN' 4 "${rendered}"
  assert_render_count "bundled migration stays a post hook with dedicated Query credentials" \
    'helm.sh/hook: "post-install,post-upgrade"' 1 "${rendered}"
  assert_render_fails "duplicate Query DSN env is rejected" "distributed.query.env.POSTGRES_DSN is managed" \
    "${distributed_auth_args[@]}" "${secret_arg}" --set-string distributed.query.env.POSTGRES_DSN=blocked
  assert_schema_rejects "Query Secret setting must name a Secret" "distributed.query.postgres.existingSecret" \
    "${distributed_auth_args[@]}" --set-string distributed.query.postgres.existingSecret=Not_A_Secret_Name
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
  test_processor_tuning
  test_query "${expected_image_tag}"
  test_query_postgres_secret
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
    --set nats.config.merge.max_payload=67108864 \
    --show-only charts/nats/templates/config-map.yaml)"
  assert_render_count "default NATS maximum payload" '"max_payload": 50331648,' 1 "${nats_default_config}"
  assert_render_count "production NATS maximum payload" '"max_payload": 50331648,' 1 "${nats_production_config}"
  assert_render_count "overridden NATS maximum payload" '"max_payload": 67108864,' 1 "${nats_override_config}"
  assert_render_count "default NATS maximum payload after override" '"max_payload": 50331648,' 0 "${nats_override_config}"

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
  local output expected_env_workloads expected_volume_workloads
  distributed_extensions="$(helm template observer "${chart_input}" "${distributed_auth_args[@]}" "${extension_values[@]}")"
  aio_extensions="$(helm template observer "${chart_input}" --values "${CHART_PATH}/values-aio.yaml" "${extension_values[@]}")"
  for output in "${distributed_extensions}" "${aio_extensions}"; do
    if [[ "${output}" == "${distributed_extensions}" ]]; then
      expected_env_workloads=5
      expected_volume_workloads=6
    else
      expected_env_workloads=1
      expected_volume_workloads=1
    fi
    assert_render_count "global environment variable" 'name: CHART_TEST_GLOBAL' "${expected_env_workloads}" "${output}"
    assert_render_count "global envFrom reference" 'name: chart-test-env' "${expected_env_workloads}" "${output}"
    assert_render_count "global volume mount" 'mountPath: /chart-test' "${expected_volume_workloads}" "${output}"
    assert_render_count "global volume declaration and mount" 'name: chart-test-volume' "$((expected_volume_workloads * 2))" "${output}"
  done

  assert_render_count "MongoDB application password variables" '- name: MONGO_PASSWORD' 2 "${distributed_extensions}"
  assert_render_count "distributed ingestion authentication key" '- name: INGESTION_AUTH_KEY' 1 "${distributed_extensions}"
  assert_render_count "distributed mode setting" '- name: OBSERVER_MODE' 1 "${distributed_extensions}"
  if ! grep -A 4 -F -e '- name: INGESTION_AUTH_KEY' <<< "${distributed_extensions}" | grep -F -e 'name: chart-test-ingestion-auth' > /dev/null; then
    echo "ERROR: ingestion authentication key must come from the configured Secret"
    exit 1
  fi
  if ! grep -A 1 -F -e '- name: GRPC_REFLECTION' <<< "${distributed_extensions}" | grep -F -e 'value: "false"' > /dev/null; then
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
  if ! grep -A 6 -F -e '- name: MONGO_PASSWORD' <<< "${distributed_extensions}" | grep -F -e 'key: mongodb-passwords' > /dev/null; then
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
