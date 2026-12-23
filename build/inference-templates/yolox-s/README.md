# YOLOX-S Callable Runtime Asset Recipe

- **Output**: `internal/server/inferencecatalog/seed/catalog/models/megvii/yolox-s/assets/gpuworks-yolo-runtime.tar.gz`
- **Target model and specs**: `megvii/yolox-s` (`fp32-callable-nvidia-ampere`, `fp32-callable-ppu`, `fp32-callable-ascend-910b`)
- **Rebuild**:
  ```bash
  python3 build/inference-templates/yolox-s/build.py --update-manifest
  python3 build/inference-templates/yolox-s/build.py --check
  python3 -m unittest discover -s build/inference-templates/yolox-s -p 'test_*.py'
  ```
- **License**: Apache-2.0 (pure-PyTorch YOLOX-S implementation with stdlib HTTP server; paired with Apache-2.0 weights `iic/cv_cspnet_image-object-detection_yolox` on ModelScope and `RomDev2/yolox-small` on Hugging Face).
- **Verified hardware (2026-12-23)**:
  - NVIDIA RTX 3090 with `gpuworks/gpuworks-runner:cuda13.0-vllm0.34.0-r1` (`POST /v1/detect` multipart & JSON Base64, `POST /serve/<name>/detect`, `GET /classes`, 15 COCO detections, 9.80 ms steady-state inference).
  - T-Head PPU-ZW810E with `gpuworks/gpuworks-runner:hggc13.0-vllm0.23.0-r2` (same endpoints, 15 identical detections, 8.72 ms steady-state inference).
  - Ascend 910B4 with `gpuworks/gpuworks-runner:cann9.2-910b-vllm0.30.0rc2-r1` (same endpoints, 15 identical detections, 13.84 ms steady-state inference).
