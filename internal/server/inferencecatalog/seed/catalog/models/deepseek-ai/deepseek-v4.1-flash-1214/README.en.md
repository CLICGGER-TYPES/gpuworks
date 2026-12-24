# DeepSeek-V4.1-Flash-1214

DeepSeek's 2026-12-12 update of V4.1-Flash. The weights have exactly the same structure as [DeepSeek-V4.1-Flash-1017](../deepseek-v4.1-flash-1017/README.en.md) (identical `config.json`): 748B parameters (552B backbone + 196B Engram), 1M context, text and image input, MIT license. Compared with 1017, 1214 mainly improves agentic coding and long-horizon tasks and uses parallel tool calls to cut tool round trips. DeepSeek recommends `temperature=1.0` and `top_p=1.0`.

The weights are the original mixed FP8/FP4 checkpoint, 48 shards, 510.3 GB. The Hugging Face (`8108c1f`) and ModelScope (`71adb74`) copies have the same sizes; the template lists both.

## Recipes

| Recipe | Hardware | Notes |
| --- | --- | --- |
| `fp4-vllm-nvidia-b300-tp2` | B300 × 2 | vLLM 0.34 (`cuda13.0-vllm0.34.0-r1`): TP2, Engram tables in host memory (`--engram-config {"cpu_offload":true}`), FP8 KV, 1M context, up to 256 concurrent sequences; about 141 GiB of weights per GPU, and the placement script declares 166 GiB per GPU |
| `fp4-sglang-nvidia-b200-tp4` | B200 / B300 / GB300 × 4 | SGLang `dev-dsv41` (image `gpuworks/gpuworks-runner:cuda13.0-sglang0.5.19.dsv41.1214.20260911-r1`): the upstream Blackwell low-latency command, EP4, DSpark speculative decoding (block 5), 1M context |
| `fp4-vllm-nvidia-h200-tp4-engram-host` | H200 / H20 (141 GB) × 4 | vLLM 0.34: TP4, Engram tables in host memory, 1M context; about 79 GiB of weights per GPU. An 8-GPU machine can run two replicas |
| `fp4-vllm-nvidia-h200-dp8-ep` | H100 / H800 / H200 / H20 × 8 | vLLM 0.34, **throughput**: DP8 + EP8 (data-parallel attention with a KV cache per GPU, experts sharded by expert parallelism); the two Engram tables (188.8 GiB) are kept once in `/dev/shm` and shared by the eight replicas (`shm_bytes` 224 GiB); about 46 GiB of weights per GPU, up to 128 concurrent sequences per GPU. On H200 the eight GPUs hold about 260 million tokens of KV |
| `fp4-vllm-nvidia-h200-tp8-dspark` | H200 / H20 (141 GB) × 8 | vLLM 0.34, **low latency**: TP8, Engram tables on the GPUs, DSpark speculative decoding (`--speculative-config {"method":"dspark"}`), about 72 GiB of weights per GPU; fastest single stream, use the DP8 recipe above 64 concurrent requests |
| `fp4-vllm-nvidia-a100-tp8-dspark` | A100 / A800 80 GB × 8 | vLLM 0.35 (`cuda13.2-vllm0.35.0-r1`), **low latency**: TP8, Engram tables in host memory, DSpark speculative decoding whose draft width falls from 5 to 1 as concurrency grows; about 44 GiB of weights per GPU, up to 256 concurrent sequences. Use it up to 256 concurrent requests |
| `fp4-vllm-nvidia-a100-dp8-ep` | A100 / A800 80 GB × 8 | vLLM 0.35, **throughput**: DP8 + EP8, one copy of the Engram tables in `/dev/shm` (`shm_bytes` 224 GiB), about 58 GiB of weights per GPU, memory share 0.95, about 76.7 million tokens of KV over the eight GPUs; for more than 256 concurrent requests where time to first token matters less |
| `fp4-sglang-nvidia-rtx-pro-6000-tp4-engram-host` | RTX PRO 6000 Blackwell (96 GB) × 4 | SGLang 1.0 nightly (`nightly-dev-20261214-42783e2d`, image `gpuworks/gpuworks-runner:cuda13.4-sglang1.0.0.dsv41.1214.20261214-r1`): EP4, Engram tables in host memory (`--engram-config {"placement":"cpu"}`), 128K context, up to 64 concurrent requests |
| `fp4-flare-nvidia-rtx-pro-6000-tp4` | RTX PRO 6000 Blackwell (96 GB) × 4, one node | NVIDIA Hyperflare 0.7.5 (`cuda13.2-flare0.7.5-r1`) + Local Inference Lab's signed 1214 `gb202` runtime core: TP4, 64 request slots, DSpark speculative decoding (up to 7 draft tokens), 1M context, text and images; Engram tables in host memory (the server uses about 260 GiB). About 747 tok/s for one coding request, 4,300 tok/s at 64, and 45,000 tok/s cold prefill; speed depends on GPU-to-GPU communication, see below |
| `vq-ds4-nvidia-gb10-single` | DGX Spark (GB10, 128 GB unified memory) × 1 | ds4-dfm-rs (`b9a630f0`, image `gpuworks/ds4-dfm-rs-dsv41:b9a630f0-r1`) with Baekpica's 1214 VQ GGUF: VQ-coded routed experts, Q4_K elsewhere, native MTP head, 113.6 GB resident; Engram tables read from NVMe; vision tower included for image input. Serves one sequence at a time. About 317.6 GB of weights from Hugging Face or ModelScope (`gpuworks/DeepSeek-V4.1-Flash-1214-VQ-GGUF`) |
| `vq-ds4-nvidia-gb10-single-relaxed` | DGX Spark (GB10) × 1 | Same, image `b9a630f0-r2` with `DS41_RELAX_P=0.05`: at temperature 0 a draft token the target gives probability ≥ 5% is accepted too. About 25% faster on code, HumanEval 1–2 points lower (lossy); requests with temperature > 0 are not affected |
| `fp8-pico-nvidia-gb10-tp4` | DGX Spark (GB10) × 4, one GPU per node, **RoCE switch** | Pico v2 spark-max Wave 12 engine (126 session slots, 640-row wide steps; outputs are bit-exact in this recipe) behind the front end of Mia's AI Lab 1214 recipe (1214 encoding, image input, Anthropic `/v1/messages`), 1M context; per-rank pre-converted weights, see below |
| `fp8-pico-nvidia-gb10-tp4-max-speed` | Same | Same engine and weights with Wave 12's max-speed profile: FP4/FP8 decode and prefill paths, OEA and a recalibrated gate; 1.4–1.6× the default recipe's throughput at high concurrency, outputs no longer bit-exact |
| `fp8-pico-nvidia-gb10-tp4-turbo` | Same | max-speed plus relaxed draft acceptance and MoE expert pruning on verify rows: about 1.6× at one stream, **lossy** (one-stream GSM8K 94.5%, default 99.0%) |
| `fp8-pico-nvidia-gb10-tp4-ring` | DGX Spark (GB10) × 4, **switchless ring** | The default recipe's engine and weights over a cabled ring (`--topology ring`); **not yet verified on hardware** |
| `exl3-tensorfold-nvidia-gb10-tp2` | DGX Spark (GB10) × 2, one GPU per node, RoCE | Mia's AI Lab 1214 two-node recipe (TensorFold `83b5b7f1` + 74 patches) on Mia-AiLab's EXL3 2.9 bpw weights with per-rank packed Engram tables, TP2, 1M context, 8 concurrent slots, image input, Anthropic `/v1/messages`; see below |
| `maya-xs-nvidia-rtx4090-48g` | RTX 4090 48G × 1 | Project Maya 1.2.19 (`cuda13.0-maya1.2.19-r4`) on the Maya-XS IQ1_S GGUF (about 1.6-bit experts, 283 GB with the DSpark drafter and vision tower): the experts that do not fit in VRAM are pinned in host RAM and the Engram tables are read from disk; DSpark, 4 conversations of 256K context each, image input; see below |
| `maya-xs-nvidia-rtx3090-x2` | RTX 3090 24G × 2 | Same engine and weights, layers split over both cards |
| `maya-xs-nvidia-rtx5090-32g` | RTX 5090 32G × 1 | Same engine and weights; VRAM holds only about 19% of the experts, so decode is much slower than on the 96G card; see below |
| `maya-xs-nvidia-rtx5090-96g` | RTX 5090 96G (modded) × 1 | Same engine and weights; about 79% of the experts fit in VRAM, single-stream decode about 150 tok/s; see below |
| `w4a8-sglang-hygon-k100ai-tp8-dspark` | Hygon K100 AI (gfx928, 64 GiB) × 8, single node | SGLang 0.5.18, TP8, W4A8, Engram host offload, DSPARK block size 4. 1M context, image input. |
| `w4a8-sglang-hygon-bw-dp8-dspark` | Hygon BW1000 (64 GiB) × 8, single node | SGLang 0.5.23 (`dtk26.04-sglang0.5.23-r4`): W4A8 weights (`gpuworks/DeepSeek-V4.1-Flash-1214-Channel-INT4-w4a8`), 189 GiB Engram host offload, DP8+EP8 DeepEP/DeepGEMM + DSPARK block 5, 4 zero-extra-VRAM fused Triton kernels + pure single-stream graph folding, Radix prefix cache; see measurements below |
| `w4a8-sglang-ppu-810e-tp8-dspark` | T-Head PPU-ZW810E (96 GB) × 8 | SGLang 0.5.23 (`hggc13.0-sglang0.5.23-r1`): loads the official FP8/FP4 weights directly, uses the bundled SM 8.0 asset to dequantize `[32,32]` MXFP8 dense layers to BF16, convert routed experts at load time via MSE-optimal per-channel clipping to INT4 W4A8 (PPU DeepGEMM INT8×INT4), and optimize small-batch `wo_a` projections, Engram in host memory, DSpark (block 5) + graph-overlap & sparse-indexer tuning (`--chunked-prefill-size 8192`), 256K context, ~16.23M KV tokens |
| `fp4-sglang-ppu-810e-tp8-1m` | T-Head PPU-ZW810E (96 GB) × 8 | Same image and official weights, keeps native MXFP4 W4A16 routed experts without speculative decoding, full 1M context, ~15.35M KV tokens |
| `fp8-sglang-ppu-m890p-dp8-dspark-1m` | ZW-M890P (144 GiB, ~126.7 GiB visible) × 8, single node | SGLang 0.5.23 (`hggc13.0-sglang0.5.23-r6`): official 1214 mixed FP8/FP4 weights, DP8 + EP8 + DP-LM-Head, W4A4 MXFP4 MegaMoE + FlashMLA Mega + DSPARK (block 5), 189.1 GiB Engram in host RAM, Track B load-time `channelwise` FP8 repacking (zero extra VRAM), v4.1 lossless pre-`lm_head` sync (`0/300` bad chars), DeepSelect 1M OOM row-chunking (`--mem-fraction-static 0.76`), PCCL `lo` bootstrap, and 7,200 s cold-start readiness budget. Verified on 8× ZW-M890P: `c=1` 196.9 tok/s, `c=64` 3,084.9, `c=256` 6,711.8 (peak 16,915), `209.5K` prefill 10.34 s (18.4K/card), `GSP c=2048` 24,641.5 tok/s, and 1M (1,027,066 tokens) 4/4 with 0 OOM. L2 HiCache is omitted by default so hosts with < 1 TiB RAM stay safe (optional on ≥ 1 TiB RAM hosts) |
| `fp8-sglang-ppu-m890p-tp8-cp8-dspark-1m` | ZW-M890P (144 GiB) × 8, single node (**TP8+CP8 variant not yet independently benchmarked**) | Same `r6` image and hardening stack as `dp8`, substituting TP8 + EP8 + CP8 (`interleave`) for DP8 to favor single-stream long-context TTFT |
| `w4a8-vllm-ascend-910b-dp8-dspark` | Ascend 910B (64 GiB) × 8, single node, ≥ 384 GiB host RAM | vLLM-Ascend `v0.34.0rc1` (`cann9.3-910b-vllm0.34.0rc1-r1`), **balanced / high concurrency**: DP8 + EP8 + DSPARK (K=5) with hybrid MoE routing, 189.42 GiB shared host INT8 Engram tables, 8.43M KV tokens; bundled hook automatically switches to 2 MiB-aligned SysV SHM on 4 KiB-page hosts when Docker `/dev/shm` lacks `huge=` so THP stays active |
| `w4a8-vllm-ascend-910b-tp8-dspark` | Ascend 910B (64 GiB) × 8, single node, ≥ 384 GiB host RAM | Same image and weights, **low latency**: TP8 + EP8 + DSPARK (K=5), 1M context, INT8 Engram sharded across TP8 in host RAM (~25.75 GiB per rank, no shared memory or shmem THP dependency); faster single-stream decode and cold prefill |

