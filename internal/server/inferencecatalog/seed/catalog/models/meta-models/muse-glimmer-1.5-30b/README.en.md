# Muse Glimmer 1.5 30B

Meta's 29.6B dense multimodal reasoning model supporting text and image inputs, up to 1M context length, tool calling, and chain-of-thought reasoning. Its 52-layer architecture interleaves 39 sliding-window attention layers (window 2048) with 13 full-attention layers (2 KV heads) and pairs with an official DFlash-2 block-diffusion draft model (`meta-models/Muse-Glimmer-1.5-30B-assistant`), making it well suited for local developer coding and agentic tool-use workflows.

## Profiles

| Profile | Target hardware | Engine | Quantization | Notes |
|---|---|---|---|---|
| `bf16-vllm-ppu-810e-dflash2` | 1 or 2 × T-Head PPU-ZW810E (96 GiB) | vLLM 0.34.0 | BF16 + DFlash-2 | **Recommended**: low-latency coding/agentic profile; lossless BF16 + DFlash-2 fits on 1 card (256K default, up to 1M on TP=2) with bundled 1.5 vision and `to=commentary` parser fixes |
| `bf16-vllm-ppu-810e` | 1 or 2 × T-Head PPU-ZW810E (96 GiB) | vLLM 0.34.0 | BF16 | Non-speculative baseline with full 1M native context out of the box on 1 or 2 cards |

## Benchmark results (T-Head PPU-ZW810E 96 GiB HBM3)

Recorded on 2026-12-20 with `swr.cn-southwest-2.myhuaweicloud.com/gpuworks/gpuworks-runner:hggc13.0-vllm0.34.0-r1` and the bundled `muse-glimmer-1.5-vllm.tar.gz` patch, using streaming requests at `temperature=0` (`--generation-config auto`, `--enable-prefix-caching`, `--limit-mm-per-prompt '{"image":4,"video":0}'`).

### Latency and throughput

| Configuration | Context / KV pool capacity | C=1 coding (512 tok avg) | C=1 code refactor (`reasoning_effort=low`, 1024 tok) | C=4 aggregate (256 tok) | Prefix cache hit (7,239 tok) |
|---|---|---|---|---|---|
| 1 × PPU-ZW810E · `bf16-vllm-ppu-810e` (baseline) | 1M / 1,517,216 tok (1.45× @ 1M) | 35.5 tok/s (TPOT 28.22 ms, TTFT 171.6 ms) | 35.8 tok/s (TPOT 27.92 ms) | 124.3 tok/s (32.4 tok/s/req) | — |
| 1 × PPU-ZW810E · `bf16-vllm-ppu-810e-dflash2` | 256K / 1,097,815 tok (4.19× @ 256K) | **90.8 tok/s** (2.56×, TPOT 11.09 ms, TTFT 200.8 ms) | **123.1–188.9 tok/s** (3.4×–5.3×, TPOT 5.29–8.12 ms) | **324.3 tok/s** (2.61×, 98.3 tok/s/req) | TTFT 3,082.7 ms → **149.4 ms** (20.6×) |
| 2 × PPU-ZW810E (TP=2) · `bf16-vllm-ppu-810e` (baseline) | 1M / 7,247,154 tok (6.91× @ 1M) | 59.5 tok/s (TPOT 16.81 ms, TTFT 109.1 ms) | 59.2 tok/s (TPOT 16.90 ms) | 200.6 tok/s (52.2 tok/s/req) | — |
| 2 × PPU-ZW810E (TP=2) · `bf16-vllm-ppu-810e-dflash2` | 256K default; verified up to 1M / 6,806,462 tok (6.49× @ 1M) | **147.4 tok/s** (2.48×, peak 164.3 tok/s, TPOT 6.84 ms, TTFT 120.3 ms) | **195.3–306.5 tok/s** (3.3×–5.2×, TPOT 3.26–5.12 ms) | **482.0 tok/s** (2.40×, 151.0 tok/s/req) | TTFT 1,720.1 ms → **104.0 ms** (16.5×) |

> Notes: The C=1 coding 3-run averages use default reasoning effort (mean DFlash-2 acceptance length 3.2–7.2 tokens/step). The code refactor range reflects two 1024-token Python refactoring prompts at `reasoning_effort=low`. Disabling video encoder warmup (`video:0`) frees 5.21 GiB of KV memory on 1 card (14.96 → 20.17 GiB) and 7.03 GiB on 2 cards (45.11 → 52.14 GiB).

### Functional checks

- **Tool calling & `to=commentary` surfacing**: both streaming and non-streaming requests return structured `tool_calls`, separated `reasoning`, user-facing commentary in `content`, and populated `completion_tokens_details.reasoning_tokens`.
- **1.5 multimodal vision**: with `use_ij_pos_encoding` backported, both 1-card and 2-card deployments accurately identify image content.
- **Long-context retrieval**: 32K (33,192-token) needle-in-a-haystack retrieval passes on both 1-card and 2-card deployments.

## Known limitations

- **No NVFP4 profile on PPU-ZW810E**: `vllm-sail` in `hggc13.0-vllm0.34.0-r1` does not implement `_C::marlin_gemm` on PPU (SM 8.0), which `W4A16_NVFP4` relies on. Because PPU-ZW810E provides 96 GiB HBM3 per card, lossless BF16 + DFlash-2 already fits on a single card with 1.10M KV cache tokens.
- **TP degrees restricted to 1 or 2**: the model has 2 KV heads (`num_key_value_heads: 2`), so TP=1 and TP=2 avoid KV head replication overhead.
- **Video disabled by default**: `--limit-mm-per-prompt '{"image":4,"video":0}'` skips the 76,800-token video encoder warmup budget to maximize KV cache capacity; remove or override it if video input is needed.
- **DFlash-2 concurrency cap**: `--max-num-seqs 64` avoids a vLLM 0.34 DFlash-2 warmup bug at higher default sequence caps.
