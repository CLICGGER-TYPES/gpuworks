"""BW1000 (gfx936) Fast Standard-Dispatch W4A8 MoE Pre/Post Kernels (MOE_A2A=none).

Replaces eager PyTorch dispatch + 512-row redundant INT8 quant + 6 MB bf16 zeroing
+ 2x 2 MiB scale-guard DtoD memcpy + act_and_mul_quant_kernel_opt1_ep + wrong expected_m:
  1. Quantize only the M actual tokens ONCE instead of E*padded_m rows.
  2. Vectorized 1-launch Triton _count_and_index_vec_kernel computes masked_m[0..E-1] and out_idx[M, K].
  3. 1-launch Triton _scatter_int8_tokens_kernel scatters ONLY active (m, k) int8 rows + fp32 scales
     into pre-guarded [E, padded_m, 1] scale buffer (zero bf16 memset, zero scale DtoD copy).
  4. Accurate expected_m = max(1, ceil(M * topk / total_experts)) + HIPC W4A8 masked GEMM1/GEMM2.
  5. 1-launch Triton _silu_mul_quant_guarded_ep_kernel runs ONLY active CTAs and writes directly
     to pre-guarded q_a2_scale (eliminates act_and_mul_quant_kernel_opt1_ep + scale DtoD memcpy).
  6. 1-launch Triton _gather_weighted_rsf_kernel with FP32-fused routed_scaling_factor.
"""
from __future__ import annotations

import os
import torch
import triton
import triton.language as tl

_ENABLED = os.environ.get("GPUWORKS_HCU_FAST_STD_W4A8_MOE", "1") != "0"
_FUSED_SILU_QUANT = os.environ.get("GPUWORKS_HCU_FAST_STD_SILU_QUANT", "1") != "0"

# 2 MiB guard tail in fp32 elements for HCU vectorial scale reads
_GUARD_ELEMS = (2 * 1024 * 1024) // 4


@triton.jit
def _count_and_index_vec_kernel(
    topk_ids_ptr,    # [M * TOPK] int32/int64
    masked_m_ptr,    # [E] int32
    out_idx_ptr,     # [M * TOPK] int32
    TOTAL,           # M * TOPK
    PADDED_M: tl.constexpr,
    BLOCK_T: tl.constexpr,
):
    e = tl.program_id(0)
    offs = tl.arange(0, BLOCK_T)
    mask = offs < TOTAL
    eids = tl.load(topk_ids_ptr + offs, mask=mask, other=-1).to(tl.int32)
    is_e = (eids == e) & mask
    is_e_i32 = is_e.to(tl.int32)
    cnt = tl.sum(is_e_i32, axis=0)
    tl.store(masked_m_ptr + e, cnt)
    slot = tl.cumsum(is_e_i32, axis=0) - 1
    tl.store(out_idx_ptr + offs, e * PADDED_M + slot, mask=is_e)


@triton.jit
def _count_and_index_chunked_kernel(
    topk_ids_ptr,
    masked_m_ptr,
    out_idx_ptr,
    TOTAL,
    PADDED_M: tl.constexpr,
    BLOCK_T: tl.constexpr,
):
    e = tl.program_id(0)
    base_cnt = 0
    for start in range(0, TOTAL, BLOCK_T):
        offs = start + tl.arange(0, BLOCK_T)
        mask = offs < TOTAL
        eids = tl.load(topk_ids_ptr + offs, mask=mask, other=-1).to(tl.int32)
        is_e = (eids == e) & mask
        is_e_i32 = is_e.to(tl.int32)
        slot = base_cnt + tl.cumsum(is_e_i32, axis=0) - 1
        tl.store(out_idx_ptr + offs, e * PADDED_M + slot, mask=is_e)
        base_cnt += tl.sum(is_e_i32, axis=0)
    tl.store(masked_m_ptr + e, base_cnt)


