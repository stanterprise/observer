# Observer Build & Run Quick Reference

## Build

```bash
mise run build:all
```

## Run (local binaries + local infra)

```bash
mise run infra:mongo:up
docker compose up -d postgres
mise run infra:nats:up

NATS_URL=nats://localhost:4222 ./bin/ingestion

POSTGRES_DSN='postgres://observer:password@localhost:5432/observer?sslmode=disable' \
MONGODB_URI='mongodb://root:password@localhost:27017/observer?authSource=admin' \
NATS_URL=nats://localhost:4222 ./bin/processor

POSTGRES_DSN='postgres://observer:password@localhost:5432/observer?sslmode=disable' \
NATS_URL=nats://localhost:4222 ./bin/api
```

## Run (Docker Compose)

```bash
# Distributed
docker compose --profile dist up -d

# All-in-one
docker compose --profile aio up -d
```

## Test

```bash
mise run test

# NATS integration tests (requires NATS running)
mise run test:integration:nats
```

## Format / lint

```bash
mise run fmt
mise run lint
go vet ./...
```
