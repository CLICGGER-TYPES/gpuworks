"""Adapt the pinned Hygon DeepSeek 4.1 image for K100 AI at build time."""

import hashlib
from pathlib import Path


def patch(root: Path, name: str, digest: str, before: str, after: str, *rest: tuple[str, str]) -> None:
    path = root / name
    raw = path.read_bytes()
    if hashlib.sha256(raw).hexdigest() != digest:
        raise RuntimeError(f"{name}: unexpected SGLang source, check the pinned image")
    code = raw.decode()
    result = code
    for old, new in ((before, after), *rest):
        if result.count(old) != 1:
            raise RuntimeError(f"{name}: expected a single edit site")
        result = result.replace(old, new)
    compile(result, str(path), "exec")
    path.write_text(result)


def apply(root: Path) -> None:
    # The 1214 checkpoint can return a bare TokenizersBackend for text requests.
    patch(
        root,
        "srt/multimodal/processors/base_processor.py",
        "75ca3b6bd2da6498f7289b371f847ef5b4ae0317e5d4495fb98c7ab066b5ef64",
        "return processor.tokenizer.convert_ids_to_tokens([token])[0]",
        'return getattr(processor, "tokenizer", processor).convert_ids_to_tokens([token])[0]',
    )
    # Only the planner rejects gfx928. Keep LightOp's native score kernel.
    original = """    op, attention = _lightop_modules()
    lens = _int32_lens(context_lens)
    if hasattr(op, "get_paged_mqa_logits_fp4_metadata"):"""
    patch(
        root,
        "kernels/ops/attention/dsv4/lightop_indexer.py",
        "19b5f9dc80289de54a192d716431041a32368ab55f9f0546aace77241decddc9",
        original,
        '''    # gfx928 lacks the LightOp planner, but its native FP4 score op accepts None.
    if torch.cuda.get_device_properties(context_lens.device).gcnArchName.split(":")[0] == "gfx928":
        return None
''' + original,
    )
    patch(
        root,
        "srt/models/deepseek_v4_mhc.py",
        "6fe0ecc200442db6c9d465fb2d38c4f8dac9ec71683434a7d5d7a65959697d22",
        '''    if _is_hip:
        from aiter.ops.mhc import mhc_post''',
        '''    # AITER's precompiled mhc_post crashes on K100 AI. Reuse SGLang's HC=4 kernel.
    if (
        _is_hcu
        and cfg.mult == 4
        and x.shape[1] == 5120
        and torch.cuda.get_device_properties(x.device).gcnArchName.split(":")[0] == "gfx928"
    ):
        if x.shape[0] == 0:
            return torch.empty_like(residual)
        return mhc_post_split_h(x, residual, post_mix, comb, block_size=1024)

    if _is_hip:
        from aiter.ops.mhc import mhc_post''',
    )
    # The vendor's dense prefill entry point only supports gfx936/gfx938.
    dense = '''def _hcu_dense_fp4_mqa_logits(
    q: Tuple[torch.Tensor, Optional[torch.Tensor]],
    kv_fp4: Tuple[torch.Tensor, torch.Tensor],
    weights: torch.Tensor,
    ks: torch.Tensor,
    ke: torch.Tensor,
    max_seqlen_k: int,
    *,
    candidate_blocks: Optional[List[torch.Tensor]] = None,
    candidate_query_lens: Optional[List[int]] = None,
) -> torch.Tensor:
'''
    patch(
        root,
        "srt/layers/attention/deepseek_v4_backend.py",
        "534c559a9ce883f59a1d50cb3cc49ef38db7707a71ae933be965d89fd53dbb48",
        dense,
        '''def _gfx928_dense_logits(q, kv_fp4, weights, ks, ke, width):
    """Map each window to the native LightOp FP4 pages, retaining a row-local output."""
    from lightop import op
    from sglang.kernels.ops.attention.dsv4.fp4_indexer import quantize_fp4_indexer_tensor

    query, _ = q
    k, scale = kv_fp4
    rows, heads, _ = query.shape
    if not rows or not width or not k.shape[0]:
        return weights.new_full((rows, width), -torch.inf)
    # HCU query projection already rounds to the FP4 grid.
    packed, qsf = quantize_fp4_indexer_tensor(query.flatten(0, 1), rne=True)
    pages = (k.shape[0] + 63) // 64
    cache = torch.zeros((pages, 64 * 68), dtype=torch.uint8, device=k.device)
    cache[:, 4096:].fill_(127)
    cache[:, :4096].view(pages, 64, 64).copy_(
        torch.nn.functional.pad(k.view(torch.uint8).view(-1, 64), (0, 0, 0, pages * 64 - k.shape[0])).view(pages, 64, 64)
    )
    cache[:, 4096:].view(torch.int32).copy_(
        torch.nn.functional.pad(scale.view(-1), (0, pages * 64 - k.shape[0]), value=0x7F7F7F7F).view(pages, 64)
    )
    # The first page may contain an earlier request. Only emit [ks, ke).
    count = (width + 126) // 64
    table = (ks[:, None] // 64 + torch.arange(count, device=k.device, dtype=torch.int32)).clamp_max_(pages - 1)
    offset = ks % 64
    lens = (ke - ks + offset).clamp_min_(1)
    scores = op.paged_mqa_logits_fp4(
        packed.view(torch.uint8).view(rows, 1, heads, 64), qsf.view(rows, 1, heads),
        cache.view(pages, 64, 1, 68), weights.contiguous(), lens, table, None, count * 64, 64, None,
    )
    result = weights.new_empty((rows, width))
    cols = torch.arange(width, device=k.device, dtype=torch.int32)
    for start in range(0, rows, 256):
        sl = slice(start, start + 256)
        idx = offset[sl, None] + cols
        tmp = scores[sl].gather(1, idx.long())
        result[sl] = tmp.masked_fill(cols >= (ke[sl] - ks[sl])[:, None], -torch.inf)
    return result


''' + dense + '''    if torch.cuda.get_device_properties(weights.device).gcnArchName.split(":")[0] == "gfx928":
        if candidate_blocks is not None:
            raise RuntimeError("K100 AI requires SGLANG_HCU_OPT_DSV41_CANDIDATE_LOGITS=0")
        return _gfx928_dense_logits(q, kv_fp4, weights, ks, ke, max_seqlen_k)
''',
    )
    # Only validated K100 shapes enter the fused INT8 projection.
    site = "    if tile_n is None:"
    project_def = "def _project_unpacked("
    rel = "kernels/ops/gemm/dsv41_int8.py"
    original = (root / rel).read_text()
    start = original.index(project_def)
    end = original.index(site, start) + len(site)
    patch(
        root,
        rel,
        "d3bb66bb82a1e89080795107db98175e7dbe745aa51cf6138e2fe98e79eab21c",
        original[start:end],
        '''@triton.jit
def _wo_a(X, W, SX, SW, Y, m, BM: tl.constexpr, BN: tl.constexpr, BK: tl.constexpr):
    rows = tl.program_id(1) * BM + tl.arange(0, BM)
    cols = tl.program_id(0) * BN + tl.arange(0, BN)
    acc = tl.full((BM, BN), 0, tl.int32)
    for offset in range(0, 4096, BK):
        k = offset + tl.arange(0, BK)
        x = tl.load(X + rows[:, None] * 4096 + k[None, :], rows[:, None] < m, 0)
        w = tl.load(W + cols[None, :] * 4096 + k[:, None])
        acc += tl.dot(x, w, out_dtype=tl.int32)
    sx = tl.load(SX + rows, rows < m, 0.0)
    sw = tl.load(SW + cols)
    value = acc.to(tl.float32) * sx[:, None] * sw[None, :]
    tl.store(Y + rows[:, None] * 1024 + cols[None, :], value, rows[:, None] < m)


def _k100_project(x, weight, scale, quantize):
    m = x.shape[0]
    # The attention backend can return a strided slice of the head buffer.
    # quantize() already materializes contiguous input and output.
    q, sx = quantize(x)
    y = torch.empty((m, 1, 1024), dtype=torch.bfloat16, device=x.device)
    if m <= 64:
        bm, bn, bk, warps = 16, 16, 128, 1
    elif m <= 1024:
        bm, bn, bk, warps = 128, 128, 128, 8
    else:
        bm, bn, bk, warps = 64, 64, 256, 4
    _wo_a[(1024 // bn, triton.cdiv(m, bm))](
        q, weight, sx, scale, y, m, bm, bn, bk, num_warps=warps
    )
    return y


''' + original[start:end - len(site)] + '''    if (
        os.environ.get("GPUWORKS_K100_WO_A") == "1"
        and groups == 1 and rank == 1024 and x.shape[2] == 4096
        and (0 < x.shape[0] <= 64 or x.shape[0] in (512, 8192))
        and x.dtype == output_dtype == torch.bfloat16
        and x.is_cuda and not group_major
        and tile_n in (None, 0) and algo_rank is None
        and torch.cuda.get_device_properties(x.device).gcnArchName.split(":")[0] == "gfx928"
    ):
        return _k100_project(x, w, s, quantize)
''' + site,
    )
    patch(
        root,
        "srt/layers/moe/moe_runner/triton_utils/fused_moe.py",
        "588fc0046dd6ea69d6f51376b53cea0f1ea909d8ea0795382915f9d024b14687",
        '''    sorted_token_ids, expert_ids, num_tokens_post_padded = moe_align_block_size(
        topk_ids, config["BLOCK_SIZE_M"], E
    )''',
        '''    # For small K100 batches, one workgroup reads one route directly. No sorting
    # or padding to a full GEMM tile for each expert. Empty metadata selects it.
    import os
    if (
        use_int4_w4a16 and per_channel_quant and hidden_states.is_cuda
        and os.environ.get("GPUWORKS_K100_ROUTE_GEMV") == "1"
        and hidden_states.dtype == torch.bfloat16
        and tuple(w1.shape) == (384, 576, 2560) and w1.is_contiguous()
        and tuple(w2.shape) == (384, 5120, 144) and w2.is_contiguous()
        and topk_ids.shape[1] == 6 and 0 < num_tokens <= 48
        and not up_moe_use_tma and not down_moe_use_tma
        and torch.cuda.get_device_properties(hidden_states.device).gcnArchName.split(":")[0] == "gfx928"
    ):
        empty = topk_ids.new_empty((0,), dtype=torch.int32)
        return config, down_config, False, False, empty, empty, empty
    sorted_token_ids, expert_ids, num_tokens_post_padded = moe_align_block_size(
        topk_ids, config["BLOCK_SIZE_M"], E
    )''',
    )
    patch(
        root,
        "kernels/ops/moe/fused_moe_triton_kernels.py",
        "f89f860a2850ad9c1d39b0de9728786df49a682482efd87b3849d643c48e5256",
        '''        if use_int4_w4a8:
            assert A_scale is not None and A_scale.ndim == 2''',
        '''        if use_int4_w4a8:
            assert A_scale is not None and A_scale.ndim == 2
            if sorted_token_ids.numel() == 0 and topk_ids.numel() > 0:
                assert not c_sorted and not fuse_add_to_output and not mask_output
                assert A.is_contiguous() and B.is_contiguous() and C.is_contiguous()
                assert A_scale.is_contiguous() and B_scale.is_contiguous()
                n, k = B.shape[1], A.shape[1]
                bn, bk, warps = (8, 256, 4) if k == 5120 else (16, 64, 2)
                _k100_route_w4a8[(n // bn, topk_ids.numel())](
                    A, B, A_scale, B_scale, topk_ids.contiguous(), topk_weights.contiguous(), C,
                    n, k, top_k, B.shape[0], mul_routed_weight, bn, bk, num_warps=warps,
                )
                return''',
        ('''def invoke_fused_moe_kernel(''', '''@triton.jit
def _k100_route_w4a8(X, B, SX, SB, IDS, RW, Y, N: tl.constexpr, K: tl.constexpr,
                     TOP: tl.constexpr, E: tl.constexpr, WEIGHT: tl.constexpr,
                     BN: tl.constexpr, BK: tl.constexpr):
    r = tl.program_id(1)
    n = tl.program_id(0) * BN + tl.arange(0, BN)
    expert = tl.load(IDS + r).to(tl.int32)
    if (expert < 0) | (expert >= E):
        tl.store(Y + r * N + n, tl.full((BN,), 0, tl.float32))
        return
    row = r // TOP
    ptr = B + (expert * N + n[:, None]) * (K // 2)
    acc = tl.full((BN,), 0, tl.int32)
    for off in range(0, K // 2, BK):
        i = off + tl.arange(0, BK)
        packed = tl.load(ptr + i[None, :], i[None, :] < K // 2, other=136)
        x = tl.load(X + row * K + off * 2 + tl.arange(0, 2 * BK),
                    off * 2 + tl.arange(0, 2 * BK) < K, other=0)
        lo, hi = tl.split(tl.reshape(x, (BK, 2)))
        a = (packed.to(tl.int32) & 15) - 8
        b = ((packed.to(tl.int32) >> 4) & 15) - 8
        acc += tl.sum(a * lo[None, :].to(tl.int32) + b * hi[None, :].to(tl.int32), 1)
    value = acc.to(tl.float32) * tl.load(SX + row).to(tl.float32)
    value *= tl.load(SB + expert * N + n).to(tl.float32)
    if WEIGHT:
        value *= tl.load(RW + r)
    tl.store(Y + r * N + n, value)


def invoke_fused_moe_kernel('''),
    )

    # Keep the vendor LightOp implementation and tune its tile only for
    # measured K100 AI decode shapes. Do not affect large prefill GEMMs.
    patch(
        root,
        "srt/layers/quantization/w8a8_int8.py",
        "38437be5f349d12d84f32725406e618f439aa009428953d76628b21a713fc94b",
        '''            output = quant_ops.triton_scaled_mm(
                x_q_2d,
                layer.weight,
                x_scale_2d,
                layer.weight_scale,
                out_dtype=x.dtype,
                bias=bias,
            )''',
        '''            import os
            shape = tuple(layer.weight.shape)
            options = {}
            if (
                os.environ.get("GPUWORKS_K100_LIGHTOP_MM") == "1"
                and 0 < x_q_2d.shape[0] <= 8
                and x.dtype == torch.bfloat16 and bias is None
                and x_q_2d.dtype == layer.weight.dtype == torch.int8
                and shape in {
                    (1024, 5120), (5120, 576), (288, 5120), (5120, 1792),
                    (1280, 4096), (5120, 1280), (5120, 512),
                }
                and x_q_2d.is_cuda and layer.weight.t().is_contiguous()
                and torch.cuda.get_device_properties(x.device).gcnArchName.split(":")[0] == "gfx928"
            ):
                options["best_config"] = dict(
                    BLOCK_SIZE_M=16, BLOCK_SIZE_N=16,
                    BLOCK_SIZE_K=128 if shape[0] == 288 else 256,
                    GROUP_SIZE_M=4, SPLIT_K=1, num_stages=0, num_warps=1,
                )
            output = quant_ops.triton_scaled_mm(
                x_q_2d,
                layer.weight,
                x_scale_2d,
                layer.weight_scale,
                out_dtype=x.dtype,
                bias=bias,
                **options,
            )''',
    )

if __name__ == "__main__":
    apply(Path("/usr/local/lib/python3.10/dist-packages/sglang"))
