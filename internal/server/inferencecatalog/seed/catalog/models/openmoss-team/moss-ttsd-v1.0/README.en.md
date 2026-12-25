# MOSS-TTSD-v1.0

## GPUWorks benchmark results

### Ampere+ · BF16 (`bf16-vllm-nvidia-general`) · H20-3e × 1 (140.4 GiB per device)

Measurement recorded on 2026-12-09 (UTC+8). Engine `vllm` (image version label `0.30.0`), image `gpuworks/gpuworks-runner:cuda13.0-vllm-omni0.30.0-r4`, runtime image ID `sha256:1228e9bd87fee116a6151708b7f464e9a366050a40e130362a6a89d93478ef52`. Deployment parallelism was `TP=1`. Profile launch options include `--gpu-memory-utilization 0.75`.

The run loaded a shared-storage snapshot. Its weight shards, serving configuration, and tokenizer files matched the SHA-256 values for the template’s Hugging Face `OpenMOSS-Team/MOSS-TTSD-v1.0` pin `c7cd852d87af`. Requests went through the GPUWorks gateway. A successful probe preceded the per-point warm-ups (1 at concurrency 1, 4 at concurrency 4).

Speech synthesis (short English sentences)
Input characters `116`, Reference audio duration (s) `9.267`.
Observed output audio duration 4.72–9.76 s.

| Client concurrency | Valid requests | End-to-end latency p50 | End-to-end throughput | Mean end-to-end latency | Max end-to-end latency | Batch wall time |
| ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| 1 | 5 | 1.616 s | 0.601 req/s | 1.660 s | 1.832 s | 8.314 s |
| 4 | 8 | 2.504 s | 1.495 req/s | 2.378 s | 2.905 s | 5.352 s |

In the measurement, concurrency 1 submitted 5 and kept 5, concurrency 4 submitted 8 and kept 8. All measured requests succeeded. P50 summarizes the small samples shown in the table.
