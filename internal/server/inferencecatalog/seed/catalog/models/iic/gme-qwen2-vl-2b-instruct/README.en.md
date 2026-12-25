# gme-qwen2-vl-2b-instruct

## GPUWorks benchmark results

### Ampere+ · FP32 (`fp32-sglang-nvidia-general`) · GeForce RTX 3090 × 1 (24.0 GiB per device) · Text batch size 1

Measurement recorded on 2026-12-10 (UTC+8). Engine `sglang` (image version label `0.5.21`), image `gpuworks/gpuworks-runner:cuda13.0-sglang0.5.21-r2`, runtime image ID `sha256:055618727df3f9baf4ecdb1240e73e2ee4085f318b606f8c93a8eb9a79a6c24c`. Deployment parallelism was `TP=1`. Profile launch options include `--dtype float16`.

Weights came from `Alibaba-NLP/gme-Qwen2-VL-2B-Instruct` on Hugging Face. The recorded weight revision was `9cfa6413f704`. Requests went through the GPUWorks gateway. A successful probe preceded the per-point warm-ups (1 at concurrency 1, 4 at concurrency 4).

| Client concurrency | Valid requests | Texts/request | Dimensions | Request latency p50 | End-to-end throughput | Mean end-to-end latency | Max end-to-end latency | Batch wall time |
| ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| 1 | 5 | 1 | 1536 | 0.042 s | 19.97 texts/s | 0.049 s | 0.061 s | 0.250 s |
| 4 | 8 | 1 | 1536 | 0.068 s | 51.59 texts/s | 0.070 s | 0.084 s | 0.155 s |

Each request sent one text containing 128 sampled English words and a fixed instruction. Each input returned one vector.

In the measurement, concurrency 1 submitted 5 and kept 5, concurrency 4 submitted 8 and kept 8. All measured requests succeeded. P50 summarizes the small samples shown in the table.

The measured instance used the additional launch option `--disable-radix-cache --disable-overlap-schedule`.

### Ampere+ · FP32 (`fp32-sglang-nvidia-general`) · GeForce RTX 3090 × 1 (24.0 GiB per device) · Text batch size 8

Measurement recorded on 2026-12-10 (UTC+8). Engine `sglang` (image version label `0.5.21`), image `gpuworks/gpuworks-runner:cuda13.0-sglang0.5.21-r2`, runtime image ID `sha256:055618727df3f9baf4ecdb1240e73e2ee4085f318b606f8c93a8eb9a79a6c24c`. Deployment parallelism was `TP=1`. Profile launch options include `--dtype float16`.

Weights came from `Alibaba-NLP/gme-Qwen2-VL-2B-Instruct` on Hugging Face. The recorded weight revision was `9cfa6413f704`. Requests went through the GPUWorks gateway. A successful probe preceded the per-point warm-ups (1 at concurrency 1, 4 at concurrency 4).

| Client concurrency | Valid requests | Texts/request | Dimensions | Request latency p50 | End-to-end throughput | Mean end-to-end latency | Max end-to-end latency | Batch wall time |
| ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| 1 | 5 | 8 | 1536 | 0.136 s | 55.25 texts/s | 0.141 s | 0.160 s | 0.724 s |
| 4 | 8 | 8 | 1536 | 0.266 s | 102.52 texts/s | 0.271 s | 0.349 s | 0.624 s |

Each input combined 128 sampled English words with a fixed instruction. Every request returned vectors for all eight inputs.

In the measurement, concurrency 1 submitted 5 and kept 5, concurrency 4 submitted 8 and kept 8. All measured requests succeeded. P50 summarizes the small samples shown in the table.

The measured instance used the additional launch option `--disable-radix-cache --disable-overlap-schedule`.

The eight randomized texts in each request use a distinct seed range. The probe, warm-ups, and measured requests use separate seeds.
