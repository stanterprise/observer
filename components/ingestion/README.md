# Ingestion Service

The ingestion service is the gRPC entry point for test event collection. It receives test execution events from reporters and processes them.

## Architecture

The ingestion service is stateless and horizontally scalable. It:

1. Accepts gRPC calls from reporters (Playwright, pytest, etc.)
2. Validates protobuf payloads
3. Publishes each event to NATS JetStream on a partition subject (`tests.events.v1.pNN.<type>`, 64 partitions by default) with a `Nats-Msg-Id`, and fans `run.end` out to every partition
4. Creates the stream (24 h max age, file storage) if missing and records the partition count in its metadata
5. Serves `/metrics`, `/healthz` and `/readyz` and optional OTLP metrics

See [Data flow](../../docs/architecture/02-dataflow.md#partitioned-subjects), the [processor runbook](../../docs/PROCESSOR_RUNBOOK.md) and the [reporter ordering contract](../../docs/architecture/08-reporter-integration.md#ordering-and-delivery-contract-for-reporter-authors).

## Current State

The ingestion service runs as a gRPC server in `distributed` mode (default; publishes to NATS and requires `INGESTION_AUTH_KEY`) or `local` mode (`OBSERVER_MODE=local`, no auth, used by AIO).

## Running

### Standalone (no database)

```bash
./bin/ingestion
# or
mise run build:ingestion && ./bin/ingestion
```

Default port: `50051`

### Message size limit

The gRPC server accepts serialized protobuf messages up to 40 MiB (41,943,040
bytes) in both local and authenticated distributed modes. Larger messages are
rejected with `ResourceExhausted`. Client and proxy message-size limits must be
configured separately.

The NATS payload limit is 48 MiB (50,331,648 bytes) by default and applies
independently to the JSON-encoded event, including its envelope. Protobuf JSON
base64-encodes attachment bytes, so a 30 MiB attachment payload can produce an
event near 40 MiB. External NATS servers must be configured with a sufficient
payload limit.

### Custom port

```bash
PORT=6000 ./bin/ingestion
# or
./bin/ingestion -port 6000
```

## Environment Variables

| Variable | Default | Description |
|----------|---------|-------------|
| `PORT` | `50051` | gRPC listening port |
| `HEALTH_PORT` | `8081` | Native health endpoint port |
| `OBSERVER_MODE` | `distributed` | `distributed` or `local` |
| `INGESTION_AUTH_KEY` | - | Required in `distributed` mode, not allowed in `local` mode |
| `GRPC_REFLECTION` | `false` | gRPC reflection (local mode only) |
| `NATS_URL` | - | NATS server URL |
| `NATS_STREAM` | `tests_events` | JetStream stream name (created if missing) |
| `NATS_SUBJECT_PREFIX` | `tests.events.v1` | Subject prefix |
| `NATS_PARTITIONS` | `64` | `0`-`1024`. Empty means 64, so a new ingestion image partitions by default. `0` publishes to the legacy unpartitioned subjects (rollout/rollback only). Must equal the processor's value and the stream's recorded count |
| `METRICS_PORT` | `9090` | `/metrics`, `/healthz`, `/readyz`; `off`/`false`/`none`/`disabled`/`-1` disables, `0` picks a free port (AIO uses `INGESTION_METRICS_PORT`=9091) |
| `OTEL_EXPORTER_OTLP_ENDPOINT`, `OTEL_EXPORTER_OTLP_METRICS_ENDPOINT` | unset | OTLP metrics collector; unset disables export |
| `OTEL_EXPORTER_OTLP_INSECURE` | `false` | A bare `host:port` endpoint uses TLS unless true; an `http://` URL never does |
| `OTEL_EXPORTER_OTLP_PROTOCOL`, `OTEL_METRIC_EXPORT_INTERVAL` | `grpc`, `15000` ms | Export protocol (`grpc` or `http/protobuf`) and interval |

Key metrics: `observer_ingestion_publish_duration_seconds` (keep p99 well below the reporters' 1 s deadline), `observer_ingestion_publish_total{result}`, `observer_ingestion_runend_fanout_duration_seconds`. See the [runbook](../../docs/PROCESSOR_RUNBOOK.md#observability).

## Future Enhancements

- [x] NATS JetStream publisher integration
- [x] Metrics endpoint (Prometheus)
- [x] Health check endpoint
- [ ] OpenTelemetry tracing
- [ ] TLS support
