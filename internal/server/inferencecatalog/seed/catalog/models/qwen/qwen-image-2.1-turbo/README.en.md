# Qwen-Image-2.1-Turbo

## Ascend 910B · Single-node TP4

Select `bf16-vllm-omni-ascend-910b-32g-tp4`. Each of four NPUs needs at least 32 GiB. Scheduling reserves 28 GiB per device. Actual consumption depends on the request. The BF16 DiT uses TP4, the text encoder is replicated, and VAE tiling reduces decode memory. Only 32 GiB 910B4 cards were tested.

- Turbo uses its fixed 8-step schedule with `true_cfg_scale=1.0`. Omit the base step count.
- Verify that the node sees the complete checkpoint, including `model_index.json`, text encoder, transformer and VAE. Old storage records may refer to missing paths.
- Use `/health` for readiness and disable active chat probes. For an existing edit-only model, enable both generation and editing in its inference settings before deployment.
- Use the deployed service name for `model`. Choose multiples of 32 for both dimensions. Start with a single 1024×1024 output. Concurrent requests and extra references consume more memory. Tests used one request at a time with at most one reference.
- The [v0.32.0 pipeline](https://github.com/vllm-project/vllm-omni/blob/v0.32.0/vllm_omni/diffusion/models/qwen_image_21/pipeline_qwen_image_21.py#L457) has an 8192-token text encoding limit. Shorten long prompts before submitting.
- Set `URL` to the gateway root, `KEY` to an API key and `MODEL` to the served name. Both endpoints return Base64 images synchronously.

```bash
set -o pipefail
curl -fsS "$URL/v1/images/generations" -H "Authorization: Bearer $KEY" \
  -H 'Content-Type: application/json' \
  -d "$(jq -nc --arg model "$MODEL" '{model:$model,prompt:"A ceramic teapot on a wooden table",size:"1024x1024",seed:42,response_format:"b64_json",true_cfg_scale:1.0}')" \
  | jq -er '.data[0].b64_json' | base64 -d > teapot.png

curl -fsS "$URL/v1/images/edits" -H "Authorization: Bearer $KEY" \
  -F "model=$MODEL" -F image=@teapot.png -F 'prompt=Change the teapot to blue' \
  -F size=1024x1024 -F output_format=png -F response_format=b64_json -F seed=42 -F true_cfg_scale=1.0 \
  | jq -er '.data[0].b64_json' | base64 -d > blue.png
```

### GPUWorks gateway benchmark

2026-12-24, ARM64, 4 × 910B4, driver 26.0.RC1. Concurrency 1, one image per request, seed 42, 8 steps. Latency includes response transfer but excludes client-side Base64 decoding. After one 1024×1024 generation warmup, requests ran in table order. Other sizes include first-use overhead. The highest sampled per-card usage was 26.12 GiB. Sampling can miss transient peaks.

| Request | Output | Count | Mean seconds/image |
|---|---|---:|---:|
| Generation | 1024x1024 | 3 | 4.63 |
| Generation | 1280x704 | 1 | 3.92 |
| Generation | 704x1280 | 1 | 4.11 |
| Generation | 512x512 | 2 | 1.46 |
| Edit 1 | 1024x1024 | 1 | 17.33 |
| Edit 2 | 1024x1024 | 1 | 6.12 |
| Generation | 2048x2048 | 1 | 17.61 |
| Post-2K generation | 1024x1024 | 1 | 4.88 |

- ModelScope `Qwen/Qwen-Image-2.1-Turbo@4954d69c119759f085aa36bd5e66e27647cdee60`
- `quay.io/ascend/vllm-omni:v0.32.0@sha256:4187ff38fd08b8a5370a49b6ce63842d836dae838e8ea18d38cc8d735dc38ec8`
- [vLLM-Omni NPU](https://github.com/vllm-project/vllm-omni/blob/main/recipes/Qwen/Qwen-Image-2.1-NPU.md) · [Qwen Research License](https://huggingface.co/Qwen/Qwen-Image-2.1-Turbo/blob/main/LICENSE)
