#!/usr/bin/env python3
"""Pure correctness regression tests for patched AscendC QLI v7 & FQLIM v1 kernels.

Verifies:
1. QuantLightningIndexerV2 (arch22) against an independent PyTorch FP32 reference
   across both G=64 (rowsPerQSlot=1) and G=32 (rowsPerQSlot=2, batched L0C flush),
   modes 1/2/3, cmp_ratio=1 & 2, and duplicate/sparse candidate R11 leak fallback.
2. Upstream FusedQuantLightningIndexerManage single-card pytest suite.

Run inside a vLLM-Ascend 0.32.0rc1 container on an Ascend 910B NPU:
    python3 test_ascendc_kernels_correctness.py
"""
from __future__ import annotations

import argparse
import os
from pathlib import Path
import subprocess

import torch
import torch_npu  # noqa: F401
import vllm_ascend.vllm_ascend_C  # noqa: F401


def _build_batch_inputs(
    device: torch.device,
    q_lens: list[int],
    k_lens: list[int],
    *,
    g_size: int = 64,
    d_dim: int = 128,
    topk: int = 512,
    block_size: int = 128,
    cmp_ratio: int = 1,
    residuals: list[int] | None = None,
    seed: int = 42,
    cand_override: str | None = None,
) -> dict:
    torch.manual_seed(seed)
    bsz = len(q_lens)
    total_q = sum(q_lens)
    max_q = max(q_lens)
    max_k = max(k_lens)
    blocks_per_req = [(s + block_size - 1) // block_size for s in k_lens]
    max_blocks = max(blocks_per_req)
    total_blocks = sum(blocks_per_req)

    q = torch.randint(-60, 61, (total_q, g_size, d_dim), dtype=torch.int8, device=device)
    k = torch.randint(-60, 61, (total_blocks, block_size, 1, d_dim), dtype=torch.int8, device=device)
    hot = torch.linspace(0, max(0, total_blocks - 1), min(32, total_blocks), dtype=torch.int64, device=device)
    k[hot, :4, 0, :] = torch.clamp(k[hot, :4, 0, :].int() + 40, -127, 127).to(torch.int8)

    w = (torch.rand((total_q, g_size), dtype=torch.float16, device=device) * 0.5 + 0.1).contiguous()
    qs = (torch.rand((total_q, g_size), dtype=torch.float16, device=device) * 0.05 + 0.01).contiguous()
    ks = (torch.rand((total_blocks, block_size, 1), dtype=torch.float16, device=device) * 0.05 + 0.01).contiguous()

    perm = torch.randperm(total_blocks, dtype=torch.int32, device="cpu")
    block_table = torch.zeros((bsz, max_blocks), dtype=torch.int32, device="cpu")
    off = 0
    for b, nb in enumerate(blocks_per_req):
        block_table[b, :nb] = perm[off : off + nb]
        off += nb
    block_table = block_table.to(device)

    cu_q = [0]
    for ql in q_lens:
        cu_q.append(cu_q[-1] + ql)
    cu_seqlens_q = torch.tensor(cu_q, dtype=torch.int32, device=device)
    seqused_k = torch.tensor(k_lens, dtype=torch.int32, device=device)
    cmp_res = None
    if cmp_ratio > 1:
        res_list = residuals if residuals is not None else [0] * bsz
        cmp_res = torch.tensor(res_list, dtype=torch.int32, device=device)

    meta = torch.ops._C_ascend.npu_quant_lightning_indexer_v2_metadata(
        g_size,
        1,
        d_dim,
        topk,
        2,
        cu_seqlens_q=cu_seqlens_q,
        seqused_k=seqused_k,
        cmp_residual_k=cmp_res,
        batch_size=bsz,
        max_seqlen_q=max_q,
        max_seqlen_k=max_k,
        layout_q="TND",
        layout_k="PA_BBND",
        mask_mode=3,
        cmp_ratio=cmp_ratio,
    )

    cand = torch.full((total_q, 2048), -1, dtype=torch.int32, device="cpu")
    row = 0
    for ql, kl in zip(q_lens, k_lens):
        cblks = max(1, kl // 8)
        if cand_override == "few_r11_leak":
            c_idx = torch.arange(0, min(16, cblks), dtype=torch.int32)
        elif cand_override == "dup_r11_leak":
            base = torch.arange(0, min(16, cblks), dtype=torch.int32)
            c_idx = base.repeat(2048 // base.numel() + 1)[:2048]
        elif cblks <= 2048:
            c_idx = torch.arange(0, cblks, dtype=torch.int32)
        else:
            c_idx = torch.cat(
                [
                    torch.arange(0, 512, dtype=torch.int32),
                    torch.arange(cblks // 2, cblks // 2 + 512, dtype=torch.int32),
                    torch.arange(cblks - 1024, cblks, dtype=torch.int32),
                ]
            )[:2048]
        cand[row : row + ql, : c_idx.numel()] = c_idx.unsqueeze(0)
        row += ql

    return {
        "q": q,
        "k": k,
        "w": w,
        "qs": qs,
        "ks": ks,
        "block_table": block_table,
        "cu_seqlens_q": cu_seqlens_q,
        "seqused_k": seqused_k,
        "cmp_res": cmp_res,
        "meta": meta,
        "q_lens": q_lens,
        "k_lens": k_lens,
        "residuals": residuals,
        "max_q": max_q,
        "cmp_ratio": cmp_ratio,
        "topk": topk,
        "block_size": block_size,
        "cand": cand.to(device),
    }


def _pytorch_fp32_reference(inp: dict, mode: int) -> tuple[torch.Tensor, torch.Tensor | None, list]:
    """Independent PyTorch FP32 reference matching arch22 DEQF16 (2^-10), ReLU, causal & R11 leak."""
    q_cpu = inp["q"].cpu().float()
    k_cpu = inp["k"].cpu().float()
    w_cpu = inp["w"].cpu().float() * inp["qs"].cpu().float()
    ks_cpu = inp["ks"].cpu().float().squeeze(-1)
    bt = inp["block_table"].cpu()
    cand_cpu = inp["cand"].cpu() if mode == 2 else None
    topk = inp["topk"]
    cr = inp["cmp_ratio"]
    bs = inp["block_size"]

    total_q = q_cpu.shape[0]
    ref_sel = torch.full((total_q, 1, topk), -1, dtype=torch.int32)
    ref_cand = torch.full((total_q, 1, 2048), -1, dtype=torch.int32) if mode == 1 else None
    all_scores = []

    row = 0
    for b, (ql, kl) in enumerate(zip(inp["q_lens"], inp["k_lens"])):
        nb = (kl + bs - 1) // bs
        phys = bt[b, :nb].long()
        k_seq = k_cpu[phys].reshape(nb * bs, -1)[:kl]
        ks_seq = ks_cpu[phys].reshape(nb * bs)[:kl]
        res_k = inp["residuals"][b] if (cr > 1 and inp["residuals"] is not None) else 0
        act_s2_orig = kl * cr + res_k

        q_b = q_cpu[row : row + ql]
        w_b = w_cpu[row : row + ql]
        qk = torch.einsum("tgd,sd->tgs", q_b, k_seq)
        qk_relu = torch.relu(qk * (2.0**-10)).to(torch.float16).float()
        scores = torch.einsum("tg,tgs->ts", w_b, qk_relu) * ks_seq.unsqueeze(0)

        for r in range(ql):
            cu_ac = (act_s2_orig - ql + r + 1) // cr
            cu_ac = max(0, min(cu_ac, kl))
            sc = scores[r].clone()
            if cu_ac < kl:
                sc[cu_ac:] = float("-inf")
            if mode == 2 and cand_cpu is not None:
                c_row = cand_cpu[row + r]
                valid_blks = c_row[c_row >= 0].unique()
                in_cand = torch.zeros(kl, dtype=torch.bool)
                for blk in valid_blks.tolist():
                    s0 = blk * 8
                    if s0 < cu_ac:
                        in_cand[s0 : min(s0 + 8, cu_ac)] = True
                out_reach = (~in_cand) & (torch.arange(kl) < cu_ac)
                sc[out_reach] = -1e30

            all_scores.append((sc, cu_ac))
            k_take = min(topk, cu_ac)
            if k_take > 0:
                _, idxs = torch.topk(sc[:cu_ac], k_take, largest=True, sorted=True)
                ref_sel[row + r, 0, :k_take] = idxs.to(torch.int32)

            if mode == 1 and cu_ac > 0:
                nblk = (cu_ac + 7) // 8
                sc_pad = torch.full((nblk * 8,), float("-inf"), dtype=torch.float32)
                sc_pad[:cu_ac] = sc[:cu_ac]
                blk_sc = sc_pad.view(nblk, 8).max(dim=-1).values
                blk_sc[(cu_ac - 1) // 8] = float("inf")
                ck = min(2048, nblk)
                _, cidx = torch.topk(blk_sc, ck, largest=True, sorted=True)
                ref_cand[row + r, 0, :ck] = cidx.to(torch.int32)
        row += ql

    return ref_sel, ref_cand, all_scores


def _verify_scores(sel: torch.Tensor, ref_sel: torch.Tensor, all_scores: list, topk: int, tol_rel: float = 1e-3) -> int:
    mismatches = 0
    for r in range(sel.shape[0]):
        sc, cu_ac = all_scores[r]
        got_row = sel[r, 0]
        ref_row = ref_sel[r, 0]
        k_take = min(topk, cu_ac)
        if k_take < topk and not torch.all(got_row[k_take:] == -1):
            mismatches += int((got_row[k_take:] != -1).sum())
        if k_take == 0:
            continue
        got_valid = got_row[:k_take].long()
        if (got_valid < 0).any() or (got_valid >= cu_ac).any():
            mismatches += int(((got_valid < 0) | (got_valid >= cu_ac)).sum())
            continue
        if got_valid.unique().numel() != k_take:
            mismatches += k_take - got_valid.unique().numel()
            continue
        ref_valid = ref_row[:k_take].long()
        kth_score = sc[ref_valid[-1]].item()
        got_min = sc[got_valid].min().item()
        tol = max(1e-4, abs(kth_score) * tol_rel)
        if got_min < kth_score - tol:
            mismatches += int((sc[got_valid] < kth_score - tol).sum())
    return mismatches


def _verify_qli_case(
    device: torch.device,
    *,
    label: str,
    g_size: int,
    q_lens: list[int],
    k_lens: list[int],
    mode: int,
    cmp_ratio: int = 1,
    residuals: list[int] | None = None,
    cand_override: str | None = None,
) -> None:
    inp = _build_batch_inputs(
        device,
        q_lens,
        k_lens,
        g_size=g_size,
        cmp_ratio=cmp_ratio,
        residuals=residuals,
        cand_override=cand_override,
    )
    out = torch.ops._C_ascend.npu_quant_lightning_indexer_v3(
        inp["q"],
        inp["k"],
        inp["w"],
        inp["qs"],
        inp["ks"],
        inp["topk"],
        2,
        block_table=inp["block_table"],
        metadata=inp["meta"],
        candidate_topk_index=inp["cand"] if mode == 2 else None,
        candidate_mode=mode,
        candidate_topk_blocks=2048,
        candidate_block_size=8,
        cu_seqlens_q=inp["cu_seqlens_q"],
        seqused_k=inp["seqused_k"],
        cmp_residual_k=inp["cmp_res"],
        max_seqlen_q=inp["max_q"],
        layout_q="TND",
        layout_k="PA_BBND",
        mask_mode=3,
        cmp_ratio=inp["cmp_ratio"],
    )
    torch.npu.synchronize()
    sel = (out[0] if isinstance(out, (tuple, list)) else out).cpu()
    ref_sel, _, all_scores = _pytorch_fp32_reference(inp, mode)
    mm = _verify_scores(sel, ref_sel, all_scores, inp["topk"])
    assert mm == 0, f"{label} (G={g_size}, mode={mode}): {mm} score mismatches vs PyTorch FP32 reference"
    print(f"[PASS] QLI v7 FP32 ref: {label} (G={g_size}, mode={mode})", flush=True)


def run_qli_correctness(device: torch.device) -> None:
    # Covers both G=64 (rowsPerQSlot=1) and G=32 (rowsPerQSlot=2, totalRows=8 batched L0C flush)
    for g_size in (64, 32):
        _verify_qli_case(device, label="mode1_c1", g_size=g_size, q_lens=[8], k_lens=[4096], mode=1)
        _verify_qli_case(
            device,
            label="mode1_c2_varlen",
            g_size=g_size,
            q_lens=[8, 5],
            k_lens=[2048, 3072],
            mode=1,
            cmp_ratio=2,
            residuals=[0, 1],
        )
        _verify_qli_case(device, label="mode2_clustered", g_size=g_size, q_lens=[8], k_lens=[20480], mode=2)
        _verify_qli_case(
            device,
            label="mode2_dup_r11_leak",
            g_size=g_size,
            q_lens=[8],
            k_lens=[4096],
            mode=2,
            cand_override="dup_r11_leak",
        )
        _verify_qli_case(device, label="mode3_dense", g_size=g_size, q_lens=[8], k_lens=[4096], mode=3)


def run_fqlim_upstream_pytest(vllm_ascend_root: Path) -> None:
    test_file = (
        vllm_ascend_root
        / "tests"
        / "e2e"
        / "nightly"
        / "single_node"
        / "ops"
        / "singlecard_ops"
        / "test_fused_quant_lightning_indexer_manage.py"
    )
    if not test_file.is_file():
        raise FileNotFoundError(f"Upstream FQLIM pytest file not found: {test_file}")
    subprocess.run(["pytest", "-q", str(test_file)], check=True)


def main(argv: list[str] | None = None) -> int:
    ap = argparse.ArgumentParser(description="AscendC QLI v7 & FQLIM v1 correctness regression tests")
    ap.add_argument("--device", default="npu:0", help="Target NPU device (default: npu:0)")
    ap.add_argument("--vllm-ascend-root", type=Path, default=Path("/vllm-workspace/vllm-ascend"))
    ap.add_argument("--skip-fqlim-pytest", action="store_true", help="Run QLI FP32 reference checks only")
    args = ap.parse_args(argv)

    os.environ.setdefault("PYTORCH_NPU_ALLOC_CONF", "expandable_segments:True")
    device = torch.device(args.device)
    run_qli_correctness(device)
    if not args.skip_fqlim_pytest:
        run_fqlim_upstream_pytest(args.vllm_ascend_root)
    print("ALL_ASCENDC_CORRECTNESS_TESTS_PASSED", flush=True)
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
