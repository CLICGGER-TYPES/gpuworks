# ADR 0102: 按租户与账号的计数上限与资源范围：扩展推表，核心在准入与网关执行，从不驱逐

日期：2026-12-02 · 状态：提议中（依赖 [ADR 0084](0084-extension-levels-and-table-kind-registry.md) 实施步骤 1、2 与 [ADR 0099](0099-resource-ownership-classified.md)；补充 [ADR 0071](0071-installable-extensions.md) 决策 8、13 与 [ADR 0084](0084-extension-levels-and-table-kind-registry.md) 决策 7；与 [ADR 0094](0094-tenant-as-ownership-scope.md)、[ADR 0101](0101-action-authorization.md)、[ADR 0103](0103-metering-facts.md)、[ADR 0105](0105-held-actions.md) 一起读）；2026-12-11 修订：决策 4 的 `nodes` 可按账号收窄；2026-12-12 修订：选节点路由也按租户与账号范围之交过滤或标记节点，尚未实施

## 背景

多个租户（[ADR 0094](0094-tenant-as-ownership-scope.md)）共用一台 server 时，要能限定一个租户、一个账号最多占多少（卡、显存、部署、副本、key、批处理、网关请求），以及它的部署能用哪些节点、模型、镜像与优先级类。今天核心里没有任何按租户或账号的上限：

- 已有的限制都是整台安装的。`fleet_capacity`（`pushstate/capacity.go`、`fleetcap/fleetcap.go`）限有卡节点数与卡数，在节点接入时拒绝、超出的节点被保持在调度之外；`node_holds` 把点名的节点保持在调度之外；卡级保持（`CardSchedulingHolder`）按卡。三者都不认识租户或账号。
- 网关只有两种拒绝：繁忙婉拒 429 `MODEL_BUSY`（`proxy/busy_reject.go`，[ADR 0083](0083-busy-rejection-for-upstream-gateways.md)），按进程计数；公开路由按客户端地址限流 429 `TOO_MANY_REQUESTS`（[ADR 0088](0088-extension-public-routes-under-a-platform-limit.md)）。都不按调用方的账号。
- 可用性表的行带 `limits`（`extapi.Limit`，`dim` 与 `max`），但那是某个功能「可用到多少」的回答，由实现该功能的模块自己读；核心不为它数任何东西。
- 没有按归属的汇总：`planning/fleet_cards.go` 的 `FleetCards`、`FleetAllocations` 按节点与卡算占用，从不按部署的归属汇总。

决定落在哪里，代码里已经清楚：

- 部署创建（`deployment/create.go` 的 `createOnce`）按步骤走，`persist` 之前不写任何行；扩容（`api/deployments_replicas.go` 的 `scaleReplicas`）只记下想要的副本数，容量在启动时查。
- 启动在 `controller/unit_launch.go` 的 `persistGeneration` 里一个事务写下一代实例（`store.CreateInstances`，提交后发布）。在这次写入之前已经有一条拒绝路径：外部资源预留不成时（`inferenceNodeHandlerBeforeCreate`），`controller/reservation_refusal.go` 的 `recordReservationRefused` 记下一条 `scheduler.Reason`，副本等待，什么都不写。
- 放置的候选来自 `controller/unit_pool.go` 的 `poolNodes`，节点资格由 `planning/node_requirements.go` 的 `MatchRequirements` 判断。
- 网关 `proxy/proxy.go` 的 `Handler` 先 `authenticate`（`identifyKey` → `store.ResolveAPIKey`，有缓存），再 `serveAuthenticated`；token 数要到响应结束（`acct.FinishResponse`）才知道。

[ADR 0084](0084-extension-levels-and-table-kind-registry.md) 决策 7 把「计数上限」与「资源范围」列为要各自由 ADR 决定的表种类。给多少是外部的决定（套餐、组织结构、定价，定价不在核心）；数与执行只能在核心：判断发生在放置与每个请求上，而用量只有核心知道。

本 ADR 里「归属方」指被限的租户或账号；推表的扩展叫「推送方」（`pushstate` 代码里它叫 owner）。

## 决策

