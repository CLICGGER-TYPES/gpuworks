#!/usr/bin/env python3
"""Idempotently fuse FastVideo FastH3 4-step LoRA into MiniMax-H3 FL2VA DiT weights.

Reads the base FL2VA directory and a fastvideo-lora-v2 adapter safetensors file
(low-rank lora_A/lora_B pairs plus .diff/.diff_b tensors), writes fused
transformer shards into <output>/transformer, and symlinks all unchanged
components (text_encoder, video_vae, audio_vae, tokenizer, processor) to avoid
duplicating ~73 GiB of non-DiT weights.

Writes a sentinel file (.fused.done) containing the adapter SHA-256 so restarts
skip fusion when the cache is already up to date.
"""
from __future__ import annotations

import argparse
import hashlib
import json
import os
import re
import shutil
import time
from pathlib import Path

RULES: list[tuple[re.Pattern[str], str, tuple[int, int] | None]] = [
    (re.compile(r"^proj_in\.(.*)$"), r"video_patch_proj.\1", None),
    (re.compile(r"^audio_proj_in\.(.*)$"), r"audio_patch_proj.\1", None),
    (re.compile(r"^context_embedder\.(.*)$"), r"condition_proj.\1", None),
    (re.compile(r"^time_embedder\.linear_1\.(.*)$"), r"time_embedder.proj_in.\1", None),
    (re.compile(r"^time_embedder\.linear_2\.(.*)$"), r"time_embedder.proj_out.\1", None),
    (re.compile(r"^norm_out\.norm\.(.*)$"), r"final_layer.norm.\1", None),
    (re.compile(r"^norm_out\.linear\.(.*)$"), r"final_layer.adaln_proj.linear.\1", None),
    (re.compile(r"^proj_out\.(.*)$"), r"final_layer.video_out.\1", None),
    (re.compile(r"^audio_proj_out\.(.*)$"), r"final_layer.audio_out.\1", None),
    (
        re.compile(r"^transformer_blocks\.(\d+)\.adaln_proj\.linear\.(.*)$"),
        r"blocks.\1.adaln_proj.linear.\2",
        None,
    ),
    (
        re.compile(r"^transformer_blocks\.(\d+)\.attn\.to_q\.(.*)$"),
        r"blocks.\1.attn.qkv_proj.\2",
        (0, 3),
    ),
    (
        re.compile(r"^transformer_blocks\.(\d+)\.attn\.to_k\.(.*)$"),
        r"blocks.\1.attn.qkv_proj.\2",
        (1, 3),
    ),
    (
        re.compile(r"^transformer_blocks\.(\d+)\.attn\.to_v\.(.*)$"),
        r"blocks.\1.attn.qkv_proj.\2",
        (2, 3),
    ),
    (
        re.compile(r"^transformer_blocks\.(\d+)\.attn\.to_out\.0\.(.*)$"),
        r"blocks.\1.attn.out_proj.\2",
        None,
    ),
    (
        re.compile(r"^transformer_blocks\.(\d+)\.attn\.norm_q\.(.*)$"),
        r"blocks.\1.attn.q_norm.\2",
        None,
    ),
    (
        re.compile(r"^transformer_blocks\.(\d+)\.attn\.norm_k\.(.*)$"),
        r"blocks.\1.attn.k_norm.\2",
        None,
    ),
    (
        re.compile(r"^transformer_blocks\.(\d+)\.ff\.net\.0\.proj\.(.*)$"),
        r"blocks.\1.mlp.fc1.\2",
        None,
    ),
    (
        re.compile(r"^transformer_blocks\.(\d+)\.ff\.net\.2\.(.*)$"),
        r"blocks.\1.mlp.fc2.\2",
        None,
    ),
    (
        re.compile(r"^transformer_blocks\.(\d+)\.norm([12])\.(.*)$"),
        r"blocks.\1.norm\2.\3",
        None,
    ),
    (
        re.compile(r"^token_refiner\.final_norm\.(.*)$"),
        r"token_refiner.final_norm.\1",
        None,
    ),
    (
        re.compile(r"^token_refiner\.refiner_blocks\.(\d+)\.attn\.to_q\.(.*)$"),
        r"token_refiner.blocks.\1.attn.qkv_proj.\2",
        (0, 3),
    ),
    (
        re.compile(r"^token_refiner\.refiner_blocks\.(\d+)\.attn\.to_k\.(.*)$"),
        r"token_refiner.blocks.\1.attn.qkv_proj.\2",
        (1, 3),
    ),
    (
        re.compile(r"^token_refiner\.refiner_blocks\.(\d+)\.attn\.to_v\.(.*)$"),
        r"token_refiner.blocks.\1.attn.qkv_proj.\2",
        (2, 3),
    ),
    (
        re.compile(r"^token_refiner\.refiner_blocks\.(\d+)\.attn\.to_out\.0\.(.*)$"),
        r"token_refiner.blocks.\1.attn.out_proj.\2",
        None,
    ),
    (
        re.compile(r"^token_refiner\.refiner_blocks\.(\d+)\.attn\.norm_q\.(.*)$"),
        r"token_refiner.blocks.\1.attn.q_norm.\2",
        None,
    ),
    (
        re.compile(r"^token_refiner\.refiner_blocks\.(\d+)\.attn\.norm_k\.(.*)$"),
        r"token_refiner.blocks.\1.attn.k_norm.\2",
        None,
    ),
    (
        re.compile(r"^token_refiner\.refiner_blocks\.(\d+)\.ff\.net\.0\.proj\.(.*)$"),
        r"token_refiner.blocks.\1.mlp.fc1.\2",
        None,
    ),
    (
        re.compile(r"^token_refiner\.refiner_blocks\.(\d+)\.ff\.net\.2\.(.*)$"),
        r"token_refiner.blocks.\1.mlp.fc2.\2",
        None,
    ),
    (
        re.compile(r"^token_refiner\.refiner_blocks\.(\d+)\.norm([12])\.(.*)$"),
        r"token_refiner.blocks.\1.norm\2.\3",
        None,
    ),
    (
        re.compile(r"^token_refiner\.refiner_blocks\.(\d+)\.adaln_proj\.linear\.(.*)$"),
        r"token_refiner.blocks.\1.adaln_proj.linear.\2",
        None,
    ),
    (
        re.compile(r"^token_refiner\.time_embedder\.linear_1\.(.*)$"),
        r"token_refiner.time_embedder.proj_in.\1",
        None,
    ),
    (
        re.compile(r"^token_refiner\.time_embedder\.linear_2\.(.*)$"),
        r"token_refiner.time_embedder.proj_out.\1",
        None,
    ),
]


