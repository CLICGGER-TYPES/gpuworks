"""HCU / BW1000 Split-K Sparse MLA Attention with Learnable Attention Sinks for Hy4-Flash.

Extends the BW1000 1-tile-per-split Split-K Sparse MLA Triton kernel to natively
fold per-head learnable attention sinks (``attn_sink``) in the reduction pass with
zero extra HBM reads and zero head padding:
  - Hy4-Flash TP8 has H=4 heads/GPU on DSA & DFly2 layers (topk=2048, 64 splits)
    and H=8 heads/GPU on SWA layers (topk=512, 16 splits).
  - Stock flashmla_sparse pads H=4 / H=8 up to 64 heads (8x-16x wasted work) and
    launches concat_mla_absorb_q_general 42+ times per step.
  - This kernel handles H<=16 directly on separate (q_nope, q_rope) tensors.
"""
from __future__ import annotations

import os
from typing import Optional

import torch
import triton
import triton.language as tl

_LOG2E = 1.4426950408889634
_LOG2E_C = tl.constexpr(1.4426950408889634)
_G = tl.constexpr(128)
_NEG_LARGE = tl.constexpr(-3.4028234663852886e38)
_USE_SPLIT_K = os.environ.get("GPUWORKS_HY4_SPLIT_MLA", "1") != "0"
_SPLIT_K_MAX_ROWS = int(os.environ.get("GPUWORKS_HY4_SPLIT_MLA_MAX_ROWS", "192"))


class _SplitMLAWorkspace:
    """Static CUDA-Graph-safe fp32 partials workspace per device."""

    def __init__(self):
        self._bufs = {}
        self._luts = {}
        self._retired = []

    def get_fp8_lut(self, device: torch.device) -> torch.Tensor:
        lut = self._luts.get(device)
        if lut is None:
            u8 = torch.arange(256, dtype=torch.uint8, device=device)
            fp32 = u8.view(torch.float8_e4m3fn).to(torch.float32)
            lut = torch.where(
                torch.isnan(fp32) | torch.isinf(fp32), torch.zeros_like(fp32), fp32
            ).contiguous()
            self._luts[device] = lut
        return lut

    def get(self, device: torch.device, min_entries: int, d_v: int = 512):
        # Pre-size for max supported rows so captured CUDA graphs never see a
        # reallocated pointer; retain any prior buffer in _retired if grown.
        cap = max(min_entries, _SPLIT_K_MAX_ROWS * 68 * 16)
        buf = self._bufs.get(device)
        if buf is None or buf[0].numel() < cap:
            if buf is not None:
                self._retired.append(buf)
            lse = torch.empty(cap, dtype=torch.float32, device=device)
            acc = torch.empty(cap * d_v, dtype=torch.float32, device=device)
            self._bufs[device] = (lse, acc)
            buf = self._bufs[device]
            self.get_fp8_lut(device)
        return buf[0], buf[1]


_SPLIT_WS = _SplitMLAWorkspace()


