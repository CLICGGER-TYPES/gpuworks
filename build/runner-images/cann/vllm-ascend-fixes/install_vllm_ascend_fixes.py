#!/usr/bin/env python3
"""Idempotent, strict (-F0) installer for vLLM-Ascend (v0.32.0rc1 & v0.34.0rc1) long-context & KV-offload fixes.

Installs:
  1. General Python V5 runtime hook via a .pth hook (`gpuworks_vllm_ascend_general_v4.pth`
     importing `gpuworks_vllm_ascend_general_v4.py`, which cannot be shadowed by an earlier
     `sitecustomize.py` on `sys.path`).
  2. Optional AscendC kernel strict (-F0) patching, rebuild & install (`--ascendc`) for:
     - VllmAscendQuantLightningIndexerV2  (QLI v8, arch22 — auto-selects exact -F0 patch
       for v0.32.0rc1 or v0.34.0rc1)
     - FusedQuantLightningIndexerManage   (FQLIM v1 Stage 3b, normal + _relocatable —
       applies cleanly with -F0 on both v0.32.0rc1 and v0.34.0rc1)
"""
from __future__ import annotations

import argparse
import hashlib
import json
import os
from pathlib import Path
import shutil
import subprocess
import sysconfig
import tempfile

FIX_DIR = Path(__file__).resolve().parent
PTH_FILENAME = "gpuworks_vllm_ascend_general_v4.pth"
PTH_LINE = "import gpuworks_vllm_ascend_general_v4\n"

QLI_V8_V032_PATCH = FIX_DIR / "ascendc_qli_v8" / "ascendc_qli_v8_v032.patch"
QLI_V8_V034_PATCH = FIX_DIR / "ascendc_qli_v8" / "ascendc_qli_v8_v034.patch"
QLI_PATCH = QLI_V8_V032_PATCH
QLI_PATCHES = (QLI_V8_V032_PATCH, QLI_V8_V034_PATCH)
FQLIM_PATCH = FIX_DIR / "ascendc_fqlim_v1" / "ascendc_fqlim_v1.patch"

QLI_HEADERS = [
    "quant_lightning_indexer_v2_common_arch22.h",
    "quant_lightning_indexer_v2_kernel_arch22.h",
    "quant_lightning_indexer_v2_service_cube_arch22.h",
    "quant_lightning_indexer_v2_service_vector_arch22.h",
]

FQLIM_HEADERS = [
    "fused_quant_lightning_indexer_manage_union.h",
    "fused_quant_lightning_indexer_manage_service_cube.h",
]


def sha256_file(path: Path) -> str:
    h = hashlib.sha256()
    with path.open("rb") as f:
        for chunk in iter(lambda: f.read(65536), b""):
            h.update(chunk)
    return h.hexdigest()


def install_python_hook(site_packages: Path, dry_run: bool = False) -> dict:
    src = FIX_DIR / "sitecustomize_general_v4.py"
    if not src.is_file():
        raise FileNotFoundError(f"Missing {src}")

    mod_dst = site_packages / "gpuworks_vllm_ascend_general_v4.py"
    pth_dst = site_packages / PTH_FILENAME

    existing_pth = pth_dst.read_text(encoding="utf-8") if pth_dst.is_file() else ""
    wrote_pth = existing_pth != PTH_LINE

    if not dry_run:
        site_packages.mkdir(parents=True, exist_ok=True)
        shutil.copy2(src, mod_dst)
        if wrote_pth:
            pth_dst.write_text(PTH_LINE, encoding="utf-8")

    return {
        "module": str(mod_dst),
        "module_sha256": sha256_file(src),
        "pth": str(pth_dst),
        "pth_updated": wrote_pth,
    }


