# Hy4.1-Flash

腾讯开源的 220B LatentMoE 混合架构多模态模型（含 63.5B 四层 Engram 记忆表、0.43B ViT 视觉编码器与内置 0.85B DFly2.1 投机草稿头，新增 `logit_correction`、`confidence_head` 与独立 `lm_head`）：支持原生 1M 上下文、文本与图像理解、可开关深度思考与工具调用。

平头哥 PPU-ZW810E 全部档位直接消费官方 [`Tencent-Hunyuan/Hy4.1-flash-INT4`](https://modelscope.cn/models/Tencent-Hunyuan/Hy4.1-flash-INT4) 权重（132 个分片，200.60 GiB，无需离线重转量化），复用公网基础镜像 `lmsysorg/sglang-ppu:glm-5.4`（华为云 SWR 加速源 `gpuworks/gpuworks-runner:hggc13.3-sglang1.0.0-r1`），启动前自动应用随模板下发的 113 KiB 确定性运行期补丁包。

## 档位

| 档位 | 硬件 | 精度与原生 HBM KV 池 | 适合 |
| --- | --- | --- | --- |
| `int4-sglang-ppu-810e-tp8-dfly21` | **8 × PPU-ZW810E（96 GiB）** | INT4 W4A16 + HBM Engram · BF16 KV **1.07M** · DFly2.1（`draft=8`） | **8 卡极速单路 + 原生满血 1M BF16 KV**：单路 JSON 最高 **307.4 tok/s**（3.68×）、数学 **226.5 tok/s**，64 路并发 **1,550.2 tok/s**（单路 61.0 tok/s） |
| `int4-sglang-ppu-810e-tp4-dfly21` | **4 × PPU-ZW810E（96 GiB）** | INT4 W4A16 + HBM Engram · BF16 KV **546K** · DFly2.1（`draft=8`） | **4 卡半机部署 / 最高单卡性价比**：单路 JSON **289.1 tok/s**、数学 **231.8 tok/s**、64 路 **1,292.0 tok/s**（**323 tok/s/卡**，较 TP8 单卡效率 +67%）；8 卡机可设 `副本数=2` |
| `int4-sglang-ppu-810e-tp8-throughput` | **8 × PPU-ZW810E（96 GiB）** | INT4 W4A16 + HBM Engram · BF16 KV **1.08M** · 无投机 | **超高并发极限吞吐**：32 路 **1,579.5 tok/s**（单路 91.3 tok/s），64 路端到端 **2,004.0 tok/s**（稳态峰值 **2,735 tok/s**），256 路端到端 **2,704.5 tok/s**（稳态解码峰值 **6,074.0 tok/s**，KV 仅占 14%） |

## 模板替你做的事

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
