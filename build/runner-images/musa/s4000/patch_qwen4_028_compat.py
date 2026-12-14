#!/usr/bin/env python3
"""Backport compatibility shims from vLLM 0.34.0 -> vLLM 0.28.1 for Qwen4Exp / Qwen4Moe."""
from __future__ import annotations

import os
import shutil
import sys

VLLM = sys.argv[1] if len(sys.argv) > 1 else "/usr/local/lib/python3.10/dist-packages/vllm"
SRC_DIR = os.path.dirname(os.path.abspath(__file__))


def append_if_missing(rel_path: str, marker: str, code: str, label: str) -> None:
    p = os.path.join(VLLM, rel_path)
    s = open(p).read()
    if marker in s:
        print(f"SKIP (already applied): {label}")
        return
    with open(p, "a") as fh:
        fh.write("\n" + code + "\n")
    print(f"OK: {label}")


def patch_replace(rel_path: str, old: str, new: str, marker: str, label: str) -> None:
    p = os.path.join(VLLM, rel_path)
    s = open(p).read()
    if marker in s:
        print(f"SKIP (already applied): {label}")
        return
    assert old in s, f"Patch target not found in {p} for {label}"
    open(p, "w").write(s.replace(old, new, 1))
    print(f"OK: {label}")


# 1. get_etp_group in vllm.distributed.parallel_state + vllm.distributed
append_if_missing(
    "distributed/parallel_state.py",
    "def get_etp_group(",
    """def get_etp_group() -> GroupCoordinator:
    \"\"\"Return Engram TP group (defaults to TP group on vLLM 0.28.1).\"\"\"
    return get_tp_group()
""",
    "Add get_etp_group() to parallel_state.py",
)
append_if_missing(
    "distributed/__init__.py",
    "get_etp_group",
    "from .parallel_state import get_etp_group\n",
    "Export get_etp_group from vllm.distributed",
)

# 2. SupportsHCSP + supports_hc_sp in model_executor/models/interfaces.py
append_if_missing(
    "model_executor/models/interfaces.py",
    "class SupportsHCSP",
    """@runtime_checkable
class SupportsHCSP(Protocol):
    supports_hc_sp: ClassVar[Literal[True]] = True


def supports_hc_sp(model: object) -> bool:
    return bool(getattr(model, "supports_hc_sp", False))
""",
    "Add SupportsHCSP to model_executor/models/interfaces.py",
)

# 3. mrope_positions_factor in model_executor/models/qwen3_vl.py
append_if_missing(
    "model_executor/models/qwen3_vl.py",
    "def mrope_positions_factor(",
    """def mrope_positions_factor(vllm_config) -> int:
    spec = getattr(vllm_config, "speculative_config", None)
    model_config = (spec and getattr(spec, "target_model_config", None)) or vllm_config.model_config
    mm_config = getattr(model_config, "multimodal_config", None)
    if mm_config is not None and hasattr(mm_config, "is_multimodal_pruning_enabled") and mm_config.is_multimodal_pruning_enabled():
        return 4
    return 1
""",
    "Add mrope_positions_factor to qwen3_vl.py",
)

# 4. triton_scalar_specialization_rep in jit_warmup_triton_helper.py
append_if_missing(
    "model_executor/warmup/jit_warmup_triton_helper.py",
    "def triton_scalar_specialization_rep(",
    """def triton_scalar_specialization_rep(value: int) -> int:
    if value == 1:
        return 1
    if -(1 << 31) <= value < (1 << 31):
        divisible_rep, generic_rep = 16, 2
    elif -(1 << 63) <= value < (1 << 63):
        divisible_rep, generic_rep = 1 << 31, (1 << 31) + 1
    elif 0 <= value < (1 << 64):
        divisible_rep, generic_rep = 1 << 63, (1 << 63) + 1
    else:
        raise OverflowError(f"Integer {value} is outside Triton's scalar range")
    return divisible_rep if value % 16 == 0 else generic_rep
""",
    "Add triton_scalar_specialization_rep to jit_warmup_triton_helper.py",
)

# 5. MambaStateCopyFuncsByType in mamba_utils.py
append_if_missing(
    "model_executor/layers/mamba/mamba_utils.py",
    "MambaStateCopyFuncsByType =",
    """from typing import Any as _Any
MambaStateCopyFuncsByType = dict[_Any, tuple[_Any, ...]]
""",
    "Add MambaStateCopyFuncsByType alias to mamba_utils.py",
)

