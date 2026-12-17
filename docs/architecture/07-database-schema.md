# Database Schema

PostgreSQL is the source of truth for durable run data and API reads. Current models are defined in [`internal/models/relational.go`](../../internal/models/relational.go), and SQL migrations under [`migrations/`](../../migrations/) are authoritative. MongoDB is used only for transient `live_steps` data (formerly `live_step_buffers`).

## Core Tables

| Table            | Purpose                                                                                |
| ---------------- | -------------------------------------------------------------------------------------- |
| `runs`           | Logical test-run executions                                                            |
| `run_markers`    | Standalone and key-value classifications associated with logical runs                  |
| `run_executions` | Individual executions and shard metadata                                               |
| `suites`         | Test suite hierarchy                                                                   |
| `tests`          | Individual logical test cases                                                          |
| `test_attempts`  | Test attempt status, timing, steps, failures, and output                               |
| `attachments`    | Attachment metadata and storage keys                                                   |
| `run_stats`      | Aggregated run statistics                                                              |
| `steps`          | Conceptual test-step data; stored in `test_attempts.steps` JSONB, not a separate table |
| `signals`        | Metrics/counters were a design concept; no dedicated table exists in the current model |

## Example Columns

**runs**

- id, name, status, metadata, initiated_by, project_name
- started_at, finished_at, duration
- Earlier examples referred to branch, sha, and actor; these are not dedicated columns in the current `runs` model and may be supplied through metadata.

**tests**

- id, run_id, suite_id, name, title, status, duration
- location, retry_count, retry_index, metadata

**test_attempts**

- id, run_id, test_id, execution_id, attempt_index
- status, started_at, finished_at, duration, steps

**attachments**

- id, test_id, test_attempt_id, kind, storage_key, checksum
- Earlier design notes called the table `artifacts` and used `uri` / `sha256`; current relational models use `attachments` and storage metadata.

## Indexes

- `run_markers(run_id)` and fixed-width `md5(key), md5(value)` lookup indexes.
  Digests only narrow candidates; complete case-sensitive text pairs determine
  identity. Insert guards serialize on the owning run and prevent duplicates
  without imposing B-tree entry-size limits on Marker text. Associations are
  immutable; edits are individual remove/add operations.
- `tests(run_id)`
- `runs(status, started_at)` (the former `runs(branch, created_at)` example is not a current index)
- `attachments(test_id)`
- Additional indexes are maintained in model tags and SQL migrations.

## Run-End Barrier Tables

Migration [`000003_run_end_barriers`](../../migrations/000003_run_end_barriers.up.sql) adds two tables (created with `IF NOT EXISTS`, no foreign key to `runs`):

| Table                      | Columns                                                                                                              | Key                                   |
| -------------------------- | -------------------------------------------------------------------------------------------------------------------- | ------------------------------------- |
| `run_end_barriers`         | `run_id`, `execution_id`, `partitions_expected`, `first_marker_at`, `payload` (JSONB), `finalized_at`, `partial`      | PK `(run_id, execution_id)`           |
| `run_end_barrier_arrivals` | `run_id`, `execution_id`, `partition`, `arrived_at`                                                                   | PK `(run_id, execution_id, partition)`; FK to the barrier, `ON DELETE CASCADE` |

A partial index `idx_run_end_barriers_open` on `first_marker_at WHERE finalized_at IS NULL` serves the sweeper. A barrier is finalized when `partitions_expected` arrivals exist, or by the sweeper with `partial = true`. See [Data flow](02-dataflow.md#run-end-barrier). Apply the migration before the new processor image runs.

`saved_filters` (`id`, nullable `name`, `scope`, `oql`, `created_at`, `updated_at`; index `idx_saved_filters_created_at`) stores reusable OQL queries saved from Explore. See [Run Search](../search.md#saved-filters).

## MongoDB Live Steps

MongoDB stores transient live step data in the `live_steps` collection, one document per step. It is not the durable run-data store; completed run records remain in PostgreSQL, and a lost or expired document only affects a test that is still running.

| Field                    | Meaning                                                              |
| ------------------------ | -------------------------------------------------------------------- |
| `_id`                    | `<bufferKey>#<stepId>`; `<bufferKey>` is `<run>:execution:<exec>:<test>:a<attempt>` |
| `b`, `sid`, `p`          | buffer key, step id, parent step id                                  |
| `o`                      | begin ordinal = JetStream stream sequence (`$min`)                   |
| `bs`, `es`               | begin / end half received                                            |
| `bst`, `est`, `dur`, ... | begin- and end-side fields merged by upserts in either order         |
| `ca`, `ua`, `ttl_at`     | created, updated, expiry                                             |

Indexes: `live_steps_b_o_idx {b:1, o:1}` and TTL index `live_steps_ttl_at_ttl` on `ttl_at` (`expireAfterSeconds: 0`), both ensured at processor start. `MONGO_STEP_BUFFER_TTL` (default 15m) sets `ttl_at`. On `test.end` the processor reads the documents by `{b, o}`, rebuilds the tree, commits to PostgreSQL, then deletes them.

**Legacy dual-read:** the previous design kept one growing `live_step_buffers` document per attempt. The processor still ensures its indexes and, when flushing an attempt, overlays any legacy document for it, so tests in flight during the upgrade complete. New writes only go to `live_steps`. Drop `live_step_buffers` once no pre-upgrade test is in flight (at the latest after the 15-minute TTL).

## Migrations

Migrations are checked-in SQL files embedded and applied by the repository's
golang-migrate runner (`components/migrate`). Local AutoMigrate does not install the
Marker SQL guards or digest indexes; use SQL migrations for production and
integration validation. See [Marker migration guidance](../markers.md).
