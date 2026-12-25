# ADR 0153: 访问地址是一条复制的平台设置，核对通过才保存，agent 与控制台收敛到它；入口健康检查按三类回答

日期：2026-12-09，同日按评审修订 · 状态：已接受（产品负责人 2026-12-17；产品决定已于 2026-12-09 定：问题 1–8 全部采纳推荐；评审中提出的明文入口问题同日定为「只迁本来就走明文的 agent」，见「产品决定」第 9 条）。修订 [ADR 0025](0025-server-holds-no-external-address.md) 决策 1、2 与「后果」第 2 条，修订 [ADR 0051](0051-agent-launch-configuration-file.md) 决策 2，修订 [ADR 0109](0109-member-serving-state.md) 决策 4（路径表加一行）、决策 10（参考入口的健康检查）与决策 14（业务库读取失败时的 503 带拒绝代码）。企业版的入口工具（keepalived 的生成与下发、控制台扩容）见企业版 ADR 0046 的 2026-12-09 修订。

## 背景

控制面集群的客户端（agent、控制台、`/v1` 推理调用方）只应访问一个稳定入口：已有的高可用负载均衡，或落在成员上的 keepalived VIP（[控制面集群的行为与边界](../explanation/control-plane-cluster.md)）。成员地址不是受支持的入口。今天产品里没有「访问地址」这个事实：

- **没有地方存它。** [ADR 0025](0025-server-holds-no-external-address.md) 删掉了设置页的「访问入口」，规定 server 不存储、不推断自己的对外地址，地址由拿到它的一方给出。当时要解决的是四个互相冲突的隐式来源与推断（请求 `Host`、`public_url`、出口网卡兜底）。企业版控制台扩容的「扩容后的访问地址（选填）」只做一次连通性检查：请求该地址的 `/healthz`，任何 200 都算「可访问」，不入库、不改 agent；所以别的服务的 `/healthz` 也会被判为本平台。
- **agent 只认安装时写下的地址。** `gpuworks-agent.conf` 的 `SERVER` 由 `gpuworks-agent configure` 写一次，它是唯一的写入方（[ADR 0051](0051-agent-launch-configuration-file.md) 决策 2）。server 记录的节点 `server_url` 只用于显示、SSH 恢复和重装命令，改它不改节点。agent 在 hello 里报告自己拨的地址，server 只在节点详情里提示管理员采用，不自己采用：任何持有节点令牌的人都能报告任意地址。ADR 0025「后果」第 2 条写明换入口后已装节点不会自动跟着变。
- **控制台用浏览器地址预填。** 添加节点、云实例安装、Kubernetes 与 Slurm 条目表单、API 密钥页的网关地址、部署示例、MCP 都用 `window.location.origin`（ADR 0025 决策 2）。管理员经成员 1 的地址打开控制台，生成的安装命令和网关示例就指向成员 1。
- **单机扩成三成员之后入口仍是成员 1**（企业版 ADR 0044 决策 11）：数据已三副本，但成员 1 停机时 agent 与控制台连不上，扩容前接入的 agent 只能逐台重装或手改配置文件。

另外，带迁移的集群升级里，[ADR 0109](0109-member-serving-state.md) 决策 13 让业务从停止到重新开放这一段在每个成员上都回 503 `CLUSTER_UPGRADE_IN_PROGRESS`，readyz 同样回 503。按参考形态只认 readyz 200 的入口在这段时间把所有成员摘掉：参考 HAProxy 入口实测约 24 s 没有可用后端，客户端拿到不带码的断连（GWKS-987）；只认 200 的 keepalived 检查同样会让 VIP 找不到可去的成员。

用户 2026-12-09 要求把访问地址做成产品闭环：把访问地址设为 VIP 时核对 VIP 确实由一台就绪的成员持有、并且回到本集群，agent 与网关的对外地址收敛到它（含存量 agent）；数据库（9001）、成员会话（9002）、加入（9443）仍走成员地址的双向 TLS，从不经 VIP。keepalived 由企业版生成并下发（企业版 ADR 0046）。

## 决策

1. **访问地址是一条复制的平台设置，放在开源核心（产品决定 1）。** 新设置键 `access_address`，值是唯一的具名类型 `store.AccessAddress{URL string}`（整体读写的不透明快照，键常量的注释写明类型；不存任何能推导的事实）。没有这一项表示「未设置」，行为与今天相同。
   - 它是集群范围的事实，所有成员必须看到同一个值，按 [ADR 0120](0120-member-local-data-in-a-cluster.md) 的规则不放在成员本地：`server.yaml`、企业版的 `cluster.yaml` 都不是它的存放处（`cluster.yaml` 只是集群工具的输入）。
   - `// Ownership: platform.`（[ADR 0094](0094-tenant-as-ownership-scope.md) 决策 9）：它描述的是控制面本身，不属于任何租户。
   - 保存的值用节点 `server_url` 的同一个函数规整（`internal/server/provision/install_input.go` 的 `NormalizeInstallServerURL`：`http` 或 `https`、有主机、可带反向代理的路径前缀、去掉末尾的 `/`）。与 agent 报告的拨号地址比较时，两边都经 `proto.NormalizeServerURL`（hub 保存 hello 的 `server_url` 时用的就是它）。
   - 访问地址指向 agent 接入的那个监听功能（`serverconfig.FunctionAgent`）：它的主要用途是 agent 收敛。控制台与网关是否也用它，见决策 7。
   - 核对结果、持有者、钉扎集合、收敛进度都不入库：它们是此刻的观察，由 leader 在内存里维护（决策 3、8）。
   - 单机同样可以设置：放在反向代理或四层负载均衡后面的单机、换了地址的单机，同样需要 agent 收敛到新地址。
   - **与 ADR 0025 的关系（修订其决策 1）。** 0025 删掉的是会互相覆盖的隐式来源与推断。这里只有一个来源，由管理员显式给出，并且保存前由 server 核对它确实回到本平台（决策 3）；server 仍不推断地址，没有设置时一切照旧。API 上收 `server_url` 的地方（创建节点、SSH 纳管、云厂商安装）仍然必填、仍以调用方给的为准。唯一的例外是 Kubernetes 与 Slurm 条目记录的 `server_url`：保存访问地址时由 server 改写（决策 9，产品决定 6）。

2. **只有管理员能改；核对不通过不保存（产品决定 2）。** 路由 `GET /api/v1/access-address`、`POST /api/v1/access-address/check`（只核对、不保存）、`PUT /api/v1/access-address`（核对通过才保存）、`DELETE /api/v1/access-address`（清除，agent 与条目保留各自当前的地址）。全部 `JWT(admin)`；写操作记审计事件（[ADR 0104](0104-audit-events.md)）；新路由进路由清单。
   - `PUT` 在同一个请求里重新核对，不信任客户端带来的「已核对」；不通过回 409 和逐项结果（决策 3），什么都不保存。
   - 已经保存的地址之后变坏（例如 VIP 没人持有了）时，设置页显示核对失败，地址不自动清除；核对不通过期间不向 agent 下发（决策 8）。
   - **明文 `http` 的访问地址：只迁移本来就走明文的 agent，`https` 永不降为 `http`（2026-12-09 产品决定，评审后）。** 可以保存，控制台照常预填。当前地址本来就是 `http` 的 agent 按决策 8 迁移：没有 TLS 可钉，入口证明照样经当前已认证会话由 server 校验，令牌最后发。当前地址是 `https` 的 agent **永不**迁到 `http`：server 不向它下发，agent 自己也拒绝（决策 8「永不降级」）。Kubernetes 与 Slurm 条目同理，地址本来是 `http` 的才改写（决策 9）。
     - **唯一的例外：退回期限内退回原地址。** agent 从 `http` 迁到 `https` 之后，按决策 8 第 4 步退回迁移前在用的 `http` 地址不算降级。起作用的是三条可以检查的规则：
       - **目标只取自迁移记录的 `previous`。** 退回路径不读期望状态。期望状态里的 `http` 地址即使与 `previous` 相同，也按「永不降级」拒绝（`AGENT_ACCESS_ADDRESS_DOWNGRADE_REFUSED`）；挡住降级的是这一条，不是对地址的逐字比较。
       - **只在退回期限之前。** 迁移记录还没有确认，并且旧地址的试拨在 `switched_at` 之后 20 分钟之前成功（决策 8 第 4 步：10 分钟确认期，加 10 分钟退回试拨期）。过了期限，不论新旧地址是什么协议都不退回，agent 留在新地址上（`stranded`，同一步）。
       - **每次退回都留下审计。** 审计是退回的结果，不是 agent 退回前能检查的前提：agent 经旧地址重新接入，hello 带上这次退回，server 在登记那次写入里写一条 [ADR 0104](0104-audit-events.md) 的审计事件（节点、从哪个地址退回到哪个地址、原因、第几次），按（节点、`switched_at`、第几次）去重。迁移记录里的 `reported` 记下已被登记确认的退回次数，没确认的下次 hello 再报，agent 重启也不丢。测试保证一次退回恰好一条审计。

     保存结果与设置页列出因此不迁移的节点数与条目数，出路是改用 `https`。暴露面的边界见「威胁模型」。不采用「拒绝保存 `http`」：今天大量单机与成员 VIP 入口走明文 HTTP，拒绝保存会让它们连预填与迁移都用不上。
   - **从 `https` 改回 `http` 不是回滚，保存前提示（评审后）。** 已经确认迁到 `https` 的节点按「永不降级」留在 `https` 上，状态 `downgrade_refused`；要让它们回到 `http`，只能在节点上逐台执行 `gpuworks-agent configure`，`https` 地址之后撤掉时它们会离线。所以要保存的地址是 `http`、并且有节点的拨号地址是 `https` 时，核对结果多一个提示项 `ACCESS_ADDRESS_HTTPS_NODES_STAY`（`status` 为 `warn`，带 `count`：拨号地址是 `https` 的节点数，在线节点取 hub 会话里 hello 的 `server_url`，离线节点取节点记录的 `server_url`），不算失败，可以保存。计数与能否保存都由 server 给出，控制台只展示，码的 en/zh 文案同一改动补。设置页在「保存」上方按问题、修法、操作写一条提示：
     - 问题：「N 个节点经 https 接入，改为 http 后它们不会迁回；https 地址撤掉后它们会离线。」
     - 修法：「保留 https 访问地址；确实要改，就在这些节点上执行 configure。」
     - 操作：「查看这些节点」，打开按 `downgrade_refused` 筛选的节点列表。
   - **成员 VIP 入口今天只有明文。** 企业版 ADR 0046 决策 8：成员 VIP 入口转发成员自己的 HTTP 端口，集群安装不配置 TLS，原生 TLS 也不接受通配监听，所以这种入口的访问地址只能是 `http`。按上一条，这样的集群里经 `http` 接入的 agent 照常迁移，产品决定 4、7 在这种入口上成立。成员入口支持原生 TLS（开源 server 绑定浮动地址）是后续，另立开源 ADR（GWKS-1000）；那之后访问地址改为 `https`，agent 从 `http` 迁到 `https` 按决策 8 照常进行（升级方向不受限制）。
   - 企业版集群工具（安装、扩容）在入口建好之后用同一个 `PUT` 写入，用的是它本来就持有的管理员凭据；不另开写入路径。

