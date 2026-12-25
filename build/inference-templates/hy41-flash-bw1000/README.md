# Hy4.1-Flash on Hygon BW1000 Runtime Patch Recipe

## Output

Builds the deterministic runtime overlay archive:

- `internal/server/inferencecatalog/seed/catalog/models/tencent/hy4.1-flash/assets/hy41-flash-bw1000.tar.gz`

## Target Specs

Used by the Hygon BW1000 specs of `tencent/hy4.1-flash`:

- `w4a8-sglang-hygon-bw-tp8-dfly21` (8-card BF16 KV + DFly2.1 + CPU Engram)
- `w4a8-sglang-hygon-bw-tp8-dfly21-fp8kv` (8-card Native 1M FP8 LUT KV + DFly2.1 + CPU Engram)
- `w4a8-sglang-hygon-bw-tp4-dfly21` (4-card BF16 KV + DFly2.1 + CPU Engram)

## Rebuild and Check

```bash
python3 build/inference-templates/hy41-flash-bw1000/build.py
python3 build/inference-templates/hy41-flash-bw1000/build.py --check
python3 -m unittest discover -s build/inference-templates/hy41-flash-bw1000 -p 'test_*.py'
```

## Verification

Verified on 8 x Hygon BW1000 (gfx936, 64 GiB HBM2e per card) and 4 x Hygon BW1000 using `gpuworks/gpuworks-runner:dtk26.04-sglang0.5.23-r5` on 2026-12-24 (including pristine image overlay idempotency, DFly2.1 speculative decoding with logit correction and confidence head, multimodal vision, reasoning/tool calling, 4K-64K NIAH, GSM8K-100 accuracy, and multi-concurrency decode/prefill throughput).
