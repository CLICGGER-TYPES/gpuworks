"""Pure-PyTorch YOLOX inference implementation (Apache-2.0).

Zero dependency on ultralytics, mmdet, EasyCV, torchvision, or OpenCV.
Runs on NVIDIA CUDA, PPU HGGC (CUDA API), Ascend NPU (torch_npu), and CPU.
Supports both:
  - ModelScope iic/cv_cspnet_image-object-detection_yolox (pytorch_model.pt / .bin)
  - HuggingFace RomDev2/yolox-small (model.safetensors)
"""

from __future__ import annotations

import hashlib
import json
import os
import struct
from pathlib import Path
from typing import Any

import numpy as np
import torch
import torch.nn as nn
from PIL import Image

COCO_CLASSES: tuple[str, ...] = (
    "person", "bicycle", "car", "motorcycle", "airplane", "bus", "train", "truck",
    "boat", "traffic light", "fire hydrant", "stop sign", "parking meter", "bench",
    "bird", "cat", "dog", "horse", "sheep", "cow", "elephant", "bear", "zebra",
    "giraffe", "backpack", "umbrella", "handbag", "tie", "suitcase", "frisbee",
    "skis", "snowboard", "sports ball", "kite", "baseball bat", "baseball glove",
    "skateboard", "surfboard", "tennis racket", "bottle", "wine glass", "cup",
    "fork", "knife", "spoon", "bowl", "banana", "apple", "sandwich", "orange",
    "broccoli", "carrot", "hot dog", "pizza", "donut", "cake", "chair", "couch",
    "potted plant", "bed", "dining table", "toilet", "tv", "laptop", "mouse",
    "remote", "keyboard", "cell phone", "microwave", "oven", "toaster", "sink",
    "refrigerator", "book", "clock", "vase", "scissors", "teddy bear", "hair drier",
    "toothbrush",
)

VARIANTS: dict[str, tuple[float, float]] = {
    "tiny": (0.33, 0.375),
    "s": (0.33, 0.50),
    "small": (0.33, 0.50),
    "m": (0.67, 0.75),
    "medium": (0.67, 0.75),
    "l": (1.0, 1.0),
    "large": (1.0, 1.0),
    "x": (1.33, 1.25),
}


class BaseConv(nn.Module):
    def __init__(self, in_channels: int, out_channels: int, ksize: int, stride: int, groups: int = 1, bias: bool = False):
        super().__init__()
        pad = (ksize - 1) // 2
        self.conv = nn.Conv2d(in_channels, out_channels, kernel_size=ksize, stride=stride, padding=pad, groups=groups, bias=bias)
        self.bn = nn.BatchNorm2d(out_channels, eps=1e-3, momentum=0.03)
        self.act = nn.SiLU(inplace=True)

    def forward(self, x: torch.Tensor) -> torch.Tensor:
        return self.act(self.bn(self.conv(x)))


class Focus(nn.Module):
    def __init__(self, in_channels: int, out_channels: int, ksize: int = 1, stride: int = 1):
        super().__init__()
        self.conv = BaseConv(in_channels * 4, out_channels, ksize, stride)

    def forward(self, x: torch.Tensor) -> torch.Tensor:
        patch_top_left = x[..., ::2, ::2]
        patch_top_right = x[..., ::2, 1::2]
        patch_bot_left = x[..., 1::2, ::2]
        patch_bot_right = x[..., 1::2, 1::2]
        x = torch.cat((patch_top_left, patch_bot_left, patch_top_right, patch_bot_right), dim=1)
        return self.conv(x)


class Bottleneck(nn.Module):
    def __init__(self, in_channels: int, out_channels: int, shortcut: bool = True, expansion: float = 0.5):
        super().__init__()
        hidden_channels = int(out_channels * expansion)
        self.conv1 = BaseConv(in_channels, hidden_channels, 1, stride=1)
        self.conv2 = BaseConv(hidden_channels, out_channels, 3, stride=1)
        self.use_add = shortcut and in_channels == out_channels

    def forward(self, x: torch.Tensor) -> torch.Tensor:
        y = self.conv2(self.conv1(x))
        return x + y if self.use_add else y