3. **核对：经这个地址到达的是本平台的一个就绪成员，并且答案稳定。** 由处理请求的进程执行（集群里业务请求本来就转给 leader），总时限 10 s：
   1. **格式**：不合格回 `ACCESS_ADDRESS_INVALID`（`field`、`reason`）。
   2. **解析**：主机名在执行核对的进程上解析，得到一组 IPv4/IPv6 地址；解析失败回 `ACCESS_ADDRESS_LOOKUP_FAILED`（`host`）。
   3. **不是成员自己的监听**：集群里，解析出的某个地址与端口正好是某个成员 agent 功能的 HTTP 监听时拒绝（成员关系 `store.ClusterAdmission` 只存密钥指纹与数据库地址，不存 HTTP 端口；所以监听由每个成员在第 4 步的回答里自己报告，见决策 5），`ACCESS_ADDRESS_IS_MEMBER`（`member`）：成员 1 停机正是要避免的情形。只比地址不比端口会误拒落在成员主机上、换了端口的负载均衡；那种入口虽然随主机一起停，但它是管理员的选择，不在这里拦。单机不做这一项。
   4. **成员版本一致**：经成员通道向每个成员调用决策 5 的 `/_member/entry-addresses`（第 3、7 步要用它的回答，所以先于第 3 步执行）。有成员回 404（还在跑没有这条调用的旧版本，集群升级进行中）时拒绝，`ACCESS_ADDRESS_MEMBERS_MIXED`（`members`）：旧成员也不回答入口证明，核对结论没有意义。升级完成后重新核对即可。
   5. **入口证明**：经这个地址请求三次决策 4 的 `GET /api/v1/entry-proof?nonce=<随机 128 位>`，每次新开连接、间隔 0.5 s。TLS 用执行核对的 server 进程自己的信任根（系统根）校验，并记下每次看到的叶子证书公钥（SPKI）的 SHA-256，并入钉扎集合（决策 8 下发给 agent）；访问地址是 `http` 时没有 TLS，钉扎集合为空。
      - **钉扎集合是并集，不整体替换。** leader 在内存里为每个公钥记下最后一次看到的时刻；每次通过的核对把本次样本并入，24 小时没再看到的公钥移除。一个地址背后有多把密钥时（负载均衡每个节点一把、DNS 轮询、CDN），几次核对之后集合覆盖它们，而不是每次只留三个样本。
      - **三个样本里出现不同公钥时**，核对给出提示项 `ACCESS_ADDRESS_SEVERAL_KEYS`（`status` 为 `warn`，带 `count`），不算失败：说明入口各节点出示不同的密钥，没被采到的那部分路径上的 agent 会先报 `pin_mismatch`，等之后的核对把它们采进来（收敛期间 leader 每 10 分钟核对一次，见「代价」）。
      - **集合变化写审计**（[ADR 0104](0104-audit-events.md)，记新增与移除的公钥指纹、触发它的核对），访问地址卡片显示集合里的公钥数与最近一次变化的时间，不静默替换。连不上、超时、TLS 不通过、不是证明格式的回答回 `ACCESS_ADDRESS_UNREACHABLE`（`reason`：`connect`、`timeout`、`tls`、`http`，`http` 时带 `status`）。证明不成立回 `ACCESS_ADDRESS_NOT_THIS_PLATFORM`（`reason`：`not_gpuworks`、`other_platform`、`proof_invalid`、`superseded_generation`）。被限速（429，决策 4）时等 `Retry-After` 重试，仍在总时限内。
   6. **答者就绪**：每个回答里的成员都报告自己就绪，并且在成员关系里是在线的投票成员；否则 `ACCESS_ADDRESS_HOLDER_NOT_READY`（`member`、`refusal`，后者是该成员此刻的拒绝代码）。单机的证明不带就绪（决策 4），由执行核对的进程自己做一次与 readyz 相同的业务库读取来判断。
   7. **落在成员上的地址恰好一个持有者**：用第 4 步的回答（决策 5）。有成员持有时就是「VIP 落在成员上」：持有者必须恰好一个（0 个回 `ACCESS_ADDRESS_VIP_NOT_HELD`；多于 1 个回 `ACCESS_ADDRESS_VIP_HELD_BY_SEVERAL`，带 `members`），并且三次证明都来自它（否则 `ACCESS_ADDRESS_HOLDER_UNSTABLE`，带 `members`）。没有成员持有时按外部入口（负载均衡、域名）处理，三次证明可以来自不同的就绪成员。有成员问不到（超时、连不上，不是 404）时结论是「未知」（`ACCESS_ADDRESS_CHECK_INCOMPLETE`，带 `members`），不算通过。
   - 结果是逐项的列表（每项 `id`、`status`（只用 `proto.Check*`）、码与参数），由 server 下发，控制台只展示（[ADR 0067](0067-runtime-outcomes-as-codes.md)）。每个码在同一改动里补 en/zh 文案与错误码参考的一行。
   - 码定义在 `internal/server/messages`（只在 server 内使用）；参数用带类型的字段。

