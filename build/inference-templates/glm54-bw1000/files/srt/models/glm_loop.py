"""GLM-5.4 LoopLM model for SGLang on Hygon BW1000 (DTK/HCU)."""
from __future__ import annotations

import logging
import re
from typing import Iterable, Iterator, List, Optional, Tuple, Union

import torch
from torch import nn

from sglang.srt.configs.glm_loop import (
    LAYER_NAME_RE,
    GlmLoopConfig,
    GlmLoopLayout,
    GlmLoopTextConfig,
    normalize_glm_loop_weight_name,
    resolve_glm_loop_layout,
)
from sglang.srt.configs.model_config import dsa_layer_skips_topk, get_dsa_index_topk
from sglang.srt.eplb.expert_location import ModelConfigForExpertLocation
from sglang.srt.layers.attention.dsa.hcu_dsa_loop import CurrentBankWindow
from sglang.srt.layers.layer_boundary.residual import batch as residual_batch
from sglang.srt.layers.quantization.base_config import QuantizationConfig
from sglang.srt.model_executor.forward_batch_info import ForwardBatch, PPProxyTensors
from sglang.srt.models.glm5_next import (
    Glm5NextDecoderLayer,
    Glm5NextForConditionalGeneration,
    Glm5NextModel,
)

logger = logging.getLogger(__name__)

_GATE_RE = re.compile(r"^loop_region_gate_(\d+)_(\d+)\.(weight|bias)$")
_DAMP_GATE_RE = re.compile(r"^model\.loop_damp_gates\.(\d+)\.(weight|bias)$")


def remap_glm_loop_weight_name(name: str, layout: GlmLoopLayout) -> Optional[str]:
    name = normalize_glm_loop_weight_name(name)
    gate_match = _GATE_RE.match(name)
    if gate_match is not None:
        region, cycle, param = gate_match.groups()
        if int(region) != 1 or int(cycle) >= layout.cycles:
            raise ValueError(f"Invalid GLM LoopLM gate {name!r}")
        return f"model.loop_damp_gates.{cycle}.{param}"
    layer_match = LAYER_NAME_RE.match(name)
    if layer_match is None:
        return name
    physical, suffix = int(layer_match.group(1)), layer_match.group(2)
    if physical >= layout.physical_layers:
        return None
    first_coda_physical = layout.first_cycle_start + layout.loop_layers
    if physical >= first_coda_physical:
        return f"model.layers.{physical + layout.coda_shift}.{suffix}"
    return name


def iter_glm_loop_weights(
    weights: Iterable[Tuple[str, object]], layout: GlmLoopLayout
) -> Iterator[Tuple[str, object]]:
    for name, loaded_weight in weights:
        remapped = remap_glm_loop_weight_name(name, layout)
        if remapped is None:
            continue
        yield remapped, loaded_weight


def iter_glm_loop_nextn_weights(
    weights: Iterable[Tuple[str, object]], layout: GlmLoopLayout
) -> Iterator[Tuple[str, object]]:
    prefix = f"model.layers.{layout.physical_layers}."
    effective_prefix = f"model.layers.{layout.effective_layers}."
    for name, loaded_weight in weights:
        normalized = normalize_glm_loop_weight_name(name)
        if normalized.startswith(prefix):
            yield effective_prefix + normalized[len(prefix):], loaded_weight


class GlmLoopState:
    __slots__ = ("cycle0_topk", "cycle_input", "beta", "current_bank")

    def __init__(self, layout: GlmLoopLayout):
        self.cycle0_topk: List[Optional[torch.Tensor]] = [None] * layout.loop_layers
        self.cycle_input: Optional[torch.Tensor] = None
        self.beta: Optional[torch.Tensor] = None
        self.current_bank = CurrentBankWindow(
            builder_layer_id=layout.cycle_starts[1] if layout.cycles > 1 else None
        )

    def reset(self) -> None:
        self.cycle0_topk = [None] * len(self.cycle0_topk)
        self.cycle_input = None
        self.beta = None
        self.current_bank.reset()


