"""Hermetic unit tests for the GLM-5.4 PPU-ZW810E sitecustomize runtime adapter."""

import importlib.util
from pathlib import Path
import types
import unittest

HERE = Path(__file__).resolve().parent


def _load_sitecustomize():
    spec = importlib.util.spec_from_file_location("glm54_sc", HERE / "sitecustomize.py")
    mod = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(mod)
    return mod


class DummyTensor:
    """Minimal pure-Python tensor shim so unit tests run without PyTorch."""

    def __init__(self, data):
        self.data = data

    @property
    def shape(self):
        return (len(self.data), len(self.data[0])) if self.data else (0, 0)

    @property
    def ndim(self):
        return 2


class SpeculatorsDFlash2ConfigTest(unittest.TestCase):
    def setUp(self):
        self.sc = _load_sitecustomize()

    def test_normalizes_glm54_dflash2_speculators_config(self):
        raw = {
            "architectures": ["DFlash2DraftModel"],
            "aux_hidden_state_layer_ids": [82, 88, 94, 100, 106],
            "block_size": 8,
            "conv_group_size": 16,
            "conv_kernel_size": 2,
            "mask_token_id": 154856,
            "sample_from_anchor": False,
            "selector_rank": 256,
            "selector_top_k": 16,
            "sliding_window_non_causal": True,
            "transformer_layer_config": {
                "model_type": "qwen3",
                "hidden_size": 6144,
                "intermediate_size": 12288,
                "num_attention_heads": 96,
                "num_key_value_heads": 12,
                "head_dim": 64,
                "num_hidden_layers": 5,
                "vocab_size": 154880,
            },
        }
        out = self.sc.normalize_speculators_dflash2_config(raw)
        self.assertIsNotNone(out)
        self.assertEqual(out["model_type"], "qwen3")
        self.assertEqual(out["num_attention_heads"], 96)
        self.assertEqual(out["num_key_value_heads"], 48)
        self.assertEqual(out["_gw_orig_kv_heads"], 12)
        self.assertEqual(out["_gw_kv_repeat"], 4)
        self.assertEqual(out["target_layer_ids"], [81, 87, 93, 99, 105])
        self.assertEqual(out["dflash_config"]["block_size"], 8)
        self.assertEqual(out["dflash_config"]["selector_rank"], 256)
        self.assertEqual(out["dflash_config"]["selector_top_k"], 16)
        self.assertEqual(out["dflash_config"]["conv_group_size"], 16)
        self.assertEqual(out["dflash_config"]["conv_kernel_size"], 2)
        self.assertEqual(out["dflash_config"]["target_layer_ids"], [81, 87, 93, 99, 105])
        # Original input dict is never mutated
        self.assertNotIn("model_type", raw)

    def test_ignores_non_dflash2_configs(self):
        self.assertIsNone(self.sc.normalize_speculators_dflash2_config({"model_type": "qwen3"}))
        self.assertIsNone(
            self.sc.normalize_speculators_dflash2_config(
                {"architectures": ["DSparkDraftModel"], "transformer_layer_config": {"model_type": "qwen3"}}
            )
        )


class FinalLayerCapturePatchTest(unittest.TestCase):
    def setUp(self):
        self.sc = _load_sitecustomize()

    def test_captures_end_layer_before_final_norm(self):
        captured_list = []

        class FakeAuxList:
            def __init__(self):
                self.items = []

            def capture(self, h, *, owned=False):
                self.items.append((h, owned))

        class FakeRB:
            @staticmethod
            def final_norm(hidden_states, forward_batch, layernorm, capture=None, **kwargs):
                if capture is not None:
                    capture(hidden_states + "_pre_norm", owned=False)
                return hidden_states + "_normed"

        class FakeModel:
            def __init__(self):
                self.pp_group = types.SimpleNamespace(is_last_rank=True)
                self.end_layer = 106
                self.layers_to_capture = [82, 88, 94, 100, 106]
                self.dflash_capture = True
                self.config = types.SimpleNamespace(mhc=False)
                self.norm = object()
                self.finalize_norm = None

            def _prepare_aux_hidden_state(self, h):
                return h

            def forward(self, hidden_states, forward_batch):
                aux = FakeAuxList()
                for lid in [82, 88, 94, 100]:
                    aux.capture(f"L{lid}", owned=True)
                out = FakeRB.final_norm(hidden_states, forward_batch, self.norm)
                return out, aux

        fake_mod = types.SimpleNamespace(Glm5NextModel=FakeModel, residual_batch=FakeRB)
        self.sc.patch_glm5_next_dflash_final_capture(fake_mod)

        m = FakeModel()
        out_h, aux = m.forward("H105", None)
        self.assertEqual(out_h, "H105_normed")
        self.assertEqual([x[0] for x in aux.items], ["L82", "L88", "L94", "L100", "H105_pre_norm"])
        self.assertEqual(captured_list, [])


