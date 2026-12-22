# Inference image recipes and upstream sources

This guide describes how GPUWorks prepares runner images and host packages from upstream inputs, and how to distinguish revisions of the same engine. The matrix defines each tier's inputs, architectures, component assertions and catalog visibility. Deployments obtain model weights separately.

[matrix.yaml](../../build/runner-images/matrix.yaml) · [Runner README](../../build/runner-images/README.md) · [verify.sh](../../build/runner-images/verify.sh) · [catalog-seed.json](../../internal/server/imagecatalog/catalog-seed.json)

## Reading the sources

- **Matrix builds** use `base` and `backend/Dockerfile.<engine>`. Without an override, the matrix defaults to `linux/amd64` and `linux/arm64`. An upstream tag is a recipe input. Reproducing an existing artifact requires the original platform digest.
- **Prebuilt artifacts** are distributed unchanged from the index or platform digest pinned in `artifact`. The upstream input column describes the original parent. The matrix holds the complete finished-artifact reference. The table calls out parents that cannot be verified from the public recipe.
- **Host environments** use `build/host-envs/build.sh`.

`catalog: false` excludes a release. The generator selects current versions by engine, framework tier, chip variant and architecture, while retaining older versions referenced by built-in templates. Entries marked `manual_only: true` appear as manual choices. Catalog entries, registry tags, component checks, hardware inference and Web acceptance each have their own evidence.

Release images use the repository name `gpuworks/gpuworks-runner`. The generated `image_ref` gives the primary catalog reference. For prebuilt entries, `artifact` pins the finished artifact digest. When a prebuilt entry declares `registry_sources`, the generator uses the release tag in the `artifact` repository as the primary reference and lists the declared mirrors. An empty list supplies no catalog mirrors. Matrix builds and prebuilt entries that omit `registry_sources` use `gpuworks/gpuworks-runner` on Docker Hub as the primary repository and get generated Quay and SWR mirrors. For example, `cuda13.0-vllm0.34.0-r1` pins its artifact digest on Quay and uses Docker Hub for its primary catalog reference.

Matrix-only build names and historical test candidates are marked where applicable. Use the matrix ID with `build.sh --only`.

The sections below document runner recipes and upstream sources; [matrix.yaml](../../build/runner-images/matrix.yaml) is the authoritative, complete list of current entries. `amd64` and `arm64` mean Linux unless marked macOS.

## NVIDIA CUDA

Standard CUDA vLLM keeps the upstream driver ABI. CUDA SGLang inherits Diffusion from the upstream base and asserts its availability at the end of the build. V100 has its own SM70 engine.