@triton.jit
def _hy4_split_mla_1tile_kernel(
    q_ptr, stride_qt, stride_qh,
    q_rope_ptr, stride_rt, stride_rh,
    kv_ptr, stride_k,
    idx_ptr, stride_i,
    lse_ws_ptr, acc_ws_ptr,
    qk_scale,
    TOPK,
    H: tl.constexpr, D_V: tl.constexpr, D_TAIL: tl.constexpr,
    SPLITS: tl.constexpr,
    BLOCK_H: tl.constexpr, BLOCK_K: tl.constexpr,
):
    t = tl.program_id(0)
    s = tl.program_id(1)

    k_offs = s * BLOCK_K + tl.arange(0, BLOCK_K)
    in_range = k_offs < TOPK
    slot = tl.load(idx_ptr + t * stride_i + k_offs, mask=in_range, other=-1)
    valid = in_range & (slot >= 0)

    h_offs = tl.arange(0, BLOCK_H)
    h_mask = h_offs < H
    if tl.max(valid.to(tl.int32), axis=0) == 0:
        row = (t * SPLITS + s) * BLOCK_H + h_offs
        tl.store(lse_ws_ptr + row, _NEG_LARGE, mask=h_mask)
        return
    g = tl.arange(0, _G)
    dt = tl.arange(0, D_TAIL)

    q_row = q_ptr + t * stride_qt + h_offs[:, None] * stride_qh
    q0 = tl.load(q_row + g[None, :], mask=h_mask[:, None], other=0.0)
    q1 = tl.load(q_row + (_G + g)[None, :], mask=h_mask[:, None], other=0.0)
    q2 = tl.load(q_row + (2 * _G + g)[None, :], mask=h_mask[:, None], other=0.0)
    q3 = tl.load(q_row + (3 * _G + g)[None, :], mask=h_mask[:, None], other=0.0)
    q_rope_row = q_rope_ptr + t * stride_rt + h_offs[:, None] * stride_rh
    q_tail = tl.load(q_rope_row + dt[None, :], mask=h_mask[:, None], other=0.0)

    kv_base = kv_ptr + tl.where(valid, slot, 0).to(tl.int64)[:, None] * stride_k
    kv0 = tl.load(kv_base + g[None, :], mask=valid[:, None], other=0.0)
    kv1 = tl.load(kv_base + (_G + g)[None, :], mask=valid[:, None], other=0.0)
    kv2 = tl.load(kv_base + (2 * _G + g)[None, :], mask=valid[:, None], other=0.0)
    kv3 = tl.load(kv_base + (3 * _G + g)[None, :], mask=valid[:, None], other=0.0)
    kv_tail = tl.load(kv_base + (D_V + dt)[None, :], mask=valid[:, None], other=0.0)

    scores = tl.dot(q0, tl.trans(kv0))
    scores += tl.dot(q1, tl.trans(kv1))
    scores += tl.dot(q2, tl.trans(kv2))
    scores += tl.dot(q3, tl.trans(kv3))
    scores += tl.dot(q_tail, tl.trans(kv_tail))
    scores = tl.where(valid[None, :], scores * qk_scale, _NEG_LARGE)

    m_i = tl.max(scores, axis=1)
    has_data = m_i > -1.0e30
    safe_m = tl.where(has_data, m_i, 0.0)
    p = tl.where(valid[None, :], tl.exp2(scores - safe_m[:, None]), 0.0)
    l_i = tl.sum(p, axis=1)
    p_dot = p.to(tl.bfloat16)
    inv = tl.where(l_i > 0.0, 1.0 / tl.where(l_i > 0.0, l_i, 1.0), 0.0)

    acc0 = tl.dot(p_dot, kv0) * inv[:, None]
    acc1 = tl.dot(p_dot, kv1) * inv[:, None]
    acc2 = tl.dot(p_dot, kv2) * inv[:, None]
    acc3 = tl.dot(p_dot, kv3) * inv[:, None]

    lse = tl.where(
        has_data & (l_i > 0.0),
        tl.log2(tl.where(l_i > 0.0, l_i, 1.0)) + safe_m,
        _NEG_LARGE,
    )
    row = (t * SPLITS + s) * BLOCK_H + h_offs
    tl.store(lse_ws_ptr + row, lse, mask=h_mask)
    acc_row = acc_ws_ptr + row[:, None] * D_V
    tl.store(acc_row + g[None, :], acc0, mask=h_mask[:, None])
    tl.store(acc_row + (_G + g)[None, :], acc1, mask=h_mask[:, None])
    tl.store(acc_row + (2 * _G + g)[None, :], acc2, mask=h_mask[:, None])
    tl.store(acc_row + (3 * _G + g)[None, :], acc3, mask=h_mask[:, None])


@triton.jit
def _hy4_reduce_mla_sink_kernel(
    lse_ws_ptr, acc_ws_ptr, sink_ptr, out_ptr, stride_ot, stride_oh,
    H: tl.constexpr, H_PAD: tl.constexpr, D_V: tl.constexpr,
    SPLITS: tl.constexpr, SPLITS_POW2: tl.constexpr, D_CHUNK: tl.constexpr,
    HAS_SINK: tl.constexpr,
):
    t = tl.program_id(0)
    h = tl.program_id(1)
    dc = tl.program_id(2)
    d_offs = dc * D_CHUNK + tl.arange(0, D_CHUNK)
    s_offs = tl.arange(0, SPLITS_POW2)
    s_mask = s_offs < SPLITS
    row = (t * SPLITS + s_offs) * H_PAD + h
    lse = tl.load(lse_ws_ptr + row, mask=s_mask, other=_NEG_LARGE)
    acc = tl.load(
        acc_ws_ptr + row[:, None] * D_V + d_offs[None, :],
        mask=s_mask[:, None],
        other=0.0,
    )
    lse_max = tl.max(lse, axis=0)
    sink_log2 = 0.0
    if HAS_SINK:
        sink_log2 = tl.load(sink_ptr + h).to(tl.float32) * _LOG2E_C
        lse_max = tl.maximum(lse_max, sink_log2)
    is_finite = lse_max > -1.0e30
    safe_max = tl.where(is_finite, lse_max, 0.0)
    w = tl.where(s_mask & (lse > -1.0e30), tl.exp2(lse - safe_max), 0.0)
    denom = tl.sum(w, axis=0)
    if HAS_SINK:
        denom = denom + tl.exp2(sink_log2 - safe_max)
    inv_d = tl.where(denom > 0.0, 1.0 / tl.where(denom > 0.0, denom, 1.0), 0.0)
    out = tl.sum(acc * w[:, None], axis=0) * inv_d
    tl.store(out_ptr + t * stride_ot + h * stride_oh + d_offs, out.to(tl.bfloat16))


