# translategemma-4b-it

## NVIDIA Chat

NVIDIA 档支持标准 OpenAI Chat 字符串或单个文本、图像段。默认从英语译成西班牙语。可在请求的 `chat_template_kwargs` 中提供 `source_lang_code` 和 `target_lang_code`。

## GPUWorks 实测性能

### Ampere 及以上 · BF16（`bf16-small-4b-vllm-nvidia-general`） · GeForce RTX 3090 × 1（24.0 GiB/卡）

测量记录日期 2026-12-08（UTC+8）。引擎 `vllm`（镜像版本标注 `0.30.0`），镜像 `gpuworks/gpuworks-runner:cuda13.0-vllm0.30.0-r4`，运行时镜像 ID `sha256:cc8079ab991e3bb69602efcbb7c716b4ead4956d7f70c2c089f929aa59f8a73f`。部署并行度为 `TP=1`。

实测权重从共享存储加载。权重分片、运行配置和 tokenizer 文件的 SHA-256 与模板的 ModelScope `google/translategemma-4b-it` 固定版本 `109136e16642` 一致。请求经 GPUWorks 网关发送。先完成一次探测请求，再对各点分别预热（并发 1 发 1 个、并发 4 发 4 个）。

| 客户端并发 | 有效请求 | 输入 token/请求 | 输出 token/请求 | TTFT P50 | TPOT P50 | 端到端输出吞吐 | TTFT 最大值 | 端到端延迟均值 | 端到端延迟最大值 | 整组墙钟时间 |
| ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| 1 | 5 | 517–521 | 128 | 93.99 毫秒 | 11.263 毫秒 | 83.66 token/s | 100.03 毫秒 | 1.530 秒 | 1.545 秒 | 7.650 秒 |
| 4 | 8 | 513–525 | 128 | 251.25 毫秒 | 11.418 毫秒 | 299.13 token/s | 263.91 毫秒 | 1.709 秒 | 1.719 秒 | 3.423 秒 |

使用随机英文文本测试英译中。请求显式指定源语言和目标语言，流式输出上限为 128 token。

正式测量中并发 1 发起 5 个，有效 5 个，并发 4 发起 8 个，有效 8 个。各组测量请求均成功。P50 基于表中的少量样本。

输入和输出 token 均来自服务端 `usage`，输出预算为每请求 128 token。TTFT 从发起请求算到第一个含推理内容或正文的流式片段。并发 1 未发送 `ignore_eos`，结束原因 length × 5。并发 4 未发送 `ignore_eos`，结束原因 length × 8。

TPOT 按请求计算为（末个输出事件时间 − 首个输出事件时间）÷（服务端 `usage.completion_tokens` − 1）。表中 P50 取可观察请求的中位数。缺少输出 token 数、输出不足两个 token 或首末输出事件间隔不为正的样本不计入。含输出的流式事件少于两个，或少于扣除停止时未显示 token 后的输出 token 数的样本，也不计入。TPOT 排除数（排除/测量请求）为 并发 1 0/5、并发 4 0/8。
