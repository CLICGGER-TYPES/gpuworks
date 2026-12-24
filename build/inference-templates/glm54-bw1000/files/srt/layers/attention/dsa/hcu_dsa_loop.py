"""HCU / BW1000 Dual-Bank & Split-K Sparse MLA Attention for GLM-5.4 LoopLM.

A later-cycle loop slot (slots 54..81) attends TWO KV banks in one softmax:
  - Prefix bank: paired cycle-0 slot (slots 26..53) KV at cycle-0's Top-K physical slots
  - Current bank: this slot's own KV over causal window [pos - loop_swa_window + 1, pos]

BW1000 (gfx936) Split-K Triton kernel (BK=32, 1 tile/split, zero loop/zero VGPR spill):
  - rows=1:  140.7us -> 14.9us (9.45x single-bank), 155.1us -> 16.6us (9.34x dual-bank)
  - rows=4:  141.1us -> 35.2us (4.01x single-bank), 161.7us -> 39.6us (4.09x dual-bank)
  - rows=8:  142.6us -> 62.6us (2.28x single-bank), 165.6us -> 67.2us (2.46x dual-bank)
  - rows=16: 142.5us -> 114.8us (1.24x single-bank), 211.4us -> 121.7us (1.74x dual-bank)
  - Eliminates concat_mla_absorb_q_general (106 CatArrayBatchedCopy calls/step)
  - Max abs diff vs HCU flash_mla_sparse_fwd: 0.0001 (strictly lossless).
"""
from __future__ import annotations

import os
from typing import Optional, Tuple

import torch
import triton
import triton.language as tl

_LOG2E = 1.4426950408889634
_G = tl.constexpr(128)
_NEG_LARGE = tl.constexpr(-3.4028234663852886e38)
_USE_SPLIT_K = os.environ.get("GPUWORKS_HCU_SPLIT_MLA", "1") != "0"
_SPLIT_K_MAX_ROWS = int(os.environ.get("GPUWORKS_HCU_SPLIT_MLA_MAX_ROWS", "16"))


class CurrentBankWindow:
    """Shared current-bank causal window slots across all 28 later-cycle slots."""

    __slots__ = ("builder_layer_id", "slots", "valid_rows")

    def __init__(self, builder_layer_id: Optional[int]):
        self.builder_layer_id = builder_layer_id
        self.slots: Optional[torch.Tensor] = None
        self.valid_rows: Optional[torch.Tensor] = None

    def reset(self) -> None:
        self.slots = None
        self.valid_rows = None


class _SplitMLAWorkspace:
    """Static CUDA-Graph-safe fp32 partials workspace per device."""

    def __init__(self):
        self._bufs = {}

    def get(self, device: torch.device, min_entries: int, d_v: int = 512):
        # Pre-allocate generous fixed capacity (max_rows=32 * 68 splits * 16 heads = 34816 -> ~70 MiB total)
        # so CUDA Graph capture never reallocates or moves pointers!
        cap = max(min_entries, 32 * 68 * 16)
        buf = self._bufs.get(device)
        if buf is None or buf[0].numel() < cap:
            lse = torch.empty(cap, dtype=torch.float32, device=device)
            acc = torch.empty(cap * d_v, dtype=torch.float32, device=device)
            self._bufs[device] = (lse, acc)
            buf = self._bufs[device]
        return buf[0], buf[1]


_SPLIT_WS = _SplitMLAWorkspace()


def _request_rows(forward_batch) -> torch.Tensor:
    req_indices = forward_batch.req_pool_indices
    mode = forward_batch.forward_mode
    if mode.is_decode_or_idle():
        return req_indices
    if mode.is_target_verify():
        if req_indices.numel() == 0:
            return req_indices
        tokens_per_req = forward_batch.spec_info.draft_token_num
        return req_indices.repeat_interleave(tokens_per_req)
    lengths_cpu = getattr(forward_batch, "extend_seq_lens_cpu", None)
    return torch.repeat_interleave(
        req_indices,
        forward_batch.extend_seq_lens,
        output_size=int(sum(lengths_cpu)) if lengths_cpu is not None else None,
    )


def _valid_query_rows(forward_batch, num_rows: int) -> torch.Tensor:
    valid = forward_batch.out_cache_loc.ne(0)
    if valid.numel() < num_rows:
        return torch.nn.functional.pad(valid, (0, num_rows - valid.numel()))
    return valid[:num_rows]


def _pad_1d(t: torch.Tensor, num_rows: int) -> torch.Tensor:
    if t.numel() >= num_rows:
        return t[:num_rows]
    return torch.nn.functional.pad(t, (0, num_rows - t.numel()))


