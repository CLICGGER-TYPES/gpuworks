"""GLM-5.4 LoopLM MTP / NextN draft head for SGLang on Hygon BW1000."""
from __future__ import annotations

from typing import Iterable, Tuple

import torch

from sglang.srt.configs.glm_loop import resolve_glm_loop_layout
from sglang.srt.models.glm5_next import Glm5NextForConditionalGeneration
from sglang.srt.models.glm5_next_nextn import Glm5NextForConditionalGenerationNextN
from sglang.srt.models.glm_loop import iter_glm_loop_nextn_weights
from sglang.srt.models.utils import WeightsMapper


class GlmLoopForConditionalGenerationNextN(Glm5NextForConditionalGenerationNextN):
    fuse_eh_norm = False
    packed_modules_mapping = Glm5NextForConditionalGeneration.packed_modules_mapping

    def __init__(self, config, quant_config=None, prefix: str = "") -> None:
        super().__init__(config, quant_config=quant_config, prefix=prefix)
        self.is_mrope_enabled = "mrope_section" in (
            getattr(self.config, "rope_parameters", None)
            or getattr(self.config, "rope_scaling", None)
            or {}
        )
        attn = self.model.decoder.self_attn
        attn.loop_force_mla = True
        attn.attn_mqa.loop_force_mla = True

    @torch.no_grad()
    def forward(
        self,
        input_ids: torch.Tensor,
        positions: torch.Tensor,
        forward_batch,
        pp_proxy_tensors=None,
    ) -> torch.Tensor:
        if self.is_mrope_enabled and getattr(self.model.decoder.self_attn.rotary_emb, "mrope_section", None) is not None and getattr(forward_batch, "mrope_positions", None) is not None:
            positions = forward_batch.mrope_positions
        return super().forward(input_ids, positions, forward_batch, pp_proxy_tensors)

    @classmethod
    def get_hf_to_sglang_mapper(cls, config) -> WeightsMapper:
        layout = resolve_glm_loop_layout(getattr(config, "text_config", config))
        physical = layout.physical_layers
        draft_rules = {}
        for ckpt_prefix in (
            f"model.language_model.layers.{physical}",
            f"model.layers.{physical}",
        ):
            draft_rules[f"{ckpt_prefix}.eh_proj"] = "model.eh_proj"
            draft_rules[f"{ckpt_prefix}.enorm"] = "model.enorm"
            draft_rules[f"{ckpt_prefix}.hnorm"] = "model.hnorm"
            draft_rules[ckpt_prefix] = "model.decoder"
        return Glm5NextForConditionalGeneration.hf_to_sglang_mapper | WeightsMapper(
            orig_to_new_substr=draft_rules
        )

    def load_weights(self, weights: Iterable[Tuple[str, torch.Tensor]]):
        layout = resolve_glm_loop_layout(getattr(self.config, "text_config", self.config))
        return super().load_weights(iter_glm_loop_nextn_weights(weights, layout))


EntryClass = [GlmLoopForConditionalGenerationNextN]
