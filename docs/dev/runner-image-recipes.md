# 推理镜像配方与上游来源

本文说明 GPUWorks Runner 如何从上游镜像或软件包形成，以及同版本的不同修订为何不能互相代替。矩阵固定每档的输入、架构、组件断言和目录可见性。推理权重由部署另行提供。

[matrix.yaml](../../build/runner-images/matrix.yaml) · [Runner README](../../build/runner-images/README.md) · [verify.sh](../../build/runner-images/verify.sh) · [catalog-seed.json](../../internal/server/imagecatalog/catalog-seed.json)

## 如何判断来源

- **矩阵构建**使用 `base` 和 `backend/Dockerfile.<engine>`。没有平台覆盖项时，取矩阵默认 `linux/amd64`、`linux/arm64`。表中的上游 tag 是配方入口，复现既有制品时需固定实际平台摘要。
- **预制制品**由 `artifact` 固定 GPUWorks 已发布的索引或平台摘要，当前流程原样分发。表中「上游输入」说明当初的父镜像，完整成品引用读矩阵。公开配方没有可核父镜像时明确标出。
- **宿主环境**走 `build/host-envs/build.sh`。

`catalog: false` 明确排除该档。生成器按引擎、框架档、芯片变体和架构选择当前版本，并保留内置模板仍引用的旧档。`manual_only: true` 的条目可在目录手选。目录中的镜像引用、仓库标签、组件检查、真机推理和 Web 验收各有自己的证据。

发布镜像统一使用仓库名 `gpuworks/gpuworks-runner`。目录的主引用见生成的 `image_ref`。预制项的 `artifact` 固定成品摘要。预制项显式声明 `registry_sources` 时，生成器以 `artifact` 所在仓库的版本标签为主引用，按声明列出备用源。空列表表示目录不提供备用源。普通构建和省略 `registry_sources` 的预制项使用 Docker Hub 上的 `gpuworks/gpuworks-runner` 作为主仓，并生成 Quay、SWR 备用源。例如，`cuda13.0-vllm0.34.0-r1` 的成品摘要固定在 Quay，但目录主引用使用 Docker Hub。

仅有矩阵配方的条目和历史测试候选单独标注。执行 `build.sh --only` 时传矩阵 ID。

下列各节记录 runner 配方与上游来源；完整、权威的当前条目清单以 [matrix.yaml](../../build/runner-images/matrix.yaml) 为准。平台栏用 `amd64`、`arm64` 表示 Linux，macOS 单独标注。

## NVIDIA CUDA

常规 CUDA vLLM 使用社区发行包，保留驱动 ABI。CUDA SGLang 直接继承官方基底的 Diffusion，构建末尾检查所需组件。V100 由独立 SM70 引擎覆盖。

