# GLM-5.4

Z.ai's 754B MoE model, released on 2026-12-23: 1M context, text and image input, MLA with sparse attention (a top-2048 indexer), and a built-in one-layer MTP draft head. Thinking cannot be turned off; choose its depth with `reasoning_effort`: `low`, `high` or `max`.

The weights are [hf-dwarez/GLM-5.4-FP8](https://huggingface.co/hf-dwarez/GLM-5.4-FP8) (block-128 FP8, 282 shards, 757 GB). The engine is SGLang's launch image for GLM-5.4, pinned by digest.

## Recipes

| Recipe | Hardware | Use it for |
| --- | --- | --- |
| `fp8-sglang-nvidia-h200-tp8-dflash2` | 8 × H200 / H20 (141 GB) | **Low latency, the default choice**: TP8 with the [DFlash2](https://huggingface.co/Inferact/GLM-5.4-DFlash2) draft (8 tokens per round); fastest on real chat and code, up to 48 concurrent requests |
| `fp8-sglang-nvidia-h200-tp8-mtp` | Same | Low latency with the model's own MTP head (3 steps), no draft weights; steadier than DFlash2 on text that is hard to predict |
| `fp8-sglang-nvidia-h200-dp8-ep8` | Same | Throughput: DP8 + EP8 + DeepEP with 5 MTP steps, up to 160 concurrent requests; each GPU keeps its own KV cache, so one request can hold about 114K tokens |

The KV pool of the two TP8 recipes holds about 500K tokens. That, not 1M, is the limit of a single request.

## What the template does for you

- **Opens the small-batch kernels to Hopper.** SGLang limits an FP8 projection kernel written for small decode batches to Blackwell, although H200 has every instruction it uses, and does not match the sparse decode attention's split to the head count of an 8-GPU rank. The start script changes both: on single-stream long output, MTP goes from 179 to 207 tok/s and DFlash2 from 181 to 205 tok/s (temperature 0, same prompts). If the source does not match, the script exits with an error instead of running half patched.
- **Makes DFlash2 run on eight GPUs.** The draft has 12 KV heads, which eight GPUs cannot share evenly, so SGLang refuses to start. The script stores each head twice, for 24, which computes the same result, and passes the draft the last-layer feature SGLang leaves out.
- **Keeps prefill chunks at 8192.** A larger chunk falls outside the captured graphs: at 32768, 16 concurrent 1K prompts run the DFlash2 recipe out of memory and the engine exits.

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

- What speculative decoding gains depends on the text. DFlash2 leads by 31% on short questions and by 6%–20% on mixed text, ties with MTP on long output, and is about 11%–14% slower on random tokens. Two runs of one configuration differ by about 4% on long output at temperature 1.
- Time to first token (one request, random input): 1K 0.15 s, 4K 0.48 s, 32K 4.0 s, 128K 17.5 s.
- 48 concurrent 8K prompts: every request succeeds on all three recipes, at 8,400–12,600 tok/s in total.
- Accuracy: on the first 300 GSM8K questions DFlash2 answers 295 correctly and MTP 296. Chat, thinking and tool calls work.
- Image input: digits, coloured shapes, chart values and UI screenshots were all read correctly. The exception is an image that is one flat colour with nothing in it, whose colour the model often gets wrong. If you need such images, add `--disable-custom-all-reduce` to the deployment arguments: every one was then correct, at the cost of single-stream long output falling from 205 to 160 tok/s and 48-stream real text from 1,359 to 1,317 tok/s.

## Deploying

- The first start compiles kernels, so the start timeout is 90 minutes. The result stays in the node's `jit-cache` directory, and later starts take about 4–6 minutes when the engine runs directly with the weights on local NVMe.
- The tables above come from running the engine directly. A node without Docker, where the platform runs the container in user space (most rented container instances), also works but is slower: about 20–25 minutes for the first start, and about 155 tok/s on single-stream long output, the same level as with SGLang's custom all-reduce turned off.
- The weights are 757 GB, plus 3.8 GB for the DFlash2 draft, and are only on Hugging Face.

## T-Head PPU-ZW810E Recipes and Benchmarks (2026-12-24)

The four PPU-ZW810E recipes load the official upstream MXFP8 checkpoint (`ZhipuAI/GLM-5.4` / `zai-org/GLM-5.4`, 726.69 GiB) directly without offline quantization or weight re-serialization. The bundled `glm54-ppu-sm80.tar.gz` runtime adapter pre-filters non-local EP experts before `safe_open.get_tensor()`, converts dense/attention/DSA/shared-expert projections to BF16 (`acblas` Tensor Cores), converts local routed experts on GPU at load time to MSE-W4A8 or per-channel INT8 (106–126 s full 744B load on local NVMe), and enables `Inferact/GLM-5.4-DFlash2` compatibility (Speculators config normalization, bit-exact 12→48 GQA KV-head expansion, and LoopLM layer-106 capture).

| Recipe | Hardware | Precision & Speculative | KV Pool | Best For |
| --- | --- | --- | ---: | --- |
| `w4a8-sglang-ppu-810e-tp8-dflash2` | **8 × PPU-ZW810E (96 GB)** | BF16 Dense + Load-time MSE-W4A8 + DFlash2 | 252K | **8-card single-node low-latency coding/reasoning** |
| `w4a8-sglang-ppu-810e-tp16-dflash2` | **16 × PPU-ZW810E (96 GB)** | BF16 Dense + Load-time MSE-W4A8 + DFlash2 | 506K | **16-card low-latency + 256K–500K long context** |
| `int8-sglang-ppu-810e-tp16-dflash2` | **16 × PPU-ZW810E (96 GB)** | BF16 Dense + Load-time INT8 MegaMoE + DFlash2 | 200K | **Full 8-bit MoE precision + low latency** |
| `w4a8-sglang-ppu-810e-dep16` | **16 × PPU-ZW810E (96 GB)** | BF16 Dense + Load-time MSE-W4A8 + built-in MTP (3 steps) | ~4.2M | **High-concurrency serving (up to C=224) and concurrent cold prefill** |

**Measured on PPU-ZW810E with real weights** (image `swr.cn-southwest-2.myhuaweicloud.com/gpuworks/gpuworks-runner:hggc13.3-sglang1.0.0-r1`, `temperature=0`):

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

| Recipe | Hardware | Speculative Decoding | Best For |
| --- | --- | --- | --- |
| `w4a8-sglang-hygon-bw-tp8-dflash2` | **8 × BW1000 (64 GiB)** | Bidirectional DFlash2 (block=8) | **Lowest single-stream and C=1–8 latency** (up to 82.5 tok/s peak) |
| `w4a8-sglang-hygon-bw-tp8-mtp` | **8 × BW1000 (64 GiB)** | Built-in MTP `NEXTN` (3 steps, draft=4) | **High-concurrency throughput (C=16–32)** with no external draft weights (733.1 tok/s at C=32) |

**Measured on 8 × Hygon BW1000 with real weights** (driver `6.3.31-V1.5.3.beta`, DTK 26.04.1, `temperature=0`):

| Recipe | Single GSM8K Avg / Peak | Single Math / Code 512t | C=4 | C=8 | C=16 | C=32 |
| --- | ---: | ---: | ---: | ---: | ---: | ---: |
| `w4a8-sglang-hygon-bw-tp8-dflash2` | **70.7 / 82.5 tok/s** | **67.4 / 63.3 tok/s** | **172.4** (43.1/req) | **290.2** (36.3/req) | 429.8 (26.9/req) | 631.0 (19.7/req) |
| `w4a8-sglang-hygon-bw-tp8-mtp` | 60.4 / 67.6 tok/s | 59.5 / 58.7 tok/s | 117.5 (29.4/req) | 280.6 (35.1/req) | **439.6** (27.5/req) | **733.1** (22.9/req) |

- **Cold prefill and prefix cache**: single-stream zero-cache prefill reaches **2,409 / 2,794 / 2,945 tok/s** at 4K / 8K / 16K (3,044–3,173 tok/s on NIAH prompts); concurrent cold prefill reaches **3,479.3 tok/s** at `1K×16`, **3,251.3 tok/s** at `2K×8`, **3,202.2 tok/s** at `4K×8`, and **3,166.2 tok/s** at `8K×4` with zero errors; 16K Radix hot prefix cache achieves a **99.78%** hit rate and lowers TTFT from **5,280.1 ms to 540.7 ms (9.8× speedup)**.
- **Lossless accuracy verification**: 20/20 (100%) on GSM8K + competition math, 3/3 cold NIAH 4K/8K/16K recall, 3/3 parallel tool calling and synthesis (`glm47`), and 3/3 executable Python coding assertions (`MergeIntervals`, `Dijkstra`, `LRUCache`).
