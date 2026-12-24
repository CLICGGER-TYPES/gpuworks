#!/usr/bin/env python3
"""Idempotent runtime patch installer and DFlash2 TP8 converter for GLM-5.4 on Hygon BW1000.

Applies onto gpuworks/gpuworks-runner:dtk26.04-sglang0.5.23-r5:
  1. Installs GLM-5.4 LoopLM config/model/NextN modules and three BW1000 Triton kernel modules
     (Split-K dual/single-bank sparse MLA, small-M INT8 linear, and fast standard W4A8 MoE).
  2. Applies idempotent anchor-checked patches across SGLang 0.5.23 for LoopLM weight sharing,
     MRoPE 3D MLA strides, bidirectional DFlash2 block attention, TP8 lm_head GEMV, HIPC W4A8
     masked MoE dispatch, fused local-expert mapping, and prefill peak memory relief.
  3. Optionally prepares a bit-exact TP8-compatible DFlash2 draft directory (12 -> 24 KV heads,
     flattened dflash_config, is_causal=False) from Inferact/GLM-5.4-DFlash2.
"""
from __future__ import annotations

import argparse
import importlib.util
import json
import shutil
import sys
from pathlib import Path

HERE = Path(__file__).resolve().parent
FILES_DIR = HERE / "files"


def resolve_sglang_root(explicit: str | None = None) -> Path:
    if explicit:
        return Path(explicit).resolve()
    spec = importlib.util.find_spec("sglang")
    if spec is None or not spec.submodule_search_locations:
        raise RuntimeError("Could not locate installed sglang package")
    return Path(next(iter(spec.submodule_search_locations))).resolve()


def patch_once(path: Path, marker: str, old: str, new: str, *, rfind: bool = False) -> None:
    s = path.read_text()
    if marker in s:
        return
    if old not in s:
        raise RuntimeError(f"Anchor not found in {path}: {old[:120]!r}")
    if rfind:
        idx = s.rfind(old)
        s = s[:idx] + new + s[idx + len(old) :]
    else:
        s = s.replace(old, new, 1)
    path.write_text(s)


def install_new_files(sgl_root: Path) -> None:
    for src in sorted(FILES_DIR.rglob("*.py")):
        rel = src.relative_to(FILES_DIR)
        dst = sgl_root / rel
        dst.parent.mkdir(parents=True, exist_ok=True)
        shutil.copyfile(src, dst)


