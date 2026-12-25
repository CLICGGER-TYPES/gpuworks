# Hy4.1-Flash on Hygon K100_AI (gfx928) Runtime Patch Recipe

## Output

Builds the deterministic runtime overlay archive:

- `internal/server/inferencecatalog/seed/catalog/models/tencent/hy4.1-flash/assets/hy41-flash-k100.tar.gz`

## Target Specs

Used by the Hygon K100_AI specs of `tencent/hy4.1-flash`:

- `w4a8-sglang-hygon-k100ai-tp4-dfly21` (4-card BF16 538K KV + DFly2.1 + V4 Grouped INT8-MFMA W4A8 MoE + CPU Engram)
- `w4a8-sglang-hygon-k100ai-tp4-dfly21-fp8kv` (4-card Native 847K FP8 LUT KV + DFly2.1 + V4 Grouped INT8-MFMA W4A8 MoE + CPU Engram)
- `w4a8-sglang-hygon-k100ai-tp4-throughput` (4-card BF16 465K KV + High-Concurrency No-DFly `max_bs=64` + V4 Grouped INT8-MFMA W4A8 MoE + CPU Engram)

## Rebuild and Check

```bash
python3 build/inference-templates/hy41-flash-k100/build.py
python3 build/inference-templates/hy41-flash-k100/build.py --check
python3 -m unittest discover -s build/inference-templates/hy41-flash-k100 -p 'test_*.py'
```

## Verification

Verified on 4 x Hygon K100_AI (`gfx928`, 64 GiB HBM2e per card, PCIe topology) using `gpuworks/gpuworks-runner:dtk26.04-sglang0.5.23-r5` on 2026-12-25:

- **Zero-workspace Online Flash Sparse MLA Prefill (`gfx928`)**: BF16 KV (`max_diff=1.22e-4`) and 256-entry L1-LUT Packed FP8 KV (`max_diff=3.91e-3`) with native `attn_sink` and `topk_length` early stop.
- **V4 Grouped INT8-MFMA W4A8 MoE (`hcu_k100_w4a8_moe.py`)**: lock-free 1-launch expert bucketing (`BLOCK_T=512`, runtime `max_slot`, explicit `-1` overflow sentinel), coalesced INT8 activation loads, in-register nibble unpacking into `gfx928` hardware INT8 MFMA, and active-only fused SiLU-mul-clamp + per-token INT8 quantization (`max_diff=1.46e-3` vs PyTorch ref).
- **End-to-end validation**: DFly2.1 (`draft=6` and `draft=8`), No-DFly C=64 (`834.1 tok/s` steady peak), 538K BF16 / 847K FP8 LUT KV pools, GSM8K-100 (`96%` BF16 / `94%` FP8), multimodal vision (`4/4`), reasoning (`2/2`), tool calling (`3/3`), executable Python code (`3/3`), and 4K-64K NIAH (`5/5`).
