# syntax=docker/dockerfile:1

# UI build stage — build dashboard UI with Bun.
# The repo commits bun.lock (not pnpm-lock.yaml), so Bun is the only package
# manager that can install reproducibly here.
FROM --platform=$BUILDPLATFORM oven/bun:1.4.2-alpine AS ui-builder

WORKDIR /app

COPY dashboard-ui ./dashboard-ui
RUN cd dashboard-ui && bun install --frozen-lockfile && bun run build

# Go build stage — run on the build host's native arch for speed, cross-compile for target
FROM --platform=$BUILDPLATFORM golang:1.26.4-alpine3.23 AS builder

ARG TARGETOS
ARG TARGETARCH
ARG TARGETVARIANT

WORKDIR /app

# Install ca-certificates for HTTPS requests.
RUN apk add --no-cache ca-certificates

# Download dependencies first for better layer caching
COPY go.mod go.sum ./
RUN go mod download

# Copy source and cross-compile for the target platform
ARG SOURCE_CACHE_BUST=0
RUN echo "source cache bust: ${SOURCE_CACHE_BUST}"
COPY . .
COPY --from=ui-builder /app/internal/admin/dashboard/dist ./internal/admin/dashboard/dist
ARG VERSION=dev
ARG COMMIT=none
ARG DATE=unknown
ARG GO_BUILD_TAGS=
RUN CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} GOARM=${TARGETVARIANT#v} go build \
	-tags="${GO_BUILD_TAGS}" \
	-ldflags="-s -w -X aurora/internal/version.Version=${VERSION} -X aurora/internal/version.Commit=${COMMIT} -X aurora/internal/version.Date=${DATE}" \
	-o /aurora ./apps/aurora

# Create .cache and data directories for runtime (with placeholder for COPY)
RUN mkdir -p /app/.cache /app/data && touch /app/.cache/.keep /app/data/.keep

# ---------------------------------------------------------------------------
# Runtime stage (default) — minimal distroless image. No Bun, no sidecar.
# Use this unless the extension-driven TLS sidecar is required.
# ---------------------------------------------------------------------------
FROM gcr.io/distroless/static-debian12:nonroot AS runtime

# Copy binary and runtime config.
# /app/configs must stay writable by the runtime user: the dashboard persists
# provider/pool/settings overrides as YAML/JSON files next to config.yaml.
COPY --from=builder /aurora /aurora
COPY --from=builder --chown=65532:65532 /app/configs /app/configs

# Create writable .cache and data directories for nonroot user (UID=65532)
COPY --from=builder --chown=65532:65532 /app/.cache /app/.cache
COPY --from=builder --chown=65532:65532 /app/data /app/data

WORKDIR /app

EXPOSE 8080

ENTRYPOINT ["/aurora"]

# ---------------------------------------------------------------------------
# Bun stage — downloads the Bun runtime used by the TLS sidecar.
# Some upstream edges fingerprint the TLS handshake and only accept Bun's
# BoringSSL ClientHello, which a Go binary cannot reproduce.
# ---------------------------------------------------------------------------
FROM alpine:3.23 AS bun

ARG TARGETARCH
ARG BUN_VERSION=1.4.2
RUN apk add --no-cache curl unzip ca-certificates && \
	case "${TARGETARCH}" in \
		amd64) ARCH=x64 ;; \
		arm64) ARCH=aarch64 ;; \
		*) echo "unsupported arch: ${TARGETARCH}" && exit 1 ;; \
	esac && \
	curl -fsSL -o /tmp/bun.zip "https://github.com/oven-sh/bun/releases/download/bun-v${BUN_VERSION}/bun-linux-${ARCH}.zip" && \
	mkdir -p /bun && \
	unzip -oj /tmp/bun.zip "bun-linux-${ARCH}/bun" -d /bun && \
	chmod +x /bun/bun && \
	ls -la /bun/bun

# ---------------------------------------------------------------------------
# sing-box stage — tunnel core used by the VPN Support extension. Its Clash
# API (127.0.0.1:9090) is how the extension switches the active endpoint, and
# its local SOCKS listeners are the egress exits the gateway rotates.
# ---------------------------------------------------------------------------
FROM alpine:3.23 AS singbox

ARG TARGETARCH
ARG SINGBOX_VERSION=1.14.9
RUN apk add --no-cache curl tar && \
	case "${TARGETARCH}" in \
		amd64) ARCH=amd64 ;; \
		arm64) ARCH=arm64 ;; \
		*) echo "unsupported arch: ${TARGETARCH}" && exit 1 ;; \
	esac && \
	curl -fsSL -o /tmp/sing-box.tar.gz "https://github.com/SagerNet/sing-box/releases/download/v${SINGBOX_VERSION}/sing-box-${SINGBOX_VERSION}-linux-${ARCH}.tar.gz" && \
	mkdir -p /singbox && \
	tar -xzf /tmp/sing-box.tar.gz -C /singbox --strip-components=1 && \
	chmod +x /singbox/sing-box

# ---------------------------------------------------------------------------
# Runtime stage with TLS sidecar — debian-slim + Bun.
# Build with: docker build --target runtime-sidecar ...
# (extension-driven TLS sidecar)
FROM debian:bookworm-slim AS runtime-sidecar

# ca-certificates lets the sidecar verify upstream TLS certificates.
# curl+jq are used by the boot-time extensions seeder; python3 renders the
# sing-box config from the endpoints the VPN Support extension selected.
RUN apt-get update && \
	apt-get install -y --no-install-recommends ca-certificates curl jq python3 && \
	rm -rf /var/lib/apt/lists/*

# Copy the Bun runtime and the sidecar for extension-driven fingerprinting.
COPY --from=bun /bun/bun /usr/local/bin/bun
COPY internal/providers/sidecarclient/sidecar /opt/sidecar

# Tunnel core for the VPN Support extension (disabled unless a config, or a
# source to render one from, is provided at runtime).
COPY --from=singbox /singbox/sing-box /usr/local/bin/sing-box
COPY build/singbox/gen.py /opt/singbox/gen.py

# Copy binary and runtime config. The cache-bust arg keeps BuildKit from
# serving a stale cross-stage COPY when the builder's /aurora changes.
ARG SOURCE_CACHE_BUST=0
RUN echo "runtime source cache bust: ${SOURCE_CACHE_BUST}"
COPY --from=builder /aurora /aurora
COPY --from=builder --chown=65532:65532 /app/configs /app/configs

# Extensions shipped in the image. The entrypoint imports them through the
# admin API on first boot and applies the ones listed in AURORA_SEED_APPLY.
ARG EXTENSIONS_SEED=extensions-seed
COPY ${EXTENSIONS_SEED} /opt/aurorax-extensions

# Create writable .cache and data directories for the runtime user (UID=65532)
RUN mkdir -p /app/.cache /app/data && \
	chown -R 65532:65532 /app /opt/sidecar /opt/aurorax-extensions

COPY build/docker-entrypoint.sh /docker-entrypoint.sh
COPY build/seed-extensions.sh /usr/local/bin/seed-extensions.sh
RUN chmod +x /docker-entrypoint.sh /usr/local/bin/seed-extensions.sh

# Default to routing through the local sidecar when the image variant is used.
# Operators can set AURORA_SIDECAR_ENABLED=false to disable it at runtime
ENV AURORA_SIDECAR_ENABLED=true \
	AURORA_SIDECAR_PORT=8090 \
	AURORA_SIDECAR_BASE_URL=http://127.0.0.1:8090/v1

USER 65532:65532

WORKDIR /app

EXPOSE 8080

ENTRYPOINT ["/docker-entrypoint.sh"]