def apply_sglang_patches(sgl_root: Path) -> None:
    srt = sgl_root / "srt"
    kernels = sgl_root / "kernels"

    install_new_files(sgl_root)

    # 1. configs/__init__.py
    patch_once(
        srt / "configs/__init__.py",
        "GlmLoopConfig",
        "from sglang.srt.configs.glm5_next import (",
        "from sglang.srt.configs.glm_loop import GlmLoopConfig, GlmLoopTextConfig, GlmLoopVisionConfig\n"
        "from sglang.srt.configs.glm5_next import (",
    )
    patch_once(
        srt / "configs/__init__.py",
        '"GlmLoopConfig"',
        '"Glm5NextTextUnderscoreConfig",',
        '"Glm5NextTextUnderscoreConfig",\n'
        '    "GlmLoopConfig",\n'
        '    "GlmLoopTextConfig",\n'
        '    "GlmLoopVisionConfig",',
    )

    # 2. configs/model_config.py
    mc_p = srt / "configs/model_config.py"
    patch_once(
        mc_p,
        '"GlmLoopForConditionalGeneration",\n            "GlmLoopForConditionalGenerationNextN",',
        '"Glm5NextForConditionalGeneration",',
        '"Glm5NextForConditionalGeneration",\n'
        '            "GlmLoopForConditionalGeneration",\n'
        '            "GlmLoopForConditionalGenerationNextN",',
    )
    patch_once(
        mc_p,
        '"GlmLoopForConditionalGeneration",\n        ):\n            self.hf_config.architectures[0] += "NextN"',
        '        if is_draft_model and self.hf_config.architectures[0] in (\n'
        '            "Glm5NextForCausalLM",\n'
        '            "Glm5NextForConditionalGeneration",\n'
        '        ):',
        '        if is_draft_model and self.hf_config.architectures[0] in (\n'
        '            "Glm5NextForCausalLM",\n'
        '            "Glm5NextForConditionalGeneration",\n'
        '            "GlmLoopForConditionalGeneration",\n'
        '        ):',
    )
    patch_once(
        mc_p,
        'or "GlmLoopForConditionalGeneration" in self.hf_config.architectures',
        'or "Glm5NextForConditionalGenerationNextN" in self.hf_config.architectures',
        'or "Glm5NextForConditionalGenerationNextN" in self.hf_config.architectures\n'
        '            or "GlmLoopForConditionalGeneration" in self.hf_config.architectures\n'
        '            or "GlmLoopForConditionalGenerationNextN" in self.hf_config.architectures',
    )
    mc_s = mc_p.read_text()
    old_scaling = (
        '        elif (\n'
        '            "SarvamMLAForCausalLM" in self.hf_config.architectures\n'
        '            or "Glm5NextForCausalLM" in self.hf_config.architectures\n'
        '            or "Glm5NextForCausalLMNextN" in self.hf_config.architectures\n'
        '            or "Glm5NextForConditionalGeneration" in self.hf_config.architectures\n'
        '        ):'
    )
    new_scaling = (
        '        elif (\n'
        '            "SarvamMLAForCausalLM" in self.hf_config.architectures\n'
        '            or "Glm5NextForCausalLM" in self.hf_config.architectures\n'
        '            or "Glm5NextForCausalLMNextN" in self.hf_config.architectures\n'
        '            or "Glm5NextForConditionalGeneration" in self.hf_config.architectures\n'
        '            or "GlmLoopForConditionalGeneration" in self.hf_config.architectures\n'
        '            or "GlmLoopForConditionalGenerationNextN" in self.hf_config.architectures\n'
        '        ):'
    )
    if old_scaling in mc_s:
        mc_p.write_text(mc_s.replace(old_scaling, new_scaling, 1))
    mc_s = mc_p.read_text()
    mm_pos = mc_s.find("multimodal")
    if mm_pos >= 0 and '"GlmLoopForConditionalGeneration",' not in mc_s[mm_pos:]:
        idx = mc_s.find("def is_multimodal")
        if idx < 0:
            idx = len(mc_s) // 2
        head, tail = mc_s[:idx], mc_s[idx:]
        tail = tail.replace(
            '    "Glm5NextForConditionalGeneration",',
            '    "Glm5NextForConditionalGeneration",\n    "GlmLoopForConditionalGeneration",',
        )
        mc_p.write_text(head + tail)

    # 3. configs/moe_model_registry.py & arg_groups/model_overrides/deepseek_v2.py
    patch_once(
        srt / "configs/moe_model_registry.py",
        '"GlmLoopForConditionalGeneration": _DeepEPv2ModelPolicy(),',
        '    "Glm5NextForConditionalGeneration": _DeepEPv2ModelPolicy(),',
        '    "Glm5NextForConditionalGeneration": _DeepEPv2ModelPolicy(),\n'
        '    "GlmLoopForConditionalGeneration": _DeepEPv2ModelPolicy(),',
    )
    patch_once(
        srt / "arg_groups/model_overrides/deepseek_v2.py",
        '"GlmLoopForConditionalGeneration",',
        '    "Glm5NextForConditionalGeneration",',
        '    "Glm5NextForConditionalGeneration",\n'
        '    "GlmLoopForConditionalGeneration",',
    )

    # 4. layers/radix_attention.py & layers/attention/dsa_backend.py (Dual-Bank + Split-K MLA)
    patch_once(
        srt / "layers/radix_attention.py",
        "self.loop_prefix_layer_id = None",
        "        self.xai_temperature_len = -1",
        "        self.xai_temperature_len = -1\n"
        "        self.loop_prefix_layer_id = None\n"
        "        self.loop_window = None\n"
        "        self.loop_current_bank = None\n"
        "        self.loop_force_mla = False",
    )

    dsa_p = srt / "layers/attention/dsa_backend.py"
    patch_once(
        dsa_p,
        'getattr(layer, "loop_force_mla", False)',
        "        # Use MHA kernel if in MHA_ONE_SHOT mode\n        if self.use_mha:",
        '        # Use MHA kernel if in MHA_ONE_SHOT mode\n'
        '        if self.use_mha and not getattr(layer, "loop_force_mla", False):',
    )
    patch_once(
        dsa_p,
        'is_loop_dual_bank = getattr(layer, "loop_prefix_layer_id", None) is not None',
        "        topk_transform_method = self.get_topk_transform_method(forward_mode)\n"
        "        topk_was_padded = (\n"
        "            topk_indices is not None and topk_indices.shape[0] != q_nope.shape[0]\n"
        "        )",
        '        is_loop_dual_bank = getattr(layer, "loop_prefix_layer_id", None) is not None\n'
        "        topk_transform_method = self.get_topk_transform_method(forward_mode)\n"
        "        if is_loop_dual_bank and topk_transform_method == TopkTransformMethod.RAGGED:\n"
        "            topk_transform_method = TopkTransformMethod.PAGED\n"
        "        topk_was_padded = (\n"
        "            topk_indices is not None and topk_indices.shape[0] != q_nope.shape[0]\n"
        "        )",
    )
    patch_once(
        dsa_p,
        "forward_dual_bank_hcu(\n"
        "                self,\n"
        "                layer=layer,\n"
        "                forward_batch=forward_batch,\n"
        "                q_all=q_all,\n"
        "                prefix_slots=page_table_1,\n"
        "                sm_scale=layer.scaling,\n"
        "                v_head_dim=layer.v_head_dim,\n"
        "                q_nope=q_nope,\n"
        "                q_rope=q_rope,\n"
        "            )",
        "        # todo hisparse: to cover more backends\n"
        "        if self.hisparse_coordinator is not None:",
        "        if is_loop_dual_bank:\n"
        "            from sglang.srt.layers.attention.dsa.hcu_dsa_loop import (\n"
        "                forward_dual_bank_hcu,\n"
        "            )\n\n"
        "            return forward_dual_bank_hcu(\n"
        "                self,\n"
        "                layer=layer,\n"
        "                forward_batch=forward_batch,\n"
        "                q_all=q_all,\n"
        "                prefix_slots=page_table_1,\n"
        "                sm_scale=layer.scaling,\n"
        "                v_head_dim=layer.v_head_dim,\n"
        "                q_nope=q_nope,\n"
        "                q_rope=q_rope,\n"
        "            )\n\n"
        "        # todo hisparse: to cover more backends\n"
        "        if self.hisparse_coordinator is not None:",
    )
    patch_once(
        dsa_p,
        "forward_mode.is_target_verify() and can_use_split_mla",
        "            if q_rope is not None:\n"
        "                q_all = concat_mla_absorb_q_general(q_nope, q_rope)\n"
        "            skip_reused_topk_sort = (",
        "            if (\n"
        "                _is_hcu\n"
        '                and dsa_impl == "flashmla_sparse"\n'
        "                and attn_sink is None\n"
        "                and forward_mode.is_target_verify()\n"
        "                and q_rope is not None\n"
        "            ):\n"
        "                from sglang.srt.layers.attention.dsa.hcu_dsa_loop import (\n"
        "                    can_use_split_mla,\n"
        "                    forward_split_mla_hcu,\n"
        "                )\n\n"
        "                if forward_mode.is_target_verify() and can_use_split_mla(\n"
        "                    q_nope, q_rope, kv_cache, page_table_1, v_head_dim=layer.v_head_dim\n"
        "                ):\n"
        "                    return forward_split_mla_hcu(\n"
        "                        q_nope=q_nope,\n"
        "                        q_rope=q_rope,\n"
        "                        kv_a=kv_cache,\n"
        "                        idx_a=page_table_1,\n"
        "                        sm_scale=layer.scaling,\n"
        "                        v_head_dim=layer.v_head_dim,\n"
        "                    )\n"
        "            if q_rope is not None:\n"
        "                q_all = concat_mla_absorb_q_general(q_nope, q_rope)\n"
        "            skip_reused_topk_sort = (",
    )
    patch_once(
        dsa_p,
        'if getattr(layer, "loop_prefix_layer_id", None) is not None:\n'
        '            from sglang.srt.layers.attention.dsa.hcu_dsa_loop import (',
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
        "            )",
        '        if getattr(layer, "loop_prefix_layer_id", None) is not None:\n'
        "            from sglang.srt.layers.attention.dsa.hcu_dsa_loop import (\n"
        "                forward_dual_bank_hcu,\n"
        "            )\n\n"
        "            return forward_dual_bank_hcu(\n"
        "                self,\n"
        "                layer=layer,\n"
        "                forward_batch=forward_batch,\n"
        "                q_all=q_all,\n"
        "                prefix_slots=page_table_1,\n"
        "                sm_scale=layer.scaling,\n"
        "                v_head_dim=layer.v_head_dim,\n"
        "                q_nope=q_nope,\n"
        "                q_rope=q_rope,\n"
        "            )\n\n"
        '        if dsa_impl == "flashmla_sparse":\n'
        "            if _is_hcu and attn_sink is None:\n"
        "                from sglang.srt.layers.attention.dsa.hcu_dsa_loop import (\n"
        "                    can_use_split_mla,\n"
        "                    forward_split_mla_hcu,\n"
        "                )\n\n"
        "                if can_use_split_mla(\n"
        "                    q_nope, q_rope, kv_cache, page_table_1, v_head_dim=layer.v_head_dim\n"
        "                ):\n"
        "                    return forward_split_mla_hcu(\n"
        "                        q_nope=q_nope,\n"
        "                        q_rope=q_rope,\n"
        "                        kv_a=kv_cache,\n"
        "                        idx_a=page_table_1,\n"
        "                        sm_scale=layer.scaling,\n"
        "                        v_head_dim=layer.v_head_dim,\n"
        "                    )\n"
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
        "            )",
    )
    patch_once(
        dsa_p,
        "return_lse: bool = False,",
        "        attn_sink: Optional[torch.Tensor] = None,\n"
        "        indices_are_sorted: bool = False,\n"
        "    ) -> torch.Tensor:",
        "        attn_sink: Optional[torch.Tensor] = None,\n"
        "        indices_are_sorted: bool = False,\n"
        "        return_lse: bool = False,\n"
        "    ):",
    )
    patch_once(
        dsa_p,
        "if return_lse:\n            return o, lse",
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
        "        return o",
        "        if raw_sparse_prefill_fwd is not None:\n"
        "            o, _, lse = raw_sparse_prefill_fwd(\n"
        "                q_input,\n"
        "                kv_cache,\n"
        "                indices_input,\n"
        "                sm_scale,\n"
        "                v_head_dim,\n"
        "                None,\n"
        "                topk_length,\n"
        "            )\n"
        "        else:\n"
        "            o, _, lse = flash_mla_sparse_fwd(\n"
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
        "            o = o[:, :num_heads, :]\n"
        "            if lse is not None:\n"
        "                lse = lse[:, :num_heads]\n\n"
        "        if return_lse:\n"
        "            return o, lse\n"
        "        return o",
    )

    # 5. deepseek_v2.py (loop_force_mla + is_mrope guard), forward_mla{,_rocm}.py
    dv2_p = srt / "models/deepseek_v2.py"
    patch_once(
        dv2_p,
        'if getattr(self, "loop_force_mla", False)',
        "        handler = AttentionBackendRegistry.get_handler(attention_backend)\n"
        "        return resolve_rocm_forward_method(handler(self, forward_batch))",
        "        handler = AttentionBackendRegistry.get_handler(attention_backend)\n"
        "        method = resolve_rocm_forward_method(handler(self, forward_batch))\n"
        '        if getattr(self, "loop_force_mla", False) and method in (\n'
        "            AttnForwardMethod.MHA,\n"
        "            AttnForwardMethod.MHA_ONE_SHOT,\n"
        "            AttnForwardMethod.MHA_CHUNKED_KV,\n"
        "            AttnForwardMethod.MHA_ROCM,\n"
        "        ):\n"
        "            method = resolve_rocm_forward_method(AttnForwardMethod.MLA)\n"
        "        return method",
    )
    patch_once(
        dv2_p,
        "is_mrope = bool(",
        "        # NOTE modification to rope_scaling must be done early enough, b/c e.g. Indexer needs it\n"
        "        if rope_scaling:\n"
        '            rope_scaling["rope_type"] = "deepseek_yarn"',
        "        # NOTE modification to rope_scaling must be done early enough, b/c e.g. Indexer needs it\n"
        '        is_mrope = bool(rope_scaling and "mrope_section" in rope_scaling)\n'
        "        if rope_scaling and not is_mrope:\n"
        '            rope_scaling["rope_type"] = "deepseek_yarn"',
    )
    patch_once(
        dv2_p,
        "self.use_deepseek_yarn_rope = rope_scaling is not None and not is_mrope",
        '            if rope_scaling and rope_scaling.get("apply_yarn_scaling", True):\n'
        "                self.scaling = compute_mla_mscale_scaling(rope_scaling, self.scaling)\n"
        "        else:\n"
        "            self.rotary_emb = None\n"
        "        self.use_deepseek_yarn_rope = rope_scaling is not None",
        "            if (\n"
        "                rope_scaling\n"
        "                and not is_mrope\n"
        '                and rope_scaling.get("apply_yarn_scaling", True)\n'
        "            ):\n"
        "                self.scaling = compute_mla_mscale_scaling(rope_scaling, self.scaling)\n"
        "        else:\n"
        "            self.rotary_emb = None\n"
        "        self.use_deepseek_yarn_rope = rope_scaling is not None and not is_mrope",
    )
    for rel in (
        "models/deepseek_common/attention_forward_methods/forward_mla.py",
        "models/deepseek_common/attention_forward_methods/forward_mla_rocm.py",
    ):
        patch_once(
            srt / rel,
            'getattr(self, "loop_return_topk", False)',
            "        if not self.next_skip_topk:\n"
            "            return output, None\n"
            "        else:\n"
            "            return output, topk_indices",
            '        if not self.next_skip_topk and not getattr(self, "loop_return_topk", False):\n'
            "            return output, None\n"
            "        else:\n"
            "            return output, topk_indices",
        )

    # 6. models/glm5_next.py (hooks + skip_rope + final-layer aux capture + vision swiglu_clamped)
    glm5_p = srt / "models/glm5_next.py"
    patch_once(
        glm5_p,
        "def swiglu_clamped(y: torch.Tensor, limit: Optional[float]):",
        "@torch.compile\n"
        "def swiglu_clamped(y: torch.Tensor, limit: float):\n"
        "    gate, up = torch.chunk(y, 2, dim=-1)\n"
        "    gate = torch.clamp(gate, max=limit)\n"
        "    up = torch.clamp(up, min=-limit, max=limit)\n"
        "    return F.silu(gate) * up",
        "def swiglu_clamped(y: torch.Tensor, limit: Optional[float]):\n"
        "    gate, up = torch.chunk(y, 2, dim=-1)\n"
        "    if limit is not None:\n"
        "        gate = torch.clamp(gate, max=limit)\n"
        "        up = torch.clamp(up, min=-limit, max=limit)\n"
        "    return F.silu(gate) * up",
    )
    patch_once(
        glm5_p,
        "skip_rope=config.qk_rope_head_dim == 0,",
        "                is_nextn=is_nextn,\n                skip_rope=True,\n            )",
        "                is_nextn=is_nextn,\n                skip_rope=config.qk_rope_head_dim == 0,\n            )",
    )
    patch_once(
        glm5_p,
        "self._build_layer(idx, prefix, quant_config)",
        "        self.layers, self.start_layer, self.end_layer = make_pp_layers(\n"
        "            config.num_hidden_layers,\n"
        "            lambda idx, prefix: Glm5NextDecoderLayer(\n"
        "                config=config,\n"
        "                layer_id=idx,\n"
        "                quant_config=quant_config,\n"
        "                prefix=prefix,\n"
        "                alt_stream=self.alt_stream,\n"
        "            ),",
        "        self.layers, self.start_layer, self.end_layer = make_pp_layers(\n"
        "            config.num_hidden_layers,\n"
        "            lambda idx, prefix: self._build_layer(idx, prefix, quant_config),",
    )
    patch_once(
        glm5_p,
        "    def _build_layer(self, idx: int, prefix: str, quant_config) -> nn.Module:",
        "    def get_input_embeddings(self) -> torch.Tensor:",
        "    def _build_layer(self, idx: int, prefix: str, quant_config) -> nn.Module:\n"
        "        return Glm5NextDecoderLayer(\n"
        "            config=self.config,\n"
        "            layer_id=idx,\n"
        "            quant_config=quant_config,\n"
        "            prefix=prefix,\n"
        "            alt_stream=self.alt_stream,\n"
        "        )\n\n"
        "    def get_input_embeddings(self) -> torch.Tensor:",
    )
    patch_once(
        glm5_p,
        'self._build_model(\n                text_config, quant_config, prefix=add_prefix("model", prefix)',
        '            self.model = Glm5NextModel(\n'
        '                text_config, quant_config, prefix=add_prefix("model", prefix)\n'
        "            )",
        '            self.model = self._build_model(\n'
        '                text_config, quant_config, prefix=add_prefix("model", prefix)\n'
        "            )",
    )
    patch_once(
        glm5_p,
        "    def _build_model(self, text_config, quant_config, prefix: str) -> nn.Module:",
        "    def pad_input_ids(self, input_ids: array, mm_inputs: MultimodalInputs) -> array:",
        "    def _build_model(self, text_config, quant_config, prefix: str) -> nn.Module:\n"
        "        return Glm5NextModel(text_config, quant_config, prefix=prefix)\n\n"
        "    def pad_input_ids(self, input_ids: array, mm_inputs: MultimodalInputs) -> array:",
    )
    patch_once(
        glm5_p,
        "if self.end_layer in self.layers_to_capture:",
        "            hidden_states = residual_batch.complete_output(hidden_states, forward_batch)\n"
        "            if not forward_batch.forward_mode.is_idle():\n"
        "                hidden_states = residual_batch.final_norm(\n"
        "                    hidden_states, forward_batch, self.norm\n"
        "                )",
        "            hidden_states = residual_batch.complete_output(hidden_states, forward_batch)\n"
        "            if self.end_layer in self.layers_to_capture:\n"
        "                aux_h = self._prepare_aux_hidden_state(hidden_states)\n"
        "                if self.enable_a2a_moe and self.end_layer > self.first_k_dense_replace:\n"
        "                    group = get_parallel().attn_tp_group\n"
        "                    aux_h = group.all_gather(aux_h, dim=0)\n"
        "                aux_hidden_states.capture(aux_h, owned=False)\n"
        "            if not forward_batch.forward_mode.is_idle():\n"
        "                hidden_states = residual_batch.final_norm(\n"
        "                    hidden_states, forward_batch, self.norm\n"
        "                )",
    )

    # 7. models/dflash.py (honor sliding_window_non_causal -> ENCODER_ONLY)
    patch_once(
        srt / "models/dflash.py",
        "sliding_window_non_causal",
        '    if layer_type == "sliding_attention":\n'
        "        sliding_window_size = get_dflash_attention_sliding_window_size(config)\n"
        "        assert sliding_window_size is not None\n"
        "        return sliding_window_size, _get_dflash_attention_type(\n"
        "            config, default=AttentionType.DECODER\n"
        "        )",
        '    if layer_type == "sliding_attention":\n'
        "        sliding_window_size = get_dflash_attention_sliding_window_size(config)\n"
        "        assert sliding_window_size is not None\n"
        '        dcfg = getattr(config, "dflash_config", None) or {}\n'
        "        non_causal = bool(\n"
        '            getattr(config, "sliding_window_non_causal", False)\n'
        '            or (dcfg.get("sliding_window_non_causal", False) if isinstance(dcfg, dict) else False)\n'
        "        )\n"
        "        default_attn = AttentionType.ENCODER_ONLY if non_causal else AttentionType.DECODER\n"
        "        return sliding_window_size, _get_dflash_attention_type(\n"
        "            config, default=default_attn\n"
        "        )",
    )

    # 8. model_loader/loader.py (shared loop slots skip + snapshot + rebind)
    loader_p = srt / "model_loader/loader.py"
    patch_once(
        loader_p,
        'getattr(module, "quantized_parameters_are_shared", False)',
        "        if isinstance(module, BaseLayerWithLoRA):\n"
        "            continue\n"
        '        quant_method = getattr(module, "quant_method", None)',
        "        if isinstance(module, BaseLayerWithLoRA):\n"
        "            continue\n"
        '        if getattr(module, "quantized_parameters_are_shared", False):\n'
        "            continue\n"
        '        quant_method = getattr(module, "quant_method", None)',
    )
    patch_once(
        loader_p,
        'if hasattr(model, "rebind_shared_parameters"):\n            model.rebind_shared_parameters()',
        "        for module, quant_method in _modules_with_quant_method(model):\n"
        "            # When quant methods need to process weights after loading\n"
        "            # (for repacking, quantizing, etc), they expect parameters\n"
        "            # to be on the global target device. This scope is for the\n"
        "            # case where cpu offloading is used, where we will move the\n"
        "            # parameters onto device for processing and back off after.\n"
        "            with device_loading_context(module, target_device):\n"
        "                quant_method.process_weights_after_loading(module)",
        '        if hasattr(model, "snapshot_shared_sources"):\n'
        "            model.snapshot_shared_sources()\n"
        "        for module, quant_method in _modules_with_quant_method(model):\n"
        "            # When quant methods need to process weights after loading\n"
        "            # (for repacking, quantizing, etc), they expect parameters\n"
        "            # to be on the global target device. This scope is for the\n"
        "            # case where cpu offloading is used, where we will move the\n"
        "            # parameters onto device for processing and back off after.\n"
        "            with device_loading_context(module, target_device):\n"
        "                quant_method.process_weights_after_loading(module)\n"
        '        if hasattr(model, "rebind_shared_parameters"):\n'
        "            model.rebind_shared_parameters()",
    )
    patch_once(
        loader_p,
        '            if hasattr(model, "snapshot_shared_sources"):\n                model.snapshot_shared_sources()',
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
        "                    quant_method.process_weights_after_loading(module)",
        "            post_load_weights(model)\n"
        '            if hasattr(model, "snapshot_shared_sources"):\n'
        "                model.snapshot_shared_sources()\n\n"
        "            for _, module in model.named_modules():\n"
        '                if getattr(module, "quantized_parameters_are_shared", False):\n'
        "                    continue\n"
        '                quant_method = getattr(module, "quant_method", None)\n'
        "                if quant_method is not None:\n"
        "                    # Skip FusedMoE layers already quantized during init (FP8 or FP4)\n"
        "                    if (\n"
        '                        hasattr(module, "is_weights_quantized")\n'
        "                        and module.is_weights_quantized()\n"
        "                    ):\n"
        "                        continue\n"
        "                    quant_method.process_weights_after_loading(module)\n"
        '            if hasattr(model, "rebind_shared_parameters"):\n'
        "                model.rebind_shared_parameters()",
    )

    # 9. multimodal/processors/glm4v.py & parser/python_chat_template.py
    g4v_p = srt / "multimodal/processors/glm4v.py"
    patch_once(
        g4v_p,
        "GlmLoopForConditionalGeneration",
        "    from sglang.srt.models.glm5_next import Glm5NextForConditionalGeneration\n"
        "except ImportError:\n"
        "    Glm5NextForConditionalGeneration = None",
        "    from sglang.srt.models.glm5_next import Glm5NextForConditionalGeneration\n"
        "except ImportError:\n"
        "    Glm5NextForConditionalGeneration = None\n"
        "try:\n"
        "    from sglang.srt.models.glm_loop import GlmLoopForConditionalGeneration\n"
        "except ImportError:\n"
        "    GlmLoopForConditionalGeneration = None",
    )
    g4v_s = g4v_p.read_text()
    if "GlmLoopForConditionalGeneration," not in g4v_s:
        g4v_p.write_text(
            g4v_s.replace(
                "            Glm5NextForConditionalGeneration,",
                "            Glm5NextForConditionalGeneration,\n            GlmLoopForConditionalGeneration,",
            )
        )
    patch_once(
        srt / "parser/python_chat_template.py",
        '"GlmLoopForConditionalGeneration"',
        '"Glm5NextForConditionalGeneration": GLM53_FLASH,',
        '"Glm5NextForConditionalGeneration": GLM53_FLASH,\n    "GlmLoopForConditionalGeneration": GLM53_FLASH,',
    )

    # 10. kernels/ops/attention/rotary_triton.py (3D MLA non-contiguous head strides)
    rot_p = kernels / "ops/attention/rotary_triton.py"
    patch_once(
        rot_p,
        "q_stride_h,",
        "    q_stride,\n    k_stride,\n    positions_stride,\n    n_qh: tl.constexpr,",
        "    q_stride,\n    q_stride_h,\n    k_stride,\n    k_stride_h,\n    positions_stride,\n    n_qh: tl.constexpr,",
    )
    patch_once(
        rot_p,
        "tl.arange(0, pad_n_qh)[:, None] * q_stride_h + tl.arange(0, pad_hd // 2)[None, :]",
        "        fhq = tl.arange(0, pad_n_qh)[:, None] * hd + tl.arange(0, pad_hd // 2)[None, :]\n"
        "        fhk = tl.arange(0, pad_n_kh)[:, None] * hd + tl.arange(0, pad_hd // 2)[None, :]",
        "        fhq = tl.arange(0, pad_n_qh)[:, None] * q_stride_h + tl.arange(0, pad_hd // 2)[None, :]\n"
        "        fhk = tl.arange(0, pad_n_kh)[:, None] * k_stride_h + tl.arange(0, pad_hd // 2)[None, :]",
    )
    patch_once(
        rot_p,
        "bq = tl.arange(0, pad_n_qh)[:, None] * q_stride_h",
        "        bq = tl.arange(0, pad_n_qh)[:, None] * hd\n"
        "        bk = tl.arange(0, pad_n_kh)[:, None] * hd",
        "        bq = tl.arange(0, pad_n_qh)[:, None] * q_stride_h\n"
        "        bk = tl.arange(0, pad_n_kh)[:, None] * k_stride_h",
    )
    patch_once(
        rot_p,
        "if q.ndim == 3:\n        num_tokens, n_qh, _ = q.shape",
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
        "        positions.stride(0),",
        "    if q.ndim == 3:\n"
        "        num_tokens, n_qh, _ = q.shape\n"
        "        q_stride_h = q.stride(1)\n"
        "    else:\n"
        "        num_tokens, n_q_dim = q.shape\n"
        "        n_qh = n_q_dim // head_size\n"
        "        q_stride_h = head_size\n"
        "    if k.ndim == 3:\n"
        "        n_kh = k.shape[1]\n"
        "        k_stride_h = k.stride(1)\n"
        "    else:\n"
        "        n_kh = k.shape[1] // head_size\n"
        "        k_stride_h = head_size\n"
        "    pad_n_qh = triton.next_power_of_2(n_qh)\n"
        "    pad_n_kh = triton.next_power_of_2(n_kh)\n"
        "    pad_hd = triton.next_power_of_2(head_size)\n"
        "    _triton_mrope_forward_fused[(num_tokens,)](\n"
        "        q,\n"
        "        k,\n"
        "        cos_sin_cache,\n"
        "        positions,\n"
        "        q.stride(0),\n"
        "        q_stride_h,\n"
        "        k.stride(0),\n"
        "        k_stride_h,\n"
        "        positions.stride(0),",
    )

    # 11. kernels/ops/gemm/hcu_lmhead.py (lower threshold for TP8 19360 lm_head)
    patch_once(
        kernels / "ops/gemm/hcu_lmhead.py",
        "and w.shape[0] >= 8192",
        "and w.shape[0] >= 32768",
        "and w.shape[0] >= 8192",
    )

    # 12. compressed_tensors_w8a8_int8.py (hook hcu_fast_int8_linear)
    patch_once(
        srt / "layers/quantization/compressed_tensors/schemes/compressed_tensors_w8a8_int8.py",
        "try_hcu_fast_int8_linear",
        "        else:\n"
        "            output_dtype = x.dtype\n"
        "            x_q, x_scale = per_token_quant_int8(x)",
        "        else:\n"
        "            output_dtype = x.dtype\n"
        "            x_q, x_scale = per_token_quant_int8(x)\n\n"
        "        if _is_hcu:\n"
        "            from .hcu_fast_int8_linear import try_hcu_fast_int8_linear\n\n"
        "            _fast_out = try_hcu_fast_int8_linear(\n"
        "                x_q, layer.weight, x_scale, layer.weight_scale, output_dtype, bias\n"
        "            )\n"
        "            if _fast_out is not None:\n"
        "                return _fast_out",
    )

    # 13. compressed_tensors_w4a8_int8_moe.py (HIPC W4A8 + Fast Standard MoE + prefill del masked_x)
    moe_p = srt / "layers/quantization/compressed_tensors/schemes/compressed_tensors_w4a8_int8_moe.py"
    patch_once(
        moe_p,
        "GPUWORKS_HCU_W4A8_HIPC",
        "        w13 = w4a8_weight_repack_impl(w13, use_deepep=True)\n"
        "        w2 = w4a8_weight_repack_impl(w2, use_deepep=True)",
        "        import os\n"
        '        if os.environ.get("GPUWORKS_HCU_W4A8_HIPC", "1") != "0":\n'
        "            import deepgemm\n"
        "            w13 = deepgemm.pack_w4a8_moe_hipc_weight(w13)\n"
        "            w2 = deepgemm.pack_w4a8_moe_hipc_weight(w2)\n"
        "            layer.is_hcu_w4a8_hipc = True\n"
        "        else:\n"
        "            w13 = w4a8_weight_repack_impl(w13, use_deepep=True)\n"
        "            w2 = w4a8_weight_repack_impl(w2, use_deepep=True)\n"
        "            layer.is_hcu_w4a8_hipc = False",
    )
    patch_once(
        moe_p,
        "m_grouped_w4a8_gemm_nt_masked_hipc",
        "        torch.ops.sglang.m_grouped_w4a8_gemm_nt_masked(\n            q_a1,",
        "        _gemm_op = (\n"
        "            torch.ops.sglang.m_grouped_w4a8_gemm_nt_masked_hipc\n"
        '            if getattr(layer, "is_hcu_w4a8_hipc", False)\n'
        "            else torch.ops.sglang.m_grouped_w4a8_gemm_nt_masked\n"
        "        )\n"
        "        _gemm_op(\n            q_a1,",
    )
    patch_once(
        moe_p,
        "_gemm_op(\n            q_a2,",
        "        torch.ops.sglang.m_grouped_w4a8_gemm_nt_masked(\n            q_a2,",
        "        _gemm_op(\n            q_a2,",
    )
    patch_once(
        moe_p,
        "fast_standard_deep_gemm_w4a8",
        "        if num_tokens == 0:\n"
        "            return StandardCombineInput(hidden_states=torch.zeros_like(x))",
        "        if num_tokens == 0:\n"
        "            return StandardCombineInput(hidden_states=torch.zeros_like(x))\n\n"
        "        from .hcu_fast_standard_w4a8_moe import fast_standard_deep_gemm_w4a8\n"
        "        _fast_out = fast_standard_deep_gemm_w4a8(self, layer, dispatch_output)\n"
        "        if _fast_out is not None:\n"
        "            return _fast_out",
    )
    patch_once(
        moe_p,
        "_HCU_PREFILL_MAX_EXPERT_M",
        "        else:\n"
        "            expected_m = int(masked_m.max().item())\n"
        "            if expected_m == 0:\n"
        "                return StandardCombineInput(hidden_states=torch.zeros_like(x))\n"
        "            padded_m = ((expected_m + 63) // 64) * 64",
        "        else:\n"
        "            expected_m = int(masked_m.max().item())\n"
        "            if expected_m == 0:\n"
        "                return StandardCombineInput(hidden_states=torch.zeros_like(x))\n"
        "            _HCU_PREFILL_MAX_EXPERT_M = 1024\n"
        "            if expected_m > _HCU_PREFILL_MAX_EXPERT_M and num_tokens > 512:\n"
        "                _n_chunks = (\n"
        "                    expected_m + _HCU_PREFILL_MAX_EXPERT_M - 1\n"
        "                ) // _HCU_PREFILL_MAX_EXPERT_M\n"
        "                _step = max(256, (num_tokens + _n_chunks - 1) // _n_chunks)\n"
        "                _out = torch.empty_like(x)\n"
        "                from types import SimpleNamespace\n"
        "                for _s in range(0, num_tokens, _step):\n"
        "                    _e = min(num_tokens, _s + _step)\n"
        "                    _sub_topk = SimpleNamespace(\n"
        "                        topk_ids=topk_ids[_s:_e].contiguous(),\n"
        "                        topk_weights=topk_weights[_s:_e].contiguous(),\n"
        "                    )\n"
        "                    _sub_disp = SimpleNamespace(\n"
        "                        hidden_states=x[_s:_e].contiguous(),\n"
        "                        topk_output=_sub_topk,\n"
        "                    )\n"
        "                    _out[_s:_e] = self._apply_standard_deep_gemm(\n"
        "                        layer, _sub_disp\n"
        "                    ).hidden_states\n"
        "                return StandardCombineInput(hidden_states=_out)\n"
        "            padded_m = ((expected_m + 63) // 64) * 64",
    )
    patch_once(
        moe_p,
        "del masked_x",
        "        masked_output = self._run_deep_gemm_masked(\n"
        "            layer, masked_x, masked_m, expected_m, guard_activation_scales=True\n"
        "        )",
        "        from lightop.quant import per_token_quant_int8\n"
        "        _q_a1, _q_a1_scale = per_token_quant_int8(masked_x)\n"
        "        del masked_x\n"
        "        masked_output = self._run_deep_gemm_masked(\n"
        "            layer, _q_a1, masked_m, expected_m,\n"
        "            hidden_states_scale=_q_a1_scale, guard_activation_scales=True\n"
        "        )\n"
        "        del _q_a1, _q_a1_scale",
        rfind=True,
    )

    # 14. layers/moe/token_dispatcher/standard.py (1-launch Triton _fast_map_local_experts_kernel)
    patch_once(
        srt / "layers/moe/token_dispatcher/standard.py",
        "_fast_map_local_experts_kernel",
        "def _map_topk_ids_to_local_experts(\n"
        "    topk_ids: torch.Tensor, local_expert_mapping: torch.Tensor\n"
        ") -> torch.Tensor:\n"
        '    """Map global expert ids while preserving the ``-1`` drop sentinel."""\n'
        "    return torch.where(\n"
        "        (topk_ids < 0) | (topk_ids >= local_expert_mapping.numel()),\n"
        "        -1,\n"
        "        local_expert_mapping[topk_ids.clamp(0, local_expert_mapping.numel() - 1)],\n"
        "    )",
        "import triton\n"
        "import triton.language as tl\n\n\n"
        "@triton.jit\n"
        "def _fast_map_local_experts_kernel(\n"
        "    topk_ptr, map_ptr, out_ptr,\n"
        "    N_ELEMS, MAP_LEN,\n"
        "    BLOCK: tl.constexpr,\n"
        "):\n"
        "    pid = tl.program_id(0)\n"
        "    offs = pid * BLOCK + tl.arange(0, BLOCK)\n"
        "    mask = offs < N_ELEMS\n"
        "    tid = tl.load(topk_ptr + offs, mask=mask, other=-1).to(tl.int32)\n"
        "    valid = (tid >= 0) & (tid < MAP_LEN)\n"
        "    safe_tid = tl.where(valid, tid, 0)\n"
        "    mapped = tl.load(map_ptr + safe_tid, mask=mask & valid, other=-1).to(tl.int32)\n"
        "    res = tl.where(valid, mapped, -1)\n"
        "    tl.store(out_ptr + offs, res, mask=mask)\n\n\n"
        "def _map_topk_ids_to_local_experts(\n"
        "    topk_ids: torch.Tensor, local_expert_mapping: torch.Tensor\n"
        ") -> torch.Tensor:\n"
        '    """Map global expert ids while preserving the ``-1`` drop sentinel."""\n'
        "    if (\n"
        "        topk_ids.is_cuda\n"
        "        and local_expert_mapping.is_cuda\n"
        "        and topk_ids.is_contiguous()\n"
        "        and local_expert_mapping.is_contiguous()\n"
        "        and topk_ids.dtype in (torch.int32, torch.int64)\n"
        "        and local_expert_mapping.dtype in (torch.int32, torch.int64)\n"
        "        and topk_ids.numel() > 0\n"
        "    ):\n"
        "        out = torch.empty(topk_ids.shape, dtype=local_expert_mapping.dtype, device=topk_ids.device)\n"
        "        n = topk_ids.numel()\n"
        "        blk = 256 if n <= 256 else 512\n"
        "        _fast_map_local_experts_kernel[(triton.cdiv(n, blk),)](\n"
        "            topk_ids, local_expert_mapping, out, n, local_expert_mapping.numel(),\n"
        "            BLOCK=blk, num_warps=4,\n"
        "        )\n"
        "        return out\n"
        "    return torch.where(\n"
        "        (topk_ids < 0) | (topk_ids >= local_expert_mapping.numel()),\n"
        "        -1,\n"
        "        local_expert_mapping[topk_ids.clamp(0, local_expert_mapping.numel() - 1)],\n"
        "    )",
    )

    # 15. mem_cache/pool_host/dsa.py (sparse indexer_layer_ids mapping for Host DRAM HiCache)
    dsa_host_p = srt / "mem_cache/pool_host/dsa.py"
    patch_once(
        dsa_host_p,
        '_active_idx_layers = getattr(device_pool, "indexer_layer_id_to_index", None)',
        "        self._live_target_layers = [\n"
        "            layer\n"
        "            for layer in range(owned_start, owned_end)\n"
        "            if declared is None or layer in declared\n"
        "        ]",
        '        _active_idx_layers = getattr(device_pool, "indexer_layer_id_to_index", None)\n'
        "        self._live_target_layers = [\n"
        "            layer\n"
        "            for layer in range(owned_start, owned_end)\n"
        "            if (declared is None or layer in declared)\n"
        "            and (_active_idx_layers is None or layer in _active_idx_layers)\n"
        "        ]",
    )
    patch_once(
        dsa_host_p,
        '_idx_map = getattr(self.device_pool, "indexer_layer_id_to_index", None)',
        "        self.packed_device_index_buffers = [\n"
        "            self._get_device_index_k_cache_for_transfer(self.device_pool)[layer]\n"
        "            for layer in self._live_target_layers\n"
        "        ]",
        '        _idx_map = getattr(self.device_pool, "indexer_layer_id_to_index", None)\n'
        "        self.packed_device_index_buffers = [\n"
        "            self._get_device_index_k_cache_for_transfer(self.device_pool)[\n"
        "                _idx_map[layer] if _idx_map is not None else layer\n"
        "            ]\n"
        "            for layer in self._live_target_layers\n"
        "        ]",
    )
    dsa_host_src = dsa_host_p.read_text()
    _per_layer_old = (
        "        host_layer_id = (\n"
        "            self._draft_host_layer(layer_id)\n"
        "            if is_draft\n"
        "            else self._host_layer_index(layer_id)\n"
        "        )\n"
        "        device_layer_id = 0 if is_draft else layer_id"
    )
    _per_layer_new = (
        "        if not is_draft and layer_id not in self._device_to_host_layer:\n"
        "            return\n"
        "        host_layer_id = (\n"
        "            self._draft_host_layer(layer_id)\n"
        "            if is_draft\n"
        "            else self._host_layer_index(layer_id)\n"
        "        )\n"
        '        _idx_map = getattr(device_pool, "indexer_layer_id_to_index", None)\n'
        "        device_layer_id = (\n"
        "            0\n"
        "            if is_draft\n"
        "            else (_idx_map[layer_id] if _idx_map is not None else layer_id)\n"
        "        )"
    )
    if "if not is_draft and layer_id not in self._device_to_host_layer:" not in dsa_host_src:
        if dsa_host_src.count(_per_layer_old) != 2:
            raise RuntimeError(
                f"Expected 2 per-layer DSA host transfer sites in {dsa_host_p}, "
                f"found {dsa_host_src.count(_per_layer_old)}"
            )
        dsa_host_p.write_text(dsa_host_src.replace(_per_layer_old, _per_layer_new))


