import triton
import triton.language as tl


@triton.jit
def _bw_align_small(ids, sorted_ids, experts, post_pad,
                    N: tl.constexpr, B: tl.constexpr, BM: tl.constexpr):
    # One CTA builds a stable per-expert permutation and the padded offsets.
    i = tl.arange(0, B)
    valid = i < N
    e = tl.load(ids + i, valid, other=2147483647).to(tl.int32)
    same = e[:, None] == e[None, :]
    before = i[None, :] < i[:, None]
    pos = tl.sum((same & before).to(tl.int32), 1)
    count = tl.sum(same.to(tl.int32), 1)
    size = tl.where(valid & (pos == 0), ((count + BM - 1) // BM) * BM, 0)
    smaller = e[None, :] < e[:, None]
    offset = tl.sum(tl.where(smaller, size[None, :], 0), 1)
    rank = offset + pos
    tl.store(sorted_ids + rank, i, mask=valid)
    tl.store(experts + rank // BM, e, mask=valid & (pos % BM == 0))
    tl.store(post_pad, tl.sum(size, 0))
