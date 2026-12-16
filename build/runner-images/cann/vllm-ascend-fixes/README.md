# vLLM-Ascend 0.32.0rc1 Long-Context Prefill & KV-Offload Fixes (`cann9.2-910b`)

This directory packages the verified Ascend 910B (`CANN 9.2`, `vllm-ascend v0.32.0rc1`) long-context prefill and KV-cache CPU offload optimizations for DeepSeek-V4.1-Flash (W4A8 and W8A8, colocated DP and PD-separated P/D), together with a turnkey correctness and performance test suite.

## Contents

| Path | Purpose |
|---|---|
| `ascendc_qli_v7/` | AscendC C++ kernel rewrite (**QLI v7 Stage 7b**) for `VllmAscendQuantLightningIndexerV2` (`npu_quant_lightning_indexer_v3`): unified diff (`ascendc_qli_v7.patch`) + 4 `arch22` headers. |
| `ascendc_fqlim_v1/` | AscendC C++ kernel rewrite (**FQLIM v1 Stage 3b**) for `FusedQuantLightningIndexerManage` (`npu_fused_quant_lightning_indexer_manage`, KV-cache CPU offload): unified diff (`ascendc_fqlim_v1.patch`) + 2 headers. |
| `sitecustomize_general_v4.py` | 6-fix general Python patchset for `vllm-ascend v0.32.0rc1` (W4A8 + W8A8, colocated + PD P/D, topology/batch-gated, zero Decode regression). |
| `install_vllm_ascend_fixes.py` | Idempotent installer for Python runtime hook + AscendC `opc` rebuild & installation (both normal and `_relocatable` binaries). |
| `tests/` | Turnkey 2-kernel correctness + performance regression suite (`test_qli_v2_correctness_perf.py`, `test_fused_qli_manage_correctness_perf.py`, `run_all_tests.sh`). |

## Summary of Optimizations & Hardware Verification (Ascend 910B4 / 910B3)

### 1. AscendC `VllmAscendQuantLightningIndexerV2` — QLI v7 Stage 7b
- **Root cause (`PipeUtilization` on 910B4, `S=128K`):** Baseline `mode=3/1` (`25.03 ms`) spent `70.3%` in `aic_fixpipe` (`53,248` fragmented `1 KB` `FixpResToGm` writes) and `66.0%` in `aic_mte1` (`Load3Dv2 enTranspose=1`); `mode=2` consumer (`29.23 ms` @ `128K`, `174.92 ms` @ `880K`) executed Cube+Vector on `98.2%` empty candidate tiles.
- **Fixes:**
  - True zero-bubble 4-pipe steady-state Cube pipeline (`S1G_L0=64, S2_L0=128`) with 4-slot `L0C` (`2×32 KB cQK + 2×32 KB cWS`), 4-slot `L0B` (`2×16 KB l0bK + 2×16 KB l0bS`), and 8-slot dual-bank `sL1`.
  - Permanent `L0A` pinning of `Q0..Q3` (`32 KB`) + `W0..W3` (`8 KB`) across the entire `S2` scan, `LoadData2D(ifTranspose=true)` replacing `Load3Dv2`, division-free inner loops, and `PA_BBND block_size=128` direct DMA.
  - 2-AIV parallel 2-level bitmap (tile + 1-to-1 `128-token` sub-block) lossless skip for `mode=2` gated by `uniqueFullSubs * 8 >= topk` (preserving exact R11 leak semantics) + `O(hit)` UB scatter mask.
- **Verified results (9/9 independent PyTorch FP32 reference PASS + 37/37 Golden bit-exact PASS):**
  - `S=128K`: `mode3` `25.03 → 19.55 ms` (**1.28×**), `mode2_clustered` `29.23 → 5.88 ms` (**4.97×**), `mode2_uniform` `25.03 → 21.13 ms` (**1.18×**)
  - `S=512K`: `mode3` `99.40 → 78.11 ms` (**1.27×**), `mode2_clustered` `103.61 → 6.07 ms` (**17.07×**), `mode2_uniform` `99.39 → 57.31 ms` (**1.73×**)
  - `S=880K`: `mode3` `170.76 → 134.17 ms` (**1.27×**), `mode2_clustered` `174.92 → 6.29 ms` (**27.80×**), `mode2_uniform` `170.71 → 95.70 ms` (**1.78×**)
  - **40L-QLI aggregate (`3×c2@S/2 + L20@S + 4×cons@S`):** `128K` `179.66 → 72.66 ms` (**2.47×**), `512K` `663.48 → 219.45 ms` (**3.02×**), `880K` `1,126.65 → 360.77 ms` (**3.12×**, `-765.9 ms` saved).

