# syntax=docker/dockerfile:1.7
# Dockerfile for All-in-One (AIO) deployment mode
# Single container with embedded databases and NATS, ingestion, processor, Query, API, and Web UI
# Managed via s6-overlay process supervisor

# ============================================================================
# Web UI Builder stage - Build React application
# ============================================================================
FROM --platform=$BUILDPLATFORM node:24-alpine AS web-builder

WORKDIR /build

# Copy package files (cached layer)
COPY components/web/package*.json ./

# Install all dependencies (including dev deps needed for build)
# Use cache mount for npm to speed up rebuilds
RUN --mount=type=cache,target=/root/.npm \
    npm ci --ignore-scripts

# Copy source code
COPY components/web/ ./

# Build the application
ARG VERSION=dev
RUN VITE_APP_VERSION=${VERSION} npm run build

# ============================================================================
# Go Builder stage - Build Go binaries for Linux
# ============================================================================
FROM --platform=$BUILDPLATFORM golang:1.27.5-bookworm AS go-builder

WORKDIR /build

# Copy go mod files and download dependencies (cached layer)
COPY go.mod go.sum ./

# Use cache mount for Go modules to avoid re-downloading on each build
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    go mod download && go mod verify

# Copy only necessary source files
COPY components/ingestion/ ./components/ingestion/
COPY components/processor/ ./components/processor/
COPY components/api/ ./components/api/
COPY components/query/ ./components/query/
COPY components/migrate/ ./components/migrate/
COPY migrations/ ./migrations/
COPY internal/ ./internal/

# Build all service binaries for Linux
# TARGETARCH is automatically set by BuildKit for multi-platform builds
ARG TARGETARCH
ARG VERSION=dev
ARG COMMIT=unknown
ARG BUILD_DATE=unknown
ENV GO_LDFLAGS="-w -s -extldflags '-static' -X github.com/stanterprise/observer/internal/version.Version=${VERSION} -X github.com/stanterprise/observer/internal/version.Commit=${COMMIT} -X github.com/stanterprise/observer/internal/version.BuildDate=${BUILD_DATE}"

# Use cache mounts for faster builds across architectures
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 GOOS=linux GOARCH=${TARGETARCH} \
    go build -ldflags="${GO_LDFLAGS}" -tags 'netgo osusergo' \
    -o /bin/ingestion ./components/ingestion && \
    CGO_ENABLED=0 GOOS=linux GOARCH=${TARGETARCH} \
    go build -ldflags="${GO_LDFLAGS}" -tags 'netgo osusergo' \
    -o /bin/processor ./components/processor && \
    CGO_ENABLED=0 GOOS=linux GOARCH=${TARGETARCH} \
    go build -ldflags="${GO_LDFLAGS}" -tags 'netgo osusergo' \
    -o /bin/api ./components/api && \
    CGO_ENABLED=0 GOOS=linux GOARCH=${TARGETARCH} \
    go build -ldflags="${GO_LDFLAGS}" -tags 'netgo osusergo' \
    -o /bin/query ./components/query
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 GOOS=linux GOARCH=${TARGETARCH} \
    go build -ldflags='-w -s -extldflags "-static"' -tags 'netgo osusergo' \
    -o /bin/migrate ./components/migrate

# ============================================================================
# Runtime stage - Debian with s6-overlay, Nginx, MongoDB, PostgreSQL, NATS, and all services
# ============================================================================
FROM debian:bookworm-slim
SHELL ["/bin/bash", "-o", "pipefail", "-c"]

# s6-overlay, NATS, MongoDB, and PostgreSQL versions
ARG S6_OVERLAY_VERSION=3.2.0.0
ARG NATS_VERSION=2.10.24
ARG MONGODB_VERSION=7.0.15
ARG POSTGRES_MAJOR=15

# Package versions follow the Debian Bookworm repository state at build time.
# hadolint ignore=DL3008
RUN --mount=type=cache,target=/var/cache/apt,sharing=locked \
    --mount=type=cache,target=/var/lib/apt,sharing=locked \
    apt-get update && \
    apt-get install -y --no-install-recommends \
        ca-certificates \
        nginx \
        postgresql-${POSTGRES_MAJOR} \
        postgresql-client-${POSTGRES_MAJOR} \
        procps \
        xz-utils \
        gnupg \
        curl && \
    update-ca-certificates

