# SPDX-License-Identifier: Apache-2.0
"""Native mp_22 MUSA quantization & QSA kernels for MTT S4000 (vLLM 0.28)."""

from __future__ import annotations

import ctypes
import os
from collections.abc import Sequence
from typing import ClassVar

import torch

import vllm.model_executor.layers.fused_moe.modular_kernel as mk
from vllm.model_executor.kernels.linear.scaled_mm.BlockScaledMMLinearKernel import (
    Fp8BlockScaledMMLinearKernel,
)
from vllm.model_executor.kernels.linear.scaled_mm.ScaledMMLinearKernel import (
    FP8ScaledMMLinearKernel,
    FP8ScaledMMLinearLayerConfig,
)
from vllm.model_executor.layers.fused_moe.activation import (
    MoEActivation,
    apply_moe_activation_supported,
)
from vllm.model_executor.layers.fused_moe.config import (
    FusedMoEParallelConfig,
)
from vllm.model_executor.layers.fused_moe.topk_weight_and_reduce import (
    TopKWeightAndReduceNoOP,
)
from vllm.model_executor.layers.fused_moe.utils import swiglu_limit_func
from vllm.model_executor.layers.quantization.utils.quant_utils import (
    QuantKey,
    kFp8Dynamic128Sym,
    kFp8DynamicTensorSym,
    kFp8DynamicTokenSym,
    kFp8Static128BlockSym,
    kFp8StaticChannelSym,
    kFp8StaticTensorSym,
)
from vllm.model_executor.utils import replace_parameter
from vllm.platforms import current_platform

_LIB: ctypes.CDLL | None = None
_LIB_TRIED = False


def _get_lib() -> ctypes.CDLL | None:
    global _LIB, _LIB_TRIED
    if _LIB_TRIED:
        return _LIB
    _LIB_TRIED = True
    candidates = [
        os.path.join(
            os.path.dirname(os.path.dirname(os.path.dirname(os.path.dirname(__file__)))),
            "_musa_fast_quant.so",
        ),
        "/usr/local/lib/python3.10/dist-packages/vllm/_musa_fast_quant.so",
        "/usr/local/lib/libmusa_fast_quant.so",
    ]
    for path in candidates:
        if os.path.exists(path):
            lib = ctypes.CDLL(path)
            _vp = ctypes.c_void_p
            _i = ctypes.c_int
            _i64 = ctypes.c_int64
            lib.launch_w4a16_gemv.argtypes = [
                _vp, _vp, _vp, _vp, _vp, _vp,
                _i, _i, _i, _i, _i, _i, _i, _i, _vp,
            ]
            lib.launch_w4a16_dequant.argtypes = [
                _vp, _vp, _vp, _vp,
                _i, _i, _i, _i, _i, _i, _vp,
            ]
            lib.launch_fp8_block_gemv.argtypes = [
                _vp, _vp, _vp, _vp,
                _i, _i, _i, _i, _i, _i, _i, _vp,
            ]
            lib.launch_fp8_block_dequant.argtypes = [
                _vp, _vp, _vp,
                _i, _i, _i, _i, _i, _i, _vp,
            ]
            lib.launch_fp8_moe_gemv.argtypes = [
                _vp, _vp, _vp, _vp, _vp, _vp, _vp,
                _i, _i, _i, _i, _i,
                _i, _i, _i, _i,
                _i, _i, _i, _vp,
            ]
            lib.launch_fp8_scale_dequant.argtypes = [
                _vp, _vp, _vp,
                _i, _i, _i, _i, _vp,
            ]
            lib.launch_mxfp8_dequant.argtypes = [
                _vp, _vp, _vp,
                _i, _i, _i, _vp,
            ]
            lib.launch_qsa_fast_topk.argtypes = [
                _vp, _vp, _vp, _vp,
                _i, _i64, _i, _vp,
            ]
            lib.launch_qsa_fast_topk.restype = _i
            _LIB = lib
            return _LIB
    return None