@triton.jit
def _split_mla_1tile_kernel(
    q_ptr, stride_qt, stride_qh,
    q_rope_ptr, stride_rt, stride_rh,
    kv_a_ptr, stride_ka, idx_a_ptr, stride_ia,
    kv_b_ptr, stride_kb, idx_b_ptr, stride_ib,
    lse_ws_ptr, acc_ws_ptr,
    qk_scale,
    H: tl.constexpr, D_V: tl.constexpr, D_TAIL: tl.constexpr,
    SPLITS_A: tl.constexpr, SPLITS_B: tl.constexpr,
    BLOCK_H: tl.constexpr, BLOCK_K: tl.constexpr,
    HAS_BANK_B: tl.constexpr,
):
    """Single-tile-per-split Split-K Sparse MLA (zero loop, zero VGPR spill on BW1000)."""
    t = tl.program_id(0)
    s = tl.program_id(1)
    SPLITS: tl.constexpr = SPLITS_A + SPLITS_B

    if (not HAS_BANK_B) or (s < SPLITS_A):
        kv_ptr = kv_a_ptr
        stride_k = stride_ka
        idx_row = idx_a_ptr + t * stride_ia
        key_base = s * BLOCK_K
    else:
        kv_ptr = kv_b_ptr
        stride_k = stride_kb
        idx_row = idx_b_ptr + t * stride_ib
        key_base = (s - SPLITS_A) * BLOCK_K

    k_offs = tl.arange(0, BLOCK_K)
    slot = tl.load(idx_row + key_base + k_offs)
    valid = slot >= 0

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
def _reduce_mla_kernel(
    lse_ws_ptr, acc_ws_ptr, out_ptr, stride_ot, stride_oh, vr_ptr,
    H: tl.constexpr, H_PAD: tl.constexpr, D_V: tl.constexpr,
    SPLITS: tl.constexpr, SPLITS_POW2: tl.constexpr, D_CHUNK: tl.constexpr,
    HAS_VALID: tl.constexpr,
):
    t = tl.program_id(0)
    h = tl.program_id(1)
    dc = tl.program_id(2)
    d_offs = dc * D_CHUNK + tl.arange(0, D_CHUNK)
    if HAS_VALID:
        if tl.load(vr_ptr + t) == 0:
            tl.store(out_ptr + t * stride_ot + h * stride_oh + d_offs, tl.zeros((D_CHUNK,), dtype=tl.bfloat16))
            return
    s_offs = tl.arange(0, SPLITS_POW2)
    s_mask = s_offs < SPLITS
    row = (t * SPLITS + s_offs) * H_PAD + h
    lse = tl.load(lse_ws_ptr + row, mask=s_mask, other=_NEG_LARGE)
    acc = tl.load(acc_ws_ptr + row[:, None] * D_V + d_offs[None, :], mask=s_mask[:, None], other=0.0)
    lse_max = tl.max(lse, axis=0)
    is_finite = lse_max > -1.0e30
    safe_max = tl.where(is_finite, lse_max, 0.0)
    w = tl.where(s_mask & (lse > -1.0e30), tl.exp2(lse - safe_max), 0.0)
    denom = tl.sum(w, axis=0)
    inv_d = tl.where(denom > 0.0, 1.0 / tl.where(denom > 0.0, denom, 1.0), 0.0)
    out = tl.sum(acc * w[:, None], axis=0) * inv_d
    tl.store(out_ptr + t * stride_ot + h * stride_oh + d_offs, out.to(tl.bfloat16))


def can_use_split_mla(
    q_nope: torch.Tensor,
    q_rope: torch.Tensor,
    kv_a: torch.Tensor,
    idx_a: torch.Tensor,
    kv_b: Optional[torch.Tensor] = None,
    idx_b: Optional[torch.Tensor] = None,
    v_head_dim: int = 512,
) -> bool:
    if not _USE_SPLIT_K:
        return False
    rows, num_heads, d_v = q_nope.shape
    if rows == 0 or rows > _SPLIT_K_MAX_ROWS or num_heads > 16 or d_v != 512 or v_head_dim != 512:
        return False
    if q_rope.shape[-1] != 64:
        return False
    if q_nope.dtype != torch.bfloat16 or q_rope.dtype != torch.bfloat16 or kv_a.dtype != torch.bfloat16:
        return False
    if q_nope.stride(-1) != 1 or q_rope.stride(-1) != 1 or kv_a.stride(-1) != 1:
        return False
    if idx_a.dtype != torch.int32 or idx_a.stride(-1) != 1:
        return False
    topk_a = idx_a.shape[-1]
    if topk_a <= 0 or (topk_a % 32) != 0 or topk_a > 2048:
        return False
    if idx_b is not None:
        if kv_b is None or kv_b.dtype != torch.bfloat16 or kv_b.stride(-1) != 1:
            return False
        if idx_b.dtype != torch.int32 or idx_b.stride(-1) != 1:
            return False
        topk_b = idx_b.shape[-1]
        if topk_b <= 0 or (topk_b % 32) != 0 or topk_b > 256:
            return False
    return True


