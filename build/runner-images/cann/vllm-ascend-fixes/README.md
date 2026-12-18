# vLLM-Ascend `v0.32.0rc1` Long-Context & KV-Offload Fixes (Ascend 910B)

Opt-in build fixes for `cann9.2-910b-vllm0.32.0rc1` candidate images (enabled via `ARG ASCEND_VLLM_LONGCTX_FIXES=1` in `build/runner-images/cann/Dockerfile.vllm`; default `0` leaves existing immutable `r1` recipes untouched).

## Components

1. **General Python V4 Runtime Hook (`sitecustomize_general_v4.py`):**
   - Installed via `gpuworks_vllm_ascend_general_v4.pth` in `site-packages` (cannot be shadowed by an earlier `sitecustomize.py` on `sys.path`).
   - Pre-AllGather INT8 dynamic quantization for `PrepareAndFinalizeWithAllGather` (DP, PCP, and EP-SP with rank-consistent global token count + `can_pre_quant` guard to prevent EP collective deadlocks, delegating `replace_allreduce=True` to upstream).
   - Pipelined async scale + token AllToAllV in `TokenDispatcherWithAll2AllV`.
   - Topology-aware PCP ALLGATHER / DP ALLTOALL MoE communication selector.
   - DSpark EPLB compatibility fix + deadlock-free (`dp_size == 1`) non-final prefill chunk skip.
   - `quantize_indexer_query` Triton `BLOCK_ROWS=32`.

2. **AscendC `VllmAscendQuantLightningIndexerV2` — QLI v7 Stage 7b (`ascendc_qli_v7/ascendc_qli_v7.patch`):**
   - Minimal unified diff applied strictly via `patch -p1 -F0` against `csrc/attention/quant_lightning_indexer_v2/op_kernel/arch22/` (preserving upstream CANN-2.0 license headers intact).
   - 4-slot L0C (`32 KB/slot`), 4-slot L0B (`16 KB/slot`), 8-slot dual-bank sL1, 2-slot Key L1 (`32 KB`), 128-token `S2_L0`, non-colliding Ascend 910B Event IDs, batched `MAX_WS_ROWS_PER_SLOT = 4` L0C flush supporting `G=32` (`totalRows=8`) as well as `G=64`, and `mode=2` two-level bitmap gated strictly within `op_host`'s allocated arch22 user workspace budget (`4,326,400 B/AIC`) and `s2BaseSize == 2048`.

3. **AscendC `FusedQuantLightningIndexerManage` — FQLIM v1 Stage 3b (`ascendc_fqlim_v1/ascendc_fqlim_v1.patch`):**
   - Minimal unified diff applied strictly via `patch -p1 -F0` against `csrc/attention/fused_quant_lightning_indexer_manage/op_kernel/` (preserving upstream CANN-2.0 license headers intact).
   - Union Vector Core register-only binary-tree merge (`MergeManySortedUb`, including single-list dedup/`-1` filtering), `__ubuf__` pointer access, empty-chunk skip (`ReduceMin<float>`), and bulk DMA eviction/insertion.
   - Cube Core `64x256` K-reuse tiling, L0A `Q+W` pinning, `LoadData2D` transpose, and guards for `blkCnt == 0` / `gSize > 64`.

4. **Correctness Verification (`tests/test_ascendc_kernels_correctness.py`):**
   - Self-contained Ascend 910B kernel correctness regression suite: independent PyTorch FP32 reference checks for both `G=64` and `G=32` QLI v7 (`mode=1/2/3`, `cmp_ratio=1/2`, varlen batches, and duplicate-candidate R11 leak fallback) + official upstream `pytest test_fused_quant_lightning_indexer_manage.py`.
