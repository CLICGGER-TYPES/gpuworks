#!/usr/bin/env python3
"""Idempotent runtime patch installer for Tencent Hy4.1-flash on Ascend 910B (CANN 9.3).

Applies onto cann9.3-910b-vllm0.35.0.dev2-r2:
  1. Installs Ascend 910B Triton fused kernels (`opt910b_kernels.py`):
     - `fused_ihc_pre_910b` & `fused_ihc_post_910b` (decode iHC fusion)
     - `gather_kv_576_from_pages` (bounds-guarded direct paged KV gather)
     - `expand_sorted_groups_910b` & `expand_sorted_group_ids_910b` (192 KiB UB-safe)
     - `fused_mla_softmax_sink_910b` (fixed-K and arbitrary-K 2-pass softmax+sink)
     - `write_kv_910b` (direct paged KV writer for SWA and Sparse layers)
  2. Applies unified-diff runtime optimizations (`patches/hy41_ascend_910b.patch`):
     - Unlocks W4A8_DYNAMIC / W8A8_DYNAMIC ModelSlim checkpoints on 910B.
     - Cross-layer attention geometry reuse & TND varlen multi-request prefill.
     - TP-sharded sparse prefill indexing (chunk=64), Triton IndexPool RoPE,
       and CANN 9.3 GatherElementsV2 UB-bug workaround (`torch.where`).
     - DFly 2.1 bring-up & acceleration: Batched LM Head, K up to 7 slots,
       `target_reuse.py` uninitialized snapshot fix, and fused DFly softmax-sink.
"""
from __future__ import annotations

import argparse
import importlib.util
import re
import shutil
from pathlib import Path

HERE = Path(__file__).resolve().parent
FILES_DIR = HERE / "files"
PATCHES_DIR = HERE / "patches"


def resolve_vllm_ascend_root(explicit: str | None = None) -> Path:
    if explicit:
        return Path(explicit).resolve()
    spec = importlib.util.find_spec("vllm_ascend")
    if spec is None or not spec.submodule_search_locations:
        raise RuntimeError("Could not locate installed vllm_ascend package")
    return Path(next(iter(spec.submodule_search_locations))).resolve()


def _find_sublist(haystack: list[str], needle: list[str], hint: int = 0) -> int | None:
    if not needle:
        return min(max(hint, 0), len(haystack))
    n = len(needle)
    # Search near the expected hunk offset first, then scan the whole file.
    candidates = [
        i
        for i in range(len(haystack) - n + 1)
        if haystack[i : i + n] == needle
    ]
    if not candidates:
        return None
    return min(candidates, key=lambda idx: abs(idx - hint))


def apply_unified_diff_idempotent(va_root: Path, patch_path: Path) -> None:
    """Pure-Python idempotent unified diff applier for `vllm_ascend/...` patches."""
    text = patch_path.read_text()
    file_chunks = re.split(r"(?=^diff --git )", text, flags=re.M)
    for chunk in file_chunks:
        chunk = chunk.strip("\n")
        if not chunk.startswith("diff --git "):
            continue
        lines = chunk.splitlines()
        m = re.match(r"^diff --git a/vllm_ascend/(\S+) b/vllm_ascend/(\S+)$", lines[0])
        if not m:
            raise RuntimeError(f"Unexpected diff header: {lines[0]!r}")
        rel = m.group(2)
        target = va_root / rel
        if not target.is_file():
            raise RuntimeError(f"Target file missing for unified diff: {target}")
        raw = target.read_text()
        trailing_nl = raw.endswith("\n")
        src_lines = raw.splitlines()

        hunks: list[tuple[int, list[str], list[str]]] = []
        i = 0
        while i < len(lines):
            if lines[i].startswith("@@ "):
                hm = re.match(r"^@@ -(\d+)(?:,\d+)? \+(\d+)(?:,\d+)? @@", lines[i])
                hint = int(hm.group(1)) - 1 if hm else 0
                i += 1
                old_block: list[str] = []
                new_block: list[str] = []
                while i < len(lines) and not lines[i].startswith("@@ "):
                    ln = lines[i]
                    if ln.startswith("\\ No newline"):
                        i += 1
                        continue
                    tag = ln[:1]
                    body = ln[1:]
                    if tag == " ":
                        old_block.append(body)
                        new_block.append(body)
                    elif tag == "-":
                        old_block.append(body)
                    elif tag == "+":
                        new_block.append(body)
                    i += 1
                hunks.append((hint, old_block, new_block))
            else:
                i += 1

        changed = False
        offset = 0
        for hint, old_block, new_block in hunks:
            if _find_sublist(src_lines, new_block, hint + offset) is not None:
                continue
            pos = _find_sublist(src_lines, old_block, hint + offset)
            if pos is not None:
                src_lines[pos : pos + len(old_block)] = new_block
                offset += len(new_block) - len(old_block)
                changed = True
                continue
            raise RuntimeError(
                f"Hunk failed to apply cleanly to {rel} near line {hint + 1}: "
                f"{old_block[:2]!r}"
            )

        if changed:
            out = "\n".join(src_lines) + ("\n" if trailing_nl else "")
            target.write_text(out)


def install_files(va_root: Path) -> None:
    src_va = FILES_DIR / "vllm_ascend"
    if not src_va.is_dir():
        return
    for src in sorted(src_va.rglob("*")):
        if not src.is_file() or "__pycache__" in src.parts or src.suffix == ".pyc":
            continue
        dst = va_root / src.relative_to(src_va)
        dst.parent.mkdir(parents=True, exist_ok=True)
        shutil.copyfile(src, dst)


def apply_all(va_root: Path) -> None:
    install_files(va_root)
    patch_file = PATCHES_DIR / "hy41_ascend_910b.patch"
    if patch_file.is_file():
        apply_unified_diff_idempotent(va_root, patch_file)


def main(argv=None) -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument(
        "--vllm-ascend-root",
        default=None,
        help="Explicit path to vllm_ascend package directory (defaults to importlib discovery).",
    )
    args = parser.parse_args(argv)
    va_root = resolve_vllm_ascend_root(args.vllm_ascend_root)
    apply_all(va_root)
    print(f"Applied Hy4.1-flash Ascend 910B patch to {va_root}")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