1. **计数上限是一种限制类表 `count_limits`，同一归属方、同一维度取最小。**
   - 归属方只有两级（ADR 0094）：租户，或（租户、账号）。行用核心 id 引用它们（ADR 0071 决策 8）：`tenant_id` 是租户 id，`user_id` 是账号的用户 id（与 ADR 0101、0105 的行同名）。部门、项目这类更深的组织由扩展摊平成按租户、按账号的行。用量记在哪个账号上：部署、它的实例占的卡与显存和它的副本，记在部署的 `owner_account_id`（[ADR 0099](0099-resource-ownership-classified.md)：创建它的账号，创建时写下；克隆是一个用例，属主是发起克隆的调用方；与部署同一租户）与部署的租户上；API key 与批处理记在它们的 `user_id` 与租户上；网关请求见下面「网关维度」一条。账号行点名的账号不在该租户里、或已不存在时，这一行不匹配任何东西，与 `node_holds` 里点名不存在的节点一样。
   - 一行是（`tenant_id`、可选的 `user_id`、`dimension`、`cards` 维度可选的 `gpu_model`、`max`、可选的 `notice`）。`max` 是 0 到 2^53−1 的整数，0 表示不允许任何新的占用。`notice` 是推送方清单里的码，随拒绝一起带出，与 `fleet_capacity` 的 `refuse_node` 相同。
   - 没有行就是不限，即今天的行为。多个推送方对同一个（租户、账号、维度、卡型）的行取最小，装一个扩展永远放不松另一个扩展的上限（ADR 0071 决策 8、ADR 0084 决策 4）。它是限制类：推送方掉线时照常执行，永不失效；推送方死了而某条上限必须放宽时，走限制覆盖（ADR 0071 决策 10），只能调高一条。
   - 一次准入同时查两层：账号的用量对账号行，租户的总用量对租户行。对一个账号显示的有效上限是两者中更紧的那个。
   - 维度是封闭的清单，每一项都是核心自己数得出来的：

     | 维度 | 数什么 | 在哪里查 |
     |---|---|---|
     | `cards`（可带 `gpu_model`） | 活着的实例占的卡：一个实例占几张算几张，共卡的切片也算一张；带 `gpu_model` 时只数该卡型（值同系统标签 `gpuworks.ai/gpu-model`） | 启动；创建、扩容、启动部署时先按本次要的数查 |
     | `gpu_memory_mib` | 实例在各卡上占的显存之和，与卡台账同一套算术（`planning` 的 `allocateInstances`）；休眠的实例按醒着算 | 同上 |
     | `deployments` | 未删除的部署，含已停止的 | 创建、克隆 |
     | `replicas` | 想要的副本：未停止的部署的副本数之和，多节点与 PD 部署的一个单元算一个 | 创建、扩容、启动部署；启动实例时按活着的副本 |
     | `api_keys` | API key | 创建 key |
     | `active_batches` | 未到终态的批处理 | 创建批处理 |
     | `concurrent_requests` | 网关的在途请求 | 网关 |
     | `requests_per_minute` | 网关每分钟放行的请求 | 网关 |

   - 清单外的维度整表拒绝，与其他校验失败一样，旧核心不会默默忽略一条它不懂的上限；线上 schema 冻结之后（见「扩展等级」），新增维度是新的 schema 版本（ADR 0071 决策 7）。
   - 网关维度只按账号与租户，不按 key：一把 key 的请求计入它的账号和租户。没有账号的 key（`EnsureDefaultAPIKey` 的 `default`）与开放访问下的匿名请求只计入默认租户的租户行。按 key 限是 key 自己的属性，像 key 的部署范围与优先级绑定那样由 key 的所有者设，不是推送表；本 ADR 不加。
   - token 不是核心的硬上限。token 数在响应结束时才知道（`acct.FinishResponse`），流式响应进行到一半时按 token 拒绝就是打断运行中的工作。token 预算由扩展根据计量事实（[ADR 0103](0103-metering-facts.md)）判断，再转成更低的计数上限（例如把某账号的 `requests_per_minute` 推成 0）或挂起的动作（[ADR 0105](0105-held-actions.md)）。
   - 两种表（本条与决策 4）都是限制类、非特权表：将来对插件包开放时，推送要管理员批准 `push:count_limits`、`push:resource_scope`，风险等级 high，与 `node_holds` 相同，不需要证书授予。`pkg/extapi/permission.go` 为特权表保留的种类 `insert_caps` 计数上限不沿用；它继续保留、仍然没有 schema：去掉它会让在 schema 1 清单里申请 `push:insert_caps` 的包不再通过（ADR 0071 决策 7）。
   - 推来的行持久化为带类型的行（ADR 0071 决策 8 的大表形式，一行一个上限，tick 只写差量），表属于 `pstate` 的推送状态表，是平台数据（ADR 0094 决策 9）。行数上限 `MaxCountLimits` 为 20000：3000 个账号各限六个维度仍在其内。

