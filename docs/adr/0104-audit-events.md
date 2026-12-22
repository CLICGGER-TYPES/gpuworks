# ADR 0104: 审计事件在核心写入的同一事务里追加并连成哈希链：谁、在哪个租户、对什么、做了什么、结果

日期：2026-12-02 · 状态：提议中；2026-12-20 修订（改为由编译模块按需启用的 T1 核心审计底座，见文末修订章节），2026-12-22 按评审订正并写入产品负责人同日的决定（直接改在各条原文里，唯一待定的问题见修订第 7 条）（依赖 [ADR 0094](0094-tenant-as-ownership-scope.md) 的租户句柄与租户数据规则、[ADR 0101](0101-action-authorization.md) 的动作名；补充 [ADR 0071](0071-installable-extensions.md) 决策 10、11、12 里「审计」的落处，落实 ADR 0071 决策 19 的哈希链，并修订其中保留期的分工（决策 6、9）；与 [ADR 0103](0103-metering-facts.md) 的计量事实分工；扩展等级的说法见 [ADR 0084](0084-extension-levels-and-table-kind-registry.md)）

## 背景

核心没有审计表。今天能回答「谁做了什么」的只有三样东西：

- 进程日志里带 `"audit", true` 的行：插件管理（`pluginbridge/admin.go`、`upgrade.go`、`upgrade_boot.go`）、限制覆盖（`pluginbridge/overrides.go`）、离线维护（`pluginbridge/maintenance.go`）、extclock 纠正（`app/plugin_hostapi.go`）、插件路由的写入（`api/dynamic_extension_proxy.go` 的 `audit`），以及节点镜像归档的读写（`api/images_preview_path.go` 的 `auditNodeArchive`）；账号改动另有日志行（`api/users.go` 的 `logAccountChange`，连接器经 `host.accounts` 的改动在 `accounts/accounts.go` 的 `changed`）。它们不在库里，没有租户，不能按人或对象查，也不与写入在同一个事务：写入提交了而日志行丢了，或者日志行写了而事务回滚了，都看不出来。
- `TerminalSession`（`store/entities_terminal.go`）：web 终端会话的元数据（谁、哪个节点、起止时间、字节数），不记内容。它只覆盖终端，没有保留期修剪，`TerminalSessions` 只读最新的 100 条。
- `adminName`（`api/plugins.go`）从请求里取出用户名，传给插件管理当作 `by`；别的写入路径不记操作者。

ADR 0071 已经承诺了审计：限制覆盖「持久化、审计」（决策 10），插件管理接口「全部审计」（决策 11），扩展路由由核心先做「审计」再转发（决策 12）。但没有说记在哪里、记什么、能否丢。它还定下了防篡改的分工（决策 19）：「核心在写入时做哈希链（每行约 1 µs）；保留期、签名与外送 SIEM 由插件负责」。所以记录本身要能发现改动：不重算后面各行就改动或删除中间的一行，校验能发现；链头另存在库外时，那个链头之前连整段重算过的改动也能发现。不带密钥的链发现不了什么，决策 9 逐条列出。ADR 0094 引入租户之后，一个租户的管理员要能看到自己租户里谁做了什么，平台管理员要能跨租户看；这只能由核心提供，因为写入发生在核心的 Store 方法里，扩展看不到。

决定形状的代码事实：

- SQLite 只有一个写连接（`store/database_open.go` 的 `SetMaxOpenConns(1)`），dqlite 集群里同样只有主节点写。写入收敛在 `store` 的显式方法里，生产代码里约 195 处 `Transaction(`（含 `membershipWriteTransaction` 这类包装），分布在 105 个文件；事件在提交之后发布。
- 总线（`bus/bus.go`）不带操作者，事件只有主题、键与原因，订阅方缓冲满时按（主题、键）合并，会丢中间值。它是「去重读一次」的提示，不能当记录。
- 操作者只在 api 层知道：`managementAuth`（`api/auth.go`）解析出 `identity{claims, token}` 放进请求上下文；`claims` 有 `UserID`、`Username`、`Role`，`token` 非空表示平台令牌。Store 方法不接收上下文里的身份，多数也不接收 `context.Context`。
- 来源地址与凭证今天只进日志。`auth.ProxyTrust.ClientAddr`（`auth/proxytrust.go`）先看 socket 对端是否可信（`ProxyTrust.Peer`：`TrustedProxies` 里列出的代理，或 ADR 0049 的同机公网入口），可信时从 `X-Forwarded-For` 最近的一跳往回走，只穿过列出的代理（`ProxyTrust.Listed`）；登录限流、公开路由与扩展代理的限速（经 `api/auth_throttle.go` 的 `loginClientIP`）与访问日志共用它。`hub/hub.go` 的 `agentRemote` 对 agent 连接按相近的规则另写了一份（保留端口，跳过解析不了的一跳，节点的 `last_remote_addr` 来自它）。访问日志（`app/accesslog.go`）在管理写入与登录的 `http request` 行上记 `client_addr`、与之不同时的 `peer_addr`（`auth.PeerAddr`），以及 `credential`：会话为 `auth.SessionRef`（`s:` 加从会话令牌哈希派生的 12 个十六进制字符，既不是令牌也不是哈希），平台令牌为它的前缀；处理函数经 `noteCredential` 把引用交给日志（[监控与日志](../how-to/monitor-and-logs.md)）。这些只在进程日志里：不在库里，没有租户，不能按人或对象查，随日志轮转消失。`TerminalSession.ClientIP`（`api/terminal.go` 的 `clientIP`）有意只记 socket 对端、不看转发头（它的注释：转发头由客户端控制，审计记录应记 server 实际看到的地址）。所以审计事件要自己带着来源与凭证，并用同一个解析函数与同一种引用，事件与同一请求的日志行才对得上。
- 管理写入的入口：`api/router_inventory_test.go` 的 `fullRouteInventory` 里有 245 条非 GET 路由；另有 `/v1/files` 与 `/v1/batches` 的四条写入（`batch/v1.go` 的 `V1Routes`），用推理 API key 认证。

事后补审计，失败的方式与事后补租户一样：每个写入路径各自补一行，漏掉的写入就是没有记录的写入，而且没人会发现漏了。

## 决策

1. **一张表 `audit_events`，带类型的列，没有 JSON 口袋。** 一行是一次已经发生的写入，或一次被拒绝、失败的写入请求：
   - `id`（整数主键，由带链的插入函数取链头的 `id` 加一，决策 9；只在同一段数据库历史里唯一，恢复备份之后会重新用到旧 `id`，所以库外按 `hash` 认一条事件）；`at`（插入时刻，UTC 的 Unix 毫秒，整数列，索引项比时间文本短；决策 3 批量写入的拒绝记录取请求被拒绝的时刻，所以按 `id` 的顺序里它可能排在稍晚的成功写入之后）；
   - `tenant_id`：动作所在的租户。对象是租户数据时取对象的租户；对象是平台数据（节点、存储、设置等，ADR 0094 决策 9）时取默认租户，所以平台管理员的平台动作在默认租户里；还没有解析到对象就被拒绝时取调用方的租户。
   - `actor_kind`：`session`（控制台登录会话）、`platform_token`（平台令牌，代表它的用户）、`api_key`（`/v1` 数据面上的写入）、`system`（平台自己按封闭的来源动作，见决策 4）、`extension`（扩展自己动作：不为任何请求的后台动作，或经宿主操作做的核心写入，如 `host.accounts`，决策 2）。`actor_user_id` 为操作者的用户 id，`system` 与 `extension` 为空；`actor_name` 是当时的用户名，或扩展、系统来源的名字。
   - `on_behalf_of`：替用户发起这次请求的代理。它是扩展 id（扩展替调用它的用户写入，决策 5）、`assistant` 或 `mcp`（AI 助手或 MCP 客户端经路由发出的请求，包括 `change_api` 发出的写入，[ADR 0133](0133-assistant-and-token-changes-by-effect.md)），或空（用户自己）。取值由 server 按入口设定，不取自请求头，客户端不能自报。
   - `action`：ADR 0101 的动作码（`deployments.delete`），或扩展路由声明的 `<扩展>.<动词>`。
   - `object_kind`（核心事件取 `store` 里 lower_snake 的封闭集合，如 `deployment`、`api_key`、`node`；扩展事件为 `<扩展>.<类型>`，决策 5）、`object_id`（稳定 id 的文本：数字 id、节点 UUID、key 前缀、优先级类名）、`object_name`（当时的名字）。
   - `result`：`ok`、`refused`、`failed`；`code`：结果不是 `ok` 时的 UPPER_SNAKE 产品码（ADR 0067），参数不存。
   - `request_id`：`chi` 的请求 id（`middleware.GetReqID`），与日志及插件主体的 `request_id` 相同；`system` 事件为空。今天这个 id 由访问日志生成（`app/accesslog.go` 的 `"r"+middleware.NextRequestID()`），每次进程启动从 `r1` 数起，集群里每个成员各数各的，所以重启或换主之后会与旧的重复。实施时改成跨重启与成员唯一：前面加每个进程启动时随机生成的前缀（如 `r<8 个十六进制字符>-<序号>`），长度仍在 128 之内。被暂扣的写入（ADR 0105）靠它把挂起、批准与执行连起来（决策 4），而批准常在重启之后。
   - 来源与凭证：
     - `client_addr`：客户端地址，由 `auth.ProxyTrust.ClientAddr` 解析（上一节「代码事实」），与登录限流和访问日志是同一个函数。hub 的 `agentRemote` 不并进来：它记的是带端口的 agent 连接地址，并入会改变节点的 `last_remote_addr`。终端会话的 `ClientIP` 不改，仍记 socket 对端；打开终端的 `nodes.terminal` 事件（决策 4）另带 `client_addr` 与 `peer_addr`，所以经可信代理来的会话两个地址都有。只有列出的代理送来的转发头被采信，客户端自己伪造的转发头改变不了 `client_addr`；
     - `peer_addr`：socket 对端（`auth.PeerAddr`），只在与 `client_addr` 不同时（经可信代理转发）记下，否则为空；
     - `credential_ref`：所用凭证的不含机密的引用：与访问日志的 `credential` 相同（`api/auth.go` 的 `identity.credentialRef`）。管理会话是 `auth.SessionRef`，从会话的令牌哈希派生的短引用（`s:` 加 12 个十六进制字符），从不记令牌本身，也不记存在 `management_sessions.token_hash` 里的那个哈希；平台令牌是它的前缀（控制台列出它用的标识）；API key 是它的前缀（`api_keys.prefix`，本来就明文存放、显示在控制台上）。同一个会话的 `auth.sign_in` 事件写同一个引用，所以任何一次写入都能连到它的登录事件和登录时的地址。
     - `system` 事件三列都为空；扩展不为请求、自己做的动作同样为空；经宿主操作替一次请求做的写入（如连接器登录时建号）取那次请求的地址。
   - 哈希链的列（决策 9）：`hash_version`（规范编码的版本，今天为 1）、`prev_hash` 与 `hash`（各 32 字节）；`anchor_hash` 只在修剪留下的锚点行上有值（决策 6），由 `CHECK ((action = 'audit.trim') = (anchor_hash IS NOT NULL))` 保证。
   - 文本列都有长度上限（用户名与 `users.username` 相同，`request_id` 128 与 `extapi` 主体的上限相同）。
   - 这些事实无法从别处推出：没有一行记着谁改了它，删除之后连名字也没有了（`DeletedDeployment` 只为部署留名字），所以名字按当时的值存，不 join。不存修改前后的值与拒绝的参数：它们会带进密钥与被拒绝的输入（与 `TerminalSession` 不记内容的理由相同），也会变成按对象类型变形的 JSON 口袋。唯一的例外是保留天数：可空整数列 `retention_days_before` 与 `retention_days_after` 只在动作 `audit.retention_set`、结果 `ok` 的行上有值（由 `CHECK` 保证，并进规范编码第 1 版）。天数不是机密，而调短它会删除证据；不记新旧值，「调短、等修剪跑完、再调回」只会留下两条一样的事件。
   - 永远不记：请求体与查询串、请求头与 Cookie、令牌、密钥、登录票据与密码，以及外部身份的主体（subject）。连接器经 `host.accounts` 改动账号时，事件记账号 id（`object_id`）、账号的用户名（`object_name`）与扩展名（`actor_name`），从不记身份源的 subject：它是身份源对一个人的标识，账号已经由 id 指明（`accounts/accounts.go` 的 `changed` 不记它，理由相同）。行一旦写进链就不能为了删掉一个误记的机密而改写，所以这条在写入时由测试守住（实施状态第 3 步）。记的是解析出的地址，不是 `X-Forwarded-For` 等转发头本身；不在 `TrustedProxies` 里的代理送来的转发头被忽略，这时地址就是 socket 对端。
   - 表是租户数据：实体写 `// Ownership: tenant.`，加进 ADR 0094 决策 9 的清单；`tenant_id` 按 ADR 0094 决策 6 为 `NOT NULL`、`CHECK (tenant_id > 0)`、没有默认值。行只追加，除保留期修剪（决策 6）外不改不删；删除用户、部署或租户不删除它们的事件。
   - 降级：建 `audit_events` 的迁移在同一个事务里写核心标记 `audit`（版本 1），并把它加进 `compat.CoreMarkers`。从 v26.12.0 起、不认识它的发布拒绝启动，而不是照常服务、悄悄不记审计（同 ADR 0094 决策 7.4 的 `tenancy` 标记）：SQLite 上以 `PLUGIN_STATE_TOO_NEW` 拒绝；副本库上这些发布先比较 schema 版本，所以报不带产品码的「database schema N is newer than supported version M」，已加入集群的成员报 `store.ErrSchemaIncompatible`。

