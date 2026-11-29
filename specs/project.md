# ggtabs Project Specification

## Overview

A Kubernetes controller that manages distributed LLM inference using:
- **tabc node** (single): Runs tabc supervisor in BrowserExternal mode. Serves page to browsers; each browser spawns unkernel guest + `ggml-rpc-server`. Supervisor's `MirrorPorts=true` exposes guest port 50052.
- **Inference Gateway**: `llama-server` aggregator that routes requests to tabc node's RPC backend (`--rpc=tabc-node:50052`)
- **Cloudflare tunnel**: Public HTTPS access via quick tunnels (trycloudflare.com)

## Architecture

```
User Browser 1 ──┐
                 │ HTTPS/WebSocket (via Cloudflare tunnel)
User Browser 2 ──┤
                 ▼
┌─────────────────────────────────────────────────────────────┐
│ Cloudflare Tunnel (ingress routing)                         │
│   /, /ws/*     → tabc node (page + WebSocket relay)        │
│   /api/*, /v1/* → Inference Gateway (llama-server REST API) │
└─────────────────────────────────────────────────────────────┘
    │                              │
    ▼                              ▼
K8s tabc Node Pod          Inference Gateway
(tabc supervisor)          (llama-server --rpc=tabc-node:50052)
    │ HTTP: page + WS /
    │ TCP 50052: ggml-rpc (mirrored from each browser's guest)
    ▼
Browser 1: unkernel guest → ggml-rpc-server
Browser 2: unkernel guest → ggml-rpc-server
```

### Key Insight: Browser as Compute Node (Single tabc node MVP)

The tabc supervisor runs in **BrowserExternal** mode - it serves the tabc web page to users' browsers (via Cloudflare tunnel). **Each browser** runs the unkernel/WASM guest (arm64 Linux) which executes `ggml-rpc-server` on port 50052. The supervisor's `MirrorPorts=true` exposes these guest ports on the pod's network.

**One tabc node pod serves multiple browsers concurrently**. Each browser = one `ggml-rpc-server` process. The Inference Gateway connects to the tabc node's RPC port (`--rpc=tabc-node:50052`).

**Scaling later**: If needed, add more tabc node pods behind a headless service; Inference Gateway `--rpc` accepts comma-separated list.

### Tunnel Ingress Routing (Critical for Serving) — Quick Tunnels Only

The Cloudflare tunnel must route traffic to **two different services**:

| Path | Service | Purpose |
|------|---------|---------|
| `/` | tabc supervisor (port 8080) | Serves HTML page + WebSocket `/inbound` for browser↔guest relay |
| `/ws/*` | tabc supervisor (port 8080) | WebSocket upgrade for tabc inbound connections |
| `/api/*`, `/v1/*` | Inference Gateway (port 8080) | REST API for inference (completions, embeddings, etc.) |

**Quick Tunnel Implementation** (no account needed):

cloudflared supports multiple `--url` flags for quick tunnels. The last rule without a path acts as catch-all. Order matters - most specific first:

```bash
cloudflared tunnel \
  --url http://inference-gateway:8080/api/* \
  --url http://inference-gateway:8080/v1/* \
  --url http://tabc-node:8080/ws/* \
  --url http://tabc-node:8080
```

**CRD Changes Needed**:
1. Add `IngressRule` type to `TunnelSpec` with `Path`, `Service`, `Port`
2. Default ingress rules in `setDefaults()` for quick tunnel:
   - `/api/*` → `inference-gateway:8080`
   - `/v1/*` → `inference-gateway:8080`
   - `/ws/*` → `tabc-node:8080`
   - `/` → `tabc-node:8080` (catch-all)
3. Update `reconcileTunnel()` to build cloudflared args from ingress rules

**Current gap**: The controller's `reconcileTunnel()` only points tunnel to one service (tabc supervisor via `--url http://svc:port`). Need to generate multiple `--url` flags.

## Components

### 1. tabc-node Image (`Dockerfile.tabc-node`)
- Base: `debian:bookworm-slim`
- Installs: `ca-certificates`, `curl` (no Chromium needed - runs in BrowserExternal mode)
- Downloads tabc v1.1.0 binary from GitHub releases
- Entrypoint: `entrypoint.sh` that creates container state + runs `tabc supervise` with BrowserExternal plan

### 2. Controller (`cmd/manager/main.go`)
- Uses controller-runtime v0.19.0
- Reconciles `GgtabsCluster` CRD
- Creates deployments/services for **single** tabc node, Inference Gateway, tunnel
- Passes `tabc-node` image via `--tabc-node-image` flag

### 3. CRD: GgtabsCluster (`api/v1alpha1/ggtabscluster_types.go`)
```yaml
spec:
  tabcNode:
    image: evilfreelancer/llama.cpp-rpc:b12631  # arm64 image for unkernel guest
    replicas: 1
    rpcPort: 50052
    proxyPort: 8080
    memory: 2048
    threads: 16
    gpuLayers: 99
    model: /app/models/Qwen3-0.6B-Q4_K_M.gguf
  inferenceGateway:
    image: evilfreelancer/llama.cpp-rpc:b12631
    replicas: 1
    port: 8080
    embedding: false
  tunnel:
    enabled: true
    quickTunnel: true
    ingressRules:
      - path: "/api/*"
        service: inference-gateway
        port: 8080
      - path: "/v1/*"
        service: inference-gateway
        port: 8080
      - path: "/ws/*"
        service: tabc-node          # single tabc node service
        port: 8080
      - path: "/"          # catch-all (must be last)
        service: tabc-node
        port: 8080
```