4. **入口证明端点 `GET /api/v1/entry-proof`：回成员公钥与签名，不回证书。** 由收到请求的进程自己回答，不转发、不鉴权、成员业务关闭时照样回答，每个监听器都回答（与 `/healthz` 一样不属于某个监听功能）。
   - 请求带 `nonce`（16–64 个十六进制字符，否则 400）。回答 200，`Cache-Control: no-store`，正文：
     - 集群成员：`{"kind":"member","key":<成员公钥的 SPKI，base64>,"generation":<集群代际>,"ready":<bool>,"refusal":<此刻的拒绝代码或空>,"signature":<成员私钥（ed25519）对 "gpuworks-entry-proof\n" 与 nonce、key、generation、ready、refusal 的签名>}`。不回证书：证书的 SAN 里有成员的地址、主机名与集群 ID，成员证书今天只在 9001、9002、9443 上出示，这些端口可以对客户端网络关闭，HTTP 端口不能。公钥本身不含地址与名字。
     - **核对方怎么验**：成员关系 `store.ClusterAdmission` 只存 `KeyFingerprint`（成员公钥 SPKI 的 SHA-256，与 `cluster/identity` 算指纹的方式相同），不存证书或公钥。所以核对方先对 `key` 算 SHA-256，在成员关系里找到指纹相同、没有吊销的一行，再用这把公钥验签名；找不到就是 `other_platform`，签名不对是 `proof_invalid`。不新增持久化。
     - `ready` 与 `refusal` 取自与 readyz 相同的判断，不另做判断：今天它分在 `memberForward.serveReadiness`（`internal/server/app/member_readiness_dqlite.go`）与业务闸门的准入判断（`internal/server/app/business_handler_gate.go`）两处，实施时抽成一个返回（就绪、拒绝代码）的函数，readyz 与证明都调用它；ADR 0109 决策 1 的 `memberstate` 落地后改为它的 `Ready`。
     - `generation` 是集群代际（成员关系与集群代际的 ADR，尚未合入；以它合入时的字段为准）：低于执行核对的进程所知的代际时回 `superseded_generation`。恢复之后用旧数据目录起来的成员同属一个集群 ID、密钥也有效，只看签名分不出它。那份 ADR 合入之前没有这个字段，核对跳过这一项。
     - 单机：`{"kind":"single","proof":<HMAC>}`，HMAC 的键是本进程启动时随机生成、只在内存里的 32 字节；核对方就是同一个进程，用同一个键验证。经地址回到的若是别的进程，验证不过，回 `other_platform`。单机的证明不读库、不带就绪（决策 3 第 6 步）。
   - **今天要改的路径**（0109 决策 1 的路径表还没有落地，探针路径分散在几处）：成员上，在 `memberForward` 里与 `serveReadiness` 同处回答，并加进 `memberProbe`（`internal/server/app/member_forward.go`，不转发、拒绝不计数）；业务闸门对它与对 readyz 一样不等待、不经准入（`business_handler_gate.go`）；加进 `platformRecoveryRoutes`（`internal/server/api/platform_limit.go`）、`route_actions.go` 的不鉴权表（`notManagementAuthenticated`）与 `route_sessions.go` 的 `routeControlPlane`；`serverconfig.FunctionOf` 对它返回空（每个监听器都回答）。单机由 api 的路由直接回答。路径表落地后，这些合并为表里的一行（修订 0109 决策 4：新增路径类 `probe_entry`，「本成员回答，业务开放与否都答」）。
   - **限速：公开请求按来源地址，核对方的请求不计入。** 公开请求每个来源地址每秒 50 次、突发 100；每个进程合计每秒 500 次。计数放在固定上限的表里（4096 个来源，满了淘汰最久未用的），内存有界。超过时回 429 与 `Retry-After: 1`，agent 把它当可重试的情形（`rate_limited`），等 `Retry-After` 后再试，不进入长退避，也不算一次试拨失败。
     - **核对方预先登记随机数，不与公开请求共用配额。** 执行核对的进程在第 4 步调用 `/_member/entry-addresses` 时，把这次核对要用的三个随机数一起交给每个成员（单机交给自己）。成员把它们放进只在内存里的一张表：至多 64 个，满了淘汰最早的，15 s 过期，用一次即删除。带着表里随机数的请求不经限速、不计入任何计数，只查一次内存表。随机数是 128 位随机值，只经成员通道（双向 TLS）传递，外面猜不到。所以未鉴权的请求即使占满合计配额，管理员保存时的核对、新 leader 的首次核对与收敛期间的周期核对都照样通过，期望状态保持 `set`。访问地址是 `http` 时，明文路径上的观察者能看见随机数并抢先用掉，这次请求就回到公开配额；这只在洪泛与明文中继同时存在时才有影响。
     - 不保证的部分：洪泛期间 agent 的试拨一直拿到 429，迁移停住，但不算失败、不进长退避，洪泛停了就接着走（「威胁模型」）。
     - 为什么不按会话或节点计数：这个端点按设计不鉴权（令牌最后发，请求证明时还没有任何凭据），成员看不到是哪个节点在问。
     - 为什么按来源地址也够：经负载均衡（不发 PROXY 协议）或共用 NAT 出口的 agent 在成员看来是同一个来源，但收敛工作者全平台每秒至多下发 20 个（决策 8），每个 agent 一次试拨请求一次证明，所以即使全部 agent 共用一个来源，也在每秒 50 次之内。限速防的是有人借这个端点让成员做大量签名：ed25519 签名一次约数十微秒，每秒 500 次不构成负担。
   - readyz 不带身份：它的约定是「响应不含任何配置、身份或计数」，并且外部探针每 2 秒调用一次；证明只在核对与 agent 迁移时调用。

5. **成员报告自己持有哪些入口地址。** 成员通道加一条成员自己的调用 `/_member/entry-addresses`（`/_member/` 前缀，ADR 0109 决策 5：只有被接纳的成员能调用，公开监听上一律 404），请求是一组 IP（核对时另带决策 4 的三个预登记随机数），回答两样：其中配在本机网卡上的那些（读 `net.InterfaceAddrs()`，不执行外部命令），以及本成员 agent 功能的 HTTP 监听（取自它自己的监听配置；通配地址展开为成员地址，端口照写），供决策 3 第 3 步比对。只在核对与状态读取时按需调用（决策 7 的缓存），不做周期性上报。
   - 同一个事实给企业版的「管理服务」页签显示 VIP 持有者，也给 GWKS-980、GWKS-855 的修复一个可靠的输入：本成员何时失去入口地址。

6. **入口健康检查按 readyz 的回答分三类；参考入口据此配置（GWKS-987）；业务库读取不可用时的 503 也带拒绝代码（修订 0109 决策 10、14）。** `docs/explanation/control-plane-cluster.md`「入口的健康检查」一节增加这张表，参考入口与企业版生成的 keepalived 都按它配置：

   | 类 | readyz 的回答 | 入口应当 |
   |---|---|---|
   | 就绪 | 200，正文 `{"status":"ready"}` | 正常转发 |
   | 应答 | 503 且带 `X-Gpuworks-Refusal`（成员自己的闸门给出的拒绝，包括升级窗口的 `cluster_upgrade` 与下面的 `business_reads_unavailable`），并且代码不是要运维处理的持久拒绝（`proto.RefusalPersists` 为真的四个：`member_revoked`、`cluster_identity_conflict`、`target_not_current`、`forward_peer_not_admitted`；成员关系与集群代际的 ADR 合入后还有它的 `cluster_data_superseded`） | 没有就绪成员时仍转给它，让客户端拿到带码、带 `Retry-After` 的 503 |
   | 无应答 | 连接被拒绝、超时（检查超时 2 s）、其他任何状态，503 不带该头，或带的是持久拒绝 | 不转发 |

   - **今天有一条 503 不带这个头**：`api.WriteReadiness(w, false)`（`internal/server/api/readiness.go`）。成员在后台业务库读取失败时用它（`member_readiness_dqlite.go` 的 `businessReadsFailed`），单机每次不就绪都用它（`api.ready`）。按这张表，这样的成员会落到「无应答」，与死掉的成员同档；但它进程活着、能回答带码的 503。所以给这条路径加上拒绝头，代码是新的非持久拒绝 `business_reads_unavailable`，不带 `Retry-After` 改为带 `proto.ConnectRetryAfterSeconds`。
     - **它覆盖四种情形**，名字因此不叫「失败」，免得把正在启动的成员读成故障：后台读取的最近一次失败；本代际的第一次读取还没完成（`business_reads_probe.go`）；读取者没有在运行（`member_readiness_dqlite.go` 的 `readsVerdict`）；单机上 `Store` 或 `AuthSigner` 还没有（`api.ready`）。`docs/explanation/control-plane-cluster.md` 的拒绝代码表逐条列出这四种。
     - **定义在哪里**：拒绝头能带的值只有一张清单，`internal/server/app/business_refusal_codes.go` 的 `businessRefusalCodes`。这个代码要由 api 包写（`WriteReadiness`），api 不能依赖 app，所以照 `target_not_current` 等几个代码的现有做法：常量 `proto.RefusalBusinessReadsUnavailable` 定义在 `internal/proto`，app 里的 `refusalBusinessReadsUnavailable` 引用它，并加进 `businessRefusalCodes`；「`WriteReadiness` 写出的代码都在清单里」由新测试 `TestReadinessRefusalHeaderIsAListedCode` 守住：在 app 包里调用 `api.WriteReadiness(w, false)`，断言头的值属于 `businessRefusalCodes`。现有的 `TestRefusalCodesAreDocumented` 与 `TestEveryRefusalCodeCarriesRetryAfter` 只遍历清单本身，而 `WriteReadiness` 直接写头、不经 `mark`（`mark` 会把未知代码写成 `other`），漏加时它们都不会失败。这修订 0109 决策 14「读取失败时 503 不带拒绝代码」那一条，`docs/explanation/control-plane-cluster.md` 同步。正文仍是不带配置与身份的固定文本。
   - 加上之后，readyz 的每个 503 都带这个头（`businessRefusals.mark` 总是写它，不认识的代码写成 `other`），持久拒绝不带 `Retry-After`（`answerNotReady`），所以三类只凭状态码与头就能区分。旧版本的成员读取失败时仍不带头，在入口看来是「无应答」，升级之后自动改善。
   - 「应答」类不区分其余的拒绝代码：没有就绪成员时，一个回 `no_known_leader` 的少数派成员也比一个连不上的成员好，客户端拿到可重试的回答而不是复位。只有没有就绪成员时才轮到它，不会把流量从就绪成员引走。
   - 参考 HAProxy（修订 0109 决策 10 的参考入口）：三个成员各写两行，主服务器检查只认 200，`backup` 服务器检查「200，或 503 并带 `X-Gpuworks-Refusal` 头且不是持久拒绝」。主服务器全部 DOWN 时 HAProxy 才用 backup，升级窗口里客户端拿到成员的 `CLUSTER_UPGRADE_IN_PROGRESS`，而不是 `<NOSRV>` 断连。按状态码加头判断要用多条 `http-check expect`，参考版本定为 HAProxy 2.2 及以上，写法在实施时用该版本在 L3 核对；低于 2.2 的站点只能按今天的形态配置，文档写明它在升级窗口里的表现，这样的站点不在 GWKS-987 的修复范围内。GWKS-987 按这一条修文档与验收。
   - keepalived：企业版用两个检查脚本给出三档优先级（企业版 ADR 0046 的 2026-12-09 修订）。
   - 检查的间隔、`fall`、`rise`、超时仍是 ADR 0109 决策 10、14 给出的值（`standard`：`interval 2`、`fall 2`、`rise 2`、`timeout 2`；`slow-storage` 含带延迟的写法：`fall 3`，其余相同）。

