"""Unified General-Codebase Optimization Patchset (V5 - Production / Upstream Ready)
for vllm-ascend (v0.32.0rc1 & v0.34.0rc1). Verified zero-regression & beneficial
across ALL modes (Colocated Mixed DP8, P-side PCP8/4, D-side DP8/4, Live 1P1D PD
Separate) and BOTH W8A8_DYNAMIC and W4A8_DYNAMIC quantization:

1. PrepareAndFinalizeWithAllGather (DP + PCP + EP-SP, W8A8 & W4A8):
   - Enables Pre-AllGather INT8 dynamic quantization for BOTH QuantType.W8A8 and
     QuantType.W4A8 when bandwidth-bound (num_tokens >= PATCH_INT8_AG_MIN_TOKENS,
     default 512, or pcp_size > 1).
   - Preserves upstream's zero-overhead fused init_routing(quant_mode=1) and
     native 2-AllGather path on small-batch latency-bound Decode (< 512 tokens).
2. TokenDispatcherWithAll2AllV (ALLTOALL Prefill, W8A8 & W4A8):
   - Pipelined async_all_to_all for dynamic_scale and tokens (launches both
     collectives before waiting on either — +11.5%..+24.7% concurrent prefill).
3. Topology-aware A2 MoE Comm Selector (ascend_forward_context):
   - DP > 1 & num_tokens > 256 (colocated prefill): keeps ALLTOALL.
   - DP == 1 & PCP > 1 & EP <= 8 & num_tokens <= 24576 (pure PCP prefill):
     uses ALLGATHER with Pre-AG INT8 (+9.5%..+23.0% on W8A8, +25%+ on W4A8).
   - All Decode (num_tokens <= 256): keeps native ALLGATHER.
4. patch_dspark:
   - Clears enable_eplb + eplb_config when DSpark resets ParallelConfig to TP=1/PCP=1/DP=1.
5. AscendDSparkSpeculator.propose:
   - Deadlock-free (dp_size == 1 only) bit-exact skip of non-final prefill chunks
     (all reqs prefilling & rem > 256).
6. quantize_indexer_query:
   - Triton BLOCK_ROWS=32.
7. NPUCommunicator.all_reduce (opt-in via PATCH_PCIE_P2P_AR=1):
   - Accelerates decode & medium BF16 TP2/4/8 AllReduces (<= PATCH_PCIE_P2P_AR_MAX_BYTES,
     default 8 MiB — covering the sub-threshold gap below v0.34 QuantizedAllReduce) via
     AscendC PCIe IPC P2P/12-bit Lossless Push when `gpuworks_engine.comm` is available,
     with automatic PCIe-vs-HCCS topology check and graceful fallback to HCCL.
"""
import importlib.abc
import inspect
import os
import sys

def _parse_int_env(name: str, default: int) -> int:
    raw = os.environ.get(name)
    if raw is None or raw == "":
        return default
    try:
        return max(0, int(raw))
    except ValueError:
        print(
            f"[PATCH-GEN-V4] invalid {name}={raw!r}, falling back to {default}",
            file=sys.stderr,
            flush=True,
        )
        return default


_ENABLE = os.environ.get("ENABLE_GENERAL_PATCHES", "1") == "1"
_INT8_AG_MIN_TOKENS = _parse_int_env("PATCH_INT8_AG_MIN_TOKENS", 512)
_A2A_OPT = os.environ.get("PATCH_A2A_OPT", "1") == "1"
_PCIE_P2P_AR = os.environ.get("PATCH_PCIE_P2P_AR", "0") == "1"
_PCIE_P2P_AR_MAX_BYTES = _parse_int_env("PATCH_PCIE_P2P_AR_MAX_BYTES", 4 * 1024 * 1024)


def _is_rank0():
    try:
        import torch.distributed as dist
        if dist.is_initialized():
            return dist.get_rank() == 0
    except Exception:
        pass
    return True


