#!/usr/bin/env python3
"""Unit tests for the Hy4.1-Flash Hygon K100_AI (gfx928) runtime patch asset recipe."""

import io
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
            "from sglang.srt.configs.hy_v4 import HYV4Config\n"
            '__all__ = [\n    "HYV4Config",\n]\n'
        ),
        "srt/utils/hf_transformers/common.py": (
            "from sglang.srt.configs import (\n"
            "    HYV4Config,\n"
            ")\n"
            "CONFIGS = [\n"
            "        HYV4Config,\n"
            "]\n"
        ),
        "srt/configs/model_config.py": (
            'MLA_ARCHS = [\n            "HYV4ForCausalLM",\n            "HYV4ForCausalLMNextN",\n]\n'
            '        if (\n'
            '            "HYV4ForCausalLM" in self.hf_config.architectures\n'
            '            or "HYV4ForCausalLMNextN" in self.hf_config.architectures\n'
            '        ):\n'
            "            pass\n"
            "MULTIMODAL_MODEL_ARCHS = [\n"
            '    "Glm5NextForConditionalGeneration",\n'
            "]\n"
        ),
        "srt/configs/moe_model_registry.py": (
            'REGISTRY = {\n    "Glm5NextForConditionalGeneration": _DeepEPv2ModelPolicy(),\n}\n'
        ),
        "srt/arg_groups/model_overrides/deepseek_v2.py": (
            'MODELS = (\n    "HYV4ForCausalLM",\n    "HYV4ForCausalLMNextN",\n)\n'
        ),
        "srt/arg_groups/model_hook.py": (
            'ARCHS = (\n        "HYV4ForCausalLM",\n        "HYV4ForCausalLMNextN",\n)\n'
        ),
        "srt/arg_groups/overrides.py": (
            'if hf_config.architectures[0] in ("HYV4ForCausalLM", "HYV4ForCausalLMNextN"):\n'
            "    pass\n"
            'if model_arch in ("HYV4ForCausalLM", "HYV4ForCausalLMNextN"):\n'
            "    pass\n"
            'SINK_ARCHS = (\n        "HYV4ForCausalLM",\n        "HYV4ForCausalLMNextN",\n)\n'
        ),
        "srt/models/hunyuan_v4.py": "class HYV4Attention(DeepseekV2AttentionMLA):\n    pass\n",
        "srt/models/deepseek_v2.py": (
            "        # NOTE modification to rope_scaling must be done early enough, b/c e.g. Indexer needs it\n"
            "        if rope_scaling:\n"
            '            rope_scaling["rope_type"] = "deepseek_yarn"\n'
            '            if rope_scaling and rope_scaling.get("apply_yarn_scaling", True):\n'
            "                self.scaling = compute_mla_mscale_scaling(rope_scaling, self.scaling)\n"
            "        else:\n"
            "            self.rotary_emb = None\n"
            "        self.use_deepseek_yarn_rope = rope_scaling is not None\n"
        ),
        "srt/layers/moe/topk.py": (
            "    elif _use_lightop:\n"
            "        topk_weights, topk_ids = torch.ops.sglang.moe_fused_gate_hcu(\n"
            "            gating_output\n        )\n"
        ),
        "srt/speculative/spec_info.py": (
            "class SpeculativeAlgorithm(IntEnum):\n"
            "    DFLASH = auto()\n"
            "    def is_dflash(self) -> bool:\n"
            "        return self == SpeculativeAlgorithm.DFLASH\n"
            "    def is_dflash_family(self) -> bool:\n"
            "        return self.is_dflash() or self.is_dspark()\n"
            "    def supports_grammar_overlap(self) -> bool:\n"
            "        return self.is_eagle() or self.is_standalone() or self.is_dflash_family()\n"
            "    def resolve(self, server_args):\n"
            "        from sglang.srt.arg_groups.speculative_hook import (\n"
            "            _handle_dflash,\n"
            "        )\n"
            "        if self.is_dflash():\n"
            "            _handle_dflash(server_args)\n"
            "    def worker_cls(self):\n"
            "        if self.is_dflash():\n"
            "            # V2 worker drives both overlap and non-overlap (scheduler runs it\n"
            "            # synchronously when overlap is disabled), same as EAGLE.\n"
            "            from sglang.srt.speculative.dflash_worker_v2 import DFlashWorkerV2\n\n"
            "            return DFlashWorkerV2\n"
        ),
        "srt/arg_groups/fields/spec.py": (
            "    speculative_dflash_block_size: A[\n"
            "        Optional[int],\n"
            '        "DFLASH only. Block size (verify window length). Alias of --speculative-num-draft-tokens for DFLASH.",\n'
            "    ] = None\n"
        ),
        "srt/arg_groups/field_order.py": '    "speculative_dflash_block_size",\n',
        "srt/arg_groups/speculative_hook.py": "def _handle_uno(server_args):\n    pass\n",
        "srt/model_executor/model_runner_components/attention_backend_setup.py": (
            "    if dflash_use_aux_hidden_state:\n        pass\n"
        ),
        "srt/layers/attention/dsa_backend.py": (
            "        if topk_length is not None and topk_length.shape[0] != num_tokens:\n"
            "            # Metadata rows are expected to match q rows (the DP/CP padding\n"
            "            # helpers keep them aligned); fall back to full-width compute if\n"
            "            # they ever diverge.\n"
            "            topk_length = None\n"
            "        indices = page_table_1.unsqueeze(1)\n"
            "        assert (\n"
            "            indices.shape[-1] == self.dsa_index_topk\n"
            "        )  # requirement of FlashMLA decode kernel\n"
            "            if q_rope is not None:\n"
            "                q_all = concat_mla_absorb_q_general(q_nope, q_rope)\n"
            "            skip_reused_topk_sort = (\n"
            "                False\n"
            "            )\n"
            '        elif dsa_impl == "flashmla_kv":\n'
            "            if q_rope is not None:\n"
            "                q_all = concat_mla_absorb_q_general(q_nope, q_rope)\n"
            "            return self._forward_flashmla_kv(\n"
            "                q_all=q_all,\n"
            "                kv_cache=kv_cache,\n"
            "                sm_scale=layer.scaling,\n"
            "                v_head_dim=layer.v_head_dim,\n"
            "                # TODO optimize args\n"
            "                layer=layer,\n"
            "                metadata=metadata,\n"
            "                page_table_1=page_table_1,\n"
            "                forward_batch=forward_batch,\n"
            "                attn_sink=attn_sink,\n"
            "            )\n"
            '        elif dsa_impl == "fa3":\n'
            "            pass\n"
            '        if dsa_impl == "flashmla_sparse":\n'
            "            pass\n"
            '        elif dsa_impl == "flashmla_kv":\n'
            "            if q_rope is not None:\n"
            "                q_all = concat_mla_absorb_q_general(q_nope, q_rope)\n"
            "            return self._forward_flashmla_kv(\n"
            "                q_all=q_all,\n"
            "                kv_cache=kv_cache,\n"
            "                sm_scale=layer.scaling,\n"
            "                v_head_dim=layer.v_head_dim,\n"
            "                # TODO optimize args\n"
            "                layer=layer,\n"
            "                metadata=metadata,\n"
            "                page_table_1=page_table_1,\n"
            "                forward_batch=forward_batch,\n"
            "                attn_sink=attn_sink,\n"
            "            )\n"
            '        elif dsa_impl == "tilelang":\n'
            "            pass\n"
        ),
        "srt/model_executor/pool_configurator.py": (
            "        if kvc.spec_algorithm.is_dflash_family() and not kvc.is_draft_worker:\n"
            "            pass\n"
            "        cell_size += self._compute_qsa_cell_size(\n"
            "            hf_config=model_config.hf_config, num_layers=num_layers\n"
            "        )\n"
            "        return cell_size\n"
        ),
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
            "        if self.runner_backend.is_triton():\n"
            "            if not DispatchOutputChecker.format_is_standard(dispatch_output):\n"
            "                raise ValueError()\n"
        ),
        "srt/layers/attention/dsa/hcu_int8_index_k_cache.py": (
            "def is_hcu_gfx936() -> bool:\n"
            '        return "gfx936" in gcn_arch\n'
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
            "        self.page_num = anchor_host.page_num\n"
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
        "srt/model_loader/weight_utils.py": (
            "def safetensors_weights_iterator(hf_weights_files):\n"
            "        if disable_mmap:\n"
            "            pass\n"
            "        else:\n"
            '            with safetensors.safe_open(st_file, framework="pt", device="cpu") as f:\n'
            "                for name in f.keys():\n"
            "                    yield name, f.get_tensor(name)\n"
            "def buffered_multi_thread_safetensors_weights_iterator(hf_weights_files):\n"
            "    def _load_file(st_file: str):\n"
            "        if disable_mmap:\n"
            "            pass\n"
            "        else:\n"
            '            with safetensors.safe_open(st_file, framework="pt", device="cpu") as f:\n'
            "                result = {k: f.get_tensor(k) for k in f.keys()}\n"
            "        return result\n"
        ),
    }
    for rel, content in fixtures.items():
        p = root / rel
        p.parent.mkdir(parents=True, exist_ok=True)
        p.write_text(content)