@triton.jit
def _hy4_split_mla_1tile_fp8_kernel(
    q_ptr, stride_qt, stride_qh,
    q_rope_ptr, stride_rt, stride_rh,
    kv_u8_ptr, stride_k_bytes,
    idx_ptr, stride_i,
    lut_ptr,
    lse_ws_ptr, acc_ws_ptr,
    qk_scale,
    TOPK,
    H: tl.constexpr, D_V: tl.constexpr, D_TAIL: tl.constexpr,
    SPLITS: tl.constexpr,
    BLOCK_H: tl.constexpr, BLOCK_K: tl.constexpr,
):
    """Split-K Sparse MLA over packed FP8 E4M3 MLA KV cache [slots, 656] uint8:
    bytes [0..511] = 512 fp8_e4m3fn nope, [512..527] = 4 fp32 per-128 scales,
    [528..655] = 64 bf16 rope."""
    t = tl.program_id(0)
    s = tl.program_id(1)

    k_offs = s * BLOCK_K + tl.arange(0, BLOCK_K)
    in_range = k_offs < TOPK
    slot = tl.load(idx_ptr + t * stride_i + k_offs, mask=in_range, other=-1)
    valid = in_range & (slot >= 0)

    h_offs = tl.arange(0, BLOCK_H)
    h_mask = h_offs < H
    if tl.max(valid.to(tl.int32), axis=0) == 0:
        row = (t * SPLITS + s) * BLOCK_H + h_offs
        tl.store(lse_ws_ptr + row, _NEG_LARGE, mask=h_mask)
        return
    g = tl.arange(0, _G)
    dt = tl.arange(0, D_TAIL)

    q_row = q_ptr + t * stride_qt + h_offs[:, None] * stride_qh
    q0 = tl.load(q_row + g[None, :], mask=h_mask[:, None], other=0.0)
    q1 = tl.load(q_row + (_G + g)[None, :], mask=h_mask[:, None], other=0.0)
    q2 = tl.load(q_row + (2 * _G + g)[None, :], mask=h_mask[:, None], other=0.0)
    q3 = tl.load(q_row + (3 * _G + g)[None, :], mask=h_mask[:, None], other=0.0)
    q_rope_row = q_rope_ptr + t * stride_rt + h_offs[:, None] * stride_rh
    q_tail = tl.load(q_rope_row + dt[None, :], mask=h_mask[:, None], other=0.0)

    kv_row_ptr = kv_u8_ptr + tl.where(valid, slot, 0).to(tl.int64) * stride_k_bytes
    s0 = tl.load((kv_row_ptr + 512).to(tl.pointer_type(tl.float32)), mask=valid, other=0.0)
    s1 = tl.load((kv_row_ptr + 516).to(tl.pointer_type(tl.float32)), mask=valid, other=0.0)
    s2 = tl.load((kv_row_ptr + 520).to(tl.pointer_type(tl.float32)), mask=valid, other=0.0)
    s3 = tl.load((kv_row_ptr + 524).to(tl.pointer_type(tl.float32)), mask=valid, other=0.0)

    b0 = tl.load(kv_row_ptr[:, None] + g[None, :], mask=valid[:, None], other=0)
    b1 = tl.load(kv_row_ptr[:, None] + (_G + g)[None, :], mask=valid[:, None], other=0)
    b2 = tl.load(kv_row_ptr[:, None] + (2 * _G + g)[None, :], mask=valid[:, None], other=0)
    b3 = tl.load(kv_row_ptr[:, None] + (3 * _G + g)[None, :], mask=valid[:, None], other=0)
    kv0 = (tl.load(lut_ptr + b0.to(tl.int32)) * s0[:, None]).to(tl.bfloat16)
    kv1 = (tl.load(lut_ptr + b1.to(tl.int32)) * s1[:, None]).to(tl.bfloat16)
    kv2 = (tl.load(lut_ptr + b2.to(tl.int32)) * s2[:, None]).to(tl.bfloat16)
    kv3 = (tl.load(lut_ptr + b3.to(tl.int32)) * s3[:, None]).to(tl.bfloat16)
    kv_tail = tl.load(
        (kv_row_ptr + 528).to(tl.pointer_type(tl.bfloat16))[:, None] + dt[None, :],
        mask=valid[:, None],
        other=0.0,
    )

    scores = tl.dot(q0, tl.trans(kv0))
    scores += tl.dot(q1, tl.trans(kv1))
    scores += tl.dot(q2, tl.trans(kv2))
    scores += tl.dot(q3, tl.trans(kv3))
    scores += tl.dot(q_tail, tl.trans(kv_tail))
    scores = tl.where(valid[None, :], scores * qk_scale, _NEG_LARGE)

    m_i = tl.max(scores, axis=1)
    has_data = m_i > -1.0e30
    safe_m = tl.where(has_data, m_i, 0.0)
    p = tl.where(valid[None, :], tl.exp2(scores - safe_m[:, None]), 0.0)
    l_i = tl.sum(p, axis=1)
    p_dot = p.to(tl.bfloat16)
    inv = tl.where(l_i > 0.0, 1.0 / tl.where(l_i > 0.0, l_i, 1.0), 0.0)

    acc0 = tl.dot(p_dot, kv0) * inv[:, None]
    acc1 = tl.dot(p_dot, kv1) * inv[:, None]
    acc2 = tl.dot(p_dot, kv2) * inv[:, None]
    acc3 = tl.dot(p_dot, kv3) * inv[:, None]

    lse = tl.where(
        has_data & (l_i > 0.0),
        tl.log2(tl.where(l_i > 0.0, l_i, 1.0)) + safe_m,
        _NEG_LARGE,
    )
    row = (t * SPLITS + s) * BLOCK_H + h_offs
    tl.store(lse_ws_ptr + row, lse, mask=h_mask)
    acc_row = acc_ws_ptr + row[:, None] * D_V
    tl.store(acc_row + g[None, :], acc0, mask=h_mask[:, None])
    tl.store(acc_row + (_G + g)[None, :], acc1, mask=h_mask[:, None])
    tl.store(acc_row + (2 * _G + g)[None, :], acc2, mask=h_mask[:, None])
    tl.store(acc_row + (3 * _G + g)[None, :], acc3, mask=h_mask[:, None])