def _current_stream_ptr() -> int:
    if hasattr(torch, "musa") and hasattr(torch.musa, "current_stream"):
        s = torch.musa.current_stream()
        return getattr(s, "musa_stream", getattr(s, "cuda_stream", 0))
    return torch.cuda.current_stream().cuda_stream


def _is_mp22_musa() -> bool:
    if not current_platform.is_musa():
        return False
    try:
        return torch.musa.get_device_capability(0)[0] < 3
    except Exception:
        return True


def w4a16_gemm(
    x: torch.Tensor,
    qweight: torch.Tensor,
    scales: torch.Tensor,
    qzeros: torch.Tensor | None,
    group_size: int,
    zp_bias: int = 8,
) -> torch.Tensor | None:
    lib = _get_lib()
    if lib is None or x.dtype not in (torch.bfloat16, torch.float16):
        return None
    orig_shape = x.shape
    x2 = x.reshape(-1, x.shape[-1]).contiguous()
    M, K = x2.shape
    N = qweight.shape[1] * 8
    if (N & 7) != 0 or qweight.shape[0] != K:
        return None
    is_bf16 = 1 if x2.dtype == torch.bfloat16 else 0
    has_zp = 1 if (qzeros is not None and qzeros.numel() > 0) else 0
    qz_ptr = qzeros.data_ptr() if has_zp else 0
    stream = _current_stream_ptr()
    if M <= 8:
        num_groups = K // group_size
        gx = ((N >> 3) + 127) >> 7
        # Saturate all 56 SMs on MTT S4000 (target >= 336 blocks = 6 warps/SM)
        split_k = min(num_groups, max(1, (336 + gx - 1) // max(gx, 1)))
        y = torch.empty((M, N), dtype=x2.dtype, device=x2.device)
        partial = torch.empty((split_k, M, N), dtype=torch.float32, device=x2.device) if split_k > 1 else None
        p_ptr = partial.data_ptr() if partial is not None else 0
        lib.launch_w4a16_gemv(
            x2.data_ptr(), qweight.data_ptr(), scales.data_ptr(), qz_ptr, p_ptr, y.data_ptr(),
            M, K, N, group_size, has_zp, zp_bias, split_k, is_bf16, stream,
        )
    else:
        w = torch.empty((K, N), dtype=x2.dtype, device=x2.device)
        lib.launch_w4a16_dequant(
            qweight.data_ptr(), scales.data_ptr(), qz_ptr, w.data_ptr(),
            K, N, group_size, has_zp, zp_bias, is_bf16, stream,
        )
        y = torch.mm(x2, w)
    return y.reshape(*orig_shape[:-1], N)


def fp8_block_gemm(
    x: torch.Tensor,
    w_fp8: torch.Tensor,
    scales: torch.Tensor,
    block_shape: tuple[int, int] | list[int],
    out_dtype: torch.dtype,
) -> torch.Tensor:
    lib = _get_lib()
    assert lib is not None, "_musa_fast_quant.so not found"
    x2 = x.contiguous()
    w = w_fp8 if w_fp8.is_contiguous() else w_fp8.contiguous()
    sc = scales if (scales.dtype == torch.float32 and scales.is_contiguous()) else scales.float().contiguous()
    M, K = x2.shape
    N = w.shape[0]
    bn, bk = int(block_shape[0]), int(block_shape[1])
    sk_stride = sc.shape[-1]
    is_bf16 = 1 if out_dtype == torch.bfloat16 else 0
    stream = _current_stream_ptr()
    if x2.dtype != out_dtype:
        x2 = x2.to(out_dtype)

    if M <= 2 and (K & 3) == 0:
        y = torch.empty((M, N), dtype=out_dtype, device=x2.device)
        lib.launch_fp8_block_gemv(
            x2.data_ptr(), w.data_ptr(), sc.data_ptr(), y.data_ptr(),
            M, N, K, bn, bk, sk_stride, is_bf16, stream,
        )
        return y
    w_deq = torch.empty((N, K), dtype=out_dtype, device=x2.device)
    lib.launch_fp8_block_dequant(
        w.data_ptr(), sc.data_ptr(), w_deq.data_ptr(),
        N, K, bn, bk, sk_stride, is_bf16, stream,
    )
    return torch.mm(x2, w_deq.t())


def fp8_scale_dequant(
    w_fp8: torch.Tensor,
    scales: torch.Tensor,
    out_dtype: torch.dtype,
) -> torch.Tensor:
    lib = _get_lib()
    assert lib is not None, "_musa_fast_quant.so not found"
    w = w_fp8.contiguous()
    sc = scales.float().reshape(-1).contiguous()
    N, K = w.shape
    per_channel = 1 if sc.numel() == N else 0
    is_bf16 = 1 if out_dtype == torch.bfloat16 else 0
    out = torch.empty((N, K), dtype=out_dtype, device=w.device)
    lib.launch_fp8_scale_dequant(
        w.data_ptr(), sc.data_ptr(), out.data_ptr(),
        N, K, per_channel, is_bf16, _current_stream_ptr(),
    )
    return out


def qsa_fast_topk(
    logits: torch.Tensor,
    visible_blocks: torch.Tensor,
    block_indices: torch.Tensor,
    block_topk: int,
    row_starts: torch.Tensor,
) -> None:
    lib = _get_lib()
    assert lib is not None, "_musa_fast_quant.so not found"
    lengths = visible_blocks.to(device=logits.device, dtype=torch.int32).contiguous()
    rs = row_starts.to(device=logits.device, dtype=torch.int32).contiguous()
    rc = lib.launch_qsa_fast_topk(
        logits.data_ptr(),
        rs.data_ptr(),
        block_indices.data_ptr(),
        lengths.data_ptr(),
        int(logits.shape[0]),
        int(logits.stride(0)),
        int(block_topk),
        _current_stream_ptr(),
    )
    if rc != 0:
        raise ValueError(f"unsupported QSA top-k width: {block_topk}")


# ============================================================================
# Dense Linear Kernels for mp_22 FP8 W8A16
# ============================================================================
class MusaMp22Fp8BlockW8A16LinearKernel(Fp8BlockScaledMMLinearKernel):
    apply_input_quant: ClassVar[bool] = False

    @classmethod
    def is_supported(cls, compute_capability: int | None = None) -> tuple[bool, str | None]:
        if not _is_mp22_musa():
            return False, "Only for MUSA GPUs without native FP8 (mp_22)."
        if _get_lib() is None:
            return False, "_musa_fast_quant.so not available."
        return True, None

    @classmethod
    def can_implement(cls, config: FP8ScaledMMLinearLayerConfig) -> tuple[bool, str | None]:
        if config.weight_quant_key.scale.group_shape is None:
            return False, "Requires block weight quantization."
        return True, None

    def apply_block_scaled_mm(
        self,
        A: torch.Tensor,
        B: torch.Tensor,
        As: torch.Tensor,
        Bs: torch.Tensor,
    ) -> torch.Tensor:
        out_dtype = self.config.out_dtype if self.config.out_dtype is not None else A.dtype
        return fp8_block_gemm(A, B, Bs, self.weight_group_shape, out_dtype)


class MusaMp22Fp8W8A16LinearKernel(FP8ScaledMMLinearKernel):
    @classmethod
    def is_supported(cls, compute_capability: int | None = None) -> tuple[bool, str | None]:
        if not _is_mp22_musa():
            return False, "Only for MUSA GPUs without native FP8 (mp_22)."
        if _get_lib() is None:
            return False, "_musa_fast_quant.so not available."
        return True, None

    @classmethod
    def can_implement(cls, c: FP8ScaledMMLinearLayerConfig) -> tuple[bool, str | None]:
        if c.weight_quant_key not in {kFp8StaticChannelSym, kFp8StaticTensorSym}:
            return False, "Only per-channel and per-tensor FP8 supported."
        return True, None

    def __init__(
        self, c: FP8ScaledMMLinearLayerConfig, layer_param_names: Sequence[str]
    ) -> None:
        self.config = c
        self.layer_param_names = layer_param_names

    def process_weights_after_loading(self, layer: torch.nn.Module) -> None:
        # Fp8LinearMethod transposed weight to [K, N]; restore contiguous [N, K]
        w_name, ws_name = self.layer_param_names[0], self.layer_param_names[1]
        w = getattr(layer, w_name)
        out_f, in_f = self.config.weight_shape
        if w.shape == (in_f, out_f) and (in_f != out_f or not w.is_contiguous()):
            replace_parameter(layer, w_name, w.data.t().contiguous())
        else:
            replace_parameter(layer, w_name, w.data.contiguous())
        ws = getattr(layer, ws_name)
        replace_parameter(layer, ws_name, ws.data.float().contiguous())

    def apply_weights(
        self,
        layer: torch.nn.Module,
        x: torch.Tensor,
        bias: torch.Tensor | None = None,
    ) -> torch.Tensor:
        w, w_s, _, _ = self._get_layer_params(layer)
        out_dtype = self.config.out_dtype if self.config.out_dtype is not None else x.dtype
        x_2d = x.reshape(-1, x.shape[-1])
        if x_2d.dtype != out_dtype:
            x_2d = x_2d.to(out_dtype)
        w_deq = fp8_scale_dequant(w, w_s, out_dtype)
        out = torch.mm(x_2d, w_deq.t())
        if bias is not None:
            out = out + bias
        return out.reshape(*x.shape[:-1], w.shape[0])

    def apply_scaled_mm(self, **kwargs) -> torch.Tensor:
        raise NotImplementedError


# ============================================================================
# MoE Experts Kernel for mp_22 FP8 W8A16 (Decode: Zero-Host-Sync Graph-Safe)
# ============================================================================
class MusaMp22Fp8Experts(mk.FusedMoEExpertsModular):
    @staticmethod
    def activation_format() -> mk.FusedMoEActivationFormat:
        return mk.FusedMoEActivationFormat.Standard

    @staticmethod
    def _supports_current_device() -> bool:
        return _is_mp22_musa() and _get_lib() is not None

    @staticmethod
    def _supports_no_act_and_mul() -> bool:
        return True

    @staticmethod
    def _supports_quant_scheme(
        weight_key: QuantKey | None,
        activation_key: QuantKey | None,
    ) -> bool:
        return weight_key in {
            kFp8Static128BlockSym,
            kFp8StaticChannelSym,
            kFp8StaticTensorSym,
        }

    @staticmethod
    def _supports_activation(activation: MoEActivation) -> bool:
        return apply_moe_activation_supported(activation)

    @staticmethod
    def _supports_parallel_config(moe_parallel_config: FusedMoEParallelConfig) -> bool:
        return not (
            moe_parallel_config.use_fi_nvl_two_sided_kernels
            or moe_parallel_config.use_fi_nvl_one_sided_kernels
        )

    @staticmethod
    def _supports_batch_invariance() -> bool:
        return True

    def finalize_weight_and_reduce_impl(self) -> mk.TopKWeightAndReduce:
        return TopKWeightAndReduceNoOP()

    def activation(
        self,
        activation: MoEActivation,
        output: torch.Tensor,
        input: torch.Tensor,
        **kwargs,
    ) -> None:
        activation_config = self.activation_config
        if (
            activation == MoEActivation.SILU
            and activation_config.clamp_limit is not None
        ):
            swiglu_limit_func(output, input, activation_config.clamp_limit)
            return
        super().activation(activation, output, input)

    def workspace_shapes(
        self,
        M: int,
        N: int,
        K: int,
        topk: int,
        global_num_experts: int,
        local_num_experts: int,
        expert_tokens_meta: mk.ExpertTokensMetadata | None,
        activation: MoEActivation,
    ) -> tuple[tuple[int, ...], tuple[int, ...], tuple[int, ...]]:
        act_dim = self.adjust_N_for_activation(N, activation)
        ws1 = (M, topk, max(act_dim, K))
        ws2 = (M, topk, max(N, K))
        out = (M, K)
        return (ws1, ws2, out)

    def _scale_mode_and_params(self, w: torch.Tensor, scale: torch.Tensor):
        bs = self.block_shape
        if bs is None:
            # fp8_w8a16_moe_quant_config leaves _a1.shape=None (unquantized acts),
            # so FusedMoEQuantConfig.block_shape returns None even when _w1.shape
            # is GroupShape(128, 128). Read _w1.shape directly and fall back to
            # inferring block sizes from 3D [E, sn, sk] scale tensors.
            w1_shape = getattr(getattr(self.quant_config, "_w1", None), "shape", None)
            if (
                w1_shape is not None
                and len(w1_shape) == 2
                and int(w1_shape[0]) > 1
                and int(w1_shape[1]) > 1
            ):
                bs = [int(w1_shape[0]), int(w1_shape[1])]
        if bs is not None:
            bn, bk = int(bs[0]), int(bs[1])
            return 0, bn, bk, int(scale.shape[-2]), int(scale.shape[-1])
        E, N, K = w.shape[0], w.shape[1], w.shape[2]
        if scale.ndim == 3 and (scale.shape[1] > 1 or scale.shape[2] > 1):
            sn, sk = int(scale.shape[1]), int(scale.shape[2])
            return 0, (N + sn - 1) // sn, (K + sk - 1) // sk, sn, sk
        if scale.numel() >= E * N:
            return 1, 1, 1, N, 1
        return 2, 1, 1, 1, 1

    def apply(
        self,
        output: torch.Tensor,
        hidden_states: torch.Tensor,
        w1: torch.Tensor,
        w2: torch.Tensor,
        topk_weights: torch.Tensor,
        topk_ids: torch.Tensor,
        activation: MoEActivation,
        global_num_experts: int,
        expert_map: torch.Tensor | None,
        a1q_scale: torch.Tensor | None,
        a2_scale: torch.Tensor | None,
        workspace13: torch.Tensor,
        workspace2: torch.Tensor,
        expert_tokens_meta: mk.ExpertTokensMetadata | None,
        apply_router_weight_on_input: bool,
    ) -> None:
        lib = _get_lib()
        assert lib is not None
        E, M, N_full, K, topk = self.moe_problem_size(hidden_states, w1, w2, topk_ids)
        if M == 0:
            return
        act_dim = self.adjust_N_for_activation(N_full, activation)
        dtype = hidden_states.dtype
        is_bf16 = 1 if dtype == torch.bfloat16 else 0
        w1_sc = (
            self.w1_scale
            if self.w1_scale.dtype == torch.float32 and self.w1_scale.is_contiguous()
            else self.w1_scale.float().contiguous()
        )
        w2_sc = (
            self.w2_scale
            if self.w2_scale.dtype == torch.float32 and self.w2_scale.is_contiguous()
            else self.w2_scale.float().contiguous()
        )
        sm1, bn1, bk1, sn1, sk1 = self._scale_mode_and_params(w1, w1_sc)
        sm2, bn2, bk2, sn2, sk2 = self._scale_mode_and_params(w2, w2_sc)
        stream = _current_stream_ptr()

        # Decode & MUSA-Graph fast path: zero host sync, zero temp allocs, MUSA-Graph safe!
        _capturing = hasattr(torch, "musa") and torch.musa.is_current_stream_capturing()
        if (M <= 64 or _capturing) and (K & 3) == 0 and (act_dim & 3) == 0 and not apply_router_weight_on_input:
            tids = (
                topk_ids
                if topk_ids.dtype == torch.int32 and topk_ids.is_contiguous()
                else topk_ids.to(torch.int32).contiguous()
            )
            tw = (
                topk_weights
                if topk_weights.dtype == torch.float32 and topk_weights.is_contiguous()
                else topk_weights.float().contiguous()
            )
            emap = (
                None
                if expert_map is None
                else (
                    expert_map
                    if expert_map.dtype == torch.int32 and expert_map.is_contiguous()
                    else expert_map.to(torch.int32).contiguous()
                )
            )
            emap_ptr = emap.data_ptr() if emap is not None else 0

            gate_up = workspace2.view(-1)[: M * topk * N_full].view(M, topk, N_full)
            lib.launch_fp8_moe_gemv(
                hidden_states.data_ptr(), w1.data_ptr(), w1_sc.data_ptr(),
                tids.data_ptr(), emap_ptr, 0, gate_up.data_ptr(),
                E, M, topk, N_full, K,
                bn1, bk1, sn1, sk1,
                0, sm1, is_bf16, stream,
            )
            act_out = workspace13.view(-1)[: M * topk * act_dim].view(M, topk, act_dim)
            self.activation(activation, act_out.view(-1, act_dim), gate_up.view(-1, N_full))

            w2_out = workspace2.view(-1)[: M * topk * K].view(M, topk, K)
            lib.launch_fp8_moe_gemv(
                act_out.data_ptr(), w2.data_ptr(), w2_sc.data_ptr(),
                tids.data_ptr(), emap_ptr, tw.data_ptr(), w2_out.data_ptr(),
                E, M, topk, K, act_dim,
                bn2, bk2, sn2, sk2,
                1, sm2, is_bf16, stream,
            )
            torch.sum(w2_out, dim=1, out=output)
            return

        # Prefill / large batch path: group by active local experts -> dequant + muBLAS GEMM
        output.zero_()
        flat_ids = topk_ids.reshape(-1)
        if expert_map is not None:
            local_ids = expert_map[flat_ids]
        else:
            local_ids = flat_ids
        flat_weights = topk_weights.reshape(-1).to(dtype)
        token_indices = (
            torch.arange(M, device=hidden_states.device, dtype=torch.long)
            .unsqueeze(1)
            .expand(M, topk)
            .reshape(-1)
        )
        valid_mask = (local_ids >= 0) & (local_ids < E)
        if not valid_mask.any():
            return
        v_eids = local_ids[valid_mask]
        v_toks = token_indices[valid_mask]
        v_wts = flat_weights[valid_mask]
        order = torch.argsort(v_eids)
        s_eids = v_eids[order]
        s_toks = v_toks[order]
        s_wts = v_wts[order]
        uniq_eids, counts = torch.unique_consecutive(s_eids, return_counts=True)
        uniq_list = uniq_eids.tolist()
        counts_list = counts.tolist()

        offset = 0
        for eid, cnt in zip(uniq_list, counts_list):
            tok_idx = s_toks[offset : offset + cnt]
            wt_slice = s_wts[offset : offset + cnt]
            offset += cnt
            x_e = hidden_states.index_select(0, tok_idx)
            if apply_router_weight_on_input:
                x_e = x_e * wt_slice.unsqueeze(-1)
            if sm1 == 0:
                gu = fp8_block_gemm(x_e, w1[eid], w1_sc[eid], [bn1, bk1], dtype)
            else:
                w1_d = fp8_scale_dequant(w1[eid], w1_sc[eid], dtype)
                gu = torch.mm(x_e, w1_d.t())
            act_e = torch.empty((cnt, act_dim), dtype=dtype, device=hidden_states.device)
            self.activation(activation, act_e, gu)
            if sm2 == 0:
                out_e = fp8_block_gemm(act_e, w2[eid], w2_sc[eid], [bn2, bk2], dtype)
            else:
                w2_d = fp8_scale_dequant(w2[eid], w2_sc[eid], dtype)
                out_e = torch.mm(act_e, w2_d.t())
            if not apply_router_weight_on_input:
                out_e = out_e * wt_slice.unsqueeze(-1)
            output.index_add_(0, tok_idx, out_e)
