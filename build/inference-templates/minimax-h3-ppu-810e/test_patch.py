#!/usr/bin/env python3
"""Unit tests for minimax-h3-ppu-810e runtime patches and FastH3 LoRA key mapper."""
from __future__ import annotations

import json
import os
import tempfile
import unittest
from pathlib import Path
from types import SimpleNamespace

import apply_patch
import build
import fuse_fasth3

FAKE_FA3 = '''
def _is_fa3_supported() -> bool:
    if torch.version.cuda is not None and torch.version.cuda >= "12.3":
        arch = current_arch()
        return arch.is_sm(9) or arch.is_sm(8)
    return False
'''

FAKE_VAE = '''
def _cudnn_attention(self, query, key, value):
    if not self._sgl_cudnn_failed:
        pass
    return self.attn(query, key, value)
'''

FAKE_VIDEO_ADAPTER = '''
import json
from typing import Any

def _extra_value(request, name):
    return (request.model_extra or {}).get(name)

def _parse_extra_value(value):
    if not isinstance(value, str):
        return value
    try:
        return json.loads(value)
    except Exception:
        return value

def canonical_minimax_h3_task(task):
    return task

class VideoGenerationsRequest:
    pass

class MiniMaxH3VideoModelAdapter:
    def validate_task_gate(self, task, *, provided):
        if not provided or task is None:
            raise ValueError("task is required")
        if task not in ("t2va", "fl2va", "ref2va"):
            raise ValueError("unsupported task")

    def _reject_transport_timing_fields(self, request):
        pass

    def _reject_retired_cfg_fields(self, kwargs):
        pass

    def _quality_extra(self, request, name):
        return None

    def _positive_finite_extra(self, request, name):
        return None

    def lower_video_request_kwargs(self, request, kwargs):
        self.validate_transport_options(request, model_path=None)
        kwargs = dict(kwargs)
        kwargs.update(
            {
                "audio_flow_shift": self._positive_finite_extra(
                    request, "audio_flow_shift"
                ),
                "task": canonical_minimax_h3_task(
                    _parse_extra_value(_extra_value(request, "task"))
                ),
                "conditions": _parse_extra_value(_extra_value(request, "conditions")),
                "target": _parse_extra_value(_extra_value(request, "target")),
            }
        )
        return kwargs

    def validate_transport_options(self, request, *, model_path):
        extras = request.model_extra or {}
        self.validate_task_gate(extras.get("task"), provided="task" in extras)
'''