def map_adapter_key(key: str) -> tuple[str | None, tuple[int, int] | None]:
    for pat, repl, qkv in RULES:
        if pat.match(key):
            return pat.sub(repl, key), qkv
    return None, None


def _sha256_file(path: Path) -> str:
    h = hashlib.sha256()
    with path.open("rb") as f:
        for chunk in iter(lambda: f.read(4 * 1024 * 1024), b""):
            h.update(chunk)
    return h.hexdigest()


def fuse_checkpoint(base: Path, adapter: Path, output: Path) -> int:
    import torch
    from safetensors import safe_open
    from safetensors.torch import save_file

    sentinel = output / ".fused.done"
    adapter_hash = _sha256_file(adapter)
    base_resolved = str(base.resolve())
    expected_sentinel = json.dumps(
        {"adapter_sha256": adapter_hash, "base": base_resolved}, sort_keys=True
    )
    if sentinel.exists():
        try:
            if sentinel.read_text(encoding="utf-8").strip() == expected_sentinel:
                # Refresh symlinks in case mount paths changed, keep fused shards.
                for item in base.iterdir():
                    if item.name in ("transformer", "model_index.json"):
                        continue
                    dst = output / item.name
                    if dst.exists() or dst.is_symlink():
                        dst.unlink()
                    dst.symlink_to(item.resolve())
                print(f"[fuse_fasth3] Cache hit at {output}, skipping fusion.")
                return 0
        except OSError:
            pass

    t0 = time.perf_counter()
    output.mkdir(parents=True, exist_ok=True)
    for item in base.iterdir():
        dst = output / item.name
        if item.name == "transformer":
            dst.mkdir(parents=True, exist_ok=True)
        elif item.name == "model_index.json":
            if dst.is_symlink():
                dst.unlink()
            shutil.copy2(item, dst)
        else:
            if dst.exists() or dst.is_symlink():
                dst.unlink()
            dst.symlink_to(item.resolve())

    tbase = base / "transformer"
    tout = output / "transformer"
    for item in tbase.iterdir():
        if not item.name.endswith(".safetensors"):
            shutil.copy2(item, tout / item.name)

    idx = json.loads((tbase / "model.safetensors.index.json").read_text(encoding="utf-8"))
    wmap: dict[str, str] = idx["weight_map"]

    deltas: dict[str, list[tuple[str, tuple[int, int] | None, object]]] = {}
    loras_a: dict[str, object] = {}
    loras_b: dict[str, object] = {}
    unmapped: list[tuple[str, str | None]] = []

    with safe_open(str(adapter), framework="pt", device="cpu") as f:
        for k in f.keys():
            if k.endswith(".lora_A.weight"):
                loras_a[k[: -len(".lora_A.weight")]] = f.get_tensor(k)
            elif k.endswith(".lora_B.weight"):
                loras_b[k[: -len(".lora_B.weight")]] = f.get_tensor(k)
            elif k.endswith(".diff"):
                nk, qkv = map_adapter_key(k[: -len(".diff")] + ".weight")
                if nk not in wmap:
                    unmapped.append((k, nk))
                else:
                    deltas.setdefault(nk, []).append(("diff", qkv, f.get_tensor(k)))
            elif k.endswith(".diff_b"):
                nk, qkv = map_adapter_key(k[: -len(".diff_b")] + ".bias")
                if nk not in wmap:
                    unmapped.append((k, nk))
                else:
                    deltas.setdefault(nk, []).append(("diff", qkv, f.get_tensor(k)))
            else:
                unmapped.append((k, None))

    for stem, a in loras_a.items():
        b = loras_b[stem]
        nk, qkv = map_adapter_key(stem + ".weight")
        if nk not in wmap:
            unmapped.append((stem + ".lora", nk))
        else:
            deltas.setdefault(nk, []).append(("lora", qkv, (b, a)))

    if unmapped:
        raise RuntimeError(
            f"Unmapped FastH3 adapter tensors ({len(unmapped)}): {unmapped[:10]}"
        )

    shard_to_keys: dict[str, list[str]] = {}
    for k, sh in wmap.items():
        shard_to_keys.setdefault(sh, []).append(k)

    fused_count = 0
    for sh, keys in sorted(shard_to_keys.items()):
        touched = any(k in deltas for k in keys)
        src_p = tbase / sh
        dst_p = tout / sh
        if not touched:
            if dst_p.exists() or dst_p.is_symlink():
                dst_p.unlink()
            dst_p.symlink_to(src_p.resolve())
            continue
        out_tensors = {}
        with safe_open(str(src_p), framework="pt", device="cpu") as f:
            for k in keys:
                t = f.get_tensor(k)
                if k in deltas:
                    orig_dtype = t.dtype
                    w = t.to(torch.float32)
                    for op, qkv, val in deltas[k]:
                        if op == "lora":
                            b, a = val  # type: ignore[misc]
                            d = b.to(torch.float32) @ a.to(torch.float32)
                        else:
                            d = val.to(torch.float32)  # type: ignore[union-attr]
                        if qkv is not None:
                            part_idx, num_parts = qkv
                            chunk = w.shape[0] // num_parts
                            w[part_idx * chunk : (part_idx + 1) * chunk].add_(d)
                        else:
                            w.add_(d)
                    t = w.to(orig_dtype)
                    fused_count += 1
                out_tensors[k] = t
        tmp_p = tout / (sh + ".tmp")
        save_file(out_tensors, str(tmp_p))
        os.replace(tmp_p, dst_p)
        print(f"[fuse_fasth3] Fused shard {sh} ({len(keys)} tensors)", flush=True)

    sentinel.write_text(expected_sentinel + "\n", encoding="utf-8")
    print(
        f"[fuse_fasth3] Fused {fused_count} tensors into {output} in {time.perf_counter() - t0:.1f}s",
        flush=True,
    )
    return fused_count


def main() -> None:
    ap = argparse.ArgumentParser()
    ap.add_argument("--base", required=True, help="Path to MiniMax-H3 FL2VA directory")
    ap.add_argument("--adapter", required=True, help="Path to FastH3 adapter_model.safetensors")
    ap.add_argument("--output", required=True, help="Output directory for fused FL2VA")
    args = ap.parse_args()
    fuse_checkpoint(Path(args.base), Path(args.adapter), Path(args.output))


if __name__ == "__main__":
    main()