def prepare_dflash2_tp8(src_dir: Path, dst_dir: Path, tp_size: int = 8) -> None:
    """Create a bit-exact TP8-compatible DFlash2 draft directory (12 -> 24 KV heads, is_causal=False)."""
    marker = dst_dir / ".tp8_ready"
    if marker.is_file() and (dst_dir / "config.json").is_file():
        print(f"DFlash2 TP{tp_size} directory already prepared: {dst_dir}")
        return

    import torch
    from safetensors import safe_open
    from safetensors.torch import save_file

    dst_dir.mkdir(parents=True, exist_ok=True)
    cfg = json.loads((src_dir / "config.json").read_text())
    tlc = cfg.get("transformer_layer_config", {})
    for k, v in tlc.items():
        if k != "architectures":
            cfg[k] = v

    aux_ids = cfg.get("aux_hidden_state_layer_ids", [82, 88, 94, 100, 106])
    target_layer_ids = [int(x) - 1 for x in aux_ids]
    kv_heads = int(cfg.get("num_key_value_heads", 12))
    head_dim = int(cfg.get("head_dim", 128))
    repeat = 1
    while (kv_heads * repeat) % tp_size != 0:
        repeat += 1
    new_kv_heads = kv_heads * repeat

    cfg["num_key_value_heads"] = new_kv_heads
    if isinstance(cfg.get("transformer_layer_config"), dict):
        cfg["transformer_layer_config"]["num_key_value_heads"] = new_kv_heads
    cfg["is_causal"] = False
    cfg["rope_theta"] = tlc.get("rope_parameters", {}).get("rope_theta", cfg.get("rope_theta", 8000000.0))
    cfg["dflash_config"] = {
        "block_size": cfg.get("block_size", 8),
        "mask_token_id": cfg.get("mask_token_id", 154856),
        "target_layer_ids": target_layer_ids,
        "num_target_layers": max(aux_ids),
        "conv_kernel_size": cfg.get("conv_kernel_size", 2),
        "conv_group_size": cfg.get("conv_group_size", 16),
        "selector_rank": cfg.get("selector_rank", 256),
        "selector_top_k": cfg.get("selector_top_k", 16),
        "sliding_window_non_causal": cfg.get("sliding_window_non_causal", True),
    }

    for item in src_dir.iterdir():
        if item.name == "config.json" or item.name.endswith(".safetensors") or item.name == "model.safetensors.index.json":
            continue
        dst_item = dst_dir / item.name
        if dst_item.exists() or dst_item.is_symlink():
            dst_item.unlink()
        dst_item.symlink_to(item.resolve())

    tensors = {}
    expanded = 0
    for st_path in sorted(src_dir.glob("*.safetensors")):
        with safe_open(str(st_path), framework="pt", device="cpu") as f:
            for name in f.keys():
                t = f.get_tensor(name)
                if repeat > 1 and (name.endswith(".k_proj.weight") or name.endswith(".v_proj.weight")):
                    assert t.shape[0] == kv_heads * head_dim, f"Unexpected shape {t.shape} for {name}"
                    t = t.view(kv_heads, head_dim, *t.shape[1:]).repeat_interleave(repeat, dim=0).reshape(new_kv_heads * head_dim, *t.shape[1:]).contiguous()
                    expanded += 1
                tensors[name] = t

    save_file(tensors, str(dst_dir / "model.safetensors"))
    (dst_dir / "config.json").write_text(json.dumps(cfg, indent=2) + "\n")
    marker.write_text(f"kv_heads={kv_heads}->{new_kv_heads},expanded={expanded},tensors={len(tensors)}\n")
    print(f"Prepared DFlash2 TP{tp_size} draft at {dst_dir} ({len(tensors)} tensors, {expanded} k/v projections expanded {kv_heads}->{new_kv_heads})")


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--sglang-root", default=None, help="Explicit path to sglang package directory")
    parser.add_argument(
        "--prepare-dflash2",
        nargs=2,
        metavar=("SRC_DIR", "DST_DIR"),
        default=None,
        help="Optionally build a TP8-compatible DFlash2 draft directory from SRC_DIR into DST_DIR",
    )
    parser.add_argument("--tp-size", type=int, default=8)
    args = parser.parse_args(argv)

    sgl_root = resolve_sglang_root(args.sglang_root)
    apply_sglang_patches(sgl_root)
    print(f"GLM-5.4 BW1000 runtime patches applied to {sgl_root}")

    if args.prepare_dflash2:
        prepare_dflash2_tp8(Path(args.prepare_dflash2[0]), Path(args.prepare_dflash2[1]), tp_size=args.tp_size)
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