2. **核心的每个管理写入在写入的同一个事务里追加事件，经一个显式的 store 辅助函数。**
   - api 层从请求构造一个值 `store.Audit`：身份取自 `managementAuth` 放进上下文的 `identity`，动作取自 ADR 0101 的动作授权为这条路由解析出的动作，请求 id 与 `on_behalf_of` 同上。每个管理写入的 Store 方法以它为第一个参数，在事务里对每个改动的对象调 `recordAudit(tx, a, object)`；这是 `audit_events` 唯一的插入路径，经租户辅助函数写 `tenant_id`。改动多个对象的写入（例如删除部署连带的实例）只为请求点名的对象各记一条。
   - 一个例外：按模板建部署时登记模板的权重模型（[ADR 0099](0099-resource-ownership-classified.md)），模型虽未被请求点名，也作为第二个对象记下：同一事务里再追加一条，动作同为 `deployments.create`、`request_id` 相同，对象为这个模型。模型是平台数据，但这条事件记在调用方的租户里，与部署那条相同，所以租户的读取看得到自己的建部署往平台目录里加了什么。
   - 经宿主操作做的核心写入同样在这条规则里：`host.accounts` 的连接器登录时自动建号、`upsert`、停用与启用、撤销会话（[ADR 0085](0085-external-identity-connectors.md) 决策 4），以及 [ADR 0100](0100-account-and-tenant-states.md) 的锁定与解锁。这些操作也以 `store.Audit` 为参数，`actor_kind` 为 `extension`，`actor_name` 是编译模块名或插件包 id，租户是账号的租户；由 `internal/testenv/extmodule` 的契约测试 `TestHostAccountOperationsAppendAuditEvents` 断言每个操作恰好一条事件、与写入一起回滚。
   - 写入与事件一起提交、一起回滚：没有事件的写入不会提交，没有写入的 `ok` 事件也不会存在。插入失败时写入随之失败；这是「完整」的代价，见取舍。
   - 内部路径（控制器、对账、调度）共用的事务函数保持不导出、不带 `store.Audit`（今天的 `deleteDeploymentTx` 就是这种形状），只有管理入口的导出方法加上事件。所以内部的写不会被误记成管理写入，管理入口也不会忘掉参数：少一个参数编译不过。
   - 为什么不是别的位置：ORM 钩子按 `CLAUDE.md` 禁止，而且它看不到操作者与动作；中间件不知道事务是否提交、新建对象的 id 是什么；放进 `context.Context` 让 Store 读，忘了放的写入照样编译、照样不记。
   - 写入的效果不在核心库里的路由（对 agent 的 RPC、云厂商接口、节点或存储上的文件、插件包文件、server 升级），在效果返回之后用自己的事务追加 `ok` 或 `failed`。追加用与请求脱离、带固定超时的上下文（同 `api/runtime_images.go` 的 `context.WithoutCancel`），所以客户端断开不会丢掉它；追加失败记日志并计入 `gpuworks_audit_dropped_total`（单独的 `reason`），绝不改变已经发生的效果的响应。效果完成之后、追加之前进程退出或主节点任期结束，这条事件会丢。这类路由是封闭清单 `auditAfterEffect`，每条在测试里写明效果在哪里。
   - 提交结果不明时重试的写入，审计追加不是幂等的：重试的事务先查有没有 `request_id`、动作与对象都相同的行（沿 `(tenant_id, object_kind, object_id, at)` 索引，只看这次请求开始之后的行），有就不再追加。今天只有 `setSettingWithWriteRetry`（`api/settings_write_retry.go`）这样重试。
   - 执行：契约测试 `TestEveryWriteRouteAppendsAuditEvent`（`internal/server/api`）。它遍历 `fullRouteInventory`、`V1Routes` 与 `ClusterEnrollmentRouter`（修订第 5 条）里每一条带动作的非 GET 路由（封闭清单 `auditNoEffect` 里的除外，见决策 4）：每条都要有一个用例，用夹具让写入成功，断言恰好一条 `ok` 事件，动作、对象类型、对象 id、操作者与租户都对；`object_id` 只有事务里的路径才知道，所以不在 `auditAfterEffect` 里的路由的事件必须有它。另有用例在 `recordAudit` 之后注入失败，断言写入与事件都不存在；批量路由另测全部条目被拒绝与部分被拒绝，并测一次什么都没改的 2xx 不留下任何行。新路由没有用例，测试失败。落地期间尚未覆盖的路由列在一份只减不增的清单里，条数由预算 `audit_routes_pending` 守护，第 3 步结束时为 0。

3. **拒绝与失败的记录是尽力的；成功的写入是完整的。**
   - 审计中间件紧接在 `managementAuth` 之后，在 `sessionOnly`、`readTokensRead` 与 ADR 0101 的动作检查之前，所以这些 403 也被记下；它只处理带动作的非 GET 路由（`auditNoEffect` 除外）。处理函数返回之后，状态码 4xx 记为 `refused`，5xx 与效果失败记为 `failed`，`code` 是响应里的产品码：`writeErrWith`（`api/responses.go`）今天已经经 `noteProductError` 把码与参数交给包着它的、实现 `productErrorNoter` 的响应写入器（访问日志就这样把码记在请求行上），审计中间件的写入器实现同一个接口，只留码、不留参数，再把码与参数交给它自己包着的写入器（`noteProductError` 停在第一个实现接口的写入器上，不往下交，访问日志就记不到码了）；没有自己的码的错误由 `messages.HTTPErrorCode` 给出状态码对应的通用码，500 记 `INTERNAL_ERROR`；不读、不解析响应体。`object_id` 只在路由有 id 参数时记请求里给的值，不去解析它。
   - 5xx 不总是表示写入已回滚：`COMMIT` 发出后失去应答时响应是 500 `CLUSTER_WRITE_OUTCOME_UNKNOWN`（`api/responses.go`），这一行记为 `failed` 带这个码。对事件与写入同事务的路由，有同一 `request_id` 的 `ok` 行才说明写入生效了。写入已经记下 `ok` 而响应是 4xx 或 5xx 时，`ok` 行保留，另加一条带码的 `refused` 或 `failed`。
   - 除批量条目外，这些记录发生在任何写入之前、写入回滚之后或提交结果不明时，没有可以共用的事务。所以放进进程内有上限的队列，每秒至多一次、一个事务批量写入，不在请求路径上做 I/O；按操作者限速。队列满或超过限速时丢弃，计入指标 `gpuworks_audit_dropped_total{reason}`。一批在 `COMMIT` 发出之前失败，记录留在队列里；`COMMIT` 已经发出而结果不明，这一批不重试，丢弃并计数，否则可能重复。进程退出时队列里的记录会丢。
   - 每个写入路由用一个 `store.Audit` 带着请求内的记号，结局有三种：已记录（事务提交后由 Store 标上）、什么都没改（提交了但没有改动，如重复的请求，由 Store 或处理函数标上，不写事件）、没有报告。处理函数写出 2xx 而记号是「没有报告」时，只有扩展路由补一条 `ok`（决策 5）；核心路由上这是缺陷，记日志并计入 `gpuworks_audit_unreported_total`，不补 `ok`，因为链上的假成功改不掉。客户端已离开、没有写出状态码的响应（`writeErrAnswer` 的 `clientLeft`）不当作 2xx。
   - 批量写入逐条记：每个改动了的条目一条 `ok`，每个失败的条目一条带码与对象的 `refused`，都在批量自己的事务里、各条目的结果定下之后一次追加（决策 9）；`not_found` 这类没有改动也不算失败的条目不记。所以整批都被拒绝的 200 只留下 `refused` 行。
   - 未认证的请求（401）、跨源拒绝（`MANAGEMENT_ORIGIN_REJECTED`，在身份放进上下文之前）不记：没有操作者，也就没有租户。平台上限的拒绝（ADR 0088、0091）同样不记：`platformGuard` 在 `api/api.go` 里挂在整个路由器上，先于 `managementAuth` 运行，审计中间件看不到这些请求。

4. **审计什么、不审计什么，两边都是封闭的。**
   - 审计：带动作的非 GET 核心路由。不改核心状态、但用平台的凭据或节点访问去做事的请求也在其中（连接诊断 `POST /api/v1/nodes/{uuid}/connection-diagnostics`、凭据与云厂商的测试、节点上归档路径的预览，今天后者已有 `auditNodeArchive` 日志行）：用了哪份凭据、碰了哪个节点，正是审计要回答的；它们归入 `auditAfterEffect`。另外审计 `/v1/batches` 与 `/v1/files` 的写入（`actor_kind` 为 `api_key`，租户是 key 的租户，ADR 0099；动作按 ADR 0101：`/v1` 上建批处理、取消批处理（`POST /v1/batches/{id}/cancel`）与上传、删除文件都是 `batches.submit`；控制台的 `POST /api/v1/batches` 是 `batches.create`，管理员级的取消路由是 `batches.cancel`）；账号事件：登录成功（密码登录与 `GET /api/v1/auth/complete` 的连接器登录）、登出与修改自己的密码，动作码 `auth.sign_in`、`auth.sign_out`、`auth.password` 由 ADR 0101 定义为只用于审计的码，不授予、不拒绝任何东西；密码登录失败只在用户名对应一个账号时记 `refused`（`INVALID_CREDENTIALS`、`USER_DISABLED`、`LOGIN_THROTTLED`，以及 ADR 0100 的 `ACCOUNT_LOCKED`），用户名不对应账号时不记，因为把密码误填进用户名框是常见的事，记下它就把密码存进了表。登录、登出与登录失败的事件都带 `client_addr`；登录成功与登出带所建或所结束的会话的 `credential_ref`，登录失败没有会话，`credential_ref` 为空。所以「谁、何时、从哪里登录」可以直接查到。
   - `system` 事件，来源是封闭集合：`automation`（调度中心按操作者事先下的命令执行的休眠、唤醒与副本变化，`automation/schedule.go` 等）、`reset_password`（`gpuworks reset-password`，`Store.RecoverUserPassword`）、`seed`（启动时建第一个管理员，`EnsureAdmin`）、`plugin_maintenance`（启动时应用的离线维护日志）、`held_actions`（待批操作的到期清扫，见 [ADR 0105](0105-held-actions.md) 决策 7）、`retention`（本表修剪留下的锚点行，决策 6）、`restore`（恢复备份，动作 `audit.restore`，决策 9）。`actor_name` 是来源名。
   - 审计的读取：封闭清单 `auditedReads`，只有两条：审计事件的导出 `GET /api/v1/audit-events/export`（批量读，含来源地址，平台管理员的导出跨租户）与链的校验 `POST /api/v1/audit-events/verify`（不改任何东西，但读全部租户的行）。它们在结束之后用自己的事务追加一条事件，与 `auditAfterEffect` 一样崩溃时可能丢，契约测试同样覆盖（决策 10）。
   - 不审计：GET、HEAD、OPTIONS（`auditedReads` 除外）；封闭清单 `auditNoEffect` 里的非 GET 路由，它们只在 server 里计算，不改状态，也不碰节点与外部系统（如部署表单的 `POST /api/v1/evaluate` 与 `POST /api/v1/networks/{id}/tests/estimate`），控制台随表单变化反复调用（`ui/src/pages/deploy/useDeployEvaluation.ts` 每个草稿去抖后调一次），记下来只是噪声；`/v1` 推理网关的请求（计量，ADR 0103）；控制台的推理 `/api/v1/playground/v1/*`（只在设置了 `PlaygroundV1` 时注册，覆盖测试建路由器时设上它，所以这些路由也在清单里），与 `/v1` 同是推理；`POST /api/v1/ai/ask` 与 `POST /api/v1/mcp` 的外层请求，它们经 `change_api` 发出的每个写入都走目标路由，在那里记录（修订第 5 条）。这三项与 `/v1` 的量随流量而不是随操作次数增长，逐请求记一行会让决策 8 按管理写入做的估算失效，所以它们写进封闭清单 `auditNoEffect`，各带理由；agent 的连接、状态上报与遥测；控制器的对账、放置与调度保持；保留期修剪（本表的修剪只留下决策 6 的锚点行）；推送表的写入（扩展的答案，不是管理写入，状态由 `GET /api/v1/plugins/{id}/state` 读）；活动心跳 `POST /api/v1/auth/activity` 与通知已读 `POST /api/v1/notices/read`；会话与登录票据的到期清扫。
   - 被暂扣的写入（[ADR 0105](0105-held-actions.md)）不另加列：`held_actions` 的行存下原请求的 `request_id`，挂起、批准与执行的事件都用这个 `request_id`，所以一次查询就能连起谁要的、谁批的、何时执行；批准事件的对象是待批操作（`object_kind` 为 `held_action`），执行时写的事件以请求人为操作者。`result` 仍只取上面三个值。
   - 现有的 `"audit", true` 日志行保留为日志，它们描述的动作各有一条事件。`TerminalSession` 保留为终端会话的明细，打开终端另记一条 `nodes.terminal` 事件，对象是这条会话记录。