| Runner tag | Platforms | Upstream input | GPUWorks changes |
|---|---|---|---|
| `cuda13.0-vllm0.30.0-r4` | amd64, arm64 | `vllm/vllm-openai:v0.30.0` | Preserves upstream CUDA, Torch and Mooncake. Adds diagnostics, DP/Ray port and Mooncake metrics patches, plus `decord2==3.4.0` and `moviepy==2.2.1` for ERNIE video input. |
| `cuda13.0-vllm0.33.0-r1` | amd64 | `vllm/vllm-openai:v0.33.0` | Prebuilt amd64. Preserves base Mooncake and adds decord2 and MoviePy. |
| `cuda13.0-vllm0.34.0-r1` | amd64 | `vllm/vllm-openai:v0.34.0` | Prebuilt amd64. Preserves base Mooncake CUDA 13 and adds decord2 and MoviePy. See the separately published arm64 artifact below. |
| `cuda13.0-vllm-omni0.30.0-r4` | amd64, arm64 | `vllm/vllm-openai:v0.30.0` | Installs Omni 0.30.0, constrains Transformers `<5.15` and Accelerate `1.12.0`, adds the IndexTTS frontend and VoxCPM, and fixes reference-audio device placement. The ARM frontend omits `tn`. |
| `cuda13.0-vllm-omni0.32.0-r2` | amd64, arm64 | `vllm/vllm-omni:v0.32.0` | Prebuilt for both architectures. Starts from the complete upstream Omni image, adds the runner contract, IndexTTS frontend and VoxCPM, and sanitizes historical build files in r2. |
| `cuda13.0-vllm-omni0.34.0-r1` | amd64 | `vllm/vllm-openai:v0.34.0` | Matrix builds amd64. Installs Omni 0.34 with Accelerate, Transformers and Diffusers constraints, aligns OpenTelemetry at 1.45.2 and the two OpenCV distributions, and applies the compatible patches. The separate two-platform artifact uses a different recipe. |
| `cuda13.0-sglang0.5.21-r2` | amd64, arm64 | `lmsysorg/sglang:v0.5.21-cu130` | Inherits Diffusion and the CUDA/PyTorch ABI from the base, adds audits and diagnostic tools, and asserts Diffusion requirements at the end of the build. |
| `cuda13.0-sglang0.5.23-r2` | amd64, arm64 | `lmsysorg/sglang` | Prebuilt for both architectures. Preserves native Diffusion and upstream acceleration dependencies. r2 rewrites the historical layers containing SSH host keys. `catalog: false`, so it stays outside the default image catalog. |
| `cuda12.9-vllm0.31.0-r2` | amd64, arm64 | `vllm/vllm-openai:v0.31.0-cu129` | Preserves official cu129 Torch/NCCL and replaces torchcodec with `torchcodec==0.16.0+cu129` from the official wheel index. Applies Mooncake metrics and declares the DP/Ray port patch inapplicable. |
| `cuda12.9-sglang0.5.18-r2` | amd64, arm64 | `lmsysorg/sglang:v0.5.18-cu129` | Inherits Diffusion and the cu129 dependencies from the base, with a final Diffusion requirements check. |
| `cuda12.8-v100-vllm1cat1.5.1-r1` | amd64 | `nvidia/cuda:12.8.1-devel-ubuntu24.04` | Installs pinned 1Cat 1.5.1 and Torch `2.10.0+cu128` on the NVIDIA devel base and retains nvcc for SM70 inference JIT. (manual selection only) |
| `cuda12.8-v100-vllm1cat1.5.3-r1` | amd64 | `nvidia/cuda:12.8.1-devel-ubuntu24.04` | Uses the SM70 recipe with a separately pinned 1Cat `1.5.3+cu128` wheel. Kept as a compatibility candidate in the matrix with `catalog: false`. |
| `cuda12.8-systemone1.0-r1` | amd64 | `docker.io/library/ubuntu:24.04` | Uses cu128 wheels on Ubuntu 24.04 for CUDA userspace, pins Torch 2.9.1, Transformers 5.14.1 and Laya 0.4.31, and serves through a callable adapter. (manual selection only) |
| `cuda13.0-strata0.1.38-r5` | amd64 | `swr.cn-southwest-2.myhuaweicloud.com/gpuworks/strata@sha256:91e52d2b90644025682f5c35d45f7c13d1471c31ad32274f32af7646f37f354e` | Uses the upstream Strata artifact and adds PLE GGUF path handling, `direct`/`mmap`/`ram` selection and model linking. Prebuilt release, manual selection only. |
| `cuda13.0-strata0.2.24-r3` | amd64 | `ghcr.io/niko1221/strata:0.2.24-cuda13` | Prebuilt amd64 release with the `build/strata-runner` adapter appended; the matrix pins artifact digest `sha256:3022f279…`. Manual selection only. |
| `cuda13.2-flare0.5.3-r1` | amd64 | `ubuntu:24.04` + `NVIDIA/hyperflare-inference` v0.5.3 | Prebuilt amd64 release packaging the official binary via `build/flare-runner`; the matrix pins artifact digest `sha256:89be3f30…`. Manual selection only. |
| `cuda13.0-basalt0.7.0-r1` | amd64 | `nvidia/cuda:13.0.3-runtime-ubuntu24.04` + `jesdga95/basalt` v0.7.0 | Prebuilt amd64 release packaging the official archive via `build/basalt-runner`; the matrix pins artifact digest `sha256:51fd9f52…`. Manual selection only. |
| `cuda12.8-qwen4fast0.4.0-r1` | amd64 | `nvidia/cuda:12.8.1-runtime-ubuntu24.04` + `chenwainuo/qwen4_fast` v0.4.0 | Prebuilt amd64 release packaging the official archive via `build/qwen4fast-runner`; the matrix pins artifact digest `sha256:0cdb8b09…`. Manual selection only. |
| `cuda12.8-sglang0.5.9-r1` | amd64, arm64 | Historical artifact, parent unverified | The matrix pins the two-platform SWR artifact and preserves its published layers. |
| `cuda12.8-vllm0.17.1-r1` | amd64, arm64 | Historical artifact, parent unverified | The matrix pins the two-platform SWR artifact and preserves its published layers. |
| `cuda12.9-sglang0.5.19-r1` | amd64, arm64 | Historical artifact, parent unverified | The matrix pins the two-platform SWR artifact and preserves its published layers. |

## Huawei Ascend CANN

910B, A3, 310P and 950 select distinct upstream flavors. The CANN wrappers source the environment even when the engine CLI is invoked directly. Tiers with `ASCEND_VLLM_RELOAD_CONFIG_PATCH=1` also fix quantized L2 wake-up; check the matrix for applicability.

