#!/usr/bin/env python3
"""Idempotent installer for vLLM-Ascend 0.32.0rc1 long-context & KV-offload fixes.

Installs:
  1. General Python V4 runtime hook (`sitecustomize_general_v4.py` chained from sitecustomize.py)
  2. Optional AscendC kernel rebuild & install (`--ascendc`) for:
     - VllmAscendQuantLightningIndexerV2  (QLI v7 Stage 7b, arch22)
     - FusedQuantLightningIndexerManage   (FQLIM v1 Stage 3b, normal + _relocatable)
"""
from __future__ import annotations

import argparse
import hashlib
import json
import os
from pathlib import Path
import shutil
import subprocess
import sys
import sysconfig

FIX_DIR = Path(__file__).resolve().parent
HOOK_MARKER = "# gpuworks:vllm_ascend_general_v4"
HOOK_SNIPPET = f"""\
{HOOK_MARKER}
try:
    import gpuworks_vllm_ascend_general_v4 as _gw_va_v4  # noqa: F401
except Exception as _gw_va_exc:
    import sys as _gw_sys
    print(f"[gpuworks] vllm-ascend general v4 hook warning: {{_gw_va_exc}}", file=_gw_sys.stderr)
"""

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
    sc_dst = site_packages / "sitecustomize.py"

    existing_sc = sc_dst.read_text(encoding="utf-8") if sc_dst.is_file() else ""
    needs_chain = HOOK_MARKER not in existing_sc

    if not dry_run:
        site_packages.mkdir(parents=True, exist_ok=True)
        shutil.copy2(src, mod_dst)
        if needs_chain:
            prefix = existing_sc
            if prefix and not prefix.endswith("\n"):
                prefix += "\n"
            sc_dst.write_text(prefix + HOOK_SNIPPET, encoding="utf-8")

    return {
        "module": str(mod_dst),
        "module_sha256": sha256_file(src),
        "sitecustomize": str(sc_dst),
        "chained_now": needs_chain,
    }


def _copy_headers(src_dir: Path, dst_dirs: list[Path], filenames: list[str], dry_run: bool) -> list[dict]:
    records = []
    for fn in filenames:
        src = src_dir / fn
        if not src.is_file():
            raise FileNotFoundError(f"Missing AscendC header: {src}")
        digest = sha256_file(src)
        for dst_dir in dst_dirs:
            if dst_dir.is_dir():
                dst = dst_dir / fn
                if not dry_run:
                    shutil.copy2(src, dst)
                records.append({"src": fn, "dst": str(dst), "sha256": digest})
    return records


def _run_opc_build(gen_dir: Path, build_custom: Path, sh_glob: str, py_entry: Path, out_dir: Path, dry_run: bool) -> list[str]:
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
    if not dry_run:
        if out_dir.exists():
            shutil.rmtree(out_dir)
        out_dir.mkdir(parents=True, exist_ok=True)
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

    qli_targets = [
        build_root / "src" / "vllm_ascend_quant_lightning_indexer_v2" / "op_kernel" / "arch22",
        csrc / "attention" / "vllm_ascend_quant_lightning_indexer_v2" / "op_kernel" / "arch22",
    ]
    fqlim_targets = [
        build_root / "src" / "fused_quant_lightning_indexer_manage" / "op_kernel",
        csrc / "attention" / "fused_quant_lightning_indexer_manage" / "op_kernel",
    ]

    qli_copied = _copy_headers(FIX_DIR / "ascendc_qli_v7", qli_targets, QLI_HEADERS, dry_run)
    fqlim_copied = _copy_headers(FIX_DIR / "ascendc_fqlim_v1", fqlim_targets, FQLIM_HEADERS, dry_run)

    qli_out = Path("/tmp/gpuworks_qli_v7_build")
    fqlim_out = Path("/tmp/gpuworks_fqlim_v1_build")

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

    installed_bins = []
    for out_dir, op_name in (
        (qli_out, "vllm_ascend_quant_lightning_indexer_v2"),
        (fqlim_out, "fused_quant_lightning_indexer_manage"),
    ):
        dst_dir = opp_kernel_root / op_name
        if not dry_run:
            dst_dir.mkdir(parents=True, exist_ok=True)
            for art in sorted(out_dir.glob("*")):
                if art.suffix in (".o", ".json"):
                    shutil.copy2(art, dst_dir / art.name)
                    installed_bins.append(str(dst_dir / art.name))
            shutil.rmtree(out_dir, ignore_errors=True)

    return {
        "qli_headers": qli_copied,
        "fqlim_headers": fqlim_copied,
        "qli_cmds": qli_cmds,
        "fqlim_cmds": fqlim_cmds,
        "installed_binaries": installed_bins,
    }


def main(argv: list[str] | None = None) -> int:
    ap = argparse.ArgumentParser(description="Install vLLM-Ascend 0.32.0rc1 long-context & KV-offload fixes")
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
    ap.add_argument("--python-only", action="store_true", help="Install only the Python V4 hook")
    ap.add_argument("--ascendc", action="store_true", help="Also rebuild and install AscendC QLI v7 & FQLIM v1 kernels")
    ap.add_argument("--dry-run", action="store_true", help="Validate sources and print actions without writing")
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
