# Hy4.1-Flash SGLang 1.0.0 Runtime Patch for T-Head PPU-ZW810E (SM 8.0)

## Output

Builds the deterministic runtime asset archive:

- `internal/server/inferencecatalog/seed/catalog/models/tencent/hy4.1-flash/assets/hy41-flash-ppu-810e.tar.gz`

Unpacked to `/opt/gpuworks/hy41-flash-ppu-810e` and applied before launch via `python3 /opt/gpuworks/hy41-flash-ppu-810e/apply_patch.py`.

## Target model and specs

Used by all three T-Head PPU-ZW810E SGLang specs of `tencent/hy4.1-flash` (`Tencent-Hunyuan/Hy4.1-flash-INT4`, 220B LatentMoE + 63.5B Engram + 0.43B ViT + 0.85B DFly2.1):

- `int4-sglang-ppu-810e-tp8-dfly21`
- `int4-sglang-ppu-810e-tp4-dfly21`
- `int4-sglang-ppu-810e-tp8-throughput`

## What it does

1. **Hy4.1-Flash & DFly2.1 architecture support on SGLang 1.0.0**:
   - Installs `HYV4FlashForConditionalGeneration` (42-layer hybrid DSA/SWA LatentMoE + 4-layer Engram + ViT MRoPE), `HYV4FlashDFly` (DFly2.1 with `logit_correction`, `confidence_head`, and private `lm_head`), `dfly_worker_v2`, and `hunyuan` reasoning/tool-call parser updates.
   - Applies clean unified-diff hunks for compressed-tensors mixed-precision config flattening (`_flatten_config_groups`), `ignore_unmatched_layers`, fused packed INT4 expert loading, `FlashIndexPool` ring-buffer KV budget reservation, and DSA backend paged-MQA schedule skipping.
2. **Bit-exact SAIL DeepGEMM W4A16 Marlin MoE (`SGLANG_SAIL_DEEPGEMM_MOE_TP_FUSED=0`)**:
   - Repacks official `compressed-tensors` `pack-quantized` INT4 routed experts (`group_size=128`, BF16 scales) into SAIL Marlin layout (`gptq_marlin_moe_repack`) with bit-exact 4x scale repetition (`group_size=128 -> 32`, `0.0000` max error, `1.000000` cosine) and dispatches through `m_grouped_gemm_w4a16_nopad` (1.65x–2.74x faster than fused W4A16 on PPU-ZW810E).
3. **SM 8.0 native FP8/INT4 linear dequantization & INT8 IndexPool**:
   - Converts block-FP8 (`128x128`) attention projections (`q_b_proj`, `o_proj`, `linear_gate`) and compact DFly2.1 W4AFP8 `logit_correction` linears on GPU at load time via a 256-entry IEEE E4M3FN lookup table into BF16 (`acblas` BF16 Tensor Cores).
   - Replaces SM 8.9+ `float8e4nv` instructions in `hy4_flash_indexpool.py` with symmetric INT8 (`[-127, 127]` + FP32 scale) so long-context sparse indexing runs natively on SM 8.0, plus short-context extend dense window bypass (`GPUWORKS_HY4_DENSE_INDEX_SKIP=1`).
4. **SM 8.0 single-pass fused iHC (`hy4_ihc_single_pass`)**:
   - Unlocks upstream single-pass split-K/tiled iHC kernels for `current_arch().major >= 8` (1.36x–2.21x faster than the unfused path on PPU-ZW810E).

## Verification

Verified on 2026-12-24 on 4x and 8x T-Head PPU-ZW810E (96 GiB HBM3, single-socket ICN) with `swr.cn-southwest-2.myhuaweicloud.com/gpuworks/gpuworks-runner:hggc13.3-sglang1.0.0-r1` and official `Tencent-Hunyuan/Hy4.1-flash-INT4`:

- **`int4-sglang-ppu-810e-tp8-dfly21` (8 GPUs, HBM Engram, `1,073,536` native BF16 KV tokens)**: `307.4 tok/s` JSON / `226.5 tok/s` Math / `192.1 tok/s` Code / `150.2 tok/s` Chat single-stream, `1,550.2 tok/s` E2E at C=64 (`1,707 tok/s` steady peak, `61.0 tok/s/req`), 4K–64K cold prefill `4,252–5,953 tok/s`, 4K–64K NIAH 4/4 PASS, reasoning/tool-calling/vision 3/3 PASS.
- **`int4-sglang-ppu-810e-tp4-dfly21` (4 GPUs, HBM Engram, `546,048` native BF16 KV tokens)**: `289.1 tok/s` JSON / `231.8 tok/s` Math single-stream, `768.2 tok/s` at C=16, `1,292.0 tok/s` E2E at C=64 (`1,445 tok/s` steady peak, `323 tok/s/GPU`), 16K cold prefill `5,689 tok/s`, 12/12 (100%) GSM8K-12, 4K–128K NIAH 5/5 PASS (136K prompt warm prefix `105,127 tok/s`), reasoning/tool-calling/vision 3/3 PASS.
- **`int4-sglang-ppu-810e-tp8-throughput` (8 GPUs, HBM Engram, No-DFly, `1,080,576` native BF16 KV tokens)**: `1,579.5 tok/s` at C=32 (`91.3 tok/s/req`), `2,004.0 tok/s` E2E at C=64 (`2,735 tok/s` steady peak), `2,704.5 tok/s` E2E at C=256 (`6,074.0 tok/s` steady-state decode peak, `4,600–5,664 tok/s` sustained, 14% KV usage).

## Rebuild and test

Run from the repository root:

```sh
python3 -B build/inference-templates/hy41-flash-ppu-810e/build.py
python3 -B build/inference-templates/hy41-flash-ppu-810e/build.py --check
python3 -B -m unittest discover -s build/inference-templates/hy41-flash-ppu-810e -p 'test_*.py'
```
