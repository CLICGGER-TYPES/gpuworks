# SPDX-License-Identifier: Apache-2.0
"""Install Muse Glimmer 1.5 vision and parser fixes into vLLM 0.34.0."""

import hashlib
import importlib.util
import os
from pathlib import Path
import shutil
import subprocess
import tempfile

FILES = (
    (
        "model_executor/models/muse_glimmer.py",
        "muse_glimmer.py.patch",
        "f73de3c41551d69d4e9641175c97800098daa1aad7bebcbc06426ddf240eaa11",
        "61a86f5b019deccf3cf43f46e11b7ebd5f39734ef7b67b200f5f3399bf0c46d8",
    ),
    (
        "reasoning/muse_reasoning_parser.py",
        "muse_reasoning_parser.py.patch",
        "72fc8cc75a0e1f9ca725231ab2581cb2d5b2a102d3488461732ef342bcf96c10",
        "867010e2eca57d275e1be6075f709f000276ec094124e4f7d0ecb714de2e06b1",
    ),
    (
        "tool_parsers/muse_glimmer_tool_parser.py",
        "muse_glimmer_tool_parser.py.patch",
        "f2fcda570ef6df8b12baa8ed7025bb3c778f760614585bb5850591be3dbbde8f",
        "b4287e6e61f35e6d57a3eb0c35e2e99d4367a9c927b2c34227565edcf37a0532",
    ),
)


def digest(path: Path) -> str:
    return hashlib.sha256(path.read_bytes()).hexdigest()


def apply_unified_patch_python(target: Path, patch_path: Path) -> None:
    """Apply a strict unified diff (fuzz=0) without requiring the external patch binary."""
    orig_lines = target.read_text(encoding="utf-8").splitlines(keepends=True)
    diff_lines = patch_path.read_text(encoding="utf-8").splitlines(keepends=True)
    out: list[str] = []
    idx = 0
    i = 0
    while i < len(diff_lines):
        line = diff_lines[i]
        if not line.startswith("@@ "):
            i += 1
            continue
        header = line.split("@@")[1].strip()
        old_part = header.split(" ")[0]
        old_start = int(old_part[1:].split(",")[0])
        target_pos = old_start - 1
        while idx < target_pos:
            out.append(orig_lines[idx])
            idx += 1
        i += 1
        while i < len(diff_lines) and not diff_lines[i].startswith("@@ "):
            dl = diff_lines[i]
            if dl.startswith("\\ No newline"):
                i += 1
                continue
            tag, content = dl[0], dl[1:]
            if tag == " ":
                if orig_lines[idx] != content:
                    raise RuntimeError(f"Context mismatch at line {idx + 1} in {target}")
                out.append(orig_lines[idx])
                idx += 1
            elif tag == "-":
                if orig_lines[idx] != content:
                    raise RuntimeError(f"Delete mismatch at line {idx + 1} in {target}")
                idx += 1
            elif tag == "+":
                out.append(content)
            i += 1
    out.extend(orig_lines[idx:])
    target.write_text("".join(out), encoding="utf-8")


def apply_unified_patch(target: Path, patch_path: Path) -> None:
    if shutil.which("patch"):
        subprocess.run(
            ["patch", "--batch", "--forward", "--fuzz=0", str(target), str(patch_path)],
            check=True,
        )
        return
    apply_unified_patch_python(target, patch_path)


def install(package: Path, patch_dir: Path | None = None) -> int:
    base_dir = patch_dir or Path(__file__).resolve().parent
    pending = []
    for relative, patch_name, original, patched in FILES:
        target = package / relative
        actual = digest(target)
        if actual == patched:
            continue
        if actual != original:
            raise SystemExit(f"Unsupported vLLM source {target}: SHA-256 {actual}")
        pending.append((target, base_dir / patch_name, patched))

    for target, patch_path, patched in pending:
        with tempfile.TemporaryDirectory(dir=target.parent) as tmp:
            candidate = Path(tmp) / target.name
            shutil.copy2(target, candidate)
            apply_unified_patch(candidate, patch_path)
            if digest(candidate) != patched:
                raise SystemExit(
                    f"Unexpected Muse Glimmer 1.5 patch result for {target}"
                )
            os.replace(candidate, target)
    return len(pending)


def main() -> None:
    spec = importlib.util.find_spec("vllm")
    if spec is None or spec.origin is None:
        raise SystemExit("vllm package not found")
    applied = install(Path(spec.origin).parent)
    print(f"muse-glimmer-1.5 patch: applied {applied} file(s)")


if __name__ == "__main__":
    main()
