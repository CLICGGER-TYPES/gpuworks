# Qwen2.5-3B-Instruct-AWQ PPU alias

## GPUWorks 实测性能

### PPU · INT4 AWQ（`awq-vllm-ppu-3559b226`） · PPU-ZW810E × 1（96.0 GiB/卡）

测量记录日期 2026-12-08（UTC+8）。引擎 `vllm`（镜像版本标注 `0.23.0`），镜像 `gpuworks/gpuworks-runner:hggc13.0-vllm0.23.0-r2`，运行时镜像 ID `sha256:50452109e67a5d12439d52fab90083d9d9c0c867f6239d8d4601070ac84fd7c7`。部署并行度为 `TP=1`。档位关键参数包括 `--tensor-parallel-size 1`、`--pipeline-parallel-size 1`、`--max-model-len 4096`、`--max-num-seqs 8`、`--gpu-memory-utilization 0.88`、`--dtype float16`、`--quantization awq`。

实测权重从共享存储加载。权重分片、运行配置和 tokenizer 文件的 SHA-256 与模板的 ModelScope `Qwen/Qwen2.5-3B-Instruct-AWQ` 固定版本 `6d0dedd6a187` 一致。请求经 GPUWorks 网关发送。先完成一次探测请求，再对各点分别预热（并发 1 发 1 个、并发 4 发 4 个）。

| 客户端并发 | 有效请求 | 输入 token/请求 | 输出 token/请求 | TTFT P50 | TPOT P50 | 端到端输出吞吐 | TTFT 最大值 | 端到端延迟均值 | 端到端延迟最大值 | 整组墙钟时间 |
| ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| 1 | 5 | 531–541 | 128 | 62.00 毫秒 | 12.187 毫秒 | 79.60 token/s | 63.73 毫秒 | 1.608 秒 | 1.612 秒 | 8.040 秒 |
| 4 | 8 | 526–541 | 128 | 157.43 毫秒 | 12.460 毫秒 | 293.72 token/s | 162.58 毫秒 | 1.740 秒 | 1.747 秒 | 3.486 秒 |

使用随机定长文本和流式输出，输出上限为 128 token。吞吐使用整批端到端时间。

正式测量中并发 1 发起 5 个，有效 5 个，并发 4 发起 8 个，有效 8 个。各组测量请求均成功。P50 基于表中的少量样本。

输入和输出 token 均来自服务端 `usage`，输出预算为每请求 128 token。TTFT 从发起请求算到第一个含推理内容或正文的流式片段。并发 1 `ignore_eos=true`，结束原因 length × 5。并发 4 `ignore_eos=true`，结束原因 length × 8。

TPOT 按请求计算为（末个输出事件时间 − 首个输出事件时间）÷（服务端 `usage.completion_tokens` − 1）。表中 P50 取可观察请求的中位数。缺少输出 token 数、输出不足两个 token 或首末输出事件间隔不为正的样本不计入。含输出的流式事件少于两个，或少于扣除停止时未显示 token 后的输出 token 数的样本，也不计入。TPOT 排除数（排除/测量请求）为 并发 1 0/5、并发 4 0/8。
