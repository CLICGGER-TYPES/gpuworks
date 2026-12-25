"""Lazy import hooks for PPU-ZW810E (SM 8.0) DeepSeek-V4.1-Flash in SGLang.

Provides opt-in/auto-scoped adapters for T-Head PPU-ZW810E (compute
capability 8.0) running official upstream FP8+MXFP4 DeepSeek-V4.1 checkpoints:

1. ``GPUWORKS_PPU_SM80_BF16_DENSE`` (default ``1``):
   SGLang's auto-Marlin heuristic routes group-32 MXFP8 dense layers
   (``weight_block_size=[32, 32]``, ``ue8m0`` scales) to Marlin W8A16 kernels
   that reject DeepSeek-V4.1 shapes on SM 8.0. This hook disables Marlin for
   ``(8, 0)`` + ``[32, 32]``, dequantizes those dense weights once at load time
   into BF16, releases the FP8/scale buffers, and executes them via
   ``torch.nn.functional.linear`` on PPU BF16 Tensor Cores (acblas).

2. ``GPUWORKS_PPU_SM80_W4A8_MOE`` (default ``0``):
   When enabled alongside ``SGLANG_SAIL_DEEPGEMM_MXFP4_W4A16=1`` on SM 8.0,
   converts each local routed MoE expert's MXFP4 (E2M1 + UE8M0) weights at load
   time into MSE-optimal per-channel signed INT4 (``[-8, 7]``, packed low-nibble
   first, preprocessed via ``deep_gemm.preprocess_a8w4_weight``) and dispatches
   ``grouped_gemm_nt_bf16i4bf16_{masked,nopad}`` to PPU DeepGEMM's SM 8.0
   INT8xINT4 W4A8 kernels (``m_grouped_gemm_int8_int4_bf16_nt_{masked,nopad}``)
   with online per-token INT8 activation quantization
   (``deep_gemm.per_token_cast_to_int8``).

3. ``GPUWORKS_PPU_SM80_WO_A_LINEAR`` (default ``0``):
   When enabled, wraps ``sglang.srt.models.deepseek_v4._apply_wo_a_bf16_matmul``
   so contiguous ``G=1``, ``T<=64`` BF16 decode projections execute via
   ``torch.nn.functional.linear`` instead of transposed ``torch.bmm`` (zero
   extra VRAM, zero JIT overhead).
"""

import importlib.abc
import importlib.util
import os
import sys

_FP8_TARGET = "sglang.srt.layers.quantization.fp8"
_MXFP4_TARGET = "sglang.srt.layers.quantization.mxfp4"
_DG_ENTRYPOINT_TARGET = "sglang.srt.layers.deep_gemm_wrapper.entrypoint"
_DG_RUNNER_TARGET = "sglang.srt.layers.moe.moe_runner.deep_gemm"
_DSV4_TARGET = "sglang.srt.models.deepseek_v4"

_PATCHED_MODULES = set()

_E2M1_LUT_VALUES = (
    0.0, 0.5, 1.0, 1.5, 2.0, 3.0, 4.0, 6.0,
    -0.0, -0.5, -1.0, -1.5, -2.0, -3.0, -4.0, -6.0,
)
_MSE_CLIP_ALPHAS = (0.55, 0.62, 0.70, 0.78, 0.85, 0.92, 1.00)


def _is_sm80(torch_mod):
    try:
        if not torch_mod.cuda.is_available():
            return False
        major, minor = torch_mod.cuda.get_device_capability()
        return (major, minor) == (8, 0)
    except Exception:
        return False


def is_sm80_group32(quant_config, torch_mod):
    """Return True when running on SM 8.0 with [32, 32] block-quantized FP8."""
    if not _is_sm80(torch_mod):
        return False
    block_size = getattr(quant_config, "weight_block_size", None)
    return block_size is not None and list(block_size) == [32, 32]