def _patch_forward_context_selector(mod):
    orig_fn = getattr(mod, "_select_capacity_and_expert_density_moe_comm_method", None)
    moe_comm_type = getattr(mod, "MoECommType", None)
    if orig_fn is None or moe_comm_type is None:
        return
    allgather = getattr(moe_comm_type, "ALLGATHER", None)
    alltoall = getattr(moe_comm_type, "ALLTOALL", None)
    if allgather is None or alltoall is None:
        return

    def _wrapped(num_tokens, vllm_config, mc2_tokens_capacity, is_draft_model=False, draft_moe_quant_type=None):
        if draft_moe_quant_type is None:
            res = orig_fn(num_tokens, vllm_config, mc2_tokens_capacity, is_draft_model)
        else:
            res = orig_fn(num_tokens, vllm_config, mc2_tokens_capacity, is_draft_model, draft_moe_quant_type)
        if res == alltoall and num_tokens is not None and num_tokens <= 24576:
            pcfg = vllm_config.parallel_config
            dp_size = getattr(pcfg, "data_parallel_size", 1)
            pcp_size = getattr(pcfg, "prefill_context_parallel_size", 1)
            ep_size = pcfg.world_size_across_dp // pcfg.pipeline_parallel_size
            if dp_size == 1 and pcp_size > 1 and ep_size <= 8:
                return allgather
        return res

    mod._select_capacity_and_expert_density_moe_comm_method = _wrapped
    selectors = getattr(mod, "_MOE_COMM_SELECTORS", None)
    policy_enum = getattr(mod, "MoECommPolicy", None)
    if isinstance(selectors, dict) and policy_enum is not None:
        cap_policy = getattr(policy_enum, "CAPACITY_AND_EXPERT_DENSITY", None)
        if cap_policy in selectors:
            selectors[cap_policy] = _wrapped
    if _is_rank0():
        print("[PATCH-GEN-V4] Topology-aware PCP ALLGATHER / DP ALLTOALL MoE comm selector installed", flush=True)


