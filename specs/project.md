# ggtabs — project specification

Living notes for whoever works on this next (human or agent). Describes what
exists **now**. The README is the short, user-facing version.

Last rewritten: after the virtual-node rework (browser tabs as Kubernetes nodes).

## Goal

Turn browser tabs into schedulable Kubernetes nodes, and run inference on them.

Two concerns, deliberately decoupled:

1. **Being a node** — a browser opens a page, becomes a `Node`, runs pods.
   Nothing about models.
2. **Serving** — some of those pods happen to be `ggml-rpc-server`, and a
   `llama-server` in the cluster offloads the model onto them.

Users currently get (1) from `status.nodeUrl` and (2) from
`status.inferenceUrl`. The pool layer (see Roadmap) is what makes (2) stable.

## Naming

| Thing | Name | Notes |
| --- | --- | --- |
| Project / module | `ggtabs`, `github.com/example/ggtabs` | |
| API group / kind | `ggtabs.example.com`, `GgtabsCluster` | plural `ggtabsclusters`, short `ggtabs` |
| Controller | `cmd/manager`, Deployment `ggtabs` (chart `chart/ggtabs`) | |
| Node provider | `cmd/ggtabs-agent`, DaemonSet `ggtabs-agent` | the kubelet for tabs |
| Backends | DaemonSet + headless Service `ggml-rpc` | one `ggml-rpc-server` per tab |
| Upstream tool | `tabc` — **never renamed** | `tabc run`, `tabc://`, RuntimeClass `tab` keep the name; there is no `tabc-node` or `TabcNode` of ours any more |

Repo path is `/home/ramen/workspace/tabs` and stays that way; only the project
renamed.

## Architecture

Three planes, deployed separately on purpose:

```
GgtabsCluster (CR)  ──►  inference gateway Deployment + Service
   controller              model cache, --rpc/--device, 0..1 replicas
       │                └►  two cloudflared Deployments (front doors)
       └─ status: URLs, rpcBackends, modelsPersistent

config/agent (Makefile, not the CR)
   ggtabs-agent DaemonSet     ← kubelet for tabs: Node + Lease per page
   ggml-rpc DaemonSet+Service ← one pod per tab node, runtimeClass tab
   RuntimeClass tab           ← nodeSelector + toleration, handler tabc
```

The agent is cluster-scoped and applied outside the CR: a cluster has one node
provider, not one per `GgtabsCluster`. The names it must agree on with the
controller (`ggtabs-agent`, `ggml-rpc`, ports 8090/50052) are **controller
flags**, not CRD fields — the standing rule is no CRD field per knob; generic
knobs go through `spec.args` / `spec.env` instead.

### Node contract

- Name: `<browser><suffix>`, e.g. `windows-7381b454`, random on every join.
- `linux/arm64`, kernel `7.3.4-unkernel`, runtime `tabc://1.1.0`.
- Allocatable from agent flags: `--node-cpu` (default 1), `--node-memory`
  (DaemonSet: 2Gi), `--node-pods` (default 1).
- Label `ggtabs.dev/tab=true`, taint `ggtabs.dev/tab=true:NoSchedule`.
- `Lease` in `kube-node-lease`, 40s duration, renewed every 5s. Each renewal
  first refreshes the `NodeReady` condition (fresh `LastHeartbeatTime`, reason
  `TabOpen`) — without that the node controller flips pods to not-ready after
  ~40s with "Kubelet stopped posting node status".
- Node and pod status writes race the node/kube controllers: retry on
  `IsConflict`, and for pods `Get` the latest object before `UpdateStatus` so
  scheduler-owned conditions survive.
- On agent start, `forgetNodes` deletes tab nodes that advertise **this** agent's
  address (plus their leases): a restarted agent closed every page it served.
- On page close: delete the node **first**, then its pods, so replacements
  cannot land on a node that is leaving.

### Pod contract

Only what a tab can host is supported, and violations are errors, not silent
skips:

