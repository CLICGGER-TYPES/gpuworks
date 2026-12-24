# DeepSeek-V4.1-Flash-1214

DeepSeek 2026-12-12 发布的 V4.1-Flash 升级版，权重结构与 [DeepSeek-V4.1-Flash-1017](../deepseek-v4.1-flash-1017/README.zh-CN.md) 完全相同（`config.json` 一致）：748B 参数（552B 主干 + 196B Engram），1M 上下文，文本与图片输入，MIT 许可。相比 1017，1214 主要改进智能体编码与长程任务，支持并行工具调用，减少工具往返。官方推荐采样参数 `temperature=1.0`、`top_p=1.0`。

权重为原始混合 FP8/FP4，48 个分片共 510.3 GB；Hugging Face（`8108c1f`）与 ModelScope（`71adb74`）两个来源大小一致，模板两者都写了。

## 配方

| 配方 | 硬件 | 说明 |
| --- | --- | --- |
| `fp4-vllm-nvidia-b300-tp2` | B300 × 2 | vLLM 0.34（`cuda13.0-vllm0.34.0-r1`）：TP2，Engram 表放主机内存（`--engram-config {"cpu_offload":true}`），FP8 KV，1M 上下文，最多 256 个并发序列；每卡约 141 GiB 权重，放置脚本声明每卡 166 GiB |
| `fp4-sglang-nvidia-b200-tp4` | B200 / B300 / GB300 × 4 | SGLang `dev-dsv41`（镜像 `gpuworks/gpuworks-runner:cuda13.0-sglang0.5.19.dsv41.1214.20260911-r1`）：上游 Blackwell 低延迟命令，EP4，DSpark 投机解码（block 5），1M 上下文 |
| `fp4-vllm-nvidia-h200-tp4-engram-host` | H200 / H20（141 GB）× 4 | vLLM 0.34：TP4，Engram 表放主机内存，1M 上下文；每卡约 79 GiB 权重。8 卡机器可以跑两个副本 |
| `fp4-vllm-nvidia-h200-dp8-ep` | H100 / H800 / H200 / H20 × 8 | vLLM 0.34，**高吞吐**：DP8 + EP8（注意力数据并行、每卡独立 KV，专家按 EP 分片），两张 Engram 表（188.8 GiB）在 `/dev/shm` 里只放一份、8 个副本共享（`shm_bytes` 224 GiB），每卡约 46 GiB 权重，每卡最多 128 个并发序列。H200 上 8 卡共约 2.6 亿 token 的 KV |
| `fp4-vllm-nvidia-h200-tp8-dspark` | H200 / H20（141 GB）× 8 | vLLM 0.34，**低延迟**：TP8，Engram 表放 GPU，DSpark 投机解码（`--speculative-config {"method":"dspark"}`），每卡约 72 GiB 权重；单路最快，64 路以上请用 DP8 档位 |
| `fp4-vllm-nvidia-a100-tp8-dspark` | A100 / A800 80GB × 8 | vLLM 0.35（`cuda13.2-vllm0.35.0-r1`），**低延迟**：TP8，Engram 表放主机内存，DSpark 投机解码，草稿数随并发从 5 降到 1，每卡约 44 GiB 权重，最多 256 个并发序列；256 路以内用这一档 |
| `fp4-vllm-nvidia-a100-dp8-ep` | A100 / A800 80GB × 8 | vLLM 0.35，**高吞吐**：DP8 + EP8，Engram 表在 `/dev/shm` 里只放一份（`shm_bytes` 224 GiB），每卡约 58 GiB 权重，显存比例 0.95，8 卡共约 7,670 万 token 的 KV；适合 256 路以上、不在意首 token 的负载 |
| `fp4-sglang-nvidia-rtx-pro-6000-tp4-engram-host` | RTX PRO 6000 Blackwell（96 GB）× 4 | SGLang 1.0 nightly（`nightly-dev-20261214-42783e2d`，镜像 `gpuworks/gpuworks-runner:cuda13.4-sglang1.0.0.dsv41.1214.20261214-r1`）：EP4，Engram 表放主机内存（`--engram-config {"placement":"cpu"}`），128K 上下文，最多 64 个并发请求 |
| `fp4-flare-nvidia-rtx-pro-6000-tp4` | RTX PRO 6000 Blackwell（96 GB）× 4，单机 | NVIDIA Hyperflare 0.7.5（`cuda13.2-flare0.7.5-r1`）+ Local Inference Lab 的 1214 `gb202` 签名运行包：TP4，64 个请求槽，DSpark 投机解码（最多 7 个草稿 token），1M 上下文，文本与图片；Engram 表放主机内存（服务约占 260 GiB）。单路写代码约 747 tok/s，64 路约 4,300 tok/s，冷预填约 45,000 tok/s；速度取决于卡间通信，见下文 |
| `vq-ds4-nvidia-gb10-single` | DGX Spark（GB10，128 GB 统一内存）× 1 | ds4-dfm-rs（`b9a630f0`，镜像 `gpuworks/ds4-dfm-rs-dsv41:b9a630f0-r1`）+ Baekpica 的 1214 VQ GGUF：路由专家 VQ 编码、其余 Q4_K，带原生 MTP 头，113.6 GB 常驻；Engram 表从 NVMe 读取；带视觉塔，可输入图片。单路服务。权重约 317.6 GB，Hugging Face 与 ModelScope（`gpuworks/DeepSeek-V4.1-Flash-1214-VQ-GGUF`）两个来源 |
| `vq-ds4-nvidia-gb10-single-relaxed` | DGX Spark（GB10）× 1 | 同上，镜像 `b9a630f0-r2`，设置 `DS41_RELAX_P=0.05`：temperature 0 时，目标模型给出概率 ≥ 5% 的草稿 token 也接受。写代码快约 25%，HumanEval 低 1–2 个点（有损）；temperature > 0 的请求不受影响 |
| `fp8-pico-nvidia-gb10-tp4` | DGX Spark（GB10）× 4，每节点 1 卡，**RoCE 交换机** | Pico v2 spark-max Wave 12 引擎（126 个会话槽、640 行宽步，本档输出逐位精确）+ Mia's AI Lab 1214 配方的前端（1214 编码、图像输入、Anthropic `/v1/messages`），1M 上下文；权重按 rank 预转换，见下文 |
| `fp8-pico-nvidia-gb10-tp4-max-speed` | 同上 | 同一引擎与权重，Wave 12 的 max-speed 档：FP4/FP8 解码与预填充路径、OEA 与重新校准的门控；高并发吞吐约为默认档的 1.4–1.6 倍，输出不再逐位精确 |
| `fp8-pico-nvidia-gb10-tp4-turbo` | 同上 | max-speed 再加放宽的草稿接受与验证行的 MoE 专家裁剪：单路约 1.6 倍，**有损**（单路 GSM8K 94.5%，默认档 99.0%） |
| `fp8-pico-nvidia-gb10-tp4-ring` | DGX Spark（GB10）× 4，**环形组网（无交换机）** | 默认档的引擎与权重，走环形组网（`--topology ring`）；**尚未在真机上验证** |
| `exl3-tensorfold-nvidia-gb10-tp2` | DGX Spark（GB10）× 2，每节点 1 卡，RoCE | Mia's AI Lab 1214 双机配方（TensorFold `83b5b7f1` + 74 个补丁），Mia-AiLab EXL3 2.9bpw 权重，Engram 按 rank 打包，TP2，1M 上下文，8 个并发槽，图像输入，Anthropic `/v1/messages`；见下文 |
| `maya-xs-nvidia-rtx4090-48g` | RTX 4090 48G × 1 | Project Maya 1.2.19（`cuda13.0-maya1.2.19-r4`）+ Maya-XS IQ1_S GGUF（专家约 1.6 bit，连同 DSpark 草稿模型与视觉塔共 283 GB）：显存放不下的专家锁定在主机内存，Engram 表从磁盘读取；开启 DSpark，4 路会话、每路 256K 上下文，可输入图片，见下文 |
| `maya-xs-nvidia-rtx3090-x2` | RTX 3090 24G × 2 | 同上引擎与权重，层分到两张卡上 |
| `maya-xs-nvidia-rtx5090-32g` | RTX 5090 32G × 1 | 同上引擎与权重；显存只放得下约 19% 的专家，decode 明显慢于 96G 卡，见下文 |
| `maya-xs-nvidia-rtx5090-96g` | RTX 5090 96G（改装）× 1 | 同上引擎与权重；约 79% 的专家放进显存，单路 decode 约 150 tok/s，见下文 |
| `w4a8-sglang-hygon-k100ai-tp8-dspark` | 海光 K100 AI（gfx928，64 GiB）× 8，单机 | SGLang 0.5.18，TP8，W4A8，Engram 主机卸载，DSPARK 块长 4。1M 上下文，支持图片。 |
| `w4a8-sglang-hygon-bw-dp8-dspark` | 海光 BW1000（64 GiB）× 8，单机 | SGLang 0.5.23（`dtk26.04-sglang0.5.23-r4`）：W4A8 量化权重（`gpuworks/DeepSeek-V4.1-Flash-1214-Channel-INT4-w4a8`），189 GiB Engram 主机内存卸载，DP8+EP8 DeepEP/DeepGEMM + DSPARK 块 5，内置 4 个零额外显存融合 Triton 算子与纯单流图折叠，支持 Radix 前缀缓存，见下文实测 |
| `w4a8-sglang-ppu-810e-tp8-dspark` | 平头哥 PPU-ZW810E（96 GB）× 8 | SGLang 0.5.23（`hggc13.0-sglang0.5.23-r1`）：直接加载官方原版 FP8/FP4 权重，启动期通过内置资产将 `[32,32]` MXFP8 稠密层转为 BF16、将路由专家按 MSE 最优截断转为对称 INT4 W4A8（直通 PPU DeepGEMM INT8×INT4 内核）并优化小批量 `wo_a` 投影，Engram 表放主机内存，开启 DSpark（block 5）与图级重叠、稀疏索引显存优化，`--chunked-prefill-size 8192`，256K 上下文，KV 池约 1,623 万 token |
| `fp4-sglang-ppu-810e-tp8-1m` | 平头哥 PPU-ZW810E（96 GB）× 8 | 同上镜像与原版权重，保留原生 MXFP4 W4A16 专家精度，不开投机解码，原生 1M 上下文，KV 池约 1,535 万 token |
| `fp8-sglang-ppu-m890p-dp8-dspark-1m` | ZW-M890P（144 GiB，可用 126.7 GiB）× 8，单机 | SGLang 0.5.23（`hggc13.0-sglang0.5.23-r6`）：原版 1214 混合 FP8/FP4 权重，DP8 + EP8 + DP-LM-Head，W4A4 MXFP4 MegaMoE + FlashMLA Mega + DSPARK（block 5），189.1 GiB Engram 卸载主机内存，Track B `channelwise` 加载期 FP8 重打包（零额外显存），v4.1 无损 pre-`lm_head` 同步（`0/300` 乱码），DeepSelect 行分块防 1M OOM（`--mem-fraction-static 0.76`），PCCL 绑定 `lo` 且冷启动超时 7200 秒。已于 8× ZW-M890P 实测：`c=1` 196.9 tok/s、`c=64` 3,084.9、`c=256` 6,711.8（峰值 16,915）、`209.5K` Prefill 10.34 s（18.4K/卡）、`GSP c=2048` 24,641.5 tok/s、1M（1,027,066 token）4/4 0 OOM。默认不开 L2 HiCache 以兼容 < 1 TiB 内存主机（≥ 1 TiB 主机可按需开启） |
| `fp8-sglang-ppu-m890p-tp8-cp8-dspark-1m` | ZW-M890P（144 GiB）× 8，单机（**TP8+CP8 变体尚未独立真机实测**） | 同上 `r6` 镜像与全部防乱码/防 OOM/PCCL `lo` 加固栈，以 TP8 + EP8 + CP8（`interleave`）替代 DP8，面向低并发超长输入单流低 TTFT 场景 |
| `w4a8-vllm-ascend-910b-dp8-dspark` | 昇腾 910B（64 GiB）× 8，单机，≥ 384 GiB 主机内存 | vLLM-Ascend `v0.34.0rc1`（`cann9.3-910b-vllm0.34.0rc1-r1`），**均衡 / 高并发**：DP8 + EP8 + DSPARK（K=5）+ 混合 MoE 路由，8 路共享 189.42 GiB INT8 Engram 表，843 万 KV tokens；内置资产在 4 KiB 页主机自动回退 2 MiB 对齐 SysV SHM 以命中透明大页 |
| `w4a8-vllm-ascend-910b-tp8-dspark` | 昇腾 910B（64 GiB）× 8，单机，≥ 384 GiB 主机内存 | 同上镜像与权重，**低延迟**：TP8 + EP8 + DSPARK（K=5），1M 上下文，Engram 按 TP8 切分至主机内存（每 rank 约 25.75 GiB，不依赖共享内存与宿主机透明大页），单路解码与长输入冷预填更快 |

