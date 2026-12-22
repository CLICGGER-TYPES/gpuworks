"""Offline verification and behavioral tests for CANN vLLM-Ascend long-context & KV-offload fixes.

Runs without PyTorch, NPU hardware, or CANN toolchain via `make test-runner-image-scripts`.
"""
from __future__ import annotations

import ast
import importlib.machinery
import importlib.util
import os
from pathlib import Path
import py_compile
import re
import subprocess
import sys
import tempfile
import types
import unittest

RUNNER_DIR = Path(__file__).resolve().parent
CANN_DIR = RUNNER_DIR / "cann"
FIX_DIR = CANN_DIR / "vllm-ascend-fixes"
QLI_DIR = FIX_DIR / "ascendc_qli_v8"
FQLIM_DIR = FIX_DIR / "ascendc_fqlim_v1"
TESTS_DIR = FIX_DIR / "tests"


def _load_module(path: Path, name: str):
    spec = importlib.util.spec_from_file_location(name, str(path))
    mod = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(mod)
    return mod


class TestCannVllmAscendFixes(unittest.TestCase):
    def test_required_files_and_no_full_upstream_header_copies(self):
        expected = [
            FIX_DIR / "README.md",
            FIX_DIR / "sitecustomize_general_v4.py",
            FIX_DIR / "install_vllm_ascend_fixes.py",
            QLI_DIR / "ascendc_qli_v8_v032.patch",
            QLI_DIR / "ascendc_qli_v8_v034.patch",
            FQLIM_DIR / "ascendc_fqlim_v1.patch",
            TESTS_DIR / "test_ascendc_kernels_correctness.py",
            RUNNER_DIR / "NOTICE",
        ]
        for path in expected:
            self.assertTrue(path.is_file(), f"Missing required fix artifact: {path}")

        # Must ship minimal unified .patch diffs only — never duplicate full upstream .h headers
        stray_headers = list(QLI_DIR.glob("*.h")) + list(FQLIM_DIR.glob("*.h"))
        self.assertEqual(stray_headers, [], f"Full upstream headers must not be committed: {stray_headers}")

        notice = (RUNNER_DIR / "NOTICE").read_text(encoding="utf-8")
        self.assertIn("CANN-2.0", notice)
        self.assertIn("vllm-ascend-fixes", notice)

    def test_no_internal_ips_or_personal_env_leaks(self):
        ip_re = re.compile(r"\b(?:172\.(?:1[6-9]|2\d|3[01])|10\.\d+|192\.168)\.\d+\.\d+\b")
        home_re = re.compile(r"/home/[a-zA-Z0-9._-]+/")
        forbidden_tokens = ("ascendc_qli_dev", "/root/ascendc_test_suite")
        for path in sorted(FIX_DIR.rglob("*")):
            if not path.is_file() or "__pycache__" in path.parts:
                continue
            text = path.read_text(encoding="utf-8")
            self.assertIsNone(ip_re.search(text), f"Private IP leaked in {path}")
            self.assertIsNone(home_re.search(text), f"Local developer path leaked in {path}")
            for tok in forbidden_tokens:
                self.assertNotIn(tok, text, f"Forbidden token {tok!r} leaked in {path}")

    def test_unified_diffs_have_clean_relative_headers_and_key_invariants(self):
        qli_v032 = (QLI_DIR / "ascendc_qli_v8_v032.patch").read_text(encoding="utf-8")
        qli_v034 = (QLI_DIR / "ascendc_qli_v8_v034.patch").read_text(encoding="utf-8")
        fqlim_patch = (FQLIM_DIR / "ascendc_fqlim_v1.patch").read_text(encoding="utf-8")

        for qli_patch in (qli_v032, qli_v034):
            self.assertIn("--- a/csrc/attention/quant_lightning_indexer_v2/op_kernel/arch22/", qli_patch)
            self.assertNotIn("/tmp/", qli_patch)
            self.assertNotIn("- * Licensed under", qli_patch)
            self.assertIn("HOST_USER_WS_PER_CORE_ARCH22", qli_patch)
            self.assertIn("s2BaseSize_ == 2048", qli_patch)

        self.assertIn("--- a/csrc/attention/fused_quant_lightning_indexer_manage/op_kernel/", fqlim_patch)
        self.assertNotIn("/tmp/", fqlim_patch)
        # Must NOT modify or strip upstream license headers
        self.assertNotIn("- * Licensed under", fqlim_patch)

        # QLI v8 (v0.32) invariants: dual-cQK + monotonic dual-cWS (`wsCSlotIdx_`) + overlapped l0bS
        self.assertIn("MAX_WS_ROWS_PER_SLOT = 4", qli_v032)
        self.assertIn("MAX_S1_L0_SLOTS = 4", qli_v032)
        self.assertIn("MAX_S2_BLKS = 16", qli_v032)
        self.assertIn("KEY_BUF_NUM = 2", qli_v032)
        self.assertIn("wsCSlotIdx_", qli_v032)
        self.assertNotIn("4-slot Key L1 (64KB)", qli_v032)

        # QLI v8 (v0.34) invariants: fixed CalcMmInfo s2GmOffset copy, DMA bitmap merge, shift-only Vec0, candDriven intact
        self.assertIn("mmInfo.s2GmOffset = lastMmInfo.s2GmOffset;", qli_v034)
        self.assertIn("AscendC::DataCopy(partnerUb, mode2BitmapGm_[partnerBase], cpIn);", qli_v034)
        self.assertIn("!hasCandidateBlockLength_", qli_v034)

        # FQLIM v1 critical/major invariants: blkCnt == 0 guard, gSize <= 64 guard, single-list dedup
        self.assertIn("if (blkCnt == 0)", fqlim_patch)
        self.assertIn("gSize <= S1G_BASIC_BLOCK_L0", fqlim_patch)
        self.assertIn("MergeManySortedUb", fqlim_patch)
        self.assertIn("EvictChunkVictimsOnlyDMA", fqlim_patch)

    def test_python_scripts_compile_cleanly(self):
        py_files = [
            FIX_DIR / "sitecustomize_general_v4.py",
            FIX_DIR / "install_vllm_ascend_fixes.py",
            TESTS_DIR / "test_ascendc_kernels_correctness.py",
        ]
        with tempfile.TemporaryDirectory() as tmpdir:
            for p in py_files:
                cfile = str(Path(tmpdir) / f"{p.stem}.pyc")
                py_compile.compile(str(p), cfile=cfile, doraise=True)
                ast.parse(p.read_text(encoding="utf-8"), filename=str(p))

    def test_general_v4_invalid_env_does_not_crash_import(self):
        old_en = os.environ.get("ENABLE_GENERAL_PATCHES")
        old_min = os.environ.get("PATCH_INT8_AG_MIN_TOKENS")
        os.environ["ENABLE_GENERAL_PATCHES"] = "0"
        os.environ["PATCH_INT8_AG_MIN_TOKENS"] = "not-an-int"
        try:
            mod = _load_module(FIX_DIR / "sitecustomize_general_v4.py", "gw_v4_bad_env_test")
            self.assertEqual(mod._INT8_AG_MIN_TOKENS, 512)
        finally:
            if old_en is None:
                os.environ.pop("ENABLE_GENERAL_PATCHES", None)
            else:
                os.environ["ENABLE_GENERAL_PATCHES"] = old_en
            if old_min is None:
                os.environ.pop("PATCH_INT8_AG_MIN_TOKENS", None)
            else:
                os.environ["PATCH_INT8_AG_MIN_TOKENS"] = old_min

    def test_general_v4_ep_global_token_guard_and_replace_allreduce_passthrough(self):
        old_en = os.environ.get("ENABLE_GENERAL_PATCHES")
        os.environ["ENABLE_GENERAL_PATCHES"] = "0"
        try:
            v4 = _load_module(FIX_DIR / "sitecustomize_general_v4.py", "gw_v4_ep_test")
        finally:
            if old_en is None:
                os.environ.pop("ENABLE_GENERAL_PATCHES", None)
            else:
                os.environ["ENABLE_GENERAL_PATCHES"] = old_en

        # Build lightweight stub modules for torch / torch_npu / vllm / vllm_ascend
        quant_calls = []
        ag_calls = []
        orig_ep_calls = []
        orig_dp_calls = []

        class _FakeTensor:
            def __init__(self, n):
                self.shape = (n, 8)

        class _QuantType:
            NONE = 0
            W8A8 = 1
            W4A8 = 2
            W8A8MXFP = 3

        class _ExtraCtx:
            max_tokens_across_dp = None
            max_tokens_across_pcp = None
            num_tokens = None

        class _FakeDpGroup:
            def all_gather(self, x, dim=0):
                ag_calls.append(("dp", x))
                return x

        class _MoEPrepareOutput:
            def __init__(self, **kw):
                self.kw = kw

        class _PrepareFinalize:
            def __init__(
                self,
                *,
                ep_size=8,
                tp_size=8,
                dp_size=1,
                pcp_size=1,
                is_sp=True,
                lora=None,
                apply_rw=False,
                experts_per_token=2,
            ):
                self.lora_context = lora
                self._is_sp = is_sp
                self.moe_config = types.SimpleNamespace(
                    ep_size=ep_size,
                    tp_size=tp_size,
                    dp_size=dp_size,
                    pcp_size=pcp_size,
                    dp_group=_FakeDpGroup(),
                    apply_router_weight_on_input=apply_rw,
                    experts_per_token=experts_per_token,
                )

            def _use_ep_sequence_parallel(self):
                return self._is_sp

            def prepare(self, hidden_states, router_logits, replace_allreduce=False, quant_type=_QuantType.NONE):
                if self._use_ep_sequence_parallel():
                    return self._prepare_with_ep_group(hidden_states, router_logits, quant_type)
                return self._prepare_with_dp_group(hidden_states, router_logits, replace_allreduce)

            def _prepare_with_ep_group(self, hidden_states, router_logits, quant_type=_QuantType.NONE):
                orig_ep_calls.append((hidden_states.shape[0], quant_type))
                return "ORIG_EP"

            def _prepare_with_dp_group(self, hidden_states, router_logits, replace_allreduce=False, quant_type=_QuantType.NONE):
                orig_dp_calls.append((hidden_states.shape[0], replace_allreduce, quant_type))
                return "ORIG_DP"

        fake_torch = types.ModuleType("torch")
        fake_torch.nn = types.SimpleNamespace(functional=types.SimpleNamespace())
        fake_torch.float8_e4m3fn = "fp8"
        fake_torch.ops = types.SimpleNamespace(
            vllm=types.SimpleNamespace(
                maybe_all_gather_and_maybe_unpad=lambda x: (ag_calls.append(x), x)[1]
            )
        )
        fake_torch_npu = types.ModuleType("torch_npu")
        fake_torch_npu.npu_dynamic_quant = lambda x: (quant_calls.append(x.shape[0]), (x, _FakeTensor(x.shape[0])))[1]

        stubs = {
            "torch": fake_torch,
            "torch.nn": fake_torch.nn,
            "torch_npu": fake_torch_npu,
            "vllm": types.ModuleType("vllm"),
            "vllm.distributed": types.ModuleType("vllm.distributed"),
            "vllm.distributed.parallel_state": types.SimpleNamespace(get_pcp_group=lambda: None),
            "vllm_ascend": types.ModuleType("vllm_ascend"),
            "vllm_ascend.ascend_forward_context": types.SimpleNamespace(_EXTRA_CTX=_ExtraCtx),
            "vllm_ascend.ops": types.ModuleType("vllm_ascend.ops"),
            "vllm_ascend.ops.fused_moe": types.ModuleType("vllm_ascend.ops.fused_moe"),
            "vllm_ascend.ops.fused_moe.dataclass": types.ModuleType("vllm_ascend.ops.fused_moe.dataclass"),
            "vllm_ascend.ops.fused_moe.dataclass.prepare_finalize": types.SimpleNamespace(MoEPrepareOutput=_MoEPrepareOutput),
            "vllm_ascend.quantization": types.ModuleType("vllm_ascend.quantization"),
            "vllm_ascend.quantization.quant_type": types.SimpleNamespace(QuantType=_QuantType),
            "vllm_ascend.quantization.utils": types.SimpleNamespace(DynamicMXQuantScaleAlg=types.SimpleNamespace(CEIL=0)),
        }
        saved = {k: sys.modules.get(k) for k in stubs}
        sys.modules.update(stubs)
        try:
            target_mod = types.SimpleNamespace(PrepareAndFinalizeWithAllGather=_PrepareFinalize)
            v4._patch_prepare_finalize_general(target_mod)

            # 1) Uneven local shard (512) with NO global count across ep_size=8 -> must NOT diverge, delegates to orig_ep
            pf = _PrepareFinalize(ep_size=8, tp_size=8, dp_size=2)
            _ExtraCtx.max_tokens_across_dp = None
            _ExtraCtx.num_tokens = 1024  # local to DP rank: must NOT be trusted when dp_size > 1!
            self.assertEqual(pf._prepare_with_ep_group(_FakeTensor(512), _FakeTensor(512), _QuantType.W4A8), "ORIG_EP")
            self.assertEqual(quant_calls, [])

            # 2) Global max_tokens_across_dp >= 512 -> both uneven shards (511 and 512) take IDENTICAL INT8 3-AG path!
            _ExtraCtx.max_tokens_across_dp = 512
            res_511 = pf._prepare_with_ep_group(_FakeTensor(511), _FakeTensor(511), _QuantType.W4A8)
            res_512 = pf._prepare_with_ep_group(_FakeTensor(512), _FakeTensor(512), _QuantType.W4A8)
            self.assertIsInstance(res_511, _MoEPrepareOutput)
            self.assertIsInstance(res_512, _MoEPrepareOutput)
            self.assertEqual(quant_calls, [511, 512])

            # 3) can_pre_quant guard (lora_context set or apply_router_weight_on_input=True or experts_per_token==1)
            quant_calls.clear()
            for bad_pf in (
                _PrepareFinalize(dp_size=2, lora="active"),
                _PrepareFinalize(dp_size=2, apply_rw=True),
                _PrepareFinalize(dp_size=2, experts_per_token=1),
            ):
                self.assertEqual(bad_pf._prepare_with_ep_group(_FakeTensor(1024), _FakeTensor(1024), _QuantType.W4A8), "ORIG_EP")
            self.assertEqual(quant_calls, [])

            # 4) prepare() must forward quant_type to _prepare_with_dp_group (upstream dropped quant_type!)
            dp_pf = _PrepareFinalize(ep_size=2, tp_size=1, dp_size=2, is_sp=False)
            _ExtraCtx.max_tokens_across_dp = 1024
            dp_res = dp_pf.prepare(_FakeTensor(1024), _FakeTensor(1024), replace_allreduce=False, quant_type=_QuantType.W4A8)
            self.assertIsInstance(dp_res, _MoEPrepareOutput)
            self.assertEqual(quant_calls, [1024])
            self.assertIsNotNone(dp_res.kw["pertoken_scale"])

            # 5) replace_allreduce=True in _prepare_with_dp_group must delegate to orig_dp (never silently ignored)
            self.assertEqual(
                pf._prepare_with_dp_group(_FakeTensor(1024), _FakeTensor(1024), replace_allreduce=True, quant_type=_QuantType.W4A8),
                "ORIG_DP",
            )
            self.assertEqual(orig_dp_calls, [(1024, True, _QuantType.W4A8)])

            # 6) Hybrid dp_size > 1 and pcp_size > 1 must fall back safely to orig_ep (no cross-group divergence)
            quant_calls.clear()
            hybrid_pf = _PrepareFinalize(ep_size=8, tp_size=2, dp_size=2, pcp_size=2)
            _ExtraCtx.max_tokens_across_dp = 1024
            _ExtraCtx.max_tokens_across_pcp = 1024
            self.assertEqual(
                hybrid_pf._prepare_with_ep_group(_FakeTensor(1024), _FakeTensor(1024), _QuantType.W4A8),
                "ORIG_EP",
            )
            self.assertEqual(quant_calls, [])

            # 7) 3-arg upstream orig_dp (without quant_type param) must NOT raise TypeError on replace_allreduce=True
            orig_dp_3arg_calls = []

            class _PrepareFinalize3Arg(_PrepareFinalize):
                def _prepare_with_dp_group(self, hidden_states, router_logits, replace_allreduce=False):
                    orig_dp_3arg_calls.append((hidden_states.shape[0], replace_allreduce))
                    return "ORIG_DP_3ARG"

            v4._patch_prepare_finalize_general(types.SimpleNamespace(PrepareAndFinalizeWithAllGather=_PrepareFinalize3Arg))
            pf3 = _PrepareFinalize3Arg(ep_size=2, tp_size=1, dp_size=2, is_sp=False)
            self.assertEqual(
                pf3.prepare(_FakeTensor(1024), _FakeTensor(1024), replace_allreduce=True, quant_type=_QuantType.W4A8),
                "ORIG_DP_3ARG",
            )
            self.assertEqual(orig_dp_3arg_calls, [(1024, True)])
        finally:
            for k, prev in saved.items():
                if prev is None:
                    sys.modules.pop(k, None)
                else:
                    sys.modules[k] = prev

    def test_general_v4_dspark_skip_dp1_vs_dp_gt_1_and_hook_safety(self):
        old_en = os.environ.get("ENABLE_GENERAL_PATCHES")
        os.environ["ENABLE_GENERAL_PATCHES"] = "0"
        try:
            v4 = _load_module(FIX_DIR / "sitecustomize_general_v4.py", "gw_v4_hook_test")
        finally:
            if old_en is None:
                os.environ.pop("ENABLE_GENERAL_PATCHES", None)
            else:
                os.environ["ENABLE_GENERAL_PATCHES"] = old_en

        # _patch_dspark_skip behavioral check: dp_size=1 skips non-final prefill chunks; dp_size>1 never skips
        propose_calls = []

        class _FakeSpeculator:
            def __init__(self, dp_size: int):
                self.vllm_config = types.SimpleNamespace(parallel_config=types.SimpleNamespace(data_parallel_size=dp_size))
                self.draft_tokens = ["SKIP_DRAFT_0", "SKIP_DRAFT_1"]

            def propose(self, input_batch, *args, dummy_run=False, is_profile=False, num_speculative_tokens=None, **kwargs):
                propose_calls.append((input_batch.num_reqs, num_speculative_tokens))
                return "ORIG_PROPOSE"

        fake_np = types.ModuleType("numpy")
        fake_np.all = lambda seq: all(seq)
        fake_np.diff = lambda seq: [seq[i + 1] - seq[i] for i in range(len(seq) - 1)]

        class _Arr(list):
            def __add__(self, other):
                return _Arr([a + b for a, b in zip(self, other)])

            def __sub__(self, other):
                return _Arr([a - b for a, b in zip(self, other)])

            def __gt__(self, scalar):
                return [a > scalar for a in self]

            def __getitem__(self, idx):
                res = super().__getitem__(idx)
                return _Arr(res) if isinstance(res, list) else res

        saved_np = sys.modules.get("numpy")
        sys.modules["numpy"] = fake_np
        try:
            spec_mod = types.SimpleNamespace(AscendDSparkSpeculator=_FakeSpeculator)
            v4._patch_dspark_skip(spec_mod)

            # Non-final chunk with rem = 2048 - 512 = 1536 > 256
            batch_far = types.SimpleNamespace(
                num_reqs=1,
                is_prefilling_np=_Arr([True]),
                prefill_len_np=_Arr([2048]),
                num_computed_prefill_tokens_np=_Arr([0]),
                query_start_loc_np=_Arr([0, 512]),
            )
            # dp=1 skips propose and returns draft_tokens[:1]
            self.assertEqual(_FakeSpeculator(dp_size=1).propose(batch_far, num_speculative_tokens=5), ["SKIP_DRAFT_0"])
            self.assertEqual(propose_calls, [])
            # dp=2 must NOT skip (prevents DP collective deadlock)
            self.assertEqual(_FakeSpeculator(dp_size=2).propose(batch_far, num_speculative_tokens=5), "ORIG_PROPOSE")
            self.assertEqual(propose_calls, [(1, 5)])
        finally:
            if saved_np is None:
                sys.modules.pop("numpy", None)
            else:
                sys.modules["numpy"] = saved_np

        # _patch_quant_q must tolerate missing attributes gracefully
        v4._patch_quant_q(types.SimpleNamespace())
        q_holder = types.SimpleNamespace(
            QuantizeIndexerQueryKernel=types.SimpleNamespace(BLOCK_ROWS=64),
            _QUANTIZE_INDEXER_QUERY_KERNEL=types.SimpleNamespace(BLOCK_ROWS=64),
        )
        v4._patch_quant_q(q_holder)
        self.assertEqual(q_holder.QuantizeIndexerQueryKernel.BLOCK_ROWS, 32)
        self.assertEqual(q_holder._QUANTIZE_INDEXER_QUERY_KERNEL.BLOCK_ROWS, 32)

        # _Hook.find_spec must ignore legacy meta_path finders without find_spec
        hook = v4._Hook()
        legacy_finder = object()
        sys.meta_path.insert(0, legacy_finder)
        try:
            self.assertIsNone(hook.find_spec("vllm_ascend.ops.triton.quantize_indexer_query", None))
        finally:
            sys.meta_path.remove(legacy_finder)

    def test_installer_pth_hook_idempotency_and_strict_missing_dir_errors(self):
        mod = _load_module(FIX_DIR / "install_vllm_ascend_fixes.py", "install_vllm_ascend_fixes_test")
        with tempfile.TemporaryDirectory() as tmpdir:
            td = Path(tmpdir)
            sp = td / "site-packages"
            manifest = td / "manifest.json"
            rc1 = mod.main(["--python-only", "--site-packages", str(sp), "--manifest", str(manifest)])
            self.assertEqual(rc1, 0)
            self.assertTrue((sp / "gpuworks_vllm_ascend_general_v4.py").is_file())
            pth = sp / mod.PTH_FILENAME
            self.assertTrue(pth.is_file())
            self.assertEqual(pth.read_text(encoding="utf-8"), mod.PTH_LINE)

            # Second run must be idempotent
            rc2 = mod.main(["--python-only", "--site-packages", str(sp), "--manifest", str(manifest)])
            self.assertEqual(rc2, 0)
            self.assertEqual(pth.read_text(encoding="utf-8"), mod.PTH_LINE)

            # Missing target directory in _sync_patched_headers must raise FileNotFoundError (never silent 0-copy)
            with self.assertRaises(FileNotFoundError):
                mod._sync_patched_headers(td / "no_src", td / "no_dst", ["foo.h"], dry_run=True)

            # Missing workspace in apply_strict_patch must raise FileNotFoundError
            with self.assertRaises(FileNotFoundError):
                mod.apply_strict_patch(td / "missing_ws", mod.QLI_PATCH, dry_run=True)

            # Behavioral test of apply_strict_patch with real `patch`:
            # first call MUST apply (not falsely report already_applied), second call MUST report already_applied,
            # and drifted content MUST raise RuntimeError.
            ws = td / "ws"
            ws.mkdir()
            target = ws / "sample.h"
            target.write_text("line1\nold_val\nline3\n", encoding="utf-8")
            pf = td / "sample.patch"
            pf.write_text(
                "--- a/sample.h\n"
                "+++ b/sample.h\n"
                "@@ -1,3 +1,3 @@\n"
                " line1\n"
                "-old_val\n"
                "+new_val\n"
                " line3\n",
                encoding="utf-8",
            )
            r1 = mod.apply_strict_patch(ws, pf, dry_run=False)
            self.assertEqual(r1["status"], "applied")
            self.assertEqual(target.read_text(encoding="utf-8"), "line1\nnew_val\nline3\n")
            r2 = mod.apply_strict_patch(ws, pf, dry_run=False)
            self.assertEqual(r2["status"], "already_applied")
            target.write_text("line1\ndrifted\nline3\n", encoding="utf-8")
            with self.assertRaises(RuntimeError):
                mod.apply_strict_patch(ws, pf, dry_run=False)

            # Behavioral test of apply_strict_patch_candidates: selects exact -F0 matching candidate!
            ws2 = td / "ws2"
            ws2.mkdir()
            (ws2 / "ver.h").write_text("line1\nv034_orig\nline3\n", encoding="utf-8")
            p_v032 = td / "p_v032.patch"
            p_v032.write_text(
                "--- a/ver.h\n+++ b/ver.h\n@@ -1,3 +1,3 @@\n line1\n-v032_orig\n+v032_new\n line3\n",
                encoding="utf-8",
            )
            p_v034 = td / "p_v034.patch"
            p_v034.write_text(
                "--- a/ver.h\n+++ b/ver.h\n@@ -1,3 +1,3 @@\n line1\n-v034_orig\n+v034_new\n line3\n",
                encoding="utf-8",
            )
            c1 = mod.apply_strict_patch_candidates(ws2, (p_v032, p_v034), dry_run=False)
            self.assertEqual(c1["patch"], "p_v034.patch")
            self.assertEqual(c1["status"], "applied")
            self.assertEqual((ws2 / "ver.h").read_text(encoding="utf-8"), "line1\nv034_new\nline3\n")
            c2 = mod.apply_strict_patch_candidates(ws2, (p_v032, p_v034), dry_run=False)
            self.assertEqual(c2["patch"], "p_v034.patch")
            self.assertEqual(c2["status"], "already_applied")
            (ws2 / "ver.h").write_text("line1\nunknown_ver\nline3\n", encoding="utf-8")
            with self.assertRaises(RuntimeError):
                mod.apply_strict_patch_candidates(ws2, (p_v032, p_v034), dry_run=False)

    def test_general_v5_opt_in_pcie_p2p_allreduce_hook(self):
        # 1) Disabled by default (PATCH_PCIE_P2P_AR unset / 0): must NOT wrap NPUCommunicator.all_reduce
        old_en = os.environ.get("ENABLE_GENERAL_PATCHES")
        old_p2p = os.environ.get("PATCH_PCIE_P2P_AR")
        old_max = os.environ.get("PATCH_PCIE_P2P_AR_MAX_BYTES")
        os.environ["ENABLE_GENERAL_PATCHES"] = "0"
        os.environ["PATCH_PCIE_P2P_AR"] = "0"
        try:
            v5_off = _load_module(FIX_DIR / "sitecustomize_general_v4.py", "gw_v5_p2p_off")
            class _CommOff:
                def all_reduce(self, x):
                    return ("ORIG", x)
            orig_fn = _CommOff.all_reduce
            v5_off._patch_npu_communicator_pcie_ar(types.SimpleNamespace(NPUCommunicator=_CommOff))
            self.assertIs(_CommOff.all_reduce, orig_fn)

            # 2) Enabled (PATCH_PCIE_P2P_AR=1): routes contiguous BF16 <= max_bytes through PcieCommWorkspace,
            #    falls back cleanly on FP16 / non-contiguous / oversized tensors!
            os.environ["PATCH_PCIE_P2P_AR"] = "1"
            os.environ["PATCH_PCIE_P2P_AR_MAX_BYTES"] = "1024"
            v5_on = _load_module(FIX_DIR / "sitecustomize_general_v4.py", "gw_v5_p2p_on")

            pcie_calls = []
            orig_calls = []

            class _FakeTensor:
                def __init__(self, dtype, n_elems, elem_size=2, contig=True):
                    self.dtype = dtype
                    self._n = n_elems
                    self._es = elem_size
                    self._c = contig
                def is_contiguous(self):
                    return self._c
                def numel(self):
                    return self._n
                def element_size(self):
                    return self._es

            class _FakeWs:
                def all_reduce(self, x):
                    pcie_calls.append(x.numel())
                    return ("PCIE", x)

            class _FakePcieCommWs:
                @classmethod
                def create(cls, group=None, max_bytes=0, op="all_reduce"):
                    return _FakeWs()

            fake_torch = types.ModuleType("torch")
            fake_torch.bfloat16 = "bf16"
            fake_torch.float16 = "fp16"
            fake_gw = types.ModuleType("gpuworks_engine")
            fake_comm = types.ModuleType("gpuworks_engine.comm")
            fake_comm.PcieCommWorkspace = _FakePcieCommWs

            class _CommOn:
                world_size = 2
                device_group = "tp_grp"
                def all_reduce(self, x):
                    orig_calls.append(x.numel())
                    return ("ORIG", x)

            stubs = {"torch": fake_torch, "gpuworks_engine": fake_gw, "gpuworks_engine.comm": fake_comm}
            saved = {k: sys.modules.get(k) for k in stubs}
            sys.modules.update(stubs)
            try:
                v5_on._patch_npu_communicator_pcie_ar(types.SimpleNamespace(NPUCommunicator=_CommOn))
                c = _CommOn()
                # Contiguous BF16 256 elems (512 B <= 1024 B) -> PCIe fast path
                self.assertEqual(c.all_reduce(_FakeTensor("bf16", 256))[0], "PCIE")
                # Oversized BF16 1024 elems (2048 B > 1024 B) -> HCCL fallback
                self.assertEqual(c.all_reduce(_FakeTensor("bf16", 1024))[0], "ORIG")
                # FP16 256 elems -> HCCL fallback
                self.assertEqual(c.all_reduce(_FakeTensor("fp16", 256))[0], "ORIG")
                # Non-contiguous BF16 -> HCCL fallback
                self.assertEqual(c.all_reduce(_FakeTensor("bf16", 128, contig=False))[0], "ORIG")
                self.assertEqual(pcie_calls, [256])
                self.assertEqual(orig_calls, [1024, 256, 128])
            finally:
                for k, prev in saved.items():
                    if prev is None:
                        sys.modules.pop(k, None)
                    else:
                        sys.modules[k] = prev
        finally:
            for k, old in (("ENABLE_GENERAL_PATCHES", old_en), ("PATCH_PCIE_P2P_AR", old_p2p), ("PATCH_PCIE_P2P_AR_MAX_BYTES", old_max)):
                if old is None:
                    os.environ.pop(k, None)
                else:
                    os.environ[k] = old

    def test_dockerfile_wires_opt_in_arg_and_cann_setenv(self):
        df = (CANN_DIR / "Dockerfile.vllm").read_text(encoding="utf-8")
        self.assertIn("ARG ASCEND_VLLM_LONGCTX_FIXES=0", df)
        self.assertIn("cann/vllm-ascend-fixes", df)
        self.assertIn("set_env.sh", df)
        self.assertIn("install_vllm_ascend_fixes.py", df)


if __name__ == "__main__":
    unittest.main()