class GQAHeadMappingMathTest(unittest.TestCase):
    def test_4x_kv_expansion_is_bit_exact_for_tp16_and_tp8(self):
        # Verify every Q head h in [0, 96) maps to identical original KV head floor(h/8)
        for tp in (1, 2, 4, 8, 16):
            self.assertEqual(96 % tp, 0)
            self.assertEqual(48 % tp, 0)
            q_per_rank = 96 // tp
            kv_per_rank = 48 // tp
            ratio = q_per_rank // kv_per_rank
            self.assertEqual(ratio, 2)
            for rank in range(tp):
                for local_q in range(q_per_rank):
                    global_q = rank * q_per_rank + local_q
                    local_kv = local_q // ratio
                    global_kv48 = rank * kv_per_rank + local_kv
                    orig_kv12 = global_kv48 // 4
                    self.assertEqual(orig_kv12, global_q // 8)


class EpExpertRangeTest(unittest.TestCase):
    def setUp(self):
        self.sc = _load_sitecustomize()

    def test_ep_filter_partitions_256_experts_cleanly(self):
        orig_fn = self.sc._ep_rank_and_size
        try:
            for ep_size in (8, 16):
                seen = set()
                for rank in range(ep_size):
                    self.sc._ep_rank_and_size = lambda r=rank, s=ep_size: (r, s)
                    eids = self.sc._local_expert_id_set_for_count(256)
                    self.assertEqual(len(eids), 256 // ep_size)
                    self.assertTrue(seen.isdisjoint(eids))
                    seen |= eids
                self.assertEqual(seen, set(range(256)))
        finally:
            self.sc._ep_rank_and_size = orig_fn


class CompressedTensorsW4A8ReuseTest(unittest.TestCase):
    def setUp(self):
        self.sc = _load_sitecustomize()

    def test_xor_0x88_is_bit_exact_for_all_signed_int4_pairs(self):
        # Verify compressed-tensors unsigned (q+8) LSB-first int32 packing viewed
        # as uint8 and XORed with 0x88 matches PPU two's-complement LSB-first uint8
        # packing for every possible pair of signed INT4 values in [-8, 7].
        import struct

        for q0 in range(-8, 8):
            for q1 in range(-8, 8):
                # Pack 8 values (4 pairs) into little-endian int32 the way compressed-tensors does
                vals = [q0, q1, q1, q0, -8, 7, 0, -1]
                packed_i32 = 0
                for idx, q in enumerate(vals):
                    packed_i32 |= ((q + 8) & 0x0F) << (4 * idx)
                raw_bytes = struct.pack("<I", packed_i32)
                converted = bytes(b ^ 0x88 for b in raw_bytes)
                expected = bytes(
                    ((vals[2 * i] & 0x0F) | ((vals[2 * i + 1] & 0x0F) << 4))
                    for i in range(4)
                )
                self.assertEqual(converted, expected)

    def test_expert_regex_matches_compressed_tensors_and_mxfp8_suffixes(self):
        for suffix in ("weight", "weight_scale_inv", "weight_packed", "weight_scale", "weight_shape"):
            name = f"model.language_model.layers.23.mlp.experts.42.gate_proj.{suffix}"
            m = self.sc._EXPERT_RE.search(name)
            self.assertIsNotNone(m, f"failed to match {name}")
            self.assertEqual(int(m.group(1)), 42)
            self.assertEqual(m.group(2), "gate_proj")
            self.assertEqual(m.group(3), suffix)

    def test_compressed_tensors_stream_converts_experts_and_dense_cleanly(self):
        import struct

        class FakeTensor:
            def __init__(self, values, dtype, shape=None):
                self.values = values
                self.dtype = dtype
                self._shape = shape

            def to(self, *args, **kwargs):
                dt = kwargs.get("dtype")
                if dt is None:
                    for a in args:
                        if isinstance(a, str) and a in ("int8", "int32", "uint8", "float32", "bfloat16"):
                            dt = a
                return FakeTensor(self.values, dt or self.dtype, self._shape)

            def contiguous(self):
                return self

            def view(self, dtype):
                if self.dtype == "int32" and dtype == "uint8":
                    out = []
                    for v in self.values:
                        out.extend(struct.pack("<I", v & 0xFFFFFFFF))
                    return FakeTensor(out, "uint8")
                return FakeTensor(self.values, dtype)

            def __xor__(self, mask):
                return FakeTensor([b ^ mask for b in self.values], self.dtype)

            def __mul__(self, other):
                return FakeTensor([a * b for a, b in zip(self.values, other.values)], "float32")

        fake_torch = types.SimpleNamespace(
            int8="int8",
            int32="int32",
            uint8="uint8",
            float32="float32",
            bfloat16="bfloat16",
            float8_e4m3fn="float8_e4m3fn",
            cuda=types.SimpleNamespace(is_available=lambda: False),
            device=lambda x: x,
        )

        # Pack [-8, 7, 0, -1, 3, -4, 1, -2] as unsigned (q+8) LSB-first int32
        qs = [-8, 7, 0, -1, 3, -4, 1, -2]
        word = 0
        for i, q in enumerate(qs):
            word |= ((q + 8) & 0x0F) << (4 * i)

        inputs = [
            # Local expert 0 (kept & converted)
            ("model.language_model.layers.3.mlp.experts.0.gate_proj.weight_shape", FakeTensor([1, 8], "int64")),
            ("model.language_model.layers.3.mlp.experts.0.gate_proj.weight_packed", FakeTensor([word], "int32")),
            ("model.language_model.layers.3.mlp.experts.0.gate_proj.weight_scale", FakeTensor([0.25], "bfloat16")),
            # Non-local expert 128 (filtered out)
            ("model.language_model.layers.3.mlp.experts.128.gate_proj.weight_packed", FakeTensor([word], "int32")),
            # INT8 dense layer (dequantized to BF16)
            ("model.language_model.layers.0.self_attn.q_a_proj.weight", FakeTensor([10.0, -20.0], "int8")),
            ("model.language_model.layers.0.self_attn.q_a_proj.weight_scale", FakeTensor([0.5, 0.5], "float32")),
            # NextN layer 78 (filtered out for target)
            ("model.language_model.layers.78.mlp.experts.0.gate_proj.weight_packed", FakeTensor([word], "int32")),
            # Untouched BF16 layer
            ("lm_head.weight", FakeTensor([1.0], "bfloat16")),
        ]

        out = dict(
            self.sc._stream_mxfp8_weights(
                inputs,
                local_expert_ids={0},
                is_nextn=False,
                num_hidden_layers=78,
                w4a8_moe=True,
                bf16_dense=True,
                torch_mod=fake_torch,
            )
        )

        self.assertNotIn("model.language_model.layers.3.mlp.experts.0.gate_proj.weight_shape", out)
        self.assertNotIn("model.language_model.layers.3.mlp.experts.128.gate_proj.weight", out)
        self.assertNotIn("model.language_model.layers.78.mlp.experts.0.gate_proj.weight", out)

        exp_w = out["model.language_model.layers.3.mlp.experts.0.gate_proj.weight"]
        self.assertEqual(exp_w.dtype, "uint8")
        want_u8 = [((qs[2 * i] & 0x0F) | ((qs[2 * i + 1] & 0x0F) << 4)) for i in range(4)]
        self.assertEqual(exp_w.values, want_u8)

        exp_sc = out["model.language_model.layers.3.mlp.experts.0.gate_proj.weight_scale"]
        self.assertEqual(exp_sc.dtype, "float32")

        dense_w = out["model.language_model.layers.0.self_attn.q_a_proj.weight"]
        self.assertEqual(dense_w.dtype, "bfloat16")
        self.assertEqual(dense_w.values, [5.0, -10.0])
        self.assertNotIn("model.language_model.layers.0.self_attn.q_a_proj.weight_scale", out)
        self.assertIn("lm_head.weight", out)


if __name__ == "__main__":
    unittest.main()
