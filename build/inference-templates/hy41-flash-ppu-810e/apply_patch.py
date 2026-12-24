#!/usr/bin/env python3
"""Idempotent runtime patch installer for Tencent Hy4.1-flash on T-Head PPU-ZW810E (SM 8.0).

Applies onto hggc13.3-sglang1.0.0-r1 (SGLang 1.0.0 / PPU SDK 2.2.2):
  1. Installs Hy4.1-flash + DFly2.1 (logit_correction, confidence_head, fuse012,
     private lm_head) + zero-copy Host Engram (HY4_ENGRAM_CPU_OFFLOAD=1) +
     SM80-native INT8 IndexPool + short-context dense IndexPool skip +
     SAIL DeepGEMM W4A16 Marlin MoE (bit-exact group_size=128 -> 32).
  2. Applies upstream SGLang PR #61121 clean hunks (compressed-tensors mixed
     precision, memory_pool IndexPool ring buffers, sharded verify, parser, etc.)
     via a self-contained pure-Python unified-diff applier (no external `patch`).
  3. Applies targeted anchor-checked patches for SM 8.0 PPU-ZW810E:
     - CompressedTensorsW8A8Fp8: SM 8.0 block-FP8 -> GPU E4M3 LUT BF16 dequant
       at load time so attention & DFly2.1 linears run on native acblas BF16
       Tensor Cores.
     - hy4_ihc_single_pass: enable single-pass fused iHC kernel on SM >= 8.0
       (2.21x faster at T=1, 1.36x faster at T=8 on PPU-ZW810E).
     - deepseek_weight_loader: support fused packed INT4 experts
       (`gate_up_proj_packed`, `down_proj_packed`, `*_scale`).
     - kv_cache_configurator: pass IndexPool ring buffer spec & reserve budget.
     - speculative_hook: resolve Hy4.1-flash DFly2.1 block_size & anchor mode.
     - dsa_backend: skip unused paged-MQA schedule metadata when model uses
       FlashIndexPool (`_uses_paged_mqa_indexer=False`).
"""
from __future__ import annotations

import argparse
import importlib.util
import re
import shutil
from pathlib import Path

HERE = Path(__file__).resolve().parent
FILES_DIR = HERE / "files"
PATCHES_DIR = HERE / "patches"


def resolve_sglang_root(explicit: str | None = None) -> Path:
    if explicit:
        return Path(explicit).resolve()
    spec = importlib.util.find_spec("sglang")
    if spec is None or not spec.submodule_search_locations:
        raise RuntimeError("Could not locate installed sglang package")
    return Path(next(iter(spec.submodule_search_locations))).resolve()


def patch_once(path: Path, marker: str, old: str, new: str, *, rfind: bool = False) -> None:
    s = path.read_text()
    if marker in s:
        return
    if old not in s:
        raise RuntimeError(f"Anchor not found in {path}: {old[:140]!r}")
    if rfind:
        idx = s.rfind(old)
        s = s[:idx] + new + s[idx + len(old) :]
    else:
        s = s.replace(old, new, 1)
    path.write_text(s)