# 6. row_stride_ok in cute_dsl/skinny_gemm.py (optional cute_dsl import guard)
sg_p = os.path.join(VLLM, "model_executor/kernels/linear/cute_dsl/skinny_gemm.py")
if os.path.exists(sg_p):
    append_if_missing(
        "model_executor/kernels/linear/cute_dsl/skinny_gemm.py",
        "def row_stride_ok(",
        """def row_stride_ok(*args, **kwargs) -> bool:
    return False
""",
        "Add row_stride_ok stub to cute_dsl/skinny_gemm.py",
    )

# 7. KVCacheLayout + CircularBufferSpec in v1/kv_cache_interface.py + CircularBufferManager in single_type_kv_cache_manager.py
append_if_missing(
    "v1/kv_cache_interface.py",
    "class KVCacheLayout(",
    """from enum import Enum as _Enum


class KVCacheLayout(_Enum):
    BLNHC = "BLNHC"
    BLHNC = "BLHNC"
    LBHNC = "LBHNC"
    LBNHC = "LBNHC"
""",
    "Add KVCacheLayout enum to v1/kv_cache_interface.py",
)
append_if_missing(
    "v1/kv_cache_interface.py",
    "class CircularBufferSpec(",
    """@dataclass(frozen=True, kw_only=True)
class CircularBufferSpec(AttentionSpec):
    @property
    def block_table_token_alignment(self) -> int | None:
        return None

    def max_memory_usage_bytes(self, vllm_config: VllmConfig) -> int:
        del vllm_config
        return self.page_size_bytes

    def max_num_blocks_per_req(self, vllm_config: VllmConfig, max_len: int) -> int:
        del vllm_config, max_len
        return 1

    def is_uniform_with_collection(
        self, kv_cache_specs: dict[str, KVCacheSpec]
    ) -> bool:
        return all(
            isinstance(spec, CircularBufferSpec) for spec in kv_cache_specs.values()
        )

    @property
    def prefix_cacheable(self) -> bool:
        return False

    @property
    def uses_slot_mapping(self) -> bool:
        return False
""",
    "Add CircularBufferSpec to v1/kv_cache_interface.py",
)

patch_replace(
    "v1/core/single_type_kv_cache_manager.py",
    "    ChunkedLocalAttentionSpec,\n",
    "    ChunkedLocalAttentionSpec,\n    CircularBufferSpec,\n",
    "    CircularBufferSpec,\n",
    "Import CircularBufferSpec in single_type_kv_cache_manager.py",
)

patch_replace(
    "v1/core/single_type_kv_cache_manager.py",
    "    KVCacheSpecRegistry.register(\n        ChunkedLocalAttentionSpec,",
    "    KVCacheSpecRegistry.register(\n"
    "        CircularBufferSpec,\n"
    "        CircularBufferManager,\n"
    "        uniform_type_base_spec=CircularBufferSpec,\n"
    "    )\n"
    "    KVCacheSpecRegistry.register(\n        ChunkedLocalAttentionSpec,",
    "CircularBufferManager,",
    "Register CircularBufferSpec -> CircularBufferManager",
)