7. **读取面与控制台的预填，按监听功能分开（修订 ADR 0025 决策 2）。**
   - `GET /api/v1/access-address` 返回 `{url, check, holder?, convergence, entries}`：`check` 是决策 3 的逐项结果（同一进程上缓存 5 s，页面打开期间每 10 s 读一次）；`holder` 是持有者成员（VIP 落在成员上时）；`convergence` 是决策 8 的各状态计数（带 `known` 与 `total`，见决策 8「server 侧」），每个状态最多带 20 个节点样例；`entries` 是决策 9 的 Kubernetes 与 Slurm 条目状态。计数由收敛工作者增量维护，读取不扫全部节点。
   - 设置了访问地址时，server 随字典接口下发三个默认地址，控制台凡是用 `window.location.origin` 预填的地方按功能取用，用户仍可以改：
     - `agent`：总是访问地址。用于添加节点、云实例安装、Kubernetes 与 Slurm 条目表单。
     - `console`：控制台功能与 agent 功能由同一个监听器提供时是访问地址，否则为空。用于 MCP 端点、平台令牌页的 `curl` 示例。
     - `gateway`：网关功能与 agent 功能由同一个监听器提供时是访问地址，否则为空。用于 API 密钥页的网关地址、部署示例、Playground 的代码示例、批处理 API 用法。
     - 为空的照旧用浏览器地址。监听器按功能分到不同端口（`serverconfig.FunctionOf`）时，一个访问地址不可能同时是三者，所以不替它们猜。
   - 没有设置时三个都下发空值，控制台保持今天的行为。API 照旧以调用方传入的地址为准（决策 1）。
   - 控制台「设置」里新增「访问地址」卡片：当前地址、逐项核对结果、持有者、agent 收敛进度（按状态计数，可展开节点与码）、条目状态、「检查」「保存」「清除」，对退回的节点有「重试」（决策 8）。文案写问题、修法与操作，不堆灰色说明。

8. **agent 收敛到访问地址：期望状态，保存即自动迁移，钉扎与证明通过之后才发令牌，确认期内登记不上才退回（产品决定 4、5、6；修订 ADR 0051 决策 2 与 ADR 0025「后果」第 2 条）。**
   - **下发。** 期望状态是 `proto.AccessAddress{State, URL, Pins}`，`State` 是 `internal/proto` 里带类型的三个值，区分「清除」与「还不知道」：
     - `set`：访问地址是 `URL`，`Pins` 是 leader 当前的钉扎集合（决策 3 第 5 步，SPKI 的 SHA-256；`http` 时为空）。只在 leader 手上有一次通过的核对时给出。
     - `pending`：leader 还不能给出结论：新 leader 上任后还没有核对通过，或者已保存的地址此刻核对不通过（决策 2）。agent 收到它什么都不改：迁移记录、确认期、退避与退回次数原样保留。
     - `unset`：没有访问地址（从未设置，或管理员清除了）。agent 不开始新的迁移；正在确认期内的切换照常走完（确认，或按规则退回），之后删除迁移记录。
     - 只有 `set` 且 `URL` 与迁移记录的 `target` 不同，才丢弃记录、从头开始；所以换主、重连、核对暂时失败都不会清掉退回次数，三次的上限不会被绕过。
     - `Registered` 增加 `access_address`，每次接入都带，按上面三个值之一（不带这个字段的是不认识它的旧 server，agent 当作 `pending`）；访问地址、状态或钉扎集合变化时，server 经控制通道发控制消息 `access.address`（同一个类型，另带 `Retry`，见「退回之后」）。离线的节点下次接入时收到，重复下发无副作用。访问地址是 `http` 时，`set` 只发给当前拨号地址（hub 会话里的 hello `server_url`）也是 `http` 的节点（决策 2），其余节点收到 `pending`。钉扎集合只在 leader 内存里（新 leader 先核对一次，期间下发 `pending`），不入库。
   - **谁处理。** agent 侧由连接的所有者（`internal/agent/conn`）处理，新类型 `accessAddressMigration` 持有迁移的全部状态与它自己的锁；`internal/agent/app/owners_test.go` 的所有者表加一行；不往 `NodeRuntime` 加字段、方法或 `OnRPC` 的 case（[ADR 0066](0066-agent-state-by-owner-and-lifetime.md) 决策 8）。
   - **能力协商。** agent 的 hello 在 `Caps` 里宣告 `access_address`。不宣告的旧 agent 不下发，状态记为「需要升级 agent」，升级后自动收敛。
   - **配置文件的第二个写入方（修订 ADR 0051 决策 2）。** 切换由 agent 自己改写 `gpuworks-agent.conf` 的 `SERVER`，与 `configure` 一样经 `agentconf.Write` 整份写临时文件再改名；`agentconf` 仍是字段与读写的唯一定义处，不增加键。地址实际来自命令行参数或环境变量（0051 决策 4、5：没有配置文件的旧安装、临时覆盖、Kubernetes 的 DaemonSet）时，改文件不会生效，agent 只做下面的步骤 1（试拨），不切换，报告 `AGENT_ACCESS_ADDRESS_NOT_PERSISTABLE`（`reason`：`no_config_file`、`flag_override`、`env_override`）连同试拨结果。
   - **永不降级。** 当前地址是 `https`、期望地址是 `http` 时，agent 什么都不做（不试拨、不改配置），报告 `AGENT_ACCESS_ADDRESS_DOWNGRADE_REFUSED`，状态 `downgrade_refused`。server 本来就不向这样的节点下发（上面「下发」），agent 这一条是第二道防线：拨号地址可能已经过时，或期望状态来自换主前。唯一的例外是第 4 步的退回，规则见决策 2「唯一的例外」：目标只取自迁移记录的 `previous`，只在退回期限之前，每次退回都留下审计。
   - **迁移记录**：同一次迁移的状态放一条记录，存在 agent 状态目录的 `access-address.json`（`accessAddressMigration` 是唯一的读写方，整份写临时文件再改名）：`{target, previous, switched_at, reverts, reported, next_try_at}`（`reported` 是已被登记确认的退回次数，见决策 2「唯一的例外」）。只在收到 `set` 且地址与 `target` 不同时整条丢弃重来（见上面「下发」）；确认之后删除文件。**运维改过配置文件时让路**：agent 自己的每一次写（第 2 步的切换、第 4 步的退回）之前，都先重新读一遍配置文件；内容与 agent 上次读到或写入的不同，说明运维执行了 `configure`，这次写放弃，迁移记录丢弃，以文件为准。agent 启动时做同样的比较：`SERVER` 不是它自己最后写进去的值（切换之后是 `target`，退回之后是 `previous`）时丢弃记录。只在启动时比较不够：`configure` 只改文件、不重启 agent，期间一次退回会用内存里的旧配置整份覆盖运维刚写的地址与令牌。agent 重启后读回它，确认期从 `switched_at` 接着算，不重新计时。
   - **步骤**（agent 的当前地址已等于期望地址时什么都不做）：
     1. **试拨，令牌最后发**：新地址是 `https` 时，对它的每个连接都钉扎：TLS 先按系统信任根校验，再要求叶子证书的 SPKI 在 `Pins` 里，不在就断开（`pin_mismatch`）；新地址是 `http` 时没有 TLS 可钉（只会发生在当前地址也是 `http` 的节点上），其余步骤相同。在这个连接上请求 `entry-proof`（带 agent 自己的随机数），把回答经**当前已认证的控制会话**交给 server 校验（`access.address.verify`，见下面「核验请求」）；server 用决策 4 的规则校验（成员签名或单机 HMAC），不成立回原因。两步都通过之后，才在同一个连接上以 `Hello.Smoke` 做一次完整握手（WebSocket、yamux、带令牌的 hello），不登记会话，与 `gpuworks-agent smoke` 同一路径。失败时不切换，报告 `AGENT_ACCESS_ADDRESS_PROBE_FAILED`（`reason`：`dns`、`connect`、`timeout`、`tls`、`pin_mismatch`、`proof_rejected`、`connection_closed`、`rejected`、`other`），按 1、2、4……至多 30 分钟退避重试，期望状态变了立即重试。另有两种不算试拨失败、不进入长退避的情形：入口证明被限速（429，`rate_limited`，等 `Retry-After` 再试）；核验请求等到一半当前会话没了（`session_lost`，在下一个会话上立即重试）。
        - **「同一个连接」断了就从头来。** 试拨连接只协商 HTTP/1.1（ALPN 只给 `http/1.1`），证明请求以 keep-alive 发出，`Hello.Smoke` 的 WebSocket 升级在同一个 TCP（TLS）连接上进行。负载均衡或反向代理在两次请求之间关闭了连接时，agent 不在新连接上直接发令牌：在新连接上重新取证明（新的随机数）、重新经会话核验，都通过后才发 `Hello.Smoke`。连续三次都在核验之后、握手之前断开，记一次试拨失败（`connection_closed`）。对 `http` 这一条尤其要紧：证明与令牌在同一个连接上，是两者之间唯一的绑定。七层负载均衡可能把同一连接上的两次请求转给不同成员，那仍是本集群，不影响保证。
     2. **写记录与配置**：先写迁移记录（`switched_at`、`previous`），再把 `SERVER` 换成新地址。
     3. **改拨**：随机等待 0–5 s（打散同时收到消息的节点）后结束当前控制连接、拨新地址。这是一次普通重连：数据通道退役，上面的推理流跑到结束（[ADR 0096](0096-inference-streams-survive-a-session-move.md)），新会话替换旧会话（[ADR 0110](0110-session-migration.md)）。切换之后 agent 与今天一样按系统信任根信任这个地址，不再钉扎（见「威胁模型」）。
     4. **确认或退回**（时刻都从迁移记录的 `switched_at` 算，agent 重启后接着算）：
        - **确认期，切换后 0–10 分钟**：经新地址收到 `Registered` 即确认，删除迁移记录。期间 agent 按普通重连退避拨新地址，不碰旧地址。
        - **退回试拨期，切换后 10–20 分钟**：确认期内一次也没有经新地址登记成功时开始。agent 继续拨新地址（登记成功仍算确认），同时每 30 s（加 0–5 s 随机）试拨一次旧地址（同样不带令牌先确认可达；旧地址是 agent 之前登记成功过的地址）。旧地址试拨成功就改回旧地址（写之前按「迁移记录」重读配置文件），下次接入时报告 `AGENT_ACCESS_ADDRESS_REVERTED`（`reason` 是新地址最后一次失败的类别，`reverts` 是第几次）。确认期结束那一刻旧地址恰好也不通的情形由这一段覆盖：旧地址在这 10 分钟内恢复，照样退回。经新地址的确认与旧地址的试拨成功几乎同时到达时，`accessAddressMigration` 是唯一的所有者，按顺序处理：确认之后才到的试拨结果被忽略。
        - **切换后 20 分钟仍没有确认、也没有退回**：不再退回。agent 留在新地址上，按普通重连退避继续拨，状态 `stranded`。这时它哪里都登记不上，server 上只显示离线，所以原因写在本机：agent 日志与 `gpuworks-agent doctor` 给出 `AGENT_ACCESS_ADDRESS_STRANDED`（带 `target`、`previous` 与新地址最后一次失败的类别）和修法（修好入口；或执行 `gpuworks-agent configure` 改回地址，再重启 agent 服务，systemd 安装的节点是 `sudo systemctl restart gpuworks-agent`，其他安装方式按对应方式重启；这个码的 en/zh 文案写同样的修法）。新地址恢复后登记成功即确认；运维执行 `configure` 并重启服务之后，agent 启动时按「迁移记录」丢弃记录；只执行 `configure` 不重启时，运行中的 agent 仍拨 `target`。
        - 这把产品决定 5 的「只在切换后 10 分钟的确认期内退回」落成 agent 能判定的规则：要不要退回由 10 分钟确认期决定；还能不能退回由其后 10 分钟的退回试拨期决定，它只为覆盖旧地址暂时不通。确认之后、或过了 20 分钟都不退回：那之后新地址不通是入口故障，退回成员地址会把故障藏起来，也违反「成员地址不是受支持的入口」。
   - **核验请求 `access.address.verify`：控制通道上第一个由 agent 发起的请求与应答。** 今天控制通道上的请求都是 server 发起的（hub 发 `rpc.req`），这是一种新的协议形态，单独写定：
     - **方向与配对**：agent 发 `{"t":"access.address.verify","id":<agent 在本会话内递增的编号>,"d":{"url","nonce","proof"}}`，server 回 `{"t":"access.address.verify.result","id":<同一编号>,"d":{"ok","reason"}}`。编号只在 agent 一侧用于配对，server 原样带回。
     - **并发与超时**：每个会话同时至多一个；第二个在第一个回答之前到达时，server 直接回 `busy`，不排队。agent 等 10 s，超时按 `timeout` 计一次试拨失败。
     - **server 不留状态**：校验是纯函数（输入证明、随机数、本地成员关系或单机密钥），不在会话上记任何东西，所以会话迁移（[ADR 0110](0110-session-migration.md)）时没有需要搬走的进行中状态。会话在回答之前结束、被替换或迁到别的成员时，agent 放弃这次等待（`session_lost`），在新会话上重新发；迟到的回答按编号对不上，丢弃。
     - **谁处理**：hub 收到它交给 `accessaddress` 包的校验函数；只有宣告了 `access_address` 能力、并且收到过 `access.address` 的 agent 会发它，旧 server 不会收到。
   - **退回之后：有上限、有退避。** 退回后 `Registered` 仍会下发同一个期望地址；agent 按记录里的 `next_try_at` 等待再试：第 1 次退回后 30 分钟，第 2 次后 2 小时，第 3 次退回后不再自动尝试这个地址，状态停在 `reverted`。收到地址不同的 `set`，或管理员在设置页对这些节点点「重试」（`access.address` 带 `Retry`，清掉记录里的退回次数），才重新开始。「重试」按[批量操作的实现规则](../dev/batch-operations.md)做：范围是所选节点或「全部已退回」的当前筛选结果，逐条返回码。
   - **回报**：agent→server 的状态是 `proto.AccessAddressStatus{URL, State, Code, Reason, Reverts, ProbeOK}`，`State` 与 `Reason` 是 `internal/proto` 里带类型的常量，码 `AGENT_ACCESS_ADDRESS_*` 也定义在 `internal/proto`（agent 与 server 共用，[ADR 0067](0067-runtime-outcomes-as-codes.md)）。状态变化时经控制消息 `access.address.status` 上报，并且每次 hello 都带上当前状态（`Hello.AccessAddress`）。
   - **server 侧。** 节点的状态放在 hub 的会话记录里，与 `runtimeProxy` 一样不入库；收敛工作者（新包 `internal/server/accessaddress` 的 `Converger`，自带锁，按节点的计数，节点删除时纯内存的 `Forget`）只在 leader 上运行（agent 的会话都在 leader 上）。换主或 server 重启后，新 leader 上计数从空开始，agent 随会话迁移重新 hello 时带回自己的状态，计数随之恢复；读取面给出 `known` 与 `total`，没有恢复完时控制台显示「统计中」。分页遍历在新 leader 上从头再走一次，期望状态幂等。`app` 只做构造与适配，不往 `Run` 里加协程。
   - 节点经新地址登记、hello 报告的 `server_url` 等于访问地址时，把节点的 `server_url` 写成访问地址，并入登记本来就有的那次写入，不另开事务。这是 server 自己下发的值经 agent 用令牌确认，不违反「server 不采用 agent 报告的任意地址」。
   - **节流。** 访问地址保存后，收敛工作者按节点分页遍历一次，对在线节点每秒至多下发 20 个（1000 节点约 50 s，加上 agent 的随机等待）；不按事件全量扫描，进度计数增量维护。
   - **状态**（每个节点一个，由 server 推出，不入库）：`converged`、`switching`、`probe_failed`（带码）、`reverted`（带码与次数）、`not_persistable`（带码）、`entry_reapply`（Kubernetes 节点，等条目重新应用，决策 9）、`offline`（下次接入时收敛）、`agent_upgrade_needed`、`downgrade_refused`（访问地址是 `http`、节点当前地址是 `https`，永不迁移）、`not_applicable`（`server_dial` 节点：server 拨它，没有 server 地址，[ADR 0051](0051-agent-launch-configuration-file.md) 决策 6）。
   - **回滚**：同方向改回旧值（新旧都是 `https`，或都是 `http`）走同一条路径，就是回滚；清除时 agent 保留各自当前的地址。从 `https` 改回 `http` 不是回滚：已经确认迁到 `https` 的节点按「永不降级」不动（`downgrade_refused`），只能逐台 `configure`；还没确认的节点不受这次保存影响，照第 4 步走完。保存前设置页给出提示（决策 2「从 `https` 改回 `http` 不是回滚」）。在「威胁模型」的前提下，填错的地址带不走 agent：试拨的钉扎、证明与握手任何一步不通过都不切换。

