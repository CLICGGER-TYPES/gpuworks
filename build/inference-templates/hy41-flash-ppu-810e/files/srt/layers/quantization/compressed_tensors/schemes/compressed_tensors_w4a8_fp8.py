# SPDX-License-Identifier: Apache-2.0
"""W4AFP8 linear scheme: pack-quantized INT4 weights + dynamic FP8 activations.

For Hy4.1-flash on T-Head PPU-ZW810E (SM 8.0), this scheme is used solely by the
compact DFly2.1 logit_correction linear projections (~25 MB total across the
whole model). Dequantizing those small weights on GPU at load time into BF16
avoids SM 8.0 FP8 incompatibilities and executes directly on PPU acblas BF16
Tensor Cores.
"""

from __future__ import annotations

import logging
from typing import Callable, Optional

import torch
import torch.nn.functional as F

from sglang.srt.layers.parameter import (
    ChannelQuantScaleParameter,
    GroupQuantScaleParameter,
)
from sglang.srt.layers.quantization.compressed_tensors.schemes.compressed_tensors_wNa16 import (
    CompressedTensorsWNA16,
)
from sglang.srt.layers.quantization.marlin_utils import MARLIN_SUPPORTED_GROUP_SIZES

logger = logging.getLogger(__name__)

__all__ = ["CompressedTensorsW4AFP8"]


def _dequant_pack_quantized_int4_to_bf16(
    weight_packed: torch.Tensor,
    weight_scale: torch.Tensor,
    group_size: int,
    out_dtype: torch.dtype = torch.bfloat16,
) -> torch.Tensor:
    """Unpack compressed-tensors symmetric INT4 pack-quantized [N, K//8] int32
    (unsigned q+8, LSB-first) + [N, G] scale into [N, K] BF16 on GPU."""
    # weight_packed: [N, K//8] int32 -> 8 nibbles along K
    n, k_packed = weight_packed.shape
    k = k_packed * 8
    shifts = torch.arange(0, 32, 4, device=weight_packed.device, dtype=torch.int32)
    # [N, K//8, 8] -> [N, K], signed in [-8, 7]
    q = (((weight_packed.unsqueeze(-1) >> shifts) & 0xF) - 8).reshape(n, k)
    scale = weight_scale.to(torch.float32)
    if group_size is not None and group_size > 0 and scale.shape[1] > 1:
        scale = scale.repeat_interleave(group_size, dim=1)[:, :k]
    return (q.to(torch.float32) * scale).to(out_dtype).contiguous()


class CompressedTensorsW4AFP8(CompressedTensorsWNA16):
    """Serve compressed-tensors W4AFP8 packed INT4 linears (BF16 dequant on SM80)."""

    def __init__(self, weight_quant, input_quant):
        if weight_quant.num_bits != 4 or not weight_quant.symmetric:
            raise ValueError(
                "CompressedTensorsW4AFP8 requires symmetric 4-bit INT weights, "
                f"got num_bits={weight_quant.num_bits}, "
                f"symmetric={weight_quant.symmetric}."
            )
        group_size = -1 if weight_quant.group_size is None else weight_quant.group_size
        if group_size not in MARLIN_SUPPORTED_GROUP_SIZES:
            raise ValueError(
                f"CompressedTensorsW4AFP8 requires group_size in "
                f"{MARLIN_SUPPORTED_GROUP_SIZES}, got {weight_quant.group_size}."
            )
        self.weight_quant = weight_quant
        self.input_quant = input_quant
        super().__init__(
            strategy=weight_quant.strategy,
            num_bits=weight_quant.num_bits,
            group_size=weight_quant.group_size,
            symmetric=True,
            actorder=weight_quant.actorder,
        )

    def create_weights(
        self,
        layer: torch.nn.Module,
        output_size: int,
        input_size: int,
        output_partition_sizes: list[int],
        input_size_per_partition: int,
        params_dtype: torch.dtype,
        weight_loader: Callable,
        **kwargs,
    ):
        super().create_weights(
            layer=layer,
            output_size=output_size,
            input_size=input_size,
            output_partition_sizes=output_partition_sizes,
            input_size_per_partition=input_size_per_partition,
            params_dtype=params_dtype,
            weight_loader=weight_loader,
            **kwargs,
        )
        layer.params_dtype = params_dtype
        old_scale = layer.weight_scale
        if isinstance(old_scale, GroupQuantScaleParameter):
            scale_param = GroupQuantScaleParameter(
                output_dim=0,
                input_dim=1,
                weight_loader=weight_loader,
                data=torch.empty_like(old_scale.data, dtype=torch.float32),
            )
        else:
            scale_param = ChannelQuantScaleParameter(
                output_dim=0,
                weight_loader=weight_loader,
                data=torch.empty_like(old_scale.data, dtype=torch.float32),
            )
        layer.register_parameter("weight_scale", scale_param)

    def dequantize_weight(self, layer: torch.nn.Module) -> torch.Tensor:
        if getattr(layer, "_ppu_bf16_dequant", False):
            return layer.weight.data
        out_dtype = getattr(layer, "params_dtype", torch.bfloat16)
        return _dequant_pack_quantized_int4_to_bf16(
            layer.weight_packed.data,
            layer.weight_scale.data,
            self.group_size,
            out_dtype=out_dtype,
        )

    def process_weights_after_loading(self, layer: torch.nn.Module) -> None:
        out_dtype = getattr(layer, "params_dtype", torch.bfloat16)
        # On SM 8.0 (PPU-ZW810E), dequantize compact W4AFP8 linears (DFly2.1
        # logit_correction, ~25 MB total) to BF16 for native acblas Tensor Core speed.
        w_bf16 = _dequant_pack_quantized_int4_to_bf16(
            layer.weight_packed.data,
            layer.weight_scale.data,
            self.group_size,
            out_dtype=out_dtype,
        )
        for attr in ("weight_packed", "weight_scale", "weight_shape", "weight_zero_point", "weight_g_idx"):
            if hasattr(layer, attr):
                delattr(layer, attr)
        layer.register_parameter(
            "weight", torch.nn.Parameter(w_bf16, requires_grad=False)
        )
        layer._ppu_bf16_dequant = True

    def apply_weights(
        self,
        layer: torch.nn.Module,
        x: torch.Tensor,
        bias: Optional[torch.Tensor] = None,
    ) -> torch.Tensor:
        if getattr(layer, "_ppu_bf16_dequant", False):
            return F.linear(x.to(layer.weight.dtype), layer.weight, bias)
        return super().apply_weights(layer, x, bias)
