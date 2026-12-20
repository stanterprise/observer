# Observer Service

[![Open in GitHub Codespaces](https://github.com/codespaces/badge.svg)](https://codespaces.new/stanterprise/observer?quickstart=1)

A test observability system for automated test execution. Observer currently integrates with Playwright and operates in two deployment modes:

- 🧩 **All-in-One (AIO)** — Single container with embedded MongoDB, PostgreSQL, and NATS for local/dev use
- ⚙️ **Distributed Mode** — Multi-container deployment for production/CI

> 💡 **Quick Start with Codespaces:** Click the badge above to launch a fully configured development environment in seconds! See [CODESPACES.md](CODESPACES.md) for details.


## Use Observer

The [Observer documentation website](https://observer.stanterprise.com/) is the canonical source for end-user guidance:

- [Getting Started](https://observer.stanterprise.com/docs/getting-started/)
- [Installation and deployment](https://observer.stanterprise.com/docs/install/)
- [Playwright reporter integration](https://observer.stanterprise.com/docs/integrations/playwright-reporter/)
- [Hosted demo](https://observer.rocks)

## Architecture at a glance

- Ingestion receives reporter events over gRPC and publishes them to NATS JetStream.
- The processor persists durable run data to PostgreSQL and uses MongoDB only for live in-flight step buffering.
- The API provides REST queries and an optional NATS-backed WebSocket event relay.
- Query executes run searches against PostgreSQL behind the existing API origin.
- The web UI consumes the API and live event stream.

For component internals, see [`docs/architecture/`](docs/architecture/) and the service READMEs in [`components/`](components/). GraphQL, authentication/OIDC, metrics, Kafka, and non-Playwright reporters are not currently supported interfaces; see the [public roadmap](https://observer.stanterprise.com/docs/roadmap/) for planned work.

For the in-product, server-driven run search API and Explore page, see [`docs/search.md`](docs/search.md).

## Code layout

- `components/` contains every deployable component: the Go services (with component-private code under each service's `internal/` directory) and the React web UI in `components/web/`.
- Root `internal/` contains code shared across services but private to this Go module.
- `components/processor/internal/repository/mongodb/` owns the processor's transient MongoDB live-step buffer.
- `tests/` and `migrations/` contain cross-service tests and database migrations.
- Each image's Dockerfile sits with its component (`components/<component>/Dockerfile`); the all-in-one image is `docker/aio/Dockerfile`. Build from the repo root, and keep each sibling `Dockerfile.dockerignore` allowlist in sync with the Dockerfile's `COPY` inputs.

## Development Environment

### GitHub Codespaces (Recommended)

The fastest way to start developing is with GitHub Codespaces—a complete, pre-configured development environment in your browser:

1. Click the **Open in Codespaces** badge at the top of this README
2. Wait 2-3 minutes for automatic setup
3. Start coding immediately!

Codespaces includes:

- ✅ Mise-managed Go 1.27.5 with dev tools (gopls, golangci-lint, delve)
- ✅ Docker and Docker Compose
- ✅ MongoDB and NATS auto-started
- ✅ VS Code with debugging and Go extensions
- ✅ Pre-built binaries and passing tests

See [CODESPACES.md](CODESPACES.md) for the complete guide.

### Local Development

For local development, ensure you have:

- mise
- Docker and Docker Compose
- Optional: Git, for build metadata

Install the pinned tools and web dependencies:

```bash
make bootstrap
```

## Quick Start

### Build All Components

```bash
mise run build:all
```

This builds:

- `bin/ingestion` - Ingestion service
- `bin/processor` - Processor service
- `bin/api` - API service
- `bin/query` - Search and completion service
- `bin/migrate` - PostgreSQL migrations

### Run Individual Components

```bash
# Start infrastructure services
mise run infra:mongo:up
docker compose up -d postgres
mise run infra:nats:up

# Apply migrations, then start Query in its own terminal.
export POSTGRES_DSN='postgres://observer:password@localhost:5432/observer?sslmode=disable'
./bin/migrate
QUERY_BIND_HOST=127.0.0.1 METRICS_PORT=127.0.0.1:9093 ./bin/query

# Ingestion (stateless, publishes to NATS)
OBSERVER_MODE=local NATS_URL='nats://localhost:4222' ./bin/ingestion

# API (requires PostgreSQL)
POSTGRES_DSN='postgres://observer:password@localhost:5432/observer?sslmode=disable' \
NATS_URL='nats://localhost:4222' \
./bin/api

# Processor (requires PostgreSQL and MongoDB)
POSTGRES_DSN='postgres://observer:password@localhost:5432/observer?sslmode=disable' \
MONGODB_URI='mongodb://root:password@localhost:27017/observer?authSource=admin' ./bin/processor
```

## Tests

```bash
mise run test
```

The test suite uses an in-process `bufconn` listener (no external ports) and validates argument handling.

## Mise Tasks

### Building

- `mise run build:ingestion` – Build ingestion service
- `mise run build:processor` – Build processor service
- `mise run build:api` – Build API service
- `mise run build:query` – Build Query service
- `mise run build:all` – Build all Go components

**Docker Images:**

- `mise run docker:build:all` – Build all Docker images
- `mise run docker:build:aio` – Build the AIO image
- `mise run docker:up:aio` – Build and start the AIO profile

### Running

- `mise run infra:mongo:up` – Start MongoDB
- `mise run infra:nats:up` – Start NATS
- `mise run docker:down` – Stop Docker Compose services

The bundled NATS server defaults to a 48 MiB message payload limit.
Docker Compose and the AIO image use [nats-server.conf](nats-server.conf);
the distributed Helm deployment exposes
[`nats.config.merge.max_payload`](charts/observer/README.md#nats-payload-limit).
External NATS servers must be configured separately. The ingestion server
accepts serialized protobuf messages up to 40 MiB over gRPC. Protobuf JSON
base64-encodes attachment bytes, so an attachment payload of up to 30 MiB can
produce an event near 40 MiB; the 48 MiB NATS limit leaves room for event
metadata and the envelope.

### Testing & Quality

- `mise run test` – Run all Go tests
- `mise run test:race` – Run tests with the race detector
- `mise run test:cover` – Run tests with coverage
- `mise run test:integration` – Run PostgreSQL and NATS integration tests with testcontainers
- `mise run fmt` / `mise run fmt:check` – Format or check Go and web files
- `mise run lint` – Run Go, web, workflow, Dockerfile, and shell checks
- `mise run deps:check` – Check module consistency and known vulnerabilities
- `mise run ci` – Run the local CI checks
- `mise run loadtest` – Run the load + integrity harness; see [`tests/loadgen/README.md`](tests/loadgen/README.md)
- `mise run dev:up` – Start local infrastructure, apply migrations, and run Go services
- `mise run run:api`, `mise run run:ingestion`, `mise run run:processor` – Run an individual service
- `mise run migrate:up` – Apply PostgreSQL migrations

### Component tasks

The root `mise.toml` is a [mise monorepo root](https://mise.jdx.dev/tasks/monorepo.html) and requires mise 2026.10.8 or newer. Components with their own toolchain or task set have their own `mise.toml`, listed under `[monorepo].config_roots`; their tasks run by path from anywhere in the repository:

- `mise run //components/web:dev` – Run the web development server (`build`, `test`, `lint`, `fmt`, `fmt:check`, `knip`, `install` and `clean` are also available)
- `mise run :dev` – The same task from inside `components/web`
- `mise tasks --all` – List root and component tasks
- `mise install --locked --monorepo` – Install root and component tools from their lockfiles

Root aggregates such as `fmt`, `fmt:check` and `lint` depend on the component tasks. Copy `.env.example` to `.env` for local service defaults; mise loads the ignored `.env` automatically. Personal overrides can go in an ignored `mise.local.toml` at the repository root or under a component.

### Tools

- `make bootstrap` – Install pinned tools and web dependencies
- `mise run gen:proto` – Generate Go protobuf code when local `.proto` files exist

## Configuration

Complete per-service tables (defaults, ranges, deprecated flags) are in [`components/ingestion/README.md`](components/ingestion/README.md#environment-variables), [`components/processor/README.md`](components/processor/README.md#environment-variables) and [`components/api/README.md`](components/api/README.md#environment-variables). Helm values map to the same variables ([chart README](charts/observer/README.md#processor-and-ingestion-tuning)). The most important ones:

### Ingestion Service

| Variable                      | Default           | Description                                                                                              |
| ----------------------------- | ----------------- | -------------------------------------------------------------------------------------------------------- |
| `PORT`                        | `50051`           | gRPC listening port                                                                                      |
| `NATS_URL`                    | -                 | NATS server URL (e.g., `nats://localhost:4222`)                                                          |
| `NATS_STREAM`                 | `tests_events`    | JetStream stream name                                                                                    |
| `NATS_SUBJECT_PREFIX`         | `tests.events.v1` | Subject prefix for events                                                                                |
| `NATS_PARTITIONS`             | `64`              | Partition subjects (`0`-`1024`); `0` = legacy subjects (rollout/rollback only). Must match the processor |
| `METRICS_PORT`                | `9090`            | `/metrics`, `/healthz`, `/readyz` (`off` disables)                                                       |
| `OTEL_EXPORTER_OTLP_ENDPOINT` | -                 | OTLP metrics endpoint (optional); `OTEL_EXPORTER_OTLP_INSECURE` for plain-text `host:port`               |

### Processor Service

| Variable                                                                             | Default                 | Description                                                    |
| ------------------------------------------------------------------------------------ | ----------------------- | -------------------------------------------------------------- |
| `POSTGRES_DSN`                                                                       | -                       | PostgreSQL connection string for relational writes             |
| `MONGODB_URI`                                                                        | -                       | MongoDB connection string for live step buffering              |
| `NATS_URL`                                                                           | `nats://localhost:4222` | NATS server URL                                                |
| `NATS_STREAM`                                                                        | `tests_events`          | JetStream stream name                                          |
| `NATS_CONSUMER`                                                                      | `processor`             | Durable name prefix (`<name>-pNN` per partition)               |
| `NATS_PARTITIONS`                                                                    | `64`                    | Partition count (`1`-`1024`), fixed per stream                 |
| `PROCESSOR_WORKERS`                                                                  | `8`                     | Concurrent handlers per replica                                |
| `PROCESSOR_HANDLER_TIMEOUT`                                                          | `1m`                    | Per-event handler timeout                                      |
| `NATS_ACK_WAIT`                                                                      | `15s`                   | Redelivery timeout                                             |
| `NATS_NAK_SCHEDULE`                                                                  | `250ms,1s,5s,15s`       | Retry delays for failed events                                 |
| `NATS_LEGACY_DRAIN`                                                                  | `true`                  | Also drain the pre-partition consumer; `false` after migration |
| `PROCESSOR_SHUTDOWN_TIMEOUT`                                                         | `25s`                   | Drain time after SIGTERM                                       |
| `STATS_DEBOUNCE`                                                                     | `1s`                    | `run_stats` recompute interval                                 |
| `RUN_END_BARRIER_TIMEOUT`                                                            | `2m`                    | Partial finalization of run-end barriers                       |
| `HEAVY_FLUSH_CONCURRENCY`                                                            | `2`                     | Concurrent large live-step flushes                             |
| `MONGO_STEP_BUFFER_TTL`                                                              | `15m`                   | Expiry backstop of `live_steps` documents                      |
| `POSTGRES_MAX_OPEN_CONNS` / `POSTGRES_MAX_IDLE_CONNS` / `POSTGRES_CONN_MAX_LIFETIME` | `25` / `5` / `30m`      | PostgreSQL pool per replica                                    |
| `MONGODB_MAX_POOL_SIZE` / `MONGODB_MIN_POOL_SIZE`                                    | `50` / `10`             | MongoDB pool per replica                                       |
| `METRICS_PORT`                                                                       | `9090`                  | `/metrics`, `/healthz`, `/readyz` (`off` disables)             |

Deprecated no-ops (log a warning): `-batch-size`, `-max-wait`, `-defer-max-attempts`/`DEFER_QUEUE_MAX_ATTEMPTS`, `-defer-ttl`/`DEFER_QUEUE_TTL`, `-retain-messages`/`RETAIN_MESSAGES`. In the AIO image the metrics ports are `PROCESSOR_METRICS_PORT` (9090), `INGESTION_METRICS_PORT` (9091) and `API_METRICS_PORT` (9092).

### API Service

| Variable           | Default        | Description                                        |
| ------------------ | -------------- | -------------------------------------------------- |
| `PORT`             | `8080`         | HTTP listening port                                |
| `POSTGRES_DSN`     | -              | PostgreSQL connection string (required)            |
| `NATS_URL`         | -              | NATS server URL (optional, for WebSocket)          |
| `NATS_STREAM`      | `tests_events` | JetStream stream name for WebSocket relay          |
| `NATS_WS_CONSUMER` | `websocket`    | Consumer name for WebSocket NATS subscription      |
| `METRICS_PORT`     | `9090`         | `/metrics`, `/healthz`, `/readyz` (`off` disables) |

### MongoDB Configuration

MongoDB can be configured using either a connection URI or split environment variables:

| Variable            | Default    | Description                   |
| ------------------- | ---------- | ----------------------------- |
| `MONGODB_URI`       | -          | Full MongoDB connection URI   |
| `MONGO_URI`         | -          | Alias for `MONGODB_URI`       |
| `MONGO_HOST`        | -          | MongoDB server host           |
| `MONGO_PORT`        | `27017`    | MongoDB server port           |
| `MONGO_USER`        | -          | MongoDB username              |
| `MONGO_PASSWORD`    | -          | MongoDB password              |
| `MONGO_DATABASE`    | `observer` | MongoDB database name         |
| `MONGO_AUTH_SOURCE` | `admin`    | MongoDB authentication source |

**Connection URI format:**

```
mongodb://[user:pass@]host[:port]/database[?options]
mongodb+srv://[user:pass@]host/database[?options]
```

## Data Stores

PostgreSQL is the authoritative store for durable run data and API queries. MongoDB is limited to transient in-flight step buffering (`live_steps`, one document per step; the legacy `live_step_buffers` collection is still read during migration). Deployment-specific connection and storage configuration is documented in the [deployment guide](DEPLOYMENT.md).

## Run Markers

Markers are lightweight, case-sensitive classifications, not arbitrary metadata.
Use the existing reporter string, for example
`OBSERVER_MARKER='nightly,product=listings,build=00123'`. Observer parses it into
standalone and key-value Markers without reporter or protobuf changes. The
current wire contract carries this string in run-start `metadata["MARKER"]`
(lowercase `marker` is a fallback).

Run list/detail responses expose `markers: [{key, value}]`. Use **Manage Markers**
on a run or selected runs to add or remove individual assignments without
re-executing tests. Ingestion initializes only newly created run IDs; retries,
later shards, and same-ID reruns never replace manually edited collections.

See the [Marker contract and migration guide](docs/markers.md) for syntax,
structured REST operations, historical-name preservation, preflight SQL, and
breaking REST/ownership limitations.

## WebSocket Real-Time Events

The API service exposes a WebSocket endpoint at `/ws` for real-time test event streaming.

### Connecting to WebSocket

```javascript
const ws = new WebSocket("ws://localhost:8080/ws");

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
    /* event-specific data */
  }
}
```

### Test Client

A simple HTML test client is available at [`docs/websocket-test-client.html`](./docs/websocket-test-client.html). Open it in a browser to connect to the WebSocket endpoint and view real-time events.

**Note**: The WebSocket functionality requires `NATS_URL` to be configured. Without NATS, the WebSocket endpoint will accept connections but won't relay events.

## Logging

Uses Go 1.21+ `slog` with text handler. Interceptors log RPC method, duration, peer, status code, and errors. Panic recovery interceptor converts panics to `Internal` status and logs stack traces.

## Validation

Handlers validate presence of `TestId`. Missing / empty IDs return `InvalidArgument`.

## Service Architecture

The current event path is gRPC ingestion → NATS JetStream (64 partitioned subjects) → one durable consumer per partition in the processor. PostgreSQL stores durable run data; MongoDB is limited to live in-flight step buffering. The API reads from PostgreSQL and can relay live events over WebSocket when NATS is configured. The AIO image bundles services for local evaluation; distributed mode runs them separately. A legacy monolithic binary is retained for compatibility.

## Architecture Documentation

Detailed architecture documentation is available in [`docs/architecture/`](./docs/architecture/):

- [00-overview.md](./docs/architecture/00-overview.md) - System overview
- [01-components.md](./docs/architecture/01-components.md) - Component descriptions
- [02-dataflow.md](./docs/architecture/02-dataflow.md) - Data flow diagrams
- [03-modes.md](./docs/architecture/03-modes.md) - AIO vs Distributed modes
- [adr-0001-fixed-64-partitions.md](./docs/architecture/adr-0001-fixed-64-partitions.md) - Partitioning decision (ADR)
- [Processor runbook](./docs/PROCESSOR_RUNBOOK.md) - Scaling, rollout/rollback, barriers, DLQ, metrics and alerts
- [Processor throughput](./docs/PROCESSOR_THROUGHPUT.md) and the [load-test harness](./tests/loadgen/README.md)

## Web UI

The Observer service includes a modern web interface built with React, TypeScript, and Tailwind CSS.

### Features

- **Real-time Updates**: Live test execution monitoring via WebSocket
- **Test Run Listing**: View all test runs with status, timing, and metadata
- **Responsive Design**: Mobile-friendly interface
- **Configurable Endpoints**: Environment-based API and WebSocket configuration

### Access

- **AIO Mode**: `http://localhost:3000` (Web UI served by Nginx on port 80/3000)
- **Distributed Mode**: `http://localhost:3000` (Standalone Web UI service)

### Development

See [components/web/README.md](./components/web/README.md) for web UI development and [components/web/README-LOCAL-DEV.md](./components/web/README-LOCAL-DEV.md) for running web locally with Docker backend.

**Option 1: Local Web + Docker Backend** (Recommended)

```bash
# Start backend services (DB, NATS, ingestion, processor, API)
docker compose --profile web-dev up -d

# Run web dev server
cd components/web
npm install
npm run dev  # Opens on http://localhost:3000
```

**Option 2: Full Development Mode**

```bash
cd components/web
npm install
npm run dev
```

The development server includes proxying for API and WebSocket endpoints to `localhost:8080`.

## Deployment

For end-user installation and supported deployment paths, use the [public installation guide](https://observer.stanterprise.com/docs/install/). This repository retains chart implementation and operator details in [DEPLOYMENT.md](DEPLOYMENT.md) and [charts/observer/README.md](charts/observer/README.md).

## Roadmap

Current product capability and integration status is maintained in the [public roadmap](https://observer.stanterprise.com/docs/roadmap/). Implementation-specific work remains in this repository's `docs/` and issue tracker.

## CI/CD & Build Optimization

The project uses optimized GitHub Actions workflows with BuildKit cache mounts for fast, efficient builds:

### Build Performance

- **Multi-platform builds** (AMD64 + ARM64) in ~8-12 minutes (first build)
- **Cached rebuilds** in ~2-4 minutes for code changes
- **60-90% faster** than traditional Docker builds

### Workflows

- **docker-publish.yml** - Automated image building and publishing with dual cache strategy
- **build-performance.yml** - Weekly validation of build optimization effectiveness
- **cache-cleanup.yml** - Automated registry cache management

### Documentation

- [Build Optimization Guide](docs/BUILD_OPTIMIZATION.md) - Complete optimization details
- [GitHub Actions Integration](docs/GITHUB_ACTIONS_BUILDS.md) - CI/CD examples and best practices
- [Quick Reference](BUILD_QUICK_REF.md) - Essential commands and troubleshooting

## Development Documentation

This project includes comprehensive development documentation:

- **[CODE_OF_CONDUCT.md](CODE_OF_CONDUCT.md)** - Community guidelines
- **[CONTRIBUTING.md](CONTRIBUTING.md)** - How to contribute
- **[CHANGELOG.md](CHANGELOG.md)** - Version history and changes

### Internal Documentation

The repository contains development workflow documentation used during the project's evolution:

- **`.github/agents/`** - AI agent configurations for development automation (see [.github/README.md](.github/README.md))
- **`.specify/`** - Project specification and governance documentation (see [.specify/README.md](.specify/README.md))
- **`docs/archive/`** - Historical development notes and implementation summaries (see [docs/archive/README.md](docs/archive/README.md))

These files document our development process and provide context for architectural decisions. Contributors don't need to interact with them directly.

## Contributing

See [CONTRIBUTING.md](CONTRIBUTING.md) for setup, workflow, and testing guidance.

## Security

See [SECURITY.md](SECURITY.md) for vulnerability reporting.

## License

Licensed under the Apache License 2.0. See [LICENSE](LICENSE).
