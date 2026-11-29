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
