"""PPU-ZW810E (SM 8.0) runtime optimizations and MXFP8->INT8/W4A8 adapter for GLM-5.4 in SGLang.

Opt-in environment variables:
- GPUWORKS_GLM54_PPU_ADAPTER=1       : Rewrite MXFP8 config.json -> w8a8_int8 in-memory and
                                       stream-convert official ZhipuAI/GLM-5.4 MXFP8 (1x32 UE8M0)
                                       weights on GPU during model loading.
- GPUWORKS_GLM54_PPU_BF16_DENSE=1    : Keep all LinearBase layers (attention, DSA indexer, dense MLP,
                                       shared experts, MTP eh_proj) in BF16 (acblas Tensor Cores,
                                       2.5x-4.6x faster than SM80 INT8 dense at M=1..64).
- GPUWORKS_GLM54_PPU_MOE_MODE=int8|w4a8 :
                                       int8 = per-channel symmetric INT8 routed experts
                                              (compatible with SM80 INT8 MegaMoE & DeepEP).
                                       w4a8 = MSE-optimal per-channel signed INT4 routed experts
                                              (2x smaller VRAM, enables 8x810E and 500K+ KV on
                                               16x810E, runs PPU DeepGEMM INT8xINT4 grouped GEMM).

Always-active GLM-5.4 DFlash-2 compatibility hooks (no-op unless DFlash2DraftModel is loaded):
- Speculators DFlash2DraftModel config normalization (transformer_layer_config -> qwen3 + dflash_config)
  with bit-exact 12->48 GQA KV-head expansion so 96 Q heads / 48 KV heads divide TP16 and TP8.
- Glm5NextModel final-layer (self.end_layer) aux hidden-state capture before final_norm when
  DFlash-2 requests the last effective layer output (e.g. layer 106).
"""

from copy import deepcopy
import importlib.abc
import importlib.util
import os
import re
import sys

_ADAPTER_ON = os.environ.get("GPUWORKS_GLM54_PPU_ADAPTER", "0") == "1"
_BF16_DENSE = os.environ.get("GPUWORKS_GLM54_PPU_BF16_DENSE", "0") == "1"
_MOE_MODE = os.environ.get("GPUWORKS_GLM54_PPU_MOE_MODE", "int8").strip().lower()
_W4A8_MOE = _MOE_MODE == "w4a8"

_PATCHED = set()
_EXPERT_RE = re.compile(
    r"\.mlp\.experts\.(\d+)\.(gate_proj|up_proj|down_proj)\.(weight|weight_scale_inv|weight_packed|weight_scale|weight_shape)$"
)
_LAYER_RE = re.compile(r"\.layers\.(\d+)\.")
_MSE_ALPHAS = (0.55, 0.62, 0.70, 0.78, 0.85, 0.92, 1.00)


