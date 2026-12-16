#!/usr/bin/env python3
"""
Turnkey Correctness + Performance Test Suite for AscendC `FusedQuantLightningIndexerManage`
(`torch.ops._C_ascend.npu_fused_quant_lightning_indexer_manage` — KV-Cache CPU Offload).

Layers:
  1. Correctness & Invariant Suite:
     - Verifies TopK sets against official `torch_npu.npu_quant_lightning_indexer`
     - Verifies ALL 6 outputs (`topk_src_ids`, `topk_dst_slots`, `topk_miss_counts`,
       `miss_src_ids`, `miss_dst_slots`, `miss_counts`) + pool bijection + untouched rows
     - Covers NON_OFFLOAD (-3), FIRST_DECODE (-2), STEADY (-1), Q in [1..14], H in {32, 64},
       mixed batches, and long-sequence high-ID tokens (up to 524K).
     - Optional exact golden comparison (`--save-golden` / `--check-golden`).
  2. Long-Context KV-Offload Performance Benchmark:
     - Measures median / p90 latency (ms) and effective key-scan throughput across
       single-req decode (Q=1), MTP-5 decode (Q=6), batched decode (B=8/16), and wide-Q (Q=14)
       from S=32K up to S=512K (H=64 & H=32).
  3. Optional Hardware PipeUtilization Profiler (`--profile-case <name>`).
"""
import argparse
import gc
import json
import os
import statistics
import sys
import time
from dataclasses import dataclass

import torch
import torch_npu
from vllm_ascend.utils import enable_custom_op

enable_custom_op()

BLOCK_SIZE = 128
HEAD_DIM = 128
TOPK = 2048
MISS_CAPACITY = 32768
MAX_CACHE_TOKENS = 32640
INVALID_SLOT = -(1 << 31)
PADDING_ID = -1
INT8_MAX = 127
INT64_MAX = torch.iinfo(torch.int64).max

STATE_NON_OFFLOAD = -3
STATE_FIRST_DECODE = -2
STATE_STEADY = -1
OUTPUT_SENTINEL = -1000003


def _dyn_quant(tensor: torch.Tensor, dims: int):
    amax = tensor.float().abs().amax(dim=dims, keepdim=True).clamp_min(1e-30)
    scale = (amax / INT8_MAX).half()
    q = torch.clamp(torch.round(tensor.float() / scale.float()), -INT8_MAX, INT8_MAX)
    return q.to(torch.int8), scale


@dataclass
class ManageCase:
    name: str
    q_values: list
    states: list
    actual_key: list
    offload_key: list
    cache_tokens: list
    req_entries: list
    heads: int
    index_weights: torch.Tensor
    query_dequant_scale: torch.Tensor
    query: torch.Tensor
    index_key_dequant_scale: torch.Tensor
    index_key_cache: torch.Tensor
    index_block_table: torch.Tensor
    route_block_table: torch.Tensor
    actual_seq_lengths_query: torch.Tensor
    actual_seq_lengths_key: torch.Tensor
    offload_seq_lengths_key: torch.Tensor
    num_cache_tokens: torch.Tensor
    request_state: torch.Tensor
    req_pool_entries: torch.Tensor
    cache_seed: torch.Tensor


