# HuggingFaceTB/SmolLM2-360M-Instruct PPU alias

## GPUWorks 实测性能

### PPU · BF16（`bf16-vllm-ppu-a10cc151-alias`） · PPU-ZW810E × 1（96.0 GiB/卡）

测量记录日期 2026-12-08（UTC+8）。引擎 `vllm`（镜像版本标注 `0.23.0`），镜像 `gpuworks/gpuworks-runner:hggc13.0-vllm0.23.0-r2`，运行时镜像 ID `sha256:50452109e67a5d12439d52fab90083d9d9c0c867f6239d8d4601070ac84fd7c7`。部署并行度为 `TP=1`。档位关键参数包括 `--tensor-parallel-size 1`、`--max-model-len 512`、`--max-num-seqs 1`、`--gpu-memory-utilization 0.88`、`--enforce-eager`。

权重来自 ModelScope 的 `HuggingFaceTB/SmolLM2-360M-Instruct`。记录的权重版本为 `41afc025e05a`。请求经 GPUWorks 网关发送。正式测量前预热一次。并发 4 在并发 1 之后测量，沿用其运行状态，未单独预热。

模板设置 `--max-num-seqs 1`。超出该上限的客户端请求会排队，TTFT 包含等待时间。

| 客户端并发 | 有效请求 | 输入 token/请求 | 输出 token/请求 | TTFT P50 | TPOT P50 | 端到端输出吞吐 | TTFT 最大值 | 端到端延迟均值 | 端到端延迟最大值 | 整组墙钟时间 |
| ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| 1 | 5 | 203–205 | 128 | 51.56 毫秒 | 11.175 毫秒 | 86.12 token/s | 54.69 毫秒 | 1.486 秒 | 1.582 秒 | 7.431 秒 |
| 4 | 8 | 201–207 | 128 | 4221.46 毫秒 | 11.003 毫秒 | 89.70 token/s | 4373.41 毫秒 | 4.633 秒 | 5.779 秒 | 11.415 秒 |

使用随机定长文本和流式输出，输出上限为 128 token。吞吐使用整批端到端时间。

正式测量中并发 1 发起 5 个，有效 5 个，并发 4 发起 8 个，有效 8 个。各组测量请求均成功。P50 基于表中的少量样本。

输入和输出 token 均来自服务端 `usage`，输出预算为每请求 128 token。TTFT 从发起请求算到第一个含推理内容或正文的流式片段。并发 1 `ignore_eos=true`，结束原因 length × 5。并发 4 `ignore_eos=true`，结束原因 length × 8。

TTFT P50 从并发 1 到并发 4 是原来的 81.88 倍。这组记录无法分解排队、首批处理和生成各自的耗时。

TPOT 按请求计算为（末个输出事件时间 − 首个输出事件时间）÷（服务端 `usage.completion_tokens` − 1）。表中 P50 取可观察请求的中位数。缺少输出 token 数、输出不足两个 token 或首末输出事件间隔不为正的样本不计入。TPOT 排除数（排除/测量请求）为 并发 1 0/5、并发 4 0/8。

实测快照中的模型权重、运行配置和 tokenizer 文件与模板在 Hugging Face 固定的版本 `a10cc1512eab` 的 SHA-256 一致。
