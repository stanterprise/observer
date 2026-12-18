# Observer Helm Chart

This Helm chart deploys the Observer test observability system on Kubernetes. The chart defaults to distributed mode.

Shipped presets:

- `values-production.yaml`: distributed example with larger resource and HPA settings, embedded dependencies, and no chart-managed exposure resources
- `values-aio.yaml`: all-in-one evaluation preset that disables the PostgreSQL, MongoDB, and NATS subcharts
- `values-aio-gateway.yaml`: legacy AIO compatibility preset retained for existing automation names; the chart itself no longer renders Gateway API resources

## Current Contract

### Chart-Owned Responsibilities

- Deployment and runtime configuration for Observer services (ingestion, processor, API, Query, web).
- Kubernetes Services exposing stable ports and protocols.
- PostgreSQL migrations through a dedicated Helm hook job (when `postgres.migration.enabled=true`).
- Health probes, resource requests/limits, and security contexts.
- Image selection and tag management.

### Operator-Owned Responsibilities

- Ingress routing, TLS certificates, and DNS (see platform exposure task packet).
- Private CA distribution and trust.
- External Secret providers (ExternalSecret, SOPS, or vault).
- Kubernetes network policies and cluster-level security.

### Key Features

**Deployment Modes:**

- Distributed mode is the primary install path.
- AIO is intended for development and evaluation only.
- Both modes support embedded or external PostgreSQL, MongoDB, and NATS.

**Connection Management:**

- Distributed workloads consume connection strings from Kubernetes Secrets.
- Set `runtime.existingSecret` to reuse a pre-created Secret containing `NATS_URL`, `POSTGRES_DSN`, and `MONGODB_URI`.
- If `runtime.existingSecret` is empty, the chart renders a generated Secret for non-production installs.
- Distributed ingestion requires `distributed.ingestion.auth.existingSecret` to reference an operator-managed Secret containing `INGESTION_AUTH_KEY` (at least 32 bytes). Do not put the key in Helm values, `extraEnv`, or release metadata.
- Ingestion uses one shared bearer key per deployment. This authenticates possession only; it does not identify individual reporters or authorize project/run ownership. Do not treat it as satisfying the public-ingestion gate until machine project authorization is implemented or an authorized exception is recorded.
- AIO/local mode does not use or generate an ingestion key.
- `distributed.ingestion.env`, `distributed.api.env`, `distributed.processor.env`, and `distributed.query.env` must not set `NATS_URL`, `POSTGRES_DSN`, or `MONGODB_URI`; the chart rejects those keys at validation time.

**External Dependencies:**

- When disabling an embedded dependency, the external endpoint is required: set `postgres.host` when `postgresql.enabled=false`, etc.
- The chart validates missing external endpoints and fails with a clear error message.
- The bundled Bitnami legacy PostgreSQL image is pinned to `17.6.0-debian-12-r4` and supports linux/amd64 and linux/arm64.
- The bundled Bitnami legacy MongoDB image is pinned to `8.0.4-debian-12-r0` and currently supports linux/amd64 only; ARM64 installations must use an external MongoDB endpoint until an ARM64-compatible image is validated.

**Image Management:**

- `image.tag` defaults directly to the chart `appVersion` when empty. `appVersion` must always be the exact published Docker image tag, including any `v` prefix.
- Stable release metadata may therefore use `appVersion: "v0.8.3"` with chart version `0.8.3`; prerelease and branch packages use the exact tags actually published for those builds.
- Branch packages use the immutable Docker-published `sha-<seven-character-commit>` tag as `appVersion`; commit-suffixed chart versions are package identifiers, not image tags.
- `image.pullPolicy` auto-detects `Always` for mutable tags (`latest`, `main`, `develop`) and `IfNotPresent` for immutable tags.
- For production installs, pin `image.tag` to an immutable tag or digest.

**Storage and Private Endpoints:**

- S3 configuration is supplied through a Secret: set `storage.s3.existingSecret` to the name of a Secret containing `STORAGE_DRIVER`, `STORAGE_S3_*`, and other storage environment variables.
- Custom CA certificates are supplied through a Secret: set `customCA.existingSecret` to mount a CA certificate in distributed API and processor pods. `AWS_CA_BUNDLE` is set to the mounted `ca.crt` path unless overridden in the workload env or `extraEnv`.

**Extension Points:**

- Use `extraEnv` to add environment variables to all workload containers.
- Use `extraEnvFrom` to add ConfigMap or Secret references to all workload containers.
- Use `extraVolumes` and `extraVolumeMounts` to add volumes to all workload pods.

**Password Defaults:**

- The chart no longer ships with reusable password defaults in public values.
- For embedded dependencies, the bundled dependency charts generate random credentials and Observer workloads consume those dependency Secrets directly.
- For external dependencies, use `runtime.existingSecret` or external Secret-backed values; reusable credentials are never supplied by chart defaults.

**Exposure and Networking:**

- The chart does not render Ingress, Gateway API, or Certificate resources.
- Downstream infrastructure or deployment bundles provide ingress routing, DNS, and TLS.
- The chart exposes stable Services on documented ports for downstream use.

## Prerequisites