class GlmLoopSlot:
    __slots__ = (
        "_state",
        "_offset",
        "_index_topk",
        "_slot",
        "is_cycle0",
        "is_later_cycle",
        "_is_last_cycle",
    )

    def __init__(
        self,
        state: GlmLoopState,
        *,
        slot: int,
        offset: int = 0,
        index_topk: int = 0,
        is_cycle0: bool = False,
        is_later_cycle: bool = False,
        is_last_cycle: bool = False,
    ):
        self._state = state
        self._slot = slot
        self._offset = offset
        self._index_topk = index_topk
        self.is_cycle0 = is_cycle0
        self.is_later_cycle = is_later_cycle
        self._is_last_cycle = is_last_cycle

    def before(self, prev_topk_indices: Optional[torch.Tensor]):
        if not self.is_later_cycle:
            return prev_topk_indices
        paired = self._state.cycle0_topk[self._offset]
        if paired is None:
            raise RuntimeError(
                f"GLM LoopLM slot {self._slot} has no cycle-0 Top-K for offset {self._offset}"
            )
        return paired

    def after(self, topk_indices: Optional[torch.Tensor], forward_batch: ForwardBatch):
        if self.is_cycle0:
            if topk_indices is None:
                if forward_batch.forward_mode.is_idle():
                    topk_indices = torch.empty(
                        (0, self._index_topk),
                        dtype=torch.int32,
                        device=forward_batch.input_ids.device,
                    )
                else:
                    raise RuntimeError(f"GLM LoopLM cycle-0 slot {self._slot} returned no Top-K")
            self._state.cycle0_topk[self._offset] = topk_indices
            return topk_indices
        if not self.is_later_cycle:
            return topk_indices
        paired = self._state.cycle0_topk[self._offset]
        if self._is_last_cycle:
            self._state.cycle0_topk[self._offset] = None
        return paired


def damp_beta(gate: nn.Module, cycle_input: torch.Tensor) -> torch.Tensor:
    gate_input = torch.nn.functional.rms_norm(cycle_input, (cycle_input.size(-1),))
    return torch.sigmoid(gate(gate_input))


def blend_cycle_output(
    cycle_output: torch.Tensor,
    cycle_input: Optional[torch.Tensor],
    beta: Optional[torch.Tensor],
) -> torch.Tensor:
    if cycle_input is None or beta is None:
        raise RuntimeError("GLM LoopLM cycle commit missing input or beta")
    return cycle_input + beta * (cycle_output - cycle_input)


def alias_module_parameters(dst: nn.Module, src: nn.Module) -> None:
    src_params = {
        name: p
        for name, p in src.named_parameters(remove_duplicate=False)
        if not (name.startswith("self_attn.indexer.") and dst.self_attn.indexer is None)
    }
    dst_params = dict(dst.named_parameters(remove_duplicate=False))
    if src_params.keys() != dst_params.keys():
        raise RuntimeError(
            f"GLM LoopLM alias param mismatch: src={sorted(src_params.keys())} dst={sorted(dst_params.keys())}"
        )
    for name, param in src_params.items():
        parent_name, _, leaf_name = name.rpartition(".")
        parent = dst.get_submodule(parent_name) if parent_name else dst
        setattr(parent, leaf_name, param)


def _sync_moe_correction_bias(layer: nn.Module) -> None:
    mlp = layer.mlp
    gate = getattr(mlp, "gate", None)
    gate_bias = getattr(gate, "e_score_correction_bias", None)
    if gate_bias is None:
        return
    topk = getattr(mlp, "topk", None)
    topk_config = getattr(topk, "topk_config", None)
    if topk_config is not None and topk_config.correction_bias is not None:
        topk_config.correction_bias = gate_bias
    if getattr(mlp, "correction_bias", None) is not None:
        mlp.correction_bias = gate_bias.data