| Runner 标签 | 平台 | 上游输入 | GPUWorks 改动 |
|---|---|---|---|
| `cuda13.0-vllm0.30.0-r4` | amd64, arm64 | `vllm/vllm-openai:v0.30.0` | 保留官方 CUDA、Torch 与 Mooncake，加入运维工具、DP/Ray 端口及 Mooncake 指标补丁。r4 带 `decord2==3.4.0`、`moviepy==2.2.1`，用于 ERNIE 视频输入。 |
| `cuda13.0-vllm0.33.0-r1` | amd64 | `vllm/vllm-openai:v0.33.0` | 预制 amd64。保留基底 Mooncake，补 decord2 与 MoviePy。 |
| `cuda13.0-vllm0.34.0-r1` | amd64 | `vllm/vllm-openai:v0.34.0` | 预制 amd64。保留基底 Mooncake CUDA 13，补 decord2 与 MoviePy；独立 arm64 发布件见下文。 |
| `cuda13.0-vllm-omni0.30.0-r4` | amd64, arm64 | `vllm/vllm-openai:v0.30.0` | 安装 Omni 0.30.0，约束 Transformers `<5.15` 和 Accelerate `1.12.0`，加 IndexTTS 前端和 VoxCPM，修参考音频设备。ARM 前端缺 `tn`。 |
| `cuda13.0-vllm-omni0.32.0-r2` | amd64, arm64 | `vllm/vllm-omni:v0.32.0` | 预制双架构，基于官方完整 Omni，加运行契约、IndexTTS 前端和 VoxCPM，r2 清理历史构建文件。 |
| `cuda13.0-vllm-omni0.34.0-r1` | amd64 | `vllm/vllm-openai:v0.34.0` | 矩阵只构建 amd64。装 Omni 0.34，约束 Accelerate、Transformers 和 Diffusers，将 OpenTelemetry 对齐到 1.45.2、对齐两个 OpenCV 包，只启用适用补丁。独立双架构制品走另一条配方。 |
| `cuda13.0-sglang0.5.21-r2` | amd64, arm64 | `lmsysorg/sglang:v0.5.21-cu130` | 保留基底自带的 Diffusion 及 CUDA/PyTorch ABI，加审计和运维工具，构建末尾执行 Diffusion 断言。 |
| `cuda13.0-sglang0.5.23-r2` | amd64, arm64 | `lmsysorg/sglang` | 预制双架构，保留原生 Diffusion 和上游加速依赖，r2 重写包含 SSH 主机密钥的历史层。`catalog: false`，默认镜像目录不收录。 |
| `cuda12.9-vllm0.31.0-r2` | amd64, arm64 | `vllm/vllm-openai:v0.31.0-cu129` | 保留官方 cu129 Torch/NCCL，按官方 cu129 索引换 `torchcodec==0.16.0+cu129`。应用 Mooncake 指标补丁，DP/Ray 端口补丁记录为不适用。 |
| `cuda12.9-sglang0.5.18-r2` | amd64, arm64 | `lmsysorg/sglang:v0.5.18-cu129` | 直接沿用基底的 Diffusion 和 cu129 依赖，构建末尾执行 Diffusion 断言。 |
| `cuda12.8-v100-vllm1cat1.5.1-r1` | amd64 | `nvidia/cuda:12.8.1-devel-ubuntu24.04` | 从 NVIDIA devel 基底安装锁定的 1Cat 1.5.1 wheel 与 Torch `2.10.0+cu128`，保留 nvcc 供 SM70 首次推理 JIT。（目录仅供手选） |
| `cuda12.8-v100-vllm1cat1.5.3-r1` | amd64 | `nvidia/cuda:12.8.1-devel-ubuntu24.04` | 沿用 SM70 配方，换独立校验的 1Cat `1.5.3+cu128` wheel。矩阵保留为兼容候选，`catalog: false`。 |
| `cuda12.8-systemone1.0-r1` | amd64 | `docker.io/library/ubuntu:24.04` | Ubuntu 24.04 上用 cu128 wheel 提供 CUDA 用户态，钉 Torch 2.9.1、Transformers 5.14.1 和 Laya 0.4.31，通过 callable adapter 服务。（目录仅供手选） |
| `cuda13.0-strata0.1.38-r5` | amd64 | `swr.cn-southwest-2.myhuaweicloud.com/gpuworks/strata@sha256:91e52d2b90644025682f5c35d45f7c13d1471c31ad32274f32af7646f37f354e` | 以 Strata 上游成品为基底，增加 PLE 的 GGUF 路径适配、`direct`／`mmap`／`ram` 选择和模型链接处理。预制制品，目录仅供手选。 |
| `cuda13.0-strata0.2.24-r3` | amd64 | `ghcr.io/niko1221/strata:0.2.24-cuda13` | 预制 amd64 制品，叠加 `build/strata-runner` 入口适配，矩阵固定成品摘要 `sha256:3022f279…`。目录仅供手选。 |
| `cuda13.2-flare0.5.3-r1` | amd64 | `ubuntu:24.04` + `NVIDIA/hyperflare-inference` v0.5.3 | 预制 amd64 制品，按 `build/flare-runner` 配方打包官方发布二进制，矩阵固定成品摘要 `sha256:89be3f30…`。目录仅供手选。 |
| `cuda13.0-basalt0.7.0-r1` | amd64 | `nvidia/cuda:13.0.3-runtime-ubuntu24.04` + `jesdga95/basalt` v0.7.0 | 预制 amd64 制品，按 `build/basalt-runner` 配方打包官方发布包，矩阵固定成品摘要 `sha256:51fd9f52…`。目录仅供手选。 |
| `cuda12.8-qwen4fast0.4.0-r1` | amd64 | `nvidia/cuda:12.8.1-runtime-ubuntu24.04` + `chenwainuo/qwen4_fast` v0.4.0 | 预制 amd64 制品，按 `build/qwen4fast-runner` 配方打包官方发布包，矩阵固定成品摘要 `sha256:0cdb8b09…`。目录仅供手选。 |
| `cuda12.8-sglang0.5.9-r1` | amd64, arm64 | 历史制品，父镜像未确认 | 矩阵固定 SWR 双架构成品摘要，沿用已发布的镜像层。 |
| `cuda12.8-vllm0.17.1-r1` | amd64, arm64 | 历史制品，父镜像未确认 | 矩阵固定 SWR 双架构成品摘要，沿用已发布的镜像层。 |
| `cuda12.9-sglang0.5.19-r1` | amd64, arm64 | 历史制品，父镜像未确认 | 矩阵固定 SWR 双架构成品摘要，沿用已发布的镜像层。 |

## 华为昇腾 CANN

短名 910B、A3、310P 和 950 对应各自的上游变体。vLLM 和 SGLang 的 CANN wrapper 使直接调用 CLI 时也能加载运行环境。`ASCEND_VLLM_RELOAD_CONFIG_PATCH=1` 的档位另外修复量化权重的 L2 唤醒，是否启用按矩阵参数。