Engram 放主机内存的配方需要约 200–256 GiB 以上空闲主机内存（海光 8 卡建议 ≥ 384 GiB；PPU 档位另声明 256 GiB `/dev/shm` 与 `memlock_unlimited`）。vLLM 配方用 CUDA 13 镜像，主机驱动需 ≥ 580。

## 实测（2026-12-14，平台评测）

容器节点（RunPod / Vast，无 docker，udocker 运行时），server 与 agent 同机，评测从节点本机直连实例。tokenizer 用模型原版。长输入单路、输出自然结束；对话用内置 OASST 多轮数据；随机负载为 4K 随机输入、输出自然结束。每个点只跑平台允许的最少请求数，都是单次观测。全部请求成功（PRO 6000 的 128K 以上请求超出配方上下文，见下）。

**长输入首 token 时间（单路）**

| 配方 | 33.5K | 134K | 209.5K | TPOT |
| --- | ---: | ---: | ---: | ---: |
| B300 × 2 · vLLM 0.34 | 0.46 s | 1.87 s | **3.04 s** | 4.6 ms |
| B300 × 4 · SGLang + DSpark | 1.13 s | 4.62 s | 7.28 s | 3.1 ms |
| H200 × 4 · vLLM 0.34 | 0.93 s | 3.42 s | 5.57 s | 7.2 ms |
| RTX PRO 6000 × 4 · SGLang | 2.5 s | 超出 128K 上下文 | 超出 128K 上下文 | 10.4 ms |

**多轮对话（OASST）输出吞吐**

| 配方 | 1 路 | 16 路 | 64 路 | 64 路 TPOT P50 |
| --- | ---: | ---: | ---: | ---: |
| B300 × 2 · vLLM 0.34 | 210 tok/s | 1,571 tok/s | **3,360 tok/s** | 17.0 ms |
| B300 × 4 · SGLang + DSpark | **294 tok/s** | 1,570 tok/s | 2,889 tok/s | 19.8 ms |
| H200 × 4 · vLLM 0.34 | 137 tok/s | 1,174 tok/s | 2,756 tok/s | 20.7 ms |
| RTX PRO 6000 × 4 · SGLang（两对 PIX） | 90 tok/s | 494 tok/s | 1,025 tok/s | 56.6 ms |

**4K 随机输入，64 路**：B300 × 2 vLLM 总吞吐 35,257 tok/s，B300 × 4 SGLang 27,456 tok/s，H200 × 4 vLLM 23,333 tok/s。

- KV 容量：B300 × 2 vLLM 5,124 万 token（1M 请求可并发 48.9 个）；B300 × 4 SGLang 4,768 万；H200 × 4 vLLM 1,363 万。
- 启动到就绪：B300 × 4 SGLang 约 13 分钟，B300 × 2 vLLM 约 17 分钟，H200 × 4 vLLM 约 30 分钟（udocker 下编译较慢），PRO 6000 约 13 分钟。vLLM 配方把 `VLLM_ENGINE_READY_TIMEOUT_S` 设为 3600。
- 选型：同样 Blackwell，vLLM 两卡的 prefill 和高并发吞吐都更好，SGLang 四卡的 DSpark 单路最快。Hopper 上用 vLLM。
- RTX PRO 6000 的并发吞吐取决于卡间拓扑：上表来自 4 张卡两两挂在同一 PCIe 交换芯片下（`nvidia-smi topo -m` 显示 PIX）的机器；卡各自直连 CPU（NODE）或跨 CPU（SYS）的机器上，16 路只有约 190–220 tok/s。选机器时先看拓扑。

## 实测：8 × H200（2026-12-17）

Vast 8 × H200 SXM（NVSwitch 全互联，2 × Xeon Platinum 8568Y+，2 TB 内存），在机器上直接运行与平台生成的启动命令相同的 vLLM 命令，用 `gpuworks-agent bench`（与平台评测同一实现）发压：随机输入、`ignore_eos` 固定输出长度，每个并发点 3 倍并发数的请求（1K/8K 为 2 倍）。对照组是上面的 `fp4-vllm-nvidia-h200-tp4-engram-host`（4 卡）在同一台机器、同一负载下的结果。