def _is_packed_fp8_kv(kv_cache: torch.Tensor) -> bool:
    return (
        kv_cache.dtype in (torch.uint8, torch.float8_e4m3fn)
        and kv_cache.shape[-1] == 656
        and kv_cache.stride(-1) == 1
    )


def can_use_hy4_split_mla(
    q_nope: torch.Tensor,
    q_rope: Optional[torch.Tensor],
    kv_cache: torch.Tensor,
    page_table_1: torch.Tensor,
    v_head_dim: int = 512,
) -> bool:
    if not _USE_SPLIT_K or q_rope is None:
        return False
    rows, num_heads, d_v = q_nope.shape
    if (
        rows == 0
        or rows > _SPLIT_K_MAX_ROWS
        or num_heads > 16
        or d_v != 512
        or v_head_dim != 512
        or q_rope.shape[-1] != 64
    ):
        return False
    if q_nope.dtype != torch.bfloat16 or q_rope.dtype != torch.bfloat16:
        return False
    kv_ok = (kv_cache.dtype == torch.bfloat16 and kv_cache.stride(-1) == 1) or _is_packed_fp8_kv(kv_cache)
    if not kv_ok:
        return False
    if (
        q_nope.stride(-1) != 1
        or q_rope.stride(-1) != 1
        or page_table_1.dtype != torch.int32
        or page_table_1.stride(-1) != 1
    ):
        return False
    topk = page_table_1.shape[-1]
    return 0 < topk <= 2560


def forward_hy4_split_mla(
    q_nope: torch.Tensor,
    q_rope: torch.Tensor,
    kv_cache: torch.Tensor,
    page_table_1: torch.Tensor,
    sm_scale: float,
    v_head_dim: int = 512,
    attn_sink: Optional[torch.Tensor] = None,
) -> torch.Tensor:
    rows, num_heads, _ = q_nope.shape
    topk = page_table_1.shape[-1]
    bk = 32
    splits = (topk + bk - 1) // bk
    h_pad = 16
    lse_ws, acc_ws = _SPLIT_WS.get(q_nope.device, rows * splits * h_pad, v_head_dim)
    out = torch.empty((rows, num_heads, v_head_dim), dtype=torch.bfloat16, device=q_nope.device)
    if _is_packed_fp8_kv(kv_cache):
        kv_u8 = kv_cache.view(torch.uint8).reshape(-1, 656)
        fp8_lut = _SPLIT_WS.get_fp8_lut(q_nope.device)
        _hy4_split_mla_1tile_fp8_kernel[(rows, splits)](
            q_nope, q_nope.stride(0), q_nope.stride(1),
            q_rope, q_rope.stride(0), q_rope.stride(1),
            kv_u8, kv_u8.stride(0),
            page_table_1, page_table_1.stride(0),
            fp8_lut,
            lse_ws, acc_ws,
            float(sm_scale) * _LOG2E,
            topk,
            H=num_heads, D_V=512, D_TAIL=64,
            SPLITS=splits, BLOCK_H=h_pad, BLOCK_K=bk,
            num_warps=4, num_stages=2,
        )
    else:
        kv_2d = kv_cache.reshape(-1, kv_cache.shape[-1])
        _hy4_split_mla_1tile_kernel[(rows, splits)](
            q_nope, q_nope.stride(0), q_nope.stride(1),
            q_rope, q_rope.stride(0), q_rope.stride(1),
            kv_2d, kv_2d.stride(0),
            page_table_1, page_table_1.stride(0),
            lse_ws, acc_ws,
            float(sm_scale) * _LOG2E,
            topk,
            H=num_heads, D_V=512, D_TAIL=64,
            SPLITS=splits, BLOCK_H=h_pad, BLOCK_K=bk,
            num_warps=4, num_stages=2,
        )
    has_sink = attn_sink is not None
    sink_arg = attn_sink if has_sink else out
    _hy4_reduce_mla_sink_kernel[(rows, num_heads, 4)](
        lse_ws, acc_ws, sink_arg, out, out.stride(0), out.stride(1),
        H=num_heads, H_PAD=h_pad, D_V=512,
        SPLITS=splits, SPLITS_POW2=triton.next_power_of_2(splits),
        D_CHUNK=128, HAS_SINK=has_sink,
        num_warps=4,
    )
    return out


