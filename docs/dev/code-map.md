# 代码地图

`CLAUDE.md`「架构总览」只保留高价值的协议约束和一份「看代码看不出来的约束」清单；每个包做什么的
逐包说明放在这里。想知道某个目录/包的职责，先看这一页；想知道为什么某处这样设计、什么是唯一产地、
哪里禁止什么，回 `CLAUDE.md`。

阅读下文时，几个反复出现的说法可以这样理解：

- **装配根**负责创建各模块、传入依赖，并安排启动和关停。
- **对账（reconcile）**：比较期望状态（desired state）与实际状态，并推动实际状态向期望状态收敛。
- **unit** 是可独立调度、启动、失败、重试与扩缩的一份服务副本；单机副本只有一个 rank，多机副本包含 leader 和 follower。PD 分离中的 P（prefill，预填充）与 D（decode，解码）各自按副本管理。
- **叶子包**位于依赖关系的底层，供上层复用基础能力；各包允许依赖哪些模块，以对应条目的说明为准。
- **唯一产地**指一类规则、类型或计算只在指定位置定义或实现，其他模块共用它。

节点、部署、PD 分离等领域术语的完整定义见 [`CONTEXT.md`](../../CONTEXT.md)。

## server 侧（`internal/server/`）

- `app`：装配根（config/store/bus/hub/HTTP 接线、启动与优雅关停、accesslog、admin bootstrap）。扩展模块的契约（`Extensions`、`Module` 及可选的 `Migrator`/`Initializer`/`Service`、`Host`）在 `extensions.go` / `extension_host.go`，`New` 只调一次 `startExtensions`（`extension_start.go`），`Run` 的后台循环与模块服务都登记在 `businessWorkerPlan`（`business_workers.go`）一张表里，每项声明归属：只在 leader 上的随领导任期启停，每个成员上的随业务代际运行（[ADR 0109](../adr/0109-member-serving-state.md) 决策 2 末段）；见 [扩展点](extensions.md)。
- `cli`：server 命令行（子命令分发、`serve` / `migrate` / `reset-password` / install 与 upgrade / expose / support-bundle 的参数解析与执行）；`cmd/gpuworks` 只调用 `cli.Main`，单独构建的服务端经 `cli.Options` 带入版本名、扩展模块、发布通道与安装钩子并追加子命令，不得与内置子命令重名。
- `api`（+`api/dto`）：REST 层，按域拆分为数十个文件，DTO 与 entity 严格分离；部署创建/评估委托 `deployment`，handler 只做解码与映射；`auth` JWT 登录鉴权，以及动作的封闭词汇（`action*.go`，ADR 0101：每个动作的名字、范围与级别）；核心路由到动作的表在 `api/route_actions_table.go`，不带动作的路由清单在 `api/route_actions.go`。
- `hub`：agent 会话管理、desired state 推送（含来源规则、代理、同步组成员与凭据，凭据只随 state.sync 下发）、server_dial。
- 拉取设置（ADR 0048、[ADR 0050](../adr/0050-model-pull-sources-and-proxies.md)）：规则（镜像规则与模型站点规则同表，种类由 `match` 是否带 `http(s)://` 决定）、代理、同步组、凭据带类型的表在 `store`（迁移见 `migration_pull_settings.go`），API 在 `api/pull*.go`。

  `planning.PullCandidatesFor` 是启动、期望状态重放、镜像页拉取、多机预拉取共用的唯一镜像候选入口；`planning.PullSettingsFor` 取一台节点适用的规则与代理，模型文件任务的候选（`PlanModelFileTasks`，hub 重放与 controller 推送共用）和 server 自己读元数据的候选（`ServerFetchCandidates`）也由 `planning` 一处算出；`controller/image_acquisition.go` 决定节点缺镜像时是否从同组节点复制，并在内存里记节点对的 3 小时冷却。
- `store`（含 `store/pstate`、`store/zstack/cloud`）：GORM entity + 版本化迁移（`schema_migrations`），SQLite（glebarez 驱动，全仓统一，勿混用 modernc）；`store/zstack/cloud` 存 ZStack Cloud 宿主机快照与依赖检查。单独构建的服务器所加模块的表走 `OpenWith` 的命名空间迁移：每个模块一个命名空间，步骤与标记同一事务记入 `namespace_migrations`（只在传入迁移集时建表），所建对象必须带该集的表名前缀，核心表不用保留前缀 `ee_`；本构建不认识的命名空间只告警，模块经 `ExtensionTables` 读写自己的表。
- `controller`：每资源一个 reconcile 文件，手写 workqueue（`workq.go`，不引 client-go）。部署不分形态走同一套 unit 对账（`units.go` / `unit_launch.go`，ADR 0029），PD 专属的启动与漂移检查在 `pd*.go`。总线事件只把变化记进 `event_routes.go`，每 250 ms 按依赖入队：节点事件入队在该节点上有实例的部署，模型文件事件入队用到该模型的部署，节点存储状态变化只入队未稳定的部署，读失败或对象已不存在时退回入队全部部署；节点状态另走 2 秒一次、带池退避的合并（`node_status.go`）。
- 多机与 PD 的自动放置（[ADR 0057](../adr/0057-units-placed-by-writing-the-pick-back.md)）：`planning/unit_choice.go` 挑节点（`ChooseReplicaNodes`、`ChoosePDUnits`，建立在 `SuggestUnitGroups` 的分组上），`planning/unit_trial.go` 是 API 与 controller 共用的单元试算；`api/deployments_auto_units.go`（创建与评估时补节点）与 `deployments_auto_scale.go`（按副本数扩缩、PD 增加单元）、`deployment/placement_mode.go`（`PUT /placement-mode` 的规则）；`controller/unit_auto.go` 在单元要启动时只换放不下的 rank（复用换节点的候选与写回），`controller/pinned_cards.go` 给手动钉卡被占的 PD 单元与单机副本写 `pinned_gpus_unavailable`（占卡者只在写入记录时读取）；`store/units_auto.go` 是 `deployments.units_auto` 列的迁移与写入。
- `netplan`：纯叶子包（只依赖 `proto`），节点网络的唯一决策处：角色 / 类型词表、按挂载与网卡清单解析每个节点每个角色走哪张网（RDMA 网络的 HCA 与 bootstrap 推断在 `rdma.go`）、管理网兜底、多机组共享的参数网络、两节点间的存储同步路径、能否承载服务、服务转发地址。
- `network`：网络服务，核心流程询问“某角色走哪张网、哪个地址”的唯一入口；store 行 → netplan 模型的唯一转换（`convert.go`）；网络、挂载与管理网角色的校验和变更；网络内部测试的用例（`Tests`：判定、估算与记录一次测试请求，只依赖窄接口，拒绝带 `Kind`，由 api 映射成 HTTP 状态；`ReadTestRun` 解读已存的结果），测试由 controller 执行。

  网络目录经 `Catalog` 注入：`StoreCatalog` 为库里全部网络，`ManagementOnly` 不声明任何网络、一律走管理网与 agent 隧道；`app` 创建唯一实例分给 hub、controller、proxy 与 api。`nettest`（网络内部测试编排）与 `servingdial`（服务网络转发拨号）是它的周边叶子包。
