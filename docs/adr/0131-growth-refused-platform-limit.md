# ADR 0131：整台服务端可以只禁止增长：`PlatformLimit.Growth` 与增长写入的封闭清单

日期：2026-12-07 · 状态：已接受，已实施（GWKS-732）；2026-12-11 修订：从未接入过的节点，首次连接是增长，在握手里被拒；补充[扩展点](../dev/extensions.md#整台-server-的可用性)里整台服务端可用性的路由分类，与 [ADR 0091](0091-reducing-writes-under-a-platform-limit.md) 一起读

## 背景

一个模块可以用 `Host.LimitPlatform` 给整台服务端定可用性，可选完整、只读或锁定（`api.PlatformLimit.Access`，取值来自 `featuregate.Access`）。受限时，核心按路由的模式分类：

- 读照常；
- 恢复面在任何限制下放行；
- 只缩减占用的写入在任何限制下放行；
- 维护写入（设置、API key、唤醒）只在只读时放行（ADR 0091 及其修订）；
- 其余写入都按改动拒绝。

设限的可用性权威在本仓库之外。它需要一档更窄的限制：超出授权额度时，整台服务端只禁止**增长**，其余照常。被拒的增长包括：新增计算节点（含纯 CPU 节点）、新建部署、扩容，以及需要重新分配 GPU 的启动、重启和唤醒。照常的操作包括新建用户、注册模型、编辑配置、停止、删除、缩容、在原卡上唤醒，以及数据面。只读做不到这一点：它把新建用户、注册模型、编辑配置一并拒绝了。

增长不只来自管理接口：

- 定时计划的「副本数」动作到点时由 `automation` 直接调 `ScaleReplicas`，不经过任何路由；
- 控制器会自己放置新实例：等卡的副本、节点失联后换到别处的副本、节点替换。

后者由设限的一方用调度保持者挡住。它在受限时保持全部带卡节点，只放行原卡上的原地恢复（[扩展点](../dev/extensions.md#保持者的重新应用与节点集合)）。核心要挡的是请求，以及不经请求的定时扩容。

## 决策

1. **增长限制是 `PlatformLimit` 上的一个字段，不是一档新的可用性。**
   - `api.PlatformLimit` 新增 `Growth *messages.ProductError`。非 nil 表示整台服务端拒绝增长写入，拒绝时回 403 和这个错误（带它的码与参数）。
   - 它只在 `Access` 为 `featuregate.Full` 时起作用。只读和锁定本来就按改动拒绝全部增长写入，所以 `Growth` 在那两档下不改变任何答复。
   - `featuregate.Access` 不加值。这个枚举由所有功能共用，功能门按它的顺序判断（例如超出 `Full` 的值按隐藏处理），插件包的清单里也有同名字段。加一档会改到每个功能。
   - 守卫的快速路径变为 `Access == Full && Growth == nil` 时直接放行，没有设限模块或不受限时的开销与今天相同。
2. **增长写入是一张封闭清单，逐条点名。** 清单在 `internal/server/api/platform_limit_growth.go`（`platformGrowthWrites`），不按方法或路由名推断。每条带判断方式：

   | 路由 | 判断 | 为什么是增长 |
   |---|---|---|
   | `POST /api/v1/deployments` | 无条件 | 新建的部署总是 active，要放置全部副本 |
   | `POST /api/v1/deployments/{id}/clone` | 无条件 | 克隆出的部署以 active 新建 |
   | `POST /api/v1/deployments/{id}/start` | 无条件 | 停止时已删除全部实例，启动要全部重新放置 |
   | `POST /api/v1/deployments/{id}/restart` | 无条件 | 滚动和全部重启都会撤下实例，再走正常调度，不保证回到原卡 |
   | `POST /api/v1/instances/{uuid}/restart` | 无条件 | 同上 |
   | `POST /api/v1/deployments/{id}/units/retry` | 无条件 | 失败的尝试被移除，单元按新调度放置 |
   | `POST /api/v1/nodes/{uuid}/evict` | 无条件 | 副本在别的节点上重建 |
   | `PUT /api/v1/deployments/{id}/replicas` | 处理函数判断 | 扩容、`place_on`、多机 `units` 都要放置新副本，只有缩减放行（决策 3） |
   | `PUT /api/v1/deployments/{id}` | 处理函数判断 | 编辑可能带 `start`、按 `apply` 滚动重放置、调大副本数或每副本的卡数、换节点（决策 3） |
   | `PUT /api/v1/deployments/{id}/pd` | 处理函数判断 | 某个角色的 `units` 变多就是扩容 |
   | `PUT /api/v1/nodes/{uuid}/scheduling`、`PUT /api/v1/nodes/{uuid}/gpus/scheduling` | 守卫按请求体，只放行缩减（同 ADR 0091 的判断函数） | 恢复调度会让新工作多出可用的节点或卡 |
   | `POST /api/v1/nodes`、`POST /api/v1/nodes/install` | 无条件 | 插入节点行 |
   | `POST /api/v1/kube/clusters`、`POST /api/v1/kube/clusters/{uuid}/apply`、`POST /api/v1/slurm/clusters` | 无条件 | 只为接入节点而存在 |
   | `POST /api/v1/slurm/clusters/{uuid}/apply` | 守卫按请求体：只有 `dry_run: true` 放行 | 正式执行会接入新加的计算节点 |
   | `POST /api/v1/providers/{id}/install`、`POST /api/v1/providers/{id}/instances` | 无条件 | 给云主机装 agent、租机，都是为了接入 |
   | `POST /api/v1/providers/{id}/instances/{externalID}/resize` | 无条件 | 可能让节点上报更多卡；按卡数判断要读云端，这里不做 |
   | `GET /install.sh`、`GET /kube/manifest.yaml`、`GET /slurm/setup.sh`、`GET /api/v1/kube/clusters/{uuid}/manifest`、`GET /api/v1/slurm/clusters/{uuid}/setup`、`GET /api/v1/slurm/clusters/{uuid}/script` | 无条件 | 发放接入材料 |

   以下不是增长，照常放行。点名是为了让「它不是增长」成为一个明确的决定：

   - 唤醒（部署或副本，含 `yield`、`partial`、`wait`）、`wake-on-request`、撤回等卡的唤醒。休眠的副本仍在册，它的卡一直算它的，唤醒只在原卡放得下时才放行（ADR 0091 修订决策 2）。
   - 休眠，以及 ADR 0091 的缩减写入（停止、删除、缩容、删除节点、停止调度）。
   - 部署的 routing、health-check、tokenize、yield-policy、requirements、dgpu（同一张卡上改上限）、placement-mode、node-replacement，以及定时计划的增删改。这些只写配置，之后的放置由调度保持者把关；定时扩容见决策 4。
   - 其余写入，例如用户、模型、镜像、存储、网络、设置、API key、平台令牌、评测、批处理、agent 升级、插件包、服务端升级。
   - `PATCH /api/v1/nodes/{uuid}/accelerator` 与 `POST /api/v1/providers/{id}/instances/{externalID}/power`。前者可能改变节点上报的卡数，后者开回一台已知节点。新上报的卡算不算占用，由设限的一方在计数时决定，核心不判断。

3. **由处理函数判断的三条，在写入时与存储比较。**
   - **守卫放行**：增长受限时，守卫放行这三条路由（`replicas`、编辑、`pd`），把 `Growth` 的拒绝放进请求的 context。处理函数读出部署后与存储比较，比较不通过就回同一个 403 与限制的码。这与 ADR 0091 决策 3 相同，写入照旧是比较并设置。
   - **`replicas`**：只有缩减才放行（判断同 ADR 0091 决策 3），所以扩容、副本数不变、带 `place_on`、多机 `units` 都被拒绝。
   - **编辑**：以下任一成立即为增长，被拒绝：
     - 生效的 `apply`（显式值，或缺省时的默认值）会重新放置副本；
     - `start` 为 true；
     - 副本数大于存储的值；
     - 每副本的卡数大于存储的值（多机部署按节点数 × 每节点卡数计）；
     - 换了节点。

     其余编辑只改配置，照常写入。`wake` 只在原卡上唤醒，不算增长。
   - **`pd`**：任何角色的单元数大于存储的值，或单元的卡数大于存储的值，就被拒绝。
   - **契约**：没有 `Growth` 时，处理函数不做这些比较，行为与以前逐字节相同。只读和锁定下，这三条按 ADR 0091 处理：编辑和 `pd` 是改动，`replicas` 按缩减判断。
4. **不经请求的定时扩容由 `automation` 检查同一个限制。**
   - 定时计划的动作到点时，`automation` 先读 `PlatformLimiter`，按对应路由在同一限制下的答复决定是否执行：
     - 「副本数」动作的目标大于现值时：只要整台服务端受限（`Access` 不是完整，或 `Growth` 非 nil）就跳过；
     - 「唤醒」动作：锁定时跳过（ADR 0091 修订：锁定时唤醒按改动拒绝），只读与增长受限时照常（原卡唤醒不是增长）；
     - 跳过时在部署事件里记下限制的码，下一次到点再判断。
   - 缩容与休眠动作照常执行。
   - 这也补上了今天只读与锁定的同一个缺口：限制挡住了请求，挡不住定时扩容与锁定时的定时唤醒。
   - 控制器自己的放置（等卡的副本、失联换节点、节点替换、放宽 requirements 后补位）不在核心的范围内，由设限一方的调度保持者挡住，这条写进[扩展点](../dev/extensions.md#整台-server-的可用性)。
5. **扩展的路由与数据面照常。**
   - `/api/v1/x/` 下扩展自己的路由在增长受限时放行，扩展自己的写入由扩展决定；插件包与扩展的写入放行已确认（产品负责人 2026-12-07）。
   - 数据面（`/v1/*`、`/api/v1/playground/v1/*`）照常。
   - 恢复面本来就在任何限制下放行，包括已接入集群的 `kube/enroll`、`slurm/enroll`。新节点是一次节点插入，由设限模块的插入守卫拒绝（与只读时相同）。限制之前已经插入、从未接入过的节点，首次连接由 hub 拒绝（2026-12-11 修订）。
6. **每条写入路由都有一个增长判定，新路由不判定就不能合入。**
   - 增长受限时是「默认放行」：不在清单上的写入照常。所以只靠清单，新加的增长路由会直接漏过。
   - 为此，`platform_limit_growth_routes_test.go` 钉住全部写入路由的增长判定。范围是 `/api/v1` 内外所有非 GET、HEAD、OPTIONS 的路由，以及决策 2 点名的那几条 GET。每条标 `growth`、`judged` 或 `served`。
   - 新路由不在钉住的清单里，测试就失败。作者要先决定它是不是增长，再加进清单；是增长的，同时加进 `platformGrowthWrites`。
   - 这与只读的 `platform_limit_routes_test.go` 是同一个机制，只是方向相反。
7. **控制台清单表示这一档。**
   - 增长受限时，`GET /api/v1/console/manifest` 的 `platform` 为 `access: "growth_refused"`，`message` 来自 `Growth`，`link`、`action` 照旧。
   - 开源控制台的页面上方提示照常显示这条说明和链接；各功能不进入只读，按钮照常可点，被拒时显示服务端的码。
   - 前端不判断哪个按钮是增长（前端不做业务判断）。
8. **测试。**
   - **核心一侧**：
     - `platform_limit_growth_test.go`：钉住清单逐条，覆盖各判断（`dry_run`、调度的请求体、三条由处理函数判断的路由与存储的比较）；`Growth` 只在完整时起作用；只读和锁定下答复不变。
     - 线上请求下：增长写入回 403 与 `Growth` 的码；非增长写入到达处理函数；未登录回 401。
     - 决策 6 的全量钉住清单。
     - 控制台清单的 `growth_refused`。
     - `automation` 受限时跳过定时扩容、照常缩容并记事件。
   - **契约测试**：`internal/testenv/extmodule/contract_growth_test.go` 的 `TestGrowthWritesAreRefusedWhileGrowthIsRefused` 经真实 server 运行。
     - 增长写入被拒且存储不变：新建、克隆、启动、重启部署，扩容与副本数不变的 `replicas`，编辑调大副本数，添加节点，恢复调度，接入材料。副本的重启由核心的 `TestGrowthWritesOnTheWire` 覆盖。
     - 非增长写入写进了存储：注册模型、改路由策略、改设置、建 API key、停止、删除、缩容、停止调度、原卡唤醒、`apply: none` 的编辑。开源核心没有新建用户的路由；用户的写入经扩展路由，按决策 5 放行，在决策 6 的钉住清单里以扩展路由那一行为代表。
     - `/v1` 照常。
     - 设限的扩展依赖这个测试钉住的行为。

## 扩展等级

- 现状：整台服务端的可用性是核心的一张路由分类表，只有只读和锁定两档。
- 目标：不变，仍是 L1 单一接缝。增长写入是同一处的一张表，设限的扩展只决定什么时候禁止增长、用哪个码，不决定哪些路由算增长。
- 准则（[ADR 0084](0084-extension-levels-and-table-kind-registry.md) 决策 3）：
  1. 已经是 L1：分类只在 `classifyPlatformRoute`、`platformGuard` 和三个处理函数里。
  2. 不需要开放：路由的效果是核心的事实，不随站点或发布者变化，所以停在 L1。
  3. 判断在逐请求路径上：只在 `Growth` 非 nil 时，对每个请求多一次 map 查找；按请求体判断的两条读一次有界的请求体；由处理函数判断的三条在处理函数里多一次比较。
  4. 不适用。
  5. 不适用。
  6. 没有设限模块的 server 行为不变；`automation` 的检查对只读和锁定同样有用。
  7. 契约成本：一张核心表、一张钉住的全量清单、一个契约测试，线上多一个 `access` 取值。

## 取舍

- **字段 vs 新的可用性档。** 新档要改 `featuregate.Access` 的顺序语义、每个功能门和插件包清单里的 `access`。字段只影响整台服务端的守卫和控制台清单。代价是「受限」由两个字段共同表示，读的地方要两个都看。为此 `consolePlatform` 和 `automation` 各自只有一处判断。
- **默认放行加全量钉住 vs 默认拒绝。** 默认拒绝等于只读，正是设限一方不要的。默认放行的风险是新的增长路由漏过，由决策 6 的钉住清单在合入前拦住。代价是每条新的写入路由都要判定一次。
- **重启算增长（已确认，产品负责人 2026-12-07）。** 重启会撤下实例、重新调度，被保持的节点上起不来，等于断服。副本重启和滚动重启默认先起替代实例、再排空旧的，过程中还会临时多占卡。拒绝它，比让管理员在受限时把在跑的服务重启没了要好。原地的自动重启和恢复不经过这条路由，照常。
- **云主机 `resize` 一律拒绝 vs 按卡数判断（一律拒绝已确认，产品负责人 2026-12-07）。** 判断要向云端读型号对应的卡数，守卫不做 I/O。代价是受限时连缩小规格也不行，可以先停机再处理。
- **控制器自己的放置不在核心判断。** 核心按请求分类；控制器的放置由调度保持者把关，这已经是设限一方的接缝。在控制器里再判一次，就会在两处维护同一条规则。
- **这是一项放宽，以及何时收回。** 相对只读，增长受限多放行了几乎全部非增长写入。收回条件：任何一条被判为 `served` 的路由被发现会在受限时增加平台正在使用的卡或节点，就把它改成 `growth` 或 `judged`，并用测试钉住。

## 后果

- 设限的一方可以让整台服务端只禁止增长，运维在受限时仍能管理用户、模型和配置。
- 增长受限时，部署的重启被拒绝。在跑的服务要停止或删除仍然可以；要换配置，就用 `apply: none` 保存，等限制解除后再应用。
- 增长受限时，已接入的 Kubernetes 集群不能重新 apply（例如改节点池后下发），要等限制解除。
- 新增写入路由多一步：在钉住清单里给出增长判定。
- 控制台多认一个 `access` 取值。今天的控制台把不认识的取值按锁定处理（`knownPlatform`，失败即收紧），所以这个取值要与控制台的改动在同一次发布里上线。控制台随 server 内嵌，不会出现新 server 配旧控制台的组合。
- 定时扩容在只读和锁定下也不再执行，这修正了一个已有的缺口。

## 实施状态

已实施：`PlatformLimit.Growth` 与 `Refusal`，`platformGrowthWrites` 及其判断方式，守卫的增长分支，编辑与 PD 在处理函数里与存储的比较（`planning.EditGrows`、`planning.PDUpdateGrows`），`automation` 的跳过与 `SCHEDULE_ACTION_SKIPPED` 事件，控制台清单的 `growth_refused` 与提示，全量钉住清单 `platform_limit_growth_routes_test.go`，核心测试与契约测试 `TestGrowthWritesAreRefusedWhileGrowthIsRefused`，以及[扩展点](../dev/extensions.md#整台-server-的可用性)、[API 参考](../reference/api.md)与 `CONTEXT.md` 的说明。第一个使用方是企业版的授权模块：超额时禁止增长。

## 修订（2026-12-11）：从未接入过的节点，首次连接是增长

### 背景

决策 5 把 agent 的连接路由 `GET /api/v1/agent/connect` 留在恢复面里，新节点交给设限模块的插入守卫在插入时拒绝。这漏了一种节点：限制收紧之前已经登记、拿到令牌，但 agent 从未连上。它的行早已插入，插入守卫拦不到；握手对首次连接和重连走同一条按令牌认证、登记会话的路径。结果是增长受限时，`POST /api/v1/nodes` 和 `GET /install.sh` 都被拒，这样的节点却照样首次上线，带卡节点和纯 CPU 节点都是；server_dial 节点由服务端拨过去也一样。

问题出在定义上：限制只按路由判断增长，而「接入一个节点」不止发生在插入行的那一刻，节点第一次连上才真正进入集群。

### 决策

1. **节点首次接入是增长。**
   - 一个节点**接入过**，指服务端曾接受过它的 agent 的会话：节点行有最近在线时间（`last_seen_at`），状态已离开 `connecting`（`store.Node.HasJoined`）。只登记、拿了令牌、从未连上的节点两者都没有。
   - 这是从已有事实推导的，不新增持久化事实。恢复（`recovery`）判断「从未连接」用的是同一条。
2. **在握手里拒绝，不在路由上拒绝。**
   - 路由守卫看不出是哪个节点在连（令牌在握手的 hello 里），server_dial 的连接也根本不经过路由，所以接入路由仍在恢复面清单上。
   - hub 认证令牌之后、登记会话之前，只对从未接入过的节点问一次限制（`hub.SetJoinRefusal`；模块设限时，app 把 `PlatformLimit.Refusal()` 接给它）。有拒绝就回 `reject`：`reason` 为 `growth_refused`，新增的可选字段 `code` 为限制的码，与同一限制下 `POST /api/v1/nodes` 返回的码相同；然后断开。smoke 握手同样被拒。
   - 节点记下这次拒绝：`last_reject_reason` 为 `growth_refused`，节点详情和连接诊断里能看到，下一次被接受的会话把它清掉。节点状态仍是 `connecting`。
   - 接入过的节点照常重连，不问限制。
3. **只读和锁定同样拒绝首次接入。** 这不是新规则，而是从这两档已有的行为推出的：只读和锁定本来就拒绝新节点，添加节点（`POST /api/v1/nodes`）和接入材料（`GET /install.sh` 等）都按改动拒绝。从未接入过的节点首次连接是同一个缺口，所以同样拒绝。`Refusal()` 在完整可用时是 `Growth`，只读和锁定时是各自的拒绝，码用那一档的（`PLATFORM_READ_ONLY`、`PLATFORM_LOCKED`，或来源给的说明）。接入过的节点在两档下都照常重连。
4. **agent 等待，不紧密重试。**
   - agent 把 `growth_refused` 当作握手拒绝：和其他拒绝一样等 5 分钟再连，不重新登记。
   - 日志写出原因、码，以及主机上不需要改动、限制解除后会自动接入。
   - 旧版 agent 不认识这个原因，同样等 5 分钟，所以不需要兼容代码。
   - server_dial 节点按服务端的重拨退避重试：10 秒、30 秒、90 秒、270 秒，之后每 5 分钟一次；每个 leader 任期开始时从头算起。
5. **开销。**
   - 判断用的是认证时已经读出的节点行，加一次限制快照的原子读；接入过的节点不问限制。
   - 被拒的节点每次尝试写一次 `last_reject_reason`。agent 拨号的节点按 agent 的等待，约每 5 分钟一次；server_dial 节点按上面的重拨退避，最初约 7 分钟里 4–5 次，之后每 5 分钟一次，每个 leader 任期开始时重新计。

### 竞态

- 首次连接与限制收紧同时发生时，以握手问限制的那一刻为准：那时没有拒绝，节点就接入了，之后它是接入过的节点。这与请求在限制生效前到达就照常处理一致；新上报的卡算不算占用，仍由设限的一方计数（决策 2 末条）。
- 首次连接问过限制之后、会话被接受之前失败，节点仍然没有接入，下次连接时再问。
- 限制收紧之前已经开始的 SSH 安装或云主机接入任务要等节点上线，限制期间等不到，按各自的超时失败；限制解除后 agent 会自己接入，但那条安装或接入记录可能仍停在失败。

### 后果

- 增长受限时，限制之前登记、从未连上的节点（含纯 CPU 节点和 server_dial 节点）停在「连接中」，详情里显示被拒的原因。
- 限制解除后不用到主机上操作：agent 在下一次重试时接入（至多约 5 分钟），server_dial 节点在下一次重拨时接入。
- 协议的 `reject` 多一个原因 `growth_refused` 和一个可选字段 `code`。

### 测试

- 契约测试 `internal/testenv/extmodule/contract_first_join_test.go` 的 `TestAFirstConnectionIsRefusedWhileGrowthIsRefused` 经真实 server 和真实 agent 运行：
  - 带卡节点、纯 CPU 节点和 server_dial 节点的首次连接被拒，三者仍是从未接入，接口读到的 `last_reject_reason` 是 `growth_refused`；
  - 接入过的节点重启 agent 后照常重连；
  - 限制解除后三者都接入，拒绝原因被清除。
- 契约测试 `TestAFirstConnectionIsRefusedWhileReadOnlyOrLocked`（同一文件）：只读和锁定下，从未接入过的节点首次连接被拒，`code` 分别是 `PLATFORM_READ_ONLY` 和 `PLATFORM_LOCKED`；接入过的节点在两档下都照常重连。
- hub 的 `TestAFirstJoinIsRefusedWhileTheServerRefusesGrowth`：线上的 `reject` 带限制的码，smoke 同样被拒，没有登记会话；服务端日志 `agent session failed` 带节点 uuid 和令牌前缀。
- agent 的 `TestAgentWaitsAfterAGrowthRefusalAndJoinsOnceItLifts` 和 `TestAGrowthRefusalLogsItsCodeAndThatTheAgentWaits`：被拒后等 5 分钟，日志带原因和码；`TestReenrollAfterRejectGivesAFreshTokenOnlyForAnUnknownOne`：这个原因不触发重新登记；`TestEveryRejectReasonIsReportedByName`：连接报告按名字记下这个原因。
