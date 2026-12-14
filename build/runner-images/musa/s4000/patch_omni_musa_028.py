#!/usr/bin/env python3
"""Patch vllm-omni 0.30.0 for Moore Threads MUSA MTT S4000 (vLLM 0.28.1 + torch_musa)."""
from __future__ import annotations

import pathlib
import sys


def patch_file(path: pathlib.Path, old: str, new: str, label: str) -> None:
    src = path.read_text()
    if new in src:
        print(f"SKIP (already applied): {label}")
        return
    if old not in src:
        raise RuntimeError(f"Pattern not found for {label} in {path}")
    path.write_text(src.replace(old, new, 1))
    print(f"OK: {label}")


def write_shim(path: pathlib.Path, content: str, label: str) -> None:
    path.parent.mkdir(parents=True, exist_ok=True)
    cur = path.parent
    while cur.name != "vllm" and cur != cur.parent:
        init = cur / "__init__.py"
        if not init.exists():
            init.write_text("# vllm-omni 0.30 -> vllm 0.28.1 compatibility namespace\n")
        cur = cur.parent
    path.write_text(content)
    print(f"OK: Wrote shim {label} -> {path}")


def main() -> None:
    site = pathlib.Path(sys.argv[1] if len(sys.argv) > 1 else "/usr/local/lib/python3.10/dist-packages")
    vllm = site / "vllm"
    omni = site / "vllm_omni"

    # 1. Detect MUSA via torch_musa when torchada is not installed.
    patch_file(
        omni / "platforms" / "__init__.py",
        '''def musa_omni_platform_plugin() -> str | None:
    """Check if MUSA OmniPlatform should be activated."""
    is_musa = False
    logger.debug("Checking if MUSA OmniPlatform is available.")
    try:
        import torchada

        if torchada.is_musa_platform():
            is_musa = True
            logger.debug("Confirmed MUSA OmniPlatform is available.")
    except Exception as e:
        logger.debug("MUSA OmniPlatform is not available because: %s", str(e))

    return "vllm_omni.platforms.musa.platform.MUSAOmniPlatform" if is_musa else None''',
        '''def musa_omni_platform_plugin() -> str | None:
    """Check if MUSA OmniPlatform should be activated."""
    is_musa = False
    logger.debug("Checking if MUSA OmniPlatform is available.")
    try:
        import torchada

        if torchada.is_musa_platform():
            is_musa = True
            logger.debug("Confirmed MUSA OmniPlatform is available via torchada.")
    except Exception:
        try:
            import torch
            import torch_musa  # noqa: F401

            if hasattr(torch, "musa") and torch.musa.is_available():
                is_musa = True
                logger.debug("Confirmed MUSA OmniPlatform is available via torch_musa.")
        except Exception as e:
            logger.debug("MUSA OmniPlatform is not available because: %s", str(e))

    return "vllm_omni.platforms.musa.platform.MUSAOmniPlatform" if is_musa else None''',
        "MUSAOmniPlatform detection via torch_musa",
    )

    # 2. Import MusaPlatformBase from vllm.platforms.musa when vllm_musa is not installed.
    patch_file(
        omni / "platforms" / "musa" / "platform.py",
        "from vllm_musa.platform import MUSAPlatformBase",
        '''try:
    from vllm_musa.platform import MUSAPlatformBase
except ImportError:
    from vllm.platforms.musa import MusaPlatformBase as MUSAPlatformBase''',
        "MUSAOmniPlatform base class fallback to vllm.platforms.musa.MusaPlatformBase",
    )

    # 3. Record MUSA stream for async P2P send in diffusion group_coordinator.
    patch_file(
        omni / "diffusion" / "distributed" / "group_coordinator.py",
        '''            if tensor.is_cuda:
                # Keep allocator from reusing this CUDA buffer before the async send finishes.
                tensor.record_stream(torch.cuda.current_stream(tensor.device))''',
        '''            if tensor.is_cuda:
                # Keep allocator from reusing this CUDA buffer before the async send finishes.
                tensor.record_stream(torch.cuda.current_stream(tensor.device))
            elif getattr(tensor, "is_musa", False):
                tensor.record_stream(torch.musa.current_stream(tensor.device))''',
        "Record MUSA stream in diffusion group_coordinator isend",
    )

    # 3b. Bypass vllm_omni EngineCoreOutput monkey-patching when --omni is not passed.
    patch_file(
        omni / "patch.py",
        '        continue\n    if hasattr(module, "EngineCoreOutput") and module.EngineCoreOutput == _OriginalEngineCoreOutput:',
        '        continue\n    if "--omni" not in sys.argv:\n        continue\n    if hasattr(module, "EngineCoreOutput") and module.EngineCoreOutput == _OriginalEngineCoreOutput:',
        "001_omni_bypass_non_omni_loads",
    )

    # 3c. Python 3.10 compat: remove slots=True on multi-inherited duplex dataclasses.
    duplex_cmds = omni / "engine" / "duplex" / "commands.py"
    dc_src = duplex_cmds.read_text()
    if "slots=True, " in dc_src:
        duplex_cmds.write_text(dc_src.replace("slots=True, ", ""))
        print("OK: Removed slots=True in vllm_omni/engine/duplex/commands.py (Python 3.10 compat)")
    else:
        print("SKIP (already applied): duplex/commands.py Python 3.10 compat")

    # 3d. MiniMax-H3 AudioVAE uses BigVGAN depthwise conv1d (aten::_conv_depthwise2d),
    #     which torch_musa lacks. Keep MiniMaxH3AudioVAE on CPU when target device is musa
    #     (decodes 4s stereo audio in ~0.66s on CPU) and prevent SequentialOffloadHook._to_gpu
    #     from moving it back to MUSA.
    h3_vae = omni / "diffusion" / "models" / "minimax_h3" / "vae.py"
    vae_src = h3_vae.read_text()
    marker = "class MiniMaxH3AudioVAE(nn.Module):"
    idx = vae_src.index(marker)
    head, tail = vae_src[:idx], vae_src[idx:]
    old_audio_init = """        super().__init__()
        self._device_target = device
        self.encode_only = bool(encode_only)"""
    new_audio_init = """        super().__init__()
        # torch_musa lacks aten::_conv_depthwise2d used by BigVGAN alias-free
        # lowpass filters; CPU AudioVAE decodes 4s audio in ~0.66s.
        self._musa_cpu_only = False
        if device.type == "musa":
            self._musa_cpu_only = True
            device = torch.device("cpu")
            load_device = torch.device("cpu")
        self._device_target = device
        self.encode_only = bool(encode_only)"""
    if "_musa_cpu_only" not in tail:
        if old_audio_init not in tail:
            raise RuntimeError(f"Pattern not found for MiniMaxH3AudioVAE.__init__ in {h3_vae}")
        tail = tail.replace(old_audio_init, new_audio_init, 1)
        print("OK: MiniMaxH3AudioVAE CPU fallback on MUSA")
    else:
        print("SKIP (already applied): MiniMaxH3AudioVAE CPU fallback on MUSA")

    old_audio_dec = """    @torch.inference_mode()
    def decode_latent(self, latent: torch.Tensor) -> torch.Tensor:
        if getattr(self, "encode_only", False):
            raise RuntimeError("MiniMax H3 encode-only audio VAE cannot decode latents")
        channels = int(self.config_dict["latent_channels"])"""
    new_audio_dec = """    @torch.inference_mode()
    def decode_latent(self, latent: torch.Tensor) -> torch.Tensor:
        if getattr(self, "encode_only", False):
            raise RuntimeError("MiniMax H3 encode-only audio VAE cannot decode latents")
        target_dev = next(self.model.parameters()).device
        if latent.device != target_dev:
            latent = latent.to(target_dev)
        channels = int(self.config_dict["latent_channels"])"""
    if "target_dev = next(self.model.parameters()).device" not in tail:
        if old_audio_dec not in tail:
            raise RuntimeError(f"Pattern not found for MiniMaxH3AudioVAE.decode_latent in {h3_vae}")
        tail = tail.replace(old_audio_dec, new_audio_dec, 1)
        print("OK: MiniMaxH3AudioVAE.decode_latent target device move")
    else:
        print("SKIP (already applied): MiniMaxH3AudioVAE.decode_latent target device move")
    h3_vae.write_text(head + tail)

    # 3e. SequentialOffloadHook on MUSA: use blocking D2H without pin_memory (avoiding
    #     non_blocking D2H + immediate musaHostRegister/empty_cache stalls across multi-GPU
    #     ranks) and skip _to_gpu for _musa_cpu_only modules.
    seq_backend = omni / "diffusion" / "offloader" / "sequential_backend.py"
    patch_file(
        seq_backend,
        """        non_blocking = not self.use_hsdp and not current_omni_platform.is_xpu()
        moved = self._move_params(
            module,
            torch.device("cpu"),
            non_blocking=non_blocking,
            pin_memory=self.pin_memory,
        )""",
        """        is_musa = self.device.type == "musa"
        non_blocking = not self.use_hsdp and not current_omni_platform.is_xpu() and not is_musa
        moved = self._move_params(
            module,
            torch.device("cpu"),
            non_blocking=non_blocking,
            pin_memory=False if is_musa else self.pin_memory,
        )""",
        "SequentialOffloadHook._to_cpu MUSA blocking D2H without pin_memory",
    )
    patch_file(
        seq_backend,
        """    def _to_gpu(self, module: nn.Module) -> None:
        self._move_params(module, self.device, non_blocking=False)""",
        """    def _to_gpu(self, module: nn.Module) -> None:
        if getattr(module, "_musa_cpu_only", False):
            return
        self._move_params(module, self.device, non_blocking=False)""",
        "SequentialOffloadHook._to_gpu skip _musa_cpu_only modules",
    )

    # 4. vllm 0.30.0 -> vllm 0.28.1 entrypoint/layout compatibility shims.
    write_shim(
        vllm / "v1" / "kv_cache_layout.py",
        "from vllm.v1.kv_cache_interface import KVCacheLayout\n\n__all__ = ['KVCacheLayout']\n",
        "vllm.v1.kv_cache_layout",
    )
    write_shim(
        vllm / "entrypoints" / "generate" / "base" / "protocol.py",
        "from vllm.entrypoints.openai.engine.protocol import *  # noqa: F401,F403\n",
        "vllm.entrypoints.generate.base.protocol",
    )
    write_shim(
        vllm / "entrypoints" / "serve" / "engine" / "protocol.py",
        "from vllm.entrypoints.openai.engine.protocol import *  # noqa: F401,F403\n",
        "vllm.entrypoints.serve.engine.protocol",
    )
    write_shim(
        vllm / "entrypoints" / "launchers" / "cli_args.py",
        "from vllm.entrypoints.openai.cli_args import *  # noqa: F401,F403\n",
        "vllm.entrypoints.launchers.cli_args",
    )
    write_shim(
        vllm / "entrypoints" / "launchers" / "launcher.py",
        "from vllm.entrypoints.launcher import *  # noqa: F401,F403\n",
        "vllm.entrypoints.launchers.launcher",
    )
    write_shim(
        vllm / "entrypoints" / "launchers" / "utils" / "server_utils.py",
        "from vllm.entrypoints.serve.utils.server_utils import *  # noqa: F401,F403\n",
        "vllm.entrypoints.launchers.utils.server_utils",
    )

    # 5. Add KVConnectorBlockState stub to vllm/v1/core/sched/output.py.
    sched_out = vllm / "v1" / "core" / "sched" / "output.py"
    so_src = sched_out.read_text()
    if "class KVConnectorBlockState" not in so_src:
        sched_out.write_text(
            so_src
            + "\n\n@dataclass\nclass KVConnectorBlockState:\n"
            '    """vLLM 0.30 compat shim for vllm-omni 0.30."""\n'
            "    req_ids: set[str] | None = None\n"
            "    resolve_block_ids: object = None\n"
            "    boundary_state_offloads: object = None\n"
        )
        print("OK: Added KVConnectorBlockState to vllm/v1/core/sched/output.py")
    else:
        print("SKIP (already applied): KVConnectorBlockState")

    # 6. Add compute_layout_strides + KVCacheLayout.is_block_outermost to vllm/v1/kv_cache_interface.py.
    kvi = vllm / "v1" / "kv_cache_interface.py"
    kvi_src = kvi.read_text()
    if "def is_block_outermost(" not in kvi_src:
        patch_file(
            kvi,
            'class KVCacheLayout(_Enum):\n    BLNHC = "BLNHC"\n    BLHNC = "BLHNC"\n    LBHNC = "LBHNC"\n    LBNHC = "LBNHC"',
            'class KVCacheLayout(_Enum):\n    BLNHC = "BLNHC"\n    BLHNC = "BLHNC"\n    LBHNC = "LBHNC"\n    LBNHC = "LBNHC"\n\n    @property\n    def is_block_outermost(self) -> bool:\n        return self.value.startswith("B")',
            "KVCacheLayout.is_block_outermost property",
        )
    kvi_src = kvi.read_text()
    if "def compute_layout_strides(" not in kvi_src:
        kvi.write_text(
            kvi_src
            + "\n\ndef compute_layout_strides(\n"
            "    spec,\n"
            "    num_blocks: int,\n"
            "    num_layers: int,\n"
            "    layout=None,\n"
            "    fixed_strides=None,\n"
            ") -> tuple[int, int, int, int, int]:\n"
            "    page = spec.page_size_bytes\n"
            "    is_b = bool(getattr(layout, 'is_block_outermost', False))\n"
            "    if is_b:\n"
            "        layer_stride = page\n"
            "        block_stride = page * max(1, num_layers)\n"
            "    else:\n"
            "        block_stride = page\n"
            "        layer_stride = page * max(1, num_blocks)\n"
            "    if fixed_strides is not None:\n"
            "        if fixed_strides[0] is not None:\n"
            "            layer_stride = int(fixed_strides[0])\n"
            "        if fixed_strides[1] is not None:\n"
            "            block_stride = int(fixed_strides[1])\n"
            "    return (layer_stride, block_stride, 0, 0, 0)\n"
        )
        print("OK: Added compute_layout_strides to vllm/v1/kv_cache_interface.py")
    else:
        print("SKIP (already applied): compute_layout_strides")

    print("OMNI_MUSA_028_COMPAT_DONE")


if __name__ == "__main__":
    main()
