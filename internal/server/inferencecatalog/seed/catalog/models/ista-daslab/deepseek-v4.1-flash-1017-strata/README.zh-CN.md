# DeepSeek-V4.1-Flash-1017（Strata）

本模板提供 **ISTA-DAS 2.00 bpw（GSQ-RCO IQ2_XXS）**，使用独立的 `strata-dsv41` 引擎。模型专家分布在显存、内存和 SSD，Engram 表从内存或 SSD 读取。输入只支持文本，图像功能关闭。

当前镜像 `quay.io/gpuworks/gpuworks-runner:cuda13.0-strata0.1.59-r5` 基于 **Strata 应用 release v0.2.13**，源码提交为 `d2f096475817d4666c364c820b0ca830f751cfc5`，使用 **0.1.59 版原生 `strata-dsv41` 引擎**。应用 release 与原生引擎分别编号。后续上游应用/setup 已不再启动 DeepSeek；本镜像独立准备并服务固定输入。目前匹配范围仅限 RTX 8000 和 RTX 3080；其他显卡及量化未登记。此模板使用独立入口，不改变已有 Qwen Strata 部署。

社区文档标题使用 DeepSeek-V4.1-Flash；其固定版本的 [ISTA-DAS 2.00 bpw 配方](https://github.com/Niko1221/Strata/blob/d2f096475817d4666c364c820b0ca830f751cfc5/setup.py)实际选择 `DeepSeek-V4.1-Flash-1017-GSQ-RCO-GGUF`，与本模板一致。

## 已测配置

Quay 和 Docker Hub 上 r5 镜像的 manifest digest 为 `sha256:d4b3454c31294edd3db35883ac77d380915c43173557bce084442afde6fac1e9`。它使用的 r4 基础运行时镜像的 manifest digest 为 `sha256:e1baa913b829ac6187834c0963bed66bbf2bffdd0585a2c9eedf8a5588cc7408`。

r5 在 RTX 3080 20 GiB 与 RTX 8000 48 GiB 上通过 GPUWorks Web 冷启动与两轮流式对话。该 Docker 实测中，容器收到停止请求后在 2.866 秒内以 0 退出。

RTX 3080 20 GiB + RTX 8000 48 GiB 配置显式设置 `--mmap-experts off` 后，通过 GPUWorks Web 部署和聊天流程。剩余 9041 个 CPU 专家全部复制到 RAM（77.1 GB）。三条 64-token 回复的首 token 为 3.35 / 2.52 / 2.40 秒，引擎 decode 为 4.43 / 4.76 / 4.64 token/s。宿主机为 Xeon Silver 4208、123 GiB RAM，主干与 Engram 分别位于两块 HDD。设置为 8K 上下文、parallel 1、默认 8 个 CPU 线程、全部 6 个路由专家、12 CPU 配额、84 GiB 容器内存且无 swap；测试部署关闭周期推理健康检查。内存达到 84 GiB 上限并有回收压力，没有 OOM。

该双卡配置在检查宿主机可用内存和容器限额后可选择 `off`。模板默认保留上游自动放置，以适应其他内存预算。单张 20 GiB RTX 3080 自动放置测试为 0.57–0.62 token/s、首 token 13.25–30.91 秒、内存峰值 72.14 GiB；HDD 专家读取使该配置不适合交互聊天。关闭 RAM 专家 store 没有改善单卡结果。双卡达到 5 秒首 token 目标，生成速度未达到 10 token/s。

这些短请求、单用户结果来自 2026-11-17 的 r4 验证。长上下文、并发、取消恢复和空节点获取权重未验证。

## 权重与存储

GPUWorks 分别获取六个固定版本权重文件，并以只读目录挂载。镜像内置固定的 5,780,589 字节 Engram 元数据 GGUF，入口使用前校验其固定 SHA-256；该文件没有 tensor，不是完整模型，不应单独登记。镜像入口建立可写索引和运行配置。首次准备不复制整套权重，仍需为索引、日志及引擎缓存预留空间。应将外部输入放在本地 NVMe 上；从慢速盘读取未缓存专家和 Engram 行会降低速度。

| 文件组 | 字节数 |
|---|---:|
| IQ2_XXS 四分片 | 138,238,893,056 |
| 共享 Engram IQ4_NL | 110,595,290,816 |
| DSpark Q8_0 | 7,976,914,240 |
| 外部权重小计 | 256,811,098,112 |
| 镜像内置 Engram 参数元数据 | 5,780,589 |
| 全部输入合计 | 256,816,878,701 |

主模型与 Engram 来自 [ISTA-DASLab 的固定 revision](https://huggingface.co/ISTA-DASLab/DeepSeek-V4.1-Flash-1017-GSQ-RCO-GGUF/tree/cb02422c900df489cea5833e8a92171224059b3c)；DSpark 和镜像内置元数据来自 [Unsloth 的固定 revision](https://huggingface.co/unsloth/DeepSeek-V4.1-Flash-1017-GGUF/tree/8a6ec9cf118e785a362ea94ee123c61c70553be6)。ISTA 仓库平铺存放多个量化，因此模板逐文件选择，避免下载其他量化。模板的主 `weight_bytes` 只表示第一分片；存储规划会加上其余五个外部组件，得到上表外部权重小计。原版 safetensors 不可替代这些 GGUF。

采用已有本地权重时，请把完整四分片主模型、Engram、DSpark 分别放在三个目录。主模型与 Engram 混放的目录会识别为两个条目，不能作为一个本地模型登记。使用模板中按仓库、revision、精确文件路径区分的六个制品，逐个选择“登记已有路径”：四个主分片制品记录可以关联同一个完整四分片目录；Engram、DSpark 分别关联自己的目录。六个组件仍各自只读挂载。不要使用相同来源 ID 重复进行本地登记来区分制品，否则可能覆盖已登记路径。

每张分配的卡至少需 12 GiB 显存，平台将此作为显存准入线。宿主机内存不参与该准入：上游文档将约 40 GB 以下 RAM 标为未测试且可能缓慢；低内存时更多专家需要从 SSD 读取。这不是本模板的实测峰值。还应为系统、上下文和其他进程留余量，并按[已知问题 T109](https://github.com/flitai-io/gpuworks/blob/master/known-issues.md#t109-strata-的宿主机内存不参与准入)选择合适节点。 容器实测峰值为单张 RTX 3080 自动模式 72.14 GiB，以及 RTX 3080 + RTX 8000 使用 `--mmap-experts off` 时 84 GiB。类似部署可据此选节点。

## 部署与运行参数

每个实例需部署在一台 Linux amd64 节点上，允许使用同一节点的多张 GPU。部署 CUDA 13 镜像前，请核实 NVIDIA 驱动版本至少为 580.65。

模板为冷启动和权重读取预留 **7200 秒**。部署时可以覆盖这个超时值。镜像默认给索引准备 **600 秒**，如需延长索引准备还要设置 `--pack-timeout SECONDS`。镜像另给 pack 检查 **60 秒**，给引擎等待 READY **3600 秒**。

入口直接准备固定输入并启动服务，运行时不调用 setup 下载缺失权重。缺少组件会明确失败。GPUWorks 设置 `CUDA_VISIBLE_DEVICES`，引擎使用本次部署分配的卡；不要在额外环境变量中覆盖它。内置模板通过 `--host ${API_HOST}` 由运行时选择监听地址，OpenAI 响应使用部署服务名。独立使用 Docker 网桥时，在容器内指定 `--host 0.0.0.0`，并将 API 端口发布到宿主机回环地址。

| 参数 | 默认 | 说明 |
|---|---|---|
| `--context N` | 8192 | 服务上下文；输入加输出需在窗口内 |
| `--parallel N` | 1 | 同时处理的会话数；增加会占用更多显存 |
| `--mmap-experts MODE` | 不传；引擎自动 | CPU 专家放置方式：`auto`、`on` 或 `off` |
| `--cpu-threads N` | 引擎默认 | CPU 专家计算线程数 |
| `--ssd-cache N` | 引擎自动 | RAM 专家 store 预算，单位为十进制 GB；0 表示关闭此 store |
| `--max-queue N`、`--queue-timeout N` | 服务器默认 | 原生排队限制；max-queue 为 0..4096，queue-timeout 需同时设置前者 |

可在部署的自定义参数中追加上述参数。模型原生上下文上限为 1,048,576；模板默认 8K，不代表更长上下文已经在本镜像验证。长上下文会占用专家缓存的显存。平台未填写该引擎的 KV 字节/token 测量值，因此不提供推测的 token 容量。

模板默认不传 `--mmap-experts`，保留上游自动放置行为。显式 `auto` 请求相同行为；`on` 保持由模型文件支持的 CPU 专家读取路径，缓存仍由引擎管理；`off` 按 GPU 加载后的可用内存复制专家到 RAM，并保留上游的 8 GiB 余量。若无法全部容纳，引擎只复制最热的部分，其余保留模型文件支持的读取路径。引擎还可能按所选模式调整 prompt 分块、缓冲区和专家放置，因此结果对比不能只归因于复制机制。该引擎预算不会增加 GPUWorks 宿主 RAM 准入检查或内存预留。选择 `off` 前仍需核对节点可用内存和容器限制。

`--ssd-cache 0` 关闭引擎的 RAM 专家 store，不会关闭系统页缓存。在本次 `--mmap-experts auto` 配置下，CPU 专家仍由模型文件支持，原生热页预读和 lookahead 仍可运行；若同时设置 `--mmap-experts off`，仍会按内存预算复制最热的专家。量化和路由专家数不变。这是在切换缓存策略，不是在设置 SSD 文件系统容量。

## API 与观测

文本接口为流式 `POST /v1/chat/completions`，健康接口为 `/health`。指标取自 `/metrics/prometheus`，映射运行/等待请求数、处理的 prompt token、生成 token 和 DSpark 草稿计数。prompt 计数是引擎实际读取的新 token，缓存复用 token 单独由引擎记录。`strata:requests_total` 包含取消等已结束请求，未映射成成功请求数。

回复末尾的 `timings.prompt_ms` 和 `timings.predicted_ms` 分别作为引擎 prefill、decode 时间，换算成秒；没有引擎排队耗时映射。该模板不使用只兼容旧 Qwen 0.1.38 的排队计时补丁。

GGUF 挂载目录没有独立的标准 tokenizer 文件，评测回退来源固定为官方模型仓库的 `tokenizer.json`。引擎回复的 usage 与评测客户端的 tokenizer 计数应分别核对；声明来源不等于两者已完成一致性实测。

固定版本的引擎实现和准备流程见 [Strata v0.2.13 DeepSeek 文档](https://github.com/Niko1221/Strata/blob/d2f096475817d4666c364c820b0ca830f751cfc5/docs/DEEPSEEK41.md)。
