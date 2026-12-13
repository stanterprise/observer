# Processor Throughput: Method and Results

How the throughput of the partitioned event pipeline is measured, the baseline it is compared with, and where the acceptance results are recorded. Operational sizing guidance is in the [processor runbook](PROCESSOR_RUNBOOK.md#scaling-and-sizing); the design is in [ADR 0001](architecture/adr-0001-fixed-64-partitions.md).

## Method

The [load-test harness](../tests/loadgen/README.md) (`mise run loadtest`, [`scripts/loadtest/run.sh`](../scripts/loadtest/run.sh)) drives the real ingestion server with deterministic workloads, lets the processors drain the stream, verifies the persisted data (tests, steps, failures, `run_stats`, run end, empty DLQ, no backlog) and prints one JSON result line.

- Workloads: `w1` (100 tests × 10 steps), `w2` (4 tests × 1000 steps, depth ≤ 8), `w3` (400 tests without steps), `heavy` (1 test × 20,000 steps, depth 30).
- Throughput = messages / processing seconds after the send (`--mode backlog`), or send start to drained (`--mode live`).
- `--rtt-ms 3` calibrates an effective ~3 ms round trip to PostgreSQL and MongoDB, which is a realistic database latency; local round trips are 0.1-0.2 ms.
- Scenarios vary `--replicas`, `--workers`, `--partitions`; crash recovery uses `--kill-after` with `--kill-signal KILL`.
- Results are only comparable on the same host under the same load. Repeat runs (`--repeat 3`) and compare medians.

```bash
WORKLOAD=w1 REPLICAS=2 WORKERS=8 PARTITIONS=64 RTT_MS=3 REPEAT=3 RESULTS=/tmp/results.jsonl mise run loadtest
```

## Baseline (before partitioning)

Single consumer, one replica, backlog mode (plan baseline `d28acb7`); handler cost at ~3 ms RTT: step events about 7.4 ms, `test.begin` 20-25 ms, `test.end` about 48-50 ms, `run.start` 10-12 ms per test.

| Workload                              | RTT   | Messages | Duration | Throughput |
| ------------------------------------- | ----- | -------- | -------- | ---------- |
| W1 (100 tests × 10 steps)             | local | 2,204    | ~1.4 s   | 1,513 msg/s |
| W1                                    | ~3 ms | 2,204    | 24.2 s   | 91 msg/s   |
| W2 (4 tests × 1000 steps, depth ≤ 8)  | local | 8,012    | ~40 s    | 199 msg/s  |
| W2                                    | ~3 ms | 8,012    | 91.6 s   | 87 msg/s   |
| W3 (400 tests, no steps)              | ~3 ms | 804      | 37.9 s   | 21 msg/s   |

At baseline the throughput is bound by database round trips per message, and extra replicas on the single durable reorder events (tests stuck `RUNNING`) and crash recovery is not safe. These numbers are a historical reference, not a promise for the current build.

## Measured results

Final acceptance numbers for the partitioned build are recorded below by the release process. Do not treat estimates elsewhere (for example the Little's-law rule in the runbook, or extrapolated per-message costs) as guaranteed throughput.

<!-- ACCEPTANCE-RESULTS -->
Measured on one 16-CPU arm64 laptop with Docker NATS 2.10, PostgreSQL 16 and MongoDB 7, about 3 ms effective round trip to PostgreSQL and MongoDB (delay proxy), two sequential shards, medians of three runs unless noted. Treat them as relative evidence, not production capacity.

| Criterion | Result |
|---|---|
| A1: w1 at least 1,000 msg/s | 1 replica x 8 workers: 1,317 msg/s (baseline 98). Sustained 110k-message workload: 1 replica 2,419, 2 replicas 4,656, 4 replicas 8,616 msg/s (near-linear). Only the 1- and 2-replica runs lasted 30 s or more |
| A2: heavy test (20,000 steps, depth 30) | Completes and verifies; 3.9 ms per message against 6.7 ms at 250 steps. Depth 120 passes |
| A3: ordering and integrity | 120 of 120 multi-replica iterations clean (0 verify failures, 0 DLQ, stats equal recompute). The plan asked for 1,000 iterations |
| A4: crash recovery | `kill -9`: 24 of 24 clean (baseline 0 of 8); stall about the ack wait (+5 s with 1 replica, +3.8 s with 2, at a 5 s ack wait). Graceful stop: no stall |
| A5: run-end barrier | One finalization per execution in all 120 runs; barrier, sweeper and late-event integration tests pass |
| A6: legacy drain and cutover | Drains fully and serially (about 130 msg/s at 3 ms); mixed legacy and partitioned cutover verified |
| A7: 3,000-test `run.start` | 0.10 to 0.125 s (about 30 s before) |

Per-worker scaling on one replica is linear at about 250 msg/s per worker (1 to 32 workers: 250, 489, 992, 2,115, 4,048, 6,479 msg/s). The bound is one database round trip per event.

Baseline against the current build (2 shards, 1 replica): w1 98 to 1,317 msg/s, w2 97 to 975, w3 23 to 551.
<!-- /ACCEPTANCE-RESULTS -->