5. **扩展追加自己的事件，名字只限自己的，租户只限调用方的。**
   - 扩展路由的写入：核心照决策 3 记录拒绝与失败；扩展在这次请求里既没有追加事件、也没有标明「什么都没改」时，核心在它回答 2xx 之后经决策 3 的队列补一条路由级的 `ok` 事件（对象为空）。所以报告了「什么都没改」以外的每次扩展写入都有一条事件，但补的这条在扩展自己的事务之后追加，崩溃时可能丢，与 `auditAfterEffect` 同类。
   - 编译模块：`Host` 从请求构造 `store.Audit`；写自己的表时用 `ExtensionTables` 上的带审计的写入（`WriteAudited`），事件与模块的写入在核心写连接的同一个事务里，这时模块的写入也是完整的。
   - 插件包（线上格式等第一个要用它的包再冻结，见「扩展等级」）：宿主接口新增追加操作 `POST /host/v1/audit`，事件带一个请求 id，必须是核心转发给这个插件、主体尚未过期的请求；操作者、`on_behalf_of`（插件 id）与租户由核心从它自己记下的那次转发得出，插件不能指定。没有请求的事件（扩展自己的后台动作）以 `actor_kind` `extension` 记在默认租户。
   - 动作必须以扩展自己的前缀 `<id>.` 开头，否则以 `AUDIT_ACTION_NOT_OWNED{extension, action}` 拒绝；`object_kind` 必须是 `<id>.<类型>`（类型为 lower_snake），由同一个校验函数检查，否则以 `AUDIT_OBJECT_KIND_NOT_OWNED{extension, object_kind}` 拒绝，所以核心不必认识扩展的对象；请求 id 不是它的有效请求，以 `AUDIT_REQUEST_UNKNOWN{request_id}` 拒绝。扩展不能用核心的动作名或另一个扩展的名字，不能改或删任何事件。所以扩展的 id 不能是 ADR 0101 动作词表里的资源名，也不能是 `auth` 与 `audit`，否则 id 为 `audit` 的包以自己的前缀就能写出 `audit.verify`：插件包安装时它们与编译模块的名字一起是保留 id（`InstallOptions.ReservedIDs`），以 `PLUGIN_ID_TAKEN` 拒绝；编译模块的名字在启动时按同一份名单检查。名单随核心的动作词表增长：升级之后，id 与新的资源名相同的已安装包在启动时按 `PLUGIN_ID_TAKEN` 停用（数据不删），由管理员换装另一个 id 的包，新增的资源名写进发布说明；`CheckIDFree` 的文案随之不再只说编译模块。
   - 能力用已经保留的 `host.audit`：追加只需要能力，因为它只能写自己的名字；读取还需要清单 schema 1 已有的权限 `read:audit`（风险 `high`，[插件协议](../reference/plugin-protocol.md)）。
   - 这不是表种类，与 ADR 0084 决策 6 不冲突：表种类是扩展当前的答案，整表替换、按规则合并，供核心在判断点上读；审计事件是只追加的事实，没有人据它做判断。编译模块与插件包用同一个操作、同一套校验，不存在决策 6 要避免的「同一概念设计两次」。先例是 ADR 0094 决策 8 的 `host.accounts` 操作。

6. **保留期默认 180 天，按时间分批修剪，另有大小上限。** 设置的位置与读取由修订第 3 条改定，本条的 `audit_days` 指那里的保留天数。
   - `DataRetention`（`store/data_retention.go`）加 `audit_days`，默认 180，范围 30 到 1825。它是 `PUT /api/v1/data-retention` 里唯一可选的字段：不带时保留当前值（新安装为 180）。其余字段今天都必填（`api/analytics.go`），但把新字段也设为必填，会让每个现有客户端的整体写入以 `FIELD_INVALID` 失败，没有安装任何扩展的 server 也一样（ADR 0084 准则 3.6）。
   - 应用保留期的循环（`app/opsstats.go`）照 `deleteEventsOlderThan`（`store/event_retention.go`）的做法修剪：每批至多 200 行，批与批之间让等待的写入先走，决定删什么的读走读连接池，上下文结束即停，下一轮接着删。从不一个事务删一行，也不一条语句删全部。为了让链只从头上变短，修剪按 `id` 从最旧的一行删起，遇到第一行还没过期（`at` 不早于截止时刻）就停；墙钟回拨留下的个别 `at` 较早的行要等前面的行过期才删，多留几天。
   - 时钟超前过的两种后果：
     - 留下的行：`at` 比现在晚一小时以上、而后面已有过期行的行不拦住修剪，随后面的过期行一起删；否则一行盖着几年后时刻的记录会让修剪停到那一天，调短保留期也没有用。要求后面有过期行，是为了在当前时钟落后时什么都不多删。超前量小于保留期时，它后面的行至多多留这段超前量。
     - 正在超前的时钟：会让还没到期的历史提前删掉。主节点在任期内比较墙钟走过的时间与实际经过的时间（Linux 上读 `CLOCK_BOOTTIME`，它计入挂起的时间，Go 自带的单调时钟读数不计）。自基准（起初是任期开始）以来墙钟多走了一小时以上，就跳过修剪、写告警日志，并在保留状态里带 `AUDIT_TRIM_PAUSED{clock_jump_seconds}`。它只说明时钟向前跳过、需要核对：原来偏慢的时钟被校正，或者虚拟机被暂停过，也会留下同样的差距，而这时的时钟是对的。所以暂停有终点：差距回到一小时以内、开始新任期，或者时钟在实际经过的 24 小时里没有再跳，修剪就继续；最后一种情况下主节点以当前时刻为新的基准，并写日志。时钟真的超前时，管理员因此有 24 小时改正它。任期开始前就已经错的时钟，server 自己发现不了。
   - 库里只留一段有限的窗口，天数与大小都有上限；更久的历史由扩展经决策 7 的读取面归档到库外（产品负责人 2026-12-22 决定）。只按天数限不住大小：行数随操作次数增长，而副本库在每个成员的内存里，大小有硬限制（决策 8）。大小上限（字节或行数）的取值由决策 8 的测量定；到达上限时怎么办待定（修订第 7 条）。
   - 每批是一个写事务：删掉这一批，并在同一个事务里追加一条锚点行（`actor_kind` 为 `system`、来源 `retention`，动作 `audit.trim`，对象是被删的最后一行：`object_kind` 为 `audit_event`、`object_id` 是它的 `id`，`anchor_hash` 是它的 `hash`，租户为默认租户）。删除之前先重算这一批（至多 200 次哈希）并与前一条锚点相接；对不上时照常删除，但锚点行的结果记 `failed`、码 `AUDIT_CHAIN_BROKEN`，并写告警日志，校验遇到这样的锚点也报告，所以断裂不会随修剪悄悄消失。锚点行本身在链上，删掉或改掉一个锚点同样会被发现；校验从修剪留下的锚点起算（决策 10）。锚点约占被删行数的 0.5%，日后随保留期与别的行一起被修剪。修剪是整台安装的维护流程，经跨租户句柄（ADR 0094 决策 5 的第 3 种），调用点记进 `scripts/arch-constraints.md` 的清单。
   - 保留状态带本表的行数与估算大小（经 `Host.AuditRetention`，修订第 3 条），都不扫全表：`id` 连续而且只从头上删，所以行数是最新的 `id` 减最旧的 `id` 加一；大小是行数乘以最新至多 200 行的平均大小。
   - 核心不为归档另存一份。租户删除时它的事件怎样处理，与租户的删除一起在 ADR 0094 第 3 步定。

7. **读取面按调用方限定范围；提交后发总线事件。**
   - Store：租户句柄上的 `AuditEvents(filter, cursor, limit)`，过滤条件为时间范围、操作者、动作、对象（类型与 id）、结果；跨租户视图 `AuditEventsAcrossTenants`（ADR 0094 决策 9.3），按动作或对象过滤时必须带 `tenant_id`（决策 8）。按（`at`、`id`）倒序分页，游标不透明，每页至多 200 条。
   - 平台管理员另可按 `client_addr` 与 `credential_ref` 过滤（跨租户，或带 `tenant_id` 收窄）：查一个地址做过什么、一次会话做过什么，是排查事故的读法，属于平台管理员；租户管理员读到的每行照样带这两列，只是不能按它们过滤，带这两个参数以 `FIELD_INVALID` 拒绝。平台管理员在这个租户里做的动作同样带这两列：改了租户数据的操作从哪里、经哪个会话来，对租户同样是问责的一部分，理由同下面显示用户名的那条。`peer_addr` 是平台的代理地址，只给平台管理员，租户范围的读取不带它。
   - API：`GET /api/v1/audit-events`，动作 `audit.read`（由 ADR 0101 定义，租户范围、管理员级别；租户管理员与平台管理员有，成员没有，默认租户的成员今天也没有这项读取，所以兼容不受影响）。平台管理员可以带 `tenant_id`，不带时读全部租户，每条带 `tenant_id`；别人带这个参数以 `FIELD_INVALID` 拒绝。DTO 与行分开。
   - 租户的读取里，平台管理员在这个租户里做的动作照样显示其用户名：平台管理员本来就管理每个租户，隐去名字就失去了问责；ADR 0094 要保护的是普通账号在别的租户是否存在。
   - Host：`Host.AuditEvents` 与 `GET /host/v1/audit`，范围以调用方的请求为界（ADR 0094 决策 9.4，经 [ADR 0103](0103-metering-facts.md) 决策 4 修订）：以调用请求为界的读只读请求所在的租户，平台管理员的请求也一样；调用方没有 `audit.read` 时以 `ACTION_NOT_ALLOWED` 拒绝，所以扩展路由不能把事件给成员看；没有请求时以 `HOST_READ_CALLER_REQUIRED` 拒绝。归档、签名与外送的扩展在后台运行，没有调用请求，读的是全部租户，所以另有跨租户读 `Host.AuditEventsAcrossTenants`：按 ADR 0103 的特权授予，编译模块编进构建就是授予，模块列表标出持有它的模块；按 `id` 升序分页，每页至多 200 条，从不一次返回整张表；插件包的跨租户读按 ADR 0103 的做法要清单 schema 2 的 `read:audit_across_tenants` 与证书格式 2 的授予，等插件包的线上格式冻结时一起定。跨租户读带 `id`、`hash_version`、`prev_hash` 与 `hash`，供归档、签名与外送（决策 9）；以请求为界的读是租户范围的读，不带链的列（决策 10）。
   - 总线：新主题 `audit_event`（常量 `store.AuditEventTopic`；与现有主题一样是一个 snake_case 词，`bus.Event` 只有主题、键与原因），键是租户 id，原因 `appended`，在提交之后发布；键只由带类型的读取函数 `store.AuditEventChangeOf` 解析（同 `store.NodeFleetChangeOf`），别处不解析键与原因。合并没有关系：事件只提示「这个租户有新的记录」，读者去翻表。插件的事件订阅要等一个加入 `events:audit_event` 的清单 schema（schema 1 的 `events:` 只有 `node_fleet`）。