9. **Kubernetes 与 Slurm 条目随访问地址改写，云账户来的条目自动重新应用（产品决定 6；决策 1 的例外）。**
   - **为什么 agent 自己迁不过去。** Kubernetes 的 DaemonSet 以 `--server=<条目地址>` 启动 agent（`internal/server/kubemanifest/kubemanifest.go` 的清单模板），命令行参数优先于配置文件（`cmd/gpuworks-agent/launch.go` 的 `resolve`），所以这些 agent 按决策 8 只能报 `flag_override`，永远不切换。不采用「让配置文件优先于参数」：那会改变所有 agent 的优先级规则（0051 决策 4、5），牵涉太广。Slurm 的 agent 经 `install.sh` 安装，地址在配置文件里，按决策 8 自己迁移；但 Slurm 控制节点上 setup 写下的 `SERVER_URL`（`internal/server/slurmboot`）在 `check.sh` 重装 agent 与查询令牌状态时仍会使用。
   - **改写。** 保存访问地址时，server 在同一个事务里把 Kubernetes 与 Slurm 条目的 `server_url` 改写为访问地址：访问地址是 `https` 时改写全部条目，是 `http` 时只改写地址本来就是 `http` 的条目（地址是 `https` 的条目永不改成 `http`）（`store/kube_cluster.go`、`store/slurm_cluster.go` 上「ADR 0025：由调用方给出」的注释改为「由调用方给出，或保存访问地址时改写为它（ADR 0153）」）。清除访问地址不改条目；改回旧值走同一条路径。条目之后仍可单独编辑；需要与访问地址不同的地址（例如另一网络里的 Kubernetes 集群经别的地址到达）时，管理员把它改回，下一次保存访问地址会再次改写它。按条目排除的开关不做，等有现场需要再定。
   - **Kubernetes 条目的 agent 先试拨。** 它们收到期望状态后只做决策 8 的步骤 1（同样的钉扎与证明），报告 `flag_override` 连同试拨结果，状态 `entry_reapply`。
   - **产品管理的条目自动重新应用**（`ProviderID` 非空：server 用云厂商为这次操作签发的 kubeconfig 做 server-side apply，与 `POST /api/v1/kube/clusters/{uuid}/apply` 同一路径）：条目的在线 agent 全部试拨成功后，server 重新生成清单并应用，DaemonSet 滚动更新，pod 以新地址启动；条目之间串行，一次一个；结果写审计。有 agent 试拨失败时不应用，条目显示失败的码与节点，管理员可在条目页手动应用。条目没有在线 agent 时直接应用（没有 agent 会因此离线）。
   - **手工条目**：server 到不了那个集群。条目显示「需要重新应用」，给出与编辑条目时相同的那一行命令（`dto.KubeClusterEdit.Commands`：先删 PriorityClass，再 `kubectl apply`）。
   - **「需要重新应用」不入库**，由 server 推出：条目在线 agent 的拨号地址（hub 会话里已有的 hello `server_url`）有与条目地址不同的，就是需要。
   - **Slurm 条目**：agent 自己按决策 8 迁移；要更新的是控制节点上 setup 写下的 `SERVER_URL`，规则与 Kubernetes 相同：
     - **云账户来的条目**（`ProviderID` 非空）由 server 自动重新运行 setup：与 `POST /api/v1/slurm/clusters/{uuid}/apply`（`dry_run: false`）同一路径，`RunSlurmSetup` 带上改写后的 `ServerURL`，并照旧记下 `SetupRan`。时机与 Kubernetes 相同：条目的在线 agent 全部试拨成功之后；条目之间串行，结果写审计；有试拨失败时不运行，条目显示失败的码与节点。setup 是幂等的，重新运行只改地址与新增的节点。
     - **手工条目**：server 到不了控制节点，也观察不到它的配置是否已更新（`SetupRan` 只是内存里的观察，重启即丢），所以不显示状态，只在保存结果、条目页与访问地址卡片里列出这些条目和在控制节点上重新运行 setup 的那一行命令。
     - 没有重新运行时，`check.sh` 重装的 agent 先连旧地址，再按决策 8 迁移（旧地址仍要可达）。

