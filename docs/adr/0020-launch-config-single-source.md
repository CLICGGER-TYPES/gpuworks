# ADR 0020: 启动配置单一事实源——一套字典化参数，命令模式是唯一特殊通道

日期: 2026-09-15 · 状态: 已接受（取代 ADR 0007 决策 3 的合并优先级；ADR 0009 决策 7 的 args 存储形态不变，导入与部署时按本 ADR 拆分；ADR 0013 的 `manual` 模式成为唯一绕过参数字典的通道。评审稿与目录统计见 `artifacts/archive/2026-09-16-launch-config-single-source/plan.md`）

## 背景

显存利用率一个参数在仓库里有三种"默认"：参数字典的表单默认 0.92、估算/调度在四个函数里各自写死的回退 0.9、引擎自身缺省时的值。表单滑条只渲染默认值而不赋值，用户不碰滑条提交的请求里就没有这个 key，于是同一次部署：屏幕显示 0.92，估算与准入按 0.9，vLLM 恰好也按 0.9，SGLang 按自己的公式。

根因不是常量没统一，而是同一份启动配置在系统内部有两种表示：类型化的 `quick_params` 与自由文本的 argv（目录 spec args、用户 extra_args）。二者只在命令拼装的最后一刻按三层优先级合并（`deploy/args.go`），估算器却在合并前只读 `quick_params` 一份。内置目录 962 个档位中 839 个在 args 里写了字典内 flag（`--dtype` 144、`--quantization` 42、`--kv-cache-dtype` 8……），这些值引擎全部拿到、估算器一个也看不见。

ADR 0007 决策 3 已经规定"导入时能映射参数字典的拆成 key-value，映射不了的逐字透传"，ADR 0009 扁平化目录时把 args 改回原始 JSON 列，导入期拆分随之消失；反解代码 `ReverseArgs` 保留至今，生产代码零调用。

## 决策

1. **参数字典是唯一产地。** `deploy/param_specs.go` 一行一个参数，持有 key、类型、控件、默认值（可按引擎分列）、别名（如 `half → float16`）、每引擎的取值 flag 与关闭 flag（布尔参数的 on/off 两种形态）。所有默认值、枚举、上下限、key↔flag 映射只从这里读；`sglang.go` 手写的映射表、`ValidateQuickParamsForEngine` 手写的枚举、前端硬编码的 key 列表、`structuredQuickFlagSet` 与 `ReverseArgs.booleanFlagValue` 里的极性例外全部删除。
2. **写入边界物化一次。** `evaluate` 与 `create` 经同一个 `deploy.Materialize`：请求字段、extra_args、目录 spec args 按"显式字段 > extra_args > 模板 args > 字典默认"合并成一份完整的类型化配置，字典内 flag 从 args 里拆进字段，字典外 flag 留作残余 args。extra_args 里的字典内 flag 搬入字段并在响应里回显 `moved`；与显式字段值冲突时拒绝（ProductError `LAUNCH_CONFIG_CONFLICT`，同时给出两个值）。此后系统内部不再有第二种表示。
3. **未设置即引擎默认，服务端不发明值。** 持久化配置只记录用户字段、extra_args 与模板陈述过的值；没有任何一方陈述的 key 保持未设置，含义是"用户没有选择，引擎自身默认生效"，argv 不发射它。参数字典的默认值是表单的初始值：前端创建部署时提交它显示的每一个值，所以新建部署的 argv 与界面所见一致（vLLM 显存利用率默认 0.9，与引擎自身默认相同；SGLang 0.88）。重新评估时，服务端回填且用户未编辑的显示值不提升为显式字段，避免旧模板或字典默认覆盖新模板。用户编辑、显式清空以及从 extra_args 搬入字段的选择继续保留；当前评估完成后，创建请求确认整份显示配置。估算所需而未设置的利用率在 planning 一处按字典默认解析（`deploy.DefaultGPUMemUtil`），估算、reserve、scheduler 不再各自回退，无效值是错误。字典标为 `Automatic` 的 key（如 `max_model_len`）由估算器从模型事实（config.json）推导，不发明数字。`dtype` 类硬件相关 key 允许 `auto` 作为显式值，如何按节点解析见 `todo.md` T6，不在本 ADR。
4. **快照是启动的唯一输入。** `Deployment.QuickParams`（完整配置）、`Deployment.ExtraArgs`（用户残余）、`CatalogSelectionSnapshot.extra_args`（模板残余）在创建时写定，实例启动只读它们，不回目录。这与 ADR 0002 一致，也是现状，只是快照内容从原始 args 变为拆分结果。
5. **读者只读这一份。** argv 组装、估算与调度、表单渲染、模板偏差判定、已部署实例的显存账本都从持久化配置取值。argv 组装的层间规则只剩两条，且都只作用于字典外的残余：用户残余覆盖平台注入的同名 flag（`--host` 等）；用户残余覆盖模板残余的同名 flag。
6. **命令模式 `manual` 是唯一例外。** 用户接管整条命令时，命令文本是真源：估算不适用并在界面明示，表单参数字段置灰；放置输入（GPU 数、TP、显存限额）仍来自表单，准入按权重加 reserve；平台仍改写 `--port` 与 `--served-model-name`。`engine` 与 `image-entry` 模式不在例外之列。
7. **目录文件格式不变。** 作者仍在 `args` 里写 argv；`ReverseArgs` 从 `inferencecatalog` 下沉到 `deploy`，导入时校验字典内 flag 的值能被字典解码，解码不了即拒绝导入。`--quantization`（引擎量化方法，如 `modelslim`）与 `weights.quantization`（权重格式，如 `int8`）是两个词汇，保留各自含义，不做一致性校验。
8. **存量数据在 server 启动时归一化，且升级不改变任何存量部署的启动参数。** `store` 不能反向依赖 `deploy`，归一化放在 `app` 启动阶段：逐部署把旧的 `QuickParams + ExtraArgs + 快照 args` 里字典内的 flag 拆进字段，只拆分、不补值，幂等，失败则启动失败；归一化前后实例的 argv 逐字相同。旧数据里字段与 extra_args 的冲突按旧语义（extra_args 胜）处理，不报错。

