# Dockerfile for Processor service
# Consumes events from NATS and writes to database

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
COPY components/processor/ ./components/processor/
COPY internal/ ./internal/

# Build processor binary
# TARGETARCH is automatically set by BuildKit for multi-platform builds
ARG TARGETARCH
ARG VERSION=dev
ARG COMMIT=unknown
ARG BUILD_DATE=unknown
RUN --mount=type=cache,target=/go/pkg/mod,sharing=locked \
    --mount=type=cache,target=/root/.cache/go-build,sharing=locked \
    CGO_ENABLED=0 GOOS=linux GOARCH=${TARGETARCH} \
    go build -ldflags="-w -s -X github.com/stanterprise/observer/internal/version.Version=${VERSION} -X github.com/stanterprise/observer/internal/version.Commit=${COMMIT} -X github.com/stanterprise/observer/internal/version.BuildDate=${BUILD_DATE}" \
    -o /bin/processor ./components/processor

# ============================================================================
# Runtime stage
# ============================================================================
FROM alpine:3.20

# Install runtime dependencies
# hadolint ignore=DL3018
RUN apk add --no-cache ca-certificates tzdata

# Copy processor binary from builder
COPY --from=builder /bin/processor /usr/local/bin/processor

# Environment variables
ENV NATS_URL=nats://nats:4222 \
    NATS_STREAM=tests_events \
    NATS_CONSUMER=processor \
    APPLY_MIGRATIONS=1

# Run processor service
CMD ["/usr/local/bin/processor"]