The recipes that keep Engram in host memory need at least ~200–256 GiB of free host memory (≥ 384 GiB recommended for 8× Hygon BW1000; PPU recipes also request 256 GiB `/dev/shm` and `memlock_unlimited`). The vLLM recipes use a CUDA 13 image and need host driver 580 or newer.

## Measurements (2026-12-14, platform benchmarks)

Container nodes (RunPod / Vast, no docker, udocker runtime), server and agent on the same node, benchmark load sent from the node straight to the instance, with the model's own tokenizer. Long inputs are single-stream with natural-length output; the conversation workload is the built-in OASST multi-turn set; the random workload is 4K random input with natural-length output. Each point ran the minimum request count the platform allows, so every number is a single observation. All requests succeeded (on RTX PRO 6000, requests above 128K exceed the recipe's context, see below).

**Long-input time to first token (single stream)**

| Recipe | 33.5K | 134K | 209.5K | TPOT |
| --- | ---: | ---: | ---: | ---: |
| B300 × 2 · vLLM 0.34 | 0.46 s | 1.87 s | **3.04 s** | 4.6 ms |
| B300 × 4 · SGLang + DSpark | 1.13 s | 4.62 s | 7.28 s | 3.1 ms |
| H200 × 4 · vLLM 0.34 | 0.93 s | 3.42 s | 5.57 s | 7.2 ms |
| RTX PRO 6000 × 4 · SGLang | 2.5 s | exceeds the 128K context | exceeds the 128K context | 10.4 ms |

**Multi-turn conversation (OASST) output throughput**

| Recipe | 1 stream | 16 streams | 64 streams | 64-stream TPOT P50 |
| --- | ---: | ---: | ---: | ---: |
| B300 × 2 · vLLM 0.34 | 210 tok/s | 1,571 tok/s | **3,360 tok/s** | 17.0 ms |
| B300 × 4 · SGLang + DSpark | **294 tok/s** | 1,570 tok/s | 2,889 tok/s | 19.8 ms |
| H200 × 4 · vLLM 0.34 | 137 tok/s | 1,174 tok/s | 2,756 tok/s | 20.7 ms |
| RTX PRO 6000 × 4 · SGLang (two PIX pairs) | 90 tok/s | 494 tok/s | 1,025 tok/s | 56.6 ms |

**4K random input, 64 streams**: total throughput 35,257 tok/s on B300 × 2 vLLM, 27,456 tok/s on B300 × 4 SGLang, 23,333 tok/s on H200 × 4 vLLM.

- KV capacity: 51.2M tokens on B300 × 2 vLLM (48.9 concurrent 1M requests); 47.7M on B300 × 4 SGLang; 13.6M on H200 × 4 vLLM.
- Start to ready: about 13 minutes for B300 × 4 SGLang, 17 minutes for B300 × 2 vLLM, 30 minutes for H200 × 4 vLLM (compilation is slower under udocker), 13 minutes for RTX PRO 6000. The vLLM recipes set `VLLM_ENGINE_READY_TIMEOUT_S` to 3600.
- Choosing: on Blackwell, two-GPU vLLM has the better prefill and high-concurrency throughput, and four-GPU SGLang with DSpark is fastest for a single stream. On Hopper, use vLLM.
- RTX PRO 6000 concurrent throughput depends on the GPU interconnect topology: the table comes from a machine whose four GPUs sit in pairs behind the same PCIe switch (`nvidia-smi topo -m` shows PIX). On machines where each GPU connects to the CPU directly (NODE) or across sockets (SYS), 16 streams reached only about 190–220 tok/s. Check the topology when choosing a machine.