## 后果

- 正面：估算器与引擎读同一份值，不再靠手工同步；升级不会改变存量部署的启动参数；新增一个普通参数只改字典一行；删除的重复包括五处 0.9、SGLang 手写映射（19 项，字典同列另有 2 项手写表遗漏，正是漂移的实例）、62 行三层合并、131 行模板偏差比对、前端 46 个 key 与 16 条规则副本、`templatePrefillValues` 的 args 解析、`diskKVTransferConfig` 的 16 线程默认。
- 负面与约束：extra_args 对 API 直接调用方的语义变化（非冲突自动搬入并回显，冲突返回 400）；经界面新建的 SGLang 部署从"引擎自算 mem-fraction"变为显式 0.88，需真机验证，存量部署不受影响；界面上的布尔开关总是显式提交，新建部署的 argv 因此含 `--enable-prefix-caching`、`--enable-prompt-tokens-details` 等 flag，而 API 调用方省略的 key 保持引擎默认；目录作者需要知道 args 里的字典内 flag 会被拆进字段。
- 被否方案：运行时 resolver（每次构造估算输入时读四个来源合并，把双表示固化成制度）；argv 作为真源、估算器反解（调度器先定 TP、argv 依赖 TP、估算又要读 argv，成环）。

## 修订（2026-11-02）

决策 7 的「解码不了即拒绝导入」改为不阻止导入：只有一个 key 拥有的 flag 若带着字典解不出来的值，flag 和值原样留在残余 args 里交给引擎，导入给出 `CATALOG_ARG_PASSED_THROUGH` 警告。原因是字典总落后于引擎（新的 tool call / reasoning parser、KV 精度不断加入），拒绝导入等于让平台的词表决定模板能不能用，作者被迫绕道（例如为了用 Ascend 的 int8 KV cache 把整个档位改成 callable 引擎）。代价是这样的值不进入类型化配置，部署表单和显存估算看不到它；内置目录出现该警告时更新字典。

## 启动功能快照（2026-11-03）

功能准入消费 ResolveLaunch 生成的真实可执行 argv 与结构化拓扑，参数名词表由 internal/engines 维护。RequestedFeatures 随现有 ResolvedLaunch 快照下发；agent 核对该快照和 desired state 的显式结构字段，不反向解析 shell。预览与实际创建都使用同一个 resolver；预览明确采用功能收集模式，不靠未分配 GPU 等字段组合隐式选择校验模式。

未知入口、动态 shell 和不可识别的功能值记为 CommandKnown=false。显式受限目标拒绝无法确认的命令，未声明该限制的目标保留既有自定义命令行为。历史无快照协议保留结构检查。该快照用于准入，不成为估算器反解 argv 的第二个配置源；估算继续消费既有 LaunchConfig。分区状态仍由 partitioncap 唯一推导。

