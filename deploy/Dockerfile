# Stage 1: Build React console on native build platform
FROM --platform=$BUILDPLATFORM node:24-slim AS web-builder
WORKDIR /src/web
COPY web/package.json web/package-lock.json ./
RUN npm ci
COPY web/ ./
RUN npm run build

# Stage 2: Cross-compile zero-CGO Go binary with embedded web assets & version metadata
FROM --platform=$BUILDPLATFORM golang:1.27.5-trixie AS go-builder
ARG TARGETOS=linux
ARG TARGETARCH=amd64
ARG VERSION=dev
ARG COMMIT=dev
ARG BUILD_TIME=unknown
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . ./
COPY --from=web-builder /src/web/dist ./web/dist
RUN CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} \
    go build -trimpath \
    -ldflags="-s -w -X github.com/ACnoway/duobei/internal/version.Version=${VERSION} -X github.com/ACnoway/duobei/internal/version.Commit=${COMMIT} -X github.com/ACnoway/duobei/internal/version.BuildTime=${BUILD_TIME}" \
    -o /out/duobei ./cmd/duobei

# Stage 3: Minimal runtime image with Restic and SQLite
FROM debian:trixie-slim
LABEL org.opencontainers.image.title="Duobei (多备一份)" \
      org.opencontainers.image.description="Self-hosted multi-node backup panel with offline-recoverable archives" \
      org.opencontainers.image.source="https://github.com/ACnoway/duobei"

RUN apt-get update && apt-get install -y --no-install-recommends \
      ca-certificates curl restic rclone rsync sqlite3 tzdata \
    && rm -rf /var/lib/apt/lists/* \
    && groupadd --gid 10001 duobei \
    && useradd --uid 10001 --gid duobei --home-dir /var/lib/duobei --shell /usr/sbin/nologin duobei

COPY --from=go-builder /out/duobei /usr/local/bin/duobei
COPY LICENSE /usr/share/doc/duobei/LICENSE
RUN mkdir -p /var/lib/duobei/server /var/lib/duobei/agent/work /var/lib/duobei/repos /var/lib/duobei/restores /etc/duobei/keys \
    && chown -R duobei:duobei /var/lib/duobei /etc/duobei/keys \
    && chmod 0700 /var/lib/duobei/server /var/lib/duobei/agent /etc/duobei/keys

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