8. **量与索引按 1000 节点、3000 实例估算。** 只有管理写入进表，逐请求的推理不进，所以行数与人和自动化的操作次数成正比，而不是与流量成正比：
   - 一个繁忙的站点：几十个操作者每天几千次写入，调度中心按计划与自动休眠对上千个部署每天几千次动作，脚本经平台令牌或 API key 的批处理每天几千次，加上限速之后的拒绝。量级为每天 1 万条，180 天约 180 万行；按 `store/event_retention.go` 实测过的实例事件表（约 100 万行、600 MB）的比例推算约 1.1 GB，这是估算，不是对本表的实测；平均每秒不到一行，峰值每秒几十行，对单写连接的额外开销是每次写入多一条插入。
   - 自动化每天写 10 万次的站点，180 天是 1800 万行，这时调短保留期；所以下限是 30 天，大小在保留状态里看得到。
   - 集群里大小有硬限制：副本库在每个成员的内存里（[ADR 0120](0120-member-local-data-in-a-cluster.md)），集群备份拒绝超过 1 GiB 的数据库（`cluster/offline_preview_linux.go` 的 `maxOfflineDatabaseBytes`，经 `ReadDatabaseImage`）。按上面的估算，默认的 180 天就可能到达它；备份失败，要求先有新备份的升级也随之被挡住。所以要有决策 6 的大小上限。编码前用真实 schema 量出每行字节数，填下表，再定上限：

     | 保留期与写入量 | 行数 | 库大小 | 每个成员的内存 | Raft 快照 | 备份用时 | 恢复用时 |
     |---|---|---|---|---|---|---|
     | 180 天，每天 1 万行 | 180 万 | 待测 | 待测 | 待测 | 待测 | 待测 |
     | 180 天，每天 10 万行 | 1800 万 | 待测 | 待测 | 待测 | 待测 | 待测 |
     | 1825 天，每天 1 万行 | 1825 万 | 待测 | 待测 | 待测 | 待测 | 待测 |
     | 1825 天，每天 10 万行 | 1.825 亿 | 待测 | 待测 | 待测 | 待测 | 待测 |

     验收用例：审计表到达大小上限的集群能备份，备份能恢复，恢复后校验通过。
   - 索引：`(tenant_id, at)` 服务租户的列表与时间范围；`(at)` 服务跨租户视图与导出的起点、终点；修剪按主键从最旧的一行删起，不用二级索引。`(actor_user_id, at)` 服务按操作者过滤：一个账号的行数有限，带 `tenant_id` 时在这一段里再筛租户，平台管理员跨租户查一个人做过什么也走它；`(tenant_id, action, at)` 与 `(tenant_id, object_kind, object_id, at)` 服务按动作与按对象的过滤，跨租户视图里这两种过滤必须带 `tenant_id`，不带以 `FIELD_INVALID` 拒绝，否则只能沿 `(at)` 走过所有租户的行；`(client_addr, at)` 与 `(credential_ref, at)` 服务平台管理员按地址与按凭证的过滤（带 `tenant_id` 时在这一段里再筛租户，一个地址或一个会话的行数有限）。租户管理员不能按这两列过滤，所以不建以 `tenant_id` 打头的 `(tenant_id, client_addr, at)`。`id` 是 rowid，二级索引自带，所以（`at`、`id`）的排序不需要额外的列。每种查询、修剪以及行数与大小的读取的 `EXPLAIN QUERY PLAN` 由测试钉住：用索引，没有 `USE TEMP B-TREE`，没有全表扫描。

9. **事件连成一条哈希链，在追加的同一个写事务里计算；这落实 ADR 0071 决策 19。**
   - `hash = SHA-256(prev_hash ‖ enc(行))`。`enc` 是带版本的规范编码：先一个版本字节，即该行的 `hash_version`（今天为 1，这一列不再重复编码），再按固定顺序编码除 `hash_version`、`prev_hash` 与 `hash` 之外的每一列，含 `id`、`at` 与 `tenant_id`：整数为 8 字节大端补码，文本为 4 字节大端长度前缀加库里存的字节（写入时已是 UTF-8，不做 Unicode 规范化），`anchor_hash` 为 32 个原始字节，可空的列前加一个存在字节（0 为 NULL，1 为有值），所以空串与 NULL 编码不同；本 ADR 里说某列「为空」都指 NULL，不是空串。第一行的 `prev_hash` 是 32 个零字节。以后加列时升版本：新行用新版本，旧行按自己的 `hash_version` 照旧校验；新版本同时提高 `audit` 标记的版本（决策 1），不认识它的旧发布拒绝启动，而不是接着写出一段它算不对的链。
   - 哈希在插入的同一个写事务里计算。`recordAudit`、决策 3 的批量写入与修剪的锚点都走同一个插入函数：在事务里按主键读出最后一行的 `id` 与 `hash`（`ORDER BY id DESC LIMIT 1`，一次 B 树查找），本行的 `id` 取链头的 `id` 加一（显式写入，不靠自增；表空时为 1），算出本行的哈希，再插入。函数收一组行：链头只读一次，哈希在内存里依次算出，用多行 `INSERT` 写入，所以 200 条的批量不会在写锁里多跑几百条语句。这次读跨租户，经跨租户句柄（ADR 0094 决策 5 的第 3 种），调用点记进 `scripts/arch-constraints.md` 的清单。链头不缓存在内存里：事务回滚或主节点切换时缓存会是错的，而读链头只是一次按主键的查找。
   - 追加按 `id` 排成全序：读链头与插入在同一个写事务里，而一个库同一时刻只有一个写事务（SQLite 的单写连接；集群里业务写入只在主节点，经 `cluster.BeginWriterTransaction` 排队，底层的 SQLite 同样只容一个写事务），带链的插入只走排队的常规写池（调度用的本地池不写审计），所以两次追加读不到同一个链头；万一读到，后插入的一行撞上主键冲突，连同它的写入一起回滚，链不会分叉。所以整台安装只有一条链，不按租户分。dqlite 集群里同样只有一条：主节点换了，新主节点从复制过来的库里读到同一个链头。
   - 决策 3 的拒绝与失败记录在任何写入之外插入，加入同一条链：它们的批量事务把这一批（每个事务至多 200 行）交给同一个插入函数。
   - 恢复备份会让链回到备份时的链头，之后的 `id` 从那里接着数，与恢复前已经导出或外送的 `id` 重复，恢复前记到库外的链头也对不上，看上去与篡改一样。所以恢复要在链上留下说明：来源为 `restore` 的 `audit.restore` 行（只用于审计的动作码；对象是恢复出的最后一行，`object_kind` 为 `audit_event`；表为空时没有对象）。集群恢复时，镜像带 `audit` 标记，就在 `store.TakeRestoredImage` 的同一个事务里追加；单机恢复只换回文件、不打开库（`selfinstall` 的 `restoreBackup`），所以在数据目录里留一个标记文件（动任何数据库文件之前写好并落盘，替换上次恢复留下的，所以换库之后中断的恢复也有标记；SQLite 恢复在换库之前中断时也会记下这一行，对象是留在原处的库的链头），由启用审计的构建第一次为写入而打开主库时处理。先发生的不一定是 server 启动（`store.OpenWith`、`store.OpenRuntimeWith`），也可能是维护命令（`store.OpenMaintenance`，如 `migrate`、`reset-password`）、SQLite 转换（`store.ConvertRuntimeSQLite`，在源库上处理，不论源库是否还缺迁移）或集群初始化（`app.InitializeEnrollmentWithTier`），所以这些路径用同一个函数。它在执行任何迁移之前先读 `audit` 标记：恢复出的库不带这个标记，就先删掉标记文件再迁移，什么都不追加；带，就在迁移之后、写入任何别的审计行之前（转换则在导入之前）追加这一行，提交后删掉标记文件。提交与删除之间可能崩溃，所以追加之前先把恢复出的链头的 `id` 与 `hash` 写进标记文件并落盘（表为空时记 0 与 32 个零字节）；打开时文件里已有这两个值，而链头之后的那一行是 `prev_hash` 等于该 `hash` 的 `audit.restore`，就说明已经追加过，只删文件。只读打开与被拒绝的打开不动标记文件。`restoreBackup` 也是升级失败时的自动回滚，没有这项检查，回滚到没有审计的库之后，日后再升级会记下一条 `audit.restore`，而那次恢复从未动过这条链。手工拷回数据库文件的恢复发现不了。
   - 代价：每行一次 SHA-256，约 1 µs（ADR 0071 决策 19 的估计），加一次按主键读链头；集群里服务业务的就是主节点，这次读是写事务里多一次到本机数据库进程 `gpuworks-dqlite` 的往返。按决策 8 的量，每天约 1 万次。实施状态第 3 步的机群 churn 用例把它算进「带审计」的 CPU 秒数。
   - 链能发现什么：改动、删除或调换中间的任何一行，从那一行起重算就对不上：只改内容，本行重算的 `hash` 与存的不同；连 `hash` 一起改，下一行的 `prev_hash` 对不上；删掉一行，后一行的 `prev_hash` 对不上；调换改变了 `id`，而 `id` 在编码里。链不带密钥，所以发现不了三件事：删掉最新的几行（链尾之后没有东西可对）；能写库的人把改动之后的整段链重算一遍；删掉最旧的若干行（过期与否都可以）再追加一条伪造的锚点，因为校验相信锚点。前两件要靠存在库外的链头（校验打印的链头、导出，或扩展的签名与外送）才能发现；第三件连库外的链头也发现不了，被删的行都在它之前，只有库外存着的那段副本（导出或外送的副本）对得出来。此外平台管理员本来就能把保留期调到 30 天，让更早的事件全部被修剪：链上留下 `audit.retention_set` 与锚点，被删的内容同样只在库外的副本里。校验因此打印最旧的剩余行与起点锚点的 `at`（决策 10），运维可以拿它与 `audit_days` 对照。所以这条链本身防的是不重算链的改动：缺陷、手写的 SQL 与粗心的编辑；防有意的篡改要靠库外的链头与副本。
   - 与 ADR 0071 决策 19 的分工：签名、外送 SIEM 与保留期之外的保存由扩展经决策 7 的读取面（`Host.AuditEvents`、`Host.AuditEventsAcrossTenants`、`host.audit`）做，读到的行带着哈希；核心不持有签名密钥，也不另存一份。保留期本身由核心按 `audit_days` 修剪（决策 6），这修订了决策 19 把保留期交给插件的说法：表在主库里，进快照与复制，没有安装扩展的站点也必须有上限，这只有核心能保证。