@triton.jit
def _count_and_index_kernel(
    topk_ids_ptr,    # [M, TOPK] int32/int64
    masked_m_ptr,    # [E] int32
    out_idx_ptr,     # [M, TOPK] int32
    M,
    E: tl.constexpr,
    TOPK: tl.constexpr,
    PADDED_M: tl.constexpr,
):
    e = tl.program_id(0)
    count = 0
    total = M * TOPK
    for idx in range(0, total):
        eid = tl.load(topk_ids_ptr + idx).to(tl.int32)
        if eid == e:
            tl.store(out_idx_ptr + idx, e * PADDED_M + count)
            count += 1
    tl.store(masked_m_ptr + e, count)


@triton.jit
def _scatter_int8_tokens_kernel(
    xq_ptr,          # [M, H] int8
    xs_ptr,          # [M] fp32
    topk_ids_ptr,    # [M, TOPK] int32/int64
    out_idx_ptr,     # [M, TOPK] int32
    dst_q_ptr,       # [E * PADDED_M, H] int8
    dst_s_ptr,       # [E * PADDED_M] fp32
    H: tl.constexpr,
    E: tl.constexpr,
    TOPK: tl.constexpr,
    BLOCK_H: tl.constexpr,
):
    pid_tok = tl.program_id(0)
    pid_h = tl.program_id(1)
    eid = tl.load(topk_ids_ptr + pid_tok).to(tl.int32)
    if eid < 0 or eid >= E:
        return
    dst_row = tl.load(out_idx_ptr + pid_tok).to(tl.int64)
    src_m = pid_tok // TOPK
    offs_h = pid_h * BLOCK_H + tl.arange(0, BLOCK_H)
    mask_h = offs_h < H
    vals = tl.load(xq_ptr + src_m.to(tl.int64) * H + offs_h, mask=mask_h, other=0)
    tl.store(dst_q_ptr + dst_row * H + offs_h, vals, mask=mask_h)
    if pid_h == 0:
        s = tl.load(xs_ptr + src_m)
        tl.store(dst_s_ptr + dst_row, s)


@triton.jit
def _silu_mul_quant_guarded_ep_kernel(
    gate_up_ptr,     # [E * PADDED_M, 2 * I] bf16
    topk_ids_ptr,    # [M * TOPK] int32/int64
    out_idx_ptr,     # [M * TOPK] int32
    q_out_ptr,       # [E * PADDED_M, I] int8
    s_out_ptr,       # [E * PADDED_M] fp32 (pre-guarded!)
    limit,           # float32 (used when HAS_LIMIT=True)
    E: tl.constexpr,
    I: tl.constexpr,
    BLOCK_I: tl.constexpr,
    HAS_LIMIT: tl.constexpr,
):
    pid = tl.program_id(0)
    eid = tl.load(topk_ids_ptr + pid).to(tl.int32)
    if eid < 0 or eid >= E:
        return
    slot = tl.load(out_idx_ptr + pid).to(tl.int64)
    offs = tl.arange(0, BLOCK_I)
    mask = offs < I
    base = slot * (2 * I)
    g = tl.load(gate_up_ptr + base + offs, mask=mask, other=0.0).to(tl.float32)
    u = tl.load(gate_up_ptr + base + I + offs, mask=mask, other=0.0).to(tl.float32)
    if HAS_LIMIT:
        g = tl.minimum(g, limit)
        u = tl.minimum(tl.maximum(u, -limit), limit)
    y = (g * tl.sigmoid(g)) * u
    amax = tl.max(tl.abs(y), axis=0)
    scale = tl.maximum(amax / 127.0, 1e-12)
    v = y / scale
    q = tl.where(v >= 0.0, tl.floor(v + 0.5), tl.ceil(v - 0.5))
    q = tl.minimum(tl.maximum(q, -127.0), 127.0).to(tl.int8)
    tl.store(q_out_ptr + slot * I + offs, q, mask=mask)
    tl.store(s_out_ptr + slot, scale)


