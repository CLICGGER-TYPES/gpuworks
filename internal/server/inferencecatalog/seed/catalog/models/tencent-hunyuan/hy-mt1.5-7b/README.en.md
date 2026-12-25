# hy-mt1.5-7b

## GPUWorks benchmark results

### K100 / BW · BF16 (`bf16-callable-hygon-a5ad616f`) · K100_AI × 1 (64.0 GiB per device)

Measurement recorded on 2026-12-10 (UTC+8). Engine `callable` (framework version unlabelled by the image), image `harbor.sourcefind.cn:5443/dcu/admin/base/custom:vllm-ubuntu22.04-dtk26.04-hunyuan-v3-0507`, runtime image ID `sha256:91343328fc3964ea03ef1864f6593a6716470f3a3d85494d02c64e0abd735905`. Deployment parallelism was `TP=1`.

Weights came from `Tencent-Hunyuan/HY-MT1.5-7B` on ModelScope. The recorded weight revision was `8454200fe3d7`. Requests went through the GPUWorks gateway. A successful probe preceded the per-point warm-ups (1 at concurrency 1).

| Client concurrency | Valid requests | End-to-end latency p50 | Request throughput | Mean end-to-end latency | Max end-to-end latency | Batch wall time |
| ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| 1 | 5 | 8496.22 ms | 0.11 req/s | 8704.791 ms | 9679.124 ms | 43.525 s |

Each request sent 64 sampled English words with an English-to-Chinese instruction. Every measured response contained Chinese text. The callable used the profile default of one execution slot.
Streaming responses omitted complete token usage, so the table reports measured request-level metrics.
Sampling used the server defaults.

In the measurement, concurrency 1 submitted 5 and kept 5. All measured requests succeeded. P50 summarizes the small samples shown in the table.

Generation used the Transformers pipeline defaults, and the server omitted token usage. The first payload arrived with the completed response, so the table reports end-to-end latency. Concurrency 1 omitted `ignore_eos`, finish reasons stop × 5.

The HTTP 429 count during probing was 1. The execution slot was busy, and the table excludes probe requests.

Request throughput divides successful requests by the batch wall time. Each response had a single output event, so all 5 were excluded from TPOT.
