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

1. **tabc-node** pod starts tabc supervisor (BrowserExternal mode)
2. Supervisor serves tabc web page + WebSocket relay on port 8080
3. Supervisor pulls `evilfreelancer/llama.cpp-rpc` image and runs ggml-rpc-server on port 50052
4. **Inference Gateway** (llama-server router) connects to tabc-node RPC via `--rpc=ggtabs-cluster-sample-tabc-node:50052`
5. **Cloudflare Tunnel** exposes both services via single HTTPS URL with path routing
6. User opens tunnel URL → tabc page loads in browser → browser runs unkernel/WASM guest with ggml-rpc-server
7. Browser's ggml-rpc-server connects back to tabc-node's WebSocket relay
8. Inference Gateway routes requests to all connected browser RPC backends
