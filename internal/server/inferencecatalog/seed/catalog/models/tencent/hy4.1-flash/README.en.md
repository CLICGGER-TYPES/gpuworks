# Hy4.1-Flash

Tencent's 220B LatentMoE multimodal model (including 63.5B four-layer Engram lookup memory, 0.43B ViT vision encoder, and a built-in 0.85B DFly2.1 speculative decoding head with logit correction, confidence head, and private LM head): 1M native context length, text and image input, toggleable thinking, and native tool calling.

All T-Head PPU-ZW810E specs consume the official [`Tencent-Hunyuan/Hy4.1-flash-INT4`](https://modelscope.cn/models/Tencent-Hunyuan/Hy4.1-flash-INT4) checkpoint directly (132 shards, 200.60 GiB, zero offline re-quantization required) on top of the public runner image `lmsysorg/sglang-ppu:glm-5.4` (SWR mirror `gpuworks/gpuworks-runner:hggc13.3-sglang1.0.0-r1`) with a deterministic 113 KiB runtime patch archive applied before launch.

## Recipes

| Recipe | Hardware | Precision & Native HBM KV | Best For |
| --- | --- | --- | --- |
| `int4-sglang-ppu-810e-tp8-dfly21` | **8 × PPU-ZW810E (96 GiB)** | INT4 W4A16 + HBM Engram · BF16 KV **1.07M** · DFly2.1 (`draft=8`) | **Fastest single-stream + full 1M native BF16 KV**: **307.4 tok/s** JSON (3.68×), **226.5 tok/s** math, **1,550.2 tok/s** at C=64 (`61.0 tok/s/req`) |
| `int4-sglang-ppu-810e-tp4-dfly21` | **4 × PPU-ZW810E (96 GiB)** | INT4 W4A16 + HBM Engram · BF16 KV **546K** · DFly2.1 (`draft=8`) | **Half-node / highest per-GPU efficiency**: **289.1 tok/s** JSON, **231.8 tok/s** math, **1,292.0 tok/s** at C=64 (**323 tok/s/GPU**, +67% efficiency vs TP8); deploy `replicas=2` on an 8-card node |
| `int4-sglang-ppu-810e-tp8-throughput` | **8 × PPU-ZW810E (96 GiB)** | INT4 W4A16 + HBM Engram · BF16 KV **1.08M** · No-DFly | **Ultra-high concurrency**: **2,004.0 tok/s** E2E at C=64 (**2,735 tok/s** steady peak), **2,704.5 tok/s** E2E at C=256 (**6,074.0 tok/s** steady decode peak, 14% KV usage) |
| `w4a8-sglang-hygon-bw-tp8-dfly21` | **8 × Hygon BW (64 GiB)** | W4A8 + CPU FP8 Engram · BF16 KV **651K** · DFly2.1 (`draft=6`) | **8-card Hygon BW low latency + >1K tok/s C=32**: **166.4 tok/s** C=1 code (**203.0** math / **177.1** code at `draft=8`), **1,012.4 tok/s** at C=32, **94%** GSM8K-100 |
| `w4a8-sglang-hygon-bw-tp8-dfly21-fp8kv` | **8 × Hygon BW (64 GiB)** | W4A8 + CPU FP8 Engram · **Native 1M FP8 LUT KV (1.02M)** · DFly2.1 | **8-card Hygon BW native 1M context**: 256-entry L1 LUT Split-K Sparse MLA with 1,023,488-token HBM KV pool, **829.5 tok/s** at C=32, **91%** GSM8K-100 |
| `w4a8-sglang-hygon-bw-tp4-dfly21` | **4 × Hygon BW (64 GiB)** | W4A8 + CPU FP8 Engram · BF16 KV **459K** · DFly2.1 (`draft=6`) | **4-card deployment & 2×4-card DP2 throughput**: **811.0 tok/s** single instance at C=32; `replicas=2` on 8 cards delivers **1,719.6 tok/s** at C=64 and **9,108.9 tok/s** 4K×16 prefill |
| `w4a8-sglang-hygon-k100ai-tp4-dfly21` | **4 × Hygon K100_AI (64 GiB)** | W4A8 INT8-MFMA + CPU FP8 Engram · BF16 KV **538K** · DFly2.1 (`draft=6`) | **4-card Hygon K100_AI low latency & top accuracy**: **101.8 tok/s** JSON, **99.9 tok/s** math (**110.7** math / **107.9** JSON at `draft=8`), **410.0 tok/s** at C=32, **96%** GSM8K-100 |
| `w4a8-sglang-hygon-k100ai-tp4-dfly21-fp8kv` | **4 × Hygon K100_AI (64 GiB)** | W4A8 INT8-MFMA + CPU FP8 Engram · **847K FP8 LUT KV** · DFly2.1 (`draft=6`) | **4-card Hygon K100_AI extended context**: 256-entry L1-LUT FP8 Online Flash Sparse MLA expanding native HBM KV pool by +57% to **846,912 tokens**, **94%** GSM8K-100 |
| `w4a8-sglang-hygon-k100ai-tp4-throughput` | **4 × Hygon K100_AI (64 GiB)** | W4A8 INT8-MFMA + CPU FP8 Engram · BF16 KV **465K** · No-DFly (`max_bs=64`) | **4-card Hygon K100_AI peak batch throughput**: **682.2 tok/s** E2E at C=64 (**834.1 tok/s** steady decode peak = **208.5 tok/s/card**, 4% KV usage) |
| `w4a8-vllm-ascend-910b-tp8-dfly21` | **8 × Ascend 910B (64 GiB)** | W4A8 + HBM INT8 Engram · BF16 KV **1.47M** · DFly2.1 (`K=5`) | **8-card Ascend 910B low latency + 1.40× 1M native BF16 KV**: **112.5 tok/s** JSON (`3.10×`), **90.8 tok/s** math, **125.7 tok/s** GSM8K peak (**140.9** at `K=7`), **12/12** GSM8K-12, **5/5** NIAH 4K–128K |
| `w4a8-vllm-ascend-910b-tp4-dfly21` | **4 × Ascend 910B (64 GiB)** | W4A8 + CPU INT8 Engram · BF16 KV **1.42M** · DFly2.1 (`K=5`) | **4-card Ascend 910B half-node + 1.35× 1M native BF16 KV**: **91.7 tok/s** JSON, **76.7 tok/s** math, **12/12** GSM8K-12, **289.6 tok/s** at C=32; deploy `replicas=2` on 8 cards |
| `w4a8-vllm-ascend-910b-tp8-throughput` | **8 × Ascend 910B (64 GiB)** | W4A8 + HBM INT8 Engram · BF16 KV **1.46M** · No-DFly | **8-card Ascend 910B high concurrency**: **481.0 tok/s** steady at C=32, **684.8 tok/s** steady at C=64, **1,173.3 tok/s** steady aggregate at C=128 |

## What the template does for you

- **Ascend 910B MSE-W4A8 + Group-16 INT8 Engram + Custom 910B Triton Kernels**: Ascend 910B specs consume [`gpuworks/Hy4.1-flash-w4a8-Ascend`](https://www.modelscope.cn/models/gpuworks/Hy4.1-flash-w4a8-Ascend) (156.67 GiB, 2.81× smaller than BF16) on top of `cann9.3-910b-vllm0.35.0.dev2-r2` (SWR & quay.io) with a deterministic 23 KiB runtime patch (`hy41-flash-ascend-910b.tar.gz`). It fixes two upstream CANN 9.3 clamped-SwiGLU MoE / shared-expert correctness issues, fuses clamped SwiGLU+quant (`2.24×–3.84×`), HBM INT8 Engram gather, non-recompiling fused Engram hashing, iHC pre/post, MLA softmax-sink, paged KV gather/write, UB-safe int32 sparse expansion, TND varlen `npu_fusion_attention`, and Batched DFly 2.1 LM Head while reserving `1.42M–1.47M` native BF16 KV tokens on both 4-card and 8-card 910B nodes.
- **Hygon K100_AI (`gfx928`) Grouped INT8-MFMA W4A8 MoE + Zero-Workspace Online Flash Sparse MLA**: Because `gfx928` lacks `gfx936`-only DeepGEMM HIP-C/ASM and `flash_mla_cuda` binaries, K100_AI specs reuse the shared 150.28 GB W4A8 checkpoint and `dtk26.04-sglang0.5.23-r5` image with the deterministic 116 KiB `hy41-flash-k100.tar.gz` patch: enables `gfx928` 132 B/tok scaled INT8 index-K cache, replaces stock Triton MoE with a custom Grouped INT8-MFMA W4A8 MoE kernel (lock-free 1-launch bucketing, coalesced INT8 activation loads, in-register INT4 nibble unpacking into `gfx928` INT8 MFMA), and adds zero-workspace Online Flash Sparse MLA Prefill & Split-K Decode/Verify kernels supporting BF16 and 256-entry L1-LUT FP8 KV with native `attn_sink` and `topk_length` early stop.
- **Hygon BW W4A8 + Per-Row FP8 Engram + 256-entry L1 LUT Split-K Sparse MLA**: Hygon BW specs pull [`gpuworks/Hy4.1-flash-Channel-INT4-w4a8`](https://modelscope.cn/models/gpuworks/Hy4.1-flash-Channel-INT4-w4a8) (150.28 GB: per-channel W4A8 INT8 routed MoE, per-row FP8 E4M3 Engram, BF16 ViT & DFly2.1) on top of `gpuworks/gpuworks-runner:dtk26.04-sglang0.5.23-r5` with a 111 KiB deterministic runtime patch (HIP-C W4A8 repack, Split-K Sparse MLA + L1 LUT FP8 dequant, EP local-expert pre-filter, `HY4_ENGRAM_CPU_OFFLOAD=1`, `--scheduler-recv-interval 10`, and `GLOO_SOCKET_IFNAME=lo`).

- **Bit-exact SAIL DeepGEMM W4A16 nopad MoE**: repacks official `compressed-tensors` `pack-quantized` INT4 routed experts (`group_size=128`) into Marlin layout with bit-exact 4× scale expansion (`group_size=128 -> 32`, `0.0000` max error, `1.000000` cosine) and dispatches via `m_grouped_gemm_w4a16_nopad` (`SGLANG_SAIL_DEEPGEMM_MOE_TP_FUSED=0`, 1.65×–2.74× faster than fused W4A16 on PPU-ZW810E).
- **SM 8.0 native FP8/INT4 linear dequantization & INT8 IndexPool**: converts block-FP8 (`128×128`) attention projections and compact DFly2.1 `logit_correction` linears on GPU at load time via a 256-entry IEEE E4M3FN lookup table into BF16 (`acblas` BF16 Tensor Cores); replaces SM 8.9 `float8e4nv` instructions in `FlashIndexPool` with symmetric INT8 (`[-127, 127]` + FP32 scale) plus short-context extend dense window bypass (`GPUWORKS_HY4_DENSE_INDEX_SKIP=1`).
- **HBM-resident Engram + SM 8.0 single-pass fused iHC**: keeps TP-sharded Engram tables in HBM3 (`29.5 GiB/card` on 8 cards, `~54 GiB/card` on 4 cards) for zero PCIe latency and fast weight load while still reserving `1.07M–1.08M` native BF16 KV tokens on 8 cards (`546K` on 4 cards); unlocks `hy4_ihc_single_pass` on SM 8.0 (1.36×–2.21× faster than unfused iHC).
- **Eliminates per-step Gloo broadcast stalls & scales prefill**: pairs `--scheduler-recv-interval 10`, `GLOO_SOCKET_IFNAME=lo`, and `--chunked-prefill-size 16384` to cut multi-rank synchronization skew (+17%–41% at C=4–32, +35.7% 64K cold prefill).

## Measured on T-Head PPU-ZW810E (2026-12-24)

Single-socket **T-Head PPU-ZW810E** (SM 8.0, 96 GiB HBM3/card, 2.06 TB/s copy BW, PPU SDK 2.2.2, SGLang 1.0.0 + `hy41-flash-ppu-810e.tar.gz`, deterministic `temperature=0.0`).

**Decode throughput and native HBM KV pool (tok/s)**

| Workload / Metric | 8 × 810E DFly2.1 (1M BF16 KV) | 4 × 810E DFly2.1 (546K BF16 KV) | 8 × 810E Throughput (No-DFly, 1M KV) |
| --- | ---: | ---: | ---: |
| Weight HBM / card | **29.5 GiB** | **~54 GiB** | **29.5 GiB** |
| Native BF16 HBM KV pool | **1,073,536 (>1M)** | **546,048** | **1,080,576 (>1M)** |
| C=1 JSON (`no_think`, 512t) | **307.4** | **289.1** | 83.2 |
| C=1 Math (`think`, 512t) | **226.5** | **231.8** | 83.6 |
| C=1 Code (`no_think`, 512t) | **192.1** | 132.7 | 83.6 |
| C=1 Chat (`no_think`, 512t) | **150.2** | 139.5 | 84.4 |
| C=8 aggregate (256t/req) | **539.8** (`102.4`/req) | **490.5** (`78.8`/req) | 489.7 |
| C=16 aggregate (256t/req) | **791.8** (`83.1`/req) | **768.2** (`67.0`/req) | 534.8 |
| C=32 aggregate (256t/req) | **1,134.6** (`70.0`/req) | **959.8** (`46.8`/req) | **1,579.5** (`91.3`/req) |
| C=64 aggregate (256t/req) | **1,550.2** (peak **1,707**) | **1,292.0** (peak **1,445**) | **2,004.0** (peak **2,735**) |
| C=256 aggregate (512t/req) | — | — | **2,704.5** (steady peak **6,074.0**) |

**Cold prefill and Radix prefix cache (`chunked_prefill_size=16384`)**

| Workload | 8 × 810E DFly2.1 | 4 × 810E DFly2.1 |
| --- | ---: | ---: |
| Cold single-stream 4K / 16K / 32K / 64K | **5,953 / 5,881 / 5,274 / 4,293 tok/s** | **5,623 / 5,689 / 5,082 / 4,198 tok/s** |
| Warm Radix hit (136K prompt, 4-card) | — | **1.29 s (105,127 tok/s)** |

**Accuracy and multimodal checks**

- **Reasoning separation & `no_think`**: pass across all three recipes.
- **Tool calling (`hunyuan` parser)**: pass across all three recipes.
- **Multimodal vision (ViT + MRoPE)**: pass across all three recipes.
- **NIAH 4K / 16K / 32K / 64K / 128K**: 100% exact recall (verified up to 136,066 prompt tokens on 4-card).
- **GSM8K-12 (`no_think`, `temp=0`)**: **12 / 12 (100.0%)**.

## Deployment notes

- Keep all GPUs of a replica within one ICN interconnect domain (single socket on 16-card dual-socket PPU-ZW810E servers).
- Persistent JIT and RTC caches are mounted at `/root/.cache/sglang` and `/root/.cache/ppu_rtccache`. The very first cold start compiles `flashinfer/topk` and SAIL DeepGEMM W4A16 kernels once (~6–8 minutes); subsequent restarts reuse the cache and come online in ~75–90 seconds.
- On 8-card nodes prioritizing mixed concurrency with DFly2.1 enabled, either deploy `int4-sglang-ppu-810e-tp4-dfly21` with `replicas=2` (~2,584 tok/s DFly decode) or set `--speculative-num-draft-tokens 6` on `int4-sglang-ppu-810e-tp8-dfly21` (measured `206.8 tok/s` C=1 code and `2,172 tok/s` steady peak at C=64).


## Measured on Hygon BW1000 (2026-12-24)

Single-node **8 × Hygon BW1000** (`gfx936`, 64 GiB HBM2e/card, 28 full-mesh HSW links, DTK 26.04.1, SGLang 0.5.23 `dtk26.04-sglang0.5.23-r5` + `hy41-flash-bw1000.tar.gz`, checkpoint `gpuworks/Hy4.1-flash-Channel-INT4-w4a8`, deterministic `temperature=0.0`).

| Workload / Metric | 8 × BW1000 BF16 KV + DFly2.1 | 8 × BW1000 Native 1M FP8 LUT KV | 4 × BW1000 (`TP4+EP4`) | 8 × BW1000 No-DFly |
| --- | ---: | ---: | ---: | ---: |
| Weight HBM / card | **14.33 GiB** | **14.33 GiB** | **24.53 GiB** | 14.05 GiB |
| Native HBM KV pool | **651,200** | **1,023,488 (~1M)** | **459,584** | 611,392 |
| C=1 Code (`no_think`, 512t) | **166.4** (**177.1** at `draft=8`) | **146.6** | **146.6** | 55.7 |
| C=1 Math (`think`, 512t) | **152.2** (**203.0** at `draft=8`) | **120.6** | **130.7** | 55.5 |
| C=1 JSON (`no_think`, 512t) | **145.0** (**163.9** at `draft=8`) | **130.6** | **131.4** | 55.5 |
| C=16 aggregate (256t/req) | **727.6** (`93.8`/req) | **636.0** | **672.6** | 592.5 |
| C=32 aggregate (256t/req) | **1,012.4** (`76.8`/req) | **829.5** | **811.0** | 1,032.5 |
| 8K×8 concurrent cold prefill | **5,492.4 tok/s** | **5,497.1 tok/s** | **4,719.3 tok/s** | — |
| 64K Radix warm prefix hit | **95,270 tok/s** (**106,177** at `draft=8`) | **102,567 tok/s** | **106,267 tok/s** | — |
| GSM8K-100 (`no_think`) | **94 / 100 (94.0%)** | **91 / 100 (91.0%)** | — | — |
| Reasoning / Tools / Code / Vision / NIAH 4K–64K | **All PASS (2/2 · 3/3 · 3/3 · 4/4 · 5/5)** | **All PASS (2/2 · 3/3 · 3/3 · 4/4 · 5/5)** | **All PASS (2/2 · 3/3 · 3/3 · 4/4 · 5/5)** | — |

- Deploying `w4a8-sglang-hygon-bw-tp4-dfly21` with `replicas=2` on one 8-card BW1000 node delivers **852.2 tok/s** at C=16, **1,298.8 tok/s** at C=32 (`64.2 tok/s/req`), **1,719.6 tok/s** at C=64 (`215 tok/s/card`), and **9,108.9 tok/s** on 4K×16 concurrent cold prefill.
- On `w4a8-sglang-hygon-bw-tp8-dfly21`, the default `--speculative-num-draft-tokens 6` balances C=32 throughput and low latency; set it to `8` for peak single-stream speed (**203.0 tok/s** math, **177.1 tok/s** code, **163.9 tok/s** JSON).

## Measured on Hygon K100_AI (2026-12-25)

Single-node **4 × Hygon K100_AI** (`gfx928`, 64 GiB HBM2e/card, 832.2 GB/s measured HBM copy BW, PCIe topology, DTK 26.04.1, SGLang 0.5.23 `dtk26.04-sglang0.5.23-r5` + `hy41-flash-k100.tar.gz`, checkpoint `gpuworks/Hy4.1-flash-Channel-INT4-w4a8`, deterministic `temperature=0.0`).

| Workload / Metric | 4 × K100_AI BF16 KV + DFly2.1 | 4 × K100_AI 847K FP8 LUT KV | 4 × K100_AI Throughput (No-DFly) |
| --- | ---: | ---: | ---: |
| Weight HBM / card | **24.45 GiB** | **24.45 GiB** | **24.16 GiB** |
| Native HBM KV pool | **538,944** | **846,912 (+57.1%)** | **464,896** |
| C=1 JSON (`no_think`, 512t) | **101.8** (**107.9** at `draft=8`) | **90.5** | 31.4 |
| C=1 Math (`think`, 512t) | **99.9** (**110.7** at `draft=8`) | **89.4** | 31.5 |
| C=1 Code (`no_think`, 512t) | **69.5** | **66.0** | 31.4 |
| C=16 aggregate (256t/req) | **371.8** (`40.7`/req) | **294.6** (`30.4`/req) | 236.7 |
| C=32 aggregate (256t/req) | **410.0** (steady peak **437.8**) | **337.6** | **423.2** (steady peak **523.1**) |
| C=64 aggregate (256t/req) | — | — | **682.2** (steady peak **834.1**, **208.5**/card) |
| 16K cold prefill / 8K×8 concurrent prefill | **1,768.9 / 1,831.2 tok/s** | **1,874.0 / 1,968.9 tok/s** | — |
| 64K Radix warm prefix hit | **59,666.1 tok/s** (1.01 s) | **60,036.7 tok/s** (1.00 s) | — |
| GSM8K-100 (`no_think`) | **96 / 100 (96.0%)** | **94 / 100 (94.0%)** | — |
| Reasoning / Tools / Code / Vision / NIAH 4K–64K | **All PASS (2/2 · 3/3 · 3/3 · 4/4 · 5/5)** | **All PASS (2/2 · 3/3 · 3/3 · 4/4 · 5/5)** | — |

- On 4 × K100_AI, DFly2.1 boosts single-stream generation up to **3.53×** (`31.4 → 110.7 tok/s` at `draft=8`). The default latency spec uses `draft=6` to balance 100+ tok/s interactive speed with C=32 throughput; choose `w4a8-sglang-hygon-k100ai-tp4-throughput` for 32–64 concurrency workloads (**834.1 tok/s** steady decode peak).

## Measured on Huawei Ascend 910B2 (2026-12-25)

Single-node **Ascend 910B2** (64 GiB HBM2e/card, HCCS, aarch64, CANN 9.3.0, vLLM-Ascend `cann9.3-910b-vllm0.35.0.dev2-r2` + `hy41-flash-ascend-910b.tar.gz`, checkpoint `gpuworks/Hy4.1-flash-w4a8-Ascend`, deterministic `temperature=0.0`).

| Workload / Metric | 8 × 910B2 DFly2.1 (`K=5`, HBM Engram) | 4 × 910B2 DFly2.1 (`K=5`, CPU Engram) | 8 × 910B2 Throughput (No-DFly, HBM Engram) |
| --- | ---: | ---: | ---: |
| Weight HBM / card | **22.62 GiB** | **23.56 GiB** | **21.70 GiB** |
| Native BF16 HBM KV pool | **1,469,779 (1.40× 1M)** | **1,415,679 (1.35× 1M)** | **1,461,982 (1.39× 1M)** |
| C=1 JSON (`no_think`, 512t) | **112.5** (`3.10×`, `acc=4.73`) | **91.7** (`acc=4.74`) | 36.3 |
| C=1 Math (`think`, 512t) | **90.8** (`acc=3.79`) | **76.7** (`acc=3.72`) | 36.5 |
| C=1 Code (`no_think`, 512t) | **85.3** (`acc=3.56`) | **65.3** (`acc=3.54`) | 36.6 |
| C=1 Chat (`no_think`, 512t) | **54.0** (`acc=2.24`) | **50.4** (`acc=2.37`) | 36.6 |
| GSM8K single-Q peak | **125.7** (`140.9` at `K=7`) | **110.6** | — |
| C=4 / C=8 steady agg (256t/req) | **145.2 / 209.3 tok/s** | **119.3 / 177.7 tok/s** | — |
| C=16 / C=32 steady agg (256t/req) | **281.0 / 345.1 tok/s** | **225.0 / 289.6 tok/s** | **326.3 / 481.0 tok/s** |
| C=64 / C=128 steady agg (256t/req) | — | — | **684.8 / 1,173.3 tok/s** |
| 128K warm prefix cache hit | **1.49 s (80,132 tok/s)** | — | — |
| GSM8K-12 (`no_think`, `temp=0`) | **12 / 12 (100.0%)** | **12 / 12 (100.0%)** | — |
| NIAH 4K–128K & Reasoning / Tools / Vision | **5/5 NIAH · 3/3 PASS** | — | — |

- On `w4a8-vllm-ascend-910b-tp8-dfly21`, keeping `num_speculative_tokens=5` delivers the best balance across math, code, concurrency, and graph memory (`3.07 GiB`); increasing it to `7` lifts JSON single-stream to **117.0 tok/s** and GSM8K peak to **140.9 tok/s** (`12/12` GSM8K-12).
- On 8-card 910B nodes needing higher DFly2.1 concurrency, deploy `w4a8-vllm-ascend-910b-tp4-dfly21` with `replicas=2` (~579 tok/s steady DFly throughput + 2 × 1.41M native BF16 KV pools).
