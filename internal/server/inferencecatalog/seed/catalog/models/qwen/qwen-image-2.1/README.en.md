# Qwen-Image-2.1

## GPUWorks benchmark results

### ZW810E · hggc13.0-sglang0.5.13-r3 only · Diffusers patch at startup (`bf16-sglang-diffusers-ppu-zw810e`) · PPU-ZW810E × 1 (96.0 GiB per device)

Measurement recorded on 2026-12-07 (UTC+8). Engine `callable` (image version label `0.5.13`), image `swr.cn-southwest-2.myhuaweicloud.com/gpuworks/gpuworks-runner:hggc13.0-sglang0.5.13-r3`, runtime image ID `sha256:e784122122928e38ae747911079d225cf7ab31b978e20685984ffc74c9e86aa0`. Deployment parallelism was `TP=1`.

Weights came from `Qwen/Qwen-Image-2.1` on ModelScope. The recorded weight revision was `45ee13449c69`. Requests went through the GPUWorks gateway. One warm-up request preceded measurement.

Image editing (one 384 × 384 reference image per request)
Observed output resolution `1024x1024`.

| Client concurrency | Valid requests | End-to-end latency p50 | End-to-end throughput | Mean end-to-end latency | Max end-to-end latency | Batch wall time |
| ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| 1 | 3 | 49.138 s | 0.020 req/s | 49.466 s | 50.950 s | 148.424 s |

In the measurement, concurrency 1 submitted 3 and kept 3. No requests failed or were excluded at these points. Warm-up ran separately. P50 summarizes the small samples shown in the table.

## Ascend 910B · Single-node TP4

Select `bf16-vllm-omni-ascend-910b-32g-tp4`. Each of four NPUs needs at least 32 GiB. Scheduling reserves 28 GiB per device. Actual consumption depends on the request. The BF16 DiT uses TP4, the text encoder is replicated, and VAE tiling reduces decode memory. Only 32 GiB 910B4 cards were tested.

- Set `num_inference_steps=40` explicitly to reproduce the benchmark. The server default may differ.
- Verify that the node sees the complete checkpoint, including `model_index.json`, text encoder, transformer and VAE. Old storage records may refer to missing paths.
- Use `/health` for readiness and disable active chat probes. For an existing edit-only model, enable both generation and editing in its inference settings before deployment.
- Use the deployed service name for `model`. Choose multiples of 32 for both dimensions. Start with a single 1024×1024 output. Concurrent requests and extra references consume more memory. Tests used one request at a time with at most one reference.
- The [v0.32.0 pipeline](https://github.com/vllm-project/vllm-omni/blob/v0.32.0/vllm_omni/diffusion/models/qwen_image_21/pipeline_qwen_image_21.py#L457) has an 8192-token text encoding limit. Shorten long prompts before submitting.
- To enable classifier-free guidance, supply a `negative_prompt` and set `true_cfg_scale` above 1. Allow for extra compute and memory.
- Editing caveat: the base model also changed the background texture in the teapot recoloring example. More specific instructions, 20 steps and a negative prompt did not eliminate the change. Compare Turbo and check the output when background fidelity matters.
- Set `URL` to the gateway root, `KEY` to an API key and `MODEL` to the served name. Both endpoints return Base64 images synchronously.

```bash
set -o pipefail
curl -fsS "$URL/v1/images/generations" -H "Authorization: Bearer $KEY" \
  -H 'Content-Type: application/json' \
  -d "$(jq -nc --arg model "$MODEL" '{model:$model,prompt:"A ceramic teapot on a wooden table",size:"1024x1024",seed:42,response_format:"b64_json",num_inference_steps:40}')" \
  | jq -er '.data[0].b64_json' | base64 -d > teapot.png

curl -fsS "$URL/v1/images/edits" -H "Authorization: Bearer $KEY" \
  -F "model=$MODEL" -F image=@teapot.png -F 'prompt=Change the teapot to blue' \
  -F size=1024x1024 -F output_format=png -F response_format=b64_json -F seed=42 -F num_inference_steps=40 \
  | jq -er '.data[0].b64_json' | base64 -d > blue.png
```

### GPUWorks gateway benchmark

2026-12-24, ARM64, 4 × 910B4, driver 26.0.RC1. Concurrency 1, one image per request, seed 42, 40 steps. Latency includes response transfer but excludes client-side Base64 decoding. After one 1024×1024 generation warmup, requests ran in table order. Other sizes include first-use overhead. The highest sampled per-card usage was 26.12 GiB. Sampling can miss transient peaks.

| Request | Output | Count | Mean seconds/image |
|---|---|---:|---:|
| Generation | 1024x1024 | 3 | 15.84 |
| Generation | 1280x704 | 1 | 13.53 |
| Generation | 704x1280 | 1 | 13.39 |
| Generation | 512x512 | 2 | 4.44 |
| Edit 1 | 1024x1024 | 1 | 29.87 |
| Edit 2 | 1024x1024 | 1 | 18.17 |
| Generation | 2048x2048 | 1 | 71.12 |
| Post-2K generation | 1024x1024 | 1 | 16.30 |

- ModelScope `Qwen/Qwen-Image-2.1@45ee13449c69593e1b7a10d7d1cba830c7ada657`
- `quay.io/ascend/vllm-omni:v0.32.0@sha256:4187ff38fd08b8a5370a49b6ce63842d836dae838e8ea18d38cc8d735dc38ec8`
- [vLLM-Omni NPU](https://github.com/vllm-project/vllm-omni/blob/main/recipes/Qwen/Qwen-Image-2.1-NPU.md) · [Qwen Research License](https://huggingface.co/Qwen/Qwen-Image-2.1/blob/main/LICENSE)