10. **校验与导出。**
   - `gpuworks audit verify` 只读。SQLite 的构建上 server 停着或运行时都能用：按 `gpuworks reset-password` 的方式找到库并以只读方式打开（WAL 让它与运行中的 server 并存）。副本库（`linux && dqlite` 的构建）同一时刻只属于一个进程（[ADR 0107](0107-maintenance-commands-open-the-served-backend.md)），它与其他直接开库的维护命令一样经 `app.ServingBackend` 打开，只在 server 停着时可用：server 运行时按 ADR 0107 决策 5 由 `server.lock` 拒绝（`serverRunningError`），不遵守它的进程占着租约时为 `*store.DatabaseInUseError`；运行中的校验走下面的 `POST` 路由。它先读 `audit` 标记，版本比自己新时以 `PLUGIN_STATE_TOO_NEW` 拒绝。它从剩下的第一行起按 `id` 逐行重算。起点锚点是 `object_id` 等于这一行的 `id` 减一的那条 `audit.trim` 行（经 `(tenant_id, object_kind, object_id, at)` 索引在默认租户里查找，不按会回退的 `at` 找「最新」）：第一行的 `prev_hash` 必须等于它的 `anchor_hash`；第一行的 `id` 为 1 时没有锚点，`prev_hash` 必须是 32 个零字节；`id` 大于 1 而没有这条锚点，就在这一行报断裂；之后每一行的 `prev_hash` 必须等于上一行的 `hash`，且本行重算的 `hash` 等于存的值。通过时打印校验的行数、链头的 `id` 和 `hash`（可以记到库外），以及最旧的剩余行与起点锚点的 `at`（可以与 `audit_days` 对照，决策 9），退出码 0；断裂时报 `AUDIT_CHAIN_BROKEN{id}`，`id` 是对不上的那一行，然后以这一行存着的 `hash` 为起点接着校验后面的行，列出每一处断裂，退出码非 0。链从不修复，也不重算；断裂之后新事件照常接在链头后面。
   - 修剪可能与校验或导出同时进行。每一页连同它接续的那一行、起点锚点与第一个剩余行，在同一个读事务里读出，一个读事务不跨页；接续的行已被修剪时从起点锚点重新开始，并报告有多少行未经校验就被修剪。报断裂之前重读一次这一页，仍然对不上才算。导出遇到修剪越过它的位置时以错误结束，不留下无声的缺口。
   - `POST /api/v1/audit-events/verify` 做同样的校验，只给平台管理员（动作 `audit.verify`，平台范围，由 ADR 0101 定义），不对 AI 助手与 MCP 开放。一次至多校验 `limit` 行（上限 100,000），读走读连接池，返回结果与下一个游标，调用方接着调，核心不保存校验任务的状态。游标是上一次校验到的最后一行的 `id` 与 `hash`；这一行在两次调用之间被修剪掉时，下一次从起点锚点起算（锚点记着被删的最后一行的 `hash`，所以接得上）。遇到断裂时游标是那一行的 `id` 与它存着的 `hash`，调用方可以接着校验后面的行。断裂是校验的结论而不是请求的失败，所以回 200，DTO 的 `broken` 带 `AUDIT_CHAIN_BROKEN` 与参数。每次调用记一条事件（动作 `audit.verify`，对象是起始的那一行，结果为 `ok` 或带这个码的 `failed`），在校验之后用自己的事务追加，归入 `auditedReads`（决策 4）。
   - 租户管理员不能校验：链跨租户，校验要读每个租户的行，让租户管理员校验，就等于让租户管理员看到别的租户的行，至少是它们的存在与数量。租户需要的保证由平台管理员的校验，以及扩展外送的副本给出。
   - `GET /api/v1/audit-events/export?from=&to=` 按时间段以 NDJSON 流式导出，每行一个事件。平台管理员的导出带全部列，含 `id`、`hash_version`、`prev_hash` 与 `hash`（十六进制），NULL 写成 JSON 的 `null`，外部工具不用别的东西就能校验；租户管理员的导出按下面租户范围的读取，不带链的列与 `peer_addr`。行按 `id` 升序，范围是一段连续的 `id`。一个时刻 t 的起点是按（`at`、`id`）排序时第一行 `at` 不早于 t、且不比现在晚一小时以上的行（经 `(at)` 索引一次查找）；没有这样的行时，是链头之后的位置。「现在」与链头在导出开始时定下。一小时的余量与决策 6 相同：没有它，一行盖着几年后时刻的记录会成为 `to` = 现在的起点，它后面的行就全部漏掉。导出从 `from` 的起点到 `to` 的起点的前一行，中间每一行都在，不论它的 `at`，所以导出的一段可以单独校验；`to` 的起点不晚于 `from` 的起点时这一段为空。前一段的 `to` 作后一段的 `from` 时，只有这个时刻在两次导出里得出同一个 `id`，两段才首尾相接（后一段第一行的 `prev_hash` 是前一段最后一行的 `hash`）。不一定相同：拒绝记录可能带着较早的 `at` 迟些才追加，墙钟可能回拨，盖着未来时刻的行在那个时刻临近后可能成为起点。所以汇总记录给出两个起点 `from_id` 与 `to_id`（`to_id` 这一行不在导出里）：后一段的 `from_id` 大于前一段的 `to_id` 时，中间的行缺失，后一段要从更早的时刻重新导出；小于时两段重叠。同样的原因，`at` 在所求时段内而 `id` 不在 `from_id` 与 `to_id` 之间的行不在导出里：时段边上迟到的拒绝记录，或墙钟回拨前后的行。例如 `id` 5 的 `at` 是 12:00:00.500，`id` 6 是迟到的拒绝记录，`at` 是 12:00:00.200：`from` 为 12:00:00.000 时起点是 6，漏掉 5；`to` 为 12:00:00.400 时 `to` 的起点是 5，漏掉 6。要确保一个时段完整，两端各留余量导出，再在外部按 `at` 筛选。带筛选条件的导出与 CSV 等表格格式不是连续的一段或不带规范编码所需的形式，不能校验。NDJSON 导出完整时以一条汇总记录结尾（行数，以及带链列时的 `from_id`、`to_id`、首末 `id` 与末行的 `hash`），失败时中断连接而不是正常结束响应：截断的文件本身也是一段有效的链，没有汇总记录就说明不完整。服务端按 `id` 分页读读连接池，不一次查完；`aihelper.Readable` 不收这条路由。每次导出在结束之后记一条事件（动作 `audit.read`，结果 `ok` 或 `failed`），归入 `auditedReads`（决策 4）。
     - 平台管理员的导出覆盖全部租户，可以校验。
     - 租户管理员的导出（动作 `audit.read`）只含本租户的行，不能校验。
   - 租户范围的读取（租户管理员的列表与导出，以及以请求为界的 Host 读取）不带链的列（`id`、`hash_version`、`prev_hash`、`hash`）：`id` 的间隔、对不上前一行的 `prev_hash`，以及从 `hash` 反推 `id`（`id` 在编码里，取值范围小，枚举几秒就能对上自己相邻两行的哈希）都会透露别的租户在其间写了多少行，而这正是租户管理员不能校验的理由。分页游标用 server 的 `auth.Secretbox`（`auth/crypto.go`，由 server 主密钥派生）加密，不透露 `id`。租户需要的保证来自平台管理员的校验与扩展外送的副本。
   - 校验与导出都按主键的范围读，导出的起点与终点经 `(at)` 索引各一次查找，不需要新的索引；`EXPLAIN QUERY PLAN` 测试同决策 8。

## 扩展等级

- 现在：L0。「审计」散在十来处日志行与一张只管终端的表里，每处自己决定记什么。
- 目标：记录本身 L1：一张表、一个插入辅助函数、一个中间件、一条哈希链，什么写入必须有事件由契约测试与 `audit_routes_pending` 预算守住；链与校验是核心的规则，不开放。签名、外送与更长的保存经读取面交给扩展（ADR 0071 决策 19）。扩展的追加与读取 L2，先只对编译模块开放（修订第 4 条的 `Host` 方法）；插件包的线上格式（`POST /host/v1/audit`、`GET /host/v1/audit`）等第一个要用它的包有需求时再冻结，同 ADR 0081 的实施顺序。扩展不能改变核心记录什么，也不能拒绝一次写入。
- 准则（ADR 0084 决策 3）：
  1. 现在不是 L1，第 2、3 步收敛到一个辅助函数与一份路由覆盖；
  2. 核心审计什么不随站点变化，停在 L1；保留期随站点变化，是设置，不是扩展；扩展自己的动作随包变化，所以开放追加操作；
  3. `recordAudit` 在写事务里，但只在核心里按主键读一次链头、算一次哈希（约 1 µs）、执行一条插入，不调扩展；拒绝的记录不在请求路径上做 I/O；扩展的追加不在任何核心热路径上；
  4. 不在 GPU 容器或宿主上执行代码，不授予设备；
  5. 不需要真机验证；
  6. 没有编译模块启用审计时行为不变：没有表、标记、路由、命令与保留 id 的变化（修订第 1、6 条）。启用时有四处变化：每个管理写入在写连接上多一条插入；审计插入失败时写入随之失败（同一事务）；`audit` 标记让 server 拒绝降级到不认识它的发布或未启用审计的构建；加长的保留 id 名单生效，id 与核心动作词表的资源名、`auth` 或 `audit` 相同的已安装插件包在启动时以 `PLUGIN_ID_TAKEN` 停用（数据不删，决策 5）。写入的响应在其他方面不变；
  7. 契约成本：核心不加 HTTP 路由、CLI 子命令，也不改数据保留接口（修订原稿）；加的是修订第 4 条的宿主接口。它们的使用方是启用审计的编译模块：写自己的表与效果（`WriteAudited`、`AppendAudit`）、控制台的读取、导出、校验与保留期。`Host.AuditEventsAcrossTenants` 的第一个使用方是编译模块的库外归档（决策 6），随实施的第 6 步一起做；总线主题 `audit_event` 的使用方是之后的实时外送，等它动工时再做。进程内的接口可以随核心改；规范编码与导出格式一经发布就是外部工具依赖的契约，第 1 版不再改，只能加新版本。插件包的线上格式不提前冻结。

## 取舍

- **同一事务，而不是提交后异步写（发件箱、日志、总线）**：异步写在提交与追加之间崩溃就丢，总线还会合并；同一事务让「写了却没记」不可能。代价是每次管理写入在单写连接上多一条插入，以及插入失败（如磁盘满）时写入也失败；磁盘满时写入本来也会失败。
- **主库，而不是像 `ux.db` 那样的独立库**：同一事务要求同一个库，dqlite 也不提供跨库事务。代价是表进入快照与复制，所以有保留期、量的估算与下限。
- **显式参数，而不是上下文里的值**：参数让漏记变成编译错误；代价是管理写入的 Store 方法与中间的服务包（如 `deployment`）的签名都要改一遍。
- **拒绝尽力记录，而不是也做到完整**：要完整就得每个被拒绝的请求一个写事务，一个反复撞 403 的脚本就能占住唯一的写连接。拒绝说明有人试过；成功的写入才改变了状态，完整性留给它。
- **不存参数与前后值，而不是存一份变更明细**：明细会带进密钥并变成 JSON 口袋；对象的状态历史有各自的事件（如实例事件），审计回答的是谁、何时、对什么做了什么。
- **契约测试，而不是数「写入却没调 `recordAudit` 的 Store 方法」的预算**：静态计数看不出一个处理函数在某个分支上调了不带事件的方法，也看不出对象 id 记错；按路由让写入成功再查表，证明的是行为。代价是每条写路由一个用例，`audit_routes_pending` 让这件事可以分批做完。
- **一条全局链，而不是每个租户一条**：每个租户一条链能让租户管理员自己校验、让租户的导出单独可校验；代价是每个租户一个链头（要一个以 `tenant_id` 打头、按 `id` 的索引），拒绝记录与锚点要先定属于哪条链，校验与锚点各有多处起点。单一写连接本来就给出了全序，一条链只有一个起点、每批修剪一个锚点，删掉任何租户的任何一行都会被发现。租户管理员因此不能单独校验，所需的保证来自平台管理员的校验与扩展外送的副本。集群里也不按成员分链：只有主节点写。
- **在写事务里算哈希，而不是由后台事后补链**：事后补链之前的行没有保护，还要第二次写；写事务里只多约 1 µs 与一次按主键的读，集群里多一次到本机数据库进程的往返，由 churn 用例量出来。
- **不带密钥的链，而不是 HMAC**：核心能用的密钥与库在同一台机器上，能改库的人多半也读得到它，HMAC 只让伪造多一步。把链钉住的是库外的链头与副本，那是导出与扩展的签名、外送（ADR 0071 决策 19）；核心保证链本身与可校验的导出。
- **锚点在链上，而不是另一张表**：锚点自己受链保护，删掉或改掉一个锚点也会被发现；代价是每批修剪多一行（约 0.5%），锚点日后随保留期被修剪。
- **记录来源地址，而不是只记账号**：没有地址，一次带着账号的写入说不出是哪台机器发的，这正是排查事故时缺的那一项。地址是个人数据，所以只记解析出的一个地址（经代理时另记 socket 对端），不记转发头的整条链，与其余列一样按 `audit_days` 修剪、按调用方限定读取范围，不另存一份，也没有更长的保留期。行进了链就不能改写，所以一个地址不能提前抹掉，只能随保留期修剪；这也是保留期有上限、可以调短的原因之一。

## 实施状态

未实施。本 ADR 不新增表种类，所以不等 ADR 0084 的第 1、2 步；它依赖 ADR 0094 第 1 步的租户句柄（已实施），以及 ADR 0101 为每条核心路由定下的动作。顺序：

