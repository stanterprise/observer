# Observer Query

Query executes run search and OQL completion against PostgreSQL. API forwards
`POST /api/search`, `POST /api/search/complete`, and `GET /api/search/scopes/{scope}`
to it; keep using the existing API origin and [search contract](../../docs/search.md).
API still owns Filters, entity reads and writes, attachments, and WebSockets.
Query needs neither NATS nor MongoDB and runs no migrations, even if
`ENABLE_AUTO_MIGRATE` is set.

## Run locally

Against a development PostgreSQL database, apply the existing migrations first.
With `POSTGRES_DSN` configured for that database, run:

```bash
mise run build:query
QUERY_BIND_HOST=127.0.0.1 METRICS_PORT=127.0.0.1:9093 ./bin/query
```

In another terminal, run API with `QUERY_BACKEND_URL=http://127.0.0.1:8082`
(also its default). `GET /healthz`, `GET /readyz`, and `GET /metrics` are on
the **metrics** listener. Liveness does not depend on PostgreSQL. Readiness
checks that Query can access the migrated run, marker, and run statistics schema.

| Variable | Default | Purpose |
| --- | --- | --- |
| `PORT` | `8082` | Internal HTTP port |
| `QUERY_BIND_HOST` | all interfaces | Bind to loopback for local-only access |
| `METRICS_PORT` | `9090` | Telemetry and probes; AIO uses `9093` |
| `POSTGRES_DSN` | required unless configured via `DATABASE_URL` or split `POSTGRES_*` settings | PostgreSQL connection |
| `POSTGRES_MAX_OPEN_CONNS` | `5` | Query connections per replica |
| `POSTGRES_MAX_IDLE_CONNS` | `2` | Query idle connections per replica |
| `POSTGRES_CONN_MAX_LIFETIME` | `30m` | Query connection lifetime |
| `QUERY_MAX_IN_FLIGHT` | `5` | Maximum concurrent Query requests; no waiting queue |

Query configures read-only transactions by default. In production, use a
dedicated PostgreSQL role with `SELECT` on `runs`, `run_markers`, and
`run_stats`; a shared deployment credential is not a read-only role. Grant
`SELECT ON run_stats` to an existing Search role before upgrading.
In distributed Helm, set `distributed.query.postgres.existingSecret` to a
Secret containing the dedicated `POSTGRES_DSN`.
Budget open connections across every service and replica plus migrations and
admin reserve. Separating processes does not isolate shared PostgreSQL load.

## Metrics Engine

Query also hosts the Metrics Engine behind the private
`POST /internal/metrics/evaluate` route, which only the API calls. It
calculates Metrics against PostgreSQL and caches results in `metric_results`.
It uses a separate small **writable** pool so that analytics never borrow Search
connections. See [Projects and Metrics](../../docs/projects-metrics-contract.md)
for semantics.

| Variable | Default | Purpose |
| --- | --- | --- |
| `METRICS_POSTGRES_DSN` | Query DSN | Dedicated cache role (see grants below) |
| `METRICS_POSTGRES_MAX_OPEN_CONNS` | `METRICS_MAX_IN_FLIGHT + 2` | Metrics pool size per replica |
| `METRICS_MAX_IN_FLIGHT` | `2` (max `64`) | Concurrent metric calculations per replica |
| `METRICS_REFRESH_QUEUE` | `32` | Bounded background refresh queue; full queue drops the refresh |
| `METRICS_HTTP_MAX_IN_FLIGHT` | `16` | Concurrent evaluation HTTP requests; excess returns `503` |
| `METRICS_STATEMENT_TIMEOUT` | `5s` (max `9s`) | Deadline per calculation |
| `METRICS_FRESH_TTL` | `1h` | Age at which a cached result is recalculated in the background; results from an earlier anchor are served as stale until then |
| `METRICS_STALE_TTL` | `24h` | Maximum age a stale result is still served while refreshing |
| `METRICS_MAX_RESULTS_PER_METRIC` | `50` | Cached results kept per Metric (least recently accessed are evicted) |
| `METRICS_MAX_RESULTS` | `20000` | Cached results kept overall |
| `METRICS_CLEANUP_INTERVAL` | `10m` | Bounded cleanup sweep interval (one replica at a time) |

The Search pool stays read-only. If the Query DSN is a read-only role, set
`METRICS_POSTGRES_DSN` to a role with exactly these grants (verified by
`TestRestrictedRolePostgres`):

```sql
GRANT USAGE ON SCHEMA public TO observer_metrics;
GRANT SELECT ON runs, run_markers, tests, test_attempts, run_stats, run_executions TO observer_metrics;
GRANT SELECT, INSERT, UPDATE, DELETE ON metric_results TO observer_metrics;
```

Query never runs migrations; `metric_results` is created by migration 000007.

## Operational behavior

API passes Query's normal responses and errors through. Unreachable Query
returns JSON `502`; forwarding deadlines return `504`. Query or the API
forwarder can return `503` when its concurrency limit is reached. API readiness
does not check Query. Query exposes `observer_query_request_duration_seconds`
(including counts by status and outcome) and shared PostgreSQL pool metrics.
API does not retry search requests or fall back to local search execution.

The API forwarder admits at most 32 concurrent requests per API replica and
allows 7 seconds for search or 4 seconds for completion and scope discovery.
These budgets allow time for transport in addition to the existing 5-second
search and 2-second marker-completion budgets. Search and completion request
bodies retain their 128 KiB decoder limits. Search retains its 1 MiB response
limit; API also bounds the upstream response it reads to 1 MiB.

Keep Query on a private network. Direct access is for trusted internal callers
and does not implement authorization. Direct web or ingress routing is deferred:
put equivalent authorization enforcement in place before exposing such a route.

## Roll out or roll back

Publish matching images before shipping deployment references to them. For
distributed rollout, start Query on the existing migrated DB first, confirm
`/readyz`, then update API and check searches through both direct API and the
normal web origin. Monitor request latency, `502`/`503`/`504`, and PostgreSQL pool
use. No reporter, Ingress, or schema change is needed for the extraction.
See the [Helm upgrade instructions](../../charts/observer/README.md#upgrading)
for migration-hook ordering when PostgreSQL is bundled with the chart.

If rolling back, restore the previous API image (which still executes search)
alongside the previous chart/configuration; do not remove Query while the
forwarding API still needs it. For AIO use the matching single image or restore
the previous AIO image. Existing runs and Filters stay in PostgreSQL.
