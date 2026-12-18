"""Offline unit and behavioral tests for HGGC/PPU SGLang 0.5.23 fixes & regression suite.

Stdlib-only (runs without PyTorch, NumPy, or PPU hardware), following build/runner-images conventions.
"""

import ast
import contextlib
import importlib.util
import io
import json
import math
import os
import re
import subprocess
import sys
import tempfile
import threading
import unittest
from pathlib import Path

ROOT = Path(__file__).resolve().parent
FIX_DIR = ROOT / "hggc" / "sglang-fixes"
INSTALLER = FIX_DIR / "install_hggc_sglang_fixes.py"
ASSERT_REQUIRES = ROOT / "shared" / "assert_requires.sh"

ENGRAM_R1 = """\
import mmap
import os
import numpy as np
import torch


def _drop_page_cache_once(reason: str) -> None:
    pass


def _registered_device_ptr(ptr: int) -> int:
    return ptr


class _HostTable:
    def __init__(self, layout: str, nbytes: int, name: str, group):
        self.layout = layout
        self.nbytes = nbytes
        self.group = group
        if layout == "shared":
            self.fd = self._open_shared_fd(nbytes, name)
            self.mm = mmap.mmap(self.fd, nbytes, flags=mmap.MAP_SHARED, prot=mmap.PROT_READ | mmap.PROT_WRITE)
        else:
            self.fd = None
            self.mm = mmap.mmap(-1, nbytes, flags=mmap.MAP_PRIVATE | mmap.MAP_ANONYMOUS, prot=mmap.PROT_READ | mmap.PROT_WRITE)
        self.bytes = torch.frombuffer(self.mm, dtype=torch.uint8)
        if layout == "per_rank":
            # Cached checkpoint pages, left by a previous server or by the loader,
            # make the 512 MiB huge-page faults fall back, so empty them first.
            _drop_page_cache_once("before pre-faulting the per-rank shard")
            np.frombuffer(self.mm, dtype=np.uint8)[:: mmap.PAGESIZE] = 0
        if layout == "shared":
            # Every rank holds the fd before rank 0 continues; the /proc path only
            # resolves while rank 0 keeps its descriptor.
            group.barrier()
        err = torch.cuda.cudart().cudaHostRegister(self.bytes.data_ptr(), nbytes, 0)
        if int(err) != 0:
            raise RuntimeError(f"cudaHostRegister({nbytes} bytes) failed: {err}")
        self.device_ptr = _registered_device_ptr(self.bytes.data_ptr())

    def _open_shared_fd(self, nbytes: int, name: str) -> int:
        if self.group.rank_in_group == 0:
            fd = os.memfd_create(name, 0)
            os.ftruncate(fd, nbytes)
            return fd
        return 0
"""

ENGRAM_PER_NODE = ENGRAM_R1.replace(
    'if layout == "per_rank":', "if not per_node:"
).replace(
    'if layout == "shared":\n            # Every rank',
    "if per_node:\n            # Every rank",
)

DEEPSEEK_V4 = """\
class DeepSeekV4Model:
    def forward(self, hidden_states, forward_batch=None):
        if self.hc_pre_from_prev_sublayer:
            hidden_states = hidden_states
        else:
            hidden_states = self.hc_head(
                hidden_states, self.hc_head_fn, self.hc_head_scale, self.hc_head_base
            )
        hidden_states = self.norm(hidden_states)
        return hidden_states
"""

LOGITS_PROCESSOR = """\
class LogitsProcessor:
    def __init__(self, config, enable_multimem_all_gather=True):
        self.config = config
        self.use_fp32_lm_head = False
        self.use_fp32_lm_head_output = False
        self.do_tensor_parallel_all_gather = True
        self.use_attn_tp_group = False
        self.final_logit_softcapping = getattr(
            self.config, "final_logit_softcapping", None
        )
        self.multimem_enabled = enable_multimem_all_gather

    def _get_logits(self, hidden_states, lm_head, logits_metadata, embedding_bias=None, lora_batch_layout=None, logits_buffer=None):
        with get_forward().scoped(lora_batch_layout=lora_batch_layout):
            logits = self._compute_lm_head(
                hidden_states, lm_head, embedding_bias, out=logits_buffer
            )
        return logits

    def _compute_lm_head(self, hidden_states, lm_head, embedding_bias=None, out=None):
        if hasattr(lm_head, "weight"):
            if use_mm_out_dtype and (
                self.use_fp32_lm_head or self.use_fp32_lm_head_output
            ):
                logits = hidden_states
            else:
                logits = hidden_states
        else:
            if self.use_fp32_lm_head:
                logits = hidden_states
            else:
                logits = lm_head.quant_method.apply(
                    lm_head, hidden_states, embedding_bias
                )
        return logits

    def _gather_dp_attn_hidden_states(self, hidden_states, logits_metadata):
        return hidden_states, hidden_states
"""

DEEP_SELECT_HGGC = """\
def _rank_fp32(input, topk, *, end, output_idx, output_idx_offset, idx_oob_fill_value):
    warn_no_backend()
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
    topk_transform_ragged_v2(scores, lens, out_offsets=offsets, out_indices=out)
    return None, out

def _paged_fp32(input, topk, *, page_table, page_size, end, output_idx, idx_oob_fill_value):
    rows, width = input.shape
    lens = end if end is not None else torch.full((rows,), width, dtype=torch.int32, device=input.device)
    out = output_idx if output_idx is not None else torch.empty((rows, topk), dtype=torch.int32, device=input.device)
    topk_transform_paged(input.float(), lens, page_table, out, page_size)
    return out
"""

DEEP_SELECT_FALLBACK_HELPER = DEEP_SELECT_HGGC.replace("input.float()", "_fallback_fp32_scores(input)")

FP8_HGGC = """\
class Fp8LinearMethod:
    def process_weights_after_loading_block_quant(self, layer):
        if True:
            if True:
                layer._derived_weight_cache_error = (
                    "Online weight updates are not supported while Hopper FP8 "
                    "BF16 weight caches are active: captured CUDA graphs retain "
                    "these derived weights. Restart with "
                    "SGLANG_OPT_HOPPER_BLOCK_FP8_BF16=0 to allow online updates."
                )
        if self.block_fp8_as_mxfp8:
            pass

    def apply(self, layer, x, bias=None):
        if self.block_quant:
            if use_intel_amx_backend(layer):
                return x
            return x
"""

DSPARK_DRAFT = """\
def commit_kv_proj_fused(*, main_x, wkv_linears, allow_strided_output=False):
    num_stages = len(wkv_linears)
    stacked = _stacked_wkv_weight(wkv_linears=wkv_linears)
    return [stacked]
"""


# ---------------------------------------------------------------------------
# Lightweight stdlib-only FakeTensor / FakeTorch for offline behavioral tests
# ---------------------------------------------------------------------------

def _shape_of(data):
    if isinstance(data, list):
        if not data:
            return (0,)
        return (len(data),) + _shape_of(data[0])
    return ()


def _flatten(data):
    if isinstance(data, list):
        out = []
        for item in data:
            out.extend(_flatten(item))
        return out
    return [data]


def _unflatten(flat, shape):
    if not shape:
        return flat[0]
    if len(shape) == 1:
        return list(flat[: shape[0]])
    stride = 1
    for d in shape[1:]:
        stride *= d
    return [_unflatten(flat[i * stride : (i + 1) * stride], shape[1:]) for i in range(shape[0])]


def _broadcast_shapes(s1, s2):
    n = max(len(s1), len(s2))
    p1 = (1,) * (n - len(s1)) + s1
    p2 = (1,) * (n - len(s2)) + s2
    out = []
    for a, b in zip(p1, p2):
        if a == b:
            out.append(a)
        elif a == 1:
            out.append(b)
        elif b == 1:
            out.append(a)
        else:
            raise ValueError(f"Cannot broadcast {s1} and {s2}")
    return tuple(out)


def _index_get(data, idx):
    cur = data
    for i in idx:
        cur = cur[i]
    return cur


