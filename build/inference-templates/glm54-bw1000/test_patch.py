#!/usr/bin/env python3
"""Unit tests for the GLM-5.4 Hygon BW1000 runtime patch asset recipe."""

import io
import json
import sys
import tarfile
import tempfile
import unittest
from pathlib import Path

HERE = Path(__file__).resolve().parent
sys.path.insert(0, str(HERE))

import apply_patch  # noqa: E402
import build  # noqa: E402


def _seed_fake_sglang(root: Path) -> None:
    fixtures = {
        "srt/configs/__init__.py": (
            "from sglang.srt.configs.glm5_next import (\n"
            "    Glm5NextConfig,\n"
            ")\n"
            '__all__ = [\n    "Glm5NextTextUnderscoreConfig",\n]\n'
        ),
        "srt/configs/model_config.py": (
            'ARCHS = [\n    "Glm5NextForConditionalGeneration",\n]\n'
            '        if is_draft_model and self.hf_config.architectures[0] in (\n'
            '            "Glm5NextForCausalLM",\n'
            '            "Glm5NextForConditionalGeneration",\n'
            '        ):\n'
            '            self.hf_config.architectures[0] += "NextN"\n'
            '        if (\n'
            '            "Glm5NextForCausalLMNextN" in self.hf_config.architectures\n'
            '            or "Glm5NextForConditionalGenerationNextN" in self.hf_config.architectures\n'
            '        ):\n'
            "            pass\n"
            '        elif (\n'
            '            "SarvamMLAForCausalLM" in self.hf_config.architectures\n'
            '            or "Glm5NextForCausalLM" in self.hf_config.architectures\n'
            '            or "Glm5NextForCausalLMNextN" in self.hf_config.architectures\n'
            '            or "Glm5NextForConditionalGeneration" in self.hf_config.architectures\n'
            '        ):\n'
            "            pass\n"
            "def is_multimodal():\n"
            '    return [\n    "Glm5NextForConditionalGeneration",\n]\n'
        ),
        "srt/configs/moe_model_registry.py": (
            'REGISTRY = {\n    "Glm5NextForConditionalGeneration": _DeepEPv2ModelPolicy(),\n}\n'
        ),
        "srt/arg_groups/model_overrides/deepseek_v2.py": (
            'MODELS = (\n    "Glm5NextForConditionalGeneration",\n)\n'
        ),
        "srt/layers/radix_attention.py": "        self.xai_temperature_len = -1\n",
        "srt/layers/attention/dsa_backend.py": (
            "        # Use MHA kernel if in MHA_ONE_SHOT mode\n"
            "        if self.use_mha:\n"
            "            pass\n"
            "        topk_transform_method = self.get_topk_transform_method(forward_mode)\n"
            "        topk_was_padded = (\n"
            "            topk_indices is not None and topk_indices.shape[0] != q_nope.shape[0]\n"
            "        )\n"
            "        # todo hisparse: to cover more backends\n"
            "        if self.hisparse_coordinator is not None:\n"
            "            pass\n"
            "            if q_rope is not None:\n"
            "                q_all = concat_mla_absorb_q_general(q_nope, q_rope)\n"
            "            skip_reused_topk_sort = (\n"
            "                False\n"
            "            )\n"
            '        if dsa_impl == "flashmla_sparse":\n'
            "            if q_rope is not None:\n"
            "                q_all = concat_mla_absorb_q_general(q_nope, q_rope)\n"
            "            return self._forward_flashmla_sparse(\n"
            "                q_all=q_all,\n"
            "                kv_cache=kv_cache,\n"
            "                page_table_1=page_table_1,\n"
            "                sm_scale=layer.scaling,\n"
            "                v_head_dim=layer.v_head_dim,\n"
            "                topk_length=metadata.dsa_cache_seqlens_int32,\n"
            "                attn_sink=attn_sink,\n"
            "            )\n"
            "        attn_sink: Optional[torch.Tensor] = None,\n"
            "        indices_are_sorted: bool = False,\n"
            "    ) -> torch.Tensor:\n"
            "        if raw_sparse_prefill_fwd is not None:\n"
            "            o, _, _ = raw_sparse_prefill_fwd(\n"
            "                q_input,\n"
            "                kv_cache,\n"
            "                indices_input,\n"
            "                sm_scale,\n"
            "                v_head_dim,\n"
            "                None,\n"
            "                topk_length,\n"
            "            )\n"
            "        else:\n"
            "            o, _, _ = flash_mla_sparse_fwd(\n"
            "                q=q_input,\n"
            "                kv=kv_cache,\n"
            "                indices=indices_input,\n"
            "                sm_scale=sm_scale,\n"
            "                d_v=v_head_dim,\n"
            "                attn_sink=sink_input,\n"
            "                topk_length=topk_length,\n"
            "            )\n\n"
            "        # Trim output back to original num_heads if we padded\n"
            "        if need_padding:\n"
            "            o = o[:, :num_heads, :]\n\n"
            "        return o\n"
        ),
        "srt/models/deepseek_v2.py": (
            "        handler = AttentionBackendRegistry.get_handler(attention_backend)\n"
            "        return resolve_rocm_forward_method(handler(self, forward_batch))\n"
            "        # NOTE modification to rope_scaling must be done early enough, b/c e.g. Indexer needs it\n"
            "        if rope_scaling:\n"
            '            rope_scaling["rope_type"] = "deepseek_yarn"\n'
            '            if rope_scaling and rope_scaling.get("apply_yarn_scaling", True):\n'
            "                self.scaling = compute_mla_mscale_scaling(rope_scaling, self.scaling)\n"
            "        else:\n"
            "            self.rotary_emb = None\n"
            "        self.use_deepseek_yarn_rope = rope_scaling is not None\n"
        ),
        "srt/models/deepseek_common/attention_forward_methods/forward_mla.py": (
            "        if not self.next_skip_topk:\n"
            "            return output, None\n"
            "        else:\n"
            "            return output, topk_indices\n"
        ),
        "srt/models/deepseek_common/attention_forward_methods/forward_mla_rocm.py": (
            "        if not self.next_skip_topk:\n"
            "            return output, None\n"
            "        else:\n"
            "            return output, topk_indices\n"
        ),
        "srt/models/glm5_next.py": (
            "@torch.compile\n"
            "def swiglu_clamped(y: torch.Tensor, limit: float):\n"
            "    gate, up = torch.chunk(y, 2, dim=-1)\n"
            "    gate = torch.clamp(gate, max=limit)\n"
            "    up = torch.clamp(up, min=-limit, max=limit)\n"
            "    return F.silu(gate) * up\n"
            "                is_nextn=is_nextn,\n"
            "                skip_rope=True,\n"
            "            )\n"
            "        self.layers, self.start_layer, self.end_layer = make_pp_layers(\n"
            "            config.num_hidden_layers,\n"
            "            lambda idx, prefix: Glm5NextDecoderLayer(\n"
            "                config=config,\n"
            "                layer_id=idx,\n"
            "                quant_config=quant_config,\n"
            "                prefix=prefix,\n"
            "                alt_stream=self.alt_stream,\n"
            "            ),\n"
            "    def get_input_embeddings(self) -> torch.Tensor:\n"
            '            self.model = Glm5NextModel(\n'
            '                text_config, quant_config, prefix=add_prefix("model", prefix)\n'
            "            )\n"
            "    def pad_input_ids(self, input_ids: array, mm_inputs: MultimodalInputs) -> array:\n"
            "            hidden_states = residual_batch.complete_output(hidden_states, forward_batch)\n"
            "            if not forward_batch.forward_mode.is_idle():\n"
            "                hidden_states = residual_batch.final_norm(\n"
            "                    hidden_states, forward_batch, self.norm\n"
            "                )\n"
        ),
        "srt/models/dflash.py": (
            '    if layer_type == "sliding_attention":\n'
            "        sliding_window_size = get_dflash_attention_sliding_window_size(config)\n"
            "        assert sliding_window_size is not None\n"
            "        return sliding_window_size, _get_dflash_attention_type(\n"
            "            config, default=AttentionType.DECODER\n"
            "        )\n"
        ),
        "srt/model_loader/loader.py": (
            "        if isinstance(module, BaseLayerWithLoRA):\n"
            "            continue\n"
            '        quant_method = getattr(module, "quant_method", None)\n'
            "        for module, quant_method in _modules_with_quant_method(model):\n"
            "            # When quant methods need to process weights after loading\n"
            "            # (for repacking, quantizing, etc), they expect parameters\n"
            "            # to be on the global target device. This scope is for the\n"
            "            # case where cpu offloading is used, where we will move the\n"
            "            # parameters onto device for processing and back off after.\n"
            "            with device_loading_context(module, target_device):\n"
            "                quant_method.process_weights_after_loading(module)\n"
            "            post_load_weights(model)\n\n"
            "            for _, module in model.named_modules():\n"
            '                quant_method = getattr(module, "quant_method", None)\n'
            "                if quant_method is not None:\n"
            "                    # Skip FusedMoE layers already quantized during init (FP8 or FP4)\n"
            "                    if (\n"
            '                        hasattr(module, "is_weights_quantized")\n'
            "                        and module.is_weights_quantized()\n"
            "                    ):\n"
            "                        continue\n"
            "                    quant_method.process_weights_after_loading(module)\n"
        ),
        "srt/multimodal/processors/glm4v.py": (
            "    from sglang.srt.models.glm5_next import Glm5NextForConditionalGeneration\n"
            "except ImportError:\n"
            "    Glm5NextForConditionalGeneration = None\n"
            "            Glm5NextForConditionalGeneration,\n"
        ),
        "srt/parser/python_chat_template.py": '    "Glm5NextForConditionalGeneration": GLM53_FLASH,\n',
        "kernels/ops/attention/rotary_triton.py": (
            "    q_stride,\n    k_stride,\n    positions_stride,\n    n_qh: tl.constexpr,\n"
            "        fhq = tl.arange(0, pad_n_qh)[:, None] * hd + tl.arange(0, pad_hd // 2)[None, :]\n"
            "        fhk = tl.arange(0, pad_n_kh)[:, None] * hd + tl.arange(0, pad_hd // 2)[None, :]\n"
            "        bq = tl.arange(0, pad_n_qh)[:, None] * hd\n"
            "        bk = tl.arange(0, pad_n_kh)[:, None] * hd\n"
            "    num_tokens, n_q_dim = q.shape\n"
            "    n_k_dim = k.shape[1]\n"
            "    n_qh = n_q_dim // head_size\n"
            "    n_kh = n_k_dim // head_size\n"
            "    pad_n_qh = triton.next_power_of_2(n_qh)\n"
            "    pad_n_kh = triton.next_power_of_2(n_kh)\n"
            "    pad_hd = triton.next_power_of_2(head_size)\n"
            "    _triton_mrope_forward_fused[(num_tokens,)](\n"
            "        q,\n"
            "        k,\n"
            "        cos_sin_cache,\n"
            "        positions,\n"
            "        q.stride(0),\n"
            "        k.stride(0),\n"
            "        positions.stride(0),\n"
        ),
        "kernels/ops/gemm/hcu_lmhead.py": "        and w.shape[0] >= 32768\n",
        "srt/layers/quantization/compressed_tensors/schemes/compressed_tensors_w8a8_int8.py": (
            "        else:\n"
            "            output_dtype = x.dtype\n"
            "            x_q, x_scale = per_token_quant_int8(x)\n"
        ),
        "srt/layers/quantization/compressed_tensors/schemes/compressed_tensors_w4a8_int8_moe.py": (
            "        w13 = w4a8_weight_repack_impl(w13, use_deepep=True)\n"
            "        w2 = w4a8_weight_repack_impl(w2, use_deepep=True)\n"
            "        torch.ops.sglang.m_grouped_w4a8_gemm_nt_masked(\n            q_a1,\n"
            "        torch.ops.sglang.m_grouped_w4a8_gemm_nt_masked(\n            q_a2,\n"
            "        masked_output = self._run_deep_gemm_masked(\n"
            "            layer, masked_x, masked_m, expected_m, guard_activation_scales=True\n"
            "        )\n"
            "        if num_tokens == 0:\n"
            "            return StandardCombineInput(hidden_states=torch.zeros_like(x))\n"
            "        else:\n"
            "            expected_m = int(masked_m.max().item())\n"
            "            if expected_m == 0:\n"
            "                return StandardCombineInput(hidden_states=torch.zeros_like(x))\n"
            "            padded_m = ((expected_m + 63) // 64) * 64\n"
            "        masked_output = self._run_deep_gemm_masked(\n"
            "            layer, masked_x, masked_m, expected_m, guard_activation_scales=True\n"
            "        )\n"
        ),
        "srt/layers/moe/token_dispatcher/standard.py": (
            "def _map_topk_ids_to_local_experts(\n"
            "    topk_ids: torch.Tensor, local_expert_mapping: torch.Tensor\n"
            ") -> torch.Tensor:\n"
            '    """Map global expert ids while preserving the ``-1`` drop sentinel."""\n'
            "    return torch.where(\n"
            "        (topk_ids < 0) | (topk_ids >= local_expert_mapping.numel()),\n"
            "        -1,\n"
            "        local_expert_mapping[topk_ids.clamp(0, local_expert_mapping.numel() - 1)],\n"
            "    )\n"
        ),
        "srt/mem_cache/pool_host/dsa.py": (
            "        self._live_target_layers = [\n"
            "            layer\n"
            "            for layer in range(owned_start, owned_end)\n"
            "            if declared is None or layer in declared\n"
            "        ]\n"
            "        self.packed_device_index_buffers = [\n"
            "            self._get_device_index_k_cache_for_transfer(self.device_pool)[layer]\n"
            "            for layer in self._live_target_layers\n"
            "        ]\n"
            "        host_layer_id = (\n"
            "            self._draft_host_layer(layer_id)\n"
            "            if is_draft\n"
            "            else self._host_layer_index(layer_id)\n"
            "        )\n"
            "        device_layer_id = 0 if is_draft else layer_id\n"
            "        host_layer_id = (\n"
            "            self._draft_host_layer(layer_id)\n"
            "            if is_draft\n"
            "            else self._host_layer_index(layer_id)\n"
            "        )\n"
            "        device_layer_id = 0 if is_draft else layer_id\n"
        ),
    }
    for rel, content in fixtures.items():
        p = root / rel
        p.parent.mkdir(parents=True, exist_ok=True)
        p.write_text(content)


