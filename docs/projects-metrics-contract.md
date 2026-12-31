# Projects and Metrics

Baseline: `sf/projects` at `ab6fc6de45f383d7d44c9c3b7153cad101a663a4`, verified on 2026-12-18. The PM-01 findings below were written before implementation; the calculation contract is now implemented as described. See [Implementation](#implementation) for routes, defaults, deployment and rollback.

## Prerequisites and boundaries

- Mise and Query extraction are present. API forwards only the [three Search routes](../internal/searchhttp/contract.go); saved Filters remain in API. Query uses a private listener, a read-only PostgreSQL pool, and no migrations. Its [current budgets](../components/query/README.md#operational-behavior) include five concurrent Query requests and five open PostgreSQL connections per replica by default. Keep these interactive resources separate from analytics admission; a future cache writer needs a narrowly granted write path, not a writable Search pool.
- The [Filter contract](search.md#saved-filters) stores verbatim OQL and scope, and [migration 000006](../migrations/000006_create_saved_filters.up.sql) is the last schema migration in this baseline. Filter mutation and Metric dependency checks must be atomic, including concurrent delete or replacement. Query should receive a consistent server-resolved configuration snapshot, not a public request body forwarded as trusted configuration.
- Import/export is **not verified complete**. `origin/sf/import/pw-ts` at `92628b3cd70db026b52da2370fd9813b9d06599d` is not in this checkout's ancestry. It implements a versioned Playwright blob **observation import** (`POST /api/v1/imports/playwright/blob/v2`), not a portable Projects/Filters configuration contract. No export contract was found on the baseline. The Projects foundation (PM-02) may proceed independently. Keep portability as a later gate: verify the integrated contract before promising configuration round trips and do not imply that observation exports include configuration.
- The [web router](../components/web/src/App.tsx) served Test Runs at both `/` and `/runs` before this work, Explore at `/explore`, and Filters at `/filters`. A dashboard can replace the index without removing `/runs` or `/explore`. No Project selection mechanism was found; browser-local selection can follow the existing [refresh preference](../components/web/src/lib/refresh.tsx) pattern without introducing user management.

## Calculation contract

Use the [Search request parser and validator](../internal/search/engine.go) with one explicit UTC anchor for both summary and series. Extract a predicate-only entry point around the [existing compiler](../internal/search/compile.go), preserving parameter binding, marker `EXISTS`, null and comparison behavior. Ignore `ORDER BY` for measurement, explicitly reject OQL `LIMIT`, and never walk Search pages. AND the predicate with `[start, end)` on `runs.started_at`; exclude absent starts. Relative OQL must use a server-resolved anchor, shared by all Metrics in a dashboard refresh. Explore resolves relative OQL again unless the drill-through explicitly preserves that anchor.

**Run eligibility:** use a logical `runs` row with a finish timestamp, started before the exclusive end, and aggregate status `PASSED`, `FAILED`, `TIMEDOUT`, or `INTERRUPTED`. These are the terminal outcomes emitted by the [logical run reducer](../internal/repository/postgres/postgres_run_execution.go); do not infer completion from an individual execution or simply the existence of an end barrier. This deliberately excludes `UNKNOWN` even with a finish time. A run crossing a bucket boundary belongs to its start bucket and can affect it after finalization. Failed or interrupted runs can still contribute completed test outcomes.

**Test identity and outcomes:** count one logical execution per `tests` primary key `(id, run_id)`, not per name, run execution, or retry. Use the [canonical read-path outcome](../internal/repository/postgres/postgres_query_hydration.go), which selects the latest attempt execution for a logical test before applying [Observer's outcome rules](../internal/repository/postgres/postgres_testcase.go). The persisted `tests.status` can differ from the canonical outcome when a late event updates an older run execution. The `run_stats` recompute therefore also stores canonical outcome counts (`canonical_executed`, `canonical_passed`, `canonical_flaky`, `canonical_failed`, `canonical_broken`, `canonical_timedout`) together with `canonical_finished_at`, the `runs.finished_at` they were computed against. Only tests with attempts in more than one run execution need the canonical derivation; for the rest `tests.status` already is the canonical outcome. The engine uses these counts when they are settled (`canonical_finished_at` equals the run's `finished_at`), so its cost scales with runs, not tests. Other runs, such as rows written before migration 000009 that the processor has not backfilled yet, derive the canonical outcome per test. Late events after `run.end` are folded in by the debounced stats recompute. For test rows with no attempts, the read path retains `tests.status`. Fixture-test repeated run executions and timestamp ties before selecting a SQL equivalent. Playwright `expected` becomes `PASSED` (including an expected failure); `flaky` becomes `FLAKY`; legacy failed-then-passed attempts become `FLAKY` under Observer's existing classifier.

| Metric | Bucket calculation |
| --- | --- |
| `pass_rate` | `(PASSED + FLAKY) / (PASSED + FLAKY + FAILED + BROKEN + TIMEDOUT) * 100`. `BROKEN` and `TIMEDOUT` are terminal unsuccessful outcomes. Interrupted/cancelled, skipped, unknown, not-run, and running tests are excluded from the denominator. |
| `total_test_count` | Logical test rows in eligible finalized runs, including `SKIPPED` but excluding planned `NOT_RUN` and still-`RUNNING` rows, using canonical test status. Never count attempts. |
| `flaky_test_count` | Number of logical tests with canonical status `FLAKY`, with the eligible test outcome count as the sample size. Zero with at least one eligible outcome is a valid result. |
| `flaky_test_rate` | `FLAKY /` the same eligible outcome denominator as `pass_rate`, expressed on a 0–100 scale. |
| `run_duration_avg` | Mean of valid logical wall-clock spans `finished_at - started_at`, in milliseconds. Use the same endpoints as the logical run reducer, not the creation-to-finish duration in `run_stats` or a sum over workers. Exclude missing or reversed endpoints; include zero. |
| `run_duration_p95` | Exact continuous percentile via `percentile_cont(0.95)` over the same observations within each bucket; linearly interpolate between adjacent values when necessary. |

Rates and duration observations without samples are `null` / `no_data`. Count buckets may return zero with `no_data` when the sample is empty, but must not receive grades in that case. No rows from a successful aggregation is distinct from a failed SQL query.

The window summary is the arithmetic mean of the chart's unrounded readings for every metric type. Each bucket with a reading has equal weight, including a partial bucket at the cutoff and a measured zero. Exclude `no_data` buckets. If no bucket has a reading, the summary is `null` / `no_data`, with no grade. The summary's `sampleCount` is the number of readings averaged; `matchedRunCount` still counts all eligible runs matching the filter in the window. Bucket samples and grades are unchanged. The summary does not combine numerators and denominators or compute a percentile across the entire window.

### Fixture expectations

- One finalized run with one stable pass, one failed-then-passed retry, one final failure, one skipped test, one interrupted test, and one planned `NOT_RUN` test: total `5`, pass rate `2/3 * 100`, flaky count `1`, flaky rate `1/3 * 100`. Adding one `BROKEN` and one `TIMEDOUT` to that bucket gives total `7`, pass rate `40%`, and flaky rate `20%`. A matching run with the same test ID adds its own observations. Several matching marker associations add no observations. A finalized run containing only planned `NOT_RUN` rows has total `0` with `no_data`. Separately test Playwright expected failure, an active run, and a late change from active to finalized.
- A bucket with `1/2` successes and another with `99/100` produce a summary of `74.5%`. A bucket with a single `100` ms run and another with `0` and `300` ms runs produce mean duration readings of `100` and `150` ms (summary `125` ms) and P95 readings of `100` and `285` ms (summary `192.5` ms). A run starting exactly at a bucket boundary enters the next bucket; one starting exactly at the window end is excluded.
- Higher cutoffs `99`, `95`, `90` give A/B/C at the exact cutoffs and D below `90`. Lower cutoffs `1`, `3`, `5` give A/B/C at the exact cutoffs and D above `5`. Grade unrounded values, using the policy effective **strictly before** the summary or bucket cutoff. An update exactly at a bucket end does not affect that bucket; an update inside the bucket applies to its grade but its threshold line changes at the actual update time. An initial missing or disabled policy is `unrated`, not a default grade. `no_data` takes precedence. Policy edits must not change raw cache identity.

## Regression and performance baseline

These commands passed on the baseline:

```sh
mise exec -- go test ./internal/search/... ./components/query/... ./components/api/internal/api ./internal/repository/postgres
mise run //components/web:test -- src/pages/ExplorePage/ExplorePage.test.tsx src/pages/FiltersPage/FiltersPage.test.tsx
OBSERVER_POSTGRES_TEST=1 mise exec -- go test -count=1 -v ./internal/search ./components/query -run 'TestSearchPostgresIntegration|TestQueryPostgresReadinessAndReadOnlyPool'
```

The [Search scale smoke](../internal/search/postgres_integration_test.go) on PostgreSQL 16 Alpine (OrbStack) reported 10,003 runs and 15,004 marker associations. It seeded synthetic starts over 24 hours and queried from noon UTC, intersected with a marker filter and name predicate. The 50-row page used four engine queries and returned 13,247 bytes. First request: 7.46 ms; mean of three warm requests: 5.91 ms. `EXPLAIN ANALYZE` on the population/page query showed a marker digest index scan, 2,501 candidate run lookups, 124 matching runs before limiting, and 2.93 ms execution time.

### Query HTTP baseline

Ran a single native Query instance on loopback against an isolated, migrated PostgreSQL 16.13 Alpine container in OrbStack, with `pg_stat_statements` enabled. Search admission/pool limits were five with two idle connections. This measures direct Query HTTP, not API proxy or browser latency.

Workload recipe: generate 18,000 runs at 7.2-minute intervals starting `2026-09-01T00:00:00Z`, with one execution and suite per run. Use `FAILED` for every tenth run and `PASSED` otherwise; vary wall-clock duration between 120 and 419 seconds. Assign `product=listings-v<n>` (run number modulo 100) to every fourth run and `product=search` otherwise. Assign `trigger=nightly` to every second run (27,000 marker rows total). Insert 32 logical tests per run (576,000); in precedence order, every 13th is skipped, every 11th flaky, every seventh failed, and the rest passed. Insert one attempt per test, or a failed then a passed attempt for flaky tests (612,000 total). Run `VACUUM ANALYZE` after seeding.

Measure 50-row Search pages over `[2026-09-01, 2026-11-30)` UTC, with no marker constraint (broad) or `marker.product = 'listings-v0'` (180 matching runs). For completion, send `SELECT runs WHERE marker.product = 'l` with the cursor at the end. Warm each operation five times; make 100 sequential requests per operation, then 600 round-robin mixed requests each at five and ten concurrent clients. Measure HTTP percentiles over successful responses; count overloads separately. Sample process RSS and Query pool gauges, and reset `pg_stat_statements` per phase to count statements touching the run, marker, or run-stat tables.

| Concurrency | Operation | 200 / 503 | p50 / p95 (ms) | Max body (bytes) | Peak Query RSS (MiB) | Peak pool in use | Source statements |
| ---: | --- | ---: | ---: | ---: | ---: | ---: | ---: |
| 1 | Broad Search | 100 / 0 | 5.23 / 7.36 | 11,958 | 35.5 | 1 | 400 |
| 1 | Selective Search | 100 / 0 | 2.15 / 2.97 | 13,017 | 36.0 | 1 | 400 |
| 1 | Completion | 100 / 0 | 2.48 / 4.35 | 2,025 | 37.1 | 1 | 2,000 |
| 5 | Mixed | 600 / 0 | broad 7.45 / 13.74; selective 4.17 / 9.41; completion 5.98 / 10.13 | 13,017 | 38.5 | 5 | 5,600 |
| 10 | Mixed | 50 / 550 | broad 6.74 / 14.90; selective 4.57 / 9.47; completion 5.96 / 12.13 | 13,017 | 39.1 | 5 | 472 |

Pool wait count and duration were zero in every phase. This is a local reference measurement, not a production SLA; at ten clients the successful-only percentile omits 550 immediate overloads. At five clients the Search pool already reached its configured cap, so do not allocate analytics by borrowing slots from that pool. For later comparisons, use the same workload to test cold 7/30/90-day Metrics, warm reads with zero source aggregates, two Query replicas racing for the same key, different-key saturation alongside interactive traffic, and late writes followed by expiry. Re-run the five-client baseline alongside analytics; require zero new interactive `503`s and pool waits and investigate a reproducible interactive p95 regression before increasing analytics capacity.

For those experiments, start with server-owned five-minute rolling anchors, UTC hour/day buckets (24 hours, 7/30/90 days), no arbitrary public ranges, at most 90 buckets plus a partial bucket, and at most two analytics operations per Query replica on a separate bounded pool. Try a five-second SQL deadline, a 256 KiB evaluation response cap, five-minute freshness, and 24 hours maximum age for stale results. Benchmark pool usage and concurrent Search before adopting these values. The persistent cache also needs measured per-Metric/global caps and an indexed retention sweep; those are not validated by the Search smoke test.

## Implementation

### Model and lifecycle

[Migration 000007](../migrations/000007_create_projects_metrics.up.sql) adds `projects` (adjacency list, depth ≤ 32), `metrics`, `metric_threshold_versions` and `metric_results`. Project deletion is restricted while it has children or Metrics (`409 project_not_empty`). Moves lock the hierarchy so concurrent reciprocal moves cannot commit a cycle. Deleting a Metric cascades to its threshold versions and cached results; it never deletes its Filter. A Filter referenced by Metrics cannot be deleted, or changed to a non-`runs` scope or a query with `LIMIT` (`409 filter_in_use` with `dependents`). Metric type is immutable; changing the Filter increments `calculationRevision`. [Migration 000008](../migrations/000008_add_project_favorite.up.sql) adds a shared `projects.favorite` flag, set with `PATCH /api/projects/{id}` `{"favorite": true}`; toggling it does not change `updatedAt`.

### Routes

API owns the public surface (see the [API README](../components/api/README.md)): `/api/projects`, `/api/projects/{id}/metrics`, `/api/metrics/types`, `/api/metrics/{id}`, `/api/metrics/{id}/thresholds` and `/api/metrics/{id}/evaluation[/refresh]`. For each evaluation, API resolves the Metric, its Filter and the full threshold history into a typed snapshot. It sends this to Query's private `POST /internal/metrics/evaluate`. Query never traverses Projects.

`GET /api/projects` accepts `view=favorites` or `view=scorecards` (Projects with at least one Metric). The view is applied before the 2,000-row limit; `truncated` reports whether additional matching Projects exist. The unfiltered management list is unchanged. A Filter conflict (`filter_in_use` or `filter_incompatible_with_metrics`) includes up to 100 `dependents` and the full `totalDependents` count.

### Windows, anchors and cache

Presets are `24h` (hourly), `7d`, `30d`, `90d` (daily) and `90d-weekly`. Buckets are aligned UTC, half-open `[start, end)`, and the last bucket is partial up to the cutoff. Clients send a shared anchor, floored to five minutes and at most 15 minutes old. One dashboard refresh uses one anchor for every Metric. The anchor resolves relative OQL and the window. A new anchor is a new calculation identity, but a rolling preset without a result for the new anchor serves the newest usable result of the same Metric, preset and Filter from an earlier anchor, with that result's window and `freshness = stale`. A new anchor therefore triggers no synchronous recalculation while such a result exists; the current anchor is calculated in the background only once that result is older than the fresh period (or on an accepted manual refresh).

The cache key is a server-derived digest of:
- the Metric ID and calculation revision;
- the Filter scope and OQL;
- the algorithm version;
- the normalized window, resolution and anchor (only when the Filter has relative time).

Threshold edits never change it. Results are fresh for 1 hour and served as `stale` for up to 24 hours while one bounded background refresh calculates the current anchor, so each viewed Metric window is recalculated at most about once an hour. Only one calculation per key runs at a time: an in-flight set enforces this within a replica and a transaction-scoped advisory lock across replicas. Other requests for that key receive `202` with `Retry-After`. Saturation returns `503` with `Retry-After`. Failed refreshes keep the previous result and report `calculation.state = error`. Inactive results are not refreshed until requested. Tuning variables and the least-privilege role are documented in the [Query README](../components/query/README.md#metrics-engine) and the [chart README](../charts/observer/README.md).

### Grades

Each Metric can retain up to 1,000 threshold versions. At the limit, an append returns `409 threshold_version_limit`; deleting any existing version frees a slot.

Each version is one-sided (`higher` or `lower`) with cutoffs A/B/C. A disabled version appends an unrated period. Versions are never edited. A new version takes effect now, or at an optional `effectiveFrom` that must be after the latest version (`409 threshold_effective_conflict` with `latestEffectiveFrom` otherwise). "Now" is the database clock, so API replicas agree on ordering. The time may be in the future to schedule a change. While the latest version is still in the future, however soon, an undated append is rejected with the same `409` rather than placed after it; the editor blocks saving until a later date is chosen or the scheduled version is deleted. `DELETE /api/metrics/{id}/thresholds/{versionId}` removes a version, and the previous version then covers its period; deleting the latest version re-opens earlier dates for new versions. Cached results hold raw values only, so threshold changes regrade without recalculation. Summaries and buckets are graded by the policy effective strictly before their cutoff or end. Responses return policy segments overlapping the window, and the UI draws step bands at their exact times. There is no composite Project grade. Historical values are recalculated against the current Metric and Filter definition, not as-observed snapshots.

### Web UI

**Projects** (`/projects`) manages the tree, Project detail and Metrics. `/metrics/{id}` shows the chart with threshold bands, the window average and its grade, the version history and a link to Explore with the Metric's Filter. **Scorecards** (`/scorecards`) shows Projects that have Metrics. The **Dashboard** (`/`) shows favorite (starred) Projects with their Metric cards, then one test runs table. It shows up to 20 runs in progress (`GET /api/runs?status=RUNNING&updatedSince=<now−24h>`, so abandoned runs drop off after a day), followed by up to 10 recent non-running runs (`GET /api/runs?excludeStatus=RUNNING&limit=10`). Each group is newest first. Both views indicate when their matching Project lists are truncated. The runs endpoint filters and displays the persisted lifecycle status, independently of test counters. The run list and OQL search are combined on **Explore** (`/explore`); `/runs` redirects there, while run detail routes remain unchanged. Each metric card shows a sparkline of the window with the threshold bands valid in each period, the grade and labeled average of the chart readings to its right, and compact freshness; full cutoff and calculation times are in tooltips. Cards and charts distinguish stale, refreshing, pending, error, `no_data` and unrated states, and never show a placeholder zero.

### Test-metric query plan smoke

On local PostgreSQL 16 Alpine, seed two completed runs per day for 90 days, 500 logical tests per run and three attempts per test (a retry in one execution, then a newer execution). After `ANALYZE`, with JIT off, run `EXPLAIN (ANALYZE, BUFFERS)` on Query's pass-rate aggregate with an unrestricted run Filter and daily buckets. Bypassing the result cache, the 7-, 30- and 90-day windows (7,000, 30,000 and 90,000 tests) took 68, 276 and 826 ms respectively. All plans used `ux_attempts_run_test_execution_attempt_index`; the 90-day plan still performed per-test lookups and recorded about 1.35 million shared-buffer hits. These are warm PostgreSQL buffers with no concurrent traffic, not a production capacity guarantee. Profile larger populations and mixed traffic before widening the windows or increasing concurrency.

### Rollback

All changes are additive. To roll back:
1. Deploy the previous API, Query and web images. The old images ignore the new tables.
2. If needed, run the 000007 down migration, which drops `metric_results`, `metric_threshold_versions`, `metrics` and `projects`. This permanently deletes Project and threshold configuration.

`metric_results` is disposable and can be truncated at any time.
