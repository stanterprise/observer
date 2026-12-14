# Observer Service - AI Agent Instructions

## Purpose

This file is for high-impact coding guidance only.

Keep this file focused on:

- Architecture boundaries
- Data-layer rules
- Reliability and safety constraints
- Coding/testing conventions that prevent regressions

Avoid duplicating full runbooks that already exist in service READMEs.

## Architecture Overview

Observer is a test observability system that ingests test execution events via gRPC and processes them through NATS JetStream.

### Deployment Modes

- All-in-One (AIO): single container for local/dev workflows
- Distributed: multi-container deployment for CI/production

### High-Level Flow

```text
Test Reporter -> Ingestion (gRPC) -> NATS JetStream ---> Processor -> PostgreSQL (authoritative)
                                                  \--> API WS relay -> Web UI

                                      MongoDB (secondary): live step buffer only
                                      API Service reads from PostgreSQL
```

### Components

1. Ingestion Service (`components/ingestion/`)
   - Stateless gRPC endpoint
   - Validates events and publishes to NATS on partition subjects (`tests.events.v1.pNN.<type>`, `NATS_PARTITIONS` default 64); fans `run.end` out to all partitions
   - No direct persistence

2. Processor Service (`components/processor/`)
   - One durable JetStream consumer per partition (`<NATS_CONSUMER>-pNN`, `MaxAckPending=1`) plus a worker semaphore (`PROCESSOR_WORKERS`); engine in `components/processor/internal/consumer/`, routing/keys in `internal/partition/`
   - Writes relational execution data to PostgreSQL via `internal/repository/postgres/`; run finalization uses the run-end barrier (`run_end_barriers`) and `run_stats` is recomputed by a debounced scheduler
   - Uses MongoDB only for live in-flight step buffering (`live_steps`, one doc per step; legacy `live_step_buffers` is dual-read)
   - Failure classes: permanent → DLQ; infra → retried, never DLQ; data → retried then DLQ

3. API Service (`components/api/`)
   - REST + WebSocket
   - PostgreSQL is required for REST API queries
   - Optional NATS subscription for WebSocket event relay

4. Web UI (`components/web/`)
   - React + TypeScript + Tailwind CSS
   - Consumes REST and WebSocket endpoints

## Data Layer Authority

### Primary Data Store: PostgreSQL

PostgreSQL is the source of truth for persisted run data and API reads.

Use these locations for relational work:

- Connection: `internal/database/postgres.go`
- Relational models: `internal/models/relational.go`
- Repository: `internal/repository/postgres/`
- REST handlers: `components/api/internal/api/rest_postgres.go`, `components/api/internal/api/attachments_postgres.go`
- SQL migrations: `migrations/*.sql` via `components/migrate/`

### Secondary Data Store: MongoDB (Limited Scope)

MongoDB is retained for limited transient workflows, primarily active step buffering.

Use these locations only for that scope:

- Connection/index setup: `internal/database/mongodb.go`
- Repository: `components/processor/internal/repository/mongodb/`
- Main collection: `live_steps` (legacy `live_step_buffers` is still read for in-flight tests during migration)

Do not introduce new durable read models in MongoDB unless explicitly requested.

### Data-Path Rules

- API read/query surfaces should target PostgreSQL.
- Durable persistence logic should target PostgreSQL.
- MongoDB updates should stay scoped to transient live-buffer behavior.
- If behavior differs between stores, treat PostgreSQL as canonical.

## Database Connection Conventions

### PostgreSQL

`ConnectPostgresFromEnv()` reads `POSTGRES_DSN` first, then `DATABASE_URL`.

```go
pgDB, err := database.ConnectPostgresFromEnv(logger)
if err != nil {
    logger.Error("postgres connect failed", "error", err)
    os.Exit(1)
}
if pgDB == nil {
    logger.Error("POSTGRES_DSN / DATABASE_URL not set")
    os.Exit(1)
}
defer pgDB.Close()
```

Service expectations:

- API: PostgreSQL required
- Processor: PostgreSQL is primary target; current code allows nil for compatibility, but production should run with PostgreSQL configured

### MongoDB

`ConnectMongoDBFromEnv()` reads `MONGODB_URI` or `MONGO_URI` (or split vars).

Use MongoDB only where the code path is explicitly for step buffer workflows.

## Migrations and Schema Changes

PostgreSQL migrations are mandatory for schema changes. When you modify GORM models in `internal/models/relational.go`, you must create corresponding SQL migrations.

