#!/usr/bin/env python3
"""Apply MUSA mp_22 quantization (W4A16 + FP8 W8A16 dense/MoE + NVFP4 emulation),
Qwen4Exp/Qwen4Moe backport, and Mooncake compat patches to vLLM 0.28.
Idempotent: safe to re-run."""

import os
import shutil

VLLM = "/usr/local/lib/python3.10/dist-packages/vllm"
SRC = "/tmp/musa_patches"


def patch_file(path: str, old: str, new: str, marker: str, label: str) -> None:
    text = open(path, "r", encoding="utf-8").read()
    if marker in text:
        print(f"[SKIP] {label} already applied in {path}")
        return
    assert old in text, f"[FAIL] target not found for {label} in {path}:\n{old[:200]}"
    text = text.replace(old, new, 1)
    open(path, "w", encoding="utf-8").write(text)
    print(f"[OK]   {label}")


# ---------------------------------------------------------------------------
# 1. Install musa_mp22_kernels.py
# ---------------------------------------------------------------------------
dst_kern = os.path.join(VLLM, "model_executor/kernels/linear/musa_mp22_kernels.py")
shutil.copy2(os.path.join(SRC, "musa_mp22_kernels.py"), dst_kern)
print(f"[OK]   Installed {dst_kern}")

# ---------------------------------------------------------------------------
# 2. Wire native W4A16 kernel into triton_w4a16.py
# ---------------------------------------------------------------------------
triton_w4a16 = os.path.join(
    VLLM, "model_executor/kernels/linear/mixed_precision/triton_w4a16.py"
)
w4_text = open(triton_w4a16, "r", encoding="utf-8").read()
if "musa_mp22_kernels" not in w4_text:
    w4_text = w4_text.replace(
        "if not (current_platform.is_rocm() or current_platform.is_cuda()):",
        "if not (current_platform.is_rocm() or current_platform.is_cuda() or current_platform.is_musa()):",
    )
    w4_text = w4_text.replace(
        "if not current_platform.is_cuda_alike():",
        "if not (current_platform.is_cuda_alike() or current_platform.is_musa()):",
    )
    fn_idx = w4_text.find("def triton_w4a16_gemm(")
    assert fn_idx != -1, f"def triton_w4a16_gemm not found in {triton_w4a16}"
    body_anchor = "    M, K = a.shape"
    idx = w4_text.find(body_anchor, fn_idx)
    assert idx != -1, f"M, K = a.shape not found in {triton_w4a16}"
    inject = (
        '    if getattr(current_platform, "is_musa", lambda: False)():\n'
        "        from vllm.model_executor.kernels.linear.musa_mp22_kernels import w4a16_gemm\n"
        "        _fast = w4a16_gemm(a, b_q, scales, qzeros, group_size, zp_bias)\n"
        "        if _fast is not None:\n"
        "            return _fast\n"
    )
    w4_text = w4_text[:idx] + inject + w4_text[idx:]
    open(triton_w4a16, "w", encoding="utf-8").write(w4_text)
    print(f"[OK]   Wired native W4A16 into {triton_w4a16}")
else:
    print(f"[SKIP] Native W4A16 already wired into {triton_w4a16}")

# ---------------------------------------------------------------------------
# 3. Register MUSA mp_22 linear kernels in kernels/linear/__init__.py
# ---------------------------------------------------------------------------
kinit = os.path.join(VLLM, "model_executor/kernels/linear/__init__.py")
patch_file(
    kinit,
    "from vllm.model_executor.kernels.linear.scaled_mm.triton import (",
    "from vllm.model_executor.kernels.linear.musa_mp22_kernels import (\n"
    "    MusaMp22Fp8BlockW8A16LinearKernel,\n"
    "    MusaMp22Fp8W8A16LinearKernel,\n"
    ")\n"
    "from vllm.model_executor.kernels.linear.scaled_mm.triton import (",
    "MusaMp22Fp8BlockW8A16LinearKernel",
    "Import MusaMp22 FP8 linear kernels",
)
patch_file(
    kinit,
    "    PlatformEnum.MUSA: [\n"
    "        # MarlinFP8ScaledMMLinearKernel,\n"
    "        # FlashInferFP8ScaledMMLinearKernel,\n"
    "        # CutlassFP8ScaledMMLinearKernel,\n"
    "        PerTensorTorchFP8ScaledMMLinearKernel,\n"
    "        ChannelWiseTorchFP8ScaledMMLinearKernel,\n"
    "    ],",
    "    PlatformEnum.MUSA: [\n"
    "        MusaMp22Fp8W8A16LinearKernel,\n"
    "        PerTensorTorchFP8ScaledMMLinearKernel,\n"
    "        ChannelWiseTorchFP8ScaledMMLinearKernel,\n"
    "    ],",
    "MusaMp22Fp8W8A16LinearKernel,\n        PerTensorTorchFP8ScaledMMLinearKernel",
    "Register MusaMp22Fp8W8A16LinearKernel in _POSSIBLE_FP8_KERNELS",
)
patch_file(
    kinit,
    "     PlatformEnum.MUSA: [\n"
    "        DeepGemmFp8BlockScaledMMKernel,\n"
    "        TritonFp8BlockScaledMMKernel,\n"
    "    ],",
    "    PlatformEnum.MUSA: [\n"
    "        MusaMp22Fp8BlockW8A16LinearKernel,\n"
    "        DeepGemmFp8BlockScaledMMKernel,\n"
    "        TritonFp8BlockScaledMMKernel,\n"
    "    ],",
    "MusaMp22Fp8BlockW8A16LinearKernel,\n        DeepGemmFp8BlockScaledMMKernel",
    "Register MusaMp22Fp8BlockW8A16LinearKernel in _POSSIBLE_FP8_BLOCK_KERNELS",
)
patch_file(
    kinit,
    "    PlatformEnum.CPU: [\n"
    "        Dynamic4bitLinearKernel,\n"
    "        ZentorchWNA16LinearKernel,\n"
    "        CPUWNA16LinearKernel,\n"
    "    ],\n"
    "}",
    "    PlatformEnum.CPU: [\n"
    "        Dynamic4bitLinearKernel,\n"
    "        ZentorchWNA16LinearKernel,\n"
    "        CPUWNA16LinearKernel,\n"
    "    ],\n"
    "    PlatformEnum.MUSA: [\n"
    "        TritonW4A16LinearKernel,\n"
    "    ],\n"
    "}",
    "    PlatformEnum.MUSA: [\n        TritonW4A16LinearKernel,\n    ],",
    "Register TritonW4A16LinearKernel for MUSA in _POSSIBLE_KERNELS",
)
patch_file(
    kinit,
    "    PlatformEnum.ROCM: [\n"
    "        EmulationNvFp4LinearKernel,\n"
    "    ],\n"
    "}",
    "    PlatformEnum.ROCM: [\n"
    "        EmulationNvFp4LinearKernel,\n"
    "    ],\n"
    "    PlatformEnum.MUSA: [\n"
    "        EmulationNvFp4LinearKernel,\n"
    "    ],\n"
    "}",
    "    PlatformEnum.MUSA: [\n        EmulationNvFp4LinearKernel,\n    ],",
    "Register EmulationNvFp4LinearKernel for MUSA",
)

