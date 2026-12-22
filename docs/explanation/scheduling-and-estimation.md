# 调度与显存估算

部署请求先经过可行性 filters（节点在线、framework、镜像/模型就位、dGPU 能力、能否承担服务流量），
再由 GPU planner 生成候选卡集合，最后由 scorer 按拓扑连接质量、GPU 打包紧凑度（tp 越小越优）和
显存贴合度（卡容量越贴近需求分越高）排序。被保留和被淘汰的每个候选都会进入 schedule_explain，
部署页和 API 展示同一份解释。

```mermaid
flowchart LR
  Req["部署请求（已物化 LaunchConfig）"] --> Filter["可行性 Filters（在线 / 框架 / 镜像与模型 / dGPU 能力 / 服务流量）"]
  Filter --> Planner["GPU Planner（健康卡优先，不足再纳告警卡，校验 GPU.UsableFor）"]
  Planner --> Scorer["Scorer 打分（拓扑互联 / TP 紧凑度 / 显存贴合度）"]
  Scorer --> Explain["schedule_explain（保留与淘汰候选统一解释）"]
  Filter -.->|"淘汰原因"| Explain
  Planner -.->|"淘汰原因（最省资源候选）"| Explain
```

故障级加速卡不参与调度；告警级加速卡（如显存行待复位、厂商工具 Warning）可以调度，但 planner 先只用健康卡规划，
健康卡放不下时才把告警卡纳入，此时选中的方案带 `degraded_gpus_used` 原因并列出用到的卡。
健康级别的判定与取证见[故障排查](../how-to/troubleshooting.md#加速卡待复位显存故障等健康状态)。

## 单机副本落在哪台节点

单机部署（非 PD、`nnodes=1`）的每个副本**在每次启动时**从候选池里挑节点，而不是创建时写死一台：
候选池是满足部署节点条件（`node_requirements`，含厂商；手动放置就是 `gpuworks.ai/node` 条件）且在线的节点。
控制器先用几次批量读（全部节点及其 GPU、各节点被醒着的实例占用的卡、模型文件分布）给整个池排序，
再只对排在最前的至多 8 台做完整试算（与部署页自动放置相同的预览：估算、调度器对该节点账本的判定、
模板的硬件约束），取第一台放得下的。池再大，一轮的代价也只是这几次试算：1000 台节点、3000 个实例时一轮约 80 ms。

排序先看「看上去还有空卡」（按醒着的实例占用估算，只决定先试谁，不决定放不放），再看放置策略：
`spread`（默认）先选本部署副本最少的节点，`binpack` 先选剩余空卡最少但放得下的节点；然后是模型就近
（已有模型文件 > 正在下载 > 没有）、曾经跑过本部署的节点，最后 `spread` 下按空卡多少、再按节点 ID 定序。
本轮试算拒绝过的节点在 2 分钟内排到最后，所以池里排在前面的节点都放不下时，下一轮会试下面的，而不是反复试同几台。

**永远放不下的在请求时拒绝。** 创建单机部署时，服务端把候选池里的节点（不论是否在线）按硬件规格
（厂商、CPU 架构、每张卡的型号/显存/算力、能否承担服务流量）分组，每种规格挑一台按「空载」试算：
卡全部视为空闲且在场，不占磁盘。没有一种规格放得下就返回 400 `DEPLOYMENT_NEVER_FITS`（带候选节点数、
规格数和一台节点的拒绝原因：优先取模板 GPU 要求接受其卡的第一台，例如显存不够时给出所需与可用显存；
没有一台的卡符合模板要求时才取第一台，原因是卡不符合模板，不论卡不符合的节点排在什么位置）；只是「现在」放不下（卡被占、卡暂时不健康、磁盘暂满、节点离线）的照常创建并等待。
1000 台节点若只有三种规格，就只试算三次。扩容不再单独检查：形状与候选池在创建时已经检验过。

多机和 PD 部署已经写明每个 rank 的节点，创建时只读这些节点，逐个 rank 做同样的空载试算。有一个 rank 放不下就返回 400 `DEPLOYMENT_RANK_NEVER_FITS`，带节点、rank、原因，PD 还带角色，避免一组永远起不全、已启动的角色却一直占着卡。同样，只是现在放不下的照常创建并等待。

**手动选定整卡。** 目前只有单副本部署支持超预算放行。用户选定该副本所需的全部独占卡后，预计启动显存超过预算时就只给出 `PLANNING_MANUAL_GPU_STARTUP` 警告。**超出多少都不设上限，即使估算超过卡的物理显存也只警告。** 有些引擎放在主机内存的权重，服务端无法准确估算。用户自行判断能否启动，实际显存不足时引擎仍可能启动失败。评估和创建返回每卡估算值和该组最小的实际预算。控制器按此规则调度时，每个获准实例记录一条事件，重启沿用原选卡和启动参数。

单机和普通多机通过 `placement.gpus` 选卡，多机在各节点使用相同的卡号。PD 在各角色的实例及其跟随节点上分别指定 `gpus`。多机和 PD 的警告标明节点和从 0 开始的 rank，PD 还标明角色。常规部署已声明并行度时，每节点需要 TP × PP × DP ÷ 节点数张卡，PD 按各角色的 TP × PP 和该实例的节点数计算。EP 不额外乘卡数，SGLang 的 DP attention 在 TP 组内划分。未声明 TP 时按调度器实际尝试的组大小判断。单机多选的卡作为候选池，调度器从中挑选的子集仍须满足预算。只选节点或回传 `gpu_indexes` 也不会放宽估算检查。

模板放置规则明确声明的每卡显存需求是硬性条件。dGPU 配额、按显存共享、设备健康、占用、休眠残留和并行拓扑的检查也仍然有效。

整卡部署时，`gpu_memory_utilization` 设置的是每卡预算。以 32 GiB 卡和每卡 7.5 GiB 权重为例，设为 0.2 只有 6.4 GiB，权重已超预算；设为 0.3 有 9.6 GiB，权重放得下，但预计启动共需 11.9 GiB。由调度器选卡时，遇到这类整卡预算不足，评估会给出 `gpu_memory_utilization` 失败检查，创建时同一种硬件配置的节点池返回 `GPU_MEMORY_UTILIZATION_TOO_LOW`。`weights_fit` 表示预算能否容纳每卡权重。调高比例后重新评估即可查看新预算。

vLLM 的 `cpu_offload_gb`（或参数里的 `--cpu-offload-gb`）按卡从权重分片中扣除，调度和部署页用同一个结果。vLLM 只卸载解码层，词嵌入和输出头始终在显存里，因此扣除后不会低于这部分的大小，按词表和隐藏维度计算。以下情况不扣除：自定义引擎命令；模板已声明 `runtime_weight_bytes`；模型配置里没有这两个维度，或带视觉、音频塔；参数里还有 `--cpu-offload-params`（只卸载指定的参数）或 prefetch 后端（`--offload-backend prefetch`、`--offload-group-size`，此时 vLLM 不看 `--cpu-offload-gb`）。

DeepSeek V4.1 的 Engram 表放在主机内存时，表的大小从权重里整块扣除，其余权重再按 TP × PP 切分。大小由模型配置的 `engram_num_embeddings`（各层行数）和 `engram_head_dim`（每行宽度）算出：每个值 1 字节，每 32 个值另有 1 字节缩放因子。DeepSeek-V4.1-Flash 的表共 188.8 GiB，约占权重的 40%。只有启动参数明确写了表放在主机内存才扣除：vLLM 的 `--engram-config` 写 `cpu_offload: true`，SGLang 的写 `placement: cpu`。自定义引擎命令、已声明 `runtime_weight_bytes` 的模板、配置里没有这两个字段的模型不扣除。vLLM 会把每个 TP rank 分到的专家维度（`moe_intermediate_size` ÷ TP）补齐到 128 的倍数，扣除 Engram 表时同时计入这部分：DeepSeek-V4.1-Flash 的专家维度是 2304，TP 2 不需要补齐，TP 4 每卡权重多约 11%。配置里没有 `moe_intermediate_size` 时，vLLM 部署也不扣除。

整卡部署有权重放在主机内存却没有扣除时，部署页提示估算可能偏高；vLLM 在 NVIDIA 和 AMD 卡上默认把 Engram 表放在主机内存，参数没提 Engram 时也有这条提示。

其余情况下，每卡显存需求按已登记模型的磁盘权重大小估算，所以用其他方式把权重放到主机内存、或加载时量化的引擎，会被估算误拒。拒绝原因是估算本身（`no_fit`，模板没有声明显存，且这个估算连一张空卡也放不下）时，`DEPLOYMENT_NEVER_FITS` 和评测的节点原因带 `memory_contract_hint: true`，界面提示：模板可以用 placement 解析器声明引擎的实际每卡显存。写法见[引擎实际显存低于估算时](../reference/inference-catalog-spec.md#引擎实际显存低于估算时offload加载时量化)。

改节点条件（部署详情里「节点条件」旁的「编辑」，即 `PUT /deployments/{id}/requirements`）做同样的检查，
试算用部署已保存的配置——与控制器试算候选是同一段代码（`planning.DeploymentLaunch`）；新条件下控制器
忘掉对旧池的拒绝记忆，下一轮立即按新池挑节点。厂商随镜像固定，不能改。

一台节点也放不下时副本等待，不落库、不占卡，事件 `DEPLOYMENT_UNSCHEDULABLE` 给出原因：池为空时是
`pool_empty`（节点总数、不满足条件的、离线的，以及一条不满足的具体原因），池里都放不下时是 `pool_no_fit`
（候选数、试了几台、最合适的那台及其被拒的完整原因）。池里没有直接放得下的节点、但有节点在共卡的部署让卡后放得下时，原因是 `waiting_for_yield`，见[新部署怎样放到共用的卡上](../how-to/scheduling-center.md#新部署怎样放到共用的卡上)。

等节点的副本靠节点变化重新尝试：节点上线、改标签等变化立刻让所有部署重新调度；每台 agent 每分钟一次的例行状态上报
（空卡、磁盘、镜像、卡的健康）则由控制器每 2 秒合并处理一次，只重新调度还没安定的部署（有副本在等节点或正在启动、
停止中、多机或 PD），副本数齐全且都在运行的部署不受打扰；
刚找过一轮、一台也放不下的部署 20 秒内不再被例行上报触发（节点上线、改标签、
改节点条件、它自己的实例变化仍会立即重试），免得大量等待中的部署把控制器占满在重复同样的拒绝上。

1000 台节点时这类上报每秒约 17 次，逐条全量重调度会让控制器
一刻不停地重排整个集群。

**停止调度与驱逐。** 维护一台节点（升级驱动、换卡、下架）时先在节点页「调度与驱逐」里停止调度：候选池把它单列为
「已停止调度」，不再往上面启动新副本（手动放置的多机、PD rank 指定了它时也等待，原因 `node_cordoned`；自动放置的在副本要启动时换节点，见[多机推理](../how-to/multi-node-inference.md#自动放置与手动放置)），已有副本照常服务。

驱逐还会
把候选池放过来的副本迁走：每个部署一次迁一个，先在别的节点起好替代副本（池里多放一个），替代副本运行后原副本才进入排空、
处理完在途请求后退役，所以服务副本数不会低于驱逐前；池里放不下时原副本留着继续服务，原因照常显示。

多机与 PD 的副本同样先起后切：替代副本选同计算网络、同 GPU 架构、卡空闲的节点，运行后放置才改写过去，旧副本再排空；
没有节点可去时留在原处继续服务。钉在这台节点上的单机部署不会被驱逐迁走，可以改它的节点条件，或「强制驱逐」立即撤下
（不等替代，在能放的地方重建，不计入重试次数）。恢复调度后等待中的副本立即重试。

副本的位置不受之后的变化追溯：节点标签、换卡、网络变化只影响之后启动的副本，正在跑的副本不迁移；
副本失败后按上面的规则在池里重建；副本所在节点离线超过部署的重调度等待时间（默认 10 分钟）时，单机副本由池补位，多机与 PD 副本只换失联的 rank，都不消耗重试次数，见[节点失联重调度](../how-to/node-failover.md)。缩容时 `spread` 先去掉
副本最多的节点上的副本，`binpack` 先去掉副本最少的节点上的，未就绪的副本始终最先去掉。
固定 GPU 序号（`placement.gpus`）只在部署被钉在恰好一台节点时生效，否则由调度器在落点上选卡。

准入判定只有一处实现（`GPU.UsableFor`）：planner 用它决定接受哪个候选，"为什么没有候选"的消息
也从同一次判定里取。没有任何候选时，报告的是**最省资源那个候选被拒的真实原因**（tp 不整除头数、
卡数不够、放置规则拒绝、显存不足），而不是另算一个"显存不足"的结论——后者曾出现"每卡需要 49.0
GiB、每卡可用 72.0 GiB"这种自相矛盾的提示。显存类结论只在显存确实成为瓶颈时给出，且数字来自
做出该判定的候选（异构节点取最小的合格卡）。模板的放置解析器拒绝的候选（例如 8 卡节点上
「只跑 8 卡」的配方拒绝 2 卡、4 卡）不算更省资源的方案，而是配方不会用的形状：只要解析器接受过
某个候选，报告的就是接受过的候选里的原因（例如 8 卡都放不下），全被解析器拒绝时才报它的拒绝理由。

显存利用率这类参数不再有"没设置时用什么"：部署创建时把表单字段、自定义参数和目录 spec args
物化成一份完整的启动配置（ADR 0020），估算、准入和 argv 组装都读这一份。落在 (0,1] 之外的
显存利用率是错误而不是回退——`scheduler.Request.Validate` 拒绝它，调度结果报
`invalid_request`，说明有调用方绕过了写入边界。

每卡显存需求由 internal/server/estimate 计算：按 tensor parallel 数把权重（含多模态 encoder 权重）和
多模态 encoder 的运行时缓存（pkg/estimate 按模型配置估算）均分到每张候选卡，再加上引擎的固定预留（见下文）；
权重字节本身由 modelmeta 从模型仓库文件清单/safetensors index 得出、作为参数传入，估算不解析权重。估算只按 tensor parallel 均分，不建模 pipeline parallel；多机部署里 PP 的取值和限制见[多机推理](../how-to/multi-node-inference.md)。
数据并行的每个副本各放一份权重，唯一的例外是 vLLM 开了 `--enable-expert-parallel`（或 `-ep`）
且 DP > 1：专家并行组是 TP × DP，路由专家分散到所有副本上，一个副本的卡只放非专家部分和自己那份
专家。这时一个副本按「权重 × (10% + 90% ÷ DP)」估算再按 TP 均分，其中 10% 是假定的非专家占比
（实测的大 MoE 都在它之下，如 DeepSeek-V3 约 3%、Amazon Ergo 约 8%，所以略偏保守）；磁盘准入仍按
完整权重计。非专家部分更大的模型会被略微低估，模板可以用放置解析器声明实测的每卡显存。

每 token 的 KV cache 字节不由配置推算：它取决于引擎怎样布局缓存，config.json 写不出来，各引擎的计法也可能不同。推理目录按引擎分别记录引擎自己算出的 `kv_bytes_per_token`
（按 2 字节元素宽度记录，由 scripts/estimate-calib/kv_layout.py 生成），部署的 KV dtype 宽度不同时按比例换算；KV dtype 为 `auto` 或空时按计算 dtype 换算。

估算的输入形状来自 pkg/modelconfig。同一个架构事实在各仓库写法不同，读取时就统一：层数/头数
（num_layers、decoder_layers）、注意力的嵌套位置（text_config、llm_config、talker_config、
language_config）、混合层型（layer_types、layers_block_type、hybrid_override_pattern、
linear_attn_config）、MLA 的秩、Mistral 原生 params.json 的字段名，以及 config.json 里
Python 写出的 Infinity/NaN。多堆栈文档（Qwen2.5-Omni 的 thinker/talker）先选定一个堆栈再补齐，
避免把 talker 的 head_dim 混进 thinker。

声明 `kv_cache: false` 的模型（扩散、纯编码器）得到"没有 KV cache"这一确定结论，与"还没有记录 KV 字节"
区分开。

预制模型的形状随目录下发（见 `docs/reference/inference-catalog-package.md`），因为模板部署
不注册模型、受限仓库服务端也取不到；用户自行注册的模型仍以抓取到的 config.json 为准。

引擎的固定预留只在一处计算（internal/server/estimate 的 `ReserveBytes`），调度器、GPU 账本和部署表单都读这个值。
预留由基数加一项驱动保留组成。基数：引擎在 profile 里声明了自己的预留（`deploy.Profile.ReserveBase`，如 SGLang）时用声明值；
没有声明的按实测的 vLLM 取值——开启 CUDA graph 时，Turing/Ampere/Ada 及更早的架构 1330 MiB，其他架构
（Hopper、Blackwell，以及未测量的架构和非 NVIDIA 厂商）4300 MiB；关闭 CUDA graph 时分别为 410 MiB 和 1540 MiB。
驱动保留是进程申请不到的一段显存，按 768 MiB × 显存利用率计入，声明了 `ReserveBase` 的引擎同样要加。
Apple Silicon 不加驱动保留：有声明用声明值，没有声明按 2560 MiB。测量数据与脚本在 scripts/estimate-calib/。

综合单卡启动估算与 dGPU 物理卡记账（详见 [dGPU 调度记账](dgpu.md#调度怎么算一个-dgpu-实例)），不同部署形态的每卡显存组成公式如下：

$$
M_{\text{full}} = \frac{M_{\text{weights}} + M_{\text{mm}}}{\text{TP}} + M_{\text{KV}} + M_{\text{reserve}} + 768 \times u \quad (\text{MiB})
$$

$$
M_{\text{dGPU,NVIDIA}} = Q_{\text{limit}} + 512\text{ MiB}, \qquad M_{\text{dGPU,other}} = Q_{\text{limit}} + M_{\text{reserve}} + 768 \times u \quad (\text{MiB})
$$

- **整卡部署（\(M_{\text{full}}\)）**：权重与多模态缓存按 \(\text{TP}\) 均分 + KV Cache + 引擎固定预留基数（`1330` 或 `4300 MiB`）+ 驱动保留（`768 × util MiB`）。
- **NVIDIA dGPU（\(M_{\text{dGPU,NVIDIA}}\)）**：物理卡记账 = dGPU 显存上限 \(Q_{\text{limit}}\)（内部需覆盖权重、KV Cache 与引擎开销）+ CUDA context 预留（`512 MiB`）。
- **非 NVIDIA dGPU（\(M_{\text{dGPU,other}}\)）**（昇腾、PPU、海光、AMD）：物理卡记账 = dGPU 显存上限 \(Q_{\text{limit}}\) + 完整引擎固定预留基数（`4300 MiB`）+ 驱动保留（`768 × util MiB`）。

下图以上文每卡 `7.5 GiB`（`7680 MiB`）权重为例，配合示意性 `2048 MiB` KV Cache 预算、`gpu_memory_utilization = 0.9`（驱动保留 `768 × 0.9 ≈ 691 MiB`）且开启 CUDA graph，直观对比整卡、NVIDIA dGPU 与非 NVIDIA dGPU 的显存组成：

```echarts {height="340px"}
title:
  text: "每卡显存组成与 dGPU 记账示意（MiB，CUDA graph 开启，util=0.9）"
  left: center
tooltip:
  trigger: axis
  axisPointer:
    type: shadow
legend:
  bottom: 0
grid:
  left: 64
  right: 24
  top: 56
  bottom: 56
xAxis:
  type: category
  data:
    - "整卡 (Ampere/Ada)"
    - "整卡 (Hopper/非NVIDIA)"
    - "NVIDIA dGPU"
    - "非 NVIDIA dGPU"
yAxis:
  type: value
  name: "MiB"
series:
  - name: "权重 / TP (7.5 GiB 例)"
    type: bar
    stack: mem
    data: [7680, 7680, 7680, 7680]
  - name: "KV Cache (示意预算)"
    type: bar
    stack: mem
    data: [2048, 2048, 2048, 2048]
  - name: "引擎固定预留 (1330 / 4300)"
    type: bar
    stack: mem
    data: [1330, 4300, 1330, 4300]
  - name: "驱动保留 (768×0.9)"
    type: bar
    stack: mem
    data: [691, 691, 0, 691]
  - name: "CUDA Context (512)"
    type: bar
    stack: mem
    data: [0, 0, 512, 0]
```
server 侧还按加速卡 arch family 判断 bf16/fp8/fp4 支持（硬件 dtype/量化矩阵）。模型盘可用空间取 agent 上报的 models path usage，不使用根盘总量。未知或非法数据按
unknown/0 处理，避免过度承诺。

运行时磁盘只在镜像确实需要拉取时预留：agent 实时 inspect 确认目标节点已缓存该镜像时不再扣
镜像大小，缓存状态未知（agent 离线或超时）按未缓存保守处理。

模板以 `dirs` 声明托管的可写目录时，存放托管目录的磁盘（agent 上报的 `managed_dirs`）须放得下声明的上限之和、KV 磁盘层的上限（两者是同一种托管目录）与磁盘保留空间，与模型目录或运行时镜像目录同盘时再计入待下载的权重与待解压的镜像；不足以 `insufficient_managed_dir_disk` 拒绝（[托管的可写目录](../reference/inference-catalog-spec.md#dirs托管的可写目录)）。

并行度是运行时事实：普通 spec 根据分配卡数推导 tp；多机或特殊拓扑由 args 显式表达。这样
目录不重复存储会与真实 GPU 集合冲突的 tp/nodes，也让预览和实际 controller 共享 ResolveLaunch。