| Runner tag | Platforms | Upstream input | GPUWorks changes |
|---|---|---|---|
| `cann9.1-910b-vllm0.26.0rc1-r2` | amd64, arm64 | `quay.io/ascend/vllm-ascend:v0.26.0rc1` | Keeps native CANN, Torch NPU and the matching chip adaptation. Adds the CANN CLI environment, audio dependencies and NPU Mooncake. |
| `cann9.1-a3-vllm0.26.0rc1-r2` | amd64, arm64 | `quay.io/ascend/vllm-ascend:v0.26.0rc1-a3` | Keeps native CANN, Torch NPU and the matching chip adaptation. Adds the CANN CLI environment, audio dependencies and NPU Mooncake. |
| `cann9.1-910b-vllm0.27.1rc1-r2` | amd64, arm64 | `quay.io/ascend/vllm-ascend:v0.27.1rc1` | Keeps native CANN, Torch NPU and the matching chip adaptation. Adds the CANN CLI environment, audio dependencies and NPU Mooncake. |
| `cann9.1-a3-vllm0.27.1rc1-r2` | amd64, arm64 | `quay.io/ascend/vllm-ascend:v0.27.1rc1-a3` | Keeps native CANN, Torch NPU and the matching chip adaptation. Adds the CANN CLI environment, audio dependencies and NPU Mooncake. |
| `cann9.1-310p-vllm0.27.1rc1-r3` | amd64, arm64 | `quay.io/ascend/vllm-ascend:v0.27.1rc1-310p` | Adds the CANN CLI environment and audio dependencies to the native Ascend stack. Declares Triton stub cleanup, uses FP16 at deployment and skips Mooncake. |
| `cann9.1-950-vllm0.27.1rc1-r2` | amd64, arm64 | `quay.io/ascend/vllm-ascend:v0.27.1rc1-a5` | Keeps native CANN, Torch NPU and the A5 adaptation. Adds the CANN CLI environment, audio dependencies and NPU Mooncake. |
| `cann9.2-910b-vllm0.30.0rc2-r1` | amd64, arm64 | `quay.io/ascend/vllm-ascend:v0.30.0rc2` | Keeps native CANN, Torch NPU and the matching chip adaptation. Adds the CANN CLI environment, audio dependencies and NPU Mooncake. |
| `cann9.2-a3-vllm0.30.0rc2-r1` | amd64, arm64 | `quay.io/ascend/vllm-ascend:v0.30.0rc2-a3` | Keeps native CANN, Torch NPU and the matching chip adaptation. Adds the CANN CLI environment, audio dependencies and NPU Mooncake. |
| `cann9.2-910b-vllm0.30.0-r1` | amd64, arm64 | `quay.io/ascend/vllm-ascend:v0.30.0` | Prebuilt on both architectures. Keeps CANN 9.2.1, vLLM/Ascend 0.30.0 and vendor Mooncake. Adds the CANN CLI environment, audio dependencies and component checks. |
| `cann9.2-a3-vllm0.30.0-r1` | amd64, arm64 | `quay.io/ascend/vllm-ascend:v0.30.0-a3` | Prebuilt on both architectures. Keeps CANN 9.2.1, vLLM/Ascend 0.30.0 and vendor Mooncake. Adds the CANN CLI environment, audio dependencies and component checks. |
| `cann9.2-910b-vllm0.32.0rc1-r1` | amd64, arm64 | `quay.io/ascend/vllm-ascend:v0.32.0rc1` | Prebuilt on both architectures. CANN 9.2.1, vLLM core 0.32.0 and Ascend plugin 0.32.0rc1. Preserves vendor Mooncake and adds the CANN CLI environment and dependency audit. |
| `cann9.2-a3-vllm0.32.0rc1-r1` | amd64, arm64 | `quay.io/ascend/vllm-ascend:v0.32.0rc1-a3` | Prebuilt on both architectures. CANN 9.2.1, vLLM core 0.32.0 and Ascend plugin 0.32.0rc1. Preserves vendor Mooncake and adds the CANN CLI environment and dependency audit. |
| `cann9.2-950-vllm0.30.0rc2-r1` | amd64, arm64 | `quay.io/ascend/vllm-ascend:v0.30.0rc2-a5` | Keeps native CANN, Torch NPU and the A5 adaptation. Adds the CANN CLI environment, audio dependencies and NPU Mooncake. |
| `cann9.2-310p-vllm0.30.0rc2-r1` | amd64, arm64 | `quay.io/ascend/vllm-ascend:v0.30.0rc2-310p` | Adds the CANN CLI environment and audio dependencies to the native Ascend stack. Declares Triton stub cleanup, uses FP16 at deployment and skips Mooncake. |
| `cann9.1-910b-vllm-omni0.30.0-r3` | amd64, arm64 | `quay.io/ascend/vllm-omni:v0.30.0` | Uses upstream NPU Omni (0.30.0). Adds the CANN startup environment, audio dependencies and applicable Omni patches. Uninstalls NPU Mooncake for Qwen3-TTS compatibility. |
| `cann9.1-a3-vllm-omni0.30.0-r3` | amd64, arm64 | `quay.io/ascend/vllm-omni:v0.30.0-a3` | Uses upstream NPU Omni (0.30.0). Adds the CANN startup environment, audio dependencies and applicable Omni patches. Uninstalls NPU Mooncake for Qwen3-TTS compatibility. |
| `cann9.1-950-vllm-omni0.30.0-r3` | amd64, arm64 | `quay.io/ascend/vllm-omni:v0.30.0-a5` | Uses upstream NPU Omni (0.30.0). Adds the CANN startup environment, audio dependencies and applicable Omni patches. Uninstalls NPU Mooncake for Qwen3-TTS compatibility. |
| `cann9.0-910b-vllm-omni0.23.0rc1-r1` | amd64, arm64 | `quay.io/ascend/vllm-omni:v0.23.0rc1` | Uses upstream NPU Omni (installed version 0.23.0rc2.dev147). Adds the CANN startup environment, audio dependencies and applicable Omni patches. Uninstalls NPU Mooncake for Qwen3-TTS compatibility. |
| `cann9.0-a3-vllm-omni0.23.0rc1-r1` | amd64, arm64 | `quay.io/ascend/vllm-omni:v0.23.0rc1-a3` | Uses upstream NPU Omni (installed version 0.23.0rc2.dev147). Adds the CANN startup environment, audio dependencies and applicable Omni patches. Uninstalls NPU Mooncake for Qwen3-TTS compatibility. |
| `cann9.0-910b-sglang0.5.18-r2` | amd64, arm64 | `quay.io/ascend/sglang:v0.5.18-cann9.0.0-910b` | Keeps CANN, Torch NPU and vendor operators and sets up the CANN CLI environment. Checks `diffusers`, `cv2`, `soundfile` and `librosa` individually, installs missing packages with pip, then verifies imports. |
| `cann9.0-a3-sglang0.5.18-r2` | amd64, arm64 | `quay.io/ascend/sglang:v0.5.18-cann9.0.0-a3` | Keeps CANN, Torch NPU and vendor operators and sets up the CANN CLI environment. Checks `diffusers`, `cv2`, `soundfile` and `librosa` individually, installs missing packages with pip, then verifies imports. |
| `cann9.1-a3-sglang0.5.23-r1` | amd64, arm64 | `quay.io/ascend/sglang:v0.5.23-cann9.1.0-a3` | Retains CANN, Torch NPU and vendor operators, adds the CANN CLI environment and checks Diffusion dependencies. Promotes a two-platform artifact. |
| `cann8.5-910b-vllm0.18.0-r2` | amd64, arm64 | `quay.io/ascend/vllm-ascend:v0.18.0` | Keeps the CANN 8.5 compatibility stack and adds the startup environment, audio dependencies and checks. Mooncake is optional at verification. |
| `cann8.5-910b-sglang0.5.12.post1-r2` | amd64, arm64 | `quay.io/ascend/sglang:v0.5.12.post1-cann8.5.0-910b` | Keeps CANN, Torch NPU and vendor operators and sets up the CANN CLI environment. Checks `diffusers`, `cv2`, `soundfile` and `librosa` individually, installs missing packages with pip, then verifies imports. |
| `cann8.5-a3-sglang0.5.12.post1-r2` | amd64, arm64 | `quay.io/ascend/sglang:v0.5.12.post1-cann8.5.0-a3` | Keeps CANN, Torch NPU and vendor operators and sets up the CANN CLI environment. Checks `diffusers`, `cv2`, `soundfile` and `librosa` individually, installs missing packages with pip, then verifies imports. |
| `cann8.5-vllm0.18.0-r1` | amd64, arm64 | Historical artifact, parent unverified | The matrix pins the two-platform SWR artifact and preserves its published layers. |
| `cann9.0-sglang0.5.18-r1` | amd64, arm64 | Historical artifact, parent unverified | The matrix pins the two-platform SWR artifact and preserves its published layers. |
| `cann9.1-vllm0.23.0-r1` | amd64, arm64 | Historical artifact, parent unverified | The matrix pins the two-platform SWR artifact and preserves its published layers. |

