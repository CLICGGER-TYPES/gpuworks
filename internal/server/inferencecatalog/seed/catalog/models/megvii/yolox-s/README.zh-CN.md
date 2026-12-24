# YOLOX-S（Apache-2.0）

YOLOX-S 是 Megvii 发布的无锚点（anchor-free）实时目标检测模型（9M 参数，COCO 80 类，640×640 输入），代码与权重均采用 **Apache-2.0** 许可（无 GPL/AGPL 限制）。本模板以纯 PyTorch `callable` 服务封装，复用平台已有 `gpuworks-runner` 镜像，支持 NVIDIA、平头哥 PPU 与昇腾 910B。

## 接口说明

本模板暴露自定义 HTTP 路由，同时支持**共享 `/v1` 网关**与**部署独立地址 `/serve/<服务名>/`**。

### 1. 目标检测（上传图片，`multipart/form-data`）

- 共享 `/v1` 地址（表单带 `model` 字段，或用 `X-GPUWorks-Model` 请求头）：

```bash
curl -X POST "$GPUWORKS_URL/v1/detect" \
  -H "Authorization: Bearer $GPUWORKS_API_KEY" \
  -F "model=yolox-s" \
  -F "file=@sample.jpg" \
  -F "conf=0.25" \
  -F "iou=0.45"
```

- 部署独立地址（无需传 `model` 字段）：

```bash
curl -X POST "$GPUWORKS_URL/serve/yolox-s/detect" \
  -H "Authorization: Bearer $GPUWORKS_API_KEY" \
  -F "file=@sample.jpg" \
  -F "conf=0.25"
```

### 2. 目标检测（JSON Base64）

```bash
curl -X POST "$GPUWORKS_URL/v1/detect" \
  -H "Authorization: Bearer $GPUWORKS_API_KEY" \
  -H "Content-Type: application/json" \
  -d "{\"model\":\"yolox-s\",\"image\":\"$(base64 -w0 sample.jpg)\",\"conf\":0.25}"
```

### 3. 查询支持类别

```bash
curl "$GPUWORKS_URL/serve/yolox-s/classes" \
  -H "Authorization: Bearer $GPUWORKS_API_KEY"
```