def apply_strict_patch(workspace: Path, patch_path: Path, dry_run: bool = False) -> dict:
    """Apply a unified diff strictly with `patch -p1 -F0 --force` (zero fuzz), idempotently.

    Uses `--force` (never `--batch`): GNU patch with `--batch --reverse` prints
    'Unreversed patch detected! Ignoring -R.' and exits 0 on an unpatched tree,
    whereas `--force` strictly honors the requested direction.
    """
    if not patch_path.is_file():
        raise FileNotFoundError(f"Missing patch file: {patch_path}")
    if not workspace.is_dir():
        raise FileNotFoundError(f"Missing vllm-ascend workspace directory: {workspace}")

    patch_bytes = patch_path.read_bytes()

    # 1. Verify strict forward dry-run with zero fuzz and --force
    fwd_dry = subprocess.run(
        ["patch", "-p1", "-F0", "--force", "--dry-run"],
        cwd=str(workspace),
        input=patch_bytes,
        capture_output=True,
    )
    if fwd_dry.returncode == 0:
        if not dry_run:
            fwd = subprocess.run(
                ["patch", "-p1", "-F0", "--force", "--no-backup-if-mismatch"],
                cwd=str(workspace),
                input=patch_bytes,
                capture_output=True,
            )
            if fwd.returncode != 0:
                detail = (fwd.stdout + fwd.stderr).decode("utf-8", errors="replace")
                raise RuntimeError(f"Strict -F0 patch apply failed for {patch_path.name} in {workspace}:\n{detail}")
        return {"patch": patch_path.name, "sha256": sha256_file(patch_path), "status": "applied"}

    # 2. Forward did not apply: accept ONLY if strictly reversible with --force --reverse -F0
    rev = subprocess.run(
        ["patch", "-p1", "-F0", "--force", "--reverse", "--dry-run"],
        cwd=str(workspace),
        input=patch_bytes,
        capture_output=True,
    )
    if rev.returncode == 0:
        return {"patch": patch_path.name, "sha256": sha256_file(patch_path), "status": "already_applied"}

    detail = (fwd_dry.stdout + fwd_dry.stderr).decode("utf-8", errors="replace")
    raise RuntimeError(f"Strict -F0 dry-run failed for {patch_path.name} in {workspace}:\n{detail}")


def apply_strict_patch_candidates(workspace: Path, patch_paths: tuple[Path, ...] | list[Path], dry_run: bool = False) -> dict:
    """Select and apply the single exact `-F0 --force` matching patch from `patch_paths`.

    Checks forward `-F0 --force --dry-run` across all candidates first, then reverse
    `-F0 --force --reverse --dry-run` for idempotency. Raises RuntimeError if no candidate
    matches cleanly with zero fuzz.
    """
    if not workspace.is_dir():
        raise FileNotFoundError(f"Missing vllm-ascend workspace directory: {workspace}")
    if not patch_paths:
        raise ValueError("patch_paths must be non-empty")
    for p in patch_paths:
        if not p.is_file():
            raise FileNotFoundError(f"Missing patch file: {p}")

    errors: list[str] = []
    # 1. Try forward zero-fuzz dry-run
    for patch_path in patch_paths:
        patch_bytes = patch_path.read_bytes()
        fwd_dry = subprocess.run(
            ["patch", "-p1", "-F0", "--force", "--dry-run"],
            cwd=str(workspace),
            input=patch_bytes,
            capture_output=True,
        )
        if fwd_dry.returncode == 0:
            if not dry_run:
                fwd = subprocess.run(
                    ["patch", "-p1", "-F0", "--force", "--no-backup-if-mismatch"],
                    cwd=str(workspace),
                    input=patch_bytes,
                    capture_output=True,
                )
                if fwd.returncode != 0:
                    detail = (fwd.stdout + fwd.stderr).decode("utf-8", errors="replace")
                    raise RuntimeError(f"Strict -F0 patch apply failed for {patch_path.name} in {workspace}:\n{detail}")
            return {"patch": patch_path.name, "sha256": sha256_file(patch_path), "status": "applied"}
        errors.append(f"[{patch_path.name}] {(fwd_dry.stdout + fwd_dry.stderr).decode('utf-8', errors='replace').strip()}")

    # 2. Check reverse zero-fuzz dry-run for idempotency
    for patch_path in patch_paths:
        patch_bytes = patch_path.read_bytes()
        rev = subprocess.run(
            ["patch", "-p1", "-F0", "--force", "--reverse", "--dry-run"],
            cwd=str(workspace),
            input=patch_bytes,
            capture_output=True,
        )
        if rev.returncode == 0:
            return {"patch": patch_path.name, "sha256": sha256_file(patch_path), "status": "already_applied"}

    raise RuntimeError(
        f"No candidate patch matched cleanly with strict -F0 in {workspace}:\n" + "\n".join(errors)
    )