class Glm54Bw1000PatchTest(unittest.TestCase):
    def test_build_is_deterministic_and_complete(self):
        b1 = build.build_bytes()
        b2 = build.build_bytes()
        self.assertEqual(b1, b2)
        with tarfile.open(fileobj=io.BytesIO(b1), mode="r:gz") as tar:
            names = sorted(m.name for m in tar.getmembers())
        self.assertIn("apply_patch.py", names)
        self.assertIn("files/srt/models/glm_loop.py", names)
        self.assertIn("files/srt/models/glm_loop_nextn.py", names)
        self.assertIn("files/srt/layers/attention/dsa/hcu_dsa_loop.py", names)
        self.assertIn(
            "files/srt/layers/quantization/compressed_tensors/schemes/hcu_fast_int8_linear.py",
            names,
        )
        self.assertIn(
            "files/srt/layers/quantization/compressed_tensors/schemes/hcu_fast_standard_w4a8_moe.py",
            names,
        )

    def test_apply_patch_idempotent_on_synthetic_sglang(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp) / "sglang"
            _seed_fake_sglang(root)
            apply_patch.apply_sglang_patches(root)
            first_pass = {
                p.relative_to(root): p.read_text()
                for p in sorted(root.rglob("*.py"))
            }
            # Second pass must be a strict no-op.
            apply_patch.apply_sglang_patches(root)
            second_pass = {
                p.relative_to(root): p.read_text()
                for p in sorted(root.rglob("*.py"))
            }
            self.assertEqual(first_pass, second_pass)
            self.assertIn("GPUWORKS_HCU_W4A8_HIPC", first_pass[Path("srt/layers/quantization/compressed_tensors/schemes/compressed_tensors_w4a8_int8_moe.py")])
            self.assertIn("_HCU_PREFILL_MAX_EXPERT_M", first_pass[Path("srt/layers/quantization/compressed_tensors/schemes/compressed_tensors_w4a8_int8_moe.py")])
            self.assertIn("_fast_map_local_experts_kernel", first_pass[Path("srt/layers/moe/token_dispatcher/standard.py")])
            self.assertIn("sliding_window_non_causal", first_pass[Path("srt/models/dflash.py")])
            self.assertIn("w.shape[0] >= 8192", first_pass[Path("kernels/ops/gemm/hcu_lmhead.py")])
            self.assertIn("if limit is not None:", first_pass[Path("srt/models/glm5_next.py")])
            self.assertNotIn("@torch.compile", first_pass[Path("srt/models/glm5_next.py")])
            self.assertIn("indexer_layer_id_to_index", first_pass[Path("srt/mem_cache/pool_host/dsa.py")])


if __name__ == "__main__":
    unittest.main()
