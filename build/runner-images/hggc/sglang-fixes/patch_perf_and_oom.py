#!/usr/bin/env python3
"""Fix 3 (DeepSelect 1M OOM), Fix 4/4B (PPU Block32 FP8 + DSpark), and ZW-M890P GEMM configs."""

import py_compile
import shutil
from pathlib import Path

from _common import prepare_patch_target

DEEP_SELECT_MARKER = "SGLANG_DEEPSELECT_FP32_CHUNK_MB"
FP8_MARKER_V2 = "# [GPUWORKS-HGGC-PPU-BLOCK32-V2]"
FP8_OLD_MARKERS = ("SGLANG_PPU_BLOCK32_MODE",)
DSPARK_MARKER_V2 = "# [GPUWORKS-HGGC-DSPARK-B32-V2]"
DSPARK_OLD_MARKERS = ("_ppu_block32_is_cw",)


def patch_deep_select_1m(sgl: Path, allow_missing: bool = False, create_backup: bool = True) -> None:
    """Fix 3: Row-chunk DeepSelect FP32 fallback (_rank_fp32 & _paged_fp32) at <=256 MiB."""
    path = sgl / "kernels/ops/attention/deep_select.py"
    if not path.exists():
        if allow_missing:
            print("[SKIP] %s not present" % path)
            return
        raise FileNotFoundError(str(path))
    if prepare_patch_target(path, DEEP_SELECT_MARKER, (), create_backup=create_backup):
        print(f"[SKIP] {path} already patched with 1M-context row-chunking")
        return
    src = path.read_text(encoding="utf-8")

    # Support both _fallback_fp32_scores and input.float() DeepSelect FP32 fallbacks
    rank_variants = [
        (
            """    warn_no_backend()
    rows, width = input.shape
    scores = _fallback_fp32_scores(input)
    lens = (
        end.reshape(-1).to(torch.int32)
        if end is not None
        else torch.full((rows,), width, dtype=torch.int32, device=input.device)
    )
    if lens.stride(0) != 1:
        lens = lens.contiguous()
    offsets = (
        output_idx_offset.reshape(-1).to(torch.int32)
        if output_idx_offset is not None
        else torch.zeros(rows, dtype=torch.int32, device=input.device)
    )
    if offsets.stride(0) != 1:
        offsets = offsets.contiguous()
    out = (
        output_idx
        if output_idx is not None
        else torch.empty((rows, topk), dtype=torch.int32, device=input.device)
    )
    topk_transform_ragged_v2(scores, lens, out_offsets=offsets, out_indices=out)""",
            "_fallback_fp32_scores",
        ),
        (
            """    warn_no_backend()
    rows, width = input.shape
    scores = input.float()
    lens = (
        end.reshape(-1).to(torch.int32)
        if end is not None
        else torch.full((rows,), width, dtype=torch.int32, device=input.device)
    )
    if lens.stride(0) != 1:
        lens = lens.contiguous()
    offsets = (
        output_idx_offset.reshape(-1).to(torch.int32)
        if output_idx_offset is not None
        else torch.zeros(rows, dtype=torch.int32, device=input.device)
    )
    if offsets.stride(0) != 1:
        offsets = offsets.contiguous()
    out = (
        output_idx
        if output_idx is not None
        else torch.empty((rows, topk), dtype=torch.int32, device=input.device)
    )
    topk_transform_ragged_v2(scores, lens, out_offsets=offsets, out_indices=out)""",
            "lambda _x: _x.float()",
        ),
    ]
    matched_rank = next(((a, c) for a, c in rank_variants if src.count(a) == 1), None)

    paged_variants = [
        (
            "    topk_transform_paged(_fallback_fp32_scores(input), lens, page_table, out, page_size)",
            "_fallback_fp32_scores",
        ),
        (
            "    topk_transform_paged(input.float(), lens, page_table, out, page_size)",
            "lambda _x: _x.float()",
        ),
    ]
    matched_paged = next(((a, c) for a, c in paged_variants if src.count(a) == 1), None)

    if matched_rank is None or matched_paged is None:
        if allow_missing:
            print("[SKIP] %s does not match _rank_fp32/_paged_fp32 anchors" % path)
            return
        raise RuntimeError(f"DeepSelect 1M anchors not found in {path}")

    rank_anchor, rank_conv = matched_rank
    rank_repl = f"""    warn_no_backend()
    rows, width = input.shape
    lens = (
        end.reshape(-1).to(torch.int32)
        if end is not None
        else torch.full((rows,), width, dtype=torch.int32, device=input.device)
    )
    if lens.stride(0) != 1:
        lens = lens.contiguous()
    offsets = (
        output_idx_offset.reshape(-1).to(torch.int32)
        if output_idx_offset is not None
        else torch.zeros(rows, dtype=torch.int32, device=input.device)
    )
    if offsets.stride(0) != 1:
        offsets = offsets.contiguous()
    out = (
        output_idx
        if output_idx is not None
        else torch.empty((rows, topk), dtype=torch.int32, device=input.device)
    )
    import os as _os
    _to_fp32 = {rank_conv}
    _padded_w = (width + 3) // 4 * 4
    _max_bytes = max(16, int(_os.environ.get("SGLANG_DEEPSELECT_FP32_CHUNK_MB", "256"))) * 1024 * 1024
    if rows * _padded_w * 4 > _max_bytes:
        _step = max(1, _max_bytes // (_padded_w * 4))
        for _r0 in range(0, rows, _step):
            _r1 = min(_r0 + _step, rows)
            _scores = _to_fp32(input[_r0:_r1])
            topk_transform_ragged_v2(
                _scores, lens[_r0:_r1], out_offsets=offsets[_r0:_r1], out_indices=out[_r0:_r1]
            )
            del _scores
    else:
        _scores = _to_fp32(input)
        topk_transform_ragged_v2(_scores, lens, out_offsets=offsets, out_indices=out)
        del _scores"""

    paged_anchor, paged_conv = matched_paged
    paged_repl = f"""    import os as _os
    _to_fp32 = {paged_conv}
    _padded_w = (width + 3) // 4 * 4
    _max_bytes = max(16, int(_os.environ.get("SGLANG_DEEPSELECT_FP32_CHUNK_MB", "256"))) * 1024 * 1024
    if rows * _padded_w * 4 > _max_bytes:
        _step = max(1, _max_bytes // (_padded_w * 4))
        _slice_pt = page_table.shape[0] == rows
        for _r0 in range(0, rows, _step):
            _r1 = min(_r0 + _step, rows)
            _scores = _to_fp32(input[_r0:_r1])
            _pt = page_table[_r0:_r1] if _slice_pt else page_table
            topk_transform_paged(_scores, lens[_r0:_r1], _pt, out[_r0:_r1], page_size)
            del _scores
    else:
        _scores = _to_fp32(input)
        topk_transform_paged(_scores, lens, page_table, out, page_size)
        del _scores"""

    src = src.replace(rank_anchor, rank_repl, 1).replace(paged_anchor, paged_repl, 1)
    path.write_text(src, encoding="utf-8")
    py_compile.compile(str(path), doraise=True)
    print(f"[PATCHED] Fix 3 (DeepSelect 1M-context FP32 row-chunking <=256 MiB) applied to {path} + py_compile OK")