## Hygon DTK

SourceFind provides the Hygon inputs for these recipes. They keep native HCU operators, prepare the base history first, then add the runner and checking layers.

| Runner tag | Platforms | Upstream input | GPUWorks changes |
|---|---|---|---|
| `dtk26.04-vllm0.18.1-r2` | amd64 | `harbor.sourcefind.cn:5443/dcu/admin/base/vllm:0.18.1-ubuntu22.04-dtk26.04-py3.10` | Keeps Hygon vLLM/HCU, sanitizes upstream build history and adds the vendor pre-start patch tool, audio dependencies and constrained Diffusers 0.38.0. |
| `dtk26.04-vllm0.21.0-r4` | amd64 | `harbor.sourcefind.cn:5443/dcu/admin/base/vllm:0.21.0-ubuntu22.04-dtk2604-py3.10` | Keeps HCU and vendor Mooncake. Four GPUWorks patches cover failed PD pulls, hybrid GDN KV, recomputation after failed loads and the zeroing race. |
| `dtk26.04-sglang0.5.12-r2` | amd64 | `harbor.sourcefind.cn:5443/dcu/admin/base/sglang:0.5.12-ubuntu22.04-dtk2604-py3.10` | Preserves native Hygon SGLang operators and adds matching Diffusion and auditing. Deployment sets `--page-size 64` for FA3. |
| `dtk26.04-sglang0.5.23-r1` | amd64 | Prebuilt artifact, parent not publicly pinned | Prebuilt amd64 Hygon BW (gfx936) SGLang 0.5.23 artifact referenced by the Qwen4-35B-A3B template with `catalog: false`, so it stays out of the general image catalog. |
| `dtk26.04-sglang0.5.23-r3` | amd64 | `harbor.sourcefind.cn:5443/company/dcu/sglang:0.5.23-dtk26041-hcu` | Hygon DCU (K100_AI gfx928, BW1000 gfx936) SGLang 0.5.23 tier for LLM/VLM/GDN/MoE workloads. Prepares upstream build history and carries Qwen4/GLM-5.3-Flash/DeepSeek-V4.1-Flash compatibility, speculative decoding and W8A8 MoE tuning patches. r3 removes the upstream BW-only `ROCBLAS_TENSILE_LIBPATH` and `GPU_ARCHS` from the image `Config.Env`. Because upstream 0.5.23 lacks full `sglang[diffusion]` extras, SGLang Diffusion workloads stay on the automatic default `dtk26.04-sglang0.5.12-r2` and this tier is `manual_only: true` (manual selection only). DCU fa3/kpool attention backends require `--page-size 64`, and the container entrypoint must `source /opt/hyhal/env.sh`. |

## T-Head HGGC

`asllm:2.0.0-vanilla` is the build-local label for the vendor ASLLM tar. Both ASLLM tiers share the prepared base.

