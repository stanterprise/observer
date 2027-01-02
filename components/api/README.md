# API Service

The API service provides PostgreSQL-backed REST endpoints for the web UI and external integrations, plus an optional NATS-backed WebSocket relay for live events.

## Architecture

The API service currently provides:

1. REST endpoints for PostgreSQL-backed test and run queries.
2. A `/ws` endpoint for live event streaming when NATS is configured.
3. `/health` and `/` service endpoints.

## Current State

REST reads require PostgreSQL. WebSocket connections can be accepted without NATS, but events are relayed only when `NATS_URL` is configured.

## Running

### Without database or NATS (minimal mode)

```bash
./bin/api
# or
mise run build:api && ./bin/api
```

### With PostgreSQL (recommended)

```bash
DATABASE_URL='postgres://observer:observer@localhost:5432/observer?sslmode=disable' ./bin/api
```

### With NATS for WebSocket events

```bash
NATS_URL='nats://localhost:4222' ./bin/api
```

### Full configuration (PostgreSQL + WebSocket)

```bash
DATABASE_URL='postgres://observer:observer@localhost:5432/observer?sslmode=disable' \
NATS_URL='nats://localhost:4222' \
./bin/api
```

Default port: `8080`

Search routes are forwarded to the private [Query service](../query/README.md).
Set `QUERY_BACKEND_URL` to its HTTP origin (default `http://127.0.0.1:8082`).
Query availability does not gate API readiness or saved Filter operations.

### Custom port

```bash
PORT=3000 ./bin/api
```

## Endpoints

### General

| Endpoint  | Method    | Description               |
| --------- | --------- | ------------------------- |
| `/`       | GET       | Service information       |
| `/health` | GET       | Health check              |
| `/ws`     | WebSocket | Real-time event stream ✅ |

GraphQL (`/api/graphql`, `/api/playground`) and authentication/OIDC are not currently registered or implemented by this service. Prometheus metrics are served on a separate listener (`METRICS_PORT`, default 9090), not on the API port. Do not use unlisted endpoints as available interfaces.

### REST API

| Endpoint                           | Method | Description                              |
| ---------------------------------- | ------ | ---------------------------------------- |
| `/api/tests`                       | GET    | List tests with filtering and pagination |
| `/api/tests/{testId}/trends`       | GET    | Test outcome and duration history        |
| `/api/search`                      | POST   | Search run summaries, including lifecycle status and per-run test statistics, with a structured query or OQL |
| `/api/search/complete`             | POST   | Suggest OQL completions and diagnostics at a cursor |
| `/api/search/scopes/{scope}`       | GET    | Describe searchable fields and operators |
| `/api/runs`                        | GET    | List runs; optional `status`, `excludeStatus` (exclude runs with that persisted lifecycle status; runs with NULL status are included), and `updatedSince` (RFC 3339) filters |
| `/api/runs/stats`                  | GET    | List run statistics                      |
| `/api/runs/{runId}`                | GET    | Get run statistics and tests             |
| `/api/runs/{runId}/overview`       | GET    | `{run, statistics}` without loading suites, attempts, or tests. `statistics` is the persisted counter snapshot (or `null` before it exists). |
| `/api/runs/{runId}/tests`          | GET    | List logical test summaries for one run, without attempts or attachments. |
| `/api/runs/{runId}/tests/{testId}` | GET    | Get test data without attachment bodies  |
| `/api/runs/{runId}/tests/{testId}/attachments` | GET | List test attachment metadata |
| `/api/runs/{runId}/tests/{testId}/attachments/{attachmentId}/content` | GET | Retrieve one test attachment |
| `/api/attachments/{storageKey}`    | GET    | Retrieve an attachment or redirect to its signed storage URL |
| `/api/projects`                    | GET, POST | List or create Projects (nested via `parentId`) |
| `/api/projects/{projectId}`        | GET, PATCH, DELETE | Project with ancestors, children and Metrics; PATCH accepts `name`, `description`, `parentId` and `favorite`; delete returns `409 project_not_empty` while it has children or Metrics |
| `/api/projects/{projectId}/metrics` | GET, POST | List or create Metrics in a Project |
| `/api/metrics/types`               | GET    | Metric Type registry and window presets |
| `/api/metrics/{metricId}`          | GET, PATCH, DELETE | Metric definition; PATCH can move it with `projectId` |
| `/api/metrics/{metricId}/thresholds` | GET, POST | Threshold version history; POST appends a version effective now or at an optional `effectiveFrom` after the latest version (future dates schedule it; an undated POST returns `409 threshold_effective_conflict` while a version is scheduled) |
| `/api/metrics/{metricId}/thresholds/{versionId}` | DELETE | Delete a threshold version; the previous version covers its period |
| `/api/metrics/{metricId}/evaluation` | GET  | Graded summary and series (`preset`, `anchor`); `202`/`503` with `Retry-After` while pending or busy |
| `/api/metrics/{metricId}/evaluation/refresh` | POST | Request recalculation of a result at least one minute old |