# Insert CircularBufferManager class definition before get_manager_for_kv_cache_spec or register_default_kv_cache_specs
stm_p = os.path.join(VLLM, "v1/core/single_type_kv_cache_manager.py")
stm_s = open(stm_p).read()
if "class CircularBufferManager(" not in stm_s:
    anchor = "def register_all_kvcache_specs("
    assert anchor in stm_s, "register_all_kvcache_specs not found"
    cb_cls = '''class CircularBufferManager(FullAttentionManager):
    """Claims the ring's single block per request; prefix caching disabled."""

    supports_fine_grained_hash_lookup: ClassVar[bool] = False

    def _claim_ring_block(
        self, request_id: str, record_for_zeroing: bool = True
    ) -> list[KVCacheBlock]:
        req_blocks = self.req_to_blocks[request_id]
        if req_blocks:
            return []
        new_blocks = self.block_pool.get_new_blocks(1)
        req_blocks.extend(new_blocks)
        if getattr(self, "_record_new_block_ids", False) and record_for_zeroing:
            self.new_block_ids.extend(block.block_id for block in new_blocks)
        return new_blocks

    def get_num_blocks_to_allocate(
        self,
        request_id: str,
        num_tokens: int,
        new_computed_blocks: Sequence[KVCacheBlock],
        total_computed_tokens: int,
        num_local_computed_tokens: int,
        num_tokens_main_model: int,
        apply_admission_cap: bool = False,
        prefill_end: int = 0,
    ) -> int:
        return 0 if self.req_to_blocks.get(request_id) else 1

    def allocate_new_blocks(
        self, request_id: str, num_tokens: int, num_tokens_main_model: int
    ) -> list[KVCacheBlock]:
        return self._claim_ring_block(request_id)

    def allocate_external_computed_blocks(
        self,
        request_id: str,
        num_local_computed_tokens: int,
        num_external_computed_tokens: int,
        record_for_zeroing: bool = True,
    ) -> None:
        self._claim_ring_block(request_id, record_for_zeroing)

    @classmethod
    def find_longest_cache_hit(
        cls,
        block_hashes,
        max_length: int,
        kv_cache_group_ids: list[int],
        block_pool: BlockPool,
        kv_cache_spec: KVCacheSpec,
        *args,
        **kwargs,
    ):
        return tuple([] for _ in kv_cache_group_ids), 0

    def cache_blocks(self, *args, **kwargs) -> None:
        return


'''
    open(stm_p, "w").write(stm_s.replace(anchor, cb_cls + anchor, 1))
    print("OK: Add CircularBufferManager to single_type_kv_cache_manager.py")

# 8. Copy vLLM 0.34.0 short_conv_attn.py & mamba/checkpoint.py + checkpoint helpers
append_if_missing(
    "v1/kv_cache_interface.py",
    "def get_mamba_prefill_checkpoint_position(",
    """def get_mamba_prefill_checkpoint_position(
    num_tokens: int,
    hash_block_size: int,
    drop_eagle_block: bool,
    num_hash_lookahead_tokens: int = 0,
) -> int:
    proof_limit = (
        num_tokens
        if drop_eagle_block
        else num_tokens - max(1, num_hash_lookahead_tokens)
    )
    checkpoint_position = proof_limit // hash_block_size * hash_block_size
    if drop_eagle_block:
        checkpoint_position -= hash_block_size
    return max(checkpoint_position, 0)


def is_mamba_prefill_checkpoint_valid(
    query_start: int,
    query_end: int,
    checkpoint_position: int,
    hash_block_size: int,
    mamba_block_size: int,
    checkpoint_alignment: int | None,
) -> bool:
    if checkpoint_alignment is None:
        return False
    assert checkpoint_alignment > 0
    initial_state_col = (query_start - 1) // mamba_block_size
    checkpoint_col = cdiv(query_end, mamba_block_size) - 2
    return (
        query_start % hash_block_size == 0
        and checkpoint_col > initial_state_col
        and query_start + hash_block_size <= checkpoint_position
        and query_start < checkpoint_position < query_end
        and (checkpoint_position - query_start) % checkpoint_alignment == 0
    )
""",
    "Add mamba prefill checkpoint helpers to kv_cache_interface.py",
)

sc_src = os.path.join(SRC_DIR, "qwen4_backport/short_conv_attn.py")
sc_dst = os.path.join(VLLM, "v1/attention/backends/short_conv_attn.py")
if os.path.exists(sc_src):
    shutil.copy2(sc_src, sc_dst)
    print(f"OK: Installed {sc_src} -> {sc_dst}")

mc_src = os.path.join(SRC_DIR, "qwen4_backport/mamba_checkpoint.py")
mc_dst = os.path.join(VLLM, "model_executor/layers/mamba/checkpoint.py")
if os.path.exists(mc_src):
    shutil.copy2(mc_src, mc_dst)
    print(f"OK: Installed {mc_src} -> {mc_dst}")

# 9. Register "qwen4" reasoning & tool parser aliases (same XML/<think> contract as qwen3/qwen3_coder)
patch_replace(
    "reasoning/__init__.py",
    '    "qwen3": (\n'
    '        "qwen3_engine_reasoning_parser",\n'
    '        "Qwen3ParserReasoningAdapter",\n'
    '    ),\n',
    '    "qwen3": (\n'
    '        "qwen3_engine_reasoning_parser",\n'
    '        "Qwen3ParserReasoningAdapter",\n'
    '    ),\n'
    '    "qwen4": (\n'
    '        "qwen3_engine_reasoning_parser",\n'
    '        "Qwen3ParserReasoningAdapter",\n'
    '    ),\n',
    '"qwen4":',
    "Register qwen4 reasoning parser alias in reasoning/__init__.py",
)