| Runner 标签 | 平台 | 上游输入 | GPUWorks 改动 |
|---|---|---|---|
| `cann9.1-910b-vllm0.26.0rc1-r2` | amd64, arm64 | `quay.io/ascend/vllm-ascend:v0.26.0rc1` | 保留原生 CANN、Torch NPU 和对应芯片适配，补 CANN CLI 环境、音频依赖和 NPU Mooncake。 |
| `cann9.1-a3-vllm0.26.0rc1-r2` | amd64, arm64 | `quay.io/ascend/vllm-ascend:v0.26.0rc1-a3` | 保留原生 CANN、Torch NPU 和对应芯片适配，补 CANN CLI 环境、音频依赖和 NPU Mooncake。 |
| `cann9.1-910b-vllm0.27.1rc1-r2` | amd64, arm64 | `quay.io/ascend/vllm-ascend:v0.27.1rc1` | 保留原生 CANN、Torch NPU 和对应芯片适配，补 CANN CLI 环境、音频依赖和 NPU Mooncake。 |
| `cann9.1-a3-vllm0.27.1rc1-r2` | amd64, arm64 | `quay.io/ascend/vllm-ascend:v0.27.1rc1-a3` | 保留原生 CANN、Torch NPU 和对应芯片适配，补 CANN CLI 环境、音频依赖和 NPU Mooncake。 |
| `cann9.1-310p-vllm0.27.1rc1-r3` | amd64, arm64 | `quay.io/ascend/vllm-ascend:v0.27.1rc1-310p` | Ascend 原生栈加 CANN CLI 环境及音频依赖。配方声明清理 Triton 空目录，部署用 FP16，跳过 Mooncake。 |
| `cann9.1-950-vllm0.27.1rc1-r2` | amd64, arm64 | `quay.io/ascend/vllm-ascend:v0.27.1rc1-a5` | 保留原生 CANN、Torch NPU 和 A5 适配，补 CANN CLI 环境、音频依赖和 NPU Mooncake。 |
| `cann9.2-910b-vllm0.30.0rc2-r1` | amd64, arm64 | `quay.io/ascend/vllm-ascend:v0.30.0rc2` | 保留原生 CANN、Torch NPU 和对应芯片适配，补 CANN CLI 环境、音频依赖和 NPU Mooncake。 |
| `cann9.2-a3-vllm0.30.0rc2-r1` | amd64, arm64 | `quay.io/ascend/vllm-ascend:v0.30.0rc2-a3` | 保留原生 CANN、Torch NPU 和对应芯片适配，补 CANN CLI 环境、音频依赖和 NPU Mooncake。 |
| `cann9.2-910b-vllm0.30.0-r1` | amd64, arm64 | `quay.io/ascend/vllm-ascend:v0.30.0` | 预制双架构。CANN 9.2.1，保留 vLLM/Ascend 0.30.0 和厂商 Mooncake，加 CANN CLI 环境、音频依赖和组件检查。 |
| `cann9.2-a3-vllm0.30.0-r1` | amd64, arm64 | `quay.io/ascend/vllm-ascend:v0.30.0-a3` | 预制双架构。CANN 9.2.1，保留 vLLM/Ascend 0.30.0 和厂商 Mooncake，加 CANN CLI 环境、音频依赖和组件检查。 |
| `cann9.2-910b-vllm0.32.0rc1-r1` | amd64, arm64 | `quay.io/ascend/vllm-ascend:v0.32.0rc1` | 预制双架构。CANN 9.2.1，vLLM 核心 0.32.0 与 Ascend 插件 0.32.0rc1，保留厂商 Mooncake 并加 CANN CLI 环境和依赖审计。 |
| `cann9.2-a3-vllm0.32.0rc1-r1` | amd64, arm64 | `quay.io/ascend/vllm-ascend:v0.32.0rc1-a3` | 预制双架构。CANN 9.2.1，vLLM 核心 0.32.0 与 Ascend 插件 0.32.0rc1，保留厂商 Mooncake 并加 CANN CLI 环境和依赖审计。 |
| `cann9.2-950-vllm0.30.0rc2-r1` | amd64, arm64 | `quay.io/ascend/vllm-ascend:v0.30.0rc2-a5` | 保留原生 CANN、Torch NPU 和 A5 适配，补 CANN CLI 环境、音频依赖和 NPU Mooncake。 |
| `cann9.2-310p-vllm0.30.0rc2-r1` | amd64, arm64 | `quay.io/ascend/vllm-ascend:v0.30.0rc2-310p` | Ascend 原生栈加 CANN CLI 环境及音频依赖。配方声明清理 Triton 空目录，部署用 FP16，跳过 Mooncake。 |
| `cann9.1-910b-vllm-omni0.30.0-r3` | amd64, arm64 | `quay.io/ascend/vllm-omni:v0.30.0` | 沿用官方 NPU Omni（0.30.0），加 CANN 启动环境、音频依赖与适用的 Omni 补丁，卸载会干扰 Qwen3-TTS 的 NPU Mooncake。 |
| `cann9.1-a3-vllm-omni0.30.0-r3` | amd64, arm64 | `quay.io/ascend/vllm-omni:v0.30.0-a3` | 沿用官方 NPU Omni（0.30.0），加 CANN 启动环境、音频依赖与适用的 Omni 补丁，卸载会干扰 Qwen3-TTS 的 NPU Mooncake。 |
| `cann9.1-950-vllm-omni0.30.0-r3` | amd64, arm64 | `quay.io/ascend/vllm-omni:v0.30.0-a5` | 沿用官方 NPU Omni（0.30.0），加 CANN 启动环境、音频依赖与适用的 Omni 补丁，卸载会干扰 Qwen3-TTS 的 NPU Mooncake。 |
| `cann9.0-910b-vllm-omni0.23.0rc1-r1` | amd64, arm64 | `quay.io/ascend/vllm-omni:v0.23.0rc1` | 沿用官方 NPU Omni（实际包版本 0.23.0rc2.dev147），加 CANN 启动环境、音频依赖与适用的 Omni 补丁，卸载会干扰 Qwen3-TTS 的 NPU Mooncake。 |
| `cann9.0-a3-vllm-omni0.23.0rc1-r1` | amd64, arm64 | `quay.io/ascend/vllm-omni:v0.23.0rc1-a3` | 沿用官方 NPU Omni（实际包版本 0.23.0rc2.dev147），加 CANN 启动环境、音频依赖与适用的 Omni 补丁，卸载会干扰 Qwen3-TTS 的 NPU Mooncake。 |
| `cann9.0-910b-sglang0.5.18-r2` | amd64, arm64 | `quay.io/ascend/sglang:v0.5.18-cann9.0.0-910b` | 保留 CANN、Torch NPU 和厂商算子。设置 CANN CLI 环境，逐个检查 `diffusers`、`cv2`、`soundfile`、`librosa`，由 pip 只补缺项并验证导入。 |
| `cann9.0-a3-sglang0.5.18-r2` | amd64, arm64 | `quay.io/ascend/sglang:v0.5.18-cann9.0.0-a3` | 保留 CANN、Torch NPU 和厂商算子。设置 CANN CLI 环境，逐个检查 `diffusers`、`cv2`、`soundfile`、`librosa`，由 pip 只补缺项并验证导入。 |
| `cann9.1-a3-sglang0.5.23-r1` | amd64, arm64 | `quay.io/ascend/sglang:v0.5.23-cann9.1.0-a3` | 保留 CANN、Torch NPU 和厂商算子，加 CANN CLI 环境及 Diffusion 依赖检查，预制双架构。 |
| `cann8.5-910b-vllm0.18.0-r2` | amd64, arm64 | `quay.io/ascend/vllm-ascend:v0.18.0` | 保留 CANN 8.5 厂商兼容栈，加启动环境、音频依赖和检查；本档无 Mooncake 强制断言。 |
| `cann8.5-910b-sglang0.5.12.post1-r2` | amd64, arm64 | `quay.io/ascend/sglang:v0.5.12.post1-cann8.5.0-910b` | 保留 CANN、Torch NPU 和厂商算子。设置 CANN CLI 环境，逐个检查 `diffusers`、`cv2`、`soundfile`、`librosa`，由 pip 只补缺项并验证导入。 |
| `cann8.5-a3-sglang0.5.12.post1-r2` | amd64, arm64 | `quay.io/ascend/sglang:v0.5.12.post1-cann8.5.0-a3` | 保留 CANN、Torch NPU 和厂商算子。设置 CANN CLI 环境，逐个检查 `diffusers`、`cv2`、`soundfile`、`librosa`，由 pip 只补缺项并验证导入。 |
| `cann8.5-vllm0.18.0-r1` | amd64, arm64 | 历史制品，父镜像未确认 | 矩阵固定 SWR 双架构成品摘要，沿用已发布的镜像层。 |
| `cann9.0-sglang0.5.18-r1` | amd64, arm64 | 历史制品，父镜像未确认 | 矩阵固定 SWR 双架构成品摘要，沿用已发布的镜像层。 |
| `cann9.1-vllm0.23.0-r1` | amd64, arm64 | 历史制品，父镜像未确认 | 矩阵固定 SWR 双架构成品摘要，沿用已发布的镜像层。 |