class MiniMaxH3PPUPatchTest(unittest.TestCase):
    def _make_fake_tree(self, root: Path) -> None:
        (root / "kernels" / "ops" / "attention").mkdir(parents=True)
        (root / "kernels" / "ops" / "attention" / "flash_attention_v3.py").write_text(
            FAKE_FA3, encoding="utf-8"
        )
        (root / "multimodal_gen" / "runtime" / "models" / "vaes").mkdir(parents=True)
        (
            root
            / "multimodal_gen"
            / "runtime"
            / "models"
            / "vaes"
            / "minimax_h3_vae_cuda_opt.py"
        ).write_text(FAKE_VAE, encoding="utf-8")
        va_dir = (
            root
            / "multimodal_gen"
            / "runtime"
            / "pipelines_core"
            / "stages"
            / "model_specific_stages"
            / "minimax_h3"
        )
        va_dir.mkdir(parents=True)
        (va_dir / "video_adapter.py").write_text(FAKE_VIDEO_ADAPTER, encoding="utf-8")

    def test_apply_all_is_idempotent(self) -> None:
        with tempfile.TemporaryDirectory() as td:
            root = Path(td)
            self._make_fake_tree(root)
            first = apply_patch.apply_all(root)
            self.assertEqual(
                first,
                {
                    "flash_attention_v3": "patched",
                    "vae_cuda_opt": "patched",
                    "video_adapter": "patched",
                },
            )
            second = apply_patch.apply_all(root)
            self.assertEqual(
                second,
                {
                    "flash_attention_v3": "already_patched",
                    "vae_cuda_opt": "already_patched",
                    "video_adapter": "already_patched",
                },
            )

    def test_video_adapter_openai_compat_and_native_passthrough(self) -> None:
        with tempfile.TemporaryDirectory() as td:
            root = Path(td)
            self._make_fake_tree(root)
            apply_patch.apply_all(root)
            va_path = (
                root
                / "multimodal_gen"
                / "runtime"
                / "pipelines_core"
                / "stages"
                / "model_specific_stages"
                / "minimax_h3"
                / "video_adapter.py"
            )
            ns: dict = {}
            exec(compile(va_path.read_text(encoding="utf-8"), str(va_path), "exec"), ns)
            adapter = ns["MiniMaxH3VideoModelAdapter"]()

            old_env = os.environ.get("GPUWORKS_H3_DEFAULT_STEPS")
            os.environ["GPUWORKS_H3_DEFAULT_STEPS"] = "4"
            try:
                # OpenAI T2VA request (from GPUWorks Playground)
                req_t2v = SimpleNamespace(
                    size="1344x768",
                    seconds="8",
                    input_reference=None,
                    model_extra={},
                )
                out = adapter.lower_video_request_kwargs(
                    req_t2v, {"num_inference_steps": None}
                )
                self.assertEqual(out["task"], "t2va")
                self.assertEqual(
                    out["target"],
                    {"short_edge": 768, "aspect_ratio": "16:9", "duration_seconds": 8.0},
                )
                self.assertIsNone(out["conditions"])
                self.assertEqual(out["num_inference_steps"], 4)

                # OpenAI FL2VA request with uploaded image_path
                req_i2v = SimpleNamespace(
                    size="832x480",
                    seconds="5",
                    input_reference="/tmp/ref.png",
                    model_extra={},
                )
                out_i2v = adapter.lower_video_request_kwargs(
                    req_i2v, {"image_path": "/tmp/ref.png", "num_inference_steps": None}
                )
                self.assertEqual(out_i2v["task"], "fl2va")
                self.assertNotIn("image_path", out_i2v)
                self.assertEqual(
                    out_i2v["target"],
                    {"short_edge": 480, "aspect_ratio": "16:9", "duration_seconds": 5.0},
                )
                self.assertEqual(
                    out_i2v["conditions"],
                    [
                        {
                            "type": "image",
                            "uri": "/tmp/ref.png",
                            "role": "keyframe",
                            "frame_index": 0,
                        }
                    ],
                )

                # Native SGLang MiniMax-H3 request passes through unchanged
                req_native = SimpleNamespace(
                    size=None,
                    seconds=None,
                    input_reference=None,
                    model_extra={
                        "task": "t2va",
                        "target": json.dumps(
                            {
                                "short_edge": 768,
                                "aspect_ratio": "9:16",
                                "duration_seconds": 15,
                            }
                        ),
                    },
                )
                out_native = adapter.lower_video_request_kwargs(
                    req_native, {"num_inference_steps": 50}
                )
                self.assertEqual(out_native["task"], "t2va")
                self.assertEqual(out_native["num_inference_steps"], 50)
                self.assertEqual(out_native["target"]["aspect_ratio"], "9:16")
            finally:
                if old_env is None:
                    os.environ.pop("GPUWORKS_H3_DEFAULT_STEPS", None)
                else:
                    os.environ["GPUWORKS_H3_DEFAULT_STEPS"] = old_env

    def test_fuse_fasth3_key_mapping(self) -> None:
        self.assertEqual(
            fuse_fasth3.map_adapter_key("transformer_blocks.3.attn.to_q.weight"),
            ("blocks.3.attn.qkv_proj.weight", (0, 3)),
        )
        self.assertEqual(
            fuse_fasth3.map_adapter_key("transformer_blocks.3.attn.to_k.weight"),
            ("blocks.3.attn.qkv_proj.weight", (1, 3)),
        )
        self.assertEqual(
            fuse_fasth3.map_adapter_key("transformer_blocks.3.attn.to_v.weight"),
            ("blocks.3.attn.qkv_proj.weight", (2, 3)),
        )
        self.assertEqual(
            fuse_fasth3.map_adapter_key("transformer_blocks.3.ff.net.0.proj.weight"),
            ("blocks.3.mlp.fc1.weight", None),
        )
        self.assertEqual(
            fuse_fasth3.map_adapter_key("audio_proj_in.weight"),
            ("audio_patch_proj.weight", None),
        )
        self.assertEqual(
            fuse_fasth3.map_adapter_key("token_refiner.refiner_blocks.1.attn.to_out.0.weight"),
            ("token_refiner.blocks.1.attn.out_proj.weight", None),
        )

    def test_build_tarball_is_deterministic(self) -> None:
        with tempfile.TemporaryDirectory() as td:
            p1 = Path(td) / "a.tar.gz"
            p2 = Path(td) / "b.tar.gz"
            d1, s1 = build.build_tarball(p1)
            d2, s2 = build.build_tarball(p2)
            self.assertEqual(d1, d2)
            self.assertEqual(s1, s2)
            self.assertGreater(s1, 100)


if __name__ == "__main__":
    import json

    unittest.main()
