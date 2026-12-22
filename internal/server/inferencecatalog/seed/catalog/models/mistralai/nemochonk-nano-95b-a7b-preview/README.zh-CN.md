# Mistral 5 Nano 95B A7B Preview（GGUF · llama.cpp）

Mistral 与 NVIDIA 联合预训练的 95.2B 总参数、6.7B 激活参数的混合专家多模态推理模型（Mistral 5 Nano Preview / NemoChonk），采用 32 层 GDP 线性注意力与 8 层 DSA 稀疏多查询注意力混合架构，支持最长 1M 上下文、文本与图像输入、可调节推理强度与工具调用。

## 档位说明

| 档位 | 适用硬件 | 引擎 | 量化 | 显存要求 |
|---|---|---|---|---|
| `mxfp4-llamacpp-nvidia-4x24g` | Ampere 及以上 NVIDIA GPU（如 4 × RTX 3090） | llama.cpp b13499 | MXFP4 | 总显存 ≥88 GiB |
| `iq3m-llamacpp-amd-gfx1100-w7900` | 单卡 Radeon PRO W7900 / W7900D（RDNA3，48 GB） | llama.cpp b13559（ROCm 10） | IQ3_M，仅文本 | 单张 48 GB 卡 |
| `iq3m-llamacpp-amd-gfx1201-2x-r9700` | 两张 Radeon AI PRO R9700（RDNA4，32 GB） | llama.cpp b13559（ROCm 10） | IQ3_M，仅文本 | 两张 32 GB 卡 |

NVIDIA 档位的权重使用 `ggml-org/NemoChonk-Nano-95B-A7B-Preview-GGUF`（MXFP4 主模型 55.1 GiB + Q8_0 视觉投影），采用 `--split-mode layer`、`Q8_0` KV 缓存与 `-c 65536 -np 4`（每槽位 16K 上下文）。

## 实测性能

以下 NVIDIA 档位的实测记录于 2026-12-19（UTC+8），硬件为 4 × GeForce RTX 3090（24 GiB/卡），引擎 `llama.cpp` b13499：

- **单流解码**：对话 **79.5 tok/s**、代码 **81.0 tok/s**、数学 **79.6 tok/s**（TTFT 211–250 ms）
- **并发输出吞吐**：C=1 **81.1 tok/s** → C=4 **193.0 tok/s**（单用户 53.3 tok/s，TTFT P50 515 ms）
- **长上下文预填充**：4K **1,526 tok/s**、16K **1,831 tok/s**（16K 后解码维持 79.8 tok/s），4K/16K NIAH 均 100% 命中
- **功能校验**：工具调用通过、思维链解析正常

## Radeon PRO W7900 / W7900D（gfx1100，48 GB）

2026-12-21 经 GPUWorks 在单卡 Radeon PRO W7900D 48 GB（RDNA3，`gfx1100`）上实测，档位 `iq3m-llamacpp-amd-gfx1100-w7900`，镜像 `gpuworks/gpuworks-runner:rocm10.0-llama.cpp-b13559-r1`（llama.cpp b13559，用 ROCm 10 以 `GGML_HIP` 编译；档位现在用 r2，源码相同，CPU 部分改按 AVX2 编译，没有 AVX-512 的主机也能运行）。RDNA3 没有 FP8 / FP4 矩阵运算，档位使用社区的 IQ3_M GGUF（`grokked-it/Mistral-5-Nano-95B-A7B-Preview-GGUF`，文本权重 42 GiB），单张 48 GB 卡能整块放下（常驻 42.4 GB）。模型只有 8 层注意力、单 KV 头，16K 上下文分两个槽位的 KV 只占约 0.2 GB。3.3 GB 的视觉投影放不下，不加载，所以这个档位只支持文本。试验场单请求：TTFT 0.82 s，TPOT 19 ms（54.0 tok/s）。2026-12-22 又用 quay.io 上已发布的镜像重新部署并对话：单流 53-54 tok/s。平台评测，随机输入 2048 / 输出 512 token，每个并发 3 轮（tokenizer 取自词表相同的另一个仓库）：

| 并发 | 输出吞吐（tok/s） | 总吞吐（tok/s） | TTFT P50 / P99 | TPOT P50 / P99 |
| ---: | ---: | ---: | ---: | ---: |
| 1 | 44.3 | 226.9 | 1.73 / 1.75 s | 19.2 / 19.3 ms |
| 2 | 72.7 | 373.1 | 3.40 / 3.66 s | 20.7 / 21.2 ms |

## Radeon AI PRO R9700 × 2（gfx1201，每卡 32 GB）

2026-12-22 经 GPUWorks 在两张 Radeon AI PRO R9700 32 GB（RDNA4，`gfx1201`）上实测，档位 `iq3m-llamacpp-amd-gfx1201-2x-r9700`，镜像 `gpuworks/gpuworks-runner:rocm10.0-llama.cpp-b13559-r2`，权重同 W7900 档。45 GB 的权重放不进单张 32 GB 卡，llama.cpp 按层分到两张卡，两卡分别占用 22.3 与 19.7 GiB。单请求对话：TTFT 0.3 s，约 57 tok/s。评测负载与 W7900 相同：

| 并发 | 输出吞吐（tok/s） | 总吞吐（tok/s） | TTFT P50 / P99 | TPOT P50 / P99 |
| ---: | ---: | ---: | ---: | ---: |
| 1 | 46.5 | 238.6 | 1.70 / 1.71 s | 18.2 / 18.3 ms |
| 2 | 72.4 | 371.3 | 3.14 / 3.40 s | 21.4 / 21.9 ms |

## 参数与调优建议

- 默认使用 `--split-mode layer`，不建议改用 `--split-mode row`（当前 MXFP4 混合线性注意力在 `row` 切分下会出现模型加载失败）。
- 默认不开启 `llama.cpp` 的 `draft-mtp` 投机解码：实测在 `b13499` 中对 GDP 线性注意力层开启 MTP 会引发明显回滚开销，使单流速度显著低于无投机基线（81 tok/s）。原生 MXFP4 + 3-token MTP 加速适用于 Hopper / Datacenter Blackwell 的 vLLM 方案。

## 已知限制

- `mxfp4-llamacpp-nvidia-4x24g` 档位面向 NVIDIA Ampere 及以上 GPU，通过 `llama.cpp` 提供 MXFP4 GGUF 推理；昇腾 CANN 9.3 与 vLLM-Ascend 0.34.0rc1 尚未合入 Mistral 5（GDP + DSA Sparse MQA）架构支持。
- 默认 `-c 65536 -np 4` 每并发槽位上下文上限为 16K；如需更长单路上下文，可在自定义参数中下调 `-np`（如 `-np 2` 或 `-np 1`）。