**1K 输入 / 1K 输出，输出吞吐（tok/s）与单用户速度（tok/s/用户）**

| 配方 | 卡数 | 1 路 | 16 路 | 64 路 | 256 路 | 512 路 |
| --- | ---: | ---: | ---: | ---: | ---: | ---: |
| TP4 · Engram 主机内存（对照） | 4 | 134（136/用户） | 1,390 | 3,312 | 6,430（TPOT 38.7 ms） | — |
| `fp4-vllm-nvidia-h200-tp8-dspark` | 8 | **318（309/用户，TPOT 3.2 ms）** | **1,628** | 3,039 | 3,258 | — |
| `fp4-vllm-nvidia-h200-dp8-ep` | 8 | — | 1,233 | **3,939** | **9,926** | **15,891（TPOT 29.6 ms）** |

**DP8 档位的其他长度**

| 负载 | 16 路 | 64 路 | 256 路 |
| --- | ---: | ---: | ---: |
| 8K 输入 / 1K 输出：输出 / 总吞吐 | 1,110 / 10,224 | 3,256 / 29,999 | 6,615 / **60,940** |
| 1K 输入 / 8K 输出：输出吞吐 | 1,301 | 4,298 | **10,895**（TPOT 23.3 ms） |

- TP8 DSpark 档位的长输入首 token（单路）：32K 0.77 s、128K 3.03 s、200K 4.85 s；DSpark 每步平均多接受 1.65 个草稿 token。
- DP8 档位 Engram 表放 GPU（`{"cpu_offload":false,"embedding_across_dp":true}`）与放主机内存共享一份相比，吞吐只高不到 1%（512 路 16,030 对 15,891），模板选主机内存：每卡省出约 24 GiB 显存，H100 / H800（80 GB）按显存也放得下（只在 H200 上实测）。
- 8 卡 TP 不投机时批量伸缩很差（16 路只有 714 tok/s）：单 KV 头在每张卡上各存一份，每层都要 all-reduce。高并发用 DP8，单用户用 TP8 + DSpark。
- DSpark 在 64 路以内更快，256 路以上验证草稿反而占用算力（DP8 + DSpark 512 路只有 11,155）。
- MoE 计算核保持默认（humming）：`--moe-backend marlin` 慢约 25%，triton 核不支持该模型的激活；`--all2all-backend deepep_low_latency` 启动时缓冲区超限。
- 8 卡档位需要 Docker 节点：在无 docker 的 udocker 节点上，PRoot 单线程跟踪 8 个 rank 的系统调用，启动远超一小时；`embedding_across_dp` 还依赖进程间传递文件描述符，PRoot 下不可用。

## 实测：8 × A100（2026-12-22）

8 × A100-SXM4-80GB（NVLink 全互联，2 × EPYC 7532，1.9 TB 内存），直接运行 vLLM 0.35.0，压测工具和负载与上面的 H200 相同，每个并发点 3 倍并发数的请求。低延迟档 1K/1K 跑三轮、高吞吐档跑两轮，取中位数；其余为单次。A800 未实测。

**1K 输入 / 1K 输出，输出吞吐（tok/s）**

| 配方 | 1 路 | 16 路 | 64 路 | 128 路 | 256 路 | 512 路 |
| --- | ---: | ---: | ---: | ---: | ---: | ---: |
| `fp4-vllm-nvidia-a100-tp8-dspark` | **232** | **1,339** | **2,273** | **3,199** | 4,250 | — |
| `fp4-vllm-nvidia-a100-dp8-ep` | — | 763 | 2,148 | — | **4,440** | **6,157**（TPOT 73.6 ms） |
| H200 TP8 DSpark（对照） | 318 | 1,628 | 3,039 | — | 3,258 | — |
| H200 DP8 EP（对照） | — | 1,233 | 3,939 | — | 9,926 | 15,891 |

**首 token 时间 P50（1K / 1K）**：低延迟档 1 路 125 ms、64 路 268 ms、256 路 747 ms；高吞吐档 64 路 2.0 s、256 路 3.7 s、512 路 4.0 s。

**8K 输入 / 1K 输出，输出 / 总吞吐（tok/s）**

| 配方 | 16 路 | 64 路 | 256 路 |
| --- | ---: | ---: | ---: |
| `fp4-vllm-nvidia-a100-tp8-dspark` | 1,058 / 9,750 | 1,422 / 13,099 | — |
| `fp4-vllm-nvidia-a100-dp8-ep` | 624 / 5,747 | 1,470 / 13,548 | 2,304 / 21,218 |
| H200 DP8 EP（对照） | 1,110 / 10,224 | 3,256 / 29,999 | 6,615 / 60,940 |

- 低延迟档长输入首 token（单路）：32K 1.42 s、128K 5.58 s、200K 8.81 s，约为 H200 的 1.8 倍。OASST 多轮对话：1 路 282 tok/s/用户，16 路 1,434 tok/s。
- 单路速度随草稿命中率变化：三轮为 183–233 tok/s，推理步速相同。
- 草稿数按并发切换：`[[1,4,5],[5,64,3],[65,128,2],[129,256,1]]`。固定 5 个时 64 路低约 10%，固定 3 个时单路低约 9%。129 路以上完全不用草稿，256 路吞吐只多 4%，首 token 却从 0.75 s 变成 2.0 s。
- 不要加 `--disable-custom-all-reduce`：A100 的两步 all-reduce 核依赖它。同样固定 3 个草稿，关掉它并只给解码编译计算图后，单路从 267 降到 183 tok/s。
- A100 不支持 `--moe-backend humming`（需要 FP8 激活）和 DSpark 自适应验证，两者都会在启动时报错；TP8 再加 `--enable-expert-parallel` 慢 8–13%。
- Engram 表放 GPU 后每卡权重 67 GiB，KV 放不下 1M 上下文；低延迟档并发上限设 512 时，草稿验证的临时显存同样挤掉 KV。
- 准确性：GSM8K 全量 1,319 题，低延迟档 96.5%，高吞吐档 96.6%。

## 功能

- 思考：SGLang 默认不思考，请求带 `chat_template_kwargs: {"thinking": true}` 开启，思考内容在 `reasoning_content`；vLLM 默认思考，`{"thinking": false}` 关闭，思考内容在 `reasoning` 字段。
- 工具调用：两个引擎都用 DeepSeek-V4.1 的工具解析器，「北京和上海现在天气怎么样？」一次返回两个并行调用，回填结果后正确汇总。

## 平头哥 PPU-ZW810E 实测（2026-12-14）

在单机 8 × PPU-ZW810E（96 GiB HBM3，同一 CPU Socket 的 8 卡 ICN 互联域，驱动 1.6.1，官方公网镜像 `hggc13.0-sglang0.5.23-r1`）上直接加载 `DeepSeek-V4.1-Flash-1214` 官方原版权重实测：

**解码、并发与热缓存场景**

| 场景 | `fp4-sglang-ppu-810e-tp8-1m`（原生 FP4，1M） | `w4a8-sglang-ppu-810e-tp8-dspark`（实时 W4A8 + DSpark） |
| --- | ---: | ---: |
| 单用户冷启代码生成（1024 输出） | 61.3 tok/s（TPOT 16.3 ms） | **182.4–199.8 tok/s（峰值 219.6，TPOT 5.01 ms）** |
| 单用户代码生成（开思考） | 61.3 tok/s（TPOT 16.3 ms） | **173.8 tok/s（TPOT 5.75 ms）** |
| 热缓存 Agent 代码编辑（B=1 / B=8 / B=32） | — | **171.7 / 754.6（TTFT 436 ms） / 1,542.8 tok/s（E2E 1,243.9 tok/s）** |
| 真实文本并发 C=16 / C=32（512 输出） | 381.4 / 600.3 tok/s | **801.9 / 1,092.5 tok/s**（TTFT 0.59 / 1.02 s） |
| 真实文本并发 C=64（512 输出） | — | **1,380–1,391 tok/s**（TTFT 1.42 s，TPOT 36.8 ms） |
| 平台内置 OASST1 多轮对话（C=1 / 16 / 32 / 64，自然结束） | — | **103.6 / 419.6 / 615.3 / 822.9 tok/s**（峰值 1,019.8，C=64 TPOT P50 61.9 ms，427/427 全成功） |
| 随机负载 2048/512 · C=64 | 768.8 tok/s（总吞吐 3,196 tok/s） | 731.0 tok/s（总吞吐 3,039 tok/s） |
| 精度与功能验证 | 思考、3 城市并行工具调用、`carrots.jpeg` 全通过 | **GSM8K-20 20/20（100%）**、**NIAH 12/12（1K–256K）**、非贪心 `temp=1.0` 16/16、思考、并行工具调用、图像理解全通过 |

