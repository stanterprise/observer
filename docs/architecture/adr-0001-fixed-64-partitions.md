# ADR 0001: Fixed 64 Partitions, Per-Partition Durable Consumers

- **Status:** Accepted
- **Scope:** ingestion, processor, NATS JetStream stream `tests_events`

## Context

The processor originally consumed all events through one durable consumer shared by every replica. Each message was handled with several database round trips, so at a realistic database latency (about 3 ms) throughput was around 90 events/s, bound by round-trip latency rather than CPU. Adding workers or replicas on one durable made things worse: events of one test were delivered to different handlers concurrently and out of order (a test could stay `RUNNING`), and a redelivery after a crash arrived long after later events had been applied. A single `run.end` could also finalize a run while other events of that run were still in flight.

The system therefore needs **parallelism across tests** with **strict order within a test**, deterministic run finalization, and safe recovery from crashes. See [Data flow](02-dataflow.md) for the resulting design.

## Decision

1. Events are routed to `N = 64` partition subjects `tests.events.v1.pNN.<type>` by a stable hash of `"<run_id>/<id>"` (FNV-1a, 32 bit). `N` is fixed per stream, recorded in the stream metadata (`observer.partitions`) and validated by every service at startup.
2. The processor runs **one durable pull consumer per partition** (`<NATS_CONSUMER>-pNN`) with `MaxAckPending=1`. JetStream itself enforces ordering and exclusive handling per partition across replicas; no lease or lock is needed. A retried message blocks only its own partition.
3. Per-replica parallelism comes from a worker semaphore (`PROCESSOR_WORKERS`) shared by all partitions.
4. `run.end` is fanned out to **all** partitions as markers; a PostgreSQL barrier finalizes the run when every marker has arrived, and a sweeper finalizes stale barriers as partial.
5. Run statistics are recomputed by a debounced scheduler, and live steps are stored as one MongoDB document per step, to remove the per-event contention and the quadratic buffer cost.

64 was chosen as a balance: enough partitions to keep tens of handlers busy across replicas (useful replicas ≈ `ceil(64 / workers)`, 8 with 8 workers) while keeping the consumer count and `run.end` fan-out (64 messages per execution) small. The range `1`-`1024` is allowed for unusual deployments.

## Consequences

**Positive**

- Throughput scales with replicas × workers up to 64 concurrent partitions, and is otherwise bound by the databases.
- Order within a test, crash recovery (redelivery after `AckWait` hits the same partition in order) and deterministic run end follow from broker guarantees.
- Failures are isolated: a poison message is dead-lettered and a broken dependency stalls partitions without reordering them.

**Negative / costs**

- Parallelism is capped at `N` partitions, and a very large test (for example 20,000 steps) occupies its partition for a long flush, delaying the roughly 1/64 of tests that hash to it.
- `N` cannot change in place (see below).
- Many durable consumers (64 plus the temporary legacy one) and `run.end` fan-out add small broker overhead.
- A tiny window remains where two services starting at the same moment on a brand-new stream with *different* counts could both record metadata (no compare-and-swap); set the same value everywhere.
- Requires nats-server 2.10 or later (stream metadata).
- Run statistics are eventually consistent by about `STATS_DEBOUNCE`.

## Alternatives considered

| Alternative                                                    | Why not                                                                                       |
| -------------------------------------------------------------- | --------------------------------------------------------------------------------------------- |
| Single consumer + in-process keyed worker pool                 | Ordering breaks across replicas and on redelivery; no horizontal scaling                      |
| Keep competing replicas on one durable, just add workers       | Massive reordering and concurrent processing of the same test                                 |
| PostgreSQL, Redis or NATS-KV leases per test or partition      | More moving parts and lease-expiry hazards; the broker already enforces order                 |
| NATS 2.11 pinned-client priority groups                        | The chart pins 2.10.x; a possible future option                                               |
| `MaxAckPending > 1` micro-batching as the base design          | Reordering on redelivery; at most an optional, guarded optimization                           |
| `run.end` on a single partition                                | Finalizes while other partitions still have its events in flight                              |
| Quiet-period timer for run end                                 | Non-deterministic                                                                             |
| Chunked-bucket step documents in MongoDB                       | Still read-modify-write; one document per step is simpler and flat                            |
| Move the live buffer to PostgreSQL                             | Out of scope; Mongo stays the transient buffer                                                |

## Changing N (drain and cutover)

A running stream refuses a different partition count (`NATS_PARTITIONS` mismatch fails startup), because changing `N` re-maps tests to other partitions and would break ordering for tests in flight. To change it:

1. Stop test traffic (or wait for a quiet period) so that no run is active, or accept that in-flight tests may be split.
2. Stop ingestion; scale the processors until every partition consumer has 0 pending and 0 ack-pending messages (`nats consumer report tests_events`).
3. Stop the processors, delete the stream (or create a new stream name), and remove the old durables (`nats consumer rm`).
4. Start the processors and ingestion with the new `NATS_PARTITIONS` (Helm: `distributed.processor.nats.partitions` and `distributed.ingestion.nats.partitions` together). The stream metadata is written on first start.
5. Verify 0 DLQ messages and the new `processor-pNN` consumers.

Use a new stream name (`NATS_STREAM`) instead of deleting the old stream if you want to keep its history until the drain is verified. See the [runbook](../PROCESSOR_RUNBOOK.md#rollout-and-rollback) for the legacy-to-partitioned migration, which is a different, supported online path.
