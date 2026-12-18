#!/usr/bin/env python3
"""
Anchor-verified patcher CLI for HGGC / PPU SGLang 0.5.23 images:
  - gpuworks/gpuworks-runner:hggc13.0-sglang0.5.23-r1 (commit ba98b34)
  - HGGC / PPU SGLang 0.5.23 shared and per_node Engram layout variants

Applies production-hardening fixes (idempotent, upgradeable from .bak.hggc backups,
py_compile verified):
  Fix 1 (patch_engram.py -> engram.py):
    Prevents shmem_alloc_page Host OOM on shared/per_node Engram memfd:
      - Accounts for reclaimable cgroup file cache (inactive_file / total_inactive_file)
      - Drops stale checkpoint page cache before the final OOM check and re-samples headroom
      - Broadcasts rank-0 OOM/registration errors across the TP group to prevent barrier deadlocks
      - Pre-faults memfd in 64 MiB chunks on rank 0 when RAM is tight
      - Auto-parallelizes cudaHostRegister on >=4x RAM hosts (SGLANG_ENGRAM_SERIAL_HOST_REGISTER=auto)

  Fix 2A & 2B (patch_dsv4_logits.py -> deepseek_v4.py + logits_processor.py):
    Lossless full-vocabulary fix for TP=8 Rank-4 hidden-state divergence (0 hardcoded token bans):
      - Fix 2A: FP32 final RMSNorm (SGLANG_DSV4_SAFE_FINAL_NORM=1) + decoupled opt-in norm
        broadcast (SGLANG_DSV4_SAFE_NORM_BCAST=0 by default)
      - Fix 2B: Universal pre-_compute_lm_head Rank-0 hidden-state sync (SGLANG_LOGITS_SYNC_HIDDEN=1
        independently of SGLANG_DSV4_SAFE_NORM_BCAST), MultimemAllGatherer disable (anchored on
        downstream consumption of enable_multimem_all_gather), true FP32 lm_head path, and
        rank-consistent SGLANG_DEBUG_057_PROBE diagnostic logging

  Fix 3 (patch_perf_and_oom.py -> deep_select.py):
    Row-chunks _rank_fp32 and _paged_fp32 at <=256 MiB (SGLANG_DEEPSELECT_FP32_CHUNK_MB)
    to prevent 1M-context sparse prefill OOM on PPU.

  Fix 4 & 4B (patch_perf_and_oom.py -> fp8.py + dspark_draft_model.py):
    Opt-in load-time [32,32] FP8 acceleration (SGLANG_PPU_BLOCK32_MODE=bf16|channelwise, default off),
    supporting plain tensor and pre-quantized tuple (x_q, x_scale) inputs in bf16 mode and guarding
    DSpark commit_kv_proj_fused for both channelwise and bf16 repacked layers.

  ZW-M890P GEMM Configs (patch_perf_and_oom.py -> kernels/ops/gemm/configs/):
    Installs 28 device-keyed (device_name=ZW-M890P) FP8 GEMM autotune configs without affecting
    PPU-ZW810E or other GPUs.
"""

import argparse
import sys
from pathlib import Path

_HERE = str(Path(__file__).resolve().parent)
if _HERE not in sys.path:
    sys.path.insert(0, _HERE)

from _common import sglang_root
from patch_dsv4_logits import patch_deepseek_v4, patch_logits_processor
from patch_engram import patch_engram
from patch_perf_and_oom import (
    install_zw_m890p_gemm_configs,
    patch_deep_select_1m,
    patch_fp8_ppu_block32,
)


def main():
    ap = argparse.ArgumentParser(
        description=(
            "Install HGGC/PPU SGLang 0.5.23 fixes "
            "(Engram OOM + DSV4 v4.1 + DeepSelect 1M OOM + PPU Block32 + ZW-M890P GEMM configs)."
        )
    )
    ap.add_argument("--target", default="", help="Path to sglang package root (auto-detected if omitted)")
    ap.add_argument(
        "--allow-missing",
        action="store_true",
        help="Skip files or anchors absent in older SGLang versions without failing",
    )
    ap.add_argument(
        "--no-backup",
        action="store_true",
        help="Do not leave .bak.hggc backup files beside patched sources (recommended for image builds)",
    )
    args = ap.parse_args()
    sgl = Path(args.target) if args.target else sglang_root()
    create_backup = not args.no_backup
    print(f"[INFO] Patching SGLang at {sgl}")
    patch_engram(sgl, allow_missing=args.allow_missing, create_backup=create_backup)
    patch_deepseek_v4(sgl, allow_missing=args.allow_missing, create_backup=create_backup)
    patch_logits_processor(sgl, allow_missing=args.allow_missing, create_backup=create_backup)
    patch_deep_select_1m(sgl, allow_missing=args.allow_missing, create_backup=create_backup)
    patch_fp8_ppu_block32(sgl, allow_missing=args.allow_missing, create_backup=create_backup)
    install_zw_m890p_gemm_configs(sgl, allow_missing=args.allow_missing)
    print(
        "[OK] All HGGC SGLang fixes "
        "(Fix 1 v2 + Fix 2A/2B v4.1 + Fix 3 DeepSelect 1M + Fix 4/4B PPU Block32 + ZW-M890P GEMM configs) "
        "installed and verified!"
    )


if __name__ == "__main__":
    main()