_IS_GFX928_CACHE = None

def is_hcu_gfx928() -> bool:
    global _IS_GFX928_CACHE
    if _IS_GFX928_CACHE is None:
        try:
            gcn = getattr(torch.cuda.get_device_properties(0), "gcnArchName", "")
            _IS_GFX928_CACHE = "gfx928" in gcn
        except Exception:
            _IS_GFX928_CACHE = False
    return _IS_GFX928_CACHE


@triton.jit
def _hy4_prefill_sparse_mla_bf16_kernel(
    q_ptr, stride_qt, stride_qh,
    q_rope_ptr, stride_rt, stride_rh,
    kv_ptr, stride_k,
    idx_ptr, stride_i,
    topk_len_ptr,
    sink_ptr,
    out_ptr, stride_ot, stride_oh,
    qk_scale,
    TOPK,
    H: tl.constexpr, D_V: tl.constexpr, D_TAIL: tl.constexpr,
    BLOCK_H: tl.constexpr, BLOCK_K: tl.constexpr,
    HAS_TOPK_LEN: tl.constexpr,
    HAS_SINK: tl.constexpr,
):
    t = tl.program_id(0)
    h_offs = tl.arange(0, BLOCK_H)
    h_mask = h_offs < H
    g = tl.arange(0, _G)
    dt = tl.arange(0, D_TAIL)

    q_row = q_ptr + t * stride_qt + h_offs[:, None] * stride_qh
    q0 = tl.load(q_row + g[None, :], mask=h_mask[:, None], other=0.0)
    q1 = tl.load(q_row + (_G + g)[None, :], mask=h_mask[:, None], other=0.0)
    q2 = tl.load(q_row + (2 * _G + g)[None, :], mask=h_mask[:, None], other=0.0)
    q3 = tl.load(q_row + (3 * _G + g)[None, :], mask=h_mask[:, None], other=0.0)
    q_rope_row = q_rope_ptr + t * stride_rt + h_offs[:, None] * stride_rh
    q_tail = tl.load(q_rope_row + dt[None, :], mask=h_mask[:, None], other=0.0)

    max_k = TOPK
    if HAS_TOPK_LEN:
        tl_val = tl.load(topk_len_ptr + t).to(tl.int32)
        max_k = tl.minimum(tl.maximum(tl_val, 0), TOPK)

    m_i = tl.full((BLOCK_H,), _NEG_LARGE, dtype=tl.float32)
    l_i = tl.zeros((BLOCK_H,), dtype=tl.float32)
    acc0 = tl.zeros((BLOCK_H, _G), dtype=tl.float32)
    acc1 = tl.zeros((BLOCK_H, _G), dtype=tl.float32)
    acc2 = tl.zeros((BLOCK_H, _G), dtype=tl.float32)
    acc3 = tl.zeros((BLOCK_H, _G), dtype=tl.float32)

    for k0 in range(0, max_k, BLOCK_K):
        k_offs = k0 + tl.arange(0, BLOCK_K)
        in_range = k_offs < max_k
        slot = tl.load(idx_ptr + t * stride_i + k_offs, mask=in_range, other=-1)
        valid = in_range & (slot >= 0)
        if tl.max(valid.to(tl.int32), axis=0) != 0:
            kv_base = kv_ptr + tl.where(valid, slot, 0).to(tl.int64)[:, None] * stride_k
            kv0 = tl.load(kv_base + g[None, :], mask=valid[:, None], other=0.0)
            kv1 = tl.load(kv_base + (_G + g)[None, :], mask=valid[:, None], other=0.0)
            kv2 = tl.load(kv_base + (2 * _G + g)[None, :], mask=valid[:, None], other=0.0)
            kv3 = tl.load(kv_base + (3 * _G + g)[None, :], mask=valid[:, None], other=0.0)
            kv_tail = tl.load(kv_base + (D_V + dt)[None, :], mask=valid[:, None], other=0.0)

            scores = tl.dot(q0, tl.trans(kv0))
            scores += tl.dot(q1, tl.trans(kv1))
            scores += tl.dot(q2, tl.trans(kv2))
            scores += tl.dot(q3, tl.trans(kv3))
            scores += tl.dot(q_tail, tl.trans(kv_tail))
            scores = tl.where(valid[None, :], scores * qk_scale, _NEG_LARGE)

            m_ij = tl.max(scores, axis=1)
            m_new = tl.maximum(m_i, m_ij)
            has_old = m_i > -1.0e30
            has_new = m_new > -1.0e30
            safe_m_new = tl.where(has_new, m_new, 0.0)
            alpha = tl.where(has_old & has_new, tl.exp2(m_i - safe_m_new), 0.0)
            p = tl.where(valid[None, :] & has_new[:, None], tl.exp2(scores - safe_m_new[:, None]), 0.0)
            l_i = l_i * alpha + tl.sum(p, axis=1)
            p_bf16 = p.to(tl.bfloat16)
            acc0 = acc0 * alpha[:, None] + tl.dot(p_bf16, kv0)
            acc1 = acc1 * alpha[:, None] + tl.dot(p_bf16, kv1)
            acc2 = acc2 * alpha[:, None] + tl.dot(p_bf16, kv2)
            acc3 = acc3 * alpha[:, None] + tl.dot(p_bf16, kv3)
            m_i = m_new

    if HAS_SINK:
        sink_log2 = tl.load(sink_ptr + h_offs, mask=h_mask, other=_NEG_LARGE).to(tl.float32) * _LOG2E_C
        m_final = tl.maximum(m_i, sink_log2)
        has_fin = m_final > -1.0e30
        safe_mf = tl.where(has_fin, m_final, 0.0)
        alpha_f = tl.where((m_i > -1.0e30) & has_fin, tl.exp2(m_i - safe_mf), 0.0)
        sink_w = tl.where((sink_log2 > -1.0e30) & has_fin, tl.exp2(sink_log2 - safe_mf), 0.0)
        denom = l_i * alpha_f + sink_w
        inv = tl.where(denom > 0.0, alpha_f / tl.where(denom > 0.0, denom, 1.0), 0.0)
    else:
        inv = tl.where(l_i > 0.0, 1.0 / tl.where(l_i > 0.0, l_i, 1.0), 0.0)

    out_row = out_ptr + t * stride_ot + h_offs[:, None] * stride_oh
    tl.store(out_row + g[None, :], (acc0 * inv[:, None]).to(tl.bfloat16), mask=h_mask[:, None])
    tl.store(out_row + (_G + g)[None, :], (acc1 * inv[:, None]).to(tl.bfloat16), mask=h_mask[:, None])
    tl.store(out_row + (2 * _G + g)[None, :], (acc2 * inv[:, None]).to(tl.bfloat16), mask=h_mask[:, None])
    tl.store(out_row + (3 * _G + g)[None, :], (acc3 * inv[:, None]).to(tl.bfloat16), mask=h_mask[:, None])


