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
