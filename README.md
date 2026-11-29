# GGTabs

a poorly documented experiment using [tabc](https://github.com/fzakaria/tabc)
and the
[ggml-rpc-server](https://github.com/ggml-org/llama.cpp/blob/master/tools/rpc/README.md)
to distribute LLM inference across a pool of browser tabs.

## Step 1

prove that this works at all.

that went something like this:

```bash
uvx hf download hf://unsloth/Qwen3-0.6B-GGUF/Qwen3-0.6B-UD-Q4_K_XL.gguf --local-dir .
nix run github:fzakaria/tabc -- run -p 50052:50052 -e GGML_RPC_DEBUG=1 evilfreelancer/llama.cpp-rpc:latest
docker run --rm --network host -v $(pwd):/src evilfreelancer/llama.cpp-rpc:latest /app/llama-cli -m /src/Qwen3-0.6B-UD-Q4_K_XL.gguf -np 1 -c 1024 -ngl 999 --rpc localhost:50052
```

## Step 2

put it on kubernetes.

```
make quickstart
watch make status
```

rest of the story is this repo.

## How It Works

1. **ggtabs-agent** (DaemonSet, `config/agent`) is the kubelet for every tab: it
   makes a `Node` plus a `Lease` per browser, renews them while the page is open
   and deletes them when it closes
2. A tab node looks like a `linux/arm64` machine with one CPU, `--node-memory`
   (2Gi) and room for one pod; it carries the `ggtabs.dev/tab=true` taint
3. Pods opt in with `runtimeClassName: tab`; the agent gives each one a network
   namespace on the node's pod network, so the pod gets a real pod IP, and runs
   `tabc run --link` inside it
4. The guest is an emulated aarch64 Linux, so images need a `linux/arm64`
   variant; one tab runs one container, one thread
5. **ggml-rpc** DaemonSet puts one `ggml-rpc-server` on each tab node, and its
   headless Service's EndpointSlices are the pool of backends
6. **Inference Gateway** reads that list as `--rpc ip:50052,...` and pins
   llama-server to it with `--device RPC0,RPC1,...`; the model is pulled by an
   init container into a claim shared with llama-server, never loaded locally
7. Two **Cloudflare quick tunnels** per cluster: `status.nodeUrl` is the agent's
   join page, `status.inferenceUrl` is the gateway (llama.cpp web UI and `/v1`)
8. A pod is `Ready` only once its guest starts talking; until someone opens the
   page it sits in `TabBoot` and is not a backend
9. No backend, no server: with no tab serving, the gateway scales to zero, and
   tabs joining or leaving replace it