- `parallelism`：叶子包，部署并行度（全局 TP、PP 与节点数）及每节点卡数换算的唯一实现；planning 从 placement 构造它，scheduler 按它定分组大小、权重分摊与头数整除。
- `nodelabel`：叶子包（只依赖 `accelerator`），节点标签的词表：保留域 `gpuworks.ai/` 与系统标签键（清单在 `SystemKeys`，生成在 `planning.SystemLabels`）、人写标签的校验 `ValidateWritten`（节点标签与按标签加载网络共用，拒绝保留域）、部署节点条件的校验与归一 `NormalizeRequirements`（系统键只认 `SystemKeys` 里声明的，值去重排序）。store 与 planning 都依赖它，彼此不必互相依赖。
- `kvbackend`：叶子包，KV 卸载后端目录（按引擎划分的描述行：默认行、厂商白名单、是否外部、替代的原生键、保留它的 PD 角色、拓扑上限，ADR 0069），只依赖 `accelerator`、`engines`、`pdmode`，无 `init()` 与包级变量；`deploy/kv_backends.go` 据此发布选择键与 `kv_backends`，`deploy/kv_offload.go` 做互斥与门禁，`deploy/kv_render_vllm.go` 渲染、`kv_compose.go` 合成 `--kv-transfer-config`。
- `pdmode`：叶子包，PD 分离模式目录（引擎、角色、连接器、线协议、TP 规则、端口、传输），PD 规则的唯一产地；`planning/pd*.go` 据此校验 `placement.pd`、给出 PD 的 unit 与部署状态（实例与 unit 的对应由所有形态共用的 `planning.MatchUnits` 推导），`deploy/pd.go` 按角色注入连接器与环境，`controller/pd*.go` 提供 PD 的启动参数与漂移检查，`proxy/pd*.go` 做两阶段路由与降级。
- `healthcheck`：部署的健康检查，每分钟给开启的部署经网关发一个最小请求（`proxy.Proxy.Probe`，不记账），最近 10 次结果只在内存里；上次在没有就绪副本时得到的结果，副本恢复后约 10 秒内再检查一次（就绪与否问 `proxy.Proxy.ServesNow`，只读内存）；由 `app` 接线与提供部署列表。
- `pdverify`：PD 交接自检，逐个 prefill 实例经网关做一次内部交接并判定传输方式，结果写实例时间线；由 `app` 接线。
- `scheduler` / `planning` / `estimate`：调度管道（filters → GPU planner → scorers）+ schedule_explain；显存估算：`pkg/estimate` 只放模型侧硬件事实（dtype 每元素开销、多模态 tower 运行时缓存），server 侧 `estimate` 是其门面，把 model config + 参数算成 VRAM breakdown（部署表单/详情）与 scheduler 请求输入，另含 dtype 硬件矩阵；模型 config.json 解析在 `pkg/modelconfig`。休眠、让卡与定时副本数的规则在 `planning` 里各有唯一实现，API、自动化与驻留仲裁共用，客户端不重复：`sleep_level.go`（`ResolveSleepLevel` 定一次休眠落在 L1 还是 L2，`OrderSleep` 检查资格、定级别并写休眠指令，运维休眠、定时计划、自动休眠、让卡与让位唤醒都经它）、`replica_schedule.go`（定时副本数的范围与拒绝原因 `ReplicaBounds` / `ScheduledReplicasRefusal`，以及汇总成部署 DTO 的 `schedule_capabilities` 的 `ScheduleCapabilitiesOf`）、`replica_scaling.go` / `replica_scaling_units.go`（`Scaling`：多机与 PD 副本的增减，处理器和自动化的定时副本数都走它）、`yield_eligibility.go`（部署能否设出让策略的唯一判定，设置接口、创建和部署 DTO 的 `yield_policy_eligible` 共用）。
- `sleep`：sleep/wake 策略叶子包（按模型参数量与卡数估算每实例的睡眠残留、L1 主机内存余量、资格判断、唤醒准入），不读 store；调度账本和 API 只负责提供快照、持久化与错误映射。agent 在实例独占卡时实测残留（`internal/agent/engine/sleep_residue.go`），测不到则回退估算。
- `automation`：调度分析的执行者，评估器按 10 秒 tick 执行定时计划与唤醒等位，驻留仲裁在让卡到期时（闲置时间满、一轮服务结束、等待完成的上限到）由一个定时器触发，只通过 `Source` / `Actions` 接口读写，动作经与 API 相同的生命周期锁；由 `app` 接线（`automation_adapter.go`）。
- `yieldpolicy`：叶子包（仅标准库），部署的出让策略（`never` / `idle` / `timeslice` / `anytime`）及其参数的唯一产地：取值范围、默认值与归一、让卡规则 `Yields` 与让卡条件 `TermsOf`；store（列值）、网关（唤醒时请求最多等多久）、放置与驻留仲裁（谁可以让谁休眠）共用，见 [出让策略](../explanation/service-levels.md)。
- `deploy`：引擎参数组装、instance 状态机（含 `optimizing`、sleep/wake；状态枚举定义在 `internal/proto`）。
- `deployment`：部署用例层。创建、克隆与评估一个部署（请求类型与调用方 `Caller`（租户与属主账号）进，部署行、预览或 ProductError 出；服务端建出的部署只来自创建与克隆两个用例；`Kind` 区分请求错误、集群当前状态的冲突、对象不存在、整台 server 的限制、外部站点没有给出可用回答、站点明确没有要注册的仓库或版本与服务端故障，api 映射成 HTTP 状态）、定时计划的增删改查与校验（`Schedules`，只依赖 store 的窄读写接口）、就地修改 dGPU 配额（`DGPUQuotas`，显存上报与能否放下的检查由调用方传入）、修改不需重启的单项设置（`SettingChanges`：路由策略、健康检查、tokenize 开关、节点失联重调度、让出策略与放置方式）、调整副本数（`ReplicaChanges`，单机按数量、多机按列出或由平台挑选的单元）与 PD 各角色的单元（`PDChanges`；两者的单元挑选与写入规则在 `planning.Scaling`，与自动化共用）、启动、停止与删除（`Starter`、`Stopper`、`Deleter`，强制删除在记录删除后尽力重新同步相关节点并释放托管目录）、重启（`Restarts`，滚动或一次全部；`CheckRestartStorage` 判断重启后的实例能否读到模型，编辑与单实例重启共用）、操作员的休眠与唤醒（`SleepOrders`，按部署、PD 角色或单个副本下单，含等待显存、让其他部署让出、解除保持与结束等待；休眠资格与唤醒准入的规则在 `planning`，与自动化共用，顺序锁、唤醒观测与主机内存由调用方传入）、两个只读用例：部署的候选节点（`Candidates`，按 controller 的分类逐节点给出状态与原因，分页）与多机部署新增副本的节点建议（`UnitSuggestions`，每个 rank 试排但不写入，见 `LaunchTrials`）、试探与新建存储（`StorageProber` 在指名的或最早接入的在线节点上试挂一个存储定义，不保存；`StorageCreator` 先试挂共享存储，挂不上不保存，写不了则存为停用，保存后请求相关节点重新同步，不等待；定义的规则 `ValidateStorage`、`ValidateSubmittedMountOptions`、`ValidateStoragePaths`、`StorageTargets` 与修改存储共用，禁用目录由调用方传入）、删除存储（`StorageDeleter`，连同别处没有副本的模型一起移除记录，之后尽力撤下本控制面的心跳并重新同步相关节点）与共用一个存储的控制面（`StoragePeers`，删除共享存储上的模型文件共用）、清空 `nfs_cache` 存储的节点缓存（`StorageCacheClearer`，逐节点占住淘汰预留，只删可淘汰的文件与尚未确认的删除，节点确认后才移除记录；单个节点或文件失败计入结果，不中断其余）、删除节点（`NodeDeleter`，先预读占用节点的部署与实例，占住该节点的缓存淘汰预留直到结束，经 SSH 卸载 agent 后再由删除事务重新判定并移除记录；强制删除与 Kubernetes、Slurm 节点不卸载；SSH 卸载由调用方传入；随节点删除的部署经 `ReleaseManagedDirs` 释放托管目录，删除模型共用）、驱逐节点（`NodeEvictor`，只对已停止调度或驱逐中的节点；节点上每个副本的 leader 逐个单独写入排空，中途失败时已撤下的不回退，各记在所属部署自己租户的时间线上；实例与副本的匹配由调用方传入）、列出节点上仍在运行的实例与驱逐对它们的处理（`NodeReplicas`，驱逐时附带最近的调度反馈与失败的替代；会话状态与失败原因的呈现由调用方传入）、注册模型（`ModelRegistrar`：从公共仓库注册（`Repository`，已注册的身份与站点明确没有的仓库被拒绝，后者可强制；没指定版本时钉到站点解析出的提交）、按推理模板的权重来源快速注册（`Quick`，不等来源，之后由调用方在后台跑 `FillFacts` 补元数据）、从 HTTP 目录注册（`Directory`，同一来源 ID 换了地址时只有权重字节数相同才沿用原记录；目录怎样读取、读多久由调用方传入））、修改本地与 HTTP 目录模型的来源 ID（`ChangeModelSourceID`）、重新读取已注册模型的元数据（`ModelRefresher`，从模型的来源或取浏览器读到的内容，读来源与图标文件由调用方传入）及与注册共用的规则：读到的哪些事实替换已存的（`ApplyModelMeta`、`ApplyBrowserMeta`）、来源什么都没给出的原因（`ModelSourceNotice`）、可编辑 API 契约只在注册时填一次（`SeedModelContract`）、推理模板与加速卡的匹配（`FilterTemplates` 按条件筛选模板及其可用档位，`DetectedTemplateSupport` 给出已探测到的卡对应的首选引擎与告警，`OnlineCardsIn` 取一个节点或在线卡池里参与判断的卡，会话状态由调用方传入，`ResolveChip` 解析自定义关注芯片；只读，与部署选档共用 `chipmatch`）以及部署的读模型（`StoreRows`/`ListRows` 行查找、`EffectiveState`/`EffectiveStates` 部署展示状态的唯一推导，列表、监控中心与批处理共用、`ModelPreparation` 模型准备观测）。不依赖 `net/http` 与 `api`（`make check-architecture` 守护），api 的 handler 只做解码、调用、映射；自动化、批处理、MCP 复用同一实现。编辑部署、修改存储与评测执行器尚在 api，按组迁入。
- `proxy`：`/v1` OpenAI 兼容反代 + API key；睡眠实例返回 503。PD 交接在 `pd_sequential.go` / `pd_concurrent.go`，请求的 prefill 阶段（实例、等待、prefill 实例自报的排队与 Prefill、降级原因、`pd.prefill` span）由 `pd_stage.go` 记下，进请求记录与在途表。 网关不持有 store、不订阅事件总线、不导入 hub：它读写所经的接口在 `proxy/plane`（路由行快照 `Snapshots`、请求路径上的查找 `Lookups`、回写 `Reports`、需要控制面的调用 `ControlPlane`），本进程的实现在 `proxy/storeplane`（store 与总线之上，隧道经 hub），由 `app` 接线；行类型是 `proxy/plane` 自己的纯值类型，由 `storeplane` 从 store 的实体转换，网关不导入 store。
- `inferenceapi`：稳定的推理操作词表与 Contract（openai.chat/embeddings/rerank 等），被目录、部署快照、proxy、Playground 共享。
- `aihelper`：AI 助手的 agent 循环（流式、并行工具、步数预算）、任务种子与已知故障表；工具以提问用户的身份在进程内读本平台 API（`APIReader`，由 `api` 按请求提供，复用同一路由与鉴权）：`cluster_overview`、`search_api`（目录 `apidocs_gen.go` 由 `docs/reference/api.md` 生成并由测试守护）、`call_api`（jq、条数与长度上限、敏感字段脱敏、时间换算）、`search_metrics`；不可读的 GET 路由及原因在 `apiread.go`。`app/aiservice.go` 组装每次请求。

  已知故障规则表 `signature.go` 与种子上下文 `seed.go` 是纯函数。server 侧任务（实例诊断、模型适配、调度不上、节点健康、自由提问）的上下文组装在 `app/aitasks.go`、`app/aicontext.go`，工具实现在 `app/aitools.go`，前端常驻侧边栏在 `ui/src/assistant/`。

  估算器负责产生数值；OpenAI 兼容 LLM 在预组装上下文上跑只读工具 agent 循环。未配置 LLM 时，规则命中与适配表仍可用。

  同一套工具经 MCP 对外提供：协议在叶子包 `mcp`（JSON-RPC、版本协商、方法分发，不认识调用者与工具），`api/mcp.go` 只做开关、限流并以调用者身份运行工具（`aihelper.Tool.Run`，与助手的 agent 循环同一份调用、报错与截断）。鉴权用平台 API 令牌（`api/platform_tokens.go`）：`managementAuth` 识别会话或令牌，令牌范围由路由声明（`sessionOnly`、`readTokensRead`，见 `api/auth.go`）；校验结果在 `store` 里短时缓存，吊销即失效。
- `provider` / `provision`：云厂商（`provider/all` 汇总注册 `provider/aliyun`、`provider/digitalocean`、`provider/runpod`、`provider/compshare`、`provider/autodl`、`provider/vast`、`provider/zstack/cloud`，另有测试辅助 `provider/testconn`）租机与 SSH 预检查/安装接入。`provider/hpc_cluster.go` 是云上 HPC 集群计算节点的规则（节点经集群条目接入、平台不开关机、不计入账号的实例，ADR 0075），`provider/hpc_listing.go` 是账号下 HPC 集群的实时列表（`HPCClusterProvider`，与托管 Kubernetes 的 `ClusterProvider` 并列，`GET /providers/{id}/hpc-clusters`）；阿里云 E-HPC 的识别和列出在 `provider/aliyun/ehpc.go`。`slurmboot` 渲染接入脚本，`setup.sh --check` 与 `provider/slurm_apply_plan.go` 是只检查不改动的那一遍。

  阿里云签 V3 请求、经云助手（`provider.ConnectionCloudAssistant`，一种不走 SSH 的连接方式）安装；`provision/connectivity.go` 是预检查里节点↔server 双向连通判断的唯一实现；`provision/install_input.go` 是安装入参规则（agent 拨号的 server 地址、server 拨入的监听地址、云端安装目录）的唯一实现，手工接入、SSH 安装、云厂商安装与修改节点 server 地址的接口共用。SSH 安装（Linux 与 Mac）都是上传 agent 与 `installscript.Script` 后运行它（`provision/install_script.go`，`install_command.go` 生成 curl 与离线包两种手工安装命令），启动配置由脚本经 `gpuworks-agent configure` 记下，不在 provision 里另拼 systemd/nohup 启动命令。

  Vast、RunPod、CompShare 的驱动实现可选接口 `provider.ServerDialPortMapper`（CompShare 另实现 `provider.InstancePortMapper`，只对容器实例生效）（`provider/server_dial_ports.go`；各自的 `server_dial.go`，读实例已监听端口的 `provision.ListeningPorts`）：为 server 拨入的 agent 选平台已映射且空闲的 TCP 端口并记录公网地址，带外恢复也用它跟随被重新编号的端口。

  `provider` 的可选 `DriverFactory` 绑定应用级依赖，`InferenceNodeLifecycleProvider` 由驱动判断节点归属并提供生命周期处理。`provider/zstack/cloud/agent_install.go` 组织主机接入准备与共享 SSH 安装，`host_onboarding.go` 负责 Cloud 主机检查和初始快照；`provider/zstack/cloud/resourceclaim`（`Service`）负责所选 GPU 的占用、释放与核对，占用所需的查询、变更和核对接口由该子包维护；`provider/zstack/cloud/inventory` 保存发现、接入与占用共用的主机/GPU/容量类型，`provider/zstack/cloud/facade` 适配 ZStack Cloud 资源查询与预留接口，`cloud.Driver` 适配资源接口并组装服务；`provider/zstack/cloud/apiclient` 负责远端 API 通信。部署暂不做 CPU/内存累计预留，当前不启动定时核对任务，超时或中断后的自动恢复待实现。`app` 不引用具体厂商实现。
