#!/usr/bin/env python3
"""Shared helpers for HGGC / PPU SGLang 0.5.23 patch modules (Python 3.6+ compatible)."""

import importlib.util
import shutil
from pathlib import Path


def sglang_root() -> Path:
    spec = importlib.util.find_spec("sglang")
    if spec is None or not spec.submodule_search_locations:
        raise RuntimeError("Cannot locate installed sglang package")
    return Path(list(spec.submodule_search_locations)[0])


def backup_once(path: Path) -> None:
    bak = path.with_name(path.name + ".bak.hggc")
    if not bak.exists():
        shutil.copy2(str(path), str(bak))
        print(f"[BACKUP] {bak}")


def prepare_patch_target(
    path: Path,
    current_marker: str,
    old_markers=(),
    create_backup: bool = True,
) -> bool:
    """Ensure a clean backup exists and restore older patch revisions before re-applying.

    Returns True when ``current_marker`` is already present (caller should skip),
    or False when ``path`` is ready to be patched from a clean source state.
    """
    src = path.read_text(encoding="utf-8")
    if current_marker in src:
        return True
    if any(m in src for m in old_markers):
        for suf in (".bak.057", ".bak.hggc"):
            bak = path.with_name(path.name + suf)
            if bak.is_file():
                shutil.copy2(str(bak), str(path))
                print(f"[UPGRADE] Restored {path} from {bak.name} before applying latest patch")
                return False
        raise RuntimeError(
            f"{path} contains an older HGGC patch without a clean .bak.hggc backup; cannot safely upgrade"
        )
    if create_backup:
        backup_once(path)
    return False