def build_case(
    name: str,
    q_values: list,
    states: list,
    offload_len: int,
    cache_tokens: int,
    heads: int = 64,
    seed: int = 101,
    random_block_table: bool = True,
    shared_key_blocks: bool = False,
) -> ManageCase:
    assert len(q_values) == len(states)
    B = len(q_values)
    T = sum(q_values)
    actual_len = offload_len + BLOCK_SIZE
    block_count = actual_len // BLOCK_SIZE
    pool_size = B * 2 + 1
    req_entries = [r * 2 + 1 for r in range(B)]

    torch.manual_seed(seed)
    query_bf16 = torch.randn(T, heads, HEAD_DIM, dtype=torch.bfloat16, device="npu")
    index_weights = torch.randn(T, heads, dtype=torch.bfloat16, device="npu")

    # For large B*S perf cases, sharing physical key pool blocks keeps NPU HBM under 8 GB
    # while keeping exact realistic cache/block-table access patterns.
    phys_blocks = block_count if not shared_key_blocks else min(block_count, 4096)
    key_bf16 = torch.randn(phys_blocks, BLOCK_SIZE, 1, HEAD_DIM, dtype=torch.bfloat16, device="npu")

    q_int8, q_scale = _dyn_quant(query_bf16, dims=2)
    k_int8, k_scale = _dyn_quant(key_bf16, dims=3)
    del query_bf16, key_bf16

    if random_block_table:
        gen = torch.Generator().manual_seed(seed + 1009)
        if not shared_key_blocks:
            table_cpu = torch.stack(
                [torch.randperm(block_count, generator=gen, dtype=torch.int64) for _ in range(B)]
            ).to(torch.int32)
        else:
            table_cpu = torch.randint(0, phys_blocks, (B, block_count), generator=gen, dtype=torch.int32)
    else:
        table_cpu = (torch.arange(block_count, dtype=torch.int32) % phys_blocks).repeat(B, 1)
    index_block_table = table_cpu.to("npu")

    q2r = [r for r, q in enumerate(q_values) for _ in range(q)]
    route_block_table = table_cpu[torch.tensor(q2r)].to("npu").contiguous()

    cache_cpu = torch.full((pool_size, actual_len), INVALID_SLOT, dtype=torch.int32)
    for r, st in enumerate(states):
        if st == STATE_STEADY:
            row = req_entries[r]
            ct = min(cache_tokens, actual_len)
            cache_cpu[row, :ct] = torch.arange(ct, dtype=torch.int32)

    q_ends = []
    tot = 0
    for q in q_values:
        tot += q
        q_ends.append(tot)

    actual_key = [actual_len] * B
    offload_key = [offload_len] * B
    cache_sizes = [min(cache_tokens, actual_len)] * B

    def i32(v):
        return torch.tensor(v, dtype=torch.int32, device="npu")

    return ManageCase(
        name=name,
        q_values=q_values,
        states=states,
        actual_key=actual_key,
        offload_key=offload_key,
        cache_tokens=cache_sizes,
        req_entries=req_entries,
        heads=heads,
        index_weights=index_weights,
        query_dequant_scale=q_scale.squeeze(2).contiguous(),
        query=q_int8.contiguous(),
        index_key_dequant_scale=k_scale.squeeze(3).contiguous(),
        index_key_cache=k_int8.contiguous(),
        index_block_table=index_block_table,
        route_block_table=route_block_table,
        actual_seq_lengths_query=i32(q_ends),
        actual_seq_lengths_key=i32(actual_key),
        offload_seq_lengths_key=i32(offload_key),
        num_cache_tokens=i32(cache_sizes),
        request_state=i32(states),
        req_pool_entries=i32(req_entries),
        cache_seed=cache_cpu.to("npu"),
    )


def make_outputs(case: ManageCase):
    T = case.query.size(0)
    B = len(case.q_values)
    dev = case.query.device
    return (
        torch.full((T, 1, TOPK), OUTPUT_SENTINEL, dtype=torch.int32, device=dev),
        torch.full((T, 1, TOPK), OUTPUT_SENTINEL, dtype=torch.int32, device=dev),
        torch.full((T,), OUTPUT_SENTINEL, dtype=torch.int32, device=dev),
        torch.full((B, MISS_CAPACITY), OUTPUT_SENTINEL, dtype=torch.int32, device=dev),
        torch.full((B, MISS_CAPACITY), OUTPUT_SENTINEL, dtype=torch.int32, device=dev),
        torch.full((B,), OUTPUT_SENTINEL, dtype=torch.int32, device=dev),
    )


def call_op(case: ManageCase, cache: torch.Tensor, outputs):
    torch.ops._C_ascend.npu_fused_quant_lightning_indexer_manage(
        index_weights=case.index_weights,
        query_dequant_scale=case.query_dequant_scale,
        query=case.query,
        index_key_dequant_scale=case.index_key_dequant_scale,
        index_key_cache=case.index_key_cache,
        index_block_table=case.index_block_table,
        actual_seq_lengths_query=case.actual_seq_lengths_query,
        actual_seq_lengths_key=case.actual_seq_lengths_key,
        offload_seq_lengths_key=case.offload_seq_lengths_key,
        num_cache_tokens=case.num_cache_tokens,
        request_state=case.request_state,
        req_pool_entries=case.req_pool_entries,
        cache_slots_pool=cache,
        topk_src_ids=outputs[0],
        topk_dst_slots=outputs[1],
        topk_miss_counts=outputs[2],
        miss_src_ids=outputs[3],
        miss_dst_slots=outputs[4],
        miss_counts=outputs[5],
    )


def visible_lengths(case: ManageCase):
    res = []
    for r, q in enumerate(case.q_values):
        for route in range(q):
            if case.states[r] == STATE_NON_OFFLOAD:
                res.append(case.actual_key[r] - (q - 1 - route))
            else:
                res.append(case.offload_key[r])
    return res


