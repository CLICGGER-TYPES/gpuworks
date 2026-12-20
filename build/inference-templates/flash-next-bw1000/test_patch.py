"""CPU checks for the Hygon BW1000 patch payload and installer."""
import io
from pathlib import Path
import tarfile
import tempfile
import unittest
from unittest.mock import MagicMock, patch

import apply_patch
import build


# Minimal function shapes used by the installer. No engine or accelerator required.
SOURCES = {
    "layers/hc_mix_triton.py": (
        "def fused_hc_mix(\n    hyper_input_normed, w_down, w_up, hc, hs,\n):\n"
        "    rows, k = hyper_input_normed.shape\n"
        "    return fallback()\n"
    ),
    "mem_cache/qsa_kv_pool.py": (
        "def _scatter_rows(buffer, loc, values):\n"
        "    for i in range(loc.shape[0]):\n"
        "        buffer[loc[i]] = values[i]\n"
    ),
    "layers/quantization/slimquant_w4a8_marlin.py": (
        "def _patch_moe_c_align_non_cub_to_triton() -> None:\n"
        "    def moe_align_block_size():\n"
        "        fmc.moe_align_block_size_triton(\n"
        "            topk_ids,\n"
        "            num_experts,\n"
        "            block_size,\n"
        "            sorted_ids,\n"
        "            expert_ids,\n"
        "            num_tokens_post_pad,\n"
        "        )\n"
    ),
}


class BW1000PatchTest(unittest.TestCase):
    def setUp(self):
        root = tempfile.TemporaryDirectory()
        self.addCleanup(root.cleanup)
        self.srt = Path(root.name)
        for path, source in SOURCES.items():
            target = self.srt / path
            target.parent.mkdir(parents=True, exist_ok=True)
            target.write_text(source, encoding="utf-8")

    def snapshot(self):
        return {path: (self.srt / path).read_text(encoding="utf-8") for path in SOURCES}

    def test_scatter_dispatch_falls_back_outside_the_byte_copy_contract(self):
        torch = MagicMock()
        torch.version.hip = "6.3"
        torch.cuda.is_current_stream_capturing.return_value = False
        torch.cuda.get_device_properties.return_value.gcnArchName = "gfx936"
        scatter = MagicMock()
        scope = {"torch": torch, "_bw_scatter": scatter}
        exec("def dispatch(buffer, loc, values):\n" + apply_patch.QSA_DISPATCH, scope)
        buffer = MagicMock(device="cuda", dtype="bf16", ndim=2, shape=(1000, 8))
        loc = MagicMock(device="cuda", dtype=torch.int32, ndim=1, shape=(16,))
        loc.numel.return_value = 16
        values = MagicMock(device="cuda", dtype="bf16", ndim=2, shape=(16, 8))
        values[0].numel.return_value = 8
        values.element_size.return_value = 2
        scope["dispatch"](buffer, loc, values)
        scatter.assert_called_once_with(buffer, loc, values)
        for target, attr, value in [
            (values, "dtype", "fp32"), (loc, "ndim", 2), (values, "shape", (17, 8)),
            (loc, "dtype", torch.float32), (torch.version, "hip", None),
            (torch.cuda.is_current_stream_capturing, "return_value", True),
        ]:
            with self.subTest(attr=attr, value=value), patch.object(target, attr, value):
                buffer.reset_mock()
                scatter.reset_mock()
                scope["dispatch"](buffer, loc, values)
                scatter.assert_not_called()
                self.assertTrue(buffer.__setitem__.called)

    def test_repeat_start(self):
        apply_patch.apply(self.srt, w4a8_moe=True)
        installed = self.snapshot()
        for path, text in installed.items():
            self.assertNotEqual(text, SOURCES[path])
            compile(text, path, "exec")
        apply_patch.apply(self.srt, w4a8_moe=True)
        self.assertEqual(self.snapshot(), installed)

    def test_reject_drift_before_writing(self):
        for path, source in SOURCES.items():
            target = self.srt / path
            for change in ("pass\n", source + source):
                with self.subTest(path=path, change=change[:8]):
                    target.write_text(change, encoding="utf-8")
                    before = self.snapshot()
                    with self.assertRaises(SystemExit):
                        apply_patch.apply(self.srt, w4a8_moe=True)
                    self.assertEqual(self.snapshot(), before)
            target.write_text(source, encoding="utf-8")

    def test_shared_path_skips_moe(self):
        apply_patch.apply(self.srt)
        for path, installed in self.snapshot().items():
            self.assertEqual(installed == SOURCES[path], "slimquant" in path)

    def test_wrong_image(self):
        with patch.object(apply_patch, "version", return_value="0.5.18"):
            with self.assertRaisesRegex(SystemExit, "Unsupported Hygon"):
                apply_patch.main([])

    def test_shipped_files(self):
        data = build.build()
        self.assertEqual(data, build.OUTPUT.read_bytes())
        with tarfile.open(fileobj=io.BytesIO(data), mode="r:gz") as archive:
            self.assertEqual(tuple(archive.getnames()), build.FILES)
            for member in archive:
                self.assertTrue(member.isfile())
                self.assertEqual(archive.extractfile(member).read().decode(),
                                 (build.HERE / member.name).read_text(encoding="utf-8"))


if __name__ == "__main__":
    unittest.main()
