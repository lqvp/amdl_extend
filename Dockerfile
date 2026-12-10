# syntax=docker/dockerfile:1

# amdl_extend runtime: one Go hub process plus its pure-TypeScript amcore-hiro-ts
# adapter. AppleMusicDecrypt, wrapper-lite, the Android NDK/rootfs and Python are
# deliberately absent; amcore-hiro-ts implements catalog access, FairPlay,
# decryption, muxing, metadata and lyrics in-process.

ARG AMD_DOWNLOAD_ROOT=/library
ARG AMD_VENDOR_LANGUAGE=ja
ARG AMCORE_TS_URL=https://github.com/SyngUp/amcore-hiro-ts.git
ARG AMCORE_TS_COMMIT=01a3c51171287e4a0486f424f3712f202205bcc0

# ---------------------------------------------------------------------------
# Build the Go hub
# ---------------------------------------------------------------------------
FROM golang:1.24.10-bookworm AS go-build

WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY cmd ./cmd
COPY internal ./internal
RUN CGO_ENABLED=0 go build -trimpath -ldflags='-s -w' -o /out/amd-hub ./cmd/amd-hub

# ---------------------------------------------------------------------------
# Build the pinned amcore-hiro-ts dependency and adapter
# ---------------------------------------------------------------------------
# The upstream package is private, has no tags and does not commit dist/, so it
# cannot be a normal npm dependency. setup-amcore.mjs is the single acquisition
# point: clone the pinned commit, apply the downstream dt:66 provisioning fix,
# compile upstream dist/, then compile and test the adapter against it.
FROM node:22-bookworm-slim AS amcore-ts-build

RUN set -eux; \
    apt-get update; \
    apt-get install -y --no-install-recommends git ca-certificates; \
    rm -rf /var/lib/apt/lists/*

ARG AMCORE_TS_URL
ARG AMCORE_TS_COMMIT
ENV AMCORE_TS_URL=${AMCORE_TS_URL} \
    AMCORE_TS_COMMIT=${AMCORE_TS_COMMIT}

WORKDIR /src/adapter
COPY adapter-ts/package.json adapter-ts/package-lock.json adapter-ts/tsconfig.json ./
COPY adapter-ts/scripts ./scripts
COPY adapter-ts/patches ./patches
COPY adapter-ts/src ./src
RUN set -eux; \
    npm ci --ignore-scripts; \
    npm run setup:amcore; \
    npm run build; \
    npm test

# ---------------------------------------------------------------------------
# Runtime image
# ---------------------------------------------------------------------------
FROM node:22-bookworm-slim

RUN set -eux; \
    apt-get update; \
    apt-get install -y --no-install-recommends ca-certificates curl; \
    rm -rf /var/lib/apt/lists/*

ARG AMD_DOWNLOAD_ROOT
ARG AMD_VENDOR_LANGUAGE

COPY --from=go-build /out/amd-hub /app/amd-hub
COPY adapter-ts/package.json /app/adapter-ts/package.json
COPY --from=amcore-ts-build /src/adapter/dist /app/adapter-ts/dist
COPY --from=amcore-ts-build /src/adapter/vendor/amcore-hiro-ts/package.json /app/adapter-ts/vendor/amcore-hiro-ts/package.json
COPY --from=amcore-ts-build /src/adapter/vendor/amcore-hiro-ts/dist /app/adapter-ts/vendor/amcore-hiro-ts/dist
COPY --from=amcore-ts-build /src/adapter/vendor/amcore-hiro-ts/LICENSE /app/adapter-ts/vendor/amcore-hiro-ts/LICENSE

RUN set -eux; \
    test -x /app/amd-hub; \
    chmod 0755 /app/adapter-ts/dist/wrapper.js; \
    test -f /app/adapter-ts/dist/server.js; \
    test -f /app/adapter-ts/vendor/amcore-hiro-ts/dist/index.js; \
    grep -q '(dt:66)' /app/adapter-ts/vendor/amcore-hiro-ts/dist/fairplay/identity.js; \
    grep -q 'resp.status >= 500' /app/adapter-ts/vendor/amcore-hiro-ts/dist/ampapi/client.js; \
    test -f /app/adapter-ts/vendor/amcore-hiro-ts/LICENSE; \
    /usr/local/bin/node --version

# Absolute paths: the Go hub supervises both Node children and passes these
# locations across process boundaries.
ENV AMD_WRAPPER_BASE_DIR=/data/wrapper \
    AMD_DB_PATH=/data/hub.db \
    AMD_WRAPPER_HOST=127.0.0.1 \
    AMD_WRAPPER_PORT=12340 \
    AMD_BIND=0.0.0.0 \
    AMD_PORT=8080 \
    AMD_LIBRARY_ROOTS=${AMD_DOWNLOAD_ROOT} \
    AMD_ADAPTER_SOCKET=/data/adapter.sock \
    AMD_ADAPTER_NODE=/usr/local/bin/node \
    AMD_ADAPTER_TS_ENTRY=/app/adapter-ts/dist/server.js \
    AMD_TS_WRAPPER_BINARY=/app/adapter-ts/dist/wrapper.js \
    AMD_TS_LANGUAGE=${AMD_VENDOR_LANGUAGE}

EXPOSE 8080

# One Go entrypoint. It owns the broker, job store, scheduler, sessions,
# wrapper-shim supervision and the TypeScript vendor adapter child process.
CMD ["/app/amd-hub"]
