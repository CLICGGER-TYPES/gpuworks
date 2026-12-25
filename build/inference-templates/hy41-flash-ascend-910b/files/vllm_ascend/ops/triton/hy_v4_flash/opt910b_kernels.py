# SPDX-License-Identifier: Apache-2.0
"""Ascend 910B2 fused Triton kernels for HY4.1-flash (exact numerical parity)."""

from __future__ import annotations

import torch
from vllm.triton_utils import tl, triton


@triton.jit
def _fused_ihc_post_kernel(
    res_ptr,
    out_ptr,
    gates_ptr,
    dst_ptr,
    D: tl.constexpr,
    BLOCK_D: tl.constexpr,
):
    pid = tl.program_id(0)
    num_d_blocks = tl.cdiv(D, BLOCK_D)
    d_blk = pid % num_d_blocks
    tc = pid // num_d_blocks
    t = tc // 4
    c = tc % 4
    offs = d_blk * BLOCK_D + tl.arange(0, BLOCK_D)
    mask = offs < D
    g = tl.load(gates_ptr + t * 4 + c)
    h = tl.load(out_ptr + t * D + offs, mask=mask, other=0.0).to(tl.float32)
    r = tl.load(res_ptr + tc * D + offs, mask=mask, other=0.0).to(tl.float32)
    tl.store(dst_ptr + tc * D + offs, (r + g * h).to(tl.bfloat16), mask=mask)


def fused_ihc_post_910b(
    residual: torch.Tensor,
    output_with_bias: torch.Tensor,
    post_gates: torch.Tensor,
) -> torch.Tensor:
    B, C, D = residual.shape
    dst = torch.empty_like(residual)
    block_d = 1024
    grid = (B * C * triton.cdiv(D, block_d),)
    _fused_ihc_post_kernel[grid](residual, output_with_bias, post_gates, dst, D=D, BLOCK_D=block_d)
    return dst


@triton.jit
def _fused_ihc_pre_reduce_kernel(
    x_ptr,
    mixes_ptr,
    scale_ptr,
    bias_ptr,
    y_ptr,
    post_ptr,
    eps: tl.constexpr,
    hc_eps: tl.constexpr,
    magnitude: tl.constexpr,
    D: tl.constexpr,
    BLOCK_D: tl.constexpr,
):
    t = tl.program_id(0)
    acc_sq = tl.zeros([BLOCK_D], dtype=tl.float32)
    base_x = t * 4 * D
    for idx in range(0, 4 * D, BLOCK_D):
        offs = idx + tl.arange(0, BLOCK_D)
        v = tl.load(x_ptr + base_x + offs).to(tl.float32)
        acc_sq += v * v
    mean_sq = tl.sum(acc_sq, axis=0) / (4.0 * D)
    rsqrt = tl.math.rsqrt(mean_sq + eps)

    s0 = tl.load(scale_ptr + 0)
    s1 = tl.load(scale_ptr + 1)
    c_idx = tl.arange(0, 4)
    m_post = tl.load(mixes_ptr + t * 8 + 4 + c_idx).to(tl.float32) * rsqrt
    b_post = tl.load(bias_ptr + 4 + c_idx)
    post_g = magnitude * tl.sigmoid(m_post * s1 + b_post) + hc_eps
    tl.store(post_ptr + t * 4 + c_idx, post_g)

    g0 = tl.sigmoid(tl.load(mixes_ptr + t * 8 + 0).to(tl.float32) * rsqrt * s0 + tl.load(bias_ptr + 0)) + hc_eps
    g1 = tl.sigmoid(tl.load(mixes_ptr + t * 8 + 1).to(tl.float32) * rsqrt * s0 + tl.load(bias_ptr + 1)) + hc_eps
    g2 = tl.sigmoid(tl.load(mixes_ptr + t * 8 + 2).to(tl.float32) * rsqrt * s0 + tl.load(bias_ptr + 2)) + hc_eps
    g3 = tl.sigmoid(tl.load(mixes_ptr + t * 8 + 3).to(tl.float32) * rsqrt * s0 + tl.load(bias_ptr + 3)) + hc_eps

    for d0 in range(0, D, BLOCK_D):
        offs = d0 + tl.arange(0, BLOCK_D)
        x0 = tl.load(x_ptr + base_x + 0 * D + offs).to(tl.float32)
        x1 = tl.load(x_ptr + base_x + 1 * D + offs).to(tl.float32)
        x2 = tl.load(x_ptr + base_x + 2 * D + offs).to(tl.float32)
        x3 = tl.load(x_ptr + base_x + 3 * D + offs).to(tl.float32)
        y = (g0 * x0 + g1 * x1 + g2 * x2 + g3 * x3).to(tl.bfloat16)
        tl.store(y_ptr + t * D + offs, y)