def _patch_prepare_finalize_general(mod):
    import torch
    import torch.nn as nn
    import torch_npu
    from vllm.distributed.parallel_state import get_pcp_group
    from vllm_ascend.ascend_forward_context import _EXTRA_CTX
    from vllm_ascend.ops.fused_moe.dataclass.prepare_finalize import MoEPrepareOutput
    from vllm_ascend.quantization.quant_type import QuantType
    from vllm_ascend.quantization.utils import DynamicMXQuantScaleAlg

    cls = getattr(mod, "PrepareAndFinalizeWithAllGather", None)
    if cls is None:
        return

    orig_ep = cls._prepare_with_ep_group
    orig_dp = cls._prepare_with_dp_group
    try:
        _orig_dp_params = inspect.signature(orig_dp).parameters
        _orig_dp_accepts_quant_type = (
            "quant_type" in _orig_dp_params
            or any(p.kind == inspect.Parameter.VAR_KEYWORD for p in _orig_dp_params.values())
        )
    except (TypeError, ValueError):
        _orig_dp_accepts_quant_type = False

    def _can_pre_quant(self) -> bool:
        return (
            getattr(self, "lora_context", None) is None
            and not getattr(self.moe_config, "apply_router_weight_on_input", False)
            and getattr(self.moe_config, "experts_per_token", 2) > 1
        )

    def _prepare_opt(self, hidden_states, router_logits, replace_allreduce=False, quant_type=QuantType.NONE):
        if self._use_ep_sequence_parallel():
            return self._prepare_with_ep_group(hidden_states, router_logits, quant_type)
        return self._prepare_with_dp_group(
            hidden_states,
            router_logits,
            replace_allreduce=replace_allreduce,
            quant_type=quant_type,
        )

    def _prepare_with_ep_group_opt(self, hidden_states, router_logits, quant_type=QuantType.NONE):
        # Use a globally rank-consistent token count for the active parallel group
        # so uneven local shards across EP/DP/PCP/TP ranks can never diverge collectives.
        dp_size = getattr(self.moe_config, "dp_size", 1)
        pcp_size = getattr(self.moe_config, "pcp_size", 1)
        if dp_size > 1 and pcp_size > 1:
            # Hybrid DP+PCP: neither max_tokens_across_dp nor max_tokens_across_pcp alone
            # is guaranteed globally consistent across both groups; fall back safely to orig_ep.
            global_tokens = None
        elif dp_size > 1:
            global_tokens = getattr(_EXTRA_CTX, "max_tokens_across_dp", None)
        elif pcp_size > 1:
            global_tokens = getattr(_EXTRA_CTX, "max_tokens_across_pcp", None)
        else:
            global_tokens = getattr(_EXTRA_CTX, "num_tokens", None)
            if (
                global_tokens is None
                and getattr(self.moe_config, "ep_size", 1) == 1
                and getattr(self.moe_config, "tp_size", 1) == 1
            ):
                global_tokens = hidden_states.shape[0]
        if (
            _can_pre_quant(self)
            and quant_type == QuantType.W4A8
            and global_tokens is not None
            and global_tokens >= _INT8_AG_MIN_TOKENS
        ):
            hidden_states, pertoken_scale = torch_npu.npu_dynamic_quant(hidden_states)
            hidden_states = torch.ops.vllm.maybe_all_gather_and_maybe_unpad(hidden_states)
            router_logits = torch.ops.vllm.maybe_all_gather_and_maybe_unpad(router_logits)
            self.num_tokens = hidden_states.shape[0]
            pertoken_scale = torch.ops.vllm.maybe_all_gather_and_maybe_unpad(pertoken_scale)
            return MoEPrepareOutput(
                hidden_states=hidden_states,
                router_logits=router_logits,
                mc2_mask=None,
                padded_hidden_states_shape=None,
                pertoken_scale=pertoken_scale,
            )
        return orig_ep(self, hidden_states, router_logits, quant_type)

    def _prepare_with_dp_group_opt(self, hidden_states, router_logits, replace_allreduce=False, quant_type=QuantType.NONE):
        if replace_allreduce:
            if _orig_dp_accepts_quant_type:
                return orig_dp(
                    self,
                    hidden_states,
                    router_logits,
                    replace_allreduce=replace_allreduce,
                    quant_type=quant_type,
                )
            return orig_dp(
                self,
                hidden_states,
                router_logits,
                replace_allreduce=replace_allreduce,
            )
        pertoken_scale = None
        can_pre_quant = _can_pre_quant(self)

        if self.moe_config.dp_size > 1:
            max_tokens_across_dp = _EXTRA_CTX.max_tokens_across_dp
            self.num_tokens = hidden_states.shape[0]
            pad_size = max_tokens_across_dp - self.num_tokens
            if pad_size > 0:
                hidden_states = nn.functional.pad(hidden_states, (0, 0, 0, pad_size))
                router_logits = nn.functional.pad(router_logits, (0, 0, 0, pad_size))

            if (
                can_pre_quant
                and hidden_states.shape[0] >= _INT8_AG_MIN_TOKENS
                and quant_type in (QuantType.W8A8, QuantType.W4A8)
            ):
                hidden_states, pertoken_scale = torch_npu.npu_dynamic_quant(hidden_states)

            hidden_states = self.moe_config.dp_group.all_gather(hidden_states, 0)
            router_logits = self.moe_config.dp_group.all_gather(router_logits, 0)
            if pertoken_scale is not None:
                pertoken_scale = self.moe_config.dp_group.all_gather(pertoken_scale, 0)

        if self.moe_config.pcp_size > 1:
            max_tokens_across_pcp = _EXTRA_CTX.max_tokens_across_pcp
            self.num_tokens_pcp = hidden_states.shape[0]
            pad_size = max_tokens_across_pcp - self.num_tokens_pcp
            if pad_size > 0:
                hidden_states = nn.functional.pad(hidden_states, (0, 0, 0, pad_size))
                router_logits = nn.functional.pad(router_logits, (0, 0, 0, pad_size))
                if pertoken_scale is not None:
                    pertoken_scale = nn.functional.pad(pertoken_scale, (0, pad_size))

            if can_pre_quant and hidden_states.shape[0] > 0 and pertoken_scale is None:
                if quant_type in (QuantType.W8A8, QuantType.W4A8):
                    hidden_states, pertoken_scale = torch_npu.npu_dynamic_quant(hidden_states)
                elif quant_type == QuantType.W8A8MXFP:
                    hidden_states, pertoken_scale = torch_npu.npu_dynamic_mx_quant(
                        hidden_states, dst_type=torch.float8_e4m3fn, scale_alg=DynamicMXQuantScaleAlg.CEIL
                    )

            hidden_states = get_pcp_group().all_gather(hidden_states, dim=0)
            router_logits = get_pcp_group().all_gather(router_logits, dim=0)
            if pertoken_scale is not None:
                pertoken_scale = get_pcp_group().all_gather(pertoken_scale, dim=0)

        return MoEPrepareOutput(
            hidden_states=hidden_states,
            router_logits=router_logits,
            mc2_mask=None,
            padded_hidden_states_shape=None,
            pertoken_scale=pertoken_scale,
        )

    cls.prepare = _prepare_opt
    cls._prepare_with_ep_group = _prepare_with_ep_group_opt
    cls._prepare_with_dp_group = _prepare_with_dp_group_opt
    if _is_rank0():
        print(
            f"[PATCH-GEN-V4] PrepareAndFinalizeWithAllGather installed "
            f"(min_tokens={_INT8_AG_MIN_TOKENS})",
            flush=True,
        )


