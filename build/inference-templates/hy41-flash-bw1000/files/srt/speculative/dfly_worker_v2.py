"""DFly2 speculative decoding worker for Hy4-Flash on SGLang 0.5.23 (HCU/ROCm).

Hy4-Flash runs its 5-layer DFly2 drafter inside the target forward CUDA graph
(via ``HYV4FlashForConditionalGeneration.forward -> self.dfly.draft_into_verify``),
so one single target verify forward both drafts K-1 candidate tokens and verifies
the K-token block with zero separate draft CUDA graph.
"""

from __future__ import annotations

import logging
from typing import Optional

import torch

from sglang.kernels.ops.speculative.cache_locs import assign_extend_cache_locs_func
from sglang.kernels.ops.speculative.dflash import (
    compute_dflash_correct_drafts_and_bonus,
)
from sglang.srt.layers.attention.dsa_backend import DeepseekSparseAttnBackend
from sglang.srt.layers.dp_attention import get_dp_tp_group
from sglang.srt.managers.schedule_batch import ScheduleBatch
from sglang.srt.managers.scheduler import GenerationBatchResult
from sglang.srt.managers.tp_worker import TpModelWorker
from sglang.srt.model_executor.forward_batch_info import (
    CaptureHiddenMode,
    ForwardBatch,
    ForwardMode,
)
from sglang.srt.runtime_context import get_parallel, get_spec
from sglang.srt.server_args import ServerArgs
from sglang.srt.speculative.base_spec_worker import BaseSpecWorker
from sglang.srt.speculative.dflash_info import DFlashVerifyInput
from sglang.srt.speculative.dflash_info_v2 import DFlashDraftInputV2
from sglang.srt.speculative.dflash_utils import (
    compute_dflash_sampling_correct_drafts_and_bonus,
    is_dflash_sampling_verify_available,
)
from sglang.srt.speculative.dfly_utils import (
    DFlyRequestState,
    dfly_source_rows,
)
from sglang.srt.speculative.draft_worker_common import make_draft_input_v2
from sglang.srt.speculative.spec_tp_sync import SpecTpSync, SpecTpSyncSite

logger = logging.getLogger(__name__)


def _block_accept_tokens(candidates, num_correct_drafts, bonus_tokens):
    accept_tokens = torch.empty_like(candidates, dtype=torch.int64)
    accept_tokens[:, :-1].copy_(candidates[:, 1:])
    accept_tokens[:, -1].fill_(0)
    accept_tokens.scatter_(
        1, num_correct_drafts.to(torch.int64)[:, None], bonus_tokens[:, None]
    )
    return accept_tokens, num_correct_drafts.to(torch.int32) + 1


