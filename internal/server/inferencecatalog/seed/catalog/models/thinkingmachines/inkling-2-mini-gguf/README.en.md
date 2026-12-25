# TML Inkling 2 Mini (GGUF · llama.cpp)

Runs Thinking Machines' Inkling 2 Mini on an Apple silicon Mac, with text and image input. Inkling 2 Mini is a 26B mixture-of-experts model with about 3B parameters active per token; its 24 decoder layers run layers 6–17 three times, 48 layers in all. The engine is upstream llama.cpp, which loads this architecture (`inkling2_loop`) and its image encoder from build b12600 on; the environment package is the b12631 macOS release. The weights are ggml-org's official GGUF: the IQ4_NL model (17.6 GB) and the Q8_0 vision projector (346 MB).

## Download size

The repository keeps every quantization side by side (BF16, Q8_0, IQ4_NL and two vision projectors), and the engine loads 18.0 GB of them. The Radeon specs download only the two files they use (the 17.6 GB model and the 0.35 GB vision projector); the Mac spec downloads the whole repository, 98.8 GB, so keep about 100 GB of disk free.

## Spec

| Spec | For | Admission (memory for Metal) |
|---|---|---|
| `iq4nl-llamacpp-apple` | a Mac with 36 GB or more | 24 GiB |
| `iq4nl-llamacpp-amd-gfx1100-w7900` | one Radeon PRO W7900 / W7900D (48 GB) | one card, at least 24 GiB |
| `iq4nl-llamacpp-amd-gfx1201-r9700` | one Radeon AI PRO R9700 (32 GB) | one card, at least 29 GiB |

Measured on an M4 Max Mac Studio with 128 GB at the template's 64K context: about 21 GB resident (the 18 GB of weights, memory-mapped, plus about 3.9 GB of process memory: KV cache, compute buffers); loads in about 5 seconds; decode about 35 tok/s on a short prompt and 32 tok/s at 10K tokens of context; prefill about 300 tok/s on a 10K-token prompt. A 32 GB Mac (default working set about 21 GiB) does not have room for it.

## Parameters

A callable spec has no parameter dictionary: append llama-server options under Custom arguments on the deploy form; for a repeated option the later one wins. The template sets `-c 65536` (context, shared by four parallel slots), `-ngl 99` (every layer on the GPU), `--jinja` (the chat template inside the GGUF) and `--alias` (the model answers under the deployment's served name). Most attention layers use a 1,024-token sliding window, so a larger context costs little extra memory.

## Reasoning

Replies carry the model's thinking in `reasoning_content`, separate from `content`. The chat template takes `reasoning_effort` (`none`, `minimal`, `low`, `medium`, `high` (the default), `xhigh`, `max`, or a number from 0.0 to 0.99) as a request field or in `chat_template_kwargs`. It is a hint, not a switch: with `none` the model still writes a short thought.

## Radeon PRO W7900 / W7900D (gfx1100, 48 GB)

Measured on 2026-12-21 through GPUWorks on one Radeon PRO W7900D 48 GB (RDNA3, `gfx1100`), spec `iq4nl-llamacpp-amd-gfx1100-w7900`, with `gpuworks/gpuworks-runner:rocm10.0-llama.cpp-b13559-r1` (llama.cpp b13559 built for ROCm 10 with `GGML_HIP`; the spec now uses r2, the same source with the CPU code built for AVX2, so it also runs on hosts without AVX-512). The IQ4_NL text model (17.6 GB) and the Q8_0 vision projector load whole onto the card, at 64K context shared by four slots. Playground, single request: TTFT 0.85 s, TPOT 21 ms (48.6 tok/s). On 2026-12-22 the spec was deployed again with the published image from quay.io and chatted: 48.7 tok/s on one stream. Platform benchmark, random 2048 input / 512 output tokens, three rounds per concurrency (the tokenizer comes from a repository that holds the same vocabulary):

| Concurrency | Output (tok/s) | Total (tok/s) | TTFT P50 / P99 | TPOT P50 / P99 |
| ---: | ---: | ---: | ---: | ---: |
| 1 | 40.2 | 214.2 | 2.04 / 2.06 s | 20.9 / 21.1 ms |
| 2 | 33.1 | 175.2 | 3.96 / 4.13 s | 45.0 / 53.0 ms |
| 4 | 98.1 | 519.4 | 6.80 / 7.80 s | 26.1 / 35.5 ms |

## Radeon AI PRO R9700 (gfx1201, 32 GB)

Measured on 2026-12-22 through GPUWorks on one Radeon AI PRO R9700 32 GB (RDNA4, `gfx1201`), spec `iq4nl-llamacpp-amd-gfx1201-r9700`, with `gpuworks/gpuworks-runner:rocm10.0-llama.cpp-b13559-r2` and the W7900 spec's weights and arguments. It takes 20.0 GiB on the card, and image input works. Single chat request: TTFT 0.3 s, about 63 tok/s. Same benchmark load as on the W7900:

| Concurrency | Output (tok/s) | Total (tok/s) | TTFT P50 / P99 | TPOT P50 / P99 |
| ---: | ---: | ---: | ---: | ---: |
| 1 | 49.6 | 263.0 | 1.79 / 1.86 s | 16.7 / 16.7 ms |
| 2 | 75.2 | 400.2 | 3.40 / 3.61 s | 17.0 / 20.0 ms |
| 4 | 94.8 | 501.8 | 6.02 / 6.76 s | 26.4 / 38.3 ms |

## Known limits

- Images only: the vision projector encodes still images, not video or audio.
- Engine sleep and multi-node inference are not available on Mac nodes.
