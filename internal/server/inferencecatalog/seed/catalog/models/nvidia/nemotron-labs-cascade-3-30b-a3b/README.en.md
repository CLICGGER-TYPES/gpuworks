# NVIDIA Nemotron Labs Cascade 3 30B A3B

NVIDIA's 30B total / 3B active hybrid Mamba-2 + Attention + MoE reasoning model (52 layers: 23 Mamba-2, 23 non-gated ReLU² MoE, and 6 Attention layers), supporting up to 1M context length, chain-of-thought reasoning, and tool calling for coding and agentic workflows.

## Profiles

| Profile | Target hardware | Engine | Quantization | Key flags |
|---|---|---|---|---|
| `bf16-vllm-nvidia-general` | Ampere+ NVIDIA GPUs (e.g. 4 × RTX 3090) | vLLM 0.34.0 | BF16 | `--mamba-ssm-cache-dtype float32`, `--enable-prefix-caching`, `--async-scheduling`, `--max-num-batched-tokens 8192`, `--reasoning-parser nemotron_v3`, `--tool-call-parser qwen3_coder` |

## Benchmark results

Recorded on 2026-12-19 (UTC+8) on 4 × GeForce RTX 3090 (24 GiB per GPU, TP=4) running `vLLM 0.34.0` (`cuda13.0-vllm0.34.0-r1`, 64K context window):

- **Single-stream decode**: **190.2–193.3 tok/s** (chat), **191.1–193.0 tok/s** (code), **191.1–192.5 tok/s** (math); enabling `--async-scheduling` and `--max-num-batched-tokens 8192` lowers TTFT from 47.5–53.6 ms to **39.7–43.1 ms** (-26%)
- **Concurrent aggregate throughput**: C=1 **185.2–186.5 tok/s** (192.6 tok/s/user) → C=4 **466.3–468.2 tok/s** (123.3 tok/s/user, TTFT p50 117–125 ms) → C=8 **775.2–789.0 tok/s** (103.2–105.1 tok/s/user, TTFT p50 164–165 ms)
- **Long-context prefill & flat decode**: tuning lifts 16K prefill from 7,311 to **7,745 tok/s** and 32K prefill from 7,437 to **8,527 tok/s** (+14.7%); decode stays flat at **191.5–198.9 tok/s** across 4K/16K/32K with 100% NIAH pass
- **Functional checks**: parallel tool calling (`qwen3_coder`) passed (2/2), `nemotron_v3` reasoning parsing passed

## Known limitations

- Cascade 3 uses non-gated `relu2` MoE experts (`is_act_and_mul=False`). Upstream `vllm-ascend 0.34.0rc1` does not yet implement non-gated `FusedMoE` on Ascend NPU, so this built-in template currently targets NVIDIA CUDA GPUs only.
- Mamba-2 SSM cache stays in `float32` (`--mamba-ssm-cache-dtype float32`) to preserve numerical stability across long contexts.