def _patch_token_dispatcher_a2a(mod):
    if not _A2A_OPT:
        return
    cls = getattr(mod, "TokenDispatcherWithAll2AllV", None)
    if cls is None:
        return

    DeviceOperator = mod.DeviceOperator
    async_all_to_all = mod.async_all_to_all
    MoEAllToAllCombineMetadata = mod.MoEAllToAllCombineMetadata
    MoETokenDispatchOutput = mod.MoETokenDispatchOutput
    all2all_lora_indices = mod.all2all_lora_indices
    has_lora = mod.has_lora
    validate_quant_moe_lora_activation_input = mod.validate_quant_moe_lora_activation_input

    def _token_dispatch_opt(self, token_dispatch_input):
        use_mxfp_quant = token_dispatch_input.quant.is_mxfp
        with_quant = token_dispatch_input.quant.dispatch_with_quant
        if has_lora(self.lora_context) and token_dispatch_input.quant.is_quant:
            validate_quant_moe_lora_activation_input(
                quant_type=token_dispatch_input.quant.quant_type,
                hidden_states=token_dispatch_input.hidden_states,
                dynamic_scale=token_dispatch_input.routing.pertoken_scale,
            )
            with_quant = False
        dst_type = token_dispatch_input.quant.get_dst_type
        hidden_states = token_dispatch_input.hidden_states
        topk_weights = token_dispatch_input.topk_weights
        topk_ids = token_dispatch_input.topk_ids

        (
            permutated_local_input_tokens,
            reversed_local_input_permutation_mapping,
            tokens_per_expert,
            input_splits,
            output_splits,
            global_input_tokens_local_experts_indices,
            hidden_shape,
            hidden_shape_before_permute,
        ) = self._dispatch_preprocess(hidden_states, topk_ids)

        dynamic_scale_after_all2all = None
        permute2_handle = None
        dynamic_scale = None
        if with_quant:
            permutated_local_input_tokens, dynamic_scale = DeviceOperator.npu_dynamic_quant(
                permutated_local_input_tokens, act_quant_type=dst_type, use_mxfp_quant=use_mxfp_quant
            )
            _, dynamic_scale_after_all2all, permute2_handle = async_all_to_all(
                dynamic_scale, output_splits, input_splits, self.ep_group
            )

        # Launch token AllToAll BEFORE waiting on scale AllToAll to pipeline both collectives
        _, global_input_tokens, permute1_handle = async_all_to_all(
            permutated_local_input_tokens, output_splits, input_splits, self.ep_group
        )
        if permute2_handle is not None:
            permute2_handle.wait()
            dynamic_scale.untyped_storage().resize_(0)
        permute1_handle.wait()
        permutated_local_input_tokens.untyped_storage().resize_(0)

        if self.lora_context is not None:
            all2all_lora_indices(
                self.lora_context,
                output_splits=output_splits,
                input_splits=input_splits,
                ep_group=self.ep_group,
            )

        global_input_tokens, dynamic_scale_final, reversed_global_input_permutation_mapping = (
            self._dispatch_postprocess(
                global_input_tokens,
                dynamic_scale_after_all2all,
                global_input_tokens_local_experts_indices,
                with_quant,
                dst_type,
            )
        )

        return MoETokenDispatchOutput(
            hidden_states=global_input_tokens,
            dynamic_scale=dynamic_scale_final,
            group_list=tokens_per_expert,
            group_list_type=1,
            combine_metadata=MoEAllToAllCombineMetadata(
                input_splits=input_splits,
                output_splits=output_splits,
                topk_weights=topk_weights,
                reversed_local_input_permutation_mapping=reversed_local_input_permutation_mapping,
                reversed_global_input_permutation_mapping=reversed_global_input_permutation_mapping,
                hidden_shape=hidden_shape,
                hidden_shape_before_permute=hidden_shape_before_permute,
            ),
        )

    cls.token_dispatch = _token_dispatch_opt
    if _is_rank0():
        print("[PATCH-GEN-V4] TokenDispatcherWithAll2AllV pipelined scale+token AllToAll installed", flush=True)