| Runner tag | Platforms | Upstream input | GPUWorks changes |
|---|---|---|---|
| `hggc13.0-vllm0.23.0-r2` | amd64 | `asllm:2.0.0-vanilla` | Reuses ASLLM's engines, HGGC, Omni and Mooncake. Sanitizes base history, adds tools and tini, and removes `BASH_ENV` auto-start and internal package indexes. |
| `hggc13.0-sglang0.5.13-r3` | amd64 | `asllm:2.0.0-vanilla` | Shares ASLLM userspace and history handling with the vLLM tier. r3 adds same-host IPC PD patches activated by deployment environment variables. |
| `hggc13.0-vllm0.34.0-r1` | amd64 | `flytiger-eco/vllm-for-sail` | Prebuilt amd64. SAIL HGGC/SAIL 2.2.1 nightly built from vLLM 0.34.0 source. Preserves the wheel's SAIL development version and adds runtime contract, dependency and history checks. |
| `hggc13.0-sglang0.5.23-r1` | amd64 | `flytiger-eco/sglang-for-sail` | Prebuilt amd64. SAIL project's 0.5.23 PPU build. Retains HGGC/SAIL, target-specific wheels and the engine entrypoint, adding the runner contract and audits. |

## AMD ROCm

ROCm gfx targets and wheel ABIs are properties of each base and cannot be inherited from another chip's build.

| Runner tag | Platforms | Upstream input | GPUWorks changes |
|---|---|---|---|
| `rocm7.2.3-vllm0.30.0-r1` | amd64 | `vllm/vllm-openai-rocm@sha256:2e7da1ad1c66836802072588adea75f9f4991da5f9545b4318e91d422c22ce6a` | Preserves upstream ROCm, Torch and compiled targets. Uses APT to remove system GI packages and their dependents with an incompatible Python 3.12 ABI, records the removals, and checks retained components. [vLLM preparation script](../../build/runner-images/rocm/prepare.py) |
| `rocm7.2.0-sglang0.5.21-r1` (matrix recipe only) | amd64 | `lmsysorg/sglang@sha256:0534eb382626ef55ace8be24f7d81cc6eb7451acac8a5727848397a5e9309d91` | Pinned MI300X/gfx942 candidate. Preserves ROCm and upstream kernels, replaces the pinned `apache-tvm-ffi` wheel, and builds separate CPU and ROCm DLPack addons for the base Torch. (outside default catalog) [SGLang preparation script](../../build/runner-images/rocm/prepare_sglang.py) |
| `rocm10.0-vllm0.33.0-r2` | amd64 | `vllm/vllm-openai-rocm:v0.33.0-rocm100` | Prebuilt amd64 (`manual_only: true`, RDNA3-validated, manual selection only). TheRock line. Preserves ROCm/Torch and removes system GI packages conflicting with the Python 3.12 environment. |

## Moore Threads MUSA

MUSA tiers differ by chip architecture: S4000 is mp_22 / Chunxiao while S5000 carries arch 3.1 kernels, and the two are not interchangeable. Template settings and acceptance scope are recorded per tier.

| Runner tag | Platforms | Upstream input | GPUWorks changes |
|---|---|---|---|
| `musa5.2.0-s5000-vllm0.28.0-r1` | amd64 | `registry.mthreads.com/mcconline/inference/vllm/vllm-openai@sha256:5c9c48d5…` | Uses the vendor vllm-openai 0.28.0 (MUSA 5.2.0) image unchanged. MTT S5000 only: the image carries arch 3.1 kernels, so an S4000 refuses the first device operation. Templates must set `cudagraph_mode: PIECEWISE` and `gpu-memory-utilization` at 0.80 or below, otherwise full capture aborts in the vendor flash-attention interface or the sampler has no headroom. No S5000 host is on record yet, so this tier is unvalidated on hardware. `catalog: false`. |
| `musa5.1.0-s4000-vllm0.28.1.dev29-r2` | amd64 | `registry.mthreads.com/presale/devtech/vllm_s4000@sha256:c9d5f2e1…` | Vendor S4000 image (arch mp_22, MUSA 5.1.0, vLLM 0.28.1.dev29). Keeps the native mp_22 cumem and fast-quant extensions, the PyNccl `libmccl.so.2` backend, Mooncake 0.3.14 and Qwen4Exp. The matrix records Qwen3.x multi-model, TP/PP, engine_sleep and Mooncake PD coverage. |
| `musa5.1.0-s4000-vllm-omni0.30.0-r2` | amd64 | `gpuworks/gpuworks-runner@sha256:728cfe83…` (the S4000 vLLM tier above) | Layers directly on `musa5.1.0-s4000-vllm0.28.1.dev29-r2` so base MUSA/vLLM layers deduplicate. Installs vLLM-Omni 0.30.0 with MUSAOmniPlatform detection, 0.30-to-0.28.1 shims, a Python 3.10 duplex-slot fix, a CPU AudioVAE fallback and blocking MUSA D2H offload. The matrix records MiniMax-H3 video+audio generation on 4x S4000. |

## Kunlun XRE

The matrix promotes a vendor-native XRE vLLM artifact and the separate FlagOS-based SGLang r2. The earlier SGLang r1 is listed below.

| Runner tag | Platforms | Upstream input | GPUWorks changes |
|---|---|---|---|
| `xre5.0.21.46-vllm0.25.1-r1` | amd64 | Public recipe pins the artifact OCI digest; parent is not pinned publicly | Promotes the verified runner unchanged, with `/opt/vllm025-venv/bin/vllm`, native XRE/BKCL, RDMA userspace and PP/DP fixes. The public matrix pins the finished artifact. |
| `xre5.37.1.0-sglang0.5.18-r2` | amd64 | `harbor.baai.ac.cn/flagos-base/flagos-base-kunlunxin-xre5.37.1:2.1.2` | FlagOS XRE base and components (same stack as r1 below), separate artifact `566e916cfe99…`. The matrix promotes this exact r2 artifact. |

## Apple Metal host packages

Metal entries distribute Apple silicon host environments built from Python packages, source commits or macOS binaries.