def fused_ihc_pre_910b(
    x: torch.Tensor,
    hc_fn,
    scale: torch.Tensor,
    bias: torch.Tensor,
    magnitude: float,
    eps: float,
    hc_eps: float,
) -> tuple[torch.Tensor, torch.Tensor]:
    B, C, D = x.shape
    mixes = hc_fn(x.flatten(1).float())[0]
    y = torch.empty((B, D), dtype=x.dtype, device=x.device)
    post = torch.empty((B, C), dtype=torch.float32, device=x.device)
    _fused_ihc_pre_reduce_kernel[(B,)](
        x,
        mixes,
        scale,
        bias,
        y,
        post,
        eps=eps,
        hc_eps=hc_eps,
        magnitude=magnitude,
        D=D,
        BLOCK_D=1024,
    )
    return y, post


@triton.jit
def _gather_kv_576_kernel(
    cache_ptr,
    table_ptr,
    sel_ptr,
    out_ptr,
    cache_rows,
    max_blocks,
    cache_row_stride: tl.constexpr,
    table_stride: tl.constexpr,
    block_size: tl.constexpr,
    num_queries: tl.constexpr,
    K: tl.constexpr,
    ROWS_PER_PROG: tl.constexpr,
):
    pid = tl.program_id(0)
    base_idx = pid * ROWS_PER_PROG
    c0 = tl.arange(0, 512)
    c1 = tl.arange(0, 64)
    z0 = tl.zeros([512], dtype=tl.bfloat16)
    z1 = tl.zeros([64], dtype=tl.bfloat16)
    for r in range(ROWS_PER_PROG):
        idx = base_idx + r
        pos = tl.load(sel_ptr + idx).to(tl.int64)
        out_base = out_ptr + idx * 576
        blk = pos // block_size
        if (pos < 0) | (blk >= max_blocks):
            tl.store(out_base + c0, z0)
            tl.store(out_base + 512 + c1, z1)
        else:
            tok = idx // K
            req = tok // num_queries
            off = pos % block_size
            phys_blk = tl.load(table_ptr + req * table_stride + blk).to(tl.int64)
            slot = phys_blk * block_size + off
            if (phys_blk < 0) | (slot >= cache_rows):
                tl.store(out_base + c0, z0)
                tl.store(out_base + 512 + c1, z1)
            else:
                src_base = cache_ptr + slot * cache_row_stride
                v0 = tl.load(src_base + c0)
                v1 = tl.load(src_base + 512 + c1)
                tl.store(out_base + c0, v0)
                tl.store(out_base + 512 + c1, v1)


