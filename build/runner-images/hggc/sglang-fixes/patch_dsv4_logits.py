#!/usr/bin/env python3
"""Fix 2A & 2B: DeepSeek-V4.1 final RMSNorm & LogitsProcessor pre-lm_head hidden-state sync."""

import py_compile
import re
from pathlib import Path

from _common import prepare_patch_target

NORM_MARKER = "# [GPUWORKS-HGGC-V4-NORM] (v4.1)"
NORM_OLD_MARKERS = ("# [GPUWORKS-HGGC-FIX2A]", "# [GPUWORKS-HGGC-V4-NORM]")

LOGITS_MARKER = "# [GPUWORKS-HGGC-V4-LOGITS] (v4.1)"
LOGITS_OLD_MARKERS = (
    "# [GPUWORKS-HGGC-FIX2B]",
    "# [GPUWORKS-HGGC-FULL-LOGITS]",
    "# [GPUWORKS-HGGC-V4-LOGITS]",
)


def patch_deepseek_v4(sgl: Path, allow_missing: bool = False, create_backup: bool = True) -> None:
    path = sgl / "srt/models/deepseek_v4.py"
    if not path.is_file():
        if allow_missing:
            print("[SKIP] %s not present (older SGLang)" % path)
            return
        raise FileNotFoundError(str(path))
    if prepare_patch_target(path, NORM_MARKER, NORM_OLD_MARKERS, create_backup=create_backup):
        print(f"[SKIP] {path} already patched (v4.1)")
        return
    src = path.read_text(encoding="utf-8")

    anchor = '''        else:
            hidden_states = self.hc_head(
                hidden_states, self.hc_head_fn, self.hc_head_scale, self.hc_head_base
            )
        hidden_states = self.norm(hidden_states)'''

    repl = '''        else:
            hidden_states = self.hc_head(
                hidden_states, self.hc_head_fn, self.hc_head_scale, self.hc_head_base
            )
        # [GPUWORKS-HGGC-V4-NORM] (v4.1) FP32 final RMSNorm (default ON) + opt-in Rank-0 TP broadcast
        # SGLANG_DSV4_SAFE_NORM_BCAST defaults to "0" and is decoupled from SGLANG_LOGITS_SYNC_HIDDEN (default "1").
        import os as _os_hggc
        if _os_hggc.environ.get("SGLANG_DSV4_SAFE_FINAL_NORM", "1") != "0":
            _x32 = hidden_states.float()
            _eps = getattr(self.norm, "variance_epsilon", getattr(self.norm, "eps", 1e-6))
            _inv = torch.rsqrt(_x32.pow(2).mean(dim=-1, keepdim=True) + _eps)
            hidden_states = (_x32 * _inv * self.norm.weight.float()).to(hidden_states.dtype).contiguous()
            if _os_hggc.environ.get("SGLANG_DSV4_SAFE_NORM_BCAST", "0") == "1":
                _par_hggc = get_parallel()
                _tp_g = _par_hggc.tp_group
                _fm_hggc = forward_batch.forward_mode
                if (
                    _tp_g.world_size > 1
                    and (_fm_hggc.is_decode_or_idle() or _fm_hggc.is_target_verify())
                    and getattr(forward_batch, "attn_cp_metadata", None) is None
                    and getattr(_par_hggc, "attn_dp_size", 1) == 1
                    and not getattr(_par_hggc, "enable_dp_lm_head", False)
                ):
                    torch.distributed.broadcast(
                        hidden_states, src=_tp_g.ranks[0], group=_tp_g.device_group
                    )
        else:
            hidden_states = self.norm(hidden_states)'''

    if src.count(anchor) != 1:
        raise RuntimeError(f"Expected exactly 1 final norm anchor in {path}, found {src.count(anchor)}")
    src = src.replace(anchor, repl, 1)
    path.write_text(src, encoding="utf-8")
    py_compile.compile(str(path), doraise=True)
    print(f"[PATCHED] Fix 2A v4.1 (FP32 final norm + decoupled opt-in norm bcast) applied to {path} + py_compile OK")