def _broadcast_binop(t1, t2, op):
    if not isinstance(t2, _FakeTensor):
        t2 = _FakeTensor(t2, dtype=t1.dtype)
    out_shape = _broadcast_shapes(t1.shape, t2.shape)
    if not out_shape:
        return _FakeTensor(op(t1.data, t2.data), dtype=t1.dtype)
    p1 = (1,) * (len(out_shape) - len(t1.shape)) + t1.shape
    p2 = (1,) * (len(out_shape) - len(t2.shape)) + t2.shape
    n_elems = 1
    for d in out_shape:
        n_elems *= d
    flat = []
    for k in range(n_elems):
        coords = []
        rem = k
        for d in reversed(out_shape):
            coords.append(rem % d)
            rem //= d
        coords.reverse()
        i1 = [0 if p1[j] == 1 else coords[j] for j in range(len(out_shape))]
        i2 = [0 if p2[j] == 1 else coords[j] for j in range(len(out_shape))]
        v1 = t1.data if not t1.shape else _index_get(t1.data, i1[len(out_shape) - len(t1.shape) :])
        v2 = t2.data if not t2.shape else _index_get(t2.data, i2[len(out_shape) - len(t2.shape) :])
        flat.append(op(v1, v2))
    return _FakeTensor(_unflatten(flat, out_shape), dtype=t1.dtype)


