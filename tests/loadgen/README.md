# Observer load and integrity harness

`tests/loadgen` (a `package main` of the main module) plus [`scripts/loadtest/run.sh`](../../scripts/loadtest/run.sh) measure the event pipeline **ingestion gRPC server → NATS JetStream → processor → PostgreSQL/MongoDB** and check the result for integrity. One command builds the services, starts NATS, PostgreSQL and MongoDB in Docker, drives the real ingestion server with a deterministic workload, waits until the processors have drained the stream, verifies the persisted data, prints a result table and one JSON line, and removes everything again (also on failure and on Ctrl-C).

The harness talks to PostgreSQL, MongoDB and NATS directly. It imports no processor or repository package, so it keeps compiling while those change, and it measures any build you point it at.

Related: [processor throughput (method, baseline, results)](../../docs/PROCESSOR_THROUGHPUT.md), [processor runbook](../../docs/PROCESSOR_RUNBOOK.md), [test suite guide](../README.md).

## Quick start

```bash
# defaults: workload w1, 2 shards, 1 processor replica, no artificial latency
scripts/loadtest/run.sh
mise run loadtest

# a scenario: 2 replicas x 8 workers, 16 partitions, ~3 ms effective RTT to the databases
WORKLOAD=w2 REPLICAS=2 WORKERS=8 PARTITIONS=16 RTT_MS=3 REPEAT=3 RESULTS=/tmp/results.jsonl mise run loadtest

# crash one processor 4 s into the load (SIGKILL), restart it, check nothing was lost
scripts/loadtest/run.sh --workload w1 --rtt-ms 3 --kill-after 4 --kill-signal KILL --ack-wait 5s

scripts/loadtest/run.sh --help     # every option
```

Requirements: Docker, Go, bash, `curl` (only for `--scrape-metrics`). Images (override with `--nats-image`, `--postgres-image`, `--mongo-image`): `nats:2.10.26-alpine` with the repo's `nats-server.conf` (JetStream, 48 MiB max payload), `postgres:16`, `mongo:7.0`. Ports are random; no fixed port is used. Containers are named `obs-loadtest-<pid>-{nats,pg,mongo}`.

`mise run loadtest` reads the harness options from environment variables (for example, `WORKLOAD=w2`) or accepts the equivalent command-line flags when invoking `scripts/loadtest/run.sh` directly. Set `LOADTEST_KEEP_INFRA=1` and `INFRA_ENV=...` to keep infrastructure; `mise run loadtest:down` removes it.

> ⚠️ The harness is resource-heavy (builds, three containers, a load generator). Do not run it on a machine that is being benchmarked by something else; results jump with concurrent load.

## Workloads

All workloads are deterministic for a `--seed` (default 1). `--shards N` runs N independent sequential senders (one goroutine per shard, one awaited RPC at a time) that share one `run_id`; every shard has its own `execution_id` and sends `run.start`, its tests (`test.begin`, `step.begin`, `step.end`, `test.end`) and its own `run.end`.

| `--workload` | shape                                                         | messages with 2 shards |
| ------------ | ------------------------------------------------------------- | ---------------------- |
| `w1`         | 100 tests × 10 steps, nesting depth ≤ 3                       | 2,204                  |
| `w2`         | 4 tests × 1000 steps, depth ≤ 8                               | 8,012                  |
| `w3`         | 400 tests without steps                                       | 804                    |
| `heavy`      | 1 test × `--steps 20000`, `--depth 30` (on the first shard)   | 40,006                 |
| `custom`     | whatever `--tests --steps --depth` say                        |                        |

Knobs (all workloads): `--tests --steps --depth --shards --push-prob --seed --tests-per-suite --step-bytes`, `--suite-events` (also send `suite.begin/end`; off by default so the counts above hold), `--retry-fraction F` (flaky tests: fail on attempt 0 with `test.failure`/`test.error` carrying `retry_index=0`, pass on attempt 1 with `retry_index=1`), `--fail-fraction F` (tests that fail on all of `--retries + 1` attempts, every failure carrying its own `retry_index`), `--retries N` (default 1). `loadgen plan <workload flags>` prints the exact message count and the expected outcome without sending anything.