def patch_fp8_module(fp8_mod, torch_mod=None, functional_mod=None, block_quant_dequant_fn=None):
    """Patch ``Fp8LinearMethod`` in-place to dequantize SM 8.0 [32, 32] FP8 dense weights to BF16."""
    if torch_mod is None:
        import torch as torch_mod
    if functional_mod is None:
        import torch.nn.functional as functional_mod
    if block_quant_dequant_fn is None:
        from sglang.srt.layers.quantization.fp8_utils import (
            block_quant_dequant as block_quant_dequant_fn,
        )

    Fp8LinearMethod = fp8_mod.Fp8LinearMethod
    if getattr(Fp8LinearMethod, "_gw_sm80_patched", False):
        return False

    orig_init = Fp8LinearMethod.__init__
    orig_proc = Fp8LinearMethod.process_weights_after_loading
    orig_apply = Fp8LinearMethod.apply

    def _patched_init(self, quant_config):
        orig_init(self, quant_config)
        if is_sm80_group32(self.quant_config, torch_mod):
            self.use_marlin = False
            self._gw_sm80_bf16_dense = True
        else:
            self._gw_sm80_bf16_dense = False

    def _patched_proc(self, layer):
        if getattr(self, "_gw_sm80_bf16_dense", False):
            w = layer.weight.data
            scale = getattr(layer, "weight_scale_inv", None)
            if scale is None:
                scale = getattr(layer, "weight_scale", None)
            fp8_dtype = getattr(torch_mod, "float8_e4m3fn", None)
            if fp8_dtype is not None and w.dtype == fp8_dtype and scale is not None:
                s = scale.data
                if s.dtype == torch_mod.uint8:
                    s = torch_mod.pow(2.0, s.to(torch_mod.float32) - 127.0)
                else:
                    s = s.to(torch_mod.float32)
                w_bf16 = block_quant_dequant_fn(
                    w, s, [32, 32], torch_mod.bfloat16
                ).contiguous()
                layer.weight = torch_mod.nn.Parameter(w_bf16, requires_grad=False)
                for attr in ("weight_scale_inv", "weight_scale", "input_scale"):
                    if hasattr(layer, attr):
                        delattr(layer, attr)
                layer._gw_bf16_ready = True
                return None
        return orig_proc(self, layer)

    def _patched_apply(self, layer, x, bias=None):
        if getattr(layer, "_gw_bf16_ready", False):
            if isinstance(x, tuple):
                x = x[0]
            if x.dtype != layer.weight.dtype:
                x = x.to(layer.weight.dtype)
            return functional_mod.linear(x, layer.weight, bias)
        return orig_apply(self, layer, x, bias)

    Fp8LinearMethod.__init__ = _patched_init
    Fp8LinearMethod.process_weights_after_loading = _patched_proc
    Fp8LinearMethod.apply = _patched_apply
    Fp8LinearMethod._gw_sm80_patched = True
    print(
        "[gpuworks-ppu-sm80] Patched SGLang Fp8LinearMethod: "
        "[32,32] MXFP8 dense -> load-time BF16 Tensor Core GEMM",
        flush=True,
    )
    return True


