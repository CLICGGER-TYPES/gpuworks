#!/usr/bin/env python3
"""Idempotent runtime patch installer for Tencent Hy4.1-Flash on Hygon K100_AI (gfx928).

Applies onto gpuworks/gpuworks-runner:dtk26.04-sglang0.5.23-r5:
  1. Installs Hy4.1-Flash model/config/VL/Engram/IHC/FlashIndexPool/DFly2.1 modules
     plus K100_AI (gfx928) Triton kernels:
     - Grouped INT8-MFMA W4A8 MoE (hcu_k100_w4a8_moe.py): lock-free 1-launch
       expert bucketing, contiguous coalesced INT8 activation loads, in-register
       INT4 nibble unpacking feeding gfx928 INT8 MFMA tl.dot(int8, int8), and
       active-only fused SiLU-mul-clamp + per-token INT8 quantization.
     - Zero-workspace Online Flash Sparse MLA Prefill & Split-K Decode/Verify
       (hcu_hy4_split_mla.py) supporting BF16 KV and 256-entry L1-LUT Packed FP8
       KV with native attn_sink and topk_length early stop.
  2. Applies idempotent anchor-checked patches across SGLang 0.5.23 for
     HYV4FlashForConditionalGeneration registration, DFly2.1 speculative worker,
     gfx928 scaled INT8 index-K cache enablement, gfx928 Sparse MLA prefill and
     Split-K decode/verify dispatch, Triton W4A8 INT8-MFMA MoE dispatch, DFly2.1
     KV pool budget correction, MRoPE 3D strides, TP4 lm_head GEMV, fused
     local-expert mapping, EP rank pre-filter, and Host DRAM HiCache support.
"""
from __future__ import annotations