## Measurements: 8 × H200 (2026-12-17)

Vast 8 × H200 SXM (all-to-all NVSwitch, 2 × Xeon Platinum 8568Y+, 2 TB memory). The same vLLM command the platform generates ran directly on the machine, and load came from `gpuworks-agent bench` (the platform's benchmark implementation): random input with `ignore_eos` fixed-length output, three times the concurrency in requests per point (twice for 1K/8K). The baseline is `fp4-vllm-nvidia-h200-tp4-engram-host` (4 GPUs) above, on the same machine and workload.

**1K input / 1K output: output throughput (tok/s) and per-user speed (tok/s/user)**

| Recipe | GPUs | 1 | 16 | 64 | 256 | 512 |
| --- | ---: | ---: | ---: | ---: | ---: | ---: |
| TP4 · Engram in host memory (baseline) | 4 | 134 (136/user) | 1,390 | 3,312 | 6,430 (TPOT 38.7 ms) | — |
| `fp4-vllm-nvidia-h200-tp8-dspark` | 8 | **318 (309/user, TPOT 3.2 ms)** | **1,628** | 3,039 | 3,258 | — |
| `fp4-vllm-nvidia-h200-dp8-ep` | 8 | — | 1,233 | **3,939** | **9,926** | **15,891 (TPOT 29.6 ms)** |

**Other lengths on the DP8 recipe**

| Workload | 16 | 64 | 256 |
| --- | ---: | ---: | ---: |
| 8K input / 1K output: output / total throughput | 1,110 / 10,224 | 3,256 / 29,999 | 6,615 / **60,940** |
| 1K input / 8K output: output throughput | 1,301 | 4,298 | **10,895** (TPOT 23.3 ms) |

- Long-input time to first token on the TP8 DSpark recipe (single stream): 32K 0.77 s, 128K 3.03 s, 200K 4.85 s; DSpark accepts 1.65 extra draft tokens per step on average.
- Keeping the Engram tables on the GPUs in the DP8 recipe (`{"cpu_offload":false,"embedding_across_dp":true}`) is less than 1% faster than one shared copy in host memory (16,030 against 15,891 at 512), so the recipe uses host memory: it frees about 24 GiB per GPU, and H100 / H800 (80 GB) fit by memory as well (measured on H200 only).
- 8-GPU TP without speculation scales badly with batch size (714 tok/s at 16): the single KV head is stored on every GPU and every layer all-reduces. Use DP8 for high concurrency and TP8 + DSpark for single users.
- DSpark is faster up to 64 concurrent requests; from 256 the draft verification costs compute (DP8 + DSpark reaches only 11,155 at 512).
- The MoE kernel stays at the default (humming): `--moe-backend marlin` is about 25% slower, the triton kernel does not support this model's activation, and `--all2all-backend deepep_low_latency` overflows its buffer at startup.
- The 8-GPU recipes need Docker nodes: on docker-less udocker nodes a single PRoot tracer handles the system calls of all eight ranks and startup takes well over an hour; `embedding_across_dp` also passes file descriptors between processes, which does not work under PRoot.

## Measurements: 8 × A100 (2026-12-22)

8 × A100-SXM4-80GB (all-to-all NVLink, 2 × EPYC 7532, 1.9 TB memory), running vLLM 0.35.0 directly, with the same load tool and workloads as the H200 section above and three times the concurrency in requests per point. The 1K/1K figures are medians of three passes for the low-latency recipe and two for the throughput recipe; the rest are single passes. A800 has not been measured.

**1K input / 1K output: output throughput (tok/s)**

| Recipe | 1 | 16 | 64 | 128 | 256 | 512 |
| --- | ---: | ---: | ---: | ---: | ---: | ---: |
| `fp4-vllm-nvidia-a100-tp8-dspark` | **232** | **1,339** | **2,273** | **3,199** | 4,250 | — |
| `fp4-vllm-nvidia-a100-dp8-ep` | — | 763 | 2,148 | — | **4,440** | **6,157** (TPOT 73.6 ms) |
| H200 TP8 DSpark (reference) | 318 | 1,628 | 3,039 | — | 3,258 | — |
| H200 DP8 EP (reference) | — | 1,233 | 3,939 | — | 9,926 | 15,891 |

**Time to first token, P50 (1K / 1K)**: low latency 125 ms at 1, 268 ms at 64, 747 ms at 256; throughput 2.0 s at 64, 3.7 s at 256, 4.0 s at 512.

**8K input / 1K output: output / total throughput (tok/s)**

| Recipe | 16 | 64 | 256 |
| --- | ---: | ---: | ---: |
| `fp4-vllm-nvidia-a100-tp8-dspark` | 1,058 / 9,750 | 1,422 / 13,099 | — |
| `fp4-vllm-nvidia-a100-dp8-ep` | 624 / 5,747 | 1,470 / 13,548 | 2,304 / 21,218 |
| H200 DP8 EP (reference) | 1,110 / 10,224 | 3,256 / 29,999 | 6,615 / 60,940 |

- Low-latency long input, single stream: first token in 1.42 s at 32K, 5.58 s at 128K, 8.81 s at 200K, about 1.8 times the H200 figures. OASST conversations: 282 tok/s/user at 1, 1,434 tok/s at 16.
- Single-stream speed follows draft acceptance: 183–233 tok/s over three passes, at the same step rate.
- The draft width follows concurrency: `[[1,4,5],[5,64,3],[65,128,2],[129,256,1]]`. A fixed 5 is about 10% slower at 64, a fixed 3 about 9% slower at 1. Drafting nothing above 128 gains only 4% throughput at 256 and moves the first token from 0.75 s to 2.0 s.
- Do not add `--disable-custom-all-reduce`: the A100 two-shot all-reduce kernels need it on. With a fixed width of 3, turning it off and compiling graphs for decode only took a single stream from 267 to 183 tok/s.
- A100 supports neither `--moe-backend humming` (it needs FP8 activations) nor DSpark adaptive verification; both fail at startup. Adding `--enable-expert-parallel` to TP8 is 8–13% slower.
- Engram tables on the GPUs take 67 GiB of weights per GPU and leave too little KV for a 1M context. A limit of 512 sequences in the low-latency recipe also starves KV, through the draft-verification buffers.
- Accuracy: all 1,319 GSM8K questions, 96.5% on the low-latency recipe and 96.6% on the throughput recipe.

## Features

- Thinking: SGLang does not think by default; send `chat_template_kwargs: {"thinking": true}` to turn it on, and the reasoning comes back in `reasoning_content`. vLLM thinks by default; `{"thinking": false}` turns it off, and the reasoning comes back in the `reasoning` field.
- Tool calls: both engines use the DeepSeek-V4.1 tool parser. "What's the weather in Beijing and Shanghai right now?" returns two parallel calls in one response, and the model summarizes both results after they are filled in.

## T-Head PPU-ZW810E measurements (2026-12-14)

Measured on 8 × PPU-ZW810E (96 GiB HBM3 each, single CPU socket ICN fabric, driver 1.6.1, official public `hggc13.0-sglang0.5.23-r1` runner) directly on the official `DeepSeek-V4.1-Flash-1214` checkpoint:

**Decode, concurrency, and hot-cache workloads**

| Workload | `fp4-sglang-ppu-810e-tp8-1m` (Native FP4, 1M) | `w4a8-sglang-ppu-810e-tp8-dspark` (Load-time W4A8 + DSpark) |
| --- | ---: | ---: |
| Cold single-stream coding (1024 out) | 61.3 tok/s (TPOT 16.3 ms) | **182.4–199.8 tok/s (peak 219.6, TPOT 5.01 ms)** |
| Single-stream coding (thinking on) | 61.3 tok/s (TPOT 16.3 ms) | **173.8 tok/s (TPOT 5.75 ms)** |
| Hot agent code edit (B=1 / B=8 / B=32) | — | **171.7 / 754.6 (TTFT 436 ms) / 1,542.8 tok/s (E2E 1,243.9 tok/s)** |
| Real-text C=16 / C=32 (512 out) | 381.4 / 600.3 tok/s | **801.9 / 1,092.5 tok/s** (TTFT 0.59 / 1.02 s) |
| Real-text C=64 (512 out) | — | **1,380–1,391 tok/s** (TTFT 1.42 s, TPOT 36.8 ms) |
| Built-in OASST1 multi-turn (C=1 / 16 / 32 / 64, natural EOS) | — | **103.6 / 419.6 / 615.3 / 822.9 tok/s** (peak 1,019.8, C=64 TPOT P50 61.9 ms, 427/427 OK) |
| Random 2048/512 · C=64 | 768.8 tok/s (3,196 total tok/s) | 731.0 tok/s (3,039 total tok/s) |
| Accuracy & feature verification | Thinking, 3-city parallel tools, `carrots.jpeg` pass | **GSM8K-20 20/20 (100%)**, **NIAH 12/12 (1K–256K)**, non-greedy `temp=1.0` 16/16, thinking, parallel tools, vision pass |

**Prefill and long-context workloads (`w4a8-sglang-ppu-810e-tp8-dspark`, 16.23M KV tokens, 0 OOM)**

| Long-context / Prefill workload | Measured |
| --- | ---: |
| 1K–256K cold prefill + NIAH (12/12 100% pass) | 8K **1.09 s (7,672 tok/s)**; 32K **3.80 s (8,827 tok/s)**; 64K **7.57 s (8,870 tok/s)** |
| 128K / 256K cold prefill & decode | 128K **16.04 s (8,413 tok/s, decode 160.1 tok/s)**; 256K **32.36 s (7,954 tok/s, cold decode 150.6 / hot decode 169.2 tok/s)** |
| Concurrent cold prefill (`8K×16` / `16K×8`) | **6,894 tok/s** / **8,377 tok/s** |
| 5×5 long-context × concurrency matrix (1K–128K × B=1–32, 25/25 pass) | 128K retention **95.4%–104.4%**; **128K B=32** stream agg **1,045.9 tok/s** (E2E **709.5 tok/s**, **99.9%** prefix cache hit) |
| `fp4-sglang-ppu-810e-tp8-1m` 29.6K / 98.7K TTFT | 7.72 s / **9.20 s (10,732 tok/s)** |

- Both PPU-ZW810E recipes set `--max-running-requests 64` to match `--cuda-graph-max-bs-decode 64`, avoiding eager-mode fallback under heavy concurrency.
- Both PPU-ZW810E recipes set `--dist-timeout` and `--watchdog-timeout` to `3600`, matching `start_timeout_sec`, so other ranks do not time out while rank 0 compiles DeepGEMM kernels during a cold start. Adjust both together with the startup limit.
- Place all 8 cards within a single CPU socket's ICN domain when deploying on 16-card hosts.

## Notes

- This template only lists recipes measured on the 1214 weights. The 1017 template's 8-GPU H200 SGLang, DeepInfer, pico, and Ascend 910C/A3 recipes depend on 1017-specific converted weights or have not been verified on 1214, so they are not copied here; the DGX Spark recipes use weights re-converted from 1214, see below.
- On docker-less udocker nodes, eight ranks loading weights at once are slowed down by PRoot's system-call overhead (8-GPU TP did not finish loading within 30 minutes), so on those nodes H200 uses the 4-GPU recipe; on standard Docker nodes use the DP8 (throughput) or TP8 DSpark (low latency) recipe for eight GPUs.
- vLLM 0.31 (`cuda12.9-vllm0.31.0-r2`) lacks the B300 (SM103) `cooperative_topk` kernel and fails on B300 with `no kernel image is available`; use the 0.34 image.

## Hygon K100 AI (8 cards, W4A8, 1M context)

Select `w4a8-sglang-hygon-k100ai-tp8-dspark` with image `dtk26.04-sglang0.5.18-r1` and weights `gpuworks/DeepSeek-V4.1-Flash-1214-Channel-INT4-w4a8` at revision `2b0b18fe1e5552b175925e17bfb13c477c9d1b4f`. The recipe accepts text and images. GPUWorks launches SGLang directly with prefix caching enabled. Attention and MoE both use TP8. The indexer uses LightOp FP4 paged scoring and small expert batches use Triton W4A8.

- Input and output share a limit of 1,048,576 tokens per request. The server has a shared pool of 1,114,112 tokens, with up to 8 running requests and 16 queued. Long requests may take turns. A full queue can return HTTP 503.
- The prefill chunk and per-batch prefill budget are both 8,192 tokens. The recipe sets `--prefill-decode-interval 160`, uses a DSPARK block size of 4 and captures decode graphs for batch sizes 1 through 8.
- The 0.87 static fraction gives about 55.7 GiB per 64 GiB card. Placement estimates 55 GiB at startup. Allow additional space for work buffers. The Engram tables use about 189 GiB of host RAM. The test machine had 409 GiB of RAM and a 256 GiB shared memory limit for the container.
- The ranks share Engram tables via HSA IPC. If container policy blocks `get_mempolicy`, the pre-start script verifies the allocator and prepares a compatible copy under `/opt/gpuworks/k100-engram-compat` inside the container. It uses the default memory policy and preserves the host security settings.

### K100 AI measurements (2026-12-20)

GPUWorks deployed a Docker container on one host with eight gfx928 cards, driver `6.3.30-V1.4.1a`, DTK 26.04.1 and SGLang 0.5.18. The client streamed directly from the engine's `/v1/chat/completions` endpoint. Each concurrency level had one warm-up and one measured batch. Each request used an independent random prompt of 100,000 tokens and generated exactly 200 tokens. TTFT includes queueing. TPOT is the time between the first and last output events divided by 199 for each request, averaged over the batch.

| Concurrent clients | Mean TTFT (s) | Mean TPOT (ms/token) | Max TPOT (ms/token) | Batch duration (s) |
| ---: | ---: | ---: | ---: | ---: |
| 1 | 55.909 | 21.420 | 21.420 | 60.173 |
| 2 | 86.550 | 14.360 | 14.838 | 117.161 |
| 3 | 116.338 | 16.370 | 17.823 | 176.635 |
| 4 | 145.906 | 16.803 | 18.520 | 236.398 |
| 8 | 262.746 | 15.683 | 16.840 | 469.228 |

The eight independent requests arrived together. Their first tokens arrived about 59 to 466 seconds later and the output streams did not overlap. A separate `/generate` test primed a 99,840-token prefix, then added a distinct 160-token suffix per request and generated 200 tokens each. All eight streams overlapped in each of three batches. Mean TTFT was 1.660 s, mean TPOT was 20.841 ms/token, and mean batch time was 6.292 s excluding the initial prefix fill.

With independent 384-token prompts and 200 output tokens, mean TPOT across three batches was 18.232 ms/token for four clients and 30.850 ms/token for eight. One batch at 8,192 input and 512 output tokens gave 21.955 and 27.927 ms/token for four and eight clients respectively.

Through the GPUWorks playground, 1,048,320 input tokens plus 200 output tokens completed successfully with a TTFT of about 1,083 s. A prompt of 1,048,577 tokens returned HTTP 400. Two requests submitted together directly to the engine, each with 1,048,320 input and 200 output tokens, completed in turn in about 36 minutes total. Peak sampled memory was 57,608 MiB on the busiest card out of 65,520 MiB. No OOM or container restart was observed. Follow-up text and image requests succeeded.

Profiling was off for all timings above. In an earlier isolated run, the profiling request stalled after writing eight traces. Use a separate replica for profiling.

## Hygon BW1000 (8 cards · W4A8 · Engram offload · DSPARK)

`w4a8-sglang-hygon-bw-dp8-dspark` targets single-node 8 × 64 GiB Hygon BW1000 (`gfx936`, full HSW interconnect, ≥ 384 GiB host RAM recommended) using the published W4A8 ModelScope weights `gpuworks/DeepSeek-V4.1-Flash-1214-Channel-INT4-w4a8` (492.60 GB / 458.77 GiB, with 189.13 GiB Engram tables offloaded to host RAM and 48.34 GiB backbone + 1.68 GiB DSPARK draft weights resident per card). Runner image `gpuworks/gpuworks-runner:dtk26.04-sglang0.5.23-r5` bundles zero-extra-VRAM Triton kernels (1-warp VL sqrtsoftplus MoE gate, non-power-of-2 `D=2304` fused SwiGLU-clamp + INT8 quant across all 43 shared-expert and draft MLP layers, unlimited-M 358–370 INT8 TOPS `wo_a` and tuned `lm_head`/`markov_head`, BF16 extra-KV fold, fused inverse RoPE + INT8 quant, and sparse MQA prefill chunk guard) together with a 48-SM DeepEP configuration and `--mem-fraction-static 0.87 --max-total-tokens 327680 --chunked-prefill-size 16384` (2.62M total HBM KV tokens, ~1.84 GiB free VRAM headroom per card).

Measured on 2026-12-15 (8 × Hygon BW1000 64 GiB, driver `6.3.31-V1.5.3.beta`, 503 GiB host RAM):

| Workload | Metric | Result |
| --- | --- | ---: |
| Single-stream chat / code / math / math-long (256 out) | Decode speed | **78.8 / 122.3 / 114.9 / 142.6 tok/s** |
| Agent code-edit hot steady-state (B=1 / B=8 / B=32) | Stream / aggregate throughput (E2E) | **184.5 / 1,189.5 / 3,750.1 tok/s** (B=32 E2E **2,924.3**) |
| 16 / 32 / 64 concurrent (256 out) | Aggregate output / TTFT P50 | **1,339.3 / 2,321.5 / 3,489.3 tok/s** (707–751 ms) |
| 32 / 64 concurrent sustained (512 out) | Aggregate output / per-user P50 / TTFT P99 | **2,529.9 / 3,546.8 tok/s** / 87.1 & 59.3 tok/s / 618 ms |
| Cold single-stream prefill (8K / 16K / 32K / 64K / 190K) | Prefill throughput | **4,352 / 4,602 / 4,768 / 4,800 / 4,364 tok/s** |
| Cold concurrent prefill (8K×8 / 8K×16 / 16K×8) | Aggregate prefill throughput | **23,645 / 26,114 / 25,118 tok/s** (0 errors) |

- Verification: GSM8K first 100 problems (32 concurrent, thinking enabled, greedy) completed with 0 errors and **98/100 (98.0%)** verified math accuracy; cold NIAH passed **100% from 4K up to 190K tokens** with 30K hot prefix cache hit at **99.52%** (TTFT 5,931 ms → **331.2 ms**, **17.9×**); parallel tool calling (3/3), executable Python generation (3/3), and reasoning parser (3/3) all passed.
- Runtime recommendation: standard Docker/containerd gives the fastest 8-rank cold weight load for the 458.8 GiB shards and 189.1 GiB Engram tables; unprivileged `runveil` is compatible with slightly longer load times due to PRoot syscall overhead.

## Ascend 910B (8 cards · W4A8 · Engram offload · DSPARK · 1M context)

Both single-node 8 × 64 GiB Ascend 910B (Atlas A2, full HCCS interconnect, ≥ 384 GiB host RAM recommended) recipes use the published Ascend W4A8 ModelScope weights `gpuworks/DeepSeek-V4.1-Flash-1214-w4a8-Ascend` (492.49 GiB / 528.81 GB, quantized with `msmodelslim` QuaRot + FlexAWQ-SSZ + FlexSmoothQuant), the built-in multi-arch runner image `swr.cn-southwest-2.myhuaweicloud.com/gpuworks/gpuworks-runner:cann9.3-910b-vllm0.34.0rc1-r1` (CANN `9.3.0`, vLLM `0.34.0`, publicly pullable from Huawei SWR and `quay.io`), and the reproducible `assets/dsv41-ascend-910b.tar.gz` runtime hook (`build/inference-templates/deepseek-v41-ascend-910b`). Two complementary profiles cover different latency and concurrency targets:

- **`w4a8-vllm-ascend-910b-dp8-dspark` (default balanced / high concurrency)**: runs DP8 + TP1 + EP8 + DSpark `K=5` with `--kv-cache-memory-bytes 4850000000`, `HCCL_BUFFSIZE=512`, `lmhead_tensor_parallel_size: 8`, `--no-swa-bounded-replay`, the fused Triton `ENGRAM_ROTATED_GATE` kernel, and phase-aware hybrid MoE routing, exposing 8.43M total HBM KV tokens across 8 DP ranks while sharing one ~189.42 GiB host-RAM copy of the INT8 Engram tables.
  - **4 KiB base pages and shmem THP note**: on 4 KiB-page Linux hosts, Docker's default `/dev/shm` tmpfs mount omits `huge=` and does not inherit `/sys/kernel/mm/transparent_hugepage/shmem_enabled=advise`. Without 2 MiB THP, the 206 GiB Engram tables fragment into ~54M 4 KiB pages that exhaust Ascend device-side `devmm` page tables during `aclrtHostRegisterV2` (`rc=207001`, kernel `dmesg`: `devmm_shm_send_info_to_dev ... ret=-12`). The bundled runtime hook automatically switches to 2 MiB-aligned SysV SHM on 4 KiB-page hosts whenever `/dev/shm` lacks `huge=` and host `shmem_enabled` is `advise`/`always`/`within_size` so THP stays active without host changes. If host `shmem_enabled` is `never`/`deny`, set `echo advise > /sys/kernel/mm/transparent_hugepage/shmem_enabled` (or `force`) on the host, or use `tp8-dspark` below.
- **`w4a8-vllm-ascend-910b-tp8-dspark` (low latency / fastest single-stream & cold prefill)**: runs TP8 + EP8 + DSpark `K=5` (`FULL_DECODE_ONLY` ACL Graph), `HCCL_BUFFSIZE=1024`, `enable_fused_mc2: 2`, and `enable_flashcomm1: true`. The INT8 Engram tables are sharded 8 ways across TP in host RAM (~25.75 GiB per rank) with no `dp_shared_memory` or shmem THP requirement. It delivers faster single-stream decode, low-concurrency Agent throughput, and single-stream cold prefill; use `dp8-dspark` above 64 concurrent requests.

Measured on 2026-12-15 (8 × Ascend 910B3 64 GiB, aarch64, CANN `9.3.0.P257`, vLLM `0.34.0`, vLLM-Ascend `v0.34.0rc1`):

| Workload | Metric | `tp8-dspark` (low latency) | `dp8-dspark` (balanced / high concurrency) |
| --- | --- | ---: | ---: |
| Single-stream chat / code / math_long | Decode speed | 60.3 / **109.5** / **105.9 tok/s** | **67.5** / 103.5 / 100.3 tok/s |
| C=1 / C=4 / C=16 (256 out) | Aggregate output | **91.9** / 341.6 / 1,010.1 tok/s | 84.8 / **348.3** / **1,388.1 tok/s** |
| C=32 / C=64 (512 out) | Aggregate output | 1,824.2 / 2,848.9 tok/s | **2,323.6 / 4,034.5 tok/s** |
| C=64 per-user P50 (512 out) | Per-user decode | 51.7 tok/s/user | **77.8 tok/s/user** |
| C=128 / C=192 / C=256 (512 out) | Aggregate output | — | **6,090.2 / 7,392.3 / 8,507.9 tok/s** |
| Agent code-edit hot steady-state (B=1 / B=8 / B=32 / B=64) | Stream / aggregate | **133.3 / 1,006** / 2,722 / — tok/s | 128.4 / 753 / **3,184 / 5,555 tok/s** |
| Cold single-stream prefill (32K / 64K) | Prefill throughput | **7,513 / 7,331 tok/s** | 4,560 / 4,472 tok/s (4K–285K: 4,177–4,655) |
| Cold concurrent prefill (4K×8 / 16K×8) | Aggregate prefill | 8,133 / 7,834 tok/s | **13,250 / 12,527 tok/s** (0 errors) |
| Prefix cache hot hit (30K / 43K) | Hit rate / TTFT | — | **99.96% → 538 ms (12.4×)** / **99.89% → 582 ms (16.3×)** |

- Verification (same weights and image on `dp8-dspark`): GSM8K first 100 problems (32 concurrent, thinking enabled, greedy) completed with 0 errors and **98/100 (98.0%)** audited math accuracy; cold NIAH passed **100% across 9 lengths from 4K to 285K tokens**; parallel tool calling (3/3), reasoning separation, executable Python generation (3/3), and native multimodal vision understanding all passed.

## DGX Spark single-node measurements (2026-12-15)

One DGX Spark (GB10, 128 GB unified memory, local NVMe) deployed through GPUWorks, temperature 0, one stream:

| Item | `vq-ds4-nvidia-gb10-single` | `vq-ds4-nvidia-gb10-single-relaxed` |
| --- | ---: | ---: |
| Prefill (8K–64K context) | about 1,800 tok/s; first token after about 37 s at 64K input | same |
| Decode: prose / long code | about 32 / 45.3 tok/s | prose same / 56.5–57.9 tok/s |
| Platform benchmark: first token and per-token time, random 1K / 4K input | 1.28 s, 31.8 ms / 2.57 s, 29.7 ms | — |
| GSM8K, first 200 | 98.5% | 98.0–98.5% |
| HumanEval, 164 | 94.5% | 92.1–93.3% |
| Image input (211 / 794 image tokens) | first token 1.31 / 3.58 s | — |

- The first deployment joins the 40 GGUF parts into one file in the state directory and checks the published sha256; later starts reuse it.
- ds4-dfm-rs checks free memory before it starts. Hosts whose `vm.min_free_kbytes` is raised to 1 GiB and `vm.watermark_scale_factor` to 200 have about 9 GB less available, and the engine refuses to start (`quote_overflow`); the kernel defaults (67584 / 10) fix it.
- ds4-dfm-rs ignores `ignore_eos`, so random-token prompts end early and the platform benchmark's mean output throughput reads low; compare per-token time instead.
## DGX Spark (GB10) × 4

Four DGX Sparks run TP4, one rank per box, with RoCE between ranks; rank 0 serves the OpenAI-compatible API and Anthropic `/v1/messages`, and runs the image encoder.

- **Engine and front end**: the image `swr.cn-southwest-2.myhuaweicloud.com/gpuworks/pico-dgx-ds4:mia1214-2f87081-r3` ships two engines: Mia's AI Lab `DeepSeek-V4.1-Flash-1214-4x-DGX-Sparks` v1.2 (`2f87081`, 16 session slots) and Pico v2 spark-max Wave 12 (bonellisystems `fa535b1`, 126 session slots); both serve behind the Mia recipe's dsfront (1214 encoding). Each recipe picks one with the launcher's `--profile`: `w12-lossless` by default, plus `w12-max-speed`, `w12-turbo`, and the Mia recipe's own `lossless` and `oea`.
- **Weights**: converted per rank from the official 1214 checkpoint and published on ModelScope as `gpuworks/DeepSeek-V4.1-Flash-1214-pico-dgx-ds4-tp4`, one subdirectory per rank (`rank<r>/`: a ~72.4 GiB weight file and two Engram shards, ~128.4 GB); `rank0/` also holds the tokenizer and `vision/` (the 266 vision-tower tensors plus the checkpoint's own `inference/vision.py`, `image_processor.py` and `config.json`, ~0.97 GB). Each node downloads only its own share.
- **Images**: rank 0 runs the encoder of the checkpoint's vision tower (PyTorch) in the container, up to 50 images per request; the encoder can also take video frames, but the model declares text and image input only, so the platform gateway refuses video; if it exits it is restarted after 2 s, 10 s, 60 s, 300 s, then every 15 min, image requests answer 503 meanwhile and text is unaffected. The first image request takes ~8 s (encoder warm-up), later ones ~0.5 s.
- **Custom arguments**: arguments in the deployment form's custom arguments are dispatched by the launcher: dsfront options (such as `--thinking`, `--no-thinking`, `--effort N`, `--temperature`, `--top-p`, `--max-tokens`, `--encoding`, `--table-tokens`) go to the front end and replace its defaults; `--no-prediction` drops the default `--prediction`; everything else (such as `--setenv DSGB10_OEA=4,12,9` or `--slots N`) is appended to every rank's engine, where the last occurrence wins; `--profile` switches profiles. Options the platform manages (`--listen`, `--model-name`, `--tokenizer`, `--fleet`, `--rank` and so on) are refused with a hint. `DSGB10_*` environment variables override the template's `--setenv` of the same name.
- **Node prerequisites**: the four boxes share one host RDMA parameter network (two RoCE rails each); docker uses the cgroupfs driver; a model directory on a loop device needs direct I/O (`losetup --direct-io=on`, lost on reboot); drop the page cache once before the first deployment (GB10 memory is unified, and page cache crowds out the session store).

### Measured (2026-12-15, 4 × DGX Spark, 200G RoCE switch)

Direct to rank 0, code prompts, `temperature=0`, 4096 output tokens per request; aggregate throughput (tok/s):

| Profile | 1 stream | 4 | 8 | 16 | 32 | 64 |
|---|---:|---:|---:|---:|---:|---:|
| Mia 1214 recipe (`--profile lossless`, 16 slots) | 135 | 211 | 246 | 297 | — | — |
| `w12-lossless` (default) | 133 | 196 | 235 | 324–348 | 444 | 607 |
| `w12-max-speed` | 138 | 240 | 312 | 476–503 | 703 | 981 |
| `w12-turbo` | 216 | — | — | 549 | — | — |

Accuracy (GSM8K first 200 / HumanEval 164, greedy): `w12-lossless` 99.0% / 97.6% (bit-exact, independent of concurrency); `w12-max-speed` 99.0% / 95.1% at one stream and 98.5–99.0% / 96.3% at 16; `w12-turbo` 94.5% / 96.3% at one stream.

- turbo's gain comes from computing only a few experts on speculative verify rows: the effect is small in multi-stream batches but **single-stream** accuracy drops noticeably (the figures above are at one stream); choose per workload.
- Time to first token: 0.13–0.15 s for short prompts; p50 0.3 s with 16 streams of 4K outputs.

**Prefill** (2026-12-16, through the gateway, random-content prompts that miss the prefix cache, `max_tokens=1`, so time to first token is the prefill time; measured after the deployment warmed up):

| Input | `w12-lossless` TTFT | Speed | `w12-max-speed` TTFT | Speed |
|---:|---:|---:|---:|---:|
| 2K | 0.36 s | 5,400 tok/s | 0.35 s | 5,900 tok/s |
| 8K | 0.85 s | 9,500 tok/s | 0.66 s | 11,900 tok/s |
| 32K | 2.8 s | 11,300 tok/s | 2.1 s | 15,400 tok/s |
| 128K | 10.7 s | 11,800 tok/s | 7.8 s | 16,300 tok/s |
| 256K | 21.3 s | 11,900 tok/s | 15.4 s | 16,500 tok/s |
| 8 × 8K at once | 1.0–6.9 s | 9,200 tok/s total | 0.8–5.3 s | 11,900 tok/s total |

The first few long requests right after the deployment starts are noticeably slower (about 22 s at 128K); after that the figures hold.

## RTX PRO 6000 × 4 · Hyperflare

Profile `fp4-flare-nvidia-rtx-pro-6000-tp4` runs Local Inference Lab's signed 1214 runtime core for four RTX PRO 6000 (Hugging Face `local-inference-lab/DeepSeek-V4.1-Flash-1214-FLARE`, branch `gb202`, pinned to commit `9248bf34`, about 516.9 GB) on NVIDIA Hyperflare (`flare` 0.7.5).

Requirements:

- **GPUs**: four RTX PRO 6000 Blackwell (96 GB; Workstation, Max-Q or Server Edition) in one machine. Each GPU loads about 75.7 GiB and the rest goes to the KV pool, about 22.32 million tokens across the four.
- **Host memory**: 384 GB or more recommended. The Engram tables (188.8 GiB) are read into memory at start, plus a 64 GiB prefix cache.
- **Signature and license**: the template accepts only this publisher, Local Inference Lab (key fingerprint `937c0143…`), which also accepts the model's MIT license.
- **Image input**: the core's `config.json` has no vision section, so the model is registered as text-only and the gateway refuses images. Add "Image" to the input modalities in the model's details.
- **Sampling**: temperature and top-p are fixed at 1.0; values in the request are ignored. Thinking is on by default; `chat_template_kwargs: {"enable_thinking": false}` turns it off.

**When choosing a machine, test all four GPUs communicating at once**: TP4 exchanges data between the four GPUs at every step. Both machines below have four Workstation cards under one CPU. One pair copying looks the same on both; with all four copying, bandwidth differs by a factor of two and serving throughput by 2–4.6 times:

| | Host A | Host B |
| --- | ---: | ---: |
| CPU / GPU topology | Threadripper PRO 9985WX / PHB | EPYC 9654 / NODE |
| Power limit per GPU | 325 W | 450 W |
| Relaxed ordering, forced P2P | on | off |
| Single-pair bandwidth (fastest pair) | 44.7 GB/s | 44.0 GB/s |
| Four-GPU ring at once, per link | **33.5 GB/s** | 15.8 GB/s |
| 8 KiB copy | 6.4 µs | 11.1 µs |
| Output at 1 / 64 requests | 729 / 4,301 tok/s | 338 / 942 tok/s |

The CPU, topology and driver parameters all differ, so the gap cannot be put down to any one of them. On your own machine, run `flare doctor` first and enable the driver parameters it lists. The template passes `--bypass-performance-check`, so a host without them still starts, only slower.

**Measured (2026-12-22, host A, deployed through GPUWorks, runveil runtime, no overclocking)**: about 80 seconds from creating the deployment to ready, with image and weights already on the node.

Coding load (about 1,100 output tokens, thinking off, median of three rounds):

| Concurrency | 1 | 8 | 16 | 32 | 64 |
| --- | ---: | ---: | ---: | ---: | ---: |
| Total output tok/s | 729 | 1,984 | 2,675 | 3,459 | 4,301 |

- Twenty single requests in a row (about 1,500 tokens each): median 747 tok/s, range 654–842; 567 tok/s with thinking on (10 requests).
- 64 at once for about two minutes (320 requests, through the gateway): 4,192 tok/s, about 68 tok/s each, median time to first token 0.16 s.

Cold prefill (one request at a time, a fresh prefix each time so nothing is cached):

| Prompt tokens | 1K | 7.5K | 32K | 129K | 243K | 483K | 975K |
| --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| First token (s) | 0.07 | 0.20 | 0.71 | 2.79 | 5.28 | 10.7 | 22.7 |
| Prefill tok/s | 13,979 | 36,913 | 45,190 | 46,322 | 46,060 | 45,259 | 43,030 |

Prompts arriving together share this rate: sixteen 32K prompts at once ran at 45,713 tok/s in total, the last one reaching its first token after 11.3 s. With a prefix cache hit, a 975K prompt reaches its first token in 0.12 s.

8K input / 1K output (fixed length, `ignore_eos`, three requests per concurrent worker, four for the single stream):

| Concurrency | 1 | 8 | 16 | 32 | 64 |
| --- | ---: | ---: | ---: | ---: | ---: |
| Total output tok/s | 417 | 1,066 | 1,339 | 1,612 | 1,932 |
| First token P50 (s) | 0.22 | 1.20 | 2.01 | 5.27 | 6.85 |
| TPOT P50 (ms) | 2.2 | 6.1 | 9.5 | 12.7 | 25.4 |

- Accuracy: first 200 GSM8K questions, 196 correct with thinking off and 197 with thinking on.
- Features: parallel tool calls with results fed back, image input, JSON Schema output, and finding a given string inside 208K tokens all passed.
- Flare 0.7.8 and 0.7.5 differ by no more than run-to-run variation at every concurrency; 0.7.8 drops `--mtp-adaptive-verification-alpha` and related flags, so this profile stays on 0.7.5.

## DGX Spark (GB10) × 4 · Hyperflare

Profile `fp4-flare-nvidia-gb10-tp4` runs Local Inference Lab's signed 1214 runtime core for four DGX Spark (Hugging Face `local-inference-lab/DeepSeek-V4.1-Flash-1214-FLARE`, branch `gb10`) on NVIDIA Hyperflare (`flare` 0.7.5). It uses MXFP4 experts and DSpark speculative decoding (up to seven draft tokens, adaptive verification), with 32 request slots, 1M context, and text and image input.

- **Image**: `gpuworks-runner:cuda13.2-flare0.7.5-r1` contains the official release binary, NVIDIA's CUDA 13.2 forward-compatibility user-mode driver (`cuda-compat-13-2` 595.58.03) and the RDMA user-space libraries.
  - The R580 driver that DGX OS ships (CUDA 13.0) rejects a kernel-node attribute in the core's CUDA graphs, so `flare run` stops at "Prepare execution" with `CUDA_ERROR_INVALID_VALUE`.
  - The image's entrypoint switches to the compat libraries when the host driver is older than 595, and uses the host driver on 595 or newer. The hosts need no driver upgrade.
- **Weights**: the upstream core, unchanged, grouped per rank on ModelScope `gpuworks/DeepSeek-V4.1-Flash-1214-FLARE-gb10-tp4`. Each `rank<r>/` holds the signed core (`model.safetensors`), `publisher.json`, and that rank's weights, kernels, graphs and Engram shards, about 129.6 GB. Each node downloads only its own rank.
- **Startup**: every node runs `flare run --rank <r> --rendezvous <rank0>:<port> --prestaged` on its own files. Flare checks the core's signature on every start. The template's `--dangerously-approve-key` and `--dangerously-accept-publisher` accept only this publisher (Local Inference Lab, key fingerprint `937c0143…`), which also accepts the model's MIT license. A deployment serves about 40 seconds after its containers are created.
- **Node requirements**: the four nodes share one "host RDMA" parameter network (two RoCE rails each). The Engram tables are read from disk with io_uring, so the template sets `seccomp=unconfined`.

### Measurements (2026-12-17, 4 × DGX Spark, 200G RoCE switch)

These were measured through the platform gateway with coding prompts, `temperature=0`, 4,096 output tokens per request and thinking on (the default). Throughput is aggregate tok/s:

| Concurrency | Aggregate tok/s | Per-stream p50 | TTFT p50 / max |
|---:|---:|---:|---|
| 1 | 107 | 107 | 0.23 s |
| 4 | 189 | 56 | 0.89 / 1.69 s |
| 16 | 323 | 22 | 2.97 / 5.21 s |
| 32 | 480 | 17 | 1.96 / 3.87 s |

Accuracy (greedy) was 98.0% on the first 200 GSM8K problems with `max_tokens` 4096, and 96.3% on the 164 HumanEval problems. Thinking is on by default: with `max_tokens` at 1024 some GSM8K answers are cut off mid-thought and the score drops to 95.0%.

**Prefill** was measured through the gateway with random prompts that miss the prefix cache and `max_tokens=1`:

| Input | TTFT | Speed |
|---:|---:|---:|
| 2K | 0.58 s | 3,600 tok/s |
| 8K | 1.17 s | 6,800 tok/s |
| 32K | 3.40 s | 9,300 tok/s |
| 128K | 12.3 s | 10,300 tok/s |
| 256K | 24.5 s | 10,400 tok/s |

Compared with `fp8-pico-nvidia-gb10-tp4` (the default profile):

- Single-stream throughput is about 0.8×.
- Throughput is on par at 4 and 16 streams and slightly higher at 32.
- Prefill is somewhat slower.
- It has 32 request slots, against pico's 126.

**KV capacity and long context**: the KV pool holds about 13.4 million tokens (11.34 GiB a rank, 104,732 pages, reported as `flare_total_kv_tokens`). The 32 request slots share it, and each request can run to 1M tokens. By capacity, that is about 12 sessions near 1M at once, or 32 sessions of about 400K tokens each. Of pico Wave 12's 126 slots, only one reaches 1M and the rest stop at 64K each; its session store is at most 12 GiB a rank, plus a disk spill tier.

So:

- For tens to over a hundred streams of up to a few tens of thousands of tokens each, use pico.
- When several 100K–1M sessions (long documents, large codebases, long agent runs) run at the same time, use this profile.

These are capacities worked out from both engines' startup logs and metrics; concurrent long-context runs were not measured.

Image understanding works: a picture of about 400 tokens gets its first token in about 1.4 s end to end.

## DGX Spark (GB10) × 2

Two DGX Sparks run TP2, one rank per box.

- **Engine**: the image `swr.cn-southwest-2.myhuaweicloud.com/gpuworks/tensorfold-dsv41:mia1214-f0e2a37-r1` is the TensorFold engine that Mia's AI Lab `DeepSeek-V4.1-Flash-1214-2x-DGX-Sparks` (`f0e2a37`) builds (`83b5b7f1` + 74 patches, NVIDIA PyTorch 26.07), with the runtime assets the recipe generates for these weights at a 1M context and 4 or 8 slots (RoPE tables, token map, sm_121 Triton AOT kernels) and the vision encoder. The launcher `/opt/dsv41/serve.py` sets the recipe's engine environment from the platform's peers file; rank 0 runs `tensorfold-dsv41 serve` and the image encoder, rank 1 `tf-dsv41 follow`.
- **Weights**: the main weights are `Mia-AiLab/DeepSeek-V4.1-Flash-1214-EXL3-v3-2.9bpw` (212.95 GB, a full copy on each box, on ModelScope and Hugging Face); the Engram tables of the official shards 47/48, packed for two ranks, are on ModelScope as `gpuworks/DeepSeek-V4.1-Flash-1214-engram-tensorfold-tp2`, and each node downloads only its own share (~101 GB).
- **First start** takes about 10 minutes (the engine writes its prepared state to the managed `/state` directory and reuses it later); later starts about 6 minutes.
- **Thinking is on by default** (`--reasoning-effort high`); a request can turn it off with `chat_template_kwargs.enable_thinking=false`. Custom arguments are appended to rank 0's `tensorfold-dsv41 serve`; `TF_*` and `NCCL_*` environment variables override the recipe's settings of the same name.

### Measured (2026-12-15, 2 × DGX Spark, 200G RoCE)

Thinking off, code prompts, 4096 output tokens per request:

| Streams | Aggregate tok/s | Per stream p50 | TTFT p50 / max |
|---:|---:|---:|---|
| 1 | 85–89 | 85–89 | 0.23–0.27 s |
| 2 | 119 | 63 | 0.35 / 0.47 s |
| 4 | 142–144 | 36–38 | 0.6 / 0.9 s |
| 8 | 160 | 21 | 1.1 / 1.9 s |

GSM8K first 200 98.5%, HumanEval 164 97.0% (4 streams, greedy). Eight slots take the same memory as four (one shared 2M-token KV pool); about 4–6 GiB stays free per box after load. Images work; OCR occasionally drops a letter (2.9 bpw quantization).

**Prefill** (measured the same way): 0.93 / 3.1 / 11.5 / 49.6 / 110 s to first token at 2K / 8K / 32K / 128K / 256K input, i.e. 2,100–2,800 tok/s; concurrent requests are prefilled one after another, so 8 requests of 8K arriving together total about 2,600 tok/s with 3.3–24.9 s to first token.

Compared with the four-node default recipe: about 0.65× at one stream and 0.7× at four, with at most 8 concurrent streams (126 on four nodes); it needs only two boxes.

## Consumer GPUs (Project Maya)

RTX 4090 48G, 2 × RTX 3090 24G and RTX 5090 (32G stock card and 96G modded card) run the model with [Project Maya](https://github.com/mw00/project-maya) 1.2.19 and its Maya-XS IQ1_S GGUF (about 1.6-bit routed experts) plus the DSpark drafter and the vision tower, 283.3 GB in all. The weights do not fit in VRAM by design: the engine fills the card with experts, pins the rest in host RAM and reads the 161 GB of Engram tables from disk through the page cache.

- **Host memory**: at least 128 GB of RAM (the engine itself uses about 74–93 GB on the 4090 and the 3090 pair, about 29 GB on the 96G 5090); 256 GB or more recommended, so the page cache can also hold the Engram tables. Without that, cold prefill of new text can be several times slower. The template cannot enforce this, so check it before deploying. About 290 GB of NVMe for the weights; the first start builds the engine's index of the weights (about a minute) and loading takes 30–70 s with a warm page cache and a few minutes from a cold disk.
- **Weights**: ModelScope `gpuworks/DeepSeek-V4.1-Flash-1214-Maya-GGUF` (preselected) holds exactly the nine files the recipe reads. The Hugging Face repository `peasantsmith/DeepSeek-V4.1-Flash-1214-Maya-GGUF` also holds a partial Maya-S folder; the launcher serves the Maya-XS folder (`--quant Maya-XS`) and ignores it.
- **Defaults** (measured on the 4090 and the 3090 pair): DSpark on, 4 conversations (`--parallel 4`, which also keeps 4 conversations in the prefix cache), 256K tokens of context per conversation, vision on. Managed directory `/var/cache/maya` keeps the index and what the engine learns between restarts.
- **CPU cores**: when the container's CPU quota is below half the CPUs it can see, the launcher passes `--cpu-threads <quota>` and sets `MAYA_DS4_STREAM=0` (no expert streams from RAM over PCIe). Otherwise the engine sizes its threads from the visible CPUs and is throttled: on the 96G 5090 with a 24-CPU quota and 208 visible CPUs, single-stream decode was about 45 tok/s; with the threads set but streaming kept, 57–124 tok/s; with both, 93–172 tok/s. Explicit values win.
- **Thinking is on by default.** A request turns it off with `chat_template_kwargs.enable_thinking=false` (or `reasoning_effort: "none"`); `chat_template_kwargs.thinking` has no effect on this engine.
- **Usage**: a single-user or small-team interactive setup. Prompts are prefilled one after another, so every new prompt above a few hundred tokens costs several seconds before the first token, while prefix-cache hits answer in well under a second.

### Measured (December 2026, one stream, DSpark on, 4 conversations, 256K context)

| Hardware | Decode | Cold prefill (new text, no cache hit) |
| --- | ---: | --- |
| RTX 4090 48G × 1 | 60–67 tok/s | 470 / 2,165 / 2,936 tok/s at 2K / 32K / 124K |
| RTX 3090 24G × 2 | 62–67 tok/s | ~500 / 950 / 1,300 / 1,540 tok/s at 2K / 8K / 28K / 124K |
| RTX 5090 32G × 1 (1 conversation, 128K) | about 19–26 tok/s | 2K / 8K / 32K / 127K: 1,161 / 2,760 / 3,648 / 4,172 tok/s |
| RTX 5090 96G × 1 (CPU quota 24) | 142–151 tok/s | 2K / 32K / 125K / 241K: 1,510 / 3,907 / 4,646 / 4,506 tok/s |

## Moore Threads MTT S4000 (Project Maya, 4 GPUs / 8 GPUs)

Measured on 2026-12-23 on 8 × MTT S4000 48 GiB (4+4 PCIe switch topology, host driver `5.2.0-server`, MUSA 5.2.0) with `musa5.2.0-s4000-maya1.2.35-r2` and the full 282.4 GB real `Maya-XS` weights (including DSpark and the vision tower). The image ships 1-barrier `ar_ag8`, two-island Q8 AllReduce, intra-switch 4-GPU P2P, hoisted `DOT8` byte-sums, and MUSA `attn_w_cache`:

- **`maya-xs-mthreads-s4000-tp4` (4 GPUs, high throughput)**: keeps all 15,744 routed experts 100% resident across 4 cards (31–35 GiB/card), measuring **26.12 tok/s** single-stream with DSpark on (91.4% acceptance); deploying 2 replicas (`DP2`) on an 8-GPU host reaches **50.90 tok/s** e2e (**53.84 tok/s** pure decode) at `c=2` and **59.14 tok/s** aggregate at `parallel=8`.
- **`maya-xs-mthreads-s4000-tp8` (8 GPUs, low latency)**: measures **16.30 tok/s** base decode, **31.17 tok/s** single-stream with DSpark on (**34.14 tok/s** aggregate at `parallel=4`), and **441.6 / 730.2 tok/s** Prefill at `N=512 / 2048` (+62.4% over the initial port).

Accuracy (thinking off, greedy): GSM8K first 200 97.5–98.5%, HumanEval 164 97.0–98.2% (4090, 3090 pair and 96G 5090). Compared item by item with the official API (unquantized), easy sets show no loss and hard sets lose 3.5–5 points: GPQA Diamond (thinking high, 198 items) 86.9% vs 91.9%, MMLU-Pro (980 items, thinking off) 81.1% vs 85.9%, mostly because the quantized model reasons longer (GPQA mean 7,280 vs 4,029 tokens); give hard questions a larger `max_tokens`. The prefix cache works with images: a picture is reused when the next request continues the same conversation or repeats it, so append-only multi-turn chats do not re-read the picture; changing the text after the picture in the same turn re-reads the picture and the text after it.
