"""Unit tests for the PPU-ZW810E DeepSeek-V4.1 SGLang SM 8.0 asset recipe."""

import importlib.util
import io
from pathlib import Path
import tarfile
import types
import unittest

HERE = Path(__file__).resolve().parent


def _load(name: str):
    spec = importlib.util.spec_from_file_location(name, HERE / f"{name}.py")
    mod = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(mod)
    return mod


class _FakeTensor:
    def __init__(self, data, dtype="float32"):
        self.data = self
        self.values = list(data)
        self.dtype = dtype

    def to(self, dtype):
        return _FakeTensor(self.values, dtype=dtype)

    def contiguous(self):
        return self

    def __sub__(self, other):
        return _FakeTensor([v - other for v in self.values], dtype=self.dtype)


class _FakeTorch:
    float8_e4m3fn = "fp8"
    bfloat16 = "bf16"
    float32 = "float32"
    uint8 = "uint8"

    def __init__(self, capability=(8, 0), available=True):
        self._cap = capability
        self._avail = available
        self.cuda = types.SimpleNamespace(
            is_available=lambda: self._avail,
            get_device_capability=lambda: self._cap,
        )
        self.nn = types.SimpleNamespace(
            Parameter=lambda tensor, requires_grad=False: tensor
        )

    @staticmethod
    def pow(base, exp):
        return _FakeTensor([base ** v for v in exp.values], dtype="float32")


