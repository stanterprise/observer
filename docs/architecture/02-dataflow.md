# Data Flow

```mermaid
flowchart TD
  A[Reporter Plugin] -->|gRPC| B[Ingestion Server]
  B -->|"Publish tests.events.v1.pNN.type"| C[NATS JetStream]
  C -->|"one durable per partition (processor-pNN)"| D[Processor Service]
  C --> I[WebSocket Consumer]
  D --> E[(PostgreSQL durable run data)]
  D --> M[(MongoDB live_steps, transient)]
  D --> F[(Configured Object Storage)]
  E --> G[REST API]
  F --> G
  I --> G
  G -->|HTTP REST| H[Web UI]
  G -->|WebSocket /ws| H
```

---

## Event Lifecycle

1. Reporter sends events over gRPC (`TestStarted`, `Step`, `AttachmentAdded`, etc.).
2. Ingestion publishes validated events to NATS, routed to a partition subject with a `Nats-Msg-Id` ([Partitioned subjects](#partitioned-subjects)).
3. One durable consumer per partition delivers that partition's events to the processor one at a time, in stream order ([Per-partition consumers](#per-partition-consumers)).
4. The processor persists durable run data to PostgreSQL. In-flight steps are buffered per step in MongoDB (`live_steps`) until the test ends; attachments use configured object storage.
5. After each commit the processor marks the run dirty; a debounced scheduler recomputes `run_stats` ([Debounced run statistics](#debounced-run-statistics)).
6. **The WebSocket consumer (part of the API service) relays events to connected web clients in real time when NATS is configured.**
7. UI displays data via REST and receives real-time updates via WebSocket.

PostgreSQL stays the source of truth for durable run data. MongoDB holds only transient step data.

---

## Partitioned subjects

Ingestion publishes to the stream `tests_events` (subjects `tests.events.v1.>`). The partition count `N` is fixed per stream (default **64**, `1`-`1024`, `NATS_PARTITIONS`) and recorded in the stream metadata key `observer.partitions`; a service that starts with a different value fails fast (requires nats-server 2.10+). See [ADR 0001](adr-0001-fixed-64-partitions.md).

| Subject                        | Used for                                                                    |
| ------------------------------ | --------------------------------------------------------------------------- |
| `tests.events.v1.p<NN>.<type>` | Keyed events (run, suite, test, step, failure, error, attachment) and `run.end` markers |
| `tests.events.v1.live.<type>`  | `stdout`, `stderr`, heartbeat: relayed to WebSocket only                     |
| `tests.events.v1.<type>`       | Legacy (pre-partition) subjects, drained during a migration                  |
| `tests.events.v1.dlq`          | Dead-letter queue (same stream, not matched by any consumer filter)          |

- **Partition key:** FNV-1a (32 bit) of `"<run_id>/<id>"` modulo `N`, where `<id>` is the test id for test and step events, the suite id for suite events, and only `run_id` for `run.start`. `execution_id` is not in the key, so all events of one test stay in one ordered partition.
- **Headers:** `Obs-Partition`, `Obs-Partitions`, `Nats-Msg-Id` (SHA-256 prefix over event type and deterministic protobuf bytes; JetStream de-duplicates within its default 2-minute window).
- **`run.end` fan-out:** a run-end is published as one marker to **every** partition (id `runend:<run>:<exec>:<partition>`). Each partition is ordered, so a marker's arrival means every earlier event of that partition was applied ([Run-end barrier](#run-end-barrier)).
- `NATS_PARTITIONS=0` on ingestion publishes to the legacy subjects without headers (rollout and rollback only; see the [runbook](../PROCESSOR_RUNBOOK.md#rollout-and-rollback)).

## Per-partition consumers

The processor creates one durable pull consumer per partition named `<NATS_CONSUMER>-pNN` (`processor-p00` to `processor-p63`), filter `tests.events.v1.pNN.>`, explicit acks, `MaxAckPending=1`, `MaxDeliver=-1`, `AckWait=NATS_ACK_WAIT`. `MaxAckPending=1` preserves order: a message being retried blocks only its own partition.

All replicas bind the same durables; JetStream hands a partition's messages to whichever replica pulls them. A per-replica **worker semaphore** (`PROCESSOR_WORKERS`, default 8) limits concurrent handlers across all partitions. A message waiting for a slot gets `InProgress()` every `AckWait/3`. Each handler runs under `PROCESSOR_HANDLER_TIMEOUT` (default 1m).

While `NATS_LEGACY_DRAIN=true` (default) a second durable named `<NATS_CONSUMER>` drains the legacy subjects (immediate NAK, `MaxDeliver=NATS_MAX_DELIVER`, default 5, then DLQ).

### Failure classes

| Class         | Examples                                                                                  | Settlement                                                                 |
| ------------- | ----------------------------------------------------------------------------------------- | -------------------------------------------------------------------------- |
| **Permanent** | Missing `run_id`, invalid argument (missing run/test/step id)                              | DLQ, then `Term`; the partition continues                                  |
| **Infra**     | Deadline/cancel (including handler timeout), connection errors, pool exhaustion, PostgreSQL deadlock/serialization/connection/resource errors, MongoDB network errors | `NakWithDelay` per `NATS_NAK_SCHEDULE`; **never dead-lettered**, retried until the dependency recovers |
| **Data**      | Any other handler error                                                                   | Retried with the schedule (250 ms, 1 s, 5 s), then DLQ + `Ack` on the 4th delivery with the default schedule |

If publishing to the DLQ fails the message is retried, never dropped. A handler panic is recovered and treated as a data-class error. A partition mismatch is logged and counted but the event is still processed.

### Shutdown, crash and stall

On SIGTERM the processor fails `/readyz`, drains the consumers, NAKs messages that have not started, waits up to `PROCESSOR_SHUTDOWN_TIMEOUT` (25 s) for running handlers, then flushes pending statistics. A crashed or stalled replica stops acking; JetStream redelivers its in-flight message after `NATS_ACK_WAIT` (15 s) to another replica.

## Run-end barrier

A run is finalized only after every partition has applied all earlier events. Each marker records an arrival in PostgreSQL:

- `run_end_barriers(run_id, execution_id, partitions_expected, first_marker_at, payload, finalized_at, partial)`
- `run_end_barrier_arrivals(run_id, execution_id, partition, arrived_at)`

The marker that completes the set finalizes the run. A **sweeper** on every replica (immediately and every 30 s) locks barriers older than `RUN_END_BARRIER_TIMEOUT` (default 2m) with `SKIP LOCKED` and finalizes them with `partial = true`, so a lost marker or stalled partition cannot leave a run open forever.

Events arriving for an already finalized run are **late events**: still applied, logged, counted (`observer_processor_late_events_total`), and the run is marked dirty for a statistics recompute. The legacy `run.end` path finalizes directly, without a barrier.

## Debounced run statistics

After each commit handlers call `MarkDirty(run_id)`; a scheduler ticking every `STATS_DEBOUNCE` (default 1s) recomputes `run_stats` for dirty runs from the `tests` rows (4 in parallel, 30 s limit each). A failed recompute keeps the run dirty with exponential back-off (capped at 30 s); the scheduler is flushed on shutdown. Statistics can lag the test rows by about `STATS_DEBOUNCE`.

## Live step buffer (MongoDB `live_steps`)

Each step is one small document in `live_steps` (`_id = <bufferKey>#<stepId>`, `<bufferKey> = <run>:execution:<exec>:<test>:a<attempt>`), written by an upsert that merges the begin and end halves in any order. Field `o` is the JetStream stream sequence (begin order). On `test.end` the processor reads the attempt's documents ordered by `o`, rebuilds the tree, writes it to PostgreSQL, then deletes the documents. A TTL index on `ttl_at` (`MONGO_STEP_BUFFER_TTL`, default 15m) is a backstop only.

This replaces the single growing `live_step_buffers` document per attempt, whose write cost grew quadratically with step count. The flush **also reads the legacy `live_step_buffers` document** of the same attempt and overlays it, so tests in flight at an upgrade still complete. Flushes above 2000 step documents are "heavy" and limited to `HEAVY_FLUSH_CONCURRENCY` (default 2) per replica because the tree rebuild is memory-bound. See [Database schema](07-database-schema.md#mongodb-live-steps).

## Retry attribution

`test.failure` and `test.error` are attached to the attempt named by their own `retry_index`. Earlier builds attached every failure to attempt 0.

---

## Observability & Reliability

- Backpressure is managed by JetStream; pending and ack-pending counts per partition are exported as metrics.
- Failed events end in `tests.events.v1.dlq` with the original envelope; see the [runbook](../PROCESSOR_RUNBOOK.md#failure-semantics-and-dlq-handling).
- Processor, ingestion and API serve Prometheus `/metrics`, `/healthz` and `/readyz` on `METRICS_PORT` (default 9090, a separate listener from the API HTTP port) and can export OTLP metrics; see [Observability](../PROCESSOR_RUNBOOK.md#observability).
- Distributed tracing spans are not implemented.
- Kafka and GraphQL are design options, not current paths.