1. 表与迁移：`audit_events` 与七个索引，含来源与凭证的三列、保留天数新旧值的两列和哈希链的四列，同一事务写核心标记 `audit`（版本 1）并加进 `compat.CoreMarkers`；链：规范编码第 1 版（黄金文件钉住一行固定数据的编码字节与哈希）、唯一的带链插入函数、store 里的校验函数；契约测试证明改动、删除与调换中间的一行都在那一行被发现（`AUDIT_CHAIN_BROKEN` 的 `id` 正确），回滚的事务不在链上留下任何东西，拒绝记录的批量写入接在同一条链上；迁移测试覆盖结果 schema、重复打开幂等、中途注入失败时步骤与标记一起回滚，另测不认识标记的构建拒绝启动；实体加进 ADR 0094 决策 9 的清单与 `store_entities_without_ownership` 的代码清单；每种列表查询与修剪的 `EXPLAIN QUERY PLAN` 测试。
2. `store.Audit`、`recordAudit` 与请求内的记号；api 从 `identity`、路由动作、请求 id、客户端地址与凭证引用构造它的辅助函数；地址取自 `auth.ProxyTrust.ClientAddr` 与 `auth.PeerAddr`，凭证引用取自 `identity.credentialRef`，与访问日志相同（终端会话的 `ClientIP` 仍记 socket 对端，hub 的 `agentRemote` 不变）；测试：经 `TrustedProxies` 里列出的代理的请求记下转发来的客户端地址并在 `peer_addr` 记代理，经没有列出的代理的请求记 socket 对端、忽略它送来的转发头，直连的请求 `peer_addr` 为空，租户范围的读取不带 `peer_addr`；一次写入的 `credential_ref` 等于它的会话的 `auth.sign_in` 事件的，平台令牌与 API key 的引用是各自的前缀，事件的 `client_addr`、`peer_addr` 与 `credential_ref` 等于同一请求的访问日志行的 `client_addr`、`peer_addr` 与 `credential`，任何一列都不出现令牌或令牌哈希；审计中间件的写入器经 `productErrorNoter` 拿到产品码，访问日志照样在请求行上记下它；请求 id 跨重启唯一（两次启动的 id 不重复）；`on_behalf_of` 的取值，其中助手与 MCP 各经 `change_api` 发出一个写入，各记一条 `ok`，`on_behalf_of` 分别为 `assistant` 与 `mcp`，`client_addr`、`peer_addr` 与外层请求相同，客户端自带的请求头改不了它。
3. 逐路由覆盖：按路由组给管理写入的 Store 方法与服务包加上 `store.Audit`；契约测试 `TestEveryWriteRouteAppendsAuditEvent` 与封闭清单 `auditAfterEffect`、`auditNoEffect`（每条写明理由）；预算 `audit_routes_pending` 登记进 `scripts/arch-constraints.txt`，只减不增，到 0 为止；`host.accounts` 各操作（含 ADR 0100 的锁定与解锁）带上 `store.Audit`，契约测试 `TestHostAccountOperationsAppendAuditEvents`；永不记录的事实由测试守住：路由覆盖测试在请求体、查询串与请求头里放一个哨兵值，`host.accounts` 的测试用一个哨兵 subject，断言它不出现在任何一行的任何一列里，也不出现在导出里；按 `CLAUDE.md` 的规模规则加一个机群 churn 用例（`GPUWORKS_FLEET_NODES=200`，调度中心的自动化作用于大量部署），对比带审计与不带审计时 server 的 CPU 秒数；另测 200 条的批量带上审计行之后写锁时间仍在 `docs/dev/batch-operations.md` 的目标之内。
4. 拒绝与失败：中间件、有上限的队列、按操作者限速、指标 `gpuworks_audit_dropped_total`；账号事件与 `system` 事件；补记路由级事件、「什么都没改」与客户端已离开时不补 `ok` 的测试；中断 `COMMIT` 的测试（`failed` 行带 `CLUSTER_WRITE_OUTCOME_UNKNOWN`，拒绝记录不重复）。
5. 保留期：独立设置键 `store.SettingAuditRetentionDays`（`"audit_retention_days"`，不改写社区 `store.SettingDataRetention` 与 `GET /api/v1/data-retention/status`）、仅 leader 运行的 `opsstats.Service.RunUsageMaintenance` 修剪（分批、上下文结束即停、读走读连接池的测试）与每批的锚点行、`Host.AuditRetention` / `Host.SetAuditRetention`（含行数与估算大小）；大小上限（修订第 7 条的问题定下之后）与决策 8 的测量表和备份恢复验收；测试时钟一度超前后改正、正在超前、落后、任期开始时落后而后向前校正（修剪暂停，24 小时后继续）与主机挂起过（不暂停）五种情况，长修剪期间统计刷写照常进行，以及 `audit.retention_set` 与设置同事务；契约测试证明修剪之后从起点锚点的校验照样通过，已被改动的行修剪后锚点记 `failed`，删掉或改掉锚点、或者删掉锚点之后剩下的第一行，都会被发现。
6. 读取面、宿主契约与离线校验：租户句柄与 `AuditEventsAcrossTenants`；总线主题 `audit_event` 与 `AuditEventChangeOf` 等实时外送动工时再做；编译模块宿主接口 `Host.AuditEvents`（租户范围倒序分页，剥离链列与 `peer_addr`，`auth.Secretbox` 加密游标）、`Host.QueryAuditEventsPlatform`（平台管理员倒序分页，支持全部租户或 `tenant_id`，支持 `client_addr`/`credential_ref` 过滤并含 `peer_addr`；它与带筛选的 `Host.ExportAuditEvents` 按动作或对象过滤而不带 `tenant_id` 时，都以 `FIELD_INVALID` 拒绝）、`Host.AuditEventsAcrossTenants`（跨租户按 `id` 升序分页，带链列）、`Host.VerifyAuditChain`、`Host.ExportAuditEvents`（支持可选筛选参数流式导出；平台管理员无额外筛选的时间段导出交给独立校验器通过；前一段的 `to_id` 等于后一段的 `from_id` 时相邻两段首尾相接，延迟写入的拒绝记录落在段界上时，两者的差别能看出来；链中间有一行盖着几年后的时刻时，导出到现在仍含直到链头的每一行；决策 10 的两行例子里，每端漏掉的正是所说的那一行；中途切断的导出没有汇总记录；租户管理员导出仅含本租户且不含链列与 `peer_addr`）、`ExtensionTables.WriteAudited`、`Host.AppendAudit`、`Host.MarkAuditUnchanged` 以及 `api.RouteSpec` 受控审计豁免；在 `internal/testenv/extmodule` 的契约测试中覆盖动作与 `object_kind` 的非自有前缀拒绝、审计启用与未启用两种构建、无 `audit.read`/`audit.verify` 拒绝、自审计去重（含 `VerifyAuditChain` 返回 `broken` 时记 `failed` 且不补写重复 2xx `ok` 事件），以及 `WriteAudited` 返回空的事件清单或调用 `MarkAuditUnchanged` 之后，2xx 不留任何行，而同一请求已记录的事件不受影响。离线维护接口 `cli.Env.ReadMaintenanceStore` 与 `(*store.Store).VerifyAuditChain`（单机 SQLite 停机与运行中各测一次，单机副本库运行中按 ADR 0107 由 `server.lock` 拒绝，输出含最旧剩余行与起点锚点的 `at`；校验与导出的页间、锚点与第一行的读取之间各注入一次修剪）。镜像模式 `cli.Env.ReadClusterBackupStore`，用 `app.BackupCluster` 写出的归档测试：没有 server 在运行时校验通过，链头与备份时相同，归档不变，临时目录已删；镜像中间一行被改过（清单的摘要随之重算）时在那一行报 `AUDIT_CHAIN_BROKEN`；归档与清单不符时在打开镜像之前拒绝；标记过新、构建未启用审计、镜像不带标记，分别以 `PLUGIN_STATE_TOO_NEW`、`AUDIT_REQUIRED`、`AUDIT_NOT_ENABLED` 拒绝。插件包的 `POST /host/v1/audit` 与 `GET /host/v1/audit` 等第一个要用它的包，届时加对假插件进程的契约测试（另含过期的请求 id）。
7. 文档：`docs/reference/api.md`（按 2026-12-20 修订，核心不直接暴露 HTTP 审计路由，文档改记核心宿主契约与 `audit` 标记）、`docs/how-to/upgrade-and-compatibility.md` 的升级说明写明启用的构建上的行为变化（每个管理写入多一条插入、审计插入失败时写入失败、`audit` 标记拒绝降级到不认识它的发布或未启用审计的构建、id 在加长的保留名单上的已安装插件包在启动时以 `PLUGIN_ID_TAKEN` 停用）、`docs/dev/extensions.md`（`app.AuditStoreUser`、`ExtensionTables.WriteAudited`、`Host.AppendAudit`、`Host.MarkAuditUnchanged`、`Host.AuditEvents`、`Host.QueryAuditEventsPlatform`、`Host.AuditEventsAcrossTenants`、`Host.VerifyAuditChain`、`Host.ExportAuditEvents`、`Host.AuditRetention`/`SetAuditRetention`、`api.RouteSpec` 审计豁免、`cli.Env.ReadMaintenanceStore`、`cli.Env.ReadClusterBackupStore`）、`plugin-protocol.md`（保留 id 清单更新）；导出格式与规范编码写进参考文档；`CLAUDE.md` 写入封闭的后端不变量审计豁免规范与新增机器协议命名空间边界；`docs/dev/batch-operations.md`（同步批量不再「不为审计新增持久化」，改为逐条审计行）；ADR 0101 的词汇表加入 `audit.retention_set`，只用于审计的动作码加入 `audit.restore`；新码 `AUDIT_ACTION_NOT_OWNED`、`AUDIT_OBJECT_KIND_NOT_OWNED`、`AUDIT_REQUEST_UNKNOWN`、`AUDIT_CHAIN_BROKEN`、`AUDIT_REQUIRED`、`AUDIT_NOT_ENABLED`、`AUDIT_TRIM_PAUSED` 的 en/zh 文案；`CONTEXT.md` 的术语。

## 修订（2026-12-20）：由编译模块按需启用的核心审计底座

按 2026-12-20 产品边界决定，本 ADR 保持核心同事务写入、全局 SHA-256 哈希链、租户隔离与机密防泄漏的全部机制，但将其产品暴露面修订为 **仅由编译模块（T1）在单独构建的 server 中按需激活的内核底座**（修订原决策 1、3、4、5、6、7、10 及「扩展等级」）：

1. **社区零值构建保持惰性，不暴露开关与产品面，并明确定义 `AUDIT_REQUIRED`**：
   - 社区构建（`cli.Options{}` 零值，无编译模块）不启用审计：不执行 `audit_events` 迁移、不写入核心标记 `audit=1`、不挂载 `/api/v1/audit-events*` 路由、不提供 `gpuworks audit verify` 子命令、不在控制台显示审计页面、也不提供配置文件或命令行开关。
   - 在 `app.Module` 上新增编译期可选接口 `app.AuditStoreUser`（与 `app.Migrator` 同级），由 `app.AuditEnabled(ext)` 在 `store.Open` 阶段静态判定并传入 `store.OpenOptions.Audit`；只有在编译进实现了该接口的模块时，核心才迁移 `audit_events`、写入核心标记 `audit=1`、在核心写事务中执行 `recordAudit`、启动拒绝/失败有界队列并在 leader 上执行保留期修剪。
   - **Fail-closed 启动守卫与 `AUDIT_REQUIRED` 产品码（ADR 0067）**：
     - 产品码 `AUDIT_REQUIRED` 带类型化参数 `{"marker": "audit", "stored_version": <int>}`。
     - 与 `PLUGIN_STATE_TOO_NEW` 的语义分工：当构建不认识 `audit` 标记或所支持的 `audit` 标记版本低于库内版本（`stored_version > supported_version`）时，返回 `PLUGIN_STATE_TOO_NEW`；当构建认识 `audit` 标记但当前构建未启用审计（`auditEnabled == false`）而库内存在 `audit >= 1` 时，返回 `AUDIT_REQUIRED`，明确指示该数据库必须由启用审计的构建打开，绝不静默跳过审计写入。
     - 先读标记：打开连接后先读 `audit` 标记，再做任何 schema 比较、迁移（含命名空间迁移）或默认值写入，被拒绝的打开不改任何表与行。否则 SQLite 的 `store.Open` 会先迁移、写默认值，副本库的 `checkKnownSchema` 会先报没有产品码的「schema 过新」。已加入的成员在 `classifyJoinedSchemaClass` 里判断：`AdoptExtensionSchemas` 在分类成功之后才运行，太晚。`OpenRuntimeWith`、`OpenMaintenance`、备份恢复、SQLite 转换、`compat.CheckStartup` 与 `gpuworks plugin compat` 返回同样的码。每条路径都有测试，断言码，并断言 `schema_migrations` 与其余各表不变。

