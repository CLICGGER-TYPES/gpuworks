import torch
import triton
import triton.language as tl


@triton.jit
def _bw_copy_last_row(dst, src, slots, order, n, WIDTH: tl.constexpr, BLOCK: tl.constexpr):
    i = tl.program_id(0)
    slot = tl.load(slots + i).to(tl.int64)
    nxt = tl.load(slots + i + 1, mask=i + 1 < n, other=-1)
    if slot != nxt:
        source = tl.load(order + i).to(tl.int64)
        c = tl.arange(0, BLOCK)
        value = tl.load(src + source * WIDTH + c, mask=c < WIDTH)
        tl.store(dst + slot * WIDTH + c, value, mask=c < WIDTH)


def _bw_scatter(buffer, loc, values):
    # Stable sorting keeps the final source row last for every destination,
    # including repeated writes to the reserved slot at index zero.
    slots, order = torch.sort(loc, stable=True)
    dst = buffer.view(torch.uint8)
    src = values.contiguous().view(torch.uint8)
    width = src.numel() // loc.numel()
    _bw_copy_last_row[(loc.numel(),)](
        dst, src, slots, order, loc.numel(), width, triton.next_power_of_2(width)
    )
