# Laguna S-2.1

## GPUWorks 实测性能

### Ampere 及以上 · INT4（`int4-sglang-nvidia-general`） · H20-3e × 2（140.4 GiB/卡）

测量记录日期 2026-12-07（UTC+8）。引擎 `sglang`（镜像版本标注 `0.5.21`），镜像 `gpuworks/gpuworks-runner:cuda13.0-sglang0.5.21-r2`，运行时镜像 ID `sha256:055618727df3f9baf4ecdb1240e73e2ee4085f318b606f8c93a8eb9a79a6c24c`。部署并行度为 `TP=2`。档位关键参数包括 `--reasoning-parser poolside_v1`、`--context-length 262144`、`--mem-fraction-static 0.75`。

实测权重从共享存储加载。权重分片、运行配置和 tokenizer 文件的 SHA-256 与模板的 ModelScope `poolside/Laguna-S-2.1-INT4` 固定版本 `ee646c64d2e6` 一致。请求经 GPUWorks 网关发送。正式测量前预热一次。并发 4 在并发 1 之后测量，沿用其运行状态，未单独预热。

| 客户端并发 | 有效请求 | 输入 token/请求 | 输出 token/请求 | TTFT P50 | TPOT P50 | 端到端输出吞吐 | TTFT 最大值 | 端到端延迟均值 | 端到端延迟最大值 | 整组墙钟时间 |
| ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| 1 | 5 | 556–580 | 128 | 124.71 毫秒 | 6.201 毫秒 | 135.47 token/s | 131.55 毫秒 | 0.944 秒 | 1.062 秒 | 4.724 秒 |
| 4 | 8 | 558–581 | 128 | 425.30 毫秒 | 8.754 毫秒 | 331.89 token/s | 512.37 毫秒 | 1.540 秒 | 1.629 秒 | 3.085 秒 |

使用随机定长文本和流式输出，输出上限为 128 token。吞吐使用整批端到端时间。

正式测量中并发 1 发起 5 个，有效 5 个，并发 4 发起 8 个，有效 8 个。各组测量请求均成功。P50 基于表中的少量样本。

输入和输出 token 均来自服务端 `usage`，输出预算为每请求 128 token。TTFT 从发起请求算到第一个含推理内容或正文的流式片段。并发 1 `ignore_eos=true`，结束原因 length × 5。并发 4 `ignore_eos=true`，结束原因 length × 8。

TPOT 按请求计算为（末个输出事件时间 − 首个输出事件时间）÷（服务端 `usage.completion_tokens` − 1）。表中 P50 取可观察请求的中位数。缺少输出 token 数、输出不足两个 token 或首末输出事件间隔不为正的样本不计入。TPOT 排除数（排除/测量请求）为 并发 1 0/5、并发 4 0/8。
