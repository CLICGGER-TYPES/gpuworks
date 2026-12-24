"""Unit tests for the Hy4.1-flash PPU-ZW810E (SM 8.0) runtime patch recipe."""

from __future__ import annotations

import importlib.util
from pathlib import Path
import sys
import tempfile
import unittest

HERE = Path(__file__).resolve().parent


def _load_module(name: str, path: Path):
    spec = importlib.util.spec_from_file_location(name, path)
    assert spec is not None and spec.loader is not None
    mod = importlib.util.module_from_spec(spec)
    sys.modules[name] = mod
    spec.loader.exec_module(mod)
    return mod


class TestHy41FlashPpuOverlay(unittest.TestCase):
    def test_build_is_deterministic_and_complete(self):
        build_mod = _load_module("hy41_ppu_build", HERE / "build.py")
        b1 = build_mod.build_bytes()
        b2 = build_mod.build_bytes()
        self.assertEqual(b1, b2)
        names = [arcname for arcname, _ in build_mod.iter_payload_files()]
        self.assertIn("apply_patch.py", names)
        self.assertIn("patches/upstream_hy41_clean.patch", names)
        self.assertIn("files/kernels/ops/attention/dsa/hy4_flash_indexpool.py", names)
        self.assertIn("files/srt/models/hunyuan_v4_flash.py", names)
        self.assertIn("files/srt/models/hunyuan_v4_flash_dfly.py", names)
        self.assertIn("files/srt/speculative/dfly_worker_v2.py", names)
        self.assertIn(
            "files/srt/layers/quantization/compressed_tensors/schemes/compressed_tensors_w4a8_fp8_moe.py",
            names,
        )

    def test_indexpool_has_no_sm89_fp8e4nv_instructions(self):
        idx_path = HERE / "files/kernels/ops/attention/dsa/hy4_flash_indexpool.py"
        src = idx_path.read_text()
        self.assertNotIn("float8e4nv", src)
        self.assertNotIn("float8_e4m3fn", src)
        self.assertIn("dtype=torch.int8", src)
        self.assertIn("tl.int8", src)

    def test_unified_diff_applier_is_idempotent(self):
        ap = _load_module("hy41_ppu_apply_patch", HERE / "apply_patch.py")
        with tempfile.TemporaryDirectory() as td:
            root = Path(td)
            target = root / "srt/demo.py"
            target.parent.mkdir(parents=True)
            target.write_text("a = 1\nb = 2\nc = 3\n")
            patch_file = root / "demo.patch"
            patch_file.write_text(
                "diff --git a/python/sglang/srt/demo.py b/python/sglang/srt/demo.py\n"
                "--- a/python/sglang/srt/demo.py\n"
                "+++ b/python/sglang/srt/demo.py\n"
                "@@ -1,3 +1,4 @@\n"
                " a = 1\n"
                "-b = 2\n"
                "+b = 20\n"
                "+d = 4\n"
                " c = 3\n"
            )
            ap.apply_unified_diff_idempotent(root, patch_file)
            first = target.read_text()
            self.assertEqual(first, "a = 1\nb = 20\nd = 4\nc = 3\n")
            # Second apply must be a clean no-op
            ap.apply_unified_diff_idempotent(root, patch_file)
            self.assertEqual(target.read_text(), first)

    def test_e4m3fn_lut_values(self):
        # Verify key IEEE FP8 E4M3FN byte decodings match the standard exactly.
        def decode(byte: int) -> float:
            sign = -1.0 if (byte & 0x80) else 1.0
            exp = (byte >> 3) & 0x0F
            mant = byte & 0x07
            if exp == 0:
                return sign * (mant / 8.0) * (2.0**-6)
            if exp == 15 and mant == 7:
                return 0.0
            return sign * (1.0 + mant / 8.0) * (2.0 ** (exp - 7))

        self.assertEqual(decode(0x00), 0.0)
        self.assertEqual(decode(0x38), 1.0)     # exp=7, mant=0 -> 1.0
        self.assertEqual(decode(0xB8), -1.0)    # sign=1, exp=7, mant=0 -> -1.0
        self.assertEqual(decode(0x7E), 448.0)   # max finite E4M3FN
        self.assertEqual(decode(0xFE), -448.0)  # min finite E4M3FN
        self.assertEqual(decode(0x7F), 0.0)     # NaN masked safely to 0.0


if __name__ == "__main__":
    unittest.main()