def _sync_mla_derived_tensors(dst_attn: nn.Module, src_attn: nn.Module) -> None:
    for attr in ("w_kc", "w_vc", "w_scale", "w_scale_k", "w_scale_v"):
        if hasattr(src_attn, attr):
            setattr(dst_attn, attr, getattr(src_attn, attr))
    if hasattr(src_attn, "use_deep_gemm_bmm"):
        dst_attn.use_deep_gemm_bmm = src_attn.use_deep_gemm_bmm


_MODULE_REGISTRIES = frozenset(
    ("_parameters", "_buffers", "_modules", "_non_persistent_buffers_set")
)


def _mirror_changed_attributes(dst, src, before: dict) -> None:
    for key, value in vars(src).items():
        if key in _MODULE_REGISTRIES:
            continue
        if key not in before or before[key] is not value:
            vars(dst)[key] = value


class GlmLoopSharedSlots:
    def __init__(self, layers: nn.ModuleList, layout: GlmLoopLayout, owned=None) -> None:
        self._layers = layers
        self._alias_pairs = tuple(
            (dst, src)
            for dst, src in layout.alias_pairs
            if owned is None or dst in owned
        )
        self._source_states: Optional[dict] = None
        for dst_slot, _ in self._alias_pairs:
            for module in layers[dst_slot].modules():
                module.quantized_parameters_are_shared = True

    def snapshot_sources(self) -> None:
        if self._source_states is not None:
            return
        self._source_states = {}
        for dst_slot, src_slot in self._alias_pairs:
            for src in self._layers[src_slot].modules():
                if getattr(src, "quant_method", None) is not None:
                    self._source_states[id(src)] = (
                        dict(vars(src)),
                        dict(vars(src.quant_method)),
                    )
            # Release aliased dst parameter/buffer refs before src repacking so
            # old un-repacked W4A8/INT8 tensors are freed layer-by-layer instead
            # of staying pinned (+15.75 GiB) until rebind().
            for dst in self._layers[dst_slot].modules():
                dst._parameters.clear()
                if getattr(dst, "quant_method", None) is not None:
                    dst._buffers.clear()

    def rebind(self) -> None:
        if self._source_states is None:
            self.snapshot_sources()
        for dst_slot, src_slot in self._alias_pairs:
            src_layer, dst_layer = self._layers[src_slot], self._layers[dst_slot]
            for name, dst in dst_layer.named_modules():
                src = src_layer.get_submodule(name) if name else src_layer
                dst._parameters = src._parameters.copy()
                if getattr(src, "quant_method", None) is None:
                    continue
                dst._buffers = src._buffers.copy()
                dst._non_persistent_buffers_set = src._non_persistent_buffers_set.copy()
                if id(src) in self._source_states:
                    module_state, method_state = self._source_states[id(src)]
                    _mirror_changed_attributes(dst, src, module_state)
                    _mirror_changed_attributes(
                        dst.quant_method, src.quant_method, method_state
                    )
                dispatcher = getattr(dst, "dispatcher", None)
                if dispatcher is not None and hasattr(src, "dispatcher"):
                    if hasattr(dispatcher, "set_quant_config"):
                        dispatcher.set_quant_config(src.dispatcher.quant_config)
            _sync_moe_correction_bias(dst_layer)
            _sync_mla_derived_tensors(dst_layer.self_attn, src_layer.self_attn)
        self._source_states = None