def convert_mxfp4_experts_to_a8w4(w_raw, s_raw, torch_mod, deep_gemm_mod):
    """Convert [E, N, K//2] MXFP4 + [E, N, K//32] UE8M0 experts to PPU A8W4 INT4."""
    w_u8 = w_raw.view(torch_mod.uint8)
    s_u8 = s_raw.view(torch_mod.uint8)
    E, N, K_half = w_u8.shape
    device = w_u8.device
    lut = torch_mod.tensor(_E2M1_LUT_VALUES, dtype=torch_mod.float32, device=device)

    packed_out = torch_mod.empty((E, N, K_half), dtype=torch_mod.uint8, device=device)
    scale_out = torch_mod.empty((E, N, 1), dtype=torch_mod.float32, device=device)

    # Process 4 experts per chunk to keep peak scratch memory under ~150 MiB.
    chunk = 4
    for start in range(0, E, chunk):
        end = min(start + chunk, E)
        wc = w_u8[start:end]
        sc_u8 = s_u8[start:end]
        lo = lut[(wc & 0x0F).to(torch_mod.int64)]
        hi = lut[((wc >> 4) & 0x0F).to(torch_mod.int64)]
        wf = torch_mod.stack((lo, hi), dim=-1).reshape(end - start, N, K_half * 2)
        block_sc = torch_mod.pow(2.0, sc_u8.to(torch_mod.float32) - 127.0)
        wf = (wf.view(end - start, N, -1, 32) * block_sc.unsqueeze(-1)).reshape(
            end - start, N, K_half * 2
        )

        amax = wf.abs().amax(dim=-1, keepdim=True).clamp(min=1e-12)
        best_sc = amax / 7.5
        best_err = torch_mod.full(
            (end - start, N, 1), float("inf"), device=device, dtype=torch_mod.float32
        )
        for alpha in _MSE_CLIP_ALPHAS:
            cand_sc = (amax * alpha) / 7.5
            q_cand = torch_mod.round(wf / cand_sc).clamp(-8, 7)
            err = (q_cand * cand_sc - wf).pow(2).sum(dim=-1, keepdim=True)
            better = err < best_err
            best_err = torch_mod.where(better, err, best_err)
            best_sc = torch_mod.where(better, cand_sc, best_sc)

        q = torch_mod.round(wf / best_sc).clamp(-8, 7).to(torch_mod.int32)
        packed_out[start:end] = (
            (q[:, :, 0::2] & 0x0F) | ((q[:, :, 1::2] & 0x0F) << 4)
        ).to(torch_mod.uint8)
        scale_out[start:end] = best_sc
        del wf, block_sc, amax, best_sc, best_err, q

    w_prep = deep_gemm_mod.preprocess_a8w4_weight(packed_out)
    del packed_out
    return w_prep, scale_out


def patch_mxfp4_module(mxfp4_mod, torch_mod=None, deep_gemm_mod=None):
    """Patch ``Mxfp4MoEMethod`` to convert MXFP4 routed experts to PPU SM 8.0 A8W4 at load time."""
    if torch_mod is None:
        import torch as torch_mod
    if deep_gemm_mod is None:
        import deep_gemm as deep_gemm_mod

    Mxfp4MoEMethod = getattr(mxfp4_mod, "Mxfp4MoEMethod", None)
    if Mxfp4MoEMethod is None or getattr(Mxfp4MoEMethod, "_gw_sm80_w4a8_patched", False):
        return False

    orig_proc = Mxfp4MoEMethod.process_weights_after_loading

    def _patched_proc(self, layer):
        if (
            getattr(self, "use_deepgemm_mxfp4_w4a16_valu", False)
            and _is_sm80(torch_mod)
            and hasattr(layer, "w13_weight")
            and hasattr(layer, "w2_weight")
        ):
            if getattr(self.moe_runner_config, "gemm1_alpha", None) is not None and getattr(
                self.moe_runner_config, "gate_up_interleaved", True
            ):
                from sglang.srt.layers.quantization.marlin_utils_fp4 import (
                    deinterleave_moe_mxfp4_w13_for_marlin,
                )

                deinterleave_moe_mxfp4_w13_for_marlin(layer)

            for w_name, s_name in (
                ("w13_weight", "w13_weight_scale"),
                ("w2_weight", "w2_weight_scale"),
            ):
                w_raw = getattr(layer, w_name).data
                s_raw = getattr(layer, s_name).data
                w_prep, s_f32 = convert_mxfp4_experts_to_a8w4(
                    w_raw, s_raw, torch_mod, deep_gemm_mod
                )
                setattr(layer, w_name, torch_mod.nn.Parameter(w_prep, requires_grad=False))
                setattr(layer, s_name, torch_mod.nn.Parameter(s_f32, requires_grad=False))
                del w_raw, s_raw

            torch_mod.cuda.empty_cache()
            layer._mxfp4_backend = "marlin"
            return None
        return orig_proc(self, layer)

    Mxfp4MoEMethod.process_weights_after_loading = _patched_proc
    Mxfp4MoEMethod._gw_sm80_w4a8_patched = True
    print(
        "[gpuworks-ppu-sm80] Patched SGLang Mxfp4MoEMethod: "
        "MXFP4 MoE -> load-time MSE-clipped per-channel INT4 (PPU DeepGEMM A8W4)",
        flush=True,
    )
    return True


