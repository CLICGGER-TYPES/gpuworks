# glm-4.1v-9b-base

## GPUWorks benchmark results

### K100 / BW · BF16 (`bf16-callable-hygon-ffbf0c54`) · K100_AI × 1 (64.0 GiB per device) · Image OCR

Measurement recorded on 2026-12-09 (UTC+8). Engine `callable` (framework version unlabelled by the image), image `image.sourcefind.cn:5000/dcu/admin/base/pytorch@sha256:52f2f4f7d4cc3e420b379f9212e1983d52fd3fd31e7427edcf8a07bf62acc069`, runtime image ID `sha256:8ba136d0c0ab20f2b13125c3837d5e10b4cd425357b9dca1c6f97e8cc312e7b6`. Deployment parallelism was `TP=1`.

Weights came from `ZhipuAI/GLM-4.1V-9B-Base` on ModelScope. The recorded weight revision was `74171243b5d7`. Requests went through the GPUWorks gateway. A successful probe preceded the per-point warm-ups (1 at concurrency 1).

| Client concurrency | Valid requests | End-to-end latency p50 | Request throughput | Mean end-to-end latency | Max end-to-end latency | Batch wall time |
| ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| 1 | 5 | 655.32 ms | 1.49 req/s | 659.329 ms | 673.335 ms | 3.365 s |

Each request contained a distinct synthetic 384 × 192 receipt. Every output was checked for the number printed in the image.
Streaming responses omitted complete token usage, so the table reports measured request-level metrics.
A separate concurrency-4 attempt recorded at least one HTTP 429 because the callable slots were occupied. The log retained only the first exception, so the submission and failure totals are unknown. That attempt is excluded from the table.

In the measurement, concurrency 1 submitted 5 and kept 5. All measured requests succeeded. P50 summarizes the small samples shown in the table.

The output budget was 128 tokens per request, and the server omitted complete `usage`. The first payload arrived with the completed response, so the table reports end-to-end latency. Concurrency 1 omitted `ignore_eos`, finish reasons stop × 5.

Request throughput divides successful requests by the batch wall time. Each response had a single output event, so all 5 were excluded from TPOT.