**Prefill 与长上下文实测（`w4a8-sglang-ppu-810e-tp8-dspark`，KV 池 1,623 万 token，0 OOM）**

| 长上下文 / Prefill 场景 | 实测结果 |
| --- | ---: |
| 1K–256K 单路冷启 Prefill + NIAH（12/12 100% 通过） | 8K **1.09 s（7,672 tok/s）**；32K **3.80 s（8,827 tok/s）**；64K **7.57 s（8,870 tok/s）** |
| 128K / 256K 单路冷启 Prefill 与解码 | 128K **16.04 s（8,413 tok/s，解码 160.1 tok/s）**；256K **32.36 s（7,954 tok/s，冷解码 150.6 / 热解码 169.2 tok/s）** |
| 冷启并发 Prefill（`8K×16` / `16K×8`） | **6,894 tok/s** / **8,377 tok/s** |
| 5×5 长上下文 × 并发矩阵（1K–128K × B=1–32，25/25 全通过） | 128K 速度保持率 **95.4%–104.4%**；**128K B=32** 流式聚合 **1,045.9 tok/s**（E2E **709.5 tok/s**，前缀缓存命中 **99.9%**） |
| `fp4-sglang-ppu-810e-tp8-1m` 长上下文 29.6K / 98.7K TTFT | 7.72 s / **9.20 s（10,732 tok/s）** |

- PPU-ZW810E 档位将 `--max-running-requests` 设为 `64`，与 `--cuda-graph-max-bs-decode 64` 对齐，避免超并发跌出 CUDA Graph 导致延迟劣化。
- PPU-ZW810E 档位将 `--dist-timeout` 和 `--watchdog-timeout` 设为 `3600`，与启动上限 `start_timeout_sec` 对齐，避免冷启动时 rank 0 编译 DeepGEMM 太久，其他 rank 提前等待超时退出。调大启动上限时，这两项要一起调整。
- 多卡部署建议优先将 8 张卡分配在同一 CPU Socket 的 ICN 互联域内。

## 注意

- 1214 模板只收录在 1214 权重上实测过的档位。1017 模板里的 H200 8 卡 SGLang、DeepInfer、pico 及昇腾 910C/A3 档位依赖 1017 专用的转换权重或尚未在 1214 上验证，没有复制过来；DGX Spark 档位用 1214 重新转换的权重，见下文。
- 在无 docker 的 udocker 节点上，8 个 rank 同时加载权重会被 PRoot 的系统调用开销拖慢（实测 8 卡 TP 30 分钟内加载不完），这类节点上 H200 用 4 卡档位；标准 Docker 节点上 8 卡用 DP8（高吞吐）或 TP8 DSpark（低延迟）档位。
- vLLM 0.31（`cuda12.9-vllm0.31.0-r2`）不含 B300（SM103）的 `cooperative_topk` 内核，在 B300 上启动报 `no kernel image is available`，请用 0.34 镜像。

## 海光 K100 AI（8 卡 W4A8，1M 上下文）

选择 `w4a8-sglang-hygon-k100ai-tp8-dspark`，使用专用镜像 `dtk26.04-sglang0.5.18-r1` 和权重 `gpuworks/DeepSeek-V4.1-Flash-1214-Channel-INT4-w4a8`（版本 `2b0b18fe1e5552b175925e17bfb13c477c9d1b4f`）。支持文字和图片。GPUWorks 直接启动 SGLang，保留前缀缓存。Attention 和 MoE 都用 TP8，Indexer 使用 LightOp FP4 分页打分，小批量专家计算使用 Triton W4A8。

- 单请求的输入和输出合计上限为 1,048,576 token。总 token 池为 1,114,112，最多运行 8 个请求、排队 16 个。长请求共用池容量，可能排队。队列满时可返回 HTTP 503。
- 预填充分块与单批预填充预算均为 8,192 token，`--prefill-decode-interval 160`，DSPARK 块长 4，解码图覆盖批量 1 到 8。
- 每卡物理显存 64 GiB，按 0.87 估算静态预算约 55.7 GiB。调度声明的 55 GiB 是启动估算值，运行时还需要工作区。Engram 表约占 189 GiB 主机内存，实测主机内存 409 GiB，容器共享内存上限 256 GiB。
- 共享 Engram 表使用 HSA IPC。若容器策略禁止 `get_mempolicy`，启动前脚本校验分配器后，在容器的 `/opt/gpuworks/k100-engram-compat` 下准备使用默认内存策略的兼容版本。无需放宽宿主机安全策略。

### K100 AI 实测（2026-12-20）

GPUWorks 单机 Docker 部署，8 张 gfx928，驱动 `6.3.30-V1.4.1a`，DTK 26.04.1，SGLang 0.5.18。直连引擎流式接口 `/v1/chat/completions`。每档并发预热一轮，再测一轮。每条请求使用独立随机文本，输入 100,000 token，固定输出 200 token。TTFT 包含排队时间。TPOT 先逐请求计算首末输出事件的时间差除以 199，再取平均。

| 客户端并发 | 平均 TTFT（秒） | 平均 TPOT（ms/token） | 最大 TPOT（ms/token） | 整批耗时（秒） |
| ---: | ---: | ---: | ---: | ---: |
| 1 | 55.909 | 21.420 | 21.420 | 60.173 |
| 2 | 86.550 | 14.360 | 14.838 | 117.161 |
| 3 | 116.338 | 16.370 | 17.823 | 176.635 |
| 4 | 145.906 | 16.803 | 18.520 | 236.398 |
| 8 | 262.746 | 15.683 | 16.840 | 469.228 |

8 路独立长输入同时提交，首字等待约 59 至 466 秒，输出时段没有重叠。另用 `/generate` 预填充 99,840 个公共 token，再为每个请求追加 160 个不同的 token，固定输出 200 token。连续 3 批都观察到 8 路同时输出，平均 TTFT 为 1.660 秒，平均 TPOT 为 20.841 ms/token，平均整批 6.292 秒，不计首次构建公共前缀的时间。

短输入另测。独立的 384 输入、200 输出测了 3 批，4 路与 8 路的平均 TPOT 分别为 18.232 和 30.850 ms/token。8,192 输入、512 输出测了 1 批，4 路与 8 路分别为 21.955 和 27.927 ms/token。

通过 GPUWorks 调试入口实测，1,048,320 个输入 token 加 200 个输出 token 成功，首字约 1,083 秒。输入 1,048,577 个 token 返回 HTTP 400。直连引擎同时提交两条各 1,048,320 输入、200 输出的请求，均成功，分时完成共约 36 分钟。单卡采样峰值 57,608 MiB（总量 65,520 MiB），未见 OOM 或容器重启。随后文字和图片问答均成功。

上表未启用 profiler。此前一次独立采样写出 8 份 trace 后，采样请求没有结束，建议在隔离副本上抓取。

## 海光 BW1000（8 卡 W4A8 + Engram 卸载 + DSPARK）

`w4a8-sglang-hygon-bw-dp8-dspark` 面向单机 8 × 64 GiB 海光 BW1000（`gfx936`，全互联 HSW，主机内存建议 ≥ 384 GiB），使用已发布至 ModelScope 的 W4A8 量化权重 `gpuworks/DeepSeek-V4.1-Flash-1214-Channel-INT4-w4a8`（492.60 GB / 458.77 GiB，其中 189.13 GiB Engram 表卸载至主机内存，每卡驻留 48.34 GiB 主干权重 + 1.68 GiB DSPARK 草稿权重）。镜像 `gpuworks/gpuworks-runner:dtk26.04-sglang0.5.23-r5` 内置零额外显存的定制 Triton 融合算子套件（1-warp MoE 路由门、全 43 层 `D=2304` SwiGLU-clamp + INT8 量化融合、全 M 无上限 358–370 TOPS `wo_a` 与调优 `lm_head`/`markov_head`、BF16 extra-KV fold、逆向 RoPE + INT8 量化融合、长文稀疏 MQA 分块上限修复），并配合 48-SM DeepEP 通信配置与 `--mem-fraction-static 0.87 --max-total-tokens 327680 --chunked-prefill-size 16384`（整机 262 万 HBM KV tokens，每卡预留约 1.84 GiB 预填显存裕量）。