- `recovery`：独立 SSH 旁路恢复离线 agent（刻意放在 controller 外，SSH 可阻塞几十秒）。登录前先重读关联的云厂商实例（`endpoints.go`）：被平台重新编号的 SSH 端点与 server_dial 的映射地址在这里跟随，一个云账号的实例清单一轮内只读一次（30 秒缓存）。
- `requestdrain`：纯叶子包（仅标准库），一段服务期接纳的请求集合：撤下时先停止接纳，已接纳的请求在上限内跑完，再截断剩下的；还没开始回答就被截断的请求用所有者给的拒绝应答。哪些请求是会话、拒绝怎么答由所有者注入；控制面集群的业务代际用它做 5 秒排空（`app` 只装配）。
- `materialdigest`：纯叶子包（仅标准库），成员数据目录里信任根文件的摘要缓存：按（设备、inode、模式、长度、修改时间、状态改变时间）记下 SHA-256，路径逐级不跟随链接打开，前后 `fstat` 一致且路径重走仍是同一文件才记入；只收录准入集合里的键（发布者按开始顺序最新的一次读到的信任根条目），集合外的键由调用方自己读。后台重算者先补缺失与超过 2.5W 的条目，再按每轮字节预算重算到期的条目（首次在 [W, 2W]，之后每 2W），最多占两个读槽中的一个；资格确认遇到超过 3W 的摘要不当场读、给出无答复，HEAD 探针最多等 2 s。读用 1 MiB 缓冲并 `posix_fadvise` 顺序与预读；落后 2.5W/3W 时经 `Health` 报告。只信 ext4、xfs、btrfs、tmpfs。每份缓存属于一个成员的物料服务，服务停止时关闭（[ADR 0109](../adr/0109-member-serving-state.md) 决策 10 的修订）。
- `installscript`：agent 安装脚本 `/install.sh` 的唯一来源（叶子包），server 提供、SSH 向导上传、离线包内嵌的是同一份。
- `offlinepkg`：离线包 `/dl/gpuworks-agent.run` 的构建与服务（自解压 sh：三个平台的 agent + `installscript.Script`，server 启动后第一次被请求时构建，存进 `<data_dir>/offline/`，不含 token）。
- `tsdb` / `logstore`：内嵌时序库 + FTS5 日志检索。
- `tenantscope`：叶子包（不依赖本仓库），独立存储（`ux.db`、`stats.db`、`logs.db`、`metrics.db`）按租户回答时收的部署与 key 集合（`Deployments`、`Keys`）；只由 store 的租户句柄读出（`DeploymentScope`、`KeyScope`，[ADR 0099](../adr/0099-resource-ownership-classified.md) 决策 5），构造函数在 store 之外的调用由预算 `tenant_scopes_built_outside_store` 守住。
- `uxrecord` / `uxstore`：网关逐请求记录（叶子包，网关、请求存储与监控 API 共用）与它的存储：独立 `ux.db`，单写协程按 UTC 日分区写请求日志（`req_`，超出每秒预算时异常请求全留、正常请求抽样并记权重）、分布网格（`grid_`）与覆盖计数（`cnt_`，后两者按全部请求统计），保留按整日删表；请求表带 `trace_id`（不建索引，按时间窗经部署索引查找，见 `lookup.go`）。
- `requestid`：叶子包，请求 id（`r<8 个十六进制字符>-<序号>`），前缀每次进程启动随机生成，所以重启后与集群成员之间不重复。
- `logredact`：叶子包，把写进日志的 JSON 里的秘密字段换成占位符。
- `tracecontext`：叶子包，W3C Trace Context：解析 `traceparent`/`tracestate`、网关新起 trace 的时间有序 trace id、span id、按 trace id 低 56 位的比例采样；网关在 `proxy/request_identity.go` 为每个转发请求确立网关 span 并透传给引擎（ADR 0046）。
- `rollup` / `statsdb`：用量分析的长期统计（[ADR 0055](../adr/0055-long-term-statistics.md)）。`rollup` 是累加器：网关结束的每个请求（Token 用量、服务质量）、指标入库的每个 GPU 样本、每分钟一次的持有 GPU 快照（卡时）在内存里按小时累加，取出的是增量，写失败还回去。`statsdb` 是数据目录下独立的 `stats.db`：服务质量、GPU 利用、卡时的按小时与按天表、日汇总、按保留期分批删除、补算进度。Token 用量在主库（`store/usage_stats.go`）。`app/opsstats.go` 把三者串起来：定时写出、按天汇总、按数据保留设置（`store/data_retention.go`）清理全部存储，升级时从 ux.db 补一次历史（`opsstats_backfill.go`），并实现 `api.Analytics`；复制库里 Token 用量的日汇总与保留只在 leader 上做（`opsstats_usage.go`）。
- `schedactivity`：调度分析的调度活动（`docs/reference/api.md` 的「调度活动」）。store 在事件写入后把调度事件与实例的状态、休眠、移除事件交给它（`store.SetEventObserver`；哪个事件算哪个原因、涉及哪些卡由 `store/scheduling_activity.go` 一处定义），它按分钟累加最近约 25 小时：各原因的次数、每张卡的切换、每个部署的让出 / 被让 / 唤醒，以及每个部署至少一个副本醒着、有副本占卡的时间段。启动时从事件日志回放一次（`store.ReplaySchedulingActivity`），每个整点后整小时写进 stats.db 的三张小时表。`Service` 实现 `api.SchedulingActivity`：调度活动接口、共卡部署统计与节点时间线的统计都读它，不读事件日志；哪些部署算共卡、醒着的时长占存在时长的比例、被暂存的请求数与等待分位数、各部署的卡现在在哪由 `sharing.go`、`hold_waits.go`、`placements.go` 得出（`SharingStats` 是全集群的，按窗口保留约 30 秒；`SharingRows` 按调用方给出的数字列行，节点时间线用它），网关的指标序列由调用方传入查询函数读取；`app/schedactivity.go` 把它接进统计循环。
- `templateexport`：把运行中的部署写成平铺推理模板（[把部署另存为推理模板](../how-to/save-deployment-as-template.md)）：启动参数经 `deploy.ExportLaunchArgs` 从引擎实际生成的命令行反推并校验能重建原命令，GPU 选择器只匹配实测的型号，权重写实例所读副本解析到的 commit，缺可靠来源的字段写成注释；实测用健康检查的最小请求。不导入 store，读部署的部分在 `app/catalog_templates.go`，经 `api.CatalogTemplates` 接给 `POST /deployments/{id}/catalog-template`。
- `traceexport`：叶子包，把网关逐请求记录（`uxrecord.Request`）事后构造成 OTLP span，以 OTLP/HTTP JSON + gzip 批量推给 Collector；有界队列、重试、状态计数、测试 span。配置只来自平台设置 `telemetry_export`（`store/telemetry_export.go`，header 值加密），由 `app/telemetry_export.go` 应用并实现 `api.TelemetryService`。
- `imagecatalog`：镜像目录与分发（含 commandmode、社区目录）。各部分职责如下：
  - `imagecatalog/manifest`：镜像域 schema 与系统目录导入规则 `ImportOfficial`。
  - `imagecatalog/pullref`：纯叶子包，拉取候选的唯一实现，store、imagecatalog 与 planning 共用。`Copies` 产镜像自己的等价副本（模板 `image_sources`、目录 `registry_sources`、原名）；`PlanCandidates` 把适用于节点的来源规则产生的替代地址排在副本之前，并处理禁止回源。
  - `imagecatalog/community`：社区仓库卡片与 tag 浏览的叶子子包。`Browser` 持有可注入的 HTTP 客户端与按仓库配置指纹缓存的 tag 列表；Docker Hub / quay / OCI 三种 tag 列表 API 在 `registry.go`。
  - `imagecatalog` 本包：内嵌种子 `catalog-seed.json`、启动同步 `SyncSeed`、手动导入 `ImportManifest` 与写库适配（`seed.go`、`manifest_sink.go`）。检查更新从发布通道读取，使用 `api.Deps.Outside` 的 `distribution.Client`，API 侧见 `api/updates.go`。
  - 与 store 的边界：store 只提供引用计数 `ImageReferenceCounts` 与缺失系统行的删除/弃用 `ReconcileMissingOfficialImages`（`store/image_references.go`），不依赖 manifest 包；系统行上「运维开关不被导入覆盖」也由 store 的 upsert 保证。
  - API 入口：目录写入与检查更新在 `api/images_catalog_import.go`，节点分发在 `api/images_nodes.go`。
