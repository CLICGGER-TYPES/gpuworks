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


if __name__ == "__main__":
    unittest.main()