def native_topk_ref(case: ManageCase):
    rows = []
    for route, vlen in enumerate(visible_lengths(case)):
        out = torch_npu.npu_quant_lightning_indexer(
            case.query[route : route + 1],
            case.index_key_cache,
            case.index_weights[route : route + 1].to(torch.float16),
            query_dequant_scale=case.query_dequant_scale[route : route + 1],
            key_dequant_scale=case.index_key_dequant_scale,
            query_quant_mode=0,
            key_quant_mode=0,
            actual_seq_lengths_query=torch.tensor([1], dtype=torch.int32, device="npu"),
            actual_seq_lengths_key=torch.tensor([vlen], dtype=torch.int32, device="npu"),
            block_table=case.route_block_table[route : route + 1],
            layout_query="TND",
            layout_key="PA_BSND",
            sparse_count=TOPK,
            sparse_mode=0,
            pre_tokens=INT64_MAX,
            next_tokens=INT64_MAX,
        )
        idx = out[0] if isinstance(out, (tuple, list)) else out
        rows.append(idx.reshape(-1)[:TOPK])
    return torch.stack(rows).cpu()


def verify_case(case: ManageCase, check_native: bool = True):
    cache = case.cache_seed.clone()
    old_cache = cache.cpu()
    outputs = make_outputs(case)
    call_op(case, cache, outputs)
    torch.npu.synchronize()

    src, dst, route_miss, miss_src, miss_dst, miss_count = [t.cpu() for t in outputs]
    cache_cpu = cache.cpu()
    ref = native_topk_ref(case) if check_native else None
    vlens = visible_lengths(case)

    errs = []
    q_start = 0
    for r, q in enumerate(case.q_values):
        q_end = q_start + q
        st = case.states[r]
        row = case.req_entries[r]
        length = case.actual_key[r] if st == STATE_NON_OFFLOAD else case.offload_key[r]

        for route in range(q_start, q_end):
            valid = min(vlens[route], TOPK)
            act = src[route, 0, :valid]
            if ref is not None:
                exp = ref[route, :valid]
                if not torch.equal(act.sort().values, exp.sort().values):
                    diff = len(set(act.tolist()) ^ set(exp.tolist()))
                    errs.append(f"r{r}/route{route}: TopK set mismatch (sym_diff={diff})")
            if st == STATE_NON_OFFLOAD:
                if not torch.equal(dst[route], src[route]):
                    errs.append(f"r{r}/route{route}: NON_OFFLOAD dst!=src")
                if int(route_miss[route]) != 0:
                    errs.append(f"r{r}/route{route}: NON_OFFLOAD route_miss={int(route_miss[route])}")
            else:
                mapped = cache_cpu[row, act.to(torch.int64)]
                if not torch.equal(dst[route, 0, :valid], mapped):
                    errs.append(f"r{r}/route{route}: dst!=cache[row,src]")
            if valid < TOPK:
                if not (torch.all(src[route, 0, valid:] == PADDING_ID) and torch.all(dst[route, 0, valid:] == PADDING_ID)):
                    errs.append(f"r{r}/route{route}: invalid tail padding")

        if st == STATE_NON_OFFLOAD:
            if int(miss_count[r]) != 0:
                errs.append(f"r{r}: NON_OFFLOAD miss_count={int(miss_count[r])}")
            if not torch.equal(cache_cpu[row], torch.arange(cache_cpu.size(1), dtype=torch.int32)):
                errs.append(f"r{r}: NON_OFFLOAD cache row mismatch")
        elif st == STATE_FIRST_DECODE:
            cap = case.cache_tokens[r]
            if int(miss_count[r]) != cap:
                errs.append(f"r{r}: FIRST_DECODE miss_count={int(miss_count[r])} != {cap}")
            if not torch.all(route_miss[q_start:q_end] == TOPK):
                errs.append(f"r{r}: FIRST_DECODE route_miss != TOPK")
            if not torch.equal(miss_dst[r, :cap], torch.arange(cap, dtype=torch.int32)):
                errs.append(f"r{r}: FIRST_DECODE miss_dst mismatch")
            union = torch.unique(src[q_start:q_end].reshape(-1), sorted=True)
            union = union[union >= 0]
            sel = torch.zeros(length, dtype=torch.bool)
            sel[union.to(torch.int64)] = True
            rem = torch.arange(length, dtype=torch.int32)[~sel]
            exp_ms = torch.cat((union, rem))[:cap]
            if not torch.equal(miss_src[r, :cap], exp_ms):
                errs.append(f"r{r}: FIRST_DECODE miss_src mismatch")
            res = cache_cpu[row, :length]
            res = res[res >= 0]
            if res.numel() != cap or not torch.equal(res.sort().values, torch.arange(cap, dtype=torch.int32)):
                errs.append(f"r{r}: FIRST_DECODE resident bijection broken")
        else:
            union = torch.unique(src[q_start:q_end].reshape(-1), sorted=True)
            exp_misses = union[old_cache[row, union.to(torch.int64)] == INVALID_SLOT]
            cnt = int(miss_count[r])
            if cnt != exp_misses.numel() or not torch.equal(miss_src[r, :cnt], exp_misses):
                errs.append(f"r{r}: STEADY miss_src mismatch (cnt={cnt}, exp={exp_misses.numel()})")
            for route in range(q_start, q_end):
                rs = src[route, 0, :TOPK]
                exp_rm = int((old_cache[row, rs.to(torch.int64)] == INVALID_SLOT).sum())
                if int(route_miss[route]) != exp_rm:
                    errs.append(f"r{r}/route{route}: STEADY route_miss={int(route_miss[route])} != {exp_rm}")
            cap = case.cache_tokens[r]
            res = cache_cpu[row, :length]
            res = res[res >= 0]
            if res.numel() != cap or not torch.equal(res.sort().values, torch.arange(cap, dtype=torch.int32)):
                errs.append(f"r{r}: STEADY resident bijection broken")

        cnt = int(miss_count[r])
        if cnt > 0:
            if not torch.equal(miss_dst[r, :cnt], cache_cpu[row, miss_src[r, :cnt].to(torch.int64)]):
                errs.append(f"r{r}: miss_dst != cache[row, miss_src]")
        q_start = q_end

    active = set(case.req_entries)
    for row in range(cache_cpu.size(0)):
        if row not in active and not torch.equal(cache_cpu[row], old_cache[row]):
            errs.append(f"inactive row {row} corrupted")

    snap = {
        "src": src.sort(dim=-1).values,
        "dst": dst,
        "route_miss": route_miss,
        "miss_src": miss_src[:, : int(miss_count.max().item()) if miss_count.numel() else 0].clone(),
        "miss_dst": miss_dst[:, : int(miss_count.max().item()) if miss_count.numel() else 0].clone(),
        "miss_count": miss_count,
    }
    return len(errs) == 0, "; ".join(errs), snap


