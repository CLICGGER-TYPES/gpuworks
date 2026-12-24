# Qwen-Image-2.1-Turbo

## Ascend 910B · 单机四卡 TP4

选择 `bf16-vllm-omni-ascend-910b-32g-tp4`。每卡至少 32 GiB，调度预留 28 GiB，实际占用随请求变化。DiT 采用 BF16 TP4，文本编码器每卡各加载一份。启用 VAE 分块降低解码显存。仅验证了 32 GiB 910B4。

- Turbo 固定 8 步，使用 `true_cfg_scale=1.0`，不要传入标准版的步数。
- 确认部署节点能读取完整权重目录，包括 `model_index.json`、文本编码器、Transformer 和 VAE。旧的存储记录可能指向失效路径。
- 用 `/health` 检查就绪状态。关闭聊天类主动探测。旧模型若只配置了图片编辑，请在部署前检查模型推理配置，同时启用文生图和图片编辑。
- 请求的 `model` 填部署对外服务名。宽高取 32 的倍数，建议先用单张 1024×1024。多参考图和并发会增加显存占用，本次仅验证单请求、最多一张参考图。
- [v0.32.0 管线](https://github.com/vllm-project/vllm-omni/blob/v0.32.0/vllm_omni/diffusion/models/qwen_image_21/pipeline_qwen_image_21.py#L457) 的文本编码上限为 8192 token。超长提示词请先精简。
- 在下例中设置网关根地址 `URL`、密钥 `KEY` 和服务名 `MODEL`。两个接口都同步返回 Base64 图片。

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

### GPUWorks 网关实测

2026-12-24，ARM64，910B4 × 4，驱动 26.0.RC1。并发 1，每次一张，seed 42，8 步。计时从发送请求到收完响应，包含网络传输，不含客户端 Base64 解码。预热一次 1024×1024 文生图后按表中顺序测量，其他尺寸包含首次切换开销。单卡最高显存采样值 26.12 GiB，采样可能遗漏瞬时峰值。

| 请求 | 输出尺寸 | 次数 | 平均耗时（秒/张） |
|---|---|---:|---:|
| 文生图 | 1024x1024 | 3 | 4.63 |
| 文生图 | 1280x704 | 1 | 3.92 |
| 文生图 | 704x1280 | 1 | 4.11 |
| 文生图 | 512x512 | 2 | 1.46 |
| 编辑 1 | 1024x1024 | 1 | 17.33 |
| 编辑 2 | 1024x1024 | 1 | 6.12 |
| 文生图 | 2048x2048 | 1 | 17.61 |
| 大图后复查 | 1024x1024 | 1 | 4.88 |

- ModelScope `Qwen/Qwen-Image-2.1-Turbo@4954d69c119759f085aa36bd5e66e27647cdee60`
- `quay.io/ascend/vllm-omni:v0.32.0@sha256:4187ff38fd08b8a5370a49b6ce63842d836dae838e8ea18d38cc8d735dc38ec8`
- [vLLM-Omni NPU](https://github.com/vllm-project/vllm-omni/blob/main/recipes/Qwen/Qwen-Image-2.1-NPU.md) · [Qwen Research License](https://huggingface.co/Qwen/Qwen-Image-2.1-Turbo/blob/main/LICENSE)
