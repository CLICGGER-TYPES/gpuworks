# GLM-5.4

智谱 2026-12-23 发布的 754B MoE 模型：1M 上下文，文本与图像输入，稀疏注意力（top-2048 索引器）加 MLA，自带一层 MTP 草稿头。思考不能关闭，用 `reasoning_effort` 选 `low` / `high` / `max`。

权重用 [hf-dwarez/GLM-5.4-FP8](https://huggingface.co/hf-dwarez/GLM-5.4-FP8)（block-128 FP8，282 个分片，757 GB），ModelScope 上用智谱发布的 [ZhipuAI/GLM-5.4-FP8](https://modelscope.cn/models/ZhipuAI/GLM-5.4-FP8)（同样的权重，142 个分片）；超长上下文档改用 [RadixArk/GLM-5.4-MXFP4-FP8](https://huggingface.co/RadixArk/GLM-5.4-MXFP4-FP8)（专家 MXFP4，注意力 FP8，413 GB）。引擎是 SGLang 的 GLM-5.4 首发镜像，按 digest 固定。

## 档位

| 档位 | 硬件 | 适合 |
| --- | --- | --- |
| `fp8-sglang-nvidia-h200-tp8-dflash2` | 8 × H200 / H20（141 GB） | **低延迟，默认选它**：TP8 + [DFlash2](https://huggingface.co/Inferact/GLM-5.4-DFlash2) 草稿（每轮 8 token），真实对话与代码最快，最多 48 并发 |
| `fp8-sglang-nvidia-h200-tp8-dflash2-c96` | 同上 | **多并发**：与上一档相同，同时处理的请求从 48 提到 96，再多的排队；48 路以内整机输出低 2%–9%；KV 池约 42 万 token |
| `fp8-sglang-nvidia-h200-tp8-cp8-dflash2` | 同上 | **长输入**（长文档、RAG、智能体）：预填充时 8 张卡分担输入的 token，首字快 1.8–2.5 倍；短对话比默认档慢 5%–10%；KV 池约 29 万 token |
| `mxfp4-sglang-nvidia-h200-tp8-cp8-dflash2` | 同上 | **超长上下文**：长输入档换成 4-bit 专家权重，KV 池约 90 万 token；放不下的旧 KV 转存到内存，再次提问同一批文档很快。预填充比长输入档慢约 40%；最多 96 并发 |
| `fp8-sglang-nvidia-h200-tp8-mtp` | 同上 | 低延迟，用模型自带的 MTP（3 步），不需要草稿权重；内容难以预测时比 DFlash2 稳 |
| `fp8-sglang-nvidia-h200-dp8-ep8` | 同上 | 高吞吐：DP8 + EP8 + DeepEP，MTP 5 步，最多 160 并发不排队，近百路长输入时总吞吐最高；每卡各存一份 KV，单个请求最长约 11.4 万 token |

DFlash2 与 MTP 档的 KV 池约 50 万 token，多并发档约 42 万，长输入档约 29 万，超长上下文档约 90 万，单个请求的上限是它，不是 1M。

## 模板替你做的事

- **打开 Hopper 上的小批量内核**。SGLang 把一个为小批量解码写的 FP8 投影核限定在 Blackwell 上，它用到的指令 H200 都有；稀疏解码注意力的切分也没有按 8 卡的头数设置。启动脚本改这两处，MTP 单路长输出从 189 提到 207 tok/s，短问答从 220 提到 240 tok/s（同一组提示）。源码对不上时脚本直接报错退出，不会带着半套补丁运行。
- **让 DFlash2 能在 8 卡上运行**。草稿有 12 个 KV 头，8 卡分不均，SGLang 会拒绝启动。脚本把每个头存两份变成 24 个，计算结果不变；同时补上 SGLang 没有传给草稿的最后一层特征。
- **让长输入档的预填充与解码各用合适的切法**。预填充按 token 分给 8 张卡，解码仍按注意力头分。SGLang 支持这种组合，但没有为 GLM-5.4 打开；启动脚本补上，并让切分后的权重继续使用小批量内核。代价是每张卡存一份完整的注意力权重，KV 池因此变小。
- **让 4-bit 权重能在 H200 上加载**。SGLang 只在 PPU 上读取这份权重的逐层精度清单；启动脚本让 CUDA 也读取，并在解码时正确切分 FP8 注意力权重。专家用 Marlin 内核：FlashInfer 为 H200 写的 MXFP4 内核会让这个模型的长回答陷入重复。
- **预填充块限制在 8192**。更大的块会超出已捕获的计算图；DFlash2 档位用 32768 时，16 路 1K 输入同时到达就会显存不足，引擎退出；长输入档用 32768 时，一条 32K 输入就会退出。

## 实测：8 × H200（2026-12-23）

8 × H200 SXM（NVLink 全互联，2 × Xeon Platinum 8568Y+，3 TB 内存），在机器上直接运行与模板相同的参数。真实文本是中英文对话、代码与推理混合，自然结束；单用户速度不含首 token。

**真实文本，总输出（tok/s）**

| 档位 | 1 路 | 4 路 | 16 路 | 32 路 | 48 路 | 96 路 | 160 路 |
| --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| DFlash2 | **255**（302/用户） | **492** | **831** | **1,141** | **1,359** | — | — |
| MTP | 213（235/用户） | 415 | 723 | 1,076 | 1,207 | — | — |
| DP8 高吞吐 | — | — | — | 710 | — | 1,531 | **1,972** |

**单用户速度（tok/s）**

| 负载 | DFlash2 | MTP |
| --- | ---: | ---: |
| 短问答 | **314** | 240 |
| 长输出 1,200 token，温度 0 | 205 | 207 |
| 长输出 1,200 token，温度 1 | 194 | 190 |
| 随机 token，1K 输入 / 256 输出 | 149 | **168** |

**随机 token 1K 输入 / 256 输出，总输出（tok/s）**

| 档位 | 16 路 | 32 路 | 48 路 | 96 路 | 160 路 |
| --- | ---: | ---: | ---: | ---: | ---: |
| DFlash2 | 516 | 646 | 705 | — | — |
| MTP | 590 | 752 | **818** | — | — |
| DP8 高吞吐 | — | 583 | — | 931 | **1,148** |

**与 SGLang cookbook 的低延迟配方对比（2026-12-24）**

同一台机器、同样的权重和请求。cookbook 的参数原样运行时，一条 32K 输入就会显存不足退出，下表把它的预填充块也改成 8192。随机 token 用 SGLang 自带的压测工具，真实文本每路 12 个请求。

| 负载 | cookbook 低延迟配方 | DFlash2 | 长输入 |
| --- | ---: | ---: | ---: |
| 首 token，4K 输入 | 0.49 s | 0.49 s | **0.27 s** |
| 首 token，32K 输入 | 3.92 s | 3.86 s | **1.75 s** |
| 首 token，128K 输入 | 17.6 s | 17.4 s | **7.0 s** |
| 预填充吞吐，8K × 16 路 | 9,052 tok/s | 9,118 tok/s | **20,233 tok/s** |
| 输出，8K 输入 / 512 输出，32 路 | 415 tok/s | 420 tok/s | **694 tok/s** |
| 输出，1K 输入 / 256 输出，48 路 | 893 tok/s | 935 tok/s | **1,310 tok/s** |
| 输出，真实文本，1 路 | 185 tok/s | **269 tok/s** | 247 tok/s |
| 输出，真实文本，16 路 | 842 tok/s | **1,025 tok/s** | 926 tok/s |
| 输出，真实文本，48 路 | 1,352 tok/s | **1,597 tok/s** | 1,510 tok/s |

48 路真实文本的首 token：cookbook 配方 0.25 s，DFlash2 0.43 s，长输入 0.51 s。

**超长上下文与长输入对比（2026-12-24）**

| 负载 | 长输入（FP8） | 超长上下文（MXFP4） |
| --- | ---: | ---: |
| KV 池 | 约 29 万 token | **约 90 万 token** |
| 首 token，32K / 128K 输入 | **1.75 / 7.0 s** | 2.82 / 11.2 s |
| 预填充吞吐，8K × 16 路 | **20,233 tok/s** | 12,255 tok/s |
| 输出，8K 输入 / 512 输出，32 路 | **694 tok/s** | 532 tok/s |
| 输出，真实文本，48 路 | **1,510 tok/s** | 1,245 tok/s |

KV offload：9 份 12 万 token 的文档，总量超过显存里的 KV 池，每份各问两次。第二次提问的首 token 是 1.0 s；不开 offload 时是 9.6 s，和第一次一样。内存里最多存显存 KV 池的 2 倍，约 180 万 token，合计约 820 GB 内存，且不超过空闲内存的 80%。单个请求仍要全部放进显存的 KV 池：87.5 万 token 的单个请求回答正确，首 token 84 s，再问一次 2.6 s。

**与 SGLang cookbook 的高吞吐配方对比（2026-12-24）**

| 负载 | cookbook 高吞吐配方 | 多并发 | DP8 高吞吐 |
| --- | ---: | ---: | ---: |
| 输出，真实文本，96 路 | 1,581 tok/s | **2,132 tok/s** | 1,553 tok/s |
| 输出，真实文本，160 路 | 1,831 tok/s | **2,355 tok/s** | 1,848 tok/s |
| 首 token，真实文本，96 / 160 路 | 0.51 / **0.78 s** | **0.45** / 7.3 s | 0.52 / 1.1 s |
| 输出，1K 输入 / 256 输出，160 路 | **1,606 tok/s** | 1,228 tok/s | — |
| 输出，8K 输入 / 512 输出，96 路 | **669 tok/s** | 437 tok/s | — |

多并发档在 160 路时有 64 个请求排队，所以首 token 慢。DP8 档与 cookbook 配方参数相同，速度也相当；输入长、并发又高时选它。

以上两组对比的压测工具和请求数与前面的实测表不同，数字不要跨表比较。

- 投机解码的收益取决于文本。DFlash2 在短问答里领先 31%，混合文本领先 6%–20%，长输出与 MTP 持平，随机 token 上慢约 11%–14%。温度 1 的长输出在同一配置两次运行之间会差约 4%。
- 首 token（DFlash2 与 MTP 档，单路，随机输入）：1K 0.15 s、4K 0.48 s、32K 4.0 s、128K 17.5 s。
- 48 路同时发 8K 输入：DFlash2、MTP 与 DP8 三个档位全部成功，总吞吐 8,400–12,600 tok/s。
- 准确性：GSM8K 前 300 题，DFlash2 295 对，MTP 296 对，长输入 296 对，超长上下文 296 对。对话、思考、工具调用均正常。
- 图像输入：识别图中数字、彩色图形、图表读数和界面截图全部答对。例外是整张只有一种颜色、没有任何内容的图片，模型经常说错颜色。确实需要处理这类图片时，在部署参数里加 `--disable-custom-all-reduce`，实测全部答对，代价是单路长输出从 205 降到 160 tok/s，48 路真实文本从 1,359 降到 1,317 tok/s。

## 部署

- 首次启动要编译内核，设了 90 分钟超时；编译结果保存在节点的 `jit-cache` 目录，直接运行时，之后每次启动约 4–6 分钟（权重在本地 NVMe 上）。
- 上表是直接运行引擎的结果。没有 Docker、由平台用用户态容器运行的节点（多数云上容器实例）也能部署，但更慢：首次启动约 20–25 分钟，单路长输出约 155 tok/s，与关闭 SGLang 自定义 all-reduce 时的速度相当。
- 权重 757 GB，DFlash2 草稿另 3.8 GB，MXFP4 权重 413 GB，Hugging Face 和 ModelScope 上都有。

## 平头哥 PPU-ZW810E 档位与实测（2026-12-24）

三个 W4A8 档位默认直接复用 ModelScope 开源共享的 **365 GiB** 每通道 INT4/INT8 权重 [`gpuworks/GLM-5.4-Channel-INT4-w4a8`](https://modelscope.cn/models/gpuworks/GLM-5.4-Channel-INT4-w4a8)（较 726.69 GiB 原生 MXFP8 磁盘与下载体积减少 49.8%，并与海光 BW1000 档位共享同一版本缓存）；全 8-bit 档位 `int8-sglang-ppu-810e-tp16-dflash2` 加载官方原生 MXFP8 权重（`ZhipuAI/GLM-5.4` / `zai-org/GLM-5.4`，726.69 GiB）。内置 `glm54-ppu-sm80.tar.gz` 运行时适配包同时兼容两种权重格式：在单线程与多线程 safetensors 加载路径上均按 EP Rank 预过滤非本卡路由专家，对 `compressed-tensors` INT4 路由专家通过单条 `uint8 ^ 0x88` 零精度损失位级映射直入 PPU DeepGEMM（或对 MXFP8 在 GPU 上实时流式转换），将 Dense/Attention/DSA/共享专家转为 BF16 运行于 `acblas` Tensor Core，并内置 `Inferact/GLM-5.4-DFlash2` 完整兼容支持（Speculators 配置规范化、12→48 数学等价 GQA 扩展、LoopLM 末层 106 特征采集）。

| 档位 | 硬件 | 精度与投机 | KV 池 | 适合 |
| --- | --- | --- | ---: | --- |
| `w4a8-sglang-ppu-810e-tp8-dflash2` | **8 × PPU-ZW810E（96 GB）** | 365 GiB W4A8 + BF16 Dense + DFlash2 | 250K | **8 卡单机低延迟极速单路**（单 Socket ICN + CustomAllreduce） |
| `w4a8-sglang-ppu-810e-tp16-dflash2` | **16 × PPU-ZW810E（96 GB）** | 365 GiB W4A8 + BF16 Dense + DFlash2 | 506K | **16 卡极速单路 + 256K–500K 长上下文** |
| `int8-sglang-ppu-810e-tp16-dflash2` | **16 × PPU-ZW810E（96 GB）** | 727 GiB MXFP8 → 实时 INT8 MegaMoE + DFlash2 | 200K | **全 8-bit 精度 + 极速单路** |
| `w4a8-sglang-ppu-810e-dep16` | **16 × PPU-ZW810E（96 GB）** | 365 GiB W4A8 + BF16 Dense + 内置 MTP（3 步） | ~4.2M | **高并发大吞吐服务（最高 224 并发）与多路并发冷 Prefill** |

- **365 GiB 共享权重 `gpuworks/GLM-5.4-Channel-INT4-w4a8` 真机实测（8 × PPU-ZW810E，`tp8-dflash2`，`temperature=0`，默认深度思考模式）**：单卡权重 `55.40 + 0.75 GB`（NFS 加载 `245–274 s`），BF16 KV 池 **250,240 tokens**，数学深度推理 **122.1 tok/s**（C++ 代码 `63.6 tok/s`、Python 异步调度 `60.2 tok/s`、中文技术长文 `50.6 tok/s`，4 场景思考均值 **74.14 tok/s**，`spec_accept_length=5.175`），20 题数学评测 **20/20（100%）**，并行工具调用 **2/2 通过**，多模态视觉识别通过，32K 冷预填充 **2,069.9 tok/s**（缓存命中 TTFT 从 `13.85 s` 降至 `0.58 s`，**23.7×** 提速）。

**PPU-ZW810E 四档位全量矩阵实测**（镜像 `swr.cn-southwest-2.myhuaweicloud.com/gpuworks/gpuworks-runner:hggc13.3-sglang1.0.0-r1`，`temperature=0`，本地 NVMe MXFP8 基线）：

| 档位 | 卡数 | 单卡权重 | 加载耗时 | 单路均值（4 场景 1024 tok） | 代码单路 / 峰值 | 并发总吞吐 | 数学评测（30 题） |
| --- | ---: | ---: | ---: | ---: | ---: | --- | ---: |
| `tp8-dflash2` | 8 | 55.43 + 0.75 GB | 126.1 s | **100.13 tok/s** | 129.03 / 152.93 tok/s | C=8: **334.18 tok/s**（峰值 403.6） | 29/30（96.67%） |
| `tp16-dflash2` | 16 | 32.11 + 0.73 GB | **105.7 s** | **97.90 tok/s** | **130.92 / 162.74 tok/s** | C=8: 293.89 tok/s（峰值 361.7） | **30/30（100.00%）** |
| `int8-tp16-dflash2` | 16 | 52.82 + 0.73 GB | 123.6 s | 84.50 tok/s | 117.93 / 133.77 tok/s | C=16: 228.43 tok/s（峰值 411.2） | 29/30（96.67%） |
| `dep16` | 16 | 58.72 GB | 108.5 s | — | — | **C=160: 1,673.4 tok/s**；**C=224: 2,162.1 tok/s**（12.3/用户，TTFT 1.97 s） | — |

- **投机解码对比（16 卡 W4A8 + DeepEP 同底座）**：无投机 `24.30 tok/s` → 内置 MTP EAGLE `45.48 tok/s`（`accept_len 1.88–2.40`，`1.87×`）→ **DFlash2 `97.90 tok/s`**（`accept_len 3.65–7.30`，`4.03×`）。
- **高并发与多路并发冷 Prefill（`dep16` + MTP 3 步，`gpuworks-agent bench` 同 H200 口径）**：
  - 真实文本并发（每路最多 512 tok，0 错误）：C=32 `626.2`（21.7/u）→ C=64 `969.6`（16.8/u）→ C=96 `1,169.0`（15.4/u）→ C=128 `1,447.5`（14.0/u）→ C=160 `1,673.4`（12.7/u）→ **C=224 `2,162.1 tok/s`**（12.3/u，总吞吐 `2,412.8 tok/s`）。
  - 随机 `1K/256` 并发：C=64 `2,187` → C=96 `3,006` → C=128 `3,464` → **C=160 总吞吐 `3,675 tok/s`**（输出 `705.3 tok/s`，240/240 全过）。
  - 多路并发冷 Prefill（随机不可缓存 8K 输入）：`8192/16` 在 C=16 达 `6,258 tok/s`、**C=32 达 `7,478 tok/s`**、C=48 稳在 `7,432 tok/s`；同 H200 `8192/128` 混合冲击 C=48（96/96 全过）总吞吐 **`5,012 tok/s`**（TTFT P50 `17.07 s`）。
  - 8 卡 `tp8-dflash2` 单路 128K 冷 Prefill 达 **`2,718 tok/s`**（4K 首字 `2.13 s`，32K 首字 `16.28 s`），并发 `8192/16` 饱和在 `2,088 tok/s`。
- **长上下文检索（NIAH）与 Radix Prefix Cache**：8 卡 32K/64K/128K 全通过（缓存命中提速 `11.9×–26.0×`）；16 卡 32K–256K（209.5K tokens）全通过，256K 缓存命中 TTFT 从 `132.2s` 降至 `2.87s`（`46.0×`）。
- **首次启动提示**：首次在无缓存容器内编译 DeepGEMM / FlashInfer JIT 需约 18–22 分钟，编译结果保存在节点 `jit-cache` / `ppu-rtccache` 目录中，后续重启约 4.5–5.5 分钟即可就绪。

## 海光 BW1000 档位与实测（2026-12-24）

以下 2 个档位面向单机 **8 × 海光 BW1000（`gfx936`，每卡 64 GiB HBM2e，全互联 HSW）**，使用开源发布在 ModelScope 的每通道对称 INT4/INT8 权重 [`gpuworks/GLM-5.4-Channel-INT4-w4a8`](https://modelscope.cn/models/gpuworks/GLM-5.4-Channel-INT4-w4a8)（365 GiB，TP8+EP8 单卡权重占 48.61 GB）与基础镜像 `gpuworks/gpuworks-runner:dtk26.04-sglang0.5.23-r5`（支持 Docker Hub、quay.io 与华为 SWR 公网匿名拉取）。内置 `glm54-bw1000.tar.gz` 运行时补丁在启动前自动注入 GLM-5.4 LoopLM 适配、MRoPE 3D MLA 原地算子、Split-K 稀疏 MLA Decode、小 M INT8 融合反量化 GEMM、BW1000 预调优 HIPC W4A8 MoE 与融合路由调度内核，并在 DFlash2 档位自动将 `Inferact/GLM-5.4-DFlash2` 无损扩展为 24 个 KV 头以整除 TP=8。

| 档位 | 硬件 | 投机方式 | 默认 KV 池 | 适合 |
| --- | --- | --- | ---: | --- |
| `w4a8-sglang-hygon-bw-tp8-dflash2` | **8 × BW1000（64 GiB）** | DFlash2 双向块扩散（block=8） | **50,112** | **低延迟极速单路与 C=1–8 交互场景**，单路峰值 82.5 tok/s |
| `w4a8-sglang-hygon-bw-tp8-mtp` | **8 × BW1000（64 GiB）** | 内置原生 MTP `NEXTN`（3 步，draft=4） | **52,288** | **高并发大吞吐（C=16–32）与零外挂草稿权重**，C=32 达 733.1 tok/s |

**海光 BW1000 真实权重实测**（8 × BW1000 64 GiB，驱动 `6.3.31-V1.5.3.beta`，DTK 26.04.1，`temperature=0`）：

| 档位 | 单路 GSM8K 均值 / 峰值 | 单路数学 / 代码 512t | C=4 | C=8 | C=16 | C=32 |
| --- | ---: | ---: | ---: | ---: | ---: | ---: |
| `w4a8-sglang-hygon-bw-tp8-dflash2` | **70.7 / 82.5 tok/s** | **67.4 / 63.3 tok/s** | **172.4**（43.1/路） | **290.2**（36.3/路） | 429.8（26.9/路） | 631.0（19.7/路） |
| `w4a8-sglang-hygon-bw-tp8-mtp` | 60.4 / 67.6 tok/s | 59.5 / 58.7 tok/s | 117.5（29.4/路） | 280.6（35.1/路） | **439.6**（27.5/路） | **733.1**（22.9/路） |

- **冷启动 Prefill 与前缀缓存**：在默认 `--mem-fraction-static 0.90 --chunked-prefill-size 4096` 配合内置 Prefill 热点单专家上限切分（`<= 1024`，保持 50,112 / 52,288 KV 池与 4.48–5.37 GB 图后余量且零 GTT 溢出）下，单路零缓存 16K / 32K 预填达 **2,558 / 2,501 tok/s**（44K NIAH 达 **3,218 tok/s**，48K/44.9K NIAH 仅 **18.94 s**），并发 `4K×8` / `8K×4` 预填吞吐达 **2,960–3,000 / 2,797–2,911 tok/s** 且全程 0 OOM（在 `0.84` 下单路 4K/8K/16K 达 **2,409 / 2,794 / 2,945 tok/s**，并发 `1K×16` **3,479.3 tok/s**、`2K×8` **3,251.3 tok/s**、`4K×8` **3,202.2 tok/s**、`8K×4` **3,166.2 tok/s**）；16K Radix 前缀热缓存命中率 **99.78%**，TTFT 从 **5,280.1 ms 降至 540.7 ms（9.8× 提速）**。
- **可选 Host DRAM 二层分级 KV 缓存（250K+ 分级池）**：内置补丁包已包含 `DSAIndexerPoolHost` 稀疏层映射修复。在 512 GiB 主机（251.8 GiB DRM GTT 上限）上追加 `--enable-hierarchical-cache --hicache-ratio 4.0 --hicache-write-policy write_through` 即可在 50.1K HBM 之上挂接 **200,512 token Host DRAM 二层池**（合计 **250,624 token**）；3 份独立 24K–25K 文档被逐出显存后从主机内存重载仅需 **0.62–0.95 秒**（对比冷预填 `10.96–12.76 秒` 提速 **13.4–18.4×**，命中率 `99.8%`，3/3 精准召回；启动期需额外约 2 分钟 GTT 锁页，单路解码开销约 3.5%，`write_through` 显著优于 `write_back`）。
- **无损精度与多模态视觉验收**：20 题 GSM8K 与竞赛数学推理 **20/20（100%）**，4K/8K/16K/32K/44K/48K 大海捞针 **6/6 全命中**（DFlash2 50.1K 池与 MTP 52.3K 池均 0 OOM），`glm47` 并行工具调用与多轮综合 **3/3 全通过**，MergeIntervals / Dijkstra / LRUCache 可执行 Python 代码断言 **3/3 全通过**，多模态图像理解（数字、彩色几何、柱状图、纯色图，开启原生 AllReduce）**4/4 全通过**。

## 昇腾 910B 档位与实测（2026-12-24）

以下 4 个档位面向单机 **8 × 昇腾 910B（Atlas A2，每卡 64 GiB HBM2e，全互联 HCCS，aarch64）**，采用开源发布在 ModelScope 的 Ascend ModelSlim **MSE-W4A8** 量化权重 [`gpuworks/GLM-5.4-w4a8-Ascend`](https://www.modelscope.cn/models/gpuworks/GLM-5.4-w4a8-Ascend)（400.56 GB，`TP8 + EP8` 单卡权重 48.35 GiB）与内置公网镜像 `swr.cn-southwest-2.myhuaweicloud.com/gpuworks/gpuworks-runner:cann9.3-910b-vllm0.35.0.dev1-r1`（支持华为 SWR 与 `quay.io` 公网直拉，已在镜像目录声明支持昇腾原生内存层 KV 卸载）。启动前通过内置资产 `runtime-910b-dflash2.tar.gz` 完成 SHA-256 校验并注入 9 项昇腾 910B 专项补丁（GLM-5.4 DFlash2 隐藏层采集与缓存管理、原生 `AscendOffloadingConnector` 放行与分张量 KV 块尺寸修正、Triton 融合本地专家掩码算子、48 核 SRAM 驻留 Triton 2-tap 分组卷积算子及 FULL ACLGraph 冗余元数据消除）。主推 DFlash2 档位并在 `pre_start_script` 启动期自动执行无损 `12 → 24` KV 头扩展（`repeat_interleave(2)`），将 5 层草稿模型切分至 8 卡并行（`draft_tensor_parallel_size=8`）。

| 档位 | 硬件 | 投机方式 | 显存 / KV 池 | 适合 |
| --- | --- | --- | ---: | --- |
| `w4a8-vllm-ascend-910b-tp8-dflash2` | **8 × 910B（64 GiB）** | DFlash2 块扩散（`K=7`，`draft_tp=8` 12→24 KV 头） | 48.57–49.42 GiB / **101.5K HBM L1 + 215.1K 内存 L2（总计 316.7K）** | **推荐 · 极速低延迟 + 96K 上下文 + 多文档 KV Offload**（单路数学峰值 104.6 tok/s，BS=64 聚合总吞吐 1,429 tok/s） |
| `w4a8-vllm-ascend-910b-tp8-dcp8-dflash2` | **8 × 910B（64 GiB）** | DFlash2（`K=7`）+ **8 路 DCP（`DCP=8`）** | 49.44 GiB / **241.5K 纯 HBM**（`1.84×` 128K） | **单/双路 128K 超长上下文**（16K–120K NIAH 5/5 全命中） |
| `w4a8-vllm-ascend-910b-tp8-mtp` | **8 × 910B（64 GiB）** | 内置原生 NextN MTP（`K=3`，无需外挂草稿） | 49.15 GiB / **92.2K** | **免外挂草稿高并发大吞吐**（BS=32 输出 420.7 / 总计 1,589 tok/s） |
| `w4a8-vllm-ascend-910b-tp8` | **8 × 910B（64 GiB）** | 无投机 | 48.35 GiB / **107.9K** | **确定性无投机稳态服务**（64K 上下文） |

**昇腾 910B2 真实权重实测**（单机 8 × Ascend 910B2 64 GiB HCCS，CANN `9.3.0.P257`，`HCCL_BUFFSIZE=256`，`temperature=0`）：

| 档位 | 单路数学 / 问答 / 代码（1024 tok） | BS=8（单路 / 聚合输出） | BS=16（单路 / 聚合输出） | BS=32（单路 / 聚合输出） | BS=64（单路 / 聚合输出） | 长文冷 / 热 Prefill |
| --- | ---: | ---: | ---: | ---: | ---: | ---: |
| `w4a8-vllm-ascend-910b-tp8-dflash2`（`TP8`） | **104.6 / 60.4 / 67.5 tok/s** | **36.1 / 216.6** | **27.2 / 299.2** | **17.2 / 375.8**（总 `1,428`） | **14.6 / 375.9**（总 `1,429`） | 94K：1,705 tok/s / **1.07 s（48.8×）** |
| `w4a8-vllm-ascend-910b-tp8-dcp8-dflash2` | 76.6 / 48.5 / 36.7 tok/s | 17.0 / 135.8 | 11.3 / 180.3 | 9.4 / 299.9 | 2.8 / 180.2 | 120K：1,691 tok/s（67.1 s） |
| `w4a8-vllm-ascend-910b-tp8-mtp` | 69.3 / 55.2 / 60.1 tok/s | — | 25.4 / 313.0 | **17.4 / 420.7**（总 `1,589`） | — | 32K：~2,020 tok/s |
| `w4a8-vllm-ascend-910b-tp8` | 24.2 / 24.3 / 24.4 tok/s | — | 14.6 / 202.4 | 10.8 / 287.5 | 10.1 / 288.9 | 32K：2,022 tok/s / **801 ms（19.6×）** |

- **`DFlash2-TP8` 实现纯 HBM KV 近翻倍且速度反超**：将 3.7 GB 草稿权重按 `12 → 24` KV 头切分至 8 卡并行后，ACLGraph 图显存与耗时由 `1.32 GiB / 38 s` 降至 **`0.52 GiB / 12 s`**，草稿 KV 缩减 4×；再叠加 `--kv-cache-memory-bytes 8804682956`（`8.20 GiB`）与 `--max-num-batched-tokens 2048`，纯 HBM L1 KV 池由 `52,043` 跃升至 **`101,534 tokens`（+95.1%，单请求支持 96K）**，同时单路数学推至 **104.6 tok/s**，Go 编程提速 **+22.4%**，`BS=32/64` 聚合输出吞吐提升 **+26.5% / +18.3%**。
- **开箱即用 Host DRAM L2 KV Offload（总分级池 316.7K，6.08×）**：修复 `AscendOffloadingConnector` 对 GLM-5.4 独立分张量 KV 块的字节求和逻辑后，一键开启 `--kv-offloading-backend native --kv-offloading-size 128`（每卡 `16 GiB`，启动仅增 5 秒锁页耗时），在 `101,534` HBM L1 之上扩展 **`215,141` tokens Host DRAM L2**（总计 **`316,675 tokens`**）。实测连续灌入 3 份独立 46.9K 长文档（总计 `140.6K > 101.5K` 强制全量驱逐出 HBM）后换题回查，外部前缀缓存命中率 **99.96%**（`140,544` tokens 全部经 NPU 批量 DMA 从内存重载），TTFT 由 `25.6 s` 降至 **`7.28–9.60 s`（2.66×–3.52× 加速）**，口令召回 **3/3 全通**，单路数学解码保持 `97.8 tok/s`（开销 `<3%`）。
- **精度与功能验收**：大海捞针（NIAH）在 `DFlash2-TP8`（`4K–94K`，88.7K 冷 52.0 s / 热 1.07 s = **48.8×**）与 `DCP=8`（`16K–120K`，5/5 全通）均 **100%** 精确命中；`16K×4` 长文并发与 `BS=64` 压测全程零 OOM；12 题中英文数学推导 **12/12（100%）**；`--reasoning-parser glm47` 与 `--tool-call-parser glm47` 端到端通过。
- **已知限制**：910B 档位当前通过 `--language-model-only` 运行纯文本推理，需预留至少 450 GB 磁盘空间；主推 DFlash2 档位默认锁定 128 GiB 主机内存（每卡 `16 GiB`）用于 Host DRAM L2 KV Offload，若节点主机内存小于 256 GiB，可调低或移除 `--kv-offloading-size`。