def bench_case(case: ManageCase, warmup: int, iters: int):
    # Reset cache_seed into a pre-allocated buffer before each timed call (excluded from timer)
    # Using a fresh clone per iter is outside the NPU Event bracket!
    outputs = make_outputs(case)
    cache = case.cache_seed.clone()
    for _ in range(warmup):
        cache.copy_(case.cache_seed)
        call_op(case, cache, outputs)
    torch.npu.synchronize()

    times = []
    for _ in range(iters):
        cache.copy_(case.cache_seed)
        torch.npu.synchronize()
        ev_s = torch.npu.Event(enable_timing=True)
        ev_e = torch.npu.Event(enable_timing=True)
        ev_s.record()
        call_op(case, cache, outputs)
        ev_e.record()
        torch.npu.synchronize()
        times.append(ev_s.elapsed_time(ev_e))
    times.sort()
    med = statistics.median(times)
    p90 = times[int(0.9 * (len(times) - 1))]
    return med, p90, times


def profile_case(case: ManageCase, out_dir: str):
    os.makedirs(out_dir, exist_ok=True)
    outputs = make_outputs(case)
    cache = case.cache_seed.clone()
    for _ in range(3):
        cache.copy_(case.cache_seed)
        call_op(case, cache, outputs)
    torch.npu.synchronize()

    exp_cfg = torch_npu.profiler._ExperimentalConfig(
        aic_metrics=torch_npu.profiler.AiCMetrics.PipeUtilization,
        profiler_level=torch_npu.profiler.ProfilerLevel.Level1,
    )
    with torch_npu.profiler.profile(
        activities=[torch_npu.profiler.ProfilerActivity.NPU],
        experimental_config=exp_cfg,
        on_trace_ready=torch_npu.profiler.tensorboard_trace_handler(out_dir),
    ) as prof:
        cache.copy_(case.cache_seed)
        torch.npu.synchronize()
        call_op(case, cache, outputs)
        torch.npu.synchronize()
    print(f"Profile saved to {out_dir}", flush=True)


