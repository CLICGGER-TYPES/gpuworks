#!/usr/bin/env python3
"""Unit tests for the Muse Glimmer 1.5 PPU-ZW810E vLLM 0.34.0 patch bundle."""

import hashlib
import io
from pathlib import Path
import sys
import tarfile
import tempfile
import unittest

HERE = Path(__file__).resolve().parent
sys.path.insert(0, str(HERE))

import apply as patch_apply  # noqa: E402
import build as patch_build  # noqa: E402


class MuseGlimmer15PatchBundleTest(unittest.TestCase):
    def test_archive_layout_and_determinism(self):
        first = patch_build.build_bytes()
        second = patch_build.build_bytes()
        self.assertEqual(first, second, "archive build must be byte-for-byte deterministic")
        with tarfile.open(fileobj=io.BytesIO(first), mode="r:gz") as tar:
            names = [m.name for m in tar.getmembers()]
            self.assertEqual(
                names,
                [
                    "apply.py",
                    "muse_glimmer.py.patch",
                    "muse_glimmer_tool_parser.py.patch",
                    "muse_reasoning_parser.py.patch",
                ],
            )
            for member in tar.getmembers():
                self.assertEqual(member.mtime, 0)
                self.assertEqual(member.uid, 0)
                self.assertEqual(member.gid, 0)

    def test_patch_headers_and_manifest_match(self):
        for rel_path, patch_name, before_sha, after_sha in patch_apply.FILES:
            patch_path = HERE / patch_name
            self.assertTrue(patch_path.is_file(), f"missing {patch_name}")
            text = patch_path.read_text(encoding="utf-8")
            self.assertIn(f"--- a/vllm/{rel_path}", text)
            self.assertIn(f"+++ b/vllm/{rel_path}", text)
            self.assertEqual(len(before_sha), 64)
            self.assertEqual(len(after_sha), 64)
            self.assertNotEqual(before_sha, after_sha)

    def test_python_fallback_applies_multi_hunk_and_rejects_mismatches(self):
        with tempfile.TemporaryDirectory() as td:
            root = Path(td)
            sample = root / "sample.py"
            sample.write_text("line1\nline2\nline3\nline4\nline5\nline6\n", encoding="utf-8")
            patch_file = root / "sample.patch"
            patch_file.write_text(
                "--- a/sample.py\n"
                "+++ b/sample.py\n"
                "@@ -1,3 +1,4 @@\n"
                " line1\n"
                "-line2\n"
                "+line2_patched\n"
                "+line2_extra\n"
                " line3\n"
                "@@ -4,3 +5,3 @@\n"
                " line4\n"
                "-line5\n"
                "+line5_patched\n"
                " line6\n",
                encoding="utf-8",
            )
            patch_apply.apply_unified_patch_python(sample, patch_file)
            self.assertEqual(
                sample.read_text(encoding="utf-8"),
                "line1\nline2_patched\nline2_extra\nline3\nline4\nline5_patched\nline6\n",
            )

            # Context mismatch must raise RuntimeError
            bad_ctx = root / "bad_ctx.patch"
            bad_ctx.write_text(
                "--- a/sample.py\n"
                "+++ b/sample.py\n"
                "@@ -1,2 +1,2 @@\n"
                " wrong_context\n"
                "-line2_patched\n"
                "+x\n",
                encoding="utf-8",
            )
            with self.assertRaises(RuntimeError) as ctx_err:
                patch_apply.apply_unified_patch_python(sample, bad_ctx)
            self.assertIn("Context mismatch", str(ctx_err.exception))

            # Delete mismatch must raise RuntimeError
            bad_del = root / "bad_del.patch"
            bad_del.write_text(
                "--- a/sample.py\n"
                "+++ b/sample.py\n"
                "@@ -1,2 +1,2 @@\n"
                " line1\n"
                "-wrong_deleted_line\n"
                "+x\n",
                encoding="utf-8",
            )
            with self.assertRaises(RuntimeError) as del_err:
                patch_apply.apply_unified_patch_python(sample, bad_del)
            self.assertIn("Delete mismatch", str(del_err.exception))

    def test_install_rejects_unexpected_source_sha(self):
        with tempfile.TemporaryDirectory() as td:
            pkg = Path(td)
            for rel_path, _, _, _ in patch_apply.FILES:
                target = pkg / rel_path
                target.parent.mkdir(parents=True, exist_ok=True)
                target.write_text("# wrong content\n", encoding="utf-8")
            with self.assertRaises(SystemExit) as ctx:
                patch_apply.install(pkg, HERE)
            self.assertIn("Unsupported vLLM source", str(ctx.exception))

    def test_install_skips_already_patched_files_idempotently(self):
        with tempfile.TemporaryDirectory() as td:
            pkg = Path(td)
            orig_files = patch_apply.FILES
            try:
                content = b"already patched\n"
                patched_sha = hashlib.sha256(content).hexdigest()
                target = pkg / "dummy.py"
                target.write_bytes(content)
                patch_apply.FILES = (("dummy.py", "unused.patch", "0" * 64, patched_sha),)
                self.assertEqual(patch_apply.install(pkg, HERE), 0)
            finally:
                patch_apply.FILES = orig_files


if __name__ == "__main__":
    unittest.main()
