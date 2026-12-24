# SPDX-License-Identifier: Apache-2.0
"""Compressed-tensors W4AFP8 MoE scheme with native PPU SAIL DeepGEMM W4A16.

Official Tencent-Hunyuan/Hy4.1-flash-INT4 stores routed experts as symmetric
pack-quantized INT4 (`group_size=128`, BF16 scales) with dynamic FP8 activations.
On T-Head PPU-ZW810E (SM 8.0, no Hopper WGMMA / no FP8 Tensor Core):
- Repack `[E, N, K//8]` int32 -> Marlin `[E, K//16, N*2]` int32 via
  `gptq_marlin_moe_repack`.
- Expand `group_size=128` scales 4x -> `group_size=32` (bit-exact 0.0000 error)
  and permute via `marlin_moe_permute_scales` -> `[E, K//32, N]` BF16.
- Dispatch directly to SAIL DeepGEMM native `m_grouped_gemm_w4a16_nopad/fused`
  (`DeepGemmMoeQuantInfo(use_int4_w4a16=True)`).
"""

from __future__ import annotations

import logging
from typing import TYPE_CHECKING, Callable

import torch
from compressed_tensors import CompressionFormat

from sglang.srt.layers.moe import (
    MoeRunner,
    MoeRunnerBackend,
    MoeRunnerConfig,
    get_moe_runner_backend,
)
from sglang.srt.layers.quantization.compressed_tensors.schemes import (
    CompressedTensorsMoEScheme,
)
from sglang.srt.layers.quantization.marlin_utils import marlin_moe_permute_scales
from sglang.srt.layers.utils.common import set_weight_attrs
from sglang.srt.runtime_context import get_platform
from sglang.srt.utils import is_sail

if TYPE_CHECKING:
    from sglang.srt.layers.moe.token_dispatcher import (
        CombineInput,
        StandardDispatchOutput,
    )
    from sglang.srt.layers.quantization.compressed_tensors.compressed_tensors import (
        CompressedTensorsConfig,
    )

logger = logging.getLogger(__name__)

__all__ = ["CompressedTensorsW4AFP8MoE"]


def _repack_ct_int4_to_sail_marlin_w4a16(
    w_packed_nk: torch.Tensor,
    scales_ng: torch.Tensor,
    group_size: int,
    out_dtype: torch.dtype,
) -> tuple[torch.Tensor, torch.Tensor]:
    """Convert compressed-tensors pack-quantized INT4 [E, N, K//8] int32 and
    scales [E, N, K//group_size] into SAIL DeepGEMM W4A16 Marlin layout
    ([E, K//16, N*2] int32, [E, K//32, N] BF16) with zero quantization loss."""
    from sglang.srt.hardware_backend.gpu.quantization.gptq_kernels import (
        gptq_marlin_moe_repack,
    )

    e, n, k_packed = w_packed_nk.shape
    k = k_packed * 8
    w_gptq = w_packed_nk.transpose(1, 2).contiguous()  # [E, K//8, N]
    empty_g_idx = torch.empty((e, 0), dtype=torch.int32, device=w_gptq.device)
    w_marlin = gptq_marlin_moe_repack(w_gptq, empty_g_idx, k, n, 4)

    if group_size == 32:
        s_32 = scales_ng.to(out_dtype).transpose(1, 2).contiguous()
    elif group_size > 32 and group_size % 32 == 0:
        repeat = group_size // 32
        s_32 = (
            scales_ng.to(out_dtype)
            .repeat_interleave(repeat, dim=2)
            .transpose(1, 2)
            .contiguous()
        )
    else:
        raise ValueError(
            f"SAIL DeepGEMM W4A16 requires group_size divisible by 32, got {group_size}"
        )
    s_marlin = marlin_moe_permute_scales(s_32, k, n, 32)
    return w_marlin, s_marlin