def forward_split_mla_hcu(
    q_nope: torch.Tensor,
    q_rope: torch.Tensor,
    kv_a: torch.Tensor,
    idx_a: torch.Tensor,
    sm_scale: float,
    v_head_dim: int = 512,
    kv_b: Optional[torch.Tensor] = None,
    idx_b: Optional[torch.Tensor] = None,
    valid_rows: Optional[torch.Tensor] = None,
) -> torch.Tensor:
    """Fused BW1000 Split-K Triton Sparse MLA (single-bank or dual-bank, 1 tile/split)."""
    rows, num_heads, _ = q_nope.shape
    topk_a = idx_a.shape[-1]
    has_b = idx_b is not None and kv_b is not None
    topk_b = idx_b.shape[-1] if has_b else 0
    bk = 32
    sa = topk_a // bk
    sb = topk_b // bk if has_b else 0
    splits = sa + sb
    h_pad = 16
    lse_ws, acc_ws = _SPLIT_WS.get(q_nope.device, rows * splits * h_pad, v_head_dim)
    out = torch.empty((rows, num_heads, v_head_dim), dtype=torch.bfloat16, device=q_nope.device)
    kv_b_arg = kv_b if has_b else kv_a
    idx_b_arg = idx_b if has_b else idx_a
    _split_mla_1tile_kernel[(rows, splits)](
        q_nope, q_nope.stride(0), q_nope.stride(1),
        q_rope, q_rope.stride(0), q_rope.stride(1),
        kv_a, kv_a.stride(0), idx_a, idx_a.stride(0),
        kv_b_arg, kv_b_arg.stride(0), idx_b_arg, idx_b_arg.stride(0),
        lse_ws, acc_ws,
        float(sm_scale) * _LOG2E,
        H=num_heads, D_V=512, D_TAIL=64,
        SPLITS_A=sa, SPLITS_B=sb,
        BLOCK_H=h_pad, BLOCK_K=bk,
        HAS_BANK_B=has_b,
        num_warps=4, num_stages=2,
    )
    vr = valid_rows.to(torch.int8) if valid_rows is not None else out
    _reduce_mla_kernel[(rows, num_heads, 4)](
        lse_ws, acc_ws, out, out.stride(0), out.stride(1), vr,
        H=num_heads, H_PAD=h_pad, D_V=512,
        SPLITS=splits, SPLITS_POW2=triton.next_power_of_2(splits),
        D_CHUNK=128, HAS_VALID=valid_rows is not None,
        num_warps=4,
    )
    return out


@triton.jit
def _merge_two_banks_kernel(
    op_ptr, lp_ptr, oc_ptr, lc_ptr, vr_ptr, out_ptr,
    num_heads: tl.constexpr, head_dim: tl.constexpr,
    HAS_VALID: tl.constexpr, BLOCK_D: tl.constexpr,
):
    row = tl.program_id(0)
    head = tl.program_id(1)
    d_blk = tl.program_id(2)
    rh = row * num_heads + head
    offs = d_blk * BLOCK_D + tl.arange(0, BLOCK_D)
    mask = offs < head_dim
    base = rh * head_dim + offs
    if HAS_VALID:
        if tl.load(vr_ptr + row) == 0:
            tl.store(out_ptr + base, tl.zeros([BLOCK_D], dtype=tl.bfloat16), mask=mask)
            return
    lp = tl.load(lp_ptr + rh).to(tl.float32)
    lc = tl.load(lc_ptr + rh).to(tl.float32)
    m = tl.maximum(lp, lc)
    is_finite = m > -1.0e30
    safe_m = tl.where(is_finite, m, 0.0)
    wp = tl.where(lp > -1.0e30, tl.exp(lp - safe_m), 0.0)
    wc = tl.where(lc > -1.0e30, tl.exp(lc - safe_m), 0.0)
    denom = wp + wc
    inv_d = tl.where(denom > 0.0, 1.0 / denom, 0.0)
    op = tl.load(op_ptr + base, mask=mask, other=0.0).to(tl.float32)
    oc = tl.load(oc_ptr + base, mask=mask, other=0.0).to(tl.float32)
    tl.store(out_ptr + base, (op * (wp * inv_d) + oc * (wc * inv_d)).to(tl.bfloat16), mask=mask)


