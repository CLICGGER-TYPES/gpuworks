# Qwen4-35B-A3B

The first open-weight model of the Qwen4 series, released by Qwen on 2026-12-03: a 35B-parameter MoE with about 3B active per token, plus a 20B-parameter n-gram embedding table (vLLM calls it Engram, SGLang calls it PLE) and a 2B MTP layer. The 40 layers repeat "3 Gated DeltaNet linear-attention layers + 1 Qwen Sparse Attention layer (with an indexer; each token attends to 2048 positions)"; 256 routed experts pick 8 per token, plus one shared expert. Native context is 1M tokens, image and video input are supported, and the model thinks before answering by default (`reasoning_effort` takes `xhigh` / `high` / `low` / `off`). Licensed Apache-2.0.

The images are the upstream launch images `vllm/vllm-openai:qwen4` and `lmsysorg/sglang:qwen4`: no released vLLM or SGLang supports the `qwen4_moe` architecture yet.

## Why it needs little GPU memory

The n-gram table is only looked up, never multiplied. vLLM keeps it in host RAM by default (`EngramConfig(cpu_offload=True)`), and SGLang does the same on small cards with `--ple-offload-embedding`. Only the backbone goes on the GPU:

| Weights | Repository size | On the GPU (measured) | Host RAM |
| --- | ---: | ---: | ---: |
| FP8 (`Qwen/Qwen4-35B-A3B-FP8`) | 56.0 GiB | 37.5 GiB (vLLM, one card); 18.15 GiB per card (TP2) | about 19 GiB |
| NVFP4 (`RadixArk/Qwen4-35B-A3B-NVFP4`: NVFP4 routed experts, FP8 n-gram table) | 43.7 GiB | 23.4 GB (SGLang) | about 19 GiB |
| BF16 (`Qwen/Qwen4-35B-A3B`) | 105.9 GiB | — | about 38 GiB |

Only 10 layers are full attention, with 2 KV heads each, and the KV cache is natively NVFP4 (quantization-aware training), so the rest of the memory holds very long contexts: about 5.7M tokens on a 96 GB card, enough for more than five 1M-token requests at once. Leave the matching host RAM free on the node.

## Recipes