## 海光 DTK

SourceFind 是这几份配方的海光来源。保留原生 HCU 算子，先处理基础构建历史，再叠加 GPUWorks 的运行和检查层。

| Runner 标签 | 平台 | 上游输入 | GPUWorks 改动 |
|---|---|---|---|
| `dtk26.04-vllm0.18.1-r2` | amd64 | `harbor.sourcefind.cn:5443/dcu/admin/base/vllm:0.18.1-ubuntu22.04-dtk26.04-py3.10` | 保留海光 vLLM/HCU，预处理上游构建历史，带厂商预启动补丁工具、音频依赖和受约束的 Diffusers 0.38.0。 |
| `dtk26.04-vllm0.21.0-r4` | amd64 | `harbor.sourcefind.cn:5443/dcu/admin/base/vllm:0.21.0-ubuntu22.04-dtk2604-py3.10` | 保留 HCU 和厂商 Mooncake。四个 GPUWorks 补丁处理 PD 拉取失败、GDN 混合 KV、失败块重算和并发清零。 |
| `dtk26.04-sglang0.5.12-r2` | amd64 | `harbor.sourcefind.cn:5443/dcu/admin/base/sglang:0.5.12-ubuntu22.04-dtk2604-py3.10` | 保留海光原生 SGLang 算子，加同版 Diffusion 和审计；FA3 的 `--page-size 64` 由部署参数提供。 |
| `dtk26.04-sglang0.5.23-r1` | amd64 | 预制制品，父镜像未公开锁定 | 海光 BW（gfx936）SGLang 0.5.23 预制 amd64 制品，Qwen4-35B-A3B 模板固定引用，`catalog: false`，不进通用镜像目录。 |
| `dtk26.04-sglang0.5.23-r3` | amd64 | `harbor.sourcefind.cn:5443/company/dcu/sglang:0.5.23-dtk26041-hcu` | 面向海光 DCU（K100_AI gfx928、BW1000 gfx936）的 LLM/VLM/GDN/MoE 档位，预处理上游构建历史，含 Qwen4/GLM-5.3-Flash/DeepSeek-V4.1-Flash 兼容、投机解码与 W8A8 MoE 调优补丁。r3 从镜像 `Config.Env` 移除上游硬编码的 BW 专用 `ROCBLAS_TENSILE_LIBPATH` 与 `GPU_ARCHS`。因上游 0.5.23 缺少完整的 `sglang[diffusion]` 扩展，SGLang Diffusion 负载继续自动选用 `dtk26.04-sglang0.5.12-r2`，本档标为 `manual_only: true`（目录仅供手选）。DCU 的 fa3/kpool 后端要求 `--page-size 64`，容器启动前需 `source /opt/hyhal/env.sh`。 |

