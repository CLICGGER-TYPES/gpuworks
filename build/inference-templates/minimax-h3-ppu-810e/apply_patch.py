#!/usr/bin/env python3
"""Runtime patches for MiniMax-H3 on T-Head PPU-ZW810E (SM 8.0) with SGLang 1.0.0.

Patches applied idempotently at container startup:
1. flash_attention_v3.py: fall back to native flash_attn 2.8.2 when sgl_fa3 is
   absent on SM 8.0 PPU devices.
2. minimax_h3_vae_cuda_opt.py: bypass SDPBackend.CUDNN_ATTENTION when cuDNN SDPA
   is disabled, avoiding 36 per-request RuntimeError warnings on PPU.
3. video_adapter.py: synthesize canonical MiniMax-H3 task/target/conditions from
   standard OpenAI /v1/videos multipart fields (size, seconds, aspect_ratio,
   input_reference) when native task/target are omitted, and apply
   GPUWORKS_H3_DEFAULT_STEPS when num_inference_steps is omitted. Explicit
   native MiniMax-H3 requests pass through unchanged.
"""
from __future__ import annotations

import pathlib
import sys


def _patch_file(path: pathlib.Path, marker: str, target: str, replacement: str) -> str:
    src = path.read_text(encoding="utf-8")
    if marker in src:
        return "already_patched"
    if target not in src:
        raise RuntimeError(f"Anchor not found in {path}: {target[:120]!r}")
    path.write_text(src.replace(target, replacement, 1), encoding="utf-8")
    return "patched"


def patch_flash_attention_v3(sglang_root: pathlib.Path) -> str:
    path = sglang_root / "kernels" / "ops" / "attention" / "flash_attention_v3.py"
    marker = "# [gpuworks-ppu-fa2-fallback]"
    target = """    if torch.version.cuda is not None and torch.version.cuda >= "12.3":
        arch = current_arch()
        return arch.is_sm(9) or arch.is_sm(8)"""
    replacement = """    if torch.version.cuda is not None and torch.version.cuda >= "12.3":
        # [gpuworks-ppu-fa2-fallback] Fall back to native flash_attn 2.x when sgl_fa3 is absent.
        import importlib.util
        if importlib.util.find_spec("sgl_fa3") is None:
            return False
        arch = current_arch()
        return arch.is_sm(9) or arch.is_sm(8)"""
    return _patch_file(path, marker, target, replacement)


def patch_vae_cuda_opt(sglang_root: pathlib.Path) -> str:
    path = (
        sglang_root
        / "multimodal_gen"
        / "runtime"
        / "models"
        / "vaes"
        / "minimax_h3_vae_cuda_opt.py"
    )
    marker = "# [gpuworks-ppu-vae-sdpa]"
    target = """def _cudnn_attention(self, query, key, value):
    if not self._sgl_cudnn_failed:"""
    replacement = """def _cudnn_attention(self, query, key, value):
    # [gpuworks-ppu-vae-sdpa] Skip cuDNN SDPA when disabled globally on PPU.
    if not torch.backends.cuda.cudnn_sdp_enabled():
        self._sgl_cudnn_failed = True
    if not self._sgl_cudnn_failed:"""
    return _patch_file(path, marker, target, replacement)


