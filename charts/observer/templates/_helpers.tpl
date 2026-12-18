{{/*
Validate deployment mode early so operators see a clear error instead of a broken render.
*/}}
{{- define "observer.validateMode" -}}
{{- if not (has .Values.mode (list "aio" "distributed")) -}}
{{- fail (printf "values.mode must be 'aio' or 'distributed'; got %q" .Values.mode) -}}
{{- end -}}
{{- end }}

{{/*
Expand the name of the chart.
*/}}
{{- define "observer.name" -}}
{{- default .Chart.Name .Values.nameOverride | trunc 63 | trimSuffix "-" }}
{{- end }}

{{/*
Create a default fully qualified app name.
*/}}
{{- define "observer.fullname" -}}
{{- if .Values.fullnameOverride }}
{{- .Values.fullnameOverride | trunc 63 | trimSuffix "-" }}
{{- else }}
{{- $name := default .Chart.Name .Values.nameOverride }}
{{- if contains $name .Release.Name }}
{{- .Release.Name | trunc 63 | trimSuffix "-" }}
{{- else }}
{{- printf "%s-%s" .Release.Name $name | trunc 63 | trimSuffix "-" }}
{{- end }}
{{- end }}
{{- end }}

{{/*
Create chart name and version as used by the chart label.
*/}}
{{- define "observer.chart" -}}
{{- printf "%s-%s" .Chart.Name .Chart.Version | replace "+" "_" | trunc 63 | trimSuffix "-" }}
{{- end }}

