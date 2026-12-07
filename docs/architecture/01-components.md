# Core Components

## 1. Ingestion Gateway

- Accepts gRPC calls from reporters.
- Validates protobuf payloads.
- Publishes messages to NATS on partitioned subjects `tests.events.v1.pNN.<type>` (`NATS_PARTITIONS`, default 64) with a `Nats-Msg-Id`; fans `run.end` out to every partition.
- Handles backpressure and transient errors.
- Durable run data is persisted by the processor to PostgreSQL; MongoDB is limited to live-step buffering.

## 2. Event Router / Stream

- Default: **NATS JetStream** (lightweight, simple).
- Alternative: Kafka for higher scale (planned; not implemented).
- Subjects (stream `tests_events`):
  - `tests.events.v1.p<NN>.<type>` (partitioned events), `tests.events.v1.live.<type>` (stdout/stderr/heartbeat), `tests.events.v1.<type>` (legacy), `tests.events.v1.dlq` (dead letters). See [Data flow](02-dataflow.md#partitioned-subjects) and [ADR 0001](adr-0001-fixed-64-partitions.md).
  - `tests.summaries.v1`, `tests.errors.v1` are planned/design topics only.

## 3. Processor / Indexer

- Consumes test events through one durable consumer per partition (`MaxAckPending=1`) and a per-replica worker pool (`PROCESSOR_WORKERS`).
- Writes structured data to PostgreSQL; run statistics are recomputed by a debounced scheduler and runs are finalized by the run-end barrier and its sweeper.
- Uses MongoDB `live_steps` (one document per step) for live-step buffering; the legacy `live_step_buffers` collection is still read during migration.
- Serves `/metrics`, `/healthz` and `/readyz`. See [Data flow](02-dataflow.md) and the [processor runbook](../PROCESSOR_RUNBOOK.md).
- Uploads artifacts through the configured artifact storage driver.
- Summary emission for fast UI queries remains a design goal, not a separate current stream.

## 4. Databases

| Mode        | Engine               | Notes                                                                                               |
| ----------- | -------------------- | --------------------------------------------------------------------------------------------------- |
| AIO         | MongoDB + PostgreSQL | Embedded MongoDB live buffer plus embedded relational DB; PostgreSQL is canonical for durable runs. |
| Distributed | MongoDB + PostgreSQL | Embedded or external services; MongoDB buffers live steps and PostgreSQL stores durable runs.       |

## 5. Artifact Storage

| Mode        | Storage               | Path                                            |
| ----------- | --------------------- | ----------------------------------------------- |
| AIO         | Local FS              | `/data/artifacts`                               |
| Distributed | MinIO / S3-compatible | Configurable bucket through the storage driver. |

## 6. API / GraphQL

- Serves the UI and external integrations through REST.
- **WebSocket endpoint (`/ws`) for real-time event streaming** ✅
- NATS JetStream consumer for event relay to connected clients.
- Provides authentication middleware (future; not implemented).
- Exposes `/api/graphql` and `/metrics` endpoints (planned; not registered by the current API).
- Multiple WebSocket clients supported with automatic connection management.

## 7. Web UI

- Built with React + Tailwind + shadcn/ui.
- Displays runs, tests, steps, and artifacts.
- Receives persisted data through REST and live updates through WebSocket.

## 8. Auth Layer

| Mode        | Method                                              |
| ----------- | --------------------------------------------------- |
| AIO         | Single dev token (planned; not implemented)         |
| Distributed | OIDC (GitHub, Okta, etc.; planned, not implemented) |