# ---------------------------------------------------------------------------
# 4. Register MusaMp22Fp8Experts in fused_moe/oracle/fp8.py
# ---------------------------------------------------------------------------
fp8_oracle = os.path.join(VLLM, "model_executor/layers/fused_moe/oracle/fp8.py")
patch_file(
    fp8_oracle,
    "    if current_platform.is_cpu():\n"
    "        # CPU platform uses FP8 W8A16 fused MoE kernel.\n"
    "        _move_to_front(_AVAILABLE_BACKENDS, Fp8MoeBackend.CPU)",
    "    if current_platform.is_musa() and (not hasattr(torch, 'musa') or torch.musa.get_device_capability(0)[0] < 3):\n"
    "        _AVAILABLE_BACKENDS.insert(0, Fp8MoeBackend.EMULATION)\n\n"
    "    if current_platform.is_cpu():\n"
    "        # CPU platform uses FP8 W8A16 fused MoE kernel.\n"
    "        _move_to_front(_AVAILABLE_BACKENDS, Fp8MoeBackend.CPU)",
    "Fp8MoeBackend.EMULATION)\n",
    "Prioritize EMULATION FP8 MoE backend on MUSA mp_22",
)
patch_file(
    fp8_oracle,
    "    elif backend == Fp8MoeBackend.HPC:\n"
    "        from vllm.model_executor.layers.fused_moe.hpc_moe import (\n"
    "            HPCExperts,\n"
    "        )\n\n"
    "        return [HPCExperts]",
    "    elif backend == Fp8MoeBackend.EMULATION:\n"
    "        from vllm.model_executor.kernels.linear.musa_mp22_kernels import (\n"
    "            MusaMp22Fp8Experts,\n"
    "        )\n\n"
    "        return [MusaMp22Fp8Experts]\n\n"
    "    elif backend == Fp8MoeBackend.HPC:\n"
    "        from vllm.model_executor.layers.fused_moe.hpc_moe import (\n"
    "            HPCExperts,\n"
    "        )\n\n"
    "        return [HPCExperts]",
    "MusaMp22Fp8Experts",
    "Map Fp8MoeBackend.EMULATION -> MusaMp22Fp8Experts",
)
patch_file(
    fp8_oracle,
    "    if fp8_backend == Fp8MoeBackend.MARLIN or fp8_backend == Fp8MoeBackend.CPU:",
    "    if fp8_backend in (Fp8MoeBackend.MARLIN, Fp8MoeBackend.CPU, Fp8MoeBackend.EMULATION):",
    "Fp8MoeBackend.EMULATION):",
    "Return fp8_w8a16_moe_quant_config for Fp8MoeBackend.EMULATION",
)

# ---------------------------------------------------------------------------
# 5. Backport Qwen4Exp / Qwen4Moe (Qwen3.8-Flash-Next & Qwen4-35B-A3B)
# ---------------------------------------------------------------------------
# 5a. Install mm_input_norm.py
fusion_dir = os.path.join(VLLM, "model_executor/layers/fusion")
os.makedirs(fusion_dir, exist_ok=True)
if not os.path.exists(os.path.join(fusion_dir, "__init__.py")):
    open(os.path.join(fusion_dir, "__init__.py"), "w").close()
shutil.copy2(
    os.path.join(SRC, "qwen4_backport/mm_input_norm.py"),
    os.path.join(fusion_dir, "mm_input_norm.py"),
)
print("[OK]   Installed mm_input_norm.py")