## 平头哥 HGGC

`asllm:2.0.0-vanilla` 是厂商 ASLLM tar 在构建环境中的本地标签。两个 ASLLM 档位共享经过预处理的基底。

| Runner 标签 | 平台 | 上游输入 | GPUWorks 改动 |
|---|---|---|---|
| `hggc13.0-vllm0.23.0-r2` | amd64 | `asllm:2.0.0-vanilla` | 复用 ASLLM 的引擎、HGGC、Omni 与 Mooncake。先清理基础历史，再加工具和 tini，清理 `BASH_ENV` 自启动和内网包源。 |
| `hggc13.0-sglang0.5.13-r3` | amd64 | `asllm:2.0.0-vanilla` | 沿用 vLLM 档同一 ASLLM 用户态和历史处理；r3 额外加入同机 IPC PD 补丁，需以部署环境变量启用。 |
| `hggc13.0-vllm0.34.0-r1` | amd64 | `flytiger-eco/vllm-for-sail` | 预制 amd64。SAIL 项目 HGGC/SAIL 2.2.1 nightly，基于 vLLM 0.34.0 源码；wheel 保留 SAIL 的开发版版本串。加运行契约、依赖与历史检查。 |
| `hggc13.0-sglang0.5.23-r1` | amd64 | `flytiger-eco/sglang-for-sail` | 预制 amd64。SAIL 项目 0.5.23 的 PPU 构建，保留 HGGC/SAIL、专用轮子与引擎入口，补 GPUWorks 契约和审计。 |

## AMD ROCm

ROCm 的 gfx 目标与 wheel ABI 取决于基底，不能从同版本的另一芯片镜像继承。

| Runner 标签 | 平台 | 上游输入 | GPUWorks 改动 |
|---|---|---|---|
| `rocm7.2.3-vllm0.30.0-r1` | amd64 | `vllm/vllm-openai-rocm@sha256:2e7da1ad1c66836802072588adea75f9f4991da5f9545b4318e91d422c22ce6a` | 保留厂商 ROCm、Torch 和内核目标；用 APT 移除与 Python 3.12 ABI 冲突的系统 GI 包及关联包，记录移除清单，再核对保留组件。[vLLM 准备脚本](../../build/runner-images/rocm/prepare.py) |
| `rocm7.2.0-sglang0.5.21-r1` （仅矩阵配方） | amd64 | `lmsysorg/sglang@sha256:0534eb382626ef55ace8be24f7d81cc6eb7451acac8a5727848397a5e9309d91` | 面向 MI300X/gfx942 的锁定候选，保留 ROCm 和上游内核，替换锁定的 `apache-tvm-ffi` wheel，为基底 Torch 分别编译 CPU 与 ROCm DLPack addon。（默认目录不收录）[SGLang 准备脚本](../../build/runner-images/rocm/prepare_sglang.py) |
| `rocm10.0-vllm0.33.0-r2` | amd64 | `vllm/vllm-openai-rocm:v0.33.0-rocm100` | 预制 amd64（`manual_only: true`，当前仅在 RDNA3 验证，目录仅供手选）。TheRock 路线，保留原 ROCm/Torch，清除和 Python 3.12 环境冲突的系统 GI 依赖。 |

## 摩尔线程 MUSA

MUSA 档按芯片架构区分基底：S4000 是 mp_22 / Chunxiao，S5000 携带 arch 3.1 内核，两者不能互换。模板参数和验收范围按档记录。

| Runner 标签 | 平台 | 上游输入 | GPUWorks 改动 |
|---|---|---|---|
| `musa5.2.0-s5000-vllm0.28.0-r1` | amd64 | `registry.mthreads.com/mcconline/inference/vllm/vllm-openai@sha256:5c9c48d5…` | 厂商 vllm-openai 0.28.0（MUSA 5.2.0）原样作为基底，仅适用于 MTT S5000：镜像含 arch 3.1 内核，S4000 首次设备操作会被拒绝。模板须设 `cudagraph_mode: PIECEWISE` 且 `gpu-memory-utilization` ≤ 0.80，否则完整图捕获在厂商 flash-attention 接口中止或采样器无余量。矩阵记录尚无 S5000 主机，标为待验证。`catalog: false`。 |
| `musa5.1.0-s4000-vllm0.28.1.dev29-r2` | amd64 | `registry.mthreads.com/presale/devtech/vllm_s4000@sha256:c9d5f2e1…` | 厂商 S4000 镜像（arch mp_22、MUSA 5.1.0、vLLM 0.28.1.dev29）。保留原生 mp_22 cumem 与 fast-quant 扩展、PyNccl `libmccl.so.2`、Mooncake 0.3.14 和 Qwen4Exp。矩阵记录覆盖 Qwen3.x 多模型、TP/PP、engine_sleep 与 Mooncake PD。 |
| `musa5.1.0-s4000-vllm-omni0.30.0-r2` | amd64 | `gpuworks/gpuworks-runner@sha256:728cfe83…`（上一层 S4000 vLLM 档） | 直接叠加在 `musa5.1.0-s4000-vllm0.28.1.dev29-r2` 上以便基底层复用。装 vLLM-Omni 0.30.0，含 MUSAOmniPlatform 检测、0.30→0.28.1 兼容层、Python 3.10 双工槽修复、CPU AudioVAE 回退和阻塞式 MUSA D2H offload。矩阵记录覆盖 4×S4000 的 MiniMax-H3 视频+音频生成。 |