实测于 2026-12-15（8 × 海光 BW1000 64 GiB，驱动 `6.3.31-V1.5.3.beta`，503 GiB 主机内存）：

| 场景 | 指标 | 实测结果 |
| --- | --- | ---: |
| 单流对话 / 代码 / 数学 / 长数学（256 输出） | 单路解码速度 | **78.8 / 122.3 / 114.9 / 142.6 tok/s** |
| Agent 代码编辑热稳态（B=1 / B=8 / B=32） | 单流 / 聚合流吞吐（E2E） | **184.5 / 1,189.5 / 3,750.1 tok/s**（B=32 E2E **2,924.3**） |
| 16 并发 / 32 并发 / 64 并发（256 输出） | 聚合输出吞吐 / TTFT P50 | **1,339.3 / 2,321.5 / 3,489.3 tok/s**（707–751 ms） |
| 32 并发 / 64 并发稳态（512 输出） | 聚合输出吞吐 / 单用户解码 P50 / TTFT P99 | **2,529.9 / 3,546.8 tok/s** / 87.1 & 59.3 tok/s / 618 ms |
| 冷启单路 Prefill（8K / 16K / 32K / 64K / 190K） | 预填速率 | **4,352 / 4,602 / 4,768 / 4,800 / 4,364 tok/s** |
| 冷启并发 Prefill（8K×8 / 8K×16 / 16K×8） | 聚合预填速率 | **23,645 / 26,114 / 25,118 tok/s**（0 错误） |

- 精度与功能全部验证通过：GSM8K 前 100 题（32 并发，开思考，贪心）零报错、人工核对数学正确率 **98/100（98.0%）**；大海捞针冷启覆盖 **4K–190K 全档位 100% 精准召回**，30K 热缓存命中 **99.52%**（TTFT 5,931 ms → **331.2 ms**，**17.9×**）；1214 并行工具调用 3/3、可执行 Python 3/3、推理思考 3/3 全部通过。
- 容器运行时建议：8 卡并发加载 458.8 GiB 分片与 189.1 GiB Engram 表时，标准 Docker/containerd 运行时冷启动最快；无特权 `runveil` 运行时同样兼容，但权重加载时间会因 PRoot 系统调用开销略长。

## 昇腾 910B（8 卡 W4A8 + Engram 卸载 + DSPARK + 1M 上下文）

面向单机 8 × 64 GiB 昇腾 910B（Atlas A2，全互联 HCCS，主机内存建议 ≥ 384 GiB），均使用已发布至 ModelScope 的昇腾 W4A8 量化权重 `gpuworks/DeepSeek-V4.1-Flash-1214-w4a8-Ascend`（492.49 GiB / 528.81 GB，基于 `msmodelslim` QuaRot + FlexAWQ-SSZ + FlexSmoothQuant 量化）、内置多架构公网镜像 `swr.cn-southwest-2.myhuaweicloud.com/gpuworks/gpuworks-runner:cann9.3-910b-vllm0.34.0rc1-r1`（CANN `9.3.0`、vLLM `0.34.0`，支持华为 SWR 与 `quay.io` 公网直拉）及可重现资产包 `assets/dsv41-ascend-910b.tar.gz`（源码见 `build/inference-templates/deepseek-v41-ascend-910b`），提供两个互补档位：

- **`w4a8-vllm-ascend-910b-dp8-dspark`（默认均衡 / 高并发吞吐）**：采用 DP8 + TP1 + EP8 + DSpark `K=5`、`--kv-cache-memory-bytes 4850000000`、`HCCL_BUFFSIZE=512`、`lmhead_tensor_parallel_size: 8`、`--no-swa-bounded-replay` 及资产包中的融合 Triton `ENGRAM_ROTATED_GATE` 与混合 MoE 路由，8 个 DP 副本共提供 843 万 HBM KV tokens，共享一份约 189.42 GiB 的主机内存 INT8 Engram 表。
  - **4 KiB 页内核与透明大页（THP）注意**：在 4 KiB 页大小的宿主机上，Docker 默认挂载的 `/dev/shm` tmpfs 不带 `huge=` 选项，不会继承宿主机 `shmem_enabled=advise`；若 206 GiB Engram 表退化为约 5,400 万个 4 KiB 小页，注册阶段会耗尽 NPU 设备侧 `devmm` 页表内存并报 `aclrtHostRegisterV2 failed: rc=207001`（`dmesg` 见 `devmm_shm_send_info_to_dev ... ret=-12`）。内置资产包在 4 KiB 页主机上若检测到 `/dev/shm` 未带 `huge=` 而宿主机 `/sys/kernel/mm/transparent_hugepage/shmem_enabled` 为 `advise`/`always`/`within_size`，会自动回退到 2 MiB 对齐的 SysV SHM 以命中透明大页；若宿主机 `shmem_enabled` 为 `never`/`deny`，需在宿主机开启 `echo advise > /sys/kernel/mm/transparent_hugepage/shmem_enabled`（或 `force`），或改选下方 `tp8-dspark` 档位。
- **`w4a8-vllm-ascend-910b-tp8-dspark`（低延迟 / 单路与长输入预填最快）**：采用 TP8 + EP8 + DSpark `K=5`（`FULL_DECODE_ONLY` ACL Graph）、`HCCL_BUFFSIZE=1024`、`enable_fused_mc2: 2` 与 `enable_flashcomm1: true`。INT8 Engram 表按 TP8 切分卸载至主机内存，每 rank 仅锁页约 25.75 GiB、不依赖 `dp_shared_memory` 或宿主机 shmem 透明大页。单路解码、中低并发 Agent 与单路长输入 Prefill 速度显著优于 DP8，64 路以上高并发场景选 `dp8-dspark`。

实测于 2026-12-15（8 × 昇腾 910B3 64 GiB，aarch64，CANN `9.3.0.P257`，vLLM `0.34.0`，vLLM-Ascend `v0.34.0rc1`）：

| 场景 | 指标 | `tp8-dspark`（低延迟） | `dp8-dspark`（均衡 / 高并发） |
| --- | --- | ---: | ---: |
| 单路对话 / 代码 / 长数学 | 解码速度 | 60.3 / **109.5** / **105.9 tok/s** | **67.5** / 103.5 / 100.3 tok/s |
| C=1 / C=4 / C=16（256 输出） | 聚合输出吞吐 | **91.9** / 341.6 / 1,010.1 tok/s | 84.8 / **348.3** / **1,388.1 tok/s** |
| C=32 / C=64（512 输出） | 聚合输出吞吐 | 1,824.2 / 2,848.9 tok/s | **2,323.6 / 4,034.5 tok/s** |
| C=64 单用户 P50（512 输出） | 单用户解码速度 | 51.7 tok/s/user | **77.8 tok/s/user** |
| C=128 / C=192 / C=256（512 输出） | 聚合输出吞吐 | — | **6,090.2 / 7,392.3 / 8,507.9 tok/s** |
| Agent 代码编辑热稳态（B=1 / B=8 / B=32 / B=64） | 聚合流吞吐 | **133.3 / 1,006** / 2,722 / — tok/s | 128.4 / 753 / **3,184 / 5,555 tok/s** |
| 冷启单路 Prefill（32K / 64K） | 预填速率 | **7,513 / 7,331 tok/s** | 4,560 / 4,472 tok/s（4K–285K 稳态 4,177–4,655） |
| 冷启并发 Prefill（4K×8 / 16K×8） | 聚合预填速率 | 8,133 / 7,834 tok/s | **13,250 / 12,527 tok/s**（0 错误） |
| 前缀缓存热命中（30K / 43K） | 命中率 / TTFT | — | **99.96% → 538 ms（12.4×）** / **99.89% → 582 ms（16.3×）** |

- 精度与功能全回归通过（基于 `dp8-dspark` 同权重同镜像）：GSM8K 前 100 题（32 并发，开思考，贪心）零报错、人工核对数学正确率 **98/100（98.0%）**；大海捞针冷启覆盖 **4K–285K 共 9 档长度 100% 精准召回**；1214 并行工具调用 3/3、思维链分离、可执行 Python 生成 3/3、原生多模态图像理解全部通过。

## DGX Spark 单机实测（2026-12-15）

一台 DGX Spark（GB10，128 GB 统一内存，本地 NVMe），GPUWorks 部署，temperature 0、单路：

