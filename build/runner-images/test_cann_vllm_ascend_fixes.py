"""Offline verification tests for CANN vLLM-Ascend long-context & KV-offload fixes.

Runs without PyTorch, NPU hardware, or CANN toolchain via `make test-runner-image-scripts`.
"""
from __future__ import annotations

import ast
import importlib.util
from pathlib import Path
import py_compile
import re
import subprocess
import sys
import tempfile
import unittest

RUNNER_DIR = Path(__file__).resolve().parent
CANN_DIR = RUNNER_DIR / "cann"
FIX_DIR = CANN_DIR / "vllm-ascend-fixes"
QLI_DIR = FIX_DIR / "ascendc_qli_v7"
FQLIM_DIR = FIX_DIR / "ascendc_fqlim_v1"
TESTS_DIR = FIX_DIR / "tests"


class TestCannVllmAscendFixes(unittest.TestCase):
    def test_required_files_exist(self):
        expected = [
            FIX_DIR / "README.md",
            FIX_DIR / "sitecustomize_general_v4.py",
            FIX_DIR / "install_vllm_ascend_fixes.py",
            QLI_DIR / "ascendc_qli_v7.patch",
            QLI_DIR / "quant_lightning_indexer_v2_common_arch22.h",
            QLI_DIR / "quant_lightning_indexer_v2_kernel_arch22.h",
            QLI_DIR / "quant_lightning_indexer_v2_service_cube_arch22.h",
            QLI_DIR / "quant_lightning_indexer_v2_service_vector_arch22.h",
            FQLIM_DIR / "ascendc_fqlim_v1.patch",
            FQLIM_DIR / "fused_quant_lightning_indexer_manage_union.h",
            FQLIM_DIR / "fused_quant_lightning_indexer_manage_service_cube.h",
            TESTS_DIR / "test_qli_v2_correctness_perf.py",
            TESTS_DIR / "test_fused_qli_manage_correctness_perf.py",
            TESTS_DIR / "run_all_tests.sh",
        ]
        for path in expected:
            self.assertTrue(path.is_file(), f"Missing required fix artifact: {path}")

    def test_no_internal_ips_or_local_user_paths(self):
        ip_re = re.compile(r"\b(?:172\.(?:1[6-9]|2\d|3[01])|10\.\d+|192\.168)\.\d+\.\d+\b")
        home_re = re.compile(r"/home/[a-zA-Z0-9._-]+/")
        for path in sorted(FIX_DIR.rglob("*")):
            if not path.is_file() or "__pycache__" in path.parts:
                continue
            text = path.read_text(encoding="utf-8")
            self.assertIsNone(ip_re.search(text), f"Private IP leaked in {path}")
            self.assertIsNone(home_re.search(text), f"Local developer path leaked in {path}")

    def test_unified_diffs_have_clean_relative_headers(self):
        for patch_path, expected_prefix in (
            (QLI_DIR / "ascendc_qli_v7.patch", "a/csrc/attention/vllm_ascend_quant_lightning_indexer_v2/op_kernel/arch22/"),
            (FQLIM_DIR / "ascendc_fqlim_v1.patch", "a/csrc/attention/fused_quant_lightning_indexer_manage/op_kernel/"),
        ):
            text = patch_path.read_text(encoding="utf-8")
            self.assertIn(f"--- {expected_prefix}", text)
            self.assertIn("@@ ", text)
            self.assertNotIn("/tmp/", text)

    def test_qli_v7_stage7b_invariants(self):
        cube = (QLI_DIR / "quant_lightning_indexer_v2_service_cube_arch22.h").read_text(encoding="utf-8")
        # 4-slot L0C (32KB) + 4-slot L0B (16KB) + 8-slot dual-bank sL1 + 128-token S2_L0
        self.assertIn("S1G_BASIC_BLOCK_L0 = 64", cube)
        self.assertIn("S2_BASIC_BLOCK_L0 = 128", cube)
        self.assertIn("SL1_BUF_NUM = 8", cube)
        self.assertIn("L0C_SLOT_ELEM = 8 * 1024", cube)
        self.assertIn("L0B_SLOT_S8 = 16 * 1024", cube)
        self.assertIn("SetFixpipeNz2ndFlag(totalRows, 8, 2048)", cube)
        self.assertIn("p.ifTranspose = true;", cube)
        # Non-colliding Ascend 910B Event IDs
        self.assertIn("KEY_MTE1_MTE2_EVENT = EVENT_ID2", cube)
        self.assertIn("SL1_FIRST_FIX_MTE1_EVENT = EVENT_ID4", cube)

    def test_fqlim_v1_stage3b_invariants(self):
        union = (FQLIM_DIR / "fused_quant_lightning_indexer_manage_union.h").read_text(encoding="utf-8")
        cube = (FQLIM_DIR / "fused_quant_lightning_indexer_manage_service_cube.h").read_text(encoding="utf-8")
        # Union rewrite invariants: register-only binary-tree merge, __ubuf__ pointers, DMA eviction, empty-chunk skip
        self.assertIn("MergeManySortedUb", union)
        self.assertIn("EvictChunkVictimsOnlyDMA", union)
        self.assertIn("InsertIncomingSourcesDMA", union)
        self.assertIn("__ubuf__ int32_t *", union)
        self.assertIn("ReduceMin<float>", union)
        # No scalar TopkContains binary search inside ProcessGenericSteady
        pgs_start = union.index("void ProcessGenericSteady(")
        pgs_end = union.index("void ProcessGeneralizedSteady(", pgs_start)
        pgs_body = union[pgs_start:pgs_end]
        self.assertNotIn("TopkContains(", pgs_body)
        self.assertNotIn("cacheSlotsGm.GetValue(", pgs_body)
        self.assertNotIn("cacheSlotsGm.SetValue(", pgs_body)
        # Cube invariants: 64x256 K-reuse + L0A Q+W pinning + LoadData2D transpose + single-tile interleave
        self.assertIn("S1G_BASIC_BLOCK_L0 = 64", cube)
        self.assertIn("S2_BASIC_BLOCK_L0 = 256", cube)
        self.assertIn("MAX_PIN_M_BASE = 384", cube)
        self.assertIn("loadData2DParams.ifTranspose = true;", cube)
        self.assertIn("if (totalTiles == 1 && pinL0a)", cube)

    def test_python_scripts_compile_and_shell_syntax_valid(self):
        py_files = [
            FIX_DIR / "sitecustomize_general_v4.py",
            FIX_DIR / "install_vllm_ascend_fixes.py",
            TESTS_DIR / "test_qli_v2_correctness_perf.py",
            TESTS_DIR / "test_fused_qli_manage_correctness_perf.py",
        ]
        with tempfile.TemporaryDirectory() as tmpdir:
            for p in py_files:
                cfile = str(Path(tmpdir) / f"{p.stem}.pyc")
                py_compile.compile(str(p), cfile=cfile, doraise=True)
                ast.parse(p.read_text(encoding="utf-8"), filename=str(p))

        res = subprocess.run(["bash", "-n", str(TESTS_DIR / "run_all_tests.sh")], capture_output=True, text=True)
        self.assertEqual(res.returncode, 0, f"bash -n failed: {res.stderr}")

    def test_general_v4_topology_and_batch_gates_present(self):
        src = (FIX_DIR / "sitecustomize_general_v4.py").read_text(encoding="utf-8")
        # Confirm critical safety gates in General V4:
        # 1) Pre-AG INT8 gated by token threshold >= 512 (avoiding Decode ACLGraph regression)
        self.assertIn("512", src)
        # 2) DSpark non-final chunk skip strictly gated by dp_size == 1 (preventing DP>1 deadlock)
        self.assertIn("data_parallel_size", src)
        # 3) EPLB disabled cleanly in DSpark config
        self.assertIn("enable_eplb", src)

    def test_installer_python_only_is_idempotent(self):
        spec = importlib.util.spec_from_file_location("install_vllm_ascend_fixes", FIX_DIR / "install_vllm_ascend_fixes.py")
        mod = importlib.util.module_from_spec(spec)
        spec.loader.exec_module(mod)

        with tempfile.TemporaryDirectory() as tmp:
            sp = Path(tmp) / "site-packages"
            sp.mkdir()
            (sp / "sitecustomize.py").write_text("# pre-existing sitecustomize\n", encoding="utf-8")
            manifest = Path(tmp) / "manifest.json"

            rc1 = mod.main(["--python-only", "--site-packages", str(sp), "--manifest", str(manifest)])
            self.assertEqual(rc1, 0)
            self.assertTrue((sp / "gpuworks_vllm_ascend_general_v4.py").is_file())
            sc1 = (sp / "sitecustomize.py").read_text(encoding="utf-8")
            self.assertIn("# pre-existing sitecustomize", sc1)
            self.assertEqual(sc1.count(mod.HOOK_MARKER), 1)
            self.assertTrue(manifest.is_file())

            # Second invocation must be idempotent (no duplicate hook chaining)
            rc2 = mod.main(["--python-only", "--site-packages", str(sp), "--manifest", str(manifest)])
            self.assertEqual(rc2, 0)
            sc2 = (sp / "sitecustomize.py").read_text(encoding="utf-8")
            self.assertEqual(sc2, sc1)

    def test_dockerfile_wires_opt_in_longctx_fixes_arg(self):
        df = (CANN_DIR / "Dockerfile.vllm").read_text(encoding="utf-8")
        self.assertIn("ARG ASCEND_VLLM_LONGCTX_FIXES=0", df)
        self.assertIn("source=cann/vllm-ascend-fixes", df)
        self.assertIn("install_vllm_ascend_fixes.py", df)


if __name__ == "__main__":
    unittest.main()
