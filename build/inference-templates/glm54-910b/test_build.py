"""Unit tests for the GLM-5.4 Ascend 910B template asset recipe."""
import io
import tarfile
import tempfile
import unittest
from pathlib import Path

import apply as glm54_apply
import build as glm54_build


class Glm54Ascend910BAssetTest(unittest.TestCase):
    def test_archive_is_deterministic_and_contains_all_files(self):
        first = glm54_build.build_archive_bytes()
        second = glm54_build.build_archive_bytes()
        self.assertEqual(first, second)

        with tarfile.open(fileobj=io.BytesIO(first), mode="r:gz") as tar:
            names = [m.name for m in tar.getmembers()]
            expected = sorted(["apply.py", *(diff for _, diff in glm54_build.DIFF_ENTRIES)])
            self.assertEqual(names, expected)
            for member in tar.getmembers():
                self.assertEqual(member.mtime, 0)
                self.assertEqual(member.mode, 0o644)

    def test_checked_in_archive_matches_recipe(self):
        self.assertTrue(glm54_build.ASSET.is_file(), f"Missing {glm54_build.ASSET}")
        self.assertEqual(glm54_build.ASSET.read_bytes(), glm54_build.build_archive_bytes())

    def test_apply_manifest_matches_build_entries(self):
        apply_pairs = tuple((rel, diff) for rel, diff, _, _ in glm54_apply.FILES)
        self.assertEqual(apply_pairs, glm54_build.DIFF_ENTRIES)

    def test_apply_rejects_unexpected_source_hash(self):
        with tempfile.TemporaryDirectory() as tmp:
            pkg = Path(tmp) / "vllm_ascend"
            for rel, _, _, _ in glm54_apply.FILES:
                target = pkg / rel
                target.parent.mkdir(parents=True, exist_ok=True)
                target.write_text("# unexpected content\n", encoding="utf-8")
            with self.assertRaises(SystemExit) as ctx:
                glm54_apply.apply_patches(pkg, Path(tmp))
            self.assertIn("Unsupported vllm_ascend source", str(ctx.exception))


if __name__ == "__main__":
    unittest.main()