# 5b. Install transformers_utils/configs/qwen4_exp.py (adapted for transformers 5.14.1)
cfg_src = open(
    os.path.join(SRC, "qwen4_backport/configuration_qwen4_exp.py"), "r", encoding="utf-8"
).read()
cfg_src = cfg_src.replace(
    "from ...configuration_utils import PreTrainedConfig",
    "from transformers.configuration_utils import PreTrainedConfig",
)
cfg_src = cfg_src.replace(
    "from ...modeling_rope_utils import RopeParameters",
    "from transformers.modeling_rope_utils import RopeParameters",
)
cfg_src = cfg_src.replace(
    "from ...utils import auto_docstring",
    "from transformers.utils import auto_docstring",
)
cfg_src += (
    "\n\n# Register Qwen4Exp / Qwen4Moe on transformers for transformers<5.15 compat\n"
    "import transformers as _tf\n"
    "from transformers.models.auto.configuration_auto import CONFIG_MAPPING as _CM\n"
    "for _mt, _cls in [\n"
    '    ("qwen4_exp", Qwen4ExpConfig),\n'
    '    ("qwen4_exp_text", Qwen4ExpTextConfig),\n'
    '    ("qwen4_exp_vision", Qwen4ExpVisionConfig),\n'
    '    ("qwen4_moe", Qwen4ExpConfig),\n'
    '    ("qwen4_moe_text", Qwen4ExpTextConfig),\n'
    '    ("qwen4_moe_vision", Qwen4ExpVisionConfig),\n'
    "]:\n"
    "    try:\n"
    "        _CM.register(_mt, _cls, exist_ok=True)\n"
    "    except Exception:\n"
    "        pass\n"
    "for _name, _cls in [\n"
    '    ("Qwen4ExpConfig", Qwen4ExpConfig),\n'
    '    ("Qwen4ExpTextConfig", Qwen4ExpTextConfig),\n'
    '    ("Qwen4ExpVisionConfig", Qwen4ExpVisionConfig),\n'
    "]:\n"
    "    if not hasattr(_tf, _name):\n"
    "        setattr(_tf, _name, _cls)\n"
)
# Also normalize qwen4_moe_text / qwen4_moe_vision sub-configs inside Qwen4ExpConfig.__init__
cfg_src = cfg_src.replace(
    "        if isinstance(text_config, dict):\n",
    "        if isinstance(text_config, dict):\n"
    '            if text_config.get("model_type") == "qwen4_moe_text":\n'
    '                text_config = {**text_config, "model_type": "qwen4_exp_text"}\n',
)
cfg_src = cfg_src.replace(
    "        if isinstance(vision_config, dict):\n",
    "        if isinstance(vision_config, dict):\n"
    '            if vision_config.get("model_type") == "qwen4_moe_vision":\n'
    '                vision_config = {**vision_config, "model_type": "qwen4_exp_vision"}\n',
)
cfg_dst = os.path.join(VLLM, "transformers_utils/configs/qwen4_exp.py")
open(cfg_dst, "w", encoding="utf-8").write(cfg_src)
print(f"[OK]   Installed {cfg_dst}")

# Register in transformers_utils/configs/__init__.py
cfg_init = os.path.join(VLLM, "transformers_utils/configs/__init__.py")
patch_file(
    cfg_init,
    '    "Qwen3NextConfig": "vllm.transformers_utils.configs.qwen3_next",',
    '    "Qwen3NextConfig": "vllm.transformers_utils.configs.qwen3_next",\n'
    '    "Qwen4ExpConfig": "vllm.transformers_utils.configs.qwen4_exp",\n'
    '    "Qwen4ExpTextConfig": "vllm.transformers_utils.configs.qwen4_exp",\n'
    '    "Qwen4ExpVisionConfig": "vllm.transformers_utils.configs.qwen4_exp",',
    '"Qwen4ExpConfig":',
    "Register Qwen4ExpConfig in transformers_utils/configs/__init__.py",
)

# Register in transformers_utils/config.py (_CONFIG_REGISTRY)
tu_cfg = os.path.join(VLLM, "transformers_utils/config.py")
patch_file(
    tu_cfg,
    '_CONFIG_REGISTRY: dict[str, type[PretrainedConfig]] = LazyConfigDict(',
    '_CONFIG_REGISTRY: dict[str, type[PretrainedConfig]] = LazyConfigDict(\n'
    '    qwen4_exp="Qwen4ExpConfig",\n'
    '    qwen4_moe="Qwen4ExpConfig",',
    'qwen4_exp="Qwen4ExpConfig"',
    "Register qwen4_exp & qwen4_moe in _CONFIG_REGISTRY",
)

# 5c. Install vllm/models/qwen4_exp/**
models_root = os.path.join(VLLM, "models")
os.makedirs(models_root, exist_ok=True)
if not os.path.exists(os.path.join(models_root, "__init__.py")):
    open(os.path.join(models_root, "__init__.py"), "w").close()
q4_dst = os.path.join(models_root, "qwen4_exp")
if os.path.exists(q4_dst):
    shutil.rmtree(q4_dst)
shutil.copytree(os.path.join(SRC, "qwen4_backport/qwen4_exp"), q4_dst)

# Replace from transformers import Qwen4Exp* -> from vllm.transformers_utils.configs.qwen4_exp import ...
for root_d, _, files in os.walk(q4_dst):
    for fn in files:
        if not fn.endswith(".py"):
            continue
        fp = os.path.join(root_d, fn)
        t = open(fp, "r", encoding="utf-8").read()
        nt = t.replace(
            "from transformers import Qwen4ExpConfig, Qwen4ExpTextConfig",
            "from vllm.transformers_utils.configs.qwen4_exp import Qwen4ExpConfig, Qwen4ExpTextConfig",
        ).replace(
            "from transformers import Qwen4ExpTextConfig",
            "from vllm.transformers_utils.configs.qwen4_exp import Qwen4ExpTextConfig",
        ).replace(
            "from transformers import Qwen4ExpConfig",
            "from vllm.transformers_utils.configs.qwen4_exp import Qwen4ExpConfig",
        )
        if nt != t:
            open(fp, "w", encoding="utf-8").write(nt)