def _patch_dspark_commit_kv(sgl: Path, allow_missing: bool = False, create_backup: bool = True) -> None:
    """Fix 4B: Guard DSpark commit_kv_proj_fused for both channelwise and bf16 repacked wkv layers."""
    dpath = sgl / "kernels/ops/speculative/dspark/dspark_draft_model.py"
    if not dpath.exists():
        if allow_missing:
            print("[SKIP] %s not present" % dpath)
            return
        raise FileNotFoundError(str(dpath))
    if prepare_patch_target(dpath, DSPARK_MARKER_V2, DSPARK_OLD_MARKERS, create_backup=create_backup):
        print(f"[SKIP] {dpath} already patched (Fix 4B v2)")
        return
    dsrc = dpath.read_text(encoding="utf-8")
    danchor = """    num_stages = len(wkv_linears)
    stacked = _stacked_wkv_weight(wkv_linears=wkv_linears)"""
    drepl = """    num_stages = len(wkv_linears)
    # [GPUWORKS-HGGC-DSPARK-B32-V2] Support both channelwise and bf16 repacked [32,32] layers
    if wkv_linears and any(
        getattr(lin, "_ppu_block32_is_cw", False) or getattr(lin, "_ppu_block32_is_bf16", False)
        for lin in wkv_linears
    ):
        slices = []
        for lin in wkv_linears:
            out = lin(main_x)
            slices.append(out[0] if isinstance(out, tuple) else out)
        return slices if allow_strided_output else [kv.contiguous() for kv in slices]
    stacked = _stacked_wkv_weight(wkv_linears=wkv_linears)"""
    if dsrc.count(danchor) != 1:
        if allow_missing:
            print("[SKIP] %s anchor not found for Fix 4B" % dpath)
            return
        raise RuntimeError(
            f"dspark_draft_model.py anchor found {dsrc.count(danchor)} times (want 1) in {dpath}"
        )
    dpath.write_text(dsrc.replace(danchor, drepl, 1), encoding="utf-8")
    py_compile.compile(str(dpath), doraise=True)
    print(f"[PATCHED] Fix 4B (DSpark commit_kv_proj_fused cw+bf16 guard) applied to {dpath} + py_compile OK")


