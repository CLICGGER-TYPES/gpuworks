# Qwen3.8-27B

## GPUWorks 实测性能

### PPU · BF16（`bf16-vllm-ppu-1d4bf0f2`） · PPU-ZW810E × 1（96.0 GiB/卡）

测量记录日期 2026-12-08（UTC+8）。引擎 `vllm`（镜像版本标注 `0.23.0`），镜像 `gpuworks/gpuworks-runner:hggc13.0-vllm0.23.0-r2`，运行时镜像 ID `sha256:50452109e67a5d12439d52fab90083d9d9c0c867f6239d8d4601070ac84fd7c7`。部署并行度为 `TP=1`。档位关键参数包括 `--reasoning-parser qwen3`、`--max-num-seqs 256`。

权重来自 ModelScope 的 `Qwen/Qwen3.8-27B`。记录的权重版本为 `e823e888ae17`。请求经 GPUWorks 网关发送。正式测量前先预热一次。

| 客户端并发 | 有效请求 | 输入 token/请求 | 输出 token/请求 | TTFT P50 | TPOT P50 | 端到端输出吞吐 | TTFT 最大值 | 端到端延迟均值 | 端到端延迟最大值 | 整组墙钟时间 |
| ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| 1 | 5 | 555–566 | 128 | 301.05 毫秒 | 26.316 毫秒 | 35.07 token/s | 322.74 毫秒 | 3.649 秒 | 3.669 秒 | 18.249 秒 |
| 4 | 8 | 546–564 | 128 | 999.88 毫秒 | 35.696 毫秒 | 90.62 token/s | 1225.25 毫秒 | 5.640 秒 | 5.759 秒 | 11.299 秒 |

使用随机定长文本和流式输出，输出上限为 128 token。吞吐使用整批端到端时间。

正式测量中并发 1 发起 5 个，有效 5 个，并发 4 发起 8 个，有效 8 个。各组失败及排除均为 0，预热请求单独执行。并发 1 先于并发 4 运行；并发 4 复用了并发 1 完成后的运行状态，未单独预热。P50 基于表中的少量样本。

输入和输出 token 均来自服务端 `usage`，输出预算为每请求 128 token。TTFT 从发起请求算到第一个含推理内容或正文的流式片段。并发 1 `ignore_eos=true`，结束原因 length × 5。并发 4 `ignore_eos=true`，结束原因 length × 8。

TPOT 按请求计算为（最后一个含输出的流式事件时间 − 第一个含输出的流式事件时间）÷（服务端 usage 中的 completion_tokens − 1），表中 TPOT P50 是可观测单请求 TPOT 的中位数。输出少于 2 个 completion_tokens 或首末输出事件之间没有正时间间隔的样本不计入 TPOT。并发 1 的 5 个和并发 4 的 8 个样本均可计算，TPOT 排除数分别为 0/5 和 0/8。

## V100（1CatRT 2.0）

2026-12-21 在 4 × Tesla V100-SXM2-32GB（NVLink 全互联，驱动 580.178.04）上经 GPUWorks 部署与网关实测，镜像 `cuda12.8-v100-onecat2.0.0-r1`（1CatRT 2.0.0，原 1Cat-vLLM）。单路 decode 为闲聊 / 代码 / 数学三类提示词、512 token 输出、temperature 0 的范围；32 路为每请求 256 token 的合计输出；冷预填为约 6.6K / 26K token 提示词的输入 tok/s（提示词 token ÷ 首 token 时间）；GSM8K 为测试集前 100 题（关闭思考）。

| 卡数 | 单路 decode（tok/s） | 32 路合计（tok/s） | 冷预填 8K / 32K（tok/s） | GSM8K | 说明 |
| ---: | ---: | ---: | ---: | ---: | --- |
| 4 | 256–432 | 1,309 | 5,411 / 5,083 | 95/100 | `nvfp4-onecat-v100`；QUASAR QAT NVFP4，256K 上下文，KV 约 159 万 token |
| 1 | 93–153 | 219 | 1,467 / 1,392 | 95/100 | `nvfp4-onecat-v100`；同上，单卡；4 路以上合计封顶约 220 tok/s |

## Radeon PRO W7900 / W7900D（gfx1100，48 GB）

2026-12-21 经 GPUWorks 在单卡 Radeon PRO W7900D 48 GB（RDNA3，`gfx1100`）上实测，镜像 `gpuworks/gpuworks-runner:rocm10.0-vllm0.33.0-r2`（ROCm 10，vLLM 0.33.0），档位 `int4-vllm-amd-gfx1100-w7900`。RDNA3 没有 FP8 / FP4 矩阵运算，档位使用 `RedHatAI/Qwen3.8-27B-INT4`（W4A16，18.1 GiB），走 `RDNA3W4A16LinearKernel`，上下文 32K。试验场单请求：TTFT 0.99 s，TPOT 54-55 ms（18.3 tok/s）。平台评测扫描使用随机定长文本（输入 2048 / 输出 512 token，每个并发 3 轮，发压点为目标节点），87 个请求全部成功。

| 并发 | 输出吞吐（tok/s） | 总吞吐（tok/s） | 单用户（tok/s） | TTFT P99 | TPOT P99 |
| ---: | ---: | ---: | ---: | ---: | ---: |
| 1 | 12.2 | 63.8 | 12.9 | 2.23 s | 77.9 ms |
| 4 | 36.7 | 191 | 10.0 | 9.21 s | 104.3 ms |
| 8 | 50.1 | 261.4 | 6.7 | 18.8 s | 154.3 ms |
| 16 | 75.7 | 394.9 | 5.0 | 38.38 s | 204.8 ms |

## Radeon AI PRO R9700（gfx1201，32 GB）

2026-12-22 经 GPUWorks 在单卡 Radeon AI PRO R9700 32 GB（RDNA4，`gfx1201`，开启 ECC 后可用 29.9 GiB）上实测，镜像 `gpuworks/gpuworks-runner:rocm10.0-vllm0.33.0-r2`，档位 `int4-vllm-amd-gfx1201-r9700`。权重与 W7900 档相同，在这张卡上走 `RDNAHybridW4A16LinearKernel`。档位把并发上限设为 16：vLLM 预估计算图显存时按并发上限分配一份 KV 缓存，默认 256 路要 12.25 GiB，32 GB 卡上放不下、无法启动。KV 缓存 5.5 GiB（约 13.8 万 token），上下文 32K。单请求对话 27–30 tok/s。评测负载与 W7900 相同：

| 并发 | 输出吞吐（tok/s） | 总吞吐（tok/s） | TTFT P99 | TPOT P99 |
| ---: | ---: | ---: | ---: | ---: |
| 1 | 16.6 | 85.8 | 1.59 s | 57.5 ms |
| 4 | 50.8 | 264.6 | 6.50 s | 75.3 ms |
| 8 | 69.2 | 360.1 | 13.17 s | 111.7 ms |
| 16 | 100.0 | 520.7 | 26.36 s | 154.1 ms |