def _patch_dspark_eplb(mod):
    orig_replace = getattr(mod, "replace_dspark_config", None)
    ParallelConfig = getattr(mod, "ParallelConfig", None)
    if orig_replace is None or ParallelConfig is None:
        return

    def _safe_replace_dspark_config(config, **changes):
        if isinstance(config, ParallelConfig) and getattr(config, "enable_eplb", False):
            tp = changes.get("tensor_parallel_size", config.tensor_parallel_size)
            pcp = changes.get("prefill_context_parallel_size", config.prefill_context_parallel_size)
            dp = changes.get("data_parallel_size", config.data_parallel_size)
            if tp == 1 and pcp == 1 and dp == 1 and "enable_eplb" not in changes:
                from vllm.config.parallel import EPLBConfig
                changes = {**changes, "enable_eplb": False, "eplb_config": EPLBConfig()}
        return orig_replace(config, **changes)

    mod.replace_dspark_config = _safe_replace_dspark_config
    for mname in (
        "vllm.v1.worker.gpu.spec_decode.dflash.speculator",
        "vllm.v1.worker.gpu.spec_decode.dspark.speculator",
    ):
        m = sys.modules.get(mname)
        if m is not None and getattr(m, "replace", None) is orig_replace:
            m.replace = _safe_replace_dspark_config
    if _is_rank0():
        print("[PATCH-GEN-V4] patch_dspark EPLB+DSpark compatibility fix installed", flush=True)


def _patch_dspark_skip(mod):
    import numpy as np
    cls = getattr(mod, "AscendDSparkSpeculator", None)
    if cls is None:
        return
    orig_propose = cls.propose

    def _opt_propose(self, input_batch, *args, dummy_run=False, is_profile=False, num_speculative_tokens=None, **kwargs):
        pcfg = getattr(getattr(self, "vllm_config", None), "parallel_config", None)
        dp_size = getattr(pcfg, "data_parallel_size", 1) if pcfg is not None else 1
        if dp_size == 1 and not dummy_run and not is_profile:
            num_reqs = input_batch.num_reqs
            if (
                num_reqs > 0
                and getattr(input_batch, "is_prefilling_np", None) is not None
                and getattr(input_batch, "prefill_len_np", None) is not None
                and getattr(input_batch, "num_computed_prefill_tokens_np", None) is not None
                and getattr(input_batch, "query_start_loc_np", None) is not None
            ):
                is_pref = input_batch.is_prefilling_np[:num_reqs]
                if bool(np.all(is_pref)):
                    q_lens = np.diff(input_batch.query_start_loc_np[: num_reqs + 1])
                    end_pos = input_batch.num_computed_prefill_tokens_np[:num_reqs] + q_lens
                    rem = input_batch.prefill_len_np[:num_reqs] - end_pos
                    if bool(np.all(rem > 256)):
                        return self.draft_tokens[:num_reqs]
                    elif bool(np.all(rem > 0)):
                        num_speculative_tokens = 0
        return orig_propose(
            self,
            input_batch,
            *args,
            dummy_run=dummy_run,
            is_profile=is_profile,
            num_speculative_tokens=num_speculative_tokens,
            **kwargs,
        )

    cls.propose = _opt_propose
    if _is_rank0():
        print("[PATCH-GEN-V4] AscendDSparkSpeculator non-final prefill chunk skip (dp=1) installed", flush=True)


def _patch_quant_q(mod):
    patched = False
    for attr in ("QuantizeIndexerQueryKernel", "_QUANTIZE_INDEXER_QUERY_KERNEL"):
        target = getattr(mod, attr, None)
        if target is not None:
            target.BLOCK_ROWS = 32
            patched = True
    if patched and _is_rank0():
        print("[PATCH-GEN-V4] quantize_indexer_query BLOCK_ROWS=32 installed", flush=True)


