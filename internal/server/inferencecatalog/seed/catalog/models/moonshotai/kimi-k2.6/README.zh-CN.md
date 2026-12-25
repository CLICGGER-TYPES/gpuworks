# Kimi-K2.6

## GPUWorks 实测性能

### Ampere 及以上 · INT4（`int4-sglang-nvidia-general`） · H20-3e × 5（140.4 GiB/卡）

测量记录日期 2026-12-10（UTC+8）。引擎 `sglang`（镜像版本标注 `0.5.21`），镜像 `gpuworks/gpuworks-runner:cuda13.0-sglang0.5.21-r2`，运行时镜像 ID `sha256:055618727df3f9baf4ecdb1240e73e2ee4085f318b606f8c93a8eb9a79a6c24c`。部署并行度为 `TP=1`、`PP=5`。档位关键参数包括 `--reasoning-parser kimi_k2`。

权重来自 ModelScope 的 `moonshotai/Kimi-K2.6`。记录的权重版本为 `ff9691dc2f93`。请求经 GPUWorks 网关发送。先完成一次探测请求，再对各点分别预热（并发 1 发 1 个、并发 4 发 4 个）。

| 客户端并发 | 有效请求 | 输入 token/请求 | 输出 token/请求 | TTFT P50 | TPOT P50 | 端到端输出吞吐 | TTFT 最大值 | 端到端延迟均值 | 端到端延迟最大值 | 整组墙钟时间 |
| ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| 1 | 5 | 485–494 | 128 | 577.24 毫秒 | 17.231 毫秒 | 41.25 token/s | 588.58 毫秒 | 3.103 秒 | 4.432 秒 | 15.515 秒 |
| 4 | 8 | 482–497 | 128 | 743.22 毫秒 | 22.480 毫秒 | 141.96 token/s | 918.07 毫秒 | 3.601 秒 | 3.610 秒 | 7.213 秒 |

使用随机定长文本和流式输出，输出上限为 128 token。吞吐使用整批端到端时间。

正式测量中并发 1 发起 5 个，有效 5 个，并发 4 发起 8 个，有效 8 个。各组测量请求均成功。P50 基于表中的少量样本。

输入和输出 token 均来自服务端 `usage`，输出预算为每请求 128 token。TTFT 从发起请求算到第一个含推理内容或正文的流式片段。并发 1 `ignore_eos=true`，结束原因 length × 5。并发 4 `ignore_eos=true`，结束原因 length × 8。

TPOT 按请求计算为（末个输出事件时间 − 首个输出事件时间）÷（服务端 `usage.completion_tokens` − 1）。表中 P50 取可观察请求的中位数。缺少输出 token 数、输出不足两个 token 或首末输出事件间隔不为正的样本不计入。含输出的流式事件少于两个，或少于扣除停止时未显示 token 后的输出 token 数的样本，也不计入。TPOT 排除数（排除/测量请求）为 并发 1 0/5、并发 4 0/8。

实测实例额外启用了启动参数 `--context-length 8192 --chunked-prefill-size 2048 --max-running-requests 8 --mem-fraction-static 0.90`。
