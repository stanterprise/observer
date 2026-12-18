# Processor Runbook: Scaling, Rollout, Barriers and Observability

Operational guide for the partitioned event pipeline (ingestion → NATS JetStream → processor → PostgreSQL/MongoDB). Design background: [Data flow](architecture/02-dataflow.md) and [ADR 0001](architecture/adr-0001-fixed-64-partitions.md). Helm values: [chart README](../charts/observer/README.md#processor-and-ingestion-tuning). Performance method: [processor throughput](PROCESSOR_THROUGHPUT.md).

## Contents

- [Scaling and sizing](#scaling-and-sizing)
- [Rollout and rollback](#rollout-and-rollback)
- [Run-end barrier operations](#run-end-barrier-operations)
- [Failure semantics and DLQ handling](#failure-semantics-and-dlq-handling)
- [Observability](#observability)
- [Health endpoints and ports](#health-endpoints-and-ports)
- [Crash and stall behaviour](#crash-and-stall-behaviour)
- [Environment variable reference](#environment-variable-reference)
- [Troubleshooting](#troubleshooting)

## Scaling and sizing

The processor is bound by database round-trip latency, not CPU. Each handler holds a worker slot while it waits on PostgreSQL/MongoDB.

**Levers**

| Lever                 | How                                                                  | Limit                                                                 |
| --------------------- | -------------------------------------------------------------------- | --------------------------------------------------------------------- |
| Workers per replica   | `PROCESSOR_WORKERS` (default 8)                                      | Keep ≤ `POSTGRES_MAX_OPEN_CONNS`; memory grows with in-flight events |
| Replicas (horizontal) | `replicaCount`, HPA or KEDA                                          | Replicas beyond `ceil(partitions / workers)` (8 for 64 × 8) add nothing |
| Vertical              | CPU/memory quotas                                                    | Raise memory before workers or `HEAVY_FLUSH_CONCURRENCY`              |
| Partitions            | `NATS_PARTITIONS` (fixed per stream)                                 | See [ADR 0001](architecture/adr-0001-fixed-64-partitions.md#changing-n-drain-and-cutover) |

**Sizing rule (Little's law).** Concurrent handlers needed = event rate × mean handler latency. Example: 1,000 events/s at 10 ms mean latency needs about 10 in-flight handlers, e.g. 2 replicas × 8 workers. Throughput is roughly `min(partitions / (t_handler + broker round trip), replicas × workers / t_handler, database capacity)`. Treat this as an estimate and measure with the [load-test harness](../tests/loadgen/README.md); `observer_processor_inflight_handlers` close to `observer_processor_workers` means workers are the bottleneck.

**PostgreSQL connections.** Total = `replicas × POSTGRES_MAX_OPEN_CONNS` (default 25), plus the API, the migration job and admin sessions. Keep it below `max_connections` (100 by default). Otherwise lower the pool or put PgBouncer in front (the driver is pgx: check prepared-statement support of the pool mode). Watch `observer_postgres_pool_wait_count_total` and `observer_postgres_pool_wait_duration_seconds_total`: growth means workers queue on the pool.

**MongoDB pool.** `MONGODB_MAX_POOL_SIZE` (50) / `MONGODB_MIN_POOL_SIZE` (10) per replica. Watch `observer_mongodb_pool_pending_checkouts` and `observer_mongodb_pool_checkout_failures_total`.

**Heavy flushes and memory.** A test with more than 2000 step documents is flushed as a "heavy" flush, bounded by `HEAVY_FLUSH_CONCURRENCY` (default 2) per replica. Rebuilding a 20,000-step tree allocates well over 30 MB, more with rich payloads; the chart assumes roughly 50-100 MB per concurrent heavy flush. Memory ≈ Go runtime + `PROCESSOR_WORKERS` events in flight (payloads up to the 48 MiB NATS limit) + `HEAVY_FLUSH_CONCURRENCY` × heavy-flush size + GC headroom. Chart defaults: requests 512Mi, limit 2Gi. Watch `observer_processor_heavy_flush_waiters`, `observer_processor_flush_steps`, `observer_processor_flush_bytes`.

A very large test occupies its partition for the length of its flush and delays other tests hashed to the same partition (about 1/64 of tests); this shows as one partition with a growing `observer_processor_pending_messages{partition}`.

**KEDA (optional).** `distributed.processor.keda.enabled=true` renders a ScaledObject scaling on `sum(max by (partition) (observer_processor_pending_messages))` (default threshold 1000 messages per replica, `maxReplicas` 8). It replaces the CPU/memory HPA. Backlog concentrated in one partition cannot be parallelised, so the sum can over-estimate the needed replicas. Requires a Prometheus scraping the processor metrics Service.

## Rollout and rollback

The chart's [upgrade notes](../charts/observer/README.md#upgrading-to-partitioned-processing) and `helm status` print the steps that apply to your values. Summary for an existing (legacy, unpartitioned) install:

**Prerequisites:** nats-server 2.10+; migration `000003_run_end_barriers` applied (the chart's migration job does it); PostgreSQL and MongoDB reachable.

> ⚠️ A new ingestion image publishes to partitions **by default** (`NATS_PARTITIONS` empty means 64). Set `NATS_PARTITIONS=0` on ingestion while the processors are still old, or when rolling back.

**Rollout**

1. **Processor first.** Deploy the new processor with `NATS_PARTITIONS=64` and `NATS_LEGACY_DRAIN=true`, ingestion still on `NATS_PARTITIONS=0` (Helm: `--set distributed.ingestion.nats.partitions=0`). The processor creates `processor-p00`…`p63` and keeps the legacy `processor` durable.
2. Verify: `kubectl rollout status deployment/<release>-processor`, `/readyz` returns 200, `nats consumer ls tests_events` lists the 64 partition consumers.
3. **Flip ingestion** to `NATS_PARTITIONS=64` (same value as the processor), preferably between test runs.
4. **Drain legacy.** Wait until `nats consumer info tests_events processor` shows 0 pending and 0 ack-pending (`observer_processor_pending_messages{partition="-1"}` is the legacy consumer).
5. Set `NATS_LEGACY_DRAIN=false` (Helm: `distributed.processor.nats.legacyDrain=false`).
6. Delete the legacy durable (the processor never deletes consumers): `nats consumer rm tests_events processor`.
7. Optionally drop the Mongo collection `live_step_buffers` once no pre-upgrade test is in flight (see [schema](architecture/07-database-schema.md#mongodb-live-steps)).

A fresh install has no legacy backlog: set `legacyDrain=false` right away.

**Rollback** (strict order; an older processor would un-filter its consumer and read partitioned events out of order):

1. Ingestion back to `NATS_PARTITIONS=0` and processor `NATS_LEGACY_DRAIN=true`.
2. Wait until every partition consumer (`processor-pNN`) has 0 pending and 0 ack-pending (`nats consumer report tests_events`).
3. Only then roll the processor image back.

The stream's partition count stays recorded in its metadata; a partitioned processor refuses a different `NATS_PARTITIONS`.

## Run-end barrier operations

How it works: [Data flow](architecture/02-dataflow.md#run-end-barrier). Every replica runs a sweeper (immediately and every 30 s) that finalizes barriers older than `RUN_END_BARRIER_TIMEOUT` (default 2m) with `partial = true`, using row locks with `SKIP LOCKED`, so replicas never finalize the same barrier twice.

Inspect open barriers:

```sql
-- Open barriers, oldest first, with how many partitions have arrived
SELECT b.run_id, b.execution_id, b.partitions_expected,
       count(a.partition) AS arrived, b.first_marker_at,
       now() - b.first_marker_at AS age
FROM run_end_barriers b
LEFT JOIN run_end_barrier_arrivals a USING (run_id, execution_id)
WHERE b.finalized_at IS NULL
GROUP BY b.run_id, b.execution_id, b.partitions_expected, b.first_marker_at
ORDER BY b.first_marker_at;

-- Which partitions are missing for one run (psql variables)
SELECT p AS missing_partition
FROM run_end_barriers b, generate_series(0, b.partitions_expected - 1) p
WHERE b.run_id = :'run_id' AND b.execution_id = :'execution_id'
  AND NOT EXISTS (SELECT 1 FROM run_end_barrier_arrivals a
                  WHERE a.run_id = b.run_id AND a.execution_id = b.execution_id AND a.partition = p);

-- Runs finalized partially (some partition never delivered its marker in time)
SELECT run_id, execution_id, first_marker_at, finalized_at
FROM run_end_barriers WHERE partial ORDER BY finalized_at DESC LIMIT 50;
```

**Stuck barrier.** A barrier stays open until all markers arrive or the timeout passes. If `observer_processor_barrier_pending` stays above 0 for much longer than `RUN_END_BARRIER_TIMEOUT`, the sweeper is not running: check that processors are up and look for the log line `run end barriers finalized by the sweeper`. Missing partitions usually mean a stalled partition consumer (check `observer_processor_pending_messages{partition}` and `ack_pending`) or a processor stuck on one message. `barrier_pending` is a cluster-wide count: every replica reports the same value, so alert on the max, not the sum.

**Partial finalization** means the run was closed without all of its markers; events that arrive later are applied as late events and statistics are recomputed (`observer_processor_late_events_total`). Nothing needs manual repair. There is no manual "finalize" command; lower `RUN_END_BARRIER_TIMEOUT` and restart the processors if you need barriers to close sooner.

## Failure semantics and DLQ handling

| Class     | Handling                                                                                   | Operator action                                              |
| --------- | ------------------------------------------------------------------------------------------ | ------------------------------------------------------------ |
| Permanent | DLQ immediately, `Term`                                                                    | Inspect the DLQ payload; fix the reporter                    |
| Infra     | Retried indefinitely with `NATS_NAK_SCHEDULE` (default 1 s, then 5 s, then 15 s); never DLQ | Fix the dependency (PostgreSQL, MongoDB, network); the partition resumes |
| Data      | Retried (250 ms, 1 s, 5 s), then DLQ + `Ack` on the 4th delivery                           | Inspect the DLQ payload; fix and replay                      |

A handler timeout (`PROCESSOR_HANDLER_TIMEOUT`, 1m) is classified as **infra**, so a handler that is always too slow never reaches the DLQ; it blocks its partition and increments `observer_processor_naks_total{class="infra"}`.

A NAKed message blocks only its own partition (`MaxAckPending=1`).

**The DLQ** is the subject `tests.events.v1.dlq` (`NATS_DLQ_SUBJECT`) in the same stream (created by ingestion with 24 h `MaxAge`), so dead letters expire. Each message carries the fields `reason`, `class`, `run_id`, `stream`, `original_subject`, `stream_sequence`, `partition`, `num_delivered`, `max_deliver`, `failed_at`, `event_type`, `original_envelope`. If publishing to the DLQ fails, the original message is retried instead, never dropped.

```bash
# Inspect dead letters with the nats CLI
nats stream subjects tests_events --filter 'tests.events.v1.dlq'
nats stream get tests_events --last-for 'tests.events.v1.dlq'
```

Triage: group by `reason` (`permanent` or `exhausted`) and `event_type`; look up the `run_id` in the UI. To replay after a fix, republish `original_envelope` to `original_subject` with a new `Nats-Msg-Id` (or none), so it is not dropped as a duplicate. Alert on any DLQ increase.

On the legacy durable, a message that does not match the legacy subjects is terminated for that consumer only and logged as a warning.

## Observability

Prometheus names below (OTLP exports the same names without the `_total` / `_seconds` suffixes). The labels `type` (event type) and `op` are limited to 128 distinct values. The authoritative table is in [`internal/telemetry/doc.go`](../internal/telemetry/doc.go).

### Processor

| Metric                                                    | Meaning                                                                    |
| --------------------------------------------------------- | -------------------------------------------------------------------------- |
| `observer_processor_messages_total{type,result}`          | Handled messages; result `ok`, `nak`, `dlq`, `term`, `skipped`             |
| `observer_processor_handler_duration_seconds{type}`       | Handler duration                                                           |
| `observer_processor_inflight_handlers`                    | Handlers running now (compare with `workers`)                              |
| `observer_processor_workers`                              | Configured worker slots                                                    |
| `observer_processor_event_age_seconds{type}`              | Age of an event when handled; end-to-end lag                               |
| `observer_processor_pending_messages{partition}`          | Unprocessed messages per partition (`-1` = legacy consumer); polled every 10 s |
| `observer_processor_ack_pending_messages{partition}`      | Delivered but unacked messages per partition                               |
| `observer_processor_redeliveries_total{type}`             | Redeliveries (crash, ack timeout, NAK)                                     |
| `observer_processor_naks_total{type,class}`               | NAKs, class `data` or `infra`                                              |
| `observer_processor_dlq_total{type,reason}`               | Dead letters, reason `permanent` or `exhausted`                            |
| `observer_processor_late_events_total{type}`              | Events for an already finalized run                                        |
| `observer_processor_partition_mismatch_total{type}`       | Header partition differs from the computed one (config drift)              |
| `observer_processor_barrier_pending`                      | Open run-end barriers (cluster-wide count)                                 |
| `observer_processor_barrier_finalized_total{partial}`     | Finalized barriers, `partial` true/false                                   |
| `observer_processor_stats_recompute_duration_seconds`     | `run_stats` recompute time                                                 |
| `observer_processor_stats_recompute_total{result}`        | Recomputes by result                                                       |
| `observer_processor_stats_dirty_runs`                     | Runs waiting for a recompute                                               |
| `observer_processor_mongo_op_duration_seconds{op}`, `observer_processor_mongo_ops_total{op,result}` | MongoDB operations (for example `flush_live_steps`) |
| `observer_processor_pg_op_duration_seconds{op}`           | PostgreSQL operations (for example `run_end_marker`)                       |
| `observer_processor_flush_steps`, `observer_processor_flush_bytes`, `observer_processor_flush_duration_seconds` | Size and duration of live-step flushes |
| `observer_processor_heavy_flush_waiters`                  | Flushes waiting for a heavy-flush slot                                     |

### Ingestion

| Metric                                                  | Meaning                                                              |
| ------------------------------------------------------- | -------------------------------------------------------------------- |
| `observer_ingestion_publish_duration_seconds{type}`     | Publish-to-ack latency (buckets up to 2 s, fine between 0.5 and 1 s) |
| `observer_ingestion_publish_total{type,result}`         | `ok`, `duplicate` (dedupe hit), `error`                               |
| `observer_ingestion_runend_fanout_duration_seconds`     | Time to fan a `run.end` out to all partitions                        |
| `observer_ingestion_inflight_requests`                  | gRPC requests in flight                                              |

### Connection pools

`observer_postgres_pool_{open,in_use,idle,max_open}_connections{pool}`, `observer_postgres_pool_wait_count_total`, `observer_postgres_pool_wait_duration_seconds_total`, `observer_mongodb_pool_{open,in_use,idle}_connections`, `observer_mongodb_pool_pending_checkouts`, `observer_mongodb_pool_connections_created_total`, `observer_mongodb_pool_connections_closed_total{reason}`, `observer_mongodb_pool_checkout_failures_total{reason}`, `observer_mongodb_pool_checkout_duration_seconds`. The PostgreSQL pool gauges are registered by the services that use PostgreSQL; MongoDB pool metrics come from the processor.

There is no metric for time spent waiting for a worker slot; saturation shows as `inflight_handlers` ≈ `workers`.

### Suggested alerts

| Condition                                                                 | Likely meaning                                                |
| ------------------------------------------------------------------------- | ------------------------------------------------------------- |
| `max(observer_processor_pending_messages) > 1000` for 5 m                 | Partition lag: slow database, stalled partition or too few workers |
| `max by (partition) (observer_processor_ack_pending_messages) >= 1` for longer than 2 × `NATS_ACK_WAIT` | A message is stuck (infra retries or stalled handler) |
| p99 of `observer_processor_event_age_seconds` above your freshness target (for example 30 s) | End-to-end delay |
| `increase(observer_processor_dlq_total[10m]) > 0`                         | Dead letters need triage                                      |
| p99 of `observer_ingestion_publish_duration_seconds` > 0.5 s              | Approaching the reporter's 1 s deadline: reporters retry and may drop events |
| `max(observer_processor_barrier_pending) > 0` for longer than `RUN_END_BARRIER_TIMEOUT` + 1 m | Barriers not closing (sweeper down or stalled partition) |
| `rate(observer_processor_late_events_total[15m]) > 0`                     | Events after `run.end` (reporter ordering, or partial barriers) |
| `rate(observer_processor_naks_total{class="infra"}[5m]) > 0` for 5 m      | Database/network trouble                                       |
| `increase(observer_processor_partition_mismatch_total[10m]) > 0`          | Ingestion and processor partition counts differ               |
| `rate(observer_postgres_pool_wait_count_total[5m]) > 0`                   | Pool saturation                                               |

Tune the thresholds to your workload; they are starting points, not measured limits.

## Health endpoints and ports

Each service serves on `METRICS_PORT` (default 9090; `0` picks a free port; `off`, `false`, `none`, `disabled` or `-1` disables it; a `host:port` value is used as is):

| Path       | Meaning                                                                                                              |
| ---------- | -------------------------------------------------------------------------------------------------------------------- |
| `/metrics` | Prometheus metrics                                                                                                   |
| `/healthz` | Liveness: 200 `{"status":"ok"}`                                                                                      |
| `/readyz`  | Readiness: 200, or 503 with `{"status":"unavailable","failures":{...}}` or `{"status":"draining"}` (after SIGTERM). Checks: processor `nats`, `postgres`, `mongodb`; ingestion `nats`; API `postgres`. |

A telemetry start failure (for example the port is taken) is logged as a warning and does not stop the service. Ingestion also keeps its gRPC health service and `HEALTH_PORT` (default 8081); the API keeps `/health` on its HTTP port.

**AIO image:** each service gets its own port through the s6 scripts: processor `PROCESSOR_METRICS_PORT` = **9090**, ingestion `INGESTION_METRICS_PORT` = **9091**, API `API_METRICS_PORT` = **9092**. Set one to `off` to disable it. Do not set a shared `METRICS_PORT` in AIO. The AIO Kubernetes Service does not expose these ports.

**OTLP export:** set `OTEL_EXPORTER_OTLP_ENDPOINT` (or `OTEL_EXPORTER_OTLP_METRICS_ENDPOINT`, which wins). See the [processor README](../components/processor/README.md#environment-variables).

## Crash and stall behaviour

- **Graceful stop (SIGTERM):** `/readyz` fails, consumers drain, unstarted messages are NAKed, running handlers get up to `PROCESSOR_SHUTDOWN_TIMEOUT` (25 s; then they are cancelled with a 2 s grace), then statistics are flushed. Set the pod's grace period above the timeout (the chart derives it as timeout + 15 s). If handlers were still running, their messages are redelivered after `NATS_ACK_WAIT`.
- **Crash (SIGKILL, OOM, node loss):** the in-flight message of each partition is redelivered after `NATS_ACK_WAIT` (default 15 s) to any replica, in order, before later messages of that partition. Expect a pause of up to `AckWait` per affected partition and a short burst of `observer_processor_redeliveries_total`. Keep `NATS_ACK_WAIT` above the slowest normal handler (waiting for a worker slot is covered: a waiting message gets in-progress heartbeats every `AckWait/3`).
- **Stalled replica:** acks stop and JetStream redelivers after `AckWait`; if the stalled handler later completes, the duplicate delivery must be tolerated by the handlers (they are written as upserts).
- **Dependency outage:** infra-class errors NAK with back-off; partitions hold their position and resume when the dependency returns; no dead letters.

## Environment variable reference

Full tables: [processor](../components/processor/README.md#environment-variables), [ingestion](../components/ingestion/README.md#environment-variables), [API](../components/api/README.md#environment-variables). Invalid values of the strict variables (`PROCESSOR_WORKERS`, `NATS_PARTITIONS`, pool sizes, durations, `HEAVY_FLUSH_CONCURRENCY`) stop the service at startup instead of falling back to the default.

## Troubleshooting

| Symptom                                                              | Check / cause                                                                                              | Fix                                                                 |
| -------------------------------------------------------------------- | ---------------------------------------------------------------------------------------------------------- | ------------------------------------------------------------------- |
| Processor exits: partition count mismatch                            | `NATS_PARTITIONS` differs from the stream metadata `observer.partitions`                                    | Use the stream's value, or follow [changing N](architecture/adr-0001-fixed-64-partitions.md#changing-n-drain-and-cutover) |
| Processor exits: stream missing                                      | The processor does not create the stream; ingestion does                                                   | Start ingestion first                                               |
| Lag grows on every partition                                         | `inflight_handlers` = `workers`; slow database (`pg_op_duration`, RTT)                                     | More workers/replicas within the pool limit; fix database latency   |
| Lag grows on one partition                                           | Heavy test flush, or one message in infra retry                                                            | Wait; check `flush_duration`, `naks_total{class="infra"}`           |
| Steady NAKs, `class="infra"`                                         | PostgreSQL/MongoDB down, pool exhausted, handler timeouts                                                  | Fix the dependency; raise `PROCESSOR_HANDLER_TIMEOUT` if handlers are legitimately slow |
| `too many connections` from PostgreSQL                               | `replicas × POSTGRES_MAX_OPEN_CONNS` exceeds `max_connections`                                             | Lower the pool, fewer replicas, PgBouncer                            |
| Runs stay "running" after the reporter finished                      | Open barrier (`barrier_pending` > 0), or a partition stalled                                               | [Barrier operations](#run-end-barrier-operations)                   |
| Run finalized as partial                                             | A marker did not arrive within `RUN_END_BARRIER_TIMEOUT`                                                   | Check partition lag at that time; late events are still applied     |
| DLQ grows                                                            | Permanent or data failures                                                                                 | [DLQ handling](#failure-semantics-and-dlq-handling)                 |
| Tests stuck `RUNNING` with a partitioned processor                   | Events applied out of order (an old or legacy processor still consuming), or the reporter sent `run.end` early | Confirm rollout order; check no old processor is alive            |
| `partition_mismatch_total` increases                                 | Ingestion and processor use different counts                                                               | Align `NATS_PARTITIONS`                                             |
| Publish p99 near 1 s, reporter drops events                          | NATS or ingestion overloaded; `run.end` fan-out slow                                                       | Check NATS health, ingestion CPU, `runend_fanout_duration`          |
| `run_stats` lags by seconds                                          | Normal (`STATS_DEBOUNCE`); persistent growth of `stats_dirty_runs` means slow recomputes                   | Check `stats_recompute_duration`                                    |
| Memory spikes / OOM in the processor                                 | Concurrent heavy flushes                                                                                   | Lower `HEAVY_FLUSH_CONCURRENCY`, raise the memory limit             |
| Metrics port in use, no `/metrics`                                   | `METRICS_PORT` clash (AIO or local)                                                                        | Use a different port or `off`; the service keeps running            |
| Deprecated variables logged as warnings                              | `DEFER_QUEUE_*`, `RETAIN_MESSAGES`, `-batch-size`, `-max-wait` are no-ops                                  | Remove them                                                         |
