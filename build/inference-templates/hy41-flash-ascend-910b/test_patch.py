"""Offline tests for the Hy4.1-flash Ascend 910B runtime patch recipe."""

from __future__ import annotations

import importlib.util
from pathlib import Path
import py_compile
import re
import tarfile
import tempfile
import unittest
import io

HERE = Path(__file__).resolve().parent


def _load_module(name: str, path: Path):
    spec = importlib.util.spec_from_file_location(name, path)
    assert spec is not None and spec.loader is not None
    mod = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(mod)
    return mod


class Hy41Ascend910BPatchTest(unittest.TestCase):
    def test_build_is_deterministic_and_contains_expected_files(self):
        build_mod = _load_module("hy41_910b_build", HERE / "build.py")
        b1 = build_mod.build_bytes()
        b2 = build_mod.build_bytes()
        self.assertEqual(b1, b2)
        self.assertLess(len(b1), 256 * 1024)
        with tarfile.open(fileobj=io.BytesIO(b1), mode="r:gz") as tar:
            names = tar.getnames()
        self.assertIn("apply_patch.py", names)
        self.assertIn("files/vllm_ascend/ops/triton/hy_v4_flash/opt910b_kernels.py", names)
        self.assertIn("patches/hy41_ascend_910b.patch", names)

    def test_python_sources_compile(self):
        for py_file in [
            HERE / "build.py",
            HERE / "apply_patch.py",
            HERE / "files/vllm_ascend/ops/triton/hy_v4_flash/opt910b_kernels.py",
        ]:
            py_compile.compile(str(py_file), doraise=True)

    def test_patch_applies_cleanly_and_is_idempotent_on_synthetic_targets(self):
        apply_mod = _load_module("hy41_910b_apply", HERE / "apply_patch.py")
        patch_text = (HERE / "patches/hy41_ascend_910b.patch").read_text()
        file_chunks = [c for c in re.split(r"(?=^diff --git )", patch_text, flags=re.M) if c.strip()]
        self.assertGreaterEqual(len(file_chunks), 10)

        with tempfile.TemporaryDirectory() as tmp:
            va_root = Path(tmp) / "vllm_ascend"
            # Reconstruct minimal pre-patch target files from each hunk's old lines.
            for chunk in file_chunks:
                lines = chunk.splitlines()
                m = re.match(r"^diff --git a/vllm_ascend/(\S+) b/vllm_ascend/(\S+)$", lines[0])
                self.assertIsNotNone(m, lines[0])
                assert m is not None
                rel = m.group(2)
                target = va_root / rel
                target.parent.mkdir(parents=True, exist_ok=True)
                old_sections: list[str] = []
                i = 0
                while i < len(lines):
                    if lines[i].startswith("@@ "):
                        i += 1
                        sec = []
                        while i < len(lines) and not lines[i].startswith("@@ "):
                            ln = lines[i]
                            if ln.startswith((" ", "-")):
                                sec.append(ln[1:])
                            i += 1
                        old_sections.append("\n".join(sec))
                    else:
                        i += 1
                target.write_text("\n# --- separator ---\n".join(old_sections) + "\n")

            # First apply
            apply_mod.apply_all(va_root)
            self.assertTrue((va_root / "ops/triton/hy_v4_flash/opt910b_kernels.py").is_file())
            snap_after_first = {
                p.relative_to(va_root).as_posix(): p.read_bytes()
                for p in sorted(va_root.rglob("*.py"))
            }

            # Second apply must be a no-op (idempotent)
            apply_mod.apply_all(va_root)
            snap_after_second = {
                p.relative_to(va_root).as_posix(): p.read_bytes()
                for p in sorted(va_root.rglob("*.py"))
            }
            self.assertEqual(snap_after_first, snap_after_second)


if __name__ == "__main__":
    unittest.main()
