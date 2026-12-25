# GLM-4-9B

## GPUWorks benchmark results

### Ampere+ · BF16 (`bf16-vllm-nvidia-general`) · H20-3e × 1 (140.4 GiB per device)

Measurement recorded on 2026-12-10 (UTC+8). Engine `vllm` (image version label `0.30.0`), image `gpuworks/gpuworks-runner:cuda13.0-vllm0.30.0-r4`, runtime image ID `sha256:cc8079ab991e3bb69602efcbb7c716b4ead4956d7f70c2c089f929aa59f8a73f`. Deployment parallelism was `TP=1`.

Weights came from `zai-org/glm-4-9b-hf` on Hugging Face. The recorded weight revision was `b44e98fcc8df`. Requests went through the GPUWorks gateway. A successful probe preceded the per-point warm-ups (1 at concurrency 1, 4 at concurrency 4).

Text completion (128-token output cap)

| Client concurrency | Valid requests | End-to-end latency p50 | End-to-end throughput | Mean end-to-end latency | Max end-to-end latency | Batch wall time |
| ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| 1 | 5 | 0.821 s | 1.208 req/s | 0.827 s | 0.840 s | 4.138 s |
| 4 | 8 | 0.837 s | 4.727 req/s | 0.838 s | 0.849 s | 1.692 s |

In the measurement, concurrency 1 submitted 5 and kept 5, concurrency 4 submitted 8 and kept 8. All measured requests succeeded. P50 summarizes the small samples shown in the table.