class SPPBottleneck(nn.Module):
    def __init__(self, in_channels: int, out_channels: int, kernel_sizes: tuple[int, ...] = (5, 9, 13)):
        super().__init__()
        hidden_channels = in_channels // 2
        self.conv1 = BaseConv(in_channels, hidden_channels, 1, stride=1)
        self.m = nn.ModuleList([nn.MaxPool2d(kernel_size=ks, stride=1, padding=ks // 2) for ks in kernel_sizes])
        conv2_channels = hidden_channels * (len(kernel_sizes) + 1)
        self.conv2 = BaseConv(conv2_channels, out_channels, 1, stride=1)

    def forward(self, x: torch.Tensor) -> torch.Tensor:
        x = self.conv1(x)
        x = torch.cat([x] + [m(x) for m in self.m], dim=1)
        return self.conv2(x)


class CSPLayer(nn.Module):
    def __init__(self, in_channels: int, out_channels: int, n: int = 1, shortcut: bool = True, expansion: float = 0.5):
        super().__init__()
        hidden_channels = int(out_channels * expansion)
        self.conv1 = BaseConv(in_channels, hidden_channels, 1, stride=1)
        self.conv2 = BaseConv(in_channels, hidden_channels, 1, stride=1)
        self.conv3 = BaseConv(2 * hidden_channels, out_channels, 1, stride=1)
        self.m = nn.Sequential(*[Bottleneck(hidden_channels, hidden_channels, shortcut, 1.0) for _ in range(n)])

    def forward(self, x: torch.Tensor) -> torch.Tensor:
        x_1 = self.m(self.conv1(x))
        x_2 = self.conv2(x)
        return self.conv3(torch.cat((x_1, x_2), dim=1))


class CSPDarknet(nn.Module):
    def __init__(self, dep_mul: float, wid_mul: float):
        super().__init__()
        base_channels = int(wid_mul * 64)
        base_depth = max(round(dep_mul * 3), 1)
        self.stem = Focus(3, base_channels, ksize=3)
        self.dark2 = nn.Sequential(
            BaseConv(base_channels, base_channels * 2, 3, 2),
            CSPLayer(base_channels * 2, base_channels * 2, n=base_depth, shortcut=True),
        )
        self.dark3 = nn.Sequential(
            BaseConv(base_channels * 2, base_channels * 4, 3, 2),
            CSPLayer(base_channels * 4, base_channels * 4, n=base_depth * 3, shortcut=True),
        )
        self.dark4 = nn.Sequential(
            BaseConv(base_channels * 4, base_channels * 8, 3, 2),
            CSPLayer(base_channels * 8, base_channels * 8, n=base_depth * 3, shortcut=True),
        )
        self.dark5 = nn.Sequential(
            BaseConv(base_channels * 8, base_channels * 16, 3, 2),
            SPPBottleneck(base_channels * 16, base_channels * 16),
            CSPLayer(base_channels * 16, base_channels * 16, n=base_depth, shortcut=False),
        )

    def forward(self, x: torch.Tensor) -> tuple[torch.Tensor, torch.Tensor, torch.Tensor]:
        x = self.stem(x)
        x = self.dark2(x)
        dark3 = self.dark3(x)
        dark4 = self.dark4(dark3)
        dark5 = self.dark5(dark4)
        return dark3, dark4, dark5


class YOLOPAFPN(nn.Module):
    def __init__(self, depth: float = 0.33, width: float = 0.50, in_channels: tuple[int, int, int] = (256, 512, 1024)):
        super().__init__()
        self.backbone = CSPDarknet(depth, width)
        self.upsample = nn.Upsample(scale_factor=2, mode="nearest")
        n = max(round(3 * depth), 1)
        self.lateral_conv0 = BaseConv(int(in_channels[2] * width), int(in_channels[1] * width), 1, 1)
        self.C3_p4 = CSPLayer(int(2 * in_channels[1] * width), int(in_channels[1] * width), n, False)
        self.reduce_conv1 = BaseConv(int(in_channels[1] * width), int(in_channels[0] * width), 1, 1)
        self.C3_p3 = CSPLayer(int(2 * in_channels[0] * width), int(in_channels[0] * width), n, False)
        self.bu_conv2 = BaseConv(int(in_channels[0] * width), int(in_channels[0] * width), 3, 2)
        self.C3_n3 = CSPLayer(int(2 * in_channels[0] * width), int(in_channels[1] * width), n, False)
        self.bu_conv1 = BaseConv(int(in_channels[1] * width), int(in_channels[1] * width), 3, 2)
        self.C3_n4 = CSPLayer(int(2 * in_channels[1] * width), int(in_channels[2] * width), n, False)

    def forward(self, x: torch.Tensor) -> tuple[torch.Tensor, torch.Tensor, torch.Tensor]:
        x2, x1, x0 = self.backbone(x)
        fpn_out0 = self.lateral_conv0(x0)
        f_out0 = torch.cat([self.upsample(fpn_out0), x1], dim=1)
        f_out0 = self.C3_p4(f_out0)

        fpn_out1 = self.reduce_conv1(f_out0)
        f_out1 = torch.cat([self.upsample(fpn_out1), x2], dim=1)
        pan_out2 = self.C3_p3(f_out1)

        p_out1 = torch.cat([self.bu_conv2(pan_out2), fpn_out1], dim=1)
        pan_out1 = self.C3_n3(p_out1)

        p_out0 = torch.cat([self.bu_conv1(pan_out1), fpn_out0], dim=1)
        pan_out0 = self.C3_n4(p_out0)
        return pan_out2, pan_out1, pan_out0


class YOLOXHead(nn.Module):
    def __init__(self, num_classes: int = 80, width: float = 0.50, strides: tuple[int, ...] = (8, 16, 32), in_channels: tuple[int, ...] = (256, 512, 1024)):
        super().__init__()
        self.num_classes = num_classes
        self.strides = strides
        mid = int(256 * width)
        self.cls_convs = nn.ModuleList()
        self.reg_convs = nn.ModuleList()
        self.cls_preds = nn.ModuleList()
        self.reg_preds = nn.ModuleList()
        self.obj_preds = nn.ModuleList()
        self.stems = nn.ModuleList()
        for c in in_channels:
            self.stems.append(BaseConv(int(c * width), mid, 1, 1))
            self.cls_convs.append(nn.Sequential(BaseConv(mid, mid, 3, 1), BaseConv(mid, mid, 3, 1)))
            self.reg_convs.append(nn.Sequential(BaseConv(mid, mid, 3, 1), BaseConv(mid, mid, 3, 1)))
            self.cls_preds.append(nn.Conv2d(mid, num_classes, 1, 1, 0))
            self.reg_preds.append(nn.Conv2d(mid, 4, 1, 1, 0))
            self.obj_preds.append(nn.Conv2d(mid, 1, 1, 1, 0))

    def forward(self, xin: tuple[torch.Tensor, ...]) -> torch.Tensor:
        outputs = []
        hw_list = []
        for idx, x in enumerate(xin):
            x = self.stems[idx](x)
            cls_feat = self.cls_convs[idx](x)
            cls_out = self.cls_preds[idx](cls_feat)
            reg_feat = self.reg_convs[idx](x)
            reg_out = self.reg_preds[idx](reg_feat)
            obj_out = self.obj_preds[idx](reg_feat)
            hw_list.append(reg_out.shape[-2:])
            out = torch.cat([reg_out, obj_out.sigmoid(), cls_out.sigmoid()], dim=1)
            outputs.append(out.flatten(start_dim=2))
        preds = torch.cat(outputs, dim=2).permute(0, 2, 1)  # (B, N, 5 + C)
        return self._decode(preds, hw_list)

    def _decode(self, preds: torch.Tensor, hw_list: list[tuple[int, int]]) -> torch.Tensor:
        grids = []
        strides = []
        device = preds.device
        dtype = preds.dtype
        for (hsize, wsize), stride in zip(hw_list, self.strides):
            yv, xv = torch.meshgrid(
                torch.arange(hsize, device=device, dtype=dtype),
                torch.arange(wsize, device=device, dtype=dtype),
                indexing="ij",
            )
            grid = torch.stack((xv, yv), dim=2).reshape(1, -1, 2)
            grids.append(grid)
            strides.append(torch.full((1, hsize * wsize, 1), float(stride), device=device, dtype=dtype))
        grids_t = torch.cat(grids, dim=1)
        strides_t = torch.cat(strides, dim=1)
        xy = (preds[..., :2] + grids_t) * strides_t
        wh = torch.exp(preds[..., 2:4]) * strides_t
        return torch.cat([xy, wh, preds[..., 4:]], dim=-1)


class YOLOX(nn.Module):
    def __init__(self, depth: float = 0.33, width: float = 0.50, num_classes: int = 80):
        super().__init__()
        self.backbone = YOLOPAFPN(depth=depth, width=width)
        self.head = YOLOXHead(num_classes=num_classes, width=width)

    def forward(self, x: torch.Tensor) -> torch.Tensor:
        return self.head(self.backbone(x))


def _load_safetensors_fallback(path: Path) -> dict[str, torch.Tensor]:
    try:
        from safetensors.torch import load_file
        return load_file(str(path), device="cpu")
    except Exception:
        pass
    dtype_map = {
        "F32": np.float32,
        "F16": np.float16,
        "I64": np.int64,
        "I32": np.int32,
        "U8": np.uint8,
    }
    with path.open("rb") as f:
        len_bytes = f.read(8)
        if len(len_bytes) != 8:
            raise ValueError(f"truncated safetensors header in {path}")
        header_len = struct.unpack("<Q", len_bytes)[0]
        if header_len == 0 or header_len > 64 * 1024 * 1024:
            raise ValueError(f"invalid safetensors header length {header_len} in {path}")
        header_raw = f.read(header_len)
        if len(header_raw) != header_len:
            raise ValueError(f"truncated safetensors metadata in {path}")
        header = json.loads(header_raw.decode("utf-8"))
        data_start = 8 + header_len
        state: dict[str, torch.Tensor] = {}
        for k, meta in header.items():
            if k == "__metadata__":
                continue
            start, end = meta["data_offsets"]
            f.seek(data_start + start)
            buf = f.read(end - start)
            if len(buf) != end - start:
                raise ValueError(f"truncated tensor {k} in {path}")
            dt = dtype_map[meta["dtype"]]
            arr = np.frombuffer(buf, dtype=dt).reshape(meta["shape"]).copy()
            state[k] = torch.from_numpy(arr)
        return state


# Pinned ModelScope EasyCV YOLOX-S legacy (non-zip) checkpoint that predates
# PyTorch's weights_only=True format. Only this verified digest may fall back
# to weights_only=False; any other checkpoint must pass weights_only=True or
# use .safetensors.
_PINNED_LEGACY_CHECKPOINT_SHA256: frozenset[str] = frozenset({
    "5030c0db639a959df54eb11f57013e3fdc6bd27329958302cad6df48f223d29e",
})


def _sha256_file(path: Path) -> str:
    digest = hashlib.sha256()
    with path.open("rb") as f:
        while True:
            chunk = f.read(1 << 20)
            if not chunk:
                break
            digest.update(chunk)
    return digest.hexdigest()


def _load_state_dict(model_dir: Path) -> tuple[dict[str, torch.Tensor], str]:
    candidates = [
        model_dir / "model.safetensors",
        model_dir / "pytorch_model.pt",
        model_dir / "pytorch_model.bin",
    ]
    for p in candidates:
        if p.is_file():
            weight_path = p
            break
    else:
        found = sorted(list(model_dir.glob("*.safetensors")) + list(model_dir.glob("*.pt")) + list(model_dir.glob("*.pth")) + list(model_dir.glob("*.bin")))
        if not found:
            raise FileNotFoundError(f"no YOLOX weight file found in {model_dir}")
        weight_path = found[0]

    if weight_path.suffix == ".safetensors":
        raw = _load_safetensors_fallback(weight_path)
    else:
        # Prefer PyTorch's safe weights_only loader. Fall back to
        # weights_only=False only for the pinned legacy ModelScope EasyCV
        # checkpoint whose SHA-256 is verified above.
        try:
            raw = torch.load(str(weight_path), map_location="cpu", weights_only=True)
        except TypeError as exc:
            if _sha256_file(weight_path) not in _PINNED_LEGACY_CHECKPOINT_SHA256:
                raise RuntimeError(
                    f"PyTorch does not support weights_only=True and {weight_path.name} is not a pinned legacy checkpoint; convert weights to .safetensors"
                ) from exc
            raw = torch.load(str(weight_path), map_location="cpu")
        except Exception as exc:
            if _sha256_file(weight_path) not in _PINNED_LEGACY_CHECKPOINT_SHA256:
                raise RuntimeError(
                    f"refusing unsafe pickle fallback for unpinned checkpoint {weight_path.name}; convert weights to .safetensors"
                ) from exc
            raw = torch.load(str(weight_path), map_location="cpu", weights_only=False)

    if isinstance(raw, dict):
        for key in ("state_dict", "model", "ema", "net"):
            if key in raw and isinstance(raw[key], dict):
                raw = raw[key]
                break
    cleaned: dict[str, torch.Tensor] = {}
    for k, v in raw.items():
        if not isinstance(v, torch.Tensor):
            continue
        if k.startswith("module."):
            k = k[7:]
        cleaned[k] = v
    return cleaned, weight_path.name


def _detect_preprocessing(model_dir: Path, weight_name: str) -> dict[str, Any]:
    """Detect whether checkpoint expects EasyCV ImageNet-normalized RGB or Megvii raw BGR."""
    cfg_path = model_dir / "configuration.json"
    if cfg_path.is_file():
        try:
            cfg = json.loads(cfg_path.read_text(encoding="utf-8"))
            pipeline = cfg.get("dataset", {}).get("val", {}).get("pipeline", [])
            for step in pipeline:
                if step.get("type") == "MMNormalize" and "mean" in step and "std" in step:
                    return {
                        "rgb": bool(step.get("to_rgb", True)),
                        "mean": [float(x) for x in step["mean"]],
                        "std": [float(x) for x in step["std"]],
                        "pad_val": 114.0,
                        "source_format": "easycv",
                    }
        except Exception:
            pass
    return {
        "rgb": False,
        "mean": None,
        "std": None,
        "pad_val": 114.0,
        "source_format": f"megvii ({weight_name})",
    }


def _detect_variant(model_dir: Path, state_dict: dict[str, torch.Tensor], explicit: str = "") -> tuple[str, float, float, int]:
    num_classes = 80
    if "head.cls_preds.0.weight" in state_dict:
        num_classes = int(state_dict["head.cls_preds.0.weight"].shape[0])
    if explicit and explicit.lower() in VARIANTS:
        d, w = VARIANTS[explicit.lower()]
        return explicit.lower(), d, w, num_classes
    stem_out = int(state_dict["backbone.backbone.stem.conv.conv.weight"].shape[0]) if "backbone.backbone.stem.conv.conv.weight" in state_dict else 32
    width = stem_out / 64.0
    # Infer depth from dark3 CSP bottleneck count (base_depth * 3)
    # Key shape: backbone.backbone.dark3.1.m.<idx>.conv1.conv.weight
    m_indices = [
        int(k.split(".")[5])
        for k in state_dict
        if k.startswith("backbone.backbone.dark3.1.m.") and k.endswith(".conv1.conv.weight")
    ]
    n_dark3 = (max(m_indices) + 1) if m_indices else 3
    if abs(width - 0.50) < 0.05 and n_dark3 == 3:
        return "s", 0.33, 0.50, num_classes
    if abs(width - 0.75) < 0.05:
        return "m", 0.67, 0.75, num_classes
    if abs(width - 1.00) < 0.05:
        return "l", 1.0, 1.0, num_classes
    if abs(width - 1.25) < 0.05:
        return "x", 1.33, 1.25, num_classes
    if abs(width - 0.375) < 0.05:
        return "tiny", 0.33, 0.375, num_classes
    return "s", 0.33, 0.50, num_classes


def _resolve_device(requested: str) -> torch.device:
    req = (requested or "auto").strip().lower()
    if req in ("auto", "npu"):
        try:
            import torch_npu  # noqa: F401
            if hasattr(torch, "npu") and torch.npu.is_available():
                torch.npu.set_device(0)
                return torch.device("npu:0")
        except Exception:
            if req == "npu":
                raise
        if req == "npu":
            raise RuntimeError("NPU device requested but torch.npu.is_available() is False")
    if req in ("auto", "cuda"):
        if torch.cuda.is_available():
            return torch.device("cuda:0")
        if req == "cuda":
            raise RuntimeError("CUDA device requested but torch.cuda.is_available() is False")
    return torch.device("cpu")


def _nms_cpu(boxes: np.ndarray, scores: np.ndarray, iou_thresh: float) -> list[int]:
    if len(boxes) == 0:
        return []
    x1 = boxes[:, 0]
    y1 = boxes[:, 1]
    x2 = boxes[:, 2]
    y2 = boxes[:, 3]
    areas = np.maximum(0.0, x2 - x1) * np.maximum(0.0, y2 - y1)
    order = scores.argsort()[::-1]
    keep: list[int] = []
    while order.size > 0:
        i = int(order[0])
        keep.append(i)
        if order.size == 1:
            break
        rest = order[1:]
        xx1 = np.maximum(x1[i], x1[rest])
        yy1 = np.maximum(y1[i], y1[rest])
        xx2 = np.minimum(x2[i], x2[rest])
        yy2 = np.minimum(y2[i], y2[rest])
        inter = np.maximum(0.0, xx2 - xx1) * np.maximum(0.0, yy2 - yy1)
        union = areas[i] + areas[rest] - inter + 1e-7
        iou = inter / union
        order = rest[iou <= iou_thresh]
    return keep


class YOLOXRunner:
    def __init__(self, model_path: str, device: str = "auto", variant: str = "", input_size: int = 640):
        model_dir = Path(model_path)
        self.device = _resolve_device(device)
        self.input_size = int(input_size)
        if self.input_size <= 0 or self.input_size % 32 != 0:
            raise ValueError(f"input_size must be a positive multiple of 32, got {self.input_size}")
        state_dict, weight_name = _load_state_dict(model_dir)
        self.variant, depth, width, num_classes = _detect_variant(model_dir, state_dict, variant)
        self.num_classes = num_classes
        self.classes = list(COCO_CLASSES[:num_classes])
        self.preproc = _detect_preprocessing(model_dir, weight_name)

        self.model = YOLOX(depth=depth, width=width, num_classes=num_classes)
        missing, unexpected = self.model.load_state_dict(state_dict, strict=True)
        if missing or unexpected:
            raise RuntimeError(f"state_dict mismatch: missing={missing[:5]}, unexpected={unexpected[:5]}")
        self.model.eval().to(self.device)

        # Warm up on target accelerator (compiles NPU / CUDA kernels before /health returns 200)
        with torch.no_grad():
            dummy = torch.zeros((1, 3, self.input_size, self.input_size), dtype=torch.float32, device=self.device)
            _ = self.model(dummy)
            self._sync()

    def _sync(self) -> None:
        if self.device.type == "cuda":
            torch.cuda.synchronize()
        elif self.device.type == "npu":
            torch.npu.synchronize()

    def preprocess(self, image: Image.Image) -> tuple[torch.Tensor, float, int, int]:
        rgb_img = image.convert("RGB")
        orig_w, orig_h = rgb_img.size
        size = self.input_size
        ratio = min(size / orig_h, size / orig_w)
        new_w = max(1, int(round(orig_w * ratio)))
        new_h = max(1, int(round(orig_h * ratio)))
        resized = rgb_img.resize((new_w, new_h), Image.BILINEAR)
        arr = np.asarray(resized, dtype=np.float32)  # RGB HWC 0..255

        padded = np.full((size, size, 3), self.preproc["pad_val"], dtype=np.float32)
        padded[:new_h, :new_w, :] = arr

        if not self.preproc["rgb"]:
            padded = padded[:, :, ::-1].copy()
        if self.preproc["mean"] is not None and self.preproc["std"] is not None:
            mean = np.array(self.preproc["mean"], dtype=np.float32).reshape(1, 1, 3)
            std = np.array(self.preproc["std"], dtype=np.float32).reshape(1, 1, 3)
            padded = (padded - mean) / std

        chw = np.ascontiguousarray(padded.transpose(2, 0, 1))
        tensor = torch.from_numpy(chw).unsqueeze(0)
        return tensor, ratio, orig_w, orig_h

    def detect(
        self,
        image: Image.Image,
        conf: float = 0.25,
        iou: float = 0.45,
        max_det: int = 300,
        filter_classes: set[int] | None = None,
    ) -> dict[str, Any]:
        import time

        t0 = time.perf_counter()
        tensor, ratio, orig_w, orig_h = self.preprocess(image)
        t1 = time.perf_counter()

        with torch.no_grad():
            inp = tensor.to(self.device, non_blocking=False)
            preds = self.model(inp)[0].detach().float().cpu().numpy()
            self._sync()
        t2 = time.perf_counter()

        # preds: (N, 5 + C) -> [cx, cy, w, h, obj, cls0..cls79]
        obj_conf = preds[:, 4]
        cls_scores = preds[:, 5:]
        cls_ids = cls_scores.argmax(axis=1)
        cls_conf = cls_scores[np.arange(len(preds)), cls_ids]
        scores = obj_conf * cls_conf

        mask = scores >= conf
        if filter_classes is not None:
            mask &= np.isin(cls_ids, list(filter_classes))

        detections: list[dict[str, Any]] = []
        if np.any(mask):
            p = preds[mask]
            s = scores[mask]
            c = cls_ids[mask]

            # cx, cy, w, h -> x1, y1, x2, y2 in original image coordinates
            boxes = np.empty((len(p), 4), dtype=np.float32)
            boxes[:, 0] = np.clip((p[:, 0] - p[:, 2] * 0.5) / ratio, 0.0, float(orig_w))
            boxes[:, 1] = np.clip((p[:, 1] - p[:, 3] * 0.5) / ratio, 0.0, float(orig_h))
            boxes[:, 2] = np.clip((p[:, 0] + p[:, 2] * 0.5) / ratio, 0.0, float(orig_w))
            boxes[:, 3] = np.clip((p[:, 1] + p[:, 3] * 0.5) / ratio, 0.0, float(orig_h))

            # Class-aware NMS (offset boxes by class_id * max_coord)
            max_coord = max(orig_w, orig_h) + 1.0
            offsets = c.astype(np.float32)[:, None] * max_coord
            keep = _nms_cpu(boxes + offsets, s, iou)[:max_det]
            for idx in keep:
                cid = int(c[idx])
                detections.append({
                    "class_id": cid,
                    "class_name": self.classes[cid] if cid < len(self.classes) else str(cid),
                    "confidence": round(float(s[idx]), 4),
                    "bbox": [round(float(v), 2) for v in boxes[idx]],
                })

        t3 = time.perf_counter()
        return {
            "image": {"width": orig_w, "height": orig_h},
            "detections": detections,
            "count": len(detections),
            "timing_ms": {
                "preprocess": round((t1 - t0) * 1000.0, 2),
                "inference": round((t2 - t1) * 1000.0, 2),
                "postprocess": round((t3 - t2) * 1000.0, 2),
                "total": round((t3 - t0) * 1000.0, 2),
            },
        }
