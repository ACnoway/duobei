# Stage 1: Build React console on native build platform
FROM --platform=$BUILDPLATFORM node:24-slim AS web-builder
WORKDIR /src/web
COPY web/package.json web/package-lock.json ./
RUN npm ci
COPY web/ ./
COPY deploy/get-agent.sh deploy/docker-compose.agent.yml /src/deploy/
RUN npm run build

# Both targets share module downloads. The agent never needs Node or the console.
FROM --platform=$BUILDPLATFORM golang:1.27.5-trixie AS go-base
ARG TARGETOS=linux
ARG TARGETARCH=amd64
ARG VERSION=dev
ARG COMMIT=dev
ARG BUILD_TIME=unknown
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . ./

FROM go-base AS agent-builder
RUN CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} \
    go build -trimpath \
    -ldflags="-s -w -X github.com/ACnoway/duobei/internal/version.Version=${VERSION} -X github.com/ACnoway/duobei/internal/version.Commit=${COMMIT} -X github.com/ACnoway/duobei/internal/version.BuildTime=${BUILD_TIME}" \
    -o /out/duobei-agent ./cmd/duobei-agent

FROM go-base AS go-builder
COPY --from=web-builder /src/web/dist ./web/dist
RUN CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} \
    go build -trimpath \
    -ldflags="-s -w -X github.com/ACnoway/duobei/internal/version.Version=${VERSION} -X github.com/ACnoway/duobei/internal/version.Commit=${COMMIT} -X github.com/ACnoway/duobei/internal/version.BuildTime=${BUILD_TIME}" \
    -o /out/duobei ./cmd/duobei

# Shared non-root runtime; only the control plane exposes HTTP.
FROM debian:trixie-slim AS runtime
LABEL org.opencontainers.image.title="Duobei (多备一份)" \
      org.opencontainers.image.description="Self-hosted multi-node backup panel with offline-recoverable archives" \
      org.opencontainers.image.source="https://github.com/ACnoway/duobei"

RUN apt-get update && apt-get install -y --no-install-recommends \
      ca-certificates curl restic rclone rsync sqlite3 tzdata \
    && rm -rf /var/lib/apt/lists/* \
    && groupadd --gid 10001 duobei \
    && useradd --uid 10001 --gid duobei --home-dir /var/lib/duobei --shell /usr/sbin/nologin duobei

COPY LICENSE /usr/share/doc/duobei/LICENSE
RUN mkdir -p /var/lib/duobei/server /var/lib/duobei/agent/work /var/lib/duobei/repos /var/lib/duobei/restores /etc/duobei/keys \
    && chown -R duobei:duobei /var/lib/duobei /etc/duobei/keys \
    && chmod 0700 /var/lib/duobei/server /var/lib/duobei/agent /etc/duobei/keys

FROM runtime AS agent
LABEL org.opencontainers.image.title="Duobei Agent" \
      org.opencontainers.image.description="Standalone outbound Duobei agent"
COPY --from=agent-builder /out/duobei-agent /usr/local/bin/duobei-agent
ENV DUOBEI_AGENT_DIR=/var/lib/duobei/agent \
    DUOBEI_ALLOWED_SOURCES=/mnt/sources \
    DUOBEI_ALLOWED_REPOS=/var/lib/duobei/repos \
    DUOBEI_ALLOWED_RESTORES=/var/lib/duobei/restores
USER duobei
ENTRYPOINT ["/usr/local/bin/duobei-agent"]

FROM runtime AS server
COPY --from=go-builder /out/duobei /usr/local/bin/duobei
ENV DUOBEI_LISTEN=:8090 \
    DUOBEI_DATA_DIR=/var/lib/duobei/server \
    DUOBEI_KEY_FILE=/etc/duobei/keys/master.key \
    DUOBEI_AGENT_DIR=/var/lib/duobei/agent \
    DUOBEI_ALLOWED_SOURCES=/mnt/sources
USER duobei
EXPOSE 8090
HEALTHCHECK --interval=30s --timeout=5s --start-period=10s --retries=3 \
    CMD curl -fsS --noproxy '*' "${DUOBEI_HEALTH_URL:-http://127.0.0.1:${DUOBEI_LISTEN##*:}/api/v1/healthz}" >/dev/null || exit 1
ENTRYPOINT ["/usr/local/bin/duobei"]
CMD ["server"]