def patch_deep_gemm_entrypoint(ep_mod, torch_mod=None, deep_gemm_mod=None):
    """Route uint8+fp32 A8W4 MoE weights to DeepGEMM INT8xINT4 masked/nopad kernels."""
    if torch_mod is None:
        import torch as torch_mod
    if deep_gemm_mod is None:
        import deep_gemm as deep_gemm_mod

    if getattr(ep_mod, "_gw_sm80_w4a8_patched", False):
        return False

    orig_masked = ep_mod.grouped_gemm_nt_bf16i4bf16_masked
    orig_nopad = ep_mod.grouped_gemm_nt_bf16i4bf16_nopad

    def _is_a8w4_rhs(rhs):
        return (
            isinstance(rhs, tuple)
            and len(rhs) == 2
            and rhs[0].dtype == torch_mod.uint8
            and rhs[1].dtype == torch_mod.float32
        )

    def _patched_masked(
        lhs,
        rhs,
        out,
        masked_m,
        expected_m,
        overlap_args=None,
        max_block_n=256,
        configs=None,
    ):
        if _is_a8w4_rhs(rhs):
            num_groups, m, k = lhs.shape
            q, s = deep_gemm_mod.per_token_cast_to_int8(lhs.reshape(num_groups * m, k))
            kwargs = {}
            if overlap_args is not None:
                kwargs["enable_sbo_overlap"] = True
                kwargs["max_block_n"] = max_block_n
                kwargs["signal"] = overlap_args.signal
            if configs is not None:
                kwargs["configs"] = configs
            return deep_gemm_mod.m_grouped_gemm_int8_int4_bf16_nt_masked(
                (q.view(num_groups, m, k), s.view(num_groups, m, 1)),
                rhs,
                out,
                masked_m,
                expected_m,
                **kwargs,
            )
        return orig_masked(
            lhs,
            rhs,
            out,
            masked_m,
            expected_m,
            overlap_args=overlap_args,
            max_block_n=max_block_n,
            configs=configs,
        )

    def _patched_nopad(lhs, rhs, out, m_indices, m_rows=None, configs=None):
        if _is_a8w4_rhs(rhs):
            q, s = deep_gemm_mod.per_token_cast_to_int8(lhs)
            if configs is not None:
                return deep_gemm_mod.m_grouped_gemm_int8_int4_bf16_nt_nopad(
                    (q, s), rhs, out, m_indices, m_rows, configs
                )
            return deep_gemm_mod.m_grouped_gemm_int8_int4_bf16_nt_nopad(
                (q, s), rhs, out, m_indices, m_rows
            )
        return orig_nopad(lhs, rhs, out, m_indices, m_rows=m_rows, configs=configs)

    ep_mod.grouped_gemm_nt_bf16i4bf16_masked = _patched_masked
    ep_mod.grouped_gemm_nt_bf16i4bf16_nopad = _patched_nopad
    ep_mod._gw_sm80_w4a8_patched = True
    print(
        "[gpuworks-ppu-sm80] Patched deep_gemm_wrapper: "
        "A8W4 INT8xINT4 masked & nopad MoE kernels active",
        flush=True,
    )
    return True


