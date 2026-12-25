# Qwen4-35B-A3B

通义千问 2026-12-03 开源的 Qwen4 系列首个开放权重模型：35B 总参数、每 token 激活约 3B 的 MoE，另有 20B 参数的 N-gram 嵌入表（vLLM 叫 Engram，SGLang 叫 PLE）和 2B 的 MTP 层。40 层按「3 层 Gated DeltaNet 线性注意力 + 1 层 Qwen 稀疏注意力（带索引器，每 token 只看 2048 个 token）」排布，256 个路由专家每 token 选 8 个，外加 1 个共享专家。原生上下文 1M token，支持图像和视频输入，默认先思考再回答（`reasoning_effort` 可选 `xhigh` / `high` / `low` / `off`）。许可证 Apache-2.0。

镜像用上游随模型发布的 `vllm/vllm-openai:qwen4` 与 `lmsysorg/sglang:qwen4`：vLLM 与 SGLang 的正式版都还不支持 `qwen4_moe` 架构。

## 为什么占显存少

N-gram 嵌入表只做查表，不参与矩阵运算。vLLM 默认把它放在主机内存（`EngramConfig(cpu_offload=True)`），SGLang 在小显存卡上用 `--ple-offload-embedding` 做同样的事。所以显存里只需要放主干权重：

| 权重 | 仓库大小 | 卡上权重（实测） | 主机内存 |
| --- | ---: | ---: | ---: |
| FP8（`Qwen/Qwen4-35B-A3B-FP8`） | 56.0 GiB | 37.5 GiB（vLLM，单卡）；每卡 18.15 GiB（TP2） | 约 19 GiB |
| NVFP4（`RadixArk/Qwen4-35B-A3B-NVFP4`，路由专家 NVFP4、N-gram 表 FP8） | 43.7 GiB | 23.4 GB（SGLang） | 约 19 GiB |
| BF16（`Qwen/Qwen4-35B-A3B`） | 105.9 GiB | — | 约 38 GiB |

只有 10 层全注意力、每层 2 个 KV 头，KV cache 又是原生 NVFP4（量化感知训练），所以剩下的显存能放很长的上下文：96 GB 卡上约 572 万 token，1M 满长请求可同时跑 5 个以上。部署节点要留出对应的主机内存。

## 档位