- `modelmeta`：模型元数据；模型图标文件（`LogoFiles`：接受的类型与大小、按内容命名落盘、登记到集群的材料副本后才交出文件名、缺文件时从其他成员取回；出站传输、登记与取回由调用方传入，模型行由调用方读写）。
- `internal/server/sourceurl`：纯叶子包（仅标准库），站点规则的语法、匹配与 `Plan`（叠加、去重、回源判定）的唯一实现；`store` 按种类分派校验，`planning` 与 `modelmeta` 调用。
- `nodeaddr`：节点地址校验。
- `modelcache`：叶子包，`nfs_cache` 存储节点缓存的淘汰计划（纯函数：上限、保留空间、按最近使用从旧到新、只淘汰未被引用且有共享副本兜底的缓存）；调度准入（`planning.CachePlan`）与 controller 淘汰共用。存储与模型文件的数据结构、位置查询（`store.ModelLocation`，宿主机路径的唯一产地）在 `store/storage*.go`、`model_files.go`、`model_location.go`，见 ADR 0034。
- `storageremount`：按需重新挂载存储（[ADR 0116](../adr/0116-storage-remount-on-demand.md) 决定 4、5）：逐节点判定能否现在重新挂载（`Decide`），收到请求时按当下读到的事实再判一次，只给可以的节点发 RPC，同时最多 16 个、每个限时 4 分钟，请求结束后不再发出；不依赖 store、`net/http` 与 `api`，事实经窄接口 `NodeReader` 读入（实现在 `api/storage_remount.go`）。
- `prepobs`：叶子包，模型准备的内存观测（有界、过期、不落库）：hub 持有 agent 复制进度帧（`Copies`，按会话作废、按节点反向索引），controller 持有缓存淘汰阶段（`Phases`）。controller 另记实际选中的准备节点（`controller/preparation_view.go`）；`planning.PrepareModelView` 把这些与持久化的模型文件状态归约成部署的准备视图，API 经 `Deps.Preparation`（`deployment.ModelPreparation`） 读取。失败缓存复制的重试由 `controller.RetryCacheCopy` 编排。
- `acquisition`：部署页展示用的纯函数 resolver，只列出已持有模型的存储（`present`）、节点取模型时可保存到的存储（`targets`）与模板的权重来源（`providers`），不做选择、不做 I/O；镜像和模型怎么到达节点由节点启动时按拉取设置决定，不在这里（ADR 0048）。逐节点预估（`nodes`）在 evaluate 里由 `planning` 算出。
- `inferencecatalog`：ADR 0009 扁平目录（原始模型 + 可执行 spec 列表）、已安装推理模板库的用例（`Library`：目录的每次写入都在同一把锁下经 `Library.Update` 执行，发布至多一个包、改库、失败时收回没有被引用的新包、成功后清理不再引用的包；删除模板与档位、导出快照 `Snapshot`；包文件经窄接口 `PackageStore` 读写，不依赖 `net/http` 与 `api`，由 `make check-architecture` 守护；导入、评估、克隆、官方目录与在线模板的写入也都在这里（`library_{import,edit,clone,official}.go`），缺省的权重大小在取锁之前经调用方传入的 `FetchModelMeta` 查询）、`inferencecatalog/seed`（内置包）、`inferencecatalog/packages`（内容寻址包仓库，DB 只存 digest/投影）。
- `chipmatch` / `hardwarecatalog` / `placement` / `partitioncap`：spec GPU 谓词与上报硬件事实匹配、假想规划用静态加速卡目录、spec 内嵌 Starlark 拓扑 resolver（确定性、无 I/O、硬限额），以及部署请求与存储列共用的放置文档 `placement.Document`（钉卡、并行度、PD 与多机副本形状，请求严格解码、存量行宽松读；规则在 `planning`）、dGPU 能力推导（status/reason 文本唯一产地）。
- `messages`：语言中立 ProductError（稳定 code + 插值参数 + 英文 fallback），人类可读文本归客户端 locale。
- `webterm`：web 终端会话策略（kill switch、并发上限、空闲超时、审计）。
- `agentbin`：构建时将所选平台的原始 agent 保存在 `bin/dl/`，首个平台作为 zstd 基准，其余平台存为差分。Server 启动时按发布清单校验并准备完整文件，缓存按清单隔离。节点下载和升级继续读取完整 agent。同一构建的完整 Agent 可放入 `<data>/dl/` 恢复损坏的平台；自定义覆盖包的升级仍需随附清单。
- `webui`：`go:embed` 内嵌前端构建产物（`internal/server/webui/dist`），文本资源在首次被请求时 gzip 一次并缓存在内存，构建产物不再附带 `.gz` 副本。`HandlerFS` 服务任意同布局的构建，单独构建的服务端经 `app.Extensions.UI` 换上自己的控制台。
- `extpkg`：插件包（`.gwpkg`）的处理，不拉起进程：`extpkg` 按协议的校验顺序校验包并在数据目录里安装、重新校验与移除（`Host`）；`extpkg/archive` 带上限地读取包；`extpkg/trust` 解析根密钥、主机信任的签发者、吊销与最低版本并导入信任更新与吊销列表；`extpkg/layout` 管 `<data>/plugins/` 的暂存、原子切换与文件哈希缓存；`extpkg/catalog` 导入包索引并选择可装的版本；`extpkg/compat` 是核心降级的版本标记检查；`extpkg/hostsetup` 把包清单里的 `host_setup` 封闭词表渲染成宿主机 udev 规则与插件沙箱（Landlock）策略。持久化在 store 的 `plugin_*` 表里，经窄接口访问，不依赖 store。
- `pushstate`：插件推送表在核心里的部分：校验、按 tick 一个写事务持久化（`store/pstate` 的带类型行）、启动时读入、零分配的执行钩子、extclock、掉线宽限、覆盖与卸载；`fleetcap` 是按接入顺序的核心容量选择规则。不依赖 store、进程或 HTTP。
- `pluginexec`、`pluginhost`：`pluginexec` 是 `gpuworks plugin-exec` 跳板，在 `execve` 插件之前施加沙箱；`pluginhost` 监管插件进程并在两对 socketpair 上说 `gwx/1`（握手、健康、宿主接口）。
- `pluginbridge`：把 `extpkg`、`pushstate` 与 `pluginhost` 接成插件宿主：启动时校验已安装的包并读入推送状态，运行时启动已启用的常驻插件，按启动时校验的包认定推送方，承担 `/api/v1/plugins` 的安装、启用、停用与卸载；`app` 的内置模块 `plugins` 只做装配。
- `featuregate`：功能可用性的叶子包（只依赖 `messages`）：功能键、四种可用性（完整、只读、锁定、隐藏）与预先构造的拒绝；扩展路由与控制台清单经它询问扩展模块提供的功能来源，社区路径从不查询。
- `accounts`：经外部身份到达的账号规则（[ADR 0085](../adr/0085-external-identity-connectors.md)）：身份源归哪个扩展（`Registry`）、经来源登录时找或建账号（按 `auth.external.provision`）、连接器能对本来源的账号做什么；管理员不受连接器管辖，由 store 在写入的事务里检查。只经本包声明的窄接口 `Store` 读写，`app` 把 `*store.Store` 适配给它并把 store 的错误转成码；编译模块经 `app.Host.Accounts()` 拿到它在默认租户里的一份，`In(tenant)` 是另一个租户里的（[ADR 0136](../adr/0136-tenant-accounts-sign-in-and-compatibility.md) 决策 6）。
- `mfa`：登录第二因素的词汇与无状态算法（[ADR 0143](../adr/0143-multi-factor-sign-in.md)）：`Methods()` 是 server 支持的方法的唯一清单（今天只有 `totp`），TOTP（RFC 6238）的生成、校验与 `otpauth://` URI；叶子包，不做 I/O。因子与方法材料由 store 保存（`account_mfa*.go`），api 只经它说出一个方法。
- `displayname`：账号显示名的唯一规则（[ADR 0135](../adr/0135-account-display-name-and-sign-in-without-provisioning.md)）：去掉首尾空白，之后有效 UTF-8、不超过 128 个字符、不含控制字符；叶子包，不依赖本仓库。store 的每条写入与 `accounts` 对连接器 profile 的校验都经它。
- `holdpass`：扩展模块请求的调度保持重新应用（`Host.ReapplySchedulingHolds`）：合并请求，两次全表写事务之间有下限间隔，失败退避重试；只依赖标准库，由 app 作为只在 leader 上的工作者接进 `businessWorkerPlan`。
- `leaderterm`：后台工作者的归属（只在 leader 上 / 每个成员并写明理由，零值被拒绝）与领导任期运行器 `RunTerm`（任期开始时启动、结束时取消并等全部返回）；`Current` 记下正在运行的任期，只在 leader 上的工作者建在 store 的任期视图（`store.WithTermContext`）上，它们不带 context 的 store 调用随任期结束，任期结束后最多再跑一个最后写入的期限，失去多数派的成员上等数据库的工作者因此在排空期限内返回；只依赖标准库，不知道领导如何观察，由 app 交给今天的控制器监督（[ADR 0109](../adr/0109-member-serving-state.md) 决策 2 末段）。
- `replicated`：进程内存里的复制库设置（`Setting[T]`，一个设置行一个）：读、每 5 秒跟随（`Group.Follow`，每个成员都跑）、读失败时沿用正在生效的值、本进程保存后不被更早开始的读覆盖、从不把默认值写回；`SaveThrough` 经调用方给的写入（如带审计事件的）保存，提交后立即生效；`Seed` 只在行不存在时写入回落值，由 leader 在任期开始时做。数据保留、请求追踪导出与集群上的四项 `server.yaml` 设置都经它（[ADR 0120](../adr/0120-member-local-data-in-a-cluster.md) 决策 6）。
- `clustersettings`：控制面集群成员上的更新通道、自动检查更新、用量上报与出站策略：四个 `replicated.Setting`，存在复制库的设置行里、全集群一份，回落值与初始值是本成员 `server.yaml` 的值，启动时与本成员 `server.yaml` 不同记一行 Warn；单机不用它，仍读写 `server.yaml`（[ADR 0120](../adr/0120-member-local-data-in-a-cluster.md) 决策 6）。
- `auditlog`（+`auditlog/auditlogtest`）：审计存储的接口（[ADR 0104](../adr/0104-audit-events.md) 决策 11）：事件与它的校验、清洗和长度上限（`Event.Normalize`），带范围的分页查询，追加、查询、修剪三个操作各要保证什么，以及能力声明；叶子包（只依赖标准库）。`auditlogtest` 是每个实现都要通过的契约测试（`Run`）与只在测试里用的内存实现 `Memory`。主库的实现在 `store`（`audit_main_storage.go`、`audit_chain.go`、`audit_query.go`、`audit_prune.go`、`audit_verify.go`）：每行在插入它的事务里连进哈希链，查询按固定顺序选索引，修剪只从最早的一端删除并留下锚点，`Store.VerifyAuditChain` 校验整条链（[审计事件的存储与哈希链](../reference/audit-events.md)）。管理写入以 `store.Audit`（谁、哪个动作、哪个请求）为参数，经 `auditedTx`（`audit_tx.go`）记录：主库的事件与写入同事务，其他存储的事件在提交并生效之后追加一次，至多等 2 秒，失败只记日志并计数；发布总线事件、清缓存等提交后的步骤也交给它。对象只由 `audit_objects.go` 的构造函数给出，每种对象写明归租户还是平台；效果不在主库里的动作用 `Store.AppendAudit`。没有启用审计时它只跑原来的事务与提交后的步骤。api 层的 `audit.go` 从请求构造 `store.Audit`（身份、动作、访问日志同值的请求 id、地址与凭据引用，助手或 MCP 代发时另记 `on_behalf_of`），`audit_mark.go` 给每条核心写入路由一个记号，2xx 而没有记录的计数并记日志。目前用它的是请求优先级类的写入与 `PUT /settings/{key}`。
- `auditaccess`：给人看的审计事件读取（[ADR 0104](../adr/0104-audit-events.md) 决策 7）：一个租户的读取与平台的读取，各有自己的筛选条件与返回字段（`dto.AuditEvent`、`dto.PlatformAuditEvent`，只有平台的带租户与代理地址），新的在前，每页至多 200 条、至多等 5 秒。存储自己的游标会透露别的租户有多少事件，所以交出去的游标用主密钥派生的专用密钥加密，并绑定读取的种类、租户与筛选条件，换一个就以 `FIELD_INVALID` 拒绝。只经 `auditlog.Reader`（`Store.AuditReader`，没有追加与修剪）读，不导入 `store`，`store` 也不导入它；不检查权限，由调用方检查。目前还没有调用方。
- `metering`：计量周期的规则（[ADR 0103](../adr/0103-metering-facts.md) 决策 2）：写出者的戳与水位、哪些小时可以关闭、迟到的增量记到哪一小时、哪些写出者行该删除，都是纯函数；叶子包（不依赖本仓库）。store 的 token 写出（`FlushTokenUsage`）与调度主节点每分钟的计量事务（`CommitMeteringMinute`）用它，app 的工作者 `usage_flush`（每个成员）与 `metering`（只在 leader 上）调用这两个写。
- `benchqueue`、`benchexec`：评测排队（[ADR 0124](../adr/0124-benchmark-runs-queue-on-conflict.md)）。`benchqueue` 是叶子包（不依赖本仓库），冲突规则的纯函数：两个运行怎样冲突、未结束的运行里谁可以准入、排在第几、被谁挡住；store 的创建与准入事务和评测的读模型共用它。`benchexec` 拥有准入循环、server 发压执行体、目标快照与逐请求明细的文件格式，由 app 作为 `leaderterm.Leader("benchmarks", …)` 只在 leader 的任期里运行：任期开始时把上一任期留下的运行写失败，以条件更新先占后执行，任期的状态是 `RunTerm` 的局部值、随任期丢弃；取消经当前任期找到执行。取消与删除一个运行的用例也在这里（`Canceler`、`Deleter`，在调用方的租户里，只依赖 store 的窄读写接口，节点调用与期望状态同步由调用方传入）：先写取消、再停止执行，停止没有确认时报告；先删记录、再删本成员的明细文件。创建请求的校验规则同样在这里，是不读库的函数：数据集（`CheckDataset`）、搜索文档与负载设置及由此得出的请求数（`CheckLoad`，写进文档的长度默认值在 `SearchWithLengths`）、`conflict_policy` 与旧的 `allow_conflict`（`ConflictPolicy`）、发压节点的 agent 缺哪些能力要拒绝、哪些只记警告（`CheckLoadSupport`，能力由调用方传入）。托管目标的解析也在这里（`Targets`，只依赖 store 的窄读接口）：部署须在调用方的租户里处于活跃状态并声明 Chat Completions；没有指定实例时经网关、从 server 发压，指定节点或实例时直连该实例；经网关的凭据与 server 自己的回环地址以函数传入，找到描述这次运行的实例之后才取。请求优先级类须经网关且存在（`CheckPriorityClass`；谁可以指定由 api 先查）；分词器与端点探测的规则仍在 api。拒绝带 `Kind`，api 映射成 HTTP 状态。
- `selfinstall` / `installcred`：`gpuworks install` / `upgrade` 的实现（复制二进制、写 service 定义、从发布通道或发布站拉发布件、带备份可回滚）、控制台升级的启动守卫、无 systemd 时的 `serve --supervise` 守护循环，与首启 bootstrap admin 凭据记录（叶子包，install 与 server 两端共用，不得反向依赖 server）。
- `cluster`（+`cluster/identity`、`cluster/storagetier`）：控制面集群的数据库成员。启动并监管 `gpuworks-dqlite` 子进程（父进程退出时子进程随之退出；辅助程序不在本仓库构建，就绪声明里的协议版本须等于 `HelperProtocolVersion`），经 go-dqlite 的纯 Go client/driver 提供应用与本地调度两个 SQL 池、写入者准入、法定人数证明与快照、成员探测；`identity` 是成员证书、传输策略（允许与吊销的成员密钥）及其 TLS 校验；`cluster/storagetier` 定义控制面集群的两档同步存储时延配置（决定选主超时）。集群文件在 `linux && dqlite` 下构建，其余平台是返回不可用的桩。
- `enrollment`：成员加入用的注册协议客户端与目录、成员关系的线上类型。成员生命周期（关闭态成员、业务代际、业务门）在 `app` 的 `dqlite` 标签文件里；成员侧命令与三成员安装器在 `cli`。
- `distribution`：发布通道客户端（ADR 0040）：签名信封与索引 schema、同时请求所有发布源取第一个验签通过的索引、文件按 sha256 校验并换源续传；发布方通知 `notices.json` 的 schema、校验、本地匹配与拉取（`notices.go`，ADR 0054）；默认源与信任公钥是包内常量。只依赖标准库（`check-architecture` 守护），selfinstall 与 api 共用。
- `diagnostics`：远程排查。调试采集（server 与所选节点的 debug 会话、所选部署请求原文的记录，一次一个、按时长与大小自动结束）与诊断信息收集（时间范围内的日志、调试采集文件、节点诊断与脱敏的数据库快照打包下载）；数据源由 `app/diagnostics_sources.go` 提供，`gpuworks support-bundle` 走同一套收集。控制面集群上一次收集覆盖每个成员（`bundle_members.go`、`member_part.go`）：成员各自从本机目录交出日志、角色记录与卡顿报告，经 enrollment 监听上的成员认证路由 `/_cluster/diagnostics` 取回（`app/cluster_diagnostics.go`），不依赖数据库与 leader。
- `hostidentity`：管理 server 所在机器的身份事实（系统 UUID、主板序列号、machine-id、根文件系统 UUID）：直接读取，root 才能读的两项由 systemd 在启动前以 root 用 `install` 复制进单元自己的 `/run/gpuworks/host-identity.<单元>/` 的副本补齐（源路径与副本文件名的表、副本目录的规则也在这里，核心安装钩子按它渲染 drop-in）；`app.Host.HostIdentity`、插件的 `POST /host/v1/host-identity` 与诊断信息收集读它，原始值不出 server。
- `usagereport`：用户体验改进计划（ADR 0054，字段见 `docs/reference/usage-report.md`）：叶子包，日报结构与裁剪、进程内计数器（API 路由/错误码/panic、登录、agent 连接问题，由 `api.countUsage` 中间件与 hub 写入）、SLS WebTracking 与 Cloudflare 收集端的发送、每日发送时刻，以及检查更新附带的装机规模 `FleetReport`；库侧日汇总是 `store/usage_report.go`，调度与组装在 `app/usage_report.go`，通知铃铛服务在 `app/notices.go`。
- `kubemanifest`：叶子包，Kubernetes 集群接入 manifest（Namespace、RBAC、Secret、PriorityClass、agent DaemonSet）的纯函数渲染；集群接入与 enroll 接口在 `api/kube.go`，离开集群的节点回收在 `app/kube_nodes.go`（ADR 0052）。
- `slurmcluster`：Slurm 集群条目的用例，从 HTTP handler 里搬出：条目的创建与设置修改（`settings.go`：默认值、各项设置的校验与上下限、哪些设置变了；拒绝带 `Kind`，api 映射成 HTTP 状态）、接入命令与脚本（`scripts.go`：经 `slurmboot` 渲染，已吊销的条目只留移除用的命令，供人阅读的脚本不含接入令牌）、由平台应用与移除（`apply.go`：在云账号集群的 Slurm 管控节点上执行、检查或分两步移除接入脚本；命令随请求的 context 结束，执行完的才记下看到的事实，失败或取消的不记，一次性地址码在执行结束时作废）、删除条目（`delete.go`：单独删或连同节点删；agent 在线、有实例或被部署点名时拒绝且不写入，否则先吊销条目、再逐个删节点、最后删条目，中途失败留下已吊销的条目，再删一次即可做完）、条目视图（节点数、GPU 节点数、缺失节点及原因、状态与卡住判断、等待原因、删除阻断，每类查询对所有条目只读一次）与按状态筛选（`view.go`）、条目来自哪个云账号、平台能否代为应用与移除及原因（`operations.go`：一次列表里每个云账号只问一次，等待云端列表有上限）、agent 上报节点名单的处理（按摘要判断，每条目最多一分钟写一次，同一条目的上报逐个处理）、平台代执行接入用的一次性地址码、平台看到的接入过程。后三项的记忆只在内存里，`Memory.Forget` 一次清掉一个条目的全部；条目经 `slurmcluster/slurmmodel` 的投影读写，不依赖 store；删除经 `store.SlurmClusterDeletion`，拒绝只点名调用方租户的部署。api 只做解码、调用与转成 DTO；谁能看到带令牌的命令、共享存储提示与吊销仍在 api。
- `slurmboot`：叶子包，Slurm 集群接入的两份 shell 脚本的纯函数渲染：计算节点上由 slurmd 运行的健康检查 `check.sh`（本机有 NVIDIA GPU 且 agent 未运行时，先读脚本目录里仅 root 可读的 `token` 文件并问 `/slurm/token-status`，令牌仍有效才在后台装 agent，串接集群原有的健康检查）和 Slurm 管控节点上执行的 `setup.sh`（写脚本与令牌文件、改 slurm.conf、`scontrol reconfigure`，另有 `--remove`、`--uninstall-agents`）；集群条目、令牌与 enroll 接口在 `api/slurm*.go` 与 `store/slurm_cluster.go`，阿里云 E-HPC 条目的「检查并应用」由 `provider/slurm_apply*.go` 经云助手在 Slurm 管控节点上执行同一份 setup（`aliyun/ehpc_manager.go`），`slurmcluster/once.go` 是平台在 Slurm 管控节点上执行时用的一次性 setup 地址（内存里的随机码，十分钟、取一次），云助手的命令里因此没有集群令牌；离开集群的节点回收在 `slurmsweep` 包（由 `app/kube_nodes.go` 的定时循环调用）。
- `kubeapply`：叶子包，用一份 kubeconfig（只认文件里自带的证书或 token）把 `kubemanifest` 渲染的对象 server-side apply 到 API server 或删除，支持 dry run，返回逐对象结果；kubeconfig 由 `provider.ClusterProvider` 为一次操作现发（ADR 0063）。`provider/cluster.go` 是集群能力：列出云账号的托管集群与 GPU 节点池、签发 kubeconfig、应用与卸载；阿里云实现在 `provider/aliyun/ack.go`。
- `bus`：事件发布。**不用 ORM 钩子**，写操作收敛进 `store` 显式方法，事务提交后 publish；租户拥有的行经 `store` 的 `publishOwned` 发布，事件带上该行的租户，事件流据此决定谁收到 key（`api/events_tenant.go`）。
- `experiencelaunch`：设置页「功能体验模式」开关背后的启动器：在控制台端口 +10 起停独立的 `gpuworks experience` 进程（自己的数据目录与密码），`gpuworks experience` 的命令行契约（子命令与 flag 名）只定义在这里。
- `accessaddress`：控制面接入地址的收敛器（[ADR 0153](../adr/0153-access-address-is-a-replicated-setting.md)），不依赖 store，经窄投影跟踪各节点及 Kubernetes / Slurm 集群条目对当前接入地址的收敛状态与重推节奏。
- `admission`：资源占用的串行事务边界（`Gate`），API 与 controller 共用同一实例，防止放置决策与资源占用行并发竞态。
- `agentupgrade`：持久、串行的 agent 升级请求编排、排空保持与车队升级状态追踪。
- `analytics`：用量分析查询服务（[ADR 0055](../adr/0055-long-term-statistics.md)），按小时或按天汇总 `stats.db` 与主库 token 用量并输出 API 视图。
- `batch`：OpenAI 兼容的异步 Batch API（`/v1/batches`，见 [Batch API](../how-to/batch-api.md)），通过 `Repo` 与 `Sender` 接口与 store、网关解耦。
- `cardhealth`：每张加速卡最近一次健康检查的内存视图与持续告警/故障区间的落库追踪。卡检查接口的用例也在这里：节点的检查表格、没有可展示检查时的原因与能否立即复查（`NodeTable`），以内存中的值为准的失败记录（`Records`），以及向 agent 取一项检查的最近一次运行（`LastRun`）和立即复查一张卡（`Recheck`）。不依赖 store：节点、卡的归属与记录经窄接口以本包自己的类型读入（实现在 `api/card_health.go`），agent 会话与调用由调用方传入；拒绝带 `Kind`，api 映射成 HTTP 状态。
- `clustergeneration` / `clustermembers` / `restorehold` / `memberdata` / `materialsync`：控制面集群成员管理与数据布局。`clustergeneration` 对比集群代际并在被恢复取代时锁死业务（[ADR 0137](../adr/0137-membership-and-cluster-generation.md)）；`clustermembers` 经 enrollment 监听列出、移除或替换成员；`restorehold`（叶子包）记录恢复完成后的调度暂停标记；`memberdata`（[ADR 0120](../adr/0120-member-local-data-in-a-cluster.md)）登记数据目录下每类文件的归属（复制物料、成员本地扇出、成员独占、可派生缓存）并提供带类型句柄；`materialsync`（[ADR 0148](../adr/0148-data-materials-degrade-trust-roots-close.md)）计算成员间缺失与待清理的数据类文件清单。
- `materials`：集群物料的复制、清单、证明、资格确认、持有方路由、读取补齐与清理，全部在 `dqlite` 标签后；成员的状态归 `Service`，`app` 经 `Host` 只接线一次。不导入 `store` 与 `app`（`make check-architecture` 守护）：值类型、错误与它声明的 `Repo` 接口在叶子包 `materialmodel`，`store` 的 `MaterialRepo()` 实现它。
- `countlimit`：按租户统计资源数量限额的维度定义、非热路径计数与准入判定（[ADR 0102](../adr/0102-count-limits-and-resource-scope.md)）。
- `datafloor`：多租户数据落盘、或数据库保留审计事件之后的最低 server 版本门槛校验（[ADR 0094](../adr/0094-tenant-as-ownership-scope.md) 决策 7.4、[ADR 0104](../adr/0104-audit-events.md) 决策 1），供 `gpuworks upgrade` 与控制台升级共用。
- `dockerlimits`：按 Docker 语义解析旧部署 `docker_args` 中的 `--cpus`/`--cpu-quota`/`-m`/`--memory`，供升级迁移与模板导出校验（[ADR 0121](../adr/0121-container-cpu-and-memory-limits.md)）。
- `expose`（+`expose/cloudflared`）：经 Cloudflare 临时隧道或自有域名命名隧道把 server 暴露到公网；`expose/cloudflared` 以纯 Go 下载并解包 `cloudflared`。
- `lifecycle` / `placewait`：`lifecycle` 持有休眠、唤醒与扩缩副本共用的串行锁与指定节点列表；`placewait` 在内存里记录等待其他部署出让加速卡的下一个副本，供 controller 写入、驻留仲裁读取。
- `monitor` / `monitorapi`：`monitor` 是无 HTTP/store 依赖的纯计算包，从 `tsdb` 原始序列推导 `/monitor` 的集群、服务与诊断快照；`monitorapi` 将其适配为 `api/dto`（时间步长、图表缩放、事件拼装）。
- `obsingest` / `obsfan` / `obsreplica`：观测数据管道与集群化存储。`obsingest` 承接遥测指标、日志与请求记录的异步队列、单写协程、标签补齐与分位数折叠；`obsfan` 在控制面集群里向各成员扇出读取并合并 `logs.db`/`metrics.db`/`ux.db`；`obsreplica` 管理 `<dataDir>/obs-replicas/<origin-member-id>/` 下按来源隔离的影子 SQLite 副本（[ADR 0155](../adr/0155-observability-durability-and-backup.md)）。
- `outbound`：把 server 的出站 HTTP 请求接入管理节点当前代理策略，不依赖 store，也不改动进程全局默认传输。
- `priority`：叶子包，决定网关请求的优先级等级（管理员定义等级、API 令牌绑定与请求头声明，见[请求优先级](../explanation/request-priority.md)）。
- `proxyproto`：叶子包（无本仓库依赖，[ADR 0117](../adr/0117-proxy-protocol-from-tcp-entries.md)），解析 HAProxy 等四层 TCP 入口的 PROXY protocol v1/v2 头。
- `rpccontext`：经 `context.Context` 传递单次调用的 RPC 等待预算与写账本。
- `serverconfig`：叶子包，`server.yaml` 的唯一定义、自动探测与编辑，供 `install` 与 server 共用。
- `tunnelerr`：叶子包，命名 agent 隧道的共享失败类型，使 `hub` 与 `proxy` 无需互相导入即可区分错误。
- 测试辅助子包：`aihelper/aihelpertest`、`selfinstall/selfinstalltest`。