| Recipe | Hardware | Notes |
| --- | --- | --- |
| `fp8-vllm-nvidia-tp1` | One card with at least 80 GB (H100/H200, B200/B300, RTX PRO 6000, …) | The vLLM recipe as published: FP8 weights, NVFP4 KV cache, FP8 indexer cache, MTP with 3 draft tokens, the `qwen4` reasoning and tool-call parsers, prefix caching; the native 1M context |
| `fp8-vllm-nvidia-24g-tp2` | Two 24 GB cards (RTX 4090, …) on one node | The same FP8 weights, tensor parallel 2, no MTP. Each card holds 18.15 GiB of weights; at the deployment default memory utilization of 0.9 only 0.13 GiB of KV cache is left and the engine exits, so the recipe raises utilization to 0.95, drops the vision encoder (text only), caps the context at 32K and allows 16 sequences: 207,842 KV tokens, 6.3 concurrent 32K requests |
| `nvfp4-sglang-nvidia-rtx5090` | One RTX 5090 32 GB (consumer / workstation Blackwell, sm120) | The SGLang cookbook's RTX 5090 setting: RadixArk's NVFP4 weights, the n-gram table offloaded to host RAM (`--ple-offload-embedding`), a 32K token pool and context, no MTP; the Mamba state cache caps it at 6 running requests. The first start compiles FlashInfer and TileLang kernels (about 19 minutes on a udocker node), so the start timeout is one hour |
| `nvfp4-sglang-nvidia-rtx5090-tp2` | Two RTX 5090s on one node | The same, tensor parallel 2: about 11.7 GB of weights per card, the native 1M context and a 1M-token KV pool (sized from the one-card measurement) |
| `fp8-sglang-ppu-m890p` | PPU M890P 128 GiB or more × 1–2 | [SGLang recipe](https://docs.sglang.io/cookbook/autoregressive/Qwen/Qwen4-35B-A3B#24-zhenwu-ppu-m890--810e), TP1, 128K. Defaults to TP1. Manual TP2 is limited to the two KV heads. Hardware validation pending. Estimated startup budget 65 GiB including 8 GiB overhead. |
| `fp8-vllm-ppu-m890p` | PPU M890P 128 GiB or more × 1–2 | [vLLM recipe](https://recipes.vllm.ai/Qwen/Qwen4-35B-A3B?hardware=m890&variant=default), TP1, MTP 3. Defaults to TP1. Manual TP2 is limited to the two KV heads. Hardware validation pending. Same estimated budget. For TP1 and TP2 on one node, NCCL and Gloo use `lo` for socket connections between processes in the same container. |
| `bf16-sglang-ppu-810e` | T-Head PPU 810E 96 GB × 1 or 2 (one node) | The SGLang cookbook's PPU setting with its PPU image (SGLang 0.5.23+qwen4, PPU SDK 2.2.1): BF16 weights, the FA3 attention backend, 128K context, tensor parallel over the cards given; the n-gram table goes to pinned host memory by default; the image has no `qwen4` tool-call parser, so the recipe uses `auto`; the first start takes about 9 minutes, so the start timeout is one hour |
| `bf16-sglang-ppu-810e-mtp` | Same | The same with MTP (NEXTN, 3 steps, 4 draft tokens); one card then serves at most 9 requests and the first start takes about 12 minutes |
| `bf16-sglang-ppu-810e-tp2-1m` | T-Head PPU 810E 96 GB × 2 (one node) | The first PPU recipe on exactly two cards with the native 1M context: a measured 2.43M-token KV pool, so two 1M requests run at once |
| `fp8-vllm-h20-3e-tp1-1m-dflash2` | 1 × H20-3e 140 GiB | vLLM, FP8 weights and KV, native 1M context, RadixArk DFlash2 with seven proposals per step. |
| `nvfp4-sglang-nvidia-dflash2` | One Blackwell card with at least 80 GB (RTX PRO 6000, B200/B300, …) | SGLang, NVFP4 and DFlash2 speculative decoding: RadixArk's block-diffusion draft `RadixArk/Qwen4-35B-A3B-Dflash2` (5 layers, 395M parameters) mounted as a component at `/models/draft`, block size 8; the native 1M context. The draft and each request's linear-attention state take memory: capped at 8 running requests the card keeps a 1.14M-token KV pool (uncapped about 21 requests and 790K tokens; 59 without speculation); it suits per-user speed |
| `nvfp4-sglang-nvidia-rtx5090-dflash2` | One RTX 5090 | The same with 32K context and the n-gram table in host RAM; memory fits **one running request** (`--max-running-requests 1`, decode CUDA graphs for batch 1 only) with 2048-token prefill chunks |
| `nvfp4-sglang-nvidia-rtx5090-dflash2-tp2` | Two RTX 5090s on one node | The same, tensor parallel 2: 128K context, **up to 8 running requests**, a 256K-token KV pool (sized from the one-card measurement) |
| `bf16-sglang-ppu-810e-dflash2` | T-Head PPU 810E 96 GB × 1 or 2 | The PPU image with DFlash2, block size 8. The image's SGLang lacks two fixes from SGLang's `qwen4` branch (the source of `lmsysorg/sglang:qwen4`), and the recipe's `pre_start_script` backports them before the engine starts: the Qwen4 model hands the draft the target-layer hidden states, and the sparse-attention pending key ring is sized from the draft-token count (otherwise at most 4 draft tokens per step). Each edit must match the image text exactly or the container exits before the engine starts; a fixed image skips them. One card serves at most 7 requests; the first start takes about 20 minutes |
| `w8a8-sglang-ppu-810e-dflash2` | T-Head PPU 810E 96 GB × 1 or 2 | The same with the W8A8 INT8 checkpoint `gpuworks/Qwen4-35B-A3B-W8A8-INT8` (ModelScope): routed experts in 36 layers are per-channel INT8 with dynamic per-token INT8 activations, everything else stays BF16, and the PPU image runs them on its INT8 MoE kernel. The weights take 39.8 GB instead of about 70 GB, so one card serves up to 23 requests |
| `w8a8-sglang-ppu-810e-dflash2-tp2-1m` | T-Head PPU 810E 96 GB × 2 (one node) | The same over exactly two cards with tensor parallel 2 and the native 1M context: a KV pool of about 2.95M tokens and up to 48 running requests |
| `w4a8-vllm-ascend-910b-tp2` | Two Ascend 910B (A2) 64 GB cards on one node | The vendor 0-day recipe with its 0-day image (vLLM-Ascend): W4A8 weights, the n-gram (PLE / Engram) table offloaded to host RAM, tensor parallel 2, MTP with 3 draft tokens, the `qwen4` reasoning and tool-call parsers, the native 1M context. The launcher reads the mounted checkpoint configuration. The older architecture uses the official Jinja template from the archive, and the newer architecture uses native Qwen4 chat encoding. The 0-day image needs about 12 minutes for a cold start, so `start_timeout_sec` is a three-hour floor; the env's own `VLLM_ENGINE_READY_TIMEOUT_S=36000` raises the effective wait to 36030 s; the 32 GiB 910B4 does not have the memory and is not covered |
| `w4a8-vllm-ascend-910b-tp2-dflash2` | Two Ascend 910B (A2) 64 GB cards on one node | The same 910B image and chat encoding selection, with the community DFlash2 draft (`RadixArk/Qwen4-35B-A3B-Dflash2`, BF16, 790 MB) instead of MTP, 7 draft tokens per step. The 0-day image knows the `dflash` method but refuses it for this model and gives the drafter no KV bank of its own, so the recipe ships one archive asset with four overlay files (the upstream patches ported to that image) and an installer, and installs them over the image's sources before start: each target must still carry the digest that image ships (or already carry the overlay's), otherwise the start fails instead of running a half-patched engine. The draft is mounted as a `speculative_draft` component on `/draft` |
| `w4a8-vllm-ascend-910b-tp2-dflash2-32g` | Two Ascend 910B4 (A2) 32 GiB cards on one node | The same chat encoding selection as the 64 GiB DFlash2 profile, with a 128K context limit, up to 16 active sequences, and seven DFlash2 draft tokens per step. Automatic selection may span interconnect groups. On nodes with multiple groups, manually select two cards in the same group. |
| `w4a8-vllm-ascend-910c-tp2` | One Ascend 910C (A3) package (two 64 GB dies) | The vendor A3 recipe with its A3 image (vLLM-Ascend, `qwen4-35b-a3b-a3`): W4A8 weights, the n-gram table offloaded to host memory, tensor parallel 2 plus expert parallel over the two dies, MTP with three draft tokens, up to 8 requests, 1M context; the multi-node NIC and IP bindings are left out. The A3 image needs no extra chat template for this checkpoint |
| `w4a8-vllm-ascend-910c-tp2-nospec` | Same | The same without speculative decoding and with up to 32 requests: the throughput tier |
| `fp8-sglang-ascend-950pr` | One Ascend 950PR 128 GB card | Runs on the publicly pullable `quay.io/gpuworks/gpuworks-runner:cann9.2-950-sglang0.5.21-r1` image (with Huawei SWR mirror), loading official `Qwen/Qwen4-35B-A3B-FP8` weights and requantizing online to native 950PR MXFP8 (`SGLANG_NPU_ARCH35_REQUANT_BLOCK_FP8=1`). Both the 20B n-gram table and vision encoder stay resident in HBM (56.82 GB on load, zero PCIe offload) with a 1.74M–1.77M BF16 KV pool for native 1M context, MTP (NEXTN, 3 steps / 4 draft tokens), up to 64 running requests, full NPU graph capture, and the `qwen4` reasoning and tool-call parsers. Sets `SGLANG_NPU_ENABLE_FUSED_GDN_PREFILL=0` to avoid FP16 Euler-squaring overflow in layer 25 GDN prefill. Disables Radix prefix caching by default for peak single-stream and 64-way throughput (remove `--disable-radix-cache` for multi-turn shared prefixes) |
| `fp8-sglang-ascend-950pr-dflash2` | Same | Same image and FP8 online MXFP8 target weights with RadixArk's `RadixArk/Qwen4-35B-A3B-Dflash2` block-diffusion draft (790 MB BF16 at `/models/draft`, block size 8), full NPU graph capture for both target and draft, and native 1M context (1.67M KV tokens). Optimized for single-user latency (450.6 tok/s math thinking-on decode, 336–351 tok/s code/JSON); capped at 16 running requests because DFlash2's selector falls back to `torch.topk` without FlashInfer on NPU |
| `bf16-sglang-hygon-bw-tp2` | 2 x Hygon BW 64 GB, one node | Hygon's own SGLang 0.5.23 (DTK 26.04.1) image: BF16, tensor parallel 2, 32K context, FA3, custom all-reduce off (the two cards are PCIe-attached, where the custom path is 4x slower than RCCL). **The n-gram table has to stay on the card**: in host memory single-stream speed drops 10x here, the opposite of NVIDIA and PPU, at a cost of about 20 GB per card. The image knows Qwen4 under its pre-release names and misses a few HCU paths, so the spec's `pre_start_script` applies 5 exact-match, idempotent patches before the engine starts; each stops doing anything once the image ships the fix. The image has no `qwen4` reasoning or tool parser, so thinking text stays in the content |
| `fp8-sglang-hygon-bw-tp2-128k` | same | The same image with FP8 weights, 128K context, concurrency cap 74. This card has **no FP8 tensor path**, so FP8 saves memory but not compute and is slower single-stream than BF16; for speed use the int8 recipes below |
| `w8a8-sglang-hygon-bw-tp2` | same | int8 weights (2.4x the hardware throughput of BF16), the three concurrency parameters that only work together (state-cache vs KV split, largest captured CUDA graph, static pool), and a patch that hands QSA scoring to Hygon's boltops kernel. Throughput side: concurrency cap 174 |
| `w8a8-sglang-hygon-bw-tp2-mtp` | same | The same int8 weights plus Qwen4's own MTP head (3 steps, 4 draft tokens), 10 patches in all. The one that matters most lifts the image's hardcoded skip of CUDA graph capture for the MTP draft steps: uncaptured, the three draft forwards cost more than the 40-layer target step and MTP is slower than no speculation at all; captured, the accept length is unchanged (2.2-2.7). Latency side: single stream doubles, the concurrency cap falls from 174 to 34 |
| `w8a8-sglang-hygon-bw-tp2-dflash2` | same | Runs on the publicly pullable `gpuworks/gpuworks-runner:dtk26.04-sglang0.5.23-r1` image with W8A8 INT8 target weights plus `RadixArk/Qwen4-35B-A3B-Dflash2` block-diffusion draft (block size 8), native HSW custom all-reduce (`--custom-all-reduce-backend native`), and baked-in BW1000 W8A8 MoE tuning configs, single-CTA MoE alignment, fused `hc_mix`, 1D/2D M-RoPE, wide-vector BF16 `lm_head`, LightOp fused `silu_mul_quant`, and GDN fp32 casts; also fixes `--reasoning-parser qwen3` and `--tool-call-parser qwen3_coder` so thinking separation and single/parallel tool calling work out of the box with a one-line `pre_start_script` (`. /opt/hyhal/env.sh`) |
| `w4a8-vllm-hygon-bw-tp2` | same, **but needs a DTK 26.10-era driver** | Hygon's own vLLM 0.28.1 (DTK 26.10) W4A8 recipe, reproduced argument for argument: `slimquant_w4a8` weights, aiter MoE, boltops sparse attention, 3 MTP draft tokens, 128K context, prefix caching. **Not verified on this platform**, see below |
| `bf16-vllm-flagos-hygon-bw-tp2` | same | The same two cards and the same BF16 weights on BAAI's FlagOS stack instead: vLLM 0.32 with the `vllm-plugin-FL` platform plugin, the FlagGems operator library and FlagTree, from the FlagRelease image and checkpoint built for this card. **Same cards, same precision, no quantization and no speculative decoding: 60.6 tok/s single stream and 2,043 tok/s peak, 2.1x and 4.4x the BF16 recipe above**, GSM8K 95.22% over all 1,319 questions. The plugin keeps the 20B n-gram table in pinned host memory (unlike SGLang, moving it onto the cards buys nothing here), so each card holds only 34.2 GiB of weights and 32K context still leaves 1.5M KV tokens, a 45.9x concurrency margin. The checkpoint's config names the released `qwen4_moe` architecture while the image knows the pre-release `qwen4_exp` names, so the template's `pre_start_script` registers an exact-match, idempotent alias; `--max-num-seqs` goes from the checkpoint README's 64 to 256 (measured +98% throughput); no `--moe-backend` (the plugin takes the MoE layer over and the flag is silently ignored) and no MTP (a loss on this stack) |
| `nvfp4-basalt-nvidia-rtx5090` | One 32 GB consumer / workstation Blackwell card (RTX 5090, RTX PRO 6000, …; sm120, x86-64) | The official [Basalt](https://github.com/jesdga95/basalt) 0.7.0 release (MIT): a single-card engine that reads its own one-file pack `jesdga/Qwen4-35B-A3B-Basalt` (34.4 GB: calibrated NVFP4 experts, int8 dense projections and output head, FP8 hyper-connections, an IQ4_NL n-gram table, with the vision tower and both the MTP and DFlash2 drafters inside). Every expert stays in GPU memory, the n-gram table in host RAM (`--ple-io ram`, about 11 GiB), int8 KV, 256K context, DFlash2 speculative decoding on the one card, **up to 64 running requests** (continuous batching); reads images (`--vision dynamic`: encoded on the main card in borrowed expert-cache slots, no GPU memory at rest); starts in about a minute |
| `nvfp4-qwen4fast-nvidia-rtx5090` | One 32 GB consumer / workstation Blackwell card (RTX 5090, RTX PRO 4500 / 6000; sm120, x86-64) | The official [qwen4_fast](https://github.com/chenwainuo/qwen4_fast) v0.4.0 release (Apache-2.0): a C++/CUDA single-card engine written for this model, with its own OpenAI-compatible server (also Anthropic Messages and Responses). The weights are the author's pre-packed `nvfp4/` folder (ModelScope `gpuworks/Qwen4-35B-A3B-qwen4_fast` is an unmodified copy, 41.5 GiB): NVFP4 experts; with `--fp6`, MXFP6/MXFP8 attention and shared weights and an exact BF16 output head; the n-gram table as FP8 in pinned host RAM (20.5 GB); DFlash2 speculative decoding, FP8 KV, 256K context. **It serves one request at a time**, the rest wait; no prefix cache, no image input (images are dropped), no Prometheus metrics. Fastest for a single user; ready in about 40 seconds |
| `iq4xs-qwen4fast-nvidia-24g` | One 24 GB Ampere / Ada card (RTX 3090, RTX 4090, A10, L4, ...; sm86 / sm89) | The `qwen4_fast_iq` engine from the same qwen4_fast release, reading the author's 4-bit GGUF I-quant pack `ud_iq4_xs/` (19.2 GiB, every expert resident), the IQ4_NL n-gram table from `iq3_xxs/` in pinned host RAM (11.5 GB), DFlash2 quantized to Q4, INT8 KV and 128K context (21.5 of 23.5 GiB on an RTX 4090). The four files sit in different folders of the repository, so each is mounted as its own component and the engine command is given whole through `--engine-cmd`. One request at a time as well |
| `nvfp4-atlas-nvidia-gb10-dflash2` | One NVIDIA DGX Spark / RTX Spark (GB10, 128 GB unified memory, arm64) | [Atlas](https://github.com/Atlas-Inf/atlas) (`sha-9952656`, AGPL-3.0-only): a ~75 MB pure Rust + CUDA engine with zero Python dependencies (`ghcr.io/atlas-inf/atlas-gb10:sha-9952656@sha256:339657e5eda715b54eea7ae8067ba2579b66b0cc48453da4124a97ae291440ea`). Runs `RadixArk/Qwen4-35B-A3B-NVFP4` with `RadixArk/Qwen4-35B-A3B-Dflash2` mounted at `/models/draft`, pure BF16 KV cache, 128K context, up to 32 concurrent sequences, and the zero-env GB10 auto-profile (layer-sliced prefill yield, CUDA graphs, resident PLE); cold start in ~20 s |
| `nvfp4-atlas-nvidia-gb10` | Same | Same GB10 zero-env auto-profile using Qwen4's native MTP head (`--speculative --num-drafts 2`) instead of an external DFlash2 drafter: no second weight repository required, up to 32 concurrent sequences |
| `nvfp4-aldrise-nvidia-gb10` | One NVIDIA DGX Spark / RTX Spark (GB10, 128 GB unified memory, arm64) | **Lossy speed-up**, the fastest public single-Spark setup: [ALDRISE Engine V8.1](https://github.com/Aldrise/aldrise-qwen4-spark) (`c8e2537f`, Apache-2.0), a C++/CUDA engine plus the release's Python HTTP front end (OpenAI and Anthropic APIs, images, tool calls) in one container over a Unix socket (image `gpuworks/aldrise-qwen4-spark:c8e2537f-r1` on Docker Hub and Huawei SWR). Prefill uses `RadixArk/Qwen4-35B-A3B-NVFP4`; decode uses ALDRISE's sidecars (mounted at `/cal`; the ModelScope mirror `gpuworks/Qwen4-35B-A3B-ALDRISE-SM121` holds only the 36 files this recipe reads, 34.3 GiB): OSAQ-295 QTIP experts, K7 dense projections, a 4-bit PLE table, a PCA-32 lm-head certificate and Top-12 routing while reasoning (Top-8 for prefill and answers), FP8 KV, four DSpark-24 drafters plus SAM/Spancast proposals. 1M context, 8 concurrent sequences; starts in about 100–220 s and holds about 68 GB once up |
| `nvfp4-atlas-amd-ryzen-ai-max-dflash2` | One AMD Ryzen AI Max (Strix Halo, `gfx1151`, 64 GB or 128 GB unified memory, x86-64) | Atlas's native HIP image as Atlas publishes it (`ghcr.io/atlas-inf/atlas-strix-hip:sha-9952656@sha256:e6663ac07d21066478ff8d43d1f6b178068927b634e1992b7191f5253d5d6940`, ~497 MB compressed, zero Python dependencies). Demand-pages the 20B n-gram table (`ATLAS_PLE_CACHE_GB=2`) and enables the unified MoE layout so NVFP4 backbone + DFlash2 drafter (`/models/draft`) + 40K BF16 KV cache fit on 64 GB and 128 GB nodes alike; cold start to `/health` in ~19 s |
| `nvfp4-atlas-amd-ryzen-ai-max` | Same | Same native HIP image with Qwen4's native MTP head (K=2, `--num-drafts 1`), BF16 `lm_head`, FP8 GDN decode, and prefix caching enabled: highest-accuracy tier (BFCL ST-995 85.53) with no external drafter download; cold start to `/health` in ~18 s |
| `int4-vllm-amd-gfx1100-w7900` | One AMD Radeon PRO W7900 / W7900D (RDNA3 `gfx1100`, 48 GB, x86-64); about 25 GiB of free host memory | vLLM 0.33.0 (`gpuworks/gpuworks-runner:rocm10.0-vllm0.33.0-r2`): `Brian6145/Qwen4-35B-A3B-AWQ-INT4` (W4A16; RDNA3 has no FP8/FP4 matrix units) with the 20.5 GB n-gram table kept in host memory (`--engram-config cpu_offload`, transparent huge pages), about 23.5 GiB of weights on the card, MTP with one draft token, the checkpoint's fast tokenizer (`tokenizer-compat`), 32K context, up to 16 sequences. vLLM 0.33 has no `qwen4` parsers, so the recipe uses `qwen3_coder` and `qwen3` |
| `int4-vllm-amd-gfx1201-r9700` | One AMD Radeon AI PRO R9700 (RDNA4 `gfx1201`, 32 GB, x86-64); about 25 GiB of free host memory | Engine, weights and n-gram table placement as in the W7900 spec; 32 GB leaves little room, so batches are 4096 tokens, up to 8 concurrent requests, at most 4096 tokens (about 4 megapixels) per image, memory utilization 0.97 |
| `nvfp4-onecat-v100-dflash2` | Tesla V100 32 GB × 4 (one node, NVLink) | [1CatRT](https://github.com/1CatAI/1CatRT) 2.0.0 (formerly 1Cat-vLLM; native Rust with ahead-of-time SM70 kernels, image `cuda12.8-v100-onecat2.0.0-r1`): RadixArk NVFP4 weights decoded in software on Volta, `incoai/Qwen4-35B-A3B-DFlash2` drafter mounted at `/models/draft`, INT8 KV, 1M context. The first start packs the weights into `.1cw` in a managed cache directory (about 50 s); later restarts are ready in about 15 s. Measurements under "V100 (1CatRT 2.0)" below |
| `nvfp4-onecat-v100` | Tesla V100 32 GB × 2 | Same engine and weights with the model's own MTP-4 head, no draft repository |
| `fp8-onecat-v100-dflash2` | Tesla V100 32 GB × 4 | Same engine with the official FP8 weights (Volta has no FP8 tensor cores; decoded in software) and the DFlash2 drafter |

## Measured (RTX PRO 6000 Blackwell Server 96 GB, FP8, vLLM)

2026-12-03, rented on Vast, driver 615.71, runveil container runtime. With the image and weights already local, the container is ready in about 2.5 minutes (weights load in 28 s, CUDA graphs in 10 s). Load from the platform's benchmarks, sent from the node itself straight to the instance, random input 2048 / output 512 (`ignore_eos`); every request succeeded:

| Concurrency | Output throughput | Total throughput | Per-user output | TTFT P50 | TPOT P50 |
| ---: | ---: | ---: | ---: | ---: | ---: |
| 1 | 164 tok/s | 846 tok/s | 174 tok/s | 86 ms | 5.7 ms |
| 8 | 582 tok/s | 2,991 tok/s | 80 tok/s | 139 ms | 12.5 ms |
| 32 | 1,282 tok/s | 6,592 tok/s | 43 tok/s | 240 ms | 23.2 ms |
| 64 | 1,800 tok/s | 9,255 tok/s | 30 tok/s | 398 ms | 33.0 ms |

Each point ran once (concurrency × 4 requests): single observations. Per-user output follows the platform's benchmark definition, 1000 / TPOT P50, excluding time to first token.

Long inputs (256 output tokens, one stream): TTFT 1.07 s at 33.6K input and 4.47 s at 134K (prefill about 30K tok/s); TPOT stays at 5.7–6.0 ms.

## Measured (2 × RTX 4090 24 GB, FP8, vLLM TP2)

2026-12-03, rented on Vast, driver 610.57, 62 GB of host RAM (about 39 GiB in use while serving), runveil. First start takes about 6 minutes (56 s of weight loading; the rest is kernel compilation and CUDA graphs). Same random 2048 / 512 load; every request succeeded:

| Concurrency | Output throughput | Total throughput | Per-user output | TTFT P50 | TPOT P50 |
| ---: | ---: | ---: | ---: | ---: | ---: |
| 1 | 132 tok/s | 676 tok/s | 148 tok/s | 443 ms | 6.8 ms |
| 4 | 285 tok/s | 1,463 tok/s | 93 tok/s | 847 ms | 10.8 ms |
| 8 | 426 tok/s | 2,188 tok/s | 64 tok/s | 1,056 ms | 15.6 ms |
| 16 | 705 tok/s | 3,620 tok/s | 48 tok/s | 1,065 ms | 20.7 ms |

## Measured (RTX 5090 32 GB, NVFP4, SGLang)

2026-12-03, rented on Vast, driver 610.57, runveil (udocker). 23.4 GB of weights on the card, 30.4 GB of GPU memory in use while serving. Same random 2048 / 512 load; every request succeeded:

| Concurrency | Output throughput | Total throughput | Per-user output | TTFT P50 | TPOT P50 |
| ---: | ---: | ---: | ---: | ---: | ---: |
| 1 | 160 tok/s | 824 tok/s | 183 tok/s | 130 ms | 5.5 ms |
| 6 | 689 tok/s | 3,548 tok/s | 135 tok/s | 662 ms | 7.4 ms |

## Measured (T-Head PPU 810E 96 GB, BF16, SGLang)

2026-12-04, our own 16 × PPU-ZW810E node (driver 1.6.1), Docker runtime. One card: 66.7 GB of weights, a BF16 KV pool of 394,112 tokens, up to 22 requests; two cards: 34 GB per card, 2.43M KV tokens, up to 148 requests. Random 2048 / 512; every request succeeded:

| Setup | Concurrency | Output throughput | Per-user output | TTFT P50 | TPOT P50 |
| --- | ---: | ---: | ---: | ---: | ---: |
| 1 card | 1 | 109 tok/s | 120 tok/s | 234 ms | 8.3 ms |
| 1 card | 22 | 682 tok/s | 38 tok/s | 2,918 ms | 26.1 ms |
| 1 card · MTP | 1 | 131 tok/s | 149 tok/s | 257 ms | 6.7 ms |
| 2 cards | 1 | 130 tok/s | 138 tok/s | 159 ms | 7.2 ms |
| 2 cards | 64 | 1,433 tok/s | 30 tok/s | 4,654 ms | 33.6 ms |

- Long inputs (256 output tokens, one stream): TTFT 3.2 s / 12.7 s at 33.6K / 123K input on one card, 2.2 s / 9.0 s on two.
- MTP accepts about 2.9 tokens on real text (GSM8K), about 210 tok/s single-stream against about 124 tok/s without it; about 2.0 on random tokens.
- GSM8K, all 1,319 questions (temperature 0): 97.65% thinking, 0-shot; 94.09% without thinking, 5-shot.

## Measured (DFlash2 speculative decoding)

2026-12-04. Speculative decoding has to be measured on real text: random tokens are almost never guessed and turn the result around. "Real text" below is 240 mixed prompts imported into the platform benchmark (80 each from GSM8K, HumanEval and the first turn of MT-Bench, thinking on, natural stop), concurrency 1; per-user output speed = 1000 / TPOT P50.

| Hardware | Setup | Mean accept length (GSM8K) | Per-user output speed, real text | GSM8K accuracy |
| --- | --- | ---: | ---: | ---: |
| RTX PRO 6000 | SGLang NVFP4, no speculation | — | 166 tok/s | 97.5% (all) |
| RTX PRO 6000 | SGLang NVFP4, DFlash2 (1M context, 8 requests) | 5.6–5.9 | **461 tok/s** (495–535 single-stream on GSM8K) | 97.73% (all) |
| RTX 5090 | SGLang NVFP4, DFlash2 | 5.45 | **502 tok/s** | 98.5% (first 200) |
| PPU 810E, 1 card | no speculation | — | 124 tok/s | 97.65% (all) |
| PPU 810E, 1 card | MTP | 2.91 | about 210 tok/s (single-stream on GSM8K) | 98.5% (first 200) |
| PPU 810E, 1 card | DFlash2 block 8 (patched) | 5.65 | **328 tok/s** (peak 425 on GSM8K) | 97.65% (all) |

- All of GSM8K at 21 concurrent requests on the PRO 6000: 139.7 s with DFlash2, 300.9 s without speculation.
- PPU 810E, one card, DFlash2 on real text at concurrency 4 / 7: 430 / 540 tok/s output, 174 / 138 tok/s per user.
- The cost is the concurrency cap: 59 to 8 requests on the PRO 6000 (to keep the 1M context; 21 without it), 22 to 7 on one PPU card, one request on one 5090. For batch throughput beyond a few dozen requests, use the recipes without speculation or with MTP.

## Measured (PPU 810E, W8A8 INT8 + DFlash2)

2026-12-05, GSM8K test set, thinking on, 0-shot. Single-stream speed is the engine's generation rate while one request runs; throughput is total output tokens over wall time with all 1,319 questions in flight at the concurrency cap.

| Setup | Single-stream mean / peak | Accept length | GSM8K accuracy (all) | Max running requests | Throughput |
| --- | ---: | ---: | ---: | ---: | ---: |
| 1 card, BF16 + DFlash2 | 323 / 425 tok/s | 5.65 | 97.65% | 7 | 930 tok/s |
| 1 card, W8A8 + DFlash2 | 361 / 489 tok/s | 5.65 | 97.42% | 23 | 1,751 tok/s |
| 2 cards, W8A8 + DFlash2 | 439 / 608 tok/s | 5.58 | 97.35% | 48 | 2,515 tok/s |
| 1 card, W8A8 + MTP | 212 / 258 tok/s | 2.91 | 97.50% | 32 | 1,199 tok/s |

- Quantization mostly buys memory: one card's KV pool grows from 298K to 884K tokens and the cap from 7 to 23 requests; single-stream is only about 12% faster.
- Quantizing linear attention, the shared expert and the attention projections to INT8 as well keeps the accuracy and adds no speed (365 tok/s single-stream, 1,770 tok/s throughput), so the recipes quantize only the routed experts.
- The 810E has no FP8 (the official FP8 checkpoint runs only on the M890P).

## Measured (RTX 5090, Basalt 0.7.0)

2026-12-06 on a Vast RTX 5090 32 GB (driver 620.73, AMD EPYC 7C13, 251 GB RAM), deployed from the platform template `nvfp4-basalt-nvidia-rtx5090` with the image `gpuworks-runner:cuda13.0-basalt0.7.0-r1`.

| Measurement | Structured output (JSON) | Conversation | Prose | Code |
| --- | ---: | ---: | ---: | ---: |
| `basalt-bench` fixtures, one request, greedy, context sized to the fixtures | **1,072 tok/s** | 503 | 404 | — |
| The same with `--max-context 262144` (the template's value) | **1,194 tok/s** | 506 | 427 | — |
| The template deployment's HTTP API, one request, greedy, thinking off, on the node | 735 tok/s | 430 | 347 | 850 |

- The 0.7.0 release notes give structured 1,099 / conversation 531 / prose 410 tok/s (400 W, `--kv int8`, `--ple-io ram`, one request, DFlash2); the reproduction is within 3%. Both `basalt-bench` rows are means of 3 runs with `--kv int8 --ple-io ram`; during them the host moved the power limit from 400 W to 575 W (the tool warns), so the difference between the rows is not the context alone. A thousand tokens a second comes only on text the drafter almost always guesses, such as structured output (94% of drafts accepted on the fixture, 6.8 tokens per verify window); conversation and prose run at 400–500 tok/s.
- Real text (the 240-prompt set of the DFlash2 section above, thinking on, platform benchmark with the load generated on the node): at concurrency 1, **657 tok/s per user** (TPOT P50 1.52 ms, TTFT P50 101 ms, 504 tok/s output), against 502 for SGLang with DFlash2 on the same card; at concurrency 2 / 4 / 8 / 16, 659 / 877 / 1,190 / 1,718 tok/s output (TPOT P50 1.9 / 2.7 / 4.1 / 5.8 ms), where SGLang runs one request on one 5090.
- GSM8K, all 1,319 questions: 96.74% (thinking on, concurrency 8, 238 s), about one point under the SGLang NVFP4 recipes: Basalt's dense projections and output head are int8 (KLD 0.072 against BF16 by its own measurement).
- Greedy output is bitwise the same with drafting on or off (upstream); the sampling defaults are the checkpoint's temperature 1.0, top-p 0.95, top-k 20.

## Measured (RTX 5090, qwen4_fast 0.4.0 against Basalt 0.7.0 on the same card)

2026-12-10 on a Vast RTX 5090 32 GB (driver 610.57, 400 W, AMD EPYC 9755, 108 GB RAM). Both engines ran in turn on the same machine with the same client: the engine's HTTP API from the node itself, greedy (temperature 0), thinking off, one request unless noted. qwen4_fast with the template's flags (`--fp6 --kv fp8 --max-seq 262144`), Basalt with its template's flags (`--kv int8 --ple-io ram --max-context 262144`).

| Workload (output tokens) | qwen4_fast `--fp6` | qwen4_fast `--fp4` | Basalt |
| --- | ---: | ---: | ---: |
| Code (2048) | **903 tok/s** | 964 | 850 |
| Structured JSON (2048) | **958** | 1,011 | 929 |
| Rewrite a file (2048, mostly copied) | **1,298** | 1,317 | 1,254 |
| Prose (about 1,100) | **485** | — | 434 |
| Conversation (about 1,600) | **445** | 486 | 413 |
| Thinking on: code / conversation (4096) | **702 / 636** | — | 628 / 435 |
| Concurrency 4 / 16, total | 836 / 863 | 928 / 917 | **1,529 / 2,776** |
| Concurrency 16, TTFT P50 | 17.6 s (queued) | 16.6 s | **0.89 s** |
| Concurrency 32 / 64, total | no concurrency | — | **3,158 / 3,485** |
| GSM8K, all 1,319 (thinking off) | 96.29% | 95.38% | 96.36% |
| GSM8K, first 300 (thinking on) | 98.00% | 98.33% | 97.33% |
| HumanEval, 164 pass@1 | 90.24% | 93.29% | 92.68% |
| Prefill of a ~94K-token prompt | 17.4K tok/s | 18.1K | **27.4K** |

- One request: qwen4_fast is 4–8% faster than Basalt, and 46% faster on a thinking conversation; `--fp4` adds about 7%, with accuracy up on some sets and down on others, so the template keeps the author's default `--fp6`.
- qwen4_fast's server holds one lock and hands the engine one request at a time: the total at concurrency 4 and 16 equals one request, and time to first token grows with the queue. Basalt batches continuously: 2,776 tok/s at 16, 3,485 at 64. For shared or batch use, take Basalt.
- qwen4_fast has no prefix cache: the same 94K-token prompt sent twice still takes 5.4 s to the first token the second time.
- Tool calls, the reasoning split, stop strings and the Anthropic Messages API work on both. qwen4_fast drops an image without an error; Basalt's profile carries `--vision dynamic` and reads the text in an image correctly, single-stream speed unchanged (831 / 406 tok/s).
- Memory: qwen4_fast takes 29.4 of 31.4 GiB at start (weights, FP8 KV for 256K and CUDA graphs in one allocation) plus 20.5 GB of pinned host RAM; Basalt loads on the first request, about 25 GB, its KV grows as needed, about 11 GiB of host RAM.

- 24 GB profile: deployed from the platform on a Vast RTX 4090 (300 W, driver 610.57, AMD EPYC 9654) on 2026-12-10, weights from ModelScope. Through the gateway, one request: code 627 / JSON 641 / conversation 343 tok/s, HumanEval 90.24%, a ~94K-token needle found with 8.7 s to the first token (about 11K tok/s prefill); natively GSM8K 96.44% over all 1,319 (thinking off) and 98.33% over the first 300 (thinking on). 256K with INT4 KV also fits (21.6 GiB) but let a stray `</think>` into a long-context answer, so the profile uses 128K INT8.
- Numbers through the platform gateway match the direct ones: qwen4_fast on the 5090 904 tok/s code and 90.24% HumanEval, Basalt 3,517 tok/s total at 64.
- The author's "1,480 tok/s" on the 5090 is the HumanEval-164 average from the author's `tools/eval_accuracy.py` (`--fp4`, the reply prefilled with a code fence, engine-side timing). Run unchanged on the same card it gives 1,486.5 with `--fp4` and 1,370.8 with `--fp6` (author: 1,480.4 / 1,370.9). The table above is a different workload over HTTP and does not compare directly.

## Single H20-3e benchmark · vLLM DFlash2 and MTP

On 2026-12-06, two H20-3e GPUs on the same host each served one TP1 instance. Both used the same vLLM build, official Qwen FP8 target weights, FP8 KV and FP8 QSA index cache. Each allowed 1,048,576 context tokens, eight concurrent sequences, 8,192 batched tokens and 0.88 GPU memory utilization. MTP proposed three tokens per step with index sharing. DFlash2 used BF16 draft weights and proposed seven tokens per step. Its 12-token QSA ring requires an attention block size divisible by 12, so the recipe sets `--block-size 2304`.

The node-local `benchmark-a-fixed.py` client sent identical random text and checked each prompt hash and the actual token counts. Each case had one warm-up and two measured rounds. All 52 measured requests per method succeeded with prefix caching enabled and zero hits.

**Output throughput** is the per-request decode rate, calculated as `1000 / mean TPOT (ms)`. A request's TPOT divides the time from its first to last output token by the output count minus one. The table uses the mean across requests and converts it to tok/s before rounding. TTFT is also a request mean.

| Input tokens | Output tokens | Concurrency | MTP TTFT (s) | DFlash2 TTFT (s) | MTP TPOT (ms) | DFlash2 TPOT (ms) | MTP output throughput (tok/s) | DFlash2 output throughput (tok/s) | Output throughput change |
|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|
| 100000 | 220 | 1 | 5.62 | 5.49 | 2.63 | 2.31 | 380.39 | 433.17 | +13.88% |
| 100000 | 220 | 4 | 14.56 | 14.01 | 41.53 | 39.41 | 24.08 | 25.37 | +5.37% |
| 100000 | 220 | 8 | 26.31 | 25.24 | 91.37 | 81.31 | 10.94 | 12.30 | +12.37% |
| 200000 | 220 | 1 | 11.47 | 11.14 | 2.79 | 2.59 | 358.52 | 385.87 | +7.63% |
| 200000 | 220 | 4 | 29.46 | 28.37 | 81.91 | 73.84 | 12.21 | 13.54 | +10.92% |
| 200000 | 220 | 8 | 53.67 | 51.26 | 122.48 | 108.76 | 8.16 | 9.19 | +12.61% |

**End-to-end batch output throughput** divides the total output tokens by the sum of the two measured batch wall times. It includes waiting, prefill and decoding.

| Input tokens | Output tokens | Concurrency | MTP end-to-end (tok/s) | DFlash2 end-to-end (tok/s) |
|---:|---:|---:|---:|---:|
| 100000 | 220 | 1 | 35.49 | 36.70 |
| 100000 | 220 | 4 | 36.99 | 38.60 |
| 100000 | 220 | 8 | 37.24 | 38.90 |
| 200000 | 220 | 1 | 18.21 | 18.79 |
| 200000 | 220 | 4 | 18.43 | 19.15 |
| 200000 | 220 | 8 | 18.34 | 19.20 |

Across the six equally weighted cases, DFlash2 increased geometric mean per-request output throughput by **10.42%**, reduced TTFT by **3.56%**, reduced TPOT by **9.44%**, and increased end-to-end batch output throughput by **4.00%**. Both servers also returned HTTP 200 for 1,048,000 input and 16 output tokens. DFlash2 produced the first token in 67.60 s and MTP in 70.44 s. The measurements cover text generation.

The recipe pins the official `vllm/vllm-openai:qwen4` linux/amd64 image digest. GPUWorks mounts the target at `/model` and the draft at `/models/draft`. A bundled pre-start patch enables DFlash for Qwen4 and passes five intermediate target states to the drafter. The installer checks the source and result SHA-256 hashes, skips files already patched on restart and rejects an unrecognized build. [Upstream patch](https://github.com/tonyd2wild/Qwen4-35B-A3B-RTX3090/blob/2cab4a319078d730eb09f601e558484822339f45/patches/qwen4_dflash2_taps.diff)

## Domestic accelerators

On 2026-12-05, after Ascend published 0-day support, we measured again: `w4a8-vllm-ascend-910b-tp2` (W4A8 + MTP on 910B2C) and `w4a8-vllm-ascend-910b-tp2-dflash2` (W4A8 + DFlash2) are now included, see the table above and the measurements below. The 910C tiers `w4a8-vllm-ascend-910c-tp2` (W4A8 + MTP) and `w4a8-vllm-ascend-910c-tp2-nospec` (no speculation) were added on 2026-12-06.

## Measured (two Ascend 910B2C 64 GB cards, W4A8, vLLM-Ascend TP2)

2026-12-05, four Ascend 910B2C 64 GB cards, driver 25.3.rc1, CANN 9.3.0. The same W4A8 weights and MTP with 3 draft tokens, compared on one set of conditions (GSM8K, all 1,319 questions, temperature 0, concurrency 8, 2048 output tokens):

| Configuration | GSM8K 5-shot, thinking off | Aggregate throughput | Acceptance length | 1M-context concurrency |
| --- | ---: | ---: | ---: | ---: |
| No speculation | 92.72% | 246.5 tok/s | — | 3.65× |
| MTP 3 (this recipe) | 92.57% | 367.6 tok/s | 2.85 | 3.19× |
| DFlash2 7 (outer image plus 5 patches; this recipe overlays 4 files on the 0-day image) | 92.65% | 288.3 tok/s | 2.75 | 1.65× |
| MTP 3, TP4 across HCCS islands over RoCE (not included) | 92.42% | 360.2 tok/s | 2.85 | — |

- Single-user random-token throughput is not comparable on this stack: repeated runs on one engine give a bimodal TPOT P50 of about 7.3 ms and about 9.5 ms, and DFlash2 differs by up to 1.8x. Compare configurations on aggregate throughput only.
- Single-user real text (512 output): MTP 80.7-83.0 tok/s, no speculation 46.3 tok/s, DFlash2 61.1-69.3 tok/s.
- Platform container path (in-house 910B4 32 GB x 2, nerdctl): GSM8K 91.81%, 183.7 tok/s, acceptance length 2.865, matching this table position by position; the 0-day image needs 11 min 56 s for a cold start.
- The platform picks cards by count and memory, not by HCCS topology: on a two-island node a TP4 deployment does not start, and a TP2 that lands across islands hits the same problem, so only TP2 is included.
- The DFlash2 row above was measured on the outer image with 5 patches. The 0-day image needs only 4 overlay files (the fifth patch has no counterpart there); the content of those four files was verified against the digest the recipe pins (in-house 910B4 32 GB x 2, hand-run nerdctl container with read-only overlay mounts): about 14.5 minutes from cold to `/health`, chat answers (the thinking text arrives in `message.reasoning`), and `spec_decode_num_draft_tokens_total / num_drafts_total` is 7.0 tokens per step; 13.97 GiB of weights per card (target plus draft) and 9.90 GiB of KV cache.
- That verification sent only two short chats (161 draft steps, 42.6% draft acceptance, acceptance length 3.98): too small to compare with the GSM8K numbers above, it is connectivity evidence only. The 1M context and 32 sequences come from the outer-image measurement; on the 0-day image DFlash2 was run only at 128K context and 16 sequences on 32 GiB cards.
- The 32 GiB DFlash2 connectivity test used the default `vllm serve` entrypoint at earlier commit `d0393d31d` (ARM64, two 910B4 cards, CANN 9.3.0, Docker). The newer target weights used native Qwen4 chat encoding. One non-streaming and one streaming request succeeded, accepting 55 of 560 draft tokens (9.8%). The engine reported capacity for 176,526 KV tokens. In a later run with the launcher script, logs confirmed Jinja for the older weights and native chat encoding for the newer weights. HCCL initialization blocked end-to-end chat verification.
- A customer reported that the dual 64 GiB DFlash2 deployment started after removing `--chat-template` from its launch arguments. Startup and chat with the current template launcher remain to be verified on dual 64 GiB hardware for both DFlash2 and MTP.
- Measured on the 0-day image, weights on the card are 14.13 GiB per card with MTP (the MTP head included) and 13.97 GiB per card with DFlash2 (target plus draft; the draft has no lm_head of its own).

## Measured (one Ascend 910C, W4A8, vLLM-Ascend TP2)

2026-12-06, one 910C (two 64 GB dies, driver 26.0.rc3) on a udocker node, A3 image `qwen4-35b-a3b-a3`. Platform benchmark with mixed real-text prompts (chat, code, math), concurrency × 12 requests per point; per-user speed = 1000 / TPOT P50.

| Tier | Concurrency | Per user | Output throughput | TTFT P50 | TPOT P50 |
| --- | ---: | ---: | ---: | ---: | ---: |
| MTP (this tier, `-910c-tp2`) | 1 | 105.6 tok/s | 78 tok/s | 313 ms | 9.47 ms |
| | 4 | 78.8 tok/s | 247 tok/s | 372 ms | 12.69 ms |
| | 8 | 65.1 tok/s | 363 tok/s | 402 ms | 15.37 ms |
| No speculation (`-910c-tp2-nospec`) | 1 | 48.3 tok/s | 43 tok/s | 293 ms | 20.69 ms |
| | 8 | 36.7 tok/s | 249 tok/s | 344 ms | 27.28 ms |
| | 32 | 24.8 tok/s | 693 tok/s | 358 ms | 40.39 ms |

- MTP acceptance length: 2.34 on real text, 2.88 on GSM8K.
- GSM8K (0-shot, thinking, temperature 0): both tiers 38/40 on the first 40; the no-speculation tier scores 96.29% on all 1,319 at 472 tok/s (concurrency 32).
- Weights per die: 14.16 GiB with MTP, 13.18 GiB without. About 14 minutes from deploy to ready on a udocker node (170 s model load, the rest compile and graph capture).
- This A3 image refuses DFlash for Qwen4 (it admits only the native MTP and n-gram proposers), so no DFlash2 tier is listed.

## Measured (one Ascend 950PR 128 GB, FP8 online MXFP8, SGLang)

2026-12-18, single Ascend 950PR (128 GiB HBM, driver `25.7.rc1.10`, CANN 9.2.0, PyTorch 2.13.0, torch-npu 2.13.0, triton-ascend 3.6.0.post3, TileLang 0.1.4), official `Qwen/Qwen4-35B-A3B-FP8` with online MXFP8, full multimodal enabled, native 1M context. Direct local HTTP client, greedy (`temperature=0`):

| Tier | Workload | Per-user decode | Aggregate throughput | TTFT P50 | TPOT P50 | GSM8K (first 100) |
| --- | --- | ---: | ---: | ---: | ---: | ---: |
| `fp8-sglang-ascend-950pr` (MTP `3/1/4`) | Real text 2048 / 512 (`ignore_eos`), concurrency 1 | **195.1 tok/s** | 176.5 tok/s | 348 ms | **5.13 ms** | **99.00%** (thinking off) |
| | Real text 2048 / 512, concurrency 8 / 32 / 64 | 63.4 / 22.5 / 16.3 tok/s | 392.1 / 589.9 / 704.2 tok/s (steady decode 1,413–1,510) | — | — | |
| | Real chat 512 out, concurrency 1 / 16 / 64 | 188.5 / 59.8 / 45.9 tok/s | 142.7 / 837.7 / **2,454.2 tok/s** (steady **3,208**) | — | 5.31 ms (c=1) | |
| | Single-stream code / JSON (thinking off, warm) | 217.4 / 229.9 tok/s | — | 95 / 91 ms | — | |
| `fp8-sglang-ascend-950pr-dflash2` (DFlash2 block 8) | Math thinking-on / code / JSON (single-stream, warm) | **450.6 / 335.9 / 350.8 tok/s** | E2E **399.3 / 310.3 / 323.1 tok/s** | 142 / 129 / 128 ms | — | **99.00%** (off) / **98.00%** (on) |
| | Real chat 512 out, concurrency 1 / 8 / 32 | 187.5 / 70.8 / 39.5 tok/s | 137.4 / 469.3 / 990.2 tok/s | — | 5.33 ms (c=1) | |
| | Real text 2048 / 512, concurrency 1 / 8 / 32 | 150.9 / 54.7 / 20.4 tok/s | 144.0 / 307.7 / 496.1 tok/s | 333 ms (c=1) | 6.63 ms (c=1) | |

- **Memory and startup**: Main weights (including the 20B PLE table and vision encoder) take 56.82 GB in HBM; MTP adds 3.22 GB leaving 1.74M–1.77M KV tokens, while DFlash2 draft takes 0.85 GB leaving 1.67M KV tokens. Cold start to `/health` takes ~3.5–4 minutes (140 s weight load, 70–85 s full NPU graph capture).
- **Capabilities**: Streaming reasoning separation (`--reasoning-parser qwen4`), parallel tool calling (`--tool-call-parser qwen4`), and image understanding all pass. With `--disable-radix-cache` removed, 27.4K Needle-in-a-Haystack achieves 100% exact recall with **99.87%** prefix cache hit rate (27,392/27,427 tokens), at the cost of 3× Mamba state slots per request and 11–26% lower decode/batch throughput.
- **Precision & kernel notes**: Keep target `lm_head` in BF16 (the default `SGLANG_NPU_ARCH35_MXFP8_LM_HEAD=draft`); forcing `all` drops GSM8K (first 100) from 99% to 97%. `SGLANG_NPU_ENABLE_FUSED_GDN_PREFILL=0` avoids FP16 Euler-squaring overflow in layer 25 GDN prefill for prompts longer than 32 tokens while keeping TileLang fused GDN kernels on the decode/verify paths.

## Hygon BW: the W4A8 recipe is unverified and needs a newer driver

`w4a8-vllm-hygon-bw-tp2` is the vendor's own, vendor-measured recipe, reproduced as published. We could not run it on the box we have, for a reason that has nothing to do with the weights or the arguments:

- The prebuilt aiter kernels in that vLLM 0.28.1 image are **v6 code objects** (device ELF `EI_ABIVERSION` = 4), while the driver on our BW box, `6.3.31-V1.5.3.beta`, loads only **v5** (which is what the DTK 26.04.1 image behind the four SGLang recipes ships). Every forward therefore ends in `hipErrorNoBinaryForGpu`: first the MoE `moe_sorting_fwd`, and once that is routed around, the fused GDN linear-attention op. BF16 matrix multiplies still run because hipBLASLt's kernels are not in those bundles.
- So this recipe wants **the driver that ships with DTK 26.10**. On a node with the older driver use the BF16, FP8 or int8 recipes above, which are measured.
- One trap when debugging that image outside a container: `. /opt/dtk/env.sh` has to run first, because it puts `dcc/gcvm/lib` on the library path. Without it the image's own comgr fails to load with `undefined symbol: gcvmClearOptions, version GCVM` and HIP then reports no devices at all. The spec's `pre_start_script` does this.

A sizing note that holds either way: on this card **W4A8 is a memory lever, not a compute one**. Of the 35B parameters 20B are the n-gram table, which no scheme quantizes, so int4 weights are 60 GiB against int8's 74 GiB, 19% less; activations stay int8 and the matrix multiplies take the same path at the same speed. The 14 GiB buys state cache and concurrency.

The vendor's own figures are recorded here as **reference values** -- their machine, their driver, their caliber, not reproduced on this platform: two BW cards, 128K context, `max-num-seqs 64`, MTP with 3 draft tokens, boltops and `torch.compile` on, about 18 minutes to a cold start; 169.3 tok/s single stream on a repeat-back task, 105.1 on prose and 126.0 on code; 212.5 / 967.6 / 1,786.0 tok/s for the node at 8 / 32 / 64 concurrent requests; MTP accept length 3.55, which works out to 22.0 ms per step; KV 16.9 GiB per card.

Match the caliber before comparing: the 3.55 accept length comes from a repeat-back task, where the draft is almost always right, so the general-purpose number is the 105.1 prose column; and their `max-num-seqs 64` caps the node at 1,786 tok/s, where the int8 throughput recipe measured below reaches 3,049 tok/s on two cards. The two are a single-stream and a throughput setting, not one better than the other.

## Measured (2 x Hygon BW 64 GB, SGLang)

2026-12-05/06, two Hygon BW cards (gfx936, 80 CUs, 65,520 MiB each, PCIe-attached with no XGMI), driver `6.3.31-V1.5.3.beta`, 128-core Hygon C86 with 503 GB of RAM, udocker (PRoot) runtime -- PRoot slows compilation only, not inference. Single stream is one request with a fixed 256-token reply and `ignore_eos`; whole-node throughput is total output tokens over wall clock at each recipe's best concurrency.

| Recipe | Context | Concurrency cap | Single stream | Peak whole-node | GSM8K |
| --- | --- | ---: | ---: | ---: | ---: |
| BF16 | 32K | 25 | 28.8 tok/s | 469 tok/s (32 concurrent) | 99% (first 100) |
| FP8 | 128K | 74 | 16.2 tok/s | 576 tok/s (32 concurrent) | 98% (first 100) |
| W8A8 int8 (throughput) | 32K | 174 | 37 tok/s | **3,049 tok/s (160 concurrent)** | 98% (first 200) |
| W8A8 + MTP (low latency) | 32K | 34 | **63 tok/s** | 1,283 tok/s (32 concurrent) | 97% (first 200) |
| **W8A8 + DFlash2 (`dtk26.04-sglang0.5.23-r1`)** | 32K | 61 | **214.5 (chat) / 290.8 (math) / 332.6 (code) tok/s** | **3,834.4 tok/s (61 concurrent long math)** | **98% (thinking on, first 100)** |

- Measured on 2 × Hygon BW1000 (64 GB/card, HSW interconnect), `w8a8-sglang-hygon-bw-tp2-dflash2` starts in ~2 minutes (30.6 s weight load, 25.6 s combined target and draft CUDA graph capture, 317,504 KV tokens, 61 concurrent slots). Single-stream `realtext-mix` p50 reaches **298.2 tok/s**, and 61-way zero-cache concurrency reaches **1,397.9 tok/s**; cold Needle-in-a-Haystack across 4K/8K/16K/24K/30K achieves 100% exact recall (11.0K–13.3K tok/s prefill), and 30K hot multi-turn prefix reuse hits 99.85% cache with **268.8 ms** TTFT; streaming/non-streaming reasoning separation, single/parallel tool calls, and reasoning + tool calling all pass.

- Start to serving takes about 9 minutes (BF16), 7 (FP8), 8 (W8A8). Deployed from the platform, the MTP recipe takes about 19 minutes because it also captures the draft graphs, the throughput one about 11.
- Single-stream speed depends on the prompt: on chat, code and math prompts the MTP recipe accepts 2.2-2.7 drafts and runs 63-75 tok/s; on a longer Chinese prompt the accept length falls to 1.9 and the rate to 40-51 tok/s.
- The platform gateway costs nothing measurable: at the same moment under the same load, through the gateway and straight to the engine agree within the noise (118 concurrent: 2,253 vs 1,990 tok/s; 160 concurrent: 2,634 vs 2,691). The **first sweep after a start has to be discarded**, though: the MoE kernels are still being loaded on demand and the numbers come out half.
- Four cards (TP4, the same int8 recipe) peak at 5,902 tok/s, about 2.0x two cards, with single stream unchanged. The catalog ships the two-card recipes only.

## Measured (2 x Hygon BW 64 GB, FlagOS vLLM)

2026-12-07, two of the four cards (0 and 1) on a four-card BW node -- same card generation, same `6.3.31-V1.5.3.beta` driver. That box has no container runtime, so the image's filesystem was unpacked and run directly: the engine, the plugin, the operator library and the weights are the originals from the image and the weight repository, with this recipe's arguments. Same caliber as the SGLang table above: a fixed 256-token reply with `ignore_eos`, thinking off, the engine port reached from the node itself, and the first sweep after a start discarded (the MoE kernels are still loading on demand).

| | Context | KV pool | Single stream | 32 | 64 | 128 | 256 |
| --- | --- | ---: | ---: | ---: | ---: | ---: | ---: |
| FlagOS BF16 (this recipe) | 32K | 1,505,729 tokens (45.9x) | **60.6 tok/s** | 443 | 872 | 1,430 | **2,043 tok/s** |
| the BF16 SGLang recipe above | 32K | 218,560 tokens | 28.8 tok/s | — | — | — | 469 tok/s (peaks at 32) |

- The 2,043 tok/s in the table is a floor: repeating the 256-request point on the same engine after more traffic gave 2,486 and 2,495 tok/s (128 rose from 1,430 to 1,559 as well). The caliber discards only the first sweep after a start, so the table keeps the more conservative run.
- GSM8K **95.22%** over all 1,319 questions (64 concurrent, temperature 0, thinking off, the same extractor as the other recipes). The recipes above ran only the first 100-400 questions (96-98%) to save time; 95% on the full set is the usual narrowing, not a loss.
- The single-stream gain comes from the software stack, not from more cards: the same stack gives 65.4 tok/s on four cards and 60.6 on two.
- `--max-num-seqs` is the one number in the checkpoint's own README worth changing: at its 64 the engine pins `Running` at 64 with the KV cache 5.5% used and the node stops at 1,244 tok/s (measured on four cards); 256 doubles it to 2,463, and 512 only wins when the offered concurrency is also 512 (2,894) while losing at 128 and 256.
- About 7 minutes to start (1 minute of weights, 2 of torch.compile, 1 of graph capture, the rest the plugin's warmup).
- Do not add `--reasoning-parser qwen3` when thinking is on: it does not match Qwen4's format, and all 400 tokens are generated with both `reasoning_content` and `content` empty. This recipe configures no parser, so thinking text stays in the body, as in the Hygon SGLang recipes.
- MTP is a loss on this stack (single stream 66 -> 43 tok/s with one draft token and 23 with three) and segfaults during warmup with the default arguments. Graph capture, rebuilding the draft steps' metadata and the n-gram table's placement were each ruled out by a controlled run, the cause is not located, and this recipe therefore ships without speculative decoding.
- Do not put int8 weights on this stack: on the same image and the same two cards, W8A8 (`Apsara-Stack/Qwen4-35B-A3B-INT8`) holds 18.7 GiB of weights per card instead of 34.2 and grows the KV pool from 1.5M to 2.7M tokens, yet serves 27.1 tok/s single stream and 1,209 tok/s at 256 concurrent requests -- half the BF16 figures. This card is compute-bound, so the memory the quantization buys does not turn into speed, and running it at all needs four exact-match patches (two for Dynamo against FlagGems' Triton launcher, one each for the int8 kernel's candidate list and its platform guard). int8 beats BF16 in the Hygon SGLang recipes because that stack's BF16 is slower, not because the card prefers int8.
- The low prefill throughput has a located cause: the plugin's own timing for each QSA prefill shows about 1 s each in `pack` and `post+scatter` against 2 ms in the flash-attention call itself -- the cost is packing the sparse indices and scattering the result, not the attention.

## Measured (DGX Spark GB10, ALDRISE V8.1 against Atlas on the same box)

2026-12-16, one DGX Spark (GB10, 128 GB unified memory, driver 580.173.02), the same `RadixArk/Qwen4-35B-A3B-NVFP4` weights, each engine alone on the box in turn: `nvfp4-aldrise-nvidia-gb10` (this template's image `c8e2537f-r1`, the spec's arguments) and `nvfp4-atlas-nvidia-gb10-dflash2` (`atlas-gb10:sha-9952656`, the spec's arguments). The client ran on the node against the engine port: streamed requests, `temperature=0`, thinking off, `completion_tokens` from the server's usage; decode tok/s = (output tokens − 1) / (last chunk − first content chunk).

| Workload | ALDRISE V8.1 | Atlas DFlash2 | Ratio |
| --- | ---: | ---: | ---: |
| Code, single-stream decode (3 prompts, 1,024 tokens each) | 277.2 / 315.0 / 246.8 tok/s | 141.5 / 139.5 / 111.0 tok/s | about 2.1× |
| Prose, single-stream decode | 157.6 tok/s | 81.4 tok/s | 1.9× |
| Cold prefill of 10.5K / 42K / 84K tokens (random words behind a random prefix, 0 cached) | 14,126 / 15,146 / 15,499 tok/s | 4,181 / 4,413 / 4,108 tok/s | 3.4–3.8× |
| Concurrency 1 / 2 / 4 / 8, 256 tokens each, aggregate | 269 / 308 / 375 / 492 tok/s | 128 / 155 / 210 / 283 tok/s | 1.7–2.1× |
| GSM8K, first 200 (4 concurrent) | 96.0% | 95.0% | |
| HumanEval, 164 (4 concurrent) | 93.3% | 92.7% | |

- Where it is lossy: decode reads the experts as OSAQ-295 QTIP (fewer bits than NVFP4), K7 dense projections, a PCA-32 lm-head certificate and FP8 KV, and routes to the top 12 experts while reasoning. SparkModelBench records a prompt NLL of 0.9267 for this configuration (about 0.915–0.916 for configurations with unchanged weights). On the thinking-off tasks above, GSM8K and HumanEval did not fall below Atlas.
- This is SparkModelBench's fastest single-Spark entry as of 2026-12-14 (RigMark code 276 tok/s, 32K cold prefill 15,663 tok/s); the numbers above reproduce it.
- Memory: host memory in use grows by about 68 GB after start; the KV cache is mapped on demand, about 10 GB more for one 1M-token sequence; the template asks for 80 GiB. It starts with the provider's `vm.min_free_kbytes` of 1 GiB and `watermark_scale_factor` of 200.
- Start: about 100 s with the weights in the page cache, about 220 s cold (120 s to load the 42.4 GiB target); once ready the launcher calls `POSIX_FADV_DONTNEED` on the weight files to hand the page cache back to unified memory.
- The platform's tokenizer probe cannot use ALDRISE's `/tokenize`; benchmarks fall back to the tokenizer on the node for counting.

## Measured (DGX Spark GB10 and AMD Ryzen AI Max, Atlas)

Both platforms run the same `Atlas-Inf/atlas` commit (`sha-9952656`) with `RadixArk/Qwen4-35B-A3B-NVFP4` (`7d83fac3`) and `RadixArk/Qwen4-35B-A3B-Dflash2` (`cb9d9b21`), pure BF16 KV cache, and zero unresolved kernel lookups (`atlas_kernel_lookups_unresolved == 0`). Reproducible check script: `build/atlas-runner/verify_atlas_qwen4.py`. Every figure in this section was measured and reported by the Atlas contributors on their own hardware; GPUWorks has not reproduced them.

### Through the GPUWorks gateway (all four specs, published images)

2026-12-11. A GPUWorks server built from this template merged onto master `e5383c05` (`v26.11.0-4513-ge5383c052`), with one DGX Spark (GB10, arm64) and one 64 GB Ryzen AI Max+ 395 (`gfx1151`, x86-64) joined as nodes. Each spec was deployed from this template and its container ran the pinned published image (`atlas-gb10:sha-9952656@sha256:339657e5…`, `atlas-strix-hip:sha-9952656@sha256:e6663ac0…`). `verify_atlas_qwen4.py --api-key … --skip-engine-endpoints` ran on the server host against the gateway's `/v1`: concurrency 1, one warm-up request (not counted), then 3 real-text prompts (Rust LRU, Python JSON parser, scheduler reasoning), at most 384 output tokens, `temperature=0`, once with thinking off and once with thinking on. All 24 measured requests generated the full 384 tokens (`finish_reason: length`, `completion_tokens` from the server's usage).

| Spec | Model list / `347 * 29 = 10063` / thinking / tool call | Median decode, thinking off | Median decode, thinking on | Median TTFT, thinking off / on |
| --- | --- | ---: | ---: | ---: |
| `nvfp4-atlas-nvidia-gb10-dflash2` | all pass | 126.63 tok/s | 93.26 tok/s | 129.6 / 127.1 ms |
| `nvfp4-atlas-nvidia-gb10` (MTP K=2) | all pass | 77.78 tok/s | 64.34 tok/s | 123.2 / 125.9 ms |
| `nvfp4-atlas-amd-ryzen-ai-max-dflash2` | all pass | 56.31 tok/s | 38.62 tok/s | 176.2 / 188.2 ms |
| `nvfp4-atlas-amd-ryzen-ai-max` (MTP K=2) | all pass | 52.23 tok/s | 44.27 tok/s | 308.9 / 322.3 ms |

- Each median is over the 3 prompts of a single run (n = 3, no repetition, so no percentiles). The prompts differ a lot under speculative decoding: GB10 DFlash2 with thinking off decodes 132.1 / 126.63 / 78.38 tok/s on the parser, LRU and scheduler prompts.
- Client timing: decode tok/s is (completion tokens − 1) / (end of stream − first streamed content or reasoning chunk); TTFT runs from sending the request to that first chunk, so with thinking on it is the first reasoning chunk. Both include the gateway hop, and on GB10 also the link between the server and the node, which went over a VPN.
- Speculative accept length was not measured here: `--skip-engine-endpoints` does not read the engine's `/metrics`.

### AMD Ryzen AI Max+ 395 (`gfx1151`), direct `docker run` of a locally built image

Not through GPUWorks, and not the published image: on 2026-12-08, before the published digest existed, the contributors built `atlas-strix-hip:sha-9952656` locally and started it with `docker run`. 64 GB unified-memory Ryzen AI Max+ 395 (Radeon 8060S, Linux 7.0, ROCm 7.13, Docker 29.8, `--device /dev/kfd --device /dev/dri/renderD128`, read-only model mounts). Both containers passed `/health`, `/v1/models`, `/metrics`, greedy arithmetic (`347 * 29 = 10063`), thinking mode (`reasoning_content`), and OpenAI tool calling (`get_node_metrics`). Streaming benchmark: 1 warm-up + 3 real-text prompts (Rust LRU, Python JSON parser, scheduler reasoning), 384 output tokens, `temperature=0`, concurrency 1:

| Profile | Cold start to `/health` | Non-thinking code / median decode | Thinking-on code / median decode | TTFT P50 | Speculative accept length |
| --- | ---: | ---: | ---: | ---: | ---: |
| `nvfp4-atlas-amd-ryzen-ai-max-dflash2` | **19 s** | **60.4** / 59.2 tok/s (up to 97.6 peak) | **57.6** / 39.0 tok/s | **183 ms** | 3.81 (off) / 3.18 (on) |
| `nvfp4-atlas-amd-ryzen-ai-max` (MTP K=2) | **18 s** | **49.8** / 49.2 tok/s | **46.5** / 43.6 tok/s | 325 ms | 1.85–1.93 (K=2) |

- On 128 GB desktop Ryzen AI Max+ 395 hosts (120 W sustained TDP, Atlas DevLab CI, `serve-amd.sh`), the same `sha-9952656` recipes measure **92.0 tok/s** think-on DFlash2 / **70.5 tok/s** code MTP / **2,183 tok/s** prefill (BFCL ST-995 **85.53 / 84.56** on the ultra-quality MTP tier, **85.03 / 83.13** on the FP8 `lm_head` speed tier). On the 64 GB mobile-TDP box above, PLE rows demand-page from NVMe (`~1.2 ms/step` with `ATLAS_PLE_CACHE_GB=2`), and MTP K=2 holds steadier speed on open-ended prose/thinking while DFlash2 leads on code and structured output.

### NVIDIA DGX Spark (GB10, `sm_121`, `ghcr.io/atlas-inf/atlas-gb10:sha-9952656`)

2026-12-07, Atlas's own runs, not through GPUWorks, single DGX Spark GB10 (128 GB unified memory, driver 580.178.04, CUDA 13.0, zero `ATLAS_*` environment overrides):

| Profile | Workload | Decode / aggregate throughput | Quality / notes |
| --- | --- | ---: | --- |
| `nvfp4-atlas-nvidia-gb10-dflash2` | Concurrency ladder (ISL ~140, OSL 512, code) | **117.0** (C1) / **311.4** (C8) / **475.1** (C32) tok/s | AA-AgentPerf-Local **89.09 tok/s** decode (168/168 valid); MLPerf BFCL ST-995 **84.72 / 84.42** |
| `nvfp4-atlas-nvidia-gb10-dflash2` | Cold prefill (16K / 32K / 64K / 116K) | 5.6K / 5.8K / 5.4K / 4.8K tok/s | Staggered C4 mixed prefill+decode: 0.264 s max visible decode gap |
| `nvfp4-atlas-nvidia-gb10` (MTP K=2) | Concurrency ladder (ISL ~140, OSL 512, code) | **77.1** (C1) / **260.2** (C8) / **478.1** (C32) tok/s | AA-AgentPerf-Local **61.0 tok/s** decode (168/168 valid), no external drafter |

## Radeon PRO W7900 / W7900D (gfx1100, 48 GB)

Measured on 2026-12-21 through GPUWorks on one Radeon PRO W7900D 48 GB (RDNA3, `gfx1100`) with `rocm10.0-vllm0.33.0-r2` (ROCm 10, vLLM 0.33.0), spec `int4-vllm-amd-gfx1100-w7900`. The 42.6 GiB checkpoint holds a 20.5 GB FP8 n-gram table that vLLM keeps in host memory (about 19 GiB), so the card carries 23.46 GiB; the platform's memory estimate from disk size reports "never fits", which is why the spec declares the measured per-card peak (`gpu_memory_mib_per_device=40960`). MoE layers ran on the Triton WNA16 backend and dense layers on `RDNAHybridW4A16LinearKernel`. Random fixed-length text, input 2048 / output 512 tokens, 3 rounds per concurrency, load generated from the target node. Each row adds one change to the previous one; the last row is the shipped spec.

| Configuration | C=1 output (tok/s) / TPOT P50 | C=4 output | C=8 output | C=16 output / total | C=16 TTFT P50 / P99 |
| --- | ---: | ---: | ---: | ---: | ---: |
| Baseline | 57.0 / 16.0 ms | 88.7 | 128.0 | 169.1 / 869.1 | 2.28 / 15.07 s |
| + MTP 1 draft token, fast tokenizer, transparent huge pages | 56.0 / 15.9 ms | 95.5 | 137.0 | 195.1 / 1002.7 | 1.73 / 14.18 s |
| + 12 OpenMP threads, `--max-num-batched-tokens 8192` (shipped) | 60.5 / 15.0 ms | 93.3 | 138.3 | 196.1 / 1006.6 | 1.56 / 11.32 s |

MTP acceptance on random text was about 55% (mean accepted length 1.55). On one real coding prompt the baseline measured TTFT 2.33 s, TPOT 16 ms, 61.6 tok/s and the shipped spec TTFT 0.68 s, TPOT 13 ms, 75.2 tok/s. Keeping the n-gram table on the card (`cpu_offload` off, GPU memory utilization 0.97, 8K context) did not start: no memory was left for the KV cache.

## Radeon AI PRO R9700 (gfx1201, 32 GB)

Measured on 2026-12-22 through GPUWorks on one Radeon AI PRO R9700 32 GB (RDNA4, `gfx1201`, 29.9 GiB usable with ECC on) with `rocm10.0-vllm0.33.0-r2`, spec `int4-vllm-amd-gfx1201-r9700`, same weights as the W7900 spec and the n-gram table in host memory as well. The weights take 24.5 GiB on the card; with the W7900 arguments the KV cache is 0.5 GiB short and the engine does not start. Smaller batches, fewer concurrent requests and a lower image limit leave a 1.4 GiB KV cache (about 44K tokens): one full 32K request, or eight of about 5K tokens. Single chat request: about 96 tok/s. Random fixed-length text, input 2048 / output 512 tokens, 3 rounds per concurrency, load generated from the target node:

| Concurrency | Output (tok/s) | Total (tok/s) | TTFT P50 / P99 | TPOT P50 / P99 |
| ---: | ---: | ---: | ---: | ---: |
| 1 | 59.3 | 303.8 | 0.97 / 5.20 s | 12.4 / 13.3 ms |
| 4 | 88.9 | 456.9 | 0.79 / 5.08 s | 36.9 / 44.0 ms |
| 8 | 94.2 | 483.8 | 21.51 / 26.34 s | 39.1 / 51.1 ms |

Under this load up to 4 requests run without queueing; at 8 they wait for KV cache and the time to first token grows sharply.

## V100 (1CatRT 2.0)

Measured on 2026-12-21 through GPUWorks on 4 × Tesla V100-SXM2-32GB (full NVLink mesh, driver 580.178.04) with `cuda12.8-v100-onecat2.0.0-r1` (1CatRT 2.0.0, formerly 1Cat-vLLM). Single-stream decode is the range over chat / code / math prompts with 512 output tokens at temperature 0; 32 requests is the aggregate output at 256 tokens each; cold prefill is input tok/s (prompt tokens / time to first token) for ~6.6K / 26K-token prompts; GSM8K is the first 100 test questions with thinking off.

| Cards | Single-stream decode (tok/s) | 32 requests (tok/s) | Cold prefill 8K / 32K (tok/s) | GSM8K | Notes |
| ---: | ---: | ---: | ---: | ---: | --- |
| 4 | 302–831 | 1,771 | 16,636 / 15,854 | 99/100 | `nvfp4-onecat-v100-dflash2`; 1M context, INT8 KV pool of about 2.99M tokens |
| 4 | 305–645 | 1,722 | 17,138 / 17,700 | 96/100 | `fp8-onecat-v100-dflash2`; FP8 decoded in software on Volta |
| 2 | 245–416 | 1,341 | 6,596 / 6,280 | 99/100 | `nvfp4-onecat-v100`; native MTP-4, no draft repository |

## Moore Threads MTT S4000 (`mp_22`, 48 GB)

Measured on 2026-12-23 on 8 × MTT S4000 48 GiB (4+4 PCIe switch topology, host driver `5.2.0-server`, MUSA 5.2.0) across two real-weight stacks with three built-in profiles:

- **`q4k-maya-mthreads-s4000-1x`** (`musa5.2.0-s4000-maya1.2.35-r2`, 1 GPU): serves `unsloth/Qwen4-35B-A3B-GGUF` `UD-Q4_K_M` (35.2 GB, all 10,240 experts resident in 22.7 GiB VRAM on one card) using `mp_22` hardware `DOT8`, mixed-quant `uint4` FP16 dequant + Split-K `mublasGemmEx` Tensor Core, and single-card continuous batching (`B=1..64`). Single card achieves **45.9–50.4 tok/s** with built-in `MTP+lookup` (28.7 tok/s base, Prefill `N=2048` **361.9 tok/s**) and **157.2–162.1 tok/s** at `B=64`; 8 replicas (`DP8`) measure **397.5 tok/s** at `c=8`, **1,031.3 tok/s** at `c=256`, and **1,255.1–1,297.1 tok/s** at `c=512` (99.6% linear scaling).
- **`bf16-vllm-mthreads-s4000-tp8-mtp`** (`musa5.2.0-s4000-vllm-omni0.31.0-r1`, 8 GPUs low latency): serves official `Qwen/Qwen4-35B-A3B` BF16 weights (113.68 GB) with native `TORCH_LIBRARY` `mp_22` fused operators (`uint4` BF16 MoE, fused HC, 1-kernel `GemmaRMSNorm`, fused `shared_expert`) and a zero-MCCL three-tier collective stack (`SHM-v3` + `A1` two-island hybrid P2P/SHM). `TP8+EP8 + MTP K=3` measures **55.3 tok/s** single-stream on code (**59.0 tok/s** with `QSA-2K`) and **48.1–52.3 tok/s** on math (3.06× over stock baseline).
- **`bf16-vllm-mthreads-s4000-tp4`** (`musa5.2.0-s4000-vllm-omni0.31.0-r1`, 4 GPUs high throughput): runs `TP4+EP4` on four same-switch GPUs with pure 4-GPU one-shot push P2P AllReduce (`34.1 µs`). Deploying 2 replicas (`DP2 × TP4+EP4`) on an 8-GPU host measures **440.3 tok/s** e2e (`506 tok/s` pure decode) at `c=64`, **606 tok/s** peak pure decode (TTFT `3.47 s`) at `c=128`, and **474.6 tok/s** e2e at `c=256` (`ISL=128 / OSL=128`).