2. **用量是派生的，核心在内存里数，不另存。**
   - 用量全部能从实例、部署、API key 与批处理的行推出，所以不持久化（不新增无法推出的事实）。启动时与每次重算，一次读活着的实例与台账用的部署（与 `FleetCards` 相同的读：`LiveInstances`、`LedgerDeployments`），再读 key 与未到终态的批处理按归属的计数；实例经它的部署归到部署的 `owner_account_id` 与租户，汇总成按归属方的不可变快照，经 `atomic.Pointer` 发布。有 `count_limits` 行时，启动时的第一次重算在控制器开始放置之前完成。
   - 重算由实例、部署、key 与批处理的变更事件触发，合并后至多每秒一次（与推送表的 tick 相同）。事件只是提示：总线按键合并，落后的订阅方只拿到每个键最后一条，所以不按事件增减计数，而是重算。重算从不随某一次启动或某一个请求发生，也就不会每次启动读一遍整个舰队（`CLAUDE.md` 的规模规则）。
   - 没有任何 `count_limits` 行时不重算，与 `selectPass` 只在设了容量上限时才读舰队相同。
   - 两次重算之间，控制器放行的启动立即记入一份待定用量，直到某次重算读到它们的行；判断与记入在计数器自己的锁里一步完成（与 ADR 0083 决策 4「判断与占位是同一步」同理），同一轮里两个启动不会都用掉最后一份。删除之后用量最多晚一秒下降，等待中的启动最多多等一秒。
   - `deployments`、`api_keys`、`active_batches` 三个对象维度，另在插入的那个事务里按带租户的索引数一次（这是核心自己的 Store 方法，不是挂在写事务里的钩子）：快照给出早拒和拒绝里的数字，事务里的计数保证两个并发的创建不会一起越过上限。
   - 网关维度按进程计数：在途数与每分钟的令牌桶都在各自的 server 进程里，不跨进程汇总，与繁忙婉拒（ADR 0083 决策 8）相同。计数器是原子变量，放在快照编译时为每个有网关行的归属方建好的条目里，换快照时同一归属方沿用同一个计数器；请求路径只读这些条目，从不往 map 里插入。n 个进程承接网关时，一个归属方最多得到 n 倍；核心不提供共享的限流器。需要整台安装精确限流的，放在前面的网关里做，或由扩展按进程数推低上限。

3. **在三处执行，只拒绝新的工作，从不驱逐。** 判断都在动作授权（[ADR 0101](0101-action-authorization.md)）、整台安装的限制（ADR 0088、[ADR 0091](0091-reducing-writes-under-a-platform-limit.md)）与处理函数自己的校验之后。
   1. 意图。写入之前按快照查，超出时回 409 与 `LIMIT_EXCEEDED`（`messages.NewProductError`），参数 `{dimension, gpu_model, level, limit, used, asked, notice}`（`level` 是 `tenant` 或 `account`，`gpu_model` 与 `notice` 没有时省略）。查的地方：部署创建（`createOnce` 里 `persist` 之前的一步）、克隆（今天不走创建：`api/deployments.go` 的 `cloneDeployment` 复制原部署的行后直接调 `CreateDeploymentWithRequirements`；ADR 0099 把克隆改成属主为调用方的用例，意图检查在它成为用例时覆盖克隆）、扩容（`scaleReplicas` 在 `ScaleDeploymentReplicas` 之前，PD 部署的 `PUT /deployments/{id}/pd` 同理）、启动部署（`POST /deployments/{id}/start`）、创建 API key、创建批处理（控制台的 `POST /api/v1/batches` 与网关的 Batch API，`batch/v1.go`）。`cards` 与 `gpu_memory_mib` 在意图处只按活着的用量加本次要的数查，还没启动的想要的副本不算：要算它们就得为每个部署重做放置；准数在启动时。缩减的写入（缩容、停止、删除）从不查上限，与 ADR 0091 的缩减写入同理。
   2. 启动。`persistGeneration` 在预留外部资源与 `CreateInstances` 之前，用这一代的卡数、显存与副本对两层上限查一次；超出时记下 `scheduler.Reason`，码 `count_limit_reached`，参数 `{dimension, gpu_model, level, limit, used, asked}`，按 `recordReservationRefused` 的方式每个窗口记一次，副本等待，什么都不写。补一个失败实例也是新的启动。调低上限使它低于当前用量时，运行中的实例照常运行，只是不再启动新的（ADR 0071 决策 13）；不为腾出额度去让卡、迁移或停任何实例。唤醒休眠的实例不是启动，不查（休眠实例本来就按醒着计数）。
   3. 网关。`Handler` 在 `authenticate` 之后立刻查，`AuthenticatedHandler`（控制台 playground，计入会话的账号）与进程内请求（批处理代用户发的请求，`proxy/inprocess.go`）同样查：一次原子读快照，按账号、按租户各一次 map 查找，再对查到的条目里的原子计数器做一次比较并加一；放行路径零分配。超出时回 429 与 `REQUEST_LIMIT_EXCEEDED`，参数 `{dimension, level, limit}`，`type` 为 `invalid_request_error`（ADR 0083 决策 6：只有 5xx 用 `server_error`），带 `Retry-After`：在途数为 1 秒，每分钟为拿到下一个令牌所需的秒数（向上取整，至少 1）。拒绝值在快照编译时按行预先建好。被拒的请求不是任何部署的请求：不留请求记录，不更新部署的最近请求时间（同 ADR 0083 决策 6）。在途数在响应结束时减去，包括客户端断开。`requests_per_minute` 是容量为 `max`、每 60 秒补满 `max` 的令牌桶。