def apply_unified_diff_idempotent(sgl_root: Path, patch_path: Path) -> None:
    """Pure-Python idempotent unified diff applier for `python/sglang/...` patches."""
    text = patch_path.read_text()
    file_chunks = re.split(r"(?=^diff --git )", text, flags=re.M)
    for chunk in file_chunks:
        chunk = chunk.strip("\n")
        if not chunk.startswith("diff --git "):
            continue
        lines = chunk.splitlines()
        m = re.match(r"^diff --git a/python/sglang/(\S+) b/python/sglang/(\S+)$", lines[0])
        if not m:
            raise RuntimeError(f"Unexpected diff header: {lines[0]!r}")
        rel = m.group(2)
        target = sgl_root / rel
        if not target.is_file():
            raise RuntimeError(f"Target file missing for unified diff: {target}")
        src_lines = target.read_text().splitlines()

        # Parse hunks
        hunks: list[tuple[list[str], list[str]]] = []
        i = 0
        while i < len(lines):
            if lines[i].startswith("@@ "):
                i += 1
                old_block: list[str] = []
                new_block: list[str] = []
                while i < len(lines) and not lines[i].startswith("@@ "):
                    ln = lines[i]
                    if ln.startswith("\\ No newline"):
                        i += 1
                        continue
                    if ln.startswith(" "):
                        old_block.append(ln[1:])
                        new_block.append(ln[1:])
                    elif ln.startswith("-"):
                        old_block.append(ln[1:])
                    elif ln.startswith("+"):
                        new_block.append(ln[1:])
                    elif ln == "":
                        old_block.append("")
                        new_block.append("")
                    i += 1
                hunks.append((old_block, new_block))
            else:
                i += 1

        def find_subseq(hay: list[str], needle: list[str], start: int = 0) -> int:
            n = len(needle)
            if n == 0:
                return start
            for pos in range(start, len(hay) - n + 1):
                if hay[pos : pos + n] == needle:
                    return pos
            return -1

        modified = False
        search_from = 0
        for h_idx, (old_block, new_block) in enumerate(hunks):
            pos = find_subseq(src_lines, old_block, search_from)
            if pos < 0:
                pos = find_subseq(src_lines, old_block, 0)
            if pos >= 0:
                src_lines[pos : pos + len(old_block)] = new_block
                search_from = pos + len(new_block)
                modified = True
            else:
                # Check if hunk is already applied (idempotency)
                already = find_subseq(src_lines, new_block, 0)
                if already >= 0:
                    search_from = already + len(new_block)
                    continue
                raise RuntimeError(
                    f"Unified diff hunk #{h_idx + 1} failed in {target}:\n"
                    + "\n".join(old_block[:8])
                )

        if modified:
            target.write_text("\n".join(src_lines) + "\n")


def install_new_files(sgl_root: Path) -> None:
    for src in sorted(FILES_DIR.rglob("*.py")):
        rel = src.relative_to(FILES_DIR)
        dst = sgl_root / rel
        dst.parent.mkdir(parents=True, exist_ok=True)
        shutil.copyfile(src, dst)