def _sync_patched_headers(src_dir: Path, dst_dir: Path, filenames: list[str], dry_run: bool) -> list[dict]:
    if not src_dir.is_dir():
        raise FileNotFoundError(f"Expected patched AscendC source directory not found: {src_dir}")
    if not dst_dir.is_dir():
        raise FileNotFoundError(f"Expected CANN build source directory not found: {dst_dir}")
    records = []
    for fn in filenames:
        src = src_dir / fn
        if not src.is_file():
            raise FileNotFoundError(f"Expected patched AscendC header not found: {src}")
        dst = dst_dir / fn
        if not dry_run:
            shutil.copy2(src, dst)
        records.append({"header": fn, "dst": str(dst), "sha256": sha256_file(src)})
    return records


def _run_opc_build(gen_dir: Path, build_custom: Path, sh_glob: str, py_entry: Path, out_dir: Path, dry_run: bool) -> list[str]:
    if not gen_dir.is_dir():
        raise FileNotFoundError(f"CANN binary gen directory not found: {gen_dir}")
    if not py_entry.is_file():
        raise FileNotFoundError(f"CANN op python entry not found: {py_entry}")
    scripts = sorted(gen_dir.glob(sh_glob))
    if not scripts:
        raise FileNotFoundError(f"No build scripts matching {sh_glob} in {gen_dir}")
    env = os.environ.copy()
    env.update(
        {
            "HI_PYTHON": "python3",
            "TILINGKEY_PAR_COMPILE": "1",
            "BIN_FILENAME_HASHED": "1",
            "ASCEND_CUSTOM_OPP_PATH": str(build_custom),
        }
    )
    ran = []
    for sh in scripts:
        cmd = ["bash", str(sh), str(py_entry), str(out_dir)]
        ran.append(" ".join(cmd))
        if not dry_run:
            subprocess.run(cmd, cwd=str(gen_dir), env=env, check=True)
    return ran