| Runner tag | Platforms | Upstream input | GPUWorks changes |
|---|---|---|---|
| `metal15.0-vllm0.31.0-r2` | macOS arm64 | `vllm-metal==0.31.0` | Host package with vLLM-Metal 0.31.0, matching CPU core and MLX. r2 includes upstream Jinja templates and the `/vllm-workspace` convention. |
| `metal15.0-mlx-vlm0.7.8-r2` | macOS arm64 | `mlx-vlm==0.7.8` | MLX-VLM Python package plus a host adapter. r2 fixes streaming truncation. |
| `metal15.0-mlx-vlm0.8.1.dev20261121-r1` | macOS arm64 | `Blaizzy/mlx-vlm@f1618d6d52be4ef25d3fe65270f7528a59c55df3` | Pins upstream `f1618d6` for Inkling 2 Mini. The host adapter restores the requested model name. |
| `metal15.0-mlx-audio0.5.9-r1` | macOS arm64 | `mlx-audio==0.5.9` | Adds `webrtcvad-wheels`, English frontend resources and a `/health` entry point that preloads the model. |
| `metal15.0-llama.cpp-b11617-r1` | macOS arm64 | `ggml-org/llama.cpp@b11617` | Packages upstream macOS arm64 `llama-server` and dylibs with the Metal shaders, for Qwen3.8-Flash-Next. |
| `metal15.0-llama.cpp-b12631-r1` | macOS arm64 | `ggml-org/llama.cpp@b12631` | Packages the distinct upstream b12631 binaries for Inkling 2 Mini, including the recurrent-layer expert-scale fix. |

## Known artifacts outside the matrix

These artifacts have separate origin and recipe evidence. Registries can also contain aliases migrated from older tags. A matching tag stem does not establish a shared upstream base.

| Artifact tag or platform family | Upstream input | Build differences |
|---|---|---|
| `cuda13.0-vllm0.34.0-r1-arm64` | `vllm/vllm-openai:v0.34.0` | Independent upstream ARM input and runner build with decord2 and MoviePy, retaining CUDA 13 Mooncake. Platform artifact digest starts with `c9f2bd41d5ca`. |
| `cuda13.0-vllm-omni0.34.0-r2` | `vllm/vllm-omni:v0.34.0` | Separate two-platform distribution. Preserves upstream LMCache and cuDNN runtime configuration, sanitizes upstream source layers and adds the runner contract. Index `sha256:dbd6522998b49fb35d5813200734a6c1fcb4a4992cb5bf098c195dccff202373`. |
| `cann9.1-910b-vllm-omni0.32.0-r2-linux-amd64` / `cann9.1-a3-vllm-omni0.32.0-r2-linux-amd64` | `quay.io/ascend/vllm-omni` | SWR provides both amd64 variants. This recipe preserves CANN 9.1, upstream NPU Omni and Mooncake NPU 0.3.11.post1 for this revision, adds a runner contract and sanitizes historical files. The matrix's 0.30.0 Omni recipe has its own Mooncake policy. |
| `rocm7.2-vllm0.33.0-r2-linux-amd64` | `vllm/vllm-openai-rocm:v0.33.0-rocm72` | Independent ROCm 7.2 base with the same GI cleanup. Torch and AITER build targets are checked separately. |
| `rocm10.0-sglang0.5.23-mi30x-r3-linux-amd64` | `lmsysorg/sglang:v0.5.23-rocm10-mi30x` | Adds a gfx942 Torch ABI addon, TVM FFI and DLPack, retains upstream Triton, TileLang and SGLang kernels, and sanitizes historical layers. |
| `rocm10.0-sglang0.5.23-mi35x-r3-linux-amd64` | `lmsysorg/sglang:v0.5.23-rocm10-mi35x` | Builds the corresponding Torch addon separately for gfx950, adds TVM FFI/DLPack and sanitizes historical layers. |
| `xre5.37.1.0-sglang0.5.18-r1` | `harbor.baai.ac.cn/flagos-base/flagos-base-kunlunxin-xre5.37.1:2.1.2` | FlagOS XRE base with a `/flagos` environment, FlagGems 5.3.5, FlagTree and FlagOS plugin. Artifact `70bc64dbbcb0…`. |

