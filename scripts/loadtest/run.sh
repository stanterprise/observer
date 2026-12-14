#!/usr/bin/env bash
#
# scripts/loadtest/run.sh - load and integrity harness for the Observer processor.
#
# Builds the services, starts NATS JetStream, PostgreSQL and MongoDB in Docker,
# drives the real ingestion gRPC server with a deterministic workload
# (tests/loadgen), waits until the processors have drained the stream, verifies
# the persisted data and prints a result table plus one JSON line. Everything
# that was started is removed on exit. Run with --help for the options.
#
# Written for bash 3.2 (the macOS default): no associative arrays, no mapfile.

set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd "$SCRIPT_DIR/../.." && pwd)"

# ---------------------------------------------------------------------------
# helpers
# ---------------------------------------------------------------------------

log() { printf '[loadtest] %s\n' "$*" >&2; }
warn() { printf '[loadtest] WARNING: %s\n' "$*" >&2; }
die() {
  printf '[loadtest] ERROR: %s\n' "$*" >&2
  exit 1
}
usage_err() {
  printf 'run.sh: %s (see --help)\n' "$*" >&2
  exit 2
}

truthy() {
  case "${1:-}" in
    1 | true | TRUE | True | yes | YES | on | ON) return 0 ;;
  esac
  return 1
}
is_uint() {
  case "${1:-}" in
    '' | *[!0-9]*) return 1 ;;
  esac
  return 0
}
is_decimal() {
  case "${1:-}" in
    '' | . | *[!0-9.]* | *.*.*) return 1 ;;
  esac
  return 0
}
gt_zero() { awk -v v="${1:-0}" 'BEGIN { exit !(v + 0 > 0) }'; }