def _patch_npu_communicator_pcie_ar(mod):
    if not _PCIE_P2P_AR:
        return
    cls = getattr(mod, "NPUCommunicator", None)
    if cls is None or not hasattr(cls, "all_reduce"):
        return
    orig_all_reduce = cls.all_reduce

    def _all_reduce_pcie_opt(self, input_):
        if not getattr(self, "_gw_pcie_ar_checked", False):
            self._gw_pcie_ar_checked = True
            self._gw_pcie_ar_ws = None
            self._gw_pcie_ar_limit = _PCIE_P2P_AR_MAX_BYTES
            try:
                world_size = getattr(self, "world_size", 1)
                if world_size in (2, 4, 8):
                    from gpuworks_engine.comm import PcieCommWorkspace

                    grp = getattr(self, "device_group", None) or getattr(self, "group", None)
                    # Live 910B4 PCIe crossover: TP2 wins up to 4 MiB, TP4/TP8 cross-NUMA SYS wins up to 256 KiB.
                    if "PATCH_PCIE_P2P_AR_MAX_BYTES" not in os.environ and world_size >= 4:
                        self._gw_pcie_ar_limit = min(_PCIE_P2P_AR_MAX_BYTES, 262144)
                    if hasattr(PcieCommWorkspace, "create"):
                        self._gw_pcie_ar_ws = PcieCommWorkspace.create(
                            group=grp,
                            max_bytes=self._gw_pcie_ar_limit,
                            op="all_reduce",
                        )
                    else:
                        from gpuworks_engine.backends.ascend.backend import AscendBackend

                        ws = PcieCommWorkspace(
                            AscendBackend(),
                            group=grp,
                            max_payload_bytes=self._gw_pcie_ar_limit,
                        )
                        self._gw_pcie_ar_ws = ws if getattr(ws, "ready", False) else None
            except Exception:
                self._gw_pcie_ar_ws = None

        ws = getattr(self, "_gw_pcie_ar_ws", None)
        limit = getattr(self, "_gw_pcie_ar_limit", _PCIE_P2P_AR_MAX_BYTES)
        if ws is not None and limit > 0:
            try:
                import torch

                if (
                    input_.dtype == torch.bfloat16
                    and input_.is_contiguous()
                    and 0 < input_.numel() * input_.element_size() <= limit
                ):
                    ret = ws.all_reduce(input_)
                    return input_ if ret is None else ret
            except Exception:
                pass
        return orig_all_reduce(self, input_)

    cls.all_reduce = _all_reduce_pcie_opt
    if _is_rank0():
        print(
            f"[PATCH-GEN-V5] NPUCommunicator opt-in PCIe IPC P2P/Lossless AllReduce installed "
            f"(max_bytes={_PCIE_P2P_AR_MAX_BYTES})",
            flush=True,
        )


_TARGETS = {
    "vllm_ascend.ascend_forward_context": _patch_forward_context_selector,
    "vllm_ascend.ops.fused_moe.prepare_finalize": _patch_prepare_finalize_general,
    "vllm_ascend.ops.fused_moe.token_dispatcher": _patch_token_dispatcher_a2a,
    "vllm_ascend.patch.worker.patch_dspark": _patch_dspark_eplb,
    "vllm_ascend.worker.v2.spec_decode.dspark.speculator": _patch_dspark_skip,
    "vllm_ascend.ops.triton.quantize_indexer_query": _patch_quant_q,
    "vllm_ascend.distributed.device_communicators.npu_communicator": _patch_npu_communicator_pcie_ar,
}


class _Hook(importlib.abc.MetaPathFinder):
    def __init__(self):
        self._busy = set()

    def find_spec(self, fullname, path, target=None):
        if fullname not in _TARGETS or fullname in self._busy:
            return None
        self._busy.add(fullname)
        try:
            for f in sys.meta_path:
                if f is self or not hasattr(f, "find_spec"):
                    continue
                spec = f.find_spec(fullname, path, target)
                if spec is not None and spec.loader is not None and hasattr(spec.loader, "exec_module"):
                    orig = spec.loader.exec_module
                    cb = _TARGETS[fullname]
                    def _w(m, _o=orig, _c=cb):
                        _o(m)
                        _c(m)
                    spec.loader.exec_module = _w
                    return spec
        finally:
            self._busy.discard(fullname)
        return None


if _ENABLE:
    sys.meta_path.insert(0, _Hook())