class GlmLoopDecoderLayer(Glm5NextDecoderLayer):
    def __init__(self, *args, **kwargs):
        super().__init__(*args, **kwargs)
        self.loop_slot: Optional[GlmLoopSlot] = None
        self.loop_layout: Optional[GlmLoopLayout] = None
        self.loop_state: Optional[GlmLoopState] = None
        self.loop_damp_gates: Optional[nn.ModuleList] = None
        self.loop_region_entry = False

    def forward(
        self,
        positions: torch.Tensor,
        hidden_states: torch.Tensor,
        forward_batch: ForwardBatch,
        zero_allocator=None,
        gemm_output_zero_allocator=None,
        prev_topk_indices: Optional[torch.Tensor] = None,
        capture_output=None,
    ):
        if self.loop_region_entry:
            hidden_states = self._enter_region(hidden_states, forward_batch)
        attended_topk = self.loop_slot.before(prev_topk_indices)
        hidden_states, topk_indices = super().forward(
            positions,
            hidden_states,
            forward_batch,
            zero_allocator,
            gemm_output_zero_allocator,
            prev_topk_indices=attended_topk,
            capture_output=capture_output,
        )
        return hidden_states, self.loop_slot.after(topk_indices, forward_batch)

    def _enter_region(
        self, hidden_states: torch.Tensor, forward_batch: ForwardBatch
    ) -> torch.Tensor:
        layout, state = self.loop_layout, self.loop_state
        hidden_states = residual_batch.fold(hidden_states, forward_batch)

        if self.layer_id != layout.first_cycle_start:
            hidden_states = blend_cycle_output(
                hidden_states, state.cycle_input, state.beta
            )

        if self.layer_id < layout.first_coda_slot:
            cycle = layout.cycle_index(self.layer_id)
            state.beta = damp_beta(self.loop_damp_gates[cycle], hidden_states)
            state.cycle_input = hidden_states
            hidden_states = hidden_states.clone()
        else:
            state.cycle_input = None
            state.beta = None
        return residual_batch.set_written(hidden_states, forward_batch)


class GlmLoopModel(Glm5NextModel):
    def __init__(
        self,
        config: GlmLoopTextConfig,
        quant_config: Optional[QuantizationConfig] = None,
        prefix: str = "",
    ) -> None:
        self.loop_layout = resolve_glm_loop_layout(config)
        if self.loop_layout is None:
            raise ValueError("GlmLoopModel requires a GLM LoopLM config")
        self._loop_alias_sources: dict = {}
        self._loop_alias_of = dict(self.loop_layout.alias_pairs)
        super().__init__(config, quant_config=quant_config, prefix=prefix)
        self._loop_alias_sources.clear()

        self.loop_state = GlmLoopState(self.loop_layout)
        self.loop_damp_gates = (
            nn.ModuleList(
                [
                    nn.Linear(config.hidden_size, 1, bias=True)
                    for _ in range(self.loop_layout.cycles)
                ]
            )
            if self.loop_layout.cycles > 1
            else None
        )
        self._configure_loop_slots()
        self.shared_slots = GlmLoopSharedSlots(
            self.layers, self.loop_layout, range(self.start_layer, self.end_layer)
        )

    def _build_layer(self, idx: int, prefix: str, quant_config) -> nn.Module:
        layer = GlmLoopDecoderLayer(
            config=self.config,
            layer_id=idx,
            quant_config=quant_config,
            prefix=prefix,
            alt_stream=self.alt_stream,
        )
        source_slot = self._loop_alias_of.get(idx)
        if source_slot is not None:
            alias_module_parameters(layer, self._loop_alias_sources[source_slot])
            _sync_moe_correction_bias(layer)
        elif self.loop_layout.is_loop_slot(idx):
            self._loop_alias_sources[idx] = layer
        return layer

    def _configure_loop_slots(self) -> None:
        layout = self.loop_layout
        index_topk = get_dsa_index_topk(self.config)
        last_cycle = layout.cycles - 1
        for slot, layer in enumerate(self.layers):
            if not isinstance(layer, GlmLoopDecoderLayer):
                continue
            layer.loop_state = self.loop_state
            layer.loop_layout = layout
            object.__setattr__(layer, "loop_damp_gates", self.loop_damp_gates)
            layer.loop_region_entry = (
                layout.cycles > 1
                and slot in layout.region_boundaries
                and not (slot == self.start_layer == layout.first_coda_slot)
            )
            cycle = (
                layout.cycle_index(slot)
                if layout.cycles > 1 and layout.is_loop_slot(slot)
                else None
            )
            offset = layout.loop_offset(slot) if cycle is not None else 0
            layer.loop_slot = GlmLoopSlot(
                self.loop_state,
                slot=slot,
                offset=offset,
                index_topk=index_topk,
                is_cycle0=cycle == 0,
                is_later_cycle=cycle is not None and cycle > 0,
                is_last_cycle=cycle == last_cycle,
            )
            # Force MLA on every slot under IndexShare / LoopLM so short prefill
            # never bypasses Top-K via MHA_ONE_SHOT
            attn = layer.self_attn
            attn.loop_force_mla = True
            attn.attn_mqa.loop_force_mla = True
            if cycle is None:
                continue
            attn.loop_return_topk = cycle == 0
            if cycle > 0:
                attn.attn_mqa.loop_prefix_layer_id = layout.first_cycle_start + offset
                attn.attn_mqa.loop_window = self.config.loop_swa_window
                attn.attn_mqa.loop_current_bank = self.loop_state.current_bank

    def forward(
        self,
        input_ids: torch.Tensor,
        positions: torch.Tensor,
        forward_batch: ForwardBatch,
        input_embeds: Optional[torch.Tensor] = None,
        pp_proxy_tensors: Optional[PPProxyTensors] = None,
    ) -> Union[torch.Tensor, PPProxyTensors]:
        try:
            return super().forward(
                input_ids,
                positions,
                forward_batch,
                input_embeds=input_embeds,
                pp_proxy_tensors=pp_proxy_tensors,
            )
        finally:
            self.loop_state.reset()