usage() {
  cat <<'EOF'
usage: scripts/loadtest/run.sh [options]

Builds the Observer services, starts NATS JetStream, PostgreSQL and MongoDB in
Docker on random loopback ports (containers obs-loadtest-<pid>-*), drives the
REAL ingestion gRPC server with a deterministic workload, waits until the
processors have drained the stream, verifies the persisted data and prints a
result table plus one JSON line (observer.loadtest.result/v1). Everything that
was started is removed on exit, also on failure and Ctrl-C.

stdout carries the result table and the JSON line of every iteration, all other
output (progress, logs, the PASS/FAIL lines of the verifier) goes to stderr.

Every option has an environment variable: WORKLOAD, SHARDS, REPLICAS, WORKERS,
PARTITIONS and RTT_MS use their bare names, all others LOADTEST_<OPTION> (upper
case, dashes become underscores: LOADTEST_KEEP_INFRA=1). Flags win over the
environment. Both "--opt value" and "--opt=value" work. The repeatable options
(--send-arg, --drain-arg, --verify-arg, --reset-arg, --processor-env,
--ingestion-env) have no environment variable.

Workload (forwarded to "go run ./tests/loadgen send"; see its --help)
  --workload NAME      w1 = 100 tests x 10 steps, depth <= 3 (2,204 messages with
                       2 shards), w2 = 4 tests x 1000 steps, depth <= 8 (8,012),
                       w3 = 400 tests without steps (804), heavy = one test with
                       --steps 20000 --depth 30, custom. Default: w1
  --shards N           independent sequential senders, one execution each.
                       Default: 2
  --tests N, --steps N, --depth N
                       override the preset
  --retry-fraction F   fraction of tests that fail on attempt 0 (retry_index 0)
                       and pass on attempt 1 (retry_index 1): flaky tests
  --fail-fraction F    fraction of tests that fail on every attempt
  --retries N          retries allowed per failing test (loadgen default 1)
  --tests-per-suite N  tests per suite (0 = one suite per shard)
  --seed N             the same seed always generates the same workload
  --step-bytes N       pad every step.begin description with N bytes
  --push-prob P        probability that the next step nests below the current one
  --suite-events       also send suite.begin/suite.end (adds 2 messages per suite)
  --send-arg ARG       extra argument for "loadgen send" (repeatable)

Execution
  --mode MODE          backlog (default): the processors start after the send and
                       drain the backlog, the throughput is measured while they
                       process it. live: the processors run during the send and
                       the throughput is messages / (send start .. drain end)
  --replicas N         processor processes. Default: 1
  --workers N          exported as PROCESSOR_WORKERS (default: the build's own)
  --partitions N       exported as NATS_PARTITIONS to ingestion AND the processors.
                       0 = legacy subjects: ingestion publishes the unpartitioned
                       subjects and the processors get no NATS_PARTITIONS (a
                       partitioned processor rejects 0 and drains the legacy
                       subjects through its legacy durable).
                       Default: the build's own
  --rtt-ms MS          effective round trip time added between the processors and
                       PostgreSQL/MongoDB (delay proxies, calibrated and measured
                       through the Docker port mapping; "3" means a MEASURED
                       effective RTT of about 3 ms, not a nominal 3 ms).
                       Default: 0 = direct
  --ack-wait DUR       exported as NATS_ACK_WAIT: how long NATS waits before it
                       redelivers a message a killed processor never acked
  --processor-env K=V  additional environment for every processor (repeatable)
  --ingestion-env K=V  additional environment for ingestion (repeatable)
  --expect-consumers N|auto
                       JetStream durables (name prefix "processor") that must
                       exist before a drain can finish. auto = the partition
                       count when the build is partitioned, else 1. Default: auto
  --drain-timeout DUR  give up draining after DUR. Default: 10m
  --verify-wait DUR    how long the verifier waits for the final state to settle.
                       After a drain that failed (timeout, every processor dead)
                       the verifier waits 2s only, because nothing will settle.
                       Default: 30s
  --expect-retry-fix true|false|auto
                       whether failures must be attached to the attempt of their
                       retry_index. auto = false when the build still hard-codes
                       retry index 0 in components/processor/internal/consumer/nats_test_handlers.go (the
                       check is then reported as "FAIL (known-baseline-bug)" and
                       does not fail the run). Default: auto
  --no-verify          skip the integrity verifier
  --drain-arg ARG, --verify-arg ARG, --reset-arg ARG
                       extra argument for "loadgen drain|verify|reset" (repeatable)

Failure injection and metrics
  --kill-after SEC     SEC seconds after the processors start consuming (live
                       mode: after the send starts) crash or stop processor 1
                       and restart it at once (acceptance criterion A4). A run in
                       which the kill never happened is reported as not OK
  --kill-signal SIG    KILL (crash, default) or TERM (graceful restart)
  --scrape-metrics     best effort: curl /metrics of ingestion and of every
                       processor (METRICS_PORT) into the iteration directory,
                       which is then kept. Ignored when nothing is served

Build and infrastructure
  --src DIR            build ingestion, processor and migrate from DIR instead of
                       this checkout, e.g. an unmodified HEAD export:
                         mkdir -p /tmp/obs-loadtest/base
                         git archive HEAD | tar -x -C /tmp/obs-loadtest/base
                       tests/loadgen itself is always built from this checkout
  --build-id ID        build id for the result (default: git short hash of --src
                       when it is a git checkout, else nogit:<dirname>)
  --no-build           reuse the binaries of a previous run (same --src)
  --keep-infra         keep NATS/PostgreSQL/MongoDB after the run and write the
                       connection details to <dir>/infra.env; the next run with
                       --keep-infra or --infra-env reuses them
  --infra-env FILE     reuse the infrastructure described by FILE, or create it
                       and keep it when FILE does not exist (implies --keep-infra)
  --down               remove the infrastructure of --infra-env (default
                       <dir>/infra.env) and exit
  --lock-wait SEC      wait up to SEC seconds for another run that uses the same
                       --infra-env (otherwise fail at once). Default: 0
  --nats-image IMG     default nats:2.10.26-alpine (config: nats-server.conf of
                       --src, 48 MiB max_payload, JetStream)
  --postgres-image IMG default postgres:16
  --mongo-image IMG    default mongo:7.0
  --pg-args ARGS       extra postgres server arguments, e.g. "-c fsync=off"
                       (max_connections=500 is always set)

Output
  --repeat N           run the workload N times on the same infrastructure, each
                       iteration starting from a reset. Default: 1
  --results FILE       append the JSON line of every iteration to FILE
  --label TEXT         free text stored in every result
  --keep-logs          keep the run directory (logs, result files) on success
  --dir DIR            working directory. Default: /tmp/obs-loadtest
  -h, --help           this text

Verification (loadgen verify; one PASS|FAIL|SKIP line per check on stderr)
  a.tests              every generated test exists once with the expected status
                       and attempt count
  b.steps              per attempt: steps_count (= top-level steps), nested step
                       count, max depth, parent/child structure, end data, order
  c.failures-attached  failures and errors sit on the attempt of their retry_index
  d.run-stats          run_stats equals a recompute from the tests rows
  e.run-end            the run and every shard execution are ended exactly once
  f.dlq                the dead-letter subject is empty
  g.backlog            no durable has pending or unacknowledged messages

Result JSON (schema observer.loadtest.result/v1, the Result type in
tests/loadgen/report.go): build{id,dirty,src}, workload{name,seed,tests,steps,
depth,...}, shards, replicas, workers, partitions, mode, rtt{target_ms,pg_ms,
mongo_ms,...}, messages, send{seconds,msg_per_s,retries,drops,p50_ms,p95_ms,
p99_ms,max_ms}, drain{seconds,processing_seconds,msg_per_s,timed_out,consumers,
redeliveries,peak_redelivered,stream_messages}, throughput_msg_s, e2e_seconds,
e2e_msg_s, verify{pass,fail,known_baseline_bug,failed,known,...}, dlq,
processor_restarts, kill_after_seconds, kill_signal, host_cpus, ok, notes.

Exit status: 0 = every iteration OK (drained, verified), 1 = an iteration failed
or the harness could not run, 2 = usage error, 130 = interrupted.

Examples
  scripts/loadtest/run.sh
  scripts/loadtest/run.sh --workload w2 --shards 2 --replicas 2 --workers 8 --rtt-ms 3
  scripts/loadtest/run.sh --src /tmp/obs-loadtest/base --build-id d28acb7 --rtt-ms 3
  WORKLOAD=w3 PARTITIONS=64 scripts/loadtest/run.sh --repeat 3 --results /tmp/results.jsonl
  scripts/loadtest/run.sh --kill-after 8 --kill-signal KILL --ack-wait 5s --workload w2
  scripts/loadtest/run.sh --infra-env /tmp/obs-loadtest/infra.env --repeat 5
  scripts/loadtest/run.sh --down --infra-env /tmp/obs-loadtest/infra.env

mise: WORKLOAD=w2 REPLICAS=2 RTT_MS=3 mise run loadtest ; mise run loadtest:down
EOF
}

# ---------------------------------------------------------------------------
# options
# ---------------------------------------------------------------------------

WORKLOAD="${WORKLOAD:-w1}"
SHARDS="${SHARDS:-2}"
REPLICAS="${REPLICAS:-1}"
WORKERS="${WORKERS:-}"
PARTITIONS="${PARTITIONS:-}"
RTT_MS="${RTT_MS:-0}"

TESTS="${LOADTEST_TESTS:-}"
STEPS="${LOADTEST_STEPS:-}"
DEPTH="${LOADTEST_DEPTH:-}"
RETRY_FRACTION="${LOADTEST_RETRY_FRACTION:-}"
FAIL_FRACTION="${LOADTEST_FAIL_FRACTION:-}"
RETRIES="${LOADTEST_RETRIES:-}"
TESTS_PER_SUITE="${LOADTEST_TESTS_PER_SUITE:-}"
SEED="${LOADTEST_SEED:-}"
STEP_BYTES="${LOADTEST_STEP_BYTES:-}"
PUSH_PROB="${LOADTEST_PUSH_PROB:-}"
SUITE_EVENTS="${LOADTEST_SUITE_EVENTS:-0}"
SEND_ARGS=()
DRAIN_ARGS=()
VERIFY_ARGS=()
RESET_ARGS=()

MODE="${LOADTEST_MODE:-backlog}"
ACK_WAIT="${LOADTEST_ACK_WAIT:-}"
PROCESSOR_ENV=()
INGESTION_ENV=()
EXPECT_CONSUMERS="${LOADTEST_EXPECT_CONSUMERS:-auto}"
DRAIN_TIMEOUT="${LOADTEST_DRAIN_TIMEOUT:-10m}"
VERIFY_WAIT="${LOADTEST_VERIFY_WAIT:-30s}"
EXPECT_RETRY_FIX="${LOADTEST_EXPECT_RETRY_FIX:-auto}"
NO_VERIFY="${LOADTEST_NO_VERIFY:-0}"

KILL_AFTER="${LOADTEST_KILL_AFTER:-}"
KILL_SIGNAL="${LOADTEST_KILL_SIGNAL:-KILL}"
SCRAPE_METRICS="${LOADTEST_SCRAPE_METRICS:-0}"

SRC="${LOADTEST_SRC:-}"
BUILD_ID="${LOADTEST_BUILD_ID:-}"
NO_BUILD="${LOADTEST_NO_BUILD:-0}"
KEEP_INFRA="${LOADTEST_KEEP_INFRA:-0}"
INFRA_ENV="${LOADTEST_INFRA_ENV:-}"
DOWN="${LOADTEST_DOWN:-0}"
LOCK_WAIT="${LOADTEST_LOCK_WAIT:-0}"
NATS_IMAGE="${LOADTEST_NATS_IMAGE:-nats:2.10.26-alpine}"
POSTGRES_IMAGE="${LOADTEST_POSTGRES_IMAGE:-postgres:16}"
MONGO_IMAGE="${LOADTEST_MONGO_IMAGE:-mongo:7.0}"
PG_ARGS="${LOADTEST_PG_ARGS:-}"

REPEAT="${LOADTEST_REPEAT:-1}"
RESULTS="${LOADTEST_RESULTS:-}"
LABEL="${LOADTEST_LABEL:-}"
KEEP_LOGS="${LOADTEST_KEEP_LOGS:-0}"
OBS_ROOT="${LOADTEST_DIR:-/tmp/obs-loadtest}"

need_val() {
  if [ "$#" -lt 2 ]; then usage_err "option $1 requires a value"; fi
  case "$1" in
    --send-arg | --drain-arg | --verify-arg | --reset-arg | --pg-args) ;; # values are flags
    *)
      case "$2" in
        --*) usage_err "option $1 requires a value, but the next argument is the option $2" ;;
      esac
      ;;
  esac
}
need_kv() {
  case "$2" in
    [A-Za-z_]*=*) ;;
    *) usage_err "$1 expects KEY=VALUE, got: $2" ;;
  esac
}