## vLLM 原生上下文适配（2026-11-16）

决策 3 的 `Automatic` 数值推导不代表引擎原生内存拟合。新建普通 vLLM 命令在镜像版本已知且不低于 0.14.0 时，由字典默认显式记录 `max_model_len=-1`，发出 `--max-model-len auto`。零仍表示省略；模板或用户数值优先，显式 unset 和存量编辑不补默认。`auto` 字符串与 `-1` 在写边界归一为同一整数，不保留一份与 typed 配置分离的残余参数。估算只保留模型窗口上限，真实拟合长度仍需运行时证据。SGLang 和 Omni 阶段不继承这一默认策略。

## 切换引擎与用户参数校验（2026-11-17）

切换镜像或模板使引擎变化时，上一引擎回显的未编辑默认值需要重新求值。用户选择的共享参数继续保留，由目标引擎校验；目标字典未发布的字段不进入结构化请求，草稿保留以便切回。字典声明的负数自动哨兵仅表达当前引擎的自动选择：目标字典没有相同哨兵时清除数值，让目标引擎重新决定，不把 vLLM 的 `-1` 作为 SGLang 的上下文长度。此规则同样适用于用户显式点击“自动”以及清空数值后重新得到的默认值。

新请求的结构化字段和用户 `extra_args` 使用相同的目标引擎校验。编辑预览保留同一引擎、词法 token 序列未改变的历史残余参数；不能因只修改名称就重新拒绝它们。新建部署或修改后的参数仍执行新校验。HTTP 编辑的 `dry_run` 和实际保存与 evaluate/create 共用该校验入口；非法修改返回 400 且不写入草稿，原样历史 token 与手写命令保留既有豁免。目标字典已知的非法值在评估和创建时指出错误，保留用户文本供修正。仅在其他引擎字典登记的 flag 不足以证明目标 CLI 不支持：评估返回 `EXTRA_ARGS_ENGINE_UNVERIFIED` 警告并原样透传，不阻止创建。例如 SGLang 已支持 `--cpu-offload-gb`、`--stream-interval` 和 `--data-parallel-size` 别名，平台字典尚未登记这些写法。不能把“目标字典没有收录”直接等同于无效：所有字典均未知的高级 flag、开放 parser 的插件名仍可透传。目录模板的导入警告、历史部署归一化和手写命令的既有通道不变，不在部署时重新限制其原始 argv。

## 参数文本的引号规则（2026-12-02）

额外参数、`engine`/`image-entry` 模式的 Cmd 覆盖与 Entrypoint 覆盖写成文本时共用一个切词器（`deploy.parseArgvText`），按 POSIX sh 的引号规则读、不做展开：双引号内的反斜杠只转义 `\`、`"`、`$`、`` ` `` 与换行，在其他字符前原样保留；单引号外的反斜杠加换行是续行，两个字符都去掉；引号外其他位置的反斜杠仍转义下一个字符，单引号内仍一律原样。此前双引号内的反斜杠会转义任何字符，`"^\d+$"` 被读成 `^d+$`，照 shell 习惯写的正则、Windows 路径与 JSON 转义被静默改值；引号外的续行把换行留在下一个词里，`--a 1 \` 换行 `--b 2` 被读成 `"\n--b"`（GWKS-634）。

额外参数仍满足决策 8（升级不改变存量部署的启动参数）：服务端每次启动的归一化把 `deployments.extra_args` 写成 `deploy.FormatArgsText` 的规范形式。规范形式里凡含反斜杠、引号或 `unicode.IsSpace` 认定的空白（不只 ASCII 空白）的 token，以及以 `[` 开头的 token，都放在单引号里；双引号外没有任何内容，单引号外的反斜杠只有 `'\''` 里的那一个，所以按新旧规则读出的 argv 相同。此前 `FormatArgsText` 只给 ASCII 空白加引号，含不换行空格（NBSP）这类空白的 token 会在下一次启动的归一化里被切开，以 `[` 开头的首个 token 会让文本被当成 JSON 数组读；本次一并修正，规范形式由随机 token 的往返与形式测试守护（`TestFormatArgsTextCanonicalForm`）。