{{/*
Common labels
*/}}
{{- define "observer.labels" -}}
helm.sh/chart: {{ include "observer.chart" . }}
{{ include "observer.selectorLabels" . }}
{{- if .Chart.AppVersion }}
app.kubernetes.io/version: {{ .Chart.AppVersion | quote }}
{{- end }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
{{- end }}

{{/*
Selector labels
*/}}
{{- define "observer.selectorLabels" -}}
app.kubernetes.io/name: {{ include "observer.name" . }}
app.kubernetes.io/instance: {{ .Release.Name }}
{{- end }}

{{/*
Create the name of the service account to use
*/}}
{{- define "observer.serviceAccountName" -}}
{{- if .Values.serviceAccount.create }}
{{- default (include "observer.fullname" .) .Values.serviceAccount.name }}
{{- else }}
{{- default "default" .Values.serviceAccount.name }}
{{- end }}
{{- end }}

{{/*
Get the image registry
*/}}
{{- define "observer.image.registry" -}}
{{- .Values.image.registry }}
{{- end }}

{{/*
Get the image repository
*/}}
{{- define "observer.image.repository" -}}
{{- .Values.image.repository }}
{{- end }}

{{/*
Get the image tag

The chart appVersion is the exact published image tag. No prefix or suffix is
added here; use image.tag when an explicit override is required.
*/}}
{{- define "observer.image.tag" -}}
{{- .Values.image.tag | default .Chart.AppVersion }}
{{- end }}

{{/*
Get the image pull policy - use Always for mutable tags, IfNotPresent for immutable
*/}}
{{- define "observer.image.pullPolicy" -}}
{{- $tag := include "observer.image.tag" . -}}
{{- if .Values.image.pullPolicy -}}
{{- .Values.image.pullPolicy }}
{{- else if or (hasSuffix "latest" $tag) (hasSuffix "main" $tag) (hasSuffix "develop" $tag) -}}
Always
{{- else -}}
IfNotPresent
{{- end -}}
{{- end }}

{{/*
Get the full image name for a component
*/}}
{{- define "observer.image" -}}
{{- $registry := include "observer.image.registry" . }}
{{- $repository := include "observer.image.repository" . }}
{{- $tag := include "observer.image.tag" . }}
{{- $component := .component }}
{{- printf "%s/%s/%s:%s" $registry $repository $component $tag }}
{{- end }}

{{/*
Runtime Secret name for distributed dependency connection settings
*/}}
{{- define "observer.runtimeSecretName" -}}
{{- if .Values.runtime.existingSecret -}}
{{- .Values.runtime.existingSecret -}}
{{- else -}}
{{- printf "%s-runtime-env" (include "observer.fullname" .) -}}
{{- end -}}
{{- end }}

{{/*
Distributed workloads must not override chart-managed connection env vars.
*/}}
{{- define "observer.validateNoManagedConnectionEnv" -}}
{{- $path := .path -}}
{{- $env := .env | default dict -}}
{{- range $key := list "NATS_URL" "POSTGRES_DSN" "MONGODB_URI" "POSTGRES_HOST" "POSTGRES_PORT" "POSTGRES_USER" "POSTGRES_PASSWORD" "POSTGRES_DB" "POSTGRES_SSLMODE" "MONGO_HOST" "MONGO_PORT" "MONGO_USER" "MONGO_PASSWORD" "MONGO_DATABASE" "MONGO_AUTH_SOURCE" -}}
{{- if hasKey $env $key -}}
{{- fail (printf "%s.%s is managed by the chart in distributed mode; use runtime.existingSecret or canonical dependency values" $path $key) -}}
{{- end -}}
{{- end -}}
{{- end }}

{{/*
Prevent distributed settings from overriding the ingestion authentication boundary.
*/}}
{{- define "observer.validateNoManagedIngestionAuthEnv" -}}
{{- $path := .path -}}
{{- $env := .env | default dict -}}
{{- range $key := list "OBSERVER_MODE" "INGESTION_AUTH_KEY" "GRPC_REFLECTION" -}}
{{- if hasKey $env $key -}}
{{- fail (printf "%s.%s is managed by the chart; configure the ingestion auth Secret instead" $path $key) -}}
{{- end -}}
{{- end -}}
{{- end }}

{{/*
Convert a duration built from h/m/s components ("25s", "1m30s", "2h") into whole seconds.
Only the units accepted by the goDurationHms schema definition are understood.
*/}}
{{- define "observer.durationSeconds" -}}
{{- $total := 0 -}}
{{- range $part := regexFindAll "[0-9]+[hms]" (toString .) -1 -}}
{{- $last := int (sub (len $part) 1) -}}
{{- $amount := atoi (substr 0 $last $part) -}}
{{- $unit := substr $last (len $part) $part -}}
{{- if eq $unit "h" -}}
{{- $total = add $total (mul $amount 3600) -}}
{{- else if eq $unit "m" -}}
{{- $total = add $total (mul $amount 60) -}}
{{- else -}}
{{- $total = add $total $amount -}}
{{- end -}}
{{- end -}}
{{- $total -}}
{{- end }}

{{/*
Metrics/health port (METRICS_PORT) of a distributed workload.
Takes the workload values (distributed.processor or distributed.ingestion).
*/}}
{{- define "observer.metricsPort" -}}
{{- ((.metrics | default dict).port | default 9090) | int -}}
{{- end }}

{{/*
Renders "true" when the workload's metrics Service is enabled (takes the workload values).
*/}}
{{- define "observer.metricsServiceEnabled" -}}
{{- $service := (.metrics | default dict).service | default dict -}}
{{- if $service.enabled -}}true{{- end -}}
{{- end }}

{{/*
Renders "true" when the workload's ServiceMonitor is enabled (takes the workload values).
*/}}
{{- define "observer.serviceMonitorEnabled" -}}
{{- $serviceMonitor := (.metrics | default dict).serviceMonitor | default dict -}}
{{- if $serviceMonitor.enabled -}}true{{- end -}}
{{- end }}

{{/*
Renders "true" when the optional KEDA ScaledObject replaces the processor HPA.
*/}}
{{- define "observer.processor.kedaEnabled" -}}
{{- $keda := .Values.distributed.processor.keda | default dict -}}
{{- if $keda.enabled -}}true{{- end -}}
{{- end }}

{{/*
Effective partition counts. An unset value falls back to the application default (64).
*/}}
{{- define "observer.processor.partitions" -}}
{{- $nats := .Values.distributed.processor.nats | default dict -}}
{{- if kindIs "invalid" $nats.partitions -}}64{{- else -}}{{- int $nats.partitions -}}{{- end -}}
{{- end }}

{{- define "observer.ingestion.partitions" -}}
{{- $nats := .Values.distributed.ingestion.nats | default dict -}}
{{- if kindIs "invalid" $nats.partitions -}}64{{- else -}}{{- int $nats.partitions -}}{{- end -}}
{{- end }}

{{/*
Renders "true" while the processor also drains the legacy (pre-partition) consumer.
An unset value falls back to the chart default (true).
*/}}
{{- define "observer.processor.legacyDrain" -}}
{{- $nats := .Values.distributed.processor.nats | default dict -}}
{{- if or (kindIs "invalid" $nats.legacyDrain) $nats.legacyDrain -}}true{{- end -}}
{{- end }}

{{/*
Processor terminationGracePeriodSeconds: the explicit override, otherwise the drain
timeout (PROCESSOR_SHUTDOWN_TIMEOUT) in seconds plus 15 seconds for connection teardown.
*/}}
{{- define "observer.processor.terminationGracePeriodSeconds" -}}
{{- $processor := .Values.distributed.processor -}}
{{- if $processor.terminationGracePeriodSeconds -}}
{{- int $processor.terminationGracePeriodSeconds -}}
{{- else -}}
{{- add (int (include "observer.durationSeconds" ($processor.shutdownTimeout | default "25s"))) 15 -}}
{{- end -}}
{{- end }}

{{/*
Pod annotations for a workload: the global podAnnotations plus, when enabled, the
prometheus.io/* scrape annotations. User-supplied podAnnotations win over the generated
keys, and every key is rendered exactly once.
Takes: root (chart context) and metrics (the workload's metrics values).
*/}}
{{- define "observer.podAnnotations" -}}
{{- $annotations := deepCopy (.root.Values.podAnnotations | default dict) -}}
{{- $metrics := .metrics | default dict -}}
{{- if $metrics.scrapeAnnotations -}}
{{- $scrape := dict "prometheus.io/scrape" "true" "prometheus.io/port" (include "observer.metricsPort" (dict "metrics" $metrics)) "prometheus.io/path" "/metrics" -}}
{{- $annotations = merge $annotations $scrape -}}
{{- end -}}
{{- if $annotations -}}
{{- toYaml $annotations -}}
{{- end -}}
{{- end }}

{{/*
Render env entries derived from chart values.
Takes: items (a list of [name, value, "int"|"str"]), env and extraEnv (the user env maps).
An entry is skipped when its value is unset or empty (0 and false are rendered) or when the
user already sets the variable in env or extraEnv: the user entry wins and a name is never
rendered twice. Integer values are converted so large numbers never render as 1e+06.
The output has no leading or trailing newline.
*/}}
{{- define "observer.renderTuningEnv" -}}
{{- $env := .env | default dict -}}
{{- $extraEnv := .extraEnv | default dict -}}
{{- range $item := .items -}}
{{- $name := index $item 0 -}}
{{- $raw := index $item 1 -}}
{{- if and (not (kindIs "invalid" $raw)) (ne (toString $raw) "") (not (hasKey $env $name)) (not (hasKey $extraEnv $name)) }}
- name: {{ $name }}
  {{- if eq (index $item 2) "int" }}
  value: {{ int64 $raw | quote }}
  {{- else }}
  value: {{ $raw | quote }}
  {{- end }}
{{- end }}
{{- end }}
{{- end }}

{{/*
Processor tuning environment (see distributed.processor in values.yaml).
*/}}
{{- define "observer.processor.tuningEnv" -}}
{{- $processor := .Values.distributed.processor -}}
{{- $nats := $processor.nats | default dict -}}
{{- $postgres := $processor.postgres | default dict -}}
{{- $mongodb := $processor.mongodb | default dict -}}
{{- $otlp := $processor.otlp | default dict -}}
{{- $items := list
  (list "NATS_PARTITIONS" $nats.partitions "int")
  (list "PROCESSOR_WORKERS" $processor.workers "int")
  (list "NATS_ACK_WAIT" $nats.ackWait "str")
  (list "NATS_NAK_SCHEDULE" $nats.nakSchedule "str")
  (list "NATS_LEGACY_DRAIN" $nats.legacyDrain "str")
  (list "PROCESSOR_SHUTDOWN_TIMEOUT" $processor.shutdownTimeout "str")
  (list "STATS_DEBOUNCE" $processor.statsDebounce "str")
  (list "RUN_END_BARRIER_TIMEOUT" $processor.runEndBarrierTimeout "str")
  (list "HEAVY_FLUSH_CONCURRENCY" $processor.heavyFlushConcurrency "int")
  (list "POSTGRES_MAX_OPEN_CONNS" $postgres.maxOpenConns "int")
  (list "POSTGRES_MAX_IDLE_CONNS" $postgres.maxIdleConns "int")
  (list "POSTGRES_CONN_MAX_LIFETIME" $postgres.connMaxLifetime "str")
  (list "MONGODB_MAX_POOL_SIZE" $mongodb.maxPoolSize "int")
  (list "MONGODB_MIN_POOL_SIZE" $mongodb.minPoolSize "int")
  (list "MONGO_STEP_BUFFER_TTL" $mongodb.stepBufferTTL "str")
  (list "METRICS_PORT" (include "observer.metricsPort" $processor) "int")
  (list "OTEL_EXPORTER_OTLP_ENDPOINT" $otlp.endpoint "str")
-}}
{{- include "observer.renderTuningEnv" (dict "items" $items "env" $processor.env "extraEnv" .Values.extraEnv) -}}
{{- end }}

{{/*
Ingestion tuning environment (see distributed.ingestion in values.yaml).
*/}}
{{- define "observer.ingestion.tuningEnv" -}}
{{- $ingestion := .Values.distributed.ingestion -}}
{{- $nats := $ingestion.nats | default dict -}}
{{- $otlp := $ingestion.otlp | default dict -}}
{{- $items := list
  (list "NATS_PARTITIONS" $nats.partitions "int")
  (list "METRICS_PORT" (include "observer.metricsPort" $ingestion) "int")
  (list "OTEL_EXPORTER_OTLP_ENDPOINT" $otlp.endpoint "str")
-}}
{{- include "observer.renderTuningEnv" (dict "items" $items "env" $ingestion.env "extraEnv" .Values.extraEnv) -}}
{{- end }}

{{/*
Reject variables the chart derives ports, probes, the grace period and rollout checks
from; they must be set through the structured values.
Takes: path (for the message), env (the user env map) and managed (variable -> value key).
*/}}
{{- define "observer.validateNoManagedTuningEnv" -}}
{{- $path := .path -}}
{{- $env := .env | default dict -}}
{{- range $key, $hint := .managed -}}
{{- if hasKey $env $key -}}
{{- fail (printf "%s.%s is managed by the chart; set %s instead" $path $key $hint) -}}
{{- end -}}
{{- end -}}
{{- end }}

{{/*
Validate tuning, rollout, telemetry and autoscaling values that
values.schema.json cannot express.
*/}}
{{- define "observer.validateTuning" -}}
{{- $processor := .Values.distributed.processor -}}
{{- $ingestion := .Values.distributed.ingestion -}}
{{- $managedProcessor := dict "NATS_PARTITIONS" "distributed.processor.nats.partitions" "NATS_LEGACY_DRAIN" "distributed.processor.nats.legacyDrain" "NATS_SUBJECT_PREFIX" "distributed.ingestion.env.NATS_SUBJECT_PREFIX" "METRICS_PORT" "distributed.processor.metrics.port" "PROCESSOR_SHUTDOWN_TIMEOUT" "distributed.processor.shutdownTimeout" -}}
{{- $managedIngestion := dict "NATS_PARTITIONS" "distributed.ingestion.nats.partitions" "METRICS_PORT" "distributed.ingestion.metrics.port" -}}
{{- $managedGlobal := dict "NATS_PARTITIONS" "distributed.processor.nats.partitions and distributed.ingestion.nats.partitions" "NATS_LEGACY_DRAIN" "distributed.processor.nats.legacyDrain" "METRICS_PORT" "the respective distributed workload's metrics.port" "PROCESSOR_SHUTDOWN_TIMEOUT" "distributed.processor.shutdownTimeout" -}}
{{- include "observer.validateNoManagedTuningEnv" (dict "path" "distributed.processor.env" "env" $processor.env "managed" $managedProcessor) -}}
{{- include "observer.validateNoManagedTuningEnv" (dict "path" "distributed.ingestion.env" "env" $ingestion.env "managed" $managedIngestion) -}}
{{- include "observer.validateNoManagedTuningEnv" (dict "path" "extraEnv" "env" .Values.extraEnv "managed" $managedGlobal) -}}

{{- /* Rollout safety: ingestion may publish to partitions only when the processor consumes them. */ -}}
{{- $processorPartitions := include "observer.processor.partitions" . | int -}}
{{- $ingestionPartitions := include "observer.ingestion.partitions" . | int -}}
{{- if and (ne $ingestionPartitions 0) (ne $ingestionPartitions $processorPartitions) -}}
{{- fail (printf "distributed.ingestion.nats.partitions (%d) must be 0 (legacy subjects) or equal to distributed.processor.nats.partitions (%d); otherwise ingestion publishes to partition subjects the processor does not consume" $ingestionPartitions $processorPartitions) -}}
{{- end -}}
{{- if and (eq $ingestionPartitions 0) (not (include "observer.processor.legacyDrain" .)) -}}
{{- fail "distributed.processor.nats.legacyDrain=false requires distributed.ingestion.nats.partitions > 0; while ingestion publishes to the legacy subjects nothing else consumes them" -}}
{{- end -}}

{{- /* Graceful shutdown: the pod must live at least as long as the drain. */ -}}
{{- $shutdownSeconds := include "observer.durationSeconds" ($processor.shutdownTimeout | default "25s") | int -}}
{{- if lt $shutdownSeconds 1 -}}
{{- fail "distributed.processor.shutdownTimeout must be at least 1s" -}}
{{- end -}}
{{- if and $processor.terminationGracePeriodSeconds (lt (int $processor.terminationGracePeriodSeconds) $shutdownSeconds) -}}
{{- fail (printf "distributed.processor.terminationGracePeriodSeconds (%d) must be at least distributed.processor.shutdownTimeout (%d seconds); the derived default is the shutdown timeout plus 15 seconds" (int $processor.terminationGracePeriodSeconds) $shutdownSeconds) -}}
{{- end -}}

{{- /* Connection pools. */ -}}
{{- $postgres := $processor.postgres | default dict -}}
{{- if and (not (kindIs "invalid" $postgres.maxIdleConns)) (not (kindIs "invalid" $postgres.maxOpenConns)) (gt (int $postgres.maxIdleConns) (int $postgres.maxOpenConns)) -}}
{{- fail (printf "distributed.processor.postgres.maxIdleConns (%d) must not exceed distributed.processor.postgres.maxOpenConns (%d)" (int $postgres.maxIdleConns) (int $postgres.maxOpenConns)) -}}
{{- end -}}
{{- $mongodb := $processor.mongodb | default dict -}}
{{- if and (not (kindIs "invalid" $mongodb.minPoolSize)) (not (kindIs "invalid" $mongodb.maxPoolSize)) (gt (int $mongodb.minPoolSize) (int $mongodb.maxPoolSize)) -}}
{{- fail (printf "distributed.processor.mongodb.minPoolSize (%d) must not exceed distributed.processor.mongodb.maxPoolSize (%d)" (int $mongodb.minPoolSize) (int $mongodb.maxPoolSize)) -}}
{{- end -}}

{{- /* Telemetry: the ingestion metrics listener must not collide with its other listeners. */ -}}
{{- $ingestionEnv := $ingestion.env | default dict -}}
{{- $grpcPort := 50051 -}}
{{- if hasKey $ingestionEnv "PORT" -}}{{- $grpcPort = int $ingestionEnv.PORT -}}{{- end -}}
{{- $healthPort := 8081 -}}
{{- if hasKey $ingestionEnv "HEALTH_PORT" -}}{{- $healthPort = int $ingestionEnv.HEALTH_PORT -}}{{- end -}}
{{- $ingestionMetricsPort := include "observer.metricsPort" $ingestion | int -}}
{{- if or (eq $ingestionMetricsPort $grpcPort) (eq $ingestionMetricsPort $healthPort) -}}
{{- fail (printf "distributed.ingestion.metrics.port (%d) collides with the ingestion gRPC port (%d, env PORT) or health port (%d, env HEALTH_PORT)" $ingestionMetricsPort $grpcPort $healthPort) -}}
{{- end -}}
{{- range $name := list "processor" "ingestion" "query" -}}
{{- $workload := index $.Values.distributed $name -}}
{{- if and (include "observer.serviceMonitorEnabled" $workload) (not (include "observer.metricsServiceEnabled" $workload)) -}}
{{- fail (printf "distributed.%s.metrics.serviceMonitor.enabled=true requires distributed.%s.metrics.service.enabled=true" $name $name) -}}
{{- end -}}
{{- end -}}

{{- /* Optional KEDA autoscaling (replaces the processor HPA). */ -}}
{{- if include "observer.processor.kedaEnabled" . -}}
{{- $keda := $processor.keda -}}
{{- if not (($keda.prometheus | default dict).serverAddress) -}}
{{- fail "distributed.processor.keda.prometheus.serverAddress is required when distributed.processor.keda.enabled=true" -}}
{{- end -}}
{{- if gt (int $keda.minReplicas) (int $keda.maxReplicas) -}}
{{- fail (printf "distributed.processor.keda.minReplicas (%d) must not exceed distributed.processor.keda.maxReplicas (%d)" (int $keda.minReplicas) (int $keda.maxReplicas)) -}}
{{- end -}}
{{- end -}}
{{- end }}

{{/* Query DNS name shared by the API and the HTTP Service. */}}
{{- define "observer.query.name" -}}
{{- printf "%s-query" (include "observer.fullname" . | trunc 57 | trimSuffix "-") -}}
{{- end }}

{{- define "observer.validateQuery" -}}
{{- $query := .Values.distributed.query -}}
{{- $managed := dict
  "PORT" "distributed.query.service.port"
  "METRICS_PORT" "distributed.query.metrics.port"
  "QUERY_MAX_IN_FLIGHT" "distributed.query.maxInFlight"
  "POSTGRES_MAX_OPEN_CONNS" "distributed.query.postgres.maxOpenConns"
  "POSTGRES_MAX_IDLE_CONNS" "distributed.query.postgres.maxIdleConns"
  "POSTGRES_CONN_MAX_LIFETIME" "distributed.query.postgres.connMaxLifetime"
  "DATABASE_URL" "distributed.query.postgres.existingSecret, runtime.existingSecret, or canonical PostgreSQL values"
  "QUERY_BIND_HOST" "the chart's ClusterIP Service"
-}}
{{- include "observer.validateNoManagedConnectionEnv" (dict "path" "distributed.query.env" "env" $query.env) -}}
{{- include "observer.validateNoManagedTuningEnv" (dict "path" "distributed.query.env" "env" $query.env "managed" $managed) -}}
{{- range $path, $env := dict "distributed.api.env" .Values.distributed.api.env "extraEnv" .Values.extraEnv -}}
{{- if hasKey ($env | default dict) "QUERY_BACKEND_URL" -}}
{{- fail (printf "%s.QUERY_BACKEND_URL is managed by the chart and points to the private Query Service" $path) -}}
{{- end -}}
{{- end -}}
{{- if eq (int $query.service.port) (include "observer.metricsPort" $query | int) -}}
{{- fail "distributed.query.service.port must differ from distributed.query.metrics.port" -}}
{{- end -}}
{{- if gt (int $query.postgres.maxIdleConns) (int $query.postgres.maxOpenConns) -}}
{{- fail "distributed.query.postgres.maxIdleConns must not exceed distributed.query.postgres.maxOpenConns" -}}
{{- end -}}
{{- end }}

{{/*
Validate external dependencies are configured when embedded services are disabled.
*/}}
{{- define "observer.validateExternalDependencies" -}}
{{- if not .Values.postgresql.enabled -}}
{{- if not .Values.postgres.host -}}
{{- fail "postgresql.enabled=false requires postgres.host to be set" -}}
{{- end -}}
{{- end -}}
{{- if not .Values.mongodb.enabled -}}
{{- if not .Values.externalDatabase.host -}}
{{- fail "mongodb.enabled=false requires externalDatabase.host to be set" -}}
{{- end -}}
{{- end -}}
{{- if not .Values.nats.enabled -}}
{{- if not .Values.externalNats.url -}}
{{- fail "nats.enabled=false requires externalNats.url to be set" -}}
{{- end -}}
{{- end -}}
{{- end }}

{{/*
Validate distributed-mode configuration before rendering resources.
*/}}
{{- define "observer.validateDistributedConfig" -}}
{{- if and (eq .Values.mode "distributed") .Values.distributed.enabled -}}
{{- include "observer.validateExternalDependencies" . -}}
{{- if and .Values.mongodb.enabled (not .Values.runtime.existingSecret) (ne (len (.Values.mongodb.auth.usernames | default list)) 1) -}}
{{- fail "mongodb.auth.usernames must contain exactly one user when embedded MongoDB credentials are chart-managed" -}}
{{- end -}}
{{- if not .Values.distributed.ingestion.auth.existingSecret -}}
{{- fail "distributed.ingestion.auth.existingSecret must reference a Secret containing INGESTION_AUTH_KEY" -}}
{{- end -}}
{{- include "observer.validateNoManagedConnectionEnv" (dict "path" "distributed.ingestion.env" "env" (.Values.distributed.ingestion.env | default dict)) -}}
{{- include "observer.validateNoManagedIngestionAuthEnv" (dict "path" "distributed.ingestion.env" "env" (.Values.distributed.ingestion.env | default dict)) -}}
{{- include "observer.validateNoManagedConnectionEnv" (dict "path" "distributed.api.env" "env" (.Values.distributed.api.env | default dict)) -}}
{{- include "observer.validateNoManagedConnectionEnv" (dict "path" "distributed.processor.env" "env" (.Values.distributed.processor.env | default dict)) -}}
{{- include "observer.validateNoManagedConnectionEnv" (dict "path" "extraEnv" "env" (.Values.extraEnv | default dict)) -}}
{{- include "observer.validateNoManagedIngestionAuthEnv" (dict "path" "extraEnv" "env" (.Values.extraEnv | default dict)) -}}
{{- include "observer.validateNatsReadiness" . -}}
{{- include "observer.validateTuning" . -}}
{{- include "observer.validateQuery" . -}}
{{- end -}}
{{- end }}

{{/*
Render workload env entries while skipping chart-managed keys.
*/}}
{{- define "observer.renderFilteredEnv" -}}
{{- $env := .env | default dict -}}
{{- $excluded := .excluded | default list -}}
{{- range $key, $value := $env }}
{{- if not (has $key $excluded) }}
- name: {{ $key }}
  value: {{ $value | quote }}
{{- end }}
{{- end }}
{{- end }}

{{/*
Distributed runtime NATS URL.
Source-of-truth comes from canonical chart values only.
*/}}
{{- define "observer.runtime.natsUrl" -}}
{{- include "observer.nats.url" . -}}
{{- end }}

{{/*
Distributed runtime PostgreSQL DSN.
Source-of-truth comes from canonical chart values only.
*/}}
{{- define "observer.runtime.postgresDsn" -}}
{{- include "observer.postgres.dsn" . -}}
{{- end }}

{{/*
Distributed runtime MongoDB URI.
Source-of-truth comes from canonical chart values only.
*/}}
{{- define "observer.runtime.mongodbUri" -}}
{{- include "observer.database.url" . -}}
{{- end }}

{{/*
Database connection string (MongoDB URI)
*/}}
{{- define "observer.database.url" -}}
{{- if .Values.mongodb.enabled }}
{{- $user := index .Values.mongodb.auth.usernames 0 | default "observer" | urlquery | replace "+" "%20" }}
{{- $password := index .Values.mongodb.auth.passwords 0 | default "" | urlquery | replace "+" "%20" }}
{{- $database := index .Values.mongodb.auth.databases 0 | default "observer" | urlquery | replace "+" "%20" }}
{{- printf "mongodb://%s:%s@%s-mongodb:27017/%s?authSource=%s" $user $password (include "observer.fullname" .) $database $database }}
{{- else }}
{{- $host := required "externalDatabase.host is required when mongodb.enabled=false" .Values.externalDatabase.host }}
{{- $authSource := .Values.externalDatabase.authSource | default "admin" }}
{{- printf "mongodb://%s:%s@%s:%d/%s?authSource=%s" (.Values.externalDatabase.username | urlquery | replace "+" "%20") (.Values.externalDatabase.password | urlquery | replace "+" "%20") $host (int .Values.externalDatabase.port) (.Values.externalDatabase.database | urlquery | replace "+" "%20") ($authSource | urlquery | replace "+" "%20") }}
{{- end }}
{{- end }}

{{/*
NATS connection URL
*/}}
{{- define "observer.nats.url" -}}
{{- if .Values.nats.enabled }}
{{- printf "nats://%s:%s" (include "observer.nats.serviceName" .) (include "observer.nats.servicePort" (dict "root" . "protocol" "nats")) }}
{{- else }}
{{- required "externalNats.url is required when nats.enabled=false" .Values.externalNats.url }}
{{- end }}
{{- end }}

{{- define "observer.nats.serviceName" -}}
{{- $nats := .Subcharts.nats -}}
{{- include "nats.defaultValues" $nats -}}
{{- $nats.Values.service.name -}}
{{- end }}

{{- define "observer.nats.servicePort" -}}
{{- $nats := .root.Subcharts.nats -}}
{{- include "nats.defaultValues" $nats -}}
{{- (index $nats.Values.service.ports .protocol).port | default ((index $nats.Values.config .protocol).port) -}}
{{- end }}

{{- define "observer.natsReadiness.enabled" -}}
{{- if and .Values.distributed.natsReadiness.enabled (or .Values.distributed.natsReadiness.healthUrl (and .Values.nats.enabled (not .Values.runtime.existingSecret))) -}}
true
{{- end -}}
{{- end }}

{{- define "observer.natsReadiness.healthUrl" -}}
{{- if .Values.distributed.natsReadiness.healthUrl -}}
{{- .Values.distributed.natsReadiness.healthUrl -}}
{{- else -}}
{{- printf "http://%s:%s/healthz?js-server-only=true" (include "observer.nats.serviceName" .) (include "observer.nats.servicePort" (dict "root" . "protocol" "monitor")) -}}
{{- end -}}
{{- end }}

{{- define "observer.validateNatsReadiness" -}}
{{- if include "observer.natsReadiness.enabled" . -}}
{{- if not .Values.distributed.natsReadiness.healthUrl -}}
{{- if not (and .Values.nats.config.jetstream.enabled .Values.nats.config.monitor.enabled .Values.nats.service.enabled .Values.nats.service.ports.monitor.enabled) -}}
{{- fail "automatic NATS readiness requires JetStream, monitoring, and the monitoring Service port to be enabled; set distributed.natsReadiness.healthUrl or disable readiness gating" -}}
{{- end -}}
{{- if .Values.nats.config.monitor.tls.enabled -}}
{{- fail "automatic NATS readiness does not support monitoring TLS; set distributed.natsReadiness.healthUrl or disable readiness gating" -}}
{{- end -}}
{{- end -}}
{{- $stream := .Values.extraEnv.NATS_STREAM | default (.Values.distributed.ingestion.env.NATS_STREAM | default "tests_events") | toString -}}
{{- range $component := list "api" "processor" -}}
{{- $consumerStream := $.Values.extraEnv.NATS_STREAM | default ((index $.Values.distributed $component).env.NATS_STREAM | default "tests_events") | toString -}}
{{- if ne $consumerStream $stream -}}
{{- fail (printf "NATS readiness gating requires distributed.%s.env.NATS_STREAM to match ingestion's stream" $component) -}}
{{- end -}}
{{- end -}}
{{- end -}}
{{- end }}

{{- define "observer.waitForNats" -}}
- name: wait-for-nats
  image: {{ .Values.distributed.natsReadiness.image | quote }}
  imagePullPolicy: IfNotPresent
  securityContext:
    allowPrivilegeEscalation: false
    capabilities:
      drop: [ALL]
    runAsNonRoot: true
    runAsUser: 65534
  resources:
    requests:
      cpu: 10m
      memory: 16Mi
    limits:
      cpu: 100m
      memory: 32Mi
  env:
  - name: NATS_HEALTH_URL
    value: {{ include "observer.natsReadiness.healthUrl" . | quote }}
  - name: NATS_JETSTREAM_URL
    {{- if .Values.distributed.natsReadiness.healthUrl }}
    value: ""
    {{- else }}
    value: {{ printf "http://%s:%s/jsz" (include "observer.nats.serviceName" .) (include "observer.nats.servicePort" (dict "root" . "protocol" "monitor")) | quote }}
    {{- end }}
  command:
  - /bin/sh
  - -c
  - |
    set -eu
    healthy() {
      status=$(curl --silent --output /dev/null --write-out '%{http_code}' --connect-timeout 2 --max-time 5 "$1") && [ "$status" = "200" ]
    }
    jetstream_enabled() {
      [ -z "$NATS_JETSTREAM_URL" ] && return 0
      body=$(curl --silent --fail --connect-timeout 2 --max-time 5 "$NATS_JETSTREAM_URL") &&
        printf '%s' "$body" | jq -e 'type == "object" and has("server_id") and has("config") and .disabled != true' > /dev/null
    }
    until healthy "$NATS_HEALTH_URL" && jetstream_enabled; do
      echo "Waiting for NATS JetStream readiness..."
      sleep 2
    done
    echo "NATS JetStream is ready"
{{- end }}

{{- define "observer.waitForIngestion" -}}
- name: wait-for-ingestion
  image: docker.io/busybox:1.36
  imagePullPolicy: IfNotPresent
  securityContext:
    allowPrivilegeEscalation: false
    capabilities:
      drop: [ALL]
    runAsNonRoot: true
    runAsUser: 65534
  resources:
    requests:
      cpu: 10m
      memory: 16Mi
    limits:
      cpu: 100m
      memory: 32Mi
  command:
  - /bin/sh
  - -c
  - |
    set -eu
    until nc -z -w 2 {{ include "observer.fullname" . }}-ingestion {{ .Values.distributed.ingestion.service.port }}; do
      echo "Waiting for ready ingestion and its event stream..."
      sleep 2
    done
    echo "Ingestion is ready"
{{- end }}

{{/*
PostgreSQL Host
*/}}
{{- define "observer.postgres.host" -}}
{{- if .Values.postgresql.enabled -}}
{{- printf "%s-postgresql" (include "observer.fullname" .) -}}
{{- else -}}
{{- required "postgres.host is required when postgresql.enabled=false" .Values.postgres.host -}}
{{- end -}}
{{- end }}

{{/*
PostgreSQL Port
*/}}
{{- define "observer.postgres.port" -}}
{{- if .Values.postgresql.enabled -}}
{{- .Values.postgresql.primary.service.ports.postgresql | default 5432 -}}
{{- else -}}
{{- .Values.postgres.port | default 5432 -}}
{{- end -}}
{{- end }}

{{/*
PostgreSQL User
*/}}
{{- define "observer.postgres.user" -}}
{{- if .Values.postgresql.enabled -}}
{{- .Values.postgresql.auth.username | default "observer" -}}
{{- else -}}
{{- .Values.postgres.username | default "observer" -}}
{{- end -}}
{{- end }}

{{/*
PostgreSQL Password
*/}}
{{- define "observer.postgres.password" -}}
{{- if .Values.postgresql.enabled -}}
{{- .Values.postgresql.auth.password | default "" -}}
{{- else -}}
{{- .Values.postgres.password | default "" -}}
{{- end -}}
{{- end }}

{{/*
PostgreSQL Database
*/}}
{{- define "observer.postgres.db" -}}
{{- if .Values.postgresql.enabled -}}
{{- .Values.postgresql.auth.database | default "observer" -}}
{{- else -}}
{{- .Values.postgres.database | default "observer" -}}
{{- end -}}
{{- end }}

{{/*
PostgreSQL DSN
*/}}
{{- define "observer.postgres.dsn" -}}
{{- $host := include "observer.postgres.host" . -}}
{{- $port := include "observer.postgres.port" . -}}
{{- $username := include "observer.postgres.user" . -}}
{{- $password := include "observer.postgres.password" . -}}
{{- $database := include "observer.postgres.db" . -}}
{{- $sslmode := .Values.postgres.sslmode | default "disable" -}}
{{- if .Values.postgresql.enabled -}}
{{- $sslmode = "disable" -}}
{{- end -}}
{{- printf "postgres://%s:%s@%s:%v/%s?sslmode=%s" ($username | urlquery | replace "+" "%20") ($password | urlquery | replace "+" "%20") $host $port ($database | urlquery | replace "+" "%20") $sslmode -}}
{{- end }}

{{/*
Embedded dependency DSNs use passwords generated and stored by the dependency charts.
Kubernetes expands the referenced password variables when it builds the container env.
*/}}
{{- define "observer.embeddedPostgresDsn" -}}
{{- $host := include "observer.postgres.host" . -}}
{{- $port := include "observer.postgres.port" . -}}
{{- $username := include "observer.postgres.user" . -}}
{{- $database := include "observer.postgres.db" . -}}
{{- printf "postgres://%s:$(POSTGRES_PASSWORD)@%s:%v/%s?sslmode=disable" ($username | urlquery) $host $port ($database | urlquery) -}}
{{- end }}

{{- define "observer.embeddedMongoDbUri" -}}
{{- $database := index .Values.mongodb.auth.databases 0 | default "observer" -}}
{{- printf "mongodb://root:$(MONGODB_ROOT_PASSWORD)@%s-mongodb:27017/%s?authSource=admin" (include "observer.fullname" .) $database -}}
{{- end }}