## agent 侧（`internal/agent/`）

- `app`：装配根：重连生命周期 + doctor 自检 + 后台任务（bench、下载重试、netprobe、modeldisk）；连接身份来自 `<state>/gpuworks-agent.conf`（命令行 flag 与环境变量可覆盖，优先级见 CLI 参考），server 发的 UUID 只存内存。
- `conn`：外连 + yamux 流；断线重连。
- `gpu`（含 `gpu/cardsmoke`、`gpu/pcicards`、`gpu/pcilink`）：多厂商探测器。AMD 通过 amdgpu sysfs/KFD 探测并按已发布身份注入所选 render 设备；单卡异常保留健康同伴。**不用 NVML cgo**，走 `nvidia-smi` + `/proc` + sysfs；昇腾 `npu-smi`、PPU `ppu-smi`、海光 `hy-smi`、昆仑芯 `xpu-smi`、沐曦 `mx-smi`、摩尔线程 `mthreads-gmi`、天数智芯 `ixsmi`、Apple silicon `sysctl` + `ioreg`。`gpu/cardsmoke` 调度并缓存逐卡运行时可用性检查；`gpu/pcicards` 直接从 sysfs 读取已插入的加速卡清单；`gpu/pcilink` 直接从 sysfs 读取 PCIe 链路宽度、速率与 AER 计数。`gpu.Prober` 可注入以做 hermetic 测试。
- `runtime`（含 `runtime/docker`、`runtime/udocker`、`runtime/nerdctl`、`runtime/recording`）：docker / udocker / nerdctl（containerd，全命令固定 namespace；`pull_output.go` 把 nerdctl 重画的进度表换算成逐层字节行与解包行）driver，另有测试用 `runtime/recording` driver（shell out 到 CLI，不用 Go SDK）；`runtime.Driver` 可注入。
  - 从其他 namespace 导入已有镜像时，`runtime/nerdctl` 通过 CLI 导出和加载暂存标签。复制前先确认目标 containerd 镜像服务可达，发布正式标签时直接调用其 gRPC `Images.Get/Create`，只创建新名称，保留并发写入的同名标签。Agent 状态目录记录本次暂存标签和来源，后续跨 namespace 复制时回收中断任务的标签。
  - `runtime/nerdctl` 的容器身份标签：`gpuworks.image-target` 保存启动前查询到的 manifest/index digest。`Run` 只追加这一个 `--label`，保留原镜像引用。观测通过内部 `WorkloadInspection.ImageLookupRef` 按 target 查询镜像，核对返回的 target 后，将 config digest 作为容器和镜像的对外 ImageID，与 Docker 及原有镜像上报保持一致；不另外保存 config ID 标签。查询失败时不猜测 ImageID。标签缺失、无效或与不可变的 `Image` 冲突时只有镜像身份未知，容器本身照常观测，不自动补标或重建。标签可跨 agent 重启、容器创建后改 tag 保留，但不能消除 inspect 到创建之间并发改 tag 的窗口；启动前查询失败仍按原参数启动且不写标签。不要手工写入这个保留标签。
  - `kubeboot`：Kubernetes DaemonSet 的 agent 启动时从镜像交给节点状态目录里的 `agent/gpuworks-agent`（首次从镜像播种，之后沿用），新播种的一份注册前取一次 server 的 agent；此后原地升级与普通节点相同（ADR 0052 第 8 条）。叶子包。
  - `runtime/kube`：Kubernetes 节点的运行时（ADR 0052）：实例 = 钉在本节点的裸 Pod，镜像委托 `k8s.io` 命名空间的 nerdctl，日志经 apiserver，终端经 nerdctl exec；`cards.go` 是占位 Pod 借卡与空闲归还（含非整卡识别）；`devices.go` 把各卡的设备节点分到 agent 自带 device plugin 的每卡资源与共用资源；`host.go` 在节点挂载命名空间里准备 nerdctl、按 shim 认出 kubelet 的 containerd；`enroll.go` 用接入令牌换节点 token；`shutdown.go` 在 agent 退出前读自己的 DaemonSet 与本节点，DaemonSet 不再选中本节点时删掉本节点全部占位 Pod（`cardPool.releaseAllHeld`）、把卡还给 Kubernetes。`runtime/kube/kubeapi`（最小 REST 客户端，`runtime/kube/kubeapi/kubefake` 是测试用的忠实假 apiserver）、`runtime/grpcwire`（标准库上的最小 gRPC 与 protobuf 编解码）、`runtime/kube/podresources`（kubelet PodResources 客户端）与 `runtime/kube/deviceplugin`（kubelet device plugin v1beta1：注册、ListAndWatch、Allocate，kubelet 重启后重新注册）是叶子包。Kubernetes 上 agent 不挂任何厂商目录：`gpu.RunCLIsOnHost` 让全部厂商 CLI 经宿主机根在节点挂载命名空间里运行（nvidia-smi 依次找宿主机、`/run/nvidia/driver`、容器里的一份），哪些厂商能在 Kubernetes 上运行（NVIDIA、昇腾、海光、PPU、AMD、昆仑芯）由 `accelerator.RunsOnKube` 决定，没有这些厂商卡的节点待命不接入；设备节点检查用 `statTool`、`lstatTool`、`globTool`，宿主机文件用 `readTool`，CLI 用 `lookCLI`（`gpu/hostexec.go`）。device plugin 以 PCI 地址命名设备的厂商（AMD）按 `Options.CardBDFs` 对到卡。
  - `slurm`：Slurm 计算节点上的借卡（ADR 0075），只经 `scontrol`、`squeue`、`sbatch`、`scancel`、`slurmd -G`：`holders.go` 把本机其他作业的卡报为平台外占用，`leaser.go` 为实例提交占位作业 `gpuworks-hold-<实例>`、按作业的 `IDX` 读出借到的卡（实现 `engine.CardLeaser`），`sweep.go` 归还空闲的卡、发现被外部结束的作业，`devices.go` 把 Slurm 的设备位置经 `/proc/driver/nvidia` 的设备 minor 对到卡。`settings.go` 是集群条目下发的设置（占位作业参数、空闲归还、排队超时、记账账号）及运行中更新，`enroll.go` 用集群接入令牌换节点身份（身份文件与回退规则同 Kubernetes），`report.go` 定期上报本集群的 GPU 节点（`sinfo`）并取回最新设置；登记与上报的报文形状和上报间隔在 `proto/slurm_agent.go`，server 的 dto 直接用它们，`integrationtest/slurm` 用真实 server 跑一遍登记与上报。由 `app/slurm_node.go` 在认出 Slurm 时接上。
  - `runtime/hostproc`：macOS 的 `host` driver（ADR 0044）。镜像是 darwin 环境包（OCI 镜像，用 `runtime/udocker/native` 的镜像库拉取与解包），引擎作为宿主进程组运行，`launch.go` 把容器形态的 spec（挂载、包内路径）翻译成宿主路径；`SupportedOn` 是它只在 macOS 可用的唯一判定。环境包由 `build/host-envs` 构建。
  - `runtime/procgroup`：不经守护进程管理的工作负载（hostproc 引擎、runveil 的 PRoot）的 pid/退出码记录、回收与整组停止，agent 重启后仍能找到它们。
  - `runtime/runveil`：udocker CLI 的薄替代（叶子包）。按 udocker P1 语义从 `UDOCKER_DIR/containers/<name>` 构造 patched PRoot 的 argv/env、生成 passwd/group、移植 `setup --nvidia`；udocker driver 默认用它启动/exec/终端/删除容器（`GPUWORKS_UDOCKER_LAUNCHER=udocker` 恢复 CLI 启动器）。udocker CLI 的供给与调用集中在 `runtime/udocker/cli.go`，runveil 下按需才供给；镜像拉取/导入/导出/创建/元数据在 `runtime/udocker/native`。`runveilcli` 是 `gpuworks-agent runveil ps/images/load/exec/logs`，直接读写 driver 的磁盘状态，不经过 agent。