10. **成员之间的连接永不经访问地址。** 数据库（9001）、成员会话（9002）、加入与证书（9443）只用成员关系里的成员地址与双向 TLS：成员通道、数据库连接、加入令牌里的地址都来自成员关系，不读访问地址。VIP 以 `/32` 加在网卡上，不是网段路由的首选源地址，所以成员发往对等方的连接的源地址仍是成员地址（对等方按成员地址核对接纳）。这一点由测试守住（「验证」）。

11. **不做的事。**
    - 生成、下发 keepalived 或任何负载均衡的配置（企业版 ADR 0046）。
    - 给 agent 下发多个地址，或在入口不通时退回成员地址。
    - VIP 漂移时在途连接的处理（GWKS-855、980、915）：VIP 离开一台仍在运行的成员时，终止在它上面的连接既收不到字节也收不到复位，内核已不能以 VIP 为源地址发包。决策 5 给这些单的修复提供输入，修复本身不在本 ADR。

## 威胁模型

- **保护什么**：节点令牌。持有它就能以该节点登记，拿到下发给节点的任务与凭据。
- **信任什么**：
  - 管理员；
  - server 一端的当前控制会话（agent 已经用令牌在上面登记）；
  - agent 迁移前所连的地址（它已在那里登记成功，退回期限内的退回也只回到它）；
  - **leader 在每一次核对时到访问地址的网络路径，加上系统信任根。** 钉扎集合来自核对时看到的公钥，而通过的核对不只发生在管理员保存的那一刻：收敛期间每 10 分钟一次、新 leader 上任后第一次，都不需要管理员参与。能在其中任意一次位于 leader 的路径上、持有系统根信任的证书、并把请求转发到本平台的中继，可以通过核对，它的公钥会并入钉扎集合。这与「切换之后按系统根信任」的残余风险同级；集合的每次变化都写审计并在卡片上显示（决策 3 第 5 步），不静默发生。
- **攻击者可能做到**：
  1. 控制部分 agent 看到的 DNS（分区解析、保存之后改记录），让同一个主机名在 agent 那里解析到别处；
  2. 位于 agent 与入口之间，终止 TLS 后再转发到真正的入口（中继）；或只转发 TCP；
  3. 在访问地址上运行别的服务，或让访问地址回到另一个集群；
  4. 恢复之后，用旧数据目录起来一个成员。
- **保证**（前提：server 有一次通过的核对）：agent 只在 server 经当前已认证会话确认入口证明成立之后，才把令牌发往新地址；新地址是 `https` 时，还要求它出示的证书公钥在 server 核对时观察到的集合里。
  - 情形 3 拿不出本集群成员的签名或本进程的 HMAC，令牌不发。
  - 情形 4：集群代际低于所知代际时证明不成立（成员关系与集群代际的 ADR 合入后）。
  - `https` 的新地址：情形 1 与终止 TLS 的中继（情形 2）拿不出钉住证书的私钥，连接在发令牌之前断开；只转发 TCP 的中继读不到令牌，与今天任何一段网络路径相同。
  - `http` 的新地址（只对当前地址本来就是 `http` 的 agent，决策 2）：情形 1、3、4 里对端不能把请求转发到本平台的，答不出证明，令牌不发。令牌今天就以明文走在这些 agent 与旧地址之间，迁到另一个 `http` 地址不增加暴露面。
  - 一个地址背后有多把密钥（负载均衡每个节点一把、DNS 轮询、CDN）：钉扎集合是几次核对的并集（决策 3 第 5 步），没被采到的路径上的 agent 先报 `pin_mismatch`、不发令牌，等之后的核对把那把密钥采进来再迁移。代价是慢，不是令牌外泄。
- **不保证**：
  - 明文路径上的中继（`http` 的新地址）：它把证明请求原样转发到本平台，证明成立，随后的令牌被它读走。这与这些 agent 今天经 `http` 接入时相同；本期不挡。`https` 的 agent 永不迁到 `http`（决策 2、8），所以明文只出现在本来就是明文的节点上。成员 VIP 入口的原生 TLS（后续 ADR，GWKS-1000）之后，这些节点可以迁到 `https`。
  - 钉住证书的私钥泄露，或同一张证书被别的服务共用：钉扎挡不住，入口证明仍要求本集群的签名，但转发到本平台的中继可以拿到证明；这时只剩证书私钥的保管。
  - 未鉴权请求的洪泛：能让 agent 的试拨一直拿到 429，迁移停住（不算失败，洪泛停了接着走）；核对方的请求用预登记的随机数，不受影响（决策 4）。
  - 切换之后：agent 与今天一样按系统信任根信任这个地址；钉扎只在切换那一刻用，所以证书轮换不影响已经迁移的 agent。
  - 证书轮换期间尚未迁移的 agent 报 `pin_mismatch`；leader 每次核对通过都刷新钉扎集合（保存、页面打开期间的定期核对、新 leader 上任后的第一次核对），这些 agent 随之重试。
  - 管理员填了自己控制、确实转发到本平台的地址：管理员是被信任方。

## 不采用的方案

- **核对方的请求带签名头来绕过限速。** 成员要对每个带头的请求验签，而成员公钥在证明里公开，攻击者能据此制造大量验签工作；预登记的随机数只查一张内存表。
- **核对改走成员通道。** 核对要证明的正是「经访问地址能到达本平台」，走成员通道证明不了入口。
- **访问地址放在 `server.yaml` 或 `cluster.yaml`。** 成员本地，三台可能不一致，改了要重启；违反「必须复制的事实不放在成员本地」（ADR 0120）。`cluster.yaml` 是集群工具的输入，server 不读它。
- **放在企业版。** 单机放在反向代理后面、单机换地址时同样需要；agent 与协议在开源，企业版不能单独改，最后两边都要改。
- **恢复 ADR 0025 之前的推断（请求 `Host`、出口网卡）。** 0025 的理由仍然成立；这里只接受管理员显式给出、核对过的一个地址。
- **readyz 带上集群身份。** readyz 被外部探针高频调用，约定是不含身份；身份校验只在核对与迁移时需要。
- **只比对一个不签名的集群 ID。** 任何服务都能照抄一个字符串；签名由成员密钥背书，伪造不了。
- **入口证明附上成员证书。** 证书暴露成员的地址、主机名与集群 ID；核对方从成员关系里本来就有证书。
- **把成员证书指纹或集群 CA 当作新地址的 TLS 钉扎。** HTTP 端口出示的是站点的证书（或负载均衡的证书），不是成员证书；成员证书只用在成员之间的端口上。所以 TLS 层钉的是核对时观察到的证书公钥，成员身份另由入口证明的签名确认。
- **把成员公钥下发给 agent，让 agent 自己校验证明。** 单机的 HMAC 无法由 agent 校验，两种形态要两条路径；交给当前会话上的 server 校验只有一条，agent 不需要任何密钥。
- **试拨时先发令牌（今天的 `Hello.Smoke`）再判断。** 令牌在确认对端之前就离开了 agent。
- **拒绝保存明文 `http` 的访问地址。** 走明文的单机与成员 VIP 入口会连预填与迁移都用不上；令牌的暴露面由「永不降级」守住。
- **明文 `http` 的访问地址一律不迁移 agent（本 ADR 评审中的上一稿）。** 成员 VIP 入口今天只有明文，产品决定 4、7 在这种入口上落空；对本来就走明文的 agent，迁移不增加暴露面。
- **按已认证会话或节点给入口证明限速。** 端点按设计不鉴权（请求证明时还没有发令牌），成员分不出是哪个节点；改为按来源计数并让上限高于全平台的收敛速率。
- **每次核对整体替换钉扎集合。** 一个地址背后有多把密钥时，每次只留三个样本，没采到的路径上的 agent 可能永远 `pin_mismatch`。
- **`Registered` 不带访问地址就表示清除。** 换主后新 leader 核对完成之前也不带，agent 会丢掉迁移记录与退回次数。
- **允许 `https` 的 agent 迁到 `http`。** 令牌从加密路径换到明文路径，暴露面增加。
- **让 Kubernetes 的 agent 以配置文件优先。** 改变所有 agent 的优先级规则（0051 决策 4、5）；重新应用清单是 Kubernetes 本来的方式。
- **server 采用 agent 报告的地址。** 持有令牌就能报告任意地址；今天的规则保留，server 只确认自己下发的值。
- **试拨用 `/healthz` 或普通 HTTP。** 证明不了地址回到本平台。
- **核对不通过也允许保存（带确认）。** agent 本来就不会切到试拨不通的地址，保存它只会让每个节点都试拨失败。
- **永不自动退回，或永远保留旧地址作后备。** 前者让入口刚坏的那几分钟里节点等管理员；后者等于给 agent 两个入口，与「只访问一个入口」的约定冲突。
- **退回之后立即按期望状态再试、不设上限。** 入口反复「能握手、不能登记」时，节点每 10 分钟切换一次。
- **存量 agent 由管理员按批选中后迁移。** 这正是要消除的手工步骤；1000 个节点要分多页操作。
- **入口健康检查只认 200（今天的参考形态）。** 升级窗口与全体不就绪时入口把所有成员摘掉，客户端拿到断连而不是带码 503（GWKS-987）。
- **让 readyz 在升级窗口回 200。** 入口会在真实不可用时继续送流量，而且分不出「升级」与「就绪」；三类回答保留了 503 的语义。
- **业务库读取失败的成员留在「无应答」。** 它进程活着、能给客户端带码的 503，与死掉的成员同档会在全体读取变慢时把入口清空。

