# Dockerfile for Ingestion service
# gRPC endpoint that accepts test events and publishes to NATS

# ============================================================================
# Builder stage
# ============================================================================
FROM --platform=$BUILDPLATFORM golang:1.27.5-alpine AS builder

# Install ca-certificates for HTTPS connections during go mod download
# hadolint ignore=DL3018
RUN apk add --no-cache ca-certificates

WORKDIR /build

# Copy go mod files and download dependencies (cached layer)
COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod,sharing=locked \
    go mod download && go mod verify

# Copy only necessary source files
COPY components/ingestion/ ./components/ingestion/
COPY internal/ ./internal/

# Build ingestion binary with optimizations
# TARGETARCH is automatically set by BuildKit for multi-platform builds
ARG TARGETARCH
ARG VERSION=dev
ARG COMMIT=unknown
ARG BUILD_DATE=unknown
RUN --mount=type=cache,target=/go/pkg/mod,sharing=locked \
    --mount=type=cache,target=/root/.cache/go-build,sharing=locked \
    CGO_ENABLED=0 GOOS=linux GOARCH=${TARGETARCH} \
    go build -ldflags="-w -s -extldflags '-static' -X github.com/stanterprise/observer/internal/version.Version=${VERSION} -X github.com/stanterprise/observer/internal/version.Commit=${COMMIT} -X github.com/stanterprise/observer/internal/version.BuildDate=${BUILD_DATE}" \
    -o /bin/ingestion ./components/ingestion

# ============================================================================
# Runtime stage
# ============================================================================
FROM alpine:3.20

# Install minimal runtime dependencies
# hadolint ignore=DL3018
RUN apk add --no-cache ca-certificates tzdata

# Copy ingestion binary from builder
COPY --from=builder /bin/ingestion /usr/local/bin/ingestion

# Environment variables
ENV PORT=50051 \
    NATS_URL=nats://nats:4222 \
    NATS_STREAM=tests_events \
    NATS_SUBJECT_PREFIX=tests.events.v1

# Expose gRPC port
EXPOSE 50051

# Run ingestion service
CMD ["/usr/local/bin/ingestion"]
