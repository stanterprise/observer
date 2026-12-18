# syntax=docker/dockerfile:1.7
FROM --platform=$BUILDPLATFORM golang:1.27.5-alpine AS builder

WORKDIR /build
COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod,sharing=locked \
    go mod download && go mod verify

COPY components/query/ ./components/query/
COPY internal/ ./internal/

ARG TARGETARCH
ARG VERSION=dev
ARG COMMIT=unknown
ARG BUILD_DATE=unknown
RUN --mount=type=cache,target=/go/pkg/mod,sharing=locked \
    --mount=type=cache,target=/root/.cache/go-build,sharing=locked \
    CGO_ENABLED=0 GOOS=linux GOARCH=${TARGETARCH} \
    go build -ldflags="-w -s -X github.com/stanterprise/observer/internal/version.Version=${VERSION} -X github.com/stanterprise/observer/internal/version.Commit=${COMMIT} -X github.com/stanterprise/observer/internal/version.BuildDate=${BUILD_DATE}" \
    -o /bin/query ./components/query

FROM alpine:3.20

# hadolint ignore=DL3018
RUN apk add --no-cache ca-certificates tzdata
COPY --from=builder /bin/query /usr/local/bin/query

ENV PORT=8082 \
    METRICS_PORT=9090 \
    QUERY_MAX_IN_FLIGHT=5 \
    POSTGRES_MAX_OPEN_CONNS=5 \
    POSTGRES_MAX_IDLE_CONNS=2
EXPOSE 8082 9090
USER 65534:65534
CMD ["/usr/local/bin/query"]
