# Qwen-Image-2.1 真武 M890P 单卡文生图

`model.yaml` 是可直接导入的 GPUWorks 模板。在 `qwen/qwen-image-2.1` 下添加
`bf16-sglang-ppu-m890p-single-gpu`，保留已有的 NVIDIA 和 ZW810E 档位。

## 导入与部署

1. 在一台真武 M890P 节点上准备已有的 ASLLM 2.2.0 镜像和 Qwen/Qwen-Image-2.1 完整权重。
   YAML 中的 `docker.io/library/asllm` 是本地镜像名。请事先导入镜像，或使用站点仓库。
   如果站点使用自己的镜像仓库，请先将 `image` 改为相同镜像在站点内的完整引用。
2. 在 GPUWorks 的“推理模板”中选择“导入”，上传 `model.yaml`。选择单机单卡，使用 SGLang Diffusion。
   GPUWorks 会填写模型挂载路径、监听地址和分配的端口。
3. 用 `POST /v1/images/generations` 发送文生图请求。默认 `output_format` 为 `png`，
   `response_format` 为 `b64_json`。PNG 可以保留透明通道，避免带透明度的输出保存成 JPEG 时失败。

单机启动使用 `NCCL_SOCKET_IFNAME=lo` 和 `GLOO_SOCKET_IFNAME=lo`。需要排查通信初始化时，
可临时加 `NCCL_DEBUG=INFO`，排查后移除。每卡 42 GiB 启动预算沿用同一权重的单卡估算。

## 验证范围

2026-11-26 的单卡部署记录显示，真武 M890P 使用下列镜像手动启动 SGLang，并成功生成 PNG 图片。
现场使用 SGLang 0.5.18，镜像标签为
`asllm:2.2.0-pytorch2.13.0-ubuntu24.04-sail2.2.0-cuda13.0-sglang0.5.18-vllm0.27.0-py312`。
现场权重版本和镜像摘要未记录。导入模板使用 GPUWorks 现有 Qwen-Image-2.1 的权重版本，
尚待在上述硬件上重新验证完整导入和推理过程。