# 5d. Apply MUSA Triton 3.2 & kernel adaptations inside vllm/models/qwen4_exp/
# (i) common/ngram_embedding.py: Triton 3.2 pointer cast (FP8 gather/dequant/all_reduce already in source)
ngram_p = os.path.join(q4_dst, "common/ngram_embedding.py")
patch_file(
    ngram_p,
    "from vllm.compilation.breakable_cudagraph import eager_break_during_capture",
    "from vllm.compilation.breakable_cudagraph import eager_break_during_capture\n"
    "from vllm.platforms import current_platform",
    "from vllm.platforms import current_platform",
    "ngram_embedding import current_platform",
)
patch_file(
    ngram_p,
    "    weight_ptr: tl.pointer_type(tl.uint8),  # type: ignore[valid-type]\n"
    "    ids_ptr,\n"
    "    output_ptr: tl.pointer_type(tl.uint8),  # type: ignore[valid-type]",
    "    weight_ptr,\n"
    "    ids_ptr,\n"
    "    output_ptr,",
    "    weight_ptr,\n    ids_ptr,\n    output_ptr,",
    "ngram_embedding Triton 3.2 pointer param annotation",
)
# Cast pointers inside body of _lookup_ple_embedding_from_pinned_kernel
ng_txt = open(ngram_p, "r", encoding="utf-8").read()
if "weight_ptr = weight_ptr.to(tl.pointer_type(tl.uint8))" not in ng_txt:
    anchor = "    row_id = tl.program_id(0).to(tl.int64)"
    assert anchor in ng_txt, "row_id anchor not found in ngram_embedding.py"
    ng_txt = ng_txt.replace(
        anchor,
        "    weight_ptr = weight_ptr.to(tl.pointer_type(tl.uint8))\n"
        "    output_ptr = output_ptr.to(tl.pointer_type(tl.uint8))\n"
        + anchor,
        1,
    )
    open(ngram_p, "w", encoding="utf-8").write(ng_txt)
    print("[OK]   ngram_embedding Triton 3.2 pointer cast in body")

# (ii) common/qsa_cache.py: _gather_1d fallback for Triton 3.2 without tl.gather
qcache_p = os.path.join(q4_dst, "common/qsa_cache.py")
qc_txt = open(qcache_p, "r", encoding="utf-8").read()
if "def _gather_1d(" not in qc_txt and "tl.gather(" in qc_txt:
    helper = (
        "\nif hasattr(tl, 'gather'):\n"
        "    @triton.jit\n"
        "    def _gather_1d(src, index, BLOCK_SRC: tl.constexpr):\n"
        "        return tl.gather(src, index, 0)\n"
        "else:\n"
        "    @triton.jit\n"
        "    def _gather_1d(src, index, BLOCK_SRC: tl.constexpr):\n"
        "        src_idx = tl.arange(0, BLOCK_SRC)\n"
        "        out = tl.zeros_like(index)\n"
        "        for i in tl.range(0, BLOCK_SRC):\n"
        "            val = tl.sum(tl.where(src_idx == i, src, 0), axis=0)\n"
        "            out = tl.where(index == i, val, out)\n"
        "        return out\n\n"
    )
    ins_at = qc_txt.find("@cache\ndef _metadata_launch_pdl() -> bool:")
    assert ins_at != -1, "_metadata_launch_pdl not found in qsa_cache.py"
    qc_txt = qc_txt[:ins_at] + helper + qc_txt[ins_at:]
    qc_txt = qc_txt.replace(
        "tl.gather(work_ends, candidate - 1, 0)",
        "_gather_1d(work_ends, candidate - 1, REQUEST_SCAN_SIZE)",
    )
    qc_txt = qc_txt.replace(
        "tl.gather(work_ends, tl.maximum(request - 1, 0), 0)",
        "_gather_1d(work_ends, tl.maximum(request - 1, 0), REQUEST_SCAN_SIZE)",
    )
    open(qcache_p, "w", encoding="utf-8").write(qc_txt)
    print("[OK]   qsa_cache.py Triton 3.2 _gather_1d fallback")

# (iii) nvidia/ops/qsa_prepare.py: install MUSA-compatible version
shutil.copy2(
    os.path.join(SRC, "qwen4_backport/qsa_prepare_musa.py"),
    os.path.join(q4_dst, "nvidia/ops/qsa_prepare.py"),
)
print("[OK]   Installed MUSA-compatible qsa_prepare.py")

# (iv) nvidia/ops/qsa.py: num_warps=4 and block_m=16 on MUSA
qsa_ops_p = os.path.join(q4_dst, "nvidia/ops/qsa.py")
qsa_txt = open(qsa_ops_p, "r", encoding="utf-8").read()
if "current_platform.is_musa()" not in qsa_txt:
    qsa_txt = qsa_txt.replace(
        "from vllm.platforms import current_platform",
        "from vllm.platforms import current_platform",
    )
    if "from vllm.platforms import current_platform" not in qsa_txt:
        qsa_txt = "from vllm.platforms import current_platform\n" + qsa_txt
    qsa_txt = qsa_txt.replace(
        "    return block_n, num_warps, num_tiles, num_splits",
        "    if current_platform.is_musa():\n"
        "        num_warps = 4\n"
        "    return block_n, num_warps, num_tiles, num_splits",
    )
    qsa_txt = qsa_txt.replace(
        "    block_m = max(8, triton.next_power_of_2(num_q_per_kv))",
        "    block_m = max(8, triton.next_power_of_2(num_q_per_kv))\n"
        "    if current_platform.is_musa() and block_m == 8:\n"
        "        block_m = 16",
    )
    open(qsa_ops_p, "w", encoding="utf-8").write(qsa_txt)
    print("[OK]   Patched nvidia/ops/qsa.py for MUSA Triton")