- Kubernetes 1.23+
- Helm 3.8+
- PV provisioner support in the underlying infrastructure for persisted dependencies or AIO state

## Artifact Locations

- OCI Registry: `oci://ghcr.io/stanterprise/observer/charts/observer`
- GitHub Pages Helm repository: `https://stanterprise.github.io/observer/`
- Source checkout: `charts/observer/`

## Versioning Policy

- Tagged releases publish clean semantic chart versions such as `0.7.0-beta` or `0.7.0`.
- Manual testing publishes internal prerelease artifacts in the form `<chart-version>-<sha7>`.

## Installation

### From Source

```bash
cd charts/observer
helm dependency update
cd ../..

helm install observer ./charts/observer
```

### From OCI Registry

```bash
helm install observer oci://ghcr.io/stanterprise/observer/charts/observer --version <chart-version>
```

### From GitHub Pages Repository

If the release you want has been published to the Helm repository:

```bash
helm repo add observer https://stanterprise.github.io/observer/
helm repo update
helm install observer observer/observer --version <chart-version>
```

## Deployment Modes

### Distributed Mode

Distributed mode is the default. It deploys separate ingestion, processor, API, Query, and web workloads, and it can run with embedded or external PostgreSQL, MongoDB, and NATS. Query is mandatory in distributed mode. The API forwards search and filter requests to Query over its private Service; clients continue to call the API.

```bash
helm install observer ./charts/observer \
  --set distributed.ingestion.auth.existingSecret=observer-ingestion-auth
```

Create `observer-ingestion-auth` through the organization's approved secret
manager before installation. It must contain a high-entropy
`INGESTION_AUTH_KEY`; the chart intentionally fails to render when no auth
Secret is configured. Reporters send it as gRPC metadata:
`authorization: Bearer <key>`. Use the TLS-protected public gateway for every
request. Share this deployment-wide key only with trusted reporters; rotation
requires updating the Secret and coordinating reporter configuration.

