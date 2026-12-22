# NVIDIA Nemotron Labs Cascade 3 30B A3B

NVIDIA 开源的 30B 总参数、3B 激活参数的混合 Mamba-2 + Attention + MoE 推理模型（52 层：23 层 Mamba-2、23 层非门控 ReLU² MoE、6 层 Attention），支持最长 1M 上下文、思维链推理与工具调用，专为编程与 Agentic 场景优化。

## 档位说明

| 档位 | 适用硬件 | 引擎 | 量化 | 关键参数 |
|---|---|---|---|---|
| `bf16-vllm-nvidia-general` | Ampere 及以上 NVIDIA GPU（如 4 × RTX 3090） | vLLM 0.34.0 | BF16 | `--mamba-ssm-cache-dtype float32`、`--enable-prefix-caching`、`--async-scheduling`、`--max-num-batched-tokens 8192`、`--reasoning-parser nemotron_v3`、`--tool-call-parser qwen3_coder` |

## 实测性能

以下实测记录于 2026-12-19（UTC+8），硬件为 4 × GeForce RTX 3090（24 GiB/卡，TP=4），引擎 `vLLM 0.34.0`（`cuda13.0-vllm0.34.0-r1`，64K 上下文窗口）：

- **单流解码**：对话 **190.2–193.3 tok/s**、代码 **191.1–193.0 tok/s**、数学 **191.1–192.5 tok/s**；启用 `--async-scheduling` 与 `--max-num-batched-tokens 8192` 后首字延迟（TTFT）由 47.5–53.6 ms 降至 **39.7–43.1 ms**（降幅达 26%）
- **并发输出吞吐**：C=1 **185.2–186.5 tok/s**（单用户 192.6 tok/s）→ C=4 **466.3–468.2 tok/s**（单用户 123.3 tok/s，TTFT P50 117–125 ms）→ C=8 **775.2–789.0 tok/s**（单用户 103.2–105.1 tok/s，TTFT P50 164–165 ms）
- **长上下文预填充与零衰减解码**：启用调优参数后，16K Prefill 由 7,311 提升至 **7,745 tok/s**，32K Prefill 由 7,437 提升至 **8,527 tok/s**（+14.7%）；在 4K / 16K / 32K 下解码速度均稳定保持在 **191.5–198.9 tok/s**，三档 NIAH 100% 命中
- **功能校验**：`qwen3_coder` 并行工具调用通过（2/2）、`nemotron_v3` 思维链分离解析正常

## 已知限制

- 该模型的 MoE 专家层采用非门控 `relu2` 激活（`is_act_and_mul=False`），当前 `vllm-ascend 0.34.0rc1` 尚未实现 NPU 侧非门控 `FusedMoE`，因此本模板暂仅提供 NVIDIA CUDA 档位。
- Mamba-2 状态缓存默认保持 `float32` 精度（`--mamba-ssm-cache-dtype float32`）以保证长上下文数值稳定。