# (v) nvidia/ops/qsa_indexer.py: BLOCK_D constexpr + MUSA qsa_fast_topk
qidx_p = os.path.join(q4_dst, "nvidia/ops/qsa_indexer.py")
qi_txt = open(qidx_p, "r", encoding="utf-8").read()
qi_txt = qi_txt.replace(
    "BLOCK_D: tl.constexpr = max(16, triton.next_power_of_2(HEAD_DIM))",
    "BLOCK_D: tl.constexpr = 16 if HEAD_DIM < 16 else triton.next_power_of_2(HEAD_DIM)",
)
if "musa_mp22_kernels" not in qi_txt:
    if "from vllm.platforms import current_platform" not in qi_txt:
        qi_txt = "from vllm.platforms import current_platform\n" + qi_txt
    old_topk = "    # similar dispatch logic as DeepSeek indexer"
    assert old_topk in qi_txt, "anchor not found in qsa_indexer.py"
    new_topk = (
        "    if current_platform.is_musa():\n"
        "        block_topk = token_topk // compress_ratio\n"
        "        if block_topk in (512, 2048) and logits.shape[0] > 0:\n"
        "            row_starts = topk_workspace[: logits.shape[0] * 4].view(torch.int32)\n"
        "            row_starts.zero_()\n"
        "            from vllm.model_executor.kernels.linear.musa_mp22_kernels import qsa_fast_topk\n"
        "            qsa_fast_topk(logits, visible_blocks, block_indices, block_topk, row_starts)\n"
        "            return\n"
        "        block_indices.fill_(-1)\n"
        "        if logits.shape[0] == 0 or logits.shape[1] == 0:\n"
        "            return\n"
        "        cols = logits.shape[1]\n"
        "        vis = visible_blocks.clamp(min=0, max=cols)\n"
        "        cids = torch.arange(cols, device=logits.device).unsqueeze(0)\n"
        "        masked = logits.masked_fill(cids >= vis.unsqueeze(1), float('-inf'))\n"
        "        k = min(block_topk, cols)\n"
        "        top_idx = torch.topk(masked, k=k, dim=1).indices.to(torch.int32)\n"
        "        valid = torch.arange(k, device=logits.device).unsqueeze(0) < vis.unsqueeze(1)\n"
        "        block_indices[:, :k] = torch.where(valid, top_idx, -1)\n"
        "        return\n"
        + old_topk
    )
    qi_txt = qi_txt.replace(old_topk, new_topk, 1)
open(qidx_p, "w", encoding="utf-8").write(qi_txt)
print("[OK]   Patched nvidia/ops/qsa_indexer.py for MUSA")

# (vi) nvidia/ops/cute_dsl/hc_down_silu.py: disable cute_dsl on MUSA
hc_p = os.path.join(q4_dst, "nvidia/ops/cute_dsl/hc_down_silu.py")
if os.path.exists(hc_p):
    hc_txt = open(hc_p, "r", encoding="utf-8").read()
    hc_txt = hc_txt.replace(
        "if not current_platform.has_device_capability(90)",
        "if current_platform.is_musa() or not current_platform.has_device_capability(90)",
    )
    open(hc_p, "w", encoding="utf-8").write(hc_txt)
    print("[OK]   Disabled cute_dsl hc_down_silu on MUSA")

# (vii) Register Qwen4ExpForConditionalGeneration & Qwen4MoeForConditionalGeneration in registry.py
reg_p = os.path.join(VLLM, "model_executor/models/registry.py")
patch_file(
    reg_p,
    '    "Qwen3_5MoeForConditionalGeneration": (\n'
    '        "qwen3_5",\n'
    '        "Qwen3_5MoeForConditionalGeneration",\n'
    '    ),',
    '    "Qwen3_5MoeForConditionalGeneration": (\n'
    '        "qwen3_5",\n'
    '        "Qwen3_5MoeForConditionalGeneration",\n'
    '    ),\n'
    '    "Qwen4ExpForConditionalGeneration": (\n'
    '        "vllm.models.qwen4_exp",\n'
    '        "Qwen4ExpForConditionalGeneration",\n'
    '    ),\n'
    '    "Qwen4MoeForConditionalGeneration": (\n'
    '        "vllm.models.qwen4_exp",\n'
    '        "Qwen4ExpForConditionalGeneration",\n'
    '    ),',
    '"Qwen4ExpForConditionalGeneration":',
    "Register Qwen4Exp & Qwen4Moe in model registry",
)

# (viii) MooncakeConnector: keep NHD KV cache layout on MUSA mp_22 (flash_attn requires NHD)
#        and support unified single-tensor MambaSpec/GDN caches from vLLM 0.28.1.
mc_p = os.path.join(
    VLLM, "distributed/kv_transfer/kv_connector/v1/mooncake/mooncake_connector.py"
)
patch_file(
    mc_p,
    "        if vllm_config.model_config.use_mla:\n            return None",
    "        if vllm_config.model_config.use_mla:\n"
    "            return None\n"
    "        if current_platform.is_musa():\n"
    '            return "NHD"',
    'if current_platform.is_musa():\n            return "NHD"',
    "Keep NHD KV cache layout for MooncakeConnector on MUSA",
)
patch_file(
    mc_p,
    "            if isinstance(layer_spec, MambaSpec):\n"
    "                conv, _ = cache_or_caches\n"
    "                cache_list = [conv]",
    "            if isinstance(layer_spec, MambaSpec) and isinstance(cache_or_caches, (tuple, list)):\n"
    "                conv, _ = cache_or_caches\n"
    "                cache_list = [conv]",
    "isinstance(layer_spec, MambaSpec) and isinstance(cache_or_caches, (tuple, list))",
    "Support single-tensor unified MambaSpec/GDN cache in MooncakeConnector",
)

