# GLM-5.4 Ascend 910B (Atlas A2) DFlash2 & Triton Optimization Asset

## Output

- `internal/server/inferencecatalog/seed/catalog/models/zai-org/glm-5.4/assets/runtime-910b-dflash2.tar.gz`

## Target Model & Specs

- Model: `zai-org/glm-5.4`
- Specs:
  - `w4a8-vllm-ascend-910b-tp8-dflash2` (primary latency / balanced profile: TP8 + EP8 + DFlash2-TP8 K=7, 101.5K HBM L1 + 215.1K Host DRAM L2 native KV offload)
  - `w4a8-vllm-ascend-910b-tp8-dcp8-dflash2` (128K ultra-long-context profile: TP8 + EP8 + DCP8 + DFlash2 K=7, 241.5K pure HBM KV)
  - `w4a8-vllm-ascend-910b-tp8-mtp` (high-throughput built-in NextN MTP profile)
  - `w4a8-vllm-ascend-910b-tp8` (standard W4A8 profile without speculative draft)

The archive unpacks `apply.py` and nine SHA-256-checked unified diffs to
`/opt/gpuworks/glm54-910b` and runs `apply.py` during `pre_start_script` before
`vllm serve` starts:

1. **DFlash2 target support & native KV offload whitelist (`models/glm54/{config,model,multimodal,cache_config}.py`, `worker/v2/model_runner.py`)**:
   - Enables `speculative_config.method == "dflash"` on `glm_loop_text` (`GlmLoopForConditionalGeneration`) and allows `OffloadingConnector` / `AscendOffloadingConnector` in `_validate_glm54_transfer`.
   - Captures `aux_hidden_states` at configured loop-execution slot IDs (`[82, 88, 94, 100, 106]`) with safe cloning before in-place residual layernorm mutation.
   - Implements `SupportsEagle3` delegation on `Glm54ForConditionalGeneration`.
   - Allocates unaliased sliding-window KV cache groups for DFlash2 draft layers alongside GLM-5.4's native MLA/window cache pools.
   - Adds `glm_loop_text` to `can_skip_spec_cpu_length_sync`.
2. **DFlash2 `draft_tp=1` fallback & Fused 48-Core SRAM-Hoisted Triton Grouped Conv (`models/qwen3_dflash2.py`, `worker/v2/spec_decode/dflash/speculator.py`)**:
   - Supports replicated DFlash2 draft layers (`disable_tp=True`, used by the `DCP=8` profile) alongside native TP8 draft sharding (`12 -> 24` KV-head expansion in `pre_start_script`, used by the primary `DFlash2-TP8` profile).
   - Replaces the 12-op PyTorch 2-tap grouped convolution (`_grouped_conv`) with a single fused Ascend Triton kernel (`_grouped_conv_2tap_kernel`) using a 1D 48-block grid with SRAM-hoisted base coefficients (`109.1 us -> 8.5 us` at N=8, `111.6 us -> 21.7 us` at N=64).
   - Eliminates redundant draft metadata rebuilds in FULL ACLGraph mode.
3. **Fused Ascend Triton Local-Expert Top-K Masking (`ops/fused_moe/token_dispatcher.py`)**:
   - Replaces per-layer `expert_map[topk_ids] != -1` indexing + multiplication + BF16 cast (`IndexCheck + Index + NotEqual + Cast + Mul + Cast`, `21.2 us` x 103 MoE layers) with a single bitwise-identical Triton kernel (`_mask_local_topk_bf16_kernel`, `1.8 us`), saving ~2.0 ms/step across all batch sizes.
4. **Native Host DRAM KV Offload Block Sizing Fix (`distributed/kv_transfer/kv_pool/kv_offload/native/offloading_connector.py`)**:
   - Sums per-layer non-overlapping `KVCacheTensor` sizes (`offset == 0`, `layer_stride == 0`) when building `OffloadingConfig` so GLM-5.4's per-layer KV tensors do not under-report `worker_kv_bytes_per_block` by ~115x. Enables `--kv-offloading-backend native --kv-offloading-size 128` (`215,141` Host DRAM L2 tokens on top of `101,534` HBM L1 tokens = `316,675` total hierarchical KV pool).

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
