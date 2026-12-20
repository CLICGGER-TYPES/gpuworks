# DeepSeek-V4.1-Flash-1017

原始混合 FP8/FP4 权重约 510.3 GB。本模板提供五种引擎的配方：

- **SGLang**：来自 [SGLang 官方文档](https://docs.sglang.io/cookbook/autoregressive/DeepSeek/DeepSeek-V4_1)，使用专用 `lmsysorg/sglang:dev-dsv41` 镜像（CUDA 13），不能替换成 V4 镜像或普通旧版 runner。
- **vLLM（NVIDIA）**：来自 [vLLM 官方配方](https://github.com/vllm-project/recipes/blob/main/models/deepseek-ai/DeepSeek-V4.1-Flash.yaml)，需要 vLLM 0.31.0 及以上；昇腾使用下述独立 vLLM-Ascend 镜像。
- **DeepInfer**：DeepSeek 开源的推理框架 [DeepInfer](https://github.com/deepseek-ai/DeepInfer)（commit `774ce24`）。镜像 `gpuworks/deepinfer:774ce24-r9` 在其上补了 OpenAI 兼容 HTTP 服务（协议层用 DeepSeek 的 deepseek-recipe）、单机 Engram 本机取数和多机请求中继；只服务文本输入，开源版不含 PD 分离。
- **pico-dgx-ds4**：社区项目 [pico-dgx-ds4](https://github.com/Picom-code/pico-dgx-ds4)（MIT），在 4 台 DGX Spark（GB10）上以 TP4 跑这个模型，rank 之间走 RoCE。权重预先按 rank 转换，发布在 ModelScope `gpuworks/DeepSeek-V4.1-Flash-1017-pico-dgx-ds4-tp4`，每个 rank 一个子目录（约 128 GB），每个节点只下载自己那一份。镜像 `gpuworks/pico-dgx-ds4:spark-max-c870ce4-r1` 带 spark-max 配方（[bonellisystems/DeepSeek-V4.1-Flash-Pico-4x-DGX-Spark](https://github.com/bonellisystems/DeepSeek-V4.1-Flash-Pico-4x-DGX-Spark) `c870ce4`，基于 pico-dgx-ds4 `922dddb1`，权重格式不变）的引擎与前端，以及一个启动器：读平台的 peers 文件生成 pico 的 fleet 配置（交换机组网或环形组网，见 `--topology`）、在容器里探测 RoCE GID，rank 0 另起 OpenAI 兼容前端。
- **Hyperflare**：NVIDIA 开源的本地推理服务器 [Hyperflare](https://github.com/NVIDIA/hyperflare-inference)（Flare 命令行 + Helios Rust 运行时，研究原型，面向 SM120/SM121）。它不加载原始权重，而是加载提前准备好的「运行时核心」：权重、为 RTX PRO 6000 编译好的算子和捕获好的 CUDA Graph 打包在一起，服务时不需要 Python。模板用 Local Inference Lab 发布的 4 × RTX PRO 6000 核心 `local-inference-lab/DeepSeek-V4.1-Flash-1017-FLARE`（`gb202` 分支，固定到提交 `5be30b97`，约 518.6 GB），镜像 `gpuworks-runner:cuda13.2-flare0.5.3-r1` 是官方 v0.5.3 发布的 `flare` 二进制加 Ubuntu 24.04，不含 CUDA 库（直接用宿主驱动的 libcuda）。

## 配方

| 配方 | 硬件 | 说明 |
| --- | --- | --- |
| `fp4-callable-h20-1p1d` | 8 × H20-3e | 单机 1P1D，每个角色四张卡。终版启动器于 12 月 20 日通过八卡真机验收。 |
| `fp4-sglang-nvidia-h200-tp8` | H200/H20 × 8 | 上游 H200 低延迟命令，1M 上下文，不开推测解码 |
| `fp4-sglang-nvidia-h200-tp8-throughput` | H200/H20 × 8 | 上游 H200 高吞吐命令：最多 256 个并发请求 |
| `fp4-sglang-nvidia-h200-tp4-engram-host` | H200/H20（141 GB）× 4 | 设置 `SGLANG_ENABLE_DSV41_ENGRAM_HOST_TABLE=1`，把约 196 GB 的 Engram 表放到主机内存，每卡只放约 73 GB 主干权重；需要约 250 GB 主机内存；1M 上下文 |
| `fp4-sglang-nvidia-h200-tp4-engram-host-dspark` | H200/H20（141 GB）× 4 | 在上一行基础上开启 DSpark；上下文限制为 256K（1M 时 decode CUDA graph 捕获会再申请 12 GiB，放不下） |
| `fp4-sglang-nvidia-b200-tp4` | B200/B300/GB300 × 4 | 上游 Blackwell 低延迟命令，开启 DSpark |
| `fp4-sglang-nvidia-b200-tp4-throughput` | B200/B300/GB300 × 4 | 上游 Blackwell 高吞吐命令：不开 DSpark，最多 256 个并发请求 |
| `fp4-vllm-nvidia-h200-tp4-engram-host` | H200/H20（141 GB）× 4 | 上游 H200 命令：TP4，Engram 表放主机内存（`--engram-config {"cpu_offload":true}`） |
| `fp4-vllm-nvidia-b200-tp2` | B200 × 2 | 上游 B200 命令：TP2，Engram 表放主机内存（THP），面向低并发 |
| `fp4-vllm-nvidia-b300-tp2` | B300 × 2 | 上游 B300 命令：TP2，Engram 表放主机内存，最多 256 个并发请求 |
| `fp4-vllm-nvidia-blackwell-dep8` | B200/B300 × 8 | 上游单机 DEP 命令：数据并行 8 + 专家并行，高吞吐 |
| `fp4-deepinfer-nvidia-blackwell-ep` | B200/B300 × 4 或 8（单机） | 专家并行 = 卡数，注意力数据并行 = 卡数；自动放置时优先整机 8 卡；不需要 RDMA 网卡 |
| `fp4-deepinfer-nvidia-blackwell-ep-multinode` | B200/B300，每节点 4 或 8 卡，2 节点及以上 | 专家并行跨节点；需要主机 RDMA 参数网络 |
| `int8-vllm-ascend-a3-tp4-dp4` | A3/910C × 16 逻辑 die | 1017 W8A8，DP4 × TP4，150K 上下文，约 781.5 GB 权重；Engram 表放主机内存 |
| `w4a8-vllm-ascend-910b-tp8` | 910B（A2）× 8，每卡 64 GiB | 1017 W4A8（Eco-Tech），TP8 + 专家并行，1M 上下文，64 个并发序列，不开投机解码；Engram 表放主机内存 |
| `fp8-pico-nvidia-gb10-tp4` | DGX Spark（GB10）× 4，每节点 1 卡，**RoCE 交换机** | pico spark-max 无损档（输出精确），TP4；126 个会话槽：1 个 1M 上下文、125 个 64K；投机解码、copy drafts 与 `prediction` 字段；四台接在同一台 RoCE 交换机上（`--topology switch`） |
| `fp8-pico-nvidia-gb10-tp4-max-speed` | DGX Spark（GB10）× 4，每节点 1 卡，**RoCE 交换机** | 同一引擎与权重，用配方的极速档（`--profile max-speed`）：FP4 解码权重、专家裁剪、放宽的草稿门控。各并发吞吐约为无损档的 1.6–1.9 倍；输出不再精确（HumanEval 94.5%，无损档 97.6%） |
| `fp8-pico-nvidia-gb10-tp4-ring` | DGX Spark（GB10）× 4，每节点 1 卡，**环形组网（无交换机）** | 同一引擎与权重，走 pico 的有线环形组网（`--topology ring`）：无交换机，4 根点对点线缆；不带引擎的两个仅交换机适用的开关（`DSGB10_RING_DIRECT`、`DSGB10_RING_RSBAL`）。已用 pico 自己的环形 fleet 文件做单元测试，**尚未在真机上验证** |
| `fp4-flare-nvidia-rtx-pro-6000-tp4` | RTX PRO 6000 Blackwell（96 GB）× 4，单机 | Hyperflare 官方 `gb202` 核心：TP4，64 个并发槽，DSpark 7 个草稿 token，1M 上下文，文本与图片；Engram 表放主机内存（需要约 260 GiB 主机内存）；单用户代码约 680 token/s，见下文实测 |
| `w4a8-sglang-hygon-bw-dp8-dspark` | 海光 BW1000（64 GiB）× 8，单机 | SGLang 0.5.23 `dtk26.04-sglang0.5.23-r3`：W4A8 量化、189 GiB Engram 主机内存卸载、DP8+EP8 DeepEP/DeepGEMM + DSPARK 块 5 与完整 Draft CUDA Graph，支持 Radix 前缀缓存，见下文实测 |

H200 × 4 的两个 SGLang 配方是本平台补充的组合，所用开关均来自上游文档。

H20 共用这些配方，保留原 spec 名称。默认参数下，96 GB 版本使用两个 SGLang 8 卡方案；三个 4 卡方案仍会被显存准入拒绝，141 GB 版本可评估这些方案。型号匹配不替代卡数和实际显存检查。下方 H200 实测不代表 H20 已验证；上述 H200 共用配方尚未在 H20 真机验证。

## Ascend A3 的部署前提与实测

A3 档使用 `Eco-Tech/DeepSeek-V4.1-Flash-1017-w8a8` 的完整不可变快照和固定的
vLLM-Ascend v0.30.0rc2 A3 镜像。模板声明 512 GiB `/dev/shm` 和
`memlock_unlimited`，供两张 Engram 共享表注册与锁页使用；主机需要相应空闲内存。

2026-10-23，该档在 910C × 16 的原生 Docker 环境通过平台 health、`/v1/models`
和真实 chat；该结果不外推到 runveil。

## Ascend 910B（A2）的实测

2026-11-29，在一台 8×910B3（64 GiB，全 HCCS）上直接运行引擎（vLLM 0.30.0 + vLLM-Ascend 0.30.0rc2，
不经容器运行时），权重与 `w4a8-vllm-ascend-910b-tp8` 相同。输入是用平台内置对话数据拼成的真实文本，
输出长度固定；"对话"一行用内置数据集的原始多轮对话，输出按自然结束。前两行在 256K 上下文下测得，其余在 1M 下测得；
两种上下文下的短请求数字一致（64 路 4K 为 755 与 741 tok/s）。

| 场景 | 首 token p50 | TPOT p50 | 总输出 tok/s |
| --- | --- | --- | --- |
| 8K 输入 / 1K 输出，1 路 | 1.11 s | 25.4 ms | 38 |
| 4K / 1K，16 路 | 4.21 s | 36.9 ms | 387 |
| 4K / 1K，64 路 | 17.6 s | 68.4 ms | 741 |
| 对话，64 路 | 1.67 s | 52.2 ms | 921 |
| 200K / 1K，1 路 | 34.9 s | 28.1 ms | — |
| 1,006,693 token 输入，1 路 | 326 s | 39.9 ms | — |

与改动前的参数（32K 上下文、16 个并发序列、`--async-scheduling`）相比：单路解码 37.8 → 39.4 tok/s，
64 路总输出 387 → 741 tok/s，对话 64 路 364 → 921 tok/s。DSpark（3 个草稿 token）在这份权重上单路慢 15%，
32 与 64 路持平，所以不开。以上是直接运行引擎的结果，经平台部署后的数字尚未测量。

## DeepInfer 的部署前提

- **单机配方**：Engram 表（约 197 GB）放在容器 `/dev/shm`，模板声明 450 GiB 共享内存，主机需要相应的空闲内存；模板声明 `memlock_unlimited`，平台为容器加 `--ulimit memlock=-1:-1` 以锁定这些主机内存。每个 DP rank 并发上限 128，8 卡共 1024。
- **多机配方**：各节点在同一个主机 RDMA 参数网络上，网卡支持 GPUDirect RDMA；平台为该网络自动加 `/dev/infiniband`、`IPC_LOCK` 与不限制的 memlock，不需要 privileged。只有 rank 0 对外服务，其余节点通过 `MASTER_PORT+7` 接收请求。
- 两个配方都声明了 `api.metrics`，监控中心可以看到运行中/排队请求、token 计数与 TTFT/TPOT 分布。

## pico-dgx-ds4 的部署前提

- **四台 DGX Spark 同一个主机 RDMA 参数网络**：每台两条 RoCE rail（两个 PCI 域上的 CX7 端口），节点之间经交换机一跳可达（配方 `fp8-pico-nvidia-gb10-tp4`）；平台把 rail 写进 peers 文件，启动器据此生成 fleet 配置。部署时 4 个节点、每节点 1 卡，rank 0 对外服务。
- **环形组网（无交换机）**（配方 `fp8-pico-nvidia-gb10-tp4-ring`）：没有交换机，4 根线缆首尾相接成环 0 → 1 → 2 → 3 → 0。每台的 ConnectX-7 端口 f0 接下一个 rank、端口 f1 接上一个 rank，共 4 根线缆；每个端口在两个 PCI 域上各有一个 RDMA 设备（f0 为 `rocep1s0f0`/`roceP2p1s0f0`，f1 为 `rocep1s0f1`/`roceP2p1s0f1`），每条链路每个域各占一个 /24 子网。每台的 4 个端口都必须接入部署的计算网络并带 IPv4 地址（各 rank 在每条链路上自己的地址；线缆两端同一个 /24，不同链路各用各的）。启动器按设备名生成 pico 的 fleet 文件；端口缺失、线缆两端不在同一子网、或各端口看起来像交换机网络时，启动失败并指明 rank、设备与子网。不支持开环的菊花链（缺 3 → 0 那根线）。环形配方已用 pico 自己的环形 fleet 文件（`homelab.conf`）做单元测试，**尚未在真机上验证**。
- **Tokenizer**：按 rank 的权重仓库根目录没有 tokenizer，pico 前端也没有 `/v1/tokenize`，所以三个 pico 配方都声明了 `api.tokenizer_ref`（本模型自己的 ModelScope 仓库，固定到提交），供平台压测使用；不声明则压测会因 tokenizer 404 失败。
- **按 rank 的权重与可写目录**：`subfolder: rank${GPUWORKS_NODE_RANK}` 让每个节点只下载自己的 rank；`dirs` 声明的 `/state`（64 GiB）放 fleet 配置、会话 spill 与引擎 socket，随部署保留。
- **容器选项**：引擎用 io_uring 直读 Engram 分片，没有退路，而 Docker 默认 seccomp 拒绝 `io_uring_setup`，所以模板带 `--security-opt seccomp=unconfined`；另声明 `memlock_unlimited`。
- **节点环境**（模板管不到）：GB10 是统一内存，页缓存会挤占引擎可用的内存，启动前宿主页缓存应尽量少，否则会话缓存可能分到 0 GiB；Engram 若放在 loop 设备上，loop 需要开 direct I/O。
- **监控**：pico 的前端没有 `/metrics`，镜像里的启动器在平台分配的独立指标端口（`api.metrics.port: separate`，`${GPUWORKS_METRICS_PORT}`）上导出引擎指标：运行中与排队请求（dsfront 的 admin 状态）、会话缓存占用率、投机解码的草稿与接受 token，以及从 dsfront 每个请求的完成行解析出的输入/缓存命中/生成 token 计数（吞吐与前缀缓存命中率）和 TTFT 直方图。TPOT 与端到端延迟由网关统计。排队数只计 dsfront 入口处被挡住的请求，平时多为 0；会话缓存占用率是 pico 会话缓存的填充比例，与 vLLM 的 KV 池含义相近但不相同。
- **启动前的页缓存**：GB10 是统一内存，刚下载完权重的节点页缓存很大，引擎按 4 个 rank 中最小的可用内存分配会话缓存，可能只分到几十 MB，长上下文与多轮复用随之失效（不报错）。首次部署前可在节点上清一次页缓存（`echo 3 | sudo tee /proc/sys/vm/drop_caches`）再启动。

## Hyperflare 的部署前提

- **硬件**：一台节点上 4 张 RTX PRO 6000 Blackwell（96 GB，Workstation / Max-Q / Server Edition 均可）。核心按 TP4、SM120 准备，每张卡装载约 77.5 GiB（权重、图与工作区），其余显存给 KV 池（4 卡合计约 2,010 万 token）；不能用于其他卡数或其他型号，84 GB 的 RTX 6000D 不匹配。
- **主机内存**：Engram 表（188.8 GiB）在启动时整体读入主机内存，加上 64 GiB 前缀缓存，服务约占 260 GiB 主机内存，建议 384 GB 以上。模板不用磁盘 Engram：那种方式靠 io_uring 读表，常见的容器环境（包括 Vast 这类容器实例）不允许 io_uring。
- **磁盘与下载**：核心约 518.6 GB，只在 Hugging Face 上；首次下载放在本地 NVMe 上。
- **签名与许可**：Flare 每次启动都校验核心的签名。模板用 Flare 的无人值守确认参数接受 Local Inference Lab, Inc. 的这一把发布者密钥（`937c0143…`）与命名空间 `local-inference-lab`，同时即接受模型的 MIT 许可；其他密钥签名的核心会被拒绝。
- **PCIe 主机参数**：Flare 在 PCIe 上跑 TP4 前会检查宿主 NVIDIA 驱动参数（`flare doctor`：RelaxedOrdering、ResizableBar、强制 P2P 等），不满足时拒绝启动。租用的机器通常改不了宿主驱动参数，所以模板带 `--bypass-performance-check`；下面的实测就是在默认驱动参数的机器上得到的。自有机器可以按 `flare doctor` 的提示在 `/etc/modprobe.d/` 打开这些参数，跨卡通信会更快。
- **采样**：核心固定 temperature 1.0、top-p 1.0（DeepSeek 模型卡的推荐值），请求里的 `temperature` 等会被忽略，只能调 `repetition_penalty`（1.0–1.1）与 `seed`。思考默认开启（high），`chat_template_kwargs: {"enable_thinking": false}` 关闭，`reasoning_effort` 可填 1–100。
- **监控**：模板把 Helios 的 Prometheus 指标映射到平台词表：运行中与排队请求、输入（实际计算的）与输出 token、完成请求数、KV 池容量与空闲量、投机解码的草稿与接受 token。

## H20-3e 1P1D 的部署前提

**H20 r2** 配方在单节点八张 H20-3e 上启动一个 P 服务和一个 D 服务，每卡至少 140 GiB。两端各用 TP4，P 端使用交错 CP4 和 32768 token 分块，D 端使用 Attention DP4。两端均启用 DSPARK block 5，上下文为 100 万 token。Router 放行最多 8 个在途请求，KV 利用率和命中率取自 P 端。模板按清单摘要拉取 GPUWorks 发布的镜像。

这个 callable 模板在同一个容器里启动 Prefill、Decode 和本地 Router，沿用已验证的 H20 + SGLang Mooncake 配置。此档的预填充进程需要专用的 SGLang 补丁，本地路由负责协调两端请求并合并用量统计。启动器检查两端健康，Router 导出 P 端 KV 指标。GPUWorks 将容器视作一个实例，UI 不会分别显示 P/D 健康状态和逐请求的 P/D 阶段耗时，原生 PD 的降级策略也不适用。

公网可从 [Docker Hub 标签页](https://hub.docker.com/r/gpuworks/gpuworks-runner/tags?name=cuda13.0-sglang0.5.23.dsv41.h20-r2)、[Quay 仓库](https://quay.io/repository/gpuworks/gpuworks-runner?tab=tags) 或 [model.yaml 中的华为 SWR 地址](model.yaml) 获取同一镜像。在联网 Docker 主机上按摘要拉取，导出标准标签，再把归档和校验文件传到离线节点。

```sh
set -eu
image='gpuworks/gpuworks-runner:cuda13.0-sglang0.5.23.dsv41.h20-r2'
digest='sha256:4f3a3ab324f7be989d2a111c29f061ea0385dc9b67367df541760e3a4ee8cad6'
docker pull "$image@$digest"
docker tag "$image@$digest" "$image"
docker save -o h20-r2.tar "$image"
gzip h20-r2.tar
sha256sum h20-r2.tar.gz > h20-r2.tar.gz.sha256
```

在离线节点校验归档和加载后的镜像 ID，再设置标准标签。

```sh
set -eu
image='gpuworks/gpuworks-runner:cuda13.0-sglang0.5.23.dsv41.h20-r2'
digest='sha256:4f3a3ab324f7be989d2a111c29f061ea0385dc9b67367df541760e3a4ee8cad6'
config='sha256:257f5c28493fac98dc275230e43fbcbf5d629e49fc64b8b136fefc363fc2c391'
sha256sum -c h20-r2.tar.gz.sha256
docker load -i h20-r2.tar.gz
test "$(docker image inspect --format '{{.Id}}' "$config")" = "$config"
docker tag "$config" "$image"
```

模板默认按清单摘要启动。可用 `docker image inspect "$image@$digest"` 检查 Docker 能否在本地解析该引用。经典 Docker 的 save/load 有时只恢复标签和镜像 ID，这时在此模板的部署表单中将镜像指定为刚核验过的本地标准标签。此前分发的 16.24 GiB amd64 归档 SHA256 为 `7ba13d0444c5ebe505e6a5a9671594d0ba401d0484dad5df9f3147961398a9ec`。

## 实测

### Hyperflare（2026-12-04，Vast 4 × RTX PRO 6000 Blackwell Server Edition 容器节点，runveil）

机器：2 × EPYC 9575F、1.5 TB 内存，默认 NVIDIA 驱动参数（595.99，未开 RelaxedOrdering 与强制 P2P），两两卡在一个 PCIe 桥下、两对之间跨 CPU。经模板部署，权重载入 13.6 秒，Engram 表进内存 44–49 秒，启动到就绪 72 秒；KV 池 20,107,904 token。

单用户（并发 1）生成速度，按流式输出从第一个到最后一个 token 计（不含首 token 时间），温度固定 1.0：

| 负载 | 生成速度（中位） | 每轮产出 token |
| --- | --- | --- |
| 代码（社区 llm-inference-bench 的代码题，约 1.6K 输入，关思考，输出约 1.4K） | **683–689 token/s** | 6.0 |
| 同上，开思考 | 416–430 token/s | 3.4 |
| GSM8K 题目，关思考（回答约 270 token） | 470 token/s | 2.7 |

平台评测（真实文本：GSM8K、HumanEval、MT-Bench 各 80 条，默认开思考）：并发 1 单用户 430.5 token/s（TPOT P50 2.32 ms，TTFT P50 61 ms）；并发 8 总输出 917 token/s，单用户 157 token/s。GSM8K 全部 1,319 题（关思考，16 并发）准确率 96.59%，无截断。速度主要取决于草稿 token 的接受长度：代码、关思考时每轮接受约 6 个 token，数学题和思考段落约 2.4–3.4 个。

### pico spark-max（2026-12-05，4 × DGX Spark，双 200G RoCE 交换机）

客户端在 rank 0 本机直连前端，贪心解码、不开思考。GSM8K 每个并发档取测试集中不重叠的一段；HumanEval 跑官方测试（pass@1）。

| 负载 | 并发 | 无损档 | 极速档 |
|---|---|---|---|
| 代码，输出 1024 token | 1 | 143 tok/s | 272 tok/s |
| 代码，输出 1024 token | 16 / 32 / 64 / 126（合计） | 486 / 673 / 944 / 1,249 tok/s | 790 / 1,170 / 1,636 / 2,017 tok/s |
| GSM8K | 1 / 126（合计） | 126 / 634 tok/s，126 路 96.8% | 204 / 934 tok/s，126 路 95.4% |
| HumanEval 全 164 题 | 16（合计） | 315 tok/s，pass@1 97.6% | 429 tok/s，pass@1 94.5% |

单路首 token p50 0.15 s，126 路 1.0–1.6 s。单路明显快于 2 路以上：单会话草稿路径（1 个大槽位与置信度 MLP）只服务一个会话。

### pico-dgx-ds4 v2.0（2026-11-20，4 × DGX Spark，RoCE 交换机）

单路 decode：chat 84.3、code 131.3 tok/s（pico 自带 bench 中位数）；16 路不同 prompt 合计 353 tok/s。随机负载（输入 50–4000、输出 64–1024 token）1/4/8/16 路合计 94/148/175/212 tok/s，0 错误。冷 prefill 约 8.5–9.1K tok/s，512K prompt 首 token 66 s；4 路滚动增长到 1M 的 agentic 会话 113 个请求全部成功，TTFT p50/p95 13.9/32.6 s。经平台模板部署后，网关对话、长上下文与并发验证通过。

### SGLang（2026-10-20，Vast 8×H200 SXM 容器节点，runveil）

每个请求约 1.67k 输入、固定 512 输出，节点本机直连引擎，并发 16 取预热后的稳态：

| 配方 | 并发 | 总输出吞吐 | 单路解码 | 平均 TTFT | 平均 TPOT | 启动到就绪 |
| --- | --- | --- | --- | --- | --- | --- |
| H200 × 8 | 1 | 66 token/s | 67.5 token/s | 0.21 s | 14.8 ms | 18 分钟 |
| | 16 | 329 token/s | 20.6 token/s | 0.52 s | 47.7 ms | |
| H200 × 4 + Engram 主机表 | 1 | 86 token/s | 89.6 token/s | 0.22 s | 11.2 ms | 20 分钟 |
| | 16 | 306 token/s | 19.5 token/s | 0.54 s | 51.4 ms | |
| H200 × 4 + Engram 主机表 + DSpark（256K） | 1 | 112 token/s | 116.8 token/s | 0.22 s | 8.6 ms | 22 分钟 |
| | 16 | 502 token/s | 32.5 token/s | 0.39 s | 30.8 ms | |

对话、思考模式（`chat_template_kwargs.thinking=true`）与工具调用均通过；DSpark 接受长度 2.4–3.0。

DSpark 也可以在 1M 上下文下启动，但要把 `--max-running-requests` 限到 64（那 12 GiB 与最大并发请求数 × 上下文长度成正比）；实测并发 1 为 80 token/s、并发 16 为 200 token/s，比不开 DSpark 还慢，所以不提供该组合的配方。

### DeepInfer（2026-10-21/22，Nebius，平台评测）

随机数据，输入约 4.2k token（含 chat 模板）、输出固定 1024 token（`ignore_eos`），由节点 agent 直接发压，tokenizer 从 ModelScope 加载：

| 配方 | 硬件 | 并发 | 输出吞吐 | TTFT p50 | TPOT p50 |
| --- | --- | --- | --- | --- | --- |
| 单机 | 8×B200 | 8 | 937 token/s | 0.23 s | 2.4 ms |
| | | 256 | 8,337 token/s | 5.3 s | 7.8 ms |
| | | 1024 | 20,222 token/s | 12.1 s | 10.6 ms |
| 单机 | 8×B300 | 256 | 9,309 token/s | 3.4 s | 6.4 ms |
| | | 1024 | 17,035 token/s | 14.6 s | 20.0 ms |
| 多机 | 2 节点 × 8×B300（InfiniBand） | 256 | 3,718 token/s | 17.6 s | 11.5 ms |
| | | 1024 | 12,513 token/s | 17.9 s | 20.1 ms |
| | | 2048 | 13,495 token/s | 66.7 s | 16.8 ms |

全部请求成功。在这种输入与输出混合的负载下，多机配方的跨节点 prefill 每卡吞吐明显低于单机，单机配方更合适；多机配方的价值在于并发上限（每节点 1024）。

### H20-3e 1P1D（2026-12-06，单节点 8 × NVIDIA H20-3e，Docker）

测试使用前文所述的 4 卡 Prefill + 4 卡 Decode 配置、DeepSeek-V4.1-Flash-1017 和 SGLang 0.5.23 H20 r2。镜像清单摘要为 `sha256:4f3a3ab324f7be989d2a111c29f061ea0385dc9b67367df541760e3a4ee8cad6`，当时的启动器资产 SHA256 为 `9a04cdb8ae9a03da8c6b67e59351511931a3cb1858eda9f7bcf550812ad56cc5`。表格记录的是该启动器版本的实测性能。

历史压测通过同节点 Router 的 `/v1/chat/completions` 发送流式随机文本请求，由 Prefill 的 tokenizer 校准输入长度。每组预热 1 轮、正式测量 2 轮，开启 `ignore_eos`。正式请求实际输出均为 220 token，前缀命中 token 数均为 0。并发为每轮同时提交的请求数。

用 [GPUWorks 评测](../../../../../../../../docs/how-to/benchmark.md) 复测时选择随机定长数据集和与模型一致的 tokenizer。设输入 140,000 或 200,000 token、输出 220 token、并发 1／4／8、每点正式请求数为并发的两倍，启用预热和固定输出长度。用服务端 usage 核对输入、输出及缓存命中，再与这份历史压测比较。

TTFT 从发送请求算到首个非空 SSE 输出，包含 reasoning 或正文，以及发送后的排队时间。每个请求的 TPOT 为 `(最后一个输出块时间 − 首个输出块时间) / (服务端 usage 的输出 token 数 − 1)`。成功的流式请求须观察到至少两个输出块且生成超过一个 token 才计入 TPOT。失败、非流式或缺少时间戳的请求也排除。各点的 TTFT 样本数与有效请求数相同。端到端输出吞吐量是有效输出 token 数除以两轮正式测量时长之和，包含 Prefill 和 Decode。

| 输入 token | 输出 token | 并发 | 有效请求数 | 失败数 | TPOT 样本数 | TPOT 排除数 | 平均 TTFT（s） | 平均 TPOT（ms/token） | 端到端输出吞吐量（token/s） |
|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|
| 140,000 | 220 | 1 | 2 | 0 | 2 | 0 | 4.438 | 7.985 | 35.548 |
| 140,000 | 220 | 4 | 8 | 0 | 8 | 0 | 11.902 | 5.223 | 48.303 |
| 140,000 | 220 | 8 | 16 | 0 | 16 | 0 | 20.202 | 4.310 | 51.614 |
| 200,000 | 220 | 1 | 2 | 0 | 2 | 0 | 6.186 | 9.247 | 26.789 |
| 200,000 | 220 | 4 | 8 | 0 | 8 | 0 | 16.852 | 5.005 | 34.379 |
| 200,000 | 220 | 8 | 16 | 0 | 16 | 0 | 28.660 | 4.794 | 35.895 |

输入生成种子按表中顺序为 `10483301079515111411`, `8419794837435448011`, `16476040811539452517`, `8592445610252282368`, `9087471084356544699`, `5189527874117034462`。采样种子为 `20261021`。

### H20-3e 1P1D 终版复验（2026-12-20）

通过 GPUWorks 在单节点八张 H20-3e 上部署 `gpuworks/gpuworks-runner:cuda13.0-sglang0.5.23.dsv41.h20-r2@sha256:4f3a3ab324f7be989d2a111c29f061ea0385dc9b67367df541760e3a4ee8cad6`，启动器 SHA256 为 `fb72f10475e0c7e8ebd9619244453f268a049c842edece2636c70ab6dc781d2a`。P/D 各使用 TP4，P 为交错 CP4、32K 分块，D 为 Attention DP4，上下文 1,000,000 token，启用 DSPARK block 5。使用完整性校验的本地 NVMe 权重和模板默认的 64 GiB 托管缓存，从容器启动到就绪约 21 分 27 秒。

路由的 `/health`、`/metrics`、`/v1/models` 均返回 HTTP 200。使用仅授权测试部署的 API Key 调用 GPUWorks 标准数据面，模型列表和对话、文本补全的流式及非流式请求全部成功。重复前缀请求命中 1792/1989 token（90.10%）；Router 的 `sglang:token_usage` 与 `sglang:cache_hit_rate` 序列与 P 端一致，平台监控曲线显示 89.2% 的缓存命中率。控制台 Playground 可选接口遵循已登记模型的推理配置，已有显式仅对话配置时仍只显示对话。

权重分片加载 P 端用时 55 秒、D 端 37 秒。Engram host table 的大页占比达到 100%。对同一权重分片做 64 KiB、4 并发的随机直读，本次测得 NFS 平均延迟 16.14 ms，本地 NVMe 为 0.12 ms；采用本地副本解决了此前 NFS 上的长时间启动等待。

使用与上表一致的随机定长输入口径，每组预热一次、正式两轮。全部 52 个正式请求成功，实际输出 220 token、前缀命中 0。

| 输入 token | 输出 token | 并发 | 有效请求数 | 失败数 | TPOT 样本数 | TPOT 排除数 | 平均 TTFT（s） | 平均 TPOT（ms/token） | 端到端输出吞吐量（token/s） |
|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|
| 140,000 | 220 | 1 | 2 | 0 | 2 | 0 | 4.349 | 8.295 | 35.677 |
| 140,000 | 220 | 4 | 8 | 0 | 8 | 0 | 11.888 | 4.765 | 48.823 |
| 140,000 | 220 | 8 | 16 | 0 | 16 | 0 | 20.147 | 4.439 | 51.852 |
| 200,000 | 220 | 1 | 2 | 0 | 2 | 0 | 6.236 | 7.827 | 27.666 |
| 200,000 | 220 | 4 | 8 | 0 | 8 | 0 | 16.788 | 5.609 | 34.230 |
| 200,000 | 220 | 8 | 16 | 0 | 16 | 0 | 28.614 | 4.581 | 36.158 |

与 12 月 6 日历史结果相比，各点平均 TTFT 差异在 2.1% 以内，端到端输出吞吐量差异在 3.3% 以内；200K C4 的平均 TPOT 增加 12.1%。


## 注意

- 主机驱动低于 580 时，SGLang 引擎报 `No accelerator`：可在部署的容器环境里把镜像自带的 `/usr/local/cuda-13.0/compat` 放到 `LD_LIBRARY_PATH` 最前，并设置 `TRITON_LIBCUDA_PATH` 为同一目录（`/usr/local/cuda/compat` 版本过旧，不能用）。
- runveil（无 docker 的容器节点）上 SGLang 默认按主机核数开线程池，8 卡时约 3600 个线程会让 PRoot 卡死在加载权重；需要把 `OMP_NUM_THREADS` 等限制为 4（平台对 runveil 上的 SGLang 默认设置）。
- vLLM 首次启动会做算子调优，可能超过 10 分钟；配方已把 `VLLM_ENGINE_READY_TIMEOUT_S` 设为 3600。

未声明的 AMD、海光、PPU、Apple 组合不在本模板覆盖范围内；昇腾仅覆盖上述 910C Docker 档。

## 海光 BW1000（8 卡 W4A8 + Engram 卸载 + DSPARK）

`w4a8-sglang-hygon-bw-dp8-dspark` 面向单机 8 × 64 GiB 海光 BW1000（`gfx936`，全互联 HSW，主机内存建议 ≥ 384 GiB）。权重 `hygon/DeepSeek-V4.1-Flash-1017-Channel-INT4-w4a8` 总计 458.77 GiB，其中 189.13 GiB Engram 表卸载至主机内存，269.61 GiB 主干与注意力权重在 DP8+EP8 下每卡占 48.34 GiB 目标权重与 1.68 GiB DSPARK 草稿权重（合计 50.02 GiB/卡，故 4 卡 64 GiB 物理容量无法容纳）。镜像 `gpuworks/gpuworks-runner:dtk26.04-sglang0.5.23-r3` 内置了为 `gfx936` 编译的 `_dsv41_int8_ops.so` hipBLASLt INT8 投影算子、DSPARK `mhc_stream_mean` 补丁与 LightOp 稀疏预填充兼容保护。

通过设置 `--max-total-tokens 524288`（8 卡合计 420 万 KV tokens）与 `--cuda-graph-max-bs-decode 8`（DP8 下每 rank 捕获至 bs=8、整机覆盖 64 并发 CUDA Graph，避免 `--max-running-requests 128` 触发单 rank bs=16 捕获 OOM），在完整开启 DSPARK Target/Draft CUDA Graph 后每卡仍稳定保留约 **1.65 GiB** 空闲显存；同时将 `--chunked-prefill-size` 设为 `8192`（DP8 均分后每 rank `1024` token，落在 `gfx936` 稀疏预填充高效区间），并开启 Radix 前缀缓存。

实测于 2026-12-11 / 2026-12-12（8 × 海光 BW1000 64 GiB，驱动 `6.3.31-V1.5.3.beta`，503 GiB 主机内存）：

| 配置 | 单流对话 | 单流代码 | 单流长数学 | 16 并发聚合 | 32 并发聚合 | 64 并发聚合 | GSM8K 前 100 题 |
| --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| 无 DSPARK 基线（DP8+EP8，256 输出） | 32.6 tok/s | 32.6 tok/s | 32.6 tok/s | 416.3 tok/s | 726.4 tok/s | 1,262.9 tok/s | — |
| DSPARK 块 5 + Draft Graph（`chunk=4096`，256 输出） | 67.2 tok/s | 91.5 tok/s | 105.7 tok/s | 680.7 tok/s | 1,239.9 tok/s | 1,713.8 tok/s | 99.00%（99/100） |
| **本模板 `r3`（`chunk=8192`，`graph-bs=8`，单流 512 / 并发 256 输出）** | **66.7 tok/s** | **100.6 tok/s** | **110.3 tok/s** | **611.8 tok/s** | **1,106.8 tok/s** | **1,563.1 tok/s** | — |

- 同口径对比 `r3`（`graph-bs=8`）下将 `--chunked-prefill-size` 从 `4096` 升至 `8192`：32 并发聚合从 941.0 提至 **1,106.8 tok/s**（**+17.6%**，TTFT p50 降 15.4%），64 并发聚合从 1,283.1 提至 **1,563.1 tok/s**（**+21.8%**，单用户中位 23.4 → **29.0 tok/s**，TTFT p50 降 18.2%，零错误）；
- **零缓存冷启 Prefill（4K–64K，`chunk=8192`）**：单路 4K / 8K / 16K / 32K / 64K 达 **2,295 / 2,631 / 2,779 / 2,845 / 2,782 tok/s**（相对 `chunk=4096` 提速 **+31%–+37%**，68K 首字耗时从 32.82 s 降至 **24.60 s**）；DP8 并发预填充 8K×8 达 **15,432 tok/s**（+19.9%）、16K×8 达 **17,264 tok/s**（+23.6%，零错误）；
- DSPARK 平均接受长度 **4.25–5.05 tokens/step**；NIAH 4K–30K 冷启动 **5/5 一字不差**（`r3` + `chunk=8192` 复测数学 3/3 + 16K NIAH 全过），30K 同 rank 多轮热复用命中 **99.6%**（端到端耗时从 15,038 ms 降至 **643 ms**，提速 **23.4 倍**）；可执行 Python 代码测试 **3/3**、思考模式（`chat_template_kwargs.thinking=true`）与单/并行工具调用全部通过；
- **容器运行时建议**：该权重体量（458.8 GiB + 189.1 GiB Engram 主机卸载）在 8 rank 并发加载分片时会放大无特权 `runveil`（PRoot ptrace）的系统调用开销，生产环境推荐使用标准 Docker 或 containerd 运行时（冷启动就绪约 8.5 分钟）。