class GlmLoopForConditionalGeneration(Glm5NextForConditionalGeneration):
    def __init__(
        self,
        config: GlmLoopConfig,
        quant_config: Optional[QuantizationConfig] = None,
        prefix: str = "",
    ) -> None:
        self.loop_layout = resolve_glm_loop_layout(config)
        if self.loop_layout is None:
            raise ValueError("GlmLoopForConditionalGeneration requires loop_* fields")
        self._mla_weight_names = None
        super().__init__(config, quant_config=quant_config, prefix=prefix)

    def _build_model(self, text_config, quant_config, prefix: str) -> nn.Module:
        return GlmLoopModel(text_config, quant_config, prefix=prefix)

    def post_load_weights(self, is_nextn: bool = False, weight_names=None) -> None:
        self._mla_weight_names = weight_names
        super().post_load_weights(is_nextn=is_nextn, weight_names=weight_names)

    def snapshot_shared_sources(self) -> None:
        if self.model is not None:
            self.model.shared_slots.snapshot_sources()

    def rebind_shared_parameters(self) -> None:
        if self.model is None:
            return
        self.model.shared_slots.rebind()

    def load_weights(
        self, weights: Iterable[Tuple[str, torch.Tensor]], is_nextn: bool = False
    ):
        if is_nextn:
            raise ValueError(
                "Use GlmLoopForConditionalGenerationNextN for NextN weights"
            )

        def remapped():
            for name, loaded_weight in iter_glm_loop_weights(weights, self.loop_layout):
                yield name, loaded_weight

        result = super().load_weights(remapped(), is_nextn=False)
        self.snapshot_shared_sources()
        return result

    @classmethod
    def get_model_config_for_expert_location(cls, config):
        text_config = getattr(config, "text_config", config)
        return ModelConfigForExpertLocation(
            num_layers=text_config.num_hidden_layers,
            num_logical_experts=text_config.n_routed_experts,
            num_groups=None,
        )


EntryClass = [GlmLoopForConditionalGeneration]