- exactly one container, no init containers, no configmaps/secrets, no `exec`;
- `runtimeClassName: tab` (brings nodeSelector + toleration);
- TCP ports; env; `command`/`args` (required — the image entrypoint is not run);
- logs read from the agent's file, not from a kubelet.

Per pod the agent:

1. pulls the image (`tabc pull`), then runs it **inside a network namespace**
   created with the node's own CNI conflist (`--cni-config`,
   `10-kindnet.conflist` in kind; `--cni-plugins`, `--cluster-dns`,
   `--cluster-domain`), so the pod gets a real pod IP on the cluster network;
2. runs `tabc run --link --name <pod uid> --cpus <cpu limit> -m <memory limit>m
   -p 0.0.0.0:<port>:<port> -e ... --entrypoint "" <image> <command...>`;
3. tees guest output to `<state>/logs/<ns>_<pod>.log`;
4. replaces the container on exit (restartPolicy Always, backoff 2s → 60s).

State dirs the agent sets for tabc: `HOME=<state>/home`,
`XDG_CACHE_HOME=<state>/cache`, `XDG_RUNTIME_DIR=<state>/run`.

**Readiness rule (important):** tabc prints its page URL before any browser
opens it, and its published listener *accepts a TCP connection and then closes
it* when no guest is attached. So a pod is `Pending`/`TabBoot` until the guest
prints its first line after the page notice, and only then `Running`/`Ready` with
`PodIP` and `containerID: tabc://<uid>`. TCP dial-ability is **not** a readiness
signal; a pod marked Ready without a guest poisons the gateway's `--device` list
(`invalid device: RPC2`, `RPC handshake failed`).

## Inference gateway (reconciled by the controller)

- Backends: `rpcEndpoints()` lists EndpointSlices labelled
  `kubernetes.io/service-name=<--rpc-service>` in the node namespace, keeps only
  `Conditions.Ready`, formats `ip:port`, dedupes, sorts; written to
  `status.rpcBackends`.
- `replicas` is 0 while that list is empty: `llama-server` cannot start without a
  backend. Otherwise 1.
- llama-server argv: `/app/llama-server -m /models/<file> --host 0.0.0.0 --port
  <port> --gpu-layers 99 -np 1 --ctx-size 2048 --rpc <list> --device
  RPC0,RPC1,...` + `spec.args`. The small slot and context are deliberate: a
  guest has a few hundred MB. **`--device` is mandatory** — without it
  llama-server tries to hold the model on the pod's own CPU and gets OOM-killed.
- The model is never loaded locally: init container `model-download`
  (`python:3.12-slim`, `pip install huggingface_hub`,
  `HF_XET_HIGH_PERFORMANCE=1`, `HF_HOME=/models/.hf`, `hf download <repo> <file>
  --local-dir /models/.tmp --max-workers 8`, atomic move to `/models/<file>`;
  exits early if already there). `huggingface_hub` 2.x has no `hf_transfer`
  extra; do not set `HF_HUB_ENABLE_HF_TRANSFER`.
- Volume: PVC `<cluster>-models` (5Gi, RWO) when a **default** StorageClass
  exists, else emptyDir; recorded in `status.modelsPersistent`. Note local-path
  pins the pod to the node that bound the claim (fine in kind).
- `wait-for-rpc` init container (`busybox:1.36`) `nc -z`s every endpoint before
  exec: a device only exists once its backend answers.
- Ports: gateway 8080, metrics 8082, probes 8081 (8080/8082 must stay distinct).

## Front doors (tunnels)

- One quick tunnel per front door: `<cluster>-inference-tunnel` (origin the
  gateway Service → `status.inferenceUrl`, serves the llama.cpp web UI and
  `/v1`) and `<cluster>-node-tunnel` (origin `ggtabs-agent:8090` →
  `status.nodeUrl`, the join page). Deployments carry
  `ggtabs.example.com/tunnel=<kind>` so `quickTunnelURL()` can find each
  hostname by reading cloudflared's log.