2. **可选核心表与标记接入全部单源迁移、集群升级、恢复、兼容性与 CLI 路径**：
   - 规则：生产代码只有一个以 `auditEnabled` 为参数的取用函数可以读包级的 `migrations` 列表，由测试扫描源码守护，不靠手列的清单。`auditEnabled` 由此接入全部 schema 盘点、升级、恢复与转换路径，今天主要是：
     - **集群与已加入成员 schema 检查**：`store/cluster_upgrade.go`（`positionOf`、`begin`、`migrate`、`pendingSchemaMigrations`、`ClusterUpgradeStatus`）、`store/cluster_compatibility.go`（`checkCurrentSchema`）、`store/legacy_expanded_compatibility.go`（`classifyJoinedSchemaClass`）、`store/replicated.go`（`InitializeSchema`、`checkKnownSchema`）、`store/maintenance_migrate.go`（`migrateSchemaOffline`）、`store/cluster_upgrade_session_dqlite.go` 与 `app/joined_classification.go`（`SetClusterUpgradeExtensions`）、`store/single_member_observation_dqlite.go` 与 `app/single_member_observation.go`（`SingleMemberObservation`）、`store/migration_markers.go`（`SchemaInventoryOf`）、`store/runtime_options.go`（`AdoptExtensionSchemas`）；
     - **备份恢复与 SQLite 转换**：`store/restore_image.go`（`validateRestoreImageMigrations`）及其集群入口 `app.RestoreClusterMember`（从 `cfg.Extensions` 经 `app.AuditEnabled` 得出 `auditEnabled`，所以调用它的恢复命令必须把构建的 `Extensions` 填进 `Config`；用默认配置调用时，带审计的备份以 `AUDIT_REQUIRED` 被拒绝）、`store/import_sqlite_schema.go`（`validateSQLiteImportMigrations`）、`store/runtime_conversion_dqlite.go`（`InspectRuntimeSQLite`、`ConvertRuntimeSQLite`、`OpenRuntimeForMigration`）、`store/import_runtime_dqlite.go`（`ImportRuntimeSQLite`）、`store/migration_snapshot.go`（进程级空库快照缓存按 `auditEnabled` 分桶）；
     - **集群初始化、地址启用与加入**：它们都会走到 `checkCurrentSchema`，今天都没有把扩展的信息传给它。`app.InitializeEnrollmentWithTier`（经 `store.OpenExistingRuntime`）、`app.ActivateDatabaseAddress`（经 `CheckClusterCompatibility`），以及成员的加入与已加入成员的重新打开（经 `store.OpenJoinedMemberStore` 与 `store.OpenOwnedJoinedMemberStore`；不接收 `Config` 的步骤由加入会话带上这个值），都与 `app.RestoreClusterMember` 一样从 `cfg.Extensions` 得出 `auditEnabled`，所以调用它们的命令也必须把构建的 `Extensions` 填进 `Config`；
     - **远端读取**：`store.ReadRemoteClusterDiscovery`、`store.ReadRemoteClusterMaterials` 与 `store.ReadRemoteMaterialProgress` 都经 `readClosedClusterDiscovery` 走到 `classifyJoinedSchemaClass`，而它们是包级函数，没有 `Config`、Store 或加入会话。所以三者都以显式参数接收 `auditEnabled`，由调用方用 `app.AuditEnabled` 从构建的 `Extensions` 得出；对 `audit=1` 的库传入「未启用」，以 `AUDIT_REQUIRED` 被拒绝；
     - **集群备份不需要 `auditEnabled`**：`app.BackupCluster` 所用的 `store.OpenDatabaseImage` 只读、不检查 schema，也不因 `audit` 标记拒绝：备份原样复制镜像，所以用默认的 `Config` 也能成功；
     - **兼容性与降级守卫**：`compat.CoreMarkers()`、`compat.CheckStartup()` 与 `gpuworks plugin compat` 参数化 `auditEnabled`（避免社区构建对 `audit=1` 库误报 `OK()` 而 `store.Open` fail-closed；按第 1 条区分报告 `AUDIT_REQUIRED` 与 `PLUGIN_STATE_TOO_NEW`）；`datafloor.CheckRelease()` 在库内存在 `audit >= 1` 时拒绝降级到 `< v26.12.0` 的发布：这是自己会拒绝未知标记的最旧发布。它的拒绝对 `audit` 标记另有文案，不沿用多租户的理由，`needs` 给第一个认识 `audit` 的发布（发布时填入）；从 v26.12.0 到那个发布之间的版本能通过这项检查，但拒绝启动：SQLite 上是 `PLUGIN_STATE_TOO_NEW`，副本库上是不带产品码的 schema 版本错误（决策 1）；升级说明把这几种都写明；
     - **CLI 迁移盘点**：`gpuworks database-migrations` 与兼容命令 `gpuworks database-migration` 均按 `auditEnabled` 输出一致的核心迁移步序与最高版本号。
   - 为核心审计迁移步序配齐只增不改契约测试，确保单机迁移、备份恢复、SQLite 转副本库与三节点滚动升级都能准确识别增量与回滚边界；另有测试在 `audit=1` 时备份集群、再经 `app.RestoreClusterMember` 恢复，恢复后有一条 `audit.restore`，校验通过。`audit=1` 时的集群初始化、地址启用、加入、三个远端读取函数，以及用默认 `Config` 做的备份也各有测试。恢复标记文件的测试（决策 9）：回滚到没有审计的 SQLite 备份，再分别经 server 启动、转换步骤、启动之前先运行 `migrate` 三种方式升级，库里都没有 `audit.restore`；恢复带审计的备份，启动之前先运行 `reset-password`，`audit.restore` 排在改密码的事件之前，对象是恢复出的最后一行；带审计且不缺迁移的 SQLite 备份经转换后，恰有一条 `audit.restore`；在提交与删除标记文件之间崩溃，再打开后仍只有一条；恢复在换库之后中断，标记文件仍在。

3. **保留期键隔离与仅 leader 修剪（修订决策 6）**：
   - 保留天数（默认 180 天，硬边界 30–1825 天；另有决策 6 的大小上限，到达时是否提前删除见第 7 条）持久化在独立设置键 `store.SettingAuditRetentionDays`（`"audit_retention_days"`），绝不混入 `store.SettingDataRetention` JSON（避免社区 `PUT /api/v1/data-retention` 整对象覆写时误覆盖 `audit_days`），并同 `SettingDataRetention` 一样禁止经通用设置接口直接读写。
   - 社区 `PUT /api/v1/data-retention` 与 `GET /api/v1/data-retention/status` 保持原样零变化；审计保留天数以及 `audit_events` 表的行数与估算大小由 `Host.AuditRetention` / `Host.SetAuditRetention` 向编译模块提供。
   - 分批修剪（每批至多 200 行、读走读连接池、同事务追加 `audit.trim` 锚点行）严格挂在仅 leader 运行的 `opsstats.Service.RunUsageMaintenance`（`usageKick`），绝不挂到每成员运行的 `Service.Run`（`kick`）。这个循环同时做用量日汇总与统计刷写，所以每轮修剪有固定的时间上限，到时就让出，剩下的由紧接着触发的下一轮继续：按实例事件表实测的每秒约 4000 行，积压几百万行要删很久。

4. **T1 编译模块宿主契约、自审计去重、路由豁免与只读离线取证（修订决策 3、5、7、10）**：
   - **宿主读写、校验与导出契约**（均由 `internal/testenv/extmodule` 契约测试守卫）：
     - `ExtensionTables.WriteAudited`（模块表写入与 `audit_events` 同事务原子提交）与 `Host.AppendAudit`（供无 `Host.Tables()` 或非数据库操作的模块追加扩展审计事件；结果可以是 `ok`，或带码的 `refused`、`failed`）。两者都把请求标为已记录。`WriteAudited` 的回调返回要追加的事件；返回空清单表示这个事务什么都没改，不写事件，并把请求标为「什么都没改」（决策 3），这样只有在事务里才能看出的重复提交也不会记成 `ok`。不经 `WriteAudited` 就知道没有变化的模块调用 `Host.MarkAuditUnchanged(ctx)`，作用相同。带这个记号的请求回答 2xx 时不补 `ok`；它不覆盖「已记录」。模块已记下 `refused` 或 `failed` 时，中间件不再为同一响应另记一条；
     - 审计未启用时（没有编译模块实现 `app.AuditStoreUser`，表不存在）：`WriteAudited` 与 `Write` 一样执行，`AppendAudit` 成功返回而不存，两者照样检查动作与 `object_kind` 的前缀，`MarkAuditUnchanged` 什么都不做；读取、导出、校验与保留期的方法返回 `AUDIT_NOT_ENABLED`。所以别的模块不必知道审计是否启用；
     - `Host.AuditEvents`：租户范围过滤与按 `(at, id)` 倒序分页读（限定调用方请求的租户、校验 `audit.read`、剥离链列与 `peer_addr`、`auth.Secretbox` 加密游标）；
     - `Host.QueryAuditEventsPlatform`：平台管理员过滤与按 `(at, id)` 倒序分页读（限定平台管理员与 `audit.read`、支持全部租户或按 `tenant_id` 收窄、支持 `client_addr` 与 `credential_ref` 过滤并返回 `peer_addr`；按动作或对象过滤必须带 `tenant_id`，否则以 `FIELD_INVALID` 拒绝，见决策 7、8）；
     - `Host.AuditEventsAcrossTenants`：特权跨租户按 `id` 升序分页读（带 `id`、`hash_version`、`prev_hash`、`hash` 链列），专供无调用请求的后台归档、签名、外送按游标追尾，不用于控制台倒序检索；
     - `Host.ExportAuditEvents`：流式导出事件行，同时支持可选筛选参数（与 `Host.AuditEvents`/`Host.QueryAuditEventsPlatform` 过滤维度一致，便于编译模块渲染 NDJSON 或 CSV 等表格格式；平台管理员按动作或对象筛选同样必须带 `tenant_id`，否则以 `FIELD_INVALID` 拒绝）以及无额外筛选的时间段导出，即决策 10 的按 `id` 升序、一段连续的 `id`，`(at, id)` 只用来找两端（平台管理员全租户含链列可独立校验、`to_id` 与 `from_id` 一致时相邻区间首尾相接，带筛选的与表格格式的导出不能校验；租户管理员仅本租户且剥离链列与 `peer_addr`），均校验 `audit.read`；
     - `Host.VerifyAuditChain`（校验 `audit.verify`，平台管理员分段校验）；`Host.AuditRetention`（与 `Host.QueryAuditEventsPlatform` 相同：平台管理员且有 `audit.read`；返回保留天数、行数、估算大小、最旧一行的 `at` 与修剪暂停的原因）与 `Host.SetAuditRetention`（校验新动作 `audit.retention_set`：平台范围、管理员级；在一个事务里写设置并追加同名动作的事件，对象为 `object_kind` `setting`、`object_id` `audit_retention_days`，带新旧天数；值没有变就不写事件）；总线主题 `store.AuditEventTopic` / `store.AuditEventChangeOf` 等实时外送动工时再加。
   - **自审计去重**：`Host.VerifyAuditChain`（包括 HTTP 200 返回 `broken: true` 时记 `audit.verify` `result=failed` `code=AUDIT_CHAIN_BROKEN`）、`Host.ExportAuditEvents`（记 `audit.read` `ok`/`failed`）与 `Host.SetAuditRetention`（记 `audit.retention_set`）在追加核心权威审计事件后标记当前请求的 `store.Audit` 已记账，核心扩展路由中间件据此不补写重复的 2xx 兜底 `ok` 事件。
   - **基于后端不变量的扩展路由封闭审计豁免（`api.RouteSpec`）**：在 `api.RouteSpec` 新增封闭枚举字段 `AuditExempt`，只允许声明基于后端行为不变量的封闭类别（`ReadOnlyComputePost`：零数据库写入且零远端节点/SSH/外部凭据访问的纯本地只读计算；`AuditedSessionChunk`：归属于已审计父会话的高频字节分片上传）。命中豁免时，核心中间件仅跳过 2xx 路由级兜底 `ok` 事件，仍按决策 3 记录 4xx/5xx 拒绝与失败；凡动用凭据或访问远端节点的路由绝不可豁免；未声明的枚举值在路由注册与契约测试阶段拒绝，且每条豁免路由须在路由盘点测试中登记类别与理由。
   - **离线维护取证校验（对齐 ADR 0107 决策 2）**：在 `cli.Env` 新增只读维护开库辅助 `ReadMaintenanceStore` 与窄方法 `(*store.Store).VerifyAuditChain(...)`，供编译模块经 `cli.Options.Commands` 注册的离线校验子命令使用。在单机 SQLite 上以只读模式打开（停机或与运行中 WAL server 并存）；在单机副本库（`linux && dqlite`）上按 ADR 0107 决策 2 经 `server.lock`、运行时租约与辅助进程降权打开（运行中由 `server.lock` 拒绝）；此处「只读」指不执行待跑 schema 迁移、不写入任何业务数据（副本库打开时 dqlite 底层仍会写入 Raft 元数据）。集群成员的数据目录不在 `ReadMaintenanceStore` 的范围内：集群在运行中的 server 上经 `Host.VerifyAuditChain` 校验，或用下面的镜像模式离线校验。
   - **镜像模式：离线校验集群备份归档（产品负责人 2026-12-22 决定采用）**：`cli.Env` 新增 `ReadClusterBackupStore`，接收归档路径，不需要数据目录、`server.lock` 与租约。它先按清单核对整份归档（同 `app.InspectClusterBackup`），只把其中的数据库镜像写进私有的临时目录（关闭时删除），经 `store.OpenDatabaseImage` 只读打开，不迁移也不比较 schema 版本，再由同一个 `VerifyAuditChain` 校验；结论只到备份那一刻的链头。读任何审计行之前先查镜像里的 `audit` 标记：版本过新与构建未启用审计时按第 1 条返回 `PLUGIN_STATE_TOO_NEW` 与 `AUDIT_REQUIRED`；镜像不带这个标记就没有链可校验，返回 `AUDIT_NOT_ENABLED`，不当作通过。这项检查属于镜像模式，不放进 `store.OpenDatabaseImage`，因为集群备份也用它（第 2 条）。
   - 保留扩展 ID 清单（`ReservedIDs`）纳入 ADR 0101 动作词表全部资源名以及 `auth`、`audit`，编译模块启动与插件安装共用同一份校验。加长的名单只在审计启用的构建里生效；未启用时仍只保留编译模块的名字，所以已安装的包不会因升级被停用。