def patch_fp8_ppu_block32(sgl: Path, allow_missing: bool = False, create_backup: bool = True) -> None:
    """Fix 4: Opt-in SGLANG_PPU_BLOCK32_MODE=bf16|channelwise for ZW-M890P [32,32] FP8 dense layers."""
    path = sgl / "srt/layers/quantization/fp8.py"
    if not path.exists():
        if allow_missing:
            print("[SKIP] %s not present" % path)
            _patch_dspark_commit_kv(sgl, allow_missing=allow_missing, create_backup=create_backup)
            return
        raise FileNotFoundError(str(path))
    if prepare_patch_target(path, FP8_MARKER_V2, FP8_OLD_MARKERS, create_backup=create_backup):
        print(f"[SKIP] {path} already patched with SGLANG_PPU_BLOCK32_MODE (v2)")
    else:
        src = path.read_text(encoding="utf-8")
        anchor1 = """                layer._derived_weight_cache_error = (
                    "Online weight updates are not supported while Hopper FP8 "
                    "BF16 weight caches are active: captured CUDA graphs retain "
                    "these derived weights. Restart with "
                    "SGLANG_OPT_HOPPER_BLOCK_FP8_BF16=0 to allow online updates."
                )
        if self.block_fp8_as_mxfp8:"""

        patch1 = """                layer._derived_weight_cache_error = (
                    "Online weight updates are not supported while Hopper FP8 "
                    "BF16 weight caches are active: captured CUDA graphs retain "
                    "these derived weights. Restart with "
                    "SGLANG_OPT_HOPPER_BLOCK_FP8_BF16=0 to allow online updates."
                )
        # [GPUWORKS-HGGC-PPU-BLOCK32-V2]
        import os as _os
        _ppu_b32_mode = _os.environ.get("SGLANG_PPU_BLOCK32_MODE", "").strip().lower()
        if (
            _ppu_b32_mode in ("bf16", "channelwise")
            and weight.is_cuda
            and weight.dtype == torch.float8_e4m3fn
            and self.weight_block_size == [32, 32]
            and not self.use_marlin
            and not getattr(layer, "keep_plain_weight_layout", False)
        ):
            from sglang.srt.layers.quantization.fp8_utils import block_quant_dequant

            if _ppu_b32_mode == "bf16":
                w_bf16 = block_quant_dequant(
                    weight, weight_scale, [32, 32], torch.bfloat16
                ).contiguous()
                layer.weight = Parameter(w_bf16, requires_grad=False)
                layer.weight_scale_inv = Parameter(
                    torch.empty(0, dtype=weight_scale.dtype, device=weight_scale.device),
                    requires_grad=False,
                )
                layer._ppu_block32_is_bf16 = True
                layer._ppu_block32_is_cw = False
            elif _ppu_b32_mode == "channelwise":
                w_fp32 = block_quant_dequant(
                    weight, weight_scale, [32, 32], torch.float32
                )
                fp8_max = torch.finfo(torch.float8_e4m3fn).max
                row_scale = (
                    w_fp32.abs().amax(dim=1, keepdim=True).clamp(min=1e-12) / fp8_max
                ).contiguous()
                q_w = (
                    (w_fp32 / row_scale)
                    .clamp(-fp8_max, fp8_max)
                    .to(torch.float8_e4m3fn)
                )
                layer.weight = Parameter(q_w.t(), requires_grad=False)
                layer.weight_scale = Parameter(row_scale, requires_grad=False)
                layer.weight_scale_inv = Parameter(
                    torch.empty(0, dtype=weight_scale.dtype, device=weight_scale.device),
                    requires_grad=False,
                )
                layer._ppu_block32_is_bf16 = False
                layer._ppu_block32_is_cw = True
            return
        if self.block_fp8_as_mxfp8:"""

        apply_block_prefix = """            _is_ppu_bf16 = getattr(layer, "_ppu_block32_is_bf16", False)
            _is_ppu_cw = getattr(layer, "_ppu_block32_is_cw", False)
            if _is_ppu_bf16 or _is_ppu_cw:
                def _dequant_ppu_fp8_tuple(_xq, _xs, _target_dtype):
                    if _xs is None:
                        return _xq if _xq.dtype == _target_dtype else _xq.to(_target_dtype)
                    _xf = _xq.float()
                    _sf = (
                        torch.pow(2.0, _xs.to(torch.float32) - 127.0)
                        if _xs.dtype == torch.uint8
                        else _xs.float()
                    )
                    _wbs = getattr(self, "weight_block_size", None)
                    _gk = int(_wbs[1]) if (_wbs and len(_wbs) >= 2 and int(_wbs[1]) > 0) else 0
                    _exp_g = (_xf.shape[-1] // _gk) if (_gk > 0 and _xf.shape[-1] % _gk == 0) else 0
                    if _sf.ndim == 0 or _sf.shape == (1,):
                        _xf = _xf * _sf
                    elif _sf.ndim == _xf.ndim - 1 and _sf.shape == _xf.shape[:-1]:
                        _xf = _xf * _sf.unsqueeze(-1)
                    elif _sf.ndim == _xf.ndim and _sf.shape[:-1] == _xf.shape[:-1]:
                        if _sf.shape[-1] in (1, _xf.shape[-1]):
                            _xf = _xf * _sf
                        elif _exp_g > 0 and _sf.shape[-1] == _exp_g:
                            _xf = (
                                _xf.reshape(*_xf.shape[:-1], _exp_g, _gk)
                                * _sf.unsqueeze(-1)
                            ).reshape(_xf.shape)
                        elif _exp_g == 0 and _sf.shape[-1] > 1 and _xf.shape[-1] % _sf.shape[-1] == 0:
                            _g = _sf.shape[-1]
                            _xf = (
                                _xf.reshape(*_xf.shape[:-1], _g, _xf.shape[-1] // _g)
                                * _sf.unsqueeze(-1)
                            ).reshape(_xf.shape)
                        else:
                            raise RuntimeError(
                                f"Incompatible FP8 activation scale shape {tuple(_sf.shape)} for input {tuple(_xf.shape)} (expected group_k={_gk})"
                            )
                    elif (
                        _xf.ndim == 2
                        and _sf.ndim == 2
                        and _exp_g > 0
                        and _sf.shape == (_exp_g, _xf.shape[0])
                    ):
                        _sf = _sf.t()
                        _xf = (
                            _xf.reshape(_xf.shape[0], _exp_g, _gk)
                            * _sf.unsqueeze(-1)
                        ).reshape(_xf.shape)
                    else:
                        raise RuntimeError(
                            f"Incompatible FP8 activation scale shape {tuple(_sf.shape)} for input {tuple(_xf.shape)} (expected group_k={_gk})"
                        )
                    return _xf.to(_target_dtype)

                if _is_ppu_bf16:
                    if isinstance(x, tuple):
                        _xq, _xs = x[0], x[1]
                        _out_dtype = x[2] if len(x) > 2 else None
                        x_in = _dequant_ppu_fp8_tuple(_xq, _xs, layer.weight.dtype)
                        _out = torch.nn.functional.linear(x_in, layer.weight, bias)
                        return _out if (_out_dtype is None or _out.dtype == _out_dtype) else _out.to(_out_dtype)
                    x_in = x if x.dtype == layer.weight.dtype else x.to(layer.weight.dtype)
                    return torch.nn.functional.linear(x_in, layer.weight, bias)
                if isinstance(x, tuple):
                    _xq, _xs = x[0], x[1]
                    _out_dtype = x[2] if len(x) > 2 else None
                    _cw_direct_scale = (
                        _xs is None
                        or (
                            _xs.dtype != torch.uint8
                            and (
                                _xs.ndim == 0
                                or _xs.shape == (1,)
                                or (_xs.ndim == _xq.ndim - 1 and _xs.shape == _xq.shape[:-1])
                                or (
                                    _xs.ndim == _xq.ndim
                                    and _xs.shape[:-1] == _xq.shape[:-1]
                                    and _xs.shape[-1] == 1
                                )
                            )
                        )
                    )
                    if _cw_direct_scale:
                        return apply_fp8_linear(
                            input=_xq,
                            weight=layer.weight,
                            weight_scale=layer.weight_scale,
                            input_scale=_xs,
                            bias=bias,
                            cutlass_fp8_supported=self.cutlass_fp8_supported,
                            use_per_token_if_dynamic=True,
                            pre_quant_output_dtype=_out_dtype,
                        )
                    _deq_dtype = _out_dtype if _out_dtype is not None else torch.bfloat16
                    _x_deq = _dequant_ppu_fp8_tuple(_xq, _xs, _deq_dtype)
                    return apply_fp8_linear(
                        input=_x_deq,
                        weight=layer.weight,
                        weight_scale=layer.weight_scale,
                        input_scale=None,
                        bias=bias,
                        cutlass_fp8_supported=self.cutlass_fp8_supported,
                        use_per_token_if_dynamic=True,
                    )
                return apply_fp8_linear(
                    input=x,
                    weight=layer.weight,
                    weight_scale=layer.weight_scale,
                    bias=bias,
                    cutlass_fp8_supported=self.cutlass_fp8_supported,
                    use_per_token_if_dynamic=True,
                )
"""
        anchor2_variants = [
            "        if self.block_quant:\n            if self.use_npu_block_fp8:",
            "        if self.block_quant:\n            if use_intel_amx_backend(layer):",
        ]
        matched_a2 = next((a for a in anchor2_variants if src.count(a) == 1), None)

        if src.count(anchor1) != 1 or matched_a2 is None:
            if allow_missing:
                print("[SKIP] %s anchors not found for SGLANG_PPU_BLOCK32_MODE" % path)
                _patch_dspark_commit_kv(sgl, allow_missing=allow_missing, create_backup=create_backup)
                return
            raise RuntimeError(f"fp8.py anchors not found in {path}")

        patch2 = matched_a2.replace(
            "        if self.block_quant:\n",
            "        if self.block_quant:\n" + apply_block_prefix,
            1,
        )
        src = src.replace(anchor1, patch1, 1).replace(matched_a2, patch2, 1)
        path.write_text(src, encoding="utf-8")
        py_compile.compile(str(path), doraise=True)
        print(f"[PATCHED] Fix 4 v2 (SGLANG_PPU_BLOCK32_MODE=bf16|channelwise + tuple input) applied to {path} + py_compile OK")

    _patch_dspark_commit_kv(sgl, allow_missing=allow_missing, create_backup=create_backup)