patch_replace(
    "tool_parsers/__init__.py",
    '    "qwen3_coder": (\n'
    '        "qwen3_engine_tool_parser",\n'
    '        "Qwen3EngineToolParser",\n'
    '    ),\n',
    '    "qwen3_coder": (\n'
    '        "qwen3_engine_tool_parser",\n'
    '        "Qwen3EngineToolParser",\n'
    '    ),\n'
    '    "qwen4": (\n'
    '        "qwen3_engine_tool_parser",\n'
    '        "Qwen3EngineToolParser",\n'
    '    ),\n',
    '"qwen4":',
    "Register qwen4 tool parser alias in tool_parsers/__init__.py",
)

# 10. Wire Qwen4Exp PLE n-gram context & query_start_loc into GPUModelRunner (vLLM 0.28.1 V1 runner)
patch_replace(
    "v1/worker/gpu_model_runner.py",
    """    def _init_model_kwargs(self):
        model_kwargs = dict[str, Any]()

        if not self.is_pooling_model:
            return model_kwargs""",
    """    def _prepare_ple_model_kwargs(
        self,
        dummy_num_reqs: int | None = None,
        dummy_num_tokens: int | None = None,
    ) -> dict[str, Any]:
        hf_text_cfg = getattr(self.model_config, "hf_text_config", None)
        if not getattr(hf_text_cfg, "ple_layer_ids", None):
            return {}
        ctx_len = int(getattr(hf_text_cfg, "ngram_size", 3)) - 1
        eos_id = int(getattr(hf_text_cfg, "eos_token_id", 0))
        if not hasattr(self, "_ple_ngram_context_gpu"):
            self._ple_ngram_context_cpu = torch.full(
                (self.max_num_reqs, ctx_len),
                eos_id,
                dtype=torch.int32,
                pin_memory=PIN_MEMORY,
            )
            self._ple_ngram_context_gpu = torch.full(
                (self.max_num_reqs, ctx_len),
                eos_id,
                dtype=torch.int32,
                device=self.device,
            )
            self._ple_query_start_loc_gpu = torch.zeros(
                self.max_num_reqs + 1,
                dtype=torch.int32,
                device=self.device,
            )
        qsl = self._ple_query_start_loc_gpu
        if dummy_num_reqs is not None and dummy_num_tokens is not None:
            nreq = max(1, min(int(dummy_num_reqs), self.max_num_reqs))
            ntok = int(dummy_num_tokens)
            qsl[0] = 0
            per_req, extra = divmod(ntok, nreq)
            lens = torch.full((nreq,), per_req, dtype=qsl.dtype, device=qsl.device)
            if extra > 0:
                lens[-extra:] += 1
            torch.cumsum(lens, dim=0, out=qsl[1 : nreq + 1])
            qsl[nreq + 1 :].fill_(ntok)
            self._ple_ngram_context_gpu.fill_(eos_id)
        else:
            qsl.copy_(self.query_start_loc.gpu[: self.max_num_reqs + 1])
            num_reqs = self.input_batch.num_reqs
            ctx_np = self._ple_ngram_context_cpu.numpy()
            ctx_np.fill(eos_id)
            if num_reqs > 0:
                tok_ids = self.input_batch.token_ids_cpu
                comp = self.input_batch.num_computed_tokens_cpu
                for i in range(num_reqs):
                    end = int(comp[i])
                    for j in range(ctx_len):
                        pos = end - ctx_len + j
                        if pos >= 0:
                            ctx_np[i, j] = int(tok_ids[i, pos])
            self._ple_ngram_context_gpu.copy_(
                self._ple_ngram_context_cpu, non_blocking=True
            )
        return {
            "query_start_loc": qsl,
            "ngram_context": self._ple_ngram_context_gpu,
        }

    def _init_model_kwargs(
        self,
        dummy_num_reqs: int | None = None,
        dummy_num_tokens: int | None = None,
    ):
        model_kwargs = self._prepare_ple_model_kwargs(
            dummy_num_reqs=dummy_num_reqs,
            dummy_num_tokens=dummy_num_tokens,
        )

        if not self.is_pooling_model:
            return model_kwargs""",
    "def _prepare_ple_model_kwargs(",
    "Add Qwen4Exp PLE n-gram context preparation to GPUModelRunner._init_model_kwargs",
)