The logical-test list accepts `limit` (default 20, max 100), optional `status`
(case insensitive, using the canonical attempt-derived outcome), and `after`.
It returns `{runId, tests, pagination: {limit, nextCursor?}}` in ascending test-ID
order. For the next page, keep the same run and status and send `nextCursor` as
`after`. Paging is not a snapshot: in-flight outcomes can change between
requests. Both the test list and overview return `404` for unknown run IDs.
The run and logical-test `duration` fields use nanoseconds, as do test-detail
durations for attempts and steps. Persisted run statistics use milliseconds
for `statistics.duration`.

The evaluation summary grades the unweighted average of the series readings
with data; `summary.sampleCount` is the number of readings averaged.

Metric evaluations are calculated by the Query service (`QUERY_BACKEND_URL`);
API resolves the saved Metric, Filter and threshold history and admits at most
16 concurrent evaluations per replica with a 10-second deadline. Filters used by
Metrics cannot be deleted or changed to an incompatible query (`409
filter_in_use` with `dependents`). See
[Projects and Metrics](../../docs/projects-metrics-contract.md).

Test and run detail responses omit attachment bodies. Fetch attachment
metadata from the test attachments endpoint; each item includes a `content_url`
for retrieving or previewing its bytes. The older storage-key endpoint remains
available for existing links.

Attachment storage keys may contain slashes and other URL-sensitive characters.
Encode the key when building the URL (for example,
`/api/attachments/attachments%2Fobject.txt`). The API decodes the key once before
looking up its PostgreSQL metadata and requesting the stored object.

New external uploads use
`<run_id>/<test_id>/<zero-based-attempt>/<step_id>/<sha256>.<mime-extension>`.
Test-level attachments use `_test` for the step directory. Scope components are
escaped so embedded slashes cannot change the directory layout. Original names
are retained as display metadata in PostgreSQL, not in object keys or new S3
object metadata. Existing flat UUID object keys remain readable.
Test and step events use their reported retry index. Standalone failure/error
events have no retry index in the current protocol and retain the existing
attempt-0 behavior.

When `STORAGE_DRIVER=s3` is configured, ingestion uploads attachment bodies,
including legacy step attachments embedded in metadata, before publishing
events to JetStream and replaces them with scoped S3 references. If S3 is
unavailable, ingestion returns an error instead of publishing or storing a
fallback inline copy. The processor also uploads S3 attachments from older
queued events and does not fall back inline on upload failure.

To inventory existing inline attachment bodies without changing data:

```bash
STORAGE_DRIVER=s3 go run ./components/migrate-attachments --dry-run
```

After confirming the inventory and available bucket/database capacity, run the
same command without `--dry-run` to migrate inline bodies in bounded,
resumable batches. The migration verifies S3 object metadata before replacing
PostgreSQL bodies and safely stops if an attempt changes concurrently. Keep
the PostgreSQL and S3 settings pointed at the intended production resources;
the command does not migrate local filesystem objects or external URI
references.

Text attachments support `?preview=1` for a bounded 4 KiB snippet and
`?preview=full` for full text up to 16 MiB. These JSON responses are served
through the API, avoiding browser CORS requirements on the storage bucket.
The UI displays text safely as text, with **Show all** and **Show less** controls.

**Query Parameters for `/api/tests`:**

