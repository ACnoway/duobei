# Stage 1: Build React console on native build platform
FROM --platform=$BUILDPLATFORM node:20-slim AS web-builder
WORKDIR /src/web
COPY web/package.json web/package-lock.json* ./
RUN npm ci || npm install
COPY web/ ./
RUN npm run build

# Stage 2: Cross-compile zero-CGO Go binary with embedded web assets & version metadata
FROM --platform=$BUILDPLATFORM golang:1.24-bookworm AS go-builder
ARG TARGETOS=linux
ARG TARGETARCH=amd64
ARG VERSION=dev
ARG COMMIT=dev
ARG BUILD_TIME=unknown
WORKDIR /src
COPY go.mod go.sum* ./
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
      ca-certificates restic sqlite3 tzdata \
    && rm -rf /var/lib/apt/lists/* \
    && useradd --system --uid 10001 --home-dir /var/lib/duobei --shell /usr/sbin/nologin duobei

COPY --from=go-builder /out/duobei /usr/local/bin/duobei
RUN mkdir -p /var/lib/duobei/server /var/lib/duobei/agent/work /var/lib/duobei/repos /var/lib/duobei/restores /etc/duobei \
    && chown -R duobei:duobei /var/lib/duobei /etc/duobei

USER duobei
EXPOSE 8090
ENTRYPOINT ["/usr/local/bin/duobei"]
CMD ["server", "--listen=:8090", "--data-dir=/var/lib/duobei/server", "--key-file=/run/secrets/duobei_master_key"]