5. **代码基线更新、后端不变量封闭豁免规范与新增路由定案（2026-12-21 核实）**：
   - 核心生产代码写事务已由原稿时的 ~195 处增至 **257 处 `Transaction(`（139 个文件）**，`/api/v1/` 非 GET 路由为 **276 条**，另加 `batch/v1.go` 的 4 条 `/v1` 写路由，以及单独的路由器 `api.ClusterEnrollmentRouter` 上的 5 条集群成员写路由（见下面的定案），共 285 条；逐路由覆盖通过 `audit_routes_pending` 按业务域分批清零。
   - **后端不变量封闭豁免规范（由 Go 枚举 + `TestEveryWriteRouteAppendsAuditEvent` 强制守卫，并同步写入 `CLAUDE.md`）**：
     - **硬不变量（绝不可豁免）**：任何非 GET 路由只要**修改持久化数据库状态**（只延长调用方自己会话的到期时间除外，见第 6 类）、**动用存储或传入的凭据**、或**触碰受管/远端节点**，一律必须审计，绝不以调用方来自 UI 或调用频次高为由跳过（即便不属于人类会话认证）。
     - 非 GET 路由仅可声明以下六类封闭、可机械验证的后端类别跳过审计（新增路由或类别均需显式评审）：
       1. `ProbeOrHealth`：健康/探活检查（`GET /healthz`、`GET /api/v1/readyz`、`GET /api/v1/entry-proof`；`POST /api/v1/updates/prefetch` 仅在迁入后端后台预热前临时过渡）；
       2. `ReadOnlyComputePost`：因入参为复杂 JSON 或不宜进 URL 的敏感内容而用 POST，且经 `TestReadRoutesSendNothing` 同类测试证明**零数据库写入且零远端 SSH/节点/凭据/HTTP 外联**的纯本地只读计算（核心全部 8 条：`POST /api/v1/evaluate`、`POST /api/v1/inference-templates/evaluate`、`POST /api/v1/networks/{id}/tests/estimate`、`POST /api/v1/agent-upgrades/preview`、`POST /api/v1/agent-upgrades/{id}/continue-preview`、`POST /api/v1/deployments/{id}/units/suggest`、`POST /api/v1/kube/precheck`、`POST /api/v1/server/outbound-policy/check`，以及 `POST /api/v1/mcp` 外层信封）；
       3. `DataPlaneOrInference`：高吞吐推理/数据面流量（归 ADR 0103 计量：`/v1/*` 推理、`/serve/*`、`/api/v1/playground/v1/*`、`POST /api/v1/ai/ask` 外层信封）；
       4. `AuditedSessionChunk`：绑定到已审计父会话（创建/完成/取消均已审计）的高频字节分片上传；
       5. `AgentTelemetryCallback`：不写入持久化控制面实体的机器遥测回调（`GET /api/v1/agent/connect`、`POST /api/v1/kube/conflict`、`POST /api/v1/slurm/gpu-nodes`）；
       6. `SessionKeepAlive`：只有 `POST /api/v1/auth/activity`，它只更新调用方自己会话的到期时间。
     - 类别之外的窄跳过也只有下面定案里写明的四处，与类别登记在同一份封闭清单里：5 条退役的 `410` 路由、`?dry_run=1` 预览、`created == false` 的重复入网、集群证书的重新领取。
     - **命名空间边界**：今后新增的 Agent 或机器协议 HTTP 端点禁止再挂载到 `/api/v1/*` 下（改走 `/_agent/*`、已有 `/_cluster/*` 或 `/_member/*`）；既有已发版 `/api/v1/{agent,kube,slurm}/*` 路径的兼容双挂迁移与 `POST /api/v1/updates/prefetch` 的后端化下线作为独立向后兼容清理项推进，避免破坏存量滚动升级。
   - **逐条定案（取代原“步骤 3 再定性”的表述）**：
     - **`POST /api/v1/kube/enroll` 与 `POST /api/v1/slurm/enroll`**：`Store.EnrollKubeNode` 与 `Store.EnrollSlurmNode` 在首次入网时向 `nodes` 表插入持久化受管节点并签发 `NodeToken`；为防节点重启幂等重调（`created == false`）产生噪声风暴，在事务内**严格仅当 `created == true` 时同事务追加审计事件**。为此在决策 1 新增 `actor_kind = "enrollment_token"`（允许携带 `client_addr`、`peer_addr`、`request_id`，`tenant_id = DefaultTenantID`，`actor_user_id` 为空，`actor_name = cluster.Name`，`action = "nodes.enroll"`，`object_kind = "node"`，`object_id = node.UUID`），绝不记录 `req.Token` 或 `NodeToken`（由哨兵测试守卫）。已知取舍：`created == false` 时接口会返回该节点既有 `NodeToken` 但不追加审计链行，相关请求仍保留在访问日志与服务日志中；如需覆盖重复领取凭据，后续可按节点限频追加。
     - **集群成员路由（`api.ClusterEnrollmentRouter`，`api/cluster_enrollment.go`）**：它不经 `managementAuth`，也不在 `fullRouteInventory` 里，所以覆盖测试把它（设上 `Membership`）作为单独的路由来源遍历。
       - `POST /api/v1/cluster/invitations`、`/cluster/members/remove` 与 `/cluster/members/replace`：操作者是会话，动作 `server.configure`，租户为默认租户。邀请与写入同事务，对象为 `cluster_invitation`，`object_id` 是从令牌哈希再派生的短引用（做法同 `auth.SessionRef`），不记令牌或它的哈希。移除与替换先改 Raft 成员再撤销准入，归入 `auditAfterEffect`，对象为 `cluster_member`，`object_id` 是请求点名的成员公钥指纹或成员 id。
       - `POST /api/v1/cluster/enrollment/certificate`：凭邀请令牌认证，没有用户。在 `ClaimClusterInvitationWithReplacement` 的事务里追加：`actor_kind` 为 `enrollment_token`，`actor_name` 为成员地址，`credential_ref` 为上面那个邀请引用（所以能连到签发邀请的事件），动作 `server.configure`，对象为 `cluster_member`，`object_id` 是公钥指纹。认领之前释放同一地址上已过期的准入，与会话的到期清扫一样不记。
       - `POST /api/v1/cluster/enrollment/certificate/recover`：明确排除。它不写库，不认证调用方，只为已准入的公钥重发公开证书，而准入本身已有事件；它用集群的签发密钥，是上面「动用凭据」一条唯一写明的例外。
       - 拒绝：审计中间件挂在三条管理员路由上，位于会话解析之后、动作检查之前（`enrollmentActionWithClock` 今天把两步合在一起，要拆开），规则同决策 3。两条证书路由的拒绝不记，与 401 同理：没有已知的操作者。TLS、查询串与 `Closure` 的检查在中间件之前，它们的拒绝同样不记。
     - **未知用户名登录失败**：沿用决策 4，用户名不对应任何账号的失败登录不写入 `audit_events`（避免把误填进用户名框的密码固化进不可改写哈希链），相关撞库/枚举行为由登录来源 IP 限流（`api/auth_throttle.go`）与 HTTP 访问日志覆盖。
     - **`POST /api/v1/notices/read`**：修订原决策 4，改为纳入正常审计（低频持久写入，无需维护 UI 特例）。
     - **`POST /api/v1/auth/activity`**：归入第 6 类 `SessionKeepAlive`（`managementAuth` 出于空闲超时安全设计刻意不在后台 `GET`/SSE 轮询上续期，改由前端监听真实交互保活；若改为 `GET` 续期将破坏无人值守页签的空闲超时）。
     - **MFA 与显示名**：并入 `AuditOnlyActions()` 并明确动作码：`auth.mfa_sign_in`（`POST /api/v1/auth/login/mfa`）、`auth.mfa_enroll_start`（`POST /api/v1/auth/mfa/totp/enrollment`）、`auth.mfa_enroll_confirm`（`POST /api/v1/auth/mfa/totp`）、`auth.mfa_remove`（`POST /api/v1/auth/mfa/{method}/remove`）与 `auth.display_name`（`PUT /api/v1/auth/display-name`）；其中 `POST /api/v1/auth/mfa/totp/enrollment` 与 `POST /api/v1/auth/mfa/totp` 须纳入哨兵防泄漏测试，确保 TOTP 密钥（`secret`）、`otpauth_uri` 与登记令牌（`token`）绝不出现在任何审计列或导出中。
     - **双模 `?dry_run=1`、退役 `410` 路由与 ADR 0133 对齐**：`PUT /api/v1/deployments/{id}?dry_run=1`（`previewQueries`）预览态由审计中间件跳过 2xx 兜底事件，且禁止新写路由再引入 `?dry_run` 双模查询参数；5 条恒返 `410 Gone` 的退役路由（`PUT /api/v1/nodes/{uuid}/network` 与 4 条 `/api/v1/pull/registry-credentials*`）列入封闭 `auditRetiredRoutes` 清单豁免 2xx 夹具（410 拒绝仍由决策 3 记录）；同步对齐 ADR 0133（`POST /api/v1/ai/ask` 与 `POST /api/v1/mcp` 可经 `rd.mux.ServeHTTP` 分发写请求，外层信封不记，内层目标写路由按同事务审计，且 `api/ai_reader.go` 的 `apiReaderFor` 须把外层解析的 `client_addr` 与 `peer_addr` 经请求上下文交给内层请求，并按入口把 `on_behalf_of` 设为 `assistant` 或 `mcp`）。

6. **对 ADR 0070 与 ADR 0084 的显式取舍说明**：
   - **ADR 0084 准则 3.6**：社区零值构建行为零变化、零表与标记侵入，保留 id 的名单也不变（第 4 条）；显式代价为核心需持续维护 ~257 处写事务的 `store.Audit` 参数与 `TestEveryWriteRouteAppendsAuditEvent` 预算以服务 T1 编译模块。
   - **ADR 0084 决策 6**：读/校验/导出/保留期采用命令式 `Host` 方法而非推送表，因为同事务哈希链追加、百万行级游标分页与加密游标不适合整表替换语义。
   - **ADR 0070 决策 6**：`audit_events` 为无 `ee_` 前缀但按 `app.AuditStoreUser` 按需迁移的核心表，作为无条件核心迁移与 `namespace_migrations` 之间的显式声明例外。

7. **待产品负责人决定的问题**：审计表到达决策 6 的大小上限时怎么办。两种做法都在接近上限时告警，按天数的修剪都照常进行：
   - 做法一（建议）：到达后带锚点从最旧的一行删起。理由是数据库超过 1 GiB 时集群备份失败，影响的是全部数据。代价是库里实际的历史可能短于设置的天数，默认的 180 天也不例外；这时最旧的剩余行比保留天数新，不再说明有人提前删过（决策 9 的对照）。
   - 做法二：只告警，不提前删，并拒绝调长保留期，由管理员处理。历史不会因大小而短于设置的天数；代价是表可以长过上限，直到集群备份失败。