def install_ascendc_kernels(workspace: Path, dry_run: bool = False) -> dict:
    csrc = workspace / "csrc"
    build_root = csrc / "build" / "binary" / "ascend910b"
    gen_dir = build_root / "gen"
    build_custom = csrc / "build" / "custom"
    opp_kernel_root = (
        workspace
        / "vllm_ascend"
        / "_cann_ops_custom"
        / "vendors"
        / "custom_transformer"
        / "op_impl"
        / "ai_core"
        / "tbe"
        / "kernel"
        / "ascend910b"
    )

    qli_patch_rec = apply_strict_patch_candidates(workspace, QLI_PATCHES, dry_run=dry_run)
    fqlim_patch_rec = apply_strict_patch(workspace, FQLIM_PATCH, dry_run=dry_run)

    qli_synced = _sync_patched_headers(
        csrc / "attention" / "quant_lightning_indexer_v2" / "op_kernel" / "arch22",
        build_root / "src" / "vllm_ascend_quant_lightning_indexer_v2" / "op_kernel" / "arch22",
        QLI_HEADERS,
        dry_run=dry_run,
    )
    fqlim_synced = _sync_patched_headers(
        csrc / "attention" / "fused_quant_lightning_indexer_manage" / "op_kernel",
        build_root / "src" / "fused_quant_lightning_indexer_manage" / "op_kernel",
        FQLIM_HEADERS,
        dry_run=dry_run,
    )

    installed_bins: list[str] = []
    with tempfile.TemporaryDirectory(prefix="gpuworks_ascendc_") as tmp_root:
        qli_out = Path(tmp_root) / "qli_v8"
        fqlim_out = Path(tmp_root) / "fqlim_v1"
        qli_out.mkdir()
        fqlim_out.mkdir()

        qli_cmds = _run_opc_build(
            gen_dir,
            build_custom,
            "VllmAscendQuantLightningIndexerV2-*.sh",
            build_root / "src" / "vllm_ascend_quant_lightning_indexer_v2" / "VllmAscendQuantLightningIndexerV2.py",
            qli_out,
            dry_run,
        )
        fqlim_cmds = _run_opc_build(
            gen_dir,
            build_custom,
            "FusedQuantLightningIndexerManage-*.sh",
            build_root / "src" / "fused_quant_lightning_indexer_manage" / "FusedQuantLightningIndexerManage.py",
            fqlim_out,
            dry_run,
        )

        if not dry_run:
            for out_dir, op_name in (
                (qli_out, "vllm_ascend_quant_lightning_indexer_v2"),
                (fqlim_out, "fused_quant_lightning_indexer_manage"),
            ):
                dst_dir = opp_kernel_root / op_name
                if not dst_dir.is_dir():
                    raise FileNotFoundError(f"Expected installed OPP kernel directory not found: {dst_dir}")
                op_arts = [p for p in sorted(out_dir.glob("*")) if p.suffix in (".o", ".json")]
                if not op_arts:
                    raise RuntimeError(f"opc produced zero .o/.json artifacts for {op_name}")
                for art in op_arts:
                    shutil.copy2(art, dst_dir / art.name)
                    installed_bins.append(str(dst_dir / art.name))

    return {
        "patches": [qli_patch_rec, fqlim_patch_rec],
        "qli_headers": qli_synced,
        "fqlim_headers": fqlim_synced,
        "qli_cmds": qli_cmds,
        "fqlim_cmds": fqlim_cmds,
        "installed_binaries": installed_bins,
    }


def main(argv: list[str] | None = None) -> int:
    ap = argparse.ArgumentParser(description="Install vLLM-Ascend (v0.32.0rc1 & v0.34.0rc1) long-context & KV-offload fixes")
    ap.add_argument(
        "--site-packages",
        type=Path,
        default=Path(sysconfig.get_paths()["purelib"]),
        help="Target Python site-packages directory",
    )
    ap.add_argument(
        "--vllm-ascend-root",
        type=Path,
        default=Path("/vllm-workspace/vllm-ascend"),
        help="Path to vllm-ascend checkout with CANN build tree",
    )
    ap.add_argument(
        "--manifest",
        type=Path,
        default=Path("/opt/gpuworks/vllm-ascend-longctx-fixes.json"),
        help="Output JSON manifest path",
    )
    ap.add_argument("--python-only", action="store_true", help="Install only the Python V4 .pth hook")
    ap.add_argument("--ascendc", action="store_true", help="Also apply -F0 AscendC patches and rebuild kernels")
    ap.add_argument("--dry-run", action="store_true", help="Validate sources/patches and print actions without writing")
    args = ap.parse_args(argv)

    result = {"python_v4": install_python_hook(args.site_packages, dry_run=args.dry_run)}
    if args.ascendc and not args.python_only:
        result["ascendc"] = install_ascendc_kernels(args.vllm_ascend_root, dry_run=args.dry_run)

    if not args.dry_run and args.manifest:
        args.manifest.parent.mkdir(parents=True, exist_ok=True)
        args.manifest.write_text(json.dumps(result, indent=2, sort_keys=True) + "\n", encoding="utf-8")

    print(json.dumps(result, indent=2, sort_keys=True))
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