patch_replace(
    "v1/worker/gpu_model_runner.py",
    """            # Make sure padding doesn't exceed max_num_tokens
            assert num_tokens_padded <= self.max_num_tokens
            model_kwargs = self._init_model_kwargs()
            if self.supports_mm_inputs and not self.model_config.is_encoder_decoder:
                input_ids, inputs_embeds = self._prepare_mm_inputs(num_tokens_padded)

                model_kwargs = {
                    **model_kwargs,
                    **self._dummy_mm_kwargs(num_reqs),
                }
            elif self.enable_prompt_embeds:
                input_ids = None
                inputs_embeds = self.inputs_embeds.gpu[:num_tokens_padded]
                model_kwargs = self._init_model_kwargs()""",
    """            # Make sure padding doesn't exceed max_num_tokens
            assert num_tokens_padded <= self.max_num_tokens
            model_kwargs = self._init_model_kwargs(
                dummy_num_reqs=num_reqs, dummy_num_tokens=num_tokens_padded
            )
            if self.supports_mm_inputs and not self.model_config.is_encoder_decoder:
                input_ids, inputs_embeds = self._prepare_mm_inputs(num_tokens_padded)

                model_kwargs = {
                    **model_kwargs,
                    **self._dummy_mm_kwargs(num_reqs),
                }
            elif self.enable_prompt_embeds:
                input_ids = None
                inputs_embeds = self.inputs_embeds.gpu[:num_tokens_padded]
                model_kwargs = self._init_model_kwargs(
                    dummy_num_reqs=num_reqs, dummy_num_tokens=num_tokens_padded
                )""",
    "dummy_num_reqs=num_reqs, dummy_num_tokens=num_tokens_padded",
    "Pass dummy_num_reqs/dummy_num_tokens to _init_model_kwargs in _dummy_run",
)

# 11. Pad CircularBufferSpec and compressed MLAAttentionSpec (compress_ratio > 1)
# in unify_kv_cache_spec_page_size instead of multiplying their block_size.
patch_replace(
    "v1/core/kv_cache_utils.py",
    """        elif isinstance(layer_spec, MambaSpec):
            # MambaSpec's page size is determined by its state shapes and does
            # not scale with block_size, so pad the page instead. This is the
            # same padding mechanism the platform uses to align Mamba pages
            # with the main model's attention page size; it is needed here
            # when another layer (e.g. from a draft model) has a larger page
            # than the already-aligned Mamba page.
            new_spec: KVCacheSpec = replace(layer_spec, page_size_padded=max_page_size)
            assert new_spec.page_size_bytes == max_page_size
            new_kv_cache_spec[layer_name] = new_spec""",
    """        elif (
            isinstance(layer_spec, MambaSpec)
            or type(layer_spec).__name__ == "CircularBufferSpec"
            or (
                isinstance(layer_spec, MLAAttentionSpec)
                and getattr(layer_spec, "compress_ratio", 1) > 1
                and getattr(layer_spec, "indexes_kv_by_block_stride", False)
            )
        ):
            # MambaSpec, CircularBufferSpec, and stride-indexed compressed QSA
            # MLA caches keep their fixed block_size and pad each physical page.
            new_spec: KVCacheSpec = replace(layer_spec, page_size_padded=max_page_size)
            assert new_spec.page_size_bytes == max_page_size
            new_kv_cache_spec[layer_name] = new_spec""",
    'type(layer_spec).__name__ == "CircularBufferSpec"',
    "Pad CircularBufferSpec and compressed QSA MLAAttentionSpec in unify_kv_cache_spec_page_size",
)

# 12. Allow multiple attention/side-cache layers sharing the same layer index on MUSA (same as CudaPlatform)
patch_replace(
    "platforms/musa.py",
    '    device_name: str = "musa"\n',
    '    device_name: str = "musa"\n\n'
    '    @classmethod\n'
    '    def check_runner_kv_caches_multi_layer(cls) -> None:\n'
    '        pass\n',
    "def check_runner_kv_caches_multi_layer(",
    "Enable check_runner_kv_caches_multi_layer on MusaPlatformBase",
)

print("QWEN4_028_COMPAT_DONE")
