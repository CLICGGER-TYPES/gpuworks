# GLM-5.4

Z.ai's 754B MoE model, released on 2026-12-23: 1M context, text and image input, MLA with sparse attention (a top-2048 indexer), and a built-in one-layer MTP draft head. Thinking cannot be turned off; choose its depth with `reasoning_effort`: `low`, `high` or `max`.

The weights are [hf-dwarez/GLM-5.4-FP8](https://huggingface.co/hf-dwarez/GLM-5.4-FP8) (block-128 FP8, 282 shards, 757 GB), or on ModelScope [ZhipuAI/GLM-5.4-FP8](https://modelscope.cn/models/ZhipuAI/GLM-5.4-FP8) (the same weights in 142 shards). The very-long-context recipe uses [RadixArk/GLM-5.4-MXFP4-FP8](https://huggingface.co/RadixArk/GLM-5.4-MXFP4-FP8) instead (MXFP4 experts, FP8 attention, 413 GB). The engine is SGLang's launch image for GLM-5.4, pinned by digest.

## Recipes

| Recipe | Hardware | Use it for |
| --- | --- | --- |
| `fp8-sglang-nvidia-h200-tp8-dflash2` | 8 × H200 / H20 (141 GB) | **Low latency, the default choice**: TP8 with the [DFlash2](https://huggingface.co/Inferact/GLM-5.4-DFlash2) draft (8 tokens per round); fastest on real chat and code, up to 48 concurrent requests |
| `fp8-sglang-nvidia-h200-tp8-dflash2-c96` | Same | **Concurrency**: the recipe above with 96 requests at once instead of 48; more than that wait in line. Up to 48 requests its total output is 2%–9% lower; the KV pool holds about 420K tokens |
| `fp8-sglang-nvidia-h200-tp8-cp8-dflash2` | Same | **Long prompts** (documents, RAG, agents): the eight GPUs share a prompt's tokens during prefill, so the first token arrives 1.8–2.5 times sooner; 5%–10% slower than the default recipe on short chat; the KV pool holds about 290K tokens |
| `mxfp4-sglang-nvidia-h200-tp8-cp8-dflash2` | Same | **Very long context**: the long-prompt recipe with 4-bit experts; the KV pool holds about 900K tokens, and older KV moves to host memory, so asking about the same documents again is fast. Prefill is about 40% slower than in the long-prompt recipe; up to 96 concurrent requests |
| `fp8-sglang-nvidia-h200-tp8-mtp` | Same | Low latency with the model's own MTP head (3 steps), no draft weights; steadier than DFlash2 on text that is hard to predict |
| `fp8-sglang-nvidia-h200-dp8-ep8` | Same | Throughput: DP8 + EP8 + DeepEP with 5 MTP steps, up to 160 concurrent requests without waiting, and the highest total output with close to a hundred long prompts at once; each GPU keeps its own KV cache, so one request can hold about 114K tokens |

The KV pool holds about 500K tokens in the DFlash2 and MTP recipes, about 420K in the concurrency recipe, about 290K in the long-prompt recipe and about 900K in the very-long-context recipe. That, not 1M, is the limit of a single request.

## What the template does for you

- **Opens the small-batch kernels to Hopper.** SGLang limits an FP8 projection kernel written for small decode batches to Blackwell, although H200 has every instruction it uses, and does not match the sparse decode attention's split to the head count of an 8-GPU rank. The start script changes both: with MTP, single-stream long output goes from 189 to 207 tok/s and short questions from 220 to 240 tok/s (same prompts). If the source does not match, the script exits with an error instead of running half patched.
- **Makes DFlash2 run on eight GPUs.** The draft has 12 KV heads, which eight GPUs cannot share evenly, so SGLang refuses to start. The script stores each head twice, for 24, which computes the same result, and passes the draft the last-layer feature SGLang leaves out.
- **Splits prefill and decode differently in the long-prompt recipe.** Prefill divides the tokens among the eight GPUs, while decode still divides the attention heads. SGLang supports the combination but does not enable it for GLM-5.4; the start script does, and keeps the small-batch kernels working on the split weights. In return every GPU stores the whole attention weights, which shrinks the KV pool.
- **Loads the 4-bit checkpoint on H200.** SGLang reads its per-layer precision lists only on PPU. The start script applies them on CUDA and splits the FP8 attention weights correctly for decode. The experts run on the Marlin kernels: FlashInfer's MXFP4 kernels for H200 make long answers of this model repeat themselves.
- **Keeps prefill chunks at 8192.** A larger chunk falls outside the captured graphs: at 32768, 16 concurrent 1K prompts run the DFlash2 recipe out of memory and the engine exits, and a single 32K prompt does the same to the long-prompt recipe.

## Measured on 8 × H200 (2026-12-23)

8 × H200 SXM (all-to-all NVLink, 2 × Xeon Platinum 8568Y+, 3 TB of memory), running the template's arguments directly on the machine. Real text is a mix of Chinese and English chat, code and reasoning that ends naturally; per-user speed excludes the first token.

**Real text, total output (tok/s)**

| Recipe | 1 | 4 | 16 | 32 | 48 | 96 | 160 |
| --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| DFlash2 | **255** (302/user) | **492** | **831** | **1,141** | **1,359** | — | — |
| MTP | 213 (235/user) | 415 | 723 | 1,076 | 1,207 | — | — |
| DP8 throughput | — | — | — | 710 | — | 1,531 | **1,972** |

**Single-user speed (tok/s)**

| Load | DFlash2 | MTP |
| --- | ---: | ---: |
| Short questions | **314** | 240 |
| Long output, 1,200 tokens, temperature 0 | 205 | 207 |
| Long output, 1,200 tokens, temperature 1 | 194 | 190 |
| Random tokens, 1K in / 256 out | 149 | **168** |

**Random tokens, 1K in / 256 out, total output (tok/s)**

| Recipe | 16 | 32 | 48 | 96 | 160 |
| --- | ---: | ---: | ---: | ---: | ---: |
| DFlash2 | 516 | 646 | 705 | — | — |
| MTP | 590 | 752 | **818** | — | — |
| DP8 throughput | — | 583 | — | 931 | **1,148** |

**Against the low-latency recipe in SGLang's cookbook (2026-12-24)**

Same machine, weights and requests. With the cookbook's arguments unchanged, one 32K prompt runs the engine out of memory, so its prefill chunk is also set to 8192 here. Random tokens use SGLang's own benchmark tool; real text sends 12 requests per stream.

| Load | Cookbook low latency | DFlash2 | Long prompts |
| --- | ---: | ---: | ---: |
| First token, 4K prompt | 0.49 s | 0.49 s | **0.27 s** |
| First token, 32K prompt | 3.92 s | 3.86 s | **1.75 s** |
| First token, 128K prompt | 17.6 s | 17.4 s | **7.0 s** |
| Prefill throughput, 16 × 8K | 9,052 tok/s | 9,118 tok/s | **20,233 tok/s** |
| Output, 8K in / 512 out, 32 streams | 415 tok/s | 420 tok/s | **694 tok/s** |
| Output, 1K in / 256 out, 48 streams | 893 tok/s | 935 tok/s | **1,310 tok/s** |
| Output, real text, 1 stream | 185 tok/s | **269 tok/s** | 247 tok/s |
| Output, real text, 16 streams | 842 tok/s | **1,025 tok/s** | 926 tok/s |
| Output, real text, 48 streams | 1,352 tok/s | **1,597 tok/s** | 1,510 tok/s |

Time to first token on real text with 48 streams: 0.25 s for the cookbook recipe, 0.43 s for DFlash2 and 0.51 s for long prompts.

**Very long context against long prompts (2026-12-24)**

| Load | Long prompts (FP8) | Very long context (MXFP4) |
| --- | ---: | ---: |
| KV pool | about 290K tokens | **about 900K tokens** |
| First token, 32K / 128K prompt | **1.75 / 7.0 s** | 2.82 / 11.2 s |
| Prefill throughput, 16 × 8K | **20,233 tok/s** | 12,255 tok/s |
| Output, 8K in / 512 out, 32 streams | **694 tok/s** | 532 tok/s |
| Output, real text, 48 streams | **1,510 tok/s** | 1,245 tok/s |

KV offload: nine documents of 120K tokens, more than the GPU pool holds, each asked about twice. The second question gets its first token in 1.0 s; without offload it takes 9.6 s, the same as the first. Host memory keeps up to twice the GPU pool, about 1.8M tokens in about 820 GB of host memory in total, or 80% of the free host memory if that is less. A single request still has to fit in the GPU pool: one of 875K tokens was answered correctly, with its first token after 84 s, and 2.6 s when asked again.

**Against the throughput recipe in SGLang's cookbook (2026-12-24)**

| Load | Cookbook throughput | Concurrency | DP8 throughput |
| --- | ---: | ---: | ---: |
| Output, real text, 96 streams | 1,581 tok/s | **2,132 tok/s** | 1,553 tok/s |
| Output, real text, 160 streams | 1,831 tok/s | **2,355 tok/s** | 1,848 tok/s |
| First token, real text, 96 / 160 streams | 0.51 / **0.78 s** | **0.45** / 7.3 s | 0.52 / 1.1 s |
| Output, 1K in / 256 out, 160 streams | **1,606 tok/s** | 1,228 tok/s | — |
| Output, 8K in / 512 out, 96 streams | **669 tok/s** | 437 tok/s | — |

At 160 streams 64 requests wait in line with the concurrency recipe, which delays the first token. The DP8 recipe has the cookbook's arguments and performs the same; choose it when prompts are long and concurrency is high.

These two comparisons use a different tool and request count from the measurement tables before them, so do not compare numbers across them.

- What speculative decoding gains depends on the text. DFlash2 leads by 31% on short questions and by 6%–20% on mixed text, ties with MTP on long output, and is about 11%–14% slower on random tokens. Two runs of one configuration differ by about 4% on long output at temperature 1.
- Time to first token (DFlash2 and MTP, one request, random input): 1K 0.15 s, 4K 0.48 s, 32K 4.0 s, 128K 17.5 s.
- 48 concurrent 8K prompts: every request succeeds on the DFlash2, MTP and DP8 recipes, at 8,400–12,600 tok/s in total.
- Accuracy: on the first 300 GSM8K questions DFlash2 answers 295 correctly, MTP 296, the long-prompt recipe 296 and the very-long-context recipe 296. Chat, thinking and tool calls work.
- Image input: digits, coloured shapes, chart values and UI screenshots were all read correctly. The exception is an image that is one flat colour with nothing in it, whose colour the model often gets wrong. If you need such images, add `--disable-custom-all-reduce` to the deployment arguments: every one was then correct, at the cost of single-stream long output falling from 205 to 160 tok/s and 48-stream real text from 1,359 to 1,317 tok/s.

## Deploying

- The first start compiles kernels, so the start timeout is 90 minutes. The result stays in the node's `jit-cache` directory, and later starts take about 4–6 minutes when the engine runs directly with the weights on local NVMe.
- The tables above come from running the engine directly. A node without Docker, where the platform runs the container in user space (most rented container instances), also works but is slower: about 20–25 minutes for the first start, and about 155 tok/s on single-stream long output, the same level as with SGLang's custom all-reduce turned off.
- The weights are 757 GB, plus 3.8 GB for the DFlash2 draft; the MXFP4 weights are 413 GB. All of them are on both Hugging Face and ModelScope.

## T-Head PPU-ZW810E Recipes and Benchmarks (2026-12-24)

The three W4A8 PPU-ZW810E recipes use the shared **365 GiB** per-channel INT4/INT8 checkpoint [`gpuworks/GLM-5.4-Channel-INT4-w4a8`](https://modelscope.cn/models/gpuworks/GLM-5.4-Channel-INT4-w4a8) (49.8% smaller than the 726.69 GiB MXFP8 checkpoint and shared directly with the Hygon BW1000 recipes so multi-vendor clusters cache a single copy); the full-8-bit `int8-sglang-ppu-810e-tp16-dflash2` recipe loads the official upstream MXFP8 checkpoint (`ZhipuAI/GLM-5.4` / `zai-org/GLM-5.4`, 726.69 GiB). The bundled `glm54-ppu-sm80.tar.gz` runtime adapter supports both checkpoints automatically: it pre-filters non-local EP experts in both single- and multi-threaded safetensors loaders before `safe_open.get_tensor()`, unpacks `compressed-tensors` INT4 routed experts bit-exactly via `uint8 ^ 0x88` (or converts MXFP8 experts on GPU at load time), dequantizes dense/attention/DSA/shared-expert layers to BF16 (`acblas` Tensor Cores), and enables `Inferact/GLM-5.4-DFlash2` compatibility (Speculators config normalization, bit-exact 12→48 GQA KV-head expansion, and LoopLM layer-106 capture).

| Recipe | Hardware | Precision & Speculative | KV Pool | Best For |
| --- | --- | --- | ---: | --- |
| `w4a8-sglang-ppu-810e-tp8-dflash2` | **8 × PPU-ZW810E (96 GB)** | 365 GiB W4A8 + BF16 Dense + DFlash2 | 250K | **8-card single-node low-latency coding/reasoning** |
| `w4a8-sglang-ppu-810e-tp16-dflash2` | **16 × PPU-ZW810E (96 GB)** | 365 GiB W4A8 + BF16 Dense + DFlash2 | 506K | **16-card low-latency + 256K–500K long context** |
| `int8-sglang-ppu-810e-tp16-dflash2` | **16 × PPU-ZW810E (96 GB)** | 727 GiB MXFP8 → Load-time INT8 MegaMoE + DFlash2 | 200K | **Full 8-bit MoE precision + low latency** |
| `w4a8-sglang-ppu-810e-dep16` | **16 × PPU-ZW810E (96 GB)** | 365 GiB W4A8 + BF16 Dense + built-in MTP (3 steps) | ~4.2M | **High-concurrency serving (up to C=224) and concurrent cold prefill** |

- **Verified directly on the shared 365 GiB `gpuworks/GLM-5.4-Channel-INT4-w4a8` checkpoint (8 × PPU-ZW810E, `tp8-dflash2`, `temperature=0`, thinking enabled)**: `55.40 + 0.75 GB/card` loaded (`245–274 s` over NFS), **250,240-token** BF16 KV pool, **122.1 tok/s** math reasoning (`63.6 tok/s` C++, `60.2 tok/s` Python, `50.6 tok/s` Chinese essay, **74.14 tok/s** 4-scene thinking mean, `spec_accept_length=5.175`), **20/20 (100%)** GSM8K/math accuracy, **2/2** parallel tool calling, multimodal vision PASS, and 32K cold prefill **2,069.9 tok/s** (`13.85 s` → `0.58 s` warm prefix cache, **23.7×** speedup).

**Full 4-recipe matrix measured on PPU-ZW810E** (image `swr.cn-southwest-2.myhuaweicloud.com/gpuworks/gpuworks-runner:hggc13.3-sglang1.0.0-r1`, `temperature=0`, local NVMe MXFP8 baseline):

| Recipe | GPUs | Weight VRAM / Card | Load Time | Single-Stream Mean (4 tasks, 1024 tok) | Coding Decode / Peak | Concurrency Throughput | Math Eval (30 Qs) |
| --- | ---: | ---: | ---: | ---: | ---: | --- | ---: |
| `tp8-dflash2` | 8 | 55.43 + 0.75 GB | 126.1 s | **100.13 tok/s** | 129.03 / 152.93 tok/s | C=8: **334.18 tok/s** (peak 403.6) | 29/30 (96.67%) |
| `tp16-dflash2` | 16 | 32.11 + 0.73 GB | **105.7 s** | **97.90 tok/s** | **130.92 / 162.74 tok/s** | C=8: 293.89 tok/s (peak 361.7) | **30/30 (100.00%)** |
| `int8-tp16-dflash2` | 16 | 52.82 + 0.73 GB | 123.6 s | 84.50 tok/s | 117.93 / 133.77 tok/s | C=16: 228.43 tok/s (peak 411.2) | 29/30 (96.67%) |
| `dep16` | 16 | 58.72 GB | 108.5 s | — | — | **C=160: 1,673.4 tok/s**; **C=224: 2,162.1 tok/s** (12.3/user, TTFT 1.97 s) | — |

- **Speculative decoding comparison (16 × PPU-ZW810E W4A8 + DeepEP)**: no spec `24.30 tok/s` → built-in MTP EAGLE `45.48 tok/s` (`accept_len 1.88–2.40`, `1.87×`) → **DFlash2 `97.90 tok/s`** (`accept_len 3.65–7.30`, `4.03×`).
- **High-concurrency & concurrent cold prefill (`dep16` + 3-step MTP, `gpuworks-agent bench`)**:
  - Real-text concurrency (`max_tokens=512`, `0` errors): C=32 `626.2` (21.7/u) → C=64 `969.6` (16.8/u) → C=96 `1,169.0` (15.4/u) → C=128 `1,447.5` (14.0/u) → C=160 `1,673.4` (12.7/u) → **C=224 `2,162.1 tok/s`** (12.3/u, `2,412.8 tok/s` total).
  - Random `1K/256` sweep: C=64 `2,187` → C=96 `3,006` → C=128 `3,464` → **C=160 `3,675 tok/s` total** (`705.3 tok/s` output, 240/240 ok).
  - Concurrent cold prefill (random uncached 8K prompts): `8192/16` hits `6,258 tok/s` at C=16, **`7,478 tok/s` at C=32**, `7,432 tok/s` at C=48; mixed `8192/128` burst at C=48 (96/96 ok) hits **`5,012 tok/s`** total (TTFT P50 `17.07 s`).
  - 8-GPU `tp8-dflash2` reaches **`2,718 tok/s`** single-stream 128K cold prefill (4K TTFT `2.13 s`, 32K TTFT `16.28 s`), saturating concurrent `8192/16` prefill at `2,088 tok/s`.
- **Long-context NIAH and Radix Prefix Cache**: 8-GPU passes 32K/64K/128K (`11.9×–26.0×` warm prefix speedup); 16-GPU passes 32K–256K (`209.5K` tokens, warm TTFT drops from `132.2s` to `2.87s`, `46.0×`).
- **First start**: cold container JIT compilation of DeepGEMM / FlashInfer kernels takes ~18–22 minutes and persists in `jit-cache` / `ppu-rtccache`; subsequent restarts take ~4.5–5.5 minutes on local NVMe.

## Hygon BW1000 Recipes and Benchmarks (2026-12-24)

The two Hygon BW1000 recipes target a single **8 × Hygon BW1000 (`gfx936`, 64 GiB HBM2e/card, full-mesh HSW)** node using the public per-channel INT4/INT8 checkpoint [`gpuworks/GLM-5.4-Channel-INT4-w4a8`](https://modelscope.cn/models/gpuworks/GLM-5.4-Channel-INT4-w4a8) (365 GiB, 48.61 GB/card loaded under TP8+EP8) on `gpuworks/gpuworks-runner:dtk26.04-sglang0.5.23-r5` (publicly pullable from Docker Hub, quay.io, and Huawei SWR). The bundled `glm54-bw1000.tar.gz` runtime patch archive installs LoopLM support, in-place 3D MRoPE MLA strides, Split-K sparse MLA decode, small-M fused-scale INT8 linear GEMM, pre-tuned BW1000 HIPC W4A8 MoE kernels, and fused standard MoE dispatch; the DFlash2 recipe also expands `Inferact/GLM-5.4-DFlash2` bit-exactly from 12 to 24 KV heads for TP=8 at startup.

| Recipe | Hardware | Speculative Decoding | Default KV Pool | Best For |
| --- | --- | --- | ---: | --- |
| `w4a8-sglang-hygon-bw-tp8-dflash2` | **8 × BW1000 (64 GiB)** | Bidirectional DFlash2 (block=8) | **50,112** | **Lowest single-stream and C=1–8 latency** (up to 82.5 tok/s peak) |
| `w4a8-sglang-hygon-bw-tp8-mtp` | **8 × BW1000 (64 GiB)** | Built-in MTP `NEXTN` (3 steps, draft=4) | **52,288** | **High-concurrency throughput (C=16–32)** with no external draft weights (733.1 tok/s at C=32) |

**Measured on 8 × Hygon BW1000 with real weights** (driver `6.3.31-V1.5.3.beta`, DTK 26.04.1, `temperature=0`):

| Recipe | Single GSM8K Avg / Peak | Single Math / Code 512t | C=4 | C=8 | C=16 | C=32 |
| --- | ---: | ---: | ---: | ---: | ---: | ---: |
| `w4a8-sglang-hygon-bw-tp8-dflash2` | **70.7 / 82.5 tok/s** | **67.4 / 63.3 tok/s** | **172.4** (43.1/req) | **290.2** (36.3/req) | 429.8 (26.9/req) | 631.0 (19.7/req) |
| `w4a8-sglang-hygon-bw-tp8-mtp` | 60.4 / 67.6 tok/s | 59.5 / 58.7 tok/s | 117.5 (29.4/req) | 280.6 (35.1/req) | **439.6** (27.5/req) | **733.1** (22.9/req) |

- **Cold prefill and prefix cache**: under `--mem-fraction-static 0.90 --chunked-prefill-size 4096` with the bundled prefill hot-expert M-cap (`<= 1024`, keeping 50,112 / 52,288 KV pool and 4.48–5.37 GB post-graph headroom with zero GTT spill), single-stream zero-cache prefill reaches **2,558 / 2,501 tok/s** at 16K / 32K (**3,218 tok/s** on 44K NIAH, 48K/44.9K NIAH in **18.94 s**), and concurrent cold prefill reaches **2,960–3,000 tok/s** at `4K×8` and **2,797–2,911 tok/s** at `8K×4` with zero OOM or errors (at `0.84`: single-stream 4K / 8K / 16K **2,409 / 2,794 / 2,945 tok/s**, concurrent `1K×16` **3,479.3 tok/s**, `2K×8` **3,251.3 tok/s**, `4K×8` **3,202.2 tok/s**, `8K×4` **3,166.2 tok/s**); 16K Radix hot prefix cache achieves a **99.78%** hit rate and lowers TTFT from **5,280.1 ms to 540.7 ms (9.8× speedup)**.
- **Optional Host DRAM L2 KV cache (250K+ tiered pool)**: the bundled patch includes the sparse `DSAIndexerPoolHost` layer mapping fix. On a 512 GiB host (251.8 GiB DRM GTT cap), adding `--enable-hierarchical-cache --hicache-ratio 4.0 --hicache-write-policy write_through` attaches a **200,512-token** Host DRAM L2 pool on top of the **50,112-token** HBM L1 pool (**250,624 tokens total**); re-querying three distinct 24K–25K documents after full HBM eviction cuts TTFT from **10.96–12.76 s** to **0.62–0.95 s (13.4×–18.4× speedup, 99.8% hit, 3/3 recall)** at ~2 min extra startup GTT pinning and ~3.5% decode overhead (`write_through` outperforms `write_back` on eviction latency).
- **Lossless accuracy and multimodal vision verification**: 20/20 (100%) on GSM8K + competition math, 6/6 cold NIAH 4K/8K/16K/32K/44K/48K recall (0 OOM on both 50.1K DFlash2 and 52.3K MTP pools), 3/3 parallel tool calling and synthesis (`glm47`), 3/3 executable Python coding assertions (`MergeIntervals`, `Dijkstra`, `LRUCache`), and **4/4 multimodal image understanding** (digits, colored shapes, bar chart, and solid color, with native custom all-reduce enabled).

## Ascend 910B Recipes and Benchmarks (2026-12-24)

The four Ascend 910B recipes target a single **8 × Ascend 910B (Atlas A2, 64 GiB HBM2e/card, full-mesh HCCS, aarch64)** node using the public Ascend ModelSlim **MSE-W4A8** checkpoint [`gpuworks/GLM-5.4-w4a8-Ascend`](https://www.modelscope.cn/models/gpuworks/GLM-5.4-w4a8-Ascend) (400.56 GB, 48.35 GiB/card under `TP8 + EP8`) on the built-in runner image `swr.cn-southwest-2.myhuaweicloud.com/gpuworks/gpuworks-runner:cann9.3-910b-vllm0.35.0.dev1-r1` (publicly pullable via Huawei SWR and `quay.io`, registered with `kv_offload.memory_tier: supported` per ADR 0098). Before startup, the bundled `runtime-910b-dflash2.tar.gz` asset verifies target source SHA-256 hashes and applies nine Ascend 910B optimizations (GLM-5.4 DFlash2 hidden-state capture and KV cache layout, native Host DRAM `AscendOffloadingConnector` whitelist and per-layer block sizing fix, fused Ascend Triton local-expert top-k masking, a 48-core SRAM-hoisted Triton 2-tap grouped convolution kernel, and FULL ACLGraph redundant draft metadata elimination). For the primary DFlash2 profile, `pre_start_script` performs a bit-exact `12 → 24` KV-head expansion (`repeat_interleave(2)`) into `/tmp/glm-5.4-dflash2-tp8` to shard the 5-layer draft across all 8 NPUs (`draft_tensor_parallel_size=8`).

| Recipe | Hardware | Speculative Decoding | Weights / KV Pool | Best For |
| --- | --- | --- | ---: | --- |
| `w4a8-vllm-ascend-910b-tp8-dflash2` | **8 × 910B (64 GiB)** | DFlash2 block diffusion (`K=7`, `draft_tp=8` 12→24 KV heads) | 48.57–49.42 GiB / **101.5K HBM L1 + 215.1K Host DRAM L2 (316.7K total)** | **Recommended · Lowest latency & 96K context + multi-document KV Offload** (up to 104.6 tok/s BS=1, 1,429 tok/s total at BS=64) |
| `w4a8-vllm-ascend-910b-tp8-dcp8-dflash2` | **8 × 910B (64 GiB)** | DFlash2 (`K=7`) + **8-way DCP** (`DCP=8`) | 49.44 GiB / **241.5K pure HBM** (`1.84×` 128K) | **Single/dual 128K ultra-long-context** (16K–120K NIAH 5/5 PASS) |
| `w4a8-vllm-ascend-910b-tp8-mtp` | **8 × 910B (64 GiB)** | Built-in NextN MTP (`K=3`, no extra draft download) | 49.15 GiB / **92.2K** | **High concurrency without extra draft download** (420.7 tok/s output / 1,589 tok/s total at BS=32) |
| `w4a8-vllm-ascend-910b-tp8` | **8 × 910B (64 GiB)** | None | 48.35 GiB / **107.9K** | **Deterministic no-spec serving** (64K context) |

**Measured on 8 × Ascend 910B2 with real W4A8 weights** (64 GiB HCCS, CANN `9.3.0.P257`, `HCCL_BUFFSIZE=256`, `temperature=0`):

| Recipe | BS=1 Math / QA / Code (1024 tok) | BS=8 (Stream / Agg Out) | BS=16 (Stream / Agg Out) | BS=32 (Stream / Agg Out) | BS=64 (Stream / Agg Out) | Long Cold / Warm Prefill |
| --- | ---: | ---: | ---: | ---: | ---: | ---: |
| `w4a8-vllm-ascend-910b-tp8-dflash2` (`TP8`) | **104.6 / 60.4 / 67.5 tok/s** | **36.1 / 216.6** | **27.2 / 299.2** | **17.2 / 375.8** (`1,428` tot) | **14.6 / 375.9** (`1,429` tot) | 94K: 1,705 tok/s / **1.07 s (48.8×)** |
| `w4a8-vllm-ascend-910b-tp8-dcp8-dflash2` | 76.6 / 48.5 / 36.7 tok/s | 17.0 / 135.8 | 11.3 / 180.3 | 9.4 / 299.9 | 2.8 / 180.2 | 120K: 1,691 tok/s (67.1 s) |
| `w4a8-vllm-ascend-910b-tp8-mtp` | 69.3 / 55.2 / 60.1 tok/s | — | 25.4 / 313.0 | **17.4 / 420.7** (`1,589` tot) | — | 32K: ~2,020 tok/s |
| `w4a8-vllm-ascend-910b-tp8` | 24.2 / 24.3 / 24.4 tok/s | — | 14.6 / 202.4 | 10.8 / 287.5 | 10.1 / 288.9 | 32K: 2,022 tok/s / **801 ms (19.6×)** |

- **2× pure HBM KV expansion + faster decode via `DFlash2-TP8`**: sharding the 3.7 GB DFlash2 draft across all 8 NPUs (12→24 KV heads, 3 KV heads/card) cuts ACLGraph memory from `1.32 GiB / 38 s` down to `0.52 GiB / 12 s`, reduces draft KV by 4×, and combined with `--kv-cache-memory-bytes 8804682956` (`8.20 GiB`) + `--max-num-batched-tokens 2048` expands pure HBM KV from `52,043` to **`101,534` tokens (+95.1%, 96K single-request context)** while improving `BS=1` math to **104.6 tok/s**, Go coding by **+22.4%**, and `BS=32/64` aggregate output throughput by **+26.5% / +18.3%**.
- **One-click Host DRAM L2 KV Offload (`316.7K` hierarchical KV pool)**: fixing per-layer `KVCacheTensor` sizing in `AscendOffloadingConnector` unlocks `--kv-offloading-backend native --kv-offloading-size 128` (`16 GiB/card`, +5 s startup pinning), adding **`215,141` Host DRAM L2 tokens** on top of the `101,534` HBM L1 pool (`316,675` total, **6.08×** vs initial 52K). Injected three independent 46.9K documents (`140.6K > 101.5K` HBM L1) to force full HBM eviction; reloading from Host DRAM achieved **99.96% external prefix cache hit rate** (`140,544` tokens via batched NPU DMA), **2.66×–3.52× TTFT speedup** (`25.6 s → 7.28–9.60 s`), and **3/3 exact passcode recall**, with `97.8 tok/s` BS=1 math decode (`<3%` offload overhead).
- **Accuracy & parsers**: NIAH exact passkey recall **100%** across `4K–94K` (`DFlash2-TP8`, 88.7K cold 52.0 s / warm 1.07 s = **48.8×**) and `16K–120K` (`DCP=8`, 5/5 PASS); `16K×4` concurrent long-context and `BS=64` stress 0 OOM; bilingual math reasoning **12/12 (100%)**; `--reasoning-parser glm47` and `--tool-call-parser glm47` verified end-to-end.
- **Known limitations**: the Ascend 910B profiles run in text-only mode (`--language-model-only`) and require at least 450 GB free disk space; the primary DFlash2 profile pins 128 GiB of host RAM (`16 GiB/card`) for Host DRAM L2 KV offload (hosts with under 256 GiB system RAM can lower or remove `--kv-offloading-size`).
