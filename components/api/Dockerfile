# Dockerfile for API service
# HTTP API and web UI

# ============================================================================
# Builder stage
# ============================================================================
FROM --platform=$BUILDPLATFORM golang:1.27.5-alpine AS builder

# Install ca-certificates for HTTPS connections
# hadolint ignore=DL3018
RUN apk add --no-cache ca-certificates

WORKDIR /build

# Copy go mod files and download dependencies (cached layer)
COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod,sharing=locked \
    go mod download && go mod verify

# Copy only necessary source files
COPY components/api/ ./components/api/
COPY components/migrate/ ./components/migrate/
COPY migrations/ ./migrations/
COPY internal/ ./internal/

# Build API and migration binaries
# TARGETARCH is automatically set by BuildKit for multi-platform builds
ARG TARGETARCH
ARG VERSION=dev
ARG COMMIT=unknown
ARG BUILD_DATE=unknown
RUN --mount=type=cache,target=/go/pkg/mod,sharing=locked \
    --mount=type=cache,target=/root/.cache/go-build,sharing=locked \
    CGO_ENABLED=0 GOOS=linux GOARCH=${TARGETARCH} \
    go build -ldflags="-w -s -X github.com/stanterprise/observer/internal/version.Version=${VERSION} -X github.com/stanterprise/observer/internal/version.Commit=${COMMIT} -X github.com/stanterprise/observer/internal/version.BuildDate=${BUILD_DATE}" \
    -o /bin/api ./components/api && \
    CGO_ENABLED=0 GOOS=linux GOARCH=${TARGETARCH} \
    go build -ldflags='-w -s' \
    -o /bin/migrate ./components/migrate

# ============================================================================
# Runtime stage
# ============================================================================
FROM alpine:3.20

# Install runtime dependencies
# hadolint ignore=DL3018
RUN apk add --no-cache ca-certificates tzdata

# Copy API binary from builder
COPY --from=builder /bin/api /usr/local/bin/api
COPY --from=builder /bin/migrate /usr/local/bin/migrate

# Environment variables
ENV PORT=8080

# Expose HTTP port
EXPOSE 8080

# Run API service
CMD ["/usr/local/bin/api"]
