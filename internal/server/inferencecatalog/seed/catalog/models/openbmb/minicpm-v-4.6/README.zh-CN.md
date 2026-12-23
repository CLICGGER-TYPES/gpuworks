# MiniCPM-V 4.6

## NVIDIA SGLang 采样参数

MiniCPM-V 4.6 和 Thinking 的 NVIDIA SGLang 档使用 OpenAI 采样默认值。省略 `top_k` 时使用 `-1`，缺省温度为 `1.0`。可显式传入 `temperature: 0.7` 使用权重配置的温度。下方测量记录早于此次默认值调整。

## GPUWorks 实测性能

### Ampere 及以上 · BF16（`bf16-sglang-nvidia-general`） · GeForce RTX 3090 × 1（24.0 GiB/卡）

测量记录日期 2026-12-07（UTC+8）。引擎 `sglang`（镜像版本标注 `0.5.21`），镜像 `gpuworks/gpuworks-runner:cuda13.0-sglang0.5.21-r2`，运行时镜像 ID `sha256:055618727df3f9baf4ecdb1240e73e2ee4085f318b606f8c93a8eb9a79a6c24c`。部署并行度为 `TP=1`。档位关键参数包括 `--dtype bfloat16`。

权重来自 ModelScope 的 `openbmb/MiniCPM-V-4.6`。记录的权重版本为 `fd02313ad21a`。请求经 GPUWorks 网关发送。正式测量前先预热一次。

| 客户端并发 | 有效请求 | 输入 token/请求 | 输出 token/请求 | TTFT P50 | TPOT P50 | 端到端输出吞吐 | TTFT 最大值 | 端到端延迟均值 | 端到端延迟最大值 | 整组墙钟时间 |
| ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| 1 | 5 | 511–537 | 128 | 98.38 毫秒 | 2.498 毫秒 | 306.38 token/s | 108.96 毫秒 | 0.418 秒 | 0.441 秒 | 2.089 秒 |
| 4 | 8 | 510–531 | 128 | 325.84 毫秒 | 2.907 毫秒 | 658.56 token/s | 676.65 毫秒 | 0.776 秒 | 1.041 秒 | 1.555 秒 |

使用随机定长文本和流式输出，输出上限为 128 token。吞吐使用整批端到端时间。

正式测量中并发 1 发起 5 个，有效 5 个，并发 4 发起 8 个，有效 8 个。各组失败及排除均为 0，预热请求单独执行。并发 1 先于并发 4 运行；并发 4 复用了并发 1 完成后的运行状态，未单独预热。P50 基于表中的少量样本。

输入和输出 token 均来自服务端 `usage`，输出预算为每请求 128 token。TTFT 从发起请求算到第一个含推理内容或正文的流式片段。并发 1 `ignore_eos=true`，结束原因 length × 5。并发 4 `ignore_eos=true`，结束原因 length × 8。

TPOT 按请求计算为（最后一个含输出的流式事件时间 − 第一个含输出的流式事件时间）÷（服务端 usage 中的 completion_tokens − 1），表中 TPOT P50 是可观测单请求 TPOT 的中位数。输出少于 2 个 completion_tokens 或首末输出事件之间没有正时间间隔的样本不计入 TPOT。并发 1 的 5 个和并发 4 的 8 个样本均可计算，TPOT 排除数分别为 0/5 和 0/8。