class Hy4FlashPatchTest(unittest.TestCase):
    def test_apply_patches_idempotent(self):
        with tempfile.TemporaryDirectory() as td:
            root = Path(td) / "sglang"
            _seed_fake_sglang(root)

            apply_patch.apply_sglang_patches(root)
            first_pass = {
                p.relative_to(root).as_posix(): p.read_text()
                for p in sorted(root.rglob("*.py"))
            }

            apply_patch.apply_sglang_patches(root)
            second_pass = {
                p.relative_to(root).as_posix(): p.read_text()
                for p in sorted(root.rglob("*.py"))
            }
            self.assertEqual(first_pass, second_pass)

            dsa = (root / "srt/layers/attention/dsa_backend.py").read_text()
            self.assertIn("# hy4_split_mla_bf16_extend", dsa)
            self.assertIn("# hy4_split_mla_bf16_decode", dsa)
            self.assertIn("# hy4_split_mla_fp8_extend", dsa)
            self.assertIn("# hy4_split_mla_fp8_decode", dsa)
            self.assertIn("forward_hy4_sparse_mla_prefill", dsa)
            self.assertIn("topk_length = topk_length.clamp(max=page_table_1.shape[-1])", dsa)

            idx_k = (root / "srt/layers/attention/dsa/hcu_int8_index_k_cache.py").read_text()
            self.assertIn('"gfx928" in gcn_arch', idx_k)

            moe = (
                root
                / "srt/layers/quantization/compressed_tensors/schemes/compressed_tensors_w4a8_int8_moe.py"
            ).read_text()
            self.assertIn("try_k100_w4a8_mfma_moe", moe)

            pc = (root / "srt/model_executor/pool_configurator.py").read_text()
            self.assertIn("and not kvc.spec_algorithm.is_dfly()", pc)
            self.assertIn("12 * 128 * 2 + 12", pc)

            wu = (root / "srt/model_loader/weight_utils.py").read_text()
            self.assertIn("def _hy4_ep_prefilter_bounds(", wu)
            self.assertIn("if _hy4_ep_keep_key(k, _ep_bounds)", wu)

            self.assertTrue((root / "srt/models/hunyuan_v4_flash.py").is_file())
            self.assertTrue((root / "srt/layers/attention/dsa/hcu_hy4_split_mla.py").is_file())
            self.assertTrue(
                (
                    root
                    / "srt/layers/quantization/compressed_tensors/schemes/hcu_k100_w4a8_moe.py"
                ).is_file()
            )
            self.assertTrue((root / "srt/speculative/dfly_worker_v2.py").is_file())

    def test_deterministic_archive_build(self):
        b1 = build.build_bytes()
        b2 = build.build_bytes()
        self.assertEqual(b1, b2)
        with tarfile.open(fileobj=io.BytesIO(b1), mode="r:gz") as tf:
            names = tf.getnames()
            self.assertIn("apply_patch.py", names)
            self.assertIn("files/srt/models/hunyuan_v4_flash.py", names)
            self.assertIn("files/srt/layers/attention/dsa/hcu_hy4_split_mla.py", names)
            self.assertIn(
                "files/srt/layers/quantization/compressed_tensors/schemes/hcu_k100_w4a8_moe.py",
                names,
            )
            self.assertIn("files/srt/speculative/dfly_worker_v2.py", names)
            for member in tf.getmembers():
                self.assertEqual(member.mtime, 0)
                self.assertEqual(member.uid, 0)
                self.assertEqual(member.gid, 0)


if __name__ == "__main__":
    unittest.main()