@triton.jit
def _gather_weighted_rsf_kernel(
    src_ptr,         # [E * PADDED_M, H] bf16
    topk_ids_ptr,    # [M, TOPK] int32/int64
    topk_w_ptr,      # [M, TOPK] fp32/bf16
    out_idx_ptr,     # [M, TOPK] int32
    out_ptr,         # [M, H] bf16
    rsf,             # float32
    H: tl.constexpr,
    E: tl.constexpr,
    TOPK: tl.constexpr,
    BLOCK_H: tl.constexpr,
):
    m = tl.program_id(0)
    pid_h = tl.program_id(1)
    offs_h = pid_h * BLOCK_H + tl.arange(0, BLOCK_H)
    mask_h = offs_h < H
    acc = tl.zeros((BLOCK_H,), dtype=tl.float32)
    base_mk = m * TOPK
    for k in range(0, TOPK):
        eid = tl.load(topk_ids_ptr + base_mk + k).to(tl.int32)
        if eid >= 0 and eid < E:
            slot = tl.load(out_idx_ptr + base_mk + k).to(tl.int64)
            w = tl.load(topk_w_ptr + base_mk + k).to(tl.float32)
            v = tl.load(src_ptr + slot * H + offs_h, mask=mask_h, other=0.0).to(tl.float32)
            acc += v * w
    acc = acc * rsf
    tl.store(out_ptr + m.to(tl.int64) * H + offs_h, acc.to(tl.bfloat16), mask=mask_h)