### Migration Workflow

1. **Modify GORM Model**: Update struct in `internal/models/relational.go`
   - Add/remove fields, change types, update tags
   - Example: Add a new nullable field `RawMetadata` to `TestRun` struct

2. **Create Migration Files** in `migrations/` folder:
   - File format: `000NNN_description.{up,down}.sql`
   - Example: `000003_add_raw_metadata_to_run.up.sql` and `.down.sql`
   - Increment the number; check existing migrations for the next available number

3. **Up Migration (forward)**: Add your schema changes in `.up.sql`

   ```sql
   -- migrations/000003_add_raw_metadata_to_run.up.sql
   ALTER TABLE test_runs ADD COLUMN raw_metadata JSONB;
   CREATE INDEX idx_test_runs_raw_metadata ON test_runs USING GIN (raw_metadata);
   ```

4. **Down Migration (rollback)**: Reverse the changes in `.down.sql`

   ```sql
   -- migrations/000003_add_raw_metadata_to_run.down.sql
   DROP INDEX IF EXISTS idx_test_runs_raw_metadata;
   ALTER TABLE test_runs DROP COLUMN IF EXISTS raw_metadata;
   ```

5. **Test Migrations Locally**:
   - Spin up PostgreSQL: `mise run infra:postgres:up` (or use `docker compose up -d`; ensure `POSTGRES_DSN` is set)
   - Run migration forward: `migrate` binary from `components/migrate/` or custom migration runner
   - Verify schema change via `psql` or migration state logs
   - Test rollback: Revert and re-apply to confirm `.down.sql` works
   - Test backward compatibility: Ensure old code can still connect to new schema

6. **Guidelines**:
   - Prefer additive, backward-compatible changes (adding columns, creating new tables)
   - Avoid destructive changes (drop column/table) unless migration/rollback plan is explicit
   - Use `IF EXISTS` / `IF NOT EXISTS` clauses for safety
   - Index frequently queried fields (e.g., run_id, suite_id)
   - Avoid large data transformations in migrations; use processor/API to backfill if needed

7. **Deployment**:
   - Migrations run automatically at service startup via connection initialization or explicit `migrate` call
   - CI/deployment pipelines validate migrations before service restart
   - Monitor migration logs for errors; rollback to previous migration on failure

### MongoDB Changes

MongoDB changes should be minimal and scoped to transient buffer documents/indexes only. Do not create durable schema or read models in MongoDB.

## NATS Integration Patterns

### Publisher

Located in `internal/publisher/nats.go` (routing in `internal/publisher/route.go`, partition keys/subjects in `internal/partition/`).

- Ingestion validates gRPC request
- Publishes event envelope to JetStream on `tests.events.v1.p<NN>.<type>` with `Nats-Msg-Id`; `run.end` goes to every partition
- The partition count is fixed per stream (see `docs/architecture/adr-0001-fixed-64-partitions.md`)

### Consumers

Processor consumes events per partition and routes them by type.

- Persist durable execution state in PostgreSQL
- Use MongoDB only for in-flight step buffering
- Keep handlers idempotent: redelivery and duplicates are expected
- Never block a partition on a poison message: permanent errors go to the DLQ; infra errors are retried
- Operations: `docs/PROCESSOR_RUNBOOK.md`

## gRPC Service Conventions

### Interceptor Chain

Use `internal/server/NewGRPCServer()` chain order:

1. recovery interceptor
2. logging interceptor

### Validation Pattern

Return `InvalidArgument` for client input errors.

```go
if in == nil || in.TestCase == nil {
    return nil, status.Error(codes.InvalidArgument, "test_case is required")
}
```

### Error Handling

- Client errors: `codes.InvalidArgument`
- Internal failures (DB/NATS/etc): `codes.Internal`
- Log with context; do not leak sensitive internals

## Testing Strategy

### Backend

- Use `bufconn` for gRPC unit tests (no TCP port flakiness)
- Add/maintain repository tests for PostgreSQL paths (`internal/repository/postgres/*_test.go`)
- Use NATS integration tests for publish/consume behavior

### Frontend

For UI-affecting changes under `components/web/src/**`, run:

```bash
cd components/web && npm run build
```

Verify:

1. No TypeScript errors
2. No unintended fallback fonts
3. Clear tonal contrast in applicable themes

## Build and Run Guidance (Condensed)

Use root-level mise tasks and service READMEs for detailed commands.

- Build all: `mise run build:all`
- Run tests: `mise run test`
- NATS integration: `mise run test:integration:nats`

