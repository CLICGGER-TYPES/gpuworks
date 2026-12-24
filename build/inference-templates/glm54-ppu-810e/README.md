# GLM-5.4 SGLang Runtime Adapter for T-Head PPU-ZW810E (SM 8.0)

## Output

Builds the deterministic runtime asset archive:

- `internal/server/inferencecatalog/seed/catalog/models/zai-org/glm-5.4/assets/glm54-ppu-sm80.tar.gz`

Unpacked to `/opt/gpuworks/glm54-ppu-sm80` and activated via `PYTHONPATH: /opt/gpuworks/glm54-ppu-sm80`.

## Target model and specs

Used by all four PPU-ZW810E SGLang specs of `zai-org/glm-5.4` (744B MoE LoopLM, shared 365 GiB W4A8 checkpoint `gpuworks/GLM-5.4-Channel-INT4-w4a8` for W4A8 specs, official 726.69 GiB MXFP8 checkpoint `ZhipuAI/GLM-5.4` for full-8-bit INT8 spec, plus optional `Inferact/GLM-5.4-DFlash2` drafter):

- `w4a8-sglang-ppu-810e-tp8-dflash2`
- `w4a8-sglang-ppu-810e-tp16-dflash2`
- `int8-sglang-ppu-810e-tp16-dflash2`
- `w4a8-sglang-ppu-810e-dep16`

## What it does

1. **EP-filtered streaming loader (`GPUWORKS_GLM54_PPU_ADAPTER=1`) for both `compressed-tensors` W4A8 and MXFP8 (`1x32 UE8M0`) checkpoints**:
   - Patches both `safetensors_weights_iterator` and SGLang 1.0.0's `buffered_multi_thread_safetensors_weights_iterator` to skip non-local routed experts (matching `weight`, `weight_scale_inv`, `weight_packed`, `weight_scale`, `weight_shape`) before `safe_open.get_tensor()`, reducing per-rank disk/NFS I/O and mmap traffic by `ep_size` (8x/16x).
   - Rewrites `quantization_config` in memory from `mxfp8` or `compressed-tensors` to `w8a8_int8` while separating physical target layers (`0..77`) from NextN MTP (`78`) using physical LoopLM layer counts rather than expanded depth (`106`).
   - For **`gpuworks/GLM-5.4-Channel-INT4-w4a8`** (`compressed-tensors` `pack-quantized` INT4 routed experts + `int-quantized` INT8 dense layers): unpacks local routed experts bit-exactly on GPU via `w_packed.contiguous().view(torch.uint8) ^ 0x88` (unsigned `q+8` LSB-first -> signed 2's-complement LSB-first `uint8`) with BF16->FP32 `weight_scale`, and dequantizes dense/attention/DSA/shared-expert INT8 weights on GPU to BF16 (`acblas` Tensor Cores).
   - For official **`ZhipuAI/GLM-5.4` MXFP8**: converts dense/attention/DSA-indexer/shared-expert linear layers to BF16 (`GPUWORKS_GLM54_PPU_BF16_DENSE=1`, running on `acblas` BF16 Tensor Cores, 2.5x–4.6x faster than SM 8.0 INT8 dense at M=1..64), and converts local routed MoE experts on GPU to symmetric per-channel INT8 (`GPUWORKS_GLM54_PPU_MOE_MODE=int8`) or MSE-clipped per-channel signed INT4 (`GPUWORKS_GLM54_PPU_MOE_MODE=w4a8`).
   - Preprocesses W4A8 routed expert weights once per physical LoopLM layer via `deep_gemm.preprocess_a8w4_weight` and dispatches through PPU DeepGEMM INT8xINT4 grouped GEMM kernels.
2. **DFlash-2 speculative decoding compatibility (`Inferact/GLM-5.4-DFlash2`)**:
   - Normalizes Speculators-format `DFlash2DraftModel` configs (`transformer_layer_config` -> `qwen3` + `dflash_config`).
   - Performs bit-exact 4x GQA KV-head expansion (`12` -> `48` KV heads for `96` Q heads) at draft load time so `DFlashAttention` divides `TP16` (3 KV heads/rank) and `TP8` (6 KV heads/rank) cleanly.
   - Captures the final effective layer (`self.end_layer`, layer 106) before `final_norm` in `Glm5NextModel.forward` so all five `aux_hidden_state_layer_ids` (`[82, 88, 94, 100, 106]`) are supplied to `fc.weight`.

## Verification

Verified on 2026-12-24 on 8x and 16x T-Head PPU-ZW810E (96 GiB HBM3) with `swr.cn-southwest-2.myhuaweicloud.com/gpuworks/gpuworks-runner:hggc13.3-sglang1.0.0-r1`:

- **Shared 365 GiB `gpuworks/GLM-5.4-Channel-INT4-w4a8` + `Inferact/GLM-5.4-DFlash2` on 8x PPU-ZW810E (`w4a8-sglang-ppu-810e-tp8-dflash2`)**: 55.40 + 0.75 GB/card, 245–274 s weight load over NFS, 250,240-token BF16 KV pool, 122.1 tok/s math reasoning (74.14 tok/s 4-scene thinking mean, `spec_accept_length=5.175`), 20/20 (100%) GSM8K/math eval, 2/2 parallel tool calling, multimodal vision PASS, 32K cold prefill 2,069.9 tok/s (23.7x warm prefix speedup).
- **Official 726.69 GiB `ZhipuAI/GLM-5.4` MXFP8 + `Inferact/GLM-5.4-DFlash2` on local NVMe**:
  - `w4a8-sglang-ppu-810e-tp8-dflash2` (8 GPUs): 126.1 s weight load, 100.13 tok/s single-stream mean (129.03 tok/s coding, 152.93 tok/s peak, `accept_len` up to 7.28), 334.18 tok/s at C=8, 32K–128K NIAH PASS, 29/30 math eval.
  - `w4a8-sglang-ppu-810e-tp16-dflash2` (16 GPUs): 105.7 s weight load, 97.90 tok/s single-stream mean (130.92 tok/s coding, 162.74 tok/s peak), 32K–256K NIAH PASS (46.0x warm prefix speedup), 30/30 math eval.
  - `int8-sglang-ppu-810e-tp16-dflash2` (16 GPUs): 123.6 s weight load, 84.50 tok/s single-stream mean, 32K–128K NIAH PASS, 29/30 math eval.
  - `w4a8-sglang-ppu-810e-dep16` (16 GPUs): 108.5 s weight load, 1,673.4 tok/s at C=160, 2,162.1 tok/s at C=224.
  - MTP EAGLE (`2/1/3`, 16 GPUs W4A8): 45.48 tok/s single-stream mean (`accept_len` 1.88–2.40), confirming NextN layer-78 loading works end to end.

## Rebuild and test

Run from the repository root:

```sh
python3 build/inference-templates/glm54-ppu-810e/build.py
python3 -B -m unittest discover -s build/inference-templates/glm54-ppu-810e -p 'test_*.py'
python3 build/inference-templates/glm54-ppu-810e/build.py --check
```