- `engine` / `collector` / `dgpucache` / `sysinfo`：引擎生命周期（含 per-backend dGPU 注入器 `partition_{nvidia,ascend,ppu}.go`，按 backend ID 注册分发；进入 running 后的容器存活检查 `liveness.go`）、指标采集、libvgpu 共享区 cache 解析（dGPU 利用率上报）、系统信息（linux build tag + darwin stub）。
- `hostident`：主机的固件系统 UUID（Linux 读 DMI `product_uuid`，macOS 经 `ioreg` 读 `IOPlatformUUID`），每进程读一次，由 conn 放进 hello 的 `host_system_uuid`。
- `imagepull`：按 server 下发的整条候选依次拉取（`image.pull.candidates` 能力），下载阶段 3 分钟无新增字节判定卡住并换下一个（只认带层 key 的字节计数；只按粗步长显示字节的层按 `StallMinRate` 放宽时限；解包阶段不判；下载持续低于 `CrawlMinRate` 满 `CrawlWindow` 且后面还有候选时同样换下一个，最后一个候选与粗步长层不判），driver 读不懂运行时的进度输出时发 `runtime.PullLineUnreadable`，这次拉取不再判卡住；driver 自造的进度行一律用 `runtime.PullLine*` 构造（`pull_lines.go`，与解析器的契约测试见 `imagepull/pull_lines_contract_test.go`），单候选含解包最多 60 分钟，拉到后在本地 tag 回原名；镜像仓库凭据写临时 `DOCKER_CONFIG`，拉完删除。
- `connbudget`：叶子包（仅标准库），连接预算（[ADR 0056](../adr/0056-image-pull-connection-budget.md)）。`Hosts` 按上游地址（仓库 host、代理）各给一个 `Pool`，一次下载是 `Session`，每个请求先取 `Lease`；session 按自己的吞吐自适应连接数（从起点加倍、收益不足退回），429/503、拒绝连接与连续重置时减半，遵守 `Retry-After`（上游级暂停，所有 session 共同等待）；`Lease.Observe` 按同一 session 内兄弟连接的中位数与自身峰值判断「爬行连接」，每窗口最多换一半。当前只有 `runtime/udocker/native` 的镜像层下载使用（`budget.go`），模型下载可复用。
- `modelfetch`：按 server 下发的候选逐个下载模型文件（ADR 0050）：任何错误状态与连接错误使地址冷却 30 分钟（与镜像共用）、5 分钟无数据为卡住且连续 2 次换下一个、有后续候选的地址最多重试 6 次（最后一个 16 次）、版本固定为 commit 时换地址续传；站点凭据只在 https 同 host 发送。
- `registryprobe`：探测仓库 `https://<host>/v2/`（5 秒超时、缓存 30 分钟，走拉取同一代理），对镜像自己的副本按可达性和延迟排序，并记失败 / 卡住端点的 30 分钟冷却。
- `dockerproxy`：docker 节点的代理管理，把节点代理写进 `docker.service.d/zz-gpuworks-proxy.conf` 并 `daemon-reload`（不重启），上报 dockerd 实际代理、权限与是否生效。
- `probe`：行为级 dGPU 探测（与真实实例相同的注入 builder，quota 容器探测）。
- `terminal`：pty 终端服务（host pty linux build tag / container exec），走 proto 终端帧协议。
- `storagemount`：叶子包，让一个存储在本节点可用并上报状态：NFS 挂载（可注入的 `mount` 命令，不经 shell）、mountinfo 解析、挂载选项白名单、按存储单飞的有时限文件系统调用（挂死的 NFS 报 `unresponsive` 而不堆积）、试挂、控制面心跳文件。
- `modelscan`：叶子包，"已完成的模型目录"校验的唯一产地（`ValidateModelDir`：可读、有非空文件、无未完成下载，不认任何布局——布局归推理模板所选引擎；完成标记名），以及共享存储的扫描（发现期按 config.json/Mistral 布局启发式识别、身份判定、未下载完痕迹、跳过原因、分页）。
- `download` / `modelsync`：可续传多连接限速 HTTP 下载（HF/ModelScope）与节点间认证直传（server 只协调端点与一次性凭据，不中转模型字节）。`download.Retryable` 是 agent 判断一次 HTTP 请求失败能否对同一地址重试的唯一规则（模型列文件、模型文件、镜像归档共用，预算 `download_status_classifiers_outside_download` 守护）。
- `netinfo` / `perftest`：网卡清单（sysfs，只读不起进程）、引擎端口范围内的主机 TCP listener（netlink sock_diag，内核只回 LISTEN socket，供调度避让）与 RDMA 带宽测试：`perftest` 运行 `ib_write_bw`，先用宿主机的，没有时解出 `assets` 内置的一份（`locate.go`），按 rail 返回带原因码的结果。
- `hostsim` / `simulate`：体验环境的模拟节点。`hostsim` 是叶子包，是「代表另一台机器的节点」的唯一策略：替代真实主机上报的主机信息、主机指标与引擎端口占用，拒绝会碰到真实主机的一切（终端、节点目录外的文件、非本节点引擎的端口、存储、镜像与模型传输、升级、评测发压、模型下载）；每个 RPC 与流类型都在 `rules.go` 显式分类，proto 新增一种而未分类时测试失败、运行时默认拒绝。真实节点的 `*hostsim.Host` 为 nil，所有方法原样放行，主线路径各只有一次调用、不感知模拟。`simulate` 提供模拟的卡、运行时（不起容器，向体验环境的引擎宿主认领端口）与该机器的 `hostsim.Host`，只由 `GPUWORKS_SIMULATED_NODE` 且父进程为写入它的体验环境时启用。
- `backupexclude`：在 macOS 上把 agent 的大体积数据目录排除出 Time Machine 备份。
- `logline`：无状态的单行容器日志分类器，提取引擎写入的日志级别并过滤探针/访问日志噪声。
- `ptyio`：不依赖 cgo 的伪终端（PTY）分配，供 Web 终端和 `docker pull` 逐层字节进度使用。
- `storagefiles`：存储文件管理的 agent 侧实现（[ADR 0053](../adr/0053-storage-files.md)）：列目录、上传/解包、下载/打包及可写区内的增删改名，解符号链接后强制校验不越出存储根与可写区。
- `traffic`：进程级按网络角色累加的传输字节计数，供采集器随网卡指标一并上报。
- `ucxnetlink`：Linux netlink 探针，检测宿主内核的 IPv6 路由 dump 行为是否与 NIXL 捆绑的 UCX 1.20–1.22 存在兼容问题。

