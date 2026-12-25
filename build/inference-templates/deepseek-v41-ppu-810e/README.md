# DeepSeek-V4.1-Flash SM 8.0 runtime adapter for PPU-ZW810E

## Output

Builds the deterministic runtime asset archive:

- `internal/server/inferencecatalog/seed/catalog/models/deepseek-ai/deepseek-v4.1-flash-1214/assets/dsv41-ppu-sm80.tar.gz`

Unpacked to `/opt/gpuworks/dsv41-ppu-sm80` and loaded via `PYTHONPATH=/opt/gpuworks/dsv41-ppu-sm80`.

## Target model and specs

Used by the PPU-ZW810E SGLang specs of `deepseek-ai/deepseek-v4.1-flash-1214`:

- `w4a8-sglang-ppu-810e-tp8-dspark` (enables BF16 dense dequantization, load-time MSE-clipped W4A8 MoE, and small-batch `wo_a` `F.linear` projection)
- `fp4-sglang-ppu-810e-tp8-1m` (enables BF16 dense dequantization, keeping native MXFP4 W4A16 MoE)

On T-Head PPU-ZW810E (compute capability 8.0):

1. `GPUWORKS_PPU_SM80_BF16_DENSE=1` (default): disables Marlin auto-selection for `[32, 32]` MXFP8 dense projections (which otherwise fail thread-config checks on SM 8.0), dequantizes those dense weights once at load time to BF16, drops the FP8/scale tensors, and runs `torch.nn.functional.linear` on PPU BF16 Tensor Cores (acblas).
2. `GPUWORKS_PPU_SM80_W4A8_MOE=1` (opt-in): converts routed MXFP4 (E2M1 + UE8M0) MoE experts at load time on GPU into MSE-optimal per-channel signed INT4 (`[-8, 7]`, packed low-nibble first, preprocessed via `deep_gemm.preprocess_a8w4_weight`) and routes `grouped_gemm_nt_bf16i4bf16_{masked,nopad}` to PPU DeepGEMM's SM 8.0 INT8xINT4 kernels (`m_grouped_gemm_int8_int4_bf16_nt_{masked,nopad}`) with online `deep_gemm.per_token_cast_to_int8` activation quantization.
3. `GPUWORKS_PPU_SM80_WO_A_LINEAR=1` (opt-in): wraps `sglang.srt.models.deepseek_v4._apply_wo_a_bf16_matmul` so contiguous `G=1`, `T<=64` BF16 decode projections execute via `torch.nn.functional.linear` instead of transposed `torch.bmm` (zero extra VRAM, zero JIT overhead).

## Rebuild and test

Run from the repository root:

```sh
python3 build/inference-templates/deepseek-v41-ppu-810e/build.py
python3 -B -m unittest discover -s build/inference-templates/deepseek-v41-ppu-810e -p 'test_*.py'
python3 build/inference-templates/deepseek-v41-ppu-810e/build.py --check
```

## Validation

Validated on 8 × T-Head PPU-ZW810E (96 GiB HBM3 per card, SM 8.0) with `gpuworks/gpuworks-runner:hggc13.0-sglang0.5.23-r1` on 2026-12-14.
