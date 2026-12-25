# Hy4.1-Flash vLLM-Ascend Runtime Patch for Ascend 910B (CANN 9.3)

## Output

Builds the deterministic runtime asset archive:

- `internal/server/inferencecatalog/seed/catalog/models/tencent/hy4.1-flash/assets/hy41-flash-ascend-910b.tar.gz`

Unpacked to `/opt/gpuworks/hy41-flash-ascend-910b` and applied before launch via `python3 /opt/gpuworks/hy41-flash-ascend-910b/apply_patch.py`.

## Target model and specs

Used by the Ascend 910B vLLM-Ascend specs of `tencent/hy4.1-flash` (`gpuworks/Hy4.1-flash-w4a8-Ascend`, 220B LatentMoE + Group-16 INT8 63.5B Engram + 0.43B ViT + 0.85B DFly2.1):

- `w4a8-vllm-ascend-910b-tp8-dfly21`
- `w4a8-vllm-ascend-910b-tp4-dfly21`
- `w4a8-vllm-ascend-910b-tp8-throughput`

## What it does

1. **Ascend 910B2 Triton fused kernels (`vllm_ascend/ops/triton/hy_v4_flash/opt910b_kernels.py`)**:
   - `fused_clamped_swiglu_quant_910b`: fuses clamped SwiGLU (`limit=10.0`) + dynamic INT8 quantization into a single kernel across all 41 MoE layers (`2.24x–3.84x` faster, `cos=0.999975`), replacing CANN 9.3 `grouped_matmul_swiglu_quant_v2(..., swiglu_limit=10.0)` which zeroes/NaNs outputs on 910B2.
   - `gather_hbm_int8_engram_910b`: bit-exact (`0.00e+00`) fused HBM-resident Group-16 INT8 Engram lookup + dequantization for `cpu_offload=False`, paired with batched single-D2H/H2D CPU INT8 Engram gather for `cpu_offload=True`.
   - `fused_ihc_pre_910b` & `fused_ihc_post_910b`: fused decode iHC pre/post kernels (1.40x–2.75x faster than eager) while unlocking CANN native `npu_mhc_pre` for prefill (`tokens >= 128`).
   - `gather_kv_576_from_pages`: direct 576-column paged KV gather skipping negative sentinels with strict bounds guards (1.50x–10.58x faster than eager).
   - `expand_sorted_groups_910b` & `expand_sorted_group_ids_910b`: 192 KiB UB-safe tiled int32 sparse group expansion (3.64x–9.44x faster than eager).
   - `fused_mla_softmax_sink_910b`: single-kernel fixed-K and arbitrary-K 2-pass mask + scale + sink + softmax + BF16 cast for both 42 target layers and 5 DFly2.1 draft layers (1.60x–5.40x faster).
   - `write_kv_910b`: direct paged KV cache writer for SWA (576) and Sparse (716+pad) layers (3.09x–5.01x faster).
2. **ModelSlim W4A8_DYNAMIC & 910B correctness / performance optimizations (`patches/hy41_ascend_910b.patch`)**:
   - Fixes two upstream CANN 9.3 clamped-SwiGLU MoE / shared-expert correctness issues on 910B2 (`_ClampedW4A8IntMoE` routing for `AscendW4A8DynamicFusedMoEMethod`, and disabling incompatible `A8_INT_FUSED` OAI-interleaved clamped activation on non-clamped `AscendSharedExperts`).
   - Unlocks `fused_engram_hashes` on 910B2 up to `MAX_FUSED_QUERY_LEN=8` with `do_not_specialize=["OUT_LAYER_STRIDE","NREQ","NTOK"]` and fixed `PAD_BLOCK=1024`, eliminating `DecodeHashGraph` runtime captures and per-batch Triton recompiles.
   - Enables cross-layer attention geometry reuse across all 42 layers, TND varlen zero-KV-gather `npu_fusion_attention` for multi-request fresh prefill, TP-sharded sparse prefill indexing (`chunk=64`), Triton `apply_indexpool_rope_factors`, and CANN 9.3 `GatherElementsV2` UB-OOB workaround (`torch.where`).
   - Fixes DFly 2.1 `vllm` / `vllm-ascend` API alignment and uninitialized `target_reuse.py` snapshot buffers, adds Batched LM Head across draft steps, unlocks `K` up to 7 draft slots, and wires fused DFly softmax-sink.

## Verification

Verified on 2026-12-25 on 8x and 4x Ascend 910B2 (64 GiB HBM2e, HCCS, aarch64, CANN 9.3.0) with `gpuworks/gpuworks-runner:cann9.3-910b-vllm0.35.0.dev2-r2` and `gpuworks/Hy4.1-flash-w4a8-Ascend`:

- **8x 910B2 DFly 2.1 (`K=5`, HBM Engram)**: `22.62 GiB/card` weights, `1,469,779` native BF16 KV tokens (`1.40x` 1M), `112.5 tok/s` JSON (`3.10x`), `90.8 tok/s` math, `85.3 tok/s` code, `125.7 tok/s` GSM8K peak (`140.9` at `K=7`), `345.1 tok/s` at `C=32`, `80,132 tok/s` 128K warm prefix hit, `12/12` GSM8K-12, `5/5` NIAH 4K–128K, reasoning/tools/vision `3/3 PASS`.
- **4x 910B2 DFly 2.1 (`K=5`, CPU Engram)**: `23.56 GiB/card` weights, `1,415,679` native BF16 KV tokens (`1.35x` 1M), `91.7 tok/s` JSON, `76.7 tok/s` math, `65.3 tok/s` code, `12/12` GSM8K-12, `289.6 tok/s` at `C=32`.
- **8x 910B2 Throughput (No-DFly, HBM Engram)**: `21.70 GiB/card` weights, `1,461,982` native BF16 KV tokens (`1.39x` 1M), `36.6 tok/s` C=1, `481.0 tok/s` steady at `C=32`, `684.8 tok/s` steady at `C=64`, `1,173.3 tok/s` steady aggregate at `C=128`.

## Rebuild and test

Run from the repository root:

```sh
python3 -B build/inference-templates/hy41-flash-ascend-910b/build.py
python3 -B build/inference-templates/hy41-flash-ascend-910b/build.py --check
python3 -B -m unittest discover -s build/inference-templates/hy41-flash-ascend-910b -p 'test_*.py'
```