# (ix) FlashAttentionBackend: require MultipleOf(32) & preferred block_size >= 32 on MUSA
#      so every model (including hybrid GDN/Mamba whose block_size would otherwise be 784)
#      hits our zero-copy 32-token page view and never falls back to _get_new_kv_cache.
fa_be = os.path.join(VLLM, "v1/attention/backends/flash_attn.py")
patch_file(
    fa_be,
    "    @staticmethod\n"
    "    def get_supported_kernel_block_sizes() -> list[int | MultipleOf]:\n"
    "        return [MultipleOf(16)]",
    "    @staticmethod\n"
    "    def get_supported_kernel_block_sizes() -> list[int | MultipleOf]:\n"
    "        if current_platform.is_musa():\n"
    "            return [MultipleOf(32)]\n"
    "        return [MultipleOf(16)]",
    "if current_platform.is_musa():\n            return [MultipleOf(32)]",
    "Align FlashAttentionBackend kernel block sizes to MultipleOf(32) on MUSA",
)
patch_file(
    fa_be,
    "    @classmethod\n"
    "    def get_preferred_block_size(cls, default_block_size: int) -> int:\n"
    "        if current_platform.is_xpu():\n"
    "            return max(default_block_size, 64)",
    "    @classmethod\n"
    "    def get_preferred_block_size(cls, default_block_size: int) -> int:\n"
    "        if current_platform.is_xpu():\n"
    "            return max(default_block_size, 64)\n"
    "        if current_platform.is_musa():\n"
    "            return max(default_block_size, 32)",
    "if current_platform.is_musa():\n            return max(default_block_size, 32)",
    "Set FlashAttentionBackend preferred block size >= 32 on MUSA",
)

# (x) Triton testing.do_bench: on MUSA, get_empty_cache_for_benchmark() returns a 268 MB
#     buffer that is zeroed 500-5000x per autotune config (turning hybrid GDN/FLA startup
#     autotuning into an 8-10 minute stall). Cap cache to 16 MB and n_warmup/n_repeat to 3/8.
triton_test_p = "/usr/local/lib/python3.10/dist-packages/triton/testing.py"
if os.path.exists(triton_test_p):
    patch_file(
        triton_test_p,
        "    cache = runtime.driver.active.get_empty_cache_for_benchmark()\n",
        "    cache = runtime.driver.active.get_empty_cache_for_benchmark()\n"
        "    if cache.numel() > 4 * 1024 * 1024:\n"
        "        cache = cache[:4 * 1024 * 1024]\n",
        "cache.numel() > 4 * 1024 * 1024",
        "Cap Triton do_bench L2 flush buffer to 16 MB",
    )
    patch_file(
        triton_test_p,
        "    # compute number of warmup and repeat\n"
        "    n_warmup = max(1, int(warmup / estimate_ms))\n"
        "    n_repeat = max(1, int(rep / estimate_ms))\n",
        "    # compute number of warmup and repeat\n"
        "    n_warmup = min(3, max(1, int(warmup / max(estimate_ms, 1e-3))))\n"
        "    n_repeat = min(8, max(2, int(rep / max(estimate_ms, 1e-3))))\n",
        "min(8, max(2, int(rep / max(estimate_ms",
        "Cap Triton do_bench warmup/repeat counts for fast MUSA autotuning",
    )
triton_at_p = "/usr/local/lib/python3.10/dist-packages/triton/runtime/autotuner.py"
if os.path.exists(triton_at_p):
    patch_file(
        triton_at_p,
        "            self.configs = configs\n",
        "            # MUSA_DEDUP_STAGES: on mp_22, num_stages > 2 has identical perf but triples cold compile time\n"
        "            if len(configs) > 6:\n"
        "                seen_cfg = {}\n"
        "                for _c in configs:\n"
        "                    _k = (tuple(sorted(_c.kwargs.items())), _c.num_warps)\n"
        "                    if _k not in seen_cfg or _c.num_stages < seen_cfg[_k].num_stages:\n"
        "                        seen_cfg[_k] = _c\n"
        "                configs = list(seen_cfg.values())\n"
        "            self.configs = configs\n",
        "MUSA_DEDUP_STAGES",
        "Deduplicate redundant Triton num_stages configs on MUSA mp_22",
    )

# (xi) LogitsProcessor._apply_head: muBLAS GEMM on MUSA 5.1 / mp_22 overflows signed int32
#      byte offsets when weight matrix >= 2 GiB (e.g. vocab=248320 x hidden=5120 bf16 = 2.54 GiB
#      at TP=1 on Qwen3.5-27B / Qwen3.8-27B), causing 'operation not permitted' or segfault.
#      Chunk unquantized lm_head into <= 1 GiB slices along vocab dim on MUSA (MUSA-Graph safe).
lp_p = os.path.join(VLLM, "model_executor/layers/logits_processor.py")
patch_file(
    lp_p,
    '        """Project hidden states through the lm_head, honoring head_dtype."""\n'
    "        if self.head_dtype is None or self.head_dtype == hidden_states.dtype:",
    '        """Project hidden states through the lm_head, honoring head_dtype."""\n'
    "        if (\n"
    "            current_platform.is_musa()\n"
    "            and isinstance(lm_head.quant_method, UnquantizedEmbeddingMethod)\n"
    "            and lm_head.weight.numel() * lm_head.weight.element_size() >= (1 << 30)\n"
    "        ):\n"
    "            w = lm_head.weight\n"
    "            dt = self.head_dtype if self.head_dtype is not None else hidden_states.dtype\n"
    "            h = hidden_states if hidden_states.dtype == dt else hidden_states.to(dt)\n"
    "            w_bytes = w.numel() * w.element_size()\n"
    "            n_chunks = (w_bytes + (1 << 30) - 1) // (1 << 30)\n"
    "            chunk_rows = (w.shape[0] + n_chunks - 1) // n_chunks\n"
    "            outs = []\n"
    "            for start in range(0, w.shape[0], chunk_rows):\n"
    "                end = min(start + chunk_rows, w.shape[0])\n"
    "                wc = w[start:end]\n"
    "                if wc.dtype != dt:\n"
    "                    wc = wc.to(dt)\n"
    "                bc = None\n"
    "                if embedding_bias is not None:\n"
    "                    bc = embedding_bias[start:end]\n"
    "                    if bc.dtype != dt:\n"
    "                        bc = bc.to(dt)\n"
    "                outs.append(F.linear(h, wc, bc))\n"
    "            return torch.cat(outs, dim=-1)\n"
    "        if self.head_dtype is None or self.head_dtype == hidden_states.dtype:",
    "lm_head.weight.numel() * lm_head.weight.element_size() >= (1 << 30)",
    "Chunk >= 1 GiB lm_head on MUSA to avoid muBLAS int32 offset overflow",
)

