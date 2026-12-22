# Ovis2.5 PPU tokenizer overlay

## Output

Builds the deterministic tokenizer overlay archive committed to both built-in
Ovis2.5-9B catalog templates:

- `internal/server/inferencecatalog/seed/catalog/models/ath-maas/ovis2.5-9b/assets/ovis2.5-tokenizer-overlay.tar.gz`
- `internal/server/inferencecatalog/seed/catalog/models/ath-maas/ovis2.5-9b-ppu/assets/ovis2.5-tokenizer-overlay.tar.gz`

Unpacked to `/opt/gpuworks/ovis2.5-tokenizer` and executed via `pre_start_argv`
before vLLM starts.

## Target models and specs

Used by the PPU vLLM specs of both Ovis2.5-9B catalog entries:

- `ath-maas/ovis2.5-9b`: `bf16-vllm-ppu-d73b2283`
- `ATH-MaaS/Ovis2.5-9B-ppu`: `bf16-vllm-ppu-d73b2283-alias`

The checkpoint's `tokenizer_config.json` ships an empty `extra_special_tokens`
mapping (`{}`), which causes Transformers 5 in `hggc13.0-vllm0.23.0-r2` to omit
the eight required Ovis special tokens during `Ovis2_5Processor` startup. The
overlay creates a writable `/tmp/gpuworks-ovis2.5-model` view that symlinks all
unchanged top-level files from the read-only `${GPUWORKS_MODEL_PATH}` mount and
writes only the repaired `tokenizer_config.json`.

## Rebuild and test

Run from the repository root:

```sh
python3 build/inference-templates/ovis2.5-tokenizer-overlay/build.py
python3 build/inference-templates/ovis2.5-tokenizer-overlay/build.py --check
CGO_ENABLED=0 go test -count=1 ./internal/server/inferencecatalog/seed/... -run TestOvis25
```

## Validation

Validated on 1 × T-Head PPU-ZW810E (96 GiB HBM3) with
`gpuworks/gpuworks-runner:hggc13.0-vllm0.23.0-r2` (startup, `/health`, text chat,
and multimodal image chat) on 2026-12-23.