[vLLM Omni CUDA Dockerfile](https://github.com/vllm-project/vllm-omni/blob/06a28821a7f72bdb436c3df656b10f67fded0846/docker/Dockerfile.cuda) · [Ascend 0.32.0rc1](https://github.com/vllm-project/vllm-ascend/releases/tag/v0.32.0rc1) · [vLLM for SAIL](https://github.com/flytiger-eco/vllm-for-sail) · [SGLang for SAIL](https://github.com/flytiger-eco/sglang-for-sail) · [FlagOS build-infra](https://github.com/flagos-ai/build-infra)

### Historical tags and FlagOS

The matrix's `legacy_tags` records historical publication names and naming exceptions. It does not assign a Dockerfile or official parent to each one. To trace a legacy tag, read the registry manifest, match the platform artifact digest, and then recover build inputs and patches. If the only evidence is a candidate tag, an old catalog entry or an adjacent recipe, leave the parent unverified. The Kunlun SGLang r1 and r2 configurations explicitly record a FlagOS base and environment. Older PPU image history uses `USE_FLAGOS=0` to leave that switch disabled. Triton, a vendor Triton fork or a FlagOS documentation reference does not establish activation.

## Verifying recipe differences

1. Lock the build commit, inputs, platform child and finished manifest from the matrix or publish record. An index, a platform manifest and a config are separate digests. An archive name derived from a tag cannot substitute for a digest.
2. Compare ordered layers, DiffIDs, configuration, package versions and the actual entrypoint. Adding a runtime layer and sanitizing historical layers produce different changes. Secret checks cover historical layers because a top-layer deletion leaves the original layer intact.
3. Check Dockerfile conditions, recorded patches, `/opt/gpuworks/components.json` and `verify.sh`. A recorded upstream pip failure only permits the exact baseline entries. Recheck evidence when base or dependencies change.
4. Verify inference with matching hardware, architecture and deployment arguments. Record plain text, Omni, Diffusion, PD and multi-card results individually. CPU checks, registry availability and catalog inclusion each cover a separate stage.

[Build and publish workflow](../../build/runner-images/README.md) · [Kunlun prebuilt artifact](../../build/runner-images/xre/README.md) · [ROCm recipes](../../build/runner-images/rocm/README.md)

## Rebuilding and validating a runner

1. **Identify the content to restore.** Look up the matrix ID or release receipt by tag and platform. Reuse collected OCI content by platform manifest digest and verify its blobs. Verify the archive checksum before loading a Docker archive. Record index, child manifest, config and archive hashes individually. Compare digests even if the node already has an image with the same tag.
2. **Build from frozen inputs.** Check out the recipe commit on the build host and recover the matrix and Dockerfile arguments. For a single-platform build, map the upstream tag to that platform’s child manifest digest in `base-mirrors.local` and select the architecture with `--platform`. Obtain authorized vendor archives, SDKs, wheels and registry access through local configuration and verify versions and SHA-256 checksums. Follow the Runner README for recipes that require history cleanup and record the before and after digests. Save effective inputs and the build log. Use a new revision when inputs, patches or image content change.
   - For one amd64 and arm64 build, map the base to the pinned upstream **index digest**. Check the child manifest digest for each platform in that index. The last line for an upstream reference in `base-mirrors.local` wins, so both platforms receive one `BASE_IMAGE`.
   - If only the child digests are pinned, configure a separate mapping in each build directory and build once with `--platform linux/amd64` and once with `--platform linux/arm64`. Stage the outputs under distinct references and verify each platform. Assemble the release index from the two verified **output manifest digests**, then read it back to check the platform mapping.
3. **Restore prebuilts by digest.** For `builder: prebuilt`, use the matrix `artifact` and prefer a collected copy matching its digest. Historical candidates outside the matrix require their original recipe and frozen receipts. Leave unavailable inputs unknown. Use the host environment script for Apple and validate on the target macOS arm64 version.
4. **Validate the same candidate on matching hardware.** After component checks, pin the model and weight hash. Record GPU type, driver, runtime, device and library mounts, startup command and runtime image identity. For text, Qwen3-0.6B is suitable. Check model loading, a nonempty HTTP 200 response, and nonempty SSE ending with `[DONE]`. Record Omni image input, valid image or audio output, diffusion, PD/KV, multi-GPU and GPUWorks Web separately. Clean up resources owned by the test.
5. **Keep a receipt someone else can check.** For each tag and platform record source commit, recipe and patch hashes, original and effective base digests, dependency lock, executed commands, final manifest/config, archive checksum, build and collection status, test model and result. Store receipts, logs and archives where they can be found again by tag and platform digest; keep private download access, node addresses and credentials in local configuration only, never in this document.

Example for a regular matrix build. Use an authorized build runtime. `verify.sh` uses the image already in the daemon when present.

```bash
cd build/runner-images
export REGISTRY=gpuworks-local/runner-rebuild
./build.sh --only cuda13.0-sglang0.5.21 --platform linux/amd64 --dry-run
./build.sh --only cuda13.0-sglang0.5.21 --platform linux/amd64 --no-push
docker image inspect "${REGISTRY}:cuda13.0-sglang0.5.21-r2" --format "{{.Id}} {{.Architecture}}"
./verify.sh "${REGISTRY}:cuda13.0-sglang0.5.21-r2"
```

### Recorded frozen inputs

These examples include complete child manifest digests. The two Omni 0.34 entries correspond to `cuda13.0-vllm-omni0.34.0-r2` in Known artifacts outside the matrix. The matrix's amd64 r1 follows a separate recipe.

| Engine | Platform | Upstream platform reference |
|---|---|---|
| vLLM 0.34.0 | amd64 | `docker.io/vllm/vllm-openai@sha256:cf5b2fdd087eb4f6d261736967cc5cde974bd22ff4df50365f8fa419b6b4c484` |
| vLLM 0.34.0 | arm64 | `docker.io/vllm/vllm-openai@sha256:e40eb98263fa13418dda684147d73e8ec4a2b0e056a37e955dc189cd1b11dd16` |
| vLLM-Ascend 0.32.0rc1 / 910B/A2 | amd64 | `quay.io/ascend/vllm-ascend@sha256:caeb46a20463765e8d5fd9a37c865afed445277154609d0045a43819f627ee07` |
| vLLM-Ascend 0.32.0rc1 / 910B/A2 | arm64 | `quay.io/ascend/vllm-ascend@sha256:2bb711fb505c388b03107fa032d2964389229f3701dd3ea02ae7e2257db77d75` |
| vLLM-Ascend 0.32.0rc1 / A3 | amd64 | `quay.io/ascend/vllm-ascend@sha256:073a45d9c7b0388deb5b85a31da894b29f6565644fcf50e63695ddcdd77dc56a` |
| vLLM-Ascend 0.32.0rc1 / A3 | arm64 | `quay.io/ascend/vllm-ascend@sha256:ceeb43a7cc175e24e30d3c74e269b85e7efaf68b1ee55e5661db6e3e7d025517` |
| CUDA Omni 0.34.0 | amd64 | `docker.io/vllm/vllm-omni@sha256:29d77930a3664fd626c3def37ed2f296be71a1d2b8676ac5421e2f78a3f4805a` |
| CUDA Omni 0.34.0 | arm64 | `docker.io/vllm/vllm-omni@sha256:170d323159f5992ec11822b36fd9157b7299c7f4e4dc718c747e24fcd13758cc` |

## Hardware acceptance requirements

These are the publicly reproducible acceptance constraints. Concrete hardware receipts are archived by tag and platform digest and are not inlined here as process records.

- **Pin the same candidate.** Record the tag and platform digest, model and weight hash, GPU type, driver, runtime, device and library mounts, startup command and the actual runtime image identity. A result on one platform digest does not carry over to another digest, another CPU architecture, or content rebuilt after a history rewrite.
- **Record text and multimodal separately.** For text, use Qwen3-0.6B and check model loading, a nonempty HTTP 200 response, and nonempty SSE ending with `[DONE]`. Record Omni image input, valid image or audio output, Diffusion, PD/KV, multi-GPU and GPUWorks Web independently; none substitutes for another.
- **Keep stage results separate.** Component checks, registry availability, catalog inclusion, hardware inference and Web acceptance each cover a separate stage. CPU checks and simulated node creation do not prove throughput on the target topology.
- **Clean up only your resources.** Reclaim only the containers, processes and temporary files owned by the current test.
- **Resolve ABI and device issues per platform.** CUDA 12.9 needs cu129 torchcodec; ROCm DLPack addons must match the actual Torch and gfx target. PPU vendor base images and wheels need a matching set, and a device-node minor may differ from the `ppu-smi` index, so grant both the shared nodes and the selected card.
- **First-request compilation on CUDA SGLang.** SGLang may still be compiling FlashInfer on the first request. On timeout, confirm the compile log and device processes, set a bounded request timeout and compiler-worker count for the target hardware, then re-verify the same digest.
- **Ascend device mapping.** Check the 910B/A3 variant, driver and device mapping first. After granting a single device, set the card by the container-visible index and keep the CANN CLI wrapper environment setup.
- **Hygon DTK run conditions.** Mount matching host hyhal libraries and `source /opt/hyhal/env.sh` before starting the container. DCU fa3/kpool attention backends require `--page-size 64`, and the run without that flag fails.

<!-- translation-source-sha256: ab4f7c1305bf0450ea3969f910a2561c40ad75e3f4570637520624e390654eb9 # Inference image recipes and upstream sources -->

<!-- translation-source-sha256: c8de4a29e9fcb515542e96c768fe950f7e9b7e55f41bcf4798e72c29f066b887 ## Reading the sources -->

<!-- translation-source-sha256: b503f3cd90bdde93fbd2b68fd15561996a12840c8010681906a726201210fd44 ## NVIDIA CUDA -->

<!-- translation-source-sha256: 220dc82a0cf1af47ba1a6b7573ad9f5e7d0581ad09538752bfec8cd9d75668a6 ## Huawei Ascend CANN -->

<!-- translation-source-sha256: 3f4aefc17e021e154423a152afc8947e10259c97c47978a38bee60c782e59895 ## Hygon DTK -->

<!-- translation-source-sha256: 4d3a65f1321f1a9ed07705daaea0ce98d98c60715cec79caa59fcd4dd8a37086 ## T-Head HGGC -->

<!-- translation-source-sha256: 4ca66a1fbd3a46bd17feb20c924f5ced4ece8c9520a3a37e224426de6a78fe25 ## AMD ROCm -->

<!-- translation-source-sha256: 8e4ed1ae2ea9978880540a0fff9805e19fa7710b38241423220e23916d0c591f ## Moore Threads MUSA -->

<!-- translation-source-sha256: 0f4427d9685e434ac3a90011be97988aded36d8e64120bb3e976b53b26647a4a ## Kunlun XRE -->

<!-- translation-source-sha256: d50579c435b4ac55dfae1918016ad50924698b7be142cf258207c9748462df19 ## Apple Metal host packages -->

<!-- translation-source-sha256: b33e268c296250ff468691cd79dcef76a5d6cb3ccdacc4bcd22116f1e2cf5823 ## Known artifacts outside the matrix -->

<!-- translation-source-sha256: a6ad57a074c659fc44e5117e87ba578e41f4e072a640a35df98d81d8c2b5bde0 ### Historical tags and FlagOS -->

<!-- translation-source-sha256: bed41fa22b0900c4d12a7bc5ccddae8d8cf9e39031169c7cc778e7af7ead4027 ## Verifying recipe differences -->

<!-- translation-source-sha256: d4b503b9f4e3b55476643481ee3030fb3026f2ec5d6e9a45899480f2ab376088 ## Rebuilding and validating a runner -->

<!-- translation-source-sha256: 15cf8c4b94b0ccea09871be4b6bafc7ac14169163ac256b6fb94e12dec7061e7 ### Recorded frozen inputs -->

<!-- translation-source-sha256: 5bc0dcf1c2cba0740ee28ccfa45844f1e94fc25ca7dcf5ce09b314195ed185cc ## Hardware acceptance requirements -->