## 昆仑 XRE

矩阵登记原生 XRE 的 vLLM 制品和 FlagOS 路线的 SGLang r2。独立的 SGLang r1 见下文。

| Runner 标签 | 平台 | 上游输入 | GPUWorks 改动 |
|---|---|---|---|
| `xre5.0.21.46-vllm0.25.1-r1` | amd64 | 公开配方记录成品 OCI 摘要，父镜像未公开锁定 | 原样登记已验收 Runner，入口 `/opt/vllm025-venv/bin/vllm`；保留原生 XRE/BKCL、RDMA 用户态和 PP/DP 修复。公开配方固定成品摘要。 |
| `xre5.37.1.0-sglang0.5.18-r2` | amd64 | `harbor.baai.ac.cn/flagos-base/flagos-base-kunlunxin-xre5.37.1:2.1.2` | FlagOS XRE 基底与组件（与下文 r1 同一技术栈），独立成品 `566e916cfe99…`。r2 已按此摘要进入系统目录。 |

## Apple Metal 宿主包

Metal 条目发布的是 Apple silicon 宿主环境，输入为 Python 包、源码提交或 macOS 预编译件。

| Runner 标签 | 平台 | 上游输入 | GPUWorks 改动 |
|---|---|---|---|
| `metal15.0-vllm0.31.0-r2` | macOS arm64 | `vllm-metal==0.31.0` | 宿主包为 vLLM-Metal 0.31.0、同版 CPU core 和 MLX；r2 附上游 Jinja 模板及 `/vllm-workspace` 约定。 |
| `metal15.0-mlx-vlm0.7.8-r2` | macOS arm64 | `mlx-vlm==0.7.8` | MLX-VLM Python 包加宿主 adapter；r2 修正流式输出截断。 |
| `metal15.0-mlx-vlm0.8.1.dev20261121-r1` | macOS arm64 | `Blaizzy/mlx-vlm@f1618d6d52be4ef25d3fe65270f7528a59c55df3` | 固定上游 `f1618d6` 提供 Inkling 2 Mini 支持；宿主 adapter 恢复请求的 model 名。 |
| `metal15.0-mlx-audio0.5.9-r1` | macOS arm64 | `mlx-audio==0.5.9` | MLX-Audio 加 `webrtcvad-wheels`、英语前端资源和预加载模型的 `/health` 入口。 |
| `metal15.0-llama.cpp-b11617-r1` | macOS arm64 | `ggml-org/llama.cpp@b11617` | 打包上游 macOS arm64 `llama-server` 和 dylib，沿用 Metal 着色器；用于 Qwen3.8-Flash-Next。 |
| `metal15.0-llama.cpp-b12631-r1` | macOS arm64 | `ggml-org/llama.cpp@b12631` | 保留独立上游 b12631 预编译件，供 Inkling 2 Mini 使用，包含循环层专家 scale 修复。 |

## 矩阵以外的已知制品

下面列出有独立来源和配方证据的制品。仓库里还能看到从旧标签迁移的别名；同一个标签词干不保证使用相同上游基底。

| 制品标签或平台系列 | 上游输入 | 构建差异 |
|---|---|---|
| `cuda13.0-vllm0.34.0-r1-arm64` | `vllm/vllm-openai:v0.34.0` | 固定独立 ARM 官方输入，补 decord2、MoviePy，保留 CUDA 13 Mooncake。平台成品摘要以 `c9f2bd41d5ca` 开头。 |
| `cuda13.0-vllm-omni0.34.0-r2` | `vllm/vllm-omni:v0.34.0` | 独立双架构发行。保留官方 LMCache 和 cuDNN 运行配置，清理上游源码历史层后加入 GPUWorks 运行契约。索引 `sha256:dbd6522998b49fb35d5813200734a6c1fcb4a4992cb5bf098c195dccff202373`。 |
| `cann9.1-910b-vllm-omni0.32.0-r2-linux-amd64` / `cann9.1-a3-vllm-omni0.32.0-r2-linux-amd64` | `quay.io/ascend/vllm-omni` | SWR 有两个 amd64 变体。该配方保留 CANN 9.1、厂商 NPU Omni 和该修订的 Mooncake NPU 0.3.11.post1，补运行契约、清理历史文件。矩阵中 0.30.0 Omni 的去 Mooncake 规则适用于其自己的配方。 |
| `rocm7.2-vllm0.33.0-r2-linux-amd64` | `vllm/vllm-openai-rocm:v0.33.0-rocm72` | 独立 ROCm 7.2 基底，同样清理 GI 依赖。Torch 与 AITER 的 gfx 编译目标各自核对。 |
| `rocm10.0-sglang0.5.23-mi30x-r3-linux-amd64` | `lmsysorg/sglang:v0.5.23-rocm10-mi30x` | 针对 gfx942 加匹配的 Torch ABI addon、TVM FFI 与 DLPack，保留厂商 Triton、TileLang、SGLang kernel，清理历史层。 |
| `rocm10.0-sglang0.5.23-mi35x-r3-linux-amd64` | `lmsysorg/sglang:v0.5.23-rocm10-mi35x` | 针对 gfx950 单独构建同类 Torch addon，补 TVM FFI/DLPack 并清理历史层。 |
| `xre5.37.1.0-sglang0.5.18-r1` | `harbor.baai.ac.cn/flagos-base/flagos-base-kunlunxin-xre5.37.1:2.1.2` | FlagOS XRE 基底，`/flagos` 环境，FlagGems 5.3.5、FlagTree 和 FlagOS 插件。成品 `70bc64dbbcb0…`。 |