# (xii) vllm/utils/mem_utils.py: Moore Threads' vllm 0.28.1 merge accidentally dropped
#       `self.torch_allocated = stats.get("allocated_bytes.all.current", 0)` inside
#       MemorySnapshot.measure(), leaving torch_allocated == 0 and making
#       `transient_peak_headroom = torch_peak - 0` double-count 100% of model weights!
#       That broke every >20 GiB model on 48 GiB S4000 (Available KV cache: -25 GiB)
#       and halved KV cache on smaller models.
mem_p = os.path.join(VLLM, "utils/mem_utils.py")
patch_file(
    mem_p,
    '        self.torch_peak = torch.cuda.memory_stats(device).get(  \n'
    '            "allocated_bytes.all.peak", 0\n'
    '        )\n',
    '        _mem_stats = torch.cuda.memory_stats(device)\n'
    '        self.torch_peak = _mem_stats.get("allocated_bytes.all.peak", 0)\n'
    '        self.torch_allocated = _mem_stats.get("allocated_bytes.all.current", 0)\n',
    'self.torch_allocated = _mem_stats.get("allocated_bytes.all.current", 0)',
    "Fix MemorySnapshot.measure() missing self.torch_allocated (weight double-counting bug)",
)

# (xiii) TritonWNA16Experts._supports_quant_scheme: upstream only listed kInt4Static
#        (group_size=-1, fp16) and kInt4Static32 (group_size=32, fp16), rejecting
#        group_size=128 / bfloat16 GPTQ-Int4 MoE checkpoints (e.g. Qwen3.5-35B-A3B-GPTQ-Int4,
#        Qwen3.5-122B-A10B-GPTQ-Int4) and forcing fallback to EMULATION (70+ GiB BF16 OOM!).
tmoe_p = os.path.join(VLLM, "model_executor/layers/fused_moe/experts/triton_moe.py")
patch_file(
    tmoe_p,
    "        SUPPORTED_W = [\n"
    "            kInt4Static,\n"
    "            kInt8Static,\n"
    "            kInt4Static32,\n"
    "            # other group sizes?\n"
    "        ]\n"
    "        return weight_key in SUPPORTED_W",
    "        SUPPORTED_W = [\n"
    "            kInt4Static,\n"
    "            kInt8Static,\n"
    "            kInt4Static32,\n"
    "        ]\n"
    "        if weight_key in SUPPORTED_W:\n"
    "            return True\n"
    "        return (\n"
    "            weight_key is not None\n"
    "            and weight_key.dtype in (kInt4Static.dtype, kInt8Static.dtype)\n"
    "            and activation_key is None\n"
    "        )",
    "weight_key.dtype in (kInt4Static.dtype, kInt8Static.dtype)",
    "Allow TritonWNA16Experts for group_size=64/128 and bf16 GPTQ-Int4 MoE models",
)

# (xiv) auto_gptq.py & int_wna16.py: AutoGPTQMoEMethod hardcoded may_have_bias=True even when
#       moe.has_bias is False, causing select_wna16_moe_backend to reject WNA16MoEBackend.TRITON
#       for ALL AutoGPTQ MoE checkpoints and fall back to EMULATION (full BF16 dequant OOM!).
ag_p = os.path.join(VLLM, "model_executor/layers/quantization/auto_gptq.py")
patch_file(
    ag_p,
    "            may_have_bias=True,\n",
    "            may_have_bias=moe.has_bias,\n",
    "may_have_bias=moe.has_bias,",
    "Pass moe.has_bias instead of hardcoded True in AutoGPTQMoEMethod",
)
patch_file(
    ag_p,
    "        # CPU fused_experts_cpu requires zero points even for symmetric quant\n"
    "        use_zp = (\n"
    "            not self.quant_config.is_sym\n"
    "            or self.wna16_moe_backend == WNA16MoEBackend.CPU\n"
    "        )\n"
    "        return gptq_marlin_moe_quant_config(",
    "        # CPU fused_experts_cpu requires zero points even for symmetric quant\n"
    "        use_zp = (\n"
    "            not self.quant_config.is_sym\n"
    "            or self.wna16_moe_backend == WNA16MoEBackend.CPU\n"
    "        )\n"
    "        if self.wna16_moe_backend == WNA16MoEBackend.TRITON:\n"
    "            from vllm.model_executor.layers.fused_moe.oracle.int_wna16 import (\n"
    "                make_wna16_moe_quant_config,\n"
    "            )\n"
    "            return make_wna16_moe_quant_config(\n"
    "                w1_scale=layer.w13_scales,\n"
    "                w2_scale=layer.w2_scales,\n"
    "                group_size=self.quant_config.group_size,\n"
    "                num_bits=self.quant_config.weight_bits,\n"
    "                w1_zp=getattr(layer, \"w13_qzeros\", None) if use_zp else None,\n"
    "                w2_zp=getattr(layer, \"w2_qzeros\", None) if use_zp else None,\n"
    "                w1_bias=getattr(layer, \"w13_bias\", None),\n"
    "                w2_bias=getattr(layer, \"w2_bias\", None),\n"
    "            )\n"
    "        return gptq_marlin_moe_quant_config(",
    "if self.wna16_moe_backend == WNA16MoEBackend.TRITON:",
    "Use make_wna16_moe_quant_config (with block_shape=[0, group_size]) for TRITON AutoGPTQ MoE",
)

