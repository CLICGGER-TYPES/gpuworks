# Hy4-Flash on Hygon BW1000 Runtime Patch Recipe

## Output

Builds the deterministic runtime overlay archive:

- `internal/server/inferencecatalog/seed/catalog/models/tencent/hy4-flash/assets/hy4-flash-bw1000.tar.gz`

## Target Specs

Used by the Hygon BW1000 specs of `tencent/hy4-flash`:

- `w4a8-sglang-hygon-bw-tp8-dfly2` (8-card BF16 KV + DFly2 + Host DRAM HiCache)
- `w4a8-sglang-hygon-bw-tp8-dfly2-fp8kv` (8-card Packed FP8 E4M3 KV + DFly2)
- `w4a8-sglang-hygon-bw-tp4-dfly2` (4-card HBM-resident FP8-Engram + DFly2)

## Rebuild and Check

```bash
python3 build/inference-templates/hy4-flash-bw1000/build.py
python3 build/inference-templates/hy4-flash-bw1000/build.py --check
python3 -m unittest discover -s build/inference-templates/hy4-flash-bw1000 -p 'test_*.py'
```

## Verification

Verified on 8 x Hygon BW1000 (gfx936, 64 GiB HBM2e per card) and 4 x Hygon BW1000 using `gpuworks/gpuworks-runner:dtk26.04-sglang0.5.23-r5` on 2026-12-24 (including pristine image overlay idempotency, multimodal vision, reasoning/tool calling, 4K-64K NIAH, GSM8K-100 accuracy, and multi-concurrency decode/prefill throughput).