4. **资源范围是限制类表 `resource_scope`，按租户、每一类各自取交集；`nodes` 支持按账号进一步收窄（2026-12-11 补充）。**
   - 一行是（`tenant_id`、可选的 `user_id` 与四类各自可选的范围）：`nodes`（`ids` 与 `selectors`）、`models`（`{source, source_id, revision}`，`revision` 可省）、`images`（镜像仓库，不带 tag 与 digest）、`priority_classes`（优先级类 id）。`user_id` 省略或为 0 表示租户级；`user_id > 0` 表示账号级，**只允许填写 `nodes`**（账号级行携带 `models`、`images` 或 `priority_classes` 时整表校验拒绝；目录与优先级类仍是租户的边界）。账号行点名的账号不在该租户里、或已不存在时，这一行不匹配任何东西，与决策 1 的 `count_limits` 相同。某一类没写，这一类全部可用（今天的行为）；写了空列表，这一类一个都不能用。同一层（同租户或同账号）多个推送方的行，每一类各自取交集；`nodes` 在执行时取租户级集合与部署属主账号（`owner_account_id`）级集合的交集，所以账号级范围只能进一步收窄租户范围，从不放宽。
   - 节点用 `ids`（核心节点 id）或 `selectors`，任一命中即在范围内。选择器用部署节点要求的语言（`nodelabel.Requirements`：每个键都要满足，节点带该键的任一值即满足；系统键按 `planning.SystemLabels`，与 `MatchRequirements` 相同）。schema 1 只接受写入的标签与从节点行和卡推出的系统键；网络与存储的键在校验时拒绝：它们依赖的事实不在节点变更主题上，编译出的节点集合跟不上它们。
   - 模型按身份选目录条目，而不按目录 id：来源与来源 id（`models.source`、`models.source_id`），可再带 `revision`，省略时该模型的每个 revision 都在范围内。模型是平台的共享目录行（[ADR 0099](0099-resource-ownership-classified.md)），按 id 也能引用，但身份更合适：范围要能写下平台还没登记的模型，而一个模型删掉后再登记会得到新 id，按 id 的范围会悄悄不再匹配它；推送方本来就按仓库 id 认识模型。这是 ADR 0071 决策 8「行引用核心 id」的一个例外，理由同样适用于镜像：镜像按仓库（不带 tag 与 digest），因为部署的 `image` 是一个引用字符串，不一定对应镜像表里的一行。优先级类是平台数据（ADR 0094 决策 9），按 id；全局默认类总在范围内，因为不带类的请求跑在它上面。
   - 编译：快照重建时把每个租户的节点范围与每个带 `nodes` 行的账号的节点范围分别算成节点 id 集合（账号集合在编译期即与所属租户集合求交），在 `store.NodeFleetTopic` 事件与节点标签写入（`Store.SetNodeLabels`）之后合并重算，一次读舰队。放置时按部署的 `(tenant_id, owner_account_id)` 取对应节点集合（无账号行时回退到租户集合），每个候选仍只做一次 map 查找，不分配；不在每个候选上为范围再跑一遍 `MatchRequirements`（它会分配）。
   - 执行点：
     - 放置的候选过滤：`poolNodes` 读出的候选、创建时的自动选点与部署表单的自动放置预览，范围外的节点不是候选；按部署的 `owner_account_id`（创建时为当前调用方）叠加账号级 `nodes` 范围。
     - 写入前的校验，回 403 与 `SCOPE_NOT_ALLOWED`，参数 `{kind, name}`（`kind` 为 `node`、`model`、`image` 或 `priority_class`）：创建、编辑（`PUT /deployments/{id}`）、克隆与扩容的 `place_on` 点名的节点、模型与镜像；API key 的优先级绑定（`setAPIKeyPriority`）；批处理与基准测试所带的优先级类。节点校验对创建与克隆按当前调用方、对编辑与扩容已有部署按该部署的 `owner_account_id`（与决策 1 的计数上限归属一致，避免同租户其他账号编辑时绕过原属主节点范围）叠加账号级 `nodes` 范围。本条不放宽 ADR 0101 决策 9 对非默认租户节点列表读面的限制。
     - 部署表单的选节点（2026-12-12 补充）：选节点路由（动作暂定为 `nodes.pick`，由引入选节点路由的改动定义；[ADR 0136](0136-tenant-accounts-sign-in-and-compatibility.md) 实施状态只提到它；路由与动作都还没有落地）按与写入前校验相同的有效范围过滤或标记节点：创建（含克隆）时是租户范围 ∩ 调用方的账号范围；编辑或扩容已有部署时，请求点名部署，服务端在调用方的租户里读出它的 `owner_account_id`，范围是租户范围 ∩ 这个属主的账号范围，调用方要能做选节点所服务的那次写入的动作（编辑为 `deployments.update`，扩容为 `deployments.operate`），检查与答复同那条路由。范围外的节点或者不列出，或者列出并标为不可选，带服务端算出的原因码 `outside_resource_scope`；取哪一种由实现选节点路由的改动定下并写进 API 参考，选节点路由给出的计数与单个节点的答复都按同一个有效范围。这对每个调用方都适用，默认租户在内：表单仍经 `GET /api/v1/nodes` 选节点的地方，评估接口给每个节点的资格同样以 `outside_resource_scope` 标记范围外的节点。控制台只按答复显示与禁用，不自己判断哪个节点在范围内。没有这一条，受限的账号能在表单里选中范围外的节点，到提交时才被 `SCOPE_NOT_ALLOWED` 拒绝。每个节点用编译好的同一个节点集合做一次 map 查找。
     - 网关：`decidePriority` 之后，请求所用的类不在范围内时回同一个码，一次查找，拒绝值预先建好。
   - 范围的变化从不移动运行中的实例。收窄后，范围外节点上的实例继续运行，但不在那里补；钉在范围外节点上的部署补不了，等待，原因 `outside_resource_scope`；模型或镜像出了范围的部署，运行中的实例继续，新的启动以同一原因等待。
   - 范围只缩小可用的东西，从不增加：它不能让租户用到核心没有的镜像或模型，不授予设备，不改节点要求。
   - 行同样持久化为带类型的行，平台数据，带 `user_id` 列（默认 0）；单个归属方（租户或账号）每一类的条目数上限与 `MaxNodeHolds`（10000）相同，表总行数上限同 `MaxCountLimits`（20000）。

