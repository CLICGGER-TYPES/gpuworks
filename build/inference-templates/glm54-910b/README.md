# GLM-5.4 Ascend 910B (Atlas A2) DFlash2 & Triton Optimization Asset

## Output

- `internal/server/inferencecatalog/seed/catalog/models/zai-org/glm-5.4/assets/runtime-910b-dflash2.tar.gz`

## Target Model & Specs

- Model: `zai-org/glm-5.4`
- Specs:
  - `w4a8-vllm-ascend-910b-tp8-dflash2` (primary latency / balanced profile: TP8 + EP8 + DFlash2 K=7, `draft_tp=1`)
  - `w4a8-vllm-ascend-910b-tp8` (standard W4A8 profile without speculative draft)

The archive unpacks `apply.py` and seven SHA-256-checked unified diffs to
`/opt/gpuworks/glm54-910b` and runs `apply.py` during `pre_start_script` before
`vllm serve` starts:

1. **DFlash2 target support for GLM-5.4 (`models/glm54/{config,model,multimodal,cache_config}.py`, `worker/v2/model_runner.py`)**:
   - Enables `speculative_config.method == "dflash"` on `glm_loop_text` (`GlmLoopForConditionalGeneration`).
   - Captures `aux_hidden_states` at configured loop-execution slot IDs (`[82, 88, 94, 100, 106]`) with safe cloning before in-place residual layernorm mutation.
   - Implements `SupportsEagle3` delegation on `Glm54ForConditionalGeneration`.
   - Allocates unaliased sliding-window KV cache groups for DFlash2 draft layers alongside GLM-5.4's native MLA/window cache pools.
   - Adds `glm_loop_text` to `can_skip_spec_cpu_length_sync`.
2. **Replicated `draft_tensor_parallel_size=1` + Fused 48-Core SRAM-Hoisted Triton Grouped Conv (`models/qwen3_dflash2.py`)**:
   - Supports replicated DFlash2 draft layers (`disable_tp=True`) under TP8 target parallelism, solving `num_key_value_heads=12 % 8 != 0` and eliminating all 10 AllReduce collectives in the 5-layer draft model.
   - Replaces the 12-op PyTorch 2-tap grouped convolution (`_grouped_conv`) with a single fused Ascend Triton kernel (`_grouped_conv_2tap_kernel`) using a 1D 48-block grid with SRAM-hoisted base coefficients (`109.1 us -> 8.5 us` at N=8, `111.6 us -> 21.7 us` at N=64).
3. **Fused Ascend Triton Local-Expert Top-K Masking (`ops/fused_moe/token_dispatcher.py`)**:
   - Replaces per-layer `expert_map[topk_ids] != -1` indexing + multiplication + BF16 cast (`IndexCheck + Index + NotEqual + Cast + Mul + Cast`, `21.2 us` x 103 MoE layers) with a single bitwise-identical Triton kernel (`_mask_local_topk_bf16_kernel`, `1.8 us`), saving ~2.0 ms/step across all batch sizes.

## Rebuild & Check

```bash
python3 -B build/inference-templates/glm54-910b/build.py
python3 -B build/inference-templates/glm54-910b/build.py --check
python3 -B -m unittest discover -s build/inference-templates/glm54-910b -p 'test_*.py'
```

After rebuilding, update the SHA-256 and `size_bytes` in
`internal/server/inferencecatalog/seed/catalog/models/zai-org/glm-5.4/model.yaml`.

## Verification

- Verified on 2026-12-23 on a single-node 8 x Ascend 910B2 (64 GiB HBM2e, full-mesh HCCS, aarch64) with image
  `quay.io/atlas-ci/vllm-atlas-temp@sha256:f1fb0bd533108eff2ad282735fd8c7a63173b2c4bcc93a4206a5dce79d03678f`
  (`vllm-ascend` GLM-5.4 build, CANN `9.3.0.P257`, Python 3.12).
