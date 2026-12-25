# Mistral-Large-3-675B-Instruct

## GPUWorks 实测性能

### Hopper 及以上 · FP8（`fp8-default-vllm-nvidia-general`） · H20-3e × 6（140.4 GiB/卡）

测量记录日期 2026-12-10（UTC+8）。引擎 `vllm`（镜像版本标注 `0.31.0`），镜像 `gpuworks/gpuworks-runner:cuda12.9-vllm0.31.0-r2`，运行时镜像 ID `sha256:e836b804e1db938f5437d842a443bcd62c4d9df89fbe1d4118a1a3ab4c07a697`。部署并行度为 `TP=2`、`PP=3`。

实测权重从共享存储加载。权重分片、运行配置和 tokenizer 文件的 SHA-256 与模板的 ModelScope `mistralai/Mistral-Large-3-675B-Instruct-2512` 固定版本 `f6e5e6078a0b` 一致。请求经 GPUWorks 网关发送。先完成一次探测请求，再对各点分别预热（并发 1 发 1 个、并发 4 发 4 个）。

| 客户端并发 | 有效请求 | 输入 token/请求 | 输出 token/请求 | TTFT P50 | TPOT P50 | 端到端输出吞吐 | TTFT 最大值 | 端到端延迟均值 | 端到端延迟最大值 | 整组墙钟时间 |
| ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| 1 | 5 | 494–514 | 128 | 460.75 毫秒 | 11.990 毫秒 | 64.47 token/s | 471.74 毫秒 | 1.985 秒 | 1.996 秒 | 9.927 秒 |
| 4 | 8 | 497–511 | 128 | 1065.01 毫秒 | 32.673 毫秒 | 97.09 token/s | 1318.24 毫秒 | 5.226 秒 | 5.435 秒 | 10.547 秒 |

使用随机定长文本和流式输出，输出上限为 128 token。吞吐使用整批端到端时间。

正式测量中并发 1 发起 5 个，有效 5 个，并发 4 发起 8 个，有效 8 个。各组测量请求均成功。P50 基于表中的少量样本。

输入和输出 token 均来自服务端 `usage`，输出预算为每请求 128 token。TTFT 从发起请求算到第一个含推理内容或正文的流式片段。并发 1 `ignore_eos=true`，结束原因 length × 5。并发 4 `ignore_eos=true`，结束原因 length × 8。

TPOT 按请求计算为（末个输出事件时间 − 首个输出事件时间）÷（服务端 `usage.completion_tokens` − 1）。表中 P50 取可观察请求的中位数。缺少输出 token 数、输出不足两个 token 或首末输出事件间隔不为正的样本不计入。含输出的流式事件少于两个，或少于扣除停止时未显示 token 后的输出 token 数的样本，也不计入。TPOT 排除数（排除/测量请求）为 并发 1 0/5、并发 4 4/8。

实测实例额外启用了启动参数 `--max-model-len 8192 --max-num-seqs 8 --max-num-batched-tokens 8192 --gpu-memory-utilization 0.95`。