The sender behaves like the Playwright reporter: per-RPC deadline 1 s, up to 3 retries of the same request, then the message is dropped and counted (`send.retries`, `send.drops`). A run with drops is still verified against the full workload; the verifier prints a warning, because its failures can be a consequence of the drops.

## What is measured

| mode                       | processors start    | throughput =                                                                                          |
| -------------------------- | ------------------- | ----------------------------------------------------------------------------------------------------- |
| `--mode backlog` (default) | after the send ends | messages / **processing seconds**: first observed consumption progress to drained (excludes processor start-up and the 1 s stability window) |
| `--mode live`              | before the send     | messages / (send start to drained)                                                                    |

`drain` polls every JetStream durable of the stream whose name **starts with** `--consumer` (default `processor`, so the legacy durable and the per-partition durables `processor-pNN` are all awaited) until `num_pending == 0` and `num_ack_pending == 0` for all of them for 1 s. `--expect-consumers auto` makes `run.sh` wait for as many durables as the build under test creates before it counts a drained state as final. The dead-letter count is read from the processor's DLQ subject (`NATS_DLQ_SUBJECT`, default `tests.events.v1.dlq`).

Publish latency (p50/p95/p99/max) covers every acknowledged RPC; failed attempts show up in `send.retries` and `send.drops`.

`messages` counts the events the reporter sends, one per RPC, so numbers stay comparable between builds. `drain.stream_messages` is what the stream holds in the end; a partitioned build fans every `run.end` out to all partitions (P−1 extra messages per shard, e.g. 2 shards × 63 = 126 at 64 partitions). `drain.redeliveries` is the number of deliveries beyond one per stream message.

### Effective RTT (`--rtt-ms`)

`--rtt-ms 3` puts one TCP delay proxy in front of PostgreSQL and one in front of MongoDB for the processors only and **calibrates the one-way delay until the effective round trip, measured through the proxy and the Docker port mapping, is 3 ms ± 0.5 ms**. The measured values are in the result (`rtt.pg_ms`, `rtt.mongo_ms`). Local round trips are 0.1-0.2 ms. The `rtt` subcommand does the same by hand.

## Verification (`verify`)

The verifier regenerates the workload from the same flags (or `--send-result FILE`) and reads PostgreSQL. One line per check (`PASS|FAIL|SKIP <check> <detail>`), then a JSON summary; the exit status is non-zero on any FAIL. Verification waits up to `--verify-wait` (default 30 s) for the state to settle.

| check                | meaning                                                                                                                       |
| -------------------- | ----------------------------------------------------------------------------------------------------------------------------- |
| `a.tests`            | every generated test exists exactly once with the expected terminal status (passed, failed, flaky) and attempt count          |
| `b.steps`            | per attempt: `steps_count`, total nested step count, maximum depth, parent/child structure identical to the generated tree, every step ended, children in begin order |
| `c.failures-attached`| failures/errors sit on the attempt whose `retry_index` they carry                                                             |
| `d.run-stats`        | the `run_stats` row equals a recompute from the `tests` rows                                                                  |
| `e.run-end`          | the run and every shard execution are ended and finalized, exactly once each                                                  |
| `f.dlq`              | the dead-letter subject is empty                                                                                              |
| `g.backlog`          | no durable has pending or unacknowledged messages                                                                             |

**Known baseline bug.** Builds before the `retry_index` fix attached every `test.failure`/`test.error` to attempt 0, so check c fails for any workload with `--fail-fraction`/`--retry-fraction` on such a build. With `--expect-retry-fix=false` (`auto` in `run.sh`: false when the source tree still contains the hard-coded index) it is printed as `FAIL (known-baseline-bug)` and does not fail the run. The current tree passes the retry index through.

## Result record

`run.sh` prints the table (`RESULT <key> <value>` lines) and ONE JSON line per iteration on stdout (everything else is on stderr), and appends the JSON line to `--results FILE`. The schema is `observer.loadtest.result/v1`; key fields:

