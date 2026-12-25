# User Glossary

This is a concise glossary of user-facing terms. For complete definitions and counterexamples, refer to [CONTEXT.md](../../CONTEXT.md) in the root directory.

| Term | Meaning |
|---|---|
| Node | A host or container that runs gpuworks-agent, reports GPUs, and hosts instances |
| Deployment | A logical inference service definition facing callers that manages the model, engine parameters, image, placement policy, desired replica count, and gateway served name (`served_model_name`) |
| Replica | A single serving unit scheduled to meet a deployment's desired count: one instance for a single-node deployment, or a cross-node leader (rank 0) plus follower ranks for a multi-node deployment |
| Instance | An inference service process/container that a deployment runs on a node |
| dGPU (Dynamic GPU) | Slicing and isolating multiple inference instances on a single physical accelerator by GPU memory quota (backed by NVIDIA HAMi-core, Ascend vcann-rt, PPU ppu-slicing-shim, AMD rocm-slicing-shim, or native Hygon vdev) |
| PD disaggregation | Splitting one deployment into separate Prefill and Decode instance groups: Prefill processes the prompt and produces KV Cache, Decode pulls the KV and generates tokens, while both remain exposed under a single service name |
| Sleep / wake | Releasing most GPU memory held by a running vLLM instance so other deployments can share the card (L1 offloads weights to host memory; L2 releases weights and reloads on wake), triggered manually, on a schedule, or on demand |
| runveil | Built-in Dockerless container runtime bundled in gpuworks-agent (driver name retained as `udocker`), running inference images via userspace PRoot on Linux nodes without Docker or NVIDIA Container Toolkit |
| Yield policy | Rules governing how a sleep-capable single-node deployment automatically yields its GPU to co-located deployments: never yield, yield when idle, yield on a turn, or yield anytime |
| Original model | The stable identity of a model, used for aggregation and deduplication across engines (such as `deepseek-ai/deepseek-v4`) |
| Spec | An executable combination of engine, image, weights, GPU predicates (GPU matching conditions), and parameters |
| Scenario | A label describing a spec's intended use, such as low latency, balanced, or high throughput |
| Presence | The state of an image/model on a node, such as absent, pulling, or present |
| Acquisition | The process by which weights and images arrive on a node. When starting a replica, the node decides based on pull settings whether to use an existing local copy, copy within a sync group, pull, or download; the deployment does not choose the source |
| Peer sync | Transferring models or images from an online node holding a complete copy: attempts direct node-to-node transfer first, and falls back to relaying through the management server (preserving end-to-end TLS 1.3 encryption) when direct candidates fail and both ends allow storage sync over the management network with an active data lane; happens automatically within sync groups and can also be triggered manually |
| Pull settings | Source rules (image rules and model site rules), proxies, sync groups, and credentials that determine where nodes pull images and download models, which proxy they use, and which peers they can copy from |
| Site rule | A source rule whose `match` starts with `http(s)://`: it matches a model site's root (such as `https://huggingface.co`), and its alternative address can include a path. Rules are cumulative, fallback to the original source can be disabled, and "Used by the management node for model metadata" can be selected |
| Pull proxy | An ordered proxy entry in pull settings. A node uses the first entry whose label requirements it meets; the management node uses the first entry with "Used for management node outbound access" selected |
| Pull candidate | A candidate registry reference for the same image or a candidate download address for the same model (alternative addresses from source rules come first, followed by the image's own replicas or the site itself). Candidates are tried in order until one succeeds; failed addresses enter a 30-minute cooldown |
| Playground | Built-in interactive model testing view in the console for chat, image/multimodal prompts, and request parameter tuning, routed through `/api/v1/playground/v1/*` and traceable in Monitor Center |
| Evaluation | Standardized performance measurement and comparison for managed deployments or external OpenAI-compatible endpoints (parameter scan, saturation exploration, and SLA search), producing reports with throughput, TTFT/TPOT, and request/session evidence |
| Benchmark | Applies a controlled load to an OpenAI-compatible endpoint and records performance metrics |
| Deviated | An informational state indicating that you have overridden template fields; not an error |
| Quick/Expert mode | Two views of the same deployment page: Quick mode shows only preselected common fields (an allowlist-based form), while Expert mode provides full parameter editing |
| Weighted QoS | Backends such as PPU allocate throughput according to quotas when busy; this does not mean hardware partitioning |

<!-- translation-source-sha256: c8a50521f18364d378d92876ddb5a7be595119458861cb6cbd84c6a63dff5a47 # User Glossary -->