- A quick tunnel has exactly one origin, so **no path routing** is possible;
  the old `IngressRule` type was removed. A named tunnel (`tunnel.token`,
  `tunnel.tunnelId`) is only reconciled for the inference front door, because a
  tunnel token describes that one tunnel's Cloudflare-side ingress.
- Requeue 5s while a quick-tunnel URL is unknown, 15s otherwise (so joins and
  leaves are noticed). A hostname is written to status only when discovered, so
  a stale poll cannot erase it.

## Status fields

`conditions`, `inferenceGatewayServiceName`, `inferenceTunnelServiceName`,
`nodeTunnelServiceName`, `inferenceUrl`, `nodeUrl`, `rpcBackends`,
`modelsPersistent`, `observedGeneration`. Printer columns: READY, INFERENCE URL,
NODE URL, AGE (an integer column cannot render the `rpcBackends` array).

## Getups that cost real time — do not regress

- A tab node has **no kubelet**, so a pod deleted there is never finalized: it
  stays Terminating and holds the node's only slot. Force it:
  `kubectl delete pod --grace-period=0 --force`. The agent force-deletes any pod
  on its nodes whose runtimeClass is not `tab`, and `make deploy` patches
  kube-proxy/kindnet with `ggtabs.dev/tab DoesNotExist` (a DaemonSet pod
  otherwise takes a tab's slot; DaemonSets bypass taints via `nodeName`).
- RuntimeClass injects its nodeSelector/toleration only at admission; the
  DaemonSet controller picks nodes from the raw template first, so a
  tab-only DaemonSet must repeat the selector and toleration.
- Deployment `spec.selector` is immutable — changing a workload's labels needs
  the old object deleted (the controller does this for the legacy
  `<cluster>-tabc-node` / `<cluster>-tunnel`).
- Images: `USER` must be **numeric** (`1000:1000`) or `runAsNonRoot` fails with
  "image has non-numeric user". The agent itself runs as root
  (`runAsUser: 0`): as a kubelet it reads the root-owned 0600 CNI conflist and
  creates namespaces.
- tabc: `--entrypoint ""` makes the words after the image the guest command;
  `-m` follows docker units (`2048m`, not `2048`); a published port binds
  loopback unless the address is given (`-p 0.0.0.0:50052:50052`); `--root` is
  ignored by `tabc run`, state comes from XDG dirs; `tabc run --link` under the
  agent leaves no `state.json` behind, so readiness cannot be read from disk;
  supervisor logs go to a file, never stdout.
- Guests are aarch64: images need `linux/arm64` variants
  (`evilfreelancer/llama.cpp-rpc:b12631` has one; `llama-server` in it is at
  `/app/llama-server`, not on PATH).
- Cloudflare terminates WebSocket pings itself, so pong-based liveness never
  fires behind a tunnel. The page sends `{"type":"beat"}` every 5s and the join
  loop resets its deadline on any inbound frame (25s timeout); the page's
  control socket is `//<location.host>/join` and iframes are `/c/<pod>/`, i.e.
  root-absolute, so one origin is enough. An iframe must also follow a container
  whose page URL changed (tabc restarts give a new URL) or the guest never
  returns.
- Chromium throttles background tabs: a hidden tab starves, the guest exits
  (255), the pod restarts. Keep the node page visible for a stable backend.
  Chrome's own pings are also why `make quickstart` (which rolls the agent)
  drops pages — they reconnect on their own.
- Quick-tunnel hostnames die with their pod (HTTP 530); delete the pod to get a
  fresh one if it hangs without printing a hostname.
- Per-tab ceilings: 4 GiB (wasm32) is the hard memory cap and a laptop browser is
  usually killed well before, 2 GiB is the working value; one tab is one browser
  thread (WASM threads need cross-origin isolation the page lacks), so more
  CPUs per tab do not help — more tabs do.
- `ttl.sh` images expire with their tag (`:1h` default in docs); push `:4h` for a
  session, or `kind load` the locally built image.
- RBAC is hand-maintained in `config/rbac/role.yaml` and
  `chart/ggtabs/templates/rbac.yaml`; `make generate` only runs controller-gen
  for crd+object and will not add rules (pods, pods/log, endpointslices,
  storageclasses, persistentvolumeclaims were added by hand).

## Current state

Verified working: browser joins via the public node tunnel → Node + Lease →
`ggml-rpc` pod scheduled there with a real pod IP → `status.rpcBackends` lists it
→ `curl <inferenceUrl>/v1/chat/completions` returns a completion computed in the
browser (~1.4 tok/s for Qwen3-0.6B, because the math is JavaScript). The
llama.cpp web UI is reachable on `inferenceUrl`.

Open:

1. **Membership churn replaces the gateway.** `--rpc` is part of the pod
   template, so any tab joining or leaving rolls the Deployment and re-runs
   model load over RPC. With the model cached this is seconds, but it makes the
   service flappy exactly when a tab boots.
2. **Guests die silently at ~4 minutes** at 2 GiB / 1 CPU (agent log: `exited
   255`, guest log ends without an error; a WASM abort has no stderr). Cause is
   browser-side (memory/throttling), not the agent. Reproduced with 4 GiB too.
3. No pool concept yet: `status.rpcBackends` is "every tab currently serving",
   so the device list changes as browsers come and go.

## Roadmap

1. **Pool layer** — a pool is a *stable* set of N tab backends for one gateway,
   selected explicitly instead of "all tabs".
   - Membership is exclusive: a tab's guest memory is committed to one gateway,
     so a tab is claimed by at most one pool. Tab allocatable (1 pod) already
     makes the scheduler refuse double-booking.
   - The controller records the starting endpoint set, compares it with the live
     EndpointSlices, and restarts the gateway deliberately when membership
     drifts (llama.cpp fixes its device list at startup), refilling from spare
     tabs; an init container gates on all N endpoints.
   - Each pool + gateway is its own Service/serving URL.
2. **`/v1` router** — one endpoint in front of many pools: pool selector from the
   model alias (recommended: model string, so any OpenAI client works) with
   `X-Ggtabs-Pool` / `X-Ggtabs-Size` / `X-Ggtabs-Wait` as overrides,
   get-or-create of pools, `503 Retry-After` while forming, streaming pass
   through, plus `/pools` JSON and a small status UI.
3. Optional density: `--node-pods > 1` runs several guests per browser tab as
   separate iframes. Cheaper per tab, but all share one thread and one failure
   domain, so separate tabs remain the default.

## Workflow

```sh
make quickstart     # build image, kind cluster, CRDs, Helm, sample CR, agent
make status         # cluster, pods, deployments, services
make build|push     # single image to $(DOCKER_REPO):$(VERSION)
make deploy         # reapply CRDs/Helm/manifests + roll workloads (no rebuild!)
make generate       # controller-gen + copy CRD into the chart
make test           # go test -race ./...
```

`make deploy` reuses the git short hash tag and does not rebuild: code changes
need `make build` + `kind load`, or `make quickstart`. The image runs three
roles: `/manager` (controller), `/ggtabs-agent` (default), and containers that
bring their own command (`ggml-rpc-server`, `llama-server`).

Testing without a browser: `go run ./hack/fakebrowser --url <nodeUrl>` joins as a
node that never renders its page — useful for scheduling/bin-packing, never for
RPC (its pods stay `TabBoot`).

Debugging:

```sh
kubectl get ggtabsclusters -o yaml            # status: URLs, rpcBackends
kubectl get endpointslices -l kubernetes.io/service-name=ggml-rpc
kubectl get nodes -o custom-columns='NAME:.metadata.name,CPU:.status.allocatable.cpu,MEM:.status.allocatable.memory,PODS:.status.allocatable.pods'
kubectl exec ds/ggtabs-agent -- tail -50 /var/lib/ggtabs-agent/logs/<ns>_<pod>.log
kubectl logs deploy/ggtabs | tail -20         # reconcile decisions
kubectl delete pod -l ggtabs.example.com/tunnel=node   # hung quick tunnel
```