# (xv) custom_all_reduce._can_p2p: guard against world_size > local device_count() on MUSA
#      (multi-node / multi-container deployments sharing hostname hit AssertionError in
#      torch_musa.core.device.can_device_access_peer when rank >= device_count()).
car_p = os.path.join(VLLM, "distributed/device_communicators/custom_all_reduce.py")
patch_file(
    car_p,
    "def _can_p2p(rank: int, world_size: int) -> bool:\n"
    "    for i in range(world_size):",
    "def _can_p2p(rank: int, world_size: int) -> bool:\n"
    "    if world_size > torch.cuda.device_count():\n"
    "        return False\n"
    "    for i in range(world_size):",
    "if world_size > torch.cuda.device_count():",
    "Guard _can_p2p when world_size > local device_count() for multi-node MUSA",
)

# (xvi) shm_broadcast.py: get_assigned_physical_gpu_ids() can return [] (empty list, not None)
#       on multi-node headless workers, causing `local_size = 0` and ZeroDivisionError on
#       `rank // local_size`. Check truthiness (`if assigned_physical_gpu_ids:`).
shm_p = os.path.join(VLLM, "distributed/device_communicators/shm_broadcast.py")
patch_file(
    shm_p,
    "        if assigned_physical_gpu_ids is not None:\n"
    "            local_size = len(assigned_physical_gpu_ids)\n",
    "        if assigned_physical_gpu_ids:\n"
    "            local_size = len(assigned_physical_gpu_ids)\n",
    "if assigned_physical_gpu_ids:",
    "Avoid ZeroDivisionError when assigned_physical_gpu_ids is empty list in multi-node shm_broadcast",
)

# (xvii) vllm/platforms/musa.py: MusaPlatform.device_count() called
#        _cuda_device_count_stateless(envs.CUDA_VISIBLE_DEVICES) which returns 0 on MUSA,
#        crashing multi-node headless workers with ZeroDivisionError in shm_broadcast.py!
musa_plat_p = os.path.join(VLLM, "platforms/musa.py")
patch_file(
    musa_plat_p,
    "    def device_count(cls) -> int:\n"
    "        return _cuda_device_count_stateless(envs.CUDA_VISIBLE_DEVICES)\n",
    "    def device_count(cls) -> int:\n"
    "        import torch\n"
    "        return torch.musa.device_count()\n",
    "return torch.musa.device_count()",
    "Fix MusaPlatform.device_count() returning 0 on MUSA (fixes multi-node headless workers)",
)

# (xviii) fused_moe/utils.py: vLLM 0.30 Qwen4 backport imports
#         is_model_fused_shared_expert_compatible which does not exist in vLLM 0.28.1.
fmu_p = os.path.join(VLLM, "model_executor/layers/fused_moe/utils.py")
if os.path.exists(fmu_p):
    s_fmu = open(fmu_p).read()
    if "def is_model_fused_shared_expert_compatible" not in s_fmu:
        with open(fmu_p, "a") as fh:
            fh.write("\n\ndef is_model_fused_shared_expert_compatible(*args, **kwargs) -> bool:\n    return False\n")
        print("OK: Add vLLM 0.30 compat shim is_model_fused_shared_expert_compatible to fused_moe/utils.py")

# (xix) vllm/utils/nccl.py: find_nccl_library() only checked CUDA/ROCm and threw
#       ValueError on MUSA, silently disabling PyNcclCommunicator even though
#       pynccl_wrapper.py already maps all mccl* symbols! Without PyNccl, multi-GPU
#       TP falls back to ProcessGroupMCCL which hangs during MUSA Graph replay.
nccl_p = os.path.join(VLLM, "utils/nccl.py")
patch_file(
    nccl_p,
    "        elif torch.version.hip is not None:\n"
    "            so_file = \"librccl.so.1\"\n"
    "        else:\n"
    "            raise ValueError(\"NCCL only supports CUDA and ROCm backends.\")",
    "        elif torch.version.hip is not None:\n"
    "            so_file = \"librccl.so.1\"\n"
    "        elif getattr(torch.version, \"musa\", None) is not None or hasattr(torch, \"musa\"):\n"
    "            so_file = \"libmccl.so.2\"\n"
    "        else:\n"
    "            raise ValueError(\"NCCL only supports CUDA, ROCm, and MUSA backends.\")",
    "so_file = \"libmccl.so.2\"",
    "Enable PyNcclCommunicator (libmccl.so.2) on MUSA to unlock multi-GPU MUSA Graph",
)

# (xx) model_loader/weight_utils.py: mp_22 muDNN cannot cast float8 -> float16 directly
#      when initializing dummy weights for --load-format dummy profiling.
wu_p = os.path.join(VLLM, "model_executor/model_loader/weight_utils.py")
patch_file(
    wu_p,
    "        dtype = param.data.dtype\n"
    "        tmp_param = param.data.to(torch.float16)",
    "        dtype = param.data.dtype\n"
    "        # MUSA_MP22_DUMMY_FP8: mp_22 muDNN cannot cast float8 -> float16 directly\n"
    "        if param.dtype == torch.float8_e4m3fn:\n"
    "            param.data.view(torch.uint8).fill_(0x38)\n"
    "            return\n"
    "        tmp_param = param.data.to(torch.float16)",
    "MUSA_MP22_DUMMY_FP8",
    "Support --load-format dummy for FP8 weights on mp_22",
)

print("ALL_PATCHES_APPLIED_SUCCESSFULLY")