@triton.jit
def _hy4_prefill_sparse_mla_fp8_kernel(
    q_ptr, stride_qt, stride_qh,
    q_rope_ptr, stride_rt, stride_rh,
    kv_u8_ptr, stride_k_bytes,
    idx_ptr, stride_i,
    lut_ptr,
    topk_len_ptr,
    sink_ptr,
    out_ptr, stride_ot, stride_oh,
    qk_scale,
    TOPK,
    H: tl.constexpr, D_V: tl.constexpr, D_TAIL: tl.constexpr,
    BLOCK_H: tl.constexpr, BLOCK_K: tl.constexpr,
    HAS_TOPK_LEN: tl.constexpr,
    HAS_SINK: tl.constexpr,
):
    t = tl.program_id(0)
    h_offs = tl.arange(0, BLOCK_H)
    h_mask = h_offs < H
    g = tl.arange(0, _G)
    dt = tl.arange(0, D_TAIL)

    q_row = q_ptr + t * stride_qt + h_offs[:, None] * stride_qh
    q0 = tl.load(q_row + g[None, :], mask=h_mask[:, None], other=0.0)
    q1 = tl.load(q_row + (_G + g)[None, :], mask=h_mask[:, None], other=0.0)
    q2 = tl.load(q_row + (2 * _G + g)[None, :], mask=h_mask[:, None], other=0.0)
    q3 = tl.load(q_row + (3 * _G + g)[None, :], mask=h_mask[:, None], other=0.0)
    q_rope_row = q_rope_ptr + t * stride_rt + h_offs[:, None] * stride_rh
    q_tail = tl.load(q_rope_row + dt[None, :], mask=h_mask[:, None], other=0.0)

    max_k = TOPK
    if HAS_TOPK_LEN:
        tl_val = tl.load(topk_len_ptr + t).to(tl.int32)
        max_k = tl.minimum(tl.maximum(tl_val, 0), TOPK)

    m_i = tl.full((BLOCK_H,), _NEG_LARGE, dtype=tl.float32)
    l_i = tl.zeros((BLOCK_H,), dtype=tl.float32)
    acc0 = tl.zeros((BLOCK_H, _G), dtype=tl.float32)
    acc1 = tl.zeros((BLOCK_H, _G), dtype=tl.float32)
    acc2 = tl.zeros((BLOCK_H, _G), dtype=tl.float32)
    acc3 = tl.zeros((BLOCK_H, _G), dtype=tl.float32)

    for k0 in range(0, max_k, BLOCK_K):
        k_offs = k0 + tl.arange(0, BLOCK_K)
        in_range = k_offs < max_k
        slot = tl.load(idx_ptr + t * stride_i + k_offs, mask=in_range, other=-1)
        valid = in_range & (slot >= 0)
        if tl.max(valid.to(tl.int32), axis=0) != 0:
            kv_row_ptr = kv_u8_ptr + tl.where(valid, slot, 0).to(tl.int64) * stride_k_bytes
            s0 = tl.load((kv_row_ptr + 512).to(tl.pointer_type(tl.float32)), mask=valid, other=0.0)
            s1 = tl.load((kv_row_ptr + 516).to(tl.pointer_type(tl.float32)), mask=valid, other=0.0)
            s2 = tl.load((kv_row_ptr + 520).to(tl.pointer_type(tl.float32)), mask=valid, other=0.0)
            s3 = tl.load((kv_row_ptr + 524).to(tl.pointer_type(tl.float32)), mask=valid, other=0.0)

            b0 = tl.load(kv_row_ptr[:, None] + g[None, :], mask=valid[:, None], other=0)
            b1 = tl.load(kv_row_ptr[:, None] + (_G + g)[None, :], mask=valid[:, None], other=0)
            b2 = tl.load(kv_row_ptr[:, None] + (2 * _G + g)[None, :], mask=valid[:, None], other=0)
            b3 = tl.load(kv_row_ptr[:, None] + (3 * _G + g)[None, :], mask=valid[:, None], other=0)
            kv0 = (tl.load(lut_ptr + b0.to(tl.int32)) * s0[:, None]).to(tl.bfloat16)
            kv1 = (tl.load(lut_ptr + b1.to(tl.int32)) * s1[:, None]).to(tl.bfloat16)
            kv2 = (tl.load(lut_ptr + b2.to(tl.int32)) * s2[:, None]).to(tl.bfloat16)
            kv3 = (tl.load(lut_ptr + b3.to(tl.int32)) * s3[:, None]).to(tl.bfloat16)
            kv_tail = tl.load(
                (kv_row_ptr + 528).to(tl.pointer_type(tl.bfloat16))[:, None] + dt[None, :],
                mask=valid[:, None],
                other=0.0,
            )

            scores = tl.dot(q0, tl.trans(kv0))
            scores += tl.dot(q1, tl.trans(kv1))
            scores += tl.dot(q2, tl.trans(kv2))
            scores += tl.dot(q3, tl.trans(kv3))
            scores += tl.dot(q_tail, tl.trans(kv_tail))
            scores = tl.where(valid[None, :], scores * qk_scale, _NEG_LARGE)

            m_ij = tl.max(scores, axis=1)
            m_new = tl.maximum(m_i, m_ij)
            has_old = m_i > -1.0e30
            has_new = m_new > -1.0e30
            safe_m_new = tl.where(has_new, m_new, 0.0)
            alpha = tl.where(has_old & has_new, tl.exp2(m_i - safe_m_new), 0.0)
            p = tl.where(valid[None, :] & has_new[:, None], tl.exp2(scores - safe_m_new[:, None]), 0.0)
            l_i = l_i * alpha + tl.sum(p, axis=1)
            p_bf16 = p.to(tl.bfloat16)
            acc0 = acc0 * alpha[:, None] + tl.dot(p_bf16, kv0)
            acc1 = acc1 * alpha[:, None] + tl.dot(p_bf16, kv1)
            acc2 = acc2 * alpha[:, None] + tl.dot(p_bf16, kv2)
            acc3 = acc3 * alpha[:, None] + tl.dot(p_bf16, kv3)
            m_i = m_new

    if HAS_SINK:
        sink_log2 = tl.load(sink_ptr + h_offs, mask=h_mask, other=_NEG_LARGE).to(tl.float32) * _LOG2E_C
        m_final = tl.maximum(m_i, sink_log2)
        has_fin = m_final > -1.0e30
        safe_mf = tl.where(has_fin, m_final, 0.0)
        alpha_f = tl.where((m_i > -1.0e30) & has_fin, tl.exp2(m_i - safe_mf), 0.0)
        sink_w = tl.where((sink_log2 > -1.0e30) & has_fin, tl.exp2(sink_log2 - safe_mf), 0.0)
        denom = l_i * alpha_f + sink_w
        inv = tl.where(denom > 0.0, alpha_f / tl.where(denom > 0.0, denom, 1.0), 0.0)
    else:
        inv = tl.where(l_i > 0.0, 1.0 / tl.where(l_i > 0.0, l_i, 1.0), 0.0)

    out_row = out_ptr + t * stride_ot + h_offs[:, None] * stride_oh
    tl.store(out_row + g[None, :], (acc0 * inv[:, None]).to(tl.bfloat16), mask=h_mask[:, None])
    tl.store(out_row + (_G + g)[None, :], (acc1 * inv[:, None]).to(tl.bfloat16), mask=h_mask[:, None])
    tl.store(out_row + (2 * _G + g)[None, :], (acc2 * inv[:, None]).to(tl.bfloat16), mask=h_mask[:, None])
    tl.store(out_row + (3 * _G + g)[None, :], (acc3 * inv[:, None]).to(tl.bfloat16), mask=h_mask[:, None])


