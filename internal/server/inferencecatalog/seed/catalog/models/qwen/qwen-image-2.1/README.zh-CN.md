# Qwen-Image-2.1

## GPUWorks 实测性能

### ZW810E · 仅 hggc13.0-sglang0.5.13-r3 · 启动时安装 Diffusers 补丁（`bf16-sglang-diffusers-ppu-zw810e`） · PPU-ZW810E × 1（96.0 GiB/卡）

测量记录日期 2026-12-07（UTC+8）。引擎 `callable`（镜像版本标注 `0.5.13`），镜像 `swr.cn-southwest-2.myhuaweicloud.com/gpuworks/gpuworks-runner:hggc13.0-sglang0.5.13-r3`，运行时镜像 ID `sha256:e784122122928e38ae747911079d225cf7ab31b978e20685984ffc74c9e86aa0`。部署并行度为 `TP=1`。

权重来自 ModelScope 的 `Qwen/Qwen-Image-2.1`。记录的权重版本为 `45ee13449c69`。请求经 GPUWorks 网关发送。正式测量前先预热一次。

图像编辑（384 × 384 输入图，每次 1 张）
实测输出分辨率 `1024x1024`。

| 客户端并发 | 有效请求 | 端到端延迟 P50 | 整体吞吐 | 端到端延迟均值 | 端到端延迟最大值 | 整组墙钟时间 |
| ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| 1 | 3 | 49.138 秒 | 0.020 请求/秒 | 49.466 秒 | 50.950 秒 | 148.424 秒 |

正式测量中并发 1 发起 3 个，有效 3 个。各组失败及排除均为 0，预热请求单独执行。P50 基于表中的少量样本。

## Ascend 910B · 单机四卡 TP4

选择 `bf16-vllm-omni-ascend-910b-32g-tp4`。每卡至少 32 GiB，调度预留 28 GiB，实际占用随请求变化。DiT 采用 BF16 TP4，文本编码器每卡各加载一份。启用 VAE 分块降低解码显存。仅验证了 32 GiB 910B4。

- 标准版测试显式指定 `num_inference_steps=40`。直接调用 API 时也请显式传入，避免引擎默认步数改变耗时。
- 确认部署节点能读取完整权重目录，包括 `model_index.json`、文本编码器、Transformer 和 VAE。旧的存储记录可能指向失效路径。
- 用 `/health` 检查就绪状态。关闭聊天类主动探测。旧模型若只配置了图片编辑，请在部署前检查模型推理配置，同时启用文生图和图片编辑。
- 请求的 `model` 填部署对外服务名。宽高取 32 的倍数，建议先用单张 1024×1024。多参考图和并发会增加显存占用，本次仅验证单请求、最多一张参考图。
- [v0.32.0 管线](https://github.com/vllm-project/vllm-omni/blob/v0.32.0/vllm_omni/diffusion/models/qwen_image_21/pipeline_qwen_image_21.py#L457) 的文本编码上限为 8192 token。超长提示词请先精简。
- 只提高 `true_cfg_scale` 不会自动启用引导。需要同时传入负向提示词 `negative_prompt` 且将 `true_cfg_scale` 设为大于 1，此时算力和显存需求会增加。
- 编辑质量提示：茶壶改色样例中，标准版同时改变了背景纹理。调整提示词、改为 20 步或加入负向提示词均未消除变化。需要保留背景时建议先对比 Turbo 并检查成图。
- 在下例中设置网关根地址 `URL`、密钥 `KEY` 和服务名 `MODEL`。两个接口都同步返回 Base64 图片。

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

### GPUWorks 网关实测

2026-12-24，ARM64，910B4 × 4，驱动 26.0.RC1。并发 1，每次一张，seed 42，40 步。计时从发送请求到收完响应，包含网络传输，不含客户端 Base64 解码。预热一次 1024×1024 文生图后按表中顺序测量，其他尺寸包含首次切换开销。单卡最高显存采样值 26.12 GiB，采样可能遗漏瞬时峰值。

| 请求 | 输出尺寸 | 次数 | 平均耗时（秒/张） |
|---|---|---:|---:|
| 文生图 | 1024x1024 | 3 | 15.84 |
| 文生图 | 1280x704 | 1 | 13.53 |
| 文生图 | 704x1280 | 1 | 13.39 |
| 文生图 | 512x512 | 2 | 4.44 |
| 编辑 1 | 1024x1024 | 1 | 29.87 |
| 编辑 2 | 1024x1024 | 1 | 18.17 |
| 文生图 | 2048x2048 | 1 | 71.12 |
| 大图后复查 | 1024x1024 | 1 | 16.30 |

- ModelScope `Qwen/Qwen-Image-2.1@45ee13449c69593e1b7a10d7d1cba830c7ada657`
- `quay.io/ascend/vllm-omni:v0.32.0@sha256:4187ff38fd08b8a5370a49b6ce63842d836dae838e8ea18d38cc8d735dc38ec8`
- [vLLM-Omni NPU](https://github.com/vllm-project/vllm-omni/blob/main/recipes/Qwen/Qwen-Image-2.1-NPU.md) · [Qwen Research License](https://huggingface.co/Qwen/Qwen-Image-2.1/blob/main/LICENSE)