5. **与现有的保持并存，全部放行才放行。** `node_holds`、`fleet_capacity` 与卡级保持仍然按整台安装，线上格式、持久化与黄金文件不变。新的两种按归属方。一个节点要不被保持、在租户的范围内、满足部署的节点要求，才是候选；一次启动要放得进容量，也不超过两层计数上限，才写下。各自的拒绝用各自的码，不合并成一个。

6. **上限与用量由服务端算好，经 DTO 给控制台与扩展。**
   - 一条读路由（动作 `limits.read`，成员级，[ADR 0101](0101-action-authorization.md)）给出调用方租户的每个受限维度：租户这一层，以及租户内各账号（分页），每一项有有效上限、已用、还能要多少、由哪一层定（`tenant` 或 `account`）、推送方的 `notice`。按 ADR 0101 决策 8，租户内每个账号看得到租户的全部行，所以成员与租户管理员看到的是同一个视图，没有管理员才有的更宽的读。平台管理员跨租户读（名字以 `AcrossTenants` 结尾的方法，ADR 0094 决策 9.3）。没有有效上限的维度不列出，没有任何行时列表为空。
   - 部署表单的评估接口带上同样的判断结果，提交之前就显示会被哪一条拒绝。控制台不做任何算术，「还能要多少」「按钮能否点」都随 DTO 下发（`CLAUDE.md`「前端不做业务判断」）。
   - 扩展经 Host 新增的一个读操作（只增不改，ADR 0071 决策 7）读有效上限与用量，范围以发起读的那个请求为界（ADR 0094 决策 9.4）：在处理一个请求时读这个请求调用方的账号与租户，调用方可以收窄到一个账号，不能放宽。规则见 [ADR 0103](0103-metering-facts.md) 决策 4：没有调用请求、也没有跨租户授予的读返回 `HOST_READ_CALLER_REQUIRED`。跨租户读（如后台按租户翻页）要特权授予：插件包持有权限 `read:limits_across_tenants`（能力 `host.limits`，风险 `high`），只有发布者证书的 `grants.reads` 授予时才能持有；编译模块用 `Host.LimitsAcrossTenants`。跨租户读同样分页，从不一次返回整台安装的全量。插件状态页显示每张表有多少行不匹配任何东西。

## 扩展等级

- 现状：L0。没有按租户或账号的上限与范围；整台安装的 `fleet_capacity`、`node_holds` 是 L2，繁忙婉拒是不带数据的 L1。
- 目标：L2，先只对编译模块：它们经 ADR 0084 的进程内推送推这两种表，`pkg/extapi` 里不冻结线上 schema；插件包的 schema 等有插件包需要时再冻结（ADR 0081 的做法）。维度、范围的种类与它们的数法只在核心定义一次（维度名一处定义，数法在一个包里，接缝外不出现维度名），给多少、给谁由推送的表决定。
- 准则（ADR 0084 决策 3）：
  1. 本 ADR 建立接缝：维度与范围种类是封闭清单，第 3 步登记的预算 `count_limit_dimensions_outside_definition`（0）守住接缝外的维度名；
  2. 变化来自外部：每个站点给每个租户、每个账号多少，按它自己的套餐与组织决定，比发版频繁；
  3. 在热路径上（放置、每个网关请求）：所以只开放成表，核心计数并执行，热路径上是一次原子读加 map 查找，不调插件；
  4. 不在 GPU 容器或宿主上执行代码，不授予设备：资源范围只收窄已有的节点、模型、镜像与优先级类；
  5. 不需要真机验证：计数与拒绝在 server 里，契约测试与集成测试覆盖；
  6. 没有安装扩展的 server 行为不变：没有行即不限、不收窄；计数器不重算；网关放行路径只多一次查不到的 map 查找，零分配，由基准测试守住；
  7. 契约成本：现在还没有第二个使用方，所以不冻结线上 schema。表的规范形式与校验留在核心内部，编译模块经进程内推送使用，改动只是核心内部的改动；有插件包要推时再定线上 schema 并冻结，之后只增不改，新增维度升 schema。

