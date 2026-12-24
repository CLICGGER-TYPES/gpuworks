# YOLOX-S (Apache-2.0)

YOLOX-S is Megvii's anchor-free real-time object detector (9M parameters, 80 COCO classes, 640×640 input) released under the permissive **Apache-2.0** license. This template wraps YOLOX-S as a pure-PyTorch `callable` service reusing existing `gpuworks-runner` images across NVIDIA, T-Head PPU, and Ascend 910B.

## API Usage

This template declares custom HTTP routes reachable via both the shared `/v1` gateway and the per-deployment `/serve/<served-name>/` address.

### 1. Object Detection (`multipart/form-data`)

```bash
# Shared /v1 gateway
curl -X POST "$GPUWORKS_URL/v1/detect" \
  -H "Authorization: Bearer $GPUWORKS_API_KEY" \
  -F "model=yolox-s" \
  -F "file=@sample.jpg" \
  -F "conf=0.25" \
  -F "iou=0.45"

# Deployment address (no model field required)
curl -X POST "$GPUWORKS_URL/serve/yolox-s/detect" \
  -H "Authorization: Bearer $GPUWORKS_API_KEY" \
  -F "file=@sample.jpg"
```

### 2. Object Detection (JSON Base64)

```bash
curl -X POST "$GPUWORKS_URL/v1/detect" \
  -H "Authorization: Bearer $GPUWORKS_API_KEY" \
  -H "Content-Type: application/json" \
  -d "{\"model\":\"yolox-s\",\"image\":\"$(base64 -w0 sample.jpg)\",\"conf\":0.25}"
```

### 3. List Classes

```bash
curl "$GPUWORKS_URL/serve/yolox-s/classes" \
  -H "Authorization: Bearer $GPUWORKS_API_KEY"
```
