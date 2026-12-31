# Processor Service

The processor service consumes test events from NATS JetStream and persists relational run data to PostgreSQL. MongoDB is retained only for the transient per-step live buffer (`live_steps`) used while tests are still in flight.

## Architecture

The processor service handles:

1. Consuming test events from NATS JetStream through one durable consumer per partition (`<NATS_CONSUMER>-pNN`, `MaxAckPending=1`, 64 partitions by default) and a per-replica worker pool (`PROCESSOR_WORKERS`)
2. Writing structured run, suite, test, attempt, and attachment data to PostgreSQL
3. Buffering in-flight steps in MongoDB, one document per step (`live_steps`), until test completion
4. Finalizing runs with the run-end barrier (and a sweeper for stale barriers) and recomputing `run_stats` with a debounce
   (including the canonical outcome counts used by Projects metrics; at startup each replica backfills, in paced batches, the `run_stats` rows written before migration 000009)
5. Dead-lettering failed events to `tests.events.v1.dlq`
6. Serving `/metrics`, `/healthz` and `/readyz` (default port 9090) and optional OTLP metrics

See [Data flow](../../docs/architecture/02-dataflow.md), [ADR 0001](../../docs/architecture/adr-0001-fixed-64-partitions.md) and the [processor runbook](../../docs/PROCESSOR_RUNBOOK.md) (scaling, rollout/rollback, barriers, DLQ, metrics and alerts). The processor does not create the stream: start ingestion first.

## Current State

Currently, the processor service runs as a NATS consumer with PostgreSQL persistence and MongoDB-backed live buffering. It requires NATS, PostgreSQL, and MongoDB.

## Running

### With PostgreSQL + MongoDB + NATS (required)

Start infrastructure:

```bash
docker compose up -d postgres mongodb nats
```

Then run the processor:

```bash
mise run build:processor
DATABASE_URL='postgres://observer:observer@localhost:5432/observer?sslmode=disable' \
MONGODB_URI='mongodb://root:password@localhost:27017/observer?authSource=admin' \
NATS_URL='nats://localhost:4222' \
./bin/processor
```

## Environment Variables

Most NATS and processing variables also have a command-line flag (see `./bin/processor -h`; the flag wins over the environment). Variables marked *strict* fail startup on a malformed value; they are never silently replaced by the default.

### Connections

| Variable                                                                                           | Default                 | Description                                                   |
| -------------------------------------------------------------------------------------------------- | ----------------------- | ------------------------------------------------------------- |
| `DATABASE_URL` or `POSTGRES_DSN`                                                                   | -                       | PostgreSQL connection string (or the split `POSTGRES_HOST`, `POSTGRES_PORT`, `POSTGRES_USER`, `POSTGRES_PASSWORD`, `POSTGRES_DB`, `POSTGRES_SSLMODE`) |
| `MONGODB_URI` or `MONGO_URI`                                                                       | -                       | MongoDB connection string (required for live step buffering)  |
| `MONGO_HOST`, `MONGO_PORT`, `MONGO_USER`, `MONGO_PASSWORD`, `MONGO_DATABASE`, `MONGO_AUTH_SOURCE` | -                       | Split MongoDB vars (alternative to `MONGODB_URI`)             |
| `NATS_URL`                                                                                         | `nats://localhost:4222` | NATS server URL                                               |
| `NATS_STREAM`                                                                                      | `tests_events`          | JetStream stream name (must already exist)                    |
| `NATS_SUBJECT_PREFIX`                                                                              | `tests.events.v1`        | Shared subject prefix used by ingestion and processor         |
| `NATS_CONSUMER`                                                                                    | `processor`             | Durable name prefix; partition consumers are `<name>-pNN`, the legacy durable is `<name>` |

### Processing

