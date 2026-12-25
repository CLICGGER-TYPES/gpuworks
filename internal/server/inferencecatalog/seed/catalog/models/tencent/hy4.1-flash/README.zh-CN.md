# Hy4.1-Flash

腾讯开源的 220B LatentMoE 混合架构多模态模型（含 63.5B 四层 Engram 记忆表、0.43B ViT 视觉编码器与内置 0.85B DFly2.1 投机草稿头，新增 `logit_correction`、`confidence_head` 与独立 `lm_head`）：支持原生 1M 上下文、文本与图像理解、可开关深度思考与工具调用。

平头哥 PPU-ZW810E 全部档位直接消费官方 [`Tencent-Hunyuan/Hy4.1-flash-INT4`](https://modelscope.cn/models/Tencent-Hunyuan/Hy4.1-flash-INT4) 权重（132 个分片，200.60 GiB，无需离线重转量化），复用公网基础镜像 `lmsysorg/sglang-ppu:glm-5.4`（华为云 SWR 加速源 `gpuworks/gpuworks-runner:hggc13.3-sglang1.0.0-r1`），启动前自动应用随模板下发的 113 KiB 确定性运行期补丁包。

## 档位

| 档位 | 硬件 | 精度与原生 HBM KV 池 | 适合 |
| --- | --- | --- | --- |
| `int4-sglang-ppu-810e-tp8-dfly21` | **8 × PPU-ZW810E（96 GiB）** | INT4 W4A16 + HBM Engram · BF16 KV **1.07M** · DFly2.1（`draft=8`） | **8 卡极速单路 + 原生满血 1M BF16 KV**：单路 JSON 最高 **307.4 tok/s**（3.68×）、数学 **226.5 tok/s**，64 路并发 **1,550.2 tok/s**（单路 61.0 tok/s） |
| `int4-sglang-ppu-810e-tp4-dfly21` | **4 × PPU-ZW810E（96 GiB）** | INT4 W4A16 + HBM Engram · BF16 KV **546K** · DFly2.1（`draft=8`） | **4 卡半机部署 / 最高单卡性价比**：单路 JSON **289.1 tok/s**、数学 **231.8 tok/s**、64 路 **1,292.0 tok/s**（**323 tok/s/卡**，较 TP8 单卡效率 +67%）；8 卡机可设 `副本数=2` |
| `int4-sglang-ppu-810e-tp8-throughput` | **8 × PPU-ZW810E（96 GiB）** | INT4 W4A16 + HBM Engram · BF16 KV **1.08M** · 无投机 | **超高并发极限吞吐**：32 路 **1,579.5 tok/s**（单路 91.3 tok/s），64 路端到端 **2,004.0 tok/s**（稳态峰值 **2,735 tok/s**），256 路端到端 **2,704.5 tok/s**（稳态解码峰值 **6,074.0 tok/s**，KV 仅占 14%） |
| `w4a8-sglang-hygon-bw-tp8-dfly21` | **8 × 海光 BW（64 GiB）** | W4A8 + CPU FP8 Engram · BF16 KV **651K** · DFly2.1（`draft=6`） | **8 卡海光 BW 极速单路 + 并发破千**：单路代码 **166.4 tok/s**（`draft=8` 数学达 **203.0** / 代码 **177.1**），32 路并发 **1,012.4 tok/s**（单路 76.8），GSM8K-100 **94%** |
| `w4a8-sglang-hygon-bw-tp8-dfly21-fp8kv` | **8 × 海光 BW（64 GiB）** | W4A8 + CPU FP8 Engram · **原生 1M FP8 LUT KV（1.02M）** · DFly2.1 | **8 卡海光 BW 原生百万上下文**：256 项 L1 LUT 加速 FP8 Sparse MLA，原生 1,023,488 tokens HBM KV 池，32 路 **829.5 tok/s**，GSM8K-100 **91%** |
| `w4a8-sglang-hygon-bw-tp4-dfly21` | **4 × 海光 BW（64 GiB）** | W4A8 + CPU FP8 Engram · BF16 KV **459K** · DFly2.1（`draft=6`） | **4 卡部署与单机 8 卡双副本高吞吐**：单实例 32 路 **811.0 tok/s**；8 卡机设 `副本数=2` 实测 64 路 **1,719.6 tok/s**，4K×16 并发预填 **9,108.9 tok/s** |
| `w4a8-sglang-hygon-k100ai-tp4-dfly21` | **4 × 海光 K100_AI（64 GiB）** | W4A8 INT8-MFMA + CPU FP8 Engram · BF16 KV **538K** · DFly2.1（`draft=6`） | **4 卡海光 K100_AI 极速单路与高精度**：单路 JSON **101.8 tok/s**、数学 **99.9 tok/s**（`draft=8` 数学 **110.7** / JSON **107.9**），32 路 **410.0 tok/s**，GSM8K-100 **96%** |
| `w4a8-sglang-hygon-k100ai-tp4-dfly21-fp8kv` | **4 × 海光 K100_AI（64 GiB）** | W4A8 INT8-MFMA + CPU FP8 Engram · **847K FP8 LUT KV** · DFly2.1（`draft=6`） | **4 卡海光 K100_AI 超长上下文**：256 项 L1 LUT 加速 FP8 Online Flash Sparse MLA，KV 池扩容 +57% 至 **846,912 tokens**，GSM8K-100 **94%** |
| `w4a8-sglang-hygon-k100ai-tp4-throughput` | **4 × 海光 K100_AI（64 GiB）** | W4A8 INT8-MFMA + CPU FP8 Engram · BF16 KV **465K** · 无投机（`max_bs=64`） | **4 卡海光 K100_AI 批量高并发吞吐**：64 路并发端到端 **682.2 tok/s**，稳态解码峰值 **834.1 tok/s**（单卡 **208.5 tok/s**），KV 仅占 4% |
| `w4a8-vllm-ascend-910b-tp8-dfly21` | **8 × 昇腾 910B（64 GiB）** | W4A8 + HBM INT8 Engram · BF16 KV **1.47M** · DFly2.1（`K=5`） | **8 卡昇腾 910B 极速单路 + 1.40× 原生 1M KV**：单路 JSON **112.5 tok/s**（3.10×）、数学 **90.8**、GSM8K 峰值 **125.7**（`K=7` 达 **140.9**），GSM8K-12 **12/12**、NIAH 4K–128K **5/5** |
| `w4a8-vllm-ascend-910b-tp4-dfly21` | **4 × 昇腾 910B（64 GiB）** | W4A8 + CPU INT8 Engram · BF16 KV **1.42M** · DFly2.1（`K=5`） | **4 卡昇腾 910B 半机部署 + 1.35× 原生 1M KV**：单路 JSON **91.7**、数学 **76.7**、GSM8K-12 **12/12**、32 路 **289.6 tok/s**；8 卡机可设 `副本数=2` |
| `w4a8-vllm-ascend-910b-tp8-throughput` | **8 × 昇腾 910B（64 GiB）** | W4A8 + HBM INT8 Engram · BF16 KV **1.46M** · 无投机 | **8 卡昇腾 910B 高并发吞吐**：32 路稳态 **481.0 tok/s**，64 路稳态 **684.8 tok/s**，128 路稳态总输出 **1,173.3 tok/s** |

## 模板替你做的事

- **昇腾 910B MSE-W4A8 + Group-16 INT8 Engram + 910B 专属融合 Triton 算子**：昇腾 910B 档位拉取 [`gpuworks/Hy4.1-flash-w4a8-Ascend`](https://www.modelscope.cn/models/gpuworks/Hy4.1-flash-w4a8-Ascend)（156.67 GiB，较原版 BF16 压缩 2.81×），基于 `cann9.3-910b-vllm0.35.0.dev2-r2` 镜像（华为云 SWR / quay.io 双公网源）并自动应用 23 KiB 运行期补丁（`hy41-flash-ascend-910b.tar.gz`）：修复上游 CANN 9.3 带 `swiglu_limit=10.0` 的路由/共享专家正确性缺陷，融合 Clamped SwiGLU+Quant（2.24×–3.84×）、HBM INT8 Engram 查表、零重编译 Engram Hash、iHC 前后融合、MLA Softmax-Sink、分页 KV 读写、UB 安全 int32 稀疏展开、多请求 `TND` 变长 `npu_fusion_attention` 及 DFly 2.1 批量 `lm_head`，4 卡与 8 卡均原生预留 **1.42M–1.47M** 纯 HBM BF16 KV 池。
- **海光 K100_AI（`gfx928`）分组 INT8-MFMA W4A8 MoE + 零工作区在线 Flash Sparse MLA**：针对 `gfx928` 缺少 `gfx936` 专用 DeepGEMM HIP-C/ASM 与 `flash_mla_cuda` 二进制的架构差异，K100_AI 档位复用同一份 150.28 GB W4A8 权重与 `dtk26.04-sglang0.5.23-r5` 镜像，自动应用 `hy41-flash-k100.tar.gz`（116 KiB）：解锁 `gfx928` 132 B/tok 缩放 INT8 Index-K 缓存，以自研分组 INT8-MFMA W4A8 MoE 核（无锁单启动分桶、连续合并访存、寄存器内 INT4 解包直驱硬件 INT8 MFMA）和零工作区在线 Flash Sparse MLA Prefill / Split-K 核（原生支持 BF16 与 256 项 L1 LUT FP8 KV、原生 `attn_sink` 与 `topk_length` 早停）打满 4 卡 PCIe 拓扑算力。
- **海光 BW W4A8 + Per-Row FP8 Engram + 256 项 L1 LUT Split-K Sparse MLA**：海光 BW 档位统一拉取 [`gpuworks/Hy4.1-flash-Channel-INT4-w4a8`](https://modelscope.cn/models/gpuworks/Hy4.1-flash-Channel-INT4-w4a8)（150.28 GB，路由专家 Per-Channel W4A8 INT8、63.5B Engram 离线 Per-Row FP8 E4M3、ViT 与 DFly2.1 保留高精度），复用公网 `dtk26.04-sglang0.5.23-r5` 镜像并自动应用 111 KiB 运行期补丁（HIP-C W4A8 打包核、Split-K Sparse MLA + L1 LUT FP8 反量化、EP 本地专家预过滤、`HY4_ENGRAM_CPU_OFFLOAD=1`、`--scheduler-recv-interval 10` 与 `GLOO_SOCKET_IFNAME=lo`）。

- **零精度损失 SAIL DeepGEMM W4A16 nopad MoE**：将官方 `compressed-tensors` `pack-quantized` INT4 路由专家权重（`group_size=128`）重排为 Marlin 布局，并逐位无损 4× 展开 scale 至 `group_size=32`（最大误差 `0.0000`、余弦相似度 `1.000000`），通过 `SGLANG_SAIL_DEEPGEMM_MOE_TP_FUSED=0` 直走 `m_grouped_gemm_w4a16_nopad`（在 PPU-ZW810E 上较 fused 路径快 1.65×–2.74×）。
- **SM 8.0 原生 FP8/INT4 线性反量化与 INT8 IndexPool**：加载期在 GPU 上通过 256 项 IEEE E4M3FN 查表将块量化 FP8（`128×128`）注意力投影与紧凑型 DFly2.1 `logit_correction` 线性层无损转为 BF16，直走 `acblas` BF16 Tensor Core；将 `FlashIndexPool` 中 SM 8.9 专属的 `float8e4nv` 替换为对称 INT8（`[-127, 127]` + FP32 scale），并开启短上下文 prefill 窗口直通（`GPUWORKS_HY4_DENSE_INDEX_SKIP=1`）。
- **HBM 常驻 Engram + SM 8.0 单趟融合 iHC**：按 TP 分片将四层 Engram 常驻 HBM3（8 卡总权重 `29.5 GiB/卡`，4 卡 `~54 GiB/卡`），避免 Host 锁页长耗时与 PCIe 延迟，同时 8 卡仍保留 `1.07M–1.08M` 原生 BF16 KV 池（4 卡 `546K`）；在 SM 8.0 上解锁单趟融合 `hy4_ihc_single_pass`（较非融合快 1.36×–2.21×）。
- **消除每步 Gloo 广播抖动与大块预填优化**：组合 `--scheduler-recv-interval 10`、`GLOO_SOCKET_IFNAME=lo` 与 `--chunked-prefill-size 16384`，消除多卡步间同步抖动（C=4–32 并发吞吐提升 +17%–41%，64K 冷预填提速 +35.7%）。

## 实测：平头哥 PPU-ZW810E（2026-12-24）

单 ICN 域 **平头哥 PPU-ZW810E**（SM 8.0，每卡 96 GiB HBM3，实测拷贝带宽 2.06 TB/s，PPU SDK 2.2.2，SGLang 1.0.0 + `hy41-flash-ppu-810e.tar.gz`，确定性采样 `temperature=0.0`）。

**解码吞吐与原生 HBM KV 池（tok/s）**

| 负载 / 指标 | 8 卡 DFly2.1（1M 原生 BF16 KV） | 4 卡 DFly2.1（546K 原生 BF16 KV） | 8 卡超高并发（无投机，1M KV） |
| --- | ---: | ---: | ---: |
| 单卡权重显存 | **29.5 GiB** | **~54 GiB** | **29.5 GiB** |
| 原生 BF16 KV 池 | **1,073,536（>1M）** | **546,048** | **1,080,576（>1M）** |
| 单路 JSON（`no_think`, 512t） | **307.4** | **289.1** | 83.2 |
| 单路数学（`think`, 512t） | **226.5** | **231.8** | 83.6 |
| 单路代码（`no_think`, 512t） | **192.1** | 132.7 | 83.6 |
| 单路对话（`no_think`, 512t） | **150.2** | 139.5 | 84.4 |
| 8 路并发总输出（256t/路） | **539.8**（单路 `102.4`） | **490.5**（单路 `78.8`） | 489.7 |
| 16 路并发总输出（256t/路） | **791.8**（单路 `83.1`） | **768.2**（单路 `67.0`） | 534.8 |
| 32 路并发总输出（256t/路） | **1,134.6**（单路 `70.0`） | **959.8**（单路 `46.8`） | **1,579.5**（单路 `91.3`） |
| 64 路并发总输出（256t/路） | **1,550.2**（峰值 **1,707**） | **1,292.0**（峰值 **1,445**） | **2,004.0**（峰值 **2,735**） |
| 256 路并发总输出（512t/路） | — | — | **2,704.5**（稳态解码峰值 **6,074.0**） |

**零缓存冷预填与热前缀命中（`chunked_prefill_size=16384`）**

| 负载 | 8 卡 DFly2.1 | 4 卡 DFly2.1 |
| --- | ---: | ---: |
| 单路冷预填 4K / 16K / 32K / 64K | **5,953 / 5,881 / 5,274 / 4,293 tok/s** | **5,623 / 5,689 / 5,082 / 4,198 tok/s** |
| Radix 热前缀命中（136K 输入，4 卡） | — | **1.29 s（105,127 tok/s）** |

**准确性与多模态验证（全量通过）**

- **深度思考分离与 `no_think`**：三档全通过。
- **工具调用（`hunyuan` 解析器）**：三档全通过。
- **多模态视觉理解（ViT + MRoPE）**：三档全通过。
- **大海捞针（NIAH 4K / 16K / 32K / 64K / 128K）**：100% 精准召回（4 卡实测 136,066 tokens 精准命中）。
- **GSM8K-12（`no_think`, `temp=0`）**：**12 / 12（100.0%）**。

## 部署提示

- 单副本所用加速卡须位于同一 ICN 互联域内（16 卡双路 PPU-ZW810E 服务器勿跨 Socket 组 TP8/TP4）。
- 模板已自动挂载 `/root/.cache/sglang` 与 `/root/.cache/ppu_rtccache` 持久化缓存目录：首次全新启动需一次性 JIT 编译 `flashinfer/topk` 与 SAIL DeepGEMM W4A16 核（约 6–8 分钟），后续重启直接命中缓存约 75–90 秒就绪。
- 8 卡机若同时兼顾 DFly2.1 低延迟与高并发，可选择部署 2 套 4 卡 `int4-sglang-ppu-810e-tp4-dfly21`（双副本合计约 2,584 tok/s），或在 8 卡 `int4-sglang-ppu-810e-tp8-dfly21` 中将 `--speculative-num-draft-tokens` 调为 `6`（实测代码单路 206.8 tok/s，64 路稳态峰值 2,172 tok/s）。


## 实测：海光 BW1000（2026-12-24）

单机 **8 × 海光 BW1000**（`gfx936`，每卡 64 GiB HBM2e，28 条全互联 HSW，DTK 26.04.1，SGLang 0.5.23 `dtk26.04-sglang0.5.23-r5` + `hy41-flash-bw1000.tar.gz`，权重 `gpuworks/Hy4.1-flash-Channel-INT4-w4a8`，确定性采样 `temperature=0.0`）。

| 负载 / 指标 | 8 卡 BF16 KV + DFly2.1 | 8 卡原生 1M FP8 LUT KV | 4 卡单实例（`TP4+EP4`） | 8 卡无投机基线 |
| --- | ---: | ---: | ---: | ---: |
| 单卡权重显存 | **14.33 GiB** | **14.33 GiB** | **24.53 GiB** | 14.05 GiB |
| 原生 HBM KV 池 | **651,200** | **1,023,488（~1M）** | **459,584** | 611,392 |
| 单路代码（`no_think`, 512t） | **166.4**（`draft=8` 达 **177.1**） | **146.6** | **146.6** | 55.7 |
| 单路数学（`think`, 512t） | **152.2**（`draft=8` 达 **203.0**） | **120.6** | **130.7** | 55.5 |
| 单路 JSON（`no_think`, 512t） | **145.0**（`draft=8` 达 **163.9**） | **130.6** | **131.4** | 55.5 |
| 16 路并发总输出（256t/路） | **727.6**（单路 93.8） | **636.0** | **672.6** | 592.5 |
| 32 路并发总输出（256t/路） | **1,012.4**（单路 76.8） | **829.5** | **811.0** | 1,032.5 |
| 8K×8 并发冷预填 | **5,492.4 tok/s** | **5,497.1 tok/s** | **4,719.3 tok/s** | — |
| 64K Radix 热前缀命中 | **95,270 tok/s**（`draft=8` 达 **106,177**） | **102,567 tok/s** | **106,267 tok/s** | — |
| GSM8K-100（`no_think`） | **94 / 100（94.0%）** | **91 / 100（91.0%）** | — | — |
| 思考 / 工具 / 代码 / 视觉 / NIAH 4K–64K | **全通过（2/2·3/3·3/3·4/4·5/5）** | **全通过（2/2·3/3·3/3·4/4·5/5）** | **全通过（2/2·3/3·3/3·4/4·5/5）** | — |

- 单机 8 卡海光 BW1000 部署 2 套 4 卡 `w4a8-sglang-hygon-bw-tp4-dfly21`（`副本数=2`）实测：C=16 **852.2 tok/s**（单路 76.3）、C=32 **1,298.8 tok/s**（单路 64.2）、C=64 **1,719.6 tok/s**（单卡 215 tok/s），16 路 4K 并发冷预填 **9,108.9 tok/s**。
- 海光 BW 8 卡档位默认使用 `--speculative-num-draft-tokens 6` 兼顾高并发与单路延迟；如追求极限单路数学/代码响应，可在参数中改为 `8`（实测单路数学 **203.0 tok/s**、代码 **177.1 tok/s**、JSON **163.9 tok/s**）。

## 实测：海光 K100_AI（2026-12-25）

单机 **4 × 海光 K100_AI**（`gfx928`，每卡 64 GiB HBM2e，实测 HBM 拷贝带宽 832.2 GB/s，PCIe 拓扑，DTK 26.04.1，SGLang 0.5.23 `dtk26.04-sglang0.5.23-r5` + `hy41-flash-k100.tar.gz`，权重 `gpuworks/Hy4.1-flash-Channel-INT4-w4a8`，确定性采样 `temperature=0.0`）。

| 负载 / 指标 | 4 卡 BF16 KV + DFly2.1 | 4 卡 847K FP8 LUT KV | 4 卡高并发吞吐（无投机） |
| --- | ---: | ---: | ---: |
| 单卡权重显存 | **24.45 GiB** | **24.45 GiB** | **24.16 GiB** |
| 原生 HBM KV 池 | **538,944** | **846,912（+57.1%）** | **464,896** |
| 单路 JSON（`no_think`, 512t） | **101.8**（`draft=8` 达 **107.9**） | **90.5** | 31.4 |
| 单路数学（`think`, 512t） | **99.9**（`draft=8` 达 **110.7**） | **89.4** | 31.5 |
| 单路代码（`no_think`, 512t） | **69.5** | **66.0** | 31.4 |
| 16 路并发总输出（256t/路） | **371.8**（单路 40.7） | **294.6**（单路 30.4） | 236.7 |
| 32 路并发总输出（256t/路） | **410.0**（稳态峰值 **437.8**） | **337.6** | **423.2**（稳态峰值 **523.1**） |
| 64 路并发总输出（256t/路） | — | — | **682.2**（稳态峰值 **834.1**，单卡 **208.5**） |
| 16K 单路冷预填 / 8K×8 并发冷预填 | **1,768.9 / 1,831.2 tok/s** | **1,874.0 / 1,968.9 tok/s** | — |
| 64K Radix 热前缀命中 | **59,666.1 tok/s**（1.01 s） | **60,036.7 tok/s**（1.00 s） | — |
| GSM8K-100（`no_think`） | **96 / 100（96.0%）** | **94 / 100（94.0%）** | — |
| 思考 / 工具 / 代码 / 视觉 / NIAH 4K–64K | **全通过（2/2·3/3·3/3·4/4·5/5）** | **全通过（2/2·3/3·3/3·4/4·5/5）** | — |

- 在 4 × K100_AI 上，DFly2.1 投机解码将单路速度由无投机基线 `31.4 tok/s` 最高拉升至 `110.7 tok/s`（`draft=8`，**3.53×**），默认档位采用 `draft=6` 以兼顾单路百 tok/s 体验与 32 路高并发；若场景以 32–64 路批量吞吐为主，建议选用 `w4a8-sglang-hygon-k100ai-tp4-throughput`（64 路稳态解码峰值 **834.1 tok/s**）。

## 实测：华为昇腾 910B2（2026-12-25）

单机 **昇腾 Ascend 910B2**（每卡 64 GiB HBM2e，HCCS 全互联，aarch64，CANN 9.3.0，vLLM-Ascend `cann9.3-910b-vllm0.35.0.dev2-r2` + `hy41-flash-ascend-910b.tar.gz`，权重 `gpuworks/Hy4.1-flash-w4a8-Ascend`，确定性采样 `temperature=0.0`）。

| 负载 / 指标 | 8 卡 DFly2.1（`K=5`，HBM Engram） | 4 卡 DFly2.1（`K=5`，CPU Engram） | 8 卡高并发（无投机，HBM Engram） |
| --- | ---: | ---: | ---: |
| 单卡权重显存 | **22.62 GiB** | **23.56 GiB** | **21.70 GiB** |
| 原生 BF16 KV 池 | **1,469,779（1.40× 1M）** | **1,415,679（1.35× 1M）** | **1,461,982（1.39× 1M）** |
| 单路 JSON（`no_think`, 512t） | **112.5**（3.10×，`acc=4.73`） | **91.7**（`acc=4.74`） | 36.3 |
| 单路数学（`think`, 512t） | **90.8**（`acc=3.79`） | **76.7**（`acc=3.72`） | 36.5 |
| 单路代码（`no_think`, 512t） | **85.3**（`acc=3.56`） | **65.3**（`acc=3.54`） | 36.6 |
| 单路对话（`no_think`, 512t） | **54.0**（`acc=2.24`） | **50.4**（`acc=2.37`） | 36.6 |
| GSM8K 单题峰值 | **125.7**（`K=7` 达 **140.9**） | **110.6** | — |
| 4 路 / 8 路并发稳态（256t/路） | **145.2 / 209.3 tok/s** | **119.3 / 177.7 tok/s** | — |
| 16 路 / 32 路并发稳态（256t/路） | **281.0 / 345.1 tok/s** | **225.0 / 289.6 tok/s** | **326.3 / 481.0 tok/s** |
| 64 路 / 128 路并发稳态（256t/路） | — | — | **684.8 / 1,173.3 tok/s** |
| 128K 热前缀缓存命中 | **1.49 s（80,132 tok/s）** | — | — |
| GSM8K-12（`no_think`, `temp=0`） | **12 / 12（100.0%）** | **12 / 12（100.0%）** | — |
| NIAH 4K–128K 与思考 / 工具 / 视觉 | **5/5 NIAH · 3/3 全通过** | — | — |

- 8 卡 DFly2.1 档位默认 `num_speculative_tokens=5` 兼顾数学/代码、多并发与图显存（3.07 GiB）；追求极限 JSON/数学单路峰值时可改为 `7`（实测 JSON **117.0 tok/s**、GSM8K 单题峰值 **140.9 tok/s**，GSM8K-12 保持 **12/12**）。
- 8 卡昇腾 910B 若希望在开启 DFly2.1 的同时提升并发吞吐，可部署 2 套 4 卡 `w4a8-vllm-ascend-910b-tp4-dfly21`（双副本合计约 **579 tok/s** 稳态 + 2 × 1.41M 原生 BF16 KV 池）。