[vLLM Omni CUDA Dockerfile](https://github.com/vllm-project/vllm-omni/blob/06a28821a7f72bdb436c3df656b10f67fded0846/docker/Dockerfile.cuda) · [Ascend 0.32.0rc1](https://github.com/vllm-project/vllm-ascend/releases/tag/v0.32.0rc1) · [vLLM for SAIL](https://github.com/flytiger-eco/vllm-for-sail) · [SGLang for SAIL](https://github.com/flytiger-eco/sglang-for-sail) · [FlagOS build-infra](https://github.com/flagos-ai/build-infra)

### 历史标签与 FlagOS

矩阵里的 `legacy_tags` 只登记历史发布名称及命名例外。它没有逐条绑定 Dockerfile 或官方父镜像。查旧标签时先读取 registry manifest，按平台比对成品摘要，再追构建输入及补丁。若只拿到候选标签、旧目录项或者相邻版本的配方，父镜像保持未确认。昆仑 SGLang r1 和 r2 的配置明确记录 FlagOS 基底和运行环境。旧 PPU 镜像历史里的 `USE_FLAGOS=0` 表示关闭该开关。Triton、厂商的 Triton 分支或查阅过 FlagOS 文档本身都不足以判定启用 FlagOS。

## 复核构建差异

1. 从矩阵或发布回执锁定构建提交、输入、平台子清单和成品清单。镜像索引、平台 manifest 与 config 是不同摘要。由镜像标签衍生的归档名不代替摘要。
2. 比对基础和成品的有序镜像层、DiffID、配置、包版本和实际入口。追加运行层与清理历史层会带来不同的变化。敏感数据处理覆盖历史层；仅在顶层删除文件仍留下下层内容。
3. 检查 Dockerfile 中条件参数、记录的补丁、`/opt/gpuworks/components.json` 和 `verify.sh`。已声明的上游 pip 冲突只允许精确的已有条目；切换基底或依赖时重新取证。
4. 跑匹配芯片、架构和部署参数下的推理验证，单独记录普通文本、Omni、Diffusion、PD 和多卡结果。CPU 校验、镜像可拉取和目录收录各自反映一个阶段。

[构建与发布流程](../../build/runner-images/README.md) · [昆仑预制镜像说明](../../build/runner-images/xre/README.md) · [ROCm 配方](../../build/runner-images/rocm/README.md)

## 接手构建与验收

1. **先确认要恢复的内容。** 用标签和平台定位矩阵 ID 或发布回执。已归集的制品先按平台 manifest 找 OCI 并核验 blob，使用 Docker 归档前再核对其校验值。镜像索引、子清单、config、归档哈希分别记录。镜像在节点上已有同名标签时仍应核对摘要。
2. **从冻结输入开始构建。** 在构建机检出回执记录的源码提交，用矩阵定义和 Dockerfile 还原参数。单平台构建可在 `base-mirrors.local` 将上游 tag 映射到该平台的子清单摘要，并用 `--platform` 指定架构。需要厂商授权的 tar、SDK、wheel 或镜像源，按本地访问配置取得，再核对版本与 SHA-256。需要清理基底历史层的档位按 Runner README 执行，并记录处理前后的摘要。保存实际输入和构建日志。输入、补丁或成品内容发生变化时使用新修订。
   - 一次构建 amd64 和 arm64 时，将基底映射到已冻结的上游 **index 摘要**，核对其中两个平台各自的子清单摘要。`base-mirrors.local` 以上游引用为键，同一键最后一行生效，两个平台共用一个 `BASE_IMAGE`。
   - 如果只锁定了两个子清单，分别在独立构建目录配置对应的映射，用 `--platform linux/amd64`、`--platform linux/arm64` 分开构建。保存为不同的暂存引用，逐平台验证成品，再用两个已验证的**成品清单摘要**组合发布索引，并回读核对平台映射。
3. **预制制品走摘要路径。** `builder: prebuilt` 直接使用矩阵的 `artifact`，优先复用制品库中同摘要副本。矩阵外的旧候选依赖各自原始配方和冻结回执。表中没有锁定的字段继续保留未知。Apple 宿主环境走宿主环境脚本，并在目标 macOS arm64 版本验证。
4. **在匹配的硬件上验证同一候选。** 组件检查后，固定模型及权重哈希，记录卡型、驱动、运行时、设备和库挂载、启动命令及运行时实际身份。文本可用 Qwen3-0.6B，验证模型加载、非流式 HTTP 200 且有内容、SSE 有内容并以 `[DONE]` 结束。Omni 图片输入、有效图片或音频输出、Diffusion、PD/KV、多卡及 GPUWorks Web 分别记结果。清理仅限本次测试资源。
5. **保留可复查回执。** 每个标签和平台记录源码提交、配方/补丁哈希、原始与有效基底摘要、依赖锁、实际命令、成品 manifest/config、归档校验值、构建与归集状态、测试模型及结果。回执、日志与归档按标签和平台摘要存放在可复读的记录位置；私有下载权限、节点地址和凭据只走本地配置，不写入文档。

普通矩阵构建示例。使用已授权的构建运行时，`verify.sh` 优先使用 daemon 中的本地镜像。

```bash
cd build/runner-images
export REGISTRY=gpuworks-local/runner-rebuild
./build.sh --only cuda13.0-sglang0.5.21 --platform linux/amd64 --dry-run
./build.sh --only cuda13.0-sglang0.5.21 --platform linux/amd64 --no-push
docker image inspect "${REGISTRY}:cuda13.0-sglang0.5.21-r2" --format "{{.Id}} {{.Architecture}}"
./verify.sh "${REGISTRY}:cuda13.0-sglang0.5.21-r2"
```

### 已核对的冻结输入

以下是有完整子摘要的输入示例。Omni 0.34 的两行对应「矩阵以外的已知制品」中的 `cuda13.0-vllm-omni0.34.0-r2`。矩阵中的 amd64 r1 使用另一个构建路径。

| 引擎 | 平台 | 上游平台引用 |
|---|---|---|
| vLLM 0.34.0 | amd64 | `docker.io/vllm/vllm-openai@sha256:cf5b2fdd087eb4f6d261736967cc5cde974bd22ff4df50365f8fa419b6b4c484` |
| vLLM 0.34.0 | arm64 | `docker.io/vllm/vllm-openai@sha256:e40eb98263fa13418dda684147d73e8ec4a2b0e056a37e955dc189cd1b11dd16` |
| vLLM-Ascend 0.32.0rc1 / 910B/A2 | amd64 | `quay.io/ascend/vllm-ascend@sha256:caeb46a20463765e8d5fd9a37c865afed445277154609d0045a43819f627ee07` |
| vLLM-Ascend 0.32.0rc1 / 910B/A2 | arm64 | `quay.io/ascend/vllm-ascend@sha256:2bb711fb505c388b03107fa032d2964389229f3701dd3ea02ae7e2257db77d75` |
| vLLM-Ascend 0.32.0rc1 / A3 | amd64 | `quay.io/ascend/vllm-ascend@sha256:073a45d9c7b0388deb5b85a31da894b29f6565644fcf50e63695ddcdd77dc56a` |
| vLLM-Ascend 0.32.0rc1 / A3 | arm64 | `quay.io/ascend/vllm-ascend@sha256:ceeb43a7cc175e24e30d3c74e269b85e7efaf68b1ee55e5661db6e3e7d025517` |
| CUDA Omni 0.34.0 | amd64 | `docker.io/vllm/vllm-omni@sha256:29d77930a3664fd626c3def37ed2f296be71a1d2b8676ac5421e2f78a3f4805a` |
| CUDA Omni 0.34.0 | arm64 | `docker.io/vllm/vllm-omni@sha256:170d323159f5992ec11822b36fd9157b7299c7f4e4dc718c747e24fcd13758cc` |

## 真机验收要求

以下为公开可执行的验收约束。具体硬件回执按标签和平台摘要归档，不在本文内联过程记录。

- **固定同一候选。** 记录标签与平台摘要、模型及权重哈希、卡型、驱动、运行时、设备与库挂载、启动命令和运行时实际镜像身份。同一平台摘要的结论不能迁移到另一摘要、另一 CPU 架构或重写历史层后的制品。
- **文本与多模态分开记。** 文本用 Qwen3-0.6B 验证模型加载、非流式 HTTP 200 且有内容、SSE 有内容并以 `[DONE]` 结束。Omni 图片输入、有效图片或音频输出、Diffusion、PD/KV、多卡及 GPUWorks Web 各自记录结果，互不替代。
- **分阶段结论独立。** 组件检查、镜像可拉取、目录收录、真机推理和 Web 验收分别反映一个阶段；CPU 校验和模拟节点创建不能证明目标拓扑的真机吞吐。
- **清理限定本任务资源。** 只回收本次测试拥有的容器、进程和临时文件。
- **按平台解决 ABI 与设备问题。** CUDA 12.9 使用 cu129 torchcodec；ROCm 的 DLPack addon 对应实际 Torch 和 gfx 目标；PPU 厂商底包与配套 wheel 要成套，设备节点 minor 可能与 `ppu-smi` 索引不同，需同时注入公共节点和选中卡。
- **CUDA SGLang 首请求编译。** SGLang 首次请求可能仍在编译 FlashInfer，超时时先确认编译日志和设备进程，再按目标硬件设置有界请求超时与编译线程数，最后按同摘要复验。
- **昇腾设备映射。** 先核对 910B/A3 变体、驱动和设备映射，单设备注入后按容器可见索引设卡，并保留 CANN CLI wrapper 的环境初始化。
- **海光 DTK 运行条件。** 挂载匹配的宿主 hyhal 库并在容器启动前 `source /opt/hyhal/env.sh`；DCU 的 fa3/kpool 注意力后端要求 `--page-size 64`，缺页大小参数的对照会失败。
