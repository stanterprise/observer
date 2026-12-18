# Deployment Modes

User-facing installation steps are maintained in the [installation guide](https://observer.stanterprise.com/docs/install/). This page describes deployment topology for implementation and operations.

## 🧩 All-in-One (AIO)

The Docker AIO image runs multiple internal services managed via **s6-overlay**.

### Includes

- `ingestion`, `processor`, `api`, and `query` services managed by `s6-overlay`
- Embedded `nats-server`
- Embedded MongoDB for live-step buffering
- Embedded PostgreSQL for durable run data
- Nginx-served Web UI
- Local artifact store

### Ports

- `80` → Web UI / Nginx (proxies `/api/` and `/ws` to the internal API)
- `50051` → gRPC ingestion
- `8080` → Internal API (also publishable through the Compose AIO profile)
- `4222` → NATS
- `8222` → NATS monitoring
- `27017` → Internal MongoDB
- `5432` → Internal PostgreSQL, optionally published by Compose as `AIO_POSTGRES_PORT`

### Use Case

Ideal for local development, demos, or single-node CI. PostgreSQL stores durable run data; MongoDB is limited to the live-step buffer.

---

## ⚙️ Distributed Mode

Each component runs as an independent container or Kubernetes Deployment.

### Components

- `ingestion` (gRPC entrypoint and NATS publisher)
- `processor` (event consumer and durable PostgreSQL writer)
- `api` (REST API and optional WebSocket relay)
- `query` (search execution and OQL completion against PostgreSQL)
- `web` (separate web UI service)
- `nats` (message broker)
- `postgres` (canonical durable run storage)
- `mongodb` (transient live-step buffer only)

Dependencies may be embedded or external according to the Compose profile or Helm values.

### Scaling

- Processors scale horizontally: the 64 partition consumers are shared by all replicas (useful replicas ≤ `ceil(partitions / workers)`). See the [scaling runbook](../PROCESSOR_RUNBOOK.md#scaling-and-sizing).
- In AIO, processor, ingestion, API, and Query serve metrics on ports 9090
  through 9093 respectively. Query HTTP uses internal port 8082.
- API and web services can run behind downstream load balancers.
- NATS can be clustered independently.
- PostgreSQL remains the source of truth for durable run data.

## Query routing decision

API forwards only the existing search, completion, and scope routes to
[Query](../../components/query/README.md), so direct API clients and web clients
keep the same origin. Saved Filters and their OQL validation remain in API.
Compose and distributed Helm provision Query privately; AIO runs it within the
same container. Query's separate pool and admission limit isolate process load,
not shared database load. Direct ingress routing is deferred.

The legacy `mongo` Compose profile now provisions PostgreSQL and migrations.
Previously it depended on inactive infrastructure services and its API had no
required PostgreSQL DSN. The profile does not install a MongoDB search backend:
MongoDB still buffers live steps, and PostgreSQL stores durable data.

## Helm AIO distinction

Helm AIO is a chart mode, not the same dependency layout as the Docker AIO image. Shipped Helm AIO presets disable the PostgreSQL, MongoDB, and NATS dependency subcharts. See the [Helm chart README](../../charts/observer/README.md) for current chart values and external dependency behavior.
