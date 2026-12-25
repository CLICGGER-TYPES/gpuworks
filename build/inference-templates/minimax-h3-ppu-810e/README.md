# MiniMax-H3 on T-Head PPU-ZW810E Runtime Overlay

## Output Artifact

Builds the deterministic runtime overlay asset:

`internal/server/inferencecatalog/seed/catalog/models/minimaxai/minimax-h3/assets/minimax-h3-ppu-810e.tar.gz`

## Target Model & Specs

Used by the T-Head PPU-ZW810E specs of `minimaxai/minimax-h3`:

- `bf16-sglang-ppu-810e-fasth3-8x` (8 GPUs, `TP1 x USP8`, static-fused FastH3 4-step + SM 8.0 Triton VSA-H3 `sparsity=0.8`)
- `bf16-sglang-ppu-810e-fasth3-4x` (4 GPUs, `TP2 x USP2`, static-fused FastH3 4-step + SM 8.0 Triton VSA-H3 `sparsity=0.8`)
- `bf16-sglang-ppu-810e-8x` (8 GPUs, `TP1 x USP8`, original 50-step BF16 + SM 8.0 Triton VSA-H3 `sparsity=0.8` + Cache-DiT TaylorSeer)

## What It Contains

- `apply_patch.py`: idempotent startup patches for SGLang 1.0.0 on PPU-ZW810E (SM 8.0):
  1. Native `flash_attn 2.8.2` fallback in `flash_attention_v3.py` when `sgl_fa3` is unavailable.
  2. Skip globally disabled `SDPBackend.CUDNN_ATTENTION` in `minimax_h3_vae_cuda_opt.py`.
  3. OpenAI `/v1/videos` compatibility in `video_adapter.py` so Playground requests (`size`, `seconds`, `input_reference`) automatically lower to canonical MiniMax-H3 `task`/`target`/`conditions` with `GPUWORKS_H3_DEFAULT_STEPS` default step count, while native SGLang requests pass through unchanged.
- `fuse_fasth3.py`: idempotent offline fusion of `FastVideo/FastVideo-FastH3-4-step-Preview-v1-LoRA` (`dense-datafree/adapter_model.safetensors`, 343 DiT tensors) into cached `/var/cache/fasth3/FL2VA` shards with SHA-256 cache reuse and symlinked non-DiT components.

## How to Rebuild & Test

```bash
python3 build/inference-templates/minimax-h3-ppu-810e/build.py
python3 -m unittest discover -s build/inference-templates/minimax-h3-ppu-810e -p "test_*.py"
```

## Verification

- **Hardware**: T-Head PPU-ZW810E (96 GiB HBM3, SM 8.0, PPU SDK 2.2.2, single-socket 8-card / single-ICN-clique 4-card domains)
- **Runner Image**: `gpuworks/gpuworks-runner:hggc13.3-sglang1.0.0-r2`
- **Date**: 2026-12-25
- **Verified Results (`1344x768` H.264 24 fps + 32 kHz stereo AAC, warm)**:
  - `bf16-sglang-ppu-810e-fasth3-8x`: `5s` in `16.58 s`, `8s` in `30.38 s`, `15s` in `67.19 s`; `864x480` `15s` in `20.66 s` (peak `83.4–86.8 GiB/GPU`); both `t2va` and first-frame `fl2va` verified.
  - `bf16-sglang-ppu-810e-fasth3-4x`: `5s` in `30.94 s`, `8s` in `63.64 s`, `15s` in `136.53 s`; `864x480` `5s/15s` in `12.88 s / 42.13 s` (peak `57.9–65.7 GiB/GPU`).
  - `bf16-sglang-ppu-810e-8x`: 50-step native BF16 + VSA-H3 + Cache-DiT TaylorSeer, `5s` in `58.61 s`, `8s` in `106.91 s` (peak `82.7–84.6 GiB/GPU`).
