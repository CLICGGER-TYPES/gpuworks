# vLLM-Ascend (`v0.32.0rc1` & `v0.34.0rc1`) Long-Context & KV-Offload Fixes (Ascend 910B)

Opt-in build fixes for `cann9.2-910b-vllm0.32.0rc1` and `cann9.3-910b-vllm0.34.0rc1` candidate images (enabled via `ARG ASCEND_VLLM_LONGCTX_FIXES=1` in `build/runner-images/cann/Dockerfile.vllm`; default `0` leaves existing immutable `r1` recipes untouched).

## Components

1. **General Python V5 Runtime Hook (`sitecustomize_general_v4.py`):**
   - Installed via `gpuworks_vllm_ascend_general_v4.pth` in `site-packages` (cannot be shadowed by an earlier `sitecustomize.py` on `sys.path`).
   - Pre-AllGather INT8 dynamic quantization for `PrepareAndFinalizeWithAllGather` (DP, PCP, and EP-SP with rank-consistent global token count + `can_pre_quant` guard to prevent EP collective deadlocks, delegating `replace_allreduce=True` to upstream).
   - Pipelined async scale + token AllToAllV in `TokenDispatcherWithAll2AllV`.
   - Topology-aware PCP ALLGATHER / DP ALLTOALL MoE communication selector.
   - DSpark EPLB compatibility fix + deadlock-free (`dp_size == 1`) non-final prefill chunk skip.
   - `quantize_indexer_query` Triton `BLOCK_ROWS=32`.
   - Opt-in `NPUCommunicator.all_reduce` PCIe IPC P2P/12-bit BF16 Lossless Push hook (`PATCH_PCIE_P2P_AR=1`, `<= 8 MiB` default) with automatic PCIe-vs-HCCS detection and graceful HCCL fallback.

2. **AscendC `VllmAscendQuantLightningIndexerV2` — QLI v8 (`ascendc_qli_v8/`):**
   - Auto-selected via strict zero-fuzz `patch -p1 -F0 --force` against `csrc/attention/quant_lightning_indexer_v2/op_kernel/arch22/` (preserving upstream CANN-2.0 license headers intact):
     - **`ascendc_qli_v8_v032.patch` (`v0.32.0rc1` / CANN 9.2):** 4-slot L0C (`32 KB/slot`), double-buffered `cQK[0/1]`, monotonic dual-slot `cWS` (`wsCSlotIdx_ & 1`) + overlapped `l0bS[0/1]` across sub-rows eliminating mid-block FIX stalls for `G=32` (+34.2% vs QLI v7, +21.8% vs stock), 2-slot Key L1 (`32 KB`), fast `kCacheBlockSize == 128` shift-only PA DMA, and `mode=2` two-level bitmap skip (`4.7x` at 128K, `15.4x` at 512K) strictly within `HOST_USER_WS_PER_CORE_ARCH22` (`4,326,400 B/AIC`) and `s2BaseSize == 2048`.
     - **`ascendc_qli_v8_v034.patch` (`v0.34.0rc1` / CANN 9.3):** Fixes upstream's rolling `prefetchNextK` guard (which was disabled whenever `kCacheBlockSize == 128`), adds fast shift-only `kCacheBlockSize == 128` PA DMA, and ports the DMA-backed `mode=2` two-level bitmap skip for `!hasCandidateBlockLength_` (`6.9x` faster at 512K, `2.0x` at 128K) while preserving upstream's `candDriven` and LD split-core paths.

3. **AscendC `FusedQuantLightningIndexerManage` — FQLIM v1 Stage 3b (`ascendc_fqlim_v1/ascendc_fqlim_v1.patch`):**
   - Minimal unified diff applied strictly via `patch -p1 -F0 --force` against `csrc/attention/fused_quant_lightning_indexer_manage/op_kernel/` on BOTH `v0.32.0rc1` and `v0.34.0rc1` (preserving upstream CANN-2.0 license headers intact).
   - Union Vector Core register-only binary-tree merge (`MergeManySortedUb`, including single-list dedup/`-1` filtering), `__ubuf__` pointer access, empty-chunk skip (`ReduceMin<float>`), and bulk DMA eviction/insertion.
   - Cube Core `64x256` K-reuse tiling, L0A `Q+W` pinning, `LoadData2D` transpose, and guards for `blkCnt == 0` / `gSize > 64`.

4. **Correctness Verification (`tests/test_ascendc_kernels_correctness.py`):**
   - Self-contained Ascend 910B kernel correctness regression suite: independent PyTorch FP32 reference checks for both `G=64` and `G=32` QLI v8 (`mode=1/2/3`, `cmp_ratio=1/2`, varlen batches, and duplicate-candidate R11 leak fallback) + official upstream `pytest test_fused_quant_lightning_indexer_manage.py`.