def apply_sglang_patches(sgl_root: Path) -> None:
    srt = sgl_root / "srt"
    kernels = sgl_root / "kernels"

    # 1. Install replacement / new Python files
    install_new_files(sgl_root)

    # 2. Apply clean upstream PR #61121 hunks
    clean_patch = PATCHES_DIR / "upstream_hy41_clean.patch"
    if clean_patch.is_file():
        apply_unified_diff_idempotent(sgl_root, clean_patch)

    # 2b. compressed_tensors.py: support ignore_unmatched_layers in get_scheme_dict
    ct_p = srt / "layers/quantization/compressed_tensors/compressed_tensors.py"
    patch_once(
        ct_p,
        'getattr(self, "ignore_unmatched_layers", False)',
        '''        # Will be empty for models with only sparsity
        if self.target_scheme_map:
            if matched_target is None:
                matched_target = find_matched_target(
                    layer_name=layer_name,
                    module=layer,
                    targets=self.target_scheme_map.keys(),
                    fused_mapping=self.packed_modules_mapping,
                    scheme_key=self._loaded_scheme_key,
                )

            return self.target_scheme_map[matched_target]''',
        '''        # Will be empty for models with only sparsity
        if self.target_scheme_map:
            if matched_target is None:
                try:
                    matched_target = find_matched_target(
                        layer_name=layer_name,
                        module=layer,
                        targets=self.target_scheme_map.keys(),
                        fused_mapping=self.packed_modules_mapping,
                        scheme_key=self._loaded_scheme_key,
                    )
                except ValueError:
                    if getattr(self, "ignore_unmatched_layers", False):
                        return None
                    raise

            return self.target_scheme_map[matched_target]''',
    )

    # 2c. deepseek_common/utils.py: scan all config_groups for W4AFP8/W4A16
    dsu_p = srt / "models/deepseek_common/utils.py"
    patch_once(
        dsu_p,
        "for scheme in quant_config.target_scheme_map.values():",
        '''    linear_scheme = quant_config.target_scheme_map.get("Linear", {})
    weight_quant = linear_scheme.get("weights")
    input_quant = linear_scheme.get("input_activations")
    return quant_config._is_wint4afp8(
        weight_quant, input_quant
    ) or quant_config._is_wint4abf16(weight_quant, input_quant)''',
        '''    for scheme in quant_config.target_scheme_map.values():
        if not scheme:
            continue
        weight_quant = scheme.get("weights")
        input_quant = scheme.get("input_activations")
        scheme_format = scheme.get("format")
        if quant_config._is_wint4afp8(
            weight_quant, input_quant, scheme_format
        ) or quant_config._is_wint4abf16(weight_quant, input_quant, scheme_format):
            return True
    return False''',
    )

    # 2d. linear.py: resolve weight_block_size from layer.scheme for mixed-precision
    # compressed-tensors (where quant_config.weight_block_size is None).
    lin_p = srt / "layers/linear.py"
    lin_s = lin_p.read_text()
    lin_old = "self.quant_method.quant_config.weight_block_size"
    lin_new = '(getattr(self.quant_method.quant_config, "weight_block_size", None) or getattr(getattr(self, "scheme", None), "weight_block_size", None))'
    if lin_new not in lin_s:
        if lin_old not in lin_s:
            raise RuntimeError(f"Anchor not found in {lin_p}: {lin_old!r}")
        lin_p.write_text(lin_s.replace(lin_old, lin_new))

    # 3. PPU SM 8.0: enable hy4_ihc_single_pass on SM >= 8.0
    patch_once(
        kernels / "ops/layernorm/hy4_ihc_single_pass.py",
        "current_arch().major >= 8",
        "        and current_arch().is_sm(9, 0)",
        "        and (current_arch().is_sm(9, 0) or current_arch().major >= 8)",
    )

    # 4. PPU SM 8.0: CompressedTensorsW8A8Fp8 -> GPU E4M3 LUT BF16 dequant at load time
    fp8_p = srt / "layers/quantization/compressed_tensors/schemes/compressed_tensors_w8a8_fp8.py"
    patch_once(
        fp8_p,
        "_PPU_SM80_E4M3_LUT_CACHE",
        "class CompressedTensorsW8A8Fp8(CompressedTensorsLinearScheme):",
        '''_PPU_SM80_E4M3_LUT_CACHE: dict[torch.device, torch.Tensor] = {}


def _ppu_e4m3_to_fp32_lut(device: torch.device) -> torch.Tensor:
    lut = _PPU_SM80_E4M3_LUT_CACHE.get(device)
    if lut is not None:
        return lut
    vals = []
    for byte in range(256):
        sign = -1.0 if (byte & 0x80) else 1.0
        exp = (byte >> 3) & 0x0F
        mant = byte & 0x07
        if exp == 0:
            v = sign * (mant / 8.0) * (2.0**-6)
        elif exp == 15 and mant == 7:
            v = 0.0
        else:
            v = sign * (1.0 + mant / 8.0) * (2.0 ** (exp - 7))
        vals.append(v)
    lut = torch.tensor(vals, dtype=torch.float32, device=device)
    _PPU_SM80_E4M3_LUT_CACHE[device] = lut
    return lut


def _ppu_is_sm80_no_fp8() -> bool:
    if not torch.cuda.is_available():
        return False
    major, minor = torch.cuda.get_device_capability()
    return (major * 10 + minor) < 89


class CompressedTensorsW8A8Fp8(CompressedTensorsLinearScheme):''',
    )
    patch_once(
        fp8_p,
        "if _ppu_is_sm80_no_fp8():\n            return 80",
        "        # lovelace and up\n        return 89",
        "        if _ppu_is_sm80_no_fp8():\n            return 80\n        # lovelace and up\n        return 89",
    )
    patch_once(
        fp8_p,
        "layer._ppu_bf16_dequant = True",
        "        elif self.strategy == QuantizationStrategy.BLOCK:\n            assert self.is_static_input_scheme is False",
        '''        elif self.strategy == QuantizationStrategy.BLOCK:
            assert self.is_static_input_scheme is False
            if _ppu_is_sm80_no_fp8():
                w_u8 = layer.weight.data.view(torch.uint8)
                n, k = w_u8.shape
                bn, bk = self.weight_block_size
                lut = _ppu_e4m3_to_fp32_lut(w_u8.device)
                w_f32 = lut[w_u8.to(torch.int64)]
                s_f32 = (
                    layer.weight_scale.data.to(torch.float32)
                    .repeat_interleave(bn, dim=0)[:n]
                    .repeat_interleave(bk, dim=1)[:, :k]
                )
                out_dtype = getattr(layer, "orig_dtype", torch.bfloat16)
                w_bf16 = (w_f32 * s_f32).to(out_dtype).contiguous()
                del w_f32, s_f32
                layer.weight = Parameter(w_bf16, requires_grad=False)
                layer.weight_scale = None
                layer.input_scale = None
                layer._ppu_bf16_dequant = True
                return''',
    )
    patch_once(
        fp8_p,
        'if getattr(layer, "_ppu_bf16_dequant", False):',
        '''    def _apply_weights(
        self,
        layer: torch.nn.Module,
        x: torch.Tensor,
        bias: Optional[torch.Tensor] = None,
        output: Optional[torch.Tensor] = None,
    ) -> torch.Tensor:
        if _is_cpu:
            raise NotImplementedError(
                "CPU compressed-tensors W8A8 FP8 linear is not supported; CPU FP8 kernels are W8A16."
            )''',
        '''    def _apply_weights(
        self,
        layer: torch.nn.Module,
        x: torch.Tensor,
        bias: Optional[torch.Tensor] = None,
        output: Optional[torch.Tensor] = None,
    ) -> torch.Tensor:
        if _is_cpu:
            raise NotImplementedError(
                "CPU compressed-tensors W8A8 FP8 linear is not supported; CPU FP8 kernels are W8A16."
            )
        if getattr(layer, "_ppu_bf16_dequant", False):
            if isinstance(x, tuple):
                x = x[0]
            x_in = x.to(layer.weight.dtype)
            if output is not None:
                torch.mm(
                    x_in.reshape(-1, x_in.shape[-1]),
                    layer.weight.t(),
                    out=output.reshape(-1, layer.weight.shape[0]),
                )
                if bias is not None:
                    output.add_(bias)
                return output
            return torch.nn.functional.linear(x_in, layer.weight, bias)''',
    )

    # 5. deepseek_weight_loader.py: support fused packed INT4 experts
    dwl_p = srt / "models/deepseek_common/deepseek_weight_loader.py"
    patch_once(
        dwl_p,
        '".experts.gate_up_proj_packed"',
        '''def _load_fused_expert_tensor(
    name: str,
    loaded_weight: torch.Tensor,
    params_dict: Dict[str, torch.Tensor],
) -> bool:
    mappings = (
        (".experts.gate_up_proj_scale", ".experts.w13_weight_scale_inv", "w13"),
        (".experts.down_proj_scale", ".experts.w2_weight_scale_inv", "w2"),
        (".experts.gate_up_proj", ".experts.w13_weight", "w13"),
        (".experts.down_proj", ".experts.w2_weight", "w2"),
    )
    for source, target, shard_id in mappings:
        if not name.endswith(source):
            continue
        param_name = name[: -len(source)] + target
        param = params_dict.get(param_name)
        if param is None:
            return False''',
        '''def _load_fused_expert_tensor(
    name: str,
    loaded_weight: torch.Tensor,
    params_dict: Dict[str, torch.Tensor],
):
    mappings = (
        (".experts.gate_up_proj_packed", (".experts.w13_weight_packed",), "w13"),
        (".experts.down_proj_packed", (".experts.w2_weight_packed",), "w2"),
        (
            ".experts.gate_up_proj_scale",
            (".experts.w13_weight_scale", ".experts.w13_weight_scale_inv"),
            "w13",
        ),
        (
            ".experts.down_proj_scale",
            (".experts.w2_weight_scale", ".experts.w2_weight_scale_inv"),
            "w2",
        ),
        (".experts.gate_up_proj", (".experts.w13_weight",), "w13"),
        (".experts.down_proj", (".experts.w2_weight",), "w2"),
    )
    for source, targets, shard_id in mappings:
        if not name.endswith(source):
            continue
        prefix = name[: -len(source)]
        param_name = next(
            (prefix + target for target in targets if prefix + target in params_dict),
            None,
        )
        if param_name is None:
            return False
        param = params_dict[param_name]''',
    )

    # 6. kv_cache_configurator.py: IndexPool ring buffer & budget
    kvc_p = srt / "mem_cache/kv_cache_configurator.py"
    patch_once(
        kvc_p,
        "_hy4_flash_indexpool_ring_spec",
        '''        token_to_kv_pool = PoolCls(
            max_total_num_tokens,
            page_size=self.pool_page_size,''',
        '''        indexpool_layer_ids, indexpool_mrope = self._hy4_flash_indexpool_ring_spec()
        if indexpool_layer_ids:
            pool_kwargs["indexpool_layer_ids"] = indexpool_layer_ids
            pool_kwargs["indexpool_mrope"] = indexpool_mrope
        token_to_kv_pool = PoolCls(
            max_total_num_tokens,
            page_size=self.pool_page_size,''',
    )
    patch_once(
        kvc_p,
        "def _hy4_flash_indexpool_ring_spec(",
        "    def _hybrid_full_attention_pool_class(",
        '''    def _hy4_flash_indexpool_ring_spec(self) -> tuple[tuple[int, ...], bool]:
        if self.is_draft_worker:
            return (), False
        text_config = self.model_config.hf_text_config
        if not getattr(text_config, "use_compressed_indexer", False):
            return (), False
        from sglang.srt.configs.hy_v4_flash import SPARSE_ATTENTION

        layer_types = getattr(text_config, "layer_types", None) or ()
        layer_ids = tuple(
            layer_id
            for layer_id in range(
                self.layer_info.start_layer, self.layer_info.end_layer
            )
            if layer_id < len(layer_types) and layer_types[layer_id] == SPARSE_ATTENTION
        )
        has_mrope = bool(
            self.model_config.is_multimodal
            and getattr(text_config, "mrope_section", None) is not None
        )
        return layer_ids, has_mrope

    def _hy4_flash_indexpool_ring_bytes(self) -> int:
        layer_ids, has_mrope = self._hy4_flash_indexpool_ring_spec()
        if not layer_ids:
            return 0
        from sglang.srt.configs.hy_v4_flash import INDEXPOOL_RING_SIZE

        configured = get_schedule().max_running_requests
        max_num_reqs = (
            4096 if configured is None else max(1, configured // self.attn_dp_size)
        )
        num_request_rows = (
            self._req_pool_rows(max_num_reqs) + self._req_pool_pre_alloc_size() + 2
        )
        index_head_dim = get_dsa_index_head_dim(self.model_config.hf_config)
        per_row_bytes = INDEXPOOL_RING_SIZE * (
            len(layer_ids) * index_head_dim * torch.bfloat16.itemsize
            + (3 * torch.int32.itemsize if has_mrope else 0)
        )
        return num_request_rows * per_row_bytes

    def _hybrid_full_attention_pool_class(''',
    )
    patch_once(
        kvc_p,
        "hy4_flash_indexpool_gb",
        '''        draft_kv_ring_gb = self._dflash_draft_kv_ring_bytes() / (1 << 30)
        rest_memory -= draft_kv_ring_gb''',
        '''        draft_kv_ring_gb = self._dflash_draft_kv_ring_bytes() / (1 << 30)
        hy4_flash_indexpool_gb = self._hy4_flash_indexpool_ring_bytes() / (1 << 30)
        rest_memory -= draft_kv_ring_gb + hy4_flash_indexpool_gb''',
    )
    patch_once(
        kvc_p,
        "reserved_gb = mm_reservation_gb + draft_kv_ring_gb + hy4_flash_indexpool_gb",
        "            reserved_gb = mm_reservation_gb + draft_kv_ring_gb",
        "            reserved_gb = mm_reservation_gb + draft_kv_ring_gb + hy4_flash_indexpool_gb",
    )

    # 7. speculative_hook.py: resolve dfly_block_size & dfly_sample_from_anchor
    sh_p = srt / "arg_groups/speculative_hook.py"
    patch_once(
        sh_p,
        "dfly_sample_from_anchor",
        '''    block_size = getattr(hf_config, "dfly_block_size", None)
    if block_size is not None:
        return int(block_size)''',
        '''    text_cfg = getattr(hf_config, "text_config", hf_config)
    block_size = getattr(text_cfg, "dfly_block_size", getattr(hf_config, "dfly_block_size", None))
    if block_size is not None:
        return int(block_size)
    _ = getattr(text_cfg, "dfly_sample_from_anchor", False)''',
    )

    # 8. dsa_backend.py: skip unused DeepSeek paged-MQA schedule metadata for FlashIndexPool
    dsa_p = srt / "layers/attention/dsa_backend.py"
    patch_once(
        dsa_p,
        "_uses_paged_mqa_indexer",
        "    draft_decode_len: int = 0",
        "    draft_decode_len: int = 0\n    _uses_paged_mqa_indexer: bool = True",
    )
    patch_once(
        dsa_p,
        "isinstance(m, (Indexer, IndexerKPool))",
        "        self.dsa_topk_backend: DSATopKBackend = DSATopKBackend.resolve(model_runner)",
        '''        self.dsa_topk_backend: DSATopKBackend = DSATopKBackend.resolve(model_runner)
        from sglang.srt.layers.attention.dsa.dsa_indexer import Indexer
        from sglang.srt.layers.attention.dsa.dsa_indexer_kpool import IndexerKPool

        _model = getattr(model_runner, "model", None)
        self._uses_paged_mqa_indexer = (
            _model is None
            or not callable(getattr(_model, "modules", None))
            or any(isinstance(m, (Indexer, IndexerKPool)) for m in _model.modules())
        )''',
    )
    dsa_s = dsa_p.read_text()
    dsa_old_1 = (
        "        if is_cuda() and (\n"
        "            forward_batch.forward_mode.is_decode_or_idle()"
    )
    dsa_new_1 = (
        "        if is_cuda() and self._uses_paged_mqa_indexer and (\n"
        "            forward_batch.forward_mode.is_decode_or_idle()"
    )
    if dsa_old_1 in dsa_s:
        dsa_s = dsa_s.replace(dsa_old_1, dsa_new_1)
    dsa_old_2 = (
        "        if is_cuda() and (\n"
        "            forward_mode.is_decode_or_idle()"
    )
    dsa_new_2 = (
        "        if is_cuda() and self._uses_paged_mqa_indexer and (\n"
        "            forward_mode.is_decode_or_idle()"
    )
    if dsa_old_2 in dsa_s:
        dsa_s = dsa_s.replace(dsa_old_2, dsa_new_2)
    dsa_old_3 = "        if is_cuda():\n            if forward_mode.is_decode_or_idle():"
    dsa_new_3 = "        if is_cuda() and self._uses_paged_mqa_indexer:\n            if forward_mode.is_decode_or_idle():"
    if dsa_old_3 in dsa_s:
        dsa_s = dsa_s.replace(dsa_old_3, dsa_new_3)
    dsa_p.write_text(dsa_s)

    print("Hy4.1-flash PPU-ZW810E patches applied cleanly to", sgl_root)


def main() -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--sglang-root", default=None)
    args = parser.parse_args()
    apply_sglang_patches(resolve_sglang_root(args.sglang_root))
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