class PatchTests(unittest.TestCase):
    def setUp(self):
        self.patch_mod = _load("sitecustomize")
        self.build_mod = _load("build")

    def _make_fp8_module(self):
        calls = {"orig_proc": 0, "orig_apply": 0}

        class Fp8LinearMethod:
            def __init__(self, quant_config):
                self.quant_config = quant_config
                self.use_marlin = True

            def process_weights_after_loading(self, layer):
                calls["orig_proc"] += 1
                return "orig_proc"

            def apply(self, layer, x, bias=None):
                calls["orig_apply"] += 1
                return ("orig_apply", layer, x, bias)

        return types.SimpleNamespace(Fp8LinearMethod=Fp8LinearMethod), calls

    def test_sm80_group32_dequantizes_ue8m0_and_uses_bf16_linear(self):
        fp8_mod, calls = self._make_fp8_module()
        fake_torch = _FakeTorch(capability=(8, 0))
        dequant_args = {}
        linear_calls = []

        def fake_dequant(w, s, block_size, out_dtype):
            dequant_args["scale_vals"] = s.values
            dequant_args["block_size"] = block_size
            dequant_args["out_dtype"] = out_dtype
            return _FakeTensor([1.0, 2.0], dtype=out_dtype)

        fake_functional = types.SimpleNamespace(
            linear=lambda x, w, bias=None: linear_calls.append((x.dtype, w.dtype, bias)) or "bf16_out"
        )

        self.assertTrue(
            self.patch_mod.patch_fp8_module(
                fp8_mod,
                torch_mod=fake_torch,
                functional_mod=fake_functional,
                block_quant_dequant_fn=fake_dequant,
            )
        )
        # Idempotent second call.
        self.assertFalse(
            self.patch_mod.patch_fp8_module(
                fp8_mod,
                torch_mod=fake_torch,
                functional_mod=fake_functional,
                block_quant_dequant_fn=fake_dequant,
            )
        )

        qcfg = types.SimpleNamespace(weight_block_size=[32, 32])
        method = fp8_mod.Fp8LinearMethod(qcfg)
        self.assertFalse(method.use_marlin)

        layer = types.SimpleNamespace(
            weight=_FakeTensor([3, 4], dtype="fp8"),
            weight_scale_inv=_FakeTensor([127, 128], dtype="uint8"),
            input_scale=_FakeTensor([1.0], dtype="float32"),
        )
        method.process_weights_after_loading(layer)
        self.assertEqual(calls["orig_proc"], 0)
        self.assertEqual(dequant_args["scale_vals"], [1.0, 2.0])
        self.assertEqual(dequant_args["block_size"], [32, 32])
        self.assertEqual(dequant_args["out_dtype"], "bf16")
        self.assertEqual(layer.weight.dtype, "bf16")
        self.assertFalse(hasattr(layer, "weight_scale_inv"))
        self.assertFalse(hasattr(layer, "input_scale"))

        out = method.apply(layer, _FakeTensor([0.5], dtype="float32"), bias="b")
        self.assertEqual(out, "bf16_out")
        self.assertEqual(linear_calls, [("bf16", "bf16", "b")])
        self.assertEqual(calls["orig_apply"], 0)

    def test_non_sm80_or_non_group32_passes_through(self):
        for cap, bs in [((8, 9), [32, 32]), ((9, 0), [32, 32]), ((8, 0), [128, 128])]:
            with self.subTest(capability=cap, block_size=bs):
                fp8_mod, calls = self._make_fp8_module()
                fake_torch = _FakeTorch(capability=cap)
                fake_functional = types.SimpleNamespace(linear=lambda *a, **kw: "unexpected")
                self.patch_mod.patch_fp8_module(
                    fp8_mod,
                    torch_mod=fake_torch,
                    functional_mod=fake_functional,
                    block_quant_dequant_fn=lambda *a, **kw: None,
                )
                method = fp8_mod.Fp8LinearMethod(types.SimpleNamespace(weight_block_size=bs))
                self.assertTrue(method.use_marlin)
                layer = types.SimpleNamespace(weight=_FakeTensor([1], dtype="fp8"))
                self.assertEqual(method.process_weights_after_loading(layer), "orig_proc")
                res = method.apply(layer, _FakeTensor([1], dtype="bf16"))
                self.assertEqual(res[0], "orig_apply")
                self.assertEqual(calls["orig_proc"], 1)
                self.assertEqual(calls["orig_apply"], 1)

    def test_archive_build_is_deterministic(self):
        first = self.build_mod.build_bytes()
        second = self.build_mod.build_bytes()
        self.assertEqual(first, second)
        with tarfile.open(fileobj=io.BytesIO(first), mode="r:gz") as tar:
            names = tar.getnames()
            self.assertEqual(names, ["sitecustomize.py"])
            content = tar.extractfile("sitecustomize.py").read()
            self.assertEqual(content, (HERE / "sitecustomize.py").read_bytes())

    def test_deep_gemm_entrypoint_routes_a8w4_and_passes_through_w4a16(self):
        fake_torch = _FakeTorch(capability=(8, 0))
        calls = {"orig_masked": 0, "orig_nopad": 0, "a8w4_masked": 0, "a8w4_nopad": 0}

        class _T:
            def __init__(self, shape, dtype):
                self.shape = shape
                self.dtype = dtype

            def reshape(self, *s):
                return _T(s, self.dtype)

            def view(self, *s):
                return _T(s, self.dtype)

        ep_mod = types.SimpleNamespace(
            grouped_gemm_nt_bf16i4bf16_masked=lambda *a, **kw: calls.__setitem__(
                "orig_masked", calls["orig_masked"] + 1
            ) or "orig_m",
            grouped_gemm_nt_bf16i4bf16_nopad=lambda *a, **kw: calls.__setitem__(
                "orig_nopad", calls["orig_nopad"] + 1
            ) or "orig_n",
        )
        dg_mod = types.SimpleNamespace(
            per_token_cast_to_int8=lambda x: (_T(x.shape, "int8"), _T((x.shape[0], 1), "float32")),
            m_grouped_gemm_int8_int4_bf16_nt_masked=lambda *a, **kw: calls.__setitem__(
                "a8w4_masked", calls["a8w4_masked"] + 1
            ) or "a8w4_m",
            m_grouped_gemm_int8_int4_bf16_nt_nopad=lambda *a, **kw: calls.__setitem__(
                "a8w4_nopad", calls["a8w4_nopad"] + 1
            ) or "a8w4_n",
        )

        self.assertTrue(self.patch_mod.patch_deep_gemm_entrypoint(ep_mod, fake_torch, dg_mod))
        self.assertFalse(self.patch_mod.patch_deep_gemm_entrypoint(ep_mod, fake_torch, dg_mod))

        lhs3 = _T((2, 4, 64), "bf16")
        lhs2 = _T((8, 64), "bf16")
        rhs_a8w4 = (_T((2, 32, 32), "uint8"), _T((2, 32, 1), "float32"))
        rhs_w4a16 = (_T((2, 4, 64), "int32"), _T((2, 2, 32), "uint8"))

        self.assertEqual(ep_mod.grouped_gemm_nt_bf16i4bf16_masked(lhs3, rhs_a8w4, None, None, 4), "a8w4_m")
        self.assertEqual(ep_mod.grouped_gemm_nt_bf16i4bf16_masked(lhs3, rhs_w4a16, None, None, 4), "orig_m")
        self.assertEqual(ep_mod.grouped_gemm_nt_bf16i4bf16_nopad(lhs2, rhs_a8w4, None, None), "a8w4_n")
        self.assertEqual(ep_mod.grouped_gemm_nt_bf16i4bf16_nopad(lhs2, rhs_w4a16, None, None), "orig_n")
        self.assertEqual(calls, {"orig_masked": 1, "orig_nopad": 1, "a8w4_masked": 1, "a8w4_nopad": 1})

    def test_dsv4_wo_a_routes_small_batch_g1_to_linear_and_falls_back(self):
        fake_torch = _FakeTorch(capability=(8, 0))
        orig_calls = []
        linear_calls = []

        class _T:
            def __init__(self, shape, dtype="bf16", contiguous=True):
                self.shape = shape
                self.ndim = len(shape)
                self.dtype = dtype
                self._contiguous = contiguous

            def is_contiguous(self):
                return self._contiguous

            def reshape(self, *s):
                return _T(s, self.dtype, self._contiguous)

            def squeeze(self, dim):
                self.assert_dim = dim
                new_shape = tuple(v for i, v in enumerate(self.shape) if not (i == dim and v == 1))
                return _T(new_shape, self.dtype, self._contiguous)

            def unsqueeze(self, dim):
                s = list(self.shape)
                s.insert(dim, 1)
                return _T(tuple(s), self.dtype, self._contiguous)

        def orig_wo_a(o, wo_a, fuse_mxfp8_quant=False, emit_fp8=False):
            orig_calls.append((o.shape, wo_a.shape, fuse_mxfp8_quant, emit_fp8))
            return "orig_wo_a"

        def fake_linear(x, w):
            linear_calls.append((x.shape, w.shape))
            return _T((x.shape[0], w.shape[0]), x.dtype)

        dsv4_mod = types.SimpleNamespace(_apply_wo_a_bf16_matmul=orig_wo_a)
        fake_functional = types.SimpleNamespace(linear=fake_linear)

        self.assertTrue(
            self.patch_mod.patch_dsv4_wo_a(
                dsv4_mod, torch_mod=fake_torch, functional_mod=fake_functional
            )
        )
        # Idempotent second call.
        self.assertFalse(
            self.patch_mod.patch_dsv4_wo_a(
                dsv4_mod, torch_mod=fake_torch, functional_mod=fake_functional
            )
        )

        # Fast path: G=1, T=64, bf16, contiguous, no fuse/emit_fp8.
        out = dsv4_mod._apply_wo_a_bf16_matmul(
            _T((64, 1, 512), "bf16"), _T((1, 2048, 512), "bf16")
        )
        self.assertEqual(out.shape, (64, 1, 2048))
        self.assertEqual(linear_calls, [((64, 512), (2048, 512))])
        self.assertEqual(orig_calls, [])

        # Fallback: G > 1.
        res = dsv4_mod._apply_wo_a_bf16_matmul(
            _T((16, 2, 512), "bf16"), _T((2, 2048, 512), "bf16")
        )
        self.assertEqual(res, "orig_wo_a")

        # Fallback: T > 64.
        res = dsv4_mod._apply_wo_a_bf16_matmul(
            _T((65, 1, 512), "bf16"), _T((1, 2048, 512), "bf16")
        )
        self.assertEqual(res, "orig_wo_a")

        # Fallback: fuse_mxfp8_quant=True (keyword and positional).
        res = dsv4_mod._apply_wo_a_bf16_matmul(
            _T((16, 1, 512), "bf16"),
            _T((1, 2048, 512), "bf16"),
            fuse_mxfp8_quant=True,
        )
        self.assertEqual(res, "orig_wo_a")
        res = dsv4_mod._apply_wo_a_bf16_matmul(
            _T((16, 1, 512), "bf16"),
            _T((1, 2048, 512), "bf16"),
            True,
        )
        self.assertEqual(res, "orig_wo_a")

        # Fallback: emit_fp8=True and non-contiguous wo_a.
        res = dsv4_mod._apply_wo_a_bf16_matmul(
            _T((16, 1, 512), "bf16"),
            _T((1, 2048, 512), "bf16"),
            emit_fp8=True,
        )
        self.assertEqual(res, "orig_wo_a")
        res = dsv4_mod._apply_wo_a_bf16_matmul(
            _T((16, 1, 512), "bf16"),
            _T((1, 2048, 512), "bf16", contiguous=False),
        )
        self.assertEqual(res, "orig_wo_a")

        self.assertEqual(len(linear_calls), 1)
        self.assertEqual(len(orig_calls), 6)


if __name__ == "__main__":
    unittest.main()