| 项目 | `vq-ds4-nvidia-gb10-single` | `vq-ds4-nvidia-gb10-single-relaxed` |
| --- | ---: | ---: |
| prefill（8K–64K 上下文） | 约 1,800 tok/s，64K 输入首 token 约 37 s | 同左 |
| decode：散文 / 长代码 | 约 32 / 45.3 tok/s | 散文同左 / 56.5–57.9 tok/s |
| 平台评测：随机 1K / 4K 输入首 token、逐 token 耗时 | 1.28 s、31.8 ms / 2.57 s、29.7 ms | — |
| GSM8K 前 200 题 | 98.5% | 98.0–98.5% |
| HumanEval 164 题 | 94.5% | 92.1–93.3% |
| 读图（211 / 794 个图像 token） | 首 token 1.31 / 3.58 s | — |

- 首次部署会把 40 个 GGUF 分片拼成一个文件放进状态目录并核对 sha256，之后的启动直接用。
- ds4-dfm-rs 启动前按空闲内存估算能否装下。出租方把 `vm.min_free_kbytes` 调到 1 GiB、`vm.watermark_scale_factor` 调到 200 的机器会少约 9 GB 可用内存，引擎会拒绝启动（`quote_overflow`），改回内核默认值（67584 / 10）即可。
- ds4-dfm-rs 不理会 `ignore_eos`，随机 token 输入时输出会提前结束，平台评测的平均输出吞吐偏低，比较速度时看逐 token 耗时。
## DGX Spark（GB10）× 4

四台 DGX Spark 以 TP4 运行，每台一个 rank，rank 之间走 RoCE；rank 0 对外提供 OpenAI 兼容接口与 Anthropic `/v1/messages`，并运行图像编码器。

- **引擎与前端**：镜像 `swr.cn-southwest-2.myhuaweicloud.com/gpuworks/pico-dgx-ds4:mia1214-2f87081-r3` 内含两套引擎：Mia's AI Lab `DeepSeek-V4.1-Flash-1214-4x-DGX-Sparks` v1.2（`2f87081`，16 个会话槽）与 Pico v2 spark-max Wave 12（bonellisystems `fa535b1`，126 个会话槽），前端都用 Mia 配方的 dsfront（1214 编码）。模板各档通过启动器的 `--profile` 选择：默认 `w12-lossless`，另有 `w12-max-speed`、`w12-turbo`，以及 Mia 原配方 `lossless`、`oea`。
- **权重**：从官方 1214 检查点按 rank 转换，发布在 ModelScope `gpuworks/DeepSeek-V4.1-Flash-1214-pico-dgx-ds4-tp4`，每个 rank 一个子目录（`rank<r>/`：约 72.4 GiB 的权重文件与两个 Engram 分片，约 128.4 GB）；`rank0/` 另含 tokenizer 与 `vision/`（视觉塔 266 个张量与检查点自带的 `inference/vision.py`、`image_processor.py`、`config.json`，约 0.97 GB）。每个节点只下载自己那一份。
- **图像**：rank 0 在容器内运行检查点自带视觉塔的编码器（PyTorch），单个请求最多 50 张图；编码器本身也能处理视频帧，但模型只声明了文本和图像输入，平台网关不接受视频；编码器异常退出时按 2 s、10 s、60 s、300 s、15 min 退避重启，期间图片请求返回 503，文本不受影响。首个图片请求约 8 秒（编码器预热），之后约 0.5 秒。
- **自定义参数**：部署表单「自定义参数」里的参数由启动器分发：dsfront 的选项（如 `--thinking`、`--no-thinking`、`--effort N`、`--temperature`、`--top-p`、`--max-tokens`、`--encoding`、`--table-tokens`）给前端，并替换默认值；`--no-prediction` 去掉默认的 `--prediction`；其余参数（如 `--setenv DSGB10_OEA=4,12,9`、`--slots N`）追加给每个 rank 的引擎，后出现的生效；`--profile` 切换档位。由平台管理的选项（`--listen`、`--model-name`、`--tokenizer`、`--fleet`、`--rank` 等）会被拒绝并提示。环境变量里的 `DSGB10_*` 会覆盖模板中同名的 `--setenv`。
- **节点前提**：四台在同一个「主机 RDMA」参数网络上（每台两条 RoCE rail）；docker 使用 cgroupfs 驱动；模型目录若在 loop 设备上，需开启 direct I/O（`losetup --direct-io=on`，重启失效）；首次部署前清一次页缓存（GB10 是统一内存，页缓存会挤占会话存储）。

### 实测（2026-12-15，4 × DGX Spark，200G RoCE 交换机）

直连 rank 0，代码类提示，`temperature=0`，每个请求输出 4096 token；合计吞吐（tok/s）：

| 档位 | 1 路 | 4 路 | 8 路 | 16 路 | 32 路 | 64 路 |
|---|---:|---:|---:|---:|---:|---:|
| Mia 1214 原配方（`--profile lossless`，16 槽） | 135 | 211 | 246 | 297 | — | — |
| `w12-lossless`（默认） | 133 | 196 | 235 | 324–348 | 444 | 607 |
| `w12-max-speed` | 138 | 240 | 312 | 476–503 | 703 | 981 |
| `w12-turbo` | 216 | — | — | 549 | — | — |

精度（GSM8K 前 200 题 / HumanEval 164 题，贪心）：`w12-lossless` 99.0% / 97.6%（逐位精确，与并发无关）；`w12-max-speed` 并发 1 为 99.0% / 95.1%，并发 16 为 98.5–99.0% / 96.3%；`w12-turbo` 并发 1 为 94.5% / 96.3%。

- turbo 的提速来自投机验证行只算少数专家：多路批量时影响小，**单路**精度损失明显（上表为并发 1 的结果），请按场景选择。
- 首 token：短提示 0.13–0.15 s；16 路 4K 输出时 p50 0.3 s。

**Prefill**（2026-12-16，经网关，随机内容的提示、不命中前缀缓存，`max_tokens=1`，首 token 时间即 prefill 时间；部署预热后测量）：

| 输入 | `w12-lossless` 首 token | 速度 | `w12-max-speed` 首 token | 速度 |
|---:|---:|---:|---:|---:|
| 2K | 0.36 s | 5,400 tok/s | 0.35 s | 5,900 tok/s |
| 8K | 0.85 s | 9,500 tok/s | 0.66 s | 11,900 tok/s |
| 32K | 2.8 s | 11,300 tok/s | 2.1 s | 15,400 tok/s |
| 128K | 10.7 s | 11,800 tok/s | 7.8 s | 16,300 tok/s |
| 256K | 21.3 s | 11,900 tok/s | 15.4 s | 16,500 tok/s |
| 8 个 8K 同时 | 1.0–6.9 s | 合计 9,200 tok/s | 0.8–5.3 s | 合计 11,900 tok/s |

部署刚启动后的头几个长请求明显更慢（128K 约 22 s），之后稳定在上表水平。

## RTX PRO 6000 × 4 · Hyperflare

档位 `fp4-flare-nvidia-rtx-pro-6000-tp4`：用 NVIDIA Hyperflare（`flare` 0.7.5）运行 Local Inference Lab 为 4 张 RTX PRO 6000 发布的 1214 签名运行包（Hugging Face `local-inference-lab/DeepSeek-V4.1-Flash-1214-FLARE` 的 `gb202` 分支，固定到提交 `9248bf34`，约 516.9 GB）。

部署前提：

- **显卡**：同一台机器上 4 张 RTX PRO 6000 Blackwell（96 GB，Workstation / Max-Q / Server Edition）。每张卡装载约 75.7 GiB，其余显存给 KV 池，4 卡合计约 2,232 万 token。
- **主机内存**：建议 384 GB 以上。Engram 表（188.8 GiB）启动时读入内存，另有 64 GiB 前缀缓存。
- **签名与许可**：模板只接受 Local Inference Lab 这一个发布者（公钥指纹 `937c0143…`），这同时表示接受模型的 MIT 许可。
- **图片输入**：运行包的 `config.json` 不含视觉配置，登记模型时会被识别为仅文本，网关因此拒绝图片。在模型详情里把输入模态加上「图像」即可。
- **采样**：temperature 与 top-p 固定为 1.0，请求里的值会被忽略。思考默认开启，`chat_template_kwargs: {"enable_thinking": false}` 关闭。

**选机器先测四卡同时通信**：TP4 每生成一步都要在 4 张卡之间交换数据。下面两台都是 4 张 Workstation 卡、都在同一个 CPU 下，只测一对卡时带宽接近，四卡同时传时差一倍，服务吞吐差 2–4.6 倍：

