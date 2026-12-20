# DeepSeek-V4.1-Flash-1017

The mixed FP8/FP4 checkpoint is about 510.3 GB. This template carries recipes for five engines:

- **SGLang**, from the [SGLang cookbook](https://docs.sglang.io/cookbook/autoregressive/DeepSeek/DeepSeek-V4_1). It needs the dedicated `lmsysorg/sglang:dev-dsv41` image (CUDA 13); the V4 image or older runners will not work.
- **vLLM (NVIDIA)**, from the [vLLM recipe](https://github.com/vllm-project/recipes/blob/main/models/deepseek-ai/DeepSeek-V4.1-Flash.yaml). It needs vLLM 0.31.0 or later; Ascend uses the separate vLLM-Ascend image below.
- **DeepInfer**, DeepSeek's open-source inference framework [DeepInfer](https://github.com/deepseek-ai/DeepInfer) at commit `774ce24`. The image `gpuworks/deepinfer:774ce24-r9` adds an OpenAI-compatible HTTP server (DeepSeek's deepseek-recipe protocol layer), a single-node local Engram fetch and a multi-node request relay. It serves text input only; the open-source release has no prefill/decode disaggregation.
- **pico-dgx-ds4**, the community project [pico-dgx-ds4](https://github.com/Picom-code/pico-dgx-ds4) (MIT), which runs this model TP4 on four DGX Spark (GB10) boxes with RoCE between the ranks. The weights are pre-converted per rank and published on ModelScope as `gpuworks/DeepSeek-V4.1-Flash-1017-pico-dgx-ds4-tp4`, one subfolder per rank (about 128 GB); each node downloads only its own. The image `gpuworks/pico-dgx-ds4:spark-max-c870ce4-r1` carries the engine and front end of the spark-max recipe ([bonellisystems/DeepSeek-V4.1-Flash-Pico-4x-DGX-Spark](https://github.com/bonellisystems/DeepSeek-V4.1-Flash-Pico-4x-DGX-Spark) `c870ce4`, built on pico-dgx-ds4 `922dddb1`; the weight format is unchanged) plus a launcher that writes pico's fleet configuration from the platform's peers file (for a RoCE switch or for a cabled ring, see `--topology`), probes the RoCE GID in the container, and starts the OpenAI-compatible front end on rank 0.
- **Hyperflare**, NVIDIA's open-source local inference server [Hyperflare](https://github.com/NVIDIA/hyperflare-inference) (the Flare CLI and the Helios Rust runtime; a research prototype for SM120/SM121). It does not load the original checkpoint but a prepared runtime core: the weights, kernels compiled for the RTX PRO 6000 and captured CUDA graphs in one package, served without Python. The template uses Local Inference Lab's published 4 × RTX PRO 6000 core `local-inference-lab/DeepSeek-V4.1-Flash-1017-FLARE` (branch `gb202`, pinned to commit `5be30b97`, about 518.6 GB). The image `gpuworks-runner:cuda13.2-flare0.5.3-r1` is the official v0.5.3 `flare` binary on Ubuntu 24.04 and carries no CUDA libraries (it uses the host driver's libcuda).

## Profiles

| Profile | Hardware | Notes |
| --- | --- | --- |
| `fp4-callable-h20-1p1d` | 8 × H20-3e | Single-host 1P1D, four GPUs per role. The final launcher passed the eight-GPU hardware rerun on December 20. |
| `fp4-sglang-nvidia-h200-tp8` | 8× H200/H20 | Upstream H200 low-latency command, 1M context, no speculation |
| `fp4-sglang-nvidia-h200-tp8-throughput` | 8× H200/H20 | Upstream H200 high-throughput command: up to 256 running requests |
| `fp4-sglang-nvidia-h200-tp4-engram-host` | 4× H200/H20 (141 GB) | `SGLANG_ENABLE_DSV41_ENGRAM_HOST_TABLE=1` moves the ~196 GB Engram tables to host memory, leaving ~73 GB of backbone per GPU; needs ~250 GB of host RAM; 1M context |
| `fp4-sglang-nvidia-h200-tp4-engram-host-dspark` | 4× H200/H20 (141 GB) | The above plus DSpark; context capped at 256K (at 1M the decode CUDA-graph capture needs another 12 GiB that does not fit) |
| `fp4-sglang-nvidia-b200-tp4` | 4× B200/B300/GB300 | Upstream Blackwell low-latency command with DSpark |
| `fp4-sglang-nvidia-b200-tp4-throughput` | 4× B200/B300/GB300 | Upstream Blackwell high-throughput command: no DSpark, up to 256 running requests |
| `fp4-vllm-nvidia-h200-tp4-engram-host` | 4× H200/H20 (141 GB) | Upstream H200 command: TP4 with the Engram tables in host memory (`--engram-config {"cpu_offload":true}`) |
| `fp4-vllm-nvidia-b200-tp2` | 2× B200 | Upstream B200 command: TP2, Engram tables in host memory (THP), for low concurrency |
| `fp4-vllm-nvidia-b300-tp2` | 2× B300 | Upstream B300 command: TP2, Engram tables in host memory, up to 256 running requests |
| `fp4-vllm-nvidia-blackwell-dep8` | 8× B200/B300 | Upstream single-node DEP command: data parallel 8 with expert parallel, for throughput |
| `fp4-deepinfer-nvidia-blackwell-ep` | 4 or 8× B200/B300 (one node) | Expert parallel and attention data parallel over every GPU; automatic placement prefers the whole 8-GPU node; no RDMA NIC needed |
| `fp4-deepinfer-nvidia-blackwell-ep-multinode` | B200/B300, 4 or 8 per node, 2+ nodes | Expert parallel across nodes; needs a host-RDMA compute network |
| `int8-vllm-ascend-a3-tp4-dp4` | A3/910C × 16 logical dies | 1017 W8A8, DP4 × TP4, 150K context, ~781.5 GB of weights; Engram tables in host memory |
| `w4a8-vllm-ascend-910b-tp8` | 8× 910B (A2), 64 GiB each | 1017 W4A8 (Eco-Tech), TP8 + expert parallelism, 1M context, 64 concurrent sequences, no speculative decoding; Engram tables in host memory |
| `fp8-pico-nvidia-gb10-tp4` | DGX Spark (GB10) × 4, 1 GPU per node, **RoCE switch** | pico spark-max, lossless profile (output exact), TP4; 126 session slots: one with 1M context, 125 with 64K; speculative decoding, copy drafts and the `prediction` field; all four boxes on one RoCE switch (`--topology switch`) |
| `fp8-pico-nvidia-gb10-tp4-max-speed` | DGX Spark (GB10) × 4, 1 GPU per node, **RoCE switch** | The same engine and weights with the recipe's max-speed profile (`--profile max-speed`): FP4 decode weights, pruned experts and a relaxed draft gate. About 1.6–1.9× the lossless throughput at every concurrency; output is no longer exact (HumanEval 94.5% against 97.6% lossless) |
| `fp8-pico-nvidia-gb10-tp4-ring` | DGX Spark (GB10) × 4, 1 GPU per node, **switchless ring** | The same engine and weights over pico's cabled ring (`--topology ring`): no switch, four point-to-point cables; the engine's switch-only settings (`DSGB10_RING_DIRECT`, `DSGB10_RING_RSBAL`) are left out. Unit-tested against pico's own ring fleet file, **not yet validated on hardware** |
| `fp4-flare-nvidia-rtx-pro-6000-tp4` | RTX PRO 6000 Blackwell (96 GB) × 4, one node | Hyperflare's official `gb202` core: TP4, 64 request slots, DSpark with seven draft tokens, 1M context, text and images; Engram tables in host RAM (about 260 GiB of host memory); about 680 token/s for one user writing code, see Measured |

The two 4× H200 SGLang profiles are platform additions; every switch they use comes from the upstream documentation.

H20 reuses these profiles without changing their spec names. Under the default parameters, the 96 GB variant uses either SGLang 8-GPU profile; the three 4-GPU profiles still fail memory admission, while the 141 GB variant can be evaluated with them. Matching the model name does not bypass GPU-count or reported-memory checks. The H200 measurements below do not validate H20; these shared H200 profiles have not been tested on H20 hardware.

## Ascend A3 prerequisites and measurements

The A3 profile uses a complete immutable snapshot of
`Eco-Tech/DeepSeek-V4.1-Flash-1017-w8a8` and the pinned vLLM-Ascend v0.30.0rc2
A3 image. It declares 512 GiB of `/dev/shm` and `memlock_unlimited` so both
shared Engram tables can be registered and pinned; the host needs enough free RAM.

On 2026-10-23 the profile passed platform health, `/v1/models` and a real chat
request on 16× 910C with native Docker. That result does not extend to runveil.

## Ascend 910B (A2) measurements

On 2026-11-29, on one 8× 910B3 machine (64 GiB, full HCCS), with the engine run directly (vLLM 0.30.0 +
vLLM-Ascend 0.30.0rc2, not through a container runtime) and the weights of `w4a8-vllm-ascend-910b-tp8`.
Inputs are natural text assembled from the platform's built-in conversations with a fixed output length;
the "chat" row replays the built-in multi-turn conversations with outputs ending naturally. The first two rows were
measured at a 256K context and the rest at 1M; short requests gave the same numbers at both (755 and
741 tok/s for 64 streams of 4K).

| Scenario | TTFT p50 | TPOT p50 | Total output tok/s |
| --- | --- | --- | --- |
| 8K in / 1K out, 1 stream | 1.11 s | 25.4 ms | 38 |
| 4K / 1K, 16 streams | 4.21 s | 36.9 ms | 387 |
| 4K / 1K, 64 streams | 17.6 s | 68.4 ms | 741 |
| Chat, 64 streams | 1.67 s | 52.2 ms | 921 |
| 200K / 1K, 1 stream | 34.9 s | 28.1 ms | — |
| 1,006,693-token input, 1 stream | 326 s | 39.9 ms | — |

Against the previous arguments (32K context, 16 concurrent sequences, `--async-scheduling`): one stream
decodes at 39.4 instead of 37.8 tok/s, 64 streams give 741 instead of 387 tok/s, and 64 chat streams 921
instead of 364 tok/s. DSpark (3 draft tokens) was 15% slower for one stream on these weights and level at
32 and 64 streams, so it stays off. These are figures from the engine run directly; a platform
deployment has not been measured yet.

## DeepInfer prerequisites

- **Single node**: the Engram tables (~197 GB) live in the container's `/dev/shm`; the template declares 450 GiB of shared memory, so the host needs that much free RAM. The template declares `memlock_unlimited`, so the platform starts the container with `--ulimit memlock=-1:-1` to pin that host memory. Each DP rank takes up to 128 concurrent requests, 1024 on 8 GPUs.
- **Multi-node**: every node sits on the same host-RDMA compute network with GPUDirect-capable NICs; the platform adds `/dev/infiniband`, `IPC_LOCK` and an unlimited memlock for that network, so no privileged mode is needed. Only rank 0 serves; the other nodes take requests over `MASTER_PORT+7`.
- Both profiles declare `api.metrics`, so the monitoring center shows running/waiting requests, token counters and TTFT/TPOT distributions.

## pico-dgx-ds4 prerequisites

- **Four DGX Spark boxes on one host RDMA parameter network**: two RoCE rails per box (the CX7 ports on its two PCI domains), every box one switch hop from every other (profile `fp8-pico-nvidia-gb10-tp4`). The platform writes the rails into the peers file and the launcher builds the fleet configuration from it. Deploy on 4 nodes with 1 GPU each; rank 0 serves.
- **Switchless ring** (profile `fp8-pico-nvidia-gb10-tp4-ring`): no switch, four cables closing a loop 0 → 1 → 2 → 3 → 0. On every box port f0 of the ConnectX-7 goes to the next rank and port f1 to the previous one: four cables, and the two PCI domains of each port (`rocep1s0f0`/`roceP2p1s0f0` for f0, `rocep1s0f1`/`roceP2p1s0f1` for f1) are each their own /24 per link. All four ports of every box must be attached to the deployment's compute network and have an IPv4 address (a rank's own address on each link; the two ends of a cable on one /24, different on every link). The launcher builds pico's fleet file by device name and stops with a message naming the rank, device and subnet if a port is missing, the two ends of a cable are not on one subnet, or the ports look like a switch fabric. An open daisy chain (a missing 3 → 0 cable) is not supported. The ring profile is unit-tested against pico's own ring fleet file (`homelab.conf`) but has not been validated on hardware yet.
- **Tokenizer**: the per-rank weights repository has no root tokenizer and pico's front end has no `/v1/tokenize`, so all three pico profiles declare `api.tokenizer_ref` (the model's own ModelScope repository at a pinned commit) for platform benchmarks; without it a benchmark fails with a tokenizer 404.
- **Per-rank weights and a writable directory**: `subfolder: rank${GPUWORKS_NODE_RANK}` makes each node download only its own rank; the `dirs` entry `/state` (64 GiB) holds the fleet configuration, session spill and engine socket, and is kept with the deployment.
- **Container options**: the engine reads its Engram shards with io_uring and has no fallback, and Docker's default seccomp profile refuses `io_uring_setup`, so the template passes `--security-opt seccomp=unconfined`; it also declares `memlock_unlimited`.
- **Node environment** (outside the template): GB10 memory is unified, so the page cache competes with the engine; keep the host page cache small before a start, or the session cache may get 0 GiB. If Engram sits on a loop device, turn on direct I/O for it.
- **Monitoring**: pico's front end has no `/metrics`; the launcher in the image exports engine metrics on a separate port the platform reserves (`api.metrics.port: separate`, `${GPUWORKS_METRICS_PORT}`): running and waiting requests (dsfront's admin status), session-cache usage, speculative draft/accepted tokens, and, from dsfront's per-request completion line, prompt/cached/generated token counters (throughput and the prefix-cache hit rate) and a TTFT histogram. TPOT and end-to-end latency come from the gateway. "Waiting" counts only requests held at dsfront's gate and is usually 0; session-cache usage is the fill of pico's session store, close to but not the same as a vLLM KV pool.
- **Page cache before a start**: GB10 memory is unified, and a node that has just downloaded its weights has a large page cache; the engine sizes its session cache by the smallest free memory of the four ranks and can end up with tens of MB, which silently disables long-context and multi-turn reuse. Before the first deployment, drop the page cache on the nodes (`echo 3 | sudo tee /proc/sys/vm/drop_caches`).