| Variable                     | Default                | Range / notes                                                                                   |
| ---------------------------- | ---------------------- | ----------------------------------------------------------------------------------------------- |
| `NATS_PARTITIONS`            | `64`                   | `1`-`1024`, *strict*. Must equal the stream's recorded count and ingestion's value (or ingestion `0`) |
| `PROCESSOR_WORKERS`          | `8`                    | ≥ 1, *strict*. Concurrent handlers per replica, shared by all partitions                         |
| `PROCESSOR_HANDLER_TIMEOUT`  | `1m`                   | Duration, *strict*. Per-event handler limit; a timeout is an infra-class (retried) failure       |
| `NATS_ACK_WAIT`              | `15s`                  | Duration, *strict*. Redelivery timeout; keep above the slowest handler                           |
| `NATS_NAK_SCHEDULE`          | `250ms,1s,5s,15s`      | Comma-separated delays for retryable failures                                                    |
| `NATS_LEGACY_DRAIN`          | `true`                 | Boolean. Also consume the pre-partition legacy durable; set `false` after draining it            |
| `NATS_MAX_DELIVER`           | `5`                    | Legacy durable only: deliveries before dead-lettering                                            |
| `NATS_DLQ_SUBJECT`           | `<NATS_SUBJECT_PREFIX>.dlq` | Dead-letter subject (inside the stream)                                                          |
| `PROCESSOR_SHUTDOWN_TIMEOUT` | `25s`                  | Duration, *strict*. Drain time after SIGTERM                                                     |
| `STATS_DEBOUNCE`             | `1s`                   | Duration, *strict*. `run_stats` recompute interval                                               |
| `RUN_END_BARRIER_TIMEOUT`    | `2m`                   | Duration, *strict*. Wait for all partitions' `run.end` markers before a partial finalization     |
| `HEAVY_FLUSH_CONCURRENCY`    | `2`                    | ≥ 1, *strict*. Concurrent large (more than 2000 steps) flushes per replica                       |
| `MONGO_STEP_BUFFER_TTL`      | `15m`                  | Duration or integer seconds; invalid values warn and use the default. Backstop expiry of `live_steps` documents |

### Pools

| Variable                     | Default | Notes                                                       |
| ---------------------------- | ------- | ----------------------------------------------------------- |
| `POSTGRES_MAX_OPEN_CONNS`    | `25`    | Positive integer, *strict*. Total = replicas × this value   |
| `POSTGRES_MAX_IDLE_CONNS`    | `5`     | Positive integer, *strict*; lowered to the open limit if larger |
| `POSTGRES_CONN_MAX_LIFETIME` | `30m`   | Positive duration, *strict*                                 |
| `MONGODB_MAX_POOL_SIZE`      | `50`    | ≥ 1, *strict*                                               |
| `MONGODB_MIN_POOL_SIZE`      | `10`    | ≤ max, *strict*                                             |

### Telemetry

| Variable                                                        | Default | Notes                                                                                          |
| --------------------------------------------------------------- | ------- | ---------------------------------------------------------------------------------------------- |
| `METRICS_PORT`                                                  | `9090`  | Serves `/metrics`, `/healthz`, `/readyz`. `off`/`false`/`none`/`disabled`/`-1` disables, `0` picks a free port. Do not share it between services in one container (AIO uses `PROCESSOR_METRICS_PORT`=9090, `INGESTION_METRICS_PORT`=9091, `API_METRICS_PORT`=9092) |
| `OTEL_EXPORTER_OTLP_ENDPOINT`, `OTEL_EXPORTER_OTLP_METRICS_ENDPOINT` | unset | OTLP collector; the metrics-specific one wins. Unset disables export                           |
| `OTEL_EXPORTER_OTLP_INSECURE`                                   | `false` | A bare `host:port` endpoint uses TLS unless this is true; an `http://` URL never uses TLS      |
| `OTEL_EXPORTER_OTLP_PROTOCOL`, `OTEL_EXPORTER_OTLP_METRICS_PROTOCOL` | `grpc` | `grpc` or `http/protobuf`                                                                  |
| `OTEL_METRIC_EXPORT_INTERVAL`                                   | `15000` | Milliseconds                                                                                   |
| `OTEL_SERVICE_NAME`, `OTEL_RESOURCE_ATTRIBUTES`                 | `observer-processor` | Resource attributes                                                               |

`ENABLE_AUTO_MIGRATE` is honoured only with `ENV=local`. The artifact storage driver variables are shared with the API (see the [Helm chart README](../../charts/observer/README.md#object-storage-s3-configuration)).

### Deprecated (no-ops)

These are accepted so existing deployments keep starting, log a warning and have no effect: the flags `-batch-size`, `-max-wait`, `-defer-max-attempts`, `-defer-ttl`, `-retain-messages`, and the variables `DEFER_QUEUE_MAX_ATTEMPTS`, `DEFER_QUEUE_TTL`, `RETAIN_MESSAGES`. The batch/defer-queue/retain design was replaced by partitioned consumers.

## Database

The processor writes relational data through the PostgreSQL repository ([schema](../../docs/architecture/07-database-schema.md), including `run_end_barriers`). MongoDB is used only for the transient `live_steps` collection (the legacy `live_step_buffers` collection is still read during migration).