import argparse
import importlib.util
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
        "HYV4FlashConfig",
        "from sglang.srt.configs.hy_v4 import HYV4Config",
        "from sglang.srt.configs.hy_v4 import HYV4Config, HYV4VLConfig, HYV4VLVisionConfig\n"
        "from sglang.srt.configs.hy_v4_flash import HYV4FlashConfig, HYV4FlashTextConfig",
    )
    patch_once(
        srt / "configs/__init__.py",
        '"HYV4FlashConfig"',
        '    "HYV4Config",',
        '    "HYV4Config",\n'
        '    "HYV4VLConfig",\n'
        '    "HYV4VLVisionConfig",\n'
        '    "HYV4FlashConfig",\n'
        '    "HYV4FlashTextConfig",',
    )

    # 2. utils/hf_transformers/common.py
    patch_once(
        srt / "utils/hf_transformers/common.py",
        "HYV4FlashConfig",
        "    HYV4Config,",
        "    HYV4Config,\n    HYV4VLConfig,\n    HYV4FlashConfig,",
    )
    patch_once(
        srt / "utils/hf_transformers/common.py",
        "        HYV4FlashConfig,",
        "        HYV4Config,",
        "        HYV4Config,\n        HYV4VLConfig,\n        HYV4FlashConfig,",
    )

    # 3. configs/model_config.py
    mc_p = srt / "configs/model_config.py"
    patch_once(
        mc_p,
        '"HYV4FlashForConditionalGeneration",',
        '            "HYV4ForCausalLM",\n            "HYV4ForCausalLMNextN",',
        '            "HYV4ForCausalLM",\n            "HYV4ForCausalLMNextN",\n            "HYV4FlashForConditionalGeneration",',
    )
    patch_once(
        mc_p,
        'or "HYV4FlashForConditionalGeneration" in self.hf_config.architectures',
        'or "HYV4ForCausalLMNextN" in self.hf_config.architectures',
        'or "HYV4ForCausalLMNextN" in self.hf_config.architectures\n'
        '            or "HYV4FlashForConditionalGeneration" in self.hf_config.architectures',
    )
    mc_s = mc_p.read_text()
    idx = mc_s.find("MULTIMODAL_MODEL_ARCHS")
    if idx < 0:
        idx = mc_s.find("def is_multimodal_model") - 4000
    if idx < 0:
        idx = mc_s.find("def is_multimodal")
    if idx > 0:
        head, tail = mc_s[:idx], mc_s[idx:]
        if '"HYV4FlashForConditionalGeneration",' not in tail:
            tail = tail.replace(
                '    "Glm5NextForConditionalGeneration",',
                '    "Glm5NextForConditionalGeneration",\n    "HYV4FlashForConditionalGeneration",',
            )
            mc_p.write_text(head + tail)

    # 4. configs/moe_model_registry.py
    patch_once(
        srt / "configs/moe_model_registry.py",
        '"HYV4FlashForConditionalGeneration":',
        '    "Glm5NextForConditionalGeneration": _DeepEPv2ModelPolicy(),',
        '    "Glm5NextForConditionalGeneration": _DeepEPv2ModelPolicy(),\n'
        '    "HYV4FlashForConditionalGeneration": _DeepEPv2ModelPolicy(),',
    )

    # 5. arg_groups/model_overrides/deepseek_v2.py
    patch_once(
        srt / "arg_groups/model_overrides/deepseek_v2.py",
        '"HYV4FlashForConditionalGeneration",',
        '    "HYV4ForCausalLM",\n    "HYV4ForCausalLMNextN",',
        '    "HYV4ForCausalLM",\n    "HYV4ForCausalLMNextN",\n    "HYV4FlashForConditionalGeneration",',
    )

    # 6. arg_groups/model_hook.py
    patch_once(
        srt / "arg_groups/model_hook.py",
        '"HYV4FlashForConditionalGeneration",',
        '        "HYV4ForCausalLM",\n        "HYV4ForCausalLMNextN",',
        '        "HYV4ForCausalLM",\n        "HYV4ForCausalLMNextN",\n        "HYV4FlashForConditionalGeneration",',
    )

    # 7. arg_groups/overrides.py
    ov_p = srt / "arg_groups/overrides.py"
    patch_once(
        ov_p,
        'hf_config.architectures[0] in ("HYV4ForCausalLM", "HYV4ForCausalLMNextN", "HYV4FlashForConditionalGeneration")',
        'hf_config.architectures[0] in ("HYV4ForCausalLM", "HYV4ForCausalLMNextN")',
        'hf_config.architectures[0] in ("HYV4ForCausalLM", "HYV4ForCausalLMNextN", "HYV4FlashForConditionalGeneration")',
    )
    patch_once(
        ov_p,
        'model_arch in ("HYV4ForCausalLM", "HYV4ForCausalLMNextN", "HYV4FlashForConditionalGeneration")',
        'model_arch in ("HYV4ForCausalLM", "HYV4ForCausalLMNextN")',
        'model_arch in ("HYV4ForCausalLM", "HYV4ForCausalLMNextN", "HYV4FlashForConditionalGeneration")',
    )
    patch_once(
        ov_p,
        '        "HYV4FlashForConditionalGeneration",',
        '        "HYV4ForCausalLM",\n        "HYV4ForCausalLMNextN",',
        '        "HYV4ForCausalLM",\n        "HYV4ForCausalLMNextN",\n        "HYV4FlashForConditionalGeneration",',
    )

    # 8. models/hunyuan_v4.py (HYV4RotaryAdapter, hyv4_mrope_rows_are_equal, HYV4_PACKED_MODULES_MAPPING)
    patch_once(
        srt / "models/hunyuan_v4.py",
        "class HYV4RotaryAdapter",
        "class HYV4Attention(DeepseekV2AttentionMLA):",
        'HYV4_PACKED_MODULES_MAPPING = {"gate_up_proj": ["gate_proj", "up_proj"]}\n\n\n'
        "class HYV4RotaryAdapter(nn.Module):\n"
        "    def __init__(self, rope, mrope):\n"
        "        super().__init__()\n"
        "        self.rope = rope\n"
        "        self.mrope = mrope\n\n"
        "    @property\n"
        "    def cos_sin_cache(self):\n"
        "        return self.rope.cos_sin_cache\n\n"
        "    @property\n"
        "    def is_neox_style(self):\n"
        "        return self.rope.is_neox_style\n\n"
        "    def forward(self, positions, query, key):\n"
        "        if positions.ndim == 1:\n"
        "            return self.rope(positions, query, key)\n"
        "        rotated_query, rotated_key = self.mrope(\n"
        "            positions, query.flatten(1), key.flatten(1)\n"
        "        )\n"
        "        return rotated_query.view_as(query), rotated_key.view_as(key)\n\n\n"
        "def hyv4_mrope_rows_are_equal(forward_mode):\n"
        "    return (\n"
        "        forward_mode.is_decode()\n"
        "        or forward_mode.is_target_verify()\n"
        "        or forward_mode.is_draft_extend_v2()\n"
        "    )\n\n\n"
        "class HYV4Attention(DeepseekV2AttentionMLA):",
    )

    # 9. models/deepseek_v2.py (MRoPE guard so mrope_section is not rewritten to deepseek_yarn)
    dv2_p = srt / "models/deepseek_v2.py"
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

    # 10. layers/moe/topk.py (route 512-expert / 1-group / topk=16 away from unsupported LightOp gate)
    patch_once(
        srt / "layers/moe/topk.py",
        "gating_output.shape[1] == 512 and num_expert_group == 1 and topk == 16",
        "    elif _use_lightop:\n"
        "        topk_weights, topk_ids = torch.ops.sglang.moe_fused_gate_hcu(",
        "    elif _use_lightop and not (\n"
        "        gating_output.shape[1] == 512 and num_expert_group == 1 and topk == 16\n"
        "    ):\n"
        "        topk_weights, topk_ids = torch.ops.sglang.moe_fused_gate_hcu(",
    )

    # 11. Speculative decoding: DFly2 (SpeculativeAlgorithm.DFLY)
    si_p = srt / "speculative/spec_info.py"
    patch_once(
        si_p,
        "    DFLY = auto()",
        "    DFLASH = auto()",
        "    DFLASH = auto()\n    DFLY = auto()",
    )
    patch_once(
        si_p,
        "    def is_dfly(self) -> bool:",
        "    def is_dflash(self) -> bool:\n        return self == SpeculativeAlgorithm.DFLASH",
        "    def is_dflash(self) -> bool:\n        return self == SpeculativeAlgorithm.DFLASH\n\n"
        "    def is_dfly(self) -> bool:\n        return self == SpeculativeAlgorithm.DFLY",
    )
    patch_once(
        si_p,
        "return self.is_dflash() or self.is_dspark() or self.is_dfly()",
        "return self.is_dflash() or self.is_dspark()",
        "return self.is_dflash() or self.is_dspark() or self.is_dfly()",
    )
    patch_once(
        si_p,
        "(self.is_dflash_family() and not self.is_dfly())",
        "return self.is_eagle() or self.is_standalone() or self.is_dflash_family()",
        "return self.is_eagle() or self.is_standalone() or (self.is_dflash_family() and not self.is_dfly())",
    )
    patch_once(
        si_p,
        "_handle_dfly,",
        "        from sglang.srt.arg_groups.speculative_hook import (\n            _handle_dflash,",
        "        from sglang.srt.arg_groups.speculative_hook import (\n            _handle_dflash,\n            _handle_dfly,",
    )
    patch_once(
        si_p,
        "elif self.is_dfly():\n            _handle_dfly(server_args)",
        "        if self.is_dflash():\n            _handle_dflash(server_args)",
        "        if self.is_dflash():\n            _handle_dflash(server_args)\n"
        "        elif self.is_dfly():\n            _handle_dfly(server_args)",
    )
    patch_once(
        si_p,
        "from sglang.srt.speculative.dfly_worker_v2 import DFlyWorkerV2",
        "        if self.is_dflash():\n"
        "            # V2 worker drives both overlap and non-overlap (scheduler runs it\n"
        "            # synchronously when overlap is disabled), same as EAGLE.\n"
        "            from sglang.srt.speculative.dflash_worker_v2 import DFlashWorkerV2\n\n"
        "            return DFlashWorkerV2",
        "        if self.is_dflash():\n"
        "            # V2 worker drives both overlap and non-overlap (scheduler runs it\n"
        "            # synchronously when overlap is disabled), same as EAGLE.\n"
        "            from sglang.srt.speculative.dflash_worker_v2 import DFlashWorkerV2\n\n"
        "            return DFlashWorkerV2\n\n"
        "        if self.is_dfly():\n"
        "            from sglang.srt.speculative.dfly_worker_v2 import DFlyWorkerV2\n\n"
        "            return DFlyWorkerV2",
    )

    # 12. arg_groups/fields/spec.py & field_order.py & speculative_hook.py
    patch_once(
        srt / "arg_groups/fields/spec.py",
        "speculative_dfly_block_size:",
        "    speculative_dflash_block_size: A[\n"
        "        Optional[int],\n"
        '        "DFLASH only. Block size (verify window length). Alias of --speculative-num-draft-tokens for DFLASH.",\n'
        "    ] = None",
        "    speculative_dflash_block_size: A[\n"
        "        Optional[int],\n"
        '        "DFLASH only. Block size (verify window length). Alias of --speculative-num-draft-tokens for DFLASH.",\n'
        "    ] = None\n"
        "    speculative_dfly_block_size: A[\n"
        "        Optional[int],\n"
        '        "DFLY only. Block size (verify window length). Alias of --speculative-num-draft-tokens for DFLY.",\n'
        "    ] = None",
    )
    patch_once(
        srt / "arg_groups/field_order.py",
        '"speculative_dfly_block_size",',
        '    "speculative_dflash_block_size",',
        '    "speculative_dflash_block_size",\n    "speculative_dfly_block_size",',
    )
    patch_once(
        srt / "arg_groups/speculative_hook.py",
        "def _handle_dfly(",
        "def _handle_uno(",
        "def _handle_dfly(server_args: ServerArgs) -> None:\n"
        "    cfg = resolving_view(server_args)\n"
        "    if cfg.speculative_eagle_topk is None or int(cfg.speculative_eagle_topk) != 1:\n"
        "        declare_resolution(server_args, '_handle_dfly', speculative_eagle_topk=1)\n"
        "    if cfg.speculative_num_steps is None or int(cfg.speculative_num_steps) != 1:\n"
        "        declare_resolution(server_args, '_handle_dfly', speculative_num_steps=1)\n"
        "    block_size = cfg.speculative_dfly_block_size or cfg.speculative_num_draft_tokens or 6\n"
        "    declare_resolution(\n"
        "        server_args,\n"
        "        '_handle_dfly',\n"
        "        speculative_num_draft_tokens=int(block_size),\n"
        "    )\n"
        "    if cfg.enable_mixed_chunk:\n"
        "        declare_resolution(server_args, '_handle_dfly', enable_mixed_chunk=False)\n"
        "    if cfg.max_running_requests is None:\n"
        "        declare_resolution(server_args, '_handle_dfly', max_running_requests=48)\n\n\n"
        "def _handle_uno(",
    )

    # 13. model_runner_components/attention_backend_setup.py (DFly uses last hidden state)
    patch_once(
        srt / "model_executor/model_runner_components/attention_backend_setup.py",
        'getattr(model, "dfly", None) is None',
        "    if dflash_use_aux_hidden_state:",
        '    if dflash_use_aux_hidden_state and getattr(model, "dfly", None) is None:',
    )

    # 14. layers/attention/dsa_backend.py (Split-K BF16/FP8 Sparse MLA + SWA clamp/pad)
    dsa_p = srt / "layers/attention/dsa_backend.py"
    patch_once(
        dsa_p,
        "topk_length = topk_length.clamp(max=page_table_1.shape[-1])",
        "        if topk_length is not None and topk_length.shape[0] != num_tokens:\n"
        "            # Metadata rows are expected to match q rows (the DP/CP padding\n"
        "            # helpers keep them aligned); fall back to full-width compute if\n"
        "            # they ever diverge.\n"
        "            topk_length = None",
        "        if topk_length is not None and topk_length.shape[0] != num_tokens:\n"
        "            # Metadata rows are expected to match q rows (the DP/CP padding\n"
        "            # helpers keep them aligned); fall back to full-width compute if\n"
        "            # they ever diverge.\n"
        "            topk_length = None\n"
        "        if topk_length is not None and page_table_1.shape[-1] < self.dsa_index_topk:\n"
        "            topk_length = topk_length.clamp(max=page_table_1.shape[-1])",
    )
    patch_once(
        dsa_p,
        "indices = torch.nn.functional.pad(indices, (0, self.dsa_index_topk - indices.shape[-1]), value=-1)",
        "        indices = page_table_1.unsqueeze(1)\n"
        "        assert (\n"
        "            indices.shape[-1] == self.dsa_index_topk\n"
        "        )  # requirement of FlashMLA decode kernel",
        "        indices = page_table_1.unsqueeze(1)\n"
        "        if indices.shape[-1] < self.dsa_index_topk:\n"
        "            indices = torch.nn.functional.pad(indices, (0, self.dsa_index_topk - indices.shape[-1]), value=-1)\n"
        "        assert (\n"
        "            indices.shape[-1] == self.dsa_index_topk\n"
        "        )  # requirement of FlashMLA decode kernel",
    )
    patch_once(
        dsa_p,
        "# hy4_split_mla_bf16_extend",
        "            if q_rope is not None:\n"
        "                q_all = concat_mla_absorb_q_general(q_nope, q_rope)\n"
        "            skip_reused_topk_sort = (",
        "            # hy4_split_mla_bf16_extend\n"
        "            if (\n"
        "                _is_hcu\n"
        '                and dsa_impl == "flashmla_sparse"\n'
        "                and q_rope is not None\n"
        "            ):\n"
        "                from sglang.srt.layers.attention.dsa.hcu_hy4_split_mla import (\n"
        "                    can_use_hy4_sparse_mla_prefill,\n"
        "                    can_use_hy4_split_mla,\n"
        "                    forward_hy4_sparse_mla_prefill,\n"
        "                    forward_hy4_split_mla,\n"
        "                    is_hcu_gfx928,\n"
        "                )\n"
        "\n"
        "                if forward_mode.is_target_verify() and can_use_hy4_split_mla(\n"
        "                    q_nope, q_rope, kv_cache, page_table_1, v_head_dim=layer.v_head_dim\n"
        "                ):\n"
        "                    return forward_hy4_split_mla(\n"
        "                        q_nope=q_nope,\n"
        "                        q_rope=q_rope,\n"
        "                        kv_cache=kv_cache,\n"
        "                        page_table_1=page_table_1,\n"
        "                        sm_scale=layer.scaling,\n"
        "                        v_head_dim=layer.v_head_dim,\n"
        "                        attn_sink=attn_sink,\n"
        "                    )\n"
        "                if is_hcu_gfx928() and can_use_hy4_sparse_mla_prefill(\n"
        "                    q_nope, q_rope, kv_cache, page_table_1, v_head_dim=layer.v_head_dim\n"
        "                ):\n"
        "                    return forward_hy4_sparse_mla_prefill(\n"
        "                        q_nope=q_nope,\n"
        "                        q_rope=q_rope,\n"
        "                        kv_cache=kv_cache,\n"
        "                        page_table_1=page_table_1,\n"
        "                        sm_scale=layer.scaling,\n"
        "                        v_head_dim=layer.v_head_dim,\n"
        "                        attn_sink=attn_sink,\n"
        "                        topk_length=metadata.dsa_cache_seqlens_int32,\n"
        "                    )\n"
        "            if q_rope is not None:\n"
        "                q_all = concat_mla_absorb_q_general(q_nope, q_rope)\n"
        "            skip_reused_topk_sort = (",
    )
    patch_once(
        dsa_p,
        "# hy4_split_mla_bf16_decode",
        '        if dsa_impl == "flashmla_sparse":',
        '        if dsa_impl == "flashmla_sparse":\n'
        "            # hy4_split_mla_bf16_decode\n"
        "            if _is_hcu and q_rope is not None:\n"
        "                from sglang.srt.layers.attention.dsa.hcu_hy4_split_mla import (\n"
        "                    can_use_hy4_split_mla,\n"
        "                    forward_hy4_split_mla,\n"
        "                )\n"
        "\n"
        "                if can_use_hy4_split_mla(\n"
        "                    q_nope, q_rope, kv_cache, page_table_1, v_head_dim=layer.v_head_dim\n"
        "                ):\n"
        "                    return forward_hy4_split_mla(\n"
        "                        q_nope=q_nope,\n"
        "                        q_rope=q_rope,\n"
        "                        kv_cache=kv_cache,\n"
        "                        page_table_1=page_table_1,\n"
        "                        sm_scale=layer.scaling,\n"
        "                        v_head_dim=layer.v_head_dim,\n"
        "                        attn_sink=attn_sink,\n"
        "                    )",
    )
    patch_once(
        dsa_p,
        "# hy4_split_mla_fp8_extend",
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
        '        elif dsa_impl == "fa3":',
        '        elif dsa_impl == "flashmla_kv":\n'
        "            # hy4_split_mla_fp8_extend\n"
        "            if _is_hcu and q_rope is not None:\n"
        "                from sglang.srt.layers.attention.dsa.hcu_hy4_split_mla import (\n"
        "                    can_use_hy4_sparse_mla_prefill,\n"
        "                    can_use_hy4_split_mla,\n"
        "                    forward_hy4_sparse_mla_prefill,\n"
        "                    forward_hy4_split_mla,\n"
        "                    is_hcu_gfx928,\n"
        "                )\n"
        "                if forward_mode.is_target_verify() and can_use_hy4_split_mla(\n"
        "                    q_nope, q_rope, kv_cache, page_table_1, v_head_dim=layer.v_head_dim\n"
        "                ):\n"
        "                    return forward_hy4_split_mla(\n"
        "                        q_nope=q_nope,\n"
        "                        q_rope=q_rope,\n"
        "                        kv_cache=kv_cache,\n"
        "                        page_table_1=page_table_1,\n"
        "                        sm_scale=layer.scaling,\n"
        "                        v_head_dim=layer.v_head_dim,\n"
        "                        attn_sink=attn_sink,\n"
        "                    )\n"
        "                if is_hcu_gfx928() and can_use_hy4_sparse_mla_prefill(\n"
        "                    q_nope, q_rope, kv_cache, page_table_1, v_head_dim=layer.v_head_dim\n"
        "                ):\n"
        "                    return forward_hy4_sparse_mla_prefill(\n"
        "                        q_nope=q_nope,\n"
        "                        q_rope=q_rope,\n"
        "                        kv_cache=kv_cache,\n"
        "                        page_table_1=page_table_1,\n"
        "                        sm_scale=layer.scaling,\n"
        "                        v_head_dim=layer.v_head_dim,\n"
        "                        attn_sink=attn_sink,\n"
        "                        topk_length=metadata.dsa_cache_seqlens_int32,\n"
        "                    )\n"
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
        '        elif dsa_impl == "fa3":',
    )
    patch_once(
        dsa_p,
        "# hy4_split_mla_fp8_decode",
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
        '        elif dsa_impl == "tilelang":',
        '        elif dsa_impl == "flashmla_kv":\n'
        "            # hy4_split_mla_fp8_decode\n"
        "            if _is_hcu and q_rope is not None:\n"
        "                from sglang.srt.layers.attention.dsa.hcu_hy4_split_mla import (\n"
        "                    can_use_hy4_split_mla,\n"
        "                    forward_hy4_split_mla,\n"
        "                )\n"
        "                if can_use_hy4_split_mla(\n"
        "                    q_nope, q_rope, kv_cache, page_table_1, v_head_dim=layer.v_head_dim\n"
        "                ):\n"
        "                    return forward_hy4_split_mla(\n"
        "                        q_nope=q_nope,\n"
        "                        q_rope=q_rope,\n"
        "                        kv_cache=kv_cache,\n"
        "                        page_table_1=page_table_1,\n"
        "                        sm_scale=layer.scaling,\n"
        "                        v_head_dim=layer.v_head_dim,\n"
        "                        attn_sink=attn_sink,\n"
        "                    )\n"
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
        '        elif dsa_impl == "tilelang":',
    )

    # 15. model_executor/pool_configurator.py (DFly shares target KV cache + FlashIndexPool raw_keys)
    pc_p = srt / "model_executor/pool_configurator.py"
    patch_once(
        pc_p,
        "and not kvc.spec_algorithm.is_dfly()",
        "        if kvc.spec_algorithm.is_dflash_family() and not kvc.is_draft_worker:",
        "        if kvc.spec_algorithm.is_dflash_family() and not kvc.spec_algorithm.is_dfly() and not kvc.is_draft_worker:",
    )
    patch_once(
        pc_p,
        "HYV4FlashForConditionalGeneration",
        "        cell_size += self._compute_qsa_cell_size(\n"
        "            hf_config=model_config.hf_config, num_layers=num_layers\n"
        "        )\n"
        "        return cell_size",
        "        cell_size += self._compute_qsa_cell_size(\n"
        "            hf_config=model_config.hf_config, num_layers=num_layers\n"
        "        )\n"
        "        if (\n"
        '            "HYV4FlashForConditionalGeneration"\n'
        '            in (getattr(model_config.hf_config, "architectures", None) or ())\n'
        "        ):\n"
        "            # Account for FlashIndexPool lazy raw-key BF16 buffers (12 DSA layers x 128 x 2B)\n"
        "            # plus MRopePositionStore (12B/tok) allocated after pool sizing.\n"
        "            cell_size += 12 * 128 * 2 + 12\n"
        "        return cell_size",
    )

    # 16. kernels/ops/attention/rotary_triton.py (3D MLA non-contiguous head strides)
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

    # 17. kernels/ops/gemm/hcu_lmhead.py (lower threshold for TP8 15104 / TP4 30208 lm_head)
    patch_once(
        kernels / "ops/gemm/hcu_lmhead.py",
        "and w.shape[0] >= 8192",
        "and w.shape[0] >= 32768",
        "and w.shape[0] >= 8192",
    )

    # 18. compressed_tensors_w8a8_int8.py (hook hcu_fast_int8_linear)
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

    # 19. compressed_tensors_w4a8_int8_moe.py (HIPC W4A8 + Fast Standard MoE + prefill del masked_x)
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

    # 20. layers/moe/token_dispatcher/standard.py (1-launch Triton _fast_map_local_experts_kernel)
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

    # 21. mem_cache/pool_host/dsa.py (sparse indexer_layer_ids mapping + page_num fallback for Host DRAM HiCache)
    dsa_host_p = srt / "mem_cache/pool_host/dsa.py"
    patch_once(
        dsa_host_p,
        'getattr(anchor_host, "page_num",',
        "        self.page_num = anchor_host.page_num",
        '        self.page_num = getattr(anchor_host, "page_num", anchor_host.size // anchor_host.page_size)',
    )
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

    # 22. model_loader/weight_utils.py (EP rank pre-filter before safe_open.get_tensor to cut wasted expert loads)
    wu_p = srt / "model_loader/weight_utils.py"
    patch_once(
        wu_p,
        "def _hy4_ep_prefilter_bounds(",
        "def safetensors_weights_iterator(",
        "def _hy4_ep_prefilter_bounds():\n"
        "    import os\n"
        '    n_exp = int(os.environ.get("GPUWORKS_EP_PREFILTER_NUM_EXPERTS", "512"))\n'
        "    if n_exp <= 0:\n"
        "        return None\n"
        "    try:\n"
        "        from sglang.srt.distributed.parallel_state import (\n"
        "            get_moe_expert_parallel_rank,\n"
        "            get_moe_expert_parallel_world_size,\n"
        "        )\n"
        "        ep_size = int(get_moe_expert_parallel_world_size() or 1)\n"
        "        ep_rank = int(get_moe_expert_parallel_rank() or 0)\n"
        "    except Exception:\n"
        "        return None\n"
        "    if ep_size <= 1 or n_exp % ep_size != 0:\n"
        "        return None\n"
        "    per = n_exp // ep_size\n"
        "    return (ep_rank * per, (ep_rank + 1) * per)\n\n\n"
        "def _hy4_ep_keep_key(name: str, bounds) -> bool:\n"
        "    if bounds is None:\n"
        "        return True\n"
        '    tag = ".mlp.experts."\n'
        "    idx = name.find(tag)\n"
        "    if idx < 0:\n"
        "        return True\n"
        "    rest = name[idx + len(tag):]\n"
        '    dot = rest.find(".")\n'
        "    if dot <= 0:\n"
        "        return True\n"
        "    try:\n"
        "        eid = int(rest[:dot])\n"
        "    except ValueError:\n"
        "        return True\n"
        "    return bounds[0] <= eid < bounds[1]\n\n\n"
        "def safetensors_weights_iterator(",
    )
    patch_once(
        wu_p,
        "_ep_bounds = _hy4_ep_prefilter_bounds()\n            with safetensors.safe_open(st_file, framework=\"pt\", device=\"cpu\") as f:\n                for name in f.keys():\n                    if not _hy4_ep_keep_key(name, _ep_bounds):",
        '        else:\n'
        '            with safetensors.safe_open(st_file, framework="pt", device="cpu") as f:\n'
        "                for name in f.keys():\n"
        "                    yield name, f.get_tensor(name)",
        '        else:\n'
        "            _ep_bounds = _hy4_ep_prefilter_bounds()\n"
        '            with safetensors.safe_open(st_file, framework="pt", device="cpu") as f:\n'
        "                for name in f.keys():\n"
        "                    if not _hy4_ep_keep_key(name, _ep_bounds):\n"
        "                        continue\n"
        "                    yield name, f.get_tensor(name)",
    )
    patch_once(
        wu_p,
        "result = {k: f.get_tensor(k) for k in f.keys() if _hy4_ep_keep_key(k, _ep_bounds)}",
        '        else:\n'
        '            with safetensors.safe_open(st_file, framework="pt", device="cpu") as f:\n'
        "                result = {k: f.get_tensor(k) for k in f.keys()}",
        '        else:\n'
        "            _ep_bounds = _hy4_ep_prefilter_bounds()\n"
        '            with safetensors.safe_open(st_file, framework="pt", device="cpu") as f:\n'
        "                result = {k: f.get_tensor(k) for k in f.keys() if _hy4_ep_keep_key(k, _ep_bounds)}",
    )

    # 23. layers/attention/dsa/hcu_int8_index_k_cache.py (allow gfx928 K100_AI for pure-Triton FlashIndexPool scaled buffer)
    patch_once(
        srt / "layers/attention/dsa/hcu_int8_index_k_cache.py",
        '"gfx928" in gcn_arch',
        '        return "gfx936" in gcn_arch',
        '        return "gfx936" in gcn_arch or "gfx928" in gcn_arch',
    )

    # 24. compressed_tensors_w4a8_int8_moe.py (dispatch Triton backend to K100_AI Grouped INT8-MFMA W4A8 MoE)
    patch_once(
        moe_p,
        "try_k100_w4a8_mfma_moe",
        "        if self.runner_backend.is_triton():\n"
        "            if not DispatchOutputChecker.format_is_standard(dispatch_output):",
        "        if self.runner_backend.is_triton():\n"
        "            from .hcu_k100_w4a8_moe import try_k100_w4a8_mfma_moe\n"
        "            _k100_out = try_k100_w4a8_mfma_moe(self, layer, dispatch_output)\n"
        "            if _k100_out is not None:\n"
        "                return _k100_out\n"
        "            if not DispatchOutputChecker.format_is_standard(dispatch_output):",
    )


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--sglang-root", default=None, help="Explicit path to sglang package directory")
    args = parser.parse_args(argv)
    root = resolve_sglang_root(args.sglang_root)
    apply_sglang_patches(root)
    print(f"Hy4.1-Flash K100_AI runtime patches applied to {root}")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