For service-specific runtime env examples, prefer:

- `components/api/README.md`
- `components/processor/README.md`
- `README.md`

## Environment Variables (Important)

### Ingestion

- `PORT` (default `50051`)
- `NATS_URL`
- `NATS_STREAM`
- `NATS_SUBJECT_PREFIX`
- `NATS_PARTITIONS` (default `64`; `0` = legacy subjects, rollout/rollback only)
- `METRICS_PORT` (default `9090`)

### Processor

- `NATS_URL`, `NATS_STREAM`, `NATS_CONSUMER`
- `NATS_PARTITIONS` (64), `PROCESSOR_WORKERS` (8), `PROCESSOR_HANDLER_TIMEOUT`, `NATS_ACK_WAIT`, `NATS_NAK_SCHEDULE`, `NATS_LEGACY_DRAIN`, `PROCESSOR_SHUTDOWN_TIMEOUT`
- `STATS_DEBOUNCE`, `RUN_END_BARRIER_TIMEOUT`, `HEAVY_FLUSH_CONCURRENCY`, `MONGO_STEP_BUFFER_TTL`
- `POSTGRES_MAX_OPEN_CONNS`, `POSTGRES_MAX_IDLE_CONNS`, `POSTGRES_CONN_MAX_LIFETIME`, `MONGODB_MAX_POOL_SIZE`, `MONGODB_MIN_POOL_SIZE`
- `METRICS_PORT`, `OTEL_EXPORTER_OTLP_ENDPOINT`
- Full table: `components/processor/README.md` (deprecated no-ops: `-batch-size`, `-max-wait`, `DEFER_QUEUE_*`, `RETAIN_MESSAGES`)
- `POSTGRES_DSN` or `DATABASE_URL` (primary persistence path)
- `MONGODB_URI` or `MONGO_URI` (live step buffer path)

### API

- `PORT` (default `8080`)
- `POSTGRES_DSN` or `DATABASE_URL` (required)
- `NATS_URL` (optional, for WebSocket relay)
- `NATS_STREAM`, `NATS_WS_CONSUMER`
- `CORS_ALLOWED_ORIGINS`

## Code Style and Patterns

### Logger Nil-Safety

Library-style constructors/functions that accept `*slog.Logger` should handle nil safely.

```go
if logger == nil {
    logger = slog.Default()
}
```

### Import Aliases

Use `m` for models imports where already established:

```go
import m "github.com/stanterprise/observer/internal/models"
```

### Graceful Shutdown Pattern

Use signal handling with bounded shutdown timeout in service entrypoints.

```go
sigCh := make(chan os.Signal, 1)
signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)

ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
defer cancel()
```

## Frontend Implementation Guardrails (Stitch)

When editing UI under `components/web/src/**`, treat Stitch guidance as source-of-truth:

- Tokens/usage: `components/web/src/lib/styleGuide.ts`
- Policy: `components/web/STYLE_GUIDE.md`
- Fonts/variables: `components/web/src/index.css`

Follow existing project visual language and accessibility requirements.

## Common Tasks

### Add New gRPC Method

1. Update protobuf in `stanterprise/proto-go`
2. Bump dependency in `go.mod`
3. Implement ingestion handler in `internal/server/server.go`
4. Add/update processor event handling in `components/processor/internal/consumer/`
5. Add `bufconn` tests in `tests/`

### Add Database Change

1. Add SQL migration(s) under `migrations/`
2. Update relational models/repository (`internal/models/relational.go`, `internal/repository/postgres/`)
3. Update API response/query behavior in `components/api/internal/api/rest_postgres.go`
4. Add/adjust tests for migration + repository + API paths

### Debug PostgreSQL Connection

- Verify DSN env (`POSTGRES_DSN` or `DATABASE_URL`)
- Confirm API startup logs for postgres connect success/failure
- Use migration tool (`components/migrate`) to verify schema state

### Debug MongoDB Buffer Path

- Verify Mongo env (`MONGODB_URI` / `MONGO_URI`)
- Confirm `live_steps` indexes (`live_steps_b_o_idx`, TTL on `ttl_at`) are created at startup
- Scope debugging to active step buffering only

### Debug NATS

- Check NATS logs and stream/consumer state (`nats consumer ls tests_events`: one `processor-pNN` per partition)
- Validate ack/NAK behavior and DLQ routing (`tests.events.v1.dlq`); see `docs/PROCESSOR_RUNBOOK.md`