| 档位 | 硬件 | 说明 |
| --- | --- | --- |
| `fp8-vllm-nvidia-tp1` | 单卡 ≥ 80 GB（H100/H200、B200/B300、RTX PRO 6000 等） | vLLM 配方原样：FP8 权重、NVFP4 KV cache、FP8 索引器缓存、MTP 3 个草稿 token、`qwen4` 推理与工具调用解析器、前缀缓存；上下文保持原生 1M |
| `fp8-vllm-nvidia-24g-tp2` | 2 × 24 GB（RTX 4090 等），单机 | 同一份 FP8 权重，张量并行 2，不开 MTP；每卡权重 18.15 GiB，按部署默认的显存使用率 0.9 只剩 0.13 GiB KV、引擎起不来，所以模板把使用率提到 0.95、关掉视觉编码器（纯文本）、上下文限 32K，最多 16 个并发序列：KV cache 207,842 token，32K 请求可并发 6.3 个 |
| `nvfp4-sglang-nvidia-rtx5090` | 单张 RTX 5090 32 GB（消费级 / 工作站 Blackwell，sm120） | SGLang cookbook 的 RTX 5090 配置：RadixArk 的 NVFP4 权重，N-gram 表卸载到主机内存（`--ple-offload-embedding`），32K token 池与上下文，不开 MTP；Mamba 状态缓存把并发上限压到 6。首次启动要编译 FlashInfer / TileLang 内核，udocker 节点上约 19 分钟，启动超时设为 1 小时 |
| `nvfp4-sglang-nvidia-rtx5090-tp2` | 2 × RTX 5090，单机 | 同上，张量并行 2：每卡约 11.7 GB 权重，原生 1M 上下文，KV 池 1M token（按单卡实测推算） |
| `fp8-sglang-ppu-m890p` | PPU M890P 128 GiB 及以上 × 1–2 | 按 [SGLang 上游配方](https://docs.sglang.io/cookbook/autoregressive/Qwen/Qwen4-35B-A3B#24-zhenwu-ppu-m890--810e)收录，TP1、128K，默认单卡，手动最多两卡，与两个 KV 头对应，本平台未实测。启动预算估算为 65 GiB，含 8 GiB 额外开销。 |
| `fp8-vllm-ppu-m890p` | PPU M890P 128 GiB 及以上 × 1–2 | 按 [vLLM 上游配方](https://recipes.vllm.ai/Qwen/Qwen4-35B-A3B?hardware=m890&variant=default)收录，TP1、MTP 3，默认单卡，手动最多两卡，与两个 KV 头对应，本平台未实测。启动预算采用同一估算。单机 TP1 和 TP2 均将 NCCL 与 Gloo 的套接字接口设为 `lo`，让同一容器内的进程通过回环接口建连。 |
| `bf16-sglang-ppu-810e` | 平头哥 PPU 810E 96 GB × 1 或 2（单机） | SGLang cookbook 的 PPU 配置与 PPU 专用镜像（SGLang 0.5.23+qwen4、PPU SDK 2.2.1）：BF16 权重、FA3 注意力、128K 上下文，张量并行度等于卡数；N-gram 表默认放在主机 pinned 内存；该镜像没有 `qwen4` 工具解析器，用 `auto`；首次启动约 9 分钟，启动超时设为 1 小时 |
| `bf16-sglang-ppu-810e-mtp` | 同上 | 同上，加 MTP（NEXTN，3 步、4 个草稿 token）；单卡并发上限降到 9，首次启动约 12 分钟 |
| `bf16-sglang-ppu-810e-tp2-1m` | 平头哥 PPU 810E 96 GB × 2（单机） | 同第一个 PPU 档位，固定两卡张量并行，原生 1M 上下文：实测 KV 池 243 万 token，两个 1M 请求可以同时跑 |
| `fp8-vllm-h20-3e-tp1-1m-dflash2` | H20-3e 140 GiB × 1 | vLLM，FP8 权重与 KV，原生 1M 上下文，RadixArk DFlash2 每步提议 7 个 token。 |
| `nvfp4-sglang-nvidia-dflash2` | 单卡 ≥ 80 GB 的 Blackwell（RTX PRO 6000、B200/B300 等） | SGLang + NVFP4 + DFlash2 投机解码：RadixArk 的块扩散草稿模型 `RadixArk/Qwen4-35B-A3B-Dflash2`（5 层、3.95 亿参数）作为组件挂到 `/models/draft`，块大小 8；原生 1M 上下文。草稿和每个请求的线性注意力状态占显存：并发上限压到 8 路，KV 池才有 114 万 token（不限并发约 21 路、79 万 token；不开投机 59 路），适合看重单用户速度的场景 |
| `nvfp4-sglang-nvidia-rtx5090-dflash2` | 单张 RTX 5090 | 同上，32K 上下文，N-gram 表放内存；显存只够 **1 路并发**（`--max-running-requests 1`，CUDA graph 只抓 batch 1），分块预填 2048 |
| `nvfp4-sglang-nvidia-rtx5090-dflash2-tp2` | 2 × RTX 5090，单机 | 同上，张量并行 2：上下文 128K，**最多 8 路并发**，KV 池 256K token（按单卡实测推算） |
| `bf16-sglang-ppu-810e-dflash2` | 平头哥 PPU 810E 96 GB × 1 或 2 | PPU 镜像 + DFlash2，块大小 8。该镜像的 SGLang 缺少 SGLang 官方 `qwen4` 分支（`lmsysorg/sglang:qwen4` 镜像的来源）上的两处修复，模板的 `pre_start_script` 在引擎启动前回移它们：Qwen4 模型把主模型中间层 hidden states 交给草稿；稀疏注意力的待压缩 key 环形缓冲按草稿 token 数扩容（否则每步最多 4 个草稿 token）。每处都要原文精确匹配，对不上容器就在引擎启动前退出；镜像修好后自动跳过。单卡并发上限 7，首次启动约 20 分钟 |
| `w8a8-sglang-ppu-810e-dflash2` | 平头哥 PPU 810E 96 GB × 1 或 2 | 同上，主模型换成 W8A8 INT8 权重 `gpuworks/Qwen4-35B-A3B-W8A8-INT8`（ModelScope）：36 层路由专家逐通道 INT8、激活按 token 动态 INT8，其余保持 BF16，PPU 镜像用自带的 INT8 MoE 内核。权重显存从约 70 GB 降到 39.8 GB，单卡并发上限 23 |
| `w8a8-sglang-ppu-810e-dflash2-tp2-1m` | 平头哥 PPU 810E 96 GB × 2（单机） | 同上，固定两卡张量并行，原生 1M 上下文：KV 池约 295 万 token，并发上限 48 |
| `w4a8-vllm-ascend-910b-tp2` | 昇腾 910B（A2）64 GB × 2，单机 | 官方 0-day 配方与 0-day 镜像（vLLM-Ascend）：W4A8 权重、N-gram（PLE / Engram）表卸载到主机内存、张量并行 2、MTP 3 个草稿 token、`qwen4` 推理与工具调用解析器、上下文 1M。启动入口读取实际挂载的主模型配置。旧架构使用归档内的官方聊天模板，新架构用 Qwen4 原生聊天编码。0-day 镜像冷启动约 12 分钟；档位的 `start_timeout_sec` 是 3 小时下限，env 里引擎自己的 `VLLM_ENGINE_READY_TIMEOUT_S=36000` 会把实际等待抬到 36030 s；32 GiB 的 910B4 显存不够，本档不覆盖 |
| `w4a8-vllm-ascend-910b-tp2-dflash2` | 昇腾 910B（A2）64 GB × 2，单机 | 沿用 910B 镜像和相同的聊天编码选择逻辑，使用社区 DFlash2 草稿（`RadixArk/Qwen4-35B-A3B-Dflash2`，BF16，790 MB），每步 7 个草稿 token。0-day 镜像认 `dflash` 方法但对这个模型拒绝、也不给草稿自己的 KV bank，所以模板用一个归档 asset 下发 4 个覆盖文件（上游补丁移植到该镜像）与安装脚本，启动前把 4 个文件覆盖到镜像源码里：逐个核对目标文件仍是该镜像原始摘要（或已是覆盖后的摘要），对不上就让启动失败，不会带着半打补丁的引擎跑起来。草稿作为 `speculative_draft` 组件挂在 `/draft` |
| `w4a8-vllm-ascend-910b-tp2-dflash2-32g` | 昇腾 910B4（A2）32 GiB × 2，单机 | 聊天编码与双 64 GiB DFlash2 档位相同。上下文上限 128K，并发上限 16，DFlash2 每步 7 个草稿 token。自动选卡可能跨互联组，多互联组节点请手动选同组两张卡。 |
| `w4a8-vllm-ascend-910c-tp2` | 昇腾 910C（A3）1 颗（2 个 64 GB die） | 官方 A3 配方与 A3 镜像（vLLM-Ascend，`qwen4-35b-a3b-a3`）：W4A8 权重、N-gram 表卸载到主机内存、两个 die 张量并行 2 + 专家并行、MTP 3 个草稿 token、最多 8 路并发、上下文 1M；去掉了多机网卡与 IP 绑定。A3 镜像对这份权重无需额外 chat template |
| `w4a8-vllm-ascend-910c-tp2-nospec` | 同上 | 同上，不开投机解码、最多 32 路并发，偏吞吐 |
| `fp8-sglang-ascend-950pr` | 昇腾 950PR 128 GB × 1（单卡） | 基于公网可匿名拉取的 `quay.io/gpuworks/gpuworks-runner:cann9.2-950-sglang0.5.21-r1`（华为 SWR 同摘要加速），加载官方 FP8 权重 `Qwen/Qwen4-35B-A3B-FP8` 并在启动时在线重排为 950PR 原生 MXFP8（`SGLANG_NPU_ARCH35_REQUANT_BLOCK_FP8=1`）。20B N-gram 表与视觉编码器均常驻显存（加载占 56.82 GB，零 PCIe 卸载），原生 1M 上下文（BF16 KV 池约 174–177 万 token），MTP（NEXTN 3 步、4 个草稿 token）、最多 64 路并发、全图 NPU Graph、`qwen4` 推理与工具调用解析器；设 `SGLANG_NPU_ENABLE_FUSED_GDN_PREFILL=0` 避免第 25 层 GDN 预填 FP16 数值溢出。默认关闭 Radix 前缀缓存以换取最高单流与 64 路吞吐（多轮共享长前缀可在部署时去掉 `--disable-radix-cache`） |
| `fp8-sglang-ascend-950pr-dflash2` | 同上 | 同上镜像与 FP8 在线 MXFP8 主模型，改用 `RadixArk/Qwen4-35B-A3B-Dflash2` 块扩散草稿（790 MB BF16，挂在 `/models/draft`，块大小 8），目标与草稿均全图 NPU Graph、原生 1M 上下文（KV 池约 167 万 token）。偏单用户极速低延迟（数学开思考解码 450.6 tok/s、代码/JSON 336–351 tok/s）；因 NPU 无 FlashInfer 回退 `torch.topk`，并发上限设为 16 |
| `bf16-sglang-hygon-bw-tp2` | 海光 BW 64 GB × 2（单机） | 海光自家的 SGLang 0.5.23（DTK 26.04.1）镜像：BF16、张量并行 2、32K 上下文、FA3、关掉自定义 all-reduce（两卡只有 PCIe，自定义实现比 RCCL 慢 4 倍）。**N-gram 表必须留在卡上**：这张卡上放主机内存会让单流慢 10 倍，与 NVIDIA / PPU 的结论相反，代价是每卡约 20 GB。该镜像认的是 Qwen4 预发布的名字，还漏了几处 HCU 适配，所以模板的 `pre_start_script` 在引擎启动前打 5 处精确匹配、幂等的补丁；镜像修好后自动失效。该镜像没有 `qwen4` 推理与工具解析器，思考文本留在正文里 |
| `fp8-sglang-hygon-bw-tp2-128k` | 同上 | 同一镜像换 FP8 权重，上下文到 128K、并发上限 74。这张卡**没有 FP8 张量指令**，FP8 只省显存不省算力，单流反而比 BF16 低；要速度用下面两个 int8 档 |
| `w8a8-sglang-hygon-bw-tp2` | 同上 | int8 权重（INT8 硬件加速是 BF16 的 2.4 倍），加三个必须一起调的并发参数（状态缓存与 KV 的配比、CUDA graph 的最大批、静态显存比例）和一处把 QSA 打分交给厂商 boltops kernel 的补丁。偏吞吐：并发上限 174 |
| `w8a8-sglang-hygon-bw-tp2-mtp` | 同上 | 同一份 int8 权重加 Qwen4 自带的 MTP（3 步、4 个草稿 token），共 10 处补丁。其中最关键的一处取消了镜像里对「MTP 草稿步不抓 CUDA graph」的硬编码跳过：不抓图时三次草稿前向比 40 层的目标还贵，MTP 反而比不开还慢；抓图后接受长度不变（2.2–2.7）。偏延迟：单流翻倍，代价是并发上限从 174 降到 34 |
| `w8a8-sglang-hygon-bw-tp2-dflash2` | 同上 | 基于公网可匿名拉取的 `gpuworks/gpuworks-runner:dtk26.04-sglang0.5.23-r1`，W8A8 INT8 主模型搭配 `RadixArk/Qwen4-35B-A3B-Dflash2` 块扩散草稿（块大小 8），启用原生 HSW 自定义 AllReduce（`--custom-all-reduce-backend native`）及内置的 BW1000 W8A8 MoE 调优配置、13 合 1 single-CTA MoE align、融合 `hc_mix`、1D/2D M-RoPE、宽向量 BF16 `lm_head`、LightOp 融合 `silu_mul_quant` 与 GDN fp32 去 cast 算子；镜像同时修复了 `--reasoning-parser qwen3` 与 `--tool-call-parser qwen3_coder`，思考分离与单/并行工具调用开箱即用，启动前只需 `. /opt/hyhal/env.sh`。单流与并发吞吐同时大幅领先上面两档 |
| `w4a8-vllm-hygon-bw-tp2` | 同上，**但需要 DTK 26.10 一代的驱动** | 海光给出的 vLLM 0.28.1（DTK 26.10）W4A8 配方，逐个参数原样收录：`slimquant_w4a8` 权重、aiter MoE、boltops 稀疏注意力、MTP 3 个草稿 token、128K 上下文、前缀缓存。**本平台未验证**，详见下节 |
| `bf16-vllm-flagos-hygon-bw-tp2` | 同上 | 同样两张卡、同样 BF16 权重，换成智源 FlagOS 这套栈：vLLM 0.32 + `vllm-plugin-FL` 平台插件 + FlagGems 算子库 + FlagTree 编译器，用 FlagRelease 为这张卡出的镜像与配套权重。**同卡数、同精度、不量化也不投机，单流 60.6 tok/s、峰值 2,043 tok/s，是上面 BF16 档的 2.1 倍与 4.4 倍**，GSM8K 全量 1,319 题 95.22%。插件把 20B 的 n-gram 表放在锁页主机内存（与 SGLang 相反，这里搬上卡没有收益），所以每卡权重只占 34.2 GiB，32K 上下文仍有 150 万 KV token、并发余量 45.9×。权重 config 用的是 Qwen4 发布名 `qwen4_moe`，镜像认的是预发布名 `qwen4_exp`，模板的 `pre_start_script` 注册一个精确匹配、幂等的别名；`--max-num-seqs` 从权重 README 的 64 提到 256（实测 +98% 吞吐）；不传 `--moe-backend`（插件接管 MoE，该参数静默失效）、不开 MTP（这套栈上是负收益） |
| `nvfp4-basalt-nvidia-rtx5090` | 单张 32 GB 的 Blackwell 消费级 / 工作站卡（RTX 5090、RTX PRO 6000 等，sm120，x86-64） | [Basalt](https://github.com/jesdga95/basalt) 0.7.0（MIT）官方发行包：单卡引擎，读自己的单文件 pack `jesdga/Qwen4-35B-A3B-Basalt`（34.4 GB：校准过的 NVFP4 专家、int8 稠密层与输出头、FP8 hyper-connection、IQ4_NL N-gram 表，内含视觉塔、MTP 与 DFlash2 两个草稿模型）。全部专家常驻显存，N-gram 表放主机内存（`--ple-io ram`，约 11 GiB），int8 KV，上下文 256K，单卡 DFlash2 投机解码，**最多 64 路并发**（连续批处理）；读图片（`--vision dynamic`：在主卡上借用专家缓存编码，平时不占显存）；启动约 1 分钟 |
| `nvfp4-qwen4fast-nvidia-rtx5090` | 单张 32 GB 的 Blackwell 消费级 / 工作站卡（RTX 5090、RTX PRO 4500 / 6000，sm120，x86-64） | [qwen4_fast](https://github.com/chenwainuo/qwen4_fast) v0.4.0（Apache-2.0）官方发行包：专为本模型写的 C++/CUDA 单卡引擎，配自带的 OpenAI 兼容服务（也提供 Anthropic Messages 与 Responses 接口）。权重是作者预打包的 `nvfp4/` 目录（ModelScope `gpuworks/Qwen4-35B-A3B-qwen4_fast` 为原样转存，41.5 GiB）：NVFP4 专家，`--fp6` 下注意力与共享权重 MXFP6/MXFP8、输出头精确 BF16，N-gram 表 FP8 锁页放主机内存（20.5 GB），DFlash2 投机解码，FP8 KV，上下文 256K。**一次只服务一个请求**，其余排队；没有前缀缓存，不读图片（图片会被忽略），没有 Prometheus 指标。单用户速度最高，约 40 秒就绪 |
| `iq4xs-qwen4fast-nvidia-24g` | 单张 24 GB 的 Ampere / Ada 卡（RTX 3090、RTX 4090、A10、L4 等，sm86 / sm89） | 同一个 qwen4_fast 发行包里的 `qwen4_fast_iq` 引擎，读作者预打包的 4 bit GGUF I-quant `ud_iq4_xs/`（19.2 GiB，全部专家常驻显存），N-gram 表用 `iq3_xxs/` 里的 IQ4_NL 版放锁页主机内存（11.5 GB），DFlash2 草稿量化为 Q4，INT8 KV，上下文 128K（RTX 4090 上占 21.5 / 23.5 GiB）。四份文件在仓库的不同目录，各作为一个组件挂载，引擎命令经 `--engine-cmd` 整体给出。同样一次只服务一个请求 |
| `nvfp4-atlas-nvidia-gb10-dflash2` | 单台 NVIDIA DGX Spark / RTX Spark（GB10，128 GB 统一内存，arm64） | [Atlas](https://github.com/Atlas-Inf/atlas)（`sha-9952656`，AGPL-3.0-only）：约 75 MB 纯 Rust + CUDA 引擎，零 Python 依赖（`ghcr.io/atlas-inf/atlas-gb10:sha-9952656@sha256:339657e5eda715b54eea7ae8067ba2579b66b0cc48453da4124a97ae291440ea`）。运行 `RadixArk/Qwen4-35B-A3B-NVFP4` 与挂在 `/models/draft` 的 `RadixArk/Qwen4-35B-A3B-Dflash2`，纯 BF16 KV cache、128K 上下文、最多 32 路并发，零环境变量自动启用 GB10 优化配置（分片预填让渡、CUDA graph、PLE 常驻）；冷启动约 20 秒 |
| `nvfp4-atlas-nvidia-gb10` | 同上 | 同上 GB10 零环境变量配置，改用 Qwen4 原生 MTP 头（`--speculative --num-drafts 2`）：无需下载额外草稿权重，最多 32 路并发 |
| `nvfp4-aldrise-nvidia-gb10` | 单台 NVIDIA DGX Spark / RTX Spark（GB10，128 GB 统一内存，arm64） | **有损加速**，单台 Spark 上最快的公开方案：[ALDRISE Engine V8.1](https://github.com/Aldrise/aldrise-qwen4-spark)（`c8e2537f`，Apache-2.0）C++/CUDA 引擎加上游的 Python HTTP 前端（OpenAI 与 Anthropic 接口、图像、工具调用），同一容器、经 Unix socket 通信（镜像 `gpuworks/aldrise-qwen4-spark:c8e2537f-r1`，Docker Hub / 华为 SWR）。预填用 `RadixArk/Qwen4-35B-A3B-NVFP4`；解码改用 ALDRISE 的侧车权重（挂在 `/cal`，ModelScope 镜像 `gpuworks/Qwen4-35B-A3B-ALDRISE-SM121` 只含本配方用到的 36 个文件、34.3 GiB）：OSAQ-295 QTIP 专家、K7 dense、4-bit PLE、PCA-32 lm-head 证书，思考阶段 Top-12 路由（预填与回答仍是 Top-8），FP8 KV，4 个 DSpark-24 草稿模型加 SAM/Spancast 投机。1M 上下文、8 路并发；启动约 100–220 秒，启动后常驻约 68 GB |
| `nvfp4-atlas-amd-ryzen-ai-max-dflash2` | 单台 AMD Ryzen AI Max（Strix Halo，`gfx1151`，64 GB 或 128 GB 统一内存，x86-64） | Atlas 自己发布的原生 HIP 镜像（`ghcr.io/atlas-inf/atlas-strix-hip:sha-9952656@sha256:e6663ac07d21066478ff8d43d1f6b178068927b634e1992b7191f5253d5d6940`，压缩约 497 MB，零 Python 依赖）。按需分页读取 20B N-gram 表（`ATLAS_PLE_CACHE_GB=2`）并启用内存中性 MoE 布局，使 NVFP4 主干 + DFlash2 草稿（`/models/draft`）+ 40K BF16 KV cache 在 64 GB 与 128 GB 主机上均可运行；冷启动到 `/health` 约 19 秒 |
| `nvfp4-atlas-amd-ryzen-ai-max` | 同上 | 同上原生 HIP 镜像，改用 Qwen4 原生 MTP 头（K=2，`--num-drafts 1`）、BF16 `lm_head`、FP8 GDN 解码并开启前缀缓存：最高精度档（BFCL ST-995 85.53），无需下载草稿模型；冷启动到 `/health` 约 18 秒 |
| `int4-vllm-amd-gfx1100-w7900` | 单卡 AMD Radeon PRO W7900 / W7900D（RDNA3 `gfx1100`，48 GB，x86-64）；主机约需 25 GiB 可用内存 | vLLM 0.33.0（`gpuworks/gpuworks-runner:rocm10.0-vllm0.33.0-r2`）：`Brian6145/Qwen4-35B-A3B-AWQ-INT4`（W4A16；RDNA3 没有 FP8/FP4 矩阵运算），20.5 GB 的 n-gram 表放在主机内存（`--engram-config cpu_offload`，透明大页），卡上约 23.5 GiB 权重，MTP 投机 1 个 token，使用检查点自带的 fast tokenizer（`tokenizer-compat`），32K 上下文，最多 16 路并发。vLLM 0.33 没有 `qwen4` 解析器，档位用 `qwen3_coder` 与 `qwen3` |
| `int4-vllm-amd-gfx1201-r9700` | 单卡 AMD Radeon AI PRO R9700（RDNA4 `gfx1201`，32 GB，x86-64）；主机约需 25 GiB 可用内存 | 引擎、权重与 n-gram 表放法同 W7900 档；32 GB 显存余量小，每批 4096 token、最多 8 路并发、单张图片最多 4096 token（约 400 万像素）、显存利用率 0.97 |
| `nvfp4-onecat-v100-dflash2` | Tesla V100 32 GB × 4（单机，NVLink） | [1CatRT](https://github.com/1CatAI/1CatRT) 2.0.0（原 1Cat-vLLM，纯 Rust + 预编译 SM70 内核，镜像 `cuda12.8-v100-onecat2.0.0-r1`）：RadixArk NVFP4 权重在 V100 上软件解码，`incoai/Qwen4-35B-A3B-DFlash2` 草稿挂在 `/models/draft`，INT8 KV，1M 上下文；首次启动把权重打包成 `.1cw` 放进托管缓存目录（约 50 秒），之后重启约 15 秒就绪。见文末「V100（1CatRT 2.0）」实测 |
| `nvfp4-onecat-v100` | Tesla V100 32 GB × 2 | 同上引擎与权重，用模型自带的 MTP-4，不需要草稿权重 |
| `fp8-onecat-v100-dflash2` | Tesla V100 32 GB × 4 | 同上引擎，官方 FP8 权重（V100 没有 FP8 张量核，软件解码）+ DFlash2 草稿 |

## 实测（RTX PRO 6000 Blackwell Server 96 GB，FP8，vLLM）

2026-12-03，Vast 租用，驱动 615.71，容器运行时 runveil。镜像与权重已在本地时，容器启动到就绪约 2.5 分钟（加载权重 28 s，CUDA graph 10 s）。用平台「评测」从节点本机直连实例发压，随机输入 2048 / 输出 512（`ignore_eos`），全部请求成功：

| 并发 | 输出吞吐 | 总吞吐 | 单用户输出速度 | TTFT P50 | TPOT P50 |
| ---: | ---: | ---: | ---: | ---: | ---: |
| 1 | 164 tok/s | 846 tok/s | 174 tok/s | 86 ms | 5.7 ms |
| 8 | 582 tok/s | 2,991 tok/s | 80 tok/s | 139 ms | 12.5 ms |
| 32 | 1,282 tok/s | 6,592 tok/s | 43 tok/s | 240 ms | 23.2 ms |
| 64 | 1,800 tok/s | 9,255 tok/s | 30 tok/s | 398 ms | 33.0 ms |

每个点位只跑一轮（并发 × 4 个请求），是单次观测。单用户输出速度按平台评测的口径，等于 1000 / TPOT P50，不含首 token 时间。

长输入（输出 256，单路）：33.6K 输入 TTFT 1.07 s，134K 输入 TTFT 4.47 s（prefill 约 3 万 tok/s），TPOT 保持 5.7–6.0 ms。

## 实测（2 × RTX 4090 24 GB，FP8，vLLM TP2）

2026-12-03，Vast 租用，驱动 610.57，62 GB 主机内存（服务时用到约 39 GiB），runveil。首次启动约 6 分钟（加载权重 56 s，其余是编译和 CUDA graph）。同样的随机 2048 / 512 负载，全部请求成功：

| 并发 | 输出吞吐 | 总吞吐 | 单用户输出速度 | TTFT P50 | TPOT P50 |
| ---: | ---: | ---: | ---: | ---: | ---: |
| 1 | 132 tok/s | 676 tok/s | 148 tok/s | 443 ms | 6.8 ms |
| 4 | 285 tok/s | 1,463 tok/s | 93 tok/s | 847 ms | 10.8 ms |
| 8 | 426 tok/s | 2,188 tok/s | 64 tok/s | 1,056 ms | 15.6 ms |
| 16 | 705 tok/s | 3,620 tok/s | 48 tok/s | 1,065 ms | 20.7 ms |

## 实测（RTX 5090 32 GB，NVFP4，SGLang）

2026-12-03，Vast 租用，驱动 610.57，runveil（udocker）。卡上权重 23.4 GB，服务时显存共用 30.4 GB。同样的随机 2048 / 512 负载，全部请求成功：

| 并发 | 输出吞吐 | 总吞吐 | 单用户输出速度 | TTFT P50 | TPOT P50 |
| ---: | ---: | ---: | ---: | ---: | ---: |
| 1 | 160 tok/s | 824 tok/s | 183 tok/s | 130 ms | 5.5 ms |
| 6 | 689 tok/s | 3,548 tok/s | 135 tok/s | 662 ms | 7.4 ms |

## 实测（平头哥 PPU 810E 96 GB，BF16，SGLang）

2026-12-04，自有 16 × PPU-ZW810E 节点（驱动 1.6.1），Docker 运行时。单卡：卡上权重 66.7 GB，BF16 KV 池 394,112 token，最多 22 路；双卡：每卡 34 GB，KV 243 万 token，最多 148 路。随机 2048 / 512，全部请求成功：

| 配置 | 并发 | 输出吞吐 | 单用户输出速度 | TTFT P50 | TPOT P50 |
| --- | ---: | ---: | ---: | ---: | ---: |
| 单卡 | 1 | 109 tok/s | 120 tok/s | 234 ms | 8.3 ms |
| 单卡 | 22 | 682 tok/s | 38 tok/s | 2,918 ms | 26.1 ms |
| 单卡 · MTP | 1 | 131 tok/s | 149 tok/s | 257 ms | 6.7 ms |
| 双卡 | 1 | 130 tok/s | 138 tok/s | 159 ms | 7.2 ms |
| 双卡 | 64 | 1,433 tok/s | 30 tok/s | 4,654 ms | 33.6 ms |

- 长输入（输出 256，单路）：单卡 33.6K / 123K 输入 TTFT 3.2 s / 12.7 s，双卡 2.2 s / 9.0 s。
- MTP 在真实文本（GSM8K）上接受长度约 2.9，单流生成约 210 tok/s（不开约 124 tok/s）；随机 token 上只有约 2.0。
- GSM8K 全部 1,319 题（temperature 0）：开思考 0-shot 97.65%，关思考 5-shot 94.09%。

## 实测（DFlash2 投机解码）

2026-12-04。投机解码要用真实文本测，随机 token 几乎猜不中，结论会反过来。下表「真实文本」是平台评测导入的 240 条混合提示词（GSM8K、HumanEval、MT-Bench 第一轮各 80 条，开思考，自然结束），并发 1；单用户输出速度 = 1000 / TPOT P50。

| 硬件 | 配置 | 平均接受长度（GSM8K） | 真实文本单用户输出速度 | GSM8K 准确率 |
| --- | --- | ---: | ---: | ---: |
| RTX PRO 6000 | SGLang NVFP4，不开投机 | — | 166 tok/s | 97.5%（全量） |
| RTX PRO 6000 | SGLang NVFP4，DFlash2（1M 上下文、并发上限 8） | 5.6–5.9 | **461 tok/s**（GSM8K 单流 495–535） | 97.73%（全量） |
| RTX 5090 | SGLang NVFP4，DFlash2 | 5.45 | **502 tok/s** | 98.5%（前 200 题） |
| PPU 810E 单卡 | 不开投机 | — | 124 tok/s | 97.65%（全量） |
| PPU 810E 单卡 | MTP | 2.91 | 约 210 tok/s（GSM8K 单流） | 98.5%（前 200 题） |
| PPU 810E 单卡 | DFlash2 块 8（带补丁） | 5.65 | **328 tok/s**（GSM8K 单流峰值 425） | 97.65%（全量） |

- PRO 6000 上用 21 路并发跑完 GSM8K 全量：DFlash2 139.7 s，不开投机 300.9 s。
- PPU 810E 单卡 DFlash2 真实文本并发 4 / 7：输出 430 / 540 tok/s，单用户 174 / 138 tok/s。
- 代价是并发上限：PRO 6000 从 59 路降到 8 路（为了留出 1M 上下文；不要 1M 时可到 21 路），PPU 单卡从 22 路降到 7 路，5090 单卡只能 1 路。要几十路以上的批量吞吐，用不开投机或 MTP 档位。

## 实测（PPU 810E，W8A8 INT8 + DFlash2）

2026-12-05，GSM8K 测试集，开思考，0-shot。单流速度为引擎日志在单路请求期间的生成速度；整机吞吐为全部 1,319 题按并发上限一次压上去时的总输出 token ÷ 用时。

| 配置 | 单流平均 / 峰值 | 接受长度 | GSM8K 准确率（全量） | 并发上限 | 整机吞吐 |
| --- | ---: | ---: | ---: | ---: | ---: |
| 单卡 BF16 + DFlash2 | 323 / 425 tok/s | 5.65 | 97.65% | 7 | 930 tok/s |
| 单卡 W8A8 + DFlash2 | 361 / 489 tok/s | 5.65 | 97.42% | 23 | 1,751 tok/s |
| 两卡 W8A8 + DFlash2 | 439 / 608 tok/s | 5.58 | 97.35% | 48 | 2,515 tok/s |
| 单卡 W8A8 + MTP | 212 / 258 tok/s | 2.91 | 97.50% | 32 | 1,199 tok/s |

- 量化主要换来显存：单卡 KV 池从 29.8 万涨到 88.4 万 token，并发上限从 7 到 23，单流只快约 12%。
- 把线性注意力、共享专家和注意力投影也量化成 INT8，准确率不变，速度也没有提升（单流 365 tok/s、整机 1,770 tok/s），所以模板只量化路由专家。
- 810E 不支持 FP8（官方 FP8 权重只能在 M890P 上跑）。

## 实测（RTX 5090，Basalt 0.7.0）

2026-12-06，Vast RTX 5090 32 GB（驱动 620.73，AMD EPYC 7C13，251 GB 内存），从平台模板 `nvfp4-basalt-nvidia-rtx5090` 部署，镜像 `gpuworks-runner:cuda13.0-basalt0.7.0-r1`。

| 测法 | 结构化输出（JSON） | 对话 | 散文 | 代码 |
| --- | ---: | ---: | ---: | ---: |
| `basalt-bench` 官方题目，单路，贪心，上下文按题目长度 | **1,072 tok/s** | 503 | 404 | — |
| 同上，`--max-context 262144`（模板的取值） | **1,194 tok/s** | 506 | 427 | — |
| 模板部署的 HTTP 接口，单路，贪心，关思考，本机直连 | 735 tok/s | 430 | 347 | 850 |

- 官方 0.7.0 发布说明的数字（400 W、`--kv int8`、`--ple-io ram`、单路、DFlash2）是结构化 1,099 / 对话 531 / 散文 410 tok/s，复现结果在 3% 以内。两轮 `basalt-bench` 都是 3 次的均值，`--kv int8 --ple-io ram`，期间宿主机把功率上限从 400 W 改成了 575 W（工具的告警），两轮之间的差别不能只归因于上下文。「每秒上千 token」只出现在结构化输出这类草稿几乎全中的文本上（官方题目接受率 94%，每个验证窗口 6.8 个 token）；普通对话、散文是 400–500 tok/s。
- 真实文本（与上面 DFlash2 小节同一份 240 条数据集，开思考，平台评测，节点本地发压）：并发 1 单用户 **657 tok/s**（TPOT P50 1.52 ms，TTFT P50 101 ms，输出 504 tok/s），同卡 SGLang DFlash2 为 502 tok/s；并发 2 / 4 / 8 / 16 输出 659 / 877 / 1,190 / 1,718 tok/s（TPOT P50 1.9 / 2.7 / 4.1 / 5.8 ms），而 SGLang 在单张 5090 上只能跑 1 路。
- GSM8K 全量 1319 题 96.74%（开思考，并发 8，用时 238 s），比 SGLang NVFP4 档位低约 1 个百分点：Basalt 的稠密层与输出头是 int8，官方对 BF16 的 KLD 为 0.072。
- 贪心输出与是否开投机逐位一致（官方说明）；采样默认值取 checkpoint 的 temperature 1.0、top-p 0.95、top-k 20。

## 实测（RTX 5090，qwen4_fast 0.4.0 与 Basalt 0.7.0 同机对比）

2026-12-10，Vast RTX 5090 32 GB（驱动 610.57，400 W，AMD EPYC 9755，108 GB 内存）。两个引擎用同一台机器、同一套客户端轮流测：本机直连引擎的 HTTP 接口，贪心（temperature 0），关思考，除注明外单路。qwen4_fast 为模板参数（`--fp6 --kv fp8 --max-seq 262144`），Basalt 为其模板参数（`--kv int8 --ple-io ram --max-context 262144`）。

| 负载（输出 token） | qwen4_fast `--fp6` | qwen4_fast `--fp4` | Basalt |
| --- | ---: | ---: | ---: |
| 代码（2048） | **903 tok/s** | 964 | 850 |
| 结构化 JSON（2048） | **958** | 1,011 | 929 |
| 改写函数（2048，大段复制） | **1,298** | 1,317 | 1,254 |
| 散文（约 1,100） | **485** | — | 434 |
| 对话（约 1,600） | **445** | 486 | 413 |
| 开思考：代码 / 对话（4096） | **702 / 636** | — | 628 / 435 |
| 并发 4 / 16 合计 | 836 / 863 | 928 / 917 | **1,529 / 2,776** |
| 并发 16 首 token P50 | 17.6 s（排队） | 16.6 s | **0.89 s** |
| 并发 32 / 64 合计 | 不支持并发 | — | **3,158 / 3,485** |
| GSM8K 全量 1,319 题（关思考） | 96.29% | 95.38% | 96.36% |
| GSM8K 前 300 题（开思考） | 98.00% | 98.33% | 97.33% |
| HumanEval 164 题 pass@1 | 90.24% | 93.29% | 92.68% |
| 约 94K token 输入的预填速度 | 17.4K tok/s | 18.1K | **27.4K** |

- 单路 qwen4_fast 比 Basalt 快 4–8%，开思考的对话快 46%；`--fp4` 再快约 7%，准确率与 `--fp6` 互有高低，模板用作者默认的 `--fp6`。
- qwen4_fast 的服务进程持有一把全局锁，一次只把一个请求交给引擎：并发 4 和 16 的合计吞吐与单路相同，首 token 随排队线性变长。Basalt 是连续批处理，16 路合计 2,776 tok/s、64 路 3,485 tok/s。多人共用或批量任务用 Basalt。
- qwen4_fast 没有前缀缓存：同一段 94K token 输入连发两次，第二次首 token 仍是 5.4 s。
- 两者的工具调用、思考分离、停止串、Anthropic Messages 接口都正常。qwen4_fast 收到图片时不报错而是忽略图片；Basalt 档位带 `--vision dynamic`，能正确读出图片里的文字，单路速度不变（831 / 406 tok/s）。
- 显存：qwen4_fast 启动即占 29.4 / 31.4 GiB（权重、256K 的 FP8 KV、CUDA graph 一次分配），另需 20.5 GB 锁页主机内存；Basalt 首个请求时加载，约 25 GB 显存，KV 按需增长，主机内存约 11 GiB。

- 24 GB 档位：2026-12-10 在 Vast RTX 4090（300 W，驱动 610.57，AMD EPYC 9654）上从平台部署（权重来自 ModelScope），经网关单路代码 627 / JSON 641 / 对话 343 tok/s，HumanEval 90.24%，约 94K token 的大海捞针 TTFT 8.7 s（预填约 1.1 万 tok/s）；原生测 GSM8K 全量 96.44%（关思考）、前 300 题 98.33%（开思考）。256K INT4 KV 也放得下（21.6 GiB），但长上下文回答里混进了一个 `</think>`，档位用 128K INT8。
- 经平台网关的数字与直连一致：5090 上 qwen4_fast 单路代码 904 tok/s、HumanEval 90.24%，Basalt 64 路合计 3,517 tok/s。
- 作者公布的 5090「1,480 tok/s」是 HumanEval-164 用作者 `tools/eval_accuracy.py`（`--fp4`，助手回复预填代码块、引擎内部计时）测出的平均值；同一张卡上原样复现为 `--fp4` 1,486.5、`--fp6` 1,370.8 tok/s（作者 1,480.4 / 1,370.9）。上表是经 HTTP 的另一组负载，数字不可直接对比。

## H20-3e 单卡实测 · vLLM DFlash2 与 MTP

2026-12-06，在同一台服务器的两张 H20-3e 上各跑一个 TP1 实例。两边使用同一版 vLLM、Qwen 官方 FP8 主权重、FP8 KV 和 FP8 QSA 索引。上下文 1,048,576，并发上限 8，每批最多 8,192 token，显存利用率 0.88。MTP 每步提议 3 个 token，并复用索引。DFlash2 使用 BF16 草稿权重，每步提议 7 个 token。其 QSA 环形缓冲区容量为 12，指定 `--block-size 2304` 使注意力块大小能被 12 整除。

用 `benchmark-a-fixed.py` 从节点本机发送相同的随机文本，逐请求核对输入哈希和实际 token 数。每组预热一轮、正式测两轮，每种方案 52 个正式请求全部成功。前缀缓存开启，两边的命中数均为零。

**输出吞吐**表示单请求解码速度，按 `1000 / 平均 TPOT(ms)` 计算。TPOT 对每个请求用首 token 到末 token 的时间除以输出 token 数减一，再对该组请求取平均。吞吐使用未舍入的平均 TPOT 计算。TTFT 也按请求取平均。

| 输入 token | 输出 token | 并发 | MTP TTFT（s） | DFlash2 TTFT（s） | MTP TPOT（ms） | DFlash2 TPOT（ms） | MTP 输出吞吐（tok/s） | DFlash2 输出吞吐（tok/s） | 输出吞吐变化 |
|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|
| 100000 | 220 | 1 | 5.62 | 5.49 | 2.63 | 2.31 | 380.39 | 433.17 | +13.88% |
| 100000 | 220 | 4 | 14.56 | 14.01 | 41.53 | 39.41 | 24.08 | 25.37 | +5.37% |
| 100000 | 220 | 8 | 26.31 | 25.24 | 91.37 | 81.31 | 10.94 | 12.30 | +12.37% |
| 200000 | 220 | 1 | 11.47 | 11.14 | 2.79 | 2.59 | 358.52 | 385.87 | +7.63% |
| 200000 | 220 | 4 | 29.46 | 28.37 | 81.91 | 73.84 | 12.21 | 13.54 | +10.92% |
| 200000 | 220 | 8 | 53.67 | 51.26 | 122.48 | 108.76 | 8.16 | 9.19 | +12.61% |

**整批端到端输出吞吐**按两轮正式测试的总输出 token 数除以两轮整批耗时之和计算，计入等待、预填充和解码。

| 输入 token | 输出 token | 并发 | MTP 端到端（tok/s） | DFlash2 端到端（tok/s） |
|---:|---:|---:|---:|---:|
| 100000 | 220 | 1 | 35.49 | 36.70 |
| 100000 | 220 | 4 | 36.99 | 38.60 |
| 100000 | 220 | 8 | 37.24 | 38.90 |
| 200000 | 220 | 1 | 18.21 | 18.79 |
| 200000 | 220 | 4 | 18.43 | 19.15 |
| 200000 | 220 | 8 | 18.34 | 19.20 |

六组等权取几何均值，DFlash2 的单请求输出吞吐提升 **10.42%**，TTFT 降低 **3.56%**，TPOT 降低 **9.44%**，整批端到端输出吞吐提升 **4.00%**。另测单请求 1,048,000 输入、16 输出，两边均返回 HTTP 200，DFlash2 首字 67.60 秒，MTP 为 70.44 秒。本次测量覆盖文本生成。

模板使用官方 `vllm/vllm-openai:qwen4` 的固定 linux/amd64 摘要。GPUWorks 把主模型挂到 `/model`，把草稿挂到 `/models/draft`。启动前从模板资产应用两处 vLLM 修改，分别允许 Qwen4 使用 DFlash，并把草稿所需的五层中间输出传给它。启动脚本校验修改前后的 SHA-256，重启时跳过已应用的文件，遇到未知版本则报错退出。[上游补丁](https://github.com/tonyd2wild/Qwen4-35B-A3B-RTX3090/blob/2cab4a319078d730eb09f601e558484822339f45/patches/qwen4_dflash2_taps.diff)

## 国产卡

2026-12-05 昇腾发布 0-day 支持后复测：910B2C 上 W4A8 + MTP 的 `w4a8-vllm-ascend-910b-tp2` 与 W4A8 + DFlash2 的 `w4a8-vllm-ascend-910b-tp2-dflash2` 都已收录，见上表与下方实测。910C 上 W4A8 + MTP 的 `w4a8-vllm-ascend-910c-tp2` 与不开投机的 `w4a8-vllm-ascend-910c-tp2-nospec` 于 2026-12-06 收录。

## 实测（昇腾 910B2C 64 GB × 2，W4A8，vLLM-Ascend TP2）

2026-12-05，4 × Ascend 910B2C 64 GB，驱动 25.3.rc1，CANN 9.3.0。同一份 W4A8 权重与 MTP 3 个草稿 token，
同口径对比（GSM8K 全量 1,319 题、temperature 0、并发 8、输出上限 2048）：

| 配置 | GSM8K 5-shot 关思考 | 聚合吞吐 | 接受长度 | 1M 上下文并发 |
| --- | ---: | ---: | ---: | ---: |
| 不开投机 | 92.72% | 246.5 tok/s | — | 3.65× |
| MTP 3（本档） | 92.57% | 367.6 tok/s | 2.85 | 3.19× |
| DFlash2 7（外层镜像 + 5 个补丁；本档在 0-day 镜像上用 4 个覆盖文件） | 92.65% | 288.3 tok/s | 2.75 | 1.65× |
| MTP 3，TP4 跨 HCCS 岛走 RoCE（未收录） | 92.42% | 360.2 tok/s | 2.85 | — |

- 单用户随机 token 口径在这套栈上不可比：同一引擎复测，TPOT P50 在约 7.3 ms 与约 9.5 ms 之间双峰，DFlash2 相差到 1.8 倍。配置之间只用聚合吞吐比较。
- 真实文本（512 输出）单用户：MTP 80.7–83.0 tok/s，不开投机 46.3 tok/s，DFlash2 61.1–69.3 tok/s。
- 平台真容器路径（内网 910B4 32 GB × 2，nerdctl）：GSM8K 91.81%、183.7 tok/s，接受长度 2.865，与本表逐位置重合；0-day 镜像冷启动 11 min 56 s。
- 平台按「卡数 + 显存」选卡，不看 HCCS 拓扑：两岛机器上 TP4 部署会起不来，TP2 跨岛选卡同样会踩，所以本档只收 TP2。
- 上表的 DFlash2 一行是在外层镜像上打 5 个补丁测的。0-day 镜像上只需 4 个覆盖文件（第五个补丁在该镜像里没有对应代码）；这 4 个文件的内容已用与档位同一份镜像 digest 验证（内网 910B4 32 GB × 2，nerdctl 手工容器，只读挂载覆盖）：约 14.5 分钟冷启动到 `/health`，chat 正常（思考文本在 `message.reasoning`），`spec_decode_num_draft_tokens_total / num_drafts_total` = 7.0 个/步；每卡权重 13.97 GiB（目标 + 草稿），KV 9.90 GiB。
- 这次验证只发了两条短对话（161 个草稿步、草稿接受率 42.6%、接受长度 3.98），样本太小，只作连通性证据，不与上表的 GSM8K 数字比较；1M 上下文与 32 并发沿用外层镜像上的实测，0-day 镜像上的 DFlash2 只在 128K 上下文、16 并发的 32 GiB 卡上跑过。
- 32 GiB DFlash2 连通性验证来自早期提交 `d0393d31d`，使用默认的 `vllm serve` 入口（ARM64、双 910B4、CANN 9.3.0、Docker）。新版主权重使用 Qwen4 原生聊天编码，普通和流式聊天各成功一次。两条请求共接受 55/560 个草稿 token（9.8%），引擎报告 KV cache 容量为 176,526 token。随后使用启动脚本复验，日志确认旧权重传入 Jinja、新权重选择原生编码，聊天端到端验证卡在 HCCL 初始化。
- 双 64 GiB DFlash2 客户启动验证：客户反馈从启动参数中移除 `--chat-template` 后可以启动。当前模板入口在双 64 GiB DFlash2 和 MTP 上的启动与聊天仍待真机验证。
- MTP 档的卡上权重按 0-day 镜像实测是每卡 14.13 GiB（含 MTP 头），DFlash2 是每卡 13.97 GiB（目标 + 草稿，草稿没有自己的 lm_head）。

## 实测（昇腾 910C 1 颗，W4A8，vLLM-Ascend TP2）

2026-12-06，1 颗 910C（2 × 64 GB die，驱动 26.0.rc3），udocker 节点，A3 镜像 `qwen4-35b-a3b-a3`。平台评测：对话、代码、数学混合的真实提示词，每档并发跑「并发 × 12」个请求；单用户速度 = 1000 / TPOT P50。

| 档位 | 并发 | 单用户 | 输出吞吐 | TTFT P50 | TPOT P50 |
| --- | ---: | ---: | ---: | ---: | ---: |
| MTP（本档 `-910c-tp2`） | 1 | 105.6 tok/s | 78 tok/s | 313 ms | 9.47 ms |
| | 4 | 78.8 tok/s | 247 tok/s | 372 ms | 12.69 ms |
| | 8 | 65.1 tok/s | 363 tok/s | 402 ms | 15.37 ms |
| 不开投机（`-910c-tp2-nospec`） | 1 | 48.3 tok/s | 43 tok/s | 293 ms | 20.69 ms |
| | 8 | 36.7 tok/s | 249 tok/s | 344 ms | 27.28 ms |
| | 32 | 24.8 tok/s | 693 tok/s | 358 ms | 40.39 ms |

- MTP 接受长度：真实文本 2.34，GSM8K 2.88。
- GSM8K（0-shot、开思考、temperature 0）：前 40 题两档都是 38/40；不开投机全部 1,319 题 96.29%，并发 32 整机 472 tok/s。
- 每 die 权重：MTP 14.16 GiB，不开投机 13.18 GiB。udocker 节点上从部署到就绪约 14 分钟（模型加载 170 s，其余为编译与图捕获）。
- 这个 A3 镜像对 Qwen4 拒绝 DFlash（只放行自带 MTP 与 n-gram），未收录 DFlash2 档。

## 实测（昇腾 950PR 单卡 128 GB，FP8 在线 MXFP8，SGLang）

2026-12-18，单张昇腾 950PR（128 GiB HBM，驱动 `25.7.rc1.10`，CANN 9.2.0，PyTorch 2.13.0 + torch-npu 2.13.0 + triton-ascend 3.6.0.post3 + TileLang 0.1.4），官方 `Qwen/Qwen4-35B-A3B-FP8` 在线 MXFP8，含完整多模态与原生 1M 上下文。客户端本机直连引擎端口，贪心（`temperature=0`）：

| 档位 | 负载与口径 | 单用户解码 | 聚合吞吐 | TTFT P50 | TPOT P50 | GSM8K（前 100 题） |
| --- | --- | ---: | ---: | ---: | ---: | ---: |
| `fp8-sglang-ascend-950pr`（MTP `3/1/4`） | 真实语料 2048 / 512（`ignore_eos`），并发 1 | **195.1 tok/s** | 176.5 tok/s | 348 ms | **5.13 ms** | **99.00%**（关思考） |
| | 真实语料 2048 / 512，并发 8 / 32 / 64 | 63.4 / 22.5 / 16.3 tok/s | 392.1 / 589.9 / 704.2 tok/s（稳态解码 1,413–1,510） | — | — | |
| | 真实对话 512 输出，并发 1 / 16 / 64 | 188.5 / 59.8 / 45.9 tok/s | 142.7 / 837.7 / **2,454.2 tok/s**（稳态 **3,208**） | — | 5.31 ms（c=1） | |
| | 单路代码 / JSON（关思考，热启） | 217.4 / 229.9 tok/s | — | 95 / 91 ms | — | |
| `fp8-sglang-ascend-950pr-dflash2`（DFlash2 块 8） | 数学开思考 / 代码 / JSON（单路热启） | **450.6 / 335.9 / 350.8 tok/s** | 端到端 **399.3 / 310.3 / 323.1 tok/s** | 142 / 129 / 128 ms | — | **99.00%**（关）/ **98.00%**（开） |
| | 真实对话 512 输出，并发 1 / 8 / 32 | 187.5 / 70.8 / 39.5 tok/s | 137.4 / 469.3 / 990.2 tok/s | — | 5.33 ms（c=1） | |
| | 真实语料 2048 / 512，并发 1 / 8 / 32 | 150.9 / 54.7 / 20.4 tok/s | 144.0 / 307.7 / 496.1 tok/s | 333 ms（c=1） | 6.63 ms（c=1） | |

- **显存与冷启动**：单卡加载主权重（含 20B PLE 与视觉编码器）占 56.82 GB，MTP 档额外占 3.22 GB、KV 池约 174–177 万 token；DFlash2 档草稿占 0.85 GB、KV 池约 167 万 token。冷启动到 `/health` 约 3.5–4 分钟（权重加载 140 s，目标与草稿全图 NPU Graph 捕获 70–85 s）。
- **功能验证**：流式思考分离（`--reasoning-parser qwen4`）、并行工具调用（`--tool-call-parser qwen4`）与图像理解均实测通过。去掉 `--disable-radix-cache` 后实测 27.4K 大海捞针 100% 精确召回，二轮前缀缓存命中率 **99.87%**（27,392/27,427 token），代价是每个请求占用 3 倍 Mamba 状态槽、单流与 64 路吞吐分别降约 11–14% 与 26%。
- **精度与算子选型**：保持 Target `lm_head` 为 BF16（默认 `SGLANG_NPU_ARCH35_MXFP8_LM_HEAD=draft`）；若强制切为 `all`，GSM8K 前 100 题从 99% 降至 97%。`SGLANG_NPU_ENABLE_FUSED_GDN_PREFILL=0` 避免第 25 层 GDN 预填在 `seq_len > 32` 时的 FP16 Euler 迭代溢出，解码与验证路径仍保持 TileLang 融合算子。

## 海光 BW：W4A8 档位未验证，需要新一代驱动

`w4a8-vllm-hygon-bw-tp2` 是厂商自己验证过的配方，我们按原样收录，但**没能在手上的机器上跑通**，原因与权重和参数都无关：

- 这份 vLLM 0.28.1 镜像里 aiter 的预编译内核是 **v6 代码对象**（设备 ELF 的 `EI_ABIVERSION` = 4），而我们这台 BW 的驱动是 `6.3.31-V1.5.3.beta`，只能加载 **v5**（上面四个 SGLang 档位用的 DTK 26.04.1 镜像正是 v5）。于是每一次前向都以 `hipErrorNoBinaryForGpu`（no kernel image is available）结束：先是 MoE 的 `moe_sorting_fwd`，绕开后是 GDN 线性注意力的融合算子。BF16 矩阵乘能跑，是因为 hipBLASLt 的内核不在这些 bundle 里。
- 换句话说，这个档位要的是**随 DTK 26.10 一起发布的驱动**。在旧驱动的节点上请用上面四个 int8 / BF16 / FP8 档位，它们都是实测过的。
- 裸机（非容器）调试这套镜像时还有一个坑：必须先 `. /opt/dtk/env.sh`，它会把 `dcc/gcvm/lib` 加进库搜索路径；否则镜像自带的 comgr 以 `undefined symbol: gcvmClearOptions, version GCVM` 加载失败，HIP 直接报「没有设备」。模板的 `pre_start_script` 已经做了这件事。

顺带一个选型结论：在这张卡上 **W4A8 是显存牌，不是算力牌**。35B 参数里有 20B 是谁都不量化的 n-gram 表，所以 int4 权重 60 GiB、int8 权重 74 GiB，只少 19%；激活仍是 int8，矩阵乘走同一条路径、速度相同。省下的约 14 GB 换来的是状态缓存和并发。

厂商自己给出的那份数据作为**参考值**记在这里（他们的机器、他们的驱动、他们的口径，本平台未复现）：2 × BW、128K 上下文、`max-num-seqs 64`、MTP 3 个草稿 token、开 boltops 与 `torch.compile`，冷启动约 18 分钟；单流 169.3 tok/s（复述任务）/ 105.1（散文）/ 126.0（代码），并发 8 / 32 / 64 的整机吞吐 212.5 / 967.6 / 1,786.0 tok/s，MTP 平均接受长度 3.55，折算每步 22.0 ms，KV 占 16.9 GiB/卡。

口径要对齐再比：3.55 的接受长度来自"让模型复述"的任务（草稿几乎必中），通用场景应看散文那一列的 105.1；而且他们 `max-num-seqs 64` 封顶在 1,786 tok/s，上面实测的 int8 高并发档两卡能到 3,049 tok/s —— 两套是"单流优先"与"吞吐优先"的不同取向，不是全面优劣。

## 实测（海光 BW 64 GB × 2，SGLang）

2026-12-05/06，2 × 海光 BW（gfx936、80 CU、65,520 MiB/卡，PCIe 直连无 XGMI），驱动 `6.3.31-V1.5.3.beta`，128 核 Hygon C86 + 503 GB 内存，udocker（PRoot）运行时 —— PRoot 只拖慢编译，不影响推理。单流为固定 256 token 输出、`ignore_eos` 的单路速度；整机吞吐为该档位最佳并发下的总输出 token ÷ 用时。

| 档位 | 上下文 | 并发上限 | 单流 | 峰值整机吞吐 | GSM8K |
| --- | --- | ---: | ---: | ---: | ---: |
| BF16 | 32K | 25 | 28.8 tok/s | 469 tok/s（并发 32） | 99%（前 100 题） |
| FP8 | 128K | 74 | 16.2 tok/s | 576 tok/s（并发 32） | 98%（前 100 题） |
| W8A8 int8（高并发） | 32K | 174 | 37 tok/s | **3,049 tok/s（并发 160）** | 98%（前 200 题） |
| W8A8 + MTP（低延迟） | 32K | 34 | **63 tok/s** | 1,283 tok/s（并发 32） | 97%（前 200 题） |
| **W8A8 + DFlash2 极速（`dtk26.04-sglang0.5.23-r1`）** | 32K | 61 | **214.5（对话）/ 290.8（数学）/ 332.6（代码）tok/s** | **3,834.4 tok/s（并发 61 长数学）** | **98%（思考开启前 100 题）** |

- `w8a8-sglang-hygon-bw-tp2-dflash2` 在 2×海光 BW1000（64 GB/卡，HSW 互联）上启动耗时约 2 分钟（加载权重 30.6 s，目标与草稿 CUDA graph 捕获合计 25.6 s，KV 池 317,504 token，并发上限 61）。240 条真实混合文本（`realtext-mix`）单路 p50 **298.2 tok/s**，61 路零缓存并发聚合 **1,397.9 tok/s**；大海捞针（NIAH）4K/8K/16K/24K/30K 零缓存冷启动全部精确召回（冷输入 11.0K–13.3K tok/s），30K 多轮热启前缀缓存命中 99.85%、TTFT **268.8 ms**；流式/非流式思考分离、单/并行工具调用与思考+工具联动全部通过。

- 起服约 9 分钟（BF16）/ 7 分钟（FP8）/ 8 分钟（W8A8）；MTP 档因为要多抓草稿图，从平台下发到运行中约 19 分钟，高并发档约 11 分钟。
- 单流速度与提示词有关：MTP 档在 chat / code / math 三类真实提示上接受长度 2.2–2.7、单流 63–75 tok/s，换成更长的中文提示接受长度降到 1.9、单流 40–51 tok/s。
- 平台网关这一跳不吃性能：同一时刻同一负载，经网关与直连引擎在噪声内一致（并发 118：2,253 / 1,990 tok/s；并发 160：2,634 / 2,691 tok/s）。但引擎起来后的**第一轮压测要丢掉**，MoE 内核还在按需加载，数字会低一半。
- 四卡（TP4，同一份 int8 配方）峰值 5,902 tok/s，约为两卡的 2.0 倍；单流不变。平台模板只收两卡档位。

## 实测（海光 BW 64 GB × 2，FlagOS vLLM）

2026-12-07，在一台 4 卡 BW 节点上只用 0/1 两张卡（同一代卡，驱动同为 `6.3.31-V1.5.3.beta`）。这台机器没有容器运行时，所以是把镜像的文件系统解出来直接跑的 —— 引擎、插件、算子库与权重都是镜像和权重仓里的原件，启动参数与本档位一致。口径与上面那张 SGLang 表相同：固定 256 token 输出、`ignore_eos`、关思考、在节点上直连引擎端口、起服后第一轮扫描丢弃（MoE 内核还在按需加载）。

| | 上下文 | KV 池 | 单流 | 并发 32 | 并发 64 | 并发 128 | 并发 256 |
| --- | --- | ---: | ---: | ---: | ---: | ---: | ---: |
| FlagOS BF16（本档） | 32K | 1,505,729 token（45.9×） | **60.6 tok/s** | 443 | 872 | 1,430 | **2,043 tok/s** |
| 上面的 BF16 SGLang 档 | 32K | 218,560 token | 28.8 tok/s | — | — | — | 469 tok/s（峰值在并发 32） |

- 表里的 2,043 tok/s 是下限：同一个引擎在跑过更多流量之后重复并发 256，两次分别是 2,486 和 2,495 tok/s（并发 128 也从 1,430 升到 1,559）。按本项目口径只丢掉起服后第一轮扫描，所以表里保留的是较保守的那一次。
- GSM8K 全量 1,319 题 **95.22%**（并发 64、temperature 0、关思考，提取器与其他档位同一个）。上面几档为省时间只跑前 100–400 题（96–98%），样本放大后落在 95% 量级属于正常收窄。
- 单流的收益来自软件栈而不是卡数：同一套栈四卡 TP4 是 65.4 tok/s，两卡 60.6。
- `--max-num-seqs` 是权重 README 里最该改的一个数：按原值 64 起服，引擎 `Running` 永远顶在 64、KV 只用了 5.5%，整机吞吐卡在 1,244 tok/s（四卡实测）；放到 256 翻倍到 2,463，放到 512 只在并发也开到 512 时才更好（2,894），在 128 / 256 两个点上反而更差。
- 起服约 7 分钟（权重 1 分钟、torch.compile 2 分钟、抓图 1 分钟，其余是插件预热）。
- 开思考时别配 `--reasoning-parser qwen3`：它对不上 Qwen4 的格式，400 个 token 全部生成，但 `reasoning_content` 与 `content` 都是空串。本档不配解析器，思考文本留在正文里，和海光的 SGLang 档一致。
- MTP 在这套栈上是负收益（单流 66 → 43 tok/s 一个草稿 token、23 tok/s 三个），默认参数下还会在预热阶段段错误。抓图、草稿步重建 metadata、n-gram 表放主机内存三个猜测都用对照实验否掉了，原因尚未定位，所以本档不开投机解码。
- 不要给这套栈换 int8 权重：同一镜像、同一两卡，W8A8（`Apsara-Stack/Qwen4-35B-A3B-INT8`）每卡权重从 34.2 GiB 降到 18.7 GiB、KV 池从 150 万涨到 274 万，但单流只有 27.1 tok/s、并发 256 只有 1,209 tok/s —— 比 BF16 慢一倍。这张卡是算力受限，量化省下的显存换不来速度，而且这条路还要补四处精确匹配的补丁（Dynamo 与 FlagGems 的 Triton 启动器冲突两处、int8 kernel 候选列表与平台守卫各一处）才跑得起来。海光的 SGLang 档位里 int8 快于 BF16，是因为那套栈的 BF16 底子差，不是这张卡偏爱 int8。
- 预填吞吐偏低有已定位的原因：插件每次 QSA 预填的计时显示 `pack` 与 `post+scatter` 各约 1 s，真正的 flash-attention 调用只有 2 ms —— 开销在稀疏索引的打包与散回，不在注意力计算。

## 实测（DGX Spark GB10，ALDRISE V8.1 与 Atlas 同机对比）

2026-12-16，同一台 DGX Spark（GB10，128 GB 统一内存，驱动 580.173.02），同一份 `RadixArk/Qwen4-35B-A3B-NVFP4` 权重，先后各自独占整机运行：`nvfp4-aldrise-nvidia-gb10`（本模板镜像 `c8e2537f-r1`，参数与档位一致）和 `nvfp4-atlas-nvidia-gb10-dflash2`（`atlas-gb10:sha-9952656`，参数与档位一致）。客户端在节点本机直连引擎端口，流式请求、`temperature=0`、关思考，`completion_tokens` 取自服务端 usage；解码 tok/s =（输出 token − 1）/（最后一个 chunk − 第一个正文 chunk）。

| 负载 | ALDRISE V8.1 | Atlas DFlash2 | 倍数 |
| --- | ---: | ---: | ---: |
| 代码，单路解码（3 条提示词，各 1,024 token） | 277.2 / 315.0 / 246.8 tok/s | 141.5 / 139.5 / 111.0 tok/s | 约 2.1× |
| 散文，单路解码 | 157.6 tok/s | 81.4 tok/s | 1.9× |
| 冷预填 10.5K / 42K / 84K token（随机词，开头带随机串，0 命中缓存） | 14,126 / 15,146 / 15,499 tok/s | 4,181 / 4,413 / 4,108 tok/s | 3.4–3.8× |
| 并发 1 / 2 / 4 / 8，各 256 token，聚合 | 269 / 308 / 375 / 492 tok/s | 128 / 155 / 210 / 283 tok/s | 1.7–2.1× |
| GSM8K 前 200 题（4 并发） | 96.0% | 95.0% | |
| HumanEval 164 题（4 并发） | 93.3% | 92.7% | |

- 有损的位置：解码时专家权重是 OSAQ-295 QTIP（低于 NVFP4 的比特数），dense 投影 K7，lm-head 先过 PCA-32 证书，KV 是 FP8，思考阶段改为 Top-12 专家。SparkModelBench 记录同一配置的提示词 NLL 为 0.9267（未改动权重的配置约 0.915–0.916）。上表关思考的题目里，GSM8K 与 HumanEval 没有低于 Atlas。
- 这是 SparkModelBench 截至 2026-12-14 单台 Spark 最快的条目（RigMark 代码 276 tok/s、32K 冷预填 15,663 tok/s），本机复测与之一致。
- 内存：启动后主机已用内存增加约 68 GB；KV 按需映射，单条 1M token 约再加 10 GB，模板按 80 GiB 准入。供应商把 `vm.min_free_kbytes` 设为 1 GiB、`watermark_scale_factor` 设为 200 时也能正常启动。
- 启动：页缓存里已有权重时约 100 秒，冷读约 220 秒（加载 42.4 GiB 目标权重 120 秒）；就绪后启动器对权重文件做 `POSIX_FADV_DONTNEED`，把页缓存还给统一内存。
- 平台的分词接口探测用不上 ALDRISE 的 `/tokenize`，评测会自动退回到节点上的 tokenizer 计数。

## 实测（DGX Spark GB10 与 AMD Ryzen AI Max，Atlas）

两平台运行同一份 `Atlas-Inf/atlas` 提交（`sha-9952656`），权重均为 `RadixArk/Qwen4-35B-A3B-NVFP4`（`7d83fac3`）与 `RadixArk/Qwen4-35B-A3B-Dflash2`（`cb9d9b21`），纯 BF16 KV cache，零未解析内核（`atlas_kernel_lookups_unresolved == 0`）。复现脚本见 `build/atlas-runner/verify_atlas_qwen4.py`。本节所有数字都由 Atlas 贡献者在自己的硬件上测得并提供，GPUWorks 没有复测。

### 经 GPUWorks 网关（四个档位，已发布镜像）

2026-12-11。GPUWorks server 由本模板合入 master `e5383c05` 后的代码构建（`v26.11.0-4513-ge5383c052`），接入一台 DGX Spark（GB10，arm64）和一台 64 GB Ryzen AI Max+ 395（`gfx1151`，x86-64）作为节点。每个档位都用本模板部署，容器运行钉住 digest 的已发布镜像（`atlas-gb10:sha-9952656@sha256:339657e5…`、`atlas-strix-hip:sha-9952656@sha256:e6663ac0…`）。`verify_atlas_qwen4.py --api-key … --skip-engine-endpoints` 在 server 主机上对网关的 `/v1` 发请求：并发 1，1 次预热（不计入），然后 3 条真实文本提示词（Rust LRU、Python JSON 解析器、调度推理），输出上限 384 token、`temperature=0`，关思考和开思考各跑一轮。计入的 24 个请求都生成满 384 token（`finish_reason: length`，`completion_tokens` 取自服务端 usage）。

| 档位 | 模型列表 / `347 * 29 = 10063` / 思考 / 工具调用 | 中位解码，关思考 | 中位解码，开思考 | 中位 TTFT，关 / 开思考 |
| --- | --- | ---: | ---: | ---: |
| `nvfp4-atlas-nvidia-gb10-dflash2` | 全部通过 | 126.63 tok/s | 93.26 tok/s | 129.6 / 127.1 ms |
| `nvfp4-atlas-nvidia-gb10`（MTP K=2） | 全部通过 | 77.78 tok/s | 64.34 tok/s | 123.2 / 125.9 ms |
| `nvfp4-atlas-amd-ryzen-ai-max-dflash2` | 全部通过 | 56.31 tok/s | 38.62 tok/s | 176.2 / 188.2 ms |
| `nvfp4-atlas-amd-ryzen-ai-max`（MTP K=2） | 全部通过 | 52.23 tok/s | 44.27 tok/s | 308.9 / 322.3 ms |

- 每个中位数取自一轮里的 3 条提示词（n = 3，没有重复测量，所以不给分位数）。投机解码下各提示词差别很大：GB10 DFlash2 关思考时，解析器、LRU、调度三条分别是 132.1 / 126.63 / 78.38 tok/s。
- 客户端计时：解码 tok/s = （输出 token 数 − 1）/（流结束 − 第一个正文或推理 chunk 到达）；TTFT 从发出请求算到这个 chunk，开思考时就是第一个推理 chunk。两者都包含网关这一跳，GB10 还包含 server 到节点之间走 VPN 的链路。
- 这一轮没有测投机接受长度：`--skip-engine-endpoints` 不读引擎的 `/metrics`。

### AMD Ryzen AI Max+ 395（`gfx1151`），直接 `docker run` 本地构建的镜像

不经 GPUWorks，也不是已发布的镜像：2026-12-08，在已发布的 digest 出现之前，贡献者在本地构建了 `atlas-strix-hip:sha-9952656` 并用 `docker run` 直接启动。64 GB 统一内存 Ryzen AI Max+ 395（Radeon 8060S，Linux 7.0，ROCm 7.13，Docker 29.8，`--device /dev/kfd --device /dev/dri/renderD128`，权重只读挂载）。两个档位均通过 `/health`、`/v1/models`、`/metrics`、精确算术（`347 * 29 = 10063`）、思考模式（`reasoning_content`）及 OpenAI 工具调用（`get_node_metrics`）检查。流式基准：1 次预热 + 3 条真实文本提示词（Rust LRU、Python JSON 解析器、调度推理），384 输出 token、`temperature=0`、并发 1：

| 档位 | 冷启动到 `/health` | 关思考 代码 / 中位解码 | 开思考 代码 / 中位解码 | TTFT P50 | 投机接受长度 |
| --- | ---: | ---: | ---: | ---: | ---: |
| `nvfp4-atlas-amd-ryzen-ai-max-dflash2` | **19 s** | **60.4** / 59.2 tok/s（峰值 97.6） | **57.6** / 39.0 tok/s | **183 ms** | 3.81（关）/ 3.18（开） |
| `nvfp4-atlas-amd-ryzen-ai-max`（MTP K=2） | **18 s** | **49.8** / 49.2 tok/s | **46.5** / 43.6 tok/s | 325 ms | 1.85–1.93（K=2） |

- 在 128 GB 桌面级 Ryzen AI Max+ 395 主机（120 W 持续 TDP，Atlas DevLab CI，`serve-amd.sh`）上，同一 `sha-9952656` 配方实测开思考 DFlash2 **92.0 tok/s**、代码 MTP **70.5 tok/s**、预填 **2,183 tok/s**（BFCL ST-995 精度：高质量 MTP 档 **85.53 / 84.56**，FP8 `lm_head` 速度档 **85.03 / 83.13**）。在上方 64 GB 移动 TDP 节点上，PLE 行从 NVMe 按需分页（`ATLAS_PLE_CACHE_GB=2` 约 `1.2 ms/步`），MTP K=2 在开放式散文/思考上更平稳，DFlash2 在代码与结构化输出上更快。

### NVIDIA DGX Spark（GB10，`sm_121`，`ghcr.io/atlas-inf/atlas-gb10:sha-9952656`）

2026-12-07，Atlas 自己的测试，不经 GPUWorks，单台 DGX Spark GB10（128 GB 统一内存，驱动 580.178.04，CUDA 13.0，零 `ATLAS_*` 环境变量覆盖）：

| 档位 | 负载 | 解码 / 聚合吞吐 | 质量与说明 |
| --- | --- | ---: | --- |
| `nvfp4-atlas-nvidia-gb10-dflash2` | 并发阶梯（ISL ~140，OSL 512，代码） | **117.0**（C1）/ **311.4**（C8）/ **475.1**（C32）tok/s | AA-AgentPerf-Local **89.09 tok/s** 解码（168/168 有效）；MLPerf BFCL ST-995 **84.72 / 84.42** |
| `nvfp4-atlas-nvidia-gb10-dflash2` | 冷预填（16K / 32K / 64K / 116K） | 5.6K / 5.8K / 5.4K / 4.8K tok/s | 交错 C4 混跑（3 解码 + 冷 34K 预填）：最大可见解码停顿 0.264 s |
| `nvfp4-atlas-nvidia-gb10`（MTP K=2） | 并发阶梯（ISL ~140，OSL 512，代码） | **77.1**（C1）/ **260.2**（C8）/ **478.1**（C32）tok/s | AA-AgentPerf-Local **61.0 tok/s** 解码（168/168 有效），无需外部草稿 |

## Radeon PRO W7900 / W7900D（gfx1100，48 GB）

2026-12-21 经 GPUWorks 在单卡 Radeon PRO W7900D 48 GB（RDNA3，`gfx1100`）上实测，镜像 `rocm10.0-vllm0.33.0-r2`（ROCm 10，vLLM 0.33.0），档位 `int4-vllm-amd-gfx1100-w7900`。42.6 GiB 的检查点里有 20.5 GB 的 FP8 n-gram 表，vLLM 把它放在主机内存（约 19 GiB），卡上只有 23.46 GiB；平台按磁盘大小估算会判「永远放不下」，所以档位用 `gpu_memory_mib_per_device=40960` 声明实测的每卡峰值。MoE 层走 Triton WNA16 后端，稠密层走 `RDNAHybridW4A16LinearKernel`。随机定长文本，输入 2048 / 输出 512 token，每个并发 3 轮，发压点为目标节点。每一行在上一行的基础上多加一项改动，最后一行是随档位发布的配置。

| 配置 | C=1 输出（tok/s）/ TPOT P50 | C=4 输出 | C=8 输出 | C=16 输出 / 总吞吐 | C=16 TTFT P50 / P99 |
| --- | ---: | ---: | ---: | ---: | ---: |
| 基线 | 57.0 / 16.0 ms | 88.7 | 128.0 | 169.1 / 869.1 | 2.28 / 15.07 s |
| + MTP 投机 1 个 token、fast tokenizer、透明大页 | 56.0 / 15.9 ms | 95.5 | 137.0 | 195.1 / 1002.7 | 1.73 / 14.18 s |
| + OMP 线程 12、`--max-num-batched-tokens 8192`（发布配置） | 60.5 / 15.0 ms | 93.3 | 138.3 | 196.1 / 1006.6 | 1.56 / 11.32 s |

随机文本上 MTP 接受率约 55%（平均接受长度 1.55）。同一道真实代码题：基线 TTFT 2.33 s、TPOT 16 ms、61.6 tok/s，发布配置 TTFT 0.68 s、TPOT 13 ms、75.2 tok/s。把 n-gram 表留在卡上（关闭 `cpu_offload`、显存利用率 0.97、8K 上下文）无法启动：KV cache 没有剩余空间。

## Radeon AI PRO R9700（gfx1201，32 GB）

2026-12-22 经 GPUWorks 在单卡 Radeon AI PRO R9700 32 GB（RDNA4，`gfx1201`，开启 ECC 后可用 29.9 GiB）上实测，镜像 `rocm10.0-vllm0.33.0-r2`，档位 `int4-vllm-amd-gfx1201-r9700`，权重与 W7900 档相同，n-gram 表同样放主机内存。卡上权重 24.5 GiB，沿用 W7900 档的参数时 KV 缓存差 0.5 GiB、无法启动；档位减小每批 token 数、并发数和图片上限后，KV 缓存有 1.4 GiB（约 4.4 万 token），够一个 32K 满长请求，或 8 个约 5K token 的请求。单请求对话约 96 tok/s。随机定长文本，输入 2048 / 输出 512 token，每个并发 3 轮，发压点为目标节点：

| 并发 | 输出吞吐（tok/s） | 总吞吐（tok/s） | TTFT P50 / P99 | TPOT P50 / P99 |
| ---: | ---: | ---: | ---: | ---: |
| 1 | 59.3 | 303.8 | 0.97 / 5.20 s | 12.4 / 13.3 ms |
| 4 | 88.9 | 456.9 | 0.79 / 5.08 s | 36.9 / 44.0 ms |
| 8 | 94.2 | 483.8 | 21.51 / 26.34 s | 39.1 / 51.1 ms |

这个负载下 4 路以内不排队，8 路时请求要等 KV 缓存腾出来，首 token 延迟明显变长。

## V100（1CatRT 2.0）

2026-12-21 在 4 × Tesla V100-SXM2-32GB（NVLink 全互联，驱动 580.178.04）上经 GPUWorks 部署与网关实测，镜像 `cuda12.8-v100-onecat2.0.0-r1`（1CatRT 2.0.0，原 1Cat-vLLM）。单路 decode 为闲聊 / 代码 / 数学三类提示词、512 token 输出、temperature 0 的范围；32 路为每请求 256 token 的合计输出；冷预填为约 6.6K / 26K token 提示词的输入 tok/s（提示词 token ÷ 首 token 时间）；GSM8K 为测试集前 100 题（关闭思考）。

| 卡数 | 单路 decode（tok/s） | 32 路合计（tok/s） | 冷预填 8K / 32K（tok/s） | GSM8K | 说明 |
| ---: | ---: | ---: | ---: | ---: | --- |
| 4 | 302–831 | 1,771 | 16,636 / 15,854 | 99/100 | `nvfp4-onecat-v100-dflash2`；1M 上下文，INT8 KV 池约 299 万 token |
| 4 | 305–645 | 1,722 | 17,138 / 17,700 | 96/100 | `fp8-onecat-v100-dflash2`；FP8 在 V100 上软件解码 |
| 2 | 245–416 | 1,341 | 6,596 / 6,280 | 99/100 | `nvfp4-onecat-v100`；原生 MTP-4，不需要草稿权重 |

## 摩尔线程 MTT S4000（`mp_22`，48 GB）

2026-12-23 在 8 × MTT S4000 48 GiB（4+4 PCIe Switch 拓扑，驱动 `5.2.0-server`，MUSA 5.2.0）上完成两条真实权重路线实测，提供三档内置模板：

- **`q4k-maya-mthreads-s4000-1x`**（`musa5.2.0-s4000-maya1.2.35-r2`，单卡）：运行 `unsloth/Qwen4-35B-A3B-GGUF` `UD-Q4_K_M`（35.2 GB，10,240 专家全常驻单卡 22.7 GiB VRAM），集成 `mp_22` 硬件 `DOT8` 流水线、全混量化 `uint4` 反量化 + Split-K `mublasGemmEx` Tensor Core 与单卡连续批处理（`B=1..64`）。单卡内置 `MTP+lookup` 实测 **45.9–50.4 tok/s**（底座 `28.7 tok/s`，Prefill `N=2048` 达 **361.9 tok/s**）；单卡 `B=64` 达 **157.2–162.1 tok/s**，8 卡部署 8 副本（DP8）实测 `c=8` **397.5 tok/s**、`c=256` **1,031.3 tok/s**、`c=512` **1,255.1–1,297.1 tok/s**（99.6% 线性扩展）。
- **`bf16-vllm-mthreads-s4000-tp8-mtp`**（`musa5.2.0-s4000-vllm-omni0.31.0-r1`，8 卡低延迟）：运行官方完整 BF16 权重 `Qwen/Qwen4-35B-A3B`（113.68 GB），集成原生 PyTorch `TORCH_LIBRARY` `mp_22` 融合扩展（`uint4` BF16 MoE、`hc_down`/`hc_up`、1-Kernel `GemmaRMSNorm`、融合 `shared_expert`）与零 MCCL 三级通信栈（`SHM-v3` + `A1` 双岛混合 P2P/SHM）。`TP8+EP8 + MTP K=3` 实测单路代码 **55.3 tok/s**（`QSA-2K` 模式 **59.0 tok/s**）、数学 **48.1–52.3 tok/s**，较原厂基线单路提速 **3.06×**。
- **`bf16-vllm-mthreads-s4000-tp4`**（`musa5.2.0-s4000-vllm-omni0.31.0-r1`，4 卡高吞吐）：同 PCIe Switch 下 4 卡 `TP4+EP4` 启用纯 4 卡 1-Shot PUSH P2P AllReduce（`34.1 µs`）；8 卡整机部署 2 副本（`DP2 × TP4+EP4`），`ISL=128 / OSL=128` 实测 `c=64` 端到端 **440.3 tok/s**（纯 Decode **506 tok/s**）、`c=128` 纯 Decode 峰值 **606 tok/s**（TTFT `3.47 s`）、`c=256` 端到端 **474.6 tok/s**。