| | 主机 A | 主机 B |
| --- | ---: | ---: |
| CPU / 卡间拓扑 | Threadripper PRO 9985WX / PHB | EPYC 9654 / NODE |
| 单卡功耗上限 | 325 W | 450 W |
| Relaxed Ordering、强制 P2P | 已开 | 未开 |
| 单对卡带宽（最快一对） | 44.7 GB/s | 44.0 GB/s |
| 四卡环形同时传，每条链路 | **33.5 GB/s** | 15.8 GB/s |
| 8 KiB 传输耗时 | 6.4 µs | 11.1 µs |
| 单路 / 64 路输出 | 729 / 4,301 tok/s | 338 / 942 tok/s |

两台机器的 CPU、拓扑和驱动参数都不同，不能把差距归到某一项上。自有机器可以先运行 `flare doctor`，按提示打开驱动参数。模板带 `--bypass-performance-check`，参数不满足时也能启动，只是更慢。

**实测（2026-12-22，主机 A，经 GPUWorks 部署，runveil 运行时，不超频）**：从创建部署到就绪约 80 秒（镜像与权重已在本机）。

写代码负载（约 1,100 token 输出，关思考，三轮的中位数）：

| 并发 | 1 | 8 | 16 | 32 | 64 |
| --- | ---: | ---: | ---: | ---: | ---: |
| 总输出 tok/s | 729 | 1,984 | 2,675 | 3,459 | 4,301 |

- 单路连测 20 次（每次约 1,500 token）：中位数 747 tok/s，范围 654–842；开思考 567 tok/s（10 次）。
- 64 路持续约 2 分钟（320 个请求，经网关）：4,192 tok/s，每路约 68 tok/s，首 token 中位数 0.16 秒。

冷预填（单路，每次换新前缀，不命中缓存）：

| 输入 token | 1K | 7.5K | 32K | 129K | 243K | 483K | 975K |
| --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| 首 token（秒） | 0.07 | 0.20 | 0.71 | 2.79 | 5.28 | 10.7 | 22.7 |
| 预填 tok/s | 13,979 | 36,913 | 45,190 | 46,322 | 46,060 | 45,259 | 43,030 |

多路同时预填共享这一总速度：16 路 32K 同时到达，合计 45,713 tok/s，最后一路 11.3 秒出首 token。命中前缀缓存时，975K 输入 0.12 秒出首 token。

8K 输入 / 1K 输出（固定长度，`ignore_eos`，每个并发点 3 倍并发数的请求，单路 4 个）：

| 并发 | 1 | 8 | 16 | 32 | 64 |
| --- | ---: | ---: | ---: | ---: | ---: |
| 总输出 tok/s | 417 | 1,066 | 1,339 | 1,612 | 1,932 |
| 首 token P50（秒） | 0.22 | 1.20 | 2.01 | 5.27 | 6.85 |
| TPOT P50（ms） | 2.2 | 6.1 | 9.5 | 12.7 | 25.4 |

- 准确率：GSM8K 前 200 题，关思考 196 题正确，开思考 197 题正确。
- 功能：并行工具调用与结果回填、图片输入、JSON Schema 结构化输出、20.8 万 token 内查找指定内容均通过。
- Flare 0.7.8 与 0.7.5 对比，单路和各并发点的差别在多次测试的波动范围内；0.7.8 去掉了 `--mtp-adaptive-verification-alpha` 等参数，本档沿用 0.7.5。

## DGX Spark（GB10）× 4 · Hyperflare

档位 `fp4-flare-nvidia-gb10-tp4`：用 NVIDIA Hyperflare（`flare` 0.7.5）运行 Local Inference Lab 为 4 台 DGX Spark 发布的 1214 签名运行包（Hugging Face `local-inference-lab/DeepSeek-V4.1-Flash-1214-FLARE` 的 `gb10` 分支）。专家权重为 MXFP4，使用 DSpark 投机解码（每次最多 7 个草稿 token，自适应验证），32 个请求槽，1M 上下文，支持文本和图像输入。

- **镜像**：`gpuworks-runner:cuda13.2-flare0.7.5-r1`，内容是官方 release 二进制，加上 NVIDIA 的 CUDA 13.2 forward-compat 用户态驱动（`cuda-compat-13-2` 595.58.03）和 RDMA 用户态库。
  - DGX OS 自带的 580 驱动（CUDA 13.0）不认识运行包里 CUDA graph 的一个 kernel-node 属性，`flare run` 会在 “Prepare execution” 报 `CUDA_ERROR_INVALID_VALUE`。
  - 镜像入口检测到宿主驱动低于 595 时，自动改用 compat 库；驱动为 595 或更新时使用宿主驱动。宿主机不需要升级驱动。
- **权重**：上游运行包原样按 rank 分组，发布在 ModelScope `gpuworks/DeepSeek-V4.1-Flash-1214-FLARE-gb10-tp4`。每个 `rank<r>/` 含签名运行包（`model.safetensors`）、`publisher.json`，以及该 rank 的权重、内核、graph 和 Engram 分片，约 129.6 GB。每个节点只下载自己那一份。
- **启动**：每个节点以 `flare run --rank <r> --rendezvous <rank0>:<port> --prestaged` 读取本节点的文件。Flare 每次启动都会校验运行包签名；模板用 `--dangerously-approve-key` 和 `--dangerously-accept-publisher` 只接受这个发布者（Local Inference Lab，公钥指纹 `937c0143…`），这同时表示接受模型的 MIT 许可。从容器创建到可以服务约 40 秒。
- **节点前提**：四台在同一个「主机 RDMA」参数网络上（每台两条 RoCE rail）；Engram 表从磁盘用 io_uring 读取，所以模板带 `seccomp=unconfined`。

### 实测（2026-12-17，4 × DGX Spark，200G RoCE 交换机）

经平台网关，代码类提示，`temperature=0`，每个请求输出 4096 token，默认开启思考；合计吞吐（tok/s）：

| 并发 | 合计 tok/s | 每路 p50 | 首 token p50 / max |
|---:|---:|---:|---|
| 1 | 107 | 107 | 0.23 s |
| 4 | 189 | 56 | 0.89 / 1.69 s |
| 16 | 323 | 22 | 2.97 / 5.21 s |
| 32 | 480 | 17 | 1.96 / 3.87 s |

精度（贪心）：GSM8K 前 200 题 98.0%（`max_tokens` 4096），HumanEval 164 题 96.3%。默认开启思考，`max_tokens` 只给 1024 时部分题目的思考会被截断，GSM8K 降到 95.0%。

**Prefill**（经网关，随机内容的提示、不命中前缀缓存，`max_tokens=1`）：

| 输入 | 首 token | 速度 |
|---:|---:|---:|
| 2K | 0.58 s | 3,600 tok/s |
| 8K | 1.17 s | 6,800 tok/s |
| 32K | 3.40 s | 9,300 tok/s |
| 128K | 12.3 s | 10,300 tok/s |
| 256K | 24.5 s | 10,400 tok/s |

与 `fp8-pico-nvidia-gb10-tp4`（默认档）相比：单路约 0.8 倍，4 路和 16 路持平，32 路略高；prefill 稍低；最多 32 个请求槽（pico 为 126）。

**KV 容量与长上下文**：KV 池约 1340 万 token（每个 rank 11.34 GiB，104,732 页，见 `flare_total_kv_tokens`），32 个请求槽共享，每个请求最长 1M。按容量算，可同时容纳约 12 个接近 1M 的会话，或 32 个各约 40 万 token 的会话。pico Wave 12 的 126 个槽里只有 1 个能用到 1M，其余每个最多 64K，会话存储每个 rank 不超过 12 GiB（另有磁盘溢出层）。因此：几十到上百路、每路几万 token 以内的负载选 pico；多路 100K–1M 级长文档、长代码库或长 agent 会话同时进行时选本档。以上是按两边启动日志与指标算出的容量，未做并发长上下文实测。图像理解可用，一张约 400 token 的图片端到端约 1.4 s 出首 token。

## DGX Spark（GB10）× 2

两台 DGX Spark 以 TP2 运行，每台一个 rank。

