import pathlib, shutil

path = pathlib.Path("/usr/local/lib/python3.10/dist-packages/flash_attn/vllm_interface.py")
orig = path.with_suffix(".py.orig")
if not orig.exists():
    shutil.copy2(path, orig)

src = orig.read_text()

# Inject clean zero-copy 32-page helper + fast SDPA varlen helper for non-causal / unsupported head_dim
helper = '''
_OFFSETS_32_CACHE = {}

def _expand_block_table_to_32(k, v, block_table):
    """Zero-copy view of [num_blocks, K*32, H, D] -> [num_blocks*K, 32, H, D].
    Pure GPU block_table expansion: zero KV copy, zero D2H sync, MUSA Graph safe."""
    page_size = k.shape[1]
    factor = page_size // 32
    k_32 = k.reshape(-1, 32, k.shape[-2], k.shape[-1])
    v_32 = v.reshape(-1, 32, v.shape[-2], v.shape[-1])
    key = (block_table.device, factor, block_table.dtype)
    offsets = _OFFSETS_32_CACHE.get(key)
    if offsets is None:
        offsets = torch.arange(factor, dtype=block_table.dtype, device=block_table.device)
        _OFFSETS_32_CACHE[key] = offsets
    bt_32 = (block_table.unsqueeze(-1) * factor + offsets).reshape(block_table.shape[0], -1)
    return k_32, v_32, bt_32


def _sdpa_varlen_non_paged(q, k, v, cu_seqlens_q, cu_seqlens_k, softmax_scale, causal, out=None):
    """Hardware-accelerated torch_musa SDPA fallback for non-paged varlen attention.
    Fixes mp22_flash_attn_fwd's non-causal >64-token truncation and unsupported head_dims."""
    if out is None:
        out = torch.empty_like(q)
    if cu_seqlens_q is None:
        # Single sequence [T, H, D]
        q_ = q.transpose(0, 1).unsqueeze(0)
        k_ = k.transpose(0, 1).unsqueeze(0)
        v_ = v.transpose(0, 1).unsqueeze(0)
        if q_.shape[1] != k_.shape[1]:
            rep = q_.shape[1] // k_.shape[1]
            k_ = k_.repeat_interleave(rep, dim=1)
            v_ = v_.repeat_interleave(rep, dim=1)
        res = F.scaled_dot_product_attention(q_, k_, v_, is_causal=causal, scale=softmax_scale)
        out.copy_(res.squeeze(0).transpose(0, 1))
        return out
    cu_q = cu_seqlens_q.tolist()
    cu_k = cu_seqlens_k.tolist() if cu_seqlens_k is not None else cu_q
    n_seq = len(cu_q) - 1
    # Fast path: all sequences have identical length -> single batched SDPA call!
    q_lens = [cu_q[i+1] - cu_q[i] for i in range(n_seq)]
    k_lens = [cu_k[i+1] - cu_k[i] for i in range(n_seq)]
    if n_seq > 0 and len(set(q_lens)) == 1 and len(set(k_lens)) == 1 and cu_q[0] == 0 and cu_k[0] == 0 and cu_q[-1] == q.shape[0] and cu_k[-1] == k.shape[0]:
        ql, kl = q_lens[0], k_lens[0]
        q_ = q.view(n_seq, ql, q.shape[1], q.shape[2]).transpose(1, 2)
        k_ = k.view(n_seq, kl, k.shape[1], k.shape[2]).transpose(1, 2)
        v_ = v.view(n_seq, kl, v.shape[1], v.shape[2]).transpose(1, 2)
        if q_.shape[1] != k_.shape[1]:
            rep = q_.shape[1] // k_.shape[1]
            k_ = k_.repeat_interleave(rep, dim=1)
            v_ = v_.repeat_interleave(rep, dim=1)
        res = F.scaled_dot_product_attention(q_, k_, v_, is_causal=causal, scale=softmax_scale)
        out.copy_(res.transpose(1, 2).reshape(q.shape))
        return out
    for i in range(n_seq):
        qs, qe = cu_q[i], cu_q[i+1]
        ks, ke = cu_k[i], cu_k[i+1]
        if qe <= qs or ke <= ks:
            continue
        q_ = q[qs:qe].transpose(0, 1).unsqueeze(0)
        k_ = k[ks:ke].transpose(0, 1).unsqueeze(0)
        v_ = v[ks:ke].transpose(0, 1).unsqueeze(0)
        if q_.shape[1] != k_.shape[1]:
            rep = q_.shape[1] // k_.shape[1]
            k_ = k_.repeat_interleave(rep, dim=1)
            v_ = v_.repeat_interleave(rep, dim=1)
        res = F.scaled_dot_product_attention(q_, k_, v_, is_causal=causal, scale=softmax_scale)
        out[qs:qe].copy_(res.squeeze(0).transpose(0, 1))
    return out
'''

old_block = '''    else:
         # assert page_size == 32, "S4000 only supports FA with page_size == 32"
        try:
            # raise ValueError("Something went wrong")
            if block_table is None:
                    out = torch.rand_like(q)
                    mp22_flash_attn_fwd(q, k, v, out, None, 
                                        cu_seqlens_q, cu_seqlens_k,#[1:], 
                                        max_seqlen_q, max_seqlen_k, causal, True, False)
                    return out
                
            if page_size != 32 and block_table != None:
                page_size_error = f"page_size_{page_size}"
                if page_size_error not in _errors:
                    _errors[page_size_error] = True
                    # print("S4000 only supports FA with page_size == 32! Running in compatible mode, curent page_size:", page_size)
                k, v, block_table = _get_new_kv_cache(k, v, seqused_k, block_table, new_p_size = 32)
            mp22_flash_attn_varlen_func(q, k, v, out, None, 
                                    cu_seqlens_q, seqused_k, block_table, softmax_scale, 
                                    max_seqlen_q, max_seqlen_k, causal, False)'''

new_block = '''    else:
        try:
            if block_table is None:
                # mp22_flash_attn_fwd drops keys beyond token 64 when causal=False,
                # rejects head_dim not in (64, 128), and ignores custom softmax_scale.
                head_dim = q.shape[-1]
                default_scale = head_dim ** -0.5
                custom_scale = softmax_scale is not None and abs(softmax_scale - default_scale) > 1e-6
                if (not causal) or (head_dim not in (64, 128)) or custom_scale:
                    return _sdpa_varlen_non_paged(q, k, v, cu_seqlens_q, cu_seqlens_k, softmax_scale, causal, out=out)
                if out is None:
                    out = torch.empty_like(q)
                mp22_flash_attn_fwd(q, k, v, out, None,
                                    cu_seqlens_q, cu_seqlens_k,
                                    max_seqlen_q, max_seqlen_k, causal, True, False)
                return out

            if out is None:
                out = torch.empty_like(q)
            if page_size != 32 and block_table is not None:
                if page_size > 32 and page_size % 32 == 0:
                    k, v, block_table = _expand_block_table_to_32(k, v, block_table)
                else:
                    k, v, block_table = _get_new_kv_cache(k, v, seqused_k, block_table, new_p_size = 32)
            mp22_flash_attn_varlen_func(q, k, v, out, None,
                                    cu_seqlens_q, seqused_k, block_table, softmax_scale,
                                    max_seqlen_q, max_seqlen_k, causal, False)'''

assert old_block in src, "old_block not found!"
src = src.replace("_errors = {}", helper + "\n_errors = {}", 1).replace(old_block, new_block, 1)
path.write_text(src)
print("Patched flash_attn/vllm_interface.py successfully!")