### 2. AscendC `FusedQuantLightningIndexerManage` (KV-Cache CPU Offload) — FQLIM v1 Stage 3b
- **Root cause (`PipeUtilization` on 910B4):** Under `cpu_offload=True` + `DSpark speculative=5` (`Q=6` routes/req) at `S >= 128K`, deduplicated union misses exceed `CAPACITY=8192` and fall back to `ProcessGenericSteady`, which executed uncached scalar GM `cacheSlotsGm.GetValue()` + `TopkContains()` binary searches (`Q × 11` GM reads per token) on a single AIV core (`81.37 ms/layer` @ `Q=6`, `427.16 ms/layer` @ `Q=14`). Meanwhile Cube `NON_OFFLOAD` spent `88.0%` in `aic_mte1` and `64.1%` in `aic_fixpipe`.
- **Fixes:**
  - Full UB-buffered DMA `ProcessGenericSteady`: register-only binary-tree merge (`MergeManySortedUb` with raw `__ubuf__` pointers and zero GM stack spill arrays), overflow reuse skipping duplicate Phase 1, pre-merged ascending HIT list + vector `ReduceMin` empty-chunk fast-skip for `O(L + Q·TOPK)` linear eviction, grouped `4096-token` `DataCopyPad` cache updates, and `+16/+4` galloping 2-pointer Phase 3 slot patching.
  - Empty-chunk early-skip in `BuildEvictCandidateChunk` / `BuildGeneralEvictCandidateChunk` + hoisted incoming cache insertions.
  - Cube `64×256` K-reuse + permanent `L0A` Q+W pinning (`actMBaseSize <= 384`) + `LoadData2D(ifTranspose=true)` + interleaved `QK(b) || WS(b-1)` for single-tile blocks (`aic_mte1 -42.4%`, `aic_fixpipe -27.6%`).
- **Verified results (29/29 Golden `exact` PASS + official upstream `pytest test_fused_quant_lightning_indexer_manage.py` 93/93 PASSED in 33.41s):**
  - `B=1, Q=1, S=512K STEADY`: `1.408 → 0.741 ms` (**1.90×**)
  - `B=1, Q=6 (MTP-5), S=128K STEADY`: `81.369 → 2.980 ms` (**27.31×**, `-78.4 ms/layer`)
  - `B=1, Q=6 (MTP-5), S=512K STEADY`: `78.658 → 3.355 ms` (**23.45×**)
  - `B=8, Q=6 (48-route MTP-5), S=128K STEADY`: `84.303 → 3.463 ms` (**24.34×**)
  - `B=4, Q=14 (wide-route stress), S=128K STEADY`: `427.157 → 8.332 ms` (**51.27×**)

### 3. General Python Patchset (`sitecustomize_general_v4.py`)
1. Bandwidth-threshold-gated Pre-AG INT8 quantization (`tokens >= 512` or `pcp_size > 1`) in `PrepareAndFinalizeWithAllGather` (W4A8 + W8A8, zero Decode ACLGraph regression).
2. Dual async AllToAllV pipeline for `dynamic_scale` + `tokens` in `TokenDispatcherWithAll2AllV`.
3. Topology-aware A2 MoE communication policy (`ascend_forward_context.py`).
4. `patch_dspark.py` EPLB+DSpark compatibility guard.
5. Deadlock-free `AscendDSparkSpeculator.propose` non-final-chunk skip (`dp_size == 1` guard).
6. `quantize_indexer_query` Triton `BLOCK_ROWS=32` (`+17%`, bit-exact).

## Building & Testing

Enable in `build/runner-images/cann/Dockerfile.vllm` via `--build-arg ASCEND_VLLM_LONGCTX_FIXES=1`, or run inside a `vllm-ascend v0.32.0rc1` container:

```bash
python3 install_vllm_ascend_fixes.py --python-only          # Python V4 runtime hook only
python3 install_vllm_ascend_fixes.py --ascendc              # Python V4 + AscendC opc rebuild & install
bash tests/run_all_tests.sh --mode baseline                 # Record baselines & goldens on 910B
bash tests/run_all_tests.sh --mode verify --tag v7_fqlim    # Full correctness + perf regression gate
```
