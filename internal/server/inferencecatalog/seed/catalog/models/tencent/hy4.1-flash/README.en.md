# Hy4.1-Flash

Tencent's 220B LatentMoE multimodal model (including 63.5B four-layer Engram lookup memory, 0.43B ViT vision encoder, and a built-in 0.85B DFly2.1 speculative decoding head with logit correction, confidence head, and private LM head): 1M native context length, text and image input, toggleable thinking, and native tool calling.

All T-Head PPU-ZW810E specs consume the official [`Tencent-Hunyuan/Hy4.1-flash-INT4`](https://modelscope.cn/models/Tencent-Hunyuan/Hy4.1-flash-INT4) checkpoint directly (132 shards, 200.60 GiB, zero offline re-quantization required) on top of the public runner image `lmsysorg/sglang-ppu:glm-5.4` (SWR mirror `gpuworks/gpuworks-runner:hggc13.3-sglang1.0.0-r1`) with a deterministic 113 KiB runtime patch archive applied before launch.

## Recipes

| Recipe | Hardware | Precision & Native HBM KV | Best For |
| --- | --- | --- | --- |
| `int4-sglang-ppu-810e-tp8-dfly21` | **8 × PPU-ZW810E (96 GiB)** | INT4 W4A16 + HBM Engram · BF16 KV **1.07M** · DFly2.1 (`draft=8`) | **Fastest single-stream + full 1M native BF16 KV**: **307.4 tok/s** JSON (3.68×), **226.5 tok/s** math, **1,550.2 tok/s** at C=64 (`61.0 tok/s/req`) |
| `int4-sglang-ppu-810e-tp4-dfly21` | **4 × PPU-ZW810E (96 GiB)** | INT4 W4A16 + HBM Engram · BF16 KV **546K** · DFly2.1 (`draft=8`) | **Half-node / highest per-GPU efficiency**: **289.1 tok/s** JSON, **231.8 tok/s** math, **1,292.0 tok/s** at C=64 (**323 tok/s/GPU**, +67% efficiency vs TP8); deploy `replicas=2` on an 8-card node |
| `int4-sglang-ppu-810e-tp8-throughput` | **8 × PPU-ZW810E (96 GiB)** | INT4 W4A16 + HBM Engram · BF16 KV **1.08M** · No-DFly | **Ultra-high concurrency**: **2,004.0 tok/s** E2E at C=64 (**2,735 tok/s** steady peak), **2,704.5 tok/s** E2E at C=256 (**6,074.0 tok/s** steady decode peak, 14% KV usage) |

## What the template does for you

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