def fast_standard_deep_gemm_w4a8(scheme, layer, dispatch_output):
    """Drop-in accelerated replacement for HCUCompressedTensorsW4A8Int8DynamicMoE._apply_standard_deep_gemm."""
    if not _ENABLED:
        return None
    x = dispatch_output.hidden_states
    topk_output = dispatch_output.topk_output
    topk_ids = topk_output.topk_ids
    topk_weights = topk_output.topk_weights
    num_tokens = x.shape[0]
    if num_tokens == 0 or num_tokens > 256:
        return None
    if x.dtype != torch.bfloat16 or not x.is_contiguous():
        return None

    num_local_experts = int(layer.w13_weight_scale.shape[0])
    topk = int(topk_ids.shape[1])
    H = int(x.shape[1])
    if num_local_experts > 128 or topk > 16 or not topk_ids.is_contiguous():
        return None

    from lightop.quant import per_token_quant_int8
    from sglang.srt.layers.moe.token_dispatcher.standard import StandardCombineInput

    padded_m = ((num_tokens + 15) // 16) * 16
    total_experts = max(num_local_experts, getattr(layer, "global_num_experts", num_local_experts * 8))
    expected_m = max(1, (num_tokens * topk + total_experts - 1) // total_experts)
    total = num_tokens * topk

    # 1. Quantize ONLY the M actual tokens
    x_q, x_s = per_token_quant_int8(x)

    # 2. Vectorized count + slot indexing
    masked_m = torch.empty((num_local_experts,), dtype=torch.int32, device=x.device)
    out_idx = torch.empty((num_tokens, topk), dtype=torch.int32, device=x.device)
    if total <= 512:
        block_t = triton.next_power_of_2(max(16, total))
        _count_and_index_vec_kernel[(num_local_experts,)](
            topk_ids, masked_m, out_idx, total,
            PADDED_M=padded_m, BLOCK_T=block_t,
            num_warps=4 if block_t <= 128 else 8,
        )
    else:
        _count_and_index_chunked_kernel[(num_local_experts,)](
            topk_ids, masked_m, out_idx, total,
            PADDED_M=padded_m, BLOCK_T=512,
            num_warps=8,
        )

    # 3. Scatter ONLY active (m, k) int8 rows + pre-guarded fp32 scales
    q_a1 = torch.empty((num_local_experts, padded_m, H), dtype=torch.int8, device=x.device)
    s_elems = num_local_experts * padded_m
    s1_storage = torch.empty((s_elems + _GUARD_ELEMS,), dtype=torch.float32, device=x.device)
    q_a1_scale = s1_storage[:s_elems].view(num_local_experts, padded_m, 1)

    block_h = 1024
    _scatter_int8_tokens_kernel[(total, triton.cdiv(H, block_h))](
        x_q, x_s.reshape(-1), topk_ids, out_idx, q_a1, q_a1_scale,
        H=H, E=num_local_experts, TOPK=topk, BLOCK_H=block_h,
        num_warps=4,
    )

    # 4. Run W4A8 masked GEMM1 + fused active-only SiLU-mul-quant (pre-guarded!) + GEMM2
    masked_output = _run_deep_gemm_masked_fast(
        scheme, layer, q_a1, q_a1_scale, masked_m, expected_m, topk_ids, out_idx, total
    )

    # 5. 1-launch fused weighted gather + FP32 routed_scaling_factor
    rsf = scheme.moe_runner_config.routed_scaling_factor
    rsf_val = float(rsf) if (rsf is not None) else 1.0
    tw = topk_weights if topk_weights.is_contiguous() else topk_weights.contiguous()
    output = torch.empty((num_tokens, H), dtype=torch.bfloat16, device=x.device)
    _gather_weighted_rsf_kernel[(num_tokens, triton.cdiv(H, 512))](
        masked_output, topk_ids, tw, out_idx, output, rsf_val,
        H=H, E=num_local_experts, TOPK=topk, BLOCK_H=512,
        num_warps=4,
    )
    return StandardCombineInput(hidden_states=output)


def _run_deep_gemm_masked_fast(
    scheme, layer, q_a1, q_a1_scale, masked_m, expected_m, topk_ids, out_idx, total
):
    from lightop import fuse_silu_mul_clamp_quant_ep, fuse_silu_mul_quant_ep
    import torch.nn.functional as F

    E, padded_m = q_a1.shape[0], q_a1.shape[1]
    expected_m = min(padded_m, expected_m)
    gate_up = torch.empty(
        (E, padded_m, layer.w13_weight_scale.shape[1]),
        dtype=torch.bfloat16,
        device=q_a1.device,
    )
    gemm_op = (
        torch.ops.sglang.m_grouped_w4a8_gemm_nt_masked_hipc
        if getattr(layer, "is_hcu_w4a8_hipc", False)
        else torch.ops.sglang.m_grouped_w4a8_gemm_nt_masked
    )
    gemm_op(
        q_a1,
        q_a1_scale,
        layer.w13_weight_packed,
        layer.w13_weight_scale,
        gate_up,
        masked_m,
        expected_m,
    )
    del q_a1, q_a1_scale

    swiglu_limit = scheme.moe_runner_config.swiglu_limit
    I = layer.w4a8_intermediate_size
    padded_intermediate_size = layer.w4a8_padded_intermediate_size
    if _FUSED_SILU_QUANT and I == padded_intermediate_size and I <= 2048:
        q_a2 = torch.empty((E, padded_m, I), dtype=torch.int8, device=gate_up.device)
        s_elems = E * padded_m
        s2_storage = torch.empty((s_elems + _GUARD_ELEMS,), dtype=torch.float32, device=gate_up.device)
        q_a2_scale = s2_storage[:s_elems].view(E, padded_m, 1)
        block_i = triton.next_power_of_2(I)
        has_limit = swiglu_limit is not None
        _silu_mul_quant_guarded_ep_kernel[(total,)](
            gate_up, topk_ids, out_idx, q_a2, q_a2_scale,
            float(swiglu_limit) if has_limit else 0.0,
            E=E, I=I, BLOCK_I=block_i, HAS_LIMIT=has_limit,
            num_warps=8 if block_i >= 1024 else 4,
        )
        del gate_up
    else:
        if swiglu_limit is None:
            q_a2, q_a2_scale = fuse_silu_mul_quant_ep(
                gate_up, tokens_per_expert=masked_m, expect_m=expected_m
            )
        else:
            q_a2, q_a2_scale = fuse_silu_mul_clamp_quant_ep(
                input=gate_up, limit=swiglu_limit, mask_m=masked_m, expect_m=expected_m
            )
        del gate_up
        q_a2_scale = scheme._guard_deep_gemm_scale_storage(q_a2_scale)
        if q_a2.shape[-1] != padded_intermediate_size:
            q_a2 = F.pad(q_a2, (0, padded_intermediate_size - q_a2.shape[-1]))

    output = torch.empty(
        (E, padded_m, layer.w2_weight_scale.shape[1]),
        dtype=torch.bfloat16,
        device=q_a2.device,
    )
    gemm_op(
        q_a2,
        q_a2_scale,
        layer.w2_weight_packed,
        layer.w2_weight_scale,
        output,
        masked_m,
        expected_m,
    )
    return output