def gather_kv_576_from_pages(
    cache: torch.Tensor,
    block_table: torch.Tensor,
    block_size: int,
    selected: torch.Tensor,
    num_queries: int = 1,
) -> torch.Tensor:
    num_tokens, K = selected.shape
    total_rows = num_tokens * K
    out = torch.empty((num_tokens, K, 576), dtype=cache.dtype, device=cache.device)
    rows_per_prog = max(1, min(32, total_rows // 48))
    rpp = 1
    while rpp * 2 <= rows_per_prog and total_rows % (rpp * 2) == 0:
        rpp *= 2
    grid = (total_rows // rpp,)
    _gather_kv_576_kernel[grid](
        cache,
        block_table,
        selected.contiguous(),
        out,
        cache.shape[0],
        block_table.shape[1],
        cache_row_stride=cache.stride(0),
        table_stride=block_table.stride(0),
        block_size=block_size,
        num_queries=num_queries,
        K=K,
        ROWS_PER_PROG=rpp,
    )
    return out


@triton.jit
def _mask_groups_f32_kernel(
    groups_ptr,
    visible_ptr,
    out_ptr,
    sentinel: tl.constexpr,
    BUDGET: tl.constexpr,
    RATIO: tl.constexpr,
    PADDED: tl.constexpr,
):
    row = tl.program_id(0)
    pos = tl.load(visible_ptr + row).to(tl.int32)
    cutoff = pos // RATIO
    col = tl.arange(0, PADDED)
    live = col < BUDGET
    g = tl.load(groups_ptr + row * BUDGET + col, mask=live, other=sentinel).to(tl.int32)
    valid = (g >= 0) & (g < cutoff)
    masked = tl.where(valid, g, sentinel).to(tl.float32)
    tl.store(out_ptr + row * BUDGET + col, masked, mask=live)


@triton.jit
def _expand_sorted_groups_vec_kernel(
    ordered_ptr,
    visible_ptr,
    out_ptr,
    sentinel: tl.constexpr,
    BUDGET: tl.constexpr,
    RATIO: tl.constexpr,
    PADDED: tl.constexpr,
):
    # 1 program per row: contiguous load of 512 groups, broadcast + [0,1,2,3], contiguous store of 2048 int64
    row = tl.program_id(0)
    pos = tl.load(visible_ptr + row).to(tl.int32)
    cutoff = pos // RATIO
    width = (BUDGET + 1) * RATIO
    g_idx = tl.arange(0, PADDED)
    g_live = g_idx < BUDGET
    g_f = tl.load(ordered_ptr + row * BUDGET + g_idx, mask=g_live, other=sentinel)
    g = g_f.to(tl.int32)
    # Build [PADDED, RATIO] = [512, 4]
    lanes = tl.arange(0, RATIO)
    # For slot 511 (g_idx == BUDGET), tail = cutoff * 4 + lanes
    base_g = tl.where(g_live, g, cutoff)
    vals = base_g[:, None] * RATIO + lanes[None, :]
    valid_hist = (g[:, None] >= 0) & (g[:, None] < cutoff)
    valid_tail = vals <= pos
    sparse_vals = tl.where(g_live[:, None], tl.where(valid_hist, vals, -1), tl.where(valid_tail, vals, -1))
    # Dense fallback when cutoff <= BUDGET
    col_2d = g_idx[:, None] * RATIO + lanes[None, :]
    dense_vals = tl.where(col_2d <= pos, col_2d, -1)
    res_2d = tl.where(cutoff > BUDGET, sparse_vals, dense_vals).to(tl.int64)
    out_2d = out_ptr + row * width + col_2d
    tl.store(out_2d, res_2d)


@triton.jit
def _expand_sorted_int32_tiled_kernel(
    ordered_ptr,
    visible_ptr,
    out_ptr,
    sentinel: tl.constexpr,
    BUDGET: tl.constexpr,
    RATIO: tl.constexpr,
    G_TILE: tl.constexpr,
    TILES_PER_ROW: tl.constexpr,
):
    pid = tl.program_id(0)
    row = pid // TILES_PER_ROW
    tile = pid % TILES_PER_ROW
    pos = tl.load(visible_ptr + row).to(tl.int32)
    cutoff = pos // RATIO
    width = (BUDGET + 1) * RATIO
    g_idx = tile * G_TILE + tl.arange(0, G_TILE)
    g_live = g_idx < BUDGET
    g = tl.load(ordered_ptr + row * BUDGET + g_idx, mask=g_live, other=sentinel).to(tl.int32)
    base_g = tl.where(g_live, g, cutoff)
    valid_hist = (g >= 0) & (g < cutoff)
    lanes = tl.arange(0, 4)
    vals = base_g[:, None] * 4 + lanes[None, :]
    col = g_idx[:, None] * 4 + lanes[None, :]
    sparse_v = tl.where(g_live[:, None], tl.where(valid_hist[:, None], vals, -1), tl.where(vals <= pos, vals, -1))
    dense_v = tl.where(col <= pos, col, -1)
    res = tl.where(cutoff > BUDGET, sparse_v, dense_v)
    tl.store(out_ptr + row * width + col, res)


def expand_sorted_groups_910b(
    groups: torch.Tensor,
    visible: torch.Tensor,
    max_groups: int,
    ratio: int = 4,
    budget: int = 511,
) -> torch.Tensor:
    rows = visible.numel()
    g_flat = groups.reshape(rows, budget).contiguous()
    v_flat = visible.reshape(rows).contiguous()
    masked_f32 = torch.empty((rows, budget), dtype=torch.float32, device=groups.device)
    _mask_groups_f32_kernel[(rows,)](
        g_flat, v_flat, masked_f32, sentinel=max_groups, BUDGET=budget, RATIO=ratio, PADDED=512
    )
    ordered = masked_f32.sort(dim=-1).values
    out = torch.empty((*visible.shape, (budget + 1) * ratio), dtype=torch.int32, device=groups.device)
    g_tile = 64 if rows < 32 else 512
    tiles_per_row = 512 // g_tile
    _expand_sorted_int32_tiled_kernel[(rows * tiles_per_row,)](
        ordered, v_flat, out, sentinel=max_groups, BUDGET=budget, RATIO=ratio, G_TILE=g_tile, TILES_PER_ROW=tiles_per_row
    )
    return out


@triton.jit
def _fused_mla_softmax_sink_kernel(
    scores_ptr,
    sel_ptr,
    sink_ptr,
    out_ptr,
    scale,
    H: tl.constexpr,
    K: tl.constexpr,
):
    pid = tl.program_id(0)
    n = pid // H
    h = pid % H
    offs = tl.arange(0, K)
    sel = tl.load(sel_ptr + n * K + offs)
    s = tl.load(scores_ptr + pid * K + offs).to(tl.float32) * scale
    s = tl.where(sel < 0, -float("inf"), s)
    sink_val = tl.load(sink_ptr + h).to(tl.float32)
    row_max = tl.maximum(tl.max(s, axis=0), sink_val)
    ex = tl.exp(s - row_max)
    ex_sink = tl.exp(sink_val - row_max)
    denom = tl.sum(ex, axis=0) + ex_sink
    probs = (ex / denom).to(tl.bfloat16)
    tl.store(out_ptr + pid * K + offs, probs)


@triton.jit
def _fused_mla_softmax_sink_var_kernel(
    scores_ptr,
    sel_ptr,
    sink_ptr,
    out_ptr,
    scale,
    K,
    H: tl.constexpr,
    BLOCK_K: tl.constexpr,
):
    pid = tl.program_id(0)
    n = pid // H
    h = pid % H
    sink_val = tl.load(sink_ptr + h).to(tl.float32)
    row_max = sink_val
    # Pass 1: find global row max across tiles
    for start in range(0, K, BLOCK_K):
        offs = start + tl.arange(0, BLOCK_K)
        mask = offs < K
        sel = tl.load(sel_ptr + n * K + offs, mask=mask, other=-1)
        s = tl.load(scores_ptr + pid * K + offs, mask=mask, other=0.0).to(tl.float32) * scale
        s = tl.where(mask & (sel >= 0), s, -float("inf"))
        row_max = tl.maximum(row_max, tl.max(s, axis=0))
    # Pass 2: accumulate sum of exp(s - row_max)
    denom = tl.exp(sink_val - row_max)
    for start in range(0, K, BLOCK_K):
        offs = start + tl.arange(0, BLOCK_K)
        mask = offs < K
        sel = tl.load(sel_ptr + n * K + offs, mask=mask, other=-1)
        s = tl.load(scores_ptr + pid * K + offs, mask=mask, other=0.0).to(tl.float32) * scale
        s = tl.where(mask & (sel >= 0), s, -float("inf"))
        denom += tl.sum(tl.exp(s - row_max), axis=0)
    inv_denom = 1.0 / denom
    # Pass 3: write normalized BF16 probabilities
    for start in range(0, K, BLOCK_K):
        offs = start + tl.arange(0, BLOCK_K)
        mask = offs < K
        sel = tl.load(sel_ptr + n * K + offs, mask=mask, other=-1)
        s = tl.load(scores_ptr + pid * K + offs, mask=mask, other=0.0).to(tl.float32) * scale
        s = tl.where(mask & (sel >= 0), s, -float("inf"))
        probs = (tl.exp(s - row_max) * inv_denom).to(tl.bfloat16)
        tl.store(out_ptr + pid * K + offs, probs, mask=mask)


def fused_mla_softmax_sink_910b(
    scores_bf16: torch.Tensor,
    selected: torch.Tensor,
    sink: torch.Tensor,
    scale: float,
) -> torch.Tensor:
    N, H, K = scores_bf16.shape
    out = torch.empty_like(scores_bf16)
    s_c = scores_bf16.contiguous()
    sel_c = selected.contiguous()
    sink_c = sink.contiguous()
    if K in (512, 1024, 2048):
        _fused_mla_softmax_sink_kernel[(N * H,)](s_c, sel_c, sink_c, out, scale, H=H, K=K)
    else:
        _fused_mla_softmax_sink_var_kernel[(N * H,)](s_c, sel_c, sink_c, out, scale, K, H=H, BLOCK_K=1024)
    return out


@triton.jit
def _write_kv_swa_kernel(
    kv_c_ptr,
    k_pe_ptr,
    cache_ptr,
    slots_ptr,
    cache_stride: tl.constexpr,
):
    t = tl.program_id(0)
    slot = tl.load(slots_ptr + t).to(tl.int64)
    if slot >= 0:
        c0 = tl.arange(0, 512)
        c1 = tl.arange(0, 64)
        dst = cache_ptr + slot * cache_stride
        tl.store(dst + c0, tl.load(kv_c_ptr + t * 512 + c0))
        tl.store(dst + 512 + c1, tl.load(k_pe_ptr + t * 64 + c1))


@triton.jit
def _write_kv_sparse_kernel(
    kv_c_ptr,
    k_pe_ptr,
    k_idx_ptr,
    pos_ptr,
    cache_ptr,
    slots_ptr,
    cache_stride: tl.constexpr,
    pos_cols: tl.constexpr,
):
    t = tl.program_id(0)
    slot = tl.load(slots_ptr + t).to(tl.int64)
    if slot >= 0:
        c0 = tl.arange(0, 512)
        c1 = tl.arange(0, 64)
        c2 = tl.arange(0, 128)
        c3 = tl.arange(0, 16)
        c4 = tl.arange(0, 32)
        dst = cache_ptr + slot * cache_stride
        tl.store(dst + c0, tl.load(kv_c_ptr + t * 512 + c0))
        tl.store(dst + 512 + c1, tl.load(k_pe_ptr + t * 64 + c1))
        tl.store(dst + 576 + c2, tl.load(k_idx_ptr + t * 128 + c2))
        m3 = c3 < pos_cols
        tl.store(dst + 704 + c3, tl.load(pos_ptr + t * pos_cols + c3, mask=m3, other=0), mask=m3)
        rem = cache_stride - (704 + pos_cols)
        if rem > 0:
            m4 = c4 < rem
            tl.store(dst + 704 + pos_cols + c4, tl.zeros([32], dtype=tl.bfloat16), mask=m4)


def write_kv_910b(
    cache: torch.Tensor,
    slots: torch.Tensor,
    kv_c: torch.Tensor,
    k_pe: torch.Tensor,
    keys: torch.Tensor | None = None,
    positions: torch.Tensor | None = None,
) -> None:
    N = kv_c.shape[0]
    if N == 0:
        return
    kv_c = kv_c.contiguous()
    k_pe = k_pe.contiguous()
    slots = slots.contiguous()
    if keys is None:
        _write_kv_swa_kernel[(N,)](kv_c, k_pe, cache, slots, cache_stride=cache.stride(0))
    else:
        assert positions is not None
        pos = positions[..., :N]
        coords = pos[:, None].expand(-1, 3) if pos.ndim == 1 else pos.T
        coords_bf16 = coords.to(torch.int64).contiguous().view(cache.dtype)
        _write_kv_sparse_kernel[(N,)](
            kv_c,
            k_pe,
            keys.contiguous().view(cache.dtype),
            coords_bf16,
            cache,
            slots,
            cache_stride=cache.stride(0),
            pos_cols=coords_bf16.shape[1],
        )


@triton.jit
def _expand_prefill_sorted_vec_kernel(
    ordered_ptr,
    tail_ptr,
    out_ptr,
    sentinel: tl.constexpr,
    BUDGET: tl.constexpr,
    RATIO: tl.constexpr,
    PADDED: tl.constexpr,
):
    row = tl.program_id(0)
    width = (BUDGET + 1) * RATIO
    g_idx = tl.arange(0, PADDED)
    g_live = g_idx < BUDGET
    g = tl.load(ordered_ptr + row * BUDGET + g_idx, mask=g_live, other=sentinel).to(tl.int32)
    lanes = tl.arange(0, RATIO)
    hist_2d = tl.where((g[:, None] >= 0) & (g[:, None] < sentinel), g[:, None] * RATIO + lanes[None, :], -1)
    tail_v = tl.load(tail_ptr + row * RATIO + lanes).to(tl.int32)
    res_2d = tl.where(g_live[:, None], hist_2d, tail_v[None, :]).to(tl.int32)
    col_2d = g_idx[:, None] * RATIO + lanes[None, :]
    tl.store(out_ptr + row * width + col_2d, res_2d)


def expand_sorted_group_ids_910b(
    ordered: torch.Tensor,
    sentinel: int,
    tail: torch.Tensor,
    ratio: int = 4,
    budget: int = 511,
) -> torch.Tensor:
    rows = ordered.shape[0]
    out = torch.empty((rows, (budget + 1) * ratio), dtype=torch.int32, device=ordered.device)
    _expand_prefill_sorted_vec_kernel[(rows,)](
        ordered.contiguous(),
        tail.contiguous(),
        out,
        sentinel=sentinel,
        BUDGET=budget,
        RATIO=ratio,
        PADDED=512,
    )
    return out


@triton.jit
def _fused_clamped_swiglu_quant_kernel(
    in_ptr,
    q_ptr,
    s_ptr,
    limit: tl.constexpr,
    H: tl.constexpr,
    H_PAD: tl.constexpr,
):
    row = tl.program_id(0)
    cols = tl.arange(0, H_PAD)
    mask = cols < H
    base = row * (2 * H)
    g = tl.load(in_ptr + base + cols, mask=mask, other=0.0).to(tl.float32)
    u = tl.load(in_ptr + base + H + cols, mask=mask, other=0.0).to(tl.float32)
    g = tl.minimum(g, limit)
    u = tl.maximum(tl.minimum(u, limit), -limit)
    y = (g * tl.sigmoid(g)) * u
    y = tl.where(mask, y, 0.0)
    amax = tl.max(tl.abs(y), axis=0)
    scale = tl.maximum(amax / 127.0, 1e-12)
    scaled = y / scale
    q_f = tl.where(scaled >= 0.0, tl.floor(scaled + 0.5), tl.ceil(scaled - 0.5))
    q_i8 = tl.maximum(tl.minimum(q_f, 127.0), -127.0).to(tl.int8)
    tl.store(q_ptr + row * H + cols, q_i8, mask=mask)
    tl.store(s_ptr + row, scale)


def fused_clamped_swiglu_quant_910b(hidden: torch.Tensor, limit: float) -> tuple[torch.Tensor, torch.Tensor]:
    M, two_H = hidden.shape
    H = two_H // 2
    q = torch.empty((M, H), dtype=torch.int8, device=hidden.device)
    s = torch.empty((M,), dtype=torch.float32, device=hidden.device)
    if M == 0:
        return q, s
    H_PAD = triton.next_power_of_2(H)
    _fused_clamped_swiglu_quant_kernel[(M,)](hidden.contiguous(), q, s, limit=float(limit), H=H, H_PAD=H_PAD)
    return q, s


@triton.jit
def _gather_hbm_int8_engram_kernel(
    hashes_ptr,
    w_ptr,
    s_ptr,
    out_ptr,
    hash_row_stride,
    head_start: tl.constexpr,
    local_heads: tl.constexpr,
    vocab_start: tl.constexpr,
    vocab_size: tl.constexpr,
    D: tl.constexpr,
    D_PAD: tl.constexpr,
):
    pid = tl.program_id(0)
    t = pid // local_heads
    lh = pid % local_heads
    h_idx = tl.load(hashes_ptr + t * hash_row_stride + head_start + lh).to(tl.int64)
    local = h_idx - vocab_start
    clamped = tl.maximum(tl.minimum(local, vocab_size - 1), 0)
    cols = tl.arange(0, D_PAD)
    mask = cols < D
    w_i8 = tl.load(w_ptr + clamped * D + cols, mask=mask, other=0).to(tl.float32)
    grp = cols // 16
    sc = tl.load(s_ptr + clamped * (D // 16) + grp, mask=mask, other=0.0)
    val = tl.where(h_idx < 0, 0.0, w_i8 * sc)
    tl.store(out_ptr + pid * D + cols, val, mask=mask)


def gather_hbm_int8_engram_910b(
    hashes: torch.Tensor,
    weight: torch.Tensor,
    scale: torch.Tensor,
    head_start: int,
    head_end: int,
    vocab_start: int,
    vocab_end: int,
    out: torch.Tensor,
) -> torch.Tensor:
    N = hashes.shape[0]
    local_heads = head_end - head_start
    D = weight.shape[1]
    if N == 0 or local_heads == 0:
        return out
    _gather_hbm_int8_engram_kernel[(N * local_heads,)](
        hashes,
        weight,
        scale,
        out,
        hashes.stride(0),
        head_start=head_start,
        local_heads=local_heads,
        vocab_start=vocab_start,
        vocab_size=vocab_end - vocab_start,
        D=D,
        D_PAD=triton.next_power_of_2(D),
    )
    return out