## 代价（按 1000 节点 / 3000 实例）

- 保存一次访问地址：一次核对、一次分页遍历、每秒至多 20 条控制消息，之后每个节点一次试拨（三个短连接）与一次重连。与一次滚动升级里 agent 的重连量相当，被节流打散。
- 每个节点试拨时 server 多处理一次 `access.address.verify`（一次 SHA-256、一次成员关系查找、一次 ed25519 验签，或一次 HMAC），成员多签一次 ed25519。
- 每个节点确认时多更新一列，并入登记写入。
- 核对时三次 HTTP 请求与每个成员一次成员通道调用；页面读取有 5 s 缓存；收敛未完成期间 leader 每 10 分钟核对一次以刷新钉扎集合。
- agent 状态目录在迁移期间多一个小文件。
- 产品管理的 Kubernetes 条目各重新应用一次清单，DaemonSet 按它的滚动策略重启 pod。

## 验证

- **store**：设置键的读写、没有该键的旧数据、类型变更的读时兼容；所有权注释与实体清单的检查；保存时 Kubernetes 与 Slurm 条目改写与设置写入在同一事务，中途失败一起回滚。
- **核对**（不开库的部分先写）：每个码各一例，忠实的夹具：解析失败、连接被拒绝、超时、TLS 不受信任、对方回 200 但不是证明（今天扩容检查会误判为「可访问」的情形）、指纹不在成员关系里的证明、代际更低的成员签发的证明、证明里成员未就绪、三次证明来自不同成员（VIP 来回切换）、两个成员都持有地址、没有成员持有（外部入口，三次来自不同成员也通过）、一个成员问不到（结论未知）、一个成员回 404（版本不一）、地址与端口是成员的监听、地址是成员地址但端口不同（通过）。规整：带末尾 `/`、大小写不同的主机名与 hello 报告的地址比较相等。
- **入口证明端点**：成员上不转发、不鉴权、业务关闭时照样回答、拒绝不计数，`platformRecoveryRoutes`、路由清单与会话分类各一例；字面 wire JSON 里没有证书，`key` 的 SHA-256 等于该成员在 `ClusterAdmission` 里的指纹；`key` 与签名不配、`key` 的指纹不在成员关系里、指纹对应的成员已吊销，各回对应原因；随机数格式的 400；限速按来源每秒 50 次、合计 500 次，超过回 429 与 `Retry-After`，来源表满时淘汰最久未用的；带预登记随机数的请求不经限速、用一次即失效、15 s 后过期，表满 64 个时淘汰最早的；合计配额被占满时核对仍在总时限内通过。
- **钉扎集合**：多次核对的样本取并集，24 小时没再看到的公钥移除；三个样本公钥不同时给出 `ACCESS_ADDRESS_SEVERAL_KEYS` 提示、不算失败；集合有变化时写一条审计事件，没有变化不写。
- **成员监听的来源**：`/_member/entry-addresses` 的回答带本成员 agent 功能的监听（通配地址展开为成员地址）；访问地址正好是某成员的监听时 `ACCESS_ADDRESS_IS_MEMBER`，地址相同端口不同时通过。
- **readyz**：四种情形（后台读取失败、本代际第一次读取未完成、读取者没在运行、单机 `Store` 或 `AuthSigner` 为空）各一例，503 都带 `X-Gpuworks-Refusal: business_reads_unavailable` 与 `Retry-After`；`businessRefusalCodes` 含这个值；`TestReadinessRefusalHeaderIsAListedCode`：`api.WriteReadiness(w, false)` 写出的头属于 `businessRefusalCodes`；持久拒绝仍不带 `Retry-After`。
- **API 契约**：四条路由进路由清单，覆盖鉴权、成功、校验、409 的逐项结果、404/405；DTO 用字面 JSON 比对；字典接口的三个默认地址在「未设置」「同一监听器」「按功能分端口」三种配置下的值；`http` 访问地址保存成功，结果列出因「永不降级」而不迁移的节点数与条目数。
- **agent（`internal/agent/conn`）**：钉扎不符时不发 hello（夹具断言服务端一次 hello 也没收到）；证明被 server 拒绝时不发 hello；都通过后切换并改写配置；试拨失败不切换、退避、期望状态变化时立即重试；确认期内没有登记、退回试拨期内旧地址可用时退回；确认期结束时旧地址不通、试拨期内恢复，仍退回；过了 20 分钟不退回，状态 `stranded`，`doctor` 给出 `AGENT_ACCESS_ADDRESS_STRANDED`，新地址恢复后登记即确认；`configure` 改了 `SERVER` 之后启动时丢弃记录；试拨期内运维执行 `configure`、随后旧地址试拨成功：配置文件保持运维写的内容不变，记录丢弃；切换写入之前文件被改过时同样放弃这次写；确认之后才到的旧地址试拨结果被忽略；退回在被登记确认之前 agent 重启，下次 hello 仍报这次退回；证明之后、握手之前连接被关闭时在新连接上重新取证明、重新核验（夹具断言核验通过之前新连接上没有出现令牌），连续三次记 `connection_closed`，试拨连接只协商 `http/1.1`；agent 在确认期内重启后窗口接着算；确认后删除迁移记录、不再退回；三次退回后停止、`Retry` 后重新开始；重复的期望状态不产生动作；`pending` 不改迁移记录、确认期、退避与退回次数（模拟换主：确认期中、退避中各一例，换主后接着算，三次的上限不被绕过）；`unset` 不开始新的迁移，确认期内的切换照常走完；只有地址不同的 `set` 丢弃记录；`Registered` 不带这个字段（旧 server）按 `pending`；入口证明 429 时等 `Retry-After` 重试、不计失败；`access.address.verify` 超时计 `timeout`，会话在回答前结束计 `session_lost` 并在新会话上立即重试，迟到的回答被丢弃，同一会话第二个并发请求得到 `busy`；地址来自参数或环境变量、没有配置文件时报 `AGENT_ACCESS_ADDRESS_NOT_PERSISTABLE` 并带试拨结果；旧 agent 不宣告能力时 server 不下发。期望地址是 `http` 时：当前地址是 `http` 的 agent 不钉扎，证明经会话校验通过后才发 hello 并迁移，证明不成立时不发 hello；当前地址是 `https` 的 agent 收到 `http` 期望地址（模拟 server 误发）时不试拨、不建连接、不改配置，报 `AGENT_ACCESS_ADDRESS_DOWNGRADE_REFUSED`；从 `http` 迁到 `https` 后新地址登记不上时，退回期限内退回原 `http` 地址（目标取自 `previous`）仍然允许，过了期限不退回；期望状态里的 `http` 地址，即使与 `previous` 相同，也拒绝并报 `AGENT_ACCESS_ADDRESS_DOWNGRADE_REFUSED`，不试拨、不改配置。配置与记录写入的失败、部分写入与原子替换。夹具经生产的拨号路径，不绕开 `Hello.Smoke`。
- **hub 与收敛工作者**：节流上限、分页遍历、增量计数在节点上下线与状态变化时正确；换主后计数从 hello 恢复、`known` 与 `total` 正确；新 leader 核对通过之前下发 `pending`，已保存地址核对失败期间也下发 `pending`，清除后下发 `unset`；`http` 访问地址只向拨号地址为 `http` 的节点下发，拨号地址为 `https` 的节点状态为 `downgrade_refused`；确认写入并入登记事务；agent 报 `AGENT_ACCESS_ADDRESS_REVERTED` 时恰好写一条审计事件（带节点、两个地址、原因与次数），按节点、`switched_at`、次数去重，同一次退回重复报告不重复写；要保存的地址是 `http`、有节点拨号地址是 `https` 时，核对结果有 `ACCESS_ADDRESS_HTTPS_NODES_STAY` 提示，计数含在线与离线节点，没有这样的节点时不出现；`Forget` 之后不留该节点的任何状态。
- **Kubernetes 与 Slurm**：产品管理的条目在全部试拨成功后经 server-side apply 重新应用（kube API 夹具断言 DaemonSet 的 `--server` 已换），有试拨失败时不应用；手工条目给出命令；「需要重新应用」按拨号地址推出；云账户的 Slurm 条目在全部试拨成功后经 `RunSlurmSetup` 重新运行 setup（夹具断言请求里的 `ServerURL` 已换），有试拨失败时不运行；手工 Slurm 条目列出 setup 命令；`http` 访问地址只改写地址为 `http` 的条目、不改 `https` 条目；清除不改条目。
- **成员之间的源地址**（`-tags=multiproc` 或 L3）：在持有 VIP 的成员上，到对等方 9001、9002、9443 的连接的本端地址是成员地址；这三个监听器都不在 VIP 上。
- **控制台（RTL）**：访问地址卡片的加载、空、错误、成功、各核对项、「统计中」、退回节点的「重试」；三个默认地址各自的预填页在有值与空值时的表现。
- **规模**：`GPUWORKS_FLEET_NODES=200` 的 churn 用例下保存一次访问地址，server CPU 秒数与改动前对比；新增 1000 节点的收敛用例，预算初值：全部收敛不超过 120 s，server RSS 增量不超过 64 MiB，收敛期间 server CPU 秒数不超过同一用例不做迁移时的 1.2 倍。初值由实施的 PR 实测后定稿，之后只收不放。