- **引擎**：镜像 `swr.cn-southwest-2.myhuaweicloud.com/gpuworks/tensorfold-dsv41:mia1214-f0e2a37-r1` 是 Mia's AI Lab `DeepSeek-V4.1-Flash-1214-2x-DGX-Sparks`（`f0e2a37`）构建的 TensorFold 引擎（`83b5b7f1` + 74 个补丁，NVIDIA PyTorch 26.07），内置该配方为这份权重在 1M 上下文、4 或 8 个槽位下生成的运行资产（RoPE 表、token map、sm_121 Triton AOT 内核）和视觉编码器。启动器 `/opt/dsv41/serve.py` 按平台的 peers 文件设置配方的引擎环境变量，rank 0 运行 `tensorfold-dsv41 serve` 与图像编码器，rank 1 运行 `tf-dsv41 follow`。
- **权重**：主权重是 `Mia-AiLab/DeepSeek-V4.1-Flash-1214-EXL3-v3-2.9bpw`（212.95 GB，两台各一份，ModelScope 与 Hugging Face 都有）；Engram 表从官方 47/48 号分片按两个 rank 打包，发布在 ModelScope `gpuworks/DeepSeek-V4.1-Flash-1214-engram-tensorfold-tp2`，每个节点只下载自己那份（约 101 GB）。
- **首次启动**约 10 分钟（引擎写入 prepared 状态，存在托管目录 `/state`，之后复用）；之后约 6 分钟。
- **默认开启思考**（`--reasoning-effort high`）；单个请求可用 `chat_template_kwargs.enable_thinking=false` 关闭。自定义参数原样追加给 rank 0 的 `tensorfold-dsv41 serve`；环境变量里的 `TF_*`、`NCCL_*` 覆盖配方的同名设置。

### 实测（2026-12-15，2 × DGX Spark，200G RoCE）

关闭思考，代码类提示，每个请求输出 4096 token：

| 并发 | 合计 tok/s | 每路 p50 | 首 token p50 / max |
|---:|---:|---:|---|
| 1 | 85–89 | 85–89 | 0.23–0.27 s |
| 2 | 119 | 63 | 0.35 / 0.47 s |
| 4 | 142–144 | 36–38 | 0.6 / 0.9 s |
| 8 | 160 | 21 | 1.1 / 1.9 s |

GSM8K 前 200 题 98.5%，HumanEval 164 题 97.0%（4 并发，贪心）。8 个槽与 4 个槽占用的内存相同（KV 池 200 万 token 共享），加载后每台剩约 4–6 GiB。图像理解可用，文字识别偶有个别字母错误（2.9bpw 量化）。

**Prefill**（同上测法）：2K / 8K / 32K / 128K / 256K 输入的首 token 为 0.93 / 3.1 / 11.5 / 49.6 / 110 s，即 2,100–2,800 tok/s；多个请求的 prefill 依次进行，8 个 8K 同时到达时合计约 2,600 tok/s，首 token 3.3–24.9 s。

与 4 卡默认档相比：单路约 0.65 倍、4 路约 0.7 倍，并发上限 8（4 卡 126）；两台机器即可运行。

## 消费级显卡（Project Maya）

RTX 4090 48G、2 × RTX 3090 24G 和 RTX 5090（32G 原厂卡与 96G 改装卡）用 [Project Maya](https://github.com/mw00/project-maya) 1.2.19 及其 Maya-XS IQ1_S GGUF（路由专家约 1.6 bit）运行本模型，另带 DSpark 草稿模型与视觉塔，共 283.3 GB。权重按设计放不进显存：引擎用专家填满显卡，其余专家锁定在主机内存，161 GB 的 Engram 表经页缓存从磁盘读取。

- **主机内存**：至少 128 GB 内存（引擎自身在 4090 与双 3090 上约占 74–93 GB，在 96G 5090 上约 29 GB）；建议 256 GB 以上，让页缓存同时放下 Engram 表，否则新文本的冷 prefill 可能慢好几倍。模板无法强制这一条，部署前请自行确认。权重需要约 290 GB NVMe；首次启动先建权重索引（约一分钟），页缓存是热的时加载 30–70 s，磁盘是冷的时需要几分钟。
- **权重**：ModelScope `gpuworks/DeepSeek-V4.1-Flash-1214-Maya-GGUF`（默认预选）正好是配方要读的九个文件。Hugging Face 仓库 `peasantsmith/DeepSeek-V4.1-Flash-1214-Maya-GGUF` 里还有不完整的 Maya-S 目录；启动器按 `--quant Maya-XS` 只用 Maya-XS 目录，忽略它。
- **默认值**（在 4090 与双 3090 上实测）：开启 DSpark，4 路会话（`--parallel 4`，同时让前缀缓存保留 4 路会话），每路会话 256K 上下文，开启视觉。托管目录 `/var/cache/maya` 在重启之间保留索引与引擎学到的状态。
- **CPU 核数**：容器的 CPU 配额低于可见 CPU 的一半时，启动器自动传 `--cpu-threads <配额>`，并设 `MAYA_DS4_STREAM=0`（不经 PCIe 流式搬运内存里的专家）。否则引擎按可见 CPU 起线程被限流：96G 5090 上配额 24、可见 208 时单路 decode 只有约 45 tok/s；线程设对但保留流式搬运时为 57–124 tok/s，两项都设为 93–172 tok/s。显式传入的值优先。
- **默认开启思考。** 单个请求用 `chat_template_kwargs.enable_thinking=false`（或 `reasoning_effort: "none"`）关闭；`chat_template_kwargs.thinking` 对这个引擎无效。
- **适用场景**：单用户或小团队的交互使用。prompt 依次 prefill，超过几百 token 的新 prompt 在首 token 之前要等几秒，前缀缓存命中则不到一秒。

### 实测（2026-12，单路，DSpark 开启，4 路会话，256K 上下文）

| 硬件 | Decode | 冷 prefill（新文本，无缓存命中） |
| --- | ---: | --- |
| RTX 4090 48G × 1 | 60–67 tok/s | 2K / 32K / 124K：470 / 2,165 / 2,936 tok/s |
| RTX 3090 24G × 2 | 62–67 tok/s | 2K / 8K / 28K / 124K：约 500 / 950 / 1,300 / 1,540 tok/s |
| RTX 5090 32G × 1（1 路会话、128K） | 约 19–26 tok/s | 2K / 8K / 32K / 127K：1,161 / 2,760 / 3,648 / 4,172 tok/s |
| RTX 5090 96G × 1（CPU 配额 24） | 142–151 tok/s | 2K / 32K / 125K / 241K：1,510 / 3,907 / 4,646 / 4,506 tok/s |

## 摩尔线程 MTT S4000（Project Maya，4 卡 / 8 卡）

2026-12-23 在 8 × MTT S4000 48 GiB（4+4 PCIe Switch 拓扑，驱动 `5.2.0-server`，MUSA 5.2.0）上使用 `musa5.2.0-s4000-maya1.2.35-r2` 镜像与完整 282.4 GB `Maya-XS` 实权（含 DSpark 与视觉塔）完成全量实测。相比原版移植，镜像内置 1-barrier `ar_ag8`、双岛 Q8 AllReduce、全 4-GPU Switch P2P、`DOT8` 字节求和外提与 MUSA `attn_w_cache`：

- **`maya-xs-mthreads-s4000-tp4`（4 卡高吞吐）**：全部 15,744 个路由专家 100% 常驻 4 张卡显存（单卡 31–35 GiB），开启 DSpark 单路解码 **26.12 tok/s**（DSpark 接受率 91.4%）；8 卡整机部署 2 副本（DP2）实测 `c=2` 端到端 **50.90 tok/s**（纯解码 **53.84 tok/s**），`parallel=8` 聚合 **59.14 tok/s**。
- **`maya-xs-mthreads-s4000-tp8`（8 卡低延迟）**：8 卡 TP8 底座解码 **16.30 tok/s**，开启 DSpark 单路达 **31.17 tok/s**（`parallel=4` 聚合 **34.14 tok/s**），Prefill `N=512` 达 **441.6 tok/s**、`N=2048` 达 **730.2 tok/s**（较初版移植提升 **+62.4%**）。

精度（关闭思考，贪心）：GSM8K 前 200 题 97.5–98.5%，HumanEval 164 题 97.0–98.2%（4090、双 3090 与 96G 5090）。与官方 API（未量化）逐题对比，简单题没有差别；难题低 3.5–5 个点：GPQA Diamond（开思考 high，198 题）86.9% 对 91.9%，MMLU-Pro（980 题，关思考）81.1% 对 85.9%，主要因为量化后推理更长（GPQA 平均 7,280 对 4,029 token），难题请放宽 `max_tokens`。前缀缓存对图片同样有效：下一个请求延续同一会话或重复同一请求时，图片会被复用，所以只追加内容的多轮对话不会重读图片；同一轮里图片之后的文字变了，则会重读图片及其后的文字。