`container_overrides` 里非 `manual` 模式的命令与 entrypoint 文本是决策 8 的已知例外。它们不经归一化，按用户原文保存：此前按空白切词，反斜杠和引号原样进 argv；GWKS-627 改为按引号切词，本次再改反斜杠。两次改动之间没有发布版本，对已发布版本而言，文本里带引号或反斜杠的行只变化一次，写在下一个版本的升级须知里。这段文本只在渲染实例的启动配置时解析（`deploy.ResolveLaunch`），所以变化不在升级时发生，而在实例下次重新渲染（重建、重启或迁移）时生效。没有为它加一次性迁移（把原文按旧读法冻结成 JSON 数组）：发布前核查的两个测试环境（一个是有 94 个部署的发布验证环境）里这样的行都是 0 条，迁移带来的风险大于收益；以后若在其他站点发现存量行，再按升级须知处理。

手工命令（`manual`）是 shell 脚本，不经过这个切词器启动；平台只为分析读它（`deploy.LaunchArgs`：端口、服务名、并行度、可同时服务的请求数），新规则与 `sh` 一致，读得更准，尤其是用 `\` 续行写的多行脚本。网关按运行中实例的 desired state 实时读这些事实，所以这项变化在升级后立即生效，不必重启实例。

## 用户指定的 API 端口与引擎 API key（2026-12-21）

决策 6 的「平台仍改写 `--port`」改为：**单机、非 PD 部署自己的命令写出的端口号就是它的 API 端口**。

- 哪里算写了端口：`engine` 与 `image-entry` 模式看用户额外参数里的 `--port`，用户没写时看推理模板参数里的（模板的值不是端口时不算，也不拒绝，部署时可以改写），`manual` 模式看手工命令里写成数字的 `--port`（`deploy.RequestedAPIPort`）。写成变量（`${GPUWORKS_API_PORT}`、`$PORT`）或没写，仍由平台从引擎端口段分配。同一段手工命令写了两个不同的数字、或数字不是 TCP 端口，评估与创建拒绝（`REQUESTED_API_PORT_AMBIGUOUS`、`REQUESTED_API_PORT_INVALID`）。
- **硬约束。** 节点上该端口被占（其他实例的引擎可能还在监听：停止与失败以外的状态，含同一部署排空中的副本；或 agent 上报的监听），该节点就放不了这个副本，调度原因 `engine_port_taken`：自动放置换一个端口空闲的节点，没有就等；钉了节点的部署在评估与创建时直接拒绝（`REQUESTED_API_PORT_TAKEN`）。不退回到平台分配的端口：退回等于又一次悄悄改写用户写的值。
- 端口段外的端口没有监听上报，平台不预判；agent 启动前的端口检查照常以 `ENGINE_PORT_REFUSED` 报告实际冲突。
- 端口可以在引擎端口段外。存在 Kubernetes 入口且端口不在其引擎端口段内时，评估提醒（`REQUESTED_API_PORT_OUTSIDE_KUBE_RANGE`），不拒绝。
- 每个节点只能放一个用这个端口的副本，评估提醒扩容可能一直等端口（`REQUESTED_API_PORT_SCALING`）。
- 多机与 PD 部署不能指定：各 rank 共用一段命令，端口由平台按 rank 分配。用户额外参数里写了 `--port`、或手工命令里写了端口号，评估与创建拒绝（`API_PORT_MULTI_RANK`）；已存部署的编辑不改命令时不拒绝，存量命令里写的端口照旧被改写。
- 单机「编辑命令文本」的初稿由服务端给出，端口写成 `${GPUWORKS_API_PORT}`，不再是预览占位的 `30000`。迁移 332 把存量单机非 PD 部署与推理模板手工命令里写成数字的 `--port` 改写为 `${GPUWORKS_API_PORT}`，展开后与升级前逐字相同（决策 8）。
- `--host` 不在此列，平台不检查也不改写。

**引擎 API key。** 用户给 vLLM 或 SGLang 的 `--api-key`（vLLM 另认 `VLLM_API_KEY`）由服务端从最终启动参数读出，写进启动快照（`ResolvedLaunch.EngineAPIKey`），平台访问引擎的每条路径都带 `Authorization: Bearer <key>`：网关（含健康检查、playground、批处理、PD 的 prefill 请求）、单实例评测，以及 agent 的健康检查、端口身份核对（`/v1/models`）、OpenAPI 读取、休眠状态与指标抓取。网关转发时客户端的平台 key 照旧去掉，不会传给引擎。引擎只保护 OpenAI API（vLLM 的 `/v1` 等前缀；SGLang 除 `/health*`、`/metrics` 外几乎全部），此前写了 key 的部署对网关全部 401。key 写成 shell 变量时平台读不到，评估提醒 `ENGINE_API_KEY_UNRESOLVED`。agent 不解析 shell，只读快照里的字段；旧 agent 不读这个字段，照旧不带 key。