## 真机验证

开源路径（单机与已有负载均衡）自己的门禁；VIP 落在成员上的部分见企业版 ADR 0046 的真机验证计划。列出，ADR 合入、实现完成后执行：

1. **反向代理后的单机**：`https` 反向代理后保存访问地址；全部 agent 迁移、节点地址更新；控制台三个默认地址按监听配置取值。
2. **已有负载均衡的三成员集群**（HAProxy 2.2 及以上，backup 写法；`https` 前端，至少两个负载均衡节点各用一把不同的密钥，经 DNS 轮询到达）：保存时得到 `ACCESS_ADDRESS_SEVERAL_KEYS` 提示；几次核对之后钉扎集合覆盖两把密钥，全部 agent 迁移，钉扎集合的变化各有一条审计；带迁移的集群升级期间经入口只看到 200 或带码 503。
3. **主机名访问地址**：核对通过后，把一部分 agent 主机的解析指向另一台出示不同证书的 `https` 服务：这些 agent 报 `pin_mismatch`，那台服务的访问日志里没有 `/api/v1/agent/connect`。
4. **退回**：保存后让新地址只能握手、不能登记：agent 在切换后 10–20 分钟之间退回并报告，退避按 30 分钟、2 小时，第 3 次后停止；「重试」后重新开始。确认之后再让新地址不可达：不退回。
5. **确认期内重启 agent**：窗口接着算，不重新计时。
6. **Kubernetes**：产品管理的条目自动重新应用、pod 以新地址启动；手工条目显示命令，执行后收敛。
7. **Slurm**：云账户的条目在试拨通过后自动重新运行 setup，控制节点上的地址已换；手工条目列出命令；agent 自己迁移；不在控制节点重新运行 setup 时，删掉一个节点的 agent，`check.sh` 重装后先连旧地址再迁移。
8. **`server_dial` 节点**：显示不适用，不受影响。
9. **旧 agent**：显示需要升级；升级后自动收敛。
10. **明文 `http` 访问地址**：能保存、控制台预填；经 `http` 接入的 agent 迁移；经 `https` 接入的 agent 一个都不迁（`downgrade_refused`），`https` 条目不改写。
11. **换主**：收敛进行中停掉 leader，此时至少一个 agent 在确认期内、一个在退回后的退避中：新 leader 核对通过之前它们收到 `pending`、状态不变；之后确认期与退避接着算，退回次数不清零；计数恢复、遍历继续。
12. **退回期限**：从 `http` 迁到 `https` 后让新地址只能握手、不能登记。一组节点在切换后第 9–12 分钟让旧地址也不通：旧地址恢复后（20 分钟内）它们退回原 `http` 地址，每次退回恰好一条审计。另一组让旧地址一直不通到切换后 20 分钟之后：不退回，`gpuworks-agent doctor` 报 `AGENT_ACCESS_ADDRESS_STRANDED`；修好新地址后它们登记并确认。
13. **从 `https` 改回 `http`**：`http` 到 `https` 全部确认之后，把访问地址改回原来的 `http`：保存前得到 `ACCESS_ADDRESS_HTTPS_NODES_STAY` 提示与节点数，设置页显示问题、修法与「查看这些节点」；保存后已迁的节点一个都不动，状态 `downgrade_refused`；在其中一台执行 `configure` 后它回到 `http`。
14. **入口证明的洪泛**：从多个来源以超过合计配额的速率请求入口证明，期间保存访问地址：核对与保存通过；agent 拿到 429，迁移停住、不报失败，洪泛停止后继续。

## 实施

1. （GWKS-993）设置键、核对、入口证明端点（含今天的探针路径各处）、成员持有地址的成员调用、读写路由；readyz 读取失败时的拒绝头；文档：`docs/reference/api.md`、`docs/explanation/control-plane-cluster.md` 的三类回答与参考 HAProxy（2.2 及以上）、错误码与 en/zh 文案、`CONTEXT.md` 的「访问地址」，`docs-en` 同步。
2. （GWKS-994）agent 的期望状态、钉扎与证明、试拨、切换、迁移记录与退回；`internal/proto` 的消息与码；收敛工作者与状态；Kubernetes 与 Slurm 条目的改写与重新应用。
3. （GWKS-993；收敛进度与条目状态的展示随 GWKS-994）控制台：访问地址卡片、按功能的默认地址预填。
4. （GWKS-993）成员关系与集群代际的 ADR 合入后：证明带 `generation`，核对比较代际。
5. （后续，另立开源 ADR，GWKS-1000）成员 VIP 入口支持原生 TLS（开源 server 绑定浮动地址），之后这类集群的访问地址可以改为 `https`。

## 后果

- 扩容后的集群第一次有了「agent 不再指向成员 1」的产品路径（企业版 ADR 0044 决策 11 的缺口由此关闭）。
- ADR 0025 的「server 不存自己的对外地址」改为「server 至多存一个由管理员给出并核对过的访问地址，只用于预填与 agent 收敛，不推断；除 Kubernetes 与 Slurm 条目外不替换调用方给的地址」；「已装节点不会自动跟着变」不再成立，只有从 `https` 到 `http` 的方向不跟。
- ADR 0051 的「只有一个写入方」改为两个：`configure` 与访问地址的切换，都经 `agentconf.Write`；迁移的过程状态在单独的 `access-address.json` 里，配置文件不增加键。
- ADR 0109：路径表多一个 `probe_entry`；参考入口改为两档检查；业务库读取不可用时的 503 带 `business_reads_unavailable`。
- 节点的 `server_url` 由 server 在 agent 确认后改写；管理员手工改节点地址的路由保留。
- 参考 HAProxy 配置变长（主、备各三行），要求 2.2 及以上；文档写明旧形态在升级窗口里的表现（GWKS-987）。

## 产品决定（2026-12-09）

产品负责人 2026-12-09 对八个问题全部采纳推荐，已写进上面的决策：

1. 访问地址的设置、核对、agent 收敛、控制台预填放在开源核心（决策 1）。
2. 核对不通过的地址不能保存；保存后变坏时只显示，不自动清除（决策 2）。
3. 入口健康检查三类、keepalived 三档（决策 6；企业版 ADR 0046 修订 2026-12-04 的第 1 个决定）。
4. 保存即自动迁移存量 agent，在线节点每秒至多 20 个（决策 8）。
5. 只在切换后 10 分钟的确认期内、且旧地址可用时自动退回（决策 8）。2026-12-09 产品负责人确认：确认期 10 分钟决定要不要退回，其后 10 分钟退回试拨期只决定还能不能退回（决策 8 第 4 步）。
6. 经 Kubernetes、Slurm 接入的节点一起迁移（决策 9：Kubernetes 经重新应用清单，云账户的 Slurm 条目经重新运行 setup）。
7. 控制台扩容抽屉的访问地址三选一（企业版 ADR 0046 修订）。
8. 本次不随产品打包 keepalived，离线交付另建跟踪单 GWKS-996，等现场需要（企业版 ADR 0046 修订）。

评审之后，产品负责人 2026-12-09 又定了一项：

9. 明文 `http` 的访问地址：当前地址本来就是 `http` 的 agent 迁移（入口证明经当前会话校验、令牌最后发），`https` 的 agent 永不迁到 `http`；成员 VIP 入口的原生 TLS 作为后续，另立开源 ADR，由 GWKS-1000 跟踪（决策 2、8，「威胁模型」）。产品决定 4、7 因此在成员 VIP 入口上成立。