# Install MongoDB.
RUN MONGO_ARCH=$(dpkg --print-architecture) && \
    if [ "${MONGO_ARCH}" = "arm64" ]; then \
        curl -fsSLO https://fastdl.mongodb.org/linux/mongodb-linux-aarch64-ubuntu2204-7.0.15.tgz && \
        tar -xzf mongodb-linux-aarch64-ubuntu2204-7.0.15.tgz && \
        cp mongodb-linux-aarch64-ubuntu2204-7.0.15/bin/mongod /usr/local/bin/mongod && \
        chmod +x /usr/local/bin/mongod && \
        rm -rf mongodb-linux-aarch64-ubuntu2204-7.0.15*; \
    else \
        curl -fsSL https://www.mongodb.org/static/pgp/server-7.0.asc | gpg --dearmor -o /usr/share/keyrings/mongodb-server-7.0.gpg && \
        echo "deb [ signed-by=/usr/share/keyrings/mongodb-server-7.0.gpg ] http://repo.mongodb.org/apt/debian bookworm/mongodb-org/7.0 main" | tee /etc/apt/sources.list.d/mongodb-org-7.0.list && \
        apt-get update && \
        apt-get install -y --no-install-recommends mongodb-org-server=7.0.15 && \
        ln -sf /usr/bin/mongod /usr/local/bin/mongod && \
        apt-get clean && \
        rm -rf /var/lib/apt/lists/*; \
    fi && \
    mkdir -p /var/lib/mongodb /var/log/mongodb && \
    chmod 755 /var/lib/mongodb /var/log/mongodb

# Install NATS server and s6-overlay in parallel (architecture-specific downloads)
RUN NATS_ARCH="$(dpkg --print-architecture)" && \
    S6_ARCH="$(dpkg --print-architecture | sed 's/amd64/x86_64/; s/arm64/aarch64/')" && \
    echo "Installing NATS server for architecture: ${NATS_ARCH}" && \
    echo "Installing s6-overlay for architecture: ${S6_ARCH}" && \
    # Download NATS and s6-overlay in parallel
    curl --fail --show-error --location --remote-name-all --parallel --parallel-immediate --parallel-max 3 \
      "https://github.com/nats-io/nats-server/releases/download/v${NATS_VERSION}/nats-server-v${NATS_VERSION}-linux-${NATS_ARCH}.tar.gz" \
      "https://github.com/just-containers/s6-overlay/releases/download/v${S6_OVERLAY_VERSION}/s6-overlay-noarch.tar.xz" \
      "https://github.com/just-containers/s6-overlay/releases/download/v${S6_OVERLAY_VERSION}/s6-overlay-${S6_ARCH}.tar.xz" && \
    # Extract NATS
    tar xzf "nats-server-v${NATS_VERSION}-linux-${NATS_ARCH}.tar.gz" && \
    mv "nats-server-v${NATS_VERSION}-linux-${NATS_ARCH}/nats-server" /usr/local/bin/ && \
    chmod +x /usr/local/bin/nats-server && \
    # Extract s6-overlay
    tar -C / -Jxpf s6-overlay-noarch.tar.xz && \
    tar -C / -Jxpf "s6-overlay-${S6_ARCH}.tar.xz" && \
    # Clean up
    rm -rf "nats-server-v${NATS_VERSION}-linux-${NATS_ARCH}" s6-overlay-noarch.tar.xz "s6-overlay-${S6_ARCH}.tar.xz"

# Copy service binaries from Go builder stage
COPY --from=go-builder /bin/ingestion /usr/local/bin/
COPY --from=go-builder /bin/processor /usr/local/bin/
COPY --from=go-builder /bin/api /usr/local/bin/
COPY --from=go-builder /bin/query /usr/local/bin/
COPY --from=go-builder /bin/migrate /usr/local/bin/

# Ensure binaries are executable
RUN chmod +x /usr/local/bin/ingestion /usr/local/bin/processor /usr/local/bin/api /usr/local/bin/query /usr/local/bin/migrate

# Copy Web UI from web builder stage
COPY --from=web-builder /build/dist /var/www/html

# Copy and configure full Nginx config for AIO mode (API backend on localhost:8080)
COPY docker/nginx/nginx.aio.conf.template /etc/nginx/nginx.conf.template
RUN sed "s/\${API_BACKEND_HOST}/localhost/g; s/\${API_BACKEND_PORT}/8080/g" \
    /etc/nginx/nginx.conf.template > /etc/nginx/nginx.conf && \
    sed -i 's|/usr/share/nginx/html|/var/www/html|g' /etc/nginx/nginx.conf && \
    rm -f /etc/nginx/nginx.conf.template /etc/nginx/sites-enabled/default

# Copy the shared NATS config used by distributed mode.
COPY nats-server.conf /etc/nats/nats-server.conf

# Copy s6-overlay service definitions
COPY docker/s6-overlay/s6-rc.d /etc/s6-overlay/s6-rc.d/

# Make s6 service scripts executable (run: long-running services, up: oneshot initialization)
RUN find /etc/s6-overlay/s6-rc.d -type f \( -name "run" -o -name "up" \) -exec chmod +x {} \;

# Create data directories and Nginx runtime directories with proper permissions
# s6-overlay will run as root, services will run as appropriate users
RUN mkdir -p /data/artifacts /data/db /data/mongodb /data/postgresql /run /run/postgresql \
             /var/lib/nginx /var/cache/nginx && \
    chmod -R 755 /data && \
    chmod 755 /run && \
    chmod -R 755 /var/lib/nginx /var/cache/nginx && \
    # Create database users if they don't exist (MongoDB binary install doesn't create its user)
    id mongodb 2>/dev/null || useradd -r -u 999 mongodb && \
    id postgres 2>/dev/null || useradd -r postgres && \
    chown -R mongodb:mongodb /data/mongodb && \
    chown -R postgres:postgres /data/postgresql /run/postgresql

# Environment variables
ENV MONGODB_URI=mongodb://127.0.0.1:27017/observer \
    OBSERVER_MODE=local \
    POSTGRES_MAJOR=15 \
    STORAGE_DRIVER=local \
    ARTIFACTS_DIR=/data/artifacts \
    STORAGE_LOCAL_BASE_PATH=/data/artifacts \
    STORAGE_LOCAL_BASE_URL=http://localhost/api/attachments \
    NATS_URL=nats://localhost:4222 \
    NATS_STREAM=tests_events \
    NATS_WS_CONSUMER=websocket

# Expose ports
# 80 - Web UI (Nginx)
# 50051 - gRPC ingestion
# 8081 - HTTP health check (for GCE load balancer)
# 8080 - API service (internal, proxied by Nginx)
# 4222 - NATS client
# 8222 - NATS monitoring
# 27017 - MongoDB (internal)
# 5432 - PostgreSQL (internal)
EXPOSE 80 50051 8081 8080 4222 8222 27017 5432

# Use s6-overlay as init system
ENTRYPOINT ["/init"]