class DFlyWorkerV2(BaseSpecWorker):
    """Hy4-Flash DFly2 speculative worker for SGLang 0.5.23."""

    def __init__(
        self,
        server_args: ServerArgs,
        gpu_id: int,
        nccl_port: int,
        target_worker: TpModelWorker,
    ):
        super().__init__()
        self.server_args = server_args
        self.gpu_id = gpu_id
        self._target_worker = target_worker
        self._draft_worker = None
        self.model_runner = target_worker.model_runner
        self.device = torch.device(self.model_runner.device)
        self._init_draft(gpu_id, nccl_port)
        self._tp_sync = SpecTpSync(get_dp_tp_group())

    def _init_draft(self, gpu_id: int, nccl_port: int) -> None:
        self.dfly = self.model_runner.model.dfly
        if self.dfly is None:
            raise ValueError(
                "DFLY requires a Hy4-Flash model loaded with embedded DFly layers"
            )
        self.dfly_config = self.dfly.dfly_config
        self.block_size = self.dfly_config.verify_block_size
        self._block_offsets = torch.arange(
            self.block_size, dtype=torch.int64, device=self.device
        )
        pool = getattr(self.model_runner, "req_to_token_pool", None)
        pool_size = pool.size if pool is not None else 0
        max_bs = max(
            pool_size,
            getattr(self.server_args, "max_running_requests", None) or 64,
            64,
        )
        self._max_rows = max_bs * self.block_size
        self._topk_capture = self._attach_topk_capture()
        self.state: Optional[DFlyRequestState] = None

    def alloc_memory_pool(self, *args, **kwargs):
        if hasattr(super(), "alloc_memory_pool"):
            super().alloc_memory_pool(*args, **kwargs)
        self._ensure_state(req_to_token_pool=kwargs.get("req_to_token_pool"))

    def _attach_topk_capture(self) -> torch.Tensor:
        config = self.dfly_config
        capture = torch.full(
            (config.num_layers, self._max_rows, config.target_index_topk),
            -1,
            dtype=torch.int32,
            device=self.device,
        )
        model = self.model_runner.model.model
        for i, layer_id in enumerate(config.target_index_layers):
            indexer = model.layers[layer_id].self_attn.indexer
            indexer.dfly_topk_capture = capture[i]
        hasher = model.engram_hasher
        if hasher is not None:
            hasher.verify_recent = torch.zeros(
                (self._max_rows, hasher.max_ngram_size - 1),
                dtype=torch.int64,
                device=self.device,
            )
        return capture

    def _ensure_state(self, req_to_token_pool=None) -> None:
        if self.state is not None:
            return
        if req_to_token_pool is None:
            req_to_token_pool = self.model_runner.req_to_token_pool
        if req_to_token_pool is None:
            return
        pool_size = req_to_token_pool.req_to_token.shape[0]
        if pool_size * self.block_size > self._max_rows:
            self._max_rows = pool_size * self.block_size
            self._topk_capture = self._attach_topk_capture()
        config = self.dfly_config
        self.state = DFlyRequestState(
            pool_size=pool_size,
            hidden_size=self.model_runner.model_config.hidden_size,
            num_layers=config.num_layers,
            target_topk=config.target_index_topk,
            dtype=self.model_runner.dtype,
            device=self.device,
        )
        self.dfly.bind_buffers(
            state=self.state,
            draft_rows=torch.full(
                (config.num_layers, self._max_rows, config.draft_index_topk),
                -1,
                dtype=torch.int32,
                device=self.device,
            ),
            draft_counts=torch.zeros(
                self._max_rows, dtype=torch.int32, device=self.device
            ),
            candidates_out=torch.zeros(
                self._max_rows, dtype=torch.int64, device=self.device
            ),
        )

    def init_attention_backends(self):
        if not isinstance(self.model_runner.attn_backend, DeepseekSparseAttnBackend):
            raise ValueError("DFLY requires the DSA attention backend")
        self._ensure_state()

    def init_cuda_graphs(self):
        self._ensure_state()
        self.target_worker.init_cuda_graphs()

    def forward_batch_generation(
        self,
        batch: ScheduleBatch,
        on_publish=None,
        grammar_barrier=None,
        pp_proxy_tensors=None,
    ) -> GenerationBatchResult:
        self._ensure_state()
        if batch.forward_mode.is_extend() or batch.is_extend_in_batch:
            return self._forward_prefill(batch, on_publish)
        if batch.forward_mode.is_idle():
            return self._forward_idle(on_publish)
        return self._forward_decode(batch, on_publish)

    def _forward_prefill(self, batch: ScheduleBatch, on_publish):
        result = self.target_worker.forward_batch_generation(
            batch, capture_hidden_mode=CaptureHiddenMode.LAST
        )
        result.new_seq_lens = batch.seq_lens
        if on_publish is not None:
            on_publish(result.new_seq_lens)
        if batch.forward_mode.is_idle():
            result.next_draft_input = DFlashDraftInputV2.create_idle_input(
                device=self.device
            )
            return result
        logits_output = result.logits_output
        bs = batch.batch_size()
        self.state.write(
            req_pool_indices=batch.req_pool_indices,
            hidden=logits_output.hidden_states[:bs],
            topk=self._topk_capture[:, :bs],
        )
        logits_output.hidden_states = None
        result.next_draft_input = make_draft_input_v2(
            bonus_tokens=result.next_token_ids, new_seq_lens=batch.seq_lens
        )
        return result

    def _forward_idle(self, on_publish):
        next_draft_input = make_draft_input_v2(
            bonus_tokens=torch.empty((0,), dtype=torch.int64, device=self.device),
            new_seq_lens=torch.empty((0,), dtype=torch.int64, device=self.device),
        )
        if on_publish is not None:
            on_publish(next_draft_input.new_seq_lens)
        return GenerationBatchResult(
            logits_output=None,
            next_token_ids=torch.empty((0,), dtype=torch.int64, device=self.device),
            accept_lens=torch.empty((0,), dtype=torch.int32, device=self.device),
            next_draft_input=next_draft_input,
            speculative_num_draft_tokens=self.block_size,
            new_seq_lens=next_draft_input.new_seq_lens,
        )

    def _allocate_verify_slots(self, batch: ScheduleBatch):
        return assign_extend_cache_locs_func(
            req_pool_indices=batch.req_pool_indices,
            req_to_token=self.model_runner.req_to_token_pool.req_to_token,
            start_offset=batch.seq_lens,
            end_offset=batch.seq_lens + self.block_size,
            batch_size=len(batch.seq_lens),
            draft_token_num=self.block_size,
            device=self.device,
        )

    def _prepare_verify(
        self, batch: ScheduleBatch, draft_input: DFlashDraftInputV2
    ) -> ForwardBatch:
        bs = len(batch.seq_lens)
        width = self.block_size
        block_ids = torch.full(
            (bs, width),
            self.dfly_config.mask_token_id,
            dtype=torch.int64,
            device=self.device,
        )
        block_ids[:, 0] = draft_input.bonus_tokens
        positions = batch.seq_lens.to(torch.int64)[:, None] + self._block_offsets
        verify_slots = self._allocate_verify_slots(batch)
        verify_slots_flat = verify_slots.flatten()
        batch.out_cache_loc = verify_slots_flat
        kv_loc_plan = self.target_worker.model_runner.kv_index_translator.plan(
            req_pool_indices=batch.req_pool_indices,
            seq_lens=batch.seq_lens,
            seq_lens_cpu=(
                batch.seq_lens_cpu
                if batch.seq_lens_cpu is not None
                else getattr(draft_input, "nxt_kv_lens_cpu", None)
            ),
            write_virtual=verify_slots_flat,
            read_extent=width,
        )
        verify_input = DFlashVerifyInput(
            draft_token=block_ids.flatten(),
            positions=positions.flatten(),
            draft_token_num=width,
            custom_mask=None,
            capture_hidden_mode=CaptureHiddenMode.FULL,
            kv_loc_plan=kv_loc_plan,
        )
        seq_lens_cpu, seq_lens_sum = batch.seq_lens_cpu, batch.seq_lens_sum
        try:
            if seq_lens_cpu is not None:
                batch.seq_lens_cpu = seq_lens_cpu + width
                batch.seq_lens_sum = int(batch.seq_lens_cpu.sum())
            elif getattr(draft_input, "nxt_kv_lens_cpu", None) is not None:
                batch.seq_lens_cpu = draft_input.nxt_kv_lens_cpu
                batch.seq_lens_sum = int(draft_input.nxt_kv_lens_sum)
            verify_fb, _ = verify_input.prepare_for_verify(
                batch,
                self.target_worker,
                defer_metadata_init=get_parallel().attn_dp_enabled,
            )
            return verify_fb
        finally:
            batch.seq_lens_cpu, batch.seq_lens_sum = seq_lens_cpu, seq_lens_sum

    def _forward_decode(self, batch: ScheduleBatch, on_publish):
        draft_input = batch.spec_info
        if not isinstance(draft_input, DFlashDraftInputV2):
            raise RuntimeError(
                "DFLY expects DFlashDraftInputV2 on the running batch"
            )
        prefix_lens = batch.seq_lens
        batch.seq_lens.record_stream(torch.cuda.current_stream())
        bs = len(batch.seq_lens)
        width = self.block_size
        candidates = self.dfly.candidates_out[: bs * width].view(bs, width)

        verify_fb = self._prepare_verify(batch, draft_input)
        target_out = self.target_worker.forward_batch_generation(
            batch=None,
            forward_batch=verify_fb,
            is_verify=True,
            skip_attn_backend_init=(
                None if get_parallel().attn_dp_enabled else True
            ),
        )
        logits_output = target_out.logits_output
        logits = logits_output.next_token_logits
        sampling_info = batch.sampling_info

        if (
            sampling_info is not None
            and not sampling_info.is_all_greedy
            and is_dflash_sampling_verify_available()
        ):
            num_correct_drafts, bonus_tokens = (
                compute_dflash_sampling_correct_drafts_and_bonus(
                    candidates=candidates,
                    next_token_logits=logits,
                    sampling_info=sampling_info,
                    max_top_k=getattr(draft_input, "max_top_k", None),
                    uniform_top_k_value=getattr(draft_input, "uniform_top_k_value", None),
                )
            )
            self._tp_sync.sync(SpecTpSyncSite.DFLASH_ACCEPT_SAMPLE, num_correct_drafts)
            self._tp_sync.sync(SpecTpSyncSite.DFLASH_ACCEPT_SAMPLE, bonus_tokens)
        else:
            target_predict = torch.argmax(logits, dim=-1).view(candidates.shape)
            target_predict = self._tp_sync.sync(
                SpecTpSyncSite.DFLASH_ACCEPT_GREEDY, target_predict
            )
            num_correct_drafts, bonus_tokens = compute_dflash_correct_drafts_and_bonus(
                candidates=candidates, target_predict=target_predict
            )

        accept_tokens, accept_lens = _block_accept_tokens(
            candidates, num_correct_drafts, bonus_tokens
        )
        new_seq_lens = prefix_lens + accept_lens.to(prefix_lens.dtype)
        if on_publish is not None:
            on_publish(new_seq_lens)

        source_rows = dfly_source_rows(
            query_width=self.block_size, commit_lens=accept_lens
        )
        self.state.write(
            req_pool_indices=batch.req_pool_indices,
            hidden=logits_output.hidden_states[source_rows],
            topk=self._topk_capture[:, source_rows],
        )
        hasher = self.model_runner.model.model.engram_hasher
        if hasher is not None:
            hasher.commit_verify(batch.req_pool_indices, source_rows)

        logits_output.hidden_states = None
        return GenerationBatchResult(
            logits_output=logits_output,
            next_token_ids=accept_tokens.reshape(-1),
            accept_lens=accept_lens,
            can_run_cuda_graph=target_out.can_run_cuda_graph,
            next_draft_input=make_draft_input_v2(
                bonus_tokens=bonus_tokens, new_seq_lens=new_seq_lens
            ),
            speculative_num_draft_tokens=self.block_size,
            new_seq_lens=new_seq_lens,
            routed_experts_output=target_out.routed_experts_output,
            indexer_topk_output=target_out.indexer_topk_output,
        )