CORRECTNESS_CASES = [
    # (name, q_values, states, offload_len, cache_tokens, heads, seed)
    ("corr_q1_nonoff_h32", [1], [STATE_NON_OFFLOAD], 8192, 8192, 32, 11),
    ("corr_q1_nonoff_h64", [1], [STATE_NON_OFFLOAD], 8192, 8192, 64, 12),
    ("corr_q1_first_h64", [1], [STATE_FIRST_DECODE], 8320, 8192, 64, 13),
    ("corr_q1_steady_h64", [1], [STATE_STEADY], 8320, 8192, 64, 14),
    ("corr_q6_mtp_steady_h64", [6], [STATE_STEADY], 16256, 12288, 64, 15),
    ("corr_q6_mtp_first_h32", [6], [STATE_FIRST_DECODE], 16256, 12288, 32, 16),
    ("corr_q7_steady_h64", [7], [STATE_STEADY], 16256, 14336, 64, 17),
    ("corr_q8_nonoff_h64", [8], [STATE_NON_OFFLOAD], 16512, 16384, 64, 18),
    ("corr_q12_first_h64", [12], [STATE_FIRST_DECODE], 24704, 24576, 64, 19),
    ("corr_q14_steady_h64", [14], [STATE_STEADY], 32768, MAX_CACHE_TOKENS, 64, 20),
    ("corr_mixed_local_h64", [1, 4, 7], [STATE_NON_OFFLOAD, STATE_FIRST_DECODE, STATE_STEADY], 16256, 14336, 64, 21),
    ("corr_mixed_wide_h32", [8, 12, 14], [STATE_NON_OFFLOAD, STATE_FIRST_DECODE, STATE_STEADY], 32768, MAX_CACHE_TOKENS, 32, 22),
    ("corr_long_131k_q1_h64", [1], [STATE_STEADY], 131200, 8192, 64, 23),
    ("corr_long_262k_q4_h64", [4], [STATE_STEADY], 262272, 12288, 64, 24),
    ("corr_long_524k_q6_h64", [6], [STATE_FIRST_DECODE], 524416, 14336, 64, 25),
]

PERF_CASES = [
    # (name, q_values, states, offload_len, cache_tokens, heads, shared_blocks)
    ("perf_b1_q1_s32k_steady_h64", [1], [STATE_STEADY], 32768, 8192, 64, False),
    ("perf_b1_q1_s128k_steady_h64", [1], [STATE_STEADY], 131072, 8192, 64, False),
    ("perf_b1_q1_s256k_steady_h64", [1], [STATE_STEADY], 262144, 8192, 64, False),
    ("perf_b1_q1_s512k_steady_h64", [1], [STATE_STEADY], 524288, 8192, 64, False),
    ("perf_b1_q6_s32k_steady_h64", [6], [STATE_STEADY], 32768, 12288, 64, False),
    ("perf_b1_q6_s128k_steady_h64", [6], [STATE_STEADY], 131072, 12288, 64, False),
    ("perf_b1_q6_s256k_steady_h64", [6], [STATE_STEADY], 262144, 12288, 64, False),
    ("perf_b1_q6_s512k_steady_h64", [6], [STATE_STEADY], 524288, 12288, 64, False),
    ("perf_b1_q6_s128k_steady_h32", [6], [STATE_STEADY], 131072, 12288, 32, False),
    ("perf_b8_q6_s32k_steady_h64", [6] * 8, [STATE_STEADY] * 8, 32768, 12288, 64, True),
    ("perf_b8_q6_s128k_steady_h64", [6] * 8, [STATE_STEADY] * 8, 131072, 12288, 64, True),
    ("perf_b16_q1_s128k_steady_h64", [1] * 16, [STATE_STEADY] * 16, 131072, 8192, 64, True),
    ("perf_b4_q14_s128k_steady_h64", [14] * 4, [STATE_STEADY] * 4, 131072, 32640, 64, True),
    ("perf_b8_q6_s128k_nonoff_h64", [6] * 8, [STATE_NON_OFFLOAD] * 8, 131072, 12288, 64, True),
]


