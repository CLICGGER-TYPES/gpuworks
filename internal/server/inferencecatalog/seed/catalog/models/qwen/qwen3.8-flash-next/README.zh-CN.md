# Qwen3.8-Flash-Next

[官方 SGLang 配方](https://docs.sglang.io/cookbook/autoregressive/Qwen/Qwen3.8-Flash-Next)。原始 FP8 权重约 185.5 GB；单节点 H200/H20 × 4 或 MI350X/MI355X × 8。使用配方专用镜像。NVIDIA 启用原生 MTP，AMD 使用 AITER 配方。

现有 Apple GGUF 和 NVIDIA Strata 模板保持独立；NVIDIA H200 × 4 配方已在本平台实测（见下），AMD 配方尚未实测。昇腾档位使用 vLLM-Ascend 官方实验性 W8A8-MTP 配方：固定权重 revision `c76aa96a…`，8 个 64 GiB 的 A3 逻辑设备，TP8。910B（A2）另有单机 4 卡档，见下文。不能使用本页 NVIDIA/AMD 的 FP8 模板代替。海光 K100 AI 的两种四卡 W4A8 原配置已在独立根文件系统中直连引擎测试，GPUWorks Docker 部署仍待验证。

H20 的 96 GB 和 141 GB 版本共用 4 卡配方，资源准入使用节点上报的实际显存。以上指 SGLang 档；H20 的 SGLang 档尚未完成真机推理验证。

## 海光 BW1000 四卡 · SGLang W4A8 / W8A8

镜像为海光发布的 `harbor.sourcefind.cn:5443/hcu/admin/base/sglang:0.5.18-ubuntu22.04-dtk26041-py3.10@sha256:a19a5f25ef700c8fc8f830402eb23dd698a21fc3de49b3652c78391ad177bdd7`。

| 模板 | ModelScope 权重 | 并行 | 上下文 | KV 缓存 | 预填充分块 | 静态显存比例 | 调度间隔 |
|---|---|---|---:|---|---:|---:|---:|
| `w4a8-sglang-hygon-bw1000-tp4-ep4` | [hygon/Qwen3.8-Flash-Next-Mixed-w4a8](https://modelscope.cn/models/hygon/Qwen3.8-Flash-Next-Mixed-w4a8) | TP4 + EP4 | 1,000,000 | `bfloat16` | 16,384 | 0.85 | 220 |
| `int8-sglang-hygon-bw1000-tp4` | [hygon/Qwen3.8-Flash-Next-Channel-INT8-w8a8](https://modelscope.cn/models/hygon/Qwen3.8-Flash-Next-Channel-INT8-w8a8) | TP4 | 1,000,000 | `fp8_e5m2` | 8,192 | 0.88 | 220 |

单机四卡，使用显存中的 PLE 嵌入。最多同时运行 8 个请求，未启用 Attention DP 或推测解码。解码使用全图，预填充关闭图捕获。每次启动时在实例内应用版本固定的补丁，优化小批量 HC Mix 和 QSA KV 回写。W4A8 还优化了 AITER EP4 的专家路由对齐。补丁只写入当前实例，原始权重和镜像保持不变。

原生上下文为 262,144 token。1,000,000 档使用 [YaRN](https://huggingface.co/Qwen/Qwen3.8-Flash-Next#best-practices) 扩展，因子为 4。上下文包含输入和输出，KV 池由并发请求共享。下表只验证了 100,000 token 输入，未验证满窗口质量或 8 路满窗口容量。

### BW1000 真机实测 (2026-12-16)

单机 4 张 BW1000，架构 `gfx936`，每卡 80 CU、65,520 MiB 显存，卡间 HSW 一跳互联。Hygon C86 主机，实验环境 CPU 配额为 60 核，内存限额为 236 GiB。驱动 `6.3.31-V1.5.3.beta`，主机 DTK 26.04，镜像 DTK 26.04.1，SGLang 0.5.18，PyTorch 2.11.0，Triton 3.6.0。

| 权重量化 | 输入 / 输出（token） | 并发 | 成功 / 实测 | 平均 TTFT（秒） | 平均 TPOT（毫秒/token） | 输出吞吐（token/s） |
|---|---:|---:|---:|---:|---:|---:|
| W4A8 | 100,000 / 220 | 1 | 1/1 | 11.570 | 24.494 | 12.990 |
| W4A8 | 100,000 / 220 | 4 | 4/4 | 34.762 | 23.631 | 14.114 |
| W8A8 | 100,000 / 220 | 1 | 1/1 | 12.631 | 22.342 | 12.553 |
| W8A8 | 100,000 / 220 | 4 | 4/4 | 37.277 | 21.004 | 13.300 |

每个并发档预热一轮、正式一轮。使用独立随机文本发送流式请求，按服务上报的 token 数验收。TTFT 包含排队时间。每个请求的 TPOT 为末个输出块与首个输出块的时间差除以 219，再取请求均值。输出吞吐按整轮输出 token 数除以整轮耗时计算。并发 4 表示同时提交 4 个请求，长输入可能排队，平均 TTFT 无法表示每个请求的等待时间。另用两张不同数字图片检查了图片输入。

四卡 W4A8 模板保留前缀缓存。单独的重复前缀检查命中 99,968 / 100,000 个输入 token。对几乎不复用前缀的独立长请求，可移除 `--mamba-radix-cache-strategy extra_buffer`、`--max-mamba-cache-size 128` 和 `--enable-cache-report`，改用 `--disable-radix-cache`。该对照组在相同输入输出长度下，C1 / C4 的 TTFT 为 11.122 / 34.774 秒，TPOT 为 22.898 / 23.362 毫秒。关闭缓存后，多轮对话需要重新计算公共前缀。

启动日志显示，W4A8 的共享 KV 池有 1,454,528 个 token 槽位。W8A8 在静态显存比例 0.85 时只有 828,352 个，调至 0.88 后增至 1,108,352 个。实际可用长度还受框架预留、分块和其他请求影响。更换驱动、卡型或启动参数后，请重新核对日志中的 `max_total_num_tokens`。

## 真武 M890P 单机 8 卡

`fp8-sglang-ppu-m890p-tp8-256k` 使用 TP8 和 256K 上下文。八个进程共享网络命名空间，`NCCL_SOCKET_IFNAME` 和 `GLOO_SOCKET_IFNAME` 均设为 `lo`，避免初始化时选中不可达的网卡。本档拒绝跨节点部署，`lo` 仅供同一网络命名空间内的八个进程通信。

## vLLM 档（Hopper × 8，TP8）

vLLM 是本平台唯一支持 sleep/wake 的引擎，所以 H200、H20（96/141 GB）、H100 80 GB 另有一个单节点 8 卡 TP8 的 vLLM 档 `bf16-vllm-nvidia-hopper-tp8`，其他卡数会被拒绝。参数取自 [vLLM 配方](https://recipes.vllm.ai/Qwen/Qwen3.8-Flash-Next)（`--max-num-seqs 256`、`qwen3_coder` 工具解析器、`qwen3` 推理解析器、`VLLM_ENGINE_READY_TIMEOUT_S=1800`）。镜像用平台自带的 `gpuworks-runner:cuda13.0-vllm0.30.0-r4`（vLLM 0.30.0），不用上游 nightly：该镜像已注册 `Qwen4ExpForConditionalGeneration`，上游配方也写明稳定版 vLLM ≥ 0.30.0 即可。

**权重是 BF16 的 `Qwen/Qwen3.8-Flash-Next`，不是上文 SGLang/AMD/PPU 档用的 FP8**：仓库约 335 GiB（360.0 GB），TP8 下每卡约 42 GiB（实测）；上文的 185.5 GB 只指 FP8 仓库。这是真机跑通的组合（TP8，不开专家并行）。上游的 vLLM 配方用 FP8 权重，且 TP8 必须加 `--enable-expert-parallel`（FP8 的 128 宽量化块无法 8 路切分），这一组合未在本平台运行，所以没有提供。

必须带 `--disable-custom-all-reduce`：实测在 H20 上开启 sleep 模式时，不带它 FULL CUDA graph 捕获会在 `custom_all_reduce.cuh:164 'invalid argument'` 失败，加上后正常。没有测过关闭 sleep 的情况，所以不能说明未开 sleep 时是否需要。

每卡显存（TP8，`gpu_memory_utilization` 取部署默认 0.9；权重约 42 GiB/卡为实测，其余列由显卡容量按 0.9 推算，不是实测）：

| 显卡 | 单卡容量 | 0.9 预算 | 权重 | 预算扣除权重后（激活、CUDA graph、KV、线性注意力状态） | 平台准入要求 |
| --- | --- | --- | --- | --- | --- |
| H200 / H20 141 GB | 约 140 GiB | 约 126 GiB | 约 42 GiB | 约 84 GiB | 约 47 GiB |
| H20 96 GB | 约 95.6 GiB | 约 86 GiB | 约 42 GiB | 约 44 GiB | 约 47 GiB |
| H100 80 GB | 约 79.6 GiB | 约 71.6 GiB | 约 42 GiB | 约 30 GiB | 约 47 GiB |

上下文保持模型原生 256K，不设 `--max-model-len`。KV 占用很小：48 层里只有 12 层是全注意力，且只有 2 个 KV 头，其余 36 层是线性注意力，状态与长度无关，所以 80 GB 卡也不需要缩上下文；H100 的余量最小，启动期 OOM 时先降 `gpu_memory_utilization` 或 `--max-num-seqs`。上游配方还说 H100 上默认把 N-gram embedding 卸载到主机内存，这一点没有在本平台验证，H100 的主机内存占用未知，需要时可显式加 `--engram-config '{"cpu_offload":true}'`。

没有启用的上游可选项：MTP 投机解码、`--enable-prefix-caching`、FP8 KV 和 `--attention-config.indexer_kv_dtype fp8`（都未在 0.30.0 上验证），需要时在部署表单的额外参数里加。

## 实测（vLLM，H20 141 GB × 8，TP8，2026-10-31）

Docker 运行时、`gpuworks-runner:cuda13.0-vllm0.30.0-r4`、BF16 权重放在 NFS（约 830 MB/s）、开启 sleep 模式、带 `--disable-custom-all-reduce`。对话输出正确。权重在页缓存中时，启动到就绪约 3.5 分钟；冷读 NFS 会更久。Sleep/wake（L1，引擎自报）：sleep 1.7–1.9 s，wake 2.9–3.7 s。L2 唤醒需要重新加载权重，489 s，不实用。H100 80 GB、H20 96 GB 和 H200 只做了目录与准入的离线检查，没有在真机上运行；上表的余量是推算值。

## 实测（H200 × 4，TP4，2026-10-19）

Vast 容器节点、runveil 运行时。对话、思考、工具调用通过；单路 1500 token 输出约 272 token/s，TTFT 0.71 s（经网关），NEXTN 接受长度 1.7–3.95；启动到就绪约 9 分钟。未做多并发压测。

## 实测（910C × 8，TP8，2026-10-22）

自有 910C 节点、Docker 运行时，使用 vLLM-Ascend 的 `qwen3.8-next-a3` 镜像（本页按
digest 固定）。自动排布避开了 ACL 上下文检查失败的那张 die，用其余 8 张启动；部署
达到 running，`/health`、`/v1/models` 和 OpenAI 兼容 chat 均返回 200，回答内容正确。
未做吞吐与多并发压测。

## 昇腾 910B（A2）· 4 卡 · TP4

单节点 4 张、每张至少 64 GiB 的 910B，TP4 + 专家并行，vLLM-Ascend `v0.32.0rc1-openeuler`
官方镜像（按多架构 index digest 固定；南大 quay 镜像站和 gpuworks 在华为 SWR 上的公开副本提供同一 digest，
国内从 quay.io 拉取可能很慢）。共四档：

| 档位 | 权重（ModelScope，固定 revision） | 仓库大小 | 投机解码 |
| --- | --- | --- | --- |
| `int8-vllm-910b-tp4` | `Eco-Tech/Qwen3.8-Flash-Next-w8a8-mtp` `c76aa96a…` | 约 245 GB | 无 |
| `int8-vllm-910b-tp4-mtp` | 同上 | 约 245 GB | MTP，3 个草稿 token |
| `w4a8-vllm-910b-tp4` | `Eco-Tech/Qwen3.8-Flash-Next-w4a8` `d75537fd…` | 约 194 GB | 无 |
| `w4a8-vllm-910b-tp4-mtp` | 同上 | 约 194 GB | MTP，3 个草稿 token |

两个仓库都自带 BF16 的 MTP 层，MTP 档不另外下载草稿模型。参数：256K 上下文、并发上限 16、单轮批处理
8192 token、每卡固定 20 GiB KV 池（`--kv-cache-memory-bytes`，此时 vLLM 不按显存比例分 KV）、
前缀缓存（`--mamba-cache-mode align`、`--block-size 4096`）、每请求最多 32 张图、Decode-only ACLGraph、
关闭异步调度、`qwen3` 推理解析器和 `qwen3_xml` 工具解析器。MTP 档的 decode 图尺寸改为 4 的倍数
（每条序列 1 个目标 token + 3 个草稿 token，捕获到 64 = 16 × 4），**草稿层也进图**
（`enforce_eager: false`）——官方 910C 配方用 eager，本档按实测改成进图，见下。

**主机内存**：`--engram-config` 把 51B 参数的逐层嵌入表放在主机内存，且每个 rank 各映射一份
（`dp_shared_memory=false`），4 个 rank 约需 96 GiB 空闲内存，另加权重文件的页缓存。

实测（910B4 64 GiB × 4，ARM64，驱动 25.5.0，2026-11-19）：W4A8 不开 MTP，参数与本档基本一致（当时用手写命令启动，并发上限还是 4）。
每卡权重 18.65 GiB，KV 池 20 GiB（约 143 万 token，256K 请求可并发 5.48 条），decode 图捕获 83 s，
从加载到就绪约 9.5 分钟，对话请求正常返回，单路解码约 25 token/s。W8A8 档用同一组参数也已在该机型上跑通（用户提供的运行记录）。

实测（910B2 64 GiB × 4，ARM64，2026-11-20，W4A8）：每卡权重 19.88 GiB、加载 172–196 s，
`torch.compile` 92–106 s。对话、思考、工具调用、1–40 顺序数数、
流式五项检查全部正确。用平台内置的 OASST1 真实多轮会话数据集（每会话 3 轮，平均输入 249–277
token，自然输出平均 787–906 token、每请求上限 1024 token）发压，预热后（吞吐单位 token/s）：

| 配置 | 并发 | 总输出吞吐 | 单路解码 | TPOT 中位 | TTFT 中位 | TTFT P99 |
| --- | --- | --- | --- | --- | --- | --- |
| **本档参数**（并发 16 + 草稿层进图） | 1 | 37.23 | 37.23 | 24.9 ms | 0.51 s | 2.69 s |
| **本档参数** | 4 | 122.98 | 30.75 | 30.4 ms | 0.65 s | 2.49 s |
| **本档参数** | 8 | 170.53 | 21.32 | 40.5 ms | 0.86 s | 1.73 s |
| **本档参数** | 16 | **268.78** | 16.80 | 54.1 ms | 0.89 s | 1.89 s |
| 对照：只改草稿层进图（并发 4） | 1 | 37.82 | 37.82 | 24.1 ms | 0.52 s | 3.29 s |
| 对照：只改草稿层进图 | 4 | 126.17 | 31.54 | 29.4 ms | 0.61 s | 3.34 s |
| 对照：只改并发 16（草稿层 eager） | 4 | 86.41 | 21.60 | 42.6 ms | 0.70 s | 3.50 s |
| 对照：只改并发 16 | 8 | 124.21 | 15.53 | 56.4 ms | 0.95 s | 1.93 s |
| 对照：只改并发 16 | 16 | 219.27 | 13.70 | 64.7 ms | 0.97 s | 2.00 s |
| 对照：原参数（MTP，草稿层 eager，并发 4） | 1 | 23.17 | 23.17 | 39.4 ms | 0.57 s | 3.33 s |
| 对照：原参数 | 4 | 89.49 | 22.37 | 41.8 ms | 0.70 s | 3.63 s |
| 对照：不开 MTP（并发 4） | 1 | 22.97 | 22.97 | 42.0 ms | 0.52 s | 3.42 s |
| 对照：不开 MTP | 4 | 76.78 | 19.19 | 48.4 ms | 0.60 s | 3.95 s |

**两个改动是叠加的**：并发 16 下 219.27 → 268.78（+22.6%），并发 8 下 124.21 → 170.53（+37.3%），
并发 4 下 86.41 → 122.98（+42.3%）；对比原参数 89.49 token/s 的天花板是 **3.0 倍**，对比不开 MTP
的 76.78 是 3.5 倍，而且并发 16 的 TPOT 中位（54.1 ms）比"只改并发"那组（64.7 ms）还低。
四档里不开 MTP 的两档同样改成了并发 16，但没有单独在 16 下复测——它每条序列只解码 1 个 token，
调度压力小于 MTP 档。

**草稿层是否进图，是这一档最大的单项差异。** 3 个草稿 token 走 eager 时，每轮迭代 84.8 ms 出
2.06 个 token（41.1 ms/token），与不开 MTP 的 41.5 ms/token 几乎一样 —— 并发 1 时 MTP 等于白开，
并发 4 时也只有 +17%。改成进图后每轮降到 50.8 ms（并发 1）/ 59.3 ms（并发 4），单路吞吐 +61%、
并发 4 +37%，而且 TPOT 中位从 41.8 ms 降到 24.9 ms，延迟和吞吐同向变好。代价是启动期多捕获一套
草稿图：本档参数整次启动 16 分 33 秒，其中草稿层自己的 `torch.compile` 只花 3.1–3.9 s、
warmup 0.16–0.54 s，8 个 decode 图尺寸捕获 1 分 54 秒。

**并发上限从 4 提到 16**：旧参数的 4 已经打满调度器（总吞吐随并发 3.9× 线性增长而 TPOT 不动，
说明解码受显存带宽而非算力限制）。本档参数在并发 16 下到 268.78 token/s，代价是单路解码
（30.75 → 16.80 token/s）和 TPOT 中位（30.4 → 54.1 ms），换来 TTFT P99 从 2.49 s 降到 1.89 s
（请求不再排队）。每轮迭代时间仍随并发上升（59.3 → 86.9 ms），所以 16 不是硬顶，只是本次没有
再往上测。KV 池 20 GiB 约 143 万 token，16 条并发各到 9 万 token 上下文都不受限；
只有都接近 256K 满上下文时才会退回约 5 条，此时调度器自己排队。

投机解码按 `/metrics` 的 `vllm:spec_decode_num_{draft,accepted}_tokens_total` 全程差值统计：3 个草稿
token 的接受率 37.2%（99282 个草稿接受 36892 个），平均每步出 2.11 个 token，输出里 52.7% 来自草稿。
上表五种组合、1–16 的并发下，每步 token 数都在 2.01–2.12 之间，
接受率不随并发、并发上限或草稿层是否进图变化。
换成高度可预测的内容（顺序数数）接受率可达 88%，所以真实会话的 37% 才是日常可预期的量级。
平台评测报表里的 `tokens_per_iteration` 与引擎计数器相差在 0.1% 以内；但报表的"接受率"口径是
"输出中来自草稿的比例"（`1 - 1/每步 token 数`，本次 51.5%–52.9%），与 vLLM 的"草稿接受率"不是一回事，
不要混用。`int8-vllm-910b-tp4-mtp` 与本档只差权重与量化方式，未单独实测。

**首次请求较慢**：部分算子内核按实际张量形状在首个请求到达时即时编译，所以第一个请求明显慢于
之后的请求，上表的吞吐是编译缓存就绪后的稳态值。编译结果缓存在容器内，容器重建后首个请求会再付一次。

## 昇腾 910B（A2）· 8 卡 · TP8

`w4a8-vllm-910b-tp8-mtp`：单节点 8 张、每张至少 32 GiB 的 910B，TP8 + 专家并行，W4A8 权重
（`Eco-Tech/Qwen3.8-Flash-Next-w4a8` `d75537fd…`）加权重自带的 MTP 层，镜像与 4 卡档相同。
`--additional-config` 的开关（CPU 绑核、共享专家 DP、FlashComm1、共享专家多流重叠、NPUGraph EX）、异步调度、
按 `--gpu-memory-utilization 0.90` 分配 KV 和环境变量来自一份公开的 vLLM-Ascend `v0.32.0rc1` 8 卡部署配方；
并发上限 16、单轮批处理 8192 token、decode 图尺寸（4 的倍数，到 64）和 `OMP_NUM_THREADS=8` 是按下面的实测改的。
**默认关闭思考**，请求里带 `chat_template_kwargs: {"enable_thinking": true}` 可以打开。

实测（910B4 32 GiB × 8，ARM64，Docker，2026-11-23）：对照组是同一台机器、同样 8 张卡上跑 4 卡档的参数
（去掉固定 20 GiB KV 那一条，32 GiB 的卡放不下）。输入 196 token、每请求带随机前缀、关闭思考，节点直连引擎，
每个点跑一次（12–96 个请求），全部成功。输出吞吐（token/s）：

| 并发 | 本档 · 输出 360 | 对照 · 输出 360 | 本档 · 输出 1024 | 对照 · 输出 1024 |
| --- | --- | --- | --- | --- |
| 1 | 30.0 | 34.5 | 30.1 | 34.7 |
| 2 | 55.4 | 62.7 | 61.2 | 64.0 |
| 4 | 102.1 | 106.2 | 113.8 | 115.9 |
| 8 | 166.2 | 176.0 | 189.3 | 198.4 |
| 16 | **219.2** | 192.5 | **283.9** | 233.5 |

16 并发时本档输出吞吐高 14%–22%，首字中位 1.1–1.6 s（对照 4.3–6.9 s），首字 P95 1.8–2.8 s（对照 16.3–42.6 s）。
单路解码约 31 token/s，对照约 36 token/s：1–2 并发时本档慢约一成，4–8 并发慢 2%–6%（单次测量，这个幅度不足以下结论）。
配方原样的并发上限是 8，16 并发时只有 164 / 198 token/s，多出的请求在排队。
每卡下限就是这次实测的 32 GiB（本档没有 4 卡档那条固定 20 GiB 的 KV，所以不需要 64 GiB 的卡）。
32 GiB 卡上每卡权重 11.2 GiB，KV 缓存约 88 万 token（256K 上下文可并发约 3.4 条）。

三处没有照抄配方：镜像按 digest 固定（配方写的是可变标签 `v0.32.0rc1`）；投机解码方法写 `mtp`
（配方的 `qwen3_5_mtp` 在该镜像里是它的旧名）；配方里绑定单台主机的设置（`HCCL_IF_IP`、各 `*_SOCKET_IFNAME` 网卡名、
jemalloc 预加载路径）没有带入。

**运行时**：udocker（proot）下 8 个 rank 的系统调用都经过单线程的 proot，引擎启动 14 分钟以上没有完成；用 Docker 或 nerdctl。
**主机内存**：每个 rank 各映射一份嵌入表，实测每个 rank 11.9 GiB，8 个 rank 约需 95 GiB 空闲内存，另加权重文件的页缓存。

## 海光 DCU · vLLM · BF16

**待真机验证。** K100_AI、BW1000 和 BW1100 的单机八卡配置均采用[海光官方配方](https://github.com/HYGON-AI/inference-cookbook-das/blob/a6999b7c946c5ea224f82dea5aaed690196b30c6/docs/model-deployment/vllm/qwen3.8.md)。已核对 GPUWorks 生成的启动命令，尚未在这三种机型上完成八卡服务启动和对话推理验证。

仅上报 BW 系列名的节点不会自动匹配。驱动需要上报 BW1000 或 BW1100 的具体型号。

三个规格均使用海光 vLLM 0.28.1 / DTK 26.10、原版 BF16 权重和单机 TP8。K100_AI（64 GiB）使用 Triton MoE，上下文为 131072。BW1000（64 GiB）使用 AITER MoE 和 FP8 E5M2 KV。以上两档都将 PLE 嵌入表卸载到 CPU，需为锁页内存预留充足的主机内存。BW1100（96 GiB）使用 AITER MoE 和 Triton QSA，嵌入表保留在卡上。宿主驱动须兼容 DTK 26.10。

## 海光 K100_AI · vLLM · 四卡量化

**两种 W4A8 原配置仅完成直连引擎测试。当前模板的 GPUWorks Docker 部署均待验证。** 部署时在页面选择模板，或通过 API 指定 `template_spec_name`。两个 W4A8 模板共用权重，仅凭精度无法区分。四卡模板要求单机 4 张 64 GiB 级 K100_AI，仅上报 K100 的设备不会匹配。W4A8 的 DP4 方案和 W8A8 的 TP4 方案参考[海光官方配方](https://github.com/HYGON-AI/inference-cookbook-das/blob/78b132370c998c7bc43f31e62ad2c9a41db79f68/docs/model-deployment/vllm/qwen3.8.md)。W4A8 的 TP4 方案沿用同一官方镜像。

| 模板 | ModelScope 权重 | 并行方式 | 显存利用率参数 |
| --- | --- | --- | --- |
| `w4a8-vllm-hygon-k100ai-dp4-ep4` | `hygon/Qwen3.8-Flash-Next-Mixed-w4a8` | TP1 + DP4，专家分布在四张卡上（EP4） | 引擎默认值 |
| `w4a8-vllm-hygon-k100ai-tp4-ep4` | `hygon/Qwen3.8-Flash-Next-Mixed-w4a8` | TP4 + EP4 | 0.85 |
| `int8-vllm-hygon-k100ai-tp4` | `hygon/Qwen3.8-Flash-Next-Channel-INT8-w8a8` | TP4，设置 `--dtype bfloat16` | 0.80 |

旧版 TP4 单个 100K 请求的显存峰值为 64,830 / 65,520 MiB。当前 TP4 配置限制每条序列为 32,768 token，最多同时运行 2 条，单卡准入要求为 60 GiB。以下数据来自旧配置。新上限尚未通过双并发实测，DP4 的容器共享内存也需验证。

宿主驱动需兼容 DTK 26.10。三种四卡方案均使用海光 vLLM 0.28.1、Triton MoE、MTP（3 个草稿 token）和细粒度 Mamba 前缀缓存，默认关闭思考。为保持模型的工具调用和思考内容解析能力，GPUWorks 补充了 `--enable-auto-tool-choice`、`--tool-call-parser qwen3_coder` 和 `--reasoning-parser qwen3`。

W4A8 的 TP4 方案将 PLE 嵌入表保留在显存中，关闭 CPU 预取。其他两种四卡方案将嵌入表卸载到 CPU，容器启用无限制 memlock。启动前请检查卡所在 NUMA 节点的可用主机内存能否容纳锁页分配。

W4A8 DP4 + EP4 和 W8A8 TP4 两个模板中，每个引擎每步最多调度 16384 个 token 和 64 条序列。这两个模板沿用厂商配方，未指定 `--max-model-len`。实际可用上下文取决于模型配置和 KV 缓存容量。

### W4A8 四卡实测

2026-12-18，单机 4 张 K100 AI（gfx928，64 GiB/卡），驱动 `6.3.30-V1.4.1a`，主机内存 409 GiB。使用海光原厂镜像的隔离根文件系统，只读挂载模板指定的权重，直接请求 vLLM。引擎报告上下文上限 262,144。短问答和纯色图片识别通过。

| 模板 | 输入 token | 输出 token | 并发 | TTFT (ms) | TPOT (ms/token) | 端到端 (ms) |
| --- | ---: | ---: | ---: | ---: | ---: | ---: |
| `w4a8-vllm-hygon-k100ai-dp4-ep4` | 100,000 | 200 | 1 | 84,179.966 | 26.557 | 89,465.040 |
| `w4a8-vllm-hygon-k100ai-tp4-ep4` | 100,000 | 200 | 1 | 117,353.000 | 24.165 | 122,162.062 |

测试使用不同的随机输入，预热一次、正式测量一次。前缀缓存开启，测试窗口内 vLLM 的前缀命中计数增量为 0。TPOT 为最后一个与第一个输出 token 的时间差除以 199。结果仅覆盖单请求。

这组 100K 请求中，DP4 的首字和 200 token 整体耗时更短。TP4 的逐 token 解码更快，每卡模型显存占用为 32.60 GiB，DP4 为 27.28 GiB。 本次 TP4 长输入结束后，单卡最高已用显存约 64,830 MiB。多请求或图片混合负载上线前应复核显存余量。

## V100（1CatRT 2.0）

2026-12-21 在 4 × Tesla V100-SXM2-32GB（NVLink 全互联，驱动 580.178.04）上经 GPUWorks 部署与网关实测，镜像 `cuda12.8-v100-onecat2.0.0-r1`（1CatRT 2.0.0，原 1Cat-vLLM）。单路 decode 为闲聊 / 代码 / 数学三类提示词、512 token 输出、temperature 0 的范围；32 路为每请求 256 token 的合计输出；冷预填为约 6.6K / 26K token 提示词的输入 tok/s（提示词 token ÷ 首 token 时间）；GSM8K 为测试集前 100 题（关闭思考）。

| 卡数 | 单路 decode（tok/s） | 32 路合计（tok/s） | 冷预填 8K / 32K（tok/s） | GSM8K | 说明 |
| ---: | ---: | ---: | ---: | ---: | --- |
| 4 | 215–546 | 1,203 | 9,294 / 9,666 | 97/100 | `nvfp4-onecat-v100-dflash2`；首次启动连打包 133 GB 权重约 2 分钟 |