## 取舍

- **核心数，而不是扩展数**：扩展要数就得在每次启动、每个请求上被调用，或读整张实例表；核心本来就在这些点上，数一次的成本最低，并且推送方掉线时照常执行。
- **内存里派生，而不是持久化计数器**：持久化的计数是第二份可能与行不一致的事实，并且每次启动、每个请求一次写入；派生的用量重启后重算即对。代价是启动时多一次读，放置要等它完成（决策 2）。
- **事件触发重算，而不是按事件增减**：总线会合并、会丢，增减会累积误差；每秒至多一次重算的成本，与容量选择、调度保持对舰队的合并重读同一量级。
- **网关按进程，而不是共享限流器**：共享限流要每个请求一次跨进程往返或写入，与网关的延迟和单写连接冲突；代价是多进程时最多放行 n 倍，已在决策 2 写明。
- **等待，而不是驱逐**：调低上限时停实例会中断正在服务的请求（ADR 0071 决策 13）；等待的代价是实际用量可以一段时间高于新上限，直到实例自然退出或被所有者缩容。
- **请求数，而不是 token 数**：请求在准入时就能数，token 要到结束；按 token 的预算交给扩展从计量事实转成上限或挂起。
- **核心不提供设置上限的页面**：给多少不是核心的决定（定价不在核心）；只想自己定上限的站点用编译模块或自己的插件包推表，两者推同一种表（ADR 0084 决策 6）。

## 实施状态

部分实施（2026-12-07）：按租户的计数上限，维度 `cards`（可带 `gpu_model`）、`gpu_memory_mib`、`deployments`，只由编译模块推；在意图与启动两处执行，加上读路由与 Host 读。其余未实施。

已实施：

- 第 2 步的用量快照，只数上面三维、只按租户：`internal/server/countlimit` 的计数器（不可变快照、待定用量、判断与记入同一步、读到行之后放下待定），用量一次读出（`planning.CountLimitUsage`：活着的实例与它们的节点，按卡台账的算术；`Store.DeploymentCountsAcrossTenants` 数没在删除的部署）。没有行时不读。
- 第 3 步的表种类，只有按租户的行：描述 `internal/server/pushstate/kind_count_limits.go`（取最小，覆盖只能删除或调高一条，通知码按模块的声明），带类型的行 `pstate_count_limit` 与迁移 300 及其三项测试，契约测试 `internal/testenv/extmodule/contract_count_limits_test.go`（推送即拒绝写入、启动等待而运行中的实例不动、调低到 0 不停任何实例、调高后等待的副本启动、读路由与 Host 读；重启的 server 在接请求之前已数过用量），预算 `count_limit_dimensions_outside_definition`（0），`docs/dev/extensions.md`「计数上限」。两个推送方取最小、server 重启后在任何启动之前照常执行、覆盖只能调高由 `pushstate` 的测试覆盖，不在契约测试里（编译模块与 server 同进程，从不掉线）。
- 第 4 步的意图与启动两处：创建、克隆、扩容（含多机部署的单元）、启动已停止的部署，以及编辑部署（`PUT /deployments/{id}`）时随编辑启动或加副本，超出时回 409 `LIMIT_EXCEEDED`；`deployments` 另在插入的事务里数（`TenantStore.WithDeploymentCap`，并发创建的测试）；`persistGeneration` 在预留外部资源之前经 `controller.LaunchGates` 的计数器判断，超出时以 `count_limit_reached` 等待。没有行的租户在两处只多一次原子读加一次 map 查找（`pushstate` 的 `TestHooksDoNotAllocate` 覆盖 `CountLimits()`）。中英文案已加。
- 第 6 步的读路由 `GET /api/v1/limits`（动作 `limits.read`），只有租户这一层；Host 读 `Host.Limits(ctx)`（以请求的调用方为界，没有时 `HOST_READ_CALLER_REQUIRED`）与 `Host.LimitsAcrossTenants`（按租户翻页，一页至多 500）。

做法上与上文的出入（不改决策）：