parse_args() {
  local opt val
  while [ "$#" -gt 0 ]; do
    case "$1" in
      --*=*)
        opt="${1%%=*}"
        val="${1#*=}"
        case "$opt" in
          --keep-infra | --down | --no-build | --no-verify | --scrape-metrics | --keep-logs | --suite-events | --help)
            usage_err "option $opt does not take a value"
            ;;
        esac
        shift
        set -- "$opt" "$val" "$@"
        continue
        ;;
    esac
    case "$1" in
      -h | --help) usage; exit 0 ;;
      --workload) need_val "$@"; WORKLOAD="$2"; shift 2 ;;
      --shards) need_val "$@"; SHARDS="$2"; shift 2 ;;
      --tests) need_val "$@"; TESTS="$2"; shift 2 ;;
      --steps) need_val "$@"; STEPS="$2"; shift 2 ;;
      --depth) need_val "$@"; DEPTH="$2"; shift 2 ;;
      --retry-fraction) need_val "$@"; RETRY_FRACTION="$2"; shift 2 ;;
      --fail-fraction) need_val "$@"; FAIL_FRACTION="$2"; shift 2 ;;
      --retries) need_val "$@"; RETRIES="$2"; shift 2 ;;
      --tests-per-suite) need_val "$@"; TESTS_PER_SUITE="$2"; shift 2 ;;
      --seed) need_val "$@"; SEED="$2"; shift 2 ;;
      --step-bytes) need_val "$@"; STEP_BYTES="$2"; shift 2 ;;
      --push-prob) need_val "$@"; PUSH_PROB="$2"; shift 2 ;;
      --suite-events) SUITE_EVENTS=1; shift ;;
      --send-arg) need_val "$@"; SEND_ARGS+=("$2"); shift 2 ;;
      --drain-arg) need_val "$@"; DRAIN_ARGS+=("$2"); shift 2 ;;
      --verify-arg) need_val "$@"; VERIFY_ARGS+=("$2"); shift 2 ;;
      --reset-arg) need_val "$@"; RESET_ARGS+=("$2"); shift 2 ;;
      --mode) need_val "$@"; MODE="$2"; shift 2 ;;
      --replicas) need_val "$@"; REPLICAS="$2"; shift 2 ;;
      --workers) need_val "$@"; WORKERS="$2"; shift 2 ;;
      --partitions) need_val "$@"; PARTITIONS="$2"; shift 2 ;;
      --rtt-ms) need_val "$@"; RTT_MS="$2"; shift 2 ;;
      --ack-wait) need_val "$@"; ACK_WAIT="$2"; shift 2 ;;
      --processor-env) need_val "$@"; need_kv "$1" "$2"; PROCESSOR_ENV+=("$2"); shift 2 ;;
      --ingestion-env) need_val "$@"; need_kv "$1" "$2"; INGESTION_ENV+=("$2"); shift 2 ;;
      --expect-consumers) need_val "$@"; EXPECT_CONSUMERS="$2"; shift 2 ;;
      --drain-timeout) need_val "$@"; DRAIN_TIMEOUT="$2"; shift 2 ;;
      --verify-wait) need_val "$@"; VERIFY_WAIT="$2"; shift 2 ;;
      --expect-retry-fix) need_val "$@"; EXPECT_RETRY_FIX="$2"; shift 2 ;;
      --no-verify) NO_VERIFY=1; shift ;;
      --kill-after) need_val "$@"; KILL_AFTER="$2"; shift 2 ;;
      --kill-signal) need_val "$@"; KILL_SIGNAL="$2"; shift 2 ;;
      --scrape-metrics) SCRAPE_METRICS=1; shift ;;
      --src) need_val "$@"; SRC="$2"; shift 2 ;;
      --build-id) need_val "$@"; BUILD_ID="$2"; shift 2 ;;
      --no-build) NO_BUILD=1; shift ;;
      --keep-infra) KEEP_INFRA=1; shift ;;
      --infra-env) need_val "$@"; INFRA_ENV="$2"; shift 2 ;;
      --down) DOWN=1; shift ;;
      --lock-wait) need_val "$@"; LOCK_WAIT="$2"; shift 2 ;;
      --nats-image) need_val "$@"; NATS_IMAGE="$2"; shift 2 ;;
      --postgres-image) need_val "$@"; POSTGRES_IMAGE="$2"; shift 2 ;;
      --mongo-image) need_val "$@"; MONGO_IMAGE="$2"; shift 2 ;;
      --pg-args) need_val "$@"; PG_ARGS="$2"; shift 2 ;;
      --repeat) need_val "$@"; REPEAT="$2"; shift 2 ;;
      --results) need_val "$@"; RESULTS="$2"; shift 2 ;;
      --label) need_val "$@"; LABEL="$2"; shift 2 ;;
      --keep-logs) KEEP_LOGS=1; shift ;;
      --dir) need_val "$@"; OBS_ROOT="$2"; shift 2 ;;
      *) usage_err "unknown argument: $1" ;;
    esac
  done
}