When `postgres.migration.enabled=true`, install and upgrade runs include a dedicated migration hook job. Query needs the migrated PostgreSQL schema but never runs migrations itself. See [migration ordering](#upgrading) before using Helm wait flags.

### Dependency Startup Readiness

Helm and Kubernetes do not guarantee dependency-ready Pod scheduling order.
For bundled NATS without `runtime.existingSecret`, distributed workloads use
init containers by default:

1. Ingestion, API, and processor wait for NATS's JetStream server health check
   and verify JetStream is available via `/jsz`.
2. API and processor additionally wait for the ready ingestion Service.
   Ingestion initializes the event stream before it becomes ready, avoiding
   consumers starting before that stream exists.
3. Processor retains its existing PostgreSQL wait.

Pods may be scheduled concurrently, but application containers remain in `Init`
until these checks pass. Each request has a timeout; failed checks log a waiting
message and retry without restarting the init container. This is not a guarantee
against database, schema, authentication, or later dependency failures.

The bundled NATS ClusterIP Service exposes its monitoring port (8222 by default).
Allow workload-to-NATS monitoring traffic and API/processor-to-ingestion traffic
in operator-managed NetworkPolicies. Keep monitoring private; it is not an
authenticated public API. Automatic gating requires enabled JetStream,
monitoring, and the monitoring Service port.

With external NATS or `runtime.existingSecret`, automatic gating is skipped:
the Secret may point to a different broker. To opt in, provide the matching
JetStream health endpoint:

```yaml
distributed:
  natsReadiness:
    enabled: true
    healthUrl: "https://nats-monitor.example.internal/healthz?js-server-only=true"
```

The explicit endpoint must return HTTP 200 only when JetStream is ready; unlike
automatic bundled checks, it is not supplemented with a `/jsz` request.
Do not use `js-enabled-only=true`, which skips JetStream server-readiness checks.
HTTPS verifies
certificates using the init image's trust store; private CAs require a suitably
configured image via `distributed.natsReadiness.image` (providing `/bin/sh`,
`curl`, and `jq`). Do not embed credentials
in this URL. Monitoring TLS requires an explicit URL rather than automatic
HTTP endpoint discovery. Application startup retries for external brokers
remain outside this feature.

All three services must use the ingestion-created `NATS_STREAM`. The chart
rejects visible stream-name mismatches while gating is enabled. Operators must
also keep overrides from `extraEnvFrom` consistent; Helm cannot inspect those
Secret/ConfigMap contents. Disable both NATS and ingestion gates with
`distributed.natsReadiness.enabled=false` if streams are provisioned separately
or the deployment cannot use this dependency chain.

Use Helm waiting to report deployment readiness, not to order scheduling. Use
the following only when the schema is already in place or the migration runs
before workloads are created (see [Upgrading](#upgrading)):

```bash
helm upgrade --install observer ./charts/observer \
  --set distributed.ingestion.auth.existingSecret=observer-ingestion-auth \
  --wait --timeout 10m
```

On timeout, Helm reports failure but resources may continue waiting unless
rollback/cleanup options are used. For stuck Pods, inspect init-container logs
(`kubectl logs <pod> -c wait-for-nats` or `-c wait-for-ingestion`) and check NATS
health, ingestion readiness, DNS, image pulls, and NetworkPolicies. No new
Kubernetes API permissions are needed.

### AIO Mode

AIO mode runs Observer in a single container for development and evaluation.
It intentionally runs in keyless local mode; do not expose it as a production
public ingestion service.

From source, use the shipped preset:

```bash
helm install observer ./charts/observer -f ./charts/observer/values-aio.yaml
```

Or set the equivalent values explicitly:

```bash
helm install observer ./charts/observer \
  --set mode=aio \
  --set aio.enabled=true \
  --set distributed.enabled=false \
  --set postgresql.enabled=false \
  --set mongodb.enabled=false \
  --set nats.enabled=false
```

### Legacy AIO Compatibility Preset

The `values-aio-gateway.yaml` file is retained for compatibility with existing automation names, but it no longer renders Gateway API resources:

```bash
helm install observer ./charts/observer -f ./charts/observer/values-aio-gateway.yaml
```

## Key Values

| Key                                  | Purpose                                                                      | Default       |
| ------------------------------------ | ---------------------------------------------------------------------------- | ------------- |
| `mode`                               | Deployment mode                                                              | `distributed` |
| `image.tag`                          | Image tag override. Empty means the chart `appVersion`.                      | `""`          |
| `image.pullPolicy`                   | Pull policy override. Empty means auto-detect based on the effective tag.    | auto          |
| `postgresql.enabled`                 | Deploy embedded PostgreSQL                                                   | `true`        |
| `postgres.host`                      | External PostgreSQL host when `postgresql.enabled=false` in distributed mode | `""`          |
| `mongodb.enabled`                    | Deploy embedded MongoDB                                                      | `true`        |
| `externalDatabase.host`              | External MongoDB host when `mongodb.enabled=false` in distributed mode       | `""`          |
| `nats.enabled`                       | Deploy embedded NATS                                                         | `true`        |
| `nats.config.merge.max_payload`      | Maximum message payload in bytes for bundled distributed NATS                | `50331648` (48 MiB) |
| `externalNats.url`                   | External NATS URL when `nats.enabled=false` in distributed mode              | `""`          |
| `distributed.natsReadiness.enabled`  | Enable NATS/ingestion startup gates when the endpoint is known               | `true`        |
| `distributed.natsReadiness.healthUrl` | Explicit JetStream health URL for external or Secret-provided NATS          | `""`          |
| `distributed.natsReadiness.image`    | Image with curl/jq for the NATS health-check init container                   | `docker.io/natsio/nats-box:0.17.0` |
| `runtime.existingSecret`             | Existing Secret with `NATS_URL`, `POSTGRES_DSN`, and `MONGODB_URI`           | `""`          |
| `postgres.migration.enabled`         | Run the dedicated migration hook job in distributed mode                     | `true`        |
| `distributed.ingestion.service.type` | Service type for the distributed gRPC ingestion workload                     | `ClusterIP`   |
| `distributed.api.service.type`       | Service type for the distributed API workload                                | `ClusterIP`   |
| `distributed.query.service.port`    | Private Query HTTP Service and listener port (`PORT`)                        | `8082`        |
| `distributed.query.metrics.port`    | Query telemetry listener (`METRICS_PORT`)                                    | `9090`        |
| `distributed.query.postgres.existingSecret` | Query-only Secret containing `POSTGRES_DSN`                           | `""`          |
| `distributed.query.metricsEngine.existingSecret` | Secret containing `METRICS_POSTGRES_DSN` for the metric result cache role | `""` |
| `distributed.query.metricsEngine.maxInFlight` | Concurrent metric calculations per Query replica (`METRICS_MAX_IN_FLIGHT`) | `2` |
| `distributed.web.service.type`       | Service type for the distributed web workload                                | `ClusterIP`   |
| `distributed.processor.nats.partitions` | NATS partitions the processor consumes (`NATS_PARTITIONS`)                | `64`          |
| `distributed.ingestion.nats.partitions` | NATS partitions ingestion publishes to; `0` publishes to the legacy subjects. Separate from the processor value so upgrades can be done in two steps | `64` |
| `distributed.ingestion.env.NATS_SUBJECT_PREFIX` | Shared NATS subject prefix used by ingestion and processor | `tests.events.v1` |
| `distributed.processor.nats.legacyDrain` | Keep draining the pre-partition consumer (`NATS_LEGACY_DRAIN`) while migrating | `true`    |
| `distributed.processor.workers`      | Concurrent event handlers per processor replica (`PROCESSOR_WORKERS`)        | `8`           |
| `distributed.processor.shutdownTimeout` | Drain time on SIGTERM; `terminationGracePeriodSeconds` is this plus 15s   | `25s`         |
| `distributed.processor.metrics.port` | Port serving `/metrics`, `/healthz` and `/readyz` (`METRICS_PORT`)           | `9090`        |
| `distributed.ingestion.metrics.port` | Port serving `/metrics` on ingestion (`METRICS_PORT`)                        | `9090`        |
| `distributed.*.metrics.serviceMonitor.enabled` | Render a Prometheus Operator `ServiceMonitor` for processor, ingestion, or Query | `false` |
| `distributed.processor.keda.enabled` | Replace the processor HPA with a KEDA `ScaledObject` (queue-depth scaling)   | `false`       |
| `aio.service.type`                   | Service type for the AIO service                                             | `ClusterIP`   |
| `podAnnotations`                     | Additional annotations for workload pods and the migration job               | `{}`          |
| `imagePullSecrets`                   | Image pull secrets applied to workload pods and the migration job            | `[]`          |

For shared or production environments, pin `image.tag` to an immutable image tag.

Every processor and ingestion tuning value, including connection pools, timeouts, metrics, and the partition rollout, is described under [Processor And Ingestion Tuning](#processor-and-ingestion-tuning).

### Query Tuning (`distributed.query.*`)

| Key | Environment | Default | Notes |
| --- | --- | --- | --- |
| `replicaCount` | — | `1` | Size Query independently of the API. |
| `maxInFlight` | `QUERY_MAX_IN_FLIGHT` | `5` | Per-replica request concurrency cap. |
| `postgres.maxOpenConns` | `POSTGRES_MAX_OPEN_CONNS` | `5` | Per replica. Include all Query replicas in the database connection budget. |
| `postgres.maxIdleConns` | `POSTGRES_MAX_IDLE_CONNS` | `2` | Must not exceed `maxOpenConns`. |
| `postgres.connMaxLifetime` | `POSTGRES_CONN_MAX_LIFETIME` | `30m` | `0` disables the lifetime limit. |
| `metricsEngine.existingSecret` | `METRICS_POSTGRES_DSN` | `""` | Needed when the Query DSN is read-only; the role must be able to write `metric_results`. Grants are in the [Query README](../../components/query/README.md#metrics-engine). |
| `metricsEngine.maxInFlight` | `METRICS_MAX_IN_FLIGHT` | `2` | Separate pool of `maxInFlight + 2` connections per replica; include it in the connection budget. Other `METRICS_*` tuning goes in `env`. |

Query starts with requests of 100m CPU and 64Mi memory and limits of 500m CPU
and 256Mi memory. Tune `resources`, replica count, and the per-replica limits
together based on query latency, rejected requests, and database pool usage.

The HTTP and telemetry ports must differ. Configure Query ports and pool
settings under `distributed.query`, not in environment maps. Query does not
inherit `extraEnv` or `extraEnvFrom`, so it does not receive unrelated shared
credentials. Set optional Query-only variables such as
`OTEL_EXPORTER_OTLP_ENDPOINT` in `distributed.query.env`; configure database
credentials through the chart's PostgreSQL settings.

Query uses `/healthz` for startup/liveness and `/readyz` to gate only the Query
Service's endpoints. Both probes use the metrics port. The API retains its own
health probes and does not wait for Query. If Query is unready, API requests
that need it can fail even while the API is healthy. In AIO, Query is managed
inside the image, with no separate Helm objects or port exposure (its internal
metrics port defaults to `9093`).

### NATS Payload Limit

The bundled distributed NATS server accepts messages up to 48 MiB by default.
Override the limit in bytes with `nats.config.merge.max_payload`, for example:

```bash
helm upgrade observer ./charts/observer \
  --set distributed.ingestion.auth.existingSecret=observer-ingestion-auth \
  --set nats.config.merge.max_payload=67108864
```

This value configures only the distributed NATS subchart. External NATS servers
must be configured separately. The AIO image uses the same 48 MiB default from
its bundled [NATS configuration](../../nats-server.conf); changing the AIO
limit requires mounting a replacement configuration. NATS warns that payloads
larger than 8 MiB may affect performance. JetStream stream and storage limits
are independent. The ingestion server's separate gRPC receive limit is 40 MiB
per serialized protobuf message in both deployment modes; the NATS Helm value
does not control it. Protobuf JSON base64-encodes attachment bytes, so a 30 MiB
attachment payload can produce an event near 40 MiB; the 48 MiB NATS limit
leaves room for event metadata and the envelope.

## Processor And Ingestion Tuning

The distributed processor and ingestion workloads are tuned through structured values. The chart renders each value as the environment variable shown in the tables. A value that is unset or empty is not rendered (the application default applies), while `0` and `false` are. In AIO mode all services share one container environment, so these values do not apply: set raw variables under `aio.env` instead and leave `METRICS_PORT` unset.

### Processor (`distributed.processor.*`)

| Value                            | Variable                      | Default             | Notes                                                                                   |
| -------------------------------- | ----------------------------- | ------------------- | --------------------------------------------------------------------------------------- |
| `nats.partitions`                | `NATS_PARTITIONS`             | `64`                | `1`-`1024`. Choose once per stream; must equal the ingestion value unless that is `0`   |
| `nats.ackWait`                   | `NATS_ACK_WAIT`               | `15s`               | Redelivery timeout; keep above the slowest handler                                      |
| `nats.nakSchedule`               | `NATS_NAK_SCHEDULE`           | `250ms,1s,5s,15s`   | Comma-separated redelivery delays, no spaces                                            |
| `nats.legacyDrain`               | `NATS_LEGACY_DRAIN`           | `true`              | Also drain the pre-partition consumer; see [Upgrading](#upgrading-to-partitioned-processing) |
| `workers`                        | `PROCESSOR_WORKERS`           | `8`                 | Concurrent handlers per replica, shared by all partitions                               |
| `shutdownTimeout`                | `PROCESSOR_SHUTDOWN_TIMEOUT`  | `25s`               | Drain time after SIGTERM; `h`/`m`/`s` units only                                        |
| `terminationGracePeriodSeconds`  | -                             | derived             | `shutdownTimeout` + 15s (40 by default); an override must not be lower than `shutdownTimeout` |
| `statsDebounce`                  | `STATS_DEBOUNCE`              | `1s`                | Run statistics coalescing window                                                        |
| `runEndBarrierTimeout`           | `RUN_END_BARRIER_TIMEOUT`     | `2m`                | Wait for the `run.end` markers of all partitions                                        |
| `heavyFlushConcurrency`          | `HEAVY_FLUSH_CONCURRENCY`     | `2`                 | Concurrent flushes of very large tests (memory bound)                                   |
| `postgres.maxOpenConns`          | `POSTGRES_MAX_OPEN_CONNS`     | `25`                | Per replica                                                                             |
| `postgres.maxIdleConns`          | `POSTGRES_MAX_IDLE_CONNS`     | `5`                 | Must not exceed `maxOpenConns`                                                          |
| `postgres.connMaxLifetime`       | `POSTGRES_CONN_MAX_LIFETIME`  | `30m`               | `0` disables the limit                                                                  |
| `mongodb.maxPoolSize`            | `MONGODB_MAX_POOL_SIZE`       | `50`                | Per replica                                                                             |
| `mongodb.minPoolSize`            | `MONGODB_MIN_POOL_SIZE`       | `10`                | Must not exceed `maxPoolSize`                                                           |
| `mongodb.stepBufferTTL`          | `MONGO_STEP_BUFFER_TTL`       | `15m`               | Expiry backstop of buffered step documents                                              |
| `metrics.port`                   | `METRICS_PORT`                | `9090`              | `>= 1024`; serves `/metrics`, `/healthz`, `/readyz`                                     |
| `otlp.endpoint`                  | `OTEL_EXPORTER_OTLP_ENDPOINT` | `""` (not set)      | `http(s)://` URL of an OTLP collector                                                   |

### Ingestion (`distributed.ingestion.*`)

| Value               | Variable                      | Default        | Notes                                                              |
| ------------------- | ----------------------------- | -------------- | ------------------------------------------------------------------ |
| `nats.partitions`   | `NATS_PARTITIONS`             | `64`           | `0`-`1024`; `0` publishes to the legacy subjects                   |
| `metrics.port`      | `METRICS_PORT`                | `9090`         | `>= 1024`; must differ from the gRPC port and `HEALTH_PORT`        |
| `otlp.endpoint`     | `OTEL_EXPORTER_OTLP_ENDPOINT` | `""` (not set) | `http(s)://` URL of an OTLP collector                              |

### Environment Overrides And Validation

- An entry in `distributed.<workload>.env` or `extraEnv` with the same name as a generated variable wins and suppresses the generated one, so existing overrides keep working.
- `NATS_SUBJECT_PREFIX` is sourced from `distributed.ingestion.env` and passed to both ingestion and processor; the processor derives its default dead-letter subject as `<prefix>.dlq`. Set an explicit `NATS_DLQ_SUBJECT` only to use a different subject. Do not set the prefix in `distributed.processor.env`; `extraEnv` overrides it for both services.
- `NATS_PARTITIONS`, `NATS_LEGACY_DRAIN`, `METRICS_PORT`, and `PROCESSOR_SHUTDOWN_TIMEOUT` drive rollout checks, container ports, probes, and the grace period. They are therefore managed by the chart: setting them in `distributed.processor.env` or `extraEnv` (or `NATS_PARTITIONS`/`METRICS_PORT` in `distributed.ingestion.env`) fails with a message naming the structured value to use. `NATS_SUBJECT_PREFIX` is also rejected in `distributed.processor.env` to prevent it diverging from ingestion.
- `NATS_URL`, `POSTGRES_DSN`, and `MONGODB_URI` stay rejected in every `distributed.*.env` block.
- `values.schema.json` rejects out-of-range numbers and malformed durations. Cross-checks reject: ingestion partitions that are neither `0` nor equal to the processor's, `legacyDrain=false` while ingestion partitions is `0`, a `terminationGracePeriodSeconds` below `shutdownTimeout`, `maxIdleConns > maxOpenConns`, `minPoolSize > maxPoolSize`, a ServiceMonitor without its metrics Service, an ingestion metrics port that collides with the gRPC or health port, and KEDA without a Prometheus address.

### Probes And Graceful Shutdown

- **Processor:** the container port `metrics` (`distributed.processor.metrics.port`) serves HTTP probes. `startupProbe` and `livenessProbe` call `/healthz`; `readinessProbe` calls `/readyz`. The startup probe allows 3 minutes (36 x 5s) for database connections and consumer creation. `terminationGracePeriodSeconds` is derived from `shutdownTimeout` plus 15 seconds so in-flight events can drain before the kubelet sends SIGKILL.
- **Ingestion:** keeps its native gRPC startup, liveness, and readiness probes on port `50051`. Service readiness and the `wait-for-ingestion` init containers therefore keep following the gRPC server. The additional `metrics` container port only serves telemetry.

### Metrics, ServiceMonitor, And OTLP

- The chart renders ClusterIP Services `<release>-processor-metrics` and `<release>-ingestion-metrics` (port `metrics`) so Prometheus never shares the gRPC or client endpoints. Disable them with `metrics.service.enabled=false`.
- Set `metrics.serviceMonitor.enabled=true` to render a Prometheus Operator `ServiceMonitor` (requires the `monitoring.coreos.com` CRDs). Use `serviceMonitor.labels` to match your Prometheus `serviceMonitorSelector`, and `serviceMonitor.namespace` to create it outside the release namespace.
- Set `metrics.scrapeAnnotations=true` to add `prometheus.io/scrape`, `prometheus.io/port`, and `prometheus.io/path` pod annotations for annotation-based discovery. Keys you set in `podAnnotations` win.
- Set `otlp.endpoint` to export metrics through OTLP.

### Autoscaling: HPA Or KEDA

- The default is the CPU/memory HPA under `distributed.processor.autoscaling` (disabled by default).
- For queue-depth scaling set `distributed.processor.keda.enabled=true` and `distributed.processor.keda.prometheus.serverAddress`. The chart renders a KEDA `ScaledObject` (requires the KEDA CRDs and a Prometheus scraping the processor metrics) with the trigger `sum(max by (partition) (observer_processor_pending_messages))`: every replica reports all partitions, so the maximum per partition is taken before summing.
- KEDA and the HPA are mutually exclusive. With KEDA enabled the processor HPA is not rendered and the Deployment omits `replicas`; `distributed.processor.autoscaling` is ignored.
- A partition is processed serially, so replicas beyond `ceil(partitions / workers)` (8 with the defaults) add no throughput, and a backlog concentrated in one partition cannot be parallelised: the summed backlog can over-estimate the replicas needed. Keep `maxReplicas` at or below that ceiling.

### Sizing And Database Connections

- The default processor resources are requests `500m` / `512Mi` and limits `2000m` / `2Gi`. Memory covers the Go runtime, `workers` events in flight, GC headroom, and transient heavy flushes of about 50-100 MB each, multiplied by `heavyFlushConcurrency`. Raise the memory limit before raising `workers` or `heavyFlushConcurrency`.
- Total PostgreSQL connections from each of the processor and Query are `replicas x postgres.maxOpenConns` for that workload. Also budget for the API, migration job, and admin sessions. Keep the total below the server's `max_connections` (100 by default on the embedded PostgreSQL), or lower `maxOpenConns`, or put a pooler such as PgBouncer in front (the driver is pgx, so check prepared-statement support of the pool mode). Keep processor `workers` at or below its `postgres.maxOpenConns`.
- The install notes (`helm status`) print the connection budget for the current values.

### Upgrading To Partitioned Processing

The processor and ingestion partition counts are separate values so an existing install can be upgraded in two steps. The defaults (`64` for both, `legacyDrain=true`) suit a fresh install. For an existing release, a plain `helm upgrade` with the defaults switches both at once, so use the steps below. Pass your usual `-f` and `--set` flags every time; when you use `--reuse-values`, prefer `--reset-then-reuse-values` (Helm 3.14+) so values added in this chart version are not missing.

1. **Processor first.** Upgrade with ingestion still publishing to the legacy subjects:

   ```bash
   helm upgrade observer ./charts/observer <your flags> \
     --set distributed.ingestion.nats.partitions=0
   ```

   The processors create their partition consumers (`<NATS_CONSUMER>-pNN`, for example `processor-p00` to `processor-p63`) and keep draining the legacy consumer. Verify `kubectl rollout status deployment/observer-processor`, the processor `/readyz` endpoint, and the consumers (`nats consumer ls <stream>`).

2. **Ingestion second**, preferably between test runs: upgrade with `--set distributed.ingestion.nats.partitions=64` (or without the override, which defaults to `64`).

3. **Finish the migration.** When the legacy consumer (`<NATS_CONSUMER>`, `processor` by default) reports 0 pending and 0 ack-pending messages (`nats consumer info <stream> <consumer>`), upgrade with `--set distributed.processor.nats.legacyDrain=false` and delete the unused legacy durable (`nats consumer rm <stream> <consumer>`).

**Rollback**, strictly in this order:

1. Upgrade with `--set distributed.ingestion.nats.partitions=0 --set distributed.processor.nats.legacyDrain=true`.
2. Wait until every partition consumer (`<NATS_CONSUMER>-pNN`) has 0 pending and 0 ack-pending messages (the `observer_processor_pending_messages` metric, or `nats consumer report <stream>`).
3. Only then roll the processor image back (an older `image.tag` or `helm rollback`).

An older processor un-filters the legacy consumer and would consume partitioned events out of order, so never roll the processor back while ingestion still publishes to partitions or partition consumers still hold messages. The install and upgrade notes (`helm status`) print the steps that apply to the current values.

## Service And Exposure Contract

The chart does not render Ingress or Gateway API resources. It exposes stable Services that downstream infrastructure can front with a load balancer, ingress controller, or gateway implementation.

Distributed mode service contract:

- `<release>-web`: HTTP on port `80`
- `<release>-api`: HTTP on port `8080`
- `<release>-ingestion`: gRPC on port `50051`
- `<release>-query`: private, HTTP-only `ClusterIP` on port `8082` by default. The chart sets `QUERY_BACKEND_URL` on the API using this Service's release-qualified DNS name. Do not route external traffic directly to Query. ClusterIP does not isolate in-cluster callers; use operator-managed NetworkPolicies if needed.
- `<release>-processor-metrics`, `<release>-ingestion-metrics`, and `<release>-query-metrics`: separate ClusterIP Services exposing the port named `metrics` (default `9090`) for Prometheus; each can be disabled with its workload's `metrics.service.enabled=false`. Query supports `metrics.scrapeAnnotations` and `metrics.serviceMonitor.enabled` (requires the metrics Service and the Prometheus Operator CRDs).

AIO service contract:

- `<release>-aio`: web `80`, API `8080`, gRPC `50051`, NATS `4222`, NATS monitor `8222`

Chart-level exposure knobs are limited to Service types and ports, for example `distributed.web.service.type`, `distributed.api.service.type`, `distributed.ingestion.service.type`, and `aio.service.type`.

## Runtime Secret Contract

Distributed workloads read their required connection settings from Secrets.
Query uses PostgreSQL only. It selects its credentials in this order:

1. `distributed.query.postgres.existingSecret`: reads `POSTGRES_DSN` from the
   named Secret, with either bundled or external PostgreSQL.
2. `runtime.existingSecret`: reads `POSTGRES_DSN` from the shared runtime Secret.
3. Default: uses the PostgreSQL subchart's application-user credentials with
   embedded PostgreSQL, or `POSTGRES_DSN` from the generated runtime Secret with
   external PostgreSQL.

To use a dedicated read-only role, create a Secret with the `POSTGRES_DSN` key in
the release namespace, then set `distributed.query.postgres.existingSecret`
to its name (for example, `observer-query-db`). Point the DSN at the Observer
database and grant the role read access to the migrated Query schema. The chart
does not create the Secret, role, or grants. This setting changes only Query's
credentials; the API, processor, and migration job still use their usual
credentials, and an external deployment still needs its shared PostgreSQL
settings.

- Recommended production path: create `observer-runtime-env` out of band and set `runtime.existingSecret=observer-runtime-env`.
- Generated-secret path: leave `runtime.existingSecret` empty and let the chart render the Secret for internal or testing installs.
- When using external dependencies, keep `postgres.*`, `externalDatabase.*`, and `externalNats.*` aligned with the services selected for the deployment.
- When `runtime.existingSecret` is set, create or update that Secret before `helm install` or `helm upgrade`.

Example production values:

```yaml
mode: distributed
image:
  tag: "<immutable-image-tag>"

distributed:
  enabled: true

runtime:
  existingSecret: observer-runtime-env

postgresql:
  enabled: false
postgres:
  host: postgres.example.com

mongodb:
  enabled: false
externalDatabase:
  host: mongo.example.com

nats:
  enabled: false
externalNats:
  url: nats://nats.example.com:4222
```

## Object Storage (S3) Configuration

Observer can persist test artifacts and attachments to S3-compatible storage.

### Using an S3 Secret

Create a Kubernetes Secret with S3 configuration:

```bash
kubectl create secret generic observer-s3-config \
  --from-literal=STORAGE_DRIVER=s3 \
  --from-literal=STORAGE_S3_ENDPOINT=https://s3.example.com \
  --from-literal=STORAGE_S3_REGION=us-east-1 \
  --from-literal=STORAGE_S3_BUCKET=observer-artifacts \
  --from-literal=STORAGE_S3_USE_PATH_STYLE=true \
  --from-literal=STORAGE_S3_ACCESS_KEY_ID=<access-key> \
  --from-literal=STORAGE_S3_SECRET_ACCESS_KEY=<secret-key>
```

Then reference it in the chart:

```yaml
storage:
  s3:
    existingSecret: observer-s3-config
```

The secret is supplied to ingestion, processor, and API workloads. With S3
selected, ingestion uploads attachment bodies, including legacy step
attachments embedded in metadata, before publishing to JetStream. S3 upload
failures are returned to the reporter rather than falling back to inline
database storage. The same S3 bucket and credentials must be available to all
three workloads.

## Custom CA Certificate Configuration

For private S3 endpoints or private image registries, supply a custom CA certificate:

### Using a Custom CA Secret

Create a Kubernetes Secret with the CA certificate:

```bash
kubectl create secret generic observer-custom-ca \
  --from-file=ca.crt=/path/to/ca.crt
```

Then reference it in the chart:

```yaml
customCA:
  existingSecret: observer-custom-ca
  mountPath: /etc/ssl/certs/custom-ca
```

The CA certificate is mounted in the distributed API and processor pods. The chart points the AWS SDK at the mounted certificate using `AWS_CA_BUNDLE`; an explicit `AWS_CA_BUNDLE` in `distributed.api.env`, `distributed.processor.env`, or `extraEnv` takes precedence.

## Extension Points

The chart provides stable extension points for adding custom environment variables, volumes, and mounts without modifying the chart templates.

### Extra Environment Variables

Add environment variables to workload containers other than distributed Query:

```yaml
extraEnv:
  LOG_LEVEL: debug
  CUSTOM_HEADER: custom-value
```

### Extra Environment References

Add ConfigMap or Secret references to workload containers other than distributed
Query:

```yaml
extraEnvFrom:
  - configMapRef:
      name: app-config
  - secretRef:
      name: app-secrets
```

### Extra Volumes and Mounts

Add custom volumes to workload pods:

```yaml
extraVolumes:
  - name: custom-config
    configMap:
      name: my-config

extraVolumeMounts:
  - name: custom-config
    mountPath: /etc/custom-config
    readOnly: true
```

## Upgrading

```bash
helm upgrade observer ./charts/observer
```

Distributed installs and upgrades run the migration hook job when
`postgres.migration.enabled=true`. With **external PostgreSQL**, this is a
pre-install/pre-upgrade hook. With **embedded PostgreSQL**, it is a
post-install/post-upgrade hook. If the schema is not yet ready, do not use
Helm options that wait for workload readiness before those post hooks
(such as Helm 3 `--wait` or `--atomic`); Query readiness would wait for the
schema and Helm could time out before running the hook. Let the hook run
first, then check `kubectl rollout status deployment/<release>-query` and
smoke-test search and filters through the API. If migration hooks are disabled,
apply migrations out of band before rolling out the workloads. A dedicated
Query Secret does not change hook ordering. With a fresh embedded database,
the dedicated role and grants must also be provisioned once the database and
schema are available; Query stays unready until it can read the schema.

The Helm publishing workflow waits for the matching `/query` image tag to
contain both `linux/amd64` and `linux/arm64` manifests. It does not check the
API image or custom `image.tag` overrides. Before deploying, verify that both
the Query image and the matching API image (with Query proxy support) exist
for the effective tag (`image.tag` or `appVersion`) and your cluster's
architecture. Roll out first to staging. During a rolling upgrade
the new API may serve before Query is ready, so allow for a temporary search
and filter interruption. Roll back the chart and image set together if
necessary, after checking that the old images can use the migrated schema;
Helm rollback does not revert database migrations.

When upgrading from a chart without Query, pass your reviewed values with
`--reset-values -f <values-file>` so the new Query defaults are included.
Do not carry forward an old `image.tag` or use `--reuse-values` from a
pre-Query chart.

Upgrading an existing release to the partitioned processor is a two-step operation with a defined rollback order; follow [Upgrading To Partitioned Processing](#upgrading-to-partitioned-processing) before running `helm upgrade` with the defaults.

If you use `runtime.existingSecret`, update the Secret before running `helm upgrade`.

The chart rejects legacy distributed connection overrides in
`distributed.*.env`. Keep connection settings in the dedicated Query Secret,
`runtime.existingSecret`, or canonical dependency values as appropriate.

## Uninstalling

```bash
helm uninstall observer
```

## Testing The Chart

Distributed rendering requires a Secret name. The name below is a test
placeholder; rendering does not require the Secret or its key to exist. For an
installation, use an operator-managed Secret as described under Distributed
Mode.

```bash
helm lint ./charts/observer --set-string distributed.ingestion.auth.existingSecret=chart-test-ingestion-auth
helm template observer ./charts/observer --set-string distributed.ingestion.auth.existingSecret=chart-test-ingestion-auth
helm template observer ./charts/observer -f ./charts/observer/values-aio.yaml
helm template observer ./charts/observer -f ./charts/observer/values-production.yaml --set-string distributed.ingestion.auth.existingSecret=chart-test-ingestion-auth
helm template observer ./charts/observer -f ./charts/observer/values-aio-gateway.yaml
```

For the Make targets, pass the same flag with
`HELM_ARGS='--set-string distributed.ingestion.auth.existingSecret=chart-test-ingestion-auth'`.
For distributed install dry runs, supply the operator-managed Secret name;
Helm does not verify that the Secret or its key exists.

`scripts/test-helm-chart.sh` renders the source chart and the packaged chart and
asserts the defaults, the tuning values (environment variables, probes, grace
period), Query routing and private exposure, schema and validation failures,
and optional KEDA and ServiceMonitor resources:

```bash
bash scripts/test-helm-chart.sh
bash scripts/validate-helm-manifests.sh
```

## Accessing The Application

Use the post-install notes for the selected mode:

```bash
helm status observer
```

For ClusterIP access in distributed mode:

```bash
kubectl port-forward svc/observer-web 8080:80
kubectl port-forward svc/observer-ingestion 50051:50051
kubectl port-forward svc/observer-api 8080:8080
```

## Support

For issues and questions, visit https://github.com/stanterprise/observer.

## License

See the main repository for license information.