def install_zw_m890p_gemm_configs(sgl: Path, allow_missing: bool = False, src_dir: Path = None) -> None:
    """Install device-keyed ZW-M890P FP8 GEMM autotune configs without affecting ZW810E or other GPUs."""
    if src_dir is None:
        src_dir = Path(__file__).resolve().parent / "gemm-configs-zw-m890p"
    dst_dir = sgl / "kernels/ops/gemm/configs"
    if not src_dir.is_dir():
        if allow_missing:
            print("[SKIP] %s not bundled" % src_dir)
            return
        raise FileNotFoundError(f"Bundled ZW-M890P GEMM configs directory not found: {src_dir}")
    if not dst_dir.is_dir():
        if allow_missing:
            print("[SKIP] %s not present (older SGLang without Triton FP8 GEMM configs)" % dst_dir)
            return
        raise FileNotFoundError(f"Target GEMM configs directory not found: {dst_dir}")
    cfgs = sorted(src_dir.glob("*device_name=ZW-M890P*.json"))
    if not cfgs:
        if allow_missing:
            print("[SKIP] no ZW-M890P GEMM configs found in %s" % src_dir)
            return
        raise RuntimeError(f"No *device_name=ZW-M890P*.json configs found in {src_dir}")
    for cfg in cfgs:
        shutil.copy2(str(cfg), str(dst_dir / cfg.name))
    print("[INSTALLED] %d device-keyed ZW-M890P FP8 GEMM configs into %s" % (len(cfgs), dst_dir))