1. 表体 `CountLimitsV1` 放在 `pkg/extapi`，但只列在 `ModuleTableKinds`（与 ADR 0101 的 `actions.restrictions` 相同）：编译模块的进程内推送入口 `Host.PushState` 收的就是 `extapi.Table`。插件包不能申请、握手不提供，不进黄金文件，线上 schema 没有冻结，与「扩展等级」第 7 条一致；第 3 步原写「不进 `pkg/extapi`」。
2. 计数器不订阅事件：它每秒看一次实例与部署两个总线主题的代数，变了才重读，至多每秒一次；这与「事件触发、合并、至多每秒一次」等价，被总线合并掉的事件也不会漏。只改进度的事件（`bus.ReasonProgress`）不推进代数，不引起重读；其余实例与部署事件都推进，所以实例频繁变动时每个成员至多每秒读一次活着的实例与它们的节点，这一读与容量选择的合并重读同一量级，规模对比列在下面未实施的一项里。每个成员各自计数（各成员的 API 都要判断写入），只读库。总线是进程内的，控制面集群里别的成员的写入不推进本成员的代数，所以快照满一分钟（`countlimit.DefaultMaxAge`）也重读一次。准入的判断（意图处与启动处）用的是 leader 的计数：持有写连接、运行调度的那个成员。业务请求（`GET /api/v1/limits` 在内）都由 follower 转给 leader，所以也由 leader 的计数回答；follower 自己的计数只回答在它上面运行的模块不经请求的 Host 读（`Host.LimitsAcrossTenants`），可能落后至多一分钟。
3. 启动时的第一次读在扩展启动那一步的末尾同步完成，早于 server 接请求与控制器放置；读失败只记日志，此后有卡数、卡型或显存上限的租户的启动等到某次读成功为止（只限部署数的租户不等：启动不数部署），写入在第一次读之前不因上限被拒（插入事务里对部署数的计数照常生效）。
4. 正在删除的部署不计入 `deployments`：它的删除已经下达，不再占额度。
5. 意图处 `cards` 与 `gpu_memory_mib` 按本次至少要的数查：每个新副本最少的卡数乘以新副本数，有显存上限时每卡按上限计。副本用哪些卡由启动从部署的候选池里定，所以卡型与整卡显存只在操作员把卡钉在部署节点上时计入；跨节点的副本（多机、PD）只计卡数与显存上限。准数在启动时。已停止的部署改副本数不查，启动时按副本数查。编辑部署时，随编辑启动按编辑后的副本数查，运行中的部署加副本按加的数查，都按编辑后的配置与节点要求；只原地替换副本的编辑不在意图处查，替换的副本在启动处按上限等待。
6. Host 读返回 API 的 DTO（`dto.CountLimit`、`dto.TenantCountLimits`）；码 `HOST_READ_CALLER_REQUIRED`（ADR 0103 决策 4）在这里先加上。
7. 用量不计正在排空、等待移除或移除中的实例（`draining`、`pending-removal`、`removing`）：它们不再承接新工作、正在离开；计入它们会让失联节点上转为移除中的副本挡住补它的副本，节点不回来就一直挡着。代价是正在排空的实例在停下之前仍占着卡（排空至多 5 分钟），这段时间里租户实际占的可以比上限多出这些实例；等待移除与移除中的实例也一样，直到它们停下。用量另读只有计数要用的列（`LiveInstanceCharges`），没记下占用的显存切片的启动配置一次批量读出（`LaunchConfigsAcrossTenants`）。
8. 换下实例不算增长：排空节点先起后停时，新副本（单机副本，或多机、PD 的整个单元）点名它接替的、还在计数的实例（排空节点上最早的那个副本，或被移走的单元的 leader 与 follower），启动处只按它比这些实例多占的部分判断（`countlimit.Ask.Less`、`planning.ReplacedAsk`）。池放置的单元可以互换，新副本落在哪个空位都一样，所以抵扣绑在被接替的那个副本上：抵扣过的替换写下时（`persistGeneration`），它的实例行记下它接替的实例（`instances.replaces_instance`，迁移 301）。这是行里的事实，换任期、重启之后照样读得到：有点名这个副本的替换在起动或运行时，不再为它抵扣；多机、PD 单元同样按 leader 判断，新任期重新选定移动时，旧替换还在就不再抵扣，新替换按全量判断，等旧替换离开放置、不再计入之后才抵扣。替换运行之后部署若仍缺副本（副本数在此期间被调高，或别的副本没了），只有计数上限挡住补缺时（按全量判断一个副本会被拒绝）才先放下这个副本，新加的副本按全量、按排空腾出的额度判断；上限挡不住时先补缺，旧副本留到补上之后再放下，与没有上限的租户一样。抵扣只在每个单元都有副本、每个副本要么在服务要么在排空节点上时给出，只给这一个替换，不给它起来期间或之后加的副本、重启的副本。另有一道，按每个上限分别判断：租户在这次启动之前已超出的上限（`used+pending > limit`）按全量判断这次启动，没超出的上限照常抵扣。因此上限调低到当前用量以下时，排空的替换在那个上限上按全量判断而等待，节点排不空，旧副本照常运行，从不被停。一个不在排空节点上、卡在拉镜像或起动中的副本也让抵扣暂缓（不满足「每个副本要么在服务要么在排空节点上」），排空等它运行或失败之后再继续。用满上限的租户照样能排空节点；新副本起来、旧副本排空之前，两者都计入，`over_by` 短暂大于 0，其间别的启动等待。滚动重启与失联节点上的换下不需要这一条：旧实例先转为排空或移除中，已不计入。只按副本数增加的启动不享受它，在上限处照常等待。
9. PD 部署的 `PUT /deployments/{id}/pd` 与自动化（定时计划）改副本数只在启动处判断，不在意图处：PD 的副本按角色各自放置，意图处的最少估算要按角色重做，留到 PD 也要在意图处拒绝时再做；定时计划改副本数时没有请求可以回 409，判断只能在启动处，超出时以 `count_limit_reached` 等待，与其他超出的启动相同。