def patch_logits_processor(sgl: Path, allow_missing: bool = False, create_backup: bool = True) -> None:
    path = sgl / "srt/layers/logits_processor.py"
    if not path.is_file():
        if allow_missing:
            print("[SKIP] %s not present (older SGLang)" % path)
            return
        raise FileNotFoundError(str(path))
    if prepare_patch_target(path, LOGITS_MARKER, LOGITS_OLD_MARKERS, create_backup=create_backup):
        print(f"[SKIP] {path} already patched (v4.1 Full-Vocab Logits Guard)")
        return
    src = path.read_text(encoding="utf-8")

    init_anchor = '''        self.final_logit_softcapping = getattr(
            self.config, "final_logit_softcapping", None
        )'''

    init_repl = '''        # [GPUWORKS-HGGC-V4-LOGITS] (v4.1) Lossless full-vocabulary fixes (0 hardcoded token IDs):
        #   1) SGLANG_LOGITS_SYNC_HIDDEN (default 1, independent of SGLANG_DSV4_SAFE_NORM_BCAST):
        #      CP/DP/DSPARK-safe Rank-0 broadcast RIGHT BEFORE _compute_lm_head
        #   2) SGLANG_DISABLE_MULTIMEM_LOGITS_AG (default 1): disables MultimemAllGatherer(skip_entry_sync=True)
        #   3) SGLANG_FORCE_FP32_LM_HEAD (default 0): opt-in TRUE FP32 torch.matmul(fp32, fp32)
        #   4) SGLANG_DISABLE_DEFER_VERIFY_GATHER (default 0): opt-in bypass of deferred sharded_verify gather
        #   5) SGLANG_LOGITS_DEBUG_PROBE / SGLANG_DEBUG_057_PROBE (default 0): rank-consistent diagnostic logging
        import os as _os_hggc
        if _os_hggc.environ.get("SGLANG_DISABLE_MULTIMEM_LOGITS_AG", "1") != "0":
            enable_multimem_all_gather = False
        self._force_true_fp32_lm_head_hggc = _os_hggc.environ.get("SGLANG_FORCE_FP32_LM_HEAD", "0") == "1"
        if self._force_true_fp32_lm_head_hggc:
            self.use_fp32_lm_head = True
        self._sync_hidden_before_lm_head_hggc = (
            _os_hggc.environ.get("SGLANG_LOGITS_SYNC_HIDDEN", "1") != "0"
        )
        self._disable_defer_verify_hggc = _os_hggc.environ.get("SGLANG_DISABLE_DEFER_VERIFY_GATHER", "0") == "1"
        self._debug_logits_probe = (
            _os_hggc.environ.get("SGLANG_LOGITS_DEBUG_PROBE", "0") == "1"
            or _os_hggc.environ.get("SGLANG_DEBUG_057_PROBE", "0") == "1"
        )
        self._debug_logits_probe_max_steps = int(
            _os_hggc.environ.get(
                "SGLANG_LOGITS_DEBUG_PROBE_MAX_STEPS",
                _os_hggc.environ.get("SGLANG_DEBUG_057_PROBE_MAX_STEPS", "200"),
            )
        )
        self._debug_logits_probe_count = 0
        self._debug_logits_diverge_count = 0
        # Optional emergency opt-in token ban (empty by default; excludes raw UTF-8 continuation bytes 123/124/125)
        _ban_raw = (_os_hggc.environ.get("SGLANG_BANNED_TOKEN_IDS", "") or "").strip()
        self._ban_token_ids_hggc = [int(x) for x in _ban_raw.split(",") if x.strip()] if _ban_raw else []
        self._ban_bias_cache_hggc = {}
        self.final_logit_softcapping = getattr(
            self.config, "final_logit_softcapping", None
        )'''

    pre_lm_anchor = '''        with get_forward().scoped(lora_batch_layout=lora_batch_layout):
            logits = self._compute_lm_head(
                hidden_states, lm_head, embedding_bias, out=logits_buffer
            )'''

    pre_lm_repl = '''        if getattr(self, "_sync_hidden_before_lm_head_hggc", False) and self.do_tensor_parallel_all_gather:
            _par_hggc = get_parallel()
            _g_hggc = _par_hggc.attn_tp_group if self.use_attn_tp_group else _par_hggc.tp_group
            if _g_hggc.world_size > 1:
                if (
                    getattr(self, "_debug_logits_probe", False)
                    and not torch.cuda.is_current_stream_capturing()
                    and self._debug_logits_probe_count < getattr(self, "_debug_logits_probe_max_steps", 200)
                ):
                    _ref_hggc = hidden_states.contiguous().clone()
                    torch.distributed.broadcast(_ref_hggc, src=_g_hggc.ranks[0], group=_g_hggc.device_group)
                    _hdiff = (
                        float((hidden_states.float() - _ref_hggc.float()).abs().max().item())
                        if hidden_states.numel() > 0
                        else 0.0
                    )
                    _fm_name = getattr(getattr(logits_metadata, "forward_mode", None), "name", "?")
                    if _hdiff > 1e-3:
                        if self._debug_logits_diverge_count < 40:
                            _wmax = (
                                float(lm_head.weight.float().abs().max().item())
                                if (hasattr(lm_head, "weight") and lm_head.weight.numel() > 0)
                                else -1.0
                            )
                            print(f"[HGGC-V4-PROBE][DIVERGE] step={self._debug_logits_probe_count} mode={_fm_name} rank={_g_hggc.rank_in_group} shape={tuple(hidden_states.shape)} hidden_max_diff_vs_r0={_hdiff:.6f} lm_head_w_absmax={_wmax:.4f}", flush=True)
                        self._debug_logits_diverge_count += 1
                    elif self._debug_logits_probe_count < 5 and _g_hggc.rank_in_group in (0, 4):
                        _wmax = (
                            float(lm_head.weight.float().abs().max().item())
                            if (hasattr(lm_head, "weight") and lm_head.weight.numel() > 0)
                            else -1.0
                        )
                        print(f"[HGGC-V4-PROBE][INIT] step={self._debug_logits_probe_count} mode={_fm_name} rank={_g_hggc.rank_in_group} shape={tuple(hidden_states.shape)} hidden_max_diff_vs_r0={_hdiff:.6f} lm_head_w_absmax={_wmax:.4f}", flush=True)
                    self._debug_logits_probe_count += 1
                if not hidden_states.is_contiguous():
                    hidden_states = hidden_states.contiguous()
                torch.distributed.broadcast(hidden_states, src=_g_hggc.ranks[0], group=_g_hggc.device_group)
        elif (
            getattr(self, "_debug_logits_probe", False)
            and self.do_tensor_parallel_all_gather
            and not torch.cuda.is_current_stream_capturing()
            and self._debug_logits_probe_count < getattr(self, "_debug_logits_probe_max_steps", 200)
        ):
            _par_hggc = get_parallel()
            _g_hggc = _par_hggc.attn_tp_group if self.use_attn_tp_group else _par_hggc.tp_group
            if _g_hggc.world_size > 1:
                _ref_hggc = hidden_states.contiguous().clone()
                torch.distributed.broadcast(_ref_hggc, src=_g_hggc.ranks[0], group=_g_hggc.device_group)
                _hdiff = (
                    float((hidden_states.float() - _ref_hggc.float()).abs().max().item())
                    if hidden_states.numel() > 0
                    else 0.0
                )
                _fm_name = getattr(getattr(logits_metadata, "forward_mode", None), "name", "?")
                if _hdiff > 1e-3:
                    if self._debug_logits_diverge_count < 40:
                        _wmax = (
                            float(lm_head.weight.float().abs().max().item())
                            if (hasattr(lm_head, "weight") and lm_head.weight.numel() > 0)
                            else -1.0
                        )
                        print(f"[HGGC-V4-PROBE][DIVERGE] step={self._debug_logits_probe_count} mode={_fm_name} rank={_g_hggc.rank_in_group} shape={tuple(hidden_states.shape)} hidden_max_diff_vs_r0={_hdiff:.6f} lm_head_w_absmax={_wmax:.4f}", flush=True)
                    self._debug_logits_diverge_count += 1
                elif self._debug_logits_probe_count < 5 and _g_hggc.rank_in_group in (0, 4):
                    _wmax = (
                        float(lm_head.weight.float().abs().max().item())
                        if (hasattr(lm_head, "weight") and lm_head.weight.numel() > 0)
                        else -1.0
                    )
                    print(f"[HGGC-V4-PROBE][INIT] step={self._debug_logits_probe_count} mode={_fm_name} rank={_g_hggc.rank_in_group} shape={tuple(hidden_states.shape)} hidden_max_diff_vs_r0={_hdiff:.6f} lm_head_w_absmax={_wmax:.4f}", flush=True)
                self._debug_logits_probe_count += 1
        with get_forward().scoped(lora_batch_layout=lora_batch_layout):
            logits = self._compute_lm_head(
                hidden_states, lm_head, embedding_bias, out=logits_buffer
            )
        if getattr(self, "_debug_logits_probe", False) and not torch.cuda.is_current_stream_capturing() and (self._debug_logits_probe_count <= 5 or self._debug_logits_diverge_count < 40):
            _par_hggc = get_parallel()
            _g_hggc = _par_hggc.attn_tp_group if self.use_attn_tp_group else _par_hggc.tp_group
            _r_hggc = _g_hggc.rank_in_group
            _lmax = float(logits.float().abs().max().item()) if logits.numel() > 0 else 0.0
            _fm_name = getattr(getattr(logits_metadata, "forward_mode", None), "name", "?")
            if _lmax > 25.0:
                print(f"[HGGC-V4-PROBE-LOGITS][SPIKE] step={self._debug_logits_probe_count} mode={_fm_name} rank={_r_hggc} local_logits_absmax={_lmax:.4f} dtype={logits.dtype}", flush=True)
                self._debug_logits_diverge_count += 1
            elif self._debug_logits_probe_count <= 5 and _r_hggc in (0, 4):
                print(f"[HGGC-V4-PROBE-LOGITS][INIT] step={self._debug_logits_probe_count} mode={_fm_name} rank={_r_hggc} local_logits_absmax={_lmax:.4f} dtype={logits.dtype}", flush=True)'''

    defer_anchor = '''            if (
                self.defer_verify_gather
                and logits_metadata.forward_mode.is_target_verify()
            ):'''

    defer_repl = '''            if (
                self.defer_verify_gather
                and not getattr(self, "_disable_defer_verify_hggc", False)
                and logits_metadata.forward_mode.is_target_verify()
            ):'''

    fp32_anchor = '''            if use_mm_out_dtype and (
                self.use_fp32_lm_head or self.use_fp32_lm_head_output
            ):'''

    fp32_repl = '''            if (
                use_mm_out_dtype
                and not getattr(self, "_force_true_fp32_lm_head_hggc", False)
                and (self.use_fp32_lm_head or self.use_fp32_lm_head_output)
            ):'''

    ret_anchor = '''            else:
                logits = lm_head.quant_method.apply(
                    lm_head, hidden_states, embedding_bias
                )
        return logits

    def _gather_dp_attn_hidden_states('''

    ret_repl = '''            else:
                logits = lm_head.quant_method.apply(
                    lm_head, hidden_states, embedding_bias
                )
        if getattr(self, "_ban_token_ids_hggc", None) and hasattr(lm_head, "shard_indices"):
            _si = lm_head.shard_indices
            _w = logits.shape[-1]
            _ck = (logits.device, logits.dtype, _w, int(_si.org_vocab_start_index), int(_si.num_org_elements))
            _bias = self._ban_bias_cache_hggc.get(_ck)
            if _bias is None:
                _s0 = int(_si.org_vocab_start_index)
                _n0 = int(_si.num_org_elements)
                _cols = [tid - _s0 for tid in self._ban_token_ids_hggc if _s0 <= tid < _s0 + _n0 and (tid - _s0) < _w]
                if _cols:
                    _bias = torch.zeros((1, _w), dtype=logits.dtype, device=logits.device)
                    for _c in _cols:
                        _bias[0, _c] = -1.0e4
                else:
                    _bias = False
                self._ban_bias_cache_hggc[_ck] = _bias
            if _bias is not False:
                logits.add_(_bias)
        return logits

    def _gather_dp_attn_hidden_states('''

    required = (init_anchor, pre_lm_anchor, fp32_anchor, ret_anchor)
    if any(src.count(a) != 1 for a in required):
        if allow_missing and "def _compute_lm_head" not in src:
            print("[SKIP] %s lacks _compute_lm_head (older SGLang)" % path)
            return
        bad = [(i, src.count(a)) for i, a in enumerate(required) if src.count(a) != 1]
        raise RuntimeError("Required anchors count mismatch %s in %s" % (bad, path))

    # Verify enable_multimem_all_gather is actually read inside __init__ AFTER init_anchor.
    init_pos = src.find(init_anchor)
    after_init = src[init_pos + len(init_anchor):]
    next_def = after_init.find("\n    def ")
    init_tail = after_init if next_def == -1 else after_init[:next_def]
    if not re.search(r"(?<!\.)\benable_multimem_all_gather\b(?!\s*=(?!=))", init_tail):
        if allow_missing:
            print("[SKIP] %s: enable_multimem_all_gather not consumed after init_anchor" % path)
            return
        raise RuntimeError(
            f"enable_multimem_all_gather is not consumed after self.final_logit_softcapping in {path}; "
            "overriding enable_multimem_all_gather = False would be a dead no-op."
        )

    src = src.replace(init_anchor, init_repl, 1)
    src = src.replace(pre_lm_anchor, pre_lm_repl, 1)
    if src.count(defer_anchor) == 1:
        src = src.replace(defer_anchor, defer_repl, 1)
    elif src.count(defer_anchor) > 1:
        raise RuntimeError(f"Expected at most 1 defer_verify_gather anchor in {path}, found {src.count(defer_anchor)}")
    src = src.replace(fp32_anchor, fp32_repl, 1)
    src = src.replace(ret_anchor, ret_repl, 1)

    path.write_text(src, encoding="utf-8")
    py_compile.compile(str(path), doraise=True)
    print(f"[PATCHED] Fix 2B v4.1 (Pre-lm_head universal sync + rank-consistent probe) applied to {path} + py_compile OK")
