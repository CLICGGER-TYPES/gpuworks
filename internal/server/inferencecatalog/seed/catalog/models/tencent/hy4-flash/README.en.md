# Hy4-Flash

Tencent's 220B LatentMoE multimodal model (including 63.5B Engram lookup memory, 0.43B ViT vision encoder, and a built-in 0.85B DFly2 speculative decoding head): 1M context length, text and image input, toggleable thinking (`reasoning_effort`), and native tool calling.

The Hygon BW1000 specs use the shared per-channel W4A8 + per-row FP8 E4M3 Engram checkpoint [`gpuworks/Hy4-flash-Channel-INT4-w4a8`](https://modelscope.cn/models/gpuworks/Hy4-flash-Channel-INT4-w4a8) (148 shards, **150.27 GB**, saving 62.04 GB / -29.2% over BF16-Engram W4A8 with `0.99967+` RMSNorm cosine similarity). All specs run directly on the public base image `gpuworks/gpuworks-runner:dtk26.04-sglang0.5.23-r5` with a deterministic 102 KB runtime patch archive applied before launch.

## Recipes

| Recipe | Hardware | Precision & Native HBM KV | Best For |
| --- | --- | --- | --- |
| `w4a8-sglang-hygon-bw-tp8-dfly2` | **8 × Hygon BW (64 GB)** | W4A8 + CPU Engram · BF16 KV **651K** · DFly2 (`block=8`) | **Fastest single-stream**: **182.3 tok/s** C=1 math (3.28×), **140.0 tok/s** C=1 code, **5,396 tok/s** prefill |
| `w4a8-sglang-hygon-bw-tp8-dfly2-fp8kv` | **8 × Hygon BW (64 GB)** | W4A8 + CPU Engram · FP8 LUT KV **1.02M** · DFly2 (`block=6`) | **Native 1M context**: **1,023,552-token** HBM KV pool with 3× LUT kernel, **140.1 tok/s** C=1, **936.7 tok/s** at C=32 |
| `w4a8-sglang-hygon-bw-tp4-dfly2` | **4 × Hygon BW (64 GB)** | W4A8 + CPU Engram · BF16 KV **459K** · DFly2 (`block=6`) | **Half-node / highest node throughput**: **140.0 tok/s** C=1, **872.8 tok/s** C=32 (4 cards); deploy `replicas=2` on an 8-card node for **1,555.2 tok/s @ C=32** and **2,113.4 tok/s @ C=64** |

## What the template does for you

- **Per-row FP8 E4M3 Engram compression + CPU offload**: shrinks the 63.5B Engram tables from 126.72 GB to 64.68 GB and offloads the sparse two-layer table lookup (`HY4_ENGRAM_CPU_OFFLOAD=1`) to host CPU, cutting HBM weights to **14.33 GB/card** on 8 cards (**24.53 GB/card** on 4 cards) with zero latency regression.
- **256-entry L1-LUT Split-K Sparse MLA kernel (BF16 & Packed FP8 KV)**: fuses learnable `attn_sink` with zero head padding on DSA (`H=4/8, topk=2048`), SWA (`H=8/16, topk=512`), and DFly2 (`topk=2054`). On BW1000 without native FP8 instructions, a 1 KB L1-cached lookup table replaces software bit-unpacking for a **2.8–3.2× kernel speedup** (`0.0` bit-exact diff), lifting 1M FP8 KV end-to-end throughput by **38%–56%**.
- **Short-context DSA index skip & fused SwiGLU-clamp W4A8 MoE**: bypasses IndexPool projection and TopK sorting when `max_kv_len <= 2048`; fuses `swiglu_limit=10.0` clamping into the W4A8 MoE activation quantizer and supports 4-card `E=128` local experts plus 128-aligned small-M INT8 GEMM shapes.
- **Fixes 4× DFly2 KV pool under-allocation + 8192 chunked prefill**: corrects shared-KV sizing for DFly2 and accounts for lazy `FlashIndexPool` + MRoPE buffers, expanding 8-card BF16 KV from 146K to **651,200 tokens** and FP8 KV to **1,023,552 tokens (~1M)** while lifting cold prefill throughput with `chunked_prefill_size=8192`.

## Measured on Hygon BW1000 (2026-12-24)

Single-node **Hygon BW1000** (`gfx936`, 64 GiB HBM2e/card, 28 full-mesh HSW links, DTK 26.04.1, SGLang 0.5.23 + `hy4-flash-bw1000.tar.gz`, deterministic `temperature=0.0`).

**Decode throughput and native HBM KV pool (tok/s)**

| Workload / Metric | 8 × BW No-DFly2 | 8 × BW Latency (651K BF16, b=8) | 8 × BW Native 1M (FP8 LUT KV) | 4 × BW Half-Node (459K BF16) | 8 × BW `2 × 4-Card` DP2 |
| --- | ---: | ---: | ---: | ---: | ---: |
| Weight HBM / card | 21.87 GB | **14.33 GB** | **14.33 GB** | **24.53 GB** | **24.53 GB** |
| Native HBM KV tokens | 524,288 | **651,200** | **1,023,552 (~1M)** | **459,584** | **2 × 459,584 (919K)** |
| C=1 Math (`think`, 512t) | 55.6 | **182.3** | **140.1** | **140.0** | **140.0** |
| C=1 Code (`no_think`, 512t) | 55.7 | **140.0** | **121.1** | **126.9** | **126.9** |
| C=1 JSON / Chat (`no_think`) | 55.8 / 55.7 | **101.1 / 90.9** | **89.3 / 91.3** | **88.1 / 85.7** | **88.1 / 85.7** |
| C=8 aggregate (256t/req) | 324.9 | **474.8** | **454.1** | **449.3** | — |
| C=16 aggregate (256t/req) | 635.3 | 751.9 (804.5 @ b=6) | **679.7** | **761.9** | **966.0** (8+8) |
| C=32 aggregate (256t/req) | — | 970.3 (1,228.3 @ b=6) | **936.7** | **872.8** | **1,555.2** (16+16) |
| C=64 aggregate (256t/req) | — | — | — | — | **2,113.4** (32+32) |

**Cold prefill and Radix prefix cache (`chunked_prefill_size=8192`)**

| Workload | 8 × BW BF16 KV (651K) | 8 × BW 1M FP8 LUT KV | 8 × BW `2 × 4-Card` DP2 |
| --- | ---: | ---: | ---: |
| Cold single-stream 4K / 16K / 32K / 64K | **4,710 / 4,734 / 4,347 / 3,568 tok/s** | 4,609 / 4,656 / 4,287 / 3,489 tok/s | 3,338 / 4,046 / 3,710 / 3,124 (4-card) |
| Concurrent cold 4K × 8 / 8K × 8 | **5,396 / 5,369 tok/s** | 5,323 / 5,273 tok/s | **8,545 tok/s** (4K × 16) |
| Warm Radix hit (35.8K / 71.5K) | **0.68 s (14.5×)** / **0.77 s (28.9×)** | — | — |

**Accuracy and multimodal checks**

- **Reasoning separation & `no_think`**: 2 / 2 pass across all three recipes.
- **Tool calling (`hunyuan` parser)**: 3 / 3 pass across all three recipes.
- **Executable Python coding tests**: 3 / 3 pass across all three recipes.
- **Multimodal vision**: 4 / 4 pass across all three recipes.
- **NIAH 4K / 8K / 16K / 32K / 64K**: 5 / 5 exact recall across all three recipes (up to 6,118 tok/s at 8K).
- **GSM8K-100 (`no_think`, `conc=16`)**: **89 / 100 (89.0%)** on 8-card BF16 KV (vs 90 / 100 unquantized BF16 Engram) and **88 / 100 (88.0%)** on 8-card FP8 KV.

## Deployment notes

- All three recipes enable `HY4_ENGRAM_CPU_OFFLOAD=1` (~65 GB host RAM per replica; two 4-card replicas on an 8-card node use ~130 GB host RAM total). On host-RAM-constrained nodes, set `HY4_ENGRAM_CPU_OFFLOAD=0` to keep FP8 Engram HBM-resident (21.87 GB/card on 8 cards, still providing 509K BF16 KV or 801K FP8 KV).
- First startup compiles Triton kernels and captures 40 dual CUDA graphs in ~3–5 minutes; warm restarts load the 150.27 GB checkpoint in 70–90 seconds.