abs_path() { # abs_path <path>: the path made absolute (it need not exist)
  case "$1" in
    /*) printf '%s\n' "$1" ;;
    *) printf '%s/%s\n' "$PWD" "$1" ;;
  esac
}

# env_override <VAR> <default>: the value of VAR given through --processor-env or
# --ingestion-env, else the default. Keeps drain/verify/reset on the stream and
# consumer names the services really use.
env_override() {
  local kv val="$2"
  for kv in ${PROCESSOR_ENV[@]+"${PROCESSOR_ENV[@]}"} ${INGESTION_ENV[@]+"${INGESTION_ENV[@]}"}; do
    case "$kv" in
      "$1="*) val="${kv#"$1="}" ;;
    esac
  done
  printf '%s' "$val"
}

validate_args() {
  case "$MODE" in
    backlog | live) ;;
    *) usage_err "--mode must be backlog or live" ;;
  esac
  if ! is_uint "$REPLICAS" || [ "$REPLICAS" -lt 1 ]; then
    usage_err "--replicas must be a positive integer"
  fi
  if [ -n "$WORKERS" ]; then
    if ! is_uint "$WORKERS" || [ "$WORKERS" -lt 1 ]; then usage_err "--workers must be a positive integer"; fi
  fi
  if [ -n "$PARTITIONS" ]; then
    if ! is_uint "$PARTITIONS"; then usage_err "--partitions must be a non-negative integer (0 = legacy subjects)"; fi
  fi
  if ! is_decimal "$RTT_MS"; then usage_err "--rtt-ms must be a non-negative number"; fi
  if ! is_uint "$REPEAT" || [ "$REPEAT" -lt 1 ]; then usage_err "--repeat must be a positive integer"; fi
  if ! is_uint "$LOCK_WAIT"; then usage_err "--lock-wait must be a non-negative number of seconds"; fi
  if [ -n "$KILL_AFTER" ]; then
    if ! is_decimal "$KILL_AFTER"; then usage_err "--kill-after must be a number of seconds"; fi
    if ! gt_zero "$KILL_AFTER"; then KILL_AFTER=""; fi
  fi
  KILL_SIGNAL="$(printf '%s' "$KILL_SIGNAL" | tr '[:lower:]' '[:upper:]')"
  KILL_SIGNAL="${KILL_SIGNAL#SIG}"
  case "$KILL_SIGNAL" in
    KILL | TERM) ;;
    *) usage_err "--kill-signal must be KILL or TERM" ;;
  esac
  case "$EXPECT_RETRY_FIX" in
    true | false | auto) ;;
    *) usage_err "--expect-retry-fix must be true, false or auto" ;;
  esac
  if [ "$EXPECT_CONSUMERS" != auto ]; then
    if ! is_uint "$EXPECT_CONSUMERS" || [ "$EXPECT_CONSUMERS" -lt 1 ]; then
      usage_err "--expect-consumers must be a positive integer or auto"
    fi
  fi

  if [ -z "$SRC" ]; then SRC="$REPO_ROOT"; fi
  SRC="$(cd "$SRC" 2>/dev/null && pwd)" || usage_err "--src: no such directory"
  if truthy "$KEEP_INFRA" && [ -z "$INFRA_ENV" ]; then INFRA_ENV="$OBS_ROOT/infra.env"; fi
  OBS_ROOT="$(abs_path "$OBS_ROOT")"
  if [ -n "$INFRA_ENV" ]; then INFRA_ENV="$(abs_path "$INFRA_ENV")"; fi
  if [ -n "$RESULTS" ]; then RESULTS="$(abs_path "$RESULTS")"; fi

  WL_ARGS=(--workload "$WORKLOAD" --shards "$SHARDS")
  if [ -n "$TESTS" ]; then WL_ARGS+=(--tests "$TESTS"); fi
  if [ -n "$STEPS" ]; then WL_ARGS+=(--steps "$STEPS"); fi
  if [ -n "$DEPTH" ]; then WL_ARGS+=(--depth "$DEPTH"); fi
  if [ -n "$RETRY_FRACTION" ]; then WL_ARGS+=(--retry-fraction "$RETRY_FRACTION"); fi
  if [ -n "$FAIL_FRACTION" ]; then WL_ARGS+=(--fail-fraction "$FAIL_FRACTION"); fi
  if [ -n "$RETRIES" ]; then WL_ARGS+=(--retries "$RETRIES"); fi
  if [ -n "$TESTS_PER_SUITE" ]; then WL_ARGS+=(--tests-per-suite "$TESTS_PER_SUITE"); fi
  if [ -n "$SEED" ]; then WL_ARGS+=(--seed "$SEED"); fi
  if [ -n "$STEP_BYTES" ]; then WL_ARGS+=(--step-bytes "$STEP_BYTES"); fi
  if [ -n "$PUSH_PROB" ]; then WL_ARGS+=(--push-prob "$PUSH_PROB"); fi
  if truthy "$SUITE_EVENTS"; then WL_ARGS+=(--suite-events); fi

  STREAM="$(env_override NATS_STREAM tests_events)"
  CONSUMER="$(env_override NATS_CONSUMER processor)"
  DLQ_SUBJECT="$(env_override NATS_DLQ_SUBJECT tests.events.v1.dlq)"
}

# ---------------------------------------------------------------------------
# state
# ---------------------------------------------------------------------------

WL_ARGS=()
STREAM="" CONSUMER="" DLQ_SUBJECT=""
RUN_DIR="" PID_DIR="" BIN_ROOT="" SVC_BIN="" LOADGEN=""
BUILD_DIRTY=false
INFRA_DIR="" INFRA_OWNED=0 INFRA_KEEP=0 LOCK_DIR=""
CONTAINERS=()
C_NATS="" C_PG="" C_MONGO=""
NATS_URL="" PG_ADDR="" MONGO_ADDR="" PG_DSN="" MONGO_URI=""
PROC_PG_ADDR="" PROC_MONGO_ADDR="" PG_DELAY_MS=0 MONGO_DELAY_MS=0
PORTS=()
ING_PORT="" ING_HEALTH="" ING_METRICS=""
EXPECT_N=1 RETRY_FIX=true
KILLER_PID="" DRAIN_PID=""
NOTES=()
CMD=()
LAST_PROXY_ADDR=""
# Seconds a service gets to stop after SIGTERM before it is killed. A Ctrl-C or
# SIGTERM of the harness lowers it: the run is discarded and the terminal's
# group signal has already taken the delay proxies away from under the services.
STOP_GRACE=10
# ---------------------------------------------------------------------------
# processes
# ---------------------------------------------------------------------------

pid_of() { cat "$PID_DIR/$1" 2>/dev/null || true; }

# is_alive <pid>: running (a zombie that was not reaped yet counts as dead).
is_alive() {
  local pid="${1:-}" st
  if [ -z "$pid" ]; then return 1; fi
  kill -0 "$pid" 2>/dev/null || return 1
  st="$(ps -o stat= -p "$pid" 2>/dev/null || true)"
  case "$st" in
    '' | Z*) return 1 ;;
  esac
  return 0
}

# spawn_bg <name> <stdout file> [stderr file]: run CMD in the background, detached
# from job control, and record its pid in $PID_DIR/<name>.
spawn_bg() {
  local name="$1" out="$2" err="${3:-$2}"
  "${CMD[@]}" >>"$out" 2>>"$err" </dev/null &
  local pid=$!
  disown "$pid" 2>/dev/null || true
  printf '%s\n' "$pid" >"$PID_DIR/$name"
}

# registered <glob>: names of the registered processes that match the glob.
registered() {
  local f
  for f in "$PID_DIR"/$1; do
    if [ -e "$f" ]; then basename "$f"; fi
  done
}

# stop_names <grace seconds> <name>...: SIGTERM all, wait, SIGKILL the stragglers.
stop_names() {
  local grace="$1" name pid n=0 any
  shift
  if [ "$#" -eq 0 ]; then return 0; fi
  for name in "$@"; do
    pid="$(pid_of "$name")"
    if is_alive "$pid"; then kill -s TERM "$pid" 2>/dev/null || true; fi
  done
  while [ "$n" -lt $((grace * 10)) ]; do
    any=0
    for name in "$@"; do
      if is_alive "$(pid_of "$name")"; then any=1; fi
    done
    if [ "$any" -eq 0 ]; then break; fi
    sleep 0.1
    n=$((n + 1))
  done
  for name in "$@"; do
    pid="$(pid_of "$name")"
    if is_alive "$pid"; then
      warn "$name (pid $pid) did not stop within ${grace}s; sending SIGKILL"
      kill -s KILL "$pid" 2>/dev/null || true
    fi
    rm -f "$PID_DIR/$name"
  done
}

stop_services() {
  local -a processor_names=() ingestion_names=()
  mapfile -t processor_names < <(registered 'processor-*')
  mapfile -t ingestion_names < <(registered 'ingestion')
  stop_names "$STOP_GRACE" "${processor_names[@]}"
  stop_names "$STOP_GRACE" "${ingestion_names[@]}"
}
stop_proxies() {
  local -a proxy_names=()
  mapfile -t proxy_names < <(registered 'proxy-*')
  stop_names 3 "${proxy_names[@]}"
}

tail_log() {
  if [ -f "$1" ]; then
    printf '[loadtest] --- last lines of %s\n' "$1" >&2
    tail -n 20 "$1" >&2 || true
  fi
  return 0
}

# ---------------------------------------------------------------------------
# cleanup
# ---------------------------------------------------------------------------

remove_infra() {
  if [ "${#CONTAINERS[@]}" -gt 0 ]; then
    docker rm -f -v "${CONTAINERS[@]}" >/dev/null 2>&1 || true
  fi
  case "$INFRA_DIR" in
    "$OBS_ROOT"/infra-*) rm -rf "$INFRA_DIR" ;;
  esac
  return 0
}

release_lock() {
  if [ -n "$LOCK_DIR" ]; then
    rm -rf "$LOCK_DIR"
    LOCK_DIR=""
  fi
  return 0
}

cleanup() {
  local rc=$?
  trap - EXIT INT TERM
  set +e
  if [ -n "$KILLER_PID" ]; then kill -s TERM "$KILLER_PID" 2>/dev/null; fi
  if [ -n "$DRAIN_PID" ]; then kill -s TERM "$DRAIN_PID" 2>/dev/null; fi
  stop_services
  stop_proxies
  if [ "$INFRA_OWNED" -eq 1 ] && [ "$INFRA_KEEP" -ne 1 ]; then remove_infra; fi
  release_lock
  case "$RUN_DIR" in
    "$OBS_ROOT"/run-*)
      # A run that failed before it produced anything (a refused lock, a build
      # error) leaves no empty directory behind.
      rmdir "$PID_DIR" "$RUN_DIR" 2>/dev/null
      if [ ! -d "$RUN_DIR" ]; then
        :
      elif [ "$rc" -ne 0 ] || truthy "$KEEP_LOGS" || truthy "$SCRAPE_METRICS"; then
        log "logs and result files kept in $RUN_DIR"
      else
        rm -rf "$RUN_DIR"
      fi
      ;;
  esac
  exit "$rc"
}

# ---------------------------------------------------------------------------
# build
# ---------------------------------------------------------------------------

go_build() { # go_build <module dir> <package> <output>: atomic, never into the tree
  local dir="$1" pkg="$2" out="$3" tmp
  tmp="$out.tmp.$$"
  if (cd "$dir" && go build -buildvcs=false -o "$tmp" "$pkg") >&2; then
    mv -f "$tmp" "$out"
  else
    rm -f "$tmp"
    return 1
  fi
}

build_all() {
  local component_dir="$1" key svc b
  key="$(printf '%s' "$SRC" | cksum | awk '{ print $1 }')"
  SVC_BIN="$BIN_ROOT/$(basename "$SRC")-$key"
  LOADGEN="$BIN_ROOT/loadgen-$(printf '%s' "$REPO_ROOT" | cksum | awk '{ print $1 }')"
  mkdir -p "$SVC_BIN"
  if truthy "$NO_BUILD"; then
    for b in "$LOADGEN" "$SVC_BIN/ingestion" "$SVC_BIN/processor" "$SVC_BIN/migrate"; do
      if [ ! -x "$b" ]; then die "--no-build: $b does not exist; run once without --no-build"; fi
    done
    return 0
  fi
  log "building tests/loadgen from $REPO_ROOT"
  go_build "$REPO_ROOT" ./tests/loadgen "$LOADGEN" || die "building tests/loadgen failed"
  for svc in ingestion processor migrate; do
    log "building $component_dir/$svc from $SRC"
    go_build "$SRC" "./$component_dir/$svc" "$SVC_BIN/$svc" ||
      die "building $component_dir/$svc from $SRC failed. The working tree may be mid-edit: export a snapshot (git archive HEAD | tar -x -C DIR) and pass --src DIR"
  done
}

build_info() {
  local top
  BUILD_DIRTY=false
  top="$(git -C "$SRC" rev-parse --show-toplevel 2>/dev/null || true)"
  if [ -n "$top" ] && [ "$(cd "$top" && pwd -P)" = "$(cd "$SRC" && pwd -P)" ]; then
    if [ -z "$BUILD_ID" ]; then BUILD_ID="$(git -C "$SRC" rev-parse --short HEAD 2>/dev/null || echo unknown)"; fi
    # Read only: GIT_OPTIONAL_LOCKS=0 keeps git status away from the index lock.
    if [ -n "$(GIT_OPTIONAL_LOCKS=0 git -C "$SRC" status --porcelain 2>/dev/null | head -n 1)" ]; then
      BUILD_DIRTY=true
    fi
  fi
  if [ -z "$BUILD_ID" ]; then BUILD_ID="nogit:$(basename "$SRC")"; fi
  log "build $BUILD_ID (dirty=$BUILD_DIRTY) from $SRC"
}

# ---------------------------------------------------------------------------
# infrastructure
# ---------------------------------------------------------------------------

pg_dsn() { printf 'postgres://observer:password@%s/observer?sslmode=disable' "$1"; }
mongo_uri() { printf 'mongodb://%s/observer?directConnection=true' "$1"; }

mapped_port() { # mapped_port <container> <port>/tcp: the random host port
  local out i
  for i in 1 2 3 4 5 6 7 8 9 10; do
    out="$(docker port "$1" "$2" 2>/dev/null | head -n 1 | awk -F: '{ print $NF }' || true)"
    if [ -n "$out" ]; then
      printf '%s\n' "$out"
      return 0
    fi
    sleep 0.3
  done
  return 1
}

acquire_lock() { # acquire_lock <lock dir>
  local lock="$1" waited=0 owner
  mkdir -p "$(dirname "$lock")"
  while ! mkdir "$lock" 2>/dev/null; do
    owner="$(cat "$lock/pid" 2>/dev/null || true)"
    if [ -n "$owner" ] && ! is_alive "$owner"; then
      warn "removing the stale lock $lock (pid $owner is gone)"
      rm -rf "$lock"
      continue
    fi
    if [ "$waited" -ge "$LOCK_WAIT" ]; then
      die "the infrastructure $INFRA_ENV is in use by pid ${owner:-unknown} (lock $lock); retry later or use --lock-wait SEC"
    fi
    sleep 2
    waited=$((waited + 2))
  done
  printf '%s\n' "$$" >"$lock/pid"
  LOCK_DIR="$lock"
}

write_infra_env() { # write_infra_env <file>
  local f="$1" tmp="$1.tmp.$$"
  {
    printf 'INFRA_CREATED_BY=%q\n' "$$"
    printf 'INFRA_CONTAINERS=%q\n' "$C_NATS $C_PG $C_MONGO"
    printf 'INFRA_DIR=%q\n' "$INFRA_DIR"
    printf 'NATS_URL=%q\n' "$NATS_URL"
    printf 'PG_ADDR=%q\n' "$PG_ADDR"
    printf 'MONGO_ADDR=%q\n' "$MONGO_ADDR"
    printf 'POSTGRES_DSN=%q\n' "$PG_DSN"
    printf 'MONGODB_URI=%q\n' "$MONGO_URI"
  } >"$tmp"
  mv -f "$tmp" "$f"
}

# load_infra_env: source INFRA_ENV and check that its containers still run.
load_infra_env() {
  local c
  # shellcheck disable=SC1090
  . "$INFRA_ENV" || return 1
  if [ -z "${INFRA_CONTAINERS:-}" ] || [ -z "${NATS_URL:-}" ] || [ -z "${PG_ADDR:-}" ] || [ -z "${MONGO_ADDR:-}" ]; then
    return 1
  fi
  for c in $INFRA_CONTAINERS; do
    if [ "$(docker inspect -f '{{.State.Running}}' "$c" 2>/dev/null || true)" != true ]; then return 1; fi
  done
  PG_DSN="$(pg_dsn "$PG_ADDR")"
  MONGO_URI="$(mongo_uri "$MONGO_ADDR")"
  return 0
}

create_infra() {
  local conf prefix="obs-loadtest-$$-" port
  INFRA_DIR="$OBS_ROOT/infra-$$"
  mkdir -p "$INFRA_DIR"
  conf="$SRC/nats-server.conf"
  if [ ! -f "$conf" ]; then conf="$REPO_ROOT/nats-server.conf"; fi
  if [ ! -f "$conf" ]; then die "no nats-server.conf in $SRC or $REPO_ROOT"; fi
  cp "$conf" "$INFRA_DIR/nats-server.conf"

  C_NATS="${prefix}nats"
  C_PG="${prefix}pg"
  C_MONGO="${prefix}mongo"
  INFRA_OWNED=1
  log "starting $NATS_IMAGE, $POSTGRES_IMAGE and $MONGO_IMAGE ($prefix*)"

  CONTAINERS+=("$C_NATS")
  docker run -d --name "$C_NATS" -p 127.0.0.1::4222 \
    -v "$INFRA_DIR/nats-server.conf:/loadtest-nats.conf:ro" \
    "$NATS_IMAGE" -c /loadtest-nats.conf >/dev/null || die "starting $NATS_IMAGE failed"
  CONTAINERS+=("$C_PG")
  # shellcheck disable=SC2086 # PG_ARGS is a list of server arguments
  docker run -d --name "$C_PG" -p 127.0.0.1::5432 \
    -e POSTGRES_USER=observer -e POSTGRES_PASSWORD=password -e POSTGRES_DB=observer \
    "$POSTGRES_IMAGE" -c max_connections=500 $PG_ARGS >/dev/null || die "starting $POSTGRES_IMAGE failed"
  CONTAINERS+=("$C_MONGO")
  docker run -d --name "$C_MONGO" -p 127.0.0.1::27017 "$MONGO_IMAGE" >/dev/null ||
    die "starting $MONGO_IMAGE failed"

  port="$(mapped_port "$C_NATS" 4222/tcp)" || die "no host port for $C_NATS"
  NATS_URL="nats://127.0.0.1:$port"
  port="$(mapped_port "$C_PG" 5432/tcp)" || die "no host port for $C_PG"
  PG_ADDR="127.0.0.1:$port"
  port="$(mapped_port "$C_MONGO" 27017/tcp)" || die "no host port for $C_MONGO"
  MONGO_ADDR="127.0.0.1:$port"
  PG_DSN="$(pg_dsn "$PG_ADDR")"
  MONGO_URI="$(mongo_uri "$MONGO_ADDR")"

  log "waiting for NATS $NATS_URL, PostgreSQL $PG_ADDR and MongoDB $MONGO_ADDR"
  if ! "$LOADGEN" wait --nats-url "$NATS_URL" --pg-dsn "$PG_DSN" --mongo-uri "$MONGO_URI" --timeout 120s >&2; then
    docker logs --tail 15 "$C_NATS" >&2 2>&1 || true
    docker logs --tail 15 "$C_PG" >&2 2>&1 || true
    docker logs --tail 15 "$C_MONGO" >&2 2>&1 || true
    die "the infrastructure did not become ready"
  fi
}

ensure_infra() {
  INFRA_OWNED=0
  INFRA_KEEP=0
  if [ -n "$INFRA_ENV" ]; then
    acquire_lock "$INFRA_ENV.lock"
    if [ -f "$INFRA_ENV" ]; then
      if load_infra_env; then
        log "reusing the infrastructure of $INFRA_ENV"
      else
        warn "$INFRA_ENV is stale (its containers are gone); creating new infrastructure"
        # shellcheck disable=SC2086
        docker rm -f -v ${INFRA_CONTAINERS:-} >/dev/null 2>&1 || true
        rm -f "$INFRA_ENV"
      fi
    fi
  fi
  if [ -z "$PG_DSN" ]; then
    create_infra
    if [ -n "$INFRA_ENV" ]; then
      mkdir -p "$(dirname "$INFRA_ENV")"
      write_infra_env "$INFRA_ENV"
      INFRA_KEEP=1
      log "infrastructure kept: reuse it with --infra-env $INFRA_ENV, remove it with --down --infra-env $INFRA_ENV"
    fi
  fi
  log "applying the migrations of $SRC"
  env POSTGRES_DSN="$PG_DSN" "$SVC_BIN/migrate" -action up >&2 || die "migrations failed"
}

do_down() {
  local f="${INFRA_ENV:-$OBS_ROOT/infra.env}" dir
  if [ ! -f "$f" ]; then
    log "no infrastructure description at $f: nothing to remove (list leftovers with: docker ps -a --filter name=obs-loadtest-)"
    return 0
  fi
  INFRA_ENV="$f"
  acquire_lock "$f.lock"
  # shellcheck disable=SC1090
  . "$f"
  log "removing ${INFRA_CONTAINERS:-no containers} from $f"
  # shellcheck disable=SC2086
  docker rm -f -v ${INFRA_CONTAINERS:-} >/dev/null 2>&1 || true
  dir="${INFRA_DIR:-}"
  case "$dir" in
    "$OBS_ROOT"/infra-*) rm -rf "$dir" ;;
  esac
  rm -f "$f"
  release_lock
  log "infrastructure removed"
}

# ---------------------------------------------------------------------------
# effective round trip time to the databases
# ---------------------------------------------------------------------------

start_proxy() { # start_proxy <name> <target host:port> <delay>: sets LAST_PROXY_ADDR
  local name="$1" target="$2" delay="$3" addr="" n=0
  local out="$RUN_DIR/proxy-$name.addr" err="$RUN_DIR/proxy-$name.log"
  : >"$out"
  CMD=("$LOADGEN" delayproxy --listen 127.0.0.1:0 --target "$target" --delay "$delay")
  spawn_bg "proxy-$name" "$out" "$err"
  while [ "$n" -lt 100 ]; do
    addr="$(head -n 1 "$out" 2>/dev/null || true)"
    case "$addr" in
      *:*) break ;;
    esac
    addr=""
    sleep 0.1
    n=$((n + 1))
  done
  if [ -z "$addr" ]; then
    tail_log "$err"
    die "the $name delay proxy did not report its address"
  fi
  LAST_PROXY_ADDR="$addr"
}

setup_rtt() {
  local out pgd mgd
  PROC_PG_ADDR="$PG_ADDR"
  PROC_MONGO_ADDR="$MONGO_ADDR"
  PG_DELAY_MS=0
  MONGO_DELAY_MS=0
  if ! gt_zero "$RTT_MS"; then return 0; fi
  log "calibrating an effective RTT of ${RTT_MS} ms to PostgreSQL and MongoDB"
  out="$("$LOADGEN" rtt --pg-dsn "$(pg_dsn "$PG_ADDR")" --mongo-uri "$(mongo_uri "$MONGO_ADDR")" --calibrate "${RTT_MS}ms")" ||
    die "the RTT calibration failed (see above)"
  pgd="$(printf '%s\n' "$out" | awk -F= '$1 == "pg" { print $2 }')"
  mgd="$(printf '%s\n' "$out" | awk -F= '$1 == "mongo" { print $2 }')"
  PG_DELAY_MS="$(printf '%s\n' "$out" | awk -F= '$1 == "pg_delay_ms" { print $2 }')"
  MONGO_DELAY_MS="$(printf '%s\n' "$out" | awk -F= '$1 == "mongo_delay_ms" { print $2 }')"
  if [ -z "$pgd" ] || [ -z "$mgd" ] || [ -z "$PG_DELAY_MS" ] || [ -z "$MONGO_DELAY_MS" ]; then
    die "unexpected calibration output: $out"
  fi
  log "one-way delays: PostgreSQL $pgd, MongoDB $mgd"
  start_proxy pg "$PG_ADDR" "$pgd"
  PROC_PG_ADDR="$LAST_PROXY_ADDR"
  start_proxy mongo "$MONGO_ADDR" "$mgd"
  PROC_MONGO_ADDR="$LAST_PROXY_ADDR"
}

measure_rtt() { # measure_rtt <iteration dir>: the effective RTT the processors see
  "$LOADGEN" rtt --pg-dsn "$(pg_dsn "$PROC_PG_ADDR")" --mongo-uri "$(mongo_uri "$PROC_MONGO_ADDR")" \
    --out "$1/rtt.json" >&2 || {
    warn "measuring the RTT failed; the result has no rtt block"
    rm -f "$1/rtt.json"
  }
  return 0
}

# ---------------------------------------------------------------------------
# services
# ---------------------------------------------------------------------------

alloc_ports() {
  local n=$((3 + 2 * REPLICAS)) out
  out="$("$LOADGEN" freeport -n "$n")" || die "could not allocate $n free ports"
  # shellcheck disable=SC2206 # newline separated numbers
  PORTS=($out)
  if [ "${#PORTS[@]}" -ne "$n" ]; then die "expected $n free ports, got: $out"; fi
  ING_PORT="${PORTS[0]}"
  ING_HEALTH="${PORTS[1]}"
  ING_METRICS="${PORTS[2]}"
}

# service_env: start CMD with a hermetic environment: only what the harness sets
# (plus Go runtime tuning variables of the caller) reaches the service.
service_env() {
  CMD=(env -i "PATH=$PATH" "HOME=${HOME:-/tmp}" "TMPDIR=${TMPDIR:-/tmp}")
  if [ -n "${GOMAXPROCS:-}" ]; then CMD+=("GOMAXPROCS=$GOMAXPROCS"); fi
  if [ -n "${GOGC:-}" ]; then CMD+=("GOGC=$GOGC"); fi
  if [ -n "${GOMEMLIMIT:-}" ]; then CMD+=("GOMEMLIMIT=$GOMEMLIMIT"); fi
  if [ -n "${GODEBUG:-}" ]; then CMD+=("GODEBUG=$GODEBUG"); fi
}

start_ingestion() { # start_ingestion <iteration dir>
  service_env
  CMD+=("OBSERVER_MODE=local" "PORT=$ING_PORT" "HEALTH_PORT=$ING_HEALTH" "METRICS_PORT=$ING_METRICS" "NATS_URL=$NATS_URL")
  if [ -n "$PARTITIONS" ]; then CMD+=("NATS_PARTITIONS=$PARTITIONS"); fi
  CMD+=(${INGESTION_ENV[@]+"${INGESTION_ENV[@]}"})
  CMD+=("$SVC_BIN/ingestion")
  spawn_bg ingestion "$1/ingestion.log"
}

start_processor() { # start_processor <replica 1..N> <iteration dir>
  local i="$1" mport hport
  mport="${PORTS[$((3 + 2 * (i - 1)))]}"
  hport="${PORTS[$((4 + 2 * (i - 1)))]}"
  service_env
  CMD+=("NATS_URL=$NATS_URL" "POSTGRES_DSN=$(pg_dsn "$PROC_PG_ADDR")" "MONGODB_URI=$(mongo_uri "$PROC_MONGO_ADDR")")
  CMD+=("METRICS_PORT=$mport" "HEALTH_PORT=$hport")
  if [ -n "$WORKERS" ]; then CMD+=("PROCESSOR_WORKERS=$WORKERS"); fi
  # 0 = legacy subjects is an ingestion setting: a partitioned processor rejects
  # NATS_PARTITIONS=0 and drains the legacy subjects through its legacy durable.
  if [ -n "$PARTITIONS" ] && [ "$PARTITIONS" -gt 0 ]; then CMD+=("NATS_PARTITIONS=$PARTITIONS"); fi
  if [ -n "$ACK_WAIT" ]; then CMD+=("NATS_ACK_WAIT=$ACK_WAIT"); fi
  CMD+=(${PROCESSOR_ENV[@]+"${PROCESSOR_ENV[@]}"})
  CMD+=("$SVC_BIN/processor")
  spawn_bg "processor-$i" "$2/processor-$i.log"
}

start_processors() { # start_processors <iteration dir>
  local i
  for ((i = 1; i <= REPLICAS; i++)); do
    start_processor "$i" "$1"
  done
}

processors_alive() { # number of processors that run
  local n=0 name
  for name in $(registered 'processor-*'); do
    if is_alive "$(pid_of "$name")"; then n=$((n + 1)); fi
  done
  printf '%s\n' "$n"
}

# ---------------------------------------------------------------------------
# crash / restart of one processor (acceptance criterion A4)
# ---------------------------------------------------------------------------

start_killer() { # start_killer <iteration dir>
  local it="$1"
  (
    set +e
    sleeper=""
    trap 'if [ -n "$sleeper" ]; then kill "$sleeper" 2>/dev/null; fi; exit 0' TERM
    sleep "$KILL_AFTER" &
    sleeper=$!
    wait "$sleeper"
    sleeper=""
    pid="$(pid_of processor-1)"
    if ! is_alive "$pid"; then
      : >"$it/kill-skipped"
      exit 0
    fi
    : >"$it/restarting"
    log "sending SIG$KILL_SIGNAL to processor-1 (pid $pid), ${KILL_AFTER}s after the load started"
    kill -s "$KILL_SIGNAL" "$pid" 2>/dev/null
    n=0
    while is_alive "$pid"; do
      n=$((n + 1))
      if [ "$n" -eq 150 ]; then
        log "processor-1 ignores SIG$KILL_SIGNAL; sending SIGKILL"
        kill -s KILL "$pid" 2>/dev/null
      fi
      if [ "$n" -ge 200 ]; then break; fi
      sleep 0.1
    done
    start_processor 1 "$it"
    printf '1\n' >"$it/restarts"
    log "processor-1 restarted (pid $(pid_of processor-1))"
    rm -f "$it/restarting"
  ) &
  KILLER_PID=$!
  disown "$KILLER_PID" 2>/dev/null || true
}

stop_killer() { # stop_killer <iteration dir>: lets a restart in progress finish
  local it="$1" n=0
  if [ -z "$KILLER_PID" ]; then return 0; fi
  while [ -e "$it/restarting" ] && is_alive "$KILLER_PID" && [ "$n" -lt 300 ]; do
    sleep 0.1
    n=$((n + 1))
  done
  if is_alive "$KILLER_PID"; then kill -s TERM "$KILLER_PID" 2>/dev/null || true; fi
  KILLER_PID=""
  return 0
}

# ---------------------------------------------------------------------------
# one iteration
# ---------------------------------------------------------------------------

add_note() { NOTES+=("$1"); }

join_notes() {
  local IFS=';'
  if [ "${#NOTES[@]}" -gt 0 ]; then printf '%s' "${NOTES[*]}"; fi
}

# drain_with_watchdog <iteration dir>: run "loadgen drain" in the background and
# abort it when every processor died (and none is being restarted on purpose).
drain_with_watchdog() {
  local it="$1" dead=0 rc=0
  local a=(drain --nats-url "$NATS_URL" --stream "$STREAM" --consumer "$CONSUMER" --dlq-subject "$DLQ_SUBJECT"
    --expect-consumers "$EXPECT_N" --timeout "$DRAIN_TIMEOUT" --send-result "$it/send.json" --out "$it/drain.json")
  a+=(${DRAIN_ARGS[@]+"${DRAIN_ARGS[@]}"})
  "$LOADGEN" "${a[@]}" >&2 &
  DRAIN_PID=$!
  while is_alive "$DRAIN_PID"; do
    if [ "$(processors_alive)" -eq 0 ] && [ ! -e "$it/restarting" ]; then
      dead=$((dead + 1))
    else
      dead=0
    fi
    if [ "$dead" -ge 6 ]; then
      warn "every processor exited: aborting the drain"
      add_note "every processor exited before the stream was drained"
      kill -s TERM "$DRAIN_PID" 2>/dev/null || true
      break
    fi
    sleep 0.5
  done
  wait "$DRAIN_PID" || rc=$?
  DRAIN_PID=""
  return "$rc"
}

scrape_metrics() { # scrape_metrics <iteration dir>: best effort
  local it="$1" i port got=0
  if ! command -v curl >/dev/null 2>&1; then
    add_note "metrics not scraped: curl is not installed"
    return 0
  fi
  if curl -fsS --max-time 3 "http://127.0.0.1:$ING_METRICS/metrics" -o "$it/metrics-ingestion.prom" 2>/dev/null; then
    got=$((got + 1))
  else
    rm -f "$it/metrics-ingestion.prom"
  fi
  for ((i = 1; i <= REPLICAS; i++)); do
    port="${PORTS[$((3 + 2 * (i - 1)))]}"
    if curl -fsS --max-time 3 "http://127.0.0.1:$port/metrics" -o "$it/metrics-processor-$i.prom" 2>/dev/null; then
      got=$((got + 1))
    else
      rm -f "$it/metrics-processor-$i.prom"
    fi
  done
  if [ "$got" -gt 0 ]; then
    add_note "metrics scraped into $it ($got endpoint(s))"
  else
    log "no /metrics endpoint answered (the build under test does not serve METRICS_PORT)"
  fi
  return 0
}

report_iteration() { # report_iteration <iteration dir> <n>: prints the table + JSON line
  local it="$1" restarts=0 rc=0
  if [ -f "$it/restarts" ]; then restarts="$(cat "$it/restarts")"; fi
  local a=(report --send "$it/send.json" --build-id "$BUILD_ID" "--build-dirty=$BUILD_DIRTY" --src "$SRC"
    --mode "$MODE" --replicas "$REPLICAS" --restarts "$restarts" --out "$it/result.json"
    --rtt-target-ms "$RTT_MS" --pg-delay-ms "$PG_DELAY_MS" --mongo-delay-ms "$MONGO_DELAY_MS")
  if [ -f "$it/drain.json" ]; then a+=(--drain "$it/drain.json"); fi
  if [ -f "$it/verify.json" ]; then a+=(--verify "$it/verify.json"); fi
  if [ -f "$it/rtt.json" ]; then a+=(--rtt "$it/rtt.json"); fi
  if [ -n "$WORKERS" ]; then a+=(--workers "$WORKERS"); fi
  if [ -n "$PARTITIONS" ]; then a+=(--partitions "$PARTITIONS"); fi
  if [ -n "$KILL_AFTER" ]; then a+=(--kill-after "$KILL_AFTER" --kill-signal "$KILL_SIGNAL"); fi
  if [ -n "$LABEL" ]; then a+=(--label "$LABEL"); fi
  if [ -n "$RESULTS" ]; then a+=(--results "$RESULTS"); fi
  if [ "${#NOTES[@]}" -gt 0 ]; then a+=(--notes "$(join_notes)"); fi
  "$LOADGEN" "${a[@]}" || rc=$?
  return "$rc"
}

# iteration_body <n>: everything between the reset and the report. Every step is
# checked explicitly because errexit does not apply inside a function that is
# called from a || list.
iteration_body() {
  local n="$1" it="$RUN_DIR/iter-$1" rc=0 sendrc=0 name
  mkdir -p "$it"
  NOTES=()
  KILLER_PID=""
  DRAIN_PID=""

  log "=== iteration $n/$REPEAT: $WORKLOAD, $SHARDS shard(s), $REPLICAS replica(s), workers ${WORKERS:-default}, partitions ${PARTITIONS:-default}, rtt ${RTT_MS} ms, $MODE ==="

  local r=(reset --nats-url "$NATS_URL" --stream "$STREAM" --consumer "$CONSUMER" --dlq-subject "$DLQ_SUBJECT"
    --dsn "$PG_DSN" --mongo-uri "$MONGO_URI")
  r+=(${RESET_ARGS[@]+"${RESET_ARGS[@]}"})
  "$LOADGEN" "${r[@]}" >&2 || {
    warn "reset failed"
    return 1
  }

  start_ingestion "$it"
  if ! "$LOADGEN" wait --grpc "127.0.0.1:$ING_PORT" --http "http://127.0.0.1:$ING_HEALTH/health" --timeout 60s >&2; then
    warn "ingestion did not become ready"
    tail_log "$it/ingestion.log"
    return 1
  fi

  if [ "$MODE" = live ]; then
    start_processors "$it"
    if ! "$LOADGEN" wait --nats-url "$NATS_URL" --stream "$STREAM" --consumer "$CONSUMER" --durables "$EXPECT_N" --timeout 60s >&2; then
      warn "the processors did not register their consumers"
      for name in $(registered 'processor-*'); do tail_log "$it/$name.log"; done
      return 1
    fi
  fi

  measure_rtt "$it"

  if [ "$MODE" = live ] && [ -n "$KILL_AFTER" ]; then start_killer "$it"; fi
  "$LOADGEN" send "${WL_ARGS[@]}" --target "127.0.0.1:$ING_PORT" --out "$it/send.json" \
    ${SEND_ARGS[@]+"${SEND_ARGS[@]}"} >&2 || sendrc=$?
  if [ ! -f "$it/send.json" ]; then
    warn "the send produced no result (exit $sendrc)"
    return 1
  fi
  if [ "$sendrc" -ne 0 ]; then add_note "send exited with status $sendrc"; fi

  if [ "$MODE" = backlog ]; then
    start_processors "$it"
    if [ -n "$KILL_AFTER" ]; then start_killer "$it"; fi
  fi

  drain_with_watchdog "$it" || {
    rc=$?
    warn "drain exited with status $rc"
    for name in $(registered 'processor-*'); do tail_log "$it/$name.log"; done
  }

  if ! truthy "$NO_VERIFY"; then
    local vwait="$VERIFY_WAIT"
    if [ "$rc" -ne 0 ]; then vwait=2s; fi
    local v=(verify --send-result "$it/send.json" --dsn "$PG_DSN" --nats-url "$NATS_URL" --stream "$STREAM"
      --consumer "$CONSUMER" --dlq-subject "$DLQ_SUBJECT" "--expect-retry-fix=$RETRY_FIX"
      --wait "$vwait" --out "$it/verify.json")
    v+=(${VERIFY_ARGS[@]+"${VERIFY_ARGS[@]}"})
    "$LOADGEN" "${v[@]}" >&2 || warn "verify reported failures"
  fi

  stop_killer "$it"
  if [ -e "$it/kill-skipped" ]; then add_note "the kill was skipped: processor-1 was no longer running after ${KILL_AFTER}s"; fi
  for name in $(registered 'processor-*'); do
    if ! is_alive "$(pid_of "$name")"; then add_note "$name was not running at the end of the run (see $it/$name.log)"; fi
  done
  if truthy "$SCRAPE_METRICS"; then scrape_metrics "$it"; fi
  return 0
}

run_iteration() { # run_iteration <n>: 0 = OK, 1 = not OK
  local n="$1" it="$RUN_DIR/iter-$1" rc=0
  iteration_body "$n" || rc=$?
  stop_killer "$it"
  stop_services
  if [ "$rc" -ne 0 ]; then
    add_note "the iteration aborted before a result could be assembled"
    return 1
  fi
  report_iteration "$it" "$n"
}

# ---------------------------------------------------------------------------
# main
# ---------------------------------------------------------------------------

decide_retry_fix() {
  local handlers="$SRC/components/processor/internal/consumer/nats_test_handlers.go"
  case "$EXPECT_RETRY_FIX" in
    true | false) RETRY_FIX="$EXPECT_RETRY_FIX" ;;
    *)
      RETRY_FIX=true
      if grep -qE 'retryIndex := int32\(0\)' "$handlers" 2>/dev/null; then RETRY_FIX=false; fi
      log "--expect-retry-fix auto: $RETRY_FIX (the build $(if [ "$RETRY_FIX" = false ]; then echo hard-codes retry index 0; else echo attaches failures to their retry index; fi))"
      ;;
  esac
}

resolve_expect_consumers() {
  local p
  EXPECT_N=1
  if [ "$EXPECT_CONSUMERS" != auto ]; then
    EXPECT_N="$EXPECT_CONSUMERS"
  elif [ -d "$SRC/internal/partition" ]; then
    if [ -n "$PARTITIONS" ]; then
      if [ "$PARTITIONS" -gt 0 ]; then EXPECT_N="$PARTITIONS"; fi
    else
      p="$(sed -nE 's/.*DefaultPartitions[[:space:]]*=[[:space:]]*([0-9]+).*/\1/p' "$SRC/internal/partition/partition.go" 2>/dev/null | head -n 1 || true)"
      if is_uint "$p" && [ "$p" -gt 0 ]; then EXPECT_N="$p"; fi
    fi
  fi
  log "waiting for at least $EXPECT_N durable consumer(s) named $CONSUMER*"
}