class CompressedTensorsW4AFP8MoE(CompressedTensorsMoEScheme):
    """W4AFP8 MoE: INT4 pack-quantized weights served via SAIL DeepGEMM W4A16
    on PPU-ZW810E (bit-exact group_size=128 -> 32)."""

    def __init__(
        self,
        quant_config: CompressedTensorsConfig,
        weight_quant,
        input_quant,
        scheme_format: str | None = None,
    ):
        self.quant_config = quant_config
        self.num_bits = weight_quant.num_bits
        self.packed_factor = 32 // self.num_bits
        self.strategy = weight_quant.strategy
        self.group_size = weight_quant.group_size or -1
        self.weight_quant = weight_quant
        self.input_quant = input_quant
        self.runner = None
        self._use_sail_deepgemm_w4a16 = bool(
            is_sail()
            and self.num_bits == 4
            and weight_quant.symmetric
            and self.group_size > 0
            and self.group_size % 32 == 0
            and not get_moe_runner_backend().is_triton()
        )

        if not weight_quant.symmetric:
            raise ValueError("W4AFP8MoE only supports symmetric weight quantization")
        effective_format = scheme_format or self.quant_config.quant_format
        allowed_formats = (
            (CompressionFormat.pack_quantized.value,)
            if scheme_format is not None
            else (CompressionFormat.pack_quantized.value, "mixed-precision")
        )
        if effective_format not in allowed_formats:
            raise ValueError(
                f"W4AFP8MoE requires pack-quantized format, got {effective_format!r}"
            )

    @classmethod
    def get_min_capability(cls) -> int:
        return 80

    def create_weights(
        self,
        layer: torch.nn.Module,
        num_experts: int,
        hidden_size: int,
        intermediate_size_per_partition: int,
        params_dtype: torch.dtype,
        **extra_weight_attrs,
    ):
        from sglang.srt.layers.moe.fused_moe_triton import FusedMoeWeightScaleSupported

        if (
            hidden_size % self.group_size != 0
            or intermediate_size_per_partition % self.group_size != 0
        ):
            raise ValueError(
                f"W4AFP8MoE requires hidden_size ({hidden_size}) and "
                f"intermediate_size_per_partition ({intermediate_size_per_partition}) "
                f"to be divisible by group_size ({self.group_size})."
            )

        layer.params_dtype = params_dtype

        w13_weight = torch.nn.Parameter(
            torch.empty(
                num_experts,
                2 * intermediate_size_per_partition,
                hidden_size // self.packed_factor,
                dtype=torch.int32,
            ),
            requires_grad=False,
        )
        layer.register_parameter("w13_weight_packed", w13_weight)
        set_weight_attrs(w13_weight, extra_weight_attrs)

        w2_weight = torch.nn.Parameter(
            torch.empty(
                num_experts,
                hidden_size,
                intermediate_size_per_partition // self.packed_factor,
                dtype=torch.int32,
            ),
            requires_grad=False,
        )
        layer.register_parameter("w2_weight_packed", w2_weight)
        set_weight_attrs(w2_weight, extra_weight_attrs)

        w13_scale = torch.nn.Parameter(
            torch.empty(
                num_experts,
                2 * intermediate_size_per_partition,
                hidden_size // self.group_size,
                dtype=torch.float32,
            ),
            requires_grad=False,
        )
        layer.register_parameter("w13_weight_scale", w13_scale)
        set_weight_attrs(w13_scale, extra_weight_attrs)

        w2_scale = torch.nn.Parameter(
            torch.empty(
                num_experts,
                hidden_size,
                intermediate_size_per_partition // self.group_size,
                dtype=torch.float32,
            ),
            requires_grad=False,
        )
        layer.register_parameter("w2_weight_scale", w2_scale)
        set_weight_attrs(w2_scale, extra_weight_attrs)

        w13_shape = torch.nn.Parameter(
            torch.empty(num_experts, 2, dtype=torch.int64),
            requires_grad=False,
        )
        layer.register_parameter("w13_weight_shape", w13_shape)
        set_weight_attrs(w13_shape, extra_weight_attrs)

        w2_shape = torch.nn.Parameter(
            torch.empty(num_experts, 2, dtype=torch.int64),
            requires_grad=False,
        )
        layer.register_parameter("w2_weight_shape", w2_shape)
        set_weight_attrs(w2_shape, extra_weight_attrs)

        extra_weight_attrs.update(
            {"quant_method": FusedMoeWeightScaleSupported.GROUP.value}
        )
        set_weight_attrs(w13_weight, {"quant_method": FusedMoeWeightScaleSupported.GROUP.value})
        set_weight_attrs(w2_weight, {"quant_method": FusedMoeWeightScaleSupported.GROUP.value})
        set_weight_attrs(w13_scale, {"quant_method": FusedMoeWeightScaleSupported.GROUP.value})
        set_weight_attrs(w2_scale, {"quant_method": FusedMoeWeightScaleSupported.GROUP.value})

    def process_weights_after_loading(self, layer: torch.nn.Module) -> None:
        if getattr(layer, "is_w4afp8_converted", False):
            return
        scale_dtype = getattr(layer, "params_dtype", torch.bfloat16)

        if self._use_sail_deepgemm_w4a16:
            w13_m, s13_m = _repack_ct_int4_to_sail_marlin_w4a16(
                layer.w13_weight_packed.data,
                layer.w13_weight_scale.data,
                self.group_size,
                scale_dtype,
            )
            w2_m, s2_m = _repack_ct_int4_to_sail_marlin_w4a16(
                layer.w2_weight_packed.data,
                layer.w2_weight_scale.data,
                self.group_size,
                scale_dtype,
            )
            layer.w13_weight_packed = torch.nn.Parameter(w13_m, requires_grad=False)
            layer.w2_weight_packed = torch.nn.Parameter(w2_m, requires_grad=False)
            layer.w13_weight_scale = torch.nn.Parameter(s13_m, requires_grad=False)
            layer.w2_weight_scale = torch.nn.Parameter(s2_m, requires_grad=False)
            layer.is_w4afp8_converted = True
            return

        w13 = layer.w13_weight_packed.data.contiguous().view(torch.uint8)
        w2 = layer.w2_weight_packed.data.contiguous().view(torch.uint8)
        layer.w13_weight_packed = torch.nn.Parameter(w13, requires_grad=False)
        layer.w2_weight_packed = torch.nn.Parameter(w2, requires_grad=False)
        layer.w13_weight_scale = torch.nn.Parameter(
            layer.w13_weight_scale.data.to(scale_dtype).contiguous(),
            requires_grad=False,
        )
        layer.w2_weight_scale = torch.nn.Parameter(
            layer.w2_weight_scale.data.to(scale_dtype).contiguous(),
            requires_grad=False,
        )
        layer.is_w4afp8_converted = True

    def create_moe_runner(
        self, layer: torch.nn.Module, moe_runner_config: MoeRunnerConfig
    ):
        self.moe_runner_config = moe_runner_config
        if self._use_sail_deepgemm_w4a16:
            logger.info_once(
                "Serving compressed-tensors W4AFP8 MoE via SAIL DeepGEMM W4A16 "
                "(Marlin INT4 layout, bit-exact group_size=%d -> 32).",
                self.group_size,
            )
            self.runner = MoeRunner(MoeRunnerBackend.DEEP_GEMM, moe_runner_config)
        else:
            logger.info_once(
                "Serving compressed-tensors W4AFP8 MoE via Triton W4A16 MoE."
            )
            self.runner = MoeRunner(MoeRunnerBackend.TRITON, moe_runner_config)

    def get_deep_gemm_quant_info(self, layer: torch.nn.Module):
        from sglang.srt.layers.moe.moe_runner.deep_gemm import DeepGemmMoeQuantInfo

        return DeepGemmMoeQuantInfo(
            w13_weight=layer.w13_weight_packed,
            w2_weight=layer.w2_weight_packed,
            use_int4_w4a16=True,
            w13_scale=layer.w13_weight_scale,
            w2_scale=layer.w2_weight_scale,
            block_shape=[0, 32],
        )

    def get_triton_quant_info(self, layer: torch.nn.Module):
        from sglang.srt.layers.moe.moe_runner.triton import TritonMoeQuantInfo

        return TritonMoeQuantInfo(
            w13_weight=layer.w13_weight_packed,
            w2_weight=layer.w2_weight_packed,
            use_int4_w4a16=True,
            w13_scale=layer.w13_weight_scale,
            w2_scale=layer.w2_weight_scale,
            block_shape=[0, self.group_size],
        )

    def apply_weights(
        self,
        layer: torch.nn.Module,
        dispatch_output: StandardDispatchOutput,
    ) -> CombineInput:
        if self._use_sail_deepgemm_w4a16:
            return self.runner.run(dispatch_output, self.get_deep_gemm_quant_info(layer))
        return self.runner.run(dispatch_output, self.get_triton_quant_info(layer))