### 4. Helm Chart (`chart/ggtabs/`)
- Deploys controller with configurable `tabcNodeImage`
- Installs CRDs
- RBAC for ggtabsclusters, deployments, services, etc.

## Current State (2026-11-28)

### Working
- Go build passes
- CRD generation works
- Controller builds and deploys
- Inference Gateway runs and aggregates RPC backends
- Cloudflare quick tunnel creates public URL
- evilfreelancer/llama.cpp-rpc:b12631 image has arm64 variant (required for unkernel guest in browser)

### Issues to Fix

1. **tabc-node image not in registry**: ttl.sh images expire after 1h. Need to push fresh tabc-node image each deploy.
2. **Permission denied in entrypoint**: `/var/lib/tabc-node` created as root, but container runs as `tabc` user. Fixed by creating dirs in Dockerfile before USER.
3. **Old deployments have wrong selector**: Existing `ggtabs-cluster-sample-node-*` deployments have old label selector (includes `app.kubernetes.io/name: ggtabs`). Must delete old deployments before new ones create.
4. **Controller image version mismatch**: Need to ensure controller uses latest code (push new ko image, update deployment).

## Deployment Process

### Local Kind (two-command)
```bash
make kind-create    # Creates cluster, loads controller image
make kind-deploy    # Builds/pushes tabc-node, installs CRDs, deploys Helm, applies sample CR
```

### Remote Cluster
```bash
export DOCKER_REPO=ghcr.io/yourusername/ggtabs
make remote-deploy  # Pushes both images, deploys to current kubectl context
```

### Quick Start with ttl.sh
```bash
make quickstart-ttl  # Uses ttl.sh/ggtabs-ramen for both images
```

## Next Steps

1. **Fix tabc-node image push in Makefile**: Add `tabc-node-push` target that builds and pushes before `kind-deploy`
2. **Update controller to use new tabc-node image tag**: Pass `--set controller.tabcNodeImage=...` in Helm
3. **Clean up old resources**: Add pre-deploy cleanup of old deployments with wrong selectors
4. **Tunnel ingress routing**: Update CRD + controller to support multiple ingress rules routing `/api/*` → Inference Gateway, `/` + `/ws/*` → tabc node
5. **Verify end-to-end**: Browser loads page via `/` → WebSocket `/ws/*` → tabc node → ggml-rpc-server; Client calls `/api/*` → Inference Gateway → tabc node RPC
6. **Model loading**: Ensure Qwen3-0.6B-Q4_K_M.gguf is available in evilfreelancer image at `/app/models/`

## File Structure

```
/home/ramen/workspace/tabs/
├── api/v1alpha1/ggtabscluster_types.go    # CRD types
├── cmd/
│   ├── manager/main.go                  # Controller entrypoint
│   └── tabc-node/entrypoint.sh          # tabc-node container entrypoint
├── controllers/ggtabscluster_controller.go # Reconciliation logic
├── chart/ggtabs/                # Helm chart
├── config/
│   ├── crd/bases/                       # Generated CRDs
│   └── samples/                         # Sample GgtabsCluster
├── Dockerfile.tabc-node                  # tabc-node image
├── Dockerfile.controller                 # controller image
├── Makefile                              # Build/deploy targets
└── go.mod / go.sum                       # Go dependencies
```

## Key Commands

```bash
# Build controller image
docker build -f Dockerfile.controller -t ttl.sh/ggtabs-ramen/controller:1h .

# Build tabc-node
docker build -f Dockerfile.tabc-node -t ttl.sh/ggtabs-ramen/tabc-node:1h .
kind load docker-image ttl.sh/ggtabs-ramen/tabc-node:1h --name ggtabs

# Deploy
kubectl apply -f config/crd/bases/
helm upgrade --install ggtabs ./chart/ggtabs \
  --set image.repository=ttl.sh/ggtabs-ramen \
  --set image.tag=1h \
  --set controller.tabcNodeImage=ttl.sh/ggtabs-ramen/tabc-node:1h
kubectl apply -f config/samples/ggtabs_v1alpha1_ggtabscluster.yaml

# Check status
kubectl get ggtabsclusters -A
kubectl get pods -l app.kubernetes.io/managed-by=ggtabs
kubectl get ggtabscluster ggtabs-cluster-sample -o jsonpath='{.status.tunnelUrl}'
```

## Debugging

- Controller logs: `kubectl logs -l app.kubernetes.io/name=ggtabs -f`
- tabc node logs: `kubectl logs -l app.kubernetes.io/component=tabc-node -c tabc-node`
- Inference Gateway logs: `kubectl logs -l app.kubernetes.io/component=inference-gateway`
- Tunnel URL: Check `status.tunnelUrl` on GgtabsCluster or cloudflared logs