## Hyperflare prerequisites

- **Hardware**: four RTX PRO 6000 Blackwell (96 GB; Workstation, Max-Q or Server Edition) in one node. The core is prepared for TP4 on SM120; each card loads about 77.5 GiB (weights, graphs, workspaces) and the rest becomes the KV pool (about 20.1 million tokens over four cards). It does not run on another GPU count or model; the 84 GB RTX 6000D is not matched.
- **Host memory**: the Engram tables (188.8 GiB) are read into host memory at start; with the 64 GiB prefix cache the server holds about 260 GiB of host memory, so 384 GB or more is advisable. The template does not use disk Engram tables: they are read with io_uring, which common container environments (including container instances such as Vast's) do not allow.
- **Disk and download**: the core is about 518.6 GB and is published on Hugging Face only; keep it on local NVMe.
- **Signature and license**: Flare checks the core's signatures on every start. The template uses Flare's unattended approval flags to accept exactly Local Inference Lab, Inc.'s publisher key (`937c0143…`) and namespace `local-inference-lab`, and with them the model's MIT license; a core signed by any other key is refused.
- **PCIe host settings**: before running TP4 over PCIe Flare checks the host's NVIDIA driver parameters (`flare doctor`: relaxed ordering, resizable BAR, forced P2P and so on) and refuses to start without them. Rented machines rarely allow changing them, so the template passes `--bypass-performance-check`; the measurements below are on a host with default driver parameters. On your own machine, enable them in `/etc/modprobe.d/` as `flare doctor` describes for faster collectives.
- **Sampling**: the core fixes temperature 1.0 and top-p 1.0 (DeepSeek's recommendation); a request's `temperature` and the like are ignored, only `repetition_penalty` (1.0–1.1) and `seed` apply. Thinking is on (high) by default; `chat_template_kwargs: {"enable_thinking": false}` turns it off, and `reasoning_effort` takes 1–100.
- **Monitoring**: the template maps Helios' Prometheus metrics onto the platform vocabulary: running and waiting requests, computed input and output tokens, completed requests, KV pool capacity and free tokens, and the speculative draft and accepted tokens.

## H20-3e 1P1D prerequisites

The **H20 r2** recipe runs one prefill server and one decode server on eight H20-3e GPUs (at least 140 GiB per GPU). Each server uses TP4. Prefill uses interleaved CP4 and 32,768-token chunks, decode uses attention DP4. Both use DSPARK block 5 and a 1,000,000-token context. The router allows eight active requests and exports prefill KV metrics. The template pulls the GPUWorks image by manifest digest.

This callable template starts prefill, decode, and a local router inside one container to retain the validated H20 configuration with SGLang and Mooncake. The prefill worker requires a custom SGLang overlay. The local router coordinates both workers and combines their usage reports. The launcher checks both workers and the router exports prefill KV metrics. GPUWorks sees one instance, so the UI has no separate P/D health or per-request P/D phase timing, and native PD fallback policies do not apply.

The [Docker Hub tag](https://hub.docker.com/r/gpuworks/gpuworks-runner/tags?name=cuda13.0-sglang0.5.23.dsv41.h20-r2),
[Quay repository](https://quay.io/repository/gpuworks/gpuworks-runner?tab=tags)
and the SWR source in [model.yaml](model.yaml) publish the same image.
To stage it on a connected Docker host, pull the immutable manifest and
export the standard tag. Transfer the archive and its checksum to the node.

```sh
set -eu
image='gpuworks/gpuworks-runner:cuda13.0-sglang0.5.23.dsv41.h20-r2'
digest='sha256:4f3a3ab324f7be989d2a111c29f061ea0385dc9b67367df541760e3a4ee8cad6'
docker pull "$image@$digest"
docker tag "$image@$digest" "$image"
docker save -o h20-r2.tar "$image"
gzip h20-r2.tar
sha256sum h20-r2.tar.gz > h20-r2.tar.gz.sha256
```

On the offline node, verify the archive and the loaded image ID before assigning the standard tag.

```sh
set -eu
image='gpuworks/gpuworks-runner:cuda13.0-sglang0.5.23.dsv41.h20-r2'
digest='sha256:4f3a3ab324f7be989d2a111c29f061ea0385dc9b67367df541760e3a4ee8cad6'
config='sha256:257f5c28493fac98dc275230e43fbcbf5d629e49fc64b8b136fefc363fc2c391'
sha256sum -c h20-r2.tar.gz.sha256
docker load -i h20-r2.tar.gz
test "$(docker image inspect --format '{{.Id}}' "$config")" = "$config"
docker tag "$config" "$image"
```

The template uses the manifest digest by default. Check whether Docker can
resolve `docker image inspect "$image@$digest"` locally. A classic Docker
save/load can restore only a tag and an image ID. In that case, select the
verified local tag as the image override when deploying this template.
The checksum of the previously distributed 16.24 GiB amd64 archive is
`7ba13d0444c5ebe505e6a5a9671594d0ba401d0484dad5df9f3147961398a9ec`.

## Measured

### Hyperflare (2026-12-04, Vast 4 × RTX PRO 6000 Blackwell Server Edition container node, runveil)

Host: 2 × EPYC 9575F, 1.5 TB RAM, default NVIDIA driver parameters (595.99, no relaxed ordering or forced P2P); the cards pair up under one PCIe bridge each, the two pairs on different CPUs. Deployed from the template: weights loaded in 13.6 s, Engram tables into RAM in 44–49 s, 72 s from start to ready; KV pool 20,107,904 tokens.

One user (concurrency 1), generation speed measured on the stream from the first to the last token (time to first token excluded), temperature fixed at 1.0:

| Workload | Generation speed (median) | Tokens per round |
| --- | --- | --- |
| Code (the community llm-inference-bench coding prompt, ~1.6K input, thinking off, ~1.4K output) | **683–689 token/s** | 6.0 |
| Same, thinking on | 416–430 token/s | 3.4 |
| GSM8K questions, thinking off (~270-token answers) | 470 token/s | 2.7 |

Platform evaluation (real text: 80 each of GSM8K, HumanEval and MT-Bench, thinking on by default): one user 430.5 token/s at concurrency 1 (TPOT P50 2.32 ms, TTFT P50 61 ms); 917 token/s output at concurrency 8, 157 token/s per user. GSM8K, all 1,319 questions (thinking off, 16 concurrent): 96.59% accuracy, none truncated. Speed follows the number of draft tokens accepted per round: about 6 for code with thinking off, about 2.4–3.4 for math and for thinking text.

### pico spark-max (2026-12-05, 4 × DGX Spark, dual 200G RoCE switch)

Client on rank 0 against the local front end, greedy, thinking off. GSM8K takes a disjoint slice of the test set at each concurrency; HumanEval runs the official tests (pass@1).

| Load | Concurrency | lossless | max-speed |
|---|---|---|---|
| Code, 1024 tokens out | 1 | 143 tok/s | 272 tok/s |
| Code, 1024 tokens out | 16 / 32 / 64 / 126 (total) | 486 / 673 / 944 / 1,249 tok/s | 790 / 1,170 / 1,636 / 2,017 tok/s |
| GSM8K | 1 / 126 (total) | 126 / 634 tok/s, 96.8% at 126 | 204 / 934 tok/s, 95.4% at 126 |
| HumanEval, all 164 | 16 (total) | 315 tok/s, pass@1 97.6% | 429 tok/s, pass@1 94.5% |

TTFT p50 is 0.15 s for one stream and 1.0–1.6 s at 126. One stream is much faster than two or more because the single-session draft path (one big slot and the confidence MLP) serves only one session.

### pico-dgx-ds4 v2.0 (2026-11-20, 4 × DGX Spark, RoCE switch)

One-stream decode: chat 84.3 and code 131.3 tok/s (median of pico's own bench); 16 users with different prompts 353 tok/s in total. Random load (50–4000 tokens in, 64–1024 out) at 1/4/8/16 users: 94/148/175/212 tok/s in total, no errors. Cold prefill about 8.5–9.1K tok/s, first token of a 512K prompt after 66 s; four agentic sessions growing to 1M: all 113 requests succeeded, TTFT p50/p95 13.9/32.6 s. Deployed from this template, chat, long-context and concurrent requests through the gateway were verified.

### SGLang (2026-10-20, Vast 8× H200 SXM container node, runveil)

~1.67k input and exactly 512 output tokens per request, against the engine on the node; concurrency 16 after warm-up:

| Profile | Concurrency | Total output | Per stream | Mean TTFT | Mean TPOT | Start to ready |
| --- | --- | --- | --- | --- | --- | --- |
| 8× H200 | 1 | 66 tok/s | 67.5 tok/s | 0.21 s | 14.8 ms | 18 min |
| | 16 | 329 tok/s | 20.6 tok/s | 0.52 s | 47.7 ms | |
| 4× H200 + Engram host table | 1 | 86 tok/s | 89.6 tok/s | 0.22 s | 11.2 ms | 20 min |
| | 16 | 306 tok/s | 19.5 tok/s | 0.54 s | 51.4 ms | |
| 4× H200 + Engram host table + DSpark (256K) | 1 | 112 tok/s | 116.8 tok/s | 0.22 s | 8.6 ms | 22 min |
| | 16 | 502 tok/s | 32.5 tok/s | 0.39 s | 30.8 ms | |

Chat, thinking mode (`chat_template_kwargs.thinking=true`) and tool calls passed; DSpark accept length 2.4–3.0.

DSpark also starts at 1M context if `--max-running-requests` is capped at 64 (the 12 GiB scales with max running requests × context length), but measured 80 tok/s at concurrency 1 and 200 tok/s at 16, slower than without DSpark, so no profile is offered for that combination.

### DeepInfer (2026-10-21/22, Nebius, platform evaluations)

Random data, ~4.2k input tokens (chat template included) and exactly 1024 output tokens (`ignore_eos`), load sent by the node agent, tokenizer loaded from ModelScope:

| Profile | Hardware | Concurrency | Output throughput | TTFT p50 | TPOT p50 |
| --- | --- | --- | --- | --- | --- |
| Single node | 8× B200 | 8 | 937 tok/s | 0.23 s | 2.4 ms |
| | | 256 | 8,337 tok/s | 5.3 s | 7.8 ms |
| | | 1024 | 20,222 tok/s | 12.1 s | 10.6 ms |
| Single node | 8× B300 | 256 | 9,309 tok/s | 3.4 s | 6.4 ms |
| | | 1024 | 17,035 tok/s | 14.6 s | 20.0 ms |
| Multi-node | 2 nodes × 8× B300 (InfiniBand) | 256 | 3,718 tok/s | 17.6 s | 11.5 ms |
| | | 1024 | 12,513 tok/s | 17.9 s | 20.1 ms |
| | | 2048 | 13,495 tok/s | 66.7 s | 16.8 ms |

Every request succeeded. On this mixed prefill/decode load the cross-node prefill of the multi-node profile has a much lower per-GPU throughput than a single node, so the single-node profile is the better fit; the multi-node profile raises the concurrency ceiling (1024 per node).

### H20-3e 1P1D (2026-12-06, one node with 8 × NVIDIA H20-3e, Docker)

The run used the four-GPU prefill and four-GPU decode configuration above, DeepSeek-V4.1-Flash-1017, and SGLang 0.5.23 H20 r2. The image manifest digest was `sha256:4f3a3ab324f7be989d2a111c29f061ea0385dc9b67367df541760e3a4ee8cad6` and the launcher asset SHA256 was `9a04cdb8ae9a03da8c6b67e59351511931a3cb1858eda9f7bcf550812ad56cc5`. The table reports measurements for that launcher version.

The historical benchmark sent streaming random-text requests to the same-node router at `/v1/chat/completions` and calibrated the input with the prefill tokenizer. Each point used one warm-up round and two measured rounds, with `ignore_eos` enabled. Every measured request produced 220 tokens and reported zero cached prefix tokens. Concurrency counts simultaneous client submissions per round.

To repeat the workload with [GPUWorks Benchmark](../../../../../../../../docs-en/how-to/benchmark.md), select random fixed-length inputs and the model tokenizer. Set input length to 140,000 or 200,000 tokens, output length to 220 tokens, concurrency to 1, 4, or 8, and measured requests per point to twice the concurrency. Enable warm-up and fixed output length. Check the actual input, output, and cache hits in server usage before comparing with the historical results.

TTFT runs from request send to the first nonempty SSE output, whether reasoning or text, and includes queueing after send. Per-request TPOT is `(last output chunk time − first output chunk time) / (output tokens from server usage − 1)`. TPOT requires a successful streaming request with at least two observed output chunks and more than one output token. Failed, non-streaming, and untimed requests are excluded. The TTFT sample count equals the valid request count at every point. End-to-end output throughput divides valid output tokens by the sum of the two measured round durations, including prefill and decode.

| Input tokens | Output tokens | Concurrency | Valid requests | Failures | TPOT samples | TPOT exclusions | Mean TTFT (s) | Mean TPOT (ms/token) | End-to-end output throughput (tokens/s) |
|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|
| 140,000 | 220 | 1 | 2 | 0 | 2 | 0 | 4.438 | 7.985 | 35.548 |
| 140,000 | 220 | 4 | 8 | 0 | 8 | 0 | 11.902 | 5.223 | 48.303 |
| 140,000 | 220 | 8 | 16 | 0 | 16 | 0 | 20.202 | 4.310 | 51.614 |
| 200,000 | 220 | 1 | 2 | 0 | 2 | 0 | 6.186 | 9.247 | 26.789 |
| 200,000 | 220 | 4 | 8 | 0 | 8 | 0 | 16.852 | 5.005 | 34.379 |
| 200,000 | 220 | 8 | 16 | 0 | 16 | 0 | 28.660 | 4.794 | 35.895 |

The input generator seeds in table order were `10483301079515111411`, `8419794837435448011`, `16476040811539452517`, `8592445610252282368`, `9087471084356544699`, `5189527874117034462`. The sampling seed was `20261021`.

### Final H20-3e 1P1D hardware rerun (2026-12-20)

GPUWorks deployed `gpuworks/gpuworks-runner:cuda13.0-sglang0.5.23.dsv41.h20-r2@sha256:4f3a3ab324f7be989d2a111c29f061ea0385dc9b67367df541760e3a4ee8cad6` on one node with eight H20-3e GPUs. The launcher asset SHA256 was `fb72f10475e0c7e8ebd9619244453f268a049c842edece2636c70ab6dc781d2a`. Both roles used TP4 and DSPARK block 5 with a 1,000,000-token context. Prefill used interleaved CP4 and 32K chunks, and decode used Attention DP4. With a verified local NVMe checkpoint copy and the template's default 64 GiB managed cache, the replica became ready 21 minutes 27 seconds after container startup.

The router returned HTTP 200 for `/health`, `/metrics`, and `/v1/models`. The standard GPUWorks API, authenticated by a temporary deployment-scoped key, passed model listing and both streaming and non-streaming chat and text completions. The repeated-prefix requests reported 1792/1989 cached tokens (90.10%); the router's `sglang:token_usage` and `sglang:cache_hit_rate` series matched prefill, and the platform monitoring chart displayed an 89.2% hit rate. The console Playground exposes the operations configured on the registered model, so an explicitly chat-only model configuration still shows chat only.

Checkpoint shard loading took 55 seconds for prefill and 37 seconds for decode. Engram host tables reached 100% huge-page residency. In a four-way concurrent 64 KiB random direct-read probe against the same shard, measured mean latency was 16.14 ms on NFS and 0.12 ms on local NVMe. The local copy resolved the prolonged startup wait previously encountered with NFS.

This rerun used the same random fixed-length methodology as the historical table, with one warm-up and two measured rounds per point. All 52 measured requests succeeded, produced 220 tokens, and reported zero cached prefix tokens.

| Input tokens | Output tokens | Concurrency | Valid requests | Failures | TPOT samples | TPOT exclusions | Mean TTFT (s) | Mean TPOT (ms/token) | End-to-end output throughput (tokens/s) |
|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|
| 140,000 | 220 | 1 | 2 | 0 | 2 | 0 | 4.349 | 8.295 | 35.677 |
| 140,000 | 220 | 4 | 8 | 0 | 8 | 0 | 11.888 | 4.765 | 48.823 |
| 140,000 | 220 | 8 | 16 | 0 | 16 | 0 | 20.147 | 4.439 | 51.852 |
| 200,000 | 220 | 1 | 2 | 0 | 2 | 0 | 6.236 | 7.827 | 27.666 |
| 200,000 | 220 | 4 | 8 | 0 | 8 | 0 | 16.788 | 5.609 | 34.230 |
| 200,000 | 220 | 8 | 16 | 0 | 16 | 0 | 28.614 | 4.581 | 36.158 |

Compared with the December 6 results, mean TTFT differed by at most 2.1% and end-to-end output throughput by at most 3.3%. Mean TPOT at 200K C4 increased by 12.1%.


## Notes

- With a host driver older than 580 the SGLang engine reports `No accelerator`: put the image's `/usr/local/cuda-13.0/compat` first in the container's `LD_LIBRARY_PATH` and set `TRITON_LIBCUDA_PATH` to it (`/usr/local/cuda/compat` is too old).
- On runveil (docker-less container nodes) SGLang sizes its thread pool to the host core count; ~3600 threads at TP8 stall PRoot while loading weights. Limit `OMP_NUM_THREADS` and friends to 4 (the platform does this by default for SGLang on runveil).
- vLLM tunes kernels on its first start, which can take more than 10 minutes; the recipes set `VLLM_ENGINE_READY_TIMEOUT_S` to 3600.

Undeclared AMD, Hygon, PPU and Apple combinations are outside this template's coverage; Ascend is limited to the 910C Docker profile above.

## Hygon BW1000 (8-card W4A8 + Engram offload + DSPARK)

`w4a8-sglang-hygon-bw-dp8-dspark` targets a single node with 8 × 64 GiB Hygon BW1000 (`gfx936`, full-mesh HSW, >= 384 GiB host RAM recommended). The `hygon/DeepSeek-V4.1-Flash-1017-Channel-INT4-w4a8` checkpoint totals 458.77 GiB, offloading 189.13 GiB of Engram tables to host RAM while placing 48.34 GiB target + 1.68 GiB DSPARK draft weights per card under DP8+EP8 (50.02 GiB/card, so 4 × 64 GiB cards cannot fit the 269.61 GiB backbone). The `gpuworks/gpuworks-runner:dtk26.04-sglang0.5.23-r3` image ships the compiled `gfx936` `_dsv41_int8_ops.so` hipBLASLt INT8 projection operators, DSPARK `mhc_stream_mean` fix, and LightOp sparse-prefill compatibility guard.

Capping `--max-total-tokens 524288` per rank (4.2M total KV tokens across 8 cards) and `--cuda-graph-max-bs-decode 8` (8 per DP rank, covering 64 concurrent requests in full CUDA graphs under DP8 while preventing bs=16 capture OOM with `--max-running-requests 128`) leaves ~**1.65 GiB** free headroom per card after both target and DSPARK draft CUDA graphs are captured. Raising `--chunked-prefill-size` to `8192` (1024 tokens/rank under DP8, inside the `gfx936` LightOp sparse-prefill sweet spot) pairs with Radix prefix caching for higher prefill and concurrent throughput.

Measured on 2026-12-11 / 2026-12-12 (8 × Hygon BW1000 64 GiB, driver `6.3.31-V1.5.3.beta`, 503 GiB host RAM):

| Configuration | Single chat | Single code | Single math_long | 16-conc agg | 32-conc agg | 64-conc agg | GSM8K first 100 |
| --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| Non-DSPARK baseline (DP8+EP8, 256 out) | 32.6 tok/s | 32.6 tok/s | 32.6 tok/s | 416.3 tok/s | 726.4 tok/s | 1,262.9 tok/s | — |
| DSPARK block 5 + Draft Graph (`chunk=4096`, 256 out) | 67.2 tok/s | 91.5 tok/s | 105.7 tok/s | 680.7 tok/s | 1,239.9 tok/s | 1,713.8 tok/s | 99.00% (99/100) |
| **This recipe `r3` (`chunk=8192`, `graph-bs=8`, single 512 / conc 256 out)** | **66.7 tok/s** | **100.6 tok/s** | **110.3 tok/s** | **611.8 tok/s** | **1,106.8 tok/s** | **1,563.1 tok/s** | — |

- Direct A/B on `r3` (`graph-bs=8`), increasing `--chunked-prefill-size` from `4096` to `8192`: 32-concurrency aggregate rises from 941.0 to **1,106.8 tok/s** (**+17.6%**, TTFT p50 -15.4%) and 64-concurrency aggregate rises from 1,283.1 to **1,563.1 tok/s** (**+21.8%**, per-user median 23.4 → **29.0 tok/s**, TTFT p50 -18.2%, 0 errors).
- **Zero-cache cold Prefill (4K–64K, `chunk=8192`)**: single-stream reaches **2,295 / 2,631 / 2,779 / 2,845 / 2,782 tok/s** across 4K / 8K / 16K / 32K / 64K (**+31%–+37%** vs `chunk=4096`, cutting 68K TTFT from 32.82 s to **24.60 s**); concurrent DP8 prefill reaches **15,432 tok/s** (8K×8, +19.9%) and **17,264 tok/s** (16K×8, +23.6%, 0 errors).
- DSPARK mean accept length **4.25–5.05 tokens/step**; NIAH 4K–30K cold **5/5 exact match** (math 3/3 + 16K NIAH re-verified on `r3` + `chunk=8192`) and 30K same-rank hot reuse **99.6% cached** (15,038 ms -> **643 ms**, **23.4x** speedup); executable Python code **3/3**, thinking mode (`chat_template_kwargs.thinking=true`), and single/parallel tool calling all verified.
- **Container runtime note**: loading 458.8 GiB of safetensors shards plus 189.1 GiB of host Engram tables across 8 ranks saturates single-threaded PRoot ptrace under `runveil`; standard Docker or containerd is recommended for production (~8.5 min cold start).
