# Muse Glimmer 1.5 30B

Meta 开源的 29.6B 稠密多模态推理模型，支持文本与图像输入、最长 1M 上下文窗口、工具调用与思维链推理，采用 52 层混合滑动窗口（39 层 SWA-2048）与全局注意力（13 层 Full Attention，2 个 KV 头）架构，官方配套发布 DFlash-2 块扩散投机解码草稿模型（`meta-models/Muse-Glimmer-1.5-30B-assistant`），非常适合本地开发编码与 Agent 工具调用工作流。

## 档位说明

| 档位 | 适用硬件 | 引擎 | 量化 | 说明 |
|---|---|---|---|---|
| `bf16-vllm-ppu-810e-dflash2` | 1 或 2 × T-Head PPU-ZW810E（96 GiB） | vLLM 0.34.0 | BF16 + DFlash-2 | **推荐**：面向编码与 Agent 低延迟场景，单卡即可无损 BF16 + DFlash-2 运行（默认 256K 上下文，双卡可调至 1M），内置 1.5 视觉与 `to=commentary` 解析补丁 |
| `bf16-vllm-ppu-810e` | 1 或 2 × T-Head PPU-ZW810E（96 GiB） | vLLM 0.34.0 | BF16 | 无投机解码基线档，单卡/双卡开箱支持 1M 完整上下文 |

## 实测性能（T-Head PPU-ZW810E 96 GiB HBM3）

以下数据记录于 2026-12-20，运行镜像为 `swr.cn-southwest-2.myhuaweicloud.com/gpuworks/gpuworks-runner:hggc13.0-vllm0.34.0-r1`（加载内置 `muse-glimmer-1.5-vllm.tar.gz` 补丁），使用 `temperature=0` 流式评测（`--generation-config auto`、`--enable-prefix-caching`、`--limit-mm-per-prompt '{"image":4,"video":0}'`）。

### 吞吐与延迟对比

| 配置 | 上下文 / KV 池容量 | 单流通用编码（512 tok 均值） | 单流代码重构（`reasoning_effort=low`，1024 tok） | 4 并发聚合（256 tok） | Prefix Cache 命中（7,239 tok） |
|---|---|---|---|---|---|
| 1 × PPU-ZW810E · `bf16-vllm-ppu-810e`（基线） | 1M / 1,517,216 tok（1.45× @ 1M） | 35.5 tok/s（TPOT 28.22 ms，TTFT 171.6 ms） | 35.8 tok/s（TPOT 27.92 ms） | 124.3 tok/s（单流 32.4 tok/s） | — |
| 1 × PPU-ZW810E · `bf16-vllm-ppu-810e-dflash2` | 256K / 1,097,815 tok（4.19× @ 256K） | **90.8 tok/s**（2.56×，TPOT 11.09 ms，TTFT 200.8 ms） | **123.1–188.9 tok/s**（3.4×–5.3×，TPOT 5.29–8.12 ms） | **324.3 tok/s**（2.61×，单流 98.3 tok/s） | TTFT 3,082.7 ms → **149.4 ms**（20.6×） |
| 2 × PPU-ZW810E（TP=2）· `bf16-vllm-ppu-810e`（基线） | 1M / 7,247,154 tok（6.91× @ 1M） | 59.5 tok/s（TPOT 16.81 ms，TTFT 109.1 ms） | 59.2 tok/s（TPOT 16.90 ms） | 200.6 tok/s（单流 52.2 tok/s） | — |
| 2 × PPU-ZW810E（TP=2）· `bf16-vllm-ppu-810e-dflash2` | 256K 默认，实测可至 1M / 6,806,462 tok（6.49× @ 1M） | **147.4 tok/s**（2.48×，峰值 164.3 tok/s，TPOT 6.84 ms，TTFT 120.3 ms） | **195.3–306.5 tok/s**（3.3×–5.2×，TPOT 3.26–5.12 ms） | **482.0 tok/s**（2.40×，单流 151.0 tok/s） | TTFT 1,720.1 ms → **104.0 ms**（16.5×） |

> 注：通用编码 3 轮测试默认开启标准思维链推理（平均接受长度 3.2–7.2 tokens/step）；代码重构两档范围分别对应带原有实现上下文的重构提示与直接类重构提示（均在 `reasoning_effort=low`、输出 1024 tokens 下测得）。关闭视频预热（`video:0`）后，单卡可用 KV 显存由 14.96 GiB 提升至 20.17 GiB（+5.21 GiB），双卡由 45.11 GiB 提升至 52.14 GiB（+7.03 GiB）。

### 功能验证

- **工具调用与 `to=commentary` 文本输出**：流式与非流式均正确解析 `tool_calls`、思维链 `reasoning` 及面向用户的 `content` 注释文本，并在 `completion_tokens_details.reasoning_tokens` 中准确计数。
- **1.5 多模态视觉输入**：补齐 `use_ij_pos_encoding` 位置编码后，单卡与双卡均正确识别测试图像中的几何图形与颜色。
- **长上下文检索**：32K（33,192 tokens）大海捞针测试单卡与双卡均 100% 准确命中。

## 已知限制

- **PPU-ZW810E 不提供 NVFP4 档位**：`hggc13.0-vllm0.34.0-r1` 的 `vllm-sail` 后端在 PPU（SM 8.0）上未实现 `_C::marlin_gemm` 算子，无法加速 `W4A16_NVFP4`；由于 PPU-ZW810E 单卡具备 96 GiB HBM3，直接使用无损 BF16 + DFlash-2 即可单卡部署并保留 1.10M KV 空间。
- **TP 度数限制为 1 或 2**：模型仅有 2 个 KV 头（`num_key_value_heads: 2`），TP=1 和 TP=2 可避免 KV 头跨卡复制开销。
- **视频输入默认关闭**：默认通过 `--limit-mm-per-prompt '{"image":4,"video":0}'` 跳过 76,800-token 视频编码器预热以释放 KV 显存；如确需视频输入，可在部署参数中调整该项。
- **DFlash-2 并发上限**：受 vLLM 0.34 DFlash-2 启动预热限制，默认设置 `--max-num-seqs 64`。