| field                                  | meaning                                                           |
| -------------------------------------- | ----------------------------------------------------------------- |
| `build`, `workload`, `shards`, `replicas`, `workers`, `partitions`, `mode` | what was run (`null` = the build's default; `partitions: 0` = legacy subjects) |
| `rtt`                                  | target and measured effective RTT to PostgreSQL and MongoDB       |
| `messages`, `send`                     | events sent; send seconds, acked, retries, drops, latency percentiles |
| `drain`                                | processing seconds, msg/s, `timed_out`, consumers, redeliveries, `stream_messages` |
| `throughput_msg_s`, `e2e_seconds`, `e2e_msg_s` | headline throughput and end-to-end figures               |
| `verify`                               | pass/fail counts, failed and known-baseline checks                |
| `dlq`, `processor_restarts`, `kill_*`  | dead letters and crash-test details                               |
| `ok`, `notes`                          | overall verdict; non-zero exit when false (drain timed out, a check FAILED, sends aborted, or a requested kill never happened) |

```bash
jq -r '[.build.id,.workload.name,.replicas,.throughput_msg_s,.ok]|@tsv' results.jsonl
```

## Options of `run.sh` (see `--help` for all)

| option (env)                                                  | meaning                                                                                     |
| ------------------------------------------------------------- | ------------------------------------------------------------------------------------------- |
| `--workload` (`WORKLOAD`), `--shards` (`SHARDS`), `--tests --steps --depth --seed ...` | workload, see above                                                   |
| `--replicas` (`REPLICAS`)                                     | processor processes (each gets its own free `METRICS_PORT`/`HEALTH_PORT`)                   |
| `--workers` (`WORKERS`)                                       | exported as `PROCESSOR_WORKERS`                                                             |
| `--partitions` (`PARTITIONS`)                                 | exported as `NATS_PARTITIONS` to ingestion and processors. `0` = legacy subjects: ingestion publishes the unpartitioned subjects, processors get no `NATS_PARTITIONS` (a partitioned processor drains the legacy subjects through its legacy durable) |
| `--rtt-ms` (`RTT_MS`)                                         | effective RTT to PostgreSQL and MongoDB                                                     |
| `--mode backlog\|live`                                        | see "What is measured"                                                                      |
| `--src DIR`                                                   | build the services from another source tree; the harness itself always comes from this checkout |
| `--build-id ID`                                               | build id for trees that are not git checkouts; default git short hash + dirty flag          |
| `--no-build`                                                  | reuse the binaries built by an earlier run                                                  |
| `--repeat N`, `--results FILE`, `--label TEXT`                | N iterations, each with a clean reset; append the JSON lines to FILE                        |
| `--kill-after S --kill-signal KILL\|TERM`                     | signal processor 1 S seconds after the load starts, wait for it to exit, restart it right away (crash / graceful restart test) |
| `--ack-wait DUR`                                              | `NATS_ACK_WAIT` (30 s in the harness by default; use about 5 s for kill runs)               |
| `--scrape-metrics`                                            | best effort: scrape each service's `/metrics` into the run directory                        |
| `--processor-env K=V`, `--ingestion-env K=V`                  | extra environment (repeatable)                                                              |
| `--keep-infra`, `--infra-env FILE`, `--down`                  | reuse the containers across runs                                                            |
| `--keep-logs`                                                 | keep `/tmp/obs-loadtest/run-<pid>/` (service logs, per-phase JSON); kept automatically on failure |

Every option can also come from the environment (bare names for the six above, `LOADTEST_<OPTION>` for the others); flags win. The services start with a minimal environment (`env -i`): only what the harness sets reaches them. Ingestion runs in its default local mode (no auth). Everything the script creates lives under `/tmp/obs-loadtest/`; nothing is written into the repo.

### Reusing infrastructure

```bash
scripts/loadtest/run.sh --keep-infra --infra-env /tmp/obs-loadtest/infra.env --workload w1   # creates it
scripts/loadtest/run.sh --infra-env /tmp/obs-loadtest/infra.env --workload w3 --replicas 2   # reuses it
scripts/loadtest/run.sh --down --infra-env /tmp/obs-loadtest/infra.env                       # removes it
LOADTEST_KEEP_INFRA=1 INFRA_ENV=/tmp/obs-loadtest/infra.env mise run loadtest
INFRA_ENV=/tmp/obs-loadtest/infra.env mise run loadtest:down
```

The env file records the connection details; a lock keeps concurrent runs from sharing one infrastructure. Every run starts with `reset` (stream, tables, Mongo collections), so reuse is safe between runs. `migrate up` of the build under test runs on every invocation: use a fresh infrastructure per build rather than alternating builds with different schemas.

## Measuring a baseline commit

`--src` supports both current snapshots with `components/` and older snapshots with `cmd/`.

Measure an exact commit from a snapshot (no index or working tree is touched):

```bash
mkdir -p /tmp/obs-loadtest/base && git archive HEAD | tar -x -C /tmp/obs-loadtest/base
scripts/loadtest/run.sh --src /tmp/obs-loadtest/base --build-id "$(git rev-parse --short HEAD)" \
  --workload w1 --shards 2 --replicas 1 --rtt-ms 3 --results /tmp/baseline.jsonl
```

Results are only comparable on the same host and under the same load. Repeat (`--repeat 3`) and compare medians. Baseline figures of the unpartitioned processor and the acceptance results are in [processor throughput](../../docs/PROCESSOR_THROUGHPUT.md). On the unpartitioned baseline, `--replicas 2` leaves tests in `RUNNING` and a `KILL` crash run fails verification; that is what the partitioned design addresses.

## The subcommands

`go run ./tests/loadgen <command> --help` documents every flag.

| command            | purpose                                                                                                         |
| ------------------ | --------------------------------------------------------------------------------------------------------------- |
| `send`             | N sequential shards against `--target` (ingestion gRPC address, env `INGESTION_ADDR`); `--out FILE` records latency, retries, drops and timing |
| `drain`            | wait until the durables named `--consumer*` are empty, report time-to-drain, msg/s and the DLQ count            |
| `verify`           | the checks above against `--dsn` (env `POSTGRES_DSN`), `--nats-url` for checks f and g                          |
| `reset`            | delete the stream, truncate every PostgreSQL table except `schema_migrations`, drop the Mongo collections `live_step_buffers` and `live_steps`; refuses non-loopback hosts without `--force` |
| `plan`             | offline: message count and expected outcome of a workload                                                       |
| `delayproxy`       | TCP proxy with a fixed one-way delay per direction                                                              |
| `rtt`              | measure the effective RTT to `--pg-dsn` and `--mongo-uri`; `--calibrate 3ms` searches the delays that give 3 ms |
| `report`           | merge the phase files of a run into the table and the JSON line (what `run.sh` calls)                           |
| `wait`, `freeport` | readiness probes and free-port allocation used by `run.sh`                                                      |

By hand, against a stack you started yourself (for example `docker compose --profile dist up`). `reset` is destructive: only run it against a disposable stack.

```bash
go run ./tests/loadgen reset  --nats-url nats://localhost:4222 --dsn "$POSTGRES_DSN" --mongo-uri "$MONGODB_URI"
go run ./tests/loadgen send   --workload w1 --shards 2 --target localhost:50051 --out /tmp/send.json
go run ./tests/loadgen drain  --nats-url nats://localhost:4222 --send-result /tmp/send.json --out /tmp/drain.json
go run ./tests/loadgen verify --send-result /tmp/send.json --dsn "$POSTGRES_DSN" --nats-url nats://localhost:4222
```

## Troubleshooting

- Leftovers after a hard kill of the script (`kill -9`): `docker rm -f -v $(docker ps -aq --filter name=obs-loadtest-)`, and `rm -rf /tmp/obs-loadtest/run-* /tmp/obs-loadtest/infra-*`.
- A failed run keeps `/tmp/obs-loadtest/run-<pid>/iter-N/` with `ingestion.log`, `processor-<n>.log` and the JSON of every phase.
- With a partitioned build, "test ... status RUNNING, expected PASSED" means events of one test were applied out of order; "X attempt(s) missing" means they were not applied at all (check the processor logs and `dlq`).

## Layout of the package

`workload.go` (deterministic generator), `send.go`, `drain.go`, `verify.go` + `verify_tree.go` (checks, tree comparison), `reset.go`, `delayproxy.go`, `rtt.go`, `report.go` (result schema and table), `wait.go`, `plan.go`, `main.go` (command dispatch), `common.go`, `flags.go`, `model.go`. Unit tests (`go test ./tests/loadgen/`) cover the generator (message counts 2,204 / 8,012 / 804, determinism), the tree comparison, the verifier's checks against in-memory fixtures, the drain tracker, the delay proxy and the report verdicts; they need no Docker.
