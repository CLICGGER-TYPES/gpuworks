# Muse Glimmer 1.5 vLLM 0.34.0 Runtime Patch for PPU-ZW810E

## Output

Builds the deterministic runtime asset archive:

- `internal/server/inferencecatalog/seed/catalog/models/meta-models/muse-glimmer-1.5-30b/assets/muse-glimmer-1.5-vllm.tar.gz`

Unpacked to `/opt/gpuworks/muse-glimmer-1.5-vllm` and applied once before engine start via:

```yaml
pre_start_argv:
- python3
- /opt/gpuworks/muse-glimmer-1.5-vllm/apply.py
```

## Target model and specs

Used by the PPU-ZW810E vLLM 0.34.0 specs of `meta-models/muse-glimmer-1.5-30b`:

- `bf16-vllm-ppu-810e-dflash2` (1 or 2 × PPU-ZW810E, BF16 + DFlash-2 speculative decoding)
- `bf16-vllm-ppu-810e` (1 or 2 × PPU-ZW810E, BF16, 1M context baseline)

## What it patches

Base runner image `swr.cn-southwest-2.myhuaweicloud.com/gpuworks/gpuworks-runner:hggc13.0-vllm0.34.0-r1` ships vLLM commit `62d4bc3c7e33b1b6c906e233e6af2d3506c482ca`, which includes Muse Glimmer 1.0 and DFlash-2 support but predates Muse Glimmer 1.5 fixes from upstream PR `zixi-qi/vllm` (`07131eeac9`). This bundle backports three files with strict SHA-256 pre/post verification and idempotent re-entry:

1. `vllm/model_executor/models/muse_glimmer.py` (`muse_glimmer.py.patch`): adds Muse Glimmer 1.5 `use_ij_pos_encoding` image positional encoding, `video_compression_ratio` and chunked vision encoding, plus a small vLLM 0.34 compatibility shim for `_get_effective_mm_processor_kwargs` on `MuseGlimmerProcessingInfo`.
2. `vllm/reasoning/muse_reasoning_parser.py` (`muse_reasoning_parser.py.patch`): surfaces `to=commentary` messages as regular assistant content and accurately counts `to=self` reasoning tokens in `completion_tokens_details.reasoning_tokens`.
3. `vllm/tool_parsers/muse_glimmer_tool_parser.py` (`muse_glimmer_tool_parser.py.patch`): preserves `to=commentary` content alongside tool calls in both streaming and non-streaming responses.

## Rebuild and test

Run from the repository root:

```sh
python3 build/inference-templates/muse-glimmer-1.5-ppu-810e/build.py
python3 -B -m unittest discover -s build/inference-templates/muse-glimmer-1.5-ppu-810e -p 'test_*.py'
python3 build/inference-templates/muse-glimmer-1.5-ppu-810e/build.py --check
```

## Validation

Validated on 1 × and 2 × T-Head PPU-ZW810E (96 GiB HBM3 per card, SM 8.0) with `swr.cn-southwest-2.myhuaweicloud.com/gpuworks/gpuworks-runner:hggc13.0-vllm0.34.0-r1` on 2026-12-20, covering DFlash-2 speculative decoding, 1M / 256K context KV cache planning, prefix caching, tool calling with `to=commentary`, reasoning token counting, and 1.5 multimodal image understanding.