- `runId` - Filter by run ID
- `status` - Filter by status (PASSED, FAILED, SKIPPED)
- `project` - Filter by project name
- `limit` - Number of results (default: 20)
- `offset` - Pagination offset (default: 0)

**Example REST Queries:**

```bash
# List all tests
curl http://localhost:8080/api/tests

# Filter by status
curl http://localhost:8080/api/tests?status=PASSED

# Filter by run
curl http://localhost:8080/api/tests?runId=run-1

# Get specific test with steps
# Get a test within a run
curl http://localhost:8080/api/runs/run-1/tests/test-123

# Get run statistics
curl http://localhost:8080/api/runs/run-1
```

## WebSocket Real-Time Events

The `/ws` endpoint provides real-time streaming of test execution events.

### Connection

```javascript
const ws = new WebSocket("ws://localhost:8080/ws");

ws.onopen = () => console.log("Connected");
ws.onmessage = (event) => {
  const data = JSON.parse(event.data);
  console.log("Event:", data.type, data);
};
```

### Event Format

All events follow this structure:

```json
{
  "type": "test.begin|test.end|step.begin|step.end",
  "timestamp": "2025-11-14T05:00:00Z",
  "data": {
    /* event-specific protobuf data */
  }
}
```

### Event Types

- `test.begin` - Test case execution started
- `test.end` - Test case execution completed
- `step.begin` - Test step started
- `step.end` - Test step completed

The WebSocket implementation is maintained alongside the service code in `components/api/internal/websocket/`. Connect a WebSocket client to `ws://localhost:8080/ws`; live events require `NATS_URL` to be configured.

## Environment Variables

| Variable           | Default        | Description                                          |
| ------------------ | -------------- | ---------------------------------------------------- |
| `PORT`             | `8080`         | HTTP listening port                                  |
| `DATABASE_URL`     | -              | PostgreSQL connection string (required for REST API) |
| `POSTGRES_DSN`     | -              | Alternate PostgreSQL DSN env var                     |
| `POSTGRES_MAX_OPEN_CONNS` | `25`    | Connection pool size (positive integer; invalid values fail startup) |
| `POSTGRES_MAX_IDLE_CONNS` | `5`     | Idle connections (lowered to the open limit if larger) |
| `POSTGRES_CONN_MAX_LIFETIME` | `30m` | Connection lifetime (positive duration)             |
| `NATS_URL`         | -              | NATS server URL for WebSocket (optional)             |
| `NATS_STREAM`      | `tests_events` | JetStream stream name                                |
| `NATS_WS_CONSUMER` | `websocket`    | Consumer name for WebSocket                          |
| `CORS_ALLOWED_ORIGINS` | `*`        | Allowed CORS origins                                 |
| `METRICS_PORT`     | `9090`         | Separate listener for `/metrics`, `/healthz`, `/readyz` (readiness checks PostgreSQL); `off` disables, `0` picks a free port. AIO uses `API_METRICS_PORT`=9092 |
| `OTEL_EXPORTER_OTLP_ENDPOINT` | unset | OTLP metrics collector (see the [processor README](../processor/README.md#telemetry)) |

The API does not use MongoDB. The WebSocket consumer sees the partitioned and live subjects (`tests.events.v1.>`) and de-duplicates the per-partition `run.end` markers.

## Testing

Run the API tests:

```bash
go test ./components/api/... -v
```

```bash
# Health check
curl http://localhost:8080/health

# Service info
curl http://localhost:8080/

# REST API
curl http://localhost:8080/api/tests
```

### WebSocket connection

1. Start NATS:

   ```bash
   mise run infra:nats:up
   ```

2. Start API service with NATS:

   ```bash
   NATS_URL='nats://localhost:4222' ./bin/api
   ```

3. In another terminal, send test events via ingestion service:

   ```bash
   # Start ingestion
   NATS_URL='nats://localhost:4222' ./bin/ingestion

   # Send test events (use your test reporter or manual gRPC calls)
   ```

4. Observe events from your WebSocket client.

## Future Enhancements

- GraphQL API
- Authentication and OIDC
- [ ] Rate limiting
- Prometheus metrics and OpenTelemetry tracing

For public product status, see the [Observer roadmap](https://observer.stanterprise.com/docs/roadmap/).