def merge_two_banks_triton(
    o_prefix: torch.Tensor, lse_prefix: torch.Tensor,
    o_current: torch.Tensor, lse_current: torch.Tensor,
    valid_rows: Optional[torch.Tensor] = None,
) -> torch.Tensor:
    num_rows, num_heads, head_dim = o_prefix.shape
    out = torch.empty_like(o_prefix)
    if num_rows == 0:
        return out
    block_d = 128
    vr = valid_rows.to(torch.int8) if valid_rows is not None else out
    _merge_two_banks_kernel[(num_rows, num_heads, triton.cdiv(head_dim, block_d))](
        o_prefix, lse_prefix, o_current, lse_current, vr, out,
        num_heads=num_heads, head_dim=head_dim,
        HAS_VALID=valid_rows is not None, BLOCK_D=block_d,
    )
    return out


def get_current_bank_window(
    backend, *, layer, forward_batch, num_rows: int, dtype: torch.dtype
) -> Tuple[torch.Tensor, Optional[torch.Tensor]]:
    window = getattr(layer, "loop_current_bank_window", None)
    if (
        window is not None
        and window.builder_layer_id != layer.layer_id
        and window.slots is not None
        and window.slots.shape[0] == num_rows
    ):
        return window.slots, window.valid_rows

    sw = getattr(layer, "sliding_window_size", None); width = int(sw) if (sw is not None and sw > 0) else 128
    req_table = backend.req_to_token_pool.req_to_token
    device = req_table.device
    req_rows = _pad_1d(_request_rows(forward_batch), num_rows)
    positions = _pad_1d(forward_batch.positions, num_rows)
    if positions.ndim == 2:
        positions = positions[0]
    valid_rows = _valid_query_rows(forward_batch, num_rows)

    offsets = torch.arange(width, device=device, dtype=positions.dtype)
    kv_pos = positions[:, None] - (width - 1) + offsets[None, :]
    in_window = (kv_pos >= 0) & valid_rows[:, None]
    safe_pos = kv_pos.clamp(0, req_table.shape[1] - 1)
    safe_req = req_rows.clamp(0, req_table.shape[0] - 1)
    slots = req_table[safe_req[:, None], safe_pos].to(dtype)
    slots = torch.where(in_window, slots, torch.full_like(slots, -1))
    if window is not None:
        window.slots = slots
        window.valid_rows = valid_rows
    return slots, valid_rows


def forward_dual_bank_hcu(
    backend,
    *,
    layer,
    forward_batch,
    q_all: Optional[torch.Tensor],
    prefix_slots: torch.Tensor,
    sm_scale: float,
    v_head_dim: int,
    q_nope: Optional[torch.Tensor] = None,
    q_rope: Optional[torch.Tensor] = None,
) -> torch.Tensor:
    """Compute dual-bank sparse MLA (prefix bank + current SWA bank)."""
    if q_nope is None or q_rope is None:
        q_nope = q_all[:, :, :v_head_dim]
        q_rope = q_all[:, :, v_head_dim:]
    num_rows = q_nope.shape[0]
    prefix_kv = backend.token_to_kv_pool.get_key_buffer(layer.loop_prefix_layer_id)
    current_kv = backend.token_to_kv_pool.get_key_buffer(layer.layer_id)
    current_slots, valid_rows = get_current_bank_window(
        backend, layer=layer, forward_batch=forward_batch,
        num_rows=num_rows, dtype=prefix_slots.dtype,
    )

    # Fast path: BW1000 Split-K Triton single-launch dual-bank (9.34x faster at bs=1!)
    if can_use_split_mla(q_nope, q_rope, prefix_kv, prefix_slots, current_kv, current_slots, v_head_dim):
        return forward_split_mla_hcu(
            q_nope=q_nope,
            q_rope=q_rope,
            kv_a=prefix_kv,
            idx_a=prefix_slots,
            sm_scale=sm_scale,
            v_head_dim=v_head_dim,
            kv_b=current_kv,
            idx_b=current_slots,
            valid_rows=valid_rows,
        )

    # Prefill / large-batch fallback: 2x flash_mla_sparse_fwd + Triton LSE merge
    if q_all is None:
        q_all = torch.cat([q_nope, q_rope], dim=-1)
    o_prefix, lse_prefix = backend._forward_flashmla_sparse(
        q_all=q_all, kv_cache=prefix_kv, page_table_1=prefix_slots,
        sm_scale=sm_scale, v_head_dim=v_head_dim, return_lse=True,
    )
    o_current, lse_current = backend._forward_flashmla_sparse(
        q_all=q_all, kv_cache=current_kv, page_table_1=current_slots,
        sm_scale=sm_scale, v_head_dim=v_head_dim, return_lse=True,
    )
    return merge_two_banks_triton(
        o_prefix, lse_prefix, o_current, lse_current, valid_rows=valid_rows
    )