def patch_deep_gemm_runner(runner_mod, torch_mod=None):
    """Support ``swiglu_limit`` in DeepGemmRunnerCore._run_masked_int4_gemm (for DeepEP + DSV4.1)."""
    if torch_mod is None:
        import torch as torch_mod

    if getattr(runner_mod, "_gw_sm80_swiglu_patched", False):
        return False

    target_cls = None
    for obj in vars(runner_mod).values():
        if isinstance(obj, type) and hasattr(obj, "_run_masked_int4_gemm"):
            target_cls = obj
            break
    if target_cls is None:
        return False

    orig_fn = target_cls._run_masked_int4_gemm

    def _patched_run_masked_int4_gemm(self, runner_input, quant_info, running_state):
        limit = getattr(self, "swiglu_limit", None)
        if limit is None:
            return orig_fn(self, runner_input, quant_info, running_state)

        from sglang.kernels.ops.moe.ep_moe_kernels import silu_and_mul_masked_fwd
        from sglang.srt.layers import deep_gemm_wrapper

        hidden_states = runner_input.hidden_states
        masked_m = runner_input.masked_m
        expected_m = runner_input.expected_m

        w13_weight = quant_info.w13_weight
        w2_weight = quant_info.w2_weight
        w13_scale = quant_info.w13_scale
        w2_scale = quant_info.w2_scale

        hidden_states_device = running_state["hidden_states_device"]
        num_groups, m, k = hidden_states.shape
        if w13_weight.dtype == torch_mod.uint8:
            n = w13_weight.size(1)
        else:
            n = w2_weight.size(1) * 32

        gateup_output = torch_mod.empty(
            (num_groups, m, n), device=hidden_states_device, dtype=torch_mod.bfloat16
        )
        deep_gemm_wrapper.grouped_gemm_nt_bf16i4bf16_masked(
            hidden_states,
            (w13_weight, w13_scale),
            gateup_output,
            masked_m,
            expected_m,
        )
        runner_mod.dispose_tensor(hidden_states)

        gate, up = torch_mod.chunk(gateup_output, chunks=2, dim=-1)
        up.clamp_(min=-limit, max=limit)
        gate.clamp_(max=limit)

        down_input = torch_mod.empty(
            (num_groups, m, n // 2),
            device=hidden_states_device,
            dtype=torch_mod.bfloat16,
        )
        if self.config.activation == "situ":
            self._apply_situ_and_mul(
                gateup_output, down_input, masked_m, expected_m=expected_m
            )
        else:
            silu_and_mul_masked_fwd(
                gateup_output,
                down_input,
                masked_m,
                gemm1_alpha=self.config.gemm1_alpha or 0.0,
                gemm1_clamp_limit=self.config.gemm1_clamp_limit or 0.0,
            )
        del gateup_output

        down_output = torch_mod.empty(
            (num_groups, m, k), device=down_input.device, dtype=torch_mod.bfloat16
        )
        down_gemm_overlap_args = running_state.get("down_gemm_overlap_args", None)
        if down_gemm_overlap_args is None:
            gemm_overlap_args_dict = {}
        else:
            down_gemm_overlap_args.start_event.record()
            max_block_n = (
                160
                if (getattr(runner_mod, "_DEEPGEMM_ON_H20", False) and runner_input.expected_m <= 64)
                else 256
            )
            gemm_overlap_args_dict = {
                "overlap_args": down_gemm_overlap_args,
                "max_block_n": max_block_n,
            }

        deep_gemm_return_value = deep_gemm_wrapper.grouped_gemm_nt_bf16i4bf16_masked(
            down_input,
            (w2_weight, w2_scale),
            down_output,
            masked_m,
            expected_m,
            **gemm_overlap_args_dict,
        )
        meta_overlap_args = running_state.get("meta_overlap_args", None)
        if meta_overlap_args is not None:
            block_m, threshold = deep_gemm_return_value
            meta_overlap_args["block_m"] = block_m
            meta_overlap_args["threshold"] = threshold
        return down_output

    target_cls._run_masked_int4_gemm = _patched_run_masked_int4_gemm
    runner_mod._gw_sm80_swiglu_patched = True
    print(
        "[gpuworks-ppu-sm80] Patched DeepGemmRunnerCore._run_masked_int4_gemm: "
        "enabled swiglu_limit clamping for DeepEP masked decode",
        flush=True,
    )
    return True


def patch_dsv4_wo_a(dsv4_mod, torch_mod=None, functional_mod=None):
    """Route contiguous G=1, T<=64 BF16 ``_apply_wo_a_bf16_matmul`` calls to ``F.linear``."""
    if torch_mod is None:
        import torch as torch_mod
    if functional_mod is None:
        import torch.nn.functional as functional_mod

    orig_fn = getattr(dsv4_mod, "_apply_wo_a_bf16_matmul", None)
    if orig_fn is None or getattr(dsv4_mod, "_gw_sm80_wo_a_patched", False):
        return False

    def _patched_wo_a_bf16_matmul(o, wo_a, *args, **kwargs):
        fuse_mxfp8_quant = kwargs.get(
            "fuse_mxfp8_quant", args[0] if len(args) > 0 else False
        )
        emit_fp8 = kwargs.get(
            "emit_fp8", args[1] if len(args) > 1 else False
        )
        if (
            wo_a.ndim == 3
            and wo_a.shape[0] == 1
            and o.dtype == wo_a.dtype == torch_mod.bfloat16
            and o.shape[0] <= 64
            and not fuse_mxfp8_quant
            and not emit_fp8
            and wo_a.is_contiguous()
        ):
            return functional_mod.linear(
                o.reshape(o.shape[0], o.shape[-1]), wo_a.squeeze(0)
            ).unsqueeze(1)
        return orig_fn(o, wo_a, *args, **kwargs)

    dsv4_mod._apply_wo_a_bf16_matmul = _patched_wo_a_bf16_matmul
    dsv4_mod._gw_sm80_wo_a_patched = True
    print(
        "[gpuworks-ppu-sm80] Patched deepseek_v4._apply_wo_a_bf16_matmul: "
        "G=1 T<=64 BF16 decode -> F.linear",
        flush=True,
    )
    return True


def _enabled_targets():
    targets = {}
    if os.environ.get("GPUWORKS_PPU_SM80_BF16_DENSE", "1") != "0":
        targets[_FP8_TARGET] = patch_fp8_module
        targets[_DG_RUNNER_TARGET] = patch_deep_gemm_runner
    if os.environ.get("GPUWORKS_PPU_SM80_W4A8_MOE", "0") == "1":
        targets[_MXFP4_TARGET] = patch_mxfp4_module
        targets[_DG_ENTRYPOINT_TARGET] = patch_deep_gemm_entrypoint
    if os.environ.get("GPUWORKS_PPU_SM80_WO_A_LINEAR", "0") == "1":
        targets[_DSV4_TARGET] = patch_dsv4_wo_a
    return targets


class _LoaderWrapper(importlib.abc.Loader):
    def __init__(self, orig_loader, fullname, patch_fn):
        self._orig = orig_loader
        self._fullname = fullname
        self._patch_fn = patch_fn

    def create_module(self, spec):
        if hasattr(self._orig, "create_module"):
            return self._orig.create_module(spec)
        return None

    def exec_module(self, module):
        self._orig.exec_module(module)
        if self._fullname not in _PATCHED_MODULES:
            _PATCHED_MODULES.add(self._fullname)
            self._patch_fn(module)


class _Hook(importlib.abc.MetaPathFinder):
    def __init__(self, targets):
        self._targets = targets

    def find_spec(self, fullname, path, target=None):
        patch_fn = self._targets.get(fullname)
        if patch_fn is None or fullname in _PATCHED_MODULES:
            return None
        sys.meta_path.remove(self)
        try:
            spec = importlib.util.find_spec(fullname)
        finally:
            if len(_PATCHED_MODULES) < len(self._targets):
                sys.meta_path.insert(0, self)
        if spec and spec.loader:
            spec.loader = _LoaderWrapper(spec.loader, fullname, patch_fn)
        return spec


_TARGETS = _enabled_targets()
if _TARGETS:
    sys.meta_path.insert(0, _Hook(_TARGETS))
