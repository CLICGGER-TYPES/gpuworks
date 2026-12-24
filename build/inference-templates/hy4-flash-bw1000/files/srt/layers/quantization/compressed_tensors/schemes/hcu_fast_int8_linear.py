"""BW1000 (gfx936) Small-M (M <= 16) Triton INT8 Fused-Scale Linear GEMM.

Replaces LightOp Tensile/hipBLASLt INT8 GEMM for M <= 16 on GLM-5.4 shapes:
  - fused_qkv_a [2624, 6144]: 45.0 -> 23.6 us (1.90x)
  - q_b_proj    [2048, 2048]: 18.7 ->  6.9 us (2.71x)
  - o_proj      [6144, 2048]: 26.6 -> 14.0 us (1.90x)
  - shared_gu   [ 512, 6144]: 34.9 -> 11.7 us (3.00x)
  - shared_down [6144,  256]: 16.1 ->  4.1 us (3.97x)
Saves ~8.6-8.8 ms/step across 106 layers at M=1 and M=8 (DFlash2 verify).
Zero extra VRAM (reads existing contiguous [N, K] or transposed col-major [K, N] in-place).
Bit-exact against FP32 (q @ w.T) * xs * ws.
"""
from __future__ import annotations

import os
from typing import Optional

import torch
import triton
import triton.language as tl

_ENABLED = os.environ.get("GPUWORKS_HCU_FAST_INT8_LINEAR", "1") != "0"
_MAX_M = int(os.environ.get("GPUWORKS_HCU_FAST_INT8_MAX_M", "16"))


@triton.jit
def _int8_linear_small_m_kernel(
    q_ptr,       # [M, K] int8 contiguous
    w_ptr,       # [N, K] int8 contiguous
    xs_ptr,      # [M] fp32
    ws_ptr,      # [N] fp32
    out_ptr,     # [M, N] bf16
    M,           # runtime int32 (CUDA-Graph safe, single compiled kernel per (N, K))
    N: tl.constexpr,
    K: tl.constexpr,
    BM: tl.constexpr,
    BN: tl.constexpr,
    BK: tl.constexpr,
):
    pid_n = tl.program_id(0)
    pid_m = tl.program_id(1)
    offs_n = pid_n * BN + tl.arange(0, BN)
    offs_m = pid_m * BM + tl.arange(0, BM)
    mask_n = offs_n < N
    mask_m = offs_m < M

    acc = tl.zeros((BM, BN), dtype=tl.int32)
    for k0 in range(0, K, BK):
        offs_k = k0 + tl.arange(0, BK)
        q_tile = tl.load(q_ptr + offs_m[:, None] * K + offs_k[None, :], mask=mask_m[:, None], other=0)
        w_tile = tl.load(w_ptr + offs_n[None, :] * K + offs_k[:, None], mask=mask_n[None, :], other=0)
        acc += tl.dot(q_tile, w_tile, out_dtype=tl.int32)

    xs = tl.load(xs_ptr + offs_m, mask=mask_m, other=0.0).to(tl.float32)
    ws = tl.load(ws_ptr + offs_n, mask=mask_n, other=0.0).to(tl.float32)
    y = (acc.to(tl.float32) * xs[:, None] * ws[None, :]).to(tl.bfloat16)
    tl.store(out_ptr + offs_m[:, None] * N + offs_n[None, :], y, mask=mask_m[:, None] & mask_n[None, :])


def _pick_cfg(N: int, K: int):
    # Empirically tuned on BW1000 (80 CUs) inside HIP Graph
    if K >= 256:
        if N <= 2624:
            return (16, 16, 256, 4)
        if K == 256:
            return (16, 32, 256, 4)
        if K == 2048 and N == 6144:
            return (16, 32, 128, 4)
        return (16, 32, 256, 4)
    return (16, 32, 128, 4)


def try_hcu_fast_int8_linear(
    x_q: torch.Tensor,
    weight: torch.Tensor,
    x_scale: torch.Tensor,
    weight_scale: torch.Tensor,
    out_dtype: torch.dtype,
    bias: Optional[torch.Tensor] = None,
) -> Optional[torch.Tensor]:
    if not _ENABLED or bias is not None or out_dtype != torch.bfloat16:
        return None
    if not x_q.is_cuda or x_q.dtype != torch.int8 or weight.dtype != torch.int8:
        return None
    if x_q.ndim != 2 or not x_q.is_contiguous():
        return None
    M, K = x_q.shape
    if M <= 0 or M > _MAX_M or (K & 127) != 0:
        return None

    # Resolve zero-copy [N, K] contiguous view regardless of w8a8_strategy (2, 3, or 4)
    if weight.ndim != 2:
        return None
    if weight.shape[1] == K and weight.is_contiguous():
        w_nk = weight
        N = weight.shape[0]
    elif weight.shape[0] == K and weight.stride(0) == 1 and weight.stride(1) == K:
        w_nk = weight.t()
        N = weight.shape[1]
    else:
        return None

    if weight_scale.numel() != N or x_scale.numel() != M:
        return None
    xs = x_scale.reshape(-1)
    ws = weight_scale.reshape(-1)
    if not xs.is_contiguous() or not ws.is_contiguous():
        return None

    bm, bn, bk, nw = _pick_cfg(N, K)
    if bk > K or (K % bk) != 0:
        bk = 128
    out = torch.empty((M, N), dtype=torch.bfloat16, device=x_q.device)
    grid = (triton.cdiv(N, bn), triton.cdiv(M, bm))
    _int8_linear_small_m_kernel[grid](
        x_q, w_nk, xs, ws, out,
        M, N, K, bm, bn, bk,
        num_warps=nw,
    )
    return out
