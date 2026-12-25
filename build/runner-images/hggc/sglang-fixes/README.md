# HGGC / PPU SGLang 0.5.23 Runner Fixes

Anchor-verified, idempotent runtime patches and device-keyed FP8 GEMM autotune configs installed during `build/runner-images/hggc/Dockerfile.sglang` builds when `REQUIRES` includes `hggc_sglang_fixes` (`hggc13.0-sglang0.5.23-r6`, built on `r1`).

> **Tag note:** `hggc13.0-sglang0.5.23-r5` was previously published externally (`sha256:68d07007...`) from an earlier overlay build. Per the immutable-tag rule, the hardened `Dockerfile.sglang` build (modular installers, `--no-backup`, `hggc_sglang_fixes` `assert_requires.sh` gate, `ENTRYPOINT ["tini", "--"]`, and `bf16` / `channelwise` pre-quantized tuple + DSpark fixes) targets **`hggc13.0-sglang0.5.23-r6`**.

## Modules

| File | Target in `sglang` | Summary |
|---|---|---|
| `install_hggc_sglang_fixes.py` | CLI entry (`--no-backup` in `Dockerfile.sglang`) | Runs all patchers and installs 28 `ZW-M890P` GEMM configs; strict by default (no `--allow-missing` in image builds). |
| `_common.py` | Shared helpers | Package root discovery, `.bak.hggc` upgrade restoration, optional backup suppression (`--no-backup`). |
| `patch_engram.py` | `srt/layers/engram.py` | **Fix 1 v2:** Host/cgroup OOM guard (accounting for reclaimable `inactive_file` cache + page-cache drop before final check), deadlock-safe error broadcast across TP ranks (including serial `cudaHostRegister` exception handling), 64 MiB chunked memfd pre-faulting, and `SGLANG_ENGRAM_SERIAL_HOST_REGISTER=auto` (`>= 4×` RAM parallelizes; `< 4×` serializes). |
| `patch_dsv4_logits.py` | `srt/models/deepseek_v4.py`, `srt/layers/logits_processor.py` | **Fix 2A & 2B v4.1:** Lossless full-vocabulary fix for TP=8 Rank-4 hidden-state divergence (0 hardcoded token bans): FP32 final RMSNorm (`SGLANG_DSV4_SAFE_FINAL_NORM=1`), decoupled opt-in norm broadcast (`SGLANG_DSV4_SAFE_NORM_BCAST=0`), universal pre-`_compute_lm_head` Rank-0 hidden-state sync (`SGLANG_LOGITS_SYNC_HIDDEN=1`, covering DSPARK `TARGET_VERIFY`), `MultimemAllGatherer` disablement (`SGLANG_DISABLE_MULTIMEM_LOGITS_AG=1`), opt-in FP32 `lm_head`, in-place optional ban bias (`logits.add_`), and empty-tensor-safe diagnostic probe (`SGLANG_LOGITS_DEBUG_PROBE=0`). |
| `patch_perf_and_oom.py` | `kernels/ops/attention/deep_select.py`, `srt/layers/quantization/fp8.py`, `kernels/ops/speculative/dspark/dspark_draft_model.py`, `kernels/ops/gemm/configs/` | **Fix 3:** Row-chunks DeepSelect FP32 fallback at `<= 256 MiB` (`SGLANG_DEEPSELECT_FP32_CHUNK_MB`) to prevent 1M-context sparse prefill OOM. **Fix 4 & 4B:** Opt-in load-time `[32, 32]` FP8 acceleration (`SGLANG_PPU_BLOCK32_MODE=channelwise\|bf16`, default `""`), safely handling plain tensors, scalar/per-token tuples, and 2D block-scale / UE8M0 tuples (dequantizing block/UE8M0 scales before channelwise dynamic quantization) plus DSpark `commit_kv_proj_fused` support. **GEMM Configs:** Installs 28 `device_name=ZW-M890P` FP8 GEMM configs (with `BLOCK_SIZE_K=32` on all `[32, 32]` configs) without modifying `PPU-ZW810E` configs. |

## Verification

Offline unit tests run via `make test-runner-image-scripts` (`build/runner-images/test_hggc_sglang_fixes.py`), covering Python 3.6+ AST compatibility, strict unique-anchor checks, `--no-backup`, idempotency, cgroup/OOM/serial-registration error broadcasts, empty-tensor probe safety, `logits.add_` aliasing, DeepSelect chunking, `bf16` + `channelwise` tuple handling (including block-scale & UE8M0 dequantization), DSpark `commit_kv_proj_fused`, `BLOCK_SIZE_K` divisibility for all 28 `ZW-M890P` GEMM configs, and `assert_requires.sh` gating.