未实施：

- 按账号的行（`user_id`）与 `level` 为 `account` 的判断；读路由里按账号分页的部分。
- 维度 `replicas`、`api_keys`、`active_batches`、`concurrent_requests`、`requests_per_minute`，网关这一处执行点与 `REQUEST_LIMIT_EXCEEDED`。
- 第 5 步资源范围 `resource_scope` 的全部，包括决策 4 的 2026-12-11 与 2026-12-12 补充：按账号的 `nodes` 行，以及选节点路由按有效范围过滤或标记节点（选节点路由本身也还没有落地）。
- 部署表单评估接口带上判断结果；插件状态页显示不匹配任何东西的行数。
- 插件包推送这两种表、线上 schema 的冻结与权限 `read:limits_across_tenants`。
- 第 2、4 步的 `GPUWORKS_FLEET_NODES=200` churn 对比与网关负载对比（第 2 步随机增删、丢掉一部分事件之后快照与从头计算相同，由 `countlimit` 的 `TestAReadIsTheTruthWhateverEventsWereLost` 覆盖）。

原定顺序：

1. 前置：ADR 0084 实施步骤 1、2（表种类注册表、编译模块的进程内推送入口）；ADR 0099 给部署、实例、API key 与批处理定下租户，给部署存下 `owner_account_id`，`store.APIKeyIdentity` 带上 `TenantID`。
2. 用量快照：按归属方的汇总、合并重算、待定用量与发布。测试：随机增删实例与部署、丢掉一部分事件之后，快照与从头计算相同；没有行时不重算；改动后按 `GPUWORKS_FLEET_NODES=200` 跑 churn 用例，对比 server CPU-seconds。
3. 计数上限的表种类：注册表里的描述（核心内部的规范形式与校验，不进 `pkg/extapi`），`pstate` 的带类型行与迁移测试（结果 schema、重开幂等、中途失败回滚）；`internal/testenv/extmodule` 的契约测试：两个推送方取最小、账号行与租户行同时生效、推送方掉线照常执行、覆盖只能调高一条，都经编译模块的进程内推送；登记预算 `count_limit_dimensions_outside_definition`（0）；更新 `docs/dev/extensions.md`。插件包的线上 schema（`pkg/extapi`、黄金文件、`docs/reference/plugin-protocol.md`）等有插件包需要时另做。
4. 计数上限的三处执行点。测试：`pushstate/hotpath_test.go` 的方式用 `testing.AllocsPerRun` 证明网关放行零分配（新钩子若是 `Evaluator` 的方法，进 `hookCases`，`TestEveryEvaluatorIsMeasured` 保证每个都被测到）；API 测试用字面量线上 JSON，覆盖管理员、成员与匿名，成功、超出、404、405；调低上限后运行中的实例不变、补实例等待；缩减写入从不被上限拒绝；两个并发创建不会一起越过对象维度。规模：改动网关路径之后，按 `CLAUDE.md` 的规模规则跑 `TestFleetGatewayLoadAcrossProcesses`（`test/l2/fleet_gateway_load_process_test.go`），对比没有与有 `count_limits` 行（每个请求的账号与租户都有网关维度的行）时 server 的 CPU 时间与请求的 p99 延迟；控制器放置路径的改动按 `GPUWORKS_FLEET_NODES=200` 跑 churn 用例。`LIMIT_EXCEEDED`、`REQUEST_LIMIT_EXCEEDED` 与原因 `count_limit_reached` 的中英文案；`docs/reference/openai-gateway.md` 的错误表与 `docs/reference/api.md`。
5. 资源范围的表种类：描述与校验（同第 3 步，不进 `pkg/extapi`）、节点集合的编译（`NodeFleetTopic` 增加节点标签变化的种类，只增不改）、候选过滤、写入前的校验、选节点路由的过滤或标记与网关的优先级类检查。测试：每个候选的范围查找零分配；收窄后运行中的实例不变、范围外节点上不补；网络与存储键被拒绝；受限的账号在选节点的答复里选不到范围外的节点，编辑别人的部署时按属主的范围。`SCOPE_NOT_ALLOWED` 与原因 `outside_resource_scope` 的文案。
6. DTO、读路由与 Host 读操作：`internal/server/api/router_inventory_test.go` 的路由清单黄金文件、`docs/reference/api.md`、部署表单评估接口带上判断结果，控制台只展示 DTO。
