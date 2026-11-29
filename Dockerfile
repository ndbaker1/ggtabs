# Single image containing the controller, the front door and the tabc runtime.
#
# The controller Deployment runs it with command ["/manager"]; the front door
# (a sidecar of the tabc-node pod) with ["/frontdoor"].
# Managed tabc-node Deployments run it with the default entrypoint (/entrypoint.sh).
#
# tabc v1.1.0 release binaries ship with assets embedded, so no Nix needed.

# ---------------------------------------------------------------------------
# Stage 1: build the controller binary
# ---------------------------------------------------------------------------
FROM golang:1.23-alpine AS gobuilder

WORKDIR /workspace

COPY go.mod go.sum ./
RUN go mod download

COPY . .
RUN CGO_ENABLED=0 go build -ldflags="-s -w" -o /manager ./cmd/manager && \
    CGO_ENABLED=0 go build -ldflags="-s -w" -o /frontdoor ./cmd/frontdoor

# ---------------------------------------------------------------------------
# Stage 2: fetch the tabc release binary (embedded page/wasm assets)
# ---------------------------------------------------------------------------
FROM alpine:3.20 AS tabc

ARG TABC_VERSION=v1.1.0
ARG TARGETARCH=amd64

RUN apk add --no-cache curl tar && \
    curl -fsSL "https://github.com/fzakaria/tabc/releases/download/${TABC_VERSION}/tabc-linux-${TARGETARCH}.tar.gz" \
      | tar -xz -C /tmp

# ---------------------------------------------------------------------------
# Stage 3: runtime
# ---------------------------------------------------------------------------
FROM debian:bookworm-slim

RUN apt-get update && \
    apt-get install -y --no-install-recommends ca-certificates && \
    rm -rf /var/lib/apt/lists/*

# Non-root user shared by both roles; owns the tabc state dirs.
RUN useradd -m -u 1000 tabc && \
    mkdir -p /var/lib/tabc-node /var/cache/tabc && \
    chown -R tabc:tabc /var/lib/tabc-node /var/cache/tabc

COPY --from=gobuilder /manager /manager
COPY --from=gobuilder /frontdoor /frontdoor
COPY --from=tabc /tmp/tabc-linux-amd64/tabc /usr/local/bin/tabc
COPY --from=tabc /tmp/tabc-linux-amd64/tocker /usr/local/bin/tocker
COPY cmd/tabc-node/entrypoint.sh /entrypoint.sh

RUN chmod +x /manager /frontdoor /usr/local/bin/tabc /usr/local/bin/tocker /entrypoint.sh

USER 1000:1000
WORKDIR /home/tabc

# Default role: tabc-node. The controller Deployment overrides command with /manager.
ENTRYPOINT ["/entrypoint.sh"]
