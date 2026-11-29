# Single image containing the controller, the node agent and the tabc runtime.
#
# The controller Deployment runs it with command ["/manager"]; the node agent
# (cmd/ggtabs-agent) with ["/ggtabs-agent"], which is also its default role.
# A tab's container is started by the agent, inside the pod's namespace.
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
    CGO_ENABLED=0 go build -ldflags="-s -w" -o /ggtabs-agent ./cmd/ggtabs-agent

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

# iproute2 is the agent's: pods in tabs get a network namespace of their
# own, and tabc runs inside it.
RUN apt-get update && \
    apt-get install -y --no-install-recommends ca-certificates iproute2 && \
    rm -rf /var/lib/apt/lists/*

# Non-root user the agent runs as; owns the tabc state dirs it uses.
RUN useradd -m -u 1000 tabc && \
    mkdir -p /var/lib/ggtabs-agent /var/cache/tabc && \
    chown -R tabc:tabc /var/lib/ggtabs-agent /var/cache/tabc

COPY --from=gobuilder /manager /manager
COPY --from=gobuilder /ggtabs-agent /ggtabs-agent
COPY --from=tabc /tmp/tabc-linux-amd64/tabc /usr/local/bin/tabc
COPY --from=tabc /tmp/tabc-linux-amd64/tocker /usr/local/bin/tocker

RUN chmod +x /manager /ggtabs-agent /usr/local/bin/tabc /usr/local/bin/tocker

USER 1000:1000
WORKDIR /home/tabc

# A tab node, unless a workload says otherwise.
ENTRYPOINT ["/ggtabs-agent"]