_OPENAI_COMPAT_HELPER = '''
# [gpuworks-h3-openai-compat]
def _gw_resolve_aspect_ratio(width: int, height: int, explicit: str | None) -> str:
    if explicit and isinstance(explicit, str) and ":" in explicit:
        return explicit.strip()
    if width <= 0 or height <= 0:
        return "16:9"
    ratio = width / height
    candidates = [
        ("16:9", 16.0 / 9.0),
        ("9:16", 9.0 / 16.0),
        ("4:3", 4.0 / 3.0),
        ("3:4", 3.0 / 4.0),
        ("1:1", 1.0),
        ("21:9", 21.0 / 9.0),
    ]
    return min(candidates, key=lambda item: abs(item[1] - ratio))[0]


def _gw_parse_size(size_val: Any) -> tuple[int, int] | None:
    if not isinstance(size_val, str) or "x" not in size_val.lower():
        return None
    parts = size_val.lower().split("x", 1)
    try:
        w, h = int(parts[0].strip()), int(parts[1].strip())
    except ValueError:
        return None
    if w <= 0 or h <= 0:
        return None
    return (w, h)


def _gw_synthesize_h3_fields(
    request: VideoGenerationsRequest,
    kwargs: dict[str, Any],
) -> tuple[str | None, dict[str, Any] | None, list[dict[str, Any]] | None]:
    import os

    extras = request.model_extra or {}
    task = _parse_extra_value(extras.get("task"))
    target = _parse_extra_value(extras.get("target"))
    conditions = _parse_extra_value(extras.get("conditions"))

    # Resolve image condition from standard OpenAI input_reference / image_path when needed.
    img_ref = kwargs.get("image_path") or getattr(request, "input_reference", None)
    if isinstance(img_ref, (list, tuple)):
        img_ref = img_ref[0] if img_ref else None

    if task is None:
        task = "fl2va" if img_ref else "t2va"

    if target is None:
        parsed_size = _gw_parse_size(getattr(request, "size", None))
        explicit_ar = _parse_extra_value(extras.get("aspect_ratio"))
        if parsed_size is not None:
            w, h = parsed_size
            short_edge = min(w, h)
            aspect_ratio = _gw_resolve_aspect_ratio(w, h, explicit_ar)
        else:
            short_edge = 768
            aspect_ratio = _gw_resolve_aspect_ratio(16, 9, explicit_ar)
        sec_raw = getattr(request, "seconds", None)
        try:
            duration = float(sec_raw) if sec_raw is not None else 5.0
        except (TypeError, ValueError):
            duration = 5.0
        duration = max(4.0, min(15.0, duration))
        target = {
            "short_edge": int(short_edge),
            "aspect_ratio": aspect_ratio,
            "duration_seconds": duration,
        }

    if conditions is None and img_ref and task == "fl2va":
        conditions = [
            {
                "type": "image",
                "uri": str(img_ref),
                "role": "keyframe",
                "frame_index": 0,
            }
        ]

    if kwargs.get("num_inference_steps") is None:
        env_steps = os.environ.get("GPUWORKS_H3_DEFAULT_STEPS", "").strip()
        if env_steps:
            try:
                steps_int = int(env_steps)
                if steps_int > 0:
                    kwargs["num_inference_steps"] = steps_int
            except ValueError:
                pass

    return task, target, conditions
'''


def patch_video_adapter(sglang_root: pathlib.Path) -> str:
    path = (
        sglang_root
        / "multimodal_gen"
        / "runtime"
        / "pipelines_core"
        / "stages"
        / "model_specific_stages"
        / "minimax_h3"
        / "video_adapter.py"
    )
    marker = "# [gpuworks-h3-openai-compat]"
    src = path.read_text(encoding="utf-8")
    if marker in src:
        return "already_patched"

    helper_anchor = "class MiniMaxH3VideoModelAdapter:"
    if helper_anchor not in src:
        raise RuntimeError(f"Helper anchor not found in {path}")
    src = src.replace(helper_anchor, _OPENAI_COMPAT_HELPER + "\n\n" + helper_anchor, 1)

    lower_target = '''        kwargs.update(
            {
                "audio_flow_shift": self._positive_finite_extra(
                    request, "audio_flow_shift"
                ),
                "task": canonical_minimax_h3_task(
                    _parse_extra_value(_extra_value(request, "task"))
                ),
                "conditions": _parse_extra_value(_extra_value(request, "conditions")),
                "target": _parse_extra_value(_extra_value(request, "target")),'''
    lower_repl = '''        _gw_task, _gw_target, _gw_conditions = _gw_synthesize_h3_fields(request, kwargs)
        if _gw_conditions is not None and _extra_value(request, "conditions") is None:
            kwargs.pop("image_path", None)
        kwargs.update(
            {
                "audio_flow_shift": self._positive_finite_extra(
                    request, "audio_flow_shift"
                ),
                "task": canonical_minimax_h3_task(_gw_task),
                "conditions": _gw_conditions,
                "target": _gw_target,'''
    if lower_target not in src:
        raise RuntimeError(f"lower_video_request_kwargs anchor not found in {path}")
    src = src.replace(lower_target, lower_repl, 1)

    validate_target = '''        extras = request.model_extra or {}
        self.validate_task_gate(extras.get("task"), provided="task" in extras)'''
    validate_repl = '''        extras = request.model_extra or {}
        if "task" in extras:
            self.validate_task_gate(extras.get("task"), provided=True)'''
    if validate_target not in src:
        raise RuntimeError(f"validate_transport_options anchor not found in {path}")
    src = src.replace(validate_target, validate_repl, 1)

    path.write_text(src, encoding="utf-8")
    return "patched"


def apply_all(sglang_root: pathlib.Path) -> dict[str, str]:
    return {
        "flash_attention_v3": patch_flash_attention_v3(sglang_root),
        "vae_cuda_opt": patch_vae_cuda_opt(sglang_root),
        "video_adapter": patch_video_adapter(sglang_root),
    }


def main() -> None:
    if len(sys.argv) > 1:
        root = pathlib.Path(sys.argv[1])
    else:
        import sglang

        root = pathlib.Path(sglang.__file__).parent
    results = apply_all(root)
    for name, status in results.items():
        print(f"[minimax-h3-ppu-810e] {name}: {status}")


if __name__ == "__main__":
    main()
