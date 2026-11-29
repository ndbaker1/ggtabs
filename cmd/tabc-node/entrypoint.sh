#!/bin/sh
set -eu

# Runs a single tabc container whose guest is ggml-rpc-server, i.e. one
# RPC backend that the Inference Gateway can offload layers to.
#
# `tabc run --link` is BrowserLink mode: the supervisor serves the page and
# waits for somebody to open the printed URL (the user's browser). It never
# starts a Chromium of its own, which is what we want in a pod.

IMAGE="${IMAGE:-evilfreelancer/llama.cpp-rpc:b12631}"
MEMORY="${MEMORY:-2048}" # MiB
CPUS="${CPUS:-2}"
RPC_PORT="${RPC_PORT:-50052}"
CONTAINER_ID="${CONTAINER_ID:-tabc-node}"

# tabc caches image layers in os.UserCacheDir(), i.e. $XDG_CACHE_HOME/tabc,
# which is not writable when it falls back to $HOME/.cache. Point it at a
# path the image already owns.
export XDG_CACHE_HOME="${CACHE_DIR:-/var/cache/tabc}"
mkdir -p "$XDG_CACHE_HOME"

# -m takes docker sizes: a bare number is bytes, so the MiB value needs "m".
# A published port without an address binds to loopback only, so the address
# is spelled out for the RPC port to be reachable through a Service.
#
# Container state (and so the page's address, which the front door reads)
# lands in $XDG_RUNTIME_DIR/tabc, which the pod mounts as a shared volume.
exec tabc run --link --name "$CONTAINER_ID" \
	-p "0.0.0.0:$RPC_PORT:$RPC_PORT" \
	-m "${MEMORY}m" --cpus "$CPUS" \
	-e GGML_RPC_DEBUG=1 \
	--entrypoint "" \
	"$IMAGE" /app/ggml-rpc-server --host 0.0.0.0 --port "$RPC_PORT"