def can_use_hy4_sparse_mla_prefill(
    q_nope: torch.Tensor,
    q_rope: Optional[torch.Tensor],
    kv_cache: torch.Tensor,
    page_table_1: torch.Tensor,
    v_head_dim: int = 512,
) -> bool:
    if q_rope is None:
        return False
    rows, num_heads, d_v = q_nope.shape
    if rows == 0 or num_heads > 16 or d_v != 512 or v_head_dim != 512 or q_rope.shape[-1] != 64:
        return False
    if q_nope.dtype != torch.bfloat16 or q_rope.dtype != torch.bfloat16:
        return False
    kv_ok = (kv_cache.dtype == torch.bfloat16 and kv_cache.stride(-1) == 1) or _is_packed_fp8_kv(kv_cache)
    if not kv_ok:
        return False
    return (
        q_nope.stride(-1) == 1
        and q_rope.stride(-1) == 1
        and page_table_1.dtype == torch.int32
        and page_table_1.stride(-1) == 1
        and page_table_1.shape[-1] > 0
    )


def forward_hy4_sparse_mla_prefill(
    q_nope: torch.Tensor,
    q_rope: torch.Tensor,
    kv_cache: torch.Tensor,
    page_table_1: torch.Tensor,
    sm_scale: float,
    v_head_dim: int = 512,
    attn_sink: Optional[torch.Tensor] = None,
    topk_length: Optional[torch.Tensor] = None,
) -> torch.Tensor:
    rows, num_heads, _ = q_nope.shape
    topk = page_table_1.shape[-1]
    if rows <= 64 and topk <= 2560 and can_use_hy4_split_mla(q_nope, q_rope, kv_cache, page_table_1, v_head_dim):
        return forward_hy4_split_mla(
            q_nope=q_nope, q_rope=q_rope, kv_cache=kv_cache,
            page_table_1=page_table_1, sm_scale=sm_scale,
            v_head_dim=v_head_dim, attn_sink=attn_sink,
        )
    out = torch.empty((rows, num_heads, v_head_dim), dtype=torch.bfloat16, device=q_nope.device)
    has_tl = topk_length is not None and topk_length.shape[0] == rows
    tl_arg = topk_length if has_tl else page_table_1
    has_sink = attn_sink is not None
    sink_arg = attn_sink if has_sink else out
    if _is_packed_fp8_kv(kv_cache):
        kv_u8 = kv_cache.view(torch.uint8).reshape(-1, 656)
        fp8_lut = _SPLIT_WS.get_fp8_lut(q_nope.device)
        _hy4_prefill_sparse_mla_fp8_kernel[(rows,)](
            q_nope, q_nope.stride(0), q_nope.stride(1),
            q_rope, q_rope.stride(0), q_rope.stride(1),
            kv_u8, kv_u8.stride(0),
            page_table_1, page_table_1.stride(0),
            fp8_lut, tl_arg, sink_arg,
            out, out.stride(0), out.stride(1),
            float(sm_scale) * _LOG2E,
            topk,
            H=num_heads, D_V=512, D_TAIL=64,
            BLOCK_H=16, BLOCK_K=32,
            HAS_TOPK_LEN=has_tl, HAS_SINK=has_sink,
            num_warps=4, num_stages=2,
        )
    else:
        kv_2d = kv_cache.reshape(-1, kv_cache.shape[-1])
        _hy4_prefill_sparse_mla_bf16_kernel[(rows,)](
            q_nope, q_nope.stride(0), q_nope.stride(1),
            q_rope, q_rope.stride(0), q_rope.stride(1),
            kv_2d, kv_2d.stride(0),
            page_table_1, page_table_1.stride(0),
            tl_arg, sink_arg,
            out, out.stride(0), out.stride(1),
            float(sm_scale) * _LOG2E,
            topk,
            H=num_heads, D_V=512, D_TAIL=64,
            BLOCK_H=16, BLOCK_K=32,
            HAS_TOPK_LEN=has_tl, HAS_SINK=has_sink,
            num_warps=4, num_stages=2,
        )
    return out
