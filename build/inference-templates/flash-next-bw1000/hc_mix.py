# Inserted next to the engine's fused_hc_mix function, which imports triton and tl.
# This path handles X[rows, 4 * 2560], down[320, 10240] and up[10240, 320].
@triton.jit
def _bw_hc_down(X, W, T, K: tl.constexpr, R: tl.constexpr, BK: tl.constexpr):
    row = tl.program_id(1)
    r = tl.program_id(0)
    offsets = tl.arange(0, BK)
    acc = tl.full((BK,), 0.0, tl.float32)
    for i in tl.static_range(K // BK):
        k = i * BK + offsets
        x = tl.load(X + row * K + k).to(tl.float32)
        w = tl.load(W + r * K + k).to(tl.float32)
        acc += x * w
    a = tl.sum(acc, axis=0) * 0.25
    tl.store(T + row * R + r, a * tl.sigmoid(a))


@triton.jit
def _bw_hc_up(X, W, T, Y, H: tl.constexpr, R: tl.constexpr, BJ: tl.constexpr):
    row = tl.program_id(1)
    j = tl.program_id(0) * BJ + tl.arange(0, BJ)
    g = tl.arange(0, 4)
    k = tl.arange(0, 512)
    h = g[:, None] * H + j[None, :]
    t = tl.load(T + row * R + k, mask=k < R, other=0).to(tl.float32)
    w = tl.load(W + h[:, :, None] * R + k[None, None, :], mask=k[None, None, :] < R, other=0).to(tl.float32)
    gate = tl.sigmoid(tl.sum(w * t[None, None, :], axis=2))
    x = tl.load(X + row * (H * 4) + h).to(tl.float32)
    tl.store(Y + row * H + j, tl.sum(gate * x, axis=0) * 0.25)


def _bw_hc(x, down, up, bk=2048, nw=4, bj=4, uw=4):
    rows = x.shape[0]
    t = x.new_empty((rows, 320))
    y = x.new_empty((rows, 2560))
    _bw_hc_down[(320, rows)](x, down, t, 10240, 320, bk, num_warps=nw)
    _bw_hc_up[(2560 // bj, rows)](x, up, t, y, 2560, 320, bj, num_warps=uw)
    return y