def _dequant_mxfp8_to_fp32(w_fp8, s_u8, torch_mod):
    """Dequantize [N, K] float8_e4m3fn + [N, K//32] uint8 UE8M0 to FP32."""
    n, k = w_fp8.shape
    w_f32 = w_fp8.to(torch_mod.float32).view(n, k // 32, 32)
    s_f32 = (s_u8.to(torch_mod.int32) << 23).view(torch_mod.float32).unsqueeze(-1)
    return (w_f32 * s_f32).view(n, k)


def _quant_fp32_to_int8_per_channel(w_f32, torch_mod):
    """Symmetric per-output-channel INT8 quantization -> (int8 [N,K], fp32 [N,1])."""
    amax = w_f32.abs().amax(dim=-1, keepdim=True).clamp(min=1e-12)
    scale = amax / 127.0
    q = torch_mod.round(w_f32 / scale).clamp(-127, 127).to(torch_mod.int8)
    return q.contiguous(), scale.to(torch_mod.float32).contiguous()


def _quant_fp32_to_mse_int4_packed(w_f32, torch_mod):
    """MSE-clipped symmetric per-output-channel signed INT4 [-8, 7], packed low-nibble first."""
    amax = w_f32.abs().amax(dim=-1, keepdim=True).clamp(min=1e-12)
    best_sc = amax / 7.5
    best_err = torch_mod.full_like(amax, float("inf"))
    for alpha in _MSE_ALPHAS:
        cand_sc = (amax * alpha) / 7.5
        q_cand = torch_mod.round(w_f32 / cand_sc).clamp(-8, 7)
        err = (q_cand * cand_sc - w_f32).pow(2).sum(dim=-1, keepdim=True)
        better = err < best_err
        best_err = torch_mod.where(better, err, best_err)
        best_sc = torch_mod.where(better, cand_sc, best_sc)
    q = torch_mod.round(w_f32 / best_sc).clamp(-8, 7).to(torch_mod.int32)
    packed = ((q[:, 0::2] & 0x0F) | ((q[:, 1::2] & 0x0F) << 4)).to(torch_mod.uint8)
    return packed.contiguous(), best_sc.to(torch_mod.float32).contiguous()


def _unpack_ct_int4_to_ppu_u8(w_packed_i32, torch_mod):
    """Convert compressed-tensors unsigned (q+8) LSB-first int32 [N, K//8] to PPU
    signed two's-complement LSB-first uint8 [N, K//2] via bit-exact XOR 0x88."""
    return (w_packed_i32.contiguous().view(torch_mod.uint8) ^ 0x88).contiguous()


def _stream_mxfp8_weights(
    weights,
    local_expert_ids=None,
    *,
    is_nextn=False,
    num_hidden_layers=None,
    w4a8_moe=None,
    bf16_dense=None,
    torch_mod=None,
):
    """Streaming generator converting MXFP8 (1x32 UE8M0) or compressed-tensors
    Channel-INT4-W4A8 checkpoints on-the-fly to PPU BF16/INT8/W4A8 layout."""
    if torch_mod is None:
        import torch as torch_mod
    if w4a8_moe is None:
        w4a8_moe = _W4A8_MOE
    if bf16_dense is None:
        bf16_dense = _BF16_DENSE

    dev = (
        torch_mod.device("cuda", torch_mod.cuda.current_device())
        if torch_mod.cuda.is_available()
        else torch_mod.device("cpu")
    )
    fp8_dtype = getattr(torch_mod, "float8_e4m3fn", None)
    pending = {}
    pending_i8 = {}

    def emit_pair(base_name, w_t, s_t, is_expert):
        w_gpu = w_t.to(dev, non_blocking=False)
        s_gpu = s_t.to(dev, non_blocking=False)
        w_f32 = _dequant_mxfp8_to_fp32(w_gpu, s_gpu, torch_mod)
        del w_gpu, s_gpu
        if is_expert:
            if w4a8_moe:
                q, sc = _quant_fp32_to_mse_int4_packed(w_f32, torch_mod)
            else:
                q, sc = _quant_fp32_to_int8_per_channel(w_f32, torch_mod)
            del w_f32
            return [(f"{base_name}.weight", q), (f"{base_name}.weight_scale", sc)]
        if bf16_dense:
            w_bf16 = w_f32.to(torch_mod.bfloat16).contiguous()
            del w_f32
            return [(f"{base_name}.weight", w_bf16)]
        q, sc = _quant_fp32_to_int8_per_channel(w_f32, torch_mod)
        del w_f32
        return [(f"{base_name}.weight", q), (f"{base_name}.weight_scale", sc)]

    def emit_i8_to_bf16(base_name, w_t, s_t):
        w_gpu = w_t.to(dev, non_blocking=False).to(torch_mod.float32)
        s_gpu = s_t.to(dev, non_blocking=False).to(torch_mod.float32)
        w_bf16 = (w_gpu * s_gpu).to(torch_mod.bfloat16).contiguous()
        del w_gpu, s_gpu
        return [(f"{base_name}.weight", w_bf16)]

    for name, tensor in weights:
        if num_hidden_layers is not None:
            lm = _LAYER_RE.search(name)
            if lm is not None:
                lid = int(lm.group(1))
                if not is_nextn and lid >= num_hidden_layers:
                    continue
                if is_nextn and lid < num_hidden_layers:
                    continue

        m = _EXPERT_RE.search(name)
        is_expert = m is not None
        if is_expert and local_expert_ids is not None:
            if int(m.group(1)) not in local_expert_ids:
                continue

        # Metadata tensor from compressed-tensors pack-quantized checkpoints.
        if name.endswith(".weight_shape"):
            continue

        # Pre-quantized compressed-tensors Channel-INT4 routed experts:
        # int32 unsigned (q+8) LSB-first -> uint8 signed two's-complement LSB-first.
        if is_expert and w4a8_moe and name.endswith(".weight_packed") and tensor.dtype == torch_mod.int32:
            base = name[: -len(".weight_packed")]
            w_gpu = tensor.to(dev, non_blocking=False)
            w_u8 = _unpack_ct_int4_to_ppu_u8(w_gpu, torch_mod)
            del w_gpu
            yield f"{base}.weight", w_u8
            continue

        if is_expert and w4a8_moe and name.endswith(".weight_scale"):
            sc = tensor.to(dev, non_blocking=False).to(torch_mod.float32).contiguous()
            yield name, sc
            continue

        # Pre-quantized compressed-tensors INT8 dense/attention/shared-expert -> BF16
        # so PPU runs native acblas BF16 Tensor Cores (2.5x-4.6x faster than SM80 INT8 dense).
        if not is_expert and bf16_dense:
            if name.endswith(".weight") and tensor.dtype == torch_mod.int8:
                base = name[: -len(".weight")]
                prev = pending_i8.pop(base, None)
                if prev is not None and prev[0] == "s":
                    for out_item in emit_i8_to_bf16(base, tensor, prev[1]):
                        yield out_item
                else:
                    pending_i8[base] = ("w", tensor)
                continue
            if name.endswith(".weight_scale"):
                base = name[: -len(".weight_scale")]
                prev = pending_i8.pop(base, None)
                if prev is not None and prev[0] == "w":
                    for out_item in emit_i8_to_bf16(base, prev[1], tensor):
                        yield out_item
                else:
                    pending_i8[base] = ("s", tensor)
                continue

        if name.endswith(".weight_scale_inv") and tensor.dtype == torch_mod.uint8:
            base = name[: -len(".weight_scale_inv")]
            prev = pending.pop(base, None)
            if prev is not None and prev[0] == "w":
                for out_item in emit_pair(base, prev[1], tensor, is_expert):
                    yield out_item
            else:
                pending[base] = ("s", tensor, is_expert)
            continue

        if name.endswith(".weight") and fp8_dtype is not None and tensor.dtype == fp8_dtype:
            base = name[: -len(".weight")]
            prev = pending.pop(base, None)
            if prev is not None and prev[0] == "s":
                for out_item in emit_pair(base, tensor, prev[1], is_expert):
                    yield out_item
            else:
                pending[base] = ("w", tensor, is_expert)
            continue

        yield name, tensor

    for base, item in pending.items():
        kind, tensor = item[0], item[1]
        suffix = ".weight" if kind == "w" else ".weight_scale_inv"
        yield base + suffix, tensor

    for base, (kind, tensor) in pending_i8.items():
        suffix = ".weight" if kind == "w" else ".weight_scale"
        yield base + suffix, tensor


def _ep_rank_and_size():
    """Return (ep_rank, ep_size) for the current worker, or (0, 1) if unavailable."""
    try:
        from sglang.srt.distributed.parallel_state import (
            get_moe_expert_parallel_rank,
            get_moe_expert_parallel_world_size,
        )

        ep_size = int(get_moe_expert_parallel_world_size() or 1)
        ep_rank = int(get_moe_expert_parallel_rank() or 0)
        if ep_size > 1:
            return ep_rank, ep_size
    except Exception:
        pass
    try:
        from sglang.srt.runtime_context import get_parallel

        p = get_parallel()
        ep_size = int(getattr(p, "moe_ep_size", 1) or 1)
        ep_rank = int(getattr(p, "moe_ep_rank", 0) or 0)
        return ep_rank, ep_size
    except Exception:
        return 0, 1


def _local_expert_id_set_for_count(n_exp):
    """Compute local routed expert ID set for this EP rank given n_routed_experts."""
    if not n_exp:
        return None
    ep_rank, ep_size = _ep_rank_and_size()
    if ep_size <= 1 or n_exp % ep_size != 0:
        return None
    per_rank = n_exp // ep_size
    start = ep_rank * per_rank
    return set(range(start, start + per_rank))


def _local_expert_id_set(model):
    """Determine which routed expert IDs belong to this EP rank (None if unknown)."""
    try:
        cfg = getattr(model, "config", None)
        n_exp = getattr(cfg, "n_routed_experts", None)
        if n_exp is None and cfg is not None and hasattr(cfg, "text_config"):
            n_exp = getattr(cfg.text_config, "n_routed_experts", None)
        return _local_expert_id_set_for_count(n_exp)
    except Exception:
        return None


def _n_routed_experts_from_weight_files(hf_weights_files):
    """Read n_routed_experts from the sibling config.json of hf_weights_files."""
    if not hf_weights_files:
        return None
    try:
        import json

        cfg_path = os.path.join(os.path.dirname(hf_weights_files[0]), "config.json")
        if not os.path.isfile(cfg_path):
            return None
        with open(cfg_path, "r", encoding="utf-8") as f:
            cfg = json.load(f)
        n_exp = cfg.get("n_routed_experts")
        if n_exp is None and isinstance(cfg.get("text_config"), dict):
            n_exp = cfg["text_config"].get("n_routed_experts")
        return int(n_exp) if n_exp else None
    except Exception:
        return None


def _num_hidden_layers(model):
    """Return physical (checkpoint) layer count (e.g. 78 for GLM-5.4 LoopLM, not expanded 106)."""
    cfg = getattr(model, "config", None)
    tc = getattr(cfg, "text_config", cfg) if cfg is not None else None
    if tc is not None:
        pre = getattr(tc, "loop_prelude_layers", None)
        loop = getattr(tc, "loop_layers", None)
        coda = getattr(tc, "loop_coda_layers", None)
        if pre is not None and loop is not None and coda is not None:
            return int(pre) + int(loop) + int(coda)
        n = getattr(tc, "num_hidden_layers", None)
        if n:
            return int(n)
    return None


def normalize_speculators_dflash2_config(config):
    """Normalize a Speculators-format DFlash2DraftModel config dict, or return None."""
    if not isinstance(config, dict) or "transformer_layer_config" not in config:
        return None
    if config.get("architectures") != ["DFlash2DraftModel"]:
        return None
    decoder = config["transformer_layer_config"]
    if not isinstance(decoder, dict) or decoder.get("model_type") != "qwen3":
        return None

    normalized = deepcopy(config)
    for key, value in decoder.items():
        if key in ("architectures", "model_type", "auto_map", "_name_or_path"):
            continue
        normalized[key] = deepcopy(value)
    normalized["model_type"] = "qwen3"

    # Bit-exact GQA KV-head expansion: 12 KV heads (96 Q heads, 8:1 GQA) does not
    # divide TP16 or TP8. Repeating each KV head 4x -> 48 KV heads (2:1 GQA) is
    # mathematically identical and divides TP16 (3/rank), TP8 (6/rank), TP4, TP2, TP1.
    orig_kv = int(normalized.get("num_key_value_heads", 0) or 0)
    num_q = int(normalized.get("num_attention_heads", 0) or 0)
    if orig_kv == 12 and num_q == 96:
        normalized["num_key_value_heads"] = 48
        normalized["_gw_orig_kv_heads"] = 12
        normalized["_gw_kv_repeat"] = 4

    aux_ids = config.get("aux_hidden_state_layer_ids") or []
    target_ids = [int(layer) - 1 for layer in aux_ids]
    dflash_cfg = dict(normalized.get("dflash_config") or {})
    dflash_cfg.setdefault("target_layer_ids", target_ids)
    for k in (
        "block_size",
        "mask_token_id",
        "selector_rank",
        "selector_top_k",
        "conv_group_size",
        "conv_kernel_size",
        "sliding_window_non_causal",
        "sample_from_anchor",
    ):
        if k in config and config[k] is not None:
            dflash_cfg[k] = config[k]
    dflash_cfg.setdefault("target_hidden_size", decoder.get("hidden_size"))
    normalized["dflash_config"] = dflash_cfg
    normalized["target_layer_ids"] = target_ids
    normalized["target_hidden_size"] = decoder.get("hidden_size")
    return normalized


def expand_dflash_kv_weights(weights, orig_kv, rep, head_dim):
    """Expand k_proj/v_proj tensors along the KV-head axis by rep (bit-exact GQA)."""
    expected_rows = orig_kv * head_dim
    for name, w in weights:
        if (
            (".self_attn.k_proj." in name or ".self_attn.v_proj." in name)
            and w.ndim >= 1
            and w.shape[0] == expected_rows
        ):
            rest = w.shape[1:]
            w = (
                w.view(orig_kv, head_dim, *rest)
                .repeat_interleave(rep, dim=0)
                .reshape(orig_kv * rep * head_dim, *rest)
                .contiguous()
            )
        yield name, w


def patch_model_config(mod):
    ModelConfig = mod.ModelConfig
    if getattr(ModelConfig, "_gw_glm54_patched", False):
        return
    orig_verify = ModelConfig._verify_quantization

    def _patched_verify(self):
        if _ADAPTER_ON:
            hf_cfg = self.hf_config
            qc = getattr(hf_cfg, "quantization_config", None)
            qmethod = qc.get("quant_method") if isinstance(qc, dict) else None
            if qmethod == "mxfp8":
                mtn = list(qc.get("modules_to_not_convert", []))
                new_qc = {
                    "quant_method": "w8a8_int8",
                    "ignore": mtn + ["loop_region_gate_1_0", "loop_region_gate_1_1"],
                }
                hf_cfg.quantization_config = new_qc
                self.quantization = "w8a8_int8"
                print(
                    f"[gpuworks-glm54-ppu] Rewrote MXFP8 config -> w8a8_int8 "
                    f"(bf16_dense={_BF16_DENSE}, moe_mode={_MOE_MODE})",
                    flush=True,
                )
            elif qmethod == "compressed-tensors" and _W4A8_MOE:
                ign = list(qc.get("ignore", []))
                new_qc = {
                    "quant_method": "w8a8_int8",
                    "ignore": ign + [
                        "lm_head",
                        "model.visual",
                        "visual",
                        "loop_region_gate_1_0",
                        "loop_region_gate_1_1",
                    ],
                }
                hf_cfg.quantization_config = new_qc
                self.quantization = "w8a8_int8"
                print(
                    f"[gpuworks-glm54-ppu] Rewrote compressed-tensors W4A8 config -> w8a8_int8 "
                    f"(bf16_dense={_BF16_DENSE}, moe_mode={_MOE_MODE})",
                    flush=True,
                )
        return orig_verify(self)

    ModelConfig._verify_quantization = _patched_verify
    ModelConfig._gw_glm54_patched = True


def patch_w8a8_int8(mod):
    import torch

    W8A8Int8Config = mod.W8A8Int8Config
    W8A8Int8MoEMethod = mod.W8A8Int8MoEMethod
    if getattr(W8A8Int8Config, "_gw_glm54_patched", False):
        return

    if _BF16_DENSE:
        orig_get_qm = W8A8Int8Config.get_quant_method

        def _patched_get_qm(self, layer, prefix):
            from sglang.srt.layers.linear import LinearBase
            from sglang.srt.layers.quantization.unquant import UnquantizedLinearMethod

            if isinstance(layer, LinearBase):
                return UnquantizedLinearMethod()
            return orig_get_qm(self, layer, prefix)

        W8A8Int8Config.get_quant_method = _patched_get_qm
        print(
            "[gpuworks-glm54-ppu] Enabled BF16 Dense/Attention/Shared-Expert Linear (acblas)",
            flush=True,
        )

    if _W4A8_MOE:
        orig_init = W8A8Int8MoEMethod.__init__
        orig_proc = W8A8Int8MoEMethod.process_weights_after_loading

        def _patched_init(self, quantization_config):
            orig_init(self, quantization_config)
            self.use_sm80_mega_moe = False

        def _patched_create(
            self,
            layer,
            num_experts,
            hidden_size,
            intermediate_size_per_partition,
            params_dtype,
            **extra_weight_attrs,
        ):
            from sglang.srt.layers.moe.fused_moe_triton import FusedMoeWeightScaleSupported
            from sglang.srt.layers.utils.common import set_weight_attrs

            w13_weight = torch.nn.Parameter(
                torch.empty(
                    num_experts,
                    2 * intermediate_size_per_partition,
                    hidden_size // 2,
                    dtype=torch.uint8,
                ),
                requires_grad=False,
            )
            layer.register_parameter("w13_weight", w13_weight)
            set_weight_attrs(w13_weight, extra_weight_attrs)

            w2_weight = torch.nn.Parameter(
                torch.empty(
                    num_experts,
                    hidden_size,
                    intermediate_size_per_partition // 2,
                    dtype=torch.uint8,
                ),
                requires_grad=False,
            )
            layer.register_parameter("w2_weight", w2_weight)
            set_weight_attrs(w2_weight, extra_weight_attrs)

            w13_weight_scale = torch.nn.Parameter(
                torch.ones(num_experts, 2 * intermediate_size_per_partition, 1, dtype=torch.float32),
                requires_grad=False,
            )
            w2_weight_scale = torch.nn.Parameter(
                torch.ones(num_experts, hidden_size, 1, dtype=torch.float32),
                requires_grad=False,
            )
            layer.register_parameter("w13_weight_scale", w13_weight_scale)
            layer.register_parameter("w2_weight_scale", w2_weight_scale)

            scale_attrs = dict(extra_weight_attrs)
            scale_attrs["quant_method"] = FusedMoeWeightScaleSupported.CHANNEL.value
            set_weight_attrs(w13_weight_scale, scale_attrs)
            set_weight_attrs(w2_weight_scale, scale_attrs)
            layer.register_parameter("w13_input_scale", None)
            layer.register_parameter("w2_input_scale", None)

        _a8w4_prep_cache = {}

        def _patched_proc(self, layer):
            import deep_gemm

            if layer.w13_weight.dtype == torch.uint8:
                if getattr(layer.w13_weight, "_gw_a8w4_preprocessed", False):
                    return
                k13 = (layer.w13_weight.data.data_ptr(), tuple(layer.w13_weight.shape))
                k2 = (layer.w2_weight.data.data_ptr(), tuple(layer.w2_weight.shape))
                w13_param = _a8w4_prep_cache.get(k13)
                if w13_param is None:
                    w13_prep = deep_gemm.preprocess_a8w4_weight(layer.w13_weight.data)
                    w13_param = torch.nn.Parameter(w13_prep, requires_grad=False)
                    w13_param._gw_a8w4_preprocessed = True
                    _a8w4_prep_cache[k13] = w13_param
                w2_param = _a8w4_prep_cache.get(k2)
                if w2_param is None:
                    w2_prep = deep_gemm.preprocess_a8w4_weight(layer.w2_weight.data)
                    w2_param = torch.nn.Parameter(w2_prep, requires_grad=False)
                    w2_param._gw_a8w4_preprocessed = True
                    _a8w4_prep_cache[k2] = w2_param
                layer.w13_weight = w13_param
                layer.w2_weight = w2_param
                layer.w13_weight_scale = torch.nn.Parameter(
                    layer.w13_weight_scale.data, requires_grad=False
                )
                layer.w2_weight_scale = torch.nn.Parameter(
                    layer.w2_weight_scale.data, requires_grad=False
                )
                return
            return orig_proc(self, layer)

        W8A8Int8MoEMethod.__init__ = _patched_init
        W8A8Int8MoEMethod.create_weights = _patched_create
        W8A8Int8MoEMethod.process_weights_after_loading = _patched_proc
        print(
            "[gpuworks-glm54-ppu] Enabled W4A8 (INT8xINT4) MoE weight layout + DeepGEMM A8W4 preprocessing",
            flush=True,
        )

    W8A8Int8Config._gw_glm54_patched = True


def patch_sail_dg_entrypoint(mod):
    if not _W4A8_MOE or getattr(mod, "_gw_glm54_w4a8_patched", False):
        return
    import deep_gemm
    import torch

    orig_masked = mod.grouped_gemm_nt_i8i8bf16_masked
    orig_nopad = mod.grouped_gemm_nt_i8i8bf16_nopad

    def _patched_masked(
        lhs, rhs, out, masked_m, expected_m, overlap_args=None, max_block_n=256, **kwargs
    ):
        if isinstance(rhs, tuple) and rhs[0].dtype == torch.uint8:
            dg_kwargs = {}
            if overlap_args is not None:
                dg_kwargs["enable_sbo_overlap"] = True
                dg_kwargs["max_block_n"] = max_block_n
                dg_kwargs["signal"] = overlap_args.signal
            return deep_gemm.m_grouped_gemm_int8_int4_bf16_nt_masked(
                lhs, rhs, out, masked_m, expected_m, **dg_kwargs
            )
        return orig_masked(
            lhs, rhs, out, masked_m, expected_m, overlap_args=overlap_args, max_block_n=max_block_n, **kwargs
        )

    def _patched_nopad(lhs, rhs, out, m_indices, m_rows=None, **kwargs):
        if isinstance(rhs, tuple) and rhs[0].dtype == torch.uint8:
            return deep_gemm.m_grouped_gemm_int8_int4_bf16_nt_nopad(
                lhs, rhs, out, m_indices, m_rows
            )
        return orig_nopad(lhs, rhs, out, m_indices, m_rows=m_rows, **kwargs)

    mod.grouped_gemm_nt_i8i8bf16_masked = _patched_masked
    mod.grouped_gemm_nt_i8i8bf16_nopad = _patched_nopad
    mod._gw_glm54_w4a8_patched = True
    print(
        "[gpuworks-glm54-ppu] Patched SAIL DeepGEMM entrypoint: uint8 MoE -> INT8xINT4 A8W4 kernels",
        flush=True,
    )


def patch_glm_loop(mod):
    if not _ADAPTER_ON or getattr(mod, "_gw_glm54_load_patched", False):
        return
    cls = mod.GlmLoopForConditionalGeneration
    orig_load = cls.load_weights

    def _patched_load(self, weights, is_nextn=False):
        local_eids = _local_expert_id_set(self)
        n_layers = _num_hidden_layers(self)
        return orig_load(
            self,
            _stream_mxfp8_weights(
                weights, local_eids, is_nextn=is_nextn, num_hidden_layers=n_layers
            ),
            is_nextn=is_nextn,
        )

    cls.load_weights = _patched_load
    mod._gw_glm54_load_patched = True


def patch_glm_loop_nextn(mod):
    if not _ADAPTER_ON or getattr(mod, "_gw_glm54_nextn_patched", False):
        return
    cls = mod.GlmLoopForConditionalGenerationNextN
    orig_load = cls.load_weights

    def _patched_load(self, weights):
        local_eids = _local_expert_id_set(self)
        n_layers = _num_hidden_layers(self)
        return orig_load(
            self,
            _stream_mxfp8_weights(
                weights, local_eids, is_nextn=True, num_hidden_layers=n_layers
            ),
        )

    cls.load_weights = _patched_load
    mod._gw_glm54_nextn_patched = True


def patch_speculators_dflash2(mod):
    """Enable Speculators-format DFlash2DraftModel configs (e.g. Inferact/GLM-5.4-DFlash2)."""
    if getattr(mod, "_gw_dflash2_speculators_patched", False):
        return
    orig_norm = mod.normalize_speculators_qwen3_dense_dspark_config

    def _patched_norm(config):
        res = orig_norm(config)
        if res is not None:
            return res
        normalized = normalize_speculators_dflash2_config(config)
        if normalized is not None:
            dflash_cfg = normalized.get("dflash_config", {})
            print(
                f"[gpuworks-glm54-ppu] Normalized Speculators DFlash2 config "
                f"(block_size={dflash_cfg.get('block_size')}, "
                f"kv_heads={normalized.get('num_key_value_heads')}, "
                f"target_layer_ids={normalized.get('target_layer_ids')})",
                flush=True,
            )
        return normalized

    mod.normalize_speculators_qwen3_dense_dspark_config = _patched_norm
    mod._gw_dflash2_speculators_patched = True


def patch_dflash_kv_repeat(mod):
    """Expand 12->48 KV heads in k_proj/v_proj weights on load (bit-exact GQA)."""
    if getattr(mod, "_gw_dflash_kv_repeat_patched", False):
        return
    cls = mod.DFlashDraftModel
    orig_load = cls.load_weights

    def _patched_load(self, weights):
        cfg = getattr(self, "config", None)
        rep = int(getattr(cfg, "_gw_kv_repeat", 1) or 1)
        orig_kv = int(getattr(cfg, "_gw_orig_kv_heads", 0) or 0)
        head_dim = int(getattr(cfg, "head_dim", 64) or 64)
        if rep <= 1 or orig_kv <= 0:
            return orig_load(self, weights)
        return orig_load(self, expand_dflash_kv_weights(weights, orig_kv, rep, head_dim))

    cls.load_weights = _patched_load
    mod._gw_dflash_kv_repeat_patched = True


def patch_glm5_next_dflash_final_capture(mod):
    """Capture self.end_layer aux hidden state before final_norm when DFlash2 requests last layer."""
    if getattr(mod, "_gw_dflash_final_capture_patched", False):
        return
    cls = mod.Glm5NextModel
    rb = mod.residual_batch
    orig_forward = cls.forward
    orig_final_norm = rb.final_norm
    _slot = [None]

    def _wrapped_final_norm(hidden_states, forward_batch, layernorm, capture=None, **kwargs):
        buf = _slot[0]
        if buf is not None and capture is None:
            def _cap(h, *, owned=False):
                buf.append((h, owned))

            capture = _cap
        return orig_final_norm(hidden_states, forward_batch, layernorm, capture=capture, **kwargs)

    def _patched_forward(self, *args, **kwargs):
        need_final = (
            getattr(self, "pp_group", None) is not None
            and self.pp_group.is_last_rank
            and getattr(self, "end_layer", -1) in getattr(self, "layers_to_capture", ())
        )
        if not need_final:
            return orig_forward(self, *args, **kwargs)
        buf = []
        prev = _slot[0]
        _slot[0] = buf
        try:
            out = orig_forward(self, *args, **kwargs)
        finally:
            _slot[0] = prev
        if buf and isinstance(out, tuple) and len(out) == 2:
            hidden_states, aux_hidden_states = out
            h, owned = buf[0]
            h = self._prepare_aux_hidden_state(h)
            owned = owned or (self.dflash_capture and self.config.mhc)
            aux_hidden_states.capture(h, owned=owned)
            return hidden_states, aux_hidden_states
        return out

    rb.final_norm = _wrapped_final_norm
    cls.forward = _patched_forward
    mod._gw_dflash_final_capture_patched = True
    print("[gpuworks-glm54-ppu] Enabled Glm5NextModel final-layer DFlash2 capture", flush=True)


def patch_weight_utils_ep_filter(mod):
    """Skip non-local routed experts before safe_open.get_tensor() to cut EP disk I/O by ep_size."""
    if not _ADAPTER_ON or getattr(mod, "_gw_ep_prefilter_patched", False):
        return
    import safetensors
    import torch

    orig_iter = mod.safetensors_weights_iterator

    def _patched_iter(
        hf_weights_files,
        disable_mmap=False,
        prefetch=False,
        prefetch_num_threads=4,
        drop_cache_after_load=False,
    ):
        if disable_mmap or len(hf_weights_files) <= 10:
            yield from orig_iter(
                hf_weights_files,
                disable_mmap=disable_mmap,
                prefetch=prefetch,
                prefetch_num_threads=prefetch_num_threads,
                drop_cache_after_load=drop_cache_after_load,
            )
            return

        n_exp = _n_routed_experts_from_weight_files(hf_weights_files)
        local_eids = _local_expert_id_set_for_count(n_exp)
        if local_eids is None:
            yield from orig_iter(
                hf_weights_files,
                disable_mmap=disable_mmap,
                prefetch=prefetch,
                prefetch_num_threads=prefetch_num_threads,
                drop_cache_after_load=drop_cache_after_load,
            )
            return

        enable_tqdm = (
            not torch.distributed.is_initialized() or torch.distributed.get_rank() == 0
        )
        if enable_tqdm:
            ep_rank, ep_size = _ep_rank_and_size()
            print(
                f"[gpuworks-glm54-ppu] EP safetensors pre-filter active "
                f"(ep_size={ep_size}, local_experts={len(local_eids)}/{n_exp}, "
                f"shards={len(hf_weights_files)}, gpu_direct=True)",
                flush=True,
            )

        from tqdm.auto import tqdm

        bar_format = getattr(mod, "BAR_FORMAT", None)
        for st_file in tqdm(
            hf_weights_files,
            desc="Loading safetensors checkpoint shards (EP-filtered)",
            disable=not enable_tqdm,
            bar_format=bar_format,
            position=tqdm._get_free_pos(),
        ):
            with safetensors.safe_open(st_file, framework="pt", device="cpu") as f:
                for name in f.keys():
                    m = _EXPERT_RE.search(name)
                    if m is not None and int(m.group(1)) not in local_eids:
                        continue
                    yield name, f.get_tensor(name)
            if drop_cache_after_load and hasattr(mod, "_drop_file_cache_after_load"):
                mod._drop_file_cache_after_load(st_file)

    mod.safetensors_weights_iterator = _patched_iter

    orig_mt = getattr(mod, "buffered_multi_thread_safetensors_weights_iterator", None)
    if orig_mt is not None:
        def _patched_mt(
            hf_weights_files,
            max_workers,
            disable_mmap=False,
            prefetch=False,
            prefetch_num_threads=4,
            drop_cache_after_load=False,
            max_inflight_bytes=None,
        ):
            if disable_mmap or len(hf_weights_files) <= 10:
                yield from orig_mt(
                    hf_weights_files,
                    max_workers,
                    disable_mmap=disable_mmap,
                    prefetch=prefetch,
                    prefetch_num_threads=prefetch_num_threads,
                    drop_cache_after_load=drop_cache_after_load,
                    max_inflight_bytes=max_inflight_bytes,
                )
                return
            yield from _patched_iter(
                hf_weights_files,
                disable_mmap=disable_mmap,
                prefetch=prefetch,
                prefetch_num_threads=prefetch_num_threads,
                drop_cache_after_load=drop_cache_after_load,
            )

        mod.buffered_multi_thread_safetensors_weights_iterator = _patched_mt

    mod._gw_ep_prefilter_patched = True


def _targets():
    t = {
        "sglang.srt.configs.speculators": patch_speculators_dflash2,
        "sglang.srt.models.dflash": patch_dflash_kv_repeat,
        "sglang.srt.models.glm5_next": patch_glm5_next_dflash_final_capture,
    }
    if _ADAPTER_ON:
        t["sglang.srt.configs.model_config"] = patch_model_config
        t["sglang.srt.models.glm_loop"] = patch_glm_loop
        t["sglang.srt.models.glm_loop_nextn"] = patch_glm_loop_nextn
        t["sglang.srt.model_loader.weight_utils"] = patch_weight_utils_ep_filter
    if _BF16_DENSE or _W4A8_MOE:
        t["sglang.srt.layers.quantization.w8a8_int8"] = patch_w8a8_int8
    if _W4A8_MOE:
        t["sglang.srt.hardware_backend.sail.deep_gemm.entrypoint"] = patch_sail_dg_entrypoint
    return t


class _Loader(importlib.abc.Loader):
    def __init__(self, orig, fullname, fn):
        self._orig = orig
        self._fullname = fullname
        self._fn = fn

    def create_module(self, spec):
        return self._orig.create_module(spec) if hasattr(self._orig, "create_module") else None

    def exec_module(self, module):
        self._orig.exec_module(module)
        if self._fullname not in _PATCHED:
            _PATCHED.add(self._fullname)
            self._fn(module)


class _Finder(importlib.abc.MetaPathFinder):
    def __init__(self, targets):
        self._targets = targets

    def find_spec(self, fullname, path, target=None):
        fn = self._targets.get(fullname)
        if fn is None or fullname in _PATCHED:
            return None
        sys.meta_path.remove(self)
        try:
            spec = importlib.util.find_spec(fullname)
        finally:
            if len(_PATCHED) < len(self._targets):
                sys.meta_path.insert(0, self)
        if spec and spec.loader:
            spec.loader = _Loader(spec.loader, fullname, fn)
        return spec


_T = _targets()
if _T:
    sys.meta_path.insert(0, _Finder(_T))
