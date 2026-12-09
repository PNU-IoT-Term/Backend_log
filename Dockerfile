# Stage 1: Build static Go binary using Red Hat UBI9 Go Toolset (Go 1.27.4, default USER 1001)
FROM registry.access.redhat.com/ubi9/go-toolset:1.27 AS builder

WORKDIR /opt/app-root/src

# Copy module manifests first to maximize layer caching (single glob go.* matches go.mod and go.sum)
COPY --chown=1001:0 go.* ./
RUN GOTOOLCHAIN=local go mod download

COPY --chown=1001:0 . .
RUN CGO_ENABLED=0 GOOS=linux GOTOOLCHAIN=local \
    go build -trimpath -ldflags="-s -w" -o /tmp/server ./cmd/server && \
    chmod 0555 /tmp/server

# Stage 2: Minimal Red Hat UBI9 Micro runtime compatible with OpenShift restricted-v2 SCC
FROM registry.access.redhat.com/ubi9/ubi-micro:9.9

LABEL org.opencontainers.image.title="log-api" \
      org.opencontainers.image.description="Admin log/metric API over LokiStack and Thanos Querier for the team5 namespace"

COPY --from=builder --chown=0:0 /tmp/server /usr/local/bin/server

ENV PORT=8080

EXPOSE 8080

# Non-root fallback UID with root GID 0 (OpenShift restricted-v2 overrides UID with an arbitrary namespace UID)
USER 1001:0

# Exec form ensures the Go server runs as PID 1 and receives SIGTERM directly for graceful shutdown
ENTRYPOINT ["/usr/local/bin/server"]