## 共享库（`pkg/` 与 `internal/` 顶层）

`pkg/`：

- `estimate`（显存估算用的模型侧硬件事实，见上）、
- `modelconfig`（HF 布局 config.json → KV 估算用归一化结构，不绑定 HF/ModelScope 任一提供方）、
- `topoparse`（NVIDIA/昇腾/PPU/昆仑芯/海光/摩尔线程拓扑解析）、
- `enginelog`（引擎日志方言解析与校准，内置 vllm/sglang dialect；原 vllmlog 已并入）、
- `safetensors`（解析 safetensors 元数据，计算模型权重大小）、
- `modelrepo`（HF/ModelScope 仓库列举解析，server+agent 共享，支持 `BaseURL` 与带凭据的请求）、
- `httpproxy`（代理选择与 `no_proxy` 的 Go `NO_PROXY` 语义，server+agent 共用）、
- `bench`（评测字典与执行：`bench/dataset`、`bench/loadgen`、`bench/metrics`、`bench/report`、`bench/search`、`bench/tokenizer`；`search.Document` 是 Run 的 search 列的具名类型）、
- `catalogasset`（目录随带运行时资产校验解包）、
- `imagearchive`（从本地或经 HTTP Range 请求读取 `docker save` 或 OCI-layout 镜像归档中的仓库 tag）、
- `model/modelmetadata`（不依赖存储、传输、数据库或引擎，经 `FileView` 解析模型文件元数据）、
- `localization`（BCP 47 wire 文本类型）、
- `pathtrust`（特权步骤依赖一个路径前的检查：目录及其各级上级是否只有可信属主与可信组能改，路径上有没有 POSIX ACL；结果带类型，可信的属主 uid 与组 gid 由调用方给；只依赖标准库与 `golang.org/x/sys/unix`，`internal/securefile` 与 `internal/server/selfinstall` 用它，仓库外构建的模块也用它而不复制，见[扩展](extensions.md#路径信任检查pkgpathtrust)）、
- `extapi`（插件与 server 之间的线格式：包清单、发布者证书、信任更新与吊销列表、签名信封与规范 JSON、gwx/1 握手与错误、状态推送信封与首批五种推送表的行，以及持久化版本标记比较；是只用标准库的独立公开模块，根 `go.mod` 用 `replace` 指向它，`make test-extapi` 跑它的测试；`testdata/golden` 冻结线格式，已发布的黄金文件只增不改）、
- `pluginsdk`（+`pluginsdk/conformance`、`pluginsdk/plugintest`：编写 `gwx/1` 插件服务端部分的 Go SDK、一致性测试套件与测试辅助）。

`internal/` 顶层共享：

- `proto`（控制面协议；节点间复制的目标节点上报失败所带的原因码只有一份列表 `PeerTargetCauseCodes()`（`peer_transfer_target.go`），`IsPeerTargetErrorCode` 由它加上兜底码 `PEER_TRANSFER_FAILED` 得出，server 的 `messages` 与 `store` 认目标侧的码都从这里取；要让 server 认一个新的目标侧码，只加进这份列表）、
- `engines`（引擎名唯一产地，纯叶子无依赖：`VLLM`/`SGLang`/`Callable`，`Callable` 承载目录自带的 Serve Adapter、无日志方言与参数字典，需要方言/字典时用 `DialectNames()` 而非 `Names()`；`deploy` 再导出为 `EngineVLLM`/`EngineSGLang`/`DefaultEngine`，因为 `modelmeta` 经 `inferenceapi` 被 `deploy` 依赖、agent 又不能依赖 server，两侧只能共用这个叶子包）、
- `logging`（server+agent 共用的按大小轮转文件日志，`--log-file`/`--log-max-size`/`--log-keep`）、
- `stallwatch`（server+agent 共用的卡顿记录：日志写入或存储操作等待过久时取下全部 goroutine 堆栈写成报告，无本仓库依赖）、
- `logthrottle`（server+agent 共用的相同日志限频：同一类记录每 30 秒限量写入，其余计数后补一条汇总）、
- `logtext`（server+agent 共用的容器输出切行：按终端语义只保留一行中最后一个 `\r` 之后的内容，进度条重绘只剩最终一帧；超长行截断而不让日志流因 `ErrTooLong` 中断）、
- `debuglog`（限时限量的调试会话：会话期间把 debug 及以上的记录另写一个文件，进程本身的日志级别不变）、
- `accelerator`（dGPU 后端注册表 + **vendor 身份唯一产地**：覆盖全部 10 家厂商常量与定义、`NormalizeVendor`/`VendorKey`/`FrameworkVendor`/`InferVendor`/`KnownVendors`/`RequiresVendorCatalogImage`/`IsDomestic`，以及加速卡自带网口的能力 `CardNetworkOf`（rail 命名、集合通信库要的环境变量、容器要的主机文件）、加速卡健康词汇（`health.go`：正常/告警/故障三级、稳定的发现码、取证行 `FormatHealthEvidence`/`ParseHealthEvidence`，`health_guide.go`：按厂商+码+BDF 派生取证/复核/处理命令 `HealthGuideFor`），server+agent 共享，新增后端必须显式改这里）、
- `assets`（内嵌原生资产：libvgpu、partition probe、ib_write_bw 等）、
- `commandlog`（外部命令脱敏日志；`Masker` 在文本里替换已知的密钥值，agent 用它遮盖实例日志）、
- `templateprobe`（推理模板 L1/L2/L3 校验核心）、
- `testenv` / `integrationtest`（进程内集成测试 harness；`testenv.NewWithExtensions` 带扩展模块启动，`testenv/extmodule` 是各扩展点对假模块的契约测试，`testenv/extsign` 生成测试用的根密钥、发布者证书、信任更新与签名插件包）、
- `benchrun`（一次评测 Run 的执行：预热、按 search 文档逐点闭环/开环发压、把点位结果编成 `status.benchmark` 协议；server 发压、agent 发压与 `gpuworks-agent bench` 共用，两侧只提供状态、警告与逐请求明细的去处）、
- `platformmetrics`（平台自身序列的词表：GPU、dGPU、节点、网络、KV 缓存盘、评测与网关运营指标的名字、单位、label 与含义，与推理词表 `inferencemetrics` 并列，共同构成 `GET /api/v1/monitor/metrics` 的指标目录；纯叶子，agent 与 server 共用；`TestEveryMetricLiteralIsRegistered` 扫描 agent、server 与 UI 源码，要求出现的每个指标名都已登记）、
- `agentconf`（agent 启动配置的唯一定义，叶子包：`<state>/gpuworks-agent.conf` 的字段、校验、读写、默认监听地址 `DefaultListen`，以及供所有脚本读取主机上 agent 配置的 shell 函数 `ShellFuncs`，同时识别较早安装的命令行形式；agent 的 `configure`/`run`/`smoke`/`upgrade` 与 server 的安装、预检查、卸载、带外恢复共用，见 [ADR 0051](../adr/0051-agent-launch-configuration-file.md)）、
- `hwident`（硬件身份加盐的唯一产地：原始序列号或 UUID 变成按调用方盐不同的摘要与原始值的最后 4 个字符；节点身份、管理 server 的主机身份与诊断信息收集共用；纯叶子，agent 也可以用）、
- `launchd`（Mac agent 的 launchd 任务唯一产地：label、plist 位置、plist 编解码，以及 `install-service`/`uninstall` 用的安装与移除序列；纯叶子，agent 安装、server 查找已有 agent 共用）、
- `version`（server 与 agent 共用的构建版本、提交、构建时间与发布渠道）、
- `experience`（`gpuworks experience` 进程：一个带 guard 的控制台、模拟节点 fleet、为所有模拟实例应答的引擎宿主、离线 HF 仓库、种子数据与持续的轻量流量；guard 按路由器自己的路由模式判断请求，写默认拒绝，读默认放行但沿用 `aihelper` 不可读的路由一律拒绝）、
- `parentwatch`（父进程消失即结束子进程的工作，体验环境与其模拟节点共用）、
- `debugsrv`（由 `SIGUSR1` 按需触发、仅监听 loopback、超时自动关闭的 `/debug/pprof` 调试端点，常态零暴露面）、
- `filelock`（本地状态目录的进程级咨询文件锁）、
- `listenercall`（承载单次请求的精确 listener 清理归属）、
- `nodeenv`（按观察到的宿主事实识别云厂商托管环境，如 AutoDL）、
- `selflog`（把进程自身的 `slog` 记录经有界队列桥接到日志中心，慢消费只丢自身日志而不阻塞日志器）、
- `sqliteutil`（不持有连接的 SQLite 共享打开、诊断、快照与租户辅助）、
- `storagerules`（server 与 agent 共用的存储定义与挂载选项校验规则，确保两端判定一致）、
- `sudowrappertest`（测试夹具，复现 EL8 `gcc-toolset-9` 抢占 `PATH` 上 `sudo` 的环境）、
- `uiassets`（纯离线 Go 测试，校验 `ui/public` 与 `ui/src` 的静态资源与厂商标识，无需浏览器或前端工具链）、
- `uninstallcheck`（卸载组件前的宿主观察结果类型）、
- `wsconn`（将 WebSocket 适配为 yamux lane 所用的 `net.Conn`，规避底层写超时粘性标志导致的误断连）。

## 辅助 cmd

主二进制入口为 `cmd/gpuworks`（server）与 `cmd/gpuworks-agent`（agent）；其余辅助命令如下：

- `cmd/gpuworks-dist`：发布通道目录树的生成与核对（`assemble` 签名索引、`verify` 逐源读回、`newer` 防乱序、`prune` 挑旧版本），由 `scripts/publish_dist.sh` / `make dist-publish` 与 CI `release-publish` 调用；上传用 rclone，本工具不持有存储凭据。
- `cmd/gpuworks-image-manifest`：从 gpuworks-runner 构建矩阵生成系统镜像目录 manifest（即内嵌种子 `imagecatalog/catalog-seed.json`，随发布进入发布通道），由 `make image-manifest` / `make image-manifest-verify` 调用；每个版本的 `registry_sources` 由 pullref 出厂改写规则推出，镜像仓清单只在 `pullref` 定义。
- `cmd/gpuworks-pack-catalog`：校验并打包推理目录为内容寻址归档。
- `cmd/template-probe`：推理模板目录 L1/L2/L3 校验 CLI（`l1|l2-command|l3|classify|alignment|calibrate`），面向目录维护者与 CI。
- `cmd/gpuworks-catalog-model-config`：从 spec 声明的仓库拉真实 config.json，回填推理目录包的 `model_config`（估算子集），使部署期不需再取远端；gated 仓库需 `HF_TOKEN`，读不到的走 `fallback-sources.json`。默认只报告，`-write` 才落盘。

## 测试资产（`test/`）

- `l2/`（`-tags=multiproc`，真实 server/agent 二进制多进程）、
- `l3/`（`-tags=docker`，容器级）、
- `l3kind/`（`-tags=kind`，基于 kind 的 Kubernetes DaemonSet、agent 升级与镜像导入测试）、
- `l4/`（`-tags=cloudgpu,<provider>`，云/真机；`l4/cmd/` 含 `cleanup-leaked`、`prepare-compshare-golden`、`prepare-aliyun-golden`、`ascend-nerdctl-verify`）、
- `netinventory/`（RoCE 与网卡清单测试）、
- `fixtures/`（共享测试夹具，如 `nfs-fault`）、
- `fake-engine/` / `fake-model/`（fake 引擎镜像与 tiny 模型）、
- `fake-modelhub/` / `fake-digitalocean/`（真机测试用的独立进程：Hugging Face/ModelScope 镜像站与 DigitalOcean API 的 fake，后者的实现在 `internal/testenv/fakedigitalocean`、Go 测试可在进程内启动；不进发布包）、
- `ocifixture`（确定性合成 OCI 镜像，覆盖硬链接/软链接/whiteout/opaque dir/大 layer 等 Dockerfile 表达不了的边界）、
- `runtime-wrapper-*`（runtime 包装镜像）、
- `e2e/`（Playwright Python 脚本，真 Chrome 跑 Playground/推理目录验收，只属于显式 gpu3/L4 job，不进离线 suite）。

## 前端（`ui/`）

React + Vite，构建产物输出到 `internal/server/webui/dist` 被 server `go:embed`。参数字典由 server `/engines` 下发，**不硬编码进前端**。i18n：`ui/src/i18n/`（en/zh locales）+ `ui/i18n/`（glossary、review 状态），`make i18n-check` 是 `make ui` 的前置。