class _FakeTensor:
    def __init__(self, data, dtype="float32", device="cpu"):
        self.data = data
        self.dtype = dtype
        self.device = device
        self.shape = _shape_of(data)
        self.ndim = len(self.shape)

    def float(self):
        flat = [float(v) for v in _flatten(self.data)]
        return _FakeTensor(_unflatten(flat, self.shape), dtype="float32", device=self.device)

    def to(self, dtype):
        if dtype == "int32":
            flat = [int(v) for v in _flatten(self.data)]
        else:
            flat = [float(v) for v in _flatten(self.data)]
        return _FakeTensor(_unflatten(flat, self.shape), dtype=dtype, device=self.device)

    def clone(self):
        return _FakeTensor(_unflatten(list(_flatten(self.data)), self.shape), dtype=self.dtype, device=self.device)

    def contiguous(self):
        return self

    def is_contiguous(self):
        return True

    def stride(self, dim):
        return 1

    def reshape(self, *shape):
        if len(shape) == 1 and isinstance(shape[0], (tuple, list)):
            shape = tuple(shape[0])
        flat = _flatten(self.data)
        if -1 in shape:
            known = 1
            for d in shape:
                if d != -1:
                    known *= d
            shape = tuple(len(flat) // known if d == -1 else d for d in shape)
        return _FakeTensor(_unflatten(flat, shape), dtype=self.dtype, device=self.device)

    def unsqueeze(self, dim):
        if dim < 0:
            dim = self.ndim + 1 + dim
        new_shape = self.shape[:dim] + (1,) + self.shape[dim:]
        return self.reshape(*new_shape)

    def t(self):
        rows, cols = self.shape
        return _FakeTensor([[self.data[r][c] for r in range(rows)] for c in range(cols)], dtype=self.dtype, device=self.device)

    def abs(self):
        flat = [abs(v) for v in _flatten(self.data)]
        return _FakeTensor(_unflatten(flat, self.shape), dtype=self.dtype, device=self.device)

    def pow(self, p):
        flat = [v ** p for v in _flatten(self.data)]
        return _FakeTensor(_unflatten(flat, self.shape), dtype=self.dtype, device=self.device)

    def mean(self, dim=-1, keepdim=False):
        assert dim == -1 and self.ndim == 2
        res = [sum(row) / len(row) for row in self.data]
        if keepdim:
            return _FakeTensor([[v] for v in res], dtype=self.dtype, device=self.device)
        return _FakeTensor(res, dtype=self.dtype, device=self.device)

    def max(self):
        return _FakeTensor(max(_flatten(self.data)), dtype=self.dtype, device=self.device)

    def numel(self):
        n = 1
        for d in self.shape:
            n *= d
        return n

    def item(self):
        return _flatten(self.data)[0]

    def __getitem__(self, sl):
        sub = self.data[sl]
        return _FakeTensor(sub, dtype=self.dtype, device=self.device)

    def __setitem__(self, sl, val):
        self.data[sl] = val.data if isinstance(val, _FakeTensor) else val

    def __add__(self, other):
        return _broadcast_binop(self, other, lambda a, b: a + b)

    def add_(self, other):
        res = _broadcast_binop(self, other, lambda a, b: a + b)
        self.data = res.data
        self.shape = res.shape
        return self

    def __sub__(self, other):
        return _broadcast_binop(self, other, lambda a, b: a - b)

    def __mul__(self, other):
        return _broadcast_binop(self, other, lambda a, b: a * b)

    def copy_from(self, other):
        self.data = _unflatten(list(_flatten(other.data)), other.shape)
        self.shape = other.shape


class _FakeFunctional:
    @staticmethod
    def linear(x, weight, bias=None):
        # x: (M, K), weight: (N, K) -> (M, N)
        out = []
        for row in x.data:
            out_row = []
            for n_idx, w_row in enumerate(weight.data):
                acc = sum(a * b for a, b in zip(row, w_row))
                if bias is not None:
                    acc += bias.data[n_idx]
                out_row.append(acc)
            out.append(out_row)
        return _FakeTensor(out, dtype=x.dtype, device=x.device)


class _FakeNN:
    functional = _FakeFunctional()


class _FakeTorch:
    float32 = "float32"
    bfloat16 = "bfloat16"
    float16 = "float16"
    int32 = "int32"
    uint8 = "uint8"
    float8_e4m3fn = "float8_e4m3fn"
    nn = _FakeNN()

    @staticmethod
    def pow(base, exp):
        flat = [base ** v for v in _flatten(exp.data)]
        return _FakeTensor(_unflatten(flat, exp.shape), dtype="float32", device=exp.device)

    @staticmethod
    def rsqrt(t):
        flat = [1.0 / math.sqrt(v) for v in _flatten(t.data)]
        return _FakeTensor(_unflatten(flat, t.shape), dtype=t.dtype, device=t.device)

    @staticmethod
    def full(shape, fill_value, dtype="int32", device="cpu"):
        if isinstance(shape, int):
            shape = (shape,)
        n = 1
        for d in shape:
            n *= d
        return _FakeTensor(_unflatten([fill_value] * n, shape), dtype=dtype, device=device)

    @staticmethod
    def zeros(shape, dtype="int32", device="cpu"):
        return _FakeTorch.full(shape, 0, dtype=dtype, device=device)

    @staticmethod
    def empty(shape, dtype="int32", device="cpu"):
        return _FakeTorch.full(shape, 0, dtype=dtype, device=device)


def _load_module(path: Path, name: str):
    spec = importlib.util.spec_from_file_location(name, str(path))
    mod = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(mod)
    return mod


class HggcSglangFixesTest(unittest.TestCase):
    def _write_tree(
        self,
        root: Path,
        engram_src: str = ENGRAM_R1,
        deep_select_src: str = DEEP_SELECT_HGGC,
        logits_src: str = LOGITS_PROCESSOR,
        dspark_src: str = DSPARK_DRAFT,
        create_gemm_dir: bool = True,
    ) -> None:
        files = {
            "srt/layers/engram.py": engram_src,
            "srt/models/deepseek_v4.py": DEEPSEEK_V4,
            "srt/layers/logits_processor.py": logits_src,
            "kernels/ops/attention/deep_select.py": deep_select_src,
            "srt/layers/quantization/fp8.py": FP8_HGGC,
            "kernels/ops/speculative/dspark/dspark_draft_model.py": dspark_src,
        }
        for rel, content in files.items():
            p = root / rel
            p.parent.mkdir(parents=True, exist_ok=True)
            p.write_text(content, encoding="utf-8")
        if create_gemm_dir:
            (root / "kernels/ops/gemm/configs").mkdir(parents=True, exist_ok=True)

    def _run_installer(
        self, target: Path, allow_missing: bool = False, no_backup: bool = False, check: bool = True
    ) -> subprocess.CompletedProcess:
        cmd = [sys.executable, str(INSTALLER), "--target", str(target)]
        if allow_missing:
            cmd.append("--allow-missing")
        if no_backup:
            cmd.append("--no-backup")
        return subprocess.run(
            cmd, check=check, stdout=subprocess.PIPE, stderr=subprocess.PIPE, universal_newlines=True
        )

    def test_patches_hggc_r1_variant_backups_and_idempotency(self):
        with tempfile.TemporaryDirectory() as d:
            root = Path(d)
            self._write_tree(root, ENGRAM_R1)
            self._run_installer(root)
            patched_relpaths = (
                "srt/layers/engram.py",
                "srt/models/deepseek_v4.py",
                "srt/layers/logits_processor.py",
                "kernels/ops/attention/deep_select.py",
                "srt/layers/quantization/fp8.py",
                "kernels/ops/speculative/dspark/dspark_draft_model.py",
            )
            for rel in patched_relpaths:
                bak = root / (rel + ".bak.hggc")
                self.assertTrue(bak.is_file(), f"Expected backup {bak}")

            engram = (root / "srt/layers/engram.py").read_text(encoding="utf-8")
            dsv4 = (root / "srt/models/deepseek_v4.py").read_text(encoding="utf-8")
            lp = (root / "srt/layers/logits_processor.py").read_text(encoding="utf-8")
            dspark = (root / "kernels/ops/speculative/dspark/dspark_draft_model.py").read_text(encoding="utf-8")
            self.assertIn("[GPUWORKS-HGGC-FIX1] shmem OOM guard (v2)", engram)
            self.assertIn("_hggc_broadcast_error_or_raise", engram)
            self.assertIn("[GPUWORKS-HGGC-V4-NORM] (v4.1)", dsv4)
            self.assertIn('SGLANG_DSV4_SAFE_NORM_BCAST", "0"', dsv4)
            self.assertIn("[GPUWORKS-HGGC-V4-LOGITS] (v4.1)", lp)
            self.assertNotIn('environ.get("SGLANG_DSV4_SAFE_NORM_BCAST"', lp)
            self.assertIn("_ppu_block32_is_bf16", dspark)
            self.assertIn("_ppu_block32_is_cw", dspark)

            # Re-run to verify idempotency
            res2 = self._run_installer(root)
            self.assertIn("[SKIP]", res2.stdout)

    def test_patches_per_node_variant(self):
        with tempfile.TemporaryDirectory() as d:
            root = Path(d)
            self._write_tree(root, ENGRAM_PER_NODE, deep_select_src=DEEP_SELECT_FALLBACK_HELPER)
            self._run_installer(root)
            engram = (root / "srt/layers/engram.py").read_text(encoding="utf-8")
            ds = (root / "kernels/ops/attention/deep_select.py").read_text(encoding="utf-8")
            fp8 = (root / "srt/layers/quantization/fp8.py").read_text(encoding="utf-8")
            dspark = (root / "kernels/ops/speculative/dspark/dspark_draft_model.py").read_text(encoding="utf-8")
            self.assertIn("is_shared=per_node", engram)
            self.assertIn("SGLANG_DEEPSELECT_FP32_CHUNK_MB", ds)
            self.assertIn("[GPUWORKS-HGGC-PPU-BLOCK32-V2]", fp8)
            self.assertIn("[GPUWORKS-HGGC-DSPARK-B32-V2]", dspark)

    def test_upgrade_older_fix1_from_backup_and_fail_without_backup(self):
        with tempfile.TemporaryDirectory() as d:
            root = Path(d)
            self._write_tree(root, ENGRAM_R1)
            engram_path = root / "srt/layers/engram.py"
            bak_path = root / "srt/layers/engram.py.bak.hggc"
            # Simulate an older Fix 1 patch WITH a clean .bak.hggc backup
            bak_path.write_text(ENGRAM_R1, encoding="utf-8")
            engram_path.write_text("# [GPUWORKS-HGGC-FIX1] shmem OOM guard\n" + ENGRAM_R1, encoding="utf-8")
            res = self._run_installer(root)
            self.assertIn("[UPGRADE]", res.stdout)
            self.assertIn("[GPUWORKS-HGGC-FIX1] shmem OOM guard (v2)", engram_path.read_text(encoding="utf-8"))

        with tempfile.TemporaryDirectory() as d:
            root = Path(d)
            self._write_tree(root, ENGRAM_R1)
            engram_path = root / "srt/layers/engram.py"
            # Older Fix 1 marker WITHOUT a backup must fail loudly instead of corrupting backup
            engram_path.write_text("# [GPUWORKS-HGGC-FIX1] shmem OOM guard\n" + ENGRAM_R1, encoding="utf-8")
            res = self._run_installer(root, check=False)
            self.assertNotEqual(res.returncode, 0)
            self.assertIn("cannot safely upgrade", res.stderr)

    def test_engram_available_host_mem_cgroup_v2_and_v1_reclaimable(self):
        with tempfile.TemporaryDirectory() as d:
            root = Path(d)
            self._write_tree(root, ENGRAM_R1)
            self._run_installer(root)
            engram_src = (root / "srt/layers/engram.py").read_text(encoding="utf-8")
            helper_src = engram_src.split("# [GPUWORKS-HGGC-FIX1] shmem OOM guard (v2)", 1)[1].split("class _HostTable:", 1)[0]
            ns = {"os": os, "mmap": __import__("mmap"), "np": None, "torch": None}
            exec(compile(helper_src, "engram_helpers.py", "exec"), ns)
            avail_fn = ns["_hggc_available_host_mem_bytes"]

            GiB = 1024 ** 3
            meminfo = root / "meminfo"
            cg2 = root / "cg2"
            cg1 = root / "cg1"
            cg2.mkdir()
            cg1.mkdir()

            # 1) cgroup v2: limit=500G, cur=450G, inactive_file=300G -> 500 - 450 + 300 = 350G
            meminfo.write_text(f"MemAvailable: {600 * 1024 * 1024} kB\n", encoding="utf-8")
            (cg2 / "memory.max").write_text(str(500 * GiB), encoding="utf-8")
            (cg2 / "memory.current").write_text(str(450 * GiB), encoding="utf-8")
            (cg2 / "memory.stat").write_text(f"anon {150 * GiB}\ninactive_file {300 * GiB}\n", encoding="utf-8")
            got_v2 = avail_fn(str(meminfo), str(cg2), str(cg1 / "nonexistent"))
            self.assertEqual(got_v2, 350 * GiB)

            # 2) cgroup v2 capped at limit when limit - cur + inactive_file > limit
            (cg2 / "memory.current").write_text(str(100 * GiB), encoding="utf-8")
            (cg2 / "memory.stat").write_text(f"inactive_file {200 * GiB}\n", encoding="utf-8")
            got_v2_cap = avail_fn(str(meminfo), str(cg2), str(cg1 / "nonexistent"))
            self.assertEqual(got_v2_cap, 500 * GiB)

            # 3) cgroup v1: limit=400G, usage=380G, total_inactive_file=200G -> 220G
            (cg1 / "memory.limit_in_bytes").write_text(str(400 * GiB), encoding="utf-8")
            (cg1 / "memory.usage_in_bytes").write_text(str(380 * GiB), encoding="utf-8")
            (cg1 / "memory.stat").write_text(
                f"inactive_file {10 * GiB}\ntotal_inactive_file {200 * GiB}\n", encoding="utf-8"
            )
            got_v1 = avail_fn(str(meminfo), str(cg2 / "nonexistent"), str(cg1))
            self.assertEqual(got_v1, 220 * GiB)

            # 4) cgroup v1 capped at limit
            (cg1 / "memory.usage_in_bytes").write_text(str(50 * GiB), encoding="utf-8")
            (cg1 / "memory.stat").write_text(f"total_inactive_file {100 * GiB}\n", encoding="utf-8")
            got_v1_cap = avail_fn(str(meminfo), str(cg2 / "nonexistent"), str(cg1))
            self.assertEqual(got_v1_cap, 400 * GiB)

    def test_engram_drop_cache_before_oom_and_coordinated_multirank_error(self):
        with tempfile.TemporaryDirectory() as d:
            root = Path(d)
            self._write_tree(root, ENGRAM_R1)
            self._run_installer(root)
            engram_src = (root / "srt/layers/engram.py").read_text(encoding="utf-8")

            # Build fake execution namespace for patched _HostTable
            class FakeCudart:
                def cudaHostRegister(self, ptr, nbytes, flags):
                    return 0

            class FakeCuda:
                def cudart(self):
                    return FakeCudart()

            class FakeBuf:
                def data_ptr(self):
                    return 0x1000

            class FakeTorchObj:
                uint8 = "uint8"
                cuda = FakeCuda()

                @staticmethod
                def frombuffer(mm, dtype=None):
                    return FakeBuf()

            class FakeMmapMod:
                MAP_SHARED = 1
                MAP_PRIVATE = 2
                MAP_ANONYMOUS = 4
                PROT_READ = 1
                PROT_WRITE = 2
                PAGESIZE = 4096
                mmap = object

                def __call__(self, *args, **kwargs):
                    return bytearray(args[1])

            class FakeOs:
                environ = dict(os.environ)

                @staticmethod
                def memfd_create(name, flags):
                    return 42

                @staticmethod
                def ftruncate(fd, nbytes):
                    pass

            class SharedCollective:
                def __init__(self, world_size):
                    self._bar = threading.Barrier(world_size)
                    self._bcast_val = None

                def make_group(self, rank, world_size):
                    parent = self

                    class _Group:
                        rank_in_group = rank

                        def __init__(self):
                            self.world_size = world_size

                        def barrier(self):
                            parent._bar.wait(timeout=5.0)

                        def broadcast_object(self, obj, src=0):
                            if self.rank_in_group == src:
                                parent._bcast_val = obj
                            parent._bar.wait(timeout=5.0)
                            val = parent._bcast_val
                            parent._bar.wait(timeout=5.0)
                            return val

                    return _Group()

            # Case A: Drop cache frees memory so re-sampled check succeeds (no false OOM)
            dropped = []
            avail_state = {"val": 50}  # initially < nbytes / 0.92 (nbytes=100)

            def fake_drop(reason):
                dropped.append(reason)
                avail_state["val"] = 200  # after drop cache, plenty of headroom

            def fake_avail():
                return avail_state["val"]

            fake_mmap_mod = FakeMmapMod()
            fake_mmap_mod.mmap = lambda *a, **kw: bytearray(a[1])

            ns = {
                "os": FakeOs,
                "mmap": fake_mmap_mod,
                "np": type("NP", (), {"uint8": "u8", "frombuffer": staticmethod(lambda mm, dtype=None: mm)})(),
                "torch": FakeTorchObj(),
            }
            engram_body = engram_src.split("def _drop_page_cache_once", 1)[1]
            exec(compile("def _drop_page_cache_once" + engram_body, "patched_engram.py", "exec"), ns)
            ns["_drop_page_cache_once"] = fake_drop
            ns["_hggc_available_host_mem_bytes"] = fake_avail
            ns["_hggc_static_host_mem_limit_bytes"] = lambda: 1000
            ns["_hggc_prefault_mmap_chunks"] = lambda mm, nbytes: None

            coll = SharedCollective(2)
            errs = [None, None]

            def run_rank(r):
                try:
                    ns["_HostTable"]("shared", 100, "engram", coll.make_group(r, 2))
                except Exception as exc:
                    errs[r] = exc

            threads = [threading.Thread(target=run_rank, args=(r,)) for r in range(2)]
            for t in threads:
                t.start()
            for t in threads:
                t.join(timeout=5.0)
                self.assertFalse(t.is_alive(), "Rank deadlocked on barrier")
            self.assertEqual(errs, [None, None])
            self.assertGreaterEqual(len(dropped), 1)

            # Case B: Genuine OOM even after drop cache -> BOTH ranks raise RuntimeError (ZERO deadlock!)
            avail_state["val"] = 50
            ns["_drop_page_cache_once"] = lambda reason: None  # cache drop cannot free enough
            coll2 = SharedCollective(2)
            errs2 = [None, None]

            def run_rank_oom(r):
                try:
                    ns["_HostTable"]("shared", 100, "engram", coll2.make_group(r, 2))
                except Exception as exc:
                    errs2[r] = exc

            threads2 = [threading.Thread(target=run_rank_oom, args=(r,)) for r in range(2)]
            for t in threads2:
                t.start()
            for t in threads2:
                t.join(timeout=5.0)
                self.assertFalse(t.is_alive(), "Peer rank hung in barrier() when rank 0 hit OOM!")
            for r in range(2):
                self.assertIsInstance(errs2[r], RuntimeError)
                self.assertIn("Insufficient host/cgroup memory", str(errs2[r]))

            # Case C: Single-rank _open_shared_fd raises before memfd_create after drop-cache re-sample
            memfd_called = []
            FakeOs.memfd_create = staticmethod(lambda name, flags: memfd_called.append(name) or 99)
            single_tbl = object.__new__(ns["_HostTable"])
            single_tbl.group = type("G1", (), {"rank_in_group": 0, "world_size": 1})()
            with self.assertRaises(RuntimeError) as ctx:
                single_tbl._open_shared_fd(100, "engram_single")
            self.assertIn("Insufficient host/cgroup memory", str(ctx.exception))
            self.assertEqual(memfd_called, [])

    def test_engram_serial_host_register_auto_mode(self):
        with tempfile.TemporaryDirectory() as d:
            root = Path(d)
            self._write_tree(root, ENGRAM_R1)
            self._run_installer(root)
            engram_src = (root / "srt/layers/engram.py").read_text(encoding="utf-8")

            events = []

            class FakeCudart:
                def cudaHostRegister(self, ptr, nbytes, flags):
                    events.append(("register", ptr, nbytes))
                    return 0

            class FakeCuda:
                def cudart(self):
                    return FakeCudart()

            class FakeTorchObj:
                cuda = FakeCuda()

            class FakeGroup:
                world_size = 4
                rank_in_group = 1

                def barrier(self):
                    events.append(("barrier",))

            ns = {"os": os, "mmap": __import__("mmap"), "np": None, "torch": FakeTorchObj()}
            helper_src = engram_src.split("# [GPUWORKS-HGGC-FIX1] shmem OOM guard (v2)", 1)[1].split("class _HostTable:", 1)[0]
            exec(compile(helper_src, "engram_helpers.py", "exec"), ns)
            reg_fn = ns["_hggc_register_host_table"]

            nbytes = 189 * (1024 ** 3)
            old_env = os.environ.pop("SGLANG_ENGRAM_SERIAL_HOST_REGISTER", None)
            try:
                ns["_hggc_static_host_mem_limit_bytes"] = lambda: 2048 * (1024 ** 3)
                events.clear()
                reg_fn(0x1000, nbytes, FakeGroup(), is_shared=True)
                self.assertEqual(events, [("register", 0x1000, nbytes)])

                ns["_hggc_static_host_mem_limit_bytes"] = lambda: 512 * (1024 ** 3)
                events.clear()
                reg_fn(0x2000, nbytes, FakeGroup(), is_shared=True)
                self.assertEqual(
                    events,
                    [("barrier",), ("register", 0x2000, nbytes), ("barrier",), ("barrier",), ("barrier",)],
                )

                ns["_hggc_static_host_mem_limit_bytes"] = lambda: 2048 * (1024 ** 3)
                os.environ["SGLANG_ENGRAM_SERIAL_HOST_REGISTER"] = "1"
                events.clear()
                reg_fn(0x3000, nbytes, FakeGroup(), is_shared=True)
                self.assertEqual(events.count(("barrier",)), 4)

                ns["_hggc_static_host_mem_limit_bytes"] = lambda: 256 * (1024 ** 3)
                os.environ["SGLANG_ENGRAM_SERIAL_HOST_REGISTER"] = "0"
                events.clear()
                reg_fn(0x4000, nbytes, FakeGroup(), is_shared=True)
                self.assertEqual(events, [("register", 0x4000, nbytes)])
            finally:
                if old_env is None:
                    os.environ.pop("SGLANG_ENGRAM_SERIAL_HOST_REGISTER", None)
                else:
                    os.environ["SGLANG_ENGRAM_SERIAL_HOST_REGISTER"] = old_env

    def test_deep_select_1m_chunking_boundaries(self):
        with tempfile.TemporaryDirectory() as d:
            root = Path(d)
            self._write_tree(root, ENGRAM_R1)
            self._run_installer(root)
            ds_src = (root / "kernels/ops/attention/deep_select.py").read_text(encoding="utf-8")

            ragged_calls = []
            paged_calls = []

            def fake_ragged(scores, lens, out_offsets, out_indices):
                ragged_calls.append((scores.shape, lens.shape, out_offsets.shape, out_indices.shape))
                for i in range(scores.shape[0]):
                    out_indices.data[i][0] = int(scores.data[i][0])

            def fake_paged(scores, lens, page_table, out_indices, page_size):
                paged_calls.append((scores.shape, page_table.shape, page_size))
                for i in range(scores.shape[0]):
                    out_indices.data[i][0] = int(scores.data[i][0])

            ns = {
                "torch": _FakeTorch,
                "warn_no_backend": lambda: None,
                "topk_transform_ragged_v2": fake_ragged,
                "topk_transform_paged": fake_paged,
            }
            exec(compile(ds_src, "patched_deep_select.py", "exec"), ns)

            # Force 16 MiB cap (minimum enforced by max(16, ...)): width=2_097_152 -> 8 MiB/row -> step=2 rows
            # Use a lightweight mock input tensor whose shape reports width=2_097_152 without allocating huge memory.
            class _BigShapeTensor:
                def __init__(self, rows, width, row_vals=None):
                    self.shape = (rows, width)
                    self.device = "cpu"
                    self._vals = row_vals if row_vals is not None else [float(i + 1) for i in range(rows)]

                def float(self):
                    return _FakeTensor([[v] for v in self._vals], dtype="float32")

                def __getitem__(self, sl):
                    sub = self._vals[sl]
                    return _BigShapeTensor(len(sub), self.shape[1], sub)

            old_chunk = os.environ.get("SGLANG_DEEPSELECT_FP32_CHUNK_MB")
            os.environ["SGLANG_DEEPSELECT_FP32_CHUNK_MB"] = "16"
            try:
                # 5 rows * 8 MiB = 40 MiB > 16 MiB -> step=2 -> chunks of 2, 2, 1
                inp = _BigShapeTensor(5, 2 * 1024 * 1024)
                _, out_r = ns["_rank_fp32"](
                    inp, 1, end=None, output_idx=None, output_idx_offset=None, idx_oob_fill_value=-1
                )
                self.assertEqual([c[0][0] for c in ragged_calls], [2, 2, 1])
                self.assertEqual([row[0] for row in out_r.data], [1, 2, 3, 4, 5])

                # Paged with per-row page_table (shape[0] == rows -> sliced per chunk)
                pt_per_row = _FakeTensor([[i] for i in range(5)], dtype="int32")
                out_p = ns["_paged_fp32"](
                    inp, 1, page_table=pt_per_row, page_size=64, end=None, output_idx=None, idx_oob_fill_value=-1
                )
                self.assertEqual([(c[0][0], c[1][0]) for c in paged_calls], [(2, 2), (2, 2), (1, 1)])
                self.assertEqual([row[0] for row in out_p.data], [1, 2, 3, 4, 5])

                # Paged with shared page_table (shape[0] != rows -> NOT sliced)
                paged_calls.clear()
                pt_shared = _FakeTensor([[99]], dtype="int32")
                ns["_paged_fp32"](
                    inp, 1, page_table=pt_shared, page_size=64, end=None, output_idx=None, idx_oob_fill_value=-1
                )
                self.assertEqual([(c[0][0], c[1][0]) for c in paged_calls], [(2, 1), (2, 1), (1, 1)])

                # Small input (<= 16 MiB) -> single unchunked call
                ragged_calls.clear()
                small_inp = _BigShapeTensor(2, 1024)
                ns["_rank_fp32"](
                    small_inp, 1, end=None, output_idx=None, output_idx_offset=None, idx_oob_fill_value=-1
                )
                self.assertEqual(len(ragged_calls), 1)
                self.assertEqual(ragged_calls[0][0][0], 2)
            finally:
                if old_chunk is None:
                    os.environ.pop("SGLANG_DEEPSELECT_FP32_CHUNK_MB", None)
                else:
                    os.environ["SGLANG_DEEPSELECT_FP32_CHUNK_MB"] = old_chunk

    def test_fp8_ppu_block32_bf16_and_channelwise_plain_and_tuple_inputs(self):
        with tempfile.TemporaryDirectory() as d:
            root = Path(d)
            self._write_tree(root, ENGRAM_R1)
            self._run_installer(root)
            fp8_src = (root / "srt/layers/quantization/fp8.py").read_text(encoding="utf-8")

            cw_calls = []

            def fake_apply_fp8_linear(**kwargs):
                # Faithful channelwise apply_fp8_linear validation: rejects uint8 and 2D block scales (G > 1)
                sc = kwargs.get("input_scale")
                x_arg = kwargs["input"]
                if sc is not None:
                    if sc.dtype == "uint8":
                        raise RuntimeError("channelwise apply_fp8_linear does not accept uint8 UE8M0 input_scale")
                    ok = (
                        sc.ndim == 0
                        or sc.shape == (1,)
                        or (sc.ndim == x_arg.ndim - 1 and sc.shape == x_arg.shape[:-1])
                        or (sc.ndim == x_arg.ndim and sc.shape[:-1] == x_arg.shape[:-1] and sc.shape[-1] == 1)
                    )
                    if not ok:
                        raise RuntimeError(
                            f"channelwise apply_fp8_linear rejects block input_scale {sc.shape} for input {x_arg.shape}"
                        )
                cw_calls.append(kwargs)
                return ("cw_ok", kwargs)

            ns = {
                "torch": _FakeTorch,
                "use_intel_amx_backend": lambda layer: False,
                "apply_fp8_linear": fake_apply_fp8_linear,
            }
            exec(compile(fp8_src, "patched_fp8.py", "exec"), ns)
            method = ns["Fp8LinearMethod"]()
            method.block_quant = True
            method.cutlass_fp8_supported = True
            method.weight_block_size = [2, 2]

            # Layer in bf16 mode: weight shape (N=2, K=4)
            layer_bf16 = type("Layer", (), {})()
            layer_bf16._ppu_block32_is_bf16 = True
            layer_bf16._ppu_block32_is_cw = False
            layer_bf16.weight = _FakeTensor([[1.0, 0.0, 1.0, 0.0], [0.0, 1.0, 0.0, 1.0]], dtype="bfloat16")
            bias = _FakeTensor([0.5, -0.5], dtype="bfloat16")

            # 1) Plain tensor input
            x_plain = _FakeTensor([[2.0, 3.0, 4.0, 5.0]], dtype="float32")
            out_plain = method.apply(layer_bf16, x_plain, bias=bias)
            self.assertEqual(out_plain.dtype, "bfloat16")
            self.assertEqual(out_plain.data, [[6.5, 7.5]])

            # 2) Pre-quantized tuple (x_q, scalar_scale)
            x_q = _FakeTensor([[1.0, 2.0, 3.0, 4.0]], dtype="float8_e4m3fn")
            out_scalar = method.apply(layer_bf16, (x_q, _FakeTensor(2.0, dtype="float32")), bias=bias)
            self.assertEqual(out_scalar.dtype, "bfloat16")
            self.assertEqual(out_scalar.data, [[8.5, 11.5]])  # [2,4,6,8] @ W.T + [0.5,-0.5]

            # 3) Pre-quantized tuple with per-token 1D scale (M,)
            x_q2 = _FakeTensor([[1.0, 1.0, 1.0, 1.0], [1.0, 1.0, 1.0, 1.0]], dtype="float8_e4m3fn")
            out_tok = method.apply(layer_bf16, (x_q2, _FakeTensor([2.0, 3.0], dtype="float32")))
            self.assertEqual(out_tok.data, [[4.0, 4.0], [6.0, 6.0]])

            # 4) Pre-quantized tuple with block/group scale (M, G=2) for K=4 (group_k=2)
            # Row 0: [1, 2 | 3, 4] * [10, 10 | 2, 2] = [10, 20, 6, 8] -> [16, 28]
            x_blk_scale = _FakeTensor([[10.0, 2.0]], dtype="float32")
            out_blk = method.apply(layer_bf16, (x_q, x_blk_scale))
            self.assertEqual(out_blk.data, [[16.0, 28.0]])

            # 4b) Square (M == G == 2) asymmetric block scale must NOT transpose
            x_q_sq = _FakeTensor([[1.0, 2.0, 3.0, 4.0], [1.0, 1.0, 1.0, 1.0]], dtype="float8_e4m3fn")
            sq_scale = _FakeTensor([[10.0, 2.0], [3.0, 5.0]], dtype="float32")
            out_sq = method.apply(layer_bf16, (x_q_sq, sq_scale))
            self.assertEqual(out_sq.data, [[16.0, 28.0], [8.0, 8.0]])

            # 4c) Transposed column-major block scale (G=2, M=1) transposes cleanly to (M=1, G=2)
            x_blk_scale_t = _FakeTensor([[10.0], [2.0]], dtype="float32")
            out_blk_t = method.apply(layer_bf16, (x_q, x_blk_scale_t))
            self.assertEqual(out_blk_t.data, [[16.0, 28.0]])

            # 4d) Malformed or wrong-group scale shapes fail loudly instead of silently reshaping
            for bad_scale in (
                _FakeTensor([[1.0, 2.0, 3.0]], dtype="float32"),
                _FakeTensor([[1.0], [2.0], [3.0], [4.0]], dtype="float32"),
                _FakeTensor([[1.0, 2.0], [3.0, 4.0], [5.0, 6.0]], dtype="float32"),
            ):
                with self.assertRaises(RuntimeError):
                    method.apply(layer_bf16, (x_q, bad_scale))

            # 5) Pre-quantized 3-tuple with UE8M0 uint8 block scale (128 -> 2^1=2, 129 -> 2^2=4) + out_dtype
            # Row 0: [1, 2 | 3, 4] * [2, 2 | 4, 4] = [2, 4, 12, 16] -> [14, 20]
            ue8m0_scale = _FakeTensor([[128, 129]], dtype="uint8")
            out_u8 = method.apply(layer_bf16, (x_q, ue8m0_scale, "float32"))
            self.assertEqual(out_u8.dtype, "float32")
            self.assertEqual(out_u8.data, [[14.0, 20.0]])

            # 6) Channelwise mode: plain tensor, scalar/per-token tuple pass-through, and block/UE8M0 dequant fallback
            layer_cw = type("Layer", (), {})()
            layer_cw._ppu_block32_is_bf16 = False
            layer_cw._ppu_block32_is_cw = True
            layer_cw.weight = _FakeTensor([[1.0]], dtype="float8_e4m3fn")
            layer_cw.weight_scale = _FakeTensor([[1.0]], dtype="float32")

            # 6a) Plain tensor
            method.apply(layer_cw, x_plain, bias=bias)
            # 6b) Scalar / per-token (M, 1) float scale passes through directly
            s_tok = _FakeTensor([[2.0]], dtype="float32")
            method.apply(layer_cw, (x_q, s_tok, "bfloat16"), bias=bias)
            # 6c) 2D block scale (M=1, G=2) MUST dequantize to BF16 and pass input_scale=None
            method.apply(layer_cw, (x_q, x_blk_scale, "bfloat16"), bias=bias)
            # 6d) UE8M0 uint8 block scale MUST dequantize and pass input_scale=None
            method.apply(layer_cw, (x_q, ue8m0_scale, "float32"), bias=bias)
            # 6e) Malformed block scale raises RuntimeError
            with self.assertRaises(RuntimeError):
                method.apply(layer_cw, (x_q, _FakeTensor([[1.0, 2.0, 3.0]], dtype="float32"), "bfloat16"), bias=bias)

            self.assertEqual(len(cw_calls), 4)
            self.assertIs(cw_calls[0]["input"], x_plain)
            self.assertTrue(cw_calls[0]["use_per_token_if_dynamic"])
            self.assertIs(cw_calls[1]["input"], x_q)
            self.assertIs(cw_calls[1]["input_scale"], s_tok)
            self.assertEqual(cw_calls[1]["pre_quant_output_dtype"], "bfloat16")
            self.assertIsNone(cw_calls[2]["input_scale"])
            self.assertEqual(cw_calls[2]["input"].dtype, "bfloat16")
            self.assertEqual(cw_calls[2]["input"].data, [[10.0, 20.0, 6.0, 8.0]])
            self.assertIsNone(cw_calls[3]["input_scale"])
            self.assertEqual(cw_calls[3]["input"].dtype, "float32")
            self.assertEqual(cw_calls[3]["input"].data, [[2.0, 4.0, 12.0, 16.0]])

    def test_dspark_commit_kv_proj_fused_handles_cw_and_bf16(self):
        with tempfile.TemporaryDirectory() as d:
            root = Path(d)
            self._write_tree(root, ENGRAM_R1)
            self._run_installer(root)
            dsrc = (root / "kernels/ops/speculative/dspark/dspark_draft_model.py").read_text(encoding="utf-8")

            stacked_calls = []
            ns = {"_stacked_wkv_weight": lambda *, wkv_linears: stacked_calls.append(wkv_linears) or "stacked"}
            exec(compile(dsrc, "patched_dspark.py", "exec"), ns)
            fn = ns["commit_kv_proj_fused"]

            class _Lin:
                def __init__(self, tag, cw=False, bf16=False):
                    self.tag = tag
                    self._ppu_block32_is_cw = cw
                    self._ppu_block32_is_bf16 = bf16

                def __call__(self, x):
                    return (_FakeTensor([[x]], dtype="bfloat16"), None)

            # Both cw and bf16 bypass _stacked_wkv_weight
            res_cw = fn(main_x=7.0, wkv_linears=[_Lin("cw", cw=True)])
            self.assertEqual(len(res_cw), 1)
            self.assertEqual(res_cw[0].data, [[7.0]])
            self.assertEqual(stacked_calls, [])

            res_bf16 = fn(main_x=9.0, wkv_linears=[_Lin("bf16", bf16=True)])
            self.assertEqual(len(res_bf16), 1)
            self.assertEqual(res_bf16[0].data, [[9.0]])
            self.assertEqual(stacked_calls, [])

            # Plain layer still calls _stacked_wkv_weight
            res_plain = fn(main_x=3.0, wkv_linears=[_Lin("plain")])
            self.assertEqual(res_plain, ["stacked"])
            self.assertEqual(len(stacked_calls), 1)

    def test_decoupled_safe_norm_bcast_and_logits_sync_hidden(self):
        with tempfile.TemporaryDirectory() as d:
            root = Path(d)
            self._write_tree(root, ENGRAM_R1)
            self._run_installer(root)
            dsv4_src = (root / "srt/models/deepseek_v4.py").read_text(encoding="utf-8")
            lp_src = (root / "srt/layers/logits_processor.py").read_text(encoding="utf-8")

            bcast_calls = []

            class _Dist:
                @staticmethod
                def broadcast(tensor, src, group):
                    bcast_calls.append((src, group))

            class _Cuda:
                @staticmethod
                def is_current_stream_capturing():
                    return False

            fake_torch = type("T", (_FakeTorch,), {"distributed": _Dist(), "cuda": _Cuda()})

            class _TPGroup:
                world_size = 8
                rank_in_group = 0
                ranks = list(range(8))
                device_group = "dev_grp"

            class _Parallel:
                tp_group = _TPGroup()
                attn_tp_group = _TPGroup()
                attn_dp_size = 1
                enable_dp_lm_head = False

            class _ForwardMode:
                name = "DECODE"

                def is_decode_or_idle(self):
                    return True

                def is_target_verify(self):
                    return False

            class _ForwardCtx:
                def scoped(self, **kwargs):
                    return contextlib.nullcontext()

            ns_dsv4 = {"torch": fake_torch, "get_parallel": lambda: _Parallel()}
            exec(compile(dsv4_src, "patched_dsv4.py", "exec"), ns_dsv4)
            model = ns_dsv4["DeepSeekV4Model"]()
            model.hc_pre_from_prev_sublayer = True
            model.norm = type("Norm", (), {"variance_epsilon": 1e-6, "weight": _FakeTensor([1.0, 1.0])})()
            fb = type("FB", (), {"forward_mode": _ForwardMode(), "attn_cp_metadata": None})()

            ns_lp = {
                "torch": fake_torch,
                "get_parallel": lambda: _Parallel(),
                "get_forward": lambda: _ForwardCtx(),
                "use_mm_out_dtype": True,
            }
            exec(compile(lp_src, "patched_lp.py", "exec"), ns_lp)

            saved_norm = os.environ.pop("SGLANG_DSV4_SAFE_NORM_BCAST", None)
            saved_sync = os.environ.pop("SGLANG_LOGITS_SYNC_HIDDEN", None)
            try:
                # Default env: SAFE_NORM_BCAST=0 (no norm bcast), LOGITS_SYNC_HIDDEN=1 (sync ON)
                bcast_calls.clear()
                model.forward(_FakeTensor([[3.0, 4.0]]), forward_batch=fb)
                self.assertEqual(bcast_calls, [], "SGLANG_DSV4_SAFE_NORM_BCAST must default to 0")

                lp = ns_lp["LogitsProcessor"](type("Cfg", (), {})())
                self.assertTrue(lp._sync_hidden_before_lm_head_hggc)
                self.assertFalse(lp.multimem_enabled)
                lp._get_logits(_FakeTensor([[1.0, 2.0]]), type("Head", (), {"weight": _FakeTensor([[1.0, 1.0]])})(), fb)
                self.assertEqual(len(bcast_calls), 1)

                # Setting SAFE_NORM_BCAST=0 must NOT disable LOGITS_SYNC_HIDDEN
                os.environ["SGLANG_DSV4_SAFE_NORM_BCAST"] = "0"
                lp2 = ns_lp["LogitsProcessor"](type("Cfg", (), {})())
                self.assertTrue(lp2._sync_hidden_before_lm_head_hggc)

                # Setting SAFE_NORM_BCAST=1 and LOGITS_SYNC_HIDDEN=0 works independently
                os.environ["SGLANG_DSV4_SAFE_NORM_BCAST"] = "1"
                os.environ["SGLANG_LOGITS_SYNC_HIDDEN"] = "0"
                bcast_calls.clear()
                model.forward(_FakeTensor([[3.0, 4.0]]), forward_batch=fb)
                self.assertEqual(len(bcast_calls), 1)

                lp3 = ns_lp["LogitsProcessor"](type("Cfg", (), {})())
                self.assertFalse(lp3._sync_hidden_before_lm_head_hggc)
                bcast_calls.clear()
                lp3._get_logits(_FakeTensor([[1.0, 2.0]]), type("Head", (), {"weight": _FakeTensor([[1.0, 1.0]])})(), fb)
                self.assertEqual(bcast_calls, [])
            finally:
                for k, v in (("SGLANG_DSV4_SAFE_NORM_BCAST", saved_norm), ("SGLANG_LOGITS_SYNC_HIDDEN", saved_sync)):
                    if v is None:
                        os.environ.pop(k, None)
                    else:
                        os.environ[k] = v

    def test_debug_057_probe_rank_consistent_collectives(self):
        with tempfile.TemporaryDirectory() as d:
            root = Path(d)
            self._write_tree(root, ENGRAM_R1)
            self._run_installer(root)
            lp_src = (root / "srt/layers/logits_processor.py").read_text(encoding="utf-8")

            for sync_val in ("1", "0"):
                with self.subTest(SGLANG_LOGITS_SYNC_HIDDEN=sync_val):
                    bcast_counts = {0: 0, 4: 0}
                    current_rank = {"r": 0}
                    ref_r0 = _FakeTensor([[1.0, 2.0]])

                    class _Dist:
                        @staticmethod
                        def broadcast(tensor, src, group):
                            bcast_counts[current_rank["r"]] += 1
                            tensor.copy_from(ref_r0)

                    class _Cuda:
                        @staticmethod
                        def is_current_stream_capturing():
                            return False

                    fake_torch = type("T", (_FakeTorch,), {"distributed": _Dist(), "cuda": _Cuda()})

                    class _TPGroup:
                        world_size = 8
                        ranks = list(range(8))
                        device_group = "dev_grp"

                        @property
                        def rank_in_group(self):
                            return current_rank["r"]

                    class _Parallel:
                        tp_group = _TPGroup()
                        attn_tp_group = _TPGroup()

                    class _ForwardCtx:
                        def scoped(self, **kwargs):
                            return contextlib.nullcontext()

                    ns_lp = {
                        "torch": fake_torch,
                        "get_parallel": lambda: _Parallel(),
                        "get_forward": lambda: _ForwardCtx(),
                        "use_mm_out_dtype": True,
                    }
                    exec(compile(lp_src, "patched_lp_probe.py", "exec"), ns_lp)

                    saved = {
                        k: os.environ.get(k)
                        for k in ("SGLANG_DEBUG_057_PROBE", "SGLANG_DEBUG_057_PROBE_MAX_STEPS", "SGLANG_LOGITS_SYNC_HIDDEN")
                    }
                    os.environ["SGLANG_DEBUG_057_PROBE"] = "1"
                    os.environ["SGLANG_DEBUG_057_PROBE_MAX_STEPS"] = "60"
                    os.environ["SGLANG_LOGITS_SYNC_HIDDEN"] = sync_val
                    try:
                        lp_r0 = ns_lp["LogitsProcessor"](type("Cfg", (), {})())
                        lp_r4 = ns_lp["LogitsProcessor"](type("Cfg", (), {})())
                        head = type("Head", (), {"weight": _FakeTensor([[1.0, 1.0]])})()
                        meta = type("Meta", (), {"forward_mode": type("FM", (), {"name": "TARGET_VERIFY"})()})()
                        buf = io.StringIO()
                        with contextlib.redirect_stdout(buf):
                            for _ in range(70):
                                current_rank["r"] = 0
                                lp_r0._get_logits(_FakeTensor([[1.0, 2.0]]), head, meta)
                                current_rank["r"] = 4
                                # Rank 4 diverges on every step (> 40 times)
                                lp_r4._get_logits(_FakeTensor([[9.0, 9.0]]), head, meta)

                        expected_bcasts = 60 + (70 if sync_val == "1" else 0)
                        self.assertEqual(bcast_counts[0], expected_bcasts)
                        self.assertEqual(bcast_counts[4], expected_bcasts)
                        # Diverge print capped at 40 even though diverge_count reached 60
                        self.assertEqual(lp_r4._debug_logits_diverge_count, 60)
                        self.assertEqual(buf.getvalue().count("[HGGC-V4-PROBE][DIVERGE]"), 40)

                        # Empty tensor on idle DP rank must NOT crash probe (.numel() == 0)
                        lp_empty = ns_lp["LogitsProcessor"](type("Cfg", (), {})())
                        empty_t = _FakeTensor([], dtype="float32")
                        empty_t.shape = (0, 2)
                        current_rank["r"] = 0
                        ref_r0 = empty_t
                        with contextlib.redirect_stdout(io.StringIO()):
                            lp_empty._get_logits(empty_t, head, meta)
                    finally:
                        for k, v in saved.items():
                            if v is None:
                                os.environ.pop(k, None)
                            else:
                                os.environ[k] = v

    def test_strict_missing_anchor_and_dir_errors(self):
        # 1) Missing GEMM dst_dir fails when allow_missing=False
        with tempfile.TemporaryDirectory() as d:
            root = Path(d)
            self._write_tree(root, ENGRAM_R1, create_gemm_dir=False)
            res = self._run_installer(root, allow_missing=False, check=False)
            self.assertNotEqual(res.returncode, 0)
            self.assertIn("GEMM configs directory not found", res.stderr)

        # 2) Missing dspark_draft_model.py anchor fails when allow_missing=False
        with tempfile.TemporaryDirectory() as d:
            root = Path(d)
            self._write_tree(root, ENGRAM_R1, dspark_src="def commit_kv_proj_fused():\n    return []\n")
            res = self._run_installer(root, allow_missing=False, check=False)
            self.assertNotEqual(res.returncode, 0)
            self.assertIn("dspark_draft_model.py anchor", res.stderr)

        # 3) enable_multimem_all_gather NOT consumed after init_anchor fails loudly
        bad_lp = LOGITS_PROCESSOR.replace("self.multimem_enabled = enable_multimem_all_gather", "self.multimem_enabled = False")
        with tempfile.TemporaryDirectory() as d:
            root = Path(d)
            self._write_tree(root, ENGRAM_R1, logits_src=bad_lp)
            res = self._run_installer(root, allow_missing=False, check=False)
            self.assertNotEqual(res.returncode, 0)
            self.assertIn("enable_multimem_all_gather is not consumed", res.stderr)

        # 4) Missing GEMM src_dir raises FileNotFoundError when allow_missing=False
        sys.path.insert(0, str(FIX_DIR))
        try:
            perf_mod = _load_module(FIX_DIR / "patch_perf_and_oom.py", "patch_perf_and_oom_test")
            with tempfile.TemporaryDirectory() as d:
                root = Path(d)
                (root / "kernels/ops/gemm/configs").mkdir(parents=True)
                with self.assertRaises(FileNotFoundError):
                    perf_mod.install_zw_m890p_gemm_configs(root, allow_missing=False, src_dir=root / "missing_src")
        finally:
            if str(FIX_DIR) in sys.path:
                sys.path.remove(str(FIX_DIR))

    def test_allow_missing_skips_older_sglang_cleanly(self):
        with tempfile.TemporaryDirectory() as d:
            root = Path(d)
            (root / "srt/layers").mkdir(parents=True)
            (root / "srt/layers/logits_processor.py").write_text("class LogitsProcessor:\n    pass\n", encoding="utf-8")
            res = self._run_installer(root, allow_missing=True)
            self.assertIn("[SKIP]", res.stdout)

    def test_installs_zw_m890p_gemm_configs_strictly_device_keyed(self):
        src_dir = FIX_DIR / "gemm-configs-zw-m890p"
        self.assertTrue(src_dir.is_dir(), "Missing bundled ZW-M890P GEMM configs directory")
        bundled = sorted(src_dir.glob("*.json"))
        self.assertEqual(len(bundled), 28)
        for cfg in bundled:
            self.assertIn("device_name=ZW-M890P", cfg.name)
            parsed = json.loads(cfg.read_text(encoding="utf-8"))
            self.assertIsInstance(parsed, dict)
            self.assertGreater(len(parsed), 0)
            bm = re.search(r"block_shape=\[(\d+),\s*(\d+)\]", cfg.name)
            if bm:
                group_k = int(bm.group(2))
                for m_key, params in parsed.items():
                    bk = int(params["BLOCK_SIZE_K"])
                    self.assertLessEqual(bk, group_k)
                    self.assertEqual(group_k % bk, 0)

        with tempfile.TemporaryDirectory() as d:
            root = Path(d)
            self._write_tree(root, ENGRAM_R1)
            cfg_dst = root / "kernels/ops/gemm/configs"
            other = cfg_dst / "N=512,K=5120,device_name=PPU-ZW810E,dtype=fp8_w8a8_channelwise.json"
            other.write_text('{"sentinel": true}', encoding="utf-8")

            res = self._run_installer(root)
            self.assertIn("[INSTALLED] 28 device-keyed ZW-M890P FP8 GEMM configs", res.stdout)
            installed = sorted(cfg_dst.glob("*device_name=ZW-M890P*.json"))
            self.assertEqual(len(installed), 28)
            self.assertEqual(other.read_text(encoding="utf-8"), '{"sentinel": true}')

    def test_no_backup_flag_leaves_zero_bak_files(self):
        with tempfile.TemporaryDirectory() as d:
            root = Path(d)
            self._write_tree(root, ENGRAM_R1)
            self._run_installer(root, no_backup=True)
            baks = list(root.rglob("*.bak.hggc"))
            self.assertEqual(baks, [], f"Unexpected .bak.hggc files with --no-backup: {baks}")

    def test_serial_host_register_exception_broadcasts_without_deadlock(self):
        with tempfile.TemporaryDirectory() as d:
            root = Path(d)
            self._write_tree(root, ENGRAM_R1)
            self._run_installer(root)
            src = (root / "srt/layers/engram.py").read_text(encoding="utf-8")

            barrier = threading.Barrier(2)
            bcast_box = {}

            class _Grp:
                world_size = 2

                def __init__(self, r):
                    self.rank_in_group = r

                def broadcast_object(self, obj, src=0):
                    if self.rank_in_group == src:
                        bcast_box[src] = obj
                    barrier.wait(timeout=5)
                    return bcast_box[src]

                def barrier(self):
                    barrier.wait(timeout=5)

            class _Cudart:
                def __init__(self, r):
                    self.r = r

                def cudaHostRegister(self, ptr, nbytes, flags):
                    if self.r == 0:
                        raise OSError("simulated cudart crash on rank 0")
                    return 0

            errors = {}

            src_no_imports = "\n".join(
                ln for ln in src.splitlines() if ln not in ("import numpy as np", "import torch")
            )

            def worker(r):
                fake_cuda = type("C", (), {"cudart": staticmethod(lambda: _Cudart(r))})()
                fake_torch = type("T", (_FakeTorch,), {"cuda": fake_cuda})
                ns = {"torch": fake_torch, "os": os, "mmap": __import__("mmap"), "np": None}
                exec(compile(src_no_imports, f"engram_exc_r{r}.py", "exec"), ns)
                try:
                    ns["_hggc_register_host_table"](0x1000, 1024, _Grp(r), is_shared=True)
                except Exception as exc:
                    errors[r] = str(exc)

            saved_mode = os.environ.get("SGLANG_ENGRAM_SERIAL_HOST_REGISTER")
            os.environ["SGLANG_ENGRAM_SERIAL_HOST_REGISTER"] = "1"
            try:
                threads = [threading.Thread(target=worker, args=(r,)) for r in (0, 1)]
                for t in threads:
                    t.start()
                for t in threads:
                    t.join(timeout=10)
                    self.assertFalse(t.is_alive(), "Peer rank deadlocked when rank 0 raised in cudaHostRegister")
            finally:
                if saved_mode is None:
                    os.environ.pop("SGLANG_ENGRAM_SERIAL_HOST_REGISTER", None)
                else:
                    os.environ["SGLANG_ENGRAM_SERIAL_HOST_REGISTER"] = saved_mode

            self.assertIn("simulated cudart crash on rank 0", errors.get(0, ""))
            self.assertIn("simulated cudart crash on rank 0", errors.get(1, ""))

    def test_assert_requires_hggc_sglang_fixes_gate(self):
        with tempfile.TemporaryDirectory() as d:
            site = Path(d)
            sgl = site / "sglang"
            sgl.mkdir()
            (sgl / "__init__.py").write_text("", encoding="utf-8")
            self._write_tree(sgl, ENGRAM_R1)

            env = {
                "PATH": os.environ.get("PATH", "/usr/bin:/bin"),
                "HOME": str(site),
                "PYTHONPATH": str(site),
                "PYTHONNOUSERSITE": "1",
                "PYTHONDONTWRITEBYTECODE": "1",
                "REQUIRES": "hggc_sglang_fixes",
                "ENGINE": "sglang",
            }
            # Before patching: must fail
            before = subprocess.run(
                ["bash", str(ASSERT_REQUIRES)], env=env, stdout=subprocess.PIPE, stderr=subprocess.PIPE, universal_newlines=True
            )
            self.assertNotEqual(before.returncode, 0)
            self.assertIn("hggc_sglang_fixes", before.stderr)

            # After patching: must pass
            self._run_installer(sgl)
            after = subprocess.run(
                ["bash", str(ASSERT_REQUIRES)], env=env, stdout=subprocess.PIPE, stderr=subprocess.PIPE, universal_newlines=True
            )
            self.assertEqual(after.returncode, 0, after.stderr)
            self.assertIn("assert_requires OK", after.stdout)

    def test_python36_compatibility_size_and_identifier_hygiene(self):
        scripts = sorted(FIX_DIR.glob("*.py"))
        self.assertEqual(len(scripts), 5)
        forbidden = ("tiy" + "gate-59", "sail" + "-qwen4", "sail" + "-b36", "b36e" + "2214", "report " + "057", "patch p1")
        for script in scripts:
            src = script.read_text(encoding="utf-8")
            lines = src.splitlines()
            self.assertLess(len(lines), 600, f"{script.name} has {len(lines)} lines (must be < 600)")
            for token in forbidden:
                self.assertNotIn(token, src.lower(), f"Forbidden identifier {token!r} found in {script.name}")
            tree = ast.parse(src, filename=str(script), feature_version=(3, 6))
            for node in ast.walk(tree):
                if isinstance(node, ast.Subscript) and isinstance(node.value, ast.Name):
                    self.assertNotIn(
                        node.value.id,
                        ("list", "dict", "tuple", "set", "frozenset", "type"),
                        f"PEP 585 generic in {script.name}:{node.lineno}",
                    )
                if isinstance(node, ast.ImportFrom) and node.module == "__future__":
                    for alias in node.names:
                        self.assertNotEqual(alias.name, "annotations", f"Py3.7+ future in {script.name}:{node.lineno}")


if __name__ == "__main__":
    unittest.main()