prerequisites() {
  local component_dir="$1"
  command -v docker >/dev/null 2>&1 || die "docker is required"
  docker info >/dev/null 2>&1 || die "the docker daemon is not reachable"
  command -v awk >/dev/null 2>&1 || die "awk is required"
  command -v cksum >/dev/null 2>&1 || die "cksum is required"
  if ! truthy "$NO_BUILD"; then command -v go >/dev/null 2>&1 || die "go is required to build (or use --no-build)"; fi
  if [ ! -f "$SRC/go.mod" ] || [ ! -d "$SRC/$component_dir/processor" ]; then die "--src $SRC is not an Observer source tree"; fi
}

main() {
  local i rc overall=0 ok=0 component_dir=components
  parse_args "$@"
  validate_args

  if truthy "$DOWN"; then
    trap 'exit 130' INT
    trap 'exit 143' TERM
    trap release_lock EXIT
    command -v docker >/dev/null 2>&1 || die "docker is required"
    do_down
    return 0
  fi

  # Older --src snapshots still use cmd/.
  if [ ! -d "$SRC/$component_dir/processor" ]; then component_dir=cmd; fi
  prerequisites "$component_dir"
  trap cleanup EXIT
  trap 'STOP_GRACE=2; exit 130' INT
  trap 'STOP_GRACE=2; exit 143' TERM
  RUN_DIR="$OBS_ROOT/run-$$"
  PID_DIR="$RUN_DIR/pids"
  BIN_ROOT="$OBS_ROOT/bin"
  mkdir -p "$PID_DIR" "$BIN_ROOT"

  build_all "$component_dir"
  build_info
  log "workload plan:"
  "$LOADGEN" plan "${WL_ARGS[@]}" >&2 || {
    rc=$?
    exit "$rc"
  }
  decide_retry_fix
  resolve_expect_consumers
  ensure_infra
  setup_rtt
  alloc_ports

  for ((i = 1; i <= REPEAT; i++)); do
    rc=0
    run_iteration "$i" || rc=$?
    if [ "$rc" -eq 0 ]; then
      ok=$((ok + 1))
    else
      overall=1
    fi
  done
  log "$ok/$REPEAT iteration(s) OK"
  return "$overall"
}

main "$@"