def compare_golden(snap, ref):
    for k in ("src", "dst", "route_miss", "miss_src", "miss_dst", "miss_count"):
        if snap[k].shape != ref[k].shape or not torch.equal(snap[k], ref[k]):
            return False, f"golden mismatch on '{k}'"
    return True, "exact"


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--save-golden", type=str, default="")
    ap.add_argument("--check-golden", type=str, default="")
    ap.add_argument("--out", type=str, default="")
    ap.add_argument("--warmup", type=int, default=3)
    ap.add_argument("--iters", type=int, default=12)
    ap.add_argument("--skip-native-ref", action="store_true")
    ap.add_argument("--profile-case", type=str, default="")
    ap.add_argument("--profile-dir", type=str, default="/tmp/fqlim_prof")
    args = ap.parse_args()

    torch.npu.set_device(0)
    print(f"Device: {torch.npu.get_device_name(0)}", flush=True)

    if args.profile_case:
        for tup in PERF_CASES:
            if tup[0] == args.profile_case:
                name, qv, st, ol, ct, h, sh = tup
                case = build_case(name, qv, st, ol, ct, heads=h, shared_key_blocks=sh)
                profile_case(case, args.profile_dir)
                return
        print(f"Unknown --profile-case: {args.profile_case}", file=sys.stderr)
        sys.exit(2)

    golden_ref = torch.load(args.check_golden, map_location="cpu", weights_only=False) if args.check_golden else None
    new_golden = {}
    failures = 0
    report = {"device": torch.npu.get_device_name(0), "correctness": {}, "perf": {}}

    print("\n=== [Layer 1] FusedQuantLightningIndexerManage Correctness & Native Ref (15 cases) ===", flush=True)
    for name, qv, st, ol, ct, h, seed in CORRECTNESS_CASES:
        case = build_case(name, qv, st, ol, ct, heads=h, seed=seed, shared_key_blocks=False)
        ok, msg, snap = verify_case(case, check_native=(not args.skip_native_ref))
        g_ok, g_msg = True, "n/a"
        if golden_ref is not None and name in golden_ref:
            g_ok, g_msg = compare_golden(snap, golden_ref[name])
        if args.save_golden:
            new_golden[name] = snap
        passed = ok and g_ok
        if not passed:
            failures += 1
        status = "PASS" if passed else f"FAIL({msg}; {g_msg})"
        print(f"  {name:28s} | H={h:2d} Q={str(qv):10s} S={ol:6d} | native={'OK' if ok else 'ERR'} golden={g_msg:6s} | {status}", flush=True)
        report["correctness"][name] = {"pass": passed, "native_ok": ok, "golden": g_msg, "msg": msg}
        del case
        gc.collect()
        torch.npu.empty_cache()

    print("\n=== [Layer 2] FusedQuantLightningIndexerManage Long-Context Perf Benchmark (14 cases) ===", flush=True)
    for idx, (name, qv, st, ol, ct, h, sh) in enumerate(PERF_CASES):
        case = build_case(name, qv, st, ol, ct, heads=h, seed=200 + idx, shared_key_blocks=sh)
        # Always verify internal invariants (fast, skip native per-route loop for B=8/16)
        ok, msg, snap = verify_case(case, check_native=False)
        g_ok, g_msg = True, "n/a"
        if golden_ref is not None and name in golden_ref:
            g_ok, g_msg = compare_golden(snap, golden_ref[name])
        if args.save_golden:
            new_golden[name] = snap
        passed = ok and g_ok
        if not passed:
            failures += 1
        med, p90, _ = bench_case(case, args.warmup, args.iters)
        total_q = sum(qv)
        # Effective key-token-queries scanned per ms (in millions)
        m_qk_per_s = (total_q * ol) / (med * 1e3)
        status = "PASS" if passed else f"FAIL({msg}; {g_msg})"
        print(
            f"  {name:30s} | med={med:7.3f} ms | p90={p90:7.3f} ms | {m_qk_per_s:7.1f} M-QK/s | golden={g_msg:6s} | {status}",
            flush=True,
        )
        report["perf"][name] = {
            "ms": round(med, 4),
            "p90_ms": round(p90, 4),
            "m_qk_per_s": round(m_qk_per_s, 2),
            "pass": passed,
            "golden": g_msg,
        }
        del case
        gc.collect()
        torch.npu.empty_cache()

    if args.save_golden:
        torch.save(new_golden, args.save_golden)
        print(f"\nSaved golden ({len(new_golden)} cases) to {args.save_golden}", flush=True)
    if args.out:
        with open(args.out, "w") as f:
            json.dump(report, f, indent=2)
    if failures > 0:
        print(f"\nFAILED {failures} check(s)!", file=sys.stderr)
        sys.exit(1)
    print("\nALL_FQLIM_TESTS_PASSED", flush=True)


if __name__ == "__main__":
    main()
