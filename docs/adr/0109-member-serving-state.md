# ADR 0109: 成员服务状态只有一个所有者，就绪与业务准入是同一份快照的纯函数

日期：2026-12-02 · 状态：已接受，尚未实施；2026-12-03 的补充（决策 1 末段「本成员自己让位」、决策 9）由产品负责人 2026-12-03 接受，决策 9 已按第 2b 步实施，决策 1 末段尚未实施；2026-12-04 的补充（决策 10，GWKS-707：资格确认的时序由存储档位推出，readyz 不等续期）由产品负责人 2026-12-04 定下要求，已实施（#483）；2026-12-04 的补充（决策 11，GWKS-707：没有答复的续期只在对等方仍回答本成员时承接，过期只由成功的续期重新打开）产品负责人 2026-12-04 合入（已接受），已实施；2026-12-04 的补充（决策 2 末段「后台工作者的归属」，GWKS-705）产品负责人 2026-12-04 合入（已接受），已实施（第 2c 步）；2026-12-04 的补充（决策 12，GWKS-735：成员时钟与 leader 的偏差，测量并在超限时关闭就绪）由产品负责人 2026-12-04 接受，数值同日确认，已实施（#484）；2026-12-05 的补充（决策 13，GWKS-763：带迁移的集群升级里业务从真正停止到重新开放只用升级的拒绝代码）由产品负责人 2026-12-05 合入（已接受），已实施（#552）；同日对决策 13 第 3 条的修订（转发的成员清掉「重新开放中」还要等到 leader 的通道判通，按状态判断）产品负责人 2026-12-06 接受，已实施（#552）；2026-12-05 的补充（决策 14，GWKS-781：失去多数的成员 readyz 立即回 503，readyz 的回答不做 I/O，修订 [ADR 0106](0106-follower-readiness-follows-the-forward-path.md) 决策 2）由产品负责人 2026-12-05 合入（已接受），已实施（#583）；2026-12-05 的补充（决策 4「业务关闭的成员上的 `probe_member`」：回这个状态的关闭拒绝）产品负责人 2026-12-06 接受，已实施（gate 的现有行为，由 #569 的契约测试守护）（产品负责人 2026-12-02 确认取舍中的五项决定；保留 [ADR 0106](0106-follower-readiness-follows-the-forward-path.md) 决策 2（决策 14 修订之），把决策 3 的探测收归本 ADR 的所有者并修正其混跑判定；修订 [ADR 0096](0096-inference-streams-survive-a-session-move.md) 决策 1 中「每 500 ms 运行一次」的触发方式；为成员余量 `critical` 的情形修订 [ADR 0064](0064-telemetry-stream-on-the-data-lane.md) 决策 5；与会话迁移 [ADR 0110](0110-session-migration.md) 配套）；2026-12-05 的补充（决策 15，GWKS-769：成员关闭时的 503 正文是带码的产品错误 `CLUSTER_MEMBER_NOT_READY`）产品负责人 2026-12-06 合入（已接受），尚未实施；2026-12-06 的补充（决策 9「撤下时已接纳的请求」，GWKS-801：撤下先停接纳、已接纳的请求最多排空 5 s，之后取消并回带码的 503）产品负责人 2026-12-07 接受，已实施（#554）；2026-12-06 的补充（决策 9「对等成员的法定数只因超时而失败」一条：过期后照样拒绝，不在宽限期里接纳）产品负责人 2026-12-06 接受；2026-12-07 的补充（决策 16，GWKS-802：每个成员自己的 Raft 进度由它自己的数据库节点回答，`cluster-status` 逐个成员列出，「Commit index」改名为「Leader commit index」）已接受，已实施；2026-12-07 的补充（决策 2 末段「任期内的存储调用随任期结束」，GWKS-784：只在 leader 上的工作者经 store 的任期视图访问数据库，任期的调用在任期结束后再延续一个最后写入的期限，`slow-storage` 的排空期限改为 7 s）产品负责人 2026-12-08 接受，已实施；2026-12-08 的修订（决策 2 末段：本机数据库节点按决策 14 判定失去 leader 时，领导任期监督立即结束任期，GWKS-947）产品负责人 2026-12-08 决定，已实施（#691）；归属表的 `benchmarks` 一行由 [ADR 0124](0124-benchmark-runs-queue-on-conflict.md) 新增（GWKS-473），已实施；2026-12-07 的补充（决策 17，GWKS-800、GWKS-867：关键文件方面只有否定结论关闭业务准入）已接受，已实施；2026-12-08 的补充（决策 18，GWKS-907：成员到数据库的 SQL 连接存活上限固定 3 s，只有 Raft 连接随档位放大）提议中，已随修复实施（#662）；2026-12-08 的更正（决策 12 的清单补上部署事件的保留：清扫只在 leader 上运行，截止时刻取 leader 的墙钟）已实施；2026-12-09 对决策 12 的修订（GWKS-958：时钟判定比业务栈的重建活得长）提议中，已实施（#703）；2026-12-19 对决策 12 的修订（GWKS-735 重开 / HA-N31：带有效时钟判定的 follower 在本机鉴权（如带令牌的 `/api/v1/healthz`）按 leader 校准时间加单调探针下界核对管理会话、Bearer 令牌与平台令牌有效期，避免偏快 follower 对有效会话回 401 或偏慢 follower 延后拒绝已过期凭据）已实施；2026-12-09 对决策 13 第 3 条的修订（GWKS-969：重建后延续下来的通道结论在本期业务栈第一次计数探测之前不算）提议中，已实施（#708）；2026-12-09 的补充（决策 2 末段「任期交接」：每个只在 leader 上的工作者在注册时声明下一个任期怎样接上上一个任期在途的工作，`Resumes` 或 `Forgets`，缺了就不能注册）提议中，已实施（#769）；2026-12-10 补充（决策 19，管理面不随业务代际拆装，业务关闭期间经本地命令取得管理会话；解决 GWKS-1091、GWKS-1090）提议中，已实施；2026-12-19 对决策 19 的修订（GWKS-1090 重开：启动分类完成前的事实监听保留 `RequireAndVerifyClientCert`，`replaceClosedHandler` 先换装路由器再放宽 `activeTLS`，尚未持有成员证书的首次领证/恢复调用在加入期限内额外对 TLS 1.3 `certificate_required` 告警退避重试，其余 TLS 告警与已持证 mTLS 调用仍立即失败）已实施；2026-12-12 对决策 10 的修订（续期不再读没有变化的本机信任根文件，到期的重算在后台做）已接受，已实施。；2026-12-07 的补充（决策 2「每个任期从新状态开始」之后，GWKS-833：集群成员的新任期开始后，空闲出让、分时轮转与排空先等一个由本任期观察的完整空闲窗口，窗口满之前不把本成员网关的零在途当成空闲，超过窗口仍在旧 leader 退役通道上跑的流可能被切）产品负责人 2026-12-07 接受，已实施；决策 4 的路径表（新增 `probe_entry`）、决策 10 的参考入口（两档检查）与决策 14 业务库读取不可用时的 503（带 `business_reads_unavailable`）由 [ADR 0153](0153-access-address-is-a-replicated-setting.md) 修订

## 背景

控制面集群的业务只在数据库 leader 所在的成员上处理，其他成员经成员通道转发（`internal/server/app/member_forward.go` 文件头）。一个成员此刻能不能接业务，取决于：数据库角色、leader 是谁、这个观察有多新、到 leader 的成员通道通不通、业务代际装上没有、资格确认（材料证明）是否有效、维护阶段、启动阶段。这些事实今天没有一个模型，也没有一个所有者：

- **同一个事实由几个循环各自去问。**「谁是 leader」由转发每 500 ms 问一次（`member_forward.go:42-44,391-424`），控制器监督每 1 s 再问一次（`controller_leadership.go:24,136` → `store/runtime_dqlite.go:200-203`）；每次调度事务（`store/scheduling_role.go:49-53`）、每次提交后的通知（`store/notify_reconcile.go:141`）、每次带令牌的 `/api/v1/healthz`（`member_service_http.go:54`）也各问一次。每次都经 `client.FindLeader` 新开一个数据库客户端、并行探测每个成员（`cluster/database_process_linux.go:128-145`）。转发的观察属于一个业务代际（`member_runtime_dqlite.go:124`），新代际装上后的头 500 ms 里它不知道 leader。
- **消费方按电平轮询。** 每个中继的 agent 连接自带 250 ms 的复查（`hub/agent_relay.go:43,364-395`）；不是 leader 的成员只要还有会话，每 500 ms 关一次（`member_forward.go:420-423`）；业务代际的装配与撤回每 1 s 看一次资格（`member_business_activation_dqlite.go:95-121`）；短暂关闭期间每个等待的业务请求每 5 ms 查一次（`business_gate_reopen.go:62`），readyz 等续期时同样（原 `business_readiness_wait.go:86`，决策 10 已去掉这个等待与这个文件）；启动期的维护阶段每 1 s 读一次（`joined_classification.go:127,182-197`）。ADR 0106 又加了一个 2 s 的探测。
- **路径在一层套一层的处理器里各判一次。** gate（`business_handler_gate.go:71,103,109,117,135,178`）、`memberServiceHandler`（`member_service_http.go:24,28`）、`memberForward.wrap`（`member_forward.go:287,293,331`，ADR 0106 加了 `/_member/`）、API 路由自己的 `/healthz`（`api/api.go:116,554`）、`serverconfig.FunctionOf`（`serverconfig/listen.go:235`）、`wantsUpgradePage`（`cluster_upgrade_progress.go:147-157`）、平台限制的放行表（`api/platform_limit.go:73-75`）各有一份探针与路径清单。外层先截走，内层的判断就失效（GWKS-652）；清单之间漏一条，就有路径漏出去（GWKS-641）。
- **就绪与业务的条件不在一处。** `EvaluateMemberService`（`member_readiness.go:19-37`）只看材料、会话可路由、目标版本三项；「转发可达」不在里面（GWKS-633）。
- **成员通道上两种请求同一级信任。** leader 一侧先核对转发方的成员证书，然后按路径分派：`/_member/ask/` 当作成员自己的提问回答，其余当作转发来的客户端请求（`member_forward.go:214-251`）。转发来的请求只要路径对上，就以成员身份被回答（GWKS-641）。#330 已在 leader 一侧拒绝带转发标记的成员路径（`member_forward.go:242-245`），但信任仍是按路径分派的：不带标记的请求走到业务路径时只得到一个 400，成员专用的处理器自己也不核对调用种类。
- **监听器的功能限制在转发之后才判断。** `routeByFunction` 在 `memberForward.wrap` 里面（`app.go:401,405`，`member_runtime_dqlite.go:118-131`）；成员通道的连接不带监听器功能（`member_forward.go:143-145`，`listener.go:99-101`），leader 一侧因此不做限制。不是 leader 的成员上，只开网关功能的监听器会把控制台与管理接口（以及 agent 接入）转给 leader 并得到回答（GWKS-660，三成员转发测试已复现：follower 在只开网关功能的地址上对 `/api/v1/nodes` 回了 leader 的 200；自 GWKS-460 引入）。这不绕过鉴权，但让登录与不需要鉴权的接口出现在业务网络上，违背监听器功能分离的本意（`serverconfig/listen.go:11-13`）。
- **数据库辅助程序的失败策略只写在代码注释里**（`cluster/database_supervisor_linux.go:53-61`）。GWKS-656 的调查（三个投票成员、leader 卷写满时原生层断言退出；拉起后以 follower 身份追上）说明恢复依赖服务单元，产品没有定义成员磁盘满时的行为。

跨单分析把 GWKS-633、637、641、645、652 和 ADR 0096 的一部分追到这里：每个修复都正确，但每个都在加一个轮询、一份清单或一条特例。

## 决策

1. **每个成员进程一个所有者，产出不可变快照。** 新包 `internal/server/memberstate`（不带构建标签）定义快照类型、所有者与决策 3、4 的纯函数和路径表。它只依赖标准库与 `internal/server/cluster/storagetier`（后者只用标准库，`Stretch` 要用它），由 `scripts/check_architecture.sh` 的一条专门规则守护（与 `featuregate_deps` 同类）；它不认识 `api` 的产品码，`Decide` 返回本包自己的拒绝枚举，由 app 映射成拒绝代码与产品码；监听器功能由适配器作为输入传入，不依赖 `serverconfig`。

   所有者属于成员进程，不属于业务代际：代际撤回再装上时，快照照常延续。所有者的循环（leader 观察、成员通道探测、余量采样、交接）由成员运行时的 `start` 启动（`member_runtime_dqlite.go:137-160`），不加进 `App.Run`。到 leader 的成员通道的 `http.Transport` 随所有者归进程所有，不再每代际新建：探测与转发用的是同一条连接池，代际换了它也不重置。

   快照的字段：

   | 字段 | 含义 | 唯一生产者 | 与真实情况的最大滞后 |
   |---|---|---|---|
   | `Self`、`Leader`、`LeaderEpoch`、`Term` | 本成员 id；最近一次**成功**观察到的 leader（从未观察到时为 0，观察失败不改它）；序号：`Leader` 由一个非零 id 换成另一个时、`LeaderHeld` 由真变假时各加一；任期（角色记录提供时才有，只用于日志，可省） | 一个 leader 观察循环，500 ms，超时 2 s；角色记录里出现 `state`、`following`、`step_down` 时唤醒这个循环立即再观察一次（同一个循环里依次进行，不另起并发的观察） | 平时最多约 2.5 s（一个周期加一次超时）；观察一直失败时由下两行的边沿给出上界 |
   | `ObservedAt` | 上一次成功观察**开始**的时间（单调时钟）：保守地取尝试的起点，不取返回的时刻 | 同上 | — |
   | `ObservationSeq` | 这份快照来自第几次观察尝试（本进程内从 1 递增，每次尝试开始时取号，失败的尝试也占号）。定时器与其他生产者发布的快照沿用上一次成功观察的序号，不前进；所有者只接受序号不小于当前快照的观察结果，晚返回的旧尝试不会把 `Leader` 倒回去 | 同上 | — |
   | `ContentSeq` | 内容版本：除 `ObservedAt`、`ObservationSeq` 以外任一字段变化时加一；内容不变的重发沿用它，也沿用同一个 `Changed()` 通道 | 所有者在发布时计算 | — |
   | `ContentSince` | 当前内容版本第一次发布的时间（单调时钟） | 同上 | — |
   | `SessionsVersion`、`SessionsSince` | 只看领导的版本：`Leader`、`LeaderFresh`、`LeaderHeld`、`LeaderEpoch`、`RoleEpoch`、`DatabaseRole` 任一变化时加一（`LeaderFresh` 单独计入：follower 上同一个 leader 的新鲜 → 过期 → 又新鲜不改变 `DatabaseRole`，却改变 `RelayTarget`，等待接入的中继要被它唤醒；`Route`、资格确认、余量、代际、维护与启动阶段的变化都不计）；`SessionsSince` 是这个版本第一次发布的时间（单调时钟）。资格确认的每次续期（决策 10 的节拍）、余量每 10 s 采样都会推进 `ContentSeq`，却不推进它 | 同上 | — |
   | `LeaderFresh` | `now - ObservedAt` 不超过新鲜期（随档位放大的 3 s，今天的 `memberLeaderFresh`） | 所有者的一个定时器，指向下一个到期点：到期时发布 `LeaderFresh=false`；此后第一次成功观察发布 `LeaderFresh=true` | 0（到期即发布） |
   | `LeaderHeld` | `now - ObservedAt` 不超过持有期 `HoldWindow` = 10 s × 档位（决策 2） | 同一个定时器 | 0 |
   | `DatabaseRole` | `Leader == Self && LeaderFresh`：本成员此刻按领导者行事 | 由上面几行派生 | 不超过新鲜期 |
   | `RoleEpoch` | `DatabaseRole` 每由真变假一次加一 | 同上 | — |
   | `Route` | 到 `Leader` 的成员通道：`unknown`、`up`、`down` | ADR 0106 决策 3 的探测，判定规则不变（2 s，连续 2 次失败判不通，1 次成功判通，随档位放大），改由所有者运行；**混跑修正**：leader 的任何 HTTP 回答都说明通道通，带拒绝代码的 503（如 `not_the_leader`）不计成败，只有传输错误与 403（未被接纳）算失败。0106 最初的实现把非 204 一律算失败（合入前已按本行修正），先升级的 follower 会在约 4 s 后把还没升级的 leader 判为不通（旧 leader 对 `/_member/reach` 回 400）| 约 4–6.5 s，随档位放大 |
   | `Generation` | 业务代际是否已装上，及其序号 | 代际装配与撤回处，装上、撤下时各发布一次 | 0 |
   | `ProofValidUntil`、`ProofRefusal` | 资格确认的有效期截止；最近一次否定结论的拒绝代码 | `materialEligibility`（按决策 10 的节拍续期：`standard` 每 5 s、`slow-storage` 每 10 s 开始一次），每次续期成功或失效时发布 | 发布即生效；续期成功时相对真实情况最多 W − M（决策 10：`standard` 约 10 s，`slow-storage` 约 22 s），续期一直没有答复时，对等方仍回答本成员则最多 4W，对等方都不回答则不超过上次成功后 W（决策 11）；本机字节的静默损坏最多 3W + R + S（决策 10 的修订） |
   | `Maintenance` | `serving`、`upgrading` 等维护阶段 | 两个生产者，阶段不重叠：启动期（业务开放之前）读维护阶段的循环；业务开放期间由资格确认的写入失败带回（`store/cluster_serving_write.go:37`） | 1 s / 最多一个续期节拍 R 加一次续期 S（决策 10：`standard` 约 7 s，`slow-storage` 约 15 s） |
   | `Startup` | `classifying`、`waiting_schema`、`proving`、`assembling`、`serving`、`stopping` | 启动与停止流程的每一步 | 0 |
   | `StorageHeadroom` | 成员数据目录的可用字节、总字节、按决策 7 算出的所需字节、级别（`ok`、`low`、`critical`）与采样时间 | 每 10 s 一次 `statfs`，加上找最新快照文件的大小 | 10 s |
   | `ClockOffset` | 本成员墙钟减 leader 墙钟的中位数、误差上界、参照的 leader、级别（`ok`、`warn`、`closed`）（决策 12，2026-12-04 补充） | 与 `Route` 同一个探测：leader 在回答里带上自己的墙钟 | 约 3 个探测周期（中位数要 3 个新样本才翻转）；连续 3 次探测没有重新取中位数（或连续 3 次没有样本）时清空，所以结论最多比上一次中位数晚 3 个探测周期（约 3 × 2 s × 档位） |

   **本成员自己让位时立即发布（2026-12-03 补充，2026-12-03 已接受）。** 本成员的数据库进程留下自己让位的角色记录（`step_down`，或离开 `LEADER` 的 `state`）时，所有者不等下一次观察，立即发布一份 `Leader == Self` 而 `LeaderFresh = false` 的快照：`DatabaseRole` 随之为假，`Decide` 以 `no_known_leader` 拒绝，领导处理器按 `CrossedLoss` 停控制器；`LeaderHeld` 不变，会话不因此结束（`HoldsSessions` 仍为真，同一个成员重新当选时不赶走会话）。同时把此刻的 `ObservationsStarted()` 记作让位围栏 `n`（所有者自己的一个值，这条记录不占观察序号）：序号不大于 `n`、回答「本成员是 leader」的观察结果被丢弃（它们开始于让位之前，可能在让位之后才返回），回答别的成员的照常接受；这在决策 1「只接受序号不小于当前快照的结果」之上再加一条，不替代它。`LeaderFresh` 在 `SessionsVersion` 的字段里，所以这份快照推进 `SessionsVersion`，中继与 0110 的兜底都看得到它。之后第一次开始于让位之后、回答本成员的观察照常把 `LeaderFresh` 置回真，`RoleEpoch` 已前进，领导处理器按 `GainedLeadership` 重新开始领导。
   - 角色记录在这里第一次作为依据，只在安全的方向上：它只能让本成员停止按领导者行事，不能设置 `Leader`，也不能让任何成员开始领导。一条误报的代价是下一次观察（最多一个周期加一次尝试）之前的拒绝。角色记录每 0.2 s 交出一批，所以比今天最多早约 3 s 停止接纳。记录与当前快照都带任期（`Term`）时，任期更早的 `step_down` 记录不算（它说的是一次已经过去的让位）。
   - 失败场景（soak 第 4 轮，一个 follower 被杀、慢存储上 leader 失去多数联系而让位）：让位之后，它上一次「leader 是本成员」的观察还在 3 s 新鲜期内，它继续接纳请求约 3 s；这些请求随后在本成员上等一个已经被中继移到新 leader 的会话，8–10 s 后得到 503（另见 0110 决策 3.2 的等待规则）。补充之后，这段时间里的请求在入口处立即得到可重试的 503 `no_known_leader`。

   每个事实只有一个生产者（`Maintenance` 的两个生产者在不同阶段）。**生产者有围栏：** 每次发布带生产者的身份（资格确认的实例、代际序号），所有者丢弃已被替换的生产者的迟到发布，取代 gate 今天的 `proof_owner_changed` 复核（`business_handler_gate.go:225`）。消费方只读快照，不再自己去问数据库、helper 或网络。快照只在内存里，不新增任何持久化事实。

2. **状态变化以边沿通知订阅方。** 接口：
   - 每个成员进程只有一个 `Owner`，在成员进程启动时、第一个业务代际（及其 hub）构造之前建好；转发、中继、hub、控制器、`store` 的 leader 提示读的都是它，hub 构造时即可拿到读它的函数。
   - `Owner.Load() *Snapshot`：一次原子读，任何时刻都能调用。
   - `Snapshot.LeaderChanged() <-chan struct{}`：只在 `SessionsVersion` 前进时关闭（其余与 `Changed()` 相同）。只关心领导的订阅方（中继）等它，不被资格确认续期与余量采样唤醒。
   - `Owner.ObservationsStarted() uint64`：到此刻为止已经开始的观察尝试数（一次原子读）。要判断「某一刻之后开始的观察说了什么」的一方（0110 的离线写入判断）在那一刻记下这个数 `n`，再等到一份 `ObservationSeq > n` 的快照；比较序号而不比较时间，不受 `.UTC()` 去掉单调读数、测试注入的时钟与所有者的时钟无关这类问题影响。
   - 每次**成功**的 leader 观察都发布一份新快照，即使 `Leader` 没变（每个成员每秒 2 份）。`Snapshot.Superseded() <-chan struct{}` 在下一份快照发布时关闭；`Snapshot.Changed() <-chan struct{}` 只在 `ObservedAt`、`ObservationSeq` 以外的字段变化时关闭（即 `ContentSeq` 前进时），内容不变的重发沿用同一个 `Changed()` 通道。新鲜与持有由所有者的定时器写成 `LeaderFresh`、`LeaderHeld` 两个字段，所以「过期」与「同一个 leader 重新观察到」都是内容变化，会触发 `Changed()`。等「这一刻之后的一次观察」的一方（0110 的离线写入判断）等 `Superseded()`；其余订阅方等 `Changed()`，不被每 500 ms 的重发唤醒。
   - `Owner.Watch(ctx, func(prev, cur *Snapshot))`：只在 `Changed()` 上触发。第一次调用 `prev` 为 nil、`cur` 为当时的快照（订阅时按电平，之后按边沿），之后按发布顺序调用。每个订阅方的回调在它自己的协程上依次执行、互不重叠；一个订阅方的回调慢，只推迟它自己，不挡所有者，也不挡其他订阅方。中间的快照因此可以被合并，边沿由比较 `prev` 与 `cur` 得出，不依赖看到每一份快照。
   - 发布的顺序固定：先原子替换快照，再关闭上一份的 `Superseded()` 与（内容变化时）`Changed()`。订阅方醒来时读到的一定是新快照，在锁内读快照做判断的一方（如 hub 登记）不会在边沿之后按旧快照放行。

   给会话与领导用的函数（0110 引用）：
   - `HoldsSessions(s)`：`s.Leader == 0 || (s.Leader == s.Self && s.LeaderHeld)`。一次成功的观察说 leader 是别的成员时为假，与今天关闭会话的条件相同（`member_forward.go:420`）；本成员是最近观察到的 leader 但观察已超过持有期时也为假，被分区到少数派的旧 leader 因此在持有期后放开全部会话，`server_dial` 节点也能接到多数派的 leader。持有期内（一次普通选举、一次存储卡顿）leader 不赶走会话。启动时 `Leader` 为 0、`HoldsSessions` 为真，没有害处：中继要等到观察到 leader 才接（`member_agent_relay.go:55-58`），`server_dial` 要等 `DatabaseRole`。
   - `LostSessions(prev, cur)`：`(!HoldsSessions(cur) && (prev == nil || HoldsSessions(prev) || prev.LeaderEpoch != cur.LeaderEpoch)) || (HoldsSessions(prev) && HoldsSessions(cur) && prev.LeaderEpoch != cur.LeaderEpoch)`。合并了中间快照时也为真：本成员失去领导又重新当选、或别的成员 → 本成员短暂当选 → 别的成员，或持有期过了又重新观察到自己；迟订阅的一方也会结束遗留的会话。第一次成功观察就说 leader 是别的成员时为真，进程启动时遗留的会话也会被结束。
   - `GainedLeadership(prev, cur)`：`cur.DatabaseRole && (prev == nil || !prev.DatabaseRole || prev.RoleEpoch != cur.RoleEpoch)`。用 `RoleEpoch` 而不用 `LeaderEpoch`：本成员新鲜 → 过期 → 又新鲜（中间可能有别的成员领导过而没被观察到）时 `LeaderEpoch` 不动，`RoleEpoch` 前进。`LostSessions` 仍用 `LeaderEpoch`，短暂的存储卡顿不赶走会话。
   - `RelayTarget(s)`：`LeaderFresh` 时为 `Leader`，否则为 0。**变为 0 不是改接：** 中继保留当前的那一端，只有目标非零且不同于它当前所接的成员时才改接，与今天 `serveEnd` 的 `known && serving != end.target` 相同（`hub/agent_relay.go:383`）；0 只让新的接入等待。否则 `slow-storage` 上每次选举都会断开一个成员上的全部中继。

   **领导的得失由一个订阅方按顺序处理。** app 的领导处理器是唯一同时管控制器与会话结束的订阅方。它的 `Watch` 的 context 是业务代际的：每个代际订阅一次，代际撤回时结束；新代际的处理器要等上一代际的控制器已经退出才订阅（与今天的 drain 顺序相同），在仍然领导的成员上重装代际时不会短暂地有两个控制器。所以它的第一次回调 `prev` 为 nil，在仍然领导的成员上重新装上的代际由 `GainedLeadership(nil, cur)` 启动控制器（今天由 `superviseControllerFrom(held=true)` 重启）；`handledThrough` 随代际的 hub 一起重置。每次回调（`prev`、`cur`，可能合并了中间的快照）都按同一条规则、同一个顺序执行：
   1. **跨过一次失去则先停控制器。** `CrossedLoss(prev, cur)` = `prev != nil && prev.DatabaseRole && (!cur.DatabaseRole || prev.RoleEpoch != cur.RoleEpoch)`。成立时取消正在运行的控制器，等它退出最多 5 s（随档位放大），然后与今天一样在同一个有界的 context 上调用 `NoteSchedulingLeadership(false)`（`controller_leadership.go:32-33`）：把这一任期标为失去，未完成的放置回滚，调度代际前进（`store/scheduling_generation.go:68-100`）。合并后的回调（`prev` 是本成员、`cur` 又是本成员、中间失去过角色，`RoleEpoch` 前进了）同样成立：上一任期的控制器在这里被取消，不会带着过时的调度代际跨过一次失去继续运行。
   2. **然后若 `LostSessions`，结束会话**：调用 0110 的 `Hub.EndSessions(leader_changed)`。`LostSessions` 可能晚于失去角色才成立（少数派的旧 leader：新鲜期后失去角色，持有期后才放开会话），处理器在那一次回调里只做这一步。
   3. **然后若 `GainedLeadership`，开始领导**：等上一次的控制器完全退出（不设上限；第 1 步已经取消了它，所以这次等待有尽头，同一进程里永远不会有两个控制器，与今天的 `drain()` 相同，`controller_leadership.go:75-81`），再 `BeginSchedulingLeadership`、启动控制器，并重置 `server_dial` 的重拨退避。

   处理完一次回调后，处理器把 `cur` 记为「已处理到的快照」（一次原子写），供下面的兜底读；兜底比较的是它的 `SessionsVersion`。还没有处理过任何回调时（新代际的第一次回调之前）`handledThrough` 为 nil，算作「没有处理到」。
   - 这个先后是尽力而为，不是围栏。它的目的是让旧控制器不在自己还运行时看到节点的会话一个个消失并据此动作（判节点离线、发起故障转移）。旧控制器停下之前，调度事务按 leader 校验、提交不了（`controller_leadership.go:21-22`），但它的其他写入（约 40 处 `Set*`，例如 `SetInstanceState` 走普通事务，`store/instance_runtime_failure.go`）经普通连接池转给真正的 leader，照常提交；超过 5 s 仍不退出的控制器之后也还能写。这与今天相同：今天的控制器监督同样不给非调度写入设围栏。
   - 控制器启停的依据从「最近一次观察成功且是本成员」（今天任何一次观察失败都停，`controller_leadership.go:96`）改为 `DatabaseRole`：观察失败但仍在新鲜期内时不停，过了新鲜期停。

   **唯一保留的电平式兜底**归 0110：hub 每 500 ms 检查一次，`!HoldsSessions(Load())`、还有会话、并且下面两条之一成立时，调用 `EndSessions(leader_changed)`（`hub/session_end.go`）：
   - `handledThrough() != nil && handledThrough().SessionsVersion == Load().SessionsVersion`：处理器已经按顺序处理过当前的领导状态，兜底只补它漏掉的竞态；
   - `now - Load().SessionsSince` 超过 5 s × 档位：当前领导状态已经这么久没变而处理器还没处理到它，处理器卡住时（例如第 3 步等一个不理会取消的控制器）兜底照样动作，会话不会被永远留住。

   比较内容版本而不比较快照指针：每次成功观察都发布一份新快照（每秒 2 份），而处理器只在 `Changed()` 上运行，`handledThrough` 停在上一次内容变化上，指针几乎永远不等于 `Load()`；按指针算的「成为当前快照多久」也每 500 ms 归零。两个条件因此在观察照常成功的情形下（正是 0110 需要兜底的情形）都不会成立。也不比较全部内容的版本：资格确认每 4 s 续期一次（每个成员都续），`ContentSince` 永远不会老过约 4 s，第二个条件在健康的成员上永远不成立；所以两个条件都只按领导的版本 `SessionsVersion` 判断。

   用「已处理到哪一份」而不用「正在处理」的标志：所有者替换快照之后、处理器标记自己开始处理之前有一个很短的窗口，只看标志的兜底会在这个窗口里抢在控制器停下之前结束会话。0110 的 R12 相应为 hub 拿到一个只读的 `handledThrough func() *Snapshot`，按 `SessionsVersion` 与 `SessionsSince` 判断，不自己记时间。

   订阅方与它们取代的轮询：

   | 订阅方 | 关心的边沿 | 取代 |
   |---|---|---|
   | 转发 | `Leader`、`LeaderFresh`、`Route` 变化：换目标，`down` 时关闭到旧目标的空闲连接 | `member_forward.go:42-44,391-424` 每代际 500 ms 的观察 |
   | 中继（`hub.AgentRelay`） | `RelayTarget` 变为一个非零且不同于当前所接成员的值：该中继连接改接（等在 `LeaderChanged()` 上，资格确认续期与余量采样不唤醒它）；变为 0 时不动 | `hub/agent_relay.go:43,364-395` 每条连接 250 ms 的复查 |
   | 领导处理器（app） | `DatabaseRole`、`LostSessions`、`GainedLeadership`：按上面的顺序停启控制器、结束会话、重置 `server_dial` 退避 | `controller_leadership.go:24,136` 每 1 s 的 `LocalSchedulingLeader`；`member_forward.go:420-423` 每 500 ms 的电平式关闭 |
   | `server_dial` 重拨（0110） | 每轮按 `Load().DatabaseRole` 决定拨不拨。新 leader 在选举后（约 2–6 s）就重置退避开始拨，而少数派的旧 leader 要到持有期满才放开这些节点，agent 不接受第二条控制连接（`agent/conn/serverdial_lanes.go:94`），新 leader 的第一次拨号因此失败、退避升到 10 s（`hub.go:381-383`）。上界：这些节点在旧 leader 失联后 `HoldWindow` 加上那时所处的那一档退避内接到多数派的 leader。`standard` 与 `slow-storage`（持有期 10 s）约是持有期加 10 s，即约 20 s；`slow-storage@200ms`（持有期 40 s）上要等两三档退避，约 40–90 s | 无（今天每个成员都拨，见 0110） |
   | `store` 的 leader 提示 | 无边沿：`SetLocalSchedulingLeader`（`store/scheduling_role.go:12`）注入的函数改读 `Load().DatabaseRole`，`rejectKnownRemoteSchedulingLeader`（每次调度事务）、`publishCommittedNotification`（每次提交后的通知）、`memberService(scheduling=true)`（每次带令牌的 healthz）随之不再发网络请求 | 这三处每次一个 `FindLeader` |
   | 业务代际的装配与撤回 | 资格确认变为有效或失效；资格确认过期而没有否定结论时按决策 9 保留代际 | `member_business_activation_dqlite.go:95-121` 每 1 s |
   | 短暂关闭期间等待的请求（readyz 已不等待，决策 10） | 任何变化 | `business_gate_reopen.go:62` 每请求 5 ms |
   | ADR 0106 的中转会话结束 | `Route` 由 `up` 变为 `down` | 0106 自带的触发 |

   `BeginSchedulingLeadership`（`store/scheduling_generation.go:123,184`）是真正的围栏，保留现场查询。今天它与上面的提示经同一个注入函数取角色（`LocalSchedulingLeader` → `s.localSchedulingLeader`，`store/scheduling_role.go:35`），所以 `store` 改为持有两个来源：读快照的 `localSchedulingLeader` 供提示用，另一个现场查询数据库的角色函数只供 `BeginSchedulingLeadership` 用。只把 `SetLocalSchedulingLeader` 改指向快照，会把这道围栏悄悄变成一次快照读取。

   保留不动的周期性工作：生产者（leader 观察 500 ms、成员通道探测 2 s、资格确认续期、余量采样 10 s）；中继接入失败后的 250 ms 重试（`hub/agent_relay.go:280,460`，这是重试，不是观察状态）；升级 `lead` 步骤与升级会话自己的 leader 检查（`store/cluster_upgrade_lead.go:52,71`，`cluster_upgrade_session_dqlite.go:185,206`，每次步骤一次，要的是现场答案）；单成员观察（`single_member_observation_dqlite.go:74`）；`entryCandidate` 每次带令牌的 healthz 的检查（`entry_candidate.go:39`）；成员连接的接纳续期（`runTransportAuthorization`，1 s）；退役通道的零流检查（`hub/lane_retire.go:232`，归 0110）。`cluster status` 命令经 HTTP 问 readyz（`status_business_observation.go:28`）是进程外的调用方，保留。

   **后台工作者的归属（2026-12-04 补充，GWKS-705，产品负责人 2026-12-04 合入（已接受），已实施）。** 今天每个业务代际都调用一次 `startBusinessWorkers`（种子成员与单机在 `app.go` 的 `Run` 里，已加入的成员在代际装配时），follower 只要资格确认有效就有一个代际，所以除控制器外的后台循环在每个成员上同时运行：follower 为运行中的批次起执行器，读不到只在接收上传的成员磁盘上的输入文件，把批次写成 Failed（稳态也会发生）；同一个定时 occurrence 被几个成员各自执行（标记写在动作之后）；离线节点被几个成员同时 SSH 恢复（进行中的保护是进程内的 map）；新 leader 的驻留仲裁把空闲起点算作代际启动时刻，可能立即出让旧 leader 上正在出流的持有者。改为：
   - **每个工作者在注册时声明归属，二选一：「只在 leader 上」，或「每个成员，因为……」并写出理由。** 归属是注册的一部分（`internal/server/leaderterm`：`Leader(name, run)`、`Every(name, reason, run)`；零值归属、缺理由、重名都被拒绝，`assembleBusiness` 在任何循环运行之前校验整张表），新工作者不会因为漏写而默认落到每个成员上。`startBusinessWorkers` 只从这张表启动循环，单元测试 `TestBusinessWorkersStartOnlyFromThePlan` 解析它的语法树，出现表外的 `go` 语句或被跟踪的启动就失败；唯一的例外是三个自带停止顺序的摄入循环（日志、指标、代理计量，它们本来就在每个成员上）。扩展模块的 `Service` 必须实现 `Placement() (ServicePlacement, reason string)`，归属不合法时 `New` 失败；有 `Run(ctx) error` 却没有 `Placement` 的模块（归属出现之前写的服务）同样让 `New` 失败，不会悄悄不再运行。这个检查只看 `startBusinessWorkers` 一个函数体，别处（装配、适配器）新起的循环要靠评审。
   - **归属表**（社区版服务器，`TestBusinessWorkerPlacements` 逐项断言）：

     | 工作者 | 归属 | 理由（每个成员时）或 follower 上原来的问题（只在 leader 上时） |
     |---|---|---|
     | `controller`：控制器与 agent 批量升级 | 只在 leader 上 | 今天已按调度领导门控，并入同一个任期 |
     | `batches`：批处理执行器 | 只在 leader 上 | 输入文件只在接收上传的成员上，follower 读不到就把批次写成 Failed |
     | `automation`：定时、自动睡眠、等待唤醒、驻留仲裁 | 只在 leader 上 | 同一个 occurrence 与等待唤醒被几个成员各自执行；驻留的空闲从成为 leader 起算 |
     | `ssh_recovery`：SSH 旁路恢复 | 只在 leader 上 | 几个成员同时 SSH 恢复同一个离线节点 |
     | `server_dial_redial`：server_dial 重拨 | 只在 leader 上 | follower 也拨且累积退避；每个任期从零退避开始，新 leader 立即拨 |
     | `stale_nodes`：过期节点标离线 | 只在 leader 上 | 每个成员按本机墙钟判断，时钟偏快的 follower 把全部节点标离线 |
     | `cluster_nodes`：Kubernetes/Slurm 离群节点清扫 | 只在 leader 上 | follower 没有会话，空转；写库无防重 |
     | `pd_verifier`：PD KV 交接校验 | 只在 leader 上 | follower 没有隧道，空转；写实例事件 |
     | `usage_report`：用量上报 | 只在 leader 上 | 计数只含本进程；业务请求只在 leader 上 |
     | `health_checks`、`card_health`、`notices` | 只在 leader 上 | 结果写复制库或经网关发请求；卡健康记录靠 leader 的 hub |
     | `debug_session`：运行中的调试会话 | 只在 leader 上 | 会话记录本成员网关的请求、拉起本成员能联系到的节点；换主后旧 leader 上的会话停不掉，新 leader 也看不到它 |
     | `event_retention`：部署事件保留 | 只在 leader 上 | 每个成员重复删除复制库 |
     | `usage_rollup`：token 用量与复制库长期统计（服务质量、GPU 利用、调度活动）的日汇总（`usage_rolled_days`、`stats_rolled_days`）、保留（`RetainUsage`、`RetainStats`）以及每个任期开始时的调度活动事件重放与整小时写出（[ADR 0120](0120-member-local-data-in-a-cluster.md) 决策 4.3、4.4） | 只在 leader 上 | 汇总行与已汇总标记在复制库里，调度活动以复制库事件为准，由 leader 写与清理；本成员 `stats.db`（分析卡时）、`metrics.db`、`logs.db` 的维护留在每个成员 |
     | `metering`：计量卡时的采样与计量小时的关闭 | 只在 leader 上 | 卡时在调度事务里写，旧 leader 的写入被调度代拒绝；关闭写复制库，一个成员做（ADR 0103） |
     | `usage_backfill`：从请求日志一次性回填用量 | 只在 leader 上 | 回填写复制库的用量与唯一一行进度（`UsageRollupState`），读的是当时 leader 自己的请求日志 |
     | `extension_scheduling_holds`、`extension_plugins` | 只在 leader 上 | 调度保持写复制库；插件进程服务只有 leader 回答的业务请求并写推送状态 |
     | `benchmarks`：评测准入与 server 发压执行（[ADR 0124](0124-benchmark-runs-queue-on-conflict.md) 新增，已实施） | 只在 leader 上 | 执行协程不属于任期，换主后仍在旧 leader 上发压，新 leader 取消不到；启动恢复在每个成员上运行，follower 重启会把 leader 正在执行的运行写失败 |
     | `node_queues`：报告队列落库 | 每个成员 | 落的是本成员持有的会话的报告；没有会话的成员队列为空 |
     | `ops_statistics` | 每个成员 | 本成员服务质量与 GPU 增量的复制库写出（没有增量时不写）、一次性导入存量本地 `stats.db`、分析卡时的采样（leader 上由 `metering` 采样）以及本成员 `stats.db`、`metrics.db`、`logs.db` 的保留（[ADR 0120](0120-member-local-data-in-a-cluster.md) 决策 4.3、4.4） |
     | `usage_flush`：token 用量写出 | 每个成员 | 每分钟把本成员服务过的请求的 token 增量加进复制库，各成员只加自己的增量（ADR 0103） |
     | `self_logs` | 每个成员 | 本成员的服务器日志，别的成员没有 |
     | `replicated_settings_follow`：复制库设置的跟随（2026-12-09 由 `telemetry_follow` 改名并扩展，GWKS-804） | 每个成员 | 设置在复制库里，应用它们的是本成员自己的数据保留、导出器，集群上还有本成员的更新检查、用量上报与出站传输 |
     | `replicated_settings_seed`：集群上用本成员 `server.yaml` 补写复制库还没有的四项设置（ADR 0120 决策 6） | 只在 leader 上 | 写复制库；只写不存在的行 |
     | `extension_node_work` | 每个成员 | 只读复制库，通知本进程的模块，模块可在任何成员上 |
     | `count_limits` | 每个成员 | 只读复制库；本成员服务的部署写入（leader 上还有实例发起）按它判断租户的数量限额（ADR 0102） |
     | `tenant_states`：停用租户的快照（[ADR 0100](0100-account-and-tenant-states.md) 决策 7，2026-12-13 新增） | 每个成员 | 本成员按自己内存里的快照拒绝停用租户的平台令牌、API 密钥与会话；经本成员写的停用或启用当即重建，经别的成员写的在一分钟内读到 |
     | 日志、指标摄入与代理计量（自带停止顺序，不在表里） | 每个成员 | 本成员自己的数据 |
     | 扩展模块的 `Service` | 模块声明 | 企业版的授权、离线、权益模块各自声明 |

   - **一个所有者：领导任期运行器。** 只在 leader 上的工作者由 `leaderterm.RunTerm` 在一个领导任期里一起运行：任期开始时在一个新的子 context 上逐个启动，任期结束时取消并等它们全部返回，`RunTerm` 才返回，不留协程。今天由控制器监督驱动任期（`superviseTerms`，`haRuntime.runLeaderTerm` 取代 `runController`）：失去角色时先取消任期并等它退出，最多 5 s（`termDrainLimit`，随档位放大，与领导处理器第 1 步相同），再 `NoteSchedulingLeadership(false)`，这个成员之后才作为 follower 运行；超过这个期限仍没退出的工作者照样记下失去，但下一个任期要等它真正退出才开始，同一个进程里不会有两个任期。工作者在任期结束时的最后一次写入（卡健康记录、批处理检查点）各有一个期限（`termFinalWriteFor`）：3 s 随档位放大，在 `slow-storage` 上至少一个成员资格授予超时 S = 5 s（`ClusterMembershipGrantTimeout`），因为这个档位的一次提交就可能这么长，更短的期限会在存储慢时每次都放弃这次写；被隔离到少数派的旧 leader 不会卡在这些写上。这个期限从不超过等待失去的任期返回的上限（`termDrainLimit`，5 s 随档位放大）：`slow-storage` 上两者都是 5 s，`slow-storage@100ms` 上是 6 s 与 10 s，所以卡在最后一次写上的工作者仍在这段等待里返回。再次获得角色时开始一个新任期。观察失败不再立即算作失去：一次没有得到回答的观察，如果它的发起时刻距最近一次说本成员是 leader 的观察的发起时刻不到新鲜期（3 s，`leaderFreshness`，随档位放大），任期照常运行。两个时刻都按观察的发起计，与 `ObservedAt` 相同，所以存储卡顿时一次跑满 2 s 超时（`termObservation`，随档位放大）的观察（在上一次成功后 1 s 发起）不结束任期，紧接着的下一次（约 4 s 时发起）如果仍然失败才结束。得到回答而回答不是本成员（`(false, nil)`）时立即失去，不享受新鲜期：要求本成员立即停止领导的调用方（资格确认宽限期压住角色时）就这样回答。本成员自己的数据库节点按决策 14 判定失去 leader 时（因收不到多数派的联系而让位，或没有 leader 超过 H），同样算作得到回答、不是本成员（2026-12-08 修订，GWKS-947）：监督在每次观察之前、并在观察进行中每 100 ms 读一次这个判定（`NodeLeader.Lost`，只读内存，与 readyz 读同一份），判定成立就放弃这次观察、立即结束任期，判定成立期间也不开始新任期；新鲜期只容忍没有得到回答的观察，不容忍已经让位的节点：存储停顿长到让 leader 的节点让位时，现在也会结束任期，只在 leader 上的工作随之停止，节点重新成为 leader 后在新任期里重新启动（这是产品负责人 2026-12-08 选定的做法：节点已不再领导，readyz 也已拒绝）。否则被隔离的旧 leader 在节点已经让位、readyz 已经回 `no_known_leader` 之后，只在 leader 上的工作还要等新鲜期加两次观察超时才停止（`slow-storage@160ms` 上约 22 s）；现在它在让位后一个观察周期内开始停止。之后等任期返回的排空期限不变。这是把决策 2 的「控制器启停按 `DatabaseRole`：观察失败但仍在新鲜期内时不停」提前落在今天的监督上（这些时长现在就随档位放大：新鲜期、观察超时、排空期限与最后一次写入的期限都乘以 `storagetier` 的 `Stretch` 系数，与决策 1 新鲜期所用的系数相同，`leaderTermTiming` 与 `termFinalWriteFor` 按本进程的档位取值；延迟不超过 50 ms 的 `standard` 与 `slow-storage` 系数为 1，即上面写的数，`slow-storage@100ms` 为 2；观察仍每秒一次）；否则存储卡顿时每次 2 s 的观察超时都会让全部只在 leader 上的工作者重启：批处理在途请求被取消、按检查点重发，驻留的空闲起点回到任期开始。单机没有成员运行时，整个 `Run` 是一个任期。第 3、4 步（`memberstate` 与所有者）还没有实施，所以运行器先挂在今天的领导信号上；它只要一个「在任期里运行、任期结束时返回」的函数，不知道领导是怎么观察的，第 6 步把它原样交给领导处理器：`GainedLeadership` 开始一个任期，`CrossedLoss` 取消并等待（与控制器同一步，即领导处理器的第 1、3 步），不需要改工作者本身。
   - **任期内的存储调用随任期结束（2026-12-07 补充，GWKS-784，产品负责人 2026-12-08 接受，已实施）。** 上面「取消任期并等它退出，最多 5 s」假定工作者随任期的 context 返回。大多数 store 方法不收 context，或者在 `context.Background()` 上自建 context；一个成员失去多数派、任期被取消后，这些调用等在连接池里，直到多数派恢复，远超排空期限（GWKS-784：进程内交接矩阵的 E9、E10，主机上 S18 的 b1）。本补充规定四件事：
     1. **只在 leader 上的工作者经 store 的任期视图访问数据库**（`store.WithTermContext`）。视图是同一个库、同一份状态，它的连接池让每条语句与每个事务同时随正在运行的任期结束（`leaderterm.Current`），不论 store 方法用的是哪个 context；任期之间视图与 store 相同。视图的调度写入仍由调度代际挡住，代际与 store 共用。
     2. **任期结束后，任期的调用再延续一个最后写入的期限**（`termFinalWriteFor`），让任期结束时的最后一次写入在数据库回答时落库；期限过后都失败，等在连接池里的工作者随之返回。最后写入的期限由此从每次最后写入各自的期限，变为任期结束后全部调用的上限。
     3. **排空期限不短于最后写入的期限加 2 s 的返回余量**（`termDrainLimitFor`）：`standard` 仍是 5 s，`slow-storage` 由 5 s 改为 7 s，`slow-storage@100ms` 仍是 10 s。上面「`slow-storage` 上两者都是 5 s」相应改为 5 s 与 7 s，排空期限也不再只是 5 s 随档位放大。余量是数据库客户端的一次退避（最多 1 s：自己正在找 leader 的调用在 context 结束后要等客户端这次退避过去才返回）再加 1 s；两者相等时，被放开时正在找 leader 的工作者会在排空期限之后返回。换主重叠（`leaderTermOverlap`，新鲜期加排空期限）在 `slow-storage` 上相应由 8 s 变为 10 s。
     4. **插件状态的最后一次提交**（插件都停完之后）的期限由 10 s 改为最后写入的期限。插件桥仍用 store 本身：它的最后一次提交在停插件（最多 20 s）之后，按任期截止会在正常交接里放弃。
     边界：已经在驱动里的请求是否被打断取决于客户端：集群构建链接的打过补丁的 go-dqlite 客户端在 context 结束时结束进行中的调用（[ADR 0080](0080-cluster-engine-behind-a-runtime-seam.md)），上游客户端只按 deadline 截断，任期没有 deadline；正在找 leader 的连接在两次尝试之间、客户端的退避之后看到结束。仍走 store 本身的只在 leader 上的路径不在本补充内，另行跟进，例如 hub（控制器与 SSH 恢复经它写入，含 server_dial 重连写入）、开通服务（SSH 恢复与 Slurm 清扫）、代理（自动化的唤醒、健康检查、PD 校验经它读）、批处理的模型列表与网关读取、评测的网关凭据检查、扩展模块里 `OnLeader` 服务的 Host store、插件桥。建在任期视图上的对象同时服务 API（批处理含 `/v1` 批处理、卡健康、Agent 升级等）：从任期结束加最后写入的期限，到任期的工作者都返回之前，本成员上的这些请求以取消失败；插件桥停插件最多 20 s，这段时间最长也是这么久。
     受保护池的盘点（`store/replicated_writer_test.go` 的 `TestStoreHasNoUnreviewedWayAroundTheGuardedPool`）为任期视图（`store/term_context.go` 的 `termPool`）增加 6 处直接调用连接池对象的地方：`GetDBConn` 2 处（视图自己的 `GetDBConn` 和其中的一次调用，向它包着的池要背后的数据库，与 `(*gorm.DB).DB` 相同，不执行语句），`ConnPool` 的四个语句调用（`ExecContext`、`QueryContext`、`QueryRowContext`、`PrepareContext`）各 1 处。这些不构成绕过：视图总是包着它取自的池，在成员上就是受保护的池，每条语句仍经过写入守卫，传下去的是调用方的 context 与任期的 context 合并后的结果；免检标记只能来自调用方，任期的 context 不带。收回条件：视图不再包连接池时（只在 leader 上的工作者给每个 store 方法传自己的 context，或者去掉视图），这 6 处一起移出盘点；gorm 不再对连接池调用其中某个方法时，那一处单独移出。
   - **每个任期从新状态开始。** 一个成员在同一个代际内失去又重新获得领导时，`Controller` 对象被复用，它的内存表（池记忆、准备视图、睡眠推送、排空计时、dGPU 推送、镜像等待、节点替换、下载依赖、模型同步、事件路由、观察刷新、冷却、驱逐阶段、放置等待、放置提示等）带着上一任期的内容（G30）。`Controller.Run` 开始时清空这些表（`beginTerm`），由任期从库里重建；`TestEveryControllerFieldIsTermClassified` 要求每个新字段要么列入任期记忆，要么写明为什么跨任期保留（配置、依赖、每次 `Run` 自己重建的）。其他有内存状态的工作者同理：自动化每个任期新建求值器（驻留的空闲起点即任期开始），server_dial 清空退避，批处理清空模型状态缓存，卡健康在任期开始时用库里打开的记录替换内存（`Tracker.Reload`：别的成员领导期间关闭的记录不会被再次写开，它新开的记录不会再开一条）；健康检查的最近结果保留（那是本成员上一任期的真实结果），任期开始时立即重新检查一轮。
   - **每个任期开始后先等一个完整空闲窗口，再按空闲做出让、轮转与排空（2026-12-07 接受，GWKS-833）。** [ADR 0096](0096-inference-streams-survive-a-session-move.md) 让换主前已经开始的推理流留在旧 leader 的退役数据通道上跑完，而不做跨进程在途计数；新 leader 上网关与计量的在途计数从零开始，看不到那些仍在旧通道上的流。因此，控制面集群成员的每一个新领导任期开始后，在由本任期自己观察满一个完整空闲窗口之前，不把本成员网关看到的零在途当作实例空闲：
     1. **驻留仲裁的空闲出让（`ReasonIdle`）**：空闲时长从本任期评估器启动时刻（`Evaluator.started`）起算，至少满该部署自身的空闲时限 `IdleSec`（`Policy.IdleRelease()`）且期间未见新请求，才按空闲让卡（单机与集群均如此）。
     2. **分时轮转（`ReasonTurn`）与驻留仲裁排空（`unfinished="wait"`）**：集群成员的新任期在启动后满该部署自身的空闲时限 `IdleSec` 之前，不按 `ReasonTurn` 触发分时轮转（含重叠纠正 `settleOverlap`），也不在排空中因本成员网关 `InstancesInFlight == 0` 跳过或提前结束排空（仍以策略的 `UnfinishedWaitSec` 为排空上限；更高优先级且策略为 `unfinished="abort"` 的立即抢占不属于空闲判定，不延迟）。
     3. **控制器对排空中实例的移除（`controller/drain.go`）**：集群成员的新任期在 `Controller.watchingSince` 起满一个完整空闲窗口（`DefaultTermDrainIdleWindow = 60 s`）之前，不因本成员网关 `InFlight == 0` 提前移除排空中的实例（仍以 `drainMax = 5 min` 为上限）。
     4. **Agent 升级的节点排空（`agentupgrade/drain.go`）**：集群成员的新任期在 `Service.Run` 启动起满一个完整空闲窗口（`TermIdleWindow = DefaultDrainTimeout = 60 s`）之前，不因本成员网关 `InstancesInFlight == 0` 提前结束排空并下发升级（其余节点不再提供副本或管理员停止批次时照常退出）。
     **边界**：超过上述空闲窗口仍在旧 leader 退役数据通道上运行的推理流，新 leader 仍看不到它的在途计数，窗口期满后可能将该实例判定为空闲而出让、轮转、移除或重启 agent，从而切断该流；这是不做跨进程在途计数（ADR 0096）所接受的边界。单机 server 不存在旧 leader 的退役通道，除空闲出让仍从启动时刻起算外，轮转与排空不额外等待。
   - **任期交接（2026-12-09 补充，提议中，已实施（#769））。** 上一条保证每个任期从新状态开始，但没有规定上一个任期结束时在途的工作（已下发、还没落地的命令，已占住、还没结清的认领）由下一个任期怎样接上。下一个任期可能在另一个成员上，它从没见过上一个任期的内存。做对了的工作者各自写了接法（控制器在任期开始时结清缓存操作与网络测试，`RecoverCacheOperations`、`InterruptRunningNetworkTests`；评测的 `FailInterrupted`，[ADR 0124](0124-benchmark-runs-queue-on-conflict.md) 决策 6；Agent 升级的 [ADR 0090](0090-bounded-parallel-agent-upgrades.md) 决策 10），没写的就悄悄丢了，或者留下没人收拾的东西：驻留仲裁设在本成员网关上的排空只在内存里，任期在排空途中结束后没有谁撤销，网关一直不给那个醒着的副本派请求，经这个成员到达的请求被当作它在休眠而挂起（GWKS-979）。改为：
     1. **每个只在 leader 上的工作者在注册时声明交接，二选一。** `leaderterm.Resumes("从哪里读回")`：下一个任期开始时（或它的第一轮）从复制库读回上一个任期留下的工作，结清或接着做；`leaderterm.Forgets("为什么可以丢")`：明确接受丢失，写明后果为什么可以接受（只是缓存、晚一轮、客户端会重试）。交接是 `Leader(name, handover, run)` 的必填参数：零值、说明为空都被 `NewPlan` 拒绝，`assembleBusiness` 在任何循环运行之前校验整张表；每个成员上的工作者没有任期，带交接同样被拒绝。扩展模块里放在 `OnLeader` 的 `Service` 还要实现 `LeaderHandover`（`Handover()` 返回 `app.Resumes` 或 `app.Forgets`），否则 `New` 失败。
     2. **`Resumes` 只能从别的成员也读得到的地方读回**：复制库，或 agent 会再次上报的事实；本成员的内存、本成员数据目录里只此一份的文件都不算。读回在任期开始时做，不靠上一个任期在结束时写下什么，因为上一个任期可能是被隔离、被杀掉的。
     3. **会改变共享资源、丢了又有害的在途命令，先写成持久的事实再执行**，下一个任期才能按 `Resumes` 读回（定时的占位、SSH 恢复的占位就是这样做的）；只在内存里的在途命令只能声明 `Forgets`，所以写不出可以接受的理由时，就得先改成持久的。驻留仲裁的唤醒与休眠本来就是复制库里部署的期望状态，新任期读得到，不需要另写意图；只在内存里的是它设在网关上的排空，按 `Forgets` 在任期结束时撤掉（[ADR 0059](0059-service-levels-and-the-residency-arbiter.md) 2026-12-09 修订第 7 条，GWKS-979）。
     4. **守卫。** 单元测试 `TestEveryLeaderWorkerHasAHandoverCell`（不带标签）要求社区版的每个只在 leader 上的工作者有交接说明，并在 `leaderHandoverCells` 里列出三成员交接矩阵（`TestEveryControllerHandsOverOnEveryWayLeadershipEnds`，`hamatrix` 标签）里带着它的在途工作穿过换主的行，或者登记为缺口并写明原因；列出的行必须是矩阵源码里定义了的。缺口数是预算 `leader_workers_without_handover_cell`（初值 14，只降不升），所以新的只在 leader 上的工作者要带着自己的矩阵行加入，否则就是一次有记录的放宽。API 的处理函数不再起脱离请求与任期的后台工作（预算 `api_detached_contexts`，初值 3）：要在后台做，就登记成声明了交接的工作者。
     5. **读回在每个任期开始时做，写复制库要过任期（2026-12-09 补充，GWKS-914、GWKS-1005）。** 一个成员的业务代际可以跨好几个任期，代际开始时读进内存的东西到它当上 leader 时可能早已过时：插件的推送状态原来只在代际开始时读一次，新 leader 执行的是那时的快照，之后在别的成员上新建的覆盖不执行、已删的仍执行，推送表停在旧代数，换主或推送都纠正不了。改为：`Resumes` 的读回在每个任期开始、工作者开工之前做，不沿用代际开始时的快照；代际开始时为了让每个成员都能作答而读的那一份只读不写，记录类的写入（掉线记录、版本标记）留给任期的第一次提交。只在 leader 上的工作者写复制库时带调度代际的围栏（`store.WithSchedulingTx` 的同一个代际，`ErrStaleSchedulingGeneration`）：另一成员的任期已经开始、或本进程已失去这一角色时，旧任期的写整批拒绝、什么都不写，还在等它的请求收到带码的拒绝（推送状态是 `PLUGIN_STATE_TERM_ENDED`），不返回「成功但不生效」。工作者建在任期视图的存储上（`App.termStore`），任期结束后的写入（停止期间与最后一次提交）在任期结束后的最终写入期限内完成或放弃。守卫：`TestEveryLeaderWorkerIsBuiltOnTheTermStore` 要求每个只在 leader 上的工作者在 `leaderWorkerStores` 里声明建在任期视图上，或写明为什么用成员自己的存储，并检查应用直接运行的工作者的函数体不去拿成员的存储；用成员存储的项数是预算 `leader_workers_on_member_store`（初值 0，只降不升）。
   - **交接表**（社区版服务器，与上面的归属表对应；`businessWorkerPlan` 里每一行的交接说明是这张表的原文）：

     | 工作者 | 交接 | 从哪里读回，或为什么可以丢 | 交接矩阵的行 |
     |---|---|---|---|
     | `controller` | Resumes | 每个部署按库里的期望状态重新协调，任期记忆从库里重建（`TestEveryControllerFieldIsTermClassified`）；任期开始时结清上一个任期留下的缓存操作与网络测试；Agent 升级按存储的阶段（`RecoverAgentUpgrades`；排空偏好按 ADR 0090 决策 10 丢弃） | C1、C2、C3 in flight、C4、C5 |
     | `automation` | Forgets | 唤醒与休眠是复制库里部署的期望状态，下一个任期读得到；定时 occurrence 按占位（`last_fired_at`），驻留的恢复列表与轮次从事件日志读回；本任期设在本成员网关上的排空只在内存里，任期结束时撤掉：占卡方还没睡，照常服务，新任期需要时再让它让卡 | C3 schedule |
     | `health_checks` | Forgets | 结果只在内存里：新 leader 的历史从它自己在任期开始时检查的那一轮起；被任期打断的检查不记录 | C11 |
     | `benchmarks` | Resumes | 任期开始时把上一个任期留在运行中的评测写失败（`FailInterrupted`），排队的从库里重新准入 | K1 |
     | `stale_nodes` | Resumes | 库里的心跳（`last_seen_at`）；每一轮是一次写，不会做一半 | 缺口 |
     | `event_retention` | Resumes | 超过截止时刻的事件就是待做的工作；被打断的清扫留下的，由每个任期开始时的那次清扫删除 | 缺口 |
     | `cluster_nodes` | Forgets | 一次清扫发现已离开的节点只记在内存里：新任期要再连续发现两次才删除，晚一个清扫间隔 | 缺口 |
     | `server_dial_redial` | Forgets | 重拨退避只在内存里；新任期从零退避立即拨库里每个 server_dial 节点，被打断的拨号重新拨 | 缺口 |
     | `ssh_recovery` | Resumes | 节点行里的恢复阶段、次数与上次探测；被打断的一轮在存储的退避允许后由下一个任期的第一遍重新占住（`ClaimNodeRecoveryRound`） | 缺口 |
     | `pd_verifier` | Resumes | 时间线上还没有校验记录的 prefill 实例；被打断的校验没有记录，再校验一次 | 缺口 |
     | `card_health` | Resumes | 任期开始时从库里读回打开的失败记录（`Tracker.Reload`）；任期结束时在最后写入的期限内写下待写的，agent 会再次上报卡的状态 | 缺口 |
     | `usage_report` | Resumes | 已送达的最后一天（`UsageReportLastDay`）；进程内的计数与没送达的那一天只在内存里，丢失；记下这一天之前被打断的发送会再发一次 | 缺口 |
     | `notices` | Forgets | 取到的通知是缓存，下一次取再填；已读标记在库里 | 缺口 |
     | `debug_session` | Forgets | 任期结束时会话随之结束，结束原因写进复制库的会话记录（集群上 `leader_change`，单机 `server_stopped`），不在下一个任期接着采集；采集的文件留在运行它的成员上，按 [ADR 0120](0120-member-local-data-in-a-cluster.md) 决策 3 诊断包的规则处理；下一个任期开始时把仍记为打开的会话（旧 leader 没来得及写结束的）记为随换主结束，新 leader 显示这条记录。诊断信息收集同样只在发起时的任期内运行，读记录走任期视图：任期结束时正在进行的收集被停下，在最终写入时限内记为失败，原因码 `DIAGNOSTICS_COLLECTION_TERM_ENDED`，不在下一个任期接着收集，由管理员重新发起；两个任期之间发起的收集以同一个码拒绝（503）；进程停止时留下的运行中收集读出为失败 `DIAGNOSTICS_COLLECTION_INTERRUPTED`，下一个任期开始时按此写回（GWKS-1024） | T1 |
     | `batches` | Resumes | 库里未完成的批次，从检查点接着执行；在途请求重发，没有部分结果文件的成员从头执行 | 缺口 |
     | `usage_rollup` | Resumes | 还没汇总的已结束日（`usage_rolled_days`、`stats_rolled_days`），每个任期从保留期的起点重新找；调度活动在每个任期开始时按事件保留截止点从复制库事件重放 | 缺口 |
     | `metering` | Resumes | 计量周期与写出者的行（`metering_periods`、`metering_writers`）：每一遍从最后一个关闭的小时接着关；一分钟分几个经调度代护栏的事务写出；被任期打断的一分钟不在它所在小时的 `card_samples` 里，写了一部分的仍计在 `partial_samples` 里 | M1 |
     | `usage_backfill` | Resumes | 回填进度（`UsageRollupState`）；读的是当时 leader 自己的请求日志 | 缺口 |
     | `extension_plugins` | Resumes | 任期开始时、任何插件启动之前从库里重新读回推送状态（最新代数的推送表、生效的覆盖、掉线记录）；被另一个任期取代的任期不再写入，它还在处理的推送或覆盖以 `PLUGIN_STATE_TERM_ENDED` 拒绝、重新提交；下一个任期按本成员保存的包重新启动每个已启用的常驻插件，还在健康门里的升级在任期结束时回滚 | 缺口 |
     | `extension_scheduling_holds` | Resumes | 库里的调度保持：每个任期从对整个集群的一遍开始 | 缺口 |
     | `replicated_settings_seed`（只在集群上） | Resumes | 复制库里还不存在的设置行：每个任期开始时经任期视图补写仍缺的回退值，从不替换已有的行，所以被任期打断的补写由下一个任期写上 | 缺口 |
     | 企业版模块的 `OnLeader` 服务 | 模块声明 | 由模块各自声明，企业版的测试逐个核对 | 企业版自己的用例 |
   - **换主间隙里的按请求唤醒。** 网关的唤醒需求（`SetWakeDemand`）与放置等待的通知每个代际只设一次，设成一个转发器（`termWake`），任期运行时转发给本任期的自动化，任期之间什么也不转发。所以从成员成为 leader 到它的第一个任期开始（以及任期重启之间），给按请求唤醒的睡眠部署的请求照常被挂起，不会立即得到 asleep；下一个任期的第一轮（`Tick` 里的驻留仲裁读网关的挂起表）找到它并唤醒。挂起有 `HoldMax` 上限，停机时被拒绝，与平时相同。
   - **幂等与重复。** 只在 leader 上是主要的防线；但换主时旧任期可能还没看到失去（今天的观察间隔与 0110 的持有期内），两个成员的任期可能短暂重叠。所以有外部副作用的工作者还要在复制库里**先占后做**，或者动作本身幂等：
     - 定时：动作之前用一次条件更新占住 occurrence（`last_fired_at < at` 才写，按 `RowsAffected` 判断是否由本次占到），占到的一方才执行；写不了占位就不执行，下一轮再试。原来是先执行后标记，leader 在动作中途切换会让新 leader 再执行一次；改后一个 occurrence 至多执行一次（动作中途被打断的 occurrence 不重做，与原来「失败不重试」一致）。
     - SSH 恢复：第一次碰主机（探测）之前，用一次条件更新占住这一轮（`recovery_attempts` 与读到的 `last_probe_at` 都没变才写成 `probing`，按时刻比较，不受旧行的时区写法影响）；没占到的成员以 `RecoverySkippedInProgress` 跳过。
     - 等待唤醒：每轮重读实例的睡眠意图，已经醒了或不再等待的实例退出等待，动作本身幂等；不另加占位。
     - 其余只在 leader 上的工作者的写入（标离线、清扫、保留删除、健康记录）重复执行也只是重复同一个结果。
   - **批处理文件在成员本地。** 输入文件只在接收上传的成员的 `batch-files/` 里（备份也不含），leader 可能没有。集群成员（`batch.Config.FilesElsewhere`）上，执行器在占用执行槽之前看输入文件在不在：不在就不启动、不写 Failed，批次保持原状态，错误字段写码 `input_file_not_on_member`（经 `errors` 字段可见），每分钟再看一次，找到文件就清掉码并执行。不需要输入文件的结局不被持有：取消中的批次按取消收尾，过了完成窗口的批次按过期收尾，都用本成员已有的部分结果（没有输入文件，就没有为未完成的请求各写一行 `batch_expired`）。单机仍按原来的规则失败。部分结果文件（`.results`）同样只在执行过它的成员上：新 leader 有输入文件而没有部分结果时从头执行，已完成的请求会重发。文件如何在成员之间可得是另一份 ADR（成员本地数据，G05），本补充只保证没有成员因为本地缺文件把批次写成失败，也不会让批次永远停在非终态。（2026-12-08 更新：[ADR 0120](0120-member-local-data-in-a-cluster.md) 决策 1 的输入、输出与错误文件部分已实施（GWKS-797）：文件先到多数成员再提交，缺文件的执行器先从持有者取回，`input_file_not_on_member` 收窄为没有可达的成员持有它；备份包含已提交的文件。部分结果文件仍按上文。）
   - **时钟。** 标离线（`MarkStaleOffline` 比较本机墙钟与 `last_seen_at`）与 SSH 恢复（宽限与退避）用成员自己的墙钟；只在 leader 上运行后，不再有几个成员按各自的时钟对同一批节点下不同的结论，判断只按当时 leader 的时钟。成员之间的时钟如何定义是另一份 ADR（G21），不在本补充内。
   - **与决策 9 的关系。** 资格确认过期的宽限期里，「控制器以外的后台工作者都保留」改为：只在 leader 上的工作者与控制器同属一个任期，进入宽限期时随控制器一起停止，恢复时按第 3 步一起开始新任期；每个成员上的工作者保留。

3. **存活、就绪、业务准入是快照的纯函数。** `memberstate` 提供三个函数，输入只有快照、当前时间和路径类，不做 I/O：

   - `Live(s)`：进程能回答 HTTP 就是 200。成员不报告「活着但不健康」：不可恢复的状态一律退出进程（决策 6），所以存活没有否定的情形。`/healthz` 的正文按 GWKS-652 的形状给出构建信息，业务开放时附带计数，计数失败时省略，状态码不受影响。
   - `Decide(s, now, class)`：对一个请求给出 `serve`（本成员领导）、`forward(leader)` 或 `refuse(reason)`。依次要求：启动阶段为 `serving`；维护阶段为 `serving`（否则 `cluster_upgrade`）；代际已装上；`now < ProofValidUntil`；`LeaderFresh`（否则 `no_known_leader`）；本成员是 `Leader` 时，若 `class` 是 `business_write` 且决策 7 的写入拒绝条件成立则 `refuse(storage_full)`，否则 `serve`；不是时 `Route` 不为 `down`（否则 `leader_unreachable`）则 `forward`。不是 leader 的成员自己也要有有效的资格确认才转发，与今天相同。
   - `Ready(s, now)`：与 `Decide` 的前四项和 `Route` 一项相同，**不看 `LeaderFresh`**（ADR 0106 决策 2），并且资格确认还剩至少档位的就绪余量 M（`proof_headroom`，决策 10）；决策 14 起另要求本成员的数据库节点没有失去多数、没有 leader 的时间不超过 H（`no_known_leader`），以及业务库读取者的结果是就绪。

   **不变式：readyz 与业务读同一份快照，条件来自同一组纯函数。** readyz 回 503，则此刻的业务请求也会被拒绝，代码相同；readyz 回 200，则此刻的业务请求会被处理（本地，或转给一个判定可达的 leader）。有意的例外只有三处，第一处在 readyz 503 一侧，后两处在 readyz 200 一侧（决策 14 在 readyz 503 一侧另加一处：节点判定失去多数时 readyz 回 `no_known_leader`，业务仍按观察判定）：
   - **资格确认到期前的就绪余量 M 内**（决策 10），readyz 先回 503 `proof_headroom`，业务仍被处理：入口先停止选择这个成员，业务后关闭。M 是参考入口摘掉一个成员所需的时间加 1 s，例行续期的抖动不会跌进去。
   - **观察不到 leader 时**（`LeaderFresh` 为假），readyz 仍回 200（本成员的数据库节点判定失去多数时除外，见决策 14），业务回 503 `no_known_leader`，没有任何内容被提交，客户端可以重发。理由与数字见「不采用的方案」。被分区到少数派的成员到不了 leader：决策 14 起，它的节点竞选不成、没有 leader 超过 H 后 readyz 回 503 `no_known_leader`，入口在 `fall` 次检查内摘掉它（之前是业务库读取的读取时限，决策 10：`standard` 约 7 s，`slow-storage` 约 20 s）。它续不了资格确认（续期是一次多数写），对等方也都不回答它，所以没有答复的续期不再承接接纳（决策 11）：`proof_headroom` 在上次成功后 W − M 出现、持续 M，接纳在 W 时关闭，此后只有成功的续期能重新打开。第 5b 步去掉读取之后，摘出就只靠 `proof_headroom`，上界 W − M 取决于集群自己的写路径，与选举快慢无关。
   - **所有成员都没有空间时**（决策 7），`business_write` 得到 507；读、推理、登录与 agent 接入照常，readyz 说的是这些。

   快照与真实情况之间的滞后由决策 1 表中各生产者的周期决定，本 ADR 不消除它，只保证两个回答出自同一份快照、不互相矛盾。

   各状态下的确切说法（契约测试按此断言）：
   - **观察不到 leader：** readyz 200（本成员的数据库节点判定失去多数时 503 `no_known_leader`，决策 14）；带令牌的 `/api/v1/healthz` 中 `business_ready` 跟随 `Ready`（为真）；升级进度中业务开放为真；业务请求 503 `no_known_leader`；新的 agent 控制连接 503 `no_known_leader`，中继不替它挂着等 leader，agent 经入口重连。
   - **资格确认过期：** 从 `ProofValidUntil` 到期起，代码是 `proof_expired`；资格确认的所有者发布「没有有效证明」之后（最多一个续期间隔）是 `proof_missing`。两个代码按这个先后出现，都是快照的函数。

   **成员上的 readyz 不再执行业务库读取。** 今天 readyz 经路由跑一次 `CheckBusinessReads`（`api/readiness.go:15`），为了不让读取期间资格变化而发布过时的 200，gate 另有读后、发布前两次复核（`business_handler_gate.go:178-288`）。资格确认的多数写入走同一条到 leader 的路径（dqlite 上 follower 的读也转给 leader），说明「本成员的客户端此刻能到达一个可写的 leader」，至少与一次读取一样强，但更旧：续期成功时最多 W − M（决策 10：`standard` 约 10 s，`slow-storage` 约 22 s）。这期间 readyz 看不到的有：业务表损坏（节点、用户，`store/business_readiness.go`）、公开设置文档无效、业务开放期间维护阶段的变化（今天每次 readyz 都核对，`RequireServingMaintenancePhase`）、装上了但坏掉的 API 路由。单机 server 的 readyz 不变。它作为单独的一步落地（决策 8 的 5b）。

4. **路径只在最外层分类一次，同一张表驱动生产代码和契约测试。** `memberstate` 里有一张表，每行是（方法、路径的精确值或前缀、`lane` 查询参数、路径类），另一个维度是接受连接的监听器的功能（由适配器传入）。路径类：

   | 路径类 | 路径 | 处理 |
   |---|---|---|
   | `probe_live` | `GET /healthz` | 本成员回答，`Live` |
   | `probe_ready` | `GET /api/v1/readyz` | 本成员回答，`Ready` |
   | `probe_member` | `GET /api/v1/healthz` | 本成员回答，带令牌，正文附快照的摘要（今天的 `live`、`business_ready`、`schedulable`、`entry_candidate`、`business_refusals`，以及决策 7 的余量级别）；摘要在压缩之前并入，请求带 `Accept-Encoding: gzip` 时字段照样在（GWKS-659：今天 `serveMemberHealth` 解不开压缩后的正文，原样转发，字段丢失） |
   | `public_state` | `GET /api/v1/cluster/upgrade-progress` | 本成员回答，业务开放与否都答 |
   | `member_only` | `/_member/` 前缀 | 公开监听上一律 404；只由成员通道回答 |
   | `agent_ctrl` | `GET /api/v1/agent/connect`，`lane` 为空或 `ctrl` | 中继，按 `Decide` 决定能否接入 |
   | `agent_enroll` | `POST /api/v1/kube/enroll`、`POST /api/v1/slurm/enroll`（凭接入令牌）、`POST /api/v1/slurm/gpu-nodes`（Slurm agent 凭节点令牌的定期上报），`api/api.go:76-80` | 按 `Decide`；决策 7 的写入拒绝不适用。监听器功能按 `FunctionOf` 仍是控制台（它只把接入、`/install.sh`、`/dl/` 算作 agent 路径），与今天相同；类名只说明它不受 507 影响 |
   | `agent_data` | 同一路径，`lane=data` | 按 `Decide` 本地处理或转发 |
   | `inference` | `/v1`、`/v1/` 前缀 | 按 `Decide`；决策 7 的写入拒绝不适用 |
   | `auth` | `/api/v1/auth/` 前缀 | 按 `Decide`；决策 7 的写入拒绝不适用，管理员在没有空间时仍能登录、看到横幅 |
   | `business_write` | `/api/` 下其余路径，方法不是 GET、HEAD、OPTIONS | 按 `Decide`，决策 7 的写入拒绝只作用于这一类 |
   | `business_read` | 其余（控制台页面、下载、`/api/` 下的读） | 按 `Decide` |

   最外层的入口处理器（取代 gate、`memberServiceHandler`、`wrap` 里的路径判断）对每个请求做一次分类、读一次快照；先按监听器功能过滤。监听器维度严格取自今天的 `serverconfig.FunctionOf`（`serverconfig/listen.go:231-240`），不另起一份：`/healthz` 在每个监听器上都答；`/api/v1/agent/connect`、`/install.sh`、`/dl/` 只在带 agent 功能的监听器上；`/v1` 只在带网关功能的监听器上；其余只在带控制台功能的监听器上。不符合的在任何成员上都是 404，不转发。表的测试逐行断言它与 `FunctionOf` 给出同一个功能。然后再按 `Decide` 本地处理、转发或拒绝。分类结果与决定放进请求的 context，内层只读 context，不再按路径特判。平台限制的放行表（`api/platform_limit.go:73-75`）中的探针行由这张表派生。这张表同时是外层链契约测试的输入（见「验证」）。

   **业务关闭的成员上的 `probe_member`（2026-12-05 补充，产品负责人 2026-12-06 接受，已实施）。** 上表说 `probe_member`「本成员回答，带令牌」，没有说业务关闭的成员怎么答。今天的做法：关闭状态的 gate 不接纳业务时（没有装上代际；资格确认不接纳，包括决策 9 的宽限期，那时代际仍装着；集群升级窗口），带令牌的 `GET /api/v1/healthz` 与业务请求一样由 gate 在代际之前回答，是这个状态的关闭拒绝：503，`X-Gpuworks-Refusal` 带 readyz 此刻给出的同一个代码（例如 `no_business_generation`；`proof_expired`，之后 `proof_missing`；`cluster_upgrade`，带 `Retry-After` 与产品码 `CLUSTER_UPGRADE_IN_PROGRESS`；决策 13 落地后按它替换），带不带 `Accept-Encoding: gzip` 一样。gate 只放过升级进度，存活探针由它按构建信息回答，其余请求（含 readyz，readyz 只是不等）都回关闭拒绝；令牌又要对照业务库核对，而没有代际时业务库不可读。这一条把它写成规则：`probe_member` 在 gate 接纳业务时按上表回答，gate 不接纳时回这个状态的关闭拒绝。判断看的是 gate 是否接纳（资格确认接纳且代际已装上），不是 `businessOpen()`：到 leader 的成员通道不通（`leader_unreachable`）或时钟偏差关闭（`clock_skew`）时，`businessOpen()` 为假（`app/business_handler_gate.go` 的 `businessOpen`，经 `memberForward.businessRefusal`），但 gate 照常接纳；公共端的转发层（`app/member_forward.go` 的 `wrap`）在成员探针里对这两种拒绝只拦 readyz（业务请求与 agent 接入照样被拒），带令牌的 healthz 照常在本成员回答，所以这时成员按上表回答摘要，`business_ready` 与 `entry_candidate` 为 false（`app/member_service_http.go` 的 `memberHealthAnswers`）。重新开放期间（决策 13 第 3 条）readyz 的 `leader_unreachable` 按 `cluster_upgrade` 回答，gate 照常接纳，healthz 同样回答摘要。外层链契约测试的表（`closedCells` 与 `stateClusterUpgrade` 一行，以及 `routeDownCells` 与 `stateClockSkew` 两行）已按此断言。
   - **一处时序差。** readyz 不等，带令牌的 healthz 与业务请求一样，在资格确认正在恢复时最多等 3 s（`businessTransientReopenWait`）看它是否重新打开，所以它的回答可能晚于同一时刻 readyz 的回答。
   - **代价。** gate 不接纳期间，运维用令牌问一个成员拿不到快照摘要（`business_ready`、`entry_candidate`、`business_refusals`、`clock_offset`、`certificate_expires_at`、决策 7 的余量级别）。不带令牌的入口探针不受影响：`/healthz` 照常 200，readyz 的 503 与拒绝代码已经说明这个成员为什么不接纳；升级进度照常回答。
   - **不采用：gate 不接纳时也回答摘要。** 没有代际时，这需要一条不经业务库的令牌核对（缓存的会话或成员本地的凭据），是新的鉴权路径；代际仍装着时（宽限期）技术上可以放行，但那样同一个探针在关闭的几种状态里有两种回答方式。保持一条规则，换来的只是关闭期间少看几个字段，而关闭的原因 readyz 已经给出。有证据表明运维在关闭期间需要这些字段时再议。

   监听器功能的缺口（背景第 6 条）不等本决策：在 `memberRuntime.handler` 里把 `routeByFunction` 移到 `wrap` 外面就能单独修掉，由 GWKS-660（PR #335）先做（决策 8 第 1 步）：在 `a.memberHandler` 外面加一层按监听器功能的分类，关闭状态的 gate 同样包上。

5. **成员通道上，转发来的客户端请求与成员自己的调用分开授权。** 成员证书只证明「这一跳来自被接纳的成员」，不给被转发的客户端任何权限：
   - 转发方给每个转发的请求加转发标记（今天已有的 `X-Gpuworks-Member-Remote-Addr`，由 `proxyTo` 的 `Rewrite` 无条件设置，`member_forward.go:477`；Go 在 `Rewrite` 之前就移除逐跳头，客户端无法用 `Connection:` 把它去掉；中继改接同样无条件设置，`member_agent_relay.go:80`；数据通道也经 `proxyTo`）。公开监听在分类之前剥掉客户端带来的这些头（`member_forward.go:290-292`，保留）。
   - leader 一侧先看标记，再看路径：带标记的请求只能进入路径表里的 `agent_*`、`inference`、`auth`、`business_*` 类，`member_only` 一律 404（这一半已由 #330 落地，`member_forward.go:242-245`）；不带标记的请求只能进入 `member_only` 类（`/_member/ask/`、`/_member/reach`），其余 404。成员专用的处理器自己再核对一次 context 里的调用种类，不依赖调用方已经分派对。
   - 这是对 GWKS-641（公开端 404）的另一端补齐：即使某个成员版本有缺陷、把成员路径转了过来，leader 也不会以成员身份回答它。成员自己的注册监听器（升级步骤）是另一个监听器，不变。
   - 与旧成员混跑兼容：今天的转发与中继都带这个标记，leader 对缺少它的转发请求已经回 400（`member_forward.go:262-266`）；不带标记的只有成员提问（`member_ask.go:71`）与 0106 的探测。

6. **数据库辅助程序只崩溃、靠外部监督恢复。**
   - helper 意外退出时 server 记一行带码的退出原因后以 1 退出，不在进程内重启 helper：连接池无法原地修复（`database_supervisor_linux.go:53-61`，保留）。退出原因按 helper 的退出状态给码：原生层因本地写失败而有意停止（GWKS-656 方案 A 约定的固定退出码）、被信号终止、其他退出；码与 en/zh 文案随实现补齐（ADR 0067）。
   - **成员只在集群安装生成的服务单元下受支持**（`Restart=always`、`RestartSec=3`，`selfinstall/unit.go:64-66`）：3 秒的间隔使 systemd 默认的启动次数上限永远到不了，磁盘一直满时成员每 3 秒重试一次而不被放弃。多成员的测试夹具必须模拟同样的监督，没有监督的夹具里「释放空间后未恢复」是夹具产物。
   - **恢复靠谁：** 运维只负责释放空间或修复存储；进程由服务单元拉起；helper 以 follower 身份重新加入并追上日志；资格确认通过后业务代际自动装上，readyz 随快照变为 200。全程不需要人工的集群操作。
   - **磁盘满时：** 原生层的修复（不再断言，改为有理由地停止）在企业仓库的补丁集里做，按 GWKS-656 方案 A；它是兜底，常见情形由决策 7 在写满之前避开。

7. **成员数据目录的余量。** 三个投票成员时，写满 leader 卷的那一笔通常已由两个 follower 提交并向客户端确认成功，随后 leader 本地写失败、进程退出（GWKS-656）。客户端几乎看不到 ENOSPC；follower 卷满对客户端不可见，空间释放后约 1.5 s 追上。所以余量的作用是让 leader 在写满之前让位，并让运维提前看到。

   - **所需空间：** 一个快照是整个数据库的副本，新快照写完之前旧的不删，所以再做一次快照需要约一个快照大小的空闲；开着的日志段每个预分配 8 MiB，通常有两个。取 `S` = 数据目录里最新快照文件的大小，下限 64 MiB（空库也在小卷上告警）。快照之间 `S` 会长；raft 存储保留的快照份数实现时确认，阈值按实际份数调整。
   - **两个级别：** 可用空间低于 `2 × 8 MiB + 2 × S` 为 `low`（最小 144 MiB），低于 `8 MiB + S` 为 `critical`（最小 72 MiB）。回到更好的级别要连续两次采样都高于阈值，避免在阈值上来回跳。每 10 s 一次 `statfs`，与节点数、请求数无关。192 MiB 这类小卷会一直处于 `low`，这是阈值有意给出的提醒。
   - **数据目录是共享的卷。** 阈值只计数据库自己的需要；同一个卷上还有不复制的写入方：`logs.db`、`metrics.db`、`stats.db`、批处理文件、评测产物（`analytics_api.go:123-125`，`opsstats.go:85`，`app.go:271`），1000 个节点时它们的增长远大于数据库。它们不经过 `Decide`，不受下面写入拒绝的约束，由下面的摄入限流处理；部署文档建议把成员的数据库目录放在单独的卷上。
   - **级别变化时：** 日志里记一行（只在边沿上记，不每次采样记），带码 `MEMBER_STORAGE_LOW` 或 `MEMBER_STORAGE_CRITICAL` 与参数（成员、可用字节、总字节、所需字节），en/zh 文案随实现补齐；带令牌的 `/api/v1/healthz` 的成员摘要、`cluster status` 与诊断检查 `member_storage_headroom`（`low` 为 `warn`，`critical` 为 `fail`）给出同一级别。管理员横幅由 leader 显示：leader 每 30 s 经成员提问（`/_member/ask/`，决策 5 的成员调用）取另外两个成员的级别，共两次请求。
   - **提前交出 leader：** leader 自己进入 `critical` 时，向一个级别为 `ok` 的投票成员交出 leader（`cluster.Database.Transfer`，与升级的 `lead` 步骤同一个操作），每个成员两次交出之间至少隔 5 分钟；维护阶段不是 `serving` 时不交接，不与升级的 `lead` 步骤抢。横幅用的级别最多旧 30 s，所以交接之前再向目标问一次级别，仍是 `ok` 才交。目标必须是 `ok` 而不仅仅不是 `critical`，两个都快满的成员不会来回交接。交接不释放空间：原 leader 照样在本地做快照，它变成一个写满也能存活的 follower（GWKS-656 已证明这条路径合法），而不是一个写满后退出的 leader。交接本身就是一次 leader 变化，会话按 0110 迁移、进行中的推理流按 0096 跑完；不交接时同样会有一次 leader 变化（leader 写满后退出），还要再加一次进程重启，推理流也会断。
   - **都没有空间时：** 没有 `ok` 的投票成员可交时，leader 继续领导，不交接；它自己处于 `critical` 期间：
     - `business_write` 类的请求得到 507 `SERVER_STORAGE_FULL`（决策 3 的 `Decide`）；`inference`、`auth`、`agent_*` 与读照常。这只拦住管理接口的修改，量很小；它的价值是让操作的人得到一个明确的码，而不是一次写到一半的断连。
     - **摄入限流：**
       - **指标：** leader 停止把指标写进 `metrics.db`，丢弃并计数（指标本来就是尽力而为，ADR 0064 决策 6）。
       - **日志：** leader **照常读**遥测流，读到的日志批次不入库，直接丢弃，并按实例与来源、每段时间写一条与 ADR 0064 决策 4 同格式的 `warn` 级标记行（`gpuworks: N log lines from <起> to <止> were dropped: member storage critical`），日志中心能看到缺口。不用反压：一个不读的遥测流会让 agent 的写在 30 s 写超时（`agent/conn/telemetry.go:23`）后关流重开，server 把每条新流排在上一条之后（`hub/telemetry.go:79-93`），没人读的流按每个 agent 每分钟约两条堆在 leader 上，1000 个 agent 约每分钟 0.5 GB 接收窗口与 2000 个协程，落在本来就有麻烦的 leader 上；agent 的 16 MiB 缓冲几分钟就满，之后照样在 agent 侧丢。经控制通道送来的日志（没有数据通道的 agent，ADR 0064 决策 3）在同一条件下同样丢弃并留下标记；这条路径在入库队列满时本来就整批丢弃。
       - **本 ADR 修订 ADR 0064 决策 5**：「server 端不丢遥测流上的日志」有一个例外：本成员是 leader、余量为 `critical` 且没有 `ok` 的投票成员可交时，server 读取并丢弃，留下上面的标记。其余情形不变。
       - **其他不复制的写入方：** 批处理文件与评测产物的写入入口属于 `business_write`，在同一条件下由 507 拒绝。
       - 级别回到 `low` 或 `ok` 后恢复；丢弃期间的日志不补。成员自己的复制写入（资格确认、agent 状态与心跳、控制器的写入）不受影响。
   - **就绪不变：** 级别不进 `Ready`。`critical` 的 follower 仍能跟随、空间释放后追上，把它摘出入口没有好处。
   - **集群模式下的 `SERVER_STORAGE_FULL` 只由服务状态给出，不从错误码推断**（见「不采用的方案」）。`IsStorageFull` 不变，单机行为不变。只有一两个投票成员、或两次采样之间就写满时，客户端得到的是一个普通的 5xx。

8. **迁移顺序。** 线上格式基本不变（探针的状态码、`X-Gpuworks-Refusal`、成员通道的头都沿用）。可见的变化：
   - 拒绝代码表里只出现在 readyz 的五个代码不再出现（`proof_epoch_changed`、`proof_owner_changed`、`renewal_unavailable`、`request_canceled`、`request_deadline`；`proof_headroom` 保留），随 5b；其中 `renewal_unavailable` 只出自 readyz 等续期，已随决策 10 先去掉，`request_deadline` 随决策 10 改指 readyz 的业务库读取超过读取时限；
   - 决策 7 新增的码、诊断检查、交接、507 与摄入限流；
   - 只开网关功能的监听器上，不是 leader 的成员不再转发控制台与管理接口；
   - 本成员自己让位时立即停止接纳（决策 1 末段）；资格确认过期而没有否定结论时代际保留一个资格确认窗口 W 的宽限期（随档位，决策 10），其间业务回 503 `proof_expired`，会话不断（决策 9，2026-12-03 补充）；
   - 不是 leader 的成员的时钟与 leader 相差超过 30 s 时，readyz 与业务回 503 `CLUSTER_CLOCK_SKEW`（拒绝代码 `clock_skew`），带令牌的 `/api/v1/healthz` 的成员摘要多一个 `clock_offset`（决策 12，2026-12-04 补充）。
   - 成员关闭时的 503 正文由纯文本改为产品错误 `CLUSTER_MEMBER_NOT_READY`，状态码与头不变（决策 15，2026-12-05 补充）。

   步骤：
   1. 先合入已开着的修复：GWKS-641、GWKS-637、GWKS-645、GWKS-652；0106（GWKS-633）合入前先修决策 1 `Route` 一行写的混跑判定。监听器功能的缺口由 GWKS-660（PR #335）单独修（决策 4 末段）。
   2. 决策 5（成员通道分开授权）独立于其余各步，先做。
   2b. 决策 9（2026-12-03 补充）：资格确认过期的宽限期，落在今天的代际装配循环与 `closeBusinessAdmission` 上，不等所有者；第 6 步把它连同装配循环一起换成订阅方。
   2c. 决策 2 末段「后台工作者的归属」（2026-12-04 补充，GWKS-705）：归属表、领导任期运行器、任期新状态与先占后做，落在今天的 `superviseControllerFrom` 上，不等所有者；第 6 步把运行器交给领导处理器。
   2d. 决策 12（2026-12-04 补充）：成员时钟偏差的测量与就绪关闭，落在今天 0106 的探测（`probeLeaderRoute`）与 `wrap` 上，不等所有者；第 4 步把它连同探测一起移到所有者下，成为快照的 `ClockOffset`，第 5a 步并入 `Decide` 与 `Ready`。
   3. `memberstate` 包：快照、纯函数、路径表、架构规则，以及从今天的来源拼出快照的适配器。这一步不改行为：入口仍走旧链，契约测试对着纯函数跑。
   4. 所有者与生产者：一个 leader 观察循环取代转发与控制器各自的观察（含决策 1 末段本成员自己让位时的立即发布），**同时**落地 `LeaderFresh`、`LeaderHeld` 与 `DatabaseRole`，以免控制器在观察失败时不再停下；0106 的探测移到所有者下；成员通道的 `Transport` 改归进程；资格确认、代际、维护与启动阶段改为带围栏的发布；`store` 的 leader 提示改读快照。
   5. 最外层入口处理器，分两步：
      - 5a：入口处理器、路径表与 `Decide`，readyz 由快照回答但保持今天的语义（含业务库读取；其中「readyz 不等续期、按此刻状态立即回答」已由决策 10 用今天的结构先行）；删除 gate、`memberServiceHandler`、`wrap` 里的路径判断与 `memberProbe`、`memberRoutePath`。纯重构。
      - 5b：决策 3 的「成员上的 readyz 不再执行业务库读取」，以及删掉读后与发布前的复核。
   6. 订阅方逐个换掉决策 2 表中的轮询，每换一个删一个；领导处理器、hub 的会话结束与兜底与 0110 同步落地。
   7. 决策 7：余量采样与级别、诊断检查与横幅、提前交出 leader、写入拒绝与摄入限流，独立于 5、6，可在 4 之后任何时候做。（ADR 0064 决策 5 指向本 ADR 的一行随本 ADR 一起加上了。）
   8. ADR 0106 的状态改为「探测归 0109 的所有者」，0096 决策 1 的触发方式按决策 2 修订。

9. **资格确认过期而没有否定结论时，业务代际保留一个宽限期（2026-12-03 补充，2026-12-03 已接受，第 2b 步已实施）。** 今天资格确认一过期（`proof_expired`），`closeBusinessAdmission` 就让整个业务代际开始停止（`closed_business_owner.go:59-69`）：会话、成员通道上的服务、后台工作者全部撤下，资格确认恢复之后要等排空（装配循环每 1 s 一次，上限 5 s，`member_business_activation_dqlite.go:95-121`）再重新装配。改为：
   - **规则：** 关闭原因是 `proof_expired`、且最近一次资格确认没有否定结论（`ProofRefusal` 为空）时，代际进入宽限期，不开始停止：会话、成员通道上的服务与控制器以外的后台工作者都保留。控制器在进入宽限期时停止，与失去角色时相同（决策 2 领导处理器的第 1 步：取消、最多等 5 s × 档位、`NoteSchedulingLeadership(false)`）；第 2b 步沿用今天控制器监督的停止（取消后等控制器退出，不设上限），5 s × 档位的上限随第 6 步的领导处理器落地。宽限期内一次资格确认成功（只有成功的续期，决策 11），就恢复业务写入与准入（见下面的「恢复」），并按第 3 步重新开始领导（`BeginSchedulingLeadership`、启动控制器），不重新装配代际。得到否定结论、出现任何别的关闭原因、成员停止，或宽限期用完，都与今天一样立即开始停止。
   - **不变式：没有有效资格确认就不接纳新的业务请求、不提交任何经业务写入闸门的写入。** 宽限期改变的只是撤下什么，不改变放行什么：
     - `Decide` 要求 `now < ProofValidUntil`，宽限期内照样以 `proof_expired` 拒绝每一个新的业务请求（含 agent 接入），readyz 回 503 `proof_expired`；过期之前已经接纳的请求照常跑完，与今天撤下时的排空相同。其他成员经成员通道转来的请求（含中继的 agent 接入与数据通道）同样以 `proof_expired` 拒绝：代际自己的 App 不持有资格确认，成员通道上的处理器（`memberServiceHandler`）今天不查它，代际撤下时它随成员通道一起消失；宽限期里成员通道保留，所以它要显式拒绝。
     - `store` 的业务写入闸门在过期的那一刻照旧挂起（`SuspendBusinessWrites`，今天的第一步）：管理接口的写入、推理请求的计量与调度提交（经 `withBusinessWriteTx`、`WithInferenceRequest` 与调度事务）一律被拒。
     - **仍会提交的写入**与今天撤下、排空期间提交的相同：agent 的上报（节点状态 `UpdateNodeStatus`、实例状态、模型文件、评测状态）、成员自己的资格确认，以及控制器停下之前的非调度写入（约 40 处 `Set*`）。它们不经闸门，但每个事务都经 `writerGuard` 在库里核对本成员的接纳记录（`store/replicated_writer_guard.go`），成员被撤销时照样被拒；资格确认过期而没有否定结论不是撤销。agent 的上报是 agent 对自己节点的事实，记下它们不是在处理业务；它们在宽限期内照常落库，不排队，也不因宽限期丢失。控制器在宽限期开始时就停下，所以它的非调度写入不会在宽限期里与被拒的调度提交交错。
   - **撤下时已接纳的请求（2026-12-06 补充，GWKS-801，产品负责人 2026-12-07 接受）。** 上面「过期之前已经接纳的请求照常跑完，与今天撤下时的排空相同」假定撤下会排空已接纳的请求。实现并没有这样做。撤下（`closedBusinessGeneration.BeginStop`）同步取消业务代际的 context，`withinGeneration` 让代际接纳的每个请求随之结束，随后的排空等到的只是已被取消的请求。2026-12-05 soak 上一次 `material_received` 关闭时，VIP 持有者上一条已接纳的对话在关闭的同一毫秒被取消，代理回了无码的 502。这是实现缺陷。本补充只定义原文没有给出的两件事：排空的上限，以及上限之后的答复。
     - **先停接纳，再排空：** 撤下开始时，业务处理器撤下（新请求按关闭的成员回答），写入闸门挂起，控制器与后台工作者照旧立即停止。已经接纳、仍在业务处理器上的请求（含转发到实例的推理流）继续，最多排空 D = 5 s。D 与 ADR 0112 的请求排空相同，不随档位变。agent 会话、成员会话路由要等这段排空结束才停止，不在它之前，否则推理流仍随会话一起断。
     - **上限之后取消，答复带码：** D 用完仍未结束的请求被取消。还没写出响应头的请求回 503，带 `X-Gpuworks-Refusal: generation_changed` 和 `Retry-After`，与业务闸门关闭时的答复同形，客户端与入口知道可以重试。已经开始写响应的请求（流式回答）只能截断，客户端看到流中断。代理不再为这种取消回无码的 502。
     - **排空期间不经闸门提交任何东西：** 写入闸门在撤下开始时就已挂起（今天的第一步），排空中的请求的计量与调度提交被拒，与宽限期相同。排空期间仍会提交的只有上面「仍会提交的写入」那几类。
     - **与其他上限不相加：**
       - 进程停止（ADR 0112）时，撤下同样排空 D = 5 s：监听器自己的 5 s 关闭与它同时开始，两者不相加；之后停业务，总时限仍是 0112 的 10 秒。仍在跑的连接在监听器 5 s 后被断开（0112 的断开，客户端看到连接关闭，不是带码的 503），撤下的截断对它们已无效。
       - 换主时的会话结束（ADR 0110）由领导处理器在 leader 变化时进行，与撤下并行，不等排空。推理流按 ADR 0096 留在退役的数据通道上。撤下与失去领导同时发生时，两者从同一时刻开始，各自的上限不相加。
       - 宽限期内不撤下，也就不排空。宽限期用完，或被否定结论结束时撤下，从那一刻起排空 D。
     - **测试**（带标签，真实辅助程序，先在 master 上失败）：
       - 一条已接纳、正在流式输出的请求，在一次否定结论关闭后继续写完（D 内）；
       - 超过 D 的请求被取消，未写响应头的得到 503 `generation_changed` 和 `Retry-After`；
       - 成员停止时撤下排空同样的 D，不另加。
   - **恢复：** 宽限期内的恢复不要求闸门上已没有在途事务。`OpenBusinessWrites` 今天在 `active != 0` 时拒绝打开（`store/business_write_barrier.go:53-56,69-71`），而 `WithInferenceRequest` 在整个推理请求期间持有闸门（`store/inference_request.go:24-30`），只要还有一个过期前接纳的推理流在跑，恢复就会一直被拒。宽限期的恢复改用一个只属于同一代际的重新打开：只在挂起之后没有发生别的挂起（闸门的 `generation` 仍是宽限期开始时记下的值）时打开，不管在途事务。这些事务是这个代际在过期之前放行的，让它们与恢复后的新事务并存不违反任何规则；`active == 0` 的要求是给跨代际重新装配用的（先排空旧代际），那条路径不变。
   - **宽限期：一个资格确认窗口 W**（决策 10：`standard` 15 s，`slow-storage` 29 s）。一次在过期时或之前开始的续期，最迟在它自己的窗口结束时以成功、否定结论或超时告终；一个窗口内还没有成功，说明此刻确实证明不了，再保留下去只是让代际占着资源，与今天一样撤下是对的。它随存储档位变化，因为资格确认窗口本身随档位变化（决策 10）。宽限期内这个成员不接纳业务，代价只是保留的会话与工作者；换主照常由领导处理器结束会话（0110），不因宽限期推迟。
   - **失败场景（soak 第 4 轮）：** 一次存储卡顿让 leader 让位，几次选举后同一个成员在约 2.6 s 后重新当选。卡顿期间续期没有完成，资格确认过期，整个代际被撤下；1.1 s 后资格确认已经恢复，但排空与重新装配又用了约 11 s，其间 leader 以 `proof_missing` 拒绝业务，follower 转到已没有成员通道服务的 leader，得到 `leader_unreachable`，安静期内出现一次 12.8 s 的业务中断。按宽限期估算，中断缩短到约 1.1 s 加控制器重新开始领导的时间，且只在这个成员上；那 247 次对话失败中约 225 次、65 次开流中约 59 次、6 次流中断全部不会发生。
   - **只认 `proof_expired`：** `proof_canceled`、`proof_context_ended` 同样没有否定结论，但它们出自资格确认工作者自己的 context 结束（运行停止），不在本补充内；有证据时再议。
   - **对等成员的法定数只因超时而失败（2026-12-06 补充，产品负责人 2026-12-06 接受）：** 一次续期只在核对对等方材料的那一步（`remote_quorum`）超时、没有否定结论时，它就是上面说的没有否定结论：过期后本成员照样以 `proof_expired` 拒绝，宽限期只保留上面的规则保留的东西，不在宽限期里接纳业务。不因为失败只出在时序上而放宽，上面的不变式不变。

10. **资格确认的时序由存储档位推出；readyz 不等续期（2026-12-04 补充，GWKS-707）。** soak 集群（`slow-storage`，三个成员共用一套慢存储，没有注入故障）上，每个成员每秒一次的 readyz 周期性地在三个成员上同时回 503 `proof_headroom`（178 次中分别 12、32、13 次）；每个成员有 8–16 次回答超过 2 s（最长 2.9 s），178 秒里有 12 秒没有任何成员在 2 s 内回答就绪。按参考 HAProxy（`httpchk` readyz、`inter 2s`，检查超时默认等于 `inter`）65 s 内两次全部后端一起 DOWN，客户端得到 `NOSRV` 复位。业务请求本身一次也没有被拒。原因有两个：
   - 资格确认的窗口（15 s = 10 s + 授予超时）、成功后的休息（4 s）、重试间隔（2 s）与就绪余量（5 s）对所有档位一样。续期在剩 2 × 授予超时（10 s）时开始，只够一次像授予超时一样慢的续期，或一次快速失败加一次 3 s 的续期（`material_eligibility.go` 的注释已承认连续两次慢续期会跌破余量）。这套存储上一次续期要 1–3 s，单次复制日志写入 0.5–3.9 s；三个成员共用存储，于是一起跌破余量、一起被摘。
   - 余量不够时 readyz 先等一次进行中的续期，最多一个重试间隔（2 s），回答因此超过入口的检查超时。

   改为：
   - **readyz 不等续期。** 它按此刻的状态立即回答：资格确认已在余量内时，在业务库读取之前就回 503 `proof_headroom`；读取之后、发布之前按同一条规则再判一次（读取期间可能跨过余量）。不等待，不开始任何证明。这是第 5a 步「readyz 由快照回答」的一部分，用今天的结构先行：规则是 `ProofValidUntil − now ≥ M`，M 取自档位的时序；所有者落地后 `Ready` 读快照里的 `ProofValidUntil` 与同一个 M。只出自等待的 `renewal_unavailable` 不再出现。第 5b 步之前 readyz 仍做一次业务库读取，这次读取以档位的检查超时减 0.5 s 为限（`standard` 1.5 s，`slow-storage` 4.5 s）：到不了 leader 的成员（与两个对等方都断开，或一次比检查还长的选举）在检查超时之内回 503 `request_deadline`，不让入口的检查超时，入口日志里也有代码可查。`request_deadline` 因此改指「readyz 的业务库读取没有在读取时限内完成」，随 5b 一起去掉。（决策 14 起，读取移到后台读取者，以 S 为限，readyz 只看它的结果；读取时限与 `readBound` 去掉。）
   - **余量只决定入口要不要摘掉这个成员。** 业务准入仍只看 `now < ProofValidUntil`，与今天相同。M 是参考入口在 readyz 变成 503 之后摘掉成员所需的时间加 1 s，所以 `proof_headroom` 的意思是「这个成员快要停止接纳了」，例行续期的抖动不触发它。
   - **资格确认真的过期的成员照旧立即回 503**（`proof_expired`，之后 `proof_missing`）：在 gate 的入口处判定，不经业务库读取，也不等任何东西。

   **时序的推导。** 每个档位有两个输入：S，这个档位上一次例行续期最慢要多久；参考入口的 `inter` 与 `fall`。其余由它们推出（G 为成员资格授予超时，5 s）：
   - 重试间隔 I = 2 s，随档位的延迟放大（`Stretch`）。失败的续期多半碰上换主或存储卡顿，2 s 盖过 `slow-storage` 的一次选举（0.75–1.5 s）；延迟更大的档位选举成比例变慢。
   - 就绪余量 M = `fall × inter` + 1 s：readyz 在余量内立即回 503，参考入口最迟在 `fall` 次检查、即 `fall × inter` 之后摘掉成员，再留 1 s 给定时器与时钟。
   - 续期开始时至少剩 Reserve = 2S + I + M：一次慢到 S 的续期失败，等 I，再一次慢到 S 的续期成功，剩下的仍不少于 M。
   - 节拍 R = max(G, 2S)：从一次续期开始到下一次开始的间隔，成功后休息 R − d（d 为这次续期的用时）。不短于 G，空闲时不比今天写得更频繁；不短于 2S，例行续期在共用的慢存储上最多占一半时间。R ≥ S 保证一次慢到 S 的成功续期之后，下一次开始时仍剩 Reserve。
   - 窗口 W = Reserve + R；没有答复时继续接纳的上限是 4W（倍数与今天相同）。

   | 档位 | S | `inter` / `fall` / `timeout check` | 读取时限（决策 14 起为读取者的 S） | I | M | Reserve | R | W | W − M | 4W | 少数派摘出（第 5b 步之前；决策 14 起见该决策的「效果」） |
   |---|---|---|---|---|---|---|---|---|---|---|---|
   | `standard` | 1.5 s | 2 s / 2 / 2 s | 1.5 s | 2 s | 5 s | 10 s | 5 s | 15 s | 10 s | 60 s | 约 7 s |
   | `slow-storage` | 5 s | 2 s / 3 / 5 s | 4.5 s | 2 s | 7 s | 19 s | 10 s | 29 s | 22 s | 116 s | 约 20 s |
   | `slow-storage@100ms` | 5 s | 2 s / 3 / 5 s | 4.5 s | 4 s | 7 s | 21 s | 10 s | 31 s | 24 s | 124 s | 约 20 s |
   | `slow-storage@200ms` | 5 s | 2 s / 3 / 5 s | 4.5 s | 8 s | 7 s | 25 s | 10 s | 35 s | 28 s | 140 s | 约 20 s |

   W − M 是资格确认停止续期后 `proof_headroom` 出现的时间，只在续期得到答复（成功或否定结论）时成立；续期一直没有答复时，对等方仍回答本成员（存储卡顿）则接纳最多延续到上次成功后 4W；对等方都不回答（分区）则不延续，W − M 照样成立（决策 11）。少数派摘出是第 5b 步之前的实际路径：每次检查在读取时限内得到 503 `request_deadline`，入口在 `fall` 次检查后摘掉成员，约 `fall × (inter + 读取时限)`（决策 14 起每次检查在 2 s 内得到 503 `no_known_leader`，时间见该决策的「效果」）。

   S 的取值：`standard` 假定存储的同步写不会卡到 150 ms 的让位时间，一次续期是几次提交加一轮对等方的授予；1.5 s 就是今天 10 s 预留的含义（I 加一次 3 s 的续期，等于两次 1.5 s 的尝试加 I），所以 `standard` 的 W、M 与今天相同，只有休息从「最多 4 s」变成「节拍 5 s 减续期用时」。`slow-storage` 取 S = G：soak 集群上例行续期 1–3 s、单次复制日志写入 0.5–3.9 s，一次尝试里的成员资格授予超过 G 就已经失败，所以 S = G 盖住每一次例行续期，预算里那次失败的尝试就是一次用满授予超时的尝试。S 不随延迟放大，因为授予超时本身不放大（`store.ClusterMembershipGrantTimeout`）。

   **参考入口按档位给出**（运维文档）：`standard` 为 `inter 2s fall 2 rise 2`、`timeout check 2s`；`slow-storage`（任意延迟）为 `inter 2s fall 3 rise 2`、`timeout check 5s`（决策 14 起为 `timeout check 2s`，下面关于读取时限的理由由读取者承担）。readyz 不再等续期，检查超时只需盖过它的业务库读取（第 5b 步之前仍读库），读取的时限取检查超时减 0.5 s：慢存储上这次读取转给 leader，可能跟着一次慢提交卡住，所以检查超时取 G；`fall 3` 让一次卡住的读取不摘掉成员。keepalived 的 `vrrp_script` 取相同的 `interval`、`fall`、`rise`，脚本超时等于 `timeout check`。用别的 `inter`、`fall` 时，只要 `fall × inter ≤ M − 1 s`，摘除就仍先于业务关闭。

   **代价：** 失去多数的成员第 5b 步之前由 readyz 的读取时限摘出（`standard` 约 7 s，`slow-storage` 约 20 s；决策 14 起改由节点的判定，时间见决策 14），这期间经它的业务请求回 503 `no_known_leader` 或 `leader_unreachable`，没有内容被提交；它的资格确认按今天的承接最多延续到上次成功后 4W（`slow-storage` 由 60 s 变为 116 s），过期后还可能被一次没有答复的续期重新打开，这一点由承接规则的修订解决。没有答复时继续接纳的上限、成员之间连接接受一份已确认成员名单的时长（`memberRouteMembershipAge` 取 W，`memberRouteUnansweredAge` 取 4W）与决策 9 的宽限期都按同一个 W 变长；其中 `memberRouteUnansweredAge` 也是存储中断期间被撤销的成员仍被对等方接受的上限，`slow-storage` 上由 60 s 变为 116 s。共用存储的一次长卡顿仍会让三个成员一起离开入口：预留减余量是 2S + I（`slow-storage` 12 s），卡顿跨过两次续期（约 7 s 以上）就跌进余量，卡顿超过约 12 s 时三个成员同时回 `proof_headroom`、入口池被摘。这时集群本来就提交不了，摘掉是对的；soak 上偶发的约 56 s 卡顿就是这种情形，1.6 s、3.9 s 的卡顿在预留之内。空闲时每个成员的续期从约每 4 s 一次变为每 5 s（`standard`）、每 10 s（`slow-storage`）一次。

   **与其他决策的关系：** 决策 1 表中 `ProofValidUntil` 一行、决策 3 的 `Ready` 与第一处例外、决策 9 的宽限期已按本决策改写。`HoldWindow`（决策 2，10 s × 档位）与少数派第 5b 步之前的摘出时间（约 7 s、约 20 s；决策 14 起更短，见该决策的「效果」）同一量级，与 W − M 只在 `standard` 上相同；第 6 步落地持有期时再定是否改取 W − M。

   **修订（2026-12-12，产品负责人 2026-12-12 接受，已实施）：续期不再读没有变化的本机信任根文件，到期的重算在后台做。** 续期执行的是完整的资格确认，其中按文件的部分随材料多少与存储延迟增长，不在 S 之内；放大 S 会让 W 与由它推出的各个上界成倍变长，所以改为不重读没有变化的文件。

   - 本机信任根文件的摘要按文件指纹（设备、inode、长度、修改时间、状态改变时间）缓存在成员的材料服务里，只在内存。不变量改为：文件的指纹自上次取摘要以来没有变化、且那次摘要不早于 3W 时，那次摘要代表当前字节；指纹变了只重读变了的文件。数据档文件不进缓存。
   - 每个条目每 2W 由后台重算一次。摘要早于 3W 时，这一次续期没有应答（按决策 11 承接），不在续期里重读；超过 2.5W 时成员的健康回答带 `CLUSTER_MATERIAL_DIGESTS_BEHIND`，超过 3W 时为 `CLUSTER_MATERIAL_DIGESTS_STALE`。
   - 大于批量上限的远端文件改由持有者以 HEAD 按自己的摘要核对，不再整份 GET；持有者回 404 时这个对等方不投票。
   - 效果：材料不变时，续期的材料检查不读信任根文件的内容（本成员的注册信息每次续期仍整体读入）。页缓存热时 S 重新成立；页缓存清空时授予、清单与批量都是冷读，续期可以超过 S，但低于 W − M，就绪不掉。代价：介质静默损坏（字节变了而元数据没变）最迟 3W + R + S 发现；磁盘持续冷到后台重算赶不上 3W 时成员关闭；重启后第一次就绪要等缓存重新读完信任根文件。
   - 不采用：持久化摘要（新增持久化事实，而重启正是指纹之外的变化最可能发生的时候）。

11. **没有答复的续期只在对等方仍回答本成员时承接接纳；过期的资格确认只由成功的续期重新打开（2026-12-04 补充，GWKS-707，产品负责人 2026-12-04 合入（已接受），已实施）。** 决策 10 之后，被分区的成员（与两个对等方都断开，入口仍到得了它）的续期因为没有 leader 而没有答复（`CauseNoLeader`，或授予等满超时），今天的规则把每一次这样的续期当作「不是否定」，接纳一次次延续到上次成功后 4W（`slow-storage` 116 s）。soak 上的探针（`slow-storage` 时序，每次续期回 `ErrNoAvailableLeader`）还看到两件事：每次尝试 0.1 s 时，接纳在 29 s 过期关闭、30 s 又被下一次没有答复的续期重新打开，如此反复约 4 次直到 4W；每次尝试等满授予超时（5 s）时，`proof_headroom` 每次只持续约 5 s，短于 `fall 3 × inter 2s` = 6 s，入口从不因这个代码摘掉它。这个承接本是为共用存储的卡顿留的：那时所有成员的续期一起超时，第一次没有答复就关闭会让入口池整体被摘。

   规则：
   - **承接的条件是对等方的回答。** 一次没有答复的续期结束后，本成员向上一次成功的授予确认的成员名单里的每个对等方，经它的成员监听器（资格确认的对等方法定数读取材料用的同一个注册监听器，同一套成员 mTLS）发一次请求，以档位的重试间隔 I 为限；对等方给出任何 HTTP 回答（任何状态码）都算回答了本成员。回答的对等方不少于 ⌊n/2⌋（加上本成员是多数）时，记下「对等方最近一次回答」的时刻，这次续期照今天的规则承接；否则不承接。成功的续期本身就是一次多数确认，也记下这个时刻。
   - **承接的上限再加一条：** 没有答复的续期把接纳延续到 min(上次成功 + 4W, 本次开始 + W, 对等方最近一次回答 + W)。进行中的续期在截止之后继续承接（今天的桥接）也要求对等方最近一次回答在 W 以内。为此续期进行中、跨过上次结果的截止 − M 之后，本成员在后台向对等方发同样的请求，每个 I 至多一次，每次以 I 为限，多数回答时记下这次请求开始的时刻；上限仍是「对等方最近一次回答 + W」。否则对等方最近一次回答就是上次成功的开始，正好早截止一个 W，对等方照常回答的卡顿也会在截止时关闭接纳。
   - **过期不重开。** 接纳一旦按截止过期（`proof_expired`），之后没有答复的续期一律不再打开它，不论对等方是否回答；只有成功的续期能重新打开。
   - **「没有 leader」本身不是信号。** 共用存储整体卡顿时，follower 同样观察不到 leader；按它关闭会让卡顿把三个成员一起关掉。区分卡顿与分区的只是对等方回答不回答。

   效果：
   - **分区：** 对等方都不回答，`proof_headroom` 在上次成功后 W − M 出现、持续 M（≥ `fall × inter` + 1 s），入口在接纳关闭之前摘掉它；接纳在 W 时关闭，之后不再打开。`slow-storage`：22 s 起 503 `proof_headroom`，29 s 关闭；`standard`：10 s、15 s。第 5b 步之前，readyz 的读取时限通常更早就把它摘出（决策 10；决策 14 起是节点的判定）。
   - **共用存储卡顿：** 对等方的 HTTP 照常回答，承接与今天相同，卡顿不让入口池整体被摘（决策 10 的「长卡顿」一段仍然成立）。
   - **卡顿里又断开了对等方：** 承接停在对等方最后一次回答之后 W。

   **代价：** 每次没有答复的续期多出最多 n − 1 次成员间的 TLS 请求（三成员时两次），只在续期失败时发生，以 I 为限。对等方的成员监听器还活着但本成员与 leader 之间不通（只断了数据库端口）时，对等方回答，承接照旧，这时由决策 1 的 `Route` 与 ADR 0106 的探测把本成员摘出。

   **与其他决策的关系：** 决策 1 表中 `ProofValidUntil` 一行、决策 3 的第一处例外与「观察不到 leader」一段、决策 9 的恢复、决策 10 的表注与代价按本决策改写。决策 9 的宽限期内，没有答复的续期不恢复业务：宽限期正是从一次过期开始的；它也不撤下代际，因为它不是否定结论，关闭原因仍是 `proof_expired`，宽限期照常到成功的续期或 W 用完为止。

   **产品负责人的决定（2026-12-04）：**
   - readyz 的业务库读取超过读取时限时复用 `request_deadline`，不新开代码（决策 14 起改指后台读取者进行中的读取超过 S）：只有 readyz 回这个代码，agent、hub 与控制台都不按它分支，非持久代码本可在版本之间变化，企业版尚未发布，它随第 5b 步与读取一起去掉。
   - 进行中的续期跨过截止 − M 后在后台向对等方重新确认（见上面「承接的上限」一条），上限仍是「对等方最近一次回答 + W」；不采用「在桥接里把上限放宽为截止 + W」，那会让卡顿中又断开对等方时的承接最多推到 2W。
12. **成员时钟以 leader 为参照测量，超过上限的成员关闭就绪（2026-12-04 补充，GWKS-735，已接受：方向与数值由产品负责人 2026-12-04 确认，已实施（#484））。** 它接在决策 10（档位时序）与决策 11（就绪接纳，GWKS-707）之后，这两项随补丁集 A（PR #483）合入；本决策不依赖它们的内容。那份补充在决策 2 末段把成员之间的时钟留给「另一份 ADR（G21）」，本决策就是它。

   **背景。** 集群没有定义成员之间的时钟一致。每个成员都拿复制下来的到期时间与自己的墙钟比，而没有人测量或报告偏差。HA-N31（三成员，一个 follower 快 111.230 s，会话最长 100 s）：带令牌的 `/api/v1/healthz` 是成员探针，留在本成员回答，`store.managementSessionByHash` 用本机 `time.Now().UTC()` 比 `expires_at` 与 `absolute_expires_at`（`store/session.go:61,72`），在会话签发约 6 s 后就回 401；leader 与经 follower 转发的请求照常 200，校时之后同一个会话恢复。根因分类：定义。

   - **测量。** 不是 leader 的成员在 0106 已有的成员通道探测（`probeLeaderRoute` → `GET /_member/reach`）上测量，不另发请求：
     - leader 在 `/_member/reach` 的两种回答（204，与 503 `not_the_leader`）上都带 `X-Gpuworks-Member-Clock`：回答时的墙钟，RFC 3339 带纳秒（`time.RFC3339Nano`）。这是集群诊断已经在用的同一个头（`enrollment.ClusterDiagnosticsClockHeader`），不另立一个。不用 `Date` 头，它只到秒。回答 503 `not_the_leader` 的探测不计入：回答的成员不领导，它的时钟不是参照；这次探测既不产生样本，也不在窗口里占格，结论原样保留（与 `Route` 对这种回答两头都不算一致）。
     - 探测方在发出前、收到回答头后各读一次本机墙钟 `t0`、`t1`。样本：偏差 `offset = (t0 + t1) / 2 − leaderTime`（正值表示本成员快），误差上界 `uncertainty = (t1 − t0) / 2`：leader 的时间戳取在请求到达与回答发出之间，所以真实偏差在 `offset ± uncertainty` 之内。
     - 只收 `0 ≤ t1 − t0 < 1 s` 的样本（误差不超过 0.5 s，是软上限的十分之一）；往返太慢的样本丢掉。往返由两次读数的单调时钟部分相减得到，墙钟被调过不会让它变负或变长；一次调钟只移动跨过它的那一个样本的偏差，中位数把这一个样本压下去。为负的往返仍被拒，只是防住注入的时钟。不带这个头、或头无法解析的回答（还没升级的 leader）不是样本。
     - 判断用最近 5 次探测里样本偏差的中位数，至少 3 个样本才作出结论。窗口按探测计，不按样本计：没有样本的探测也占一格。中位数要 3 个新样本才翻转，一次虚机暂停或一个离群样本不改变结论。
     - **量不到时忘掉结论，两道门槛。** 作出结论（取中位数）要最近 5 次探测里至少 3 个样本；已有的结论在样本不足时原样保留，但保留有期限：连续 3 次探测没有重新取中位数就忘掉，连续 3 次探测都没有样本也忘掉。所以结论最多保留到上一次中位数之后 3 个探测周期（约 3 × 2 s × 档位，`standard` 下约 6 s）。没有样本的原因可以是往返落在 1 s 与探测超时（2 s × 档位）之间、leader 的回答不带时钟头、或头无法解析。两道门槛不同是为了滞回：往返在 1 s 上下抖动时样本时有时无，窗口里的样本数在 2 与 3 之间来回，若用同一道门槛，结论与 readyz 会每一两次探测在关闭与开放之间翻一次，每次各记一行日志；分开之后，隔一次有一次样本时每两次探测就重新取一次中位数，结论保持。期限取 3 是因为：它比「隔一次有一次」的两次长，又不让稀疏的样本把旧结论一直撑着。样本稀疏到不够判断（例如三次一个）时，新样本即使与旧结论相反也取不出中位数，没有期限的话一个改好了时钟的成员会一直关着、一个时钟跳了的成员会一直开着；有了期限，三次一个样本时旧结论在 3 次探测内忘掉，与没有旧结论时同样的样本率得到的状态（没有结论）相同。代价：样本率在一半上下时结论仍会变，按随机丢样本模拟约每 9 次探测变一次（样本率 0.3 时约 12 次、0.7 时约 20 次）；日志里成对出现的 `error` 与「can no longer be measured」的 `warn` 说明往返在 1 s 门槛附近。忘掉时级别清空，成员照常服务（失败时开放），偏差与误差上界不再给出，并记一行 `warn`。之后重新攒够 3 个样本时重新判断，不沿用旧的滞回：偏差仍超过 30 s 就再关闭，在 5–30 s 之间只告警。理由：关闭的依据是测量；量不到时继续关闭，等于把一个没有新证据的旧结论当成永久的（例如 leader 换成不带时钟头的版本之后，follower 会一直关着而没有办法重新开放）。开放回到没有这项检查时的行为。
     - 频率就是探测的频率：2 s × 档位（`memberReachInterval`）。从时钟被拨到判断改变约 3 个周期，`standard` 上约 6 s。
   - **上限，带推导。**
     - **硬上限 30 s。** 依据是最小的、按固定时长的到期窗口：登录票据（`accounts.TicketTTL` = 60 s，`accounts.go:26,287`；`store/sign_in_tickets.go:31-33,116-117`）。票据由当时的 leader 写下、由处理兑换的 leader 比较；一次换主后两者是不同的成员，新 leader 此前是被量过的 follower，与旧 leader 的偏差不超过 30 s，所以一张刚签发的票据在新 leader 上至少还剩 60 − 30 = 30 s，即一半寿命。其余固定窗口都远大于它：集群邀请最长 1 h（`MaxClusterInvitationTTL`，`store/cluster_admission.go:23,161`）、成员证书提前 1 h 生效（`MemberIssueBackdate`，`cluster/identity/certificate.go:31`）、节点离线判定 90 s（`StaleAfter` 默认值，下面的清单）。
     - **软上限 5 s。** 校过时的主机之间是毫秒级；超过 5 s 说明自动校时没在工作，此时修比 30 s 时修代价小。软上限只告警，不改变服务。
     - **不随档位放大。** 上限保护的是固定时长的到期窗口，窗口不随存储与网络变慢而变长；只有探测周期随档位放大。往返门槛 1 s 也不放大：成员通道的往返不经过存储。往返在 1 s 与探测超时之间的探测到得了 leader（路由照常判定为通），只是不产生样本，按上面「量不到」处理。
     - **滞回。** 中位数绝对值超过 30 s 时关闭；关闭之后，中位数绝对值回到 5 s 以内才重新开放。时钟被部分校正到 5–30 s 之间时保持关闭并告警：重新开放的意思是「时钟修好了」，不是「刚好没超限」。
   - **级别与日志。** `ok`（≤ 5 s）、`warn`（> 5 s）、`closed`（> 30 s，或关闭后仍 > 5 s）；量不到时没有级别。只在级别变化时记一行（`warn` 或 `error`；忘掉结论时是 `warn`），带偏差、误差上界与参照的 leader，不每个样本记。
   - **效果。** 级别为 `closed` 时：
     - readyz 回 503，`X-Gpuworks-Refusal: clock_skew`，正文是产品错误 `CLUSTER_CLOCK_SKEW`，参数 `offset_ms`、`limit_ms`（en：「This member's clock differs from the cluster leader's by {offset_ms} ms, more than the {limit_ms} ms limit. Correct its time synchronization; it reopens by itself.」；zh：「本成员的时钟与集群 leader 相差 {offset_ms} 毫秒，超过 {limit_ms} 毫秒的上限。请修正它的时间同步，修正后自动恢复。」）。入口按 readyz 把它摘掉。
     - 同一个说法给业务：经它转发的控制台、管理接口、登录、推理，以及新的 agent 控制连接与数据通道，都回同一个 503 与拒绝代码。拒绝不是「持久的」（不进 `proto.RefusalPersists`）：带 `Retry-After`，agent 照常短退避、经入口重连到别的成员。readyz 与业务说法相同，不新增决策 3 不变式的例外。
     - 判断次序排在今天的拒绝之后：升级窗口、资格确认、`leader_unreachable` 先于它；快照落地后它是 `Decide` 与 `Ready` 里紧跟 `Route` 的一项（`Ready` 与 `Decide` 都看它）。
     - **仍然开着的：** `/healthz`；带令牌的 `/api/v1/healthz`（它给出 `clock_offset`，运维要看得到；2026-12-19 修订，GWKS-735 / HA-N31：带有效时钟判定的 follower 在本机鉴权时按 `wallNow - offset` 核对管理会话、Bearer 令牌、平台令牌及账户锁定期限，并以最近一次有效探测的 leader 时间加本机单调时钟流逝作下界，使偏快 follower 在会话于 leader 时钟上仍有效时照常返回 200 及 `clock_offset`，偏慢 follower 或刚回调时钟的 follower 也不会接受已过期凭据；未形成有效判定或本成员为 leader 时沿用本机墙钟）；升级进度；成员通道（`/_member/reach` 要靠它测量重新开放，`/_member/ask/` 照常）；数据库复制与投票；本成员自己的复制写入（资格确认）；业务代际与它的后台工作者（不撤下代际：时钟一修好就立即重新开放，不需要重新装配）。
     - **重新开放：** 中位数回到 5 s 以内的那一次探测之后，readyz 与业务立即恢复，不需要人工操作。
   - **leader 自己的偏差。** leader 是参照，它不判断自己：
     - **单成员**集群没有参照之外的成员，不测量、不判断。
     - **两个成员**时只有 follower 测量；两者相差 40 s 时 follower 关闭，即使偏的是 leader。
     - **三个成员**时偏的若是 leader，两个 follower 都关闭，且符号相同（都显示自己慢了约同一个数）；业务照常由 leader 处理（业务本来就只在 leader 上处理），入口只剩 leader 一个后端。运维看到「所有 follower 同号同量地关闭」就知道该修的是 leader 的校时。
     - **换主：** leader 变成另一个成员时清空样本并重新开放（新 leader 是新的参照，旧样本不再有意义）；本成员成为 leader 时清空并开放。最多约 3 个周期之后按新参照重新判断，偏的 follower 在这期间是开着的，与一个刚启动的成员相同。观察不到 leader 时不探测，窗口不前进，样本与级别都保留。
     - **边界：偏的 leader 被报告，不被换下**（产品负责人 2026-12-04 选定）。现在不按多数判定偏的是 leader，也不自动换主；偏的 leader 是本决策声明的边界。被考虑过的做法是：leader 经成员提问（决策 5）读各 follower 的 `clock_offset`，至少两个 follower 同号且都超过 30 s 时判定 leader 偏了，向偏差最小的 follower 交出 leader（与决策 7 的提前交接同一个操作，带冷却），由新 leader 作参照。现在不做：它把一个运维问题（某台主机的校时坏了）变成一次自动的换主，而换主本身有代价（0110 的会话迁移、0096 的流退役）；三成员时的现象（所有 follower 同号同量地关闭）已经足够指明该修哪台。有证据表明靠运维修校时不够时再议。
   - **可见。**
     - 带令牌的 `/api/v1/healthz` 的成员摘要增加 `clock_offset`：`offset_ms`、`uncertainty_ms`、`leader`（参照的成员 id）、`state`（`ok`、`warn`、`closed`）、`measured_at`（给出的中位数是什么时候取的，不是最后一个样本的时间）；本成员是 leader、单成员、还没有结论或结论已被忘掉时省略。
     - `gpuworks cluster status` 的业务一列在 readyz 回 `CLUSTER_CLOCK_SKEW` 时显示「closed: clock differs from the leader's」。这一列按 readyz 正文里的子串识别产品码，所以产品码带 `CLUSTER_` 前缀：不带前缀时它是云厂商产品码 `PROVIDER_CLOCK_SKEW` 的子串，一个正文带后者的 503 会被误认作时钟偏差。
     - 控制台的成员卡片显示偏差与级别（企业仓库的集群状态模块，读 `clock_offset`；随后的企业仓库变更）。
     - 产品码 `CLUSTER_CLOCK_SKEW` 的 en/zh 文案进 `ui/src/i18n/locales`；`CONTEXT.md` 增加「成员时钟偏差」词条；API 参考的 healthz 字段与 API 约定的错误码表随之更新，并重新生成 `aihelper/apidocs_gen.go`。
   - **成员按本机墙钟比较的地方（清单）。** 这些比较不改成按 leader 的时间：每一处都要多一次到 leader 的往返，而偏差有了上限之后它们的误差就有了上限。偏差不超过 30 s 时，每一处的误差不超过偏差本身；超过时这个成员不提供服务（readyz 与业务关闭），只剩上面「仍然开着」的路径。
     | 比较 | 位置 | 窗口 | 30 s 以内的误差 |
     |---|---|---|---|
     | 管理会话的到期与续期 | `store/session.go`（`ManagementSessionByHashAt`）；`auth/jwt.go`（`VerifyAt`）；`auth.SessionPolicy.Normalized`（`auth/session.go:32-40`） | 空闲默认 24 h、最长默认 7 d；配置接受任何正值（`cli/server_config.go:72-77`） | 2026-12-19 修订（GWKS-735 / HA-N31）：带有效时钟判定的 follower 在本机鉴权（`/api/v1/healthz` 与注册监听管理路由）按 leader 校准时间加单调探针下界核对到期与锁定期限；仅在尚未形成判定或刚跳钟等待 3 次探测的数秒内沿用本机时钟 |
     | 登录票据 | `store/sign_in_tickets.go:31-33,116-117` | 60 s | 定出硬上限的那一处，见上 |
     | 云厂商引导令牌 | `store/provider.go:298-303` | 由调用方传入 | 不超过偏差 |
     | 平台令牌到期 | `store/platform_tokens.go`（`VerifyPlatformTokenAt`） | 用户设定的到期时刻 | 2026-12-19 修订（GWKS-735 / HA-N31）：带有效时钟判定的 follower 在本机鉴权（如 `/api/v1/healthz`）按 leader 校准时间加单调探针下界核对到期与锁定期限；未形成判定或刚跳钟等待 3 次探测期间不超过偏差 |
     | 集群邀请 | `store/cluster_admission.go:23,161` | 最长 1 h | 不超过偏差 |
     | 成员证书与传输层核验 | `cluster/identity/transport.go:67,107,129`；签发提前 1 h（`certificate.go:31,173`） | 最长 365 d | 提前量 1 h 远大于 30 s；成员通道不因偏差断开，测量与重新开放靠它 |
     | 接入 HTTPS 证书 | `app/enrollment_server.go:89` | 运维的证书 | 不超过偏差 |
     | 节点离线判定 | `app/maintenance.go` → `store/node_status.go`（`MarkStaleOffline`）；`hub/statusqueue.go` / `hub/hub.go`（`SetClusterClock`）；`store/node_heartbeat.go`（`dbNow`） | `StaleAfter` 默认 90 s | 2026-12-19 修订（GWKS-747）：`stale_nodes` 在 leader 上按数据库 UTC 时钟（`dbNow`）判断过期，集群成员上的 hub 以 leader 校准时钟（`memberRuntime.clusterClock`）写入和比较 `last_seen_at`，store 未指定时刻的写路径同样取数据库 UTC 时钟，使时钟偏慢的 follower 上已有会话的节点不再被提前判为离线；仅在尚未形成时钟判定或刚跳钟等待 3 次探测的数秒内沿用本机时钟 |
     | 部署事件的保留 | `app/business_workers.go:43`（只在 leader 上）；`app/maintenance.go:18` → `store/deployment_policy.go:174,190` | `EventRetentionDays` 默认 180 d | `instance_events.created_at` 由写入事件的成员按本机墙钟写下；清扫只在 leader 上运行，截止时刻取 leader 的墙钟，误差是两者之差，上限以内不超过 30 s，相对 180 d 可以忽略；follower 的时钟不进截止时刻 |
     | 授权（企业版） | 企业仓库 | 按天 | 不超过偏差 |
     | 模型 logo 的保留 | `store/model_logo_publication.go:65-79` | — | 不受偏差影响：剩余时间由数据库的 `julianday('now')` 算出，本机只用相对时长 |

     leader 观察的新鲜、持有、资格确认的有效期、成员通道探测的判定用的是单调时钟（本 ADR 决策 1），不在清单里。
   - **与快照的关系。** 第 4 步之后 `ClockOffset` 是快照的一个字段（决策 1 的表），生产者就是 `Route` 的探测；第 5a 步 `Decide` 与 `Ready` 各加一项 `ClockOffset.State == closed → refuse(clock_skew)`，紧跟 `Route`。在那之前，本决策落在今天的 `probeLeaderRoute` 与 `wrap`（`refuseUnreachableLeader` 旁边）上。

13. **带迁移的集群升级里，业务从真正停止到重新开放只用升级的拒绝代码（2026-12-05 补充，GWKS-763，产品负责人 2026-12-05 合入（已接受），已实施（#552））。** 带迁移的滚动替换依次是 follower、follower、leader（ADR 0110 决策 11 第 6 项：这时不交接，原样替换 leader）。soak 三成员（`slow-storage`）上的一次 S10 带迁移滚动：

   - **窗口之前约 26 s 业务已停，代码是 `proof_expired`。** 第二台 follower 停止之后，旧 leader 的续期再也凑不到核对物料的对等方：资格确认要求至少 ⌊n/2⌋ 个对等方核对本成员的物料（`app/cluster_join_material_ready_dqlite.go:184`），换上新程序、等待迁移的成员没有物料接收方，对每个物料请求回 503 `X-Gpuworks-Material-Refusal: receiver-not-started`（`app/closed_material_startup.go:18,96`）；续期走的批量读取把任何 503 当作 `errRemoteMaterialBatchUnavailable`（`app/material_transport_batch.go:183`），按 `materialPeerVote`（`app/cluster_join_material_ready_dqlite.go:292`）不投票。续期没有否定结论、对等方照常回答，按决策 9、11，接纳在上一次成功之后一个窗口 W（29 s）过期，之后旧 leader 回 503 `proof_expired`，直到它自己被替换：本次 17 s、36 个回答。升级的代码只在 `businessHandlerGate.clusterUpgrade` 为真时给出（`app/business_handler_gate.go:81`），而它只在成员启动的两处设置（`app/joined_classification.go:202,273`），业务开放的成员从不设置；这台成员的升级进度按它自己（旧程序）的迁移列表算，回 `idle`（`app/cluster_upgrade_progress.go:116-123`）。升级命令在替换 leader、等它回来、确认备份之后才说「进入维护窗口」，比旧 leader 停止晚约 9 s。
   - **迁移完成之后约 8 s 回别的代码。** 启动期读维护阶段的循环一读到 `serving` 就清掉升级标记（`app/joined_classification.go:273`），之后还要装目录、跑第一次资格确认、装上代际、成员通道探测判通；这期间按决策 3 依次是 `proof_missing`、`no_business_generation`、`leader_unreachable`：本次三个成员共 41 个回答。
   - **这是定义，不是故障。** 三个成员里两台换上新程序之后，剩下那台不论是不是 leader 都凑不到核对物料的多数（是 follower 时，它转发到的 leader 已经关闭），业务在第二台停止之后至多 W 就停。升级码只覆盖维护阶段不是 `serving` 的那一段，没有覆盖「多数成员已在等待迁移、本成员的资格确认因此续不上」与「阶段回到 `serving` 到业务真正打开」两段。

   规则：

   1. **等待迁移的成员在物料拒绝上说明原因。** 成员因程序比表结构新而等待集群升级时（分类得到 `ErrSchemaUpgradePending`，或缺扩展模块的迁移，`app/joined_classification.go:86,108`），以及启动时读到维护阶段为 `upgrading` 时，它的 503 `receiver-not-started` 另带一个头 `X-Gpuworks-Material-Awaiting: cluster-upgrade`；维护阶段为 `freezing`、`frozen`、`drained`、`recovering` 时不带（今天闸门把任何不是 `serving` 的阶段都当升级回答，这个混同不在本补充内，也不经这个头带到成员之间）。
      - 标签不变：探测与清单核对的路径读这个标签，旧版本的发送方把不认识的标签当作否定结论（`app/material_transport.go:555` 的 `uninspectedMaterialRefusal`，否定结论按 `proof_failed` 立即关闭，没有宽限），换标签会让下一次混跑的旧 leader 立即撤下代际；多一个头，旧发送方不看（`newMaterialReceiverStatus` 只读两个拒绝头，`material_transport.go:348-360`）。
      - 续期的批量读取今天不看 503 的头，第 2 条要它把这个头带回给资格确认（第 2e 步的一部分）。
   2. **续期只被等待迁移的对等方挡住时，资格确认引起的拒绝改用升级码。**
      - **条件。** 一次续期在对等方那一步没有凑够票、也没有否定结论，而且：回了上面那个头的对等方若都投了票，票数就够；问到的对等方里没有一个因别的原因不投票（连接被拒、超时、被窗口截止取消、不带这个头的 503 都算别的原因）。按对等方逐个记下结果，记在核对闭包里（`runCandidatePeerQuorum` 自己不留每个对等方的原因）；对冲的备份没有开始的对等方不计。续期在对等方那一步之前失败（本地核对、授予）的，不算。
      - 满足条件时资格确认的工作者记下「被升级挡住」；下一次成功的续期、一次否定结论，或一次不满足条件的续期清掉它。所以第二台 follower 正在重启（一个对等方带头、另一个连不上）时不记；它以等待迁移的身份回来之后的下一次续期才记。
      - **重启的空档。** 这一段什么都不记。若这台 follower 重启的时间超过 leader 剩下的续期窗口（W 减去从上一次成功续期到它停止的时间），接纳先过期，用户在升级码出现之前看到 `proof_expired`，直到它回来、下一次续期记下。不为盖住这一段放宽条件：连不上的对等方是在重启还是坏了，续期分不出来，放宽就会把真故障说成升级；这一段由第 4 条的公告事先说明，S10 的断言单独计它（见「验证」）。
      - **记下期间，只替换资格确认失效引起的拒绝**：过期之前就绪余量 M 内 readyz 的 `proof_headroom`；接纳失效之后的 `proof_expired`，以及决策 9 的宽限期用完、代际撤下之后的 `proof_missing`、`proof_stopped`、`no_business_generation`。这些按窗口回答：503，`X-Gpuworks-Refusal: cluster_upgrade`，产品码 `CLUSTER_UPGRADE_IN_PROGRESS`，`Retry-After`，控制台得到升级进度页。
      - 其余拒绝保留各自的代码。接纳仍有效时成员照常服务，升级只挡住续期，而续期在接纳过期之前不影响业务；这时的拒绝（`no_known_leader`、`leader_unreachable`、决策 7 的 507 `storage_full` 等）不是升级造成的，换成「正在升级」会把真故障藏起来。否定结论、要运维处理的状态（`member_revoked`、`identity_conflict`、`proof_not_eligible`、`clock_skew`、`target_not_current`、`forward_peer_not_admitted`）与进程停止（`stopping`）同样保留。接纳失效之后按 `Decide` 的次序，`no_known_leader`、`storage_full`、`leader_unreachable` 排在资格确认之后，本来就不会出现。成员之间的回答（`/_member/`、物料传输）保留各自的代码。
      - 别的不变：决策 9 的宽限期照常（代际保留，过期前已接纳的请求跑完），决策 11 的承接照常，过期不重开。这一条对 leader 与 follower 一样：两台换上之后剩下的那台若是 follower，它自己的续期同样被挡住。
      - 记下期间，本成员的升级进度回 `waiting`（而不是按自己的迁移列表得出的 `idle` 或 `rolling`），`business_open` 照实。
      - **不设时限。** 有成员换上了新程序却一直没有进入窗口（运维手工换了两台、没有跑升级命令），剩下那台会一直回升级码：这与事实相符，集群确实停在升级中途，升级命令再跑一次就继续。挡住续期的对等方真的出了别的问题时，按上面的条件不记，回各自的代码。每次记下与清掉各记一行日志，带每个对等方的结果。
   3. **重新开放时，升级码保持到业务真正打开。** 本进程因集群升级关闭过业务的成员（第 1 条那几种情形）读到维护阶段回到 `serving` 时不清掉升级标记，记下「重新开放中」；业务真正打开时清掉。「真正打开」是一个状态：闸门的 `openUnrecorded()`（`app/business_handler_gate.go`，代际已装上且资格确认有效，不看转发路径；升级保持里的 `businessOpen` 字段装的就是它）为真，并且本成员不转发，或者它到 leader 的通道已判通（下一条）。
      - **转发的成员还要等到它到 leader 的通道（2026-12-05 修订，GWKS-763，产品负责人 2026-12-06 接受，已实施（#552））。** 转发的成员另外要求它对当前观察到的 leader 的通道结论是判通，且最近一次计数的探测是成功的（经这条通道回来、按 ADR 0106 决策 3 算作通的回答：204，或旧版本 leader 的 400/404；403 是回答但算失败，带拒绝代码的 503 不计）。转发的成员指新鲜的 leader 观察说 leader 不是本成员的成员，以及没有新鲜观察的成员，所以 `no_known_leader` 也在内。代码上，对这个 leader 的结论存在（还没有结论即 `nil`，不算），`failures == 0`，没有判为不通，并且最近一次计数的是本期业务栈自己的探测：成员材料换期时在进程内重建的业务栈延续下来的结论（ADR 0106 决策 3）在它自己的第一次计数探测之前不算（2026-12-09 修订，GWKS-969）。
        - 这比 [ADR 0106](0106-follower-readiness-follows-the-forward-path.md) 决策 3 的「判为通」更严：那里一次成功即通、连续两次失败才不通，所以成功之后失败一次仍算通，这里不算。ADR 0106 决策 6（GWKS-770，PR #517，2026-12-06 接受）只改判为不通的时机，不改这里读的「通」。
        - 只看 `openUnrecorded()` 的两种成员：新鲜的观察说 leader 是本成员的成员；以及不转发的成员，即成员通道不是安全通道、`routed()` 为假、在本地服务、不运行探测的成员。
        - 原因：`no_known_leader` 与 `leader_unreachable` 只由转发给出（`member_forward.go`）。转发在代际装上之后才有，这时 `openUnrecorded()` 已经为真；只看它，下面把这两个码按窗口回答的那句就落空。S10 尾巴里的 `leader_unreachable` 正是这一段：follower 已装上代际，领导的那台成员还没装上它的代际，成员通道还没监听。
      - **按状态判断，不按事件。** 任一输入变化时重新判断，不等请求：代际装上、资格确认成功、探测结论写入、leader 观察变化。
        - 通常的次序是探测先判通：激活时成员通道与探测先启动，处理器最后才装上；leader 已经在服务时，第一次探测在观察到它之后 0.5 s 内发出。只在「判通」那一刻判断会错过这次清除（之后成功的探测不是变化），标记会一直留到 W。
        - 重新开放期间领导关系变了，同样按当时的输入判断：本成员成为 leader 时只看 `openUnrecorded()`；观察到的 leader 从 L1 换成还没有结论的 L2 时，要等 L2 的结论。
        - 经转发得到一次不是拒绝的回答（业务已经被服务，`ModifyResponse` 里的 `refusals.served()`）也清掉。
      - **leader 经转发回来的拒绝。** 重新开放期间，follower 转发之后，leader 自己给出的拒绝经代理原样到客户端：leader 的观察还不新鲜时的 `no_known_leader`、`not_the_leader`、授予给出的 `forward_peer_undecided`。这一段 follower 的探测同样只得到带拒绝代码的 503，不计成败，所以 follower 仍在重新开放中。这三个码这时由 follower 改写为升级码，与它自己给出的同一组码一样；其余经转发回来的码（否定结论、`storage_full` 等）保留 leader 给的代码；其中只有 `forward_peer_not_admitted` 说的是本成员（leader 不接纳它），它同时立即结束重新开放，其余说的是 leader，不结束。leader 在自己的成员通道开始监听后约 0.5 s 内观察到自己，这一段很短。
      - 上限不变：仍是读到 `serving` 之后的 W，所以通道一直不通的成员 W 之后回 `leader_unreachable`，不躲在「正在升级」后面。
      - 在此之前，第 2 条替换的那一组（`proof_expired`、`proof_missing`、`proof_stopped`、`no_business_generation`，readyz 的 `proof_headroom`），加上 `no_known_leader` 与转发路径上的 `leader_unreachable`（`app/member_forward.go:579`、`member_forward_reach.go:81`），按窗口回答：leader 刚被替换或正在选出，这两个是这一段预期的过渡，而且至多持续 W（见下）。其余回各自的代码：否定结论、要运维处理的状态、`stopping`，以及决策 7 的 507 `storage_full`。成员之间的回答保留各自的代码。
      - 出现否定结论或要运维处理的状态时立即清掉。
      - 读到 `serving` 之后一个窗口 W（`standard` 15 s，`slow-storage` 29 s）还没打开时清掉：之后回各自的代码，打不开的原因（没有 leader、到不了 leader、资格确认失败）不躲在「正在升级」后面。
   4. **升级命令的公告与实际中断对齐（企业仓库，随后）。** 表结构要变、成员替换到不再留下能核对物料的多数时（三个成员时是第二台），命令在开始替换这一台之前就说业务将在它停止之后至多 W 停止、直到迁移完成，并从这一刻起算最后一行的「业务不可用约」。真正进入窗口（`begin`）仍在全部替换之后：`begin` 要求每个成员都报告了这份迁移列表（`store/cluster_upgrade_status.go:77`），旧程序不能在迁移过的表结构上继续运行。

   **前提：** 第 2 条要在旧程序上生效：作判断的是还没被替换的那台，所以只有起点版本已含本补充的滚动才在保证之内（与 ADR 0110 决策 11 第 6 项同一个前提）；第 1 条要在目标版本上（等待迁移的是新程序）。第 3 条只要求目标版本含本补充。从不含它的版本升上来的那一次，窗口之前照旧是 `proof_expired`，重新开放的尾巴已是升级码。

   **只在内存里：** 第 2 条是资格确认工作者的一个状态，第 3 条是一个与闸门共用的升级保持记录（重新开放中加一个截止时刻），闸门的 `serveClosed` 与转发器给出拒绝的几处（`member_forward.go:377,579`、`member_forward_reach.go:81`，以及改写经转发回来的拒绝的 `ModifyResponse`）都读它；第 1 条是成员之间的一个响应头。不新增持久化事实，不改公开的线格式，客户端看到的码与头都是窗口里已有的。

   **与其他决策的关系：**
   - 决策 3：`Decide` 与 `Ready` 的判断与次序不变，第 2、3 条只替换给出的拒绝代码。「各状态下的确切说法」中「资格确认过期」一条在第 2 条的条件下改为升级码。决策 3 第一处例外（就绪余量 M 内 readyz 先 503、业务仍被处理）在第 2 条的条件下，readyz 的代码是 `cluster_upgrade`；这 M 内 `gpuworks cluster status` 会把这台显示为因升级关闭（`status_business_observation.go:51`），而业务还在处理，至多 M 之后业务也关闭。
   - 决策 9、11：不变，见第 2 条。
   - 决策 1：所有者落地后（第 4 步），快照多一个字段 `UpgradeHold`（`none`、`blocked`、`reopening`），`blocked` 的生产者是资格确认的工作者，`reopening` 由启动期读维护阶段的循环置上；清掉由所有者在代际、资格确认、`Leader`、`LeaderFresh`、`Route` 任一变化时按第 3 条推出（转发的成员读 `Route`，并要求最近一次计数的探测是成功的，比 `up` 更严，快照要带上这一点），转发器与闸门都只读这个字段；它不是 `Decide` 里的一项拒绝，只决定拒绝时用哪个代码。决策 1 表中 `Maintenance` 一行不变。

   **不采用：**
   - **让等待迁移的成员照常回答物料核对**，旧 leader 一直服务到它自己被替换。等待中的成员不打开业务库（表结构比程序旧），而物料接收方回答私有字节之前要为请求方做一次新鲜的多数写入（ADR 0115 决策 4）；在没有业务库的成员上另做这一步，改动大且碰安全门，收益只是把中断缩短不到一个 W，窗口照样有。有需要时另立。
   - **按库里的升级报告判断**（续期失败时读 `cluster.upgrade.member:*`，多数成员报告了比自己新的迁移列表就用升级码）：不改成员间的头，但说的是相关而不是原因，一个报告了新程序却因别的原因不投票的成员也会被说成升级；头来自挡住续期的那些回答本身。
   - **只改升级命令的公告、或让命令在替换第二台之前就进入窗口**：只改公告时，用户看到的仍是 `proof_expired` 与 `proof_missing`，期望的第一条不满足，作为第 4 条保留；提前进入窗口做不到，见第 4 条。

14. **失去多数的成员，readyz 立即回 503；readyz 的回答不做 I/O（2026-12-05 补充，GWKS-781，产品负责人 2026-12-05 合入（已接受），已实施（#583））。** soak 集群（`slow-storage@160ms`，构建已含决策 10、11）上，停掉两个成员之后，留下的那个成员（它刚由停止的 leader 交接成为 leader）前 12.5 s 的每次 readyz 都超过客户端的 3 s，12.95 s 才第一次在 3 s 内回 503（`proof_headroom`）；被切进少数派的 follower 在 10.53 s、14.04 s 才离开入口。成员自己回答的其实是决策 10 规定的：业务库读取等满读取时限（`slow-storage` 4.5 s）之后回 503 `request_deadline`，决策 10 给 `slow-storage` 的参考入口检查超时是 5 s。原因有三个：
   - **成员在失去多数之后仍以为有 leader。** 留下的成员的数据库节点得不到多数的确认，让位（`step_down reason=no_majority_contact`），可它的 leader 观察在新鲜期（3 s 按档位放大，`@160ms` 为 9.6 s）内仍算数，readyz 照常去读库。
   - **这次读取需要多数，等满读取时限。** 留下的成员的停顿报告里，readyz 的读取停在取连接（`database/sql` 的 `conn`）：业务库的 4 个连接被等多数的 hub 写入、写事务与 go-dqlite 的重连占着。有多数时，同一次读取也可能排在慢的业务语句后面。
   - **入口的检查超时短于读取时限时，每次检查都超时**，入口按超时摘掉成员，日志里没有代码。

   本场景的验收要求是：失去多数之后每次 readyz 都在 10 s 内回 503（超时不算 503），readyz 不等任何需要多数的读写。这比决策 10 严。**产品负责人 2026-12-05 选择快速 503**，即本决策。

   规则：
   - **信号来自本成员的数据库节点自己。** 节点按自己的 raft 状态写出角色记录，server 已经逐条读取（`cluster/role_events.go`，不论是否写进日志）。由此记下节点从什么时候起没有 leader：进程启动（角色从 `UNAVAILABLE` 起）、自己从 leader 退位（`state old=LEADER`，记录不带让位的原因）、自己让位（`step_down`）、开始竞选（`election_start`）、看到更高的任期（`term_bump`）、投票给别的成员（`vote_reply`，`granted=1` 且 `pre_vote=0`）时开始；收到 leader 的消息（`following`）、自己当选（`election_won`）或角色变为 `LEADER`（`state new=LEADER`）时结束。为防辅助程序丢掉记录，一个后台生产者每 500 ms 经节点的本地地址、用一个单独的连接（不经业务库的连接池，每次以 500 ms 为限）问一次节点知道的 leader：回答有 leader 时结束「没有 leader」；投票成员的节点回答没有 leader、而记录里没有开始「没有 leader」时，从这次询问开始的时刻起算（开始竞选的记录被丢掉时，至多晚一个询问周期仍按 H 判定）；超时或出错不改变状态，节点不回答说明不了没有 leader（节点卡住时 loop 也会迟到）。让位的记录被丢掉时没有替代：节点从询问里看不出自己是因失去多数而让位，这时按 H 判定。
   - **readyz 立即回 503 `no_known_leader` 的两种情形：**
     - 节点因得不到多数的确认而让位（`no_majority_contact`），此后还没有 leader；
     - 节点没有 leader 已超过保持时间 H = max(档位的选举超时, 2 s)：`standard` 2 s，`slow-storage` 2 s，`slow-storage@160ms` 2.4 s，`slow-storage@200ms` 3 s。

     这一项排在资格确认的判定（`proof_expired`、`proof_missing` 等）之后，在决策 12 的 `clock_skew` 与 ADR 0106 的 `leader_unreachable` 之前。
   - **不投票的成员**（stand-by、spare）不竞选、不领导，节点也不对它们回答 leader（只有投票成员回答），这两种情形都不会出现，readyz 照旧。
   - **普通选举。** leader 失联时，follower 的选举计时在一到两个选举超时后到期，竞选的一轮要持久化任期与投票。H 不短于一个选举超时与 2 s，所以一轮成功的选举里节点没有 leader 的时间通常短于 H。一个成员因分票或一次很慢的写而短暂回 503 时，只要短于 `fall × inter`，入口就不摘它。慢存储上，只停一个成员时 leader 也可能因一次慢写收不到另一个成员的回答而以 `no_majority_contact` 让位，它从让位到新 leader 选出之间立即回 `no_known_leader`；这也是短于 `fall × inter` 的闪现，不是退化，L4 报告按次数与时长计入。
   - **业务库读取移出 readyz 的回答路径。** 第 5b 步之前保留的那次读取，改由每个业务代际的一个后台读取者来做：用它自己的数据库连接（与业务库同一个到 leader 的连接器，但不占业务库的 4 个连接），上一次结束 1 s 后开始下一次，每次以档位的 S 为限（`standard` 1.5 s，`slow-storage` 5 s）。超过 S 的读取被放弃（go-dqlite 重连时可能晚于上下文才返回），读取者照常开始下一次；放弃而尚未返回的读取最多 1 个，到这个数时等它返回。readyz 只看读取者的结果：
     - 最近完成的一次成功，且进行中的一次（如果有）开始还不到 S：就绪；
     - 进行中的一次已经超过 S：503 `request_deadline`，这个代码的含义改为「readyz 的业务库读取没有在 S 内完成」；
     - 最近完成的一次失败，或这个代际的第一次读取还没完成：503，与今天读取失败时相同，不带拒绝代码。新装上的代际因此在第一次读取完成之前（通常一次读取的时间，最多 S）不就绪。

     不超过 S 的慢读取不让 readyz 变 503，所以共用存储上的一次慢提交不会让三个成员一起被摘。决策 10 把检查超时取 G 就是为了这一点，现在改由读取者承担。读取之后、发布之前的两次复核（`business_readiness.go`）随之去掉，因为回答时用到的每个输入都是当下的值。
   - **只有已记下集群身份、并带有注册包（bundle）的成员才有这个读取者。** 没有 bundle 或没有记下集群身份的服务器（例如从未加入集群的 dqlite 单机）不启动成员路由，它的 readyz 与非成员服务器相同，交给后面的处理器回答。
   - **readyz 的回答不做 I/O。** 资格确认、节点的 leader 状态、读取者的结果、ADR 0106 的通道结论、决策 12 的时钟结论都是进程内存里的值。回答时只读这些值，不等任何读写，也不取业务库的连接。
   - **参考入口。** readyz 的回答不再读库，`slow-storage` 的检查超时由 5 s 改为 2 s，与 `standard` 相同；keepalived 的脚本超时同样改为 2 s。`inter 2s`、`fall 3`、`rise 2` 不变，所以 M、Reserve、R、W 与决策 10 的表相同；表中「读取时限」一列改为读取者的 S，「少数派摘出」一列按下文改。决策 10 中「读取时限取检查超时减 0.5 s」一句与 `readBound` 一并去掉。

   **效果（第一次 503 之前，每次检查都在 2 s 内得到回答）。** 选举超时 ET：`standard` 0.15 s，`slow-storage` 0.75 s，`@160ms` 2.4 s，`@200ms` 3 s。
   - **留下的成员原是 leader**（另外两个停掉）：leader 每个选举超时检查一次多数联系，刚检查过之后才失联的要到下一次，所以在一到两个选举超时后让位，readyz 随即回 503：`standard` 0.15–0.3 s，`slow-storage` 0.75–1.5 s，`@160ms` 2.4–4.8 s，`@200ms` 3–6 s。
   - **留下的成员原是 follower，或被切进少数派的 follower**：选举计时在一到两个选举超时后到期、开始竞选，再过 H：`standard` 2.15–2.3 s，`slow-storage` 2.75–3.5 s，`@160ms` 4.8–7.2 s，`@200ms` 6–9 s。节点在写入进行中或安装快照时把计时重新开始而不竞选，所以每有一次进行中的慢写，这个时间就多出那次写的时长。
   - 再加上读到角色记录的延迟（通常不到 0.1 s）；入口再在 `fall × inter` 内摘掉它（`slow-storage` 4–6 s），每次检查得到的都是带代码的 503。

   **与 ADR 0106 决策 2 的关系。** 0106 决策 2 不采用的，是「观察不到 leader 就 503」：观察的新鲜期从最后一次成功的观察算起，选举期间每个成员都会过新鲜期，整个后端池被摘。本决策用的是节点自己的判定：raft 自己判出失去了多数，或节点没有 leader 超过 H。整个后端池被摘，要求每个投票成员的节点都持续处于这两种情形之一超过 `fall × inter`，而这段时间里业务本来就回 503 `no_known_leader`。共用存储整体卡顿时，follower 的节点有写入进行中就不竞选，仍报告原来的 leader，leader 只要还收得到多数的回答就不让位，所以这种卡顿不靠本决策把入口池摘掉。代价是选举拖得比 H + `fall × inter` 还久时（例如成员一直选不出），入口把整个成员池摘掉，客户端得到复位或入口自己的 503，而不是带代码的 503；选出 leader 之后还要再等 `rise × inter`（约 4 s）入口才放回成员。产品负责人 2026-12-05 接受这个代价。0106 决策 2 改为：观察不到 leader 时 readyz 不因观察本身变 503，而按本决策判定。

   **与其他决策的关系：**
   - 决策 3：`Ready` 多两项：节点处于上面两种情形之一时为假（`no_known_leader`），读取者的结果不是就绪时为假。不变式的例外多一处，在 readyz 503 一侧：readyz 回 503 `no_known_leader` 时，业务仍按 `LeaderFresh` 与 `Route` 判定，观察还新鲜时照常转发或处理（到得了 leader 的请求仍会成功，到不了的得到 `no_known_leader` 或 `leader_unreachable`）；入口已经不再选这个成员。`request_deadline` 本来就只出现在 readyz（决策 10），不变。「各状态下的确切说法」中「观察不到 leader」一条按本决策改。「`Ready` 不随 `LeaderFresh` 变化」的不变式保留。
   - 决策 1：表中加一行生产者：节点的 leader 状态（角色记录，加每 500 ms 一次的本地询问，回答时只读）；所有者落地后它与读取者的结果都成为快照字段。
   - 决策 10：读取时限、参考入口的检查超时与少数派摘出的时间按上文改；资格确认的时序（I、M、Reserve、R、W）不变。
   - 决策 11：分区成员先由本决策摘出入口，`proof_headroom` 与接纳的关闭照旧。
   - 第 5b 步落地时，读取者随读取一起去掉，节点的判定保留。

   **代价：** 每个成员每 500 ms 多一次对本节点的本地询问，再多一个到 leader 的数据库连接（加上最多 1 个被放弃、尚未返回的读取），两次读取之间至少 1 s；三个成员时，leader 上多 3 到 6 个连接。

   **不采用：**
   - **读取仍在回答路径上，时限降到 2.5 s（检查超时 3 s）。** 共用的慢存储上，一次 2.5–5 s 的提交会让三个成员一起回 `request_deadline`；`fall 3` 只能挡住两次。读取也仍然排在业务库的 4 个连接后面。
   - **只看本地询问的回答，节点说没有 leader 就 503**（本补充的初稿）。普通选举里竞选的成员从开始竞选到当选都没有 leader，慢存储上一轮要持久化任期与投票（soak 上单次写 0.5–3.9 s），一个固定的短保持时间会让成员在普通选举里回 503；询问超时又说明不了没有 leader。让位与保持时间都取自节点自己的记录。
   - **把保持时间 H 取为最长的选举计时（两个选举超时）。** 被切开的 follower 在 `slow-storage@160ms` 上最迟约 9.6 s、`@200ms` 上约 12 s 才回 503，加上进行中的写就超出 10 s。
   - **按成员间的连通（对等方是否回答）判定失去多数。** 节点自己的让位与竞选已经是 raft 的判定；另测一遍会与它不一致，还要多一类成员间的请求。

15. **成员关闭时的 503 正文是带码的产品错误（2026-12-05 补充，GWKS-769，已接受，尚未实施）。** 成员关闭业务时，`answerNotReady`（`app/business_refusal.go`）写下的每一个回答，今天都是 503、正文纯文本 `member business service is not ready`（`http.Error` 写出，带 `X-Content-Type-Options: nosniff`），`docs/reference/api-conventions.md` 写明它不是 JSON。写它的有闸门的拒绝与关闭（`business_handler_gate.go`）、`memberServiceHandler`、转发的检查（`member_forward.go`，含 `leader_unreachable`），以及客户端已断开的转发；readyz 的 503 也是它。同为成员的 503，升级窗口的 `CLUSTER_UPGRADE_IN_PROGRESS` 与决策 12 的 `CLUSTER_CLOCK_SKEW` 已经是产品错误。控制台轮询的页面拿到纯文本时只能把英文原文当错误显示：换主或成员重启的那几秒，中文界面上出现一行英文（GWKS-769）。控制台按产品码给文案，纯文本没有码可用。

   规则：
   - **正文改为产品错误**：`answerNotReady` 写出 `Content-Type: application/json`，正文 `{"code":"CLUSTER_MEMBER_NOT_READY","error":"member business service is not ready"}`，不带参数。readyz 的 503 正文随之改变。
   - **状态码与头不变**：仍是 503；`X-Gpuworks-Refusal` 照旧（客户端已断开的转发今天不带，仍不带）；会自己结束的状态照旧带 `Retry-After`；`Cache-Control: no-store` 与 `X-Content-Type-Options: nosniff` 保留。拒绝代码只在头里，不进正文的参数：它是给运维和采集工具的诊断信息，可能随版本变化（`control-plane-cluster.md`），不让客户端依赖。成员关闭业务的 503 拒绝同时带 `Connection: close`（HTTP/2 下由 Go `net/http` 转为 `GOAWAY` 优雅断连），使四层 TCP 入口后使用 keep-alive 的客户端在 `/api/v1/readyz` 将该成员摘出入口池后按新连接重连到就绪成员，不继续复用钉在未就绪成员上的旧连接（GWKS-1212）。
   - **读者按码识别，不按英文。** 本仓库的读者（`gpuworks status` 与 `gpuworks cluster status` 的业务一列，`app/status_business_observation.go`）改为认 `CLUSTER_MEMBER_NOT_READY`；为了读混跑中还没换程序的成员，同时保留对旧纯文本整句的识别，到兼容窗口里不再有早于本改动的版本时去掉（ADR 0067：本仓库自己的错误文本不作契约，这一行只为旧版本的回答）。英文那一句只是 fallback，可能随版本变化。
   - **码带 `CLUSTER_` 前缀**，与集群的另外两个码一致。
   - **文案**：en「The control plane cannot process this request right now. Try again; if this lasts, an administrator can check the members under Settings › High availability.」；zh「控制面暂时不能处理这次请求。请重试；持续出现时，请管理员在『设置 › 高可用』查看成员状态。」只有带集群运行时的构建会回这个码（`answerNotReady` 在 `linux && dqlite` 标签后），所以文案指向那个构建的设置页。轮询的页面会自己再请求；用户点出来的操作不会，所以文案让用户重试，不说页面会自动重试。
   - **不变**：readyz 的 200 正文、带令牌的 `/api/v1/healthz`；成员通道上 leader 对未被接纳的成员回的 403 `member is not admitted`（只有成员之间看得到）；升级窗口与时钟偏差的两个产品错误。

   **迁移**：只改正文，不改状态码和头，入口（按状态码与 readyz 摘除）与 agent（只看头，`agent/conn/retry_later.go`）不受影响。旧的控制台读到 JSON 时显示 `error` 字段，与今天显示的英文相同；新的控制台读旧成员的纯文本时照旧显示原文。

   **验证**：带标签的 app 包里，拒绝表测试（`business_refusal_test.go`）、拒绝诊断测试与外层链契约测试按字面 wire JSON 断言正文、`Content-Type`、`X-Content-Type-Options`、`X-Gpuworks-Refusal` 与 `Retry-After`；状态观察测试一行旧纯文本、一行新正文，两者都得到关闭；控制台的 RTL 测试断言轮询页面按语言显示这条拒绝，不出现英文原文；i18n-check 要求码有 en/zh 文案。

16. **每个成员自己的 Raft 进度由它自己的数据库节点回答，`cluster-status` 逐个成员列出（2026-12-07 补充，GWKS-802，已接受，已实施）。** 今天 `cluster-status` 的「Commit index」是 leader 一次新屏障的索引（`QuorumProof.Index`，经注册监听的 `ClusterQuorumFacts.Index`，或从数据库端口读的资格确认，`app/status_quorum.go`），每个成员上看到的都是 leader 的这个数。没有任何地方给出某个成员自己已经应用到哪一条：follower 的卷写满、数据库进程以 75 退出、由服务单元拉起之后（决策 6），它有没有追上、什么时候追上的，运维和验收都看不到。经 follower 的业务读会转给 leader，证明不了 follower 已经应用；角色记录里只有偶尔的 `snapshot_take` 带出一个 `last_applied`。

   规则：
   - **新的问题，由成员自己的节点回答**：数据库端口上 CLUSTER 请求的格式 3。节点在自己的事件循环里同步回答，不分角色，不经 leader，不写日志，不做屏障。回答（类型 SERVERS，schema 3）是 8 个字：版本 1、回答节点的 id、Raft 状态（0 unavailable、1 follower、2 candidate、3 leader）、当前任期、它知道的 leader（不知道为 0）、它知道的提交索引 `commit_index`、本地已落盘的最后一条 `last_stored`、已应用到状态机的最后一条 `last_applied`。原生补丁在企业仓库的补丁集里，与资格确认的格式 2 同一处。
   - **只记测得的值，不推导结论**：读的一方记下回答到达的时间（读的一方的时钟）和这些数，原样给出，不给「已追上」这类结论。一个成员追上了一次已确认的写，是指在那次写确认之后读到 leader 的提交索引 C，这个成员之后某次回答的 `last_applied` ≥ C；比较由读的人做。
   - **不知道与零分开**：问不到的成员记为 unknown，带一个原因代码，不写 0：`not_asked`（数据库端口不通，或没有地址）、`no_transport`（本成员没有可用的成员证书或传输策略，谁都没问）、`timeout`（时限内没有回答）、`no_answer`（连接失败或断开）、`refused`（节点回了失败，带节点的错误码；早于本补充的数据库进程把格式 3 当作不认识的格式，回 `DQLITE_PARSE` 1005）、`unusable`（回答的 id 不是所问的成员，或不合格式，例如 `last_applied` 大于 `commit_index`）。数据库进程刚启动、还没有应用任何条目时回答的 0 是测得的 0；节点正在装入 leader 发来的快照时 `last_stored` 为 0，正在交出 leader 的 leader 回答的 leader 为 0，这两处照原样给出，文档写明。
   - **`cluster-status`**：「Commit index」一行改名为「Leader commit index」，值不变，明确它是 leader 的屏障索引；新增「Raft progress」一节，每个成员一行。本成员和数据库端口探测为通的成员同时各问一次，经与资格确认读同一个成员证书和传输策略的 TLS 连接，时限取探测超时与一次数据库端口问答的上限（5 s）中较短的一个；同时问，一个不回答的成员只让观察多等一个时限，而不是每个成员一个。一行是 `<id> <address> applied=<n> stored=<n> commit=<n> term=<n> state=<follower|candidate|leader|unavailable> leader=<id 或 none> observed_at=<UTC，毫秒>`，或 `<id> <address> unknown (<原因代码>: <说明>)`。
   - **`ClusterObservation`**：每个成员多一个 `RaftProgress`（问到时有值，状态是带类型的常量；没问到时为 nil，`RaftProgressUnknown` 给出上面的原因代码与参数：`refused` 带节点的错误码，`timeout` 带用的时限），与报告的这一节用同一份观察。企业版控制台显不显示由企业仓库另定。
   - **带令牌的 healthz 不加这一项**：healthz 从内存回答，问节点就是一次 I/O；按成员看进度的是排障和验收，`cluster-status` 与 `ClusterObservation` 已经逐个成员问。
   - **追上的用时不承诺上界**：用时取决于积压的条数、是否经过一次重启（决策 6 的 3 s 间隔加日志重放）和存储档位。本补充只让追上看得见。决策 7 开头的「约 1.5 s 追上」是 GWKS-656 小卷上的一次实测，不是承诺。
   - **协议版本不变**：这个问题可以被忽略。旧的数据库进程回失败，server 记 unknown；新 server 配旧数据库进程、旧 server 配新数据库进程都照常工作，`HelperProtocolVersion` 不升。

17. **关键文件方面只有否定结论关闭业务准入；发布、安装、接收新文件都不关闭（2026-12-07 补充，GWKS-800、GWKS-867，已接受，已实施）。** 以前三种情形会关闭成员的业务准入，于是撤下它的业务代际：接收方收到新摘要的字节（`material_received`），安装把文件放到原来没有文件的路径上，成员向对等方上传或发布自己的新清单（`material_installed`）。代际撤下时，leader 上的控制器任期随之结束，新任期把上一任期留下、正在运行的 server 发起的评测写成失败（`BENCHMARK_SERVER_RESTARTED`，ADR 0124 决策 6）。三成员集群上一次普通的评测（`keep_detail` 打开）在 leader 发布第一份带明细的清单时就这样被结束（GWKS-865）。
   - **规则：** 关键文件方面，只有 ADR 0095 决策 3 列出的否定结论（启动、自检、一轮同步、探测、成员不在名单里，以及发布时执行之前的否定结论，`material_*_rejected`、`member_absent`）关闭业务准入。发布本成员的新清单、把新文件装到对等方或本成员、收到对等方送来的字节，都不关闭。这两个关闭原因从关闭原因表中删去。
   - **已完成的资格确认仍然覆盖它确认过的东西。** 新字节放在已确认的字节旁边，不替换它们；已安装文件的检查只看清单列出的文件。成员自己的资格确认不读自己的清单指针；其他成员的资格确认在最后一步发现指针变了就本轮失败、保留上一次的窗口，下一次续期按新的发布核对。所以关闭不保护任何东西，只撤下了业务。
   - **原来顺带拦住的情形改为显式判断。** 关闭 `material_installed` 以前顺带盖住了一个漏洞：强制安装的一轮、成员关系变化后的第一轮不做定期自检，成员自己被改写的配置、主密钥或成员身份会被重新发布而没有否定结论。现在这些轮也把扫描结果与本成员已发布的清单比较（与定期自检同一个比较），差别照 ADR 0095 决策 3 关闭（`material_check_rejected`）；只差待复制类别条目的增减时是下一轮的工作。
   - **后果：** 跑 `keep_detail` 的 server 发起的评测，在 leader 发布新明细时不再被结束，控制器任期继续；配合 ADR 0095 决策 13、14，新明细在任何时刻都不关闭任何成员。本决策由 GWKS-800 实施，与之一起了结 GWKS-867。

## 不采用的方案

- **观察不到 leader 超过新鲜期时 readyz 回 503 `no_known_leader`**（本 ADR 的初稿）。新鲜期是 3 s，只在延迟超过 50 ms 时放大（`storagetier/tier.go:243-249`）。一个成员在选举期间的观察空档 = 距上次成功（最多 0.5 s 加一次尝试）+ 无 leader 的时间 + 等下一次成功（最多 0.5 s）；readyz 503 的窗口 W = 空档 − 新鲜期。在部署说明的 HAProxy `inter 2s fall 2 rise 2` 后面，W ≤ 2 s 不会被摘，2–4 s 有 (W−2)/2 的概率被摘，≥ 4 s 一定被摘，摘掉后 `rise 2` 再加 2–4 s：

  | 档位 | 无 leader 的时间（实测 / 恢复目标） | W | 入口 |
  |---|---|---|---|
  | `standard` | 0.8–2.1 s / 10 s | ≤ 0.1 s | 安全 |
  | `slow-storage`（新鲜期 3 s，不放大） | 1.7–3.1 s（5 次）/ 6 s | 最多 1.1 s；按恢复目标约 4 s | 按档位自己的恢复目标，**整个后端池被摘** |
  | `slow-storage@200ms`（新鲜期 12 s） | 恢复目标约 10.5 s | 约 0 | 临界，长尾即被摘 |
  | 共享存储卡顿（soak 第 1 轮 56 s） | 约 56 s | 约 54 s | 整个池被摘约 54 s，再加 2–4 s |

  池被摘时，TCP 模式的 HAProxy 接受连接后直接关闭：客户端得到的是复位或空回答，而不是今天立即可重发、带 `X-Gpuworks-Refusal` 的 503 `no_known_leader`；控制台无法显示选举或升级状态，升级进度经入口也不可达；agent 连不上而退避。若客户的负载均衡用 `fall 1`（其他负载均衡器与 k8s readiness 常见），`slow-storage` 上每次选举都会摘掉整个入口。一次 L2 用例钉不住这种长尾。少数派成员第 5b 步之前由 readyz 的读取时限摘出（决策 10：`standard` 约 7 s，`slow-storage` 约 20 s；决策 14 起由节点的判定摘出），之后由 `proof_headroom` 在 W − M 内摘出（须先按承接规则的修订）；以后要更快时，用一个由档位推出的单独窗口（不短于 `RecoveryTarget()` 加一个观察周期），不复用 3 s 的业务新鲜期。决策 14 采用的是另一个信号：本成员的数据库节点自己判定失去多数（让位，或没有 leader 超过 max(选举超时, 2 s)），不是观察过期。
- **给 `IsStorageFull` 补 go-dqlite 的错误码。** leader 本地写失败时，数据库辅助程序把 `RAFT_NOSPACE` 与其他未单独映射的 raft 失败一起转成 `SQLITE_IOERR`（10）加固定文本 `leader exec failed`（GWKS-656 的调查，原生层 `gateway.c` 的映射表），客户端分不出磁盘满与别的 I/O 错误；辅助程序唯一给出的 `SQLITE_FULL` 是数据库达到页数上限，与磁盘无关。按这个码猜磁盘满违反 ADR 0067。三个投票成员时，写满 leader 卷的那一笔通常还被确认成功，原生层修复后 leader 上未提交的请求得到 `SQLITE_IOERR_LEADERSHIP_LOST`，驱动已经会在新 leader 上重试。
- **按 HTTP 方法拒绝写入。** `POST /v1/chat/completions` 与登录都会被拦住；改按路径类（决策 4）。
- **成员的到期比较改用 leader 的时间**（GWKS-735 的窄修：带令牌的 healthz 也转给 leader，或把 leader 的时间带进 `store`；产品负责人 2026-12-04 否决）。只修掉会话这一处，一次性令牌、证书、授权与离线判定照旧各按本机墙钟；每一处都要多一次往返；而集群仍然不知道自己的时钟偏了多少（决策 12）。
- **用 `Date` 头测量。** 只到秒，单个样本的误差可达 1 s，是软上限的五分之一。
- **成员各自去问外部 NTP。** 气隙环境里常常没有可达的 NTP；集群要的是成员彼此一致，不是与外部一致；校时本来就是主机的责任，产品只负责发现它坏了。
- **偏差超限时撤下业务代际。** 撤下与重新装配在慢存储上约 11 s（决策 9），而时钟一修好就该立即恢复；关闭就绪已经让入口与 agent 离开这个成员。
- **上限随档位放大。** 上限保护的是固定时长的到期窗口（登录票据 60 s），窗口不随存储变慢而变长。
- **按多数判定偏的是 leader 并自动换主。** 现在不做，理由见决策 12 的「边界」：偏的 leader 被报告，不被换下。

- **按成员的进度用 leader 的 match index**（`progress[i].match_index`）。那是 leader 对 follower 日志的看法，不是 follower 应用到了哪里；follower 能回答时不需要它，follower 回答不了时它也说明不了已应用（决策 16）。
- **从数据目录的日志段文件名推出落盘位置。** 开着的段不在文件名里，而且这是推导、不是测量；也不给出应用到哪里（决策 16）。
- **让角色记录周期性地写出进度。** 记录每分钟至多一条、只在异常时写，`cluster-status` 是另一个进程，读不到 server 收的记录（决策 16）。

## 取舍

前五项由产品负责人 2026-12-02 确认。

- **观察不到 leader 时 readyz 仍是 200**（决策 14 起，本成员的数据库节点自己判定失去多数时除外）。代价是选举期间经这个成员的业务得到 503 `no_known_leader`，少数派成员第 5b 步之前约 7 s（`standard`）、约 20 s（`slow-storage`）后才离开入口（决策 10；决策 14 起见该决策的「效果」）；换来的是慢存储与存储卡顿时入口不被整体摘掉。
- **readyz 不再读库，作为第 5b 步。** 失去的是 W − M（`standard` 约 10 s，`slow-storage` 约 22 s，决策 10）内对业务表损坏、维护阶段变化与坏掉的路由的察觉，这个窗口就是资格确认自己的窗口；换来的是 readyz 与业务出自同一份快照，以及删掉 gate 里两层复核。5a 先于它落地。
- **少数派的旧 leader 在持有期后放开会话，`HoldWindow` = 10 s × 档位**，在 `standard` 上与 `proof_headroom` 把它摘出入口的时间相同（`slow-storage` 上短于后者，见决策 10）：持有期内的一次普通选举或存储卡顿不赶走会话；之后 `server_dial` 节点与经它中继的 agent 都能接到多数派的 leader。代价有两个：
  - **自己放开：** 一个仍在多数派里、但自己的观察连续失败超过持有期的 leader（例如 helper 被饿住，每次尝试都超过 2 s、持续 10 s）会放开全部会话（1000 个），恢复后再重连。这样的成员的资格确认同样在过期，所以可以接受；
  - **`server_dial` 的退避：** 这些节点在 `HoldWindow` 加一个退避步长内才接到新 leader（决策 2 的表）。

  不选保持粘住：那样这些节点在整个分区期间都留在少数派。
- **领导的得失按顺序处理，是尽力而为：先停控制器，再结束会话。** 有了单一处理器、每次回调同一条规则、兜底按「已处理到哪一份」放行，它的代价只是 `server_dial` 会话最多晚 5 s × 档位结束。不选去掉顺序：那样旧控制器会在运行中看到会话消失并据此动作。
- **余量的阈值、提前交出 leader、507 与摄入限流**：阈值按决策 7（`low` 低于 16 MiB + 2 × S、最小 144 MiB；`critical` 低于 8 MiB + S、最小 72 MiB）；`critical` 时提前交出 leader，冷却 5 分钟；507 只作用于 `business_write`；丢弃并计数指标；日志由 server 读取并丢弃、留下缺口标记，修订 ADR 0064 决策 5（不用反压）。507 只拦管理接口的修改，量小；摄入限流才真正减慢卷被写满，代价是 `critical` 且无处可交期间的指标缺口与日志缺口。
- **提前交出 leader 多一次计划内的 leader 变化。** 换来的是避开一次「写满、退出、3 秒后重启」；交接期间进行中的推理流按 0096 保留，而进程退出时它们会断。
- **资格确认过期的宽限期为一个资格确认窗口**（决策 9，2026-12-03 已接受；`standard` 15 s，`slow-storage` 29 s，决策 10）：同一个成员重新当选、资格确认很快恢复时，业务中断从约 12 s 缩短到约 1 s；代价是一次真的证明不了的过期要多占一个窗口的会话与工作者（这期间不接纳业务），之后与今天一样撤下；控制器在宽限期开始时停下、恢复后重新开始领导，比重新装配整个代际快得多。不选「过期即撤下」：撤下与重新装配的代价在慢存储上约 11 s，远大于一次续期。
- **本成员自己让位时立即停止按领导者行事**（决策 1 末段，2026-12-03 已接受）：让位之后不再按一个还新鲜的旧观察接纳请求约 3 s；代价是让角色记录在安全方向上作为依据：一条误报带来一个观察周期的拒绝，并且同样触发 `CrossedLoss`，控制器停下、未完成的放置回滚、调度代际前进，下一次观察回答本成员时按 `GainedLeadership` 重新开始领导。
- **资格确认的时序随档位，readyz 不等续期**（决策 10）：慢存储上例行续期不再让整个入口池被摘，readyz 的回答不再超过入口的检查超时；代价是 `slow-storage` 上失去多数的成员约 20 s 后才离开入口（决策 14 起见该决策的「效果」），存储卡顿中没有答复时继续接纳最多约 116 s（分区时按决策 11 不承接）。不选「只把 readyz 的等待去掉」：余量不变时三个成员照样一起跌破，只是更快地回 503。不选「把余量调小」：余量是入口摘掉成员所需的时间，小于它时业务先于摘除关闭。
- **成员时钟：测量、超过 30 s 关闭就绪，leader 是参照**（决策 12，方向与数值由产品负责人 2026-12-04 定下）。偏差在上限以内时各处按本机墙钟比较的误差不超过偏差（会话临近到期时最多早 30 s 被拒）；换来的是每一处的误差都有界，且不需要按请求去问 leader。leader 自己偏了时被关闭的是 follower，入口只剩 leader；偏的 leader 只被报告，不按多数换下（2026-12-04 选定）。
- **生产者仍要轮询。** 数据库角色只能问出来（helper 协议里没有推送，角色记录不是带版本的协议），成员通道只能探出来。本 ADR 消掉的是消费方的轮询和重复的生产者；角色记录只用来提早一次观察，不作为判断依据。
- **一个新包。** 规则与表放在不带标签的叶子包里，测试在开源 CI 里每次都跑；代价是多一层适配器把 `cluster`、`store` 的事实翻译成快照。
- **不做大改。** 会话仍只在 leader 进程里（ADR 0071 决策 18 与 `member_forward.go` 文件头的服务模型不变）；本 ADR 只给这个模型一个状态所有者。

## 代价（按 1000 节点 / 3000 实例）

这些路径每请求、每事务、每 agent 连接都会走到。

- **每次调度事务与每次提交后的通知：** 今天各一次 `FindLeader`（新开客户端、并行探测每个成员）加一次 `Leader`；改后一次原子读。这是本 ADR 在规模上最大的节省。
- **每个业务请求：** 今天经过 gate、`memberServiceHandler`、`wrap` 三层，8 到 10 次加锁，分布在 gate、资格确认、App 和转发四把共享锁上，另有一次档位查询和 `time.Since`。改后是一次原子读、一次纯函数、gate 的在途计数；把分类与决定放进 context 要 2 次分配（`WithValue` 与 `WithContext`）。
- **每条中继的 agent 连接：** 今天每条一个 250 ms 定时器，1000 个节点都中继到一个成员时约每秒 4000 次唤醒（每次 1–2 µs，不到一个核的 1%）。改后没有周期唤醒：中继等 `LeaderChanged()`，只在领导状态变化（leader 换人、新鲜与持有的翻转）时每条连接醒一次；每次选举或存储卡顿多出几次（新鲜期翻转一来一回），与续期和采样无关。
- **leader 观察：** 控制器与转发今天每个成员每秒 3 次，加上上面每事务、每通知、每次 healthz 的查询；改后每秒 2 次，与事务数无关。
- **会话结束：** 今天不是 leader 的成员只要还有会话，每 500 ms 遍历一次 hub 的会话表；改后每次边沿一次，加上 0110 兜底的一次原子读与读锁。
- **短暂关闭期间等待的请求：** 今天每个请求每 5 ms 加三次锁，持续到 3 s 上限，1000 个并发等待约每秒 60 万次加锁；改后每个请求只在快照变化时醒来。
- **readyz：** 落地 5b 后每次少一次转到 leader 的业务库读取。
- **余量：** 每个成员每 10 s 一次 `statfs` 与一次目录列举，leader 每 30 s 两次成员提问；与节点数、实例数无关。
- **时钟偏差（决策 12）：** 不新增请求：每次成员通道探测的回答多一个头，follower 每 2 s × 档位多算一个中位数（5 个数）；每个业务请求多一次原子读。
- **按成员的 Raft 进度（决策 16）：** 每一次 `ClusterObservation`（企业版的集群页、许可证、离线包与升级分发都调用它，其中控制台缓存 3 s、许可证缓存 3 分钟）与 `cluster-status`，每个数据库端口通的成员多一个 TLS 连接、一问一答，各成员同时进行。正常时多一个往返；一个成员端口通而节点不回答（例如它的存储正卡住）时，这次观察多等一个时限（探测超时与 5 s 中较短的一个）。离线包的观察在持有它自己的锁时进行，这段等待也落在锁内，与今天向注册监听通而不回答的成员问存储停顿时相同。节点回答只读内存里的几个数，不写日志。与节点数、实例数无关。
- **发布：** 每次成功观察分配一份快照（每个成员每秒 2 份），重设一个定时器，关闭一个 `Superseded()` 通道；`Changed()` 在内容变化时关闭，包括每个成员按节拍的资格确认续期（`standard` 每 5 s、`slow-storage` 每 10 s，决策 10）与每 10 s 一次的余量采样，等它的少数订阅方（转发、领导处理器、代际装配、等待中的请求）随之醒来；1000 条中继连接等的是 `LeaderChanged()`，既不被重发、也不被续期与采样唤醒。

`GPUWORKS_FLEET_NODES=200` 的 churn 用例跑的是不带标签的单机 server（`schedulingDB` 为空时 `LocalSchedulingLeader` 不查询，`store/scheduling_role.go:29-31`），本 ADR 改的路径一条都不经过，不能作为证据。实现 PR 要给出，在企业仓库的流水线里跑：带标签的三成员基准，一个 follower 上 1000 个假的中继 agent，改动前后的 server CPU 秒数与定时器唤醒次数；调度事务的微基准，改读快照前后；入口决定的基准（ns/op、allocs/op），与今天三层链的对比。

## 验证

- **纯函数（`memberstate`，默认构建，开源 CI 每次跑）：** 状态 × 路径类的表驱动测试，与外层链契约测试共用同一张表；对随机快照和时间检验不变式：`Ready` 为假且原因不是 `proof_headroom` ⇒ `Decide` 拒绝且代码相同；`Ready` 为真而 `Decide` 拒绝只出现在 `no_known_leader` 与 `business_write` 的 507；`Ready` 不随 `LeaderFresh` 变化。`proof_headroom` 的上界用假时钟测：失去多数（续期一直失败）后 `Ready` 在有效期减余量内变假。
- **会话函数的性质测试：** 对随机的观察序列及其任意合并，`LostSessions` 在每次合并跨过一次失去时为真，覆盖自己 → 别人 → 自己、别人 → 自己 → 别人、持有期过了又重新观察到自己、迟订阅；`GainedLeadership` 与 `CrossedLoss` 同理，`CrossedLoss` 在每次合并跨过一次失去角色时为真（含 S1 自己@e → S3 自己@e+2，以及 `LeaderEpoch` 不变、只有 `RoleEpoch` 前进的新鲜 → 过期 → 又新鲜）；`ContentSeq` 在内容不变的重发上不变、在任一内容字段变化时前进。
- **路径表：** API 契约测试的全量路由清单里每条路由都能分类；`member_only` 在公开监听上不可达；`inference`、`auth` 与读不受 507 影响；平台限制放行表的探针行与路径表一致；架构规则拒绝 `memberstate` 引入标准库与 `storagetier` 以外的依赖。
- **外层链契约测试**（`internal/server/app/member_chain_contract_table_test.go` 与 `member_chain_contract_test.go`，PR #332 已合入；主线满足的格子在 `chainExpectations`，其余连同单号与期望回答在 `chainAwaiting`，修复的 PR 把对应行移过去）：状态（leader、follower、无代际、资格过期、升级窗口、观察不到 leader、到 leader 的成员通道不通）与路径类（含带 gzip 的 `probe_member`）一一对应本 ADR 的命名，本 ADR 落地时按决策 4 的名字改名；监听器功能作为新的一维加入。快照类型落地后，它取代测试里按状态逐个驱动真实组件的准备步骤，表不变，真实组件链的驱动保留。断言状态码、正文、`X-Gpuworks-Refusal`，以及每个状态下 readyz 与一次业务请求的说法符合决策 3。
- **成员通道授权：** 带标记的 `/_member/ask/`、`/_member/reach` 在 leader 上 404；不带标记的业务路径 404；旧成员的转发与提问照常被回答；旧 leader 对 `/_member/reach` 的 400 不使新 follower 判通道不通。
- **监听器功能：** 只开网关功能的 follower 对 `/api/v1/...` 与 `/api/v1/agent/connect` 回 404，不转发。
- **所有者与订阅：** 控制器、转发与 `store` 的提示看到同一个 `LeaderEpoch`；一个订阅方的回调阻塞时，所有者照常发布、其他订阅方照常收到；同一订阅方的回调不重叠；`Leader` 不变的成功观察触发 `Superseded()` 而不触发 `Changed()`；新鲜期与持有期到期、以及之后同一个 leader 再次观察到，都触发 `Changed()`；迟到的、已被替换的生产者的发布被丢弃；中途订阅的一方立即读到当前快照；新代际装上时立即知道 leader。
- **领导处理器：** 失去角色时先停控制器（最多 5 s × 档位）再结束会话；合并的失去又重新当选（`prev` = 自己@e，`cur` = 自己@e+2）时先取消上一任期的控制器、再结束会话、再开始新的领导，不挂住；兜底在处理器还没处理到当前领导版本时不动作（`handledThrough` 为 nil 也算没处理到）、当前领导版本不变超过 5 s × 档位后照样动作，**测试里成功的观察在等待期间持续重发、资格确认每 4 s 续期、余量照常采样**（所有者不冻结），并有一例让处理器卡在一个不理会取消的控制器上，证明重发与续期既不让兜底提前动作、也不让它永远不动作；新代际在上一代际的控制器退出之前不订阅；中继不被资格确认续期与余量采样唤醒；本成员新鲜 → 过期 → 又新鲜的合并回调由 `RoleEpoch` 重启控制器；在仍然领导的成员上撤回再装上代际时控制器重新启动；`NoteSchedulingLeadership(false)` 在失去时照旧执行；晚返回的旧观察不使 `Leader` 倒退；再次成为 leader 时等上一次控制器完全退出才启动新的；边沿之后到达的会话登记被拒绝；`BeginSchedulingLeadership` 走现场查询，提示走快照。
- **中继：** `RelayTarget` 变为 0 时中继连接不改接；变为另一个非零成员时改接。
- **棘轮：** 决策 2 表中被取代的轮询删掉之后，`member_*`、`hub/`、`business_gate_reopen.go`、`business_readiness.go` 里不再出现观察服务状态的定时器，由一个测试或 `scripts/arch-constraints.txt` 的预算守护；白名单只有 0110 的 `hub/session_end.go` 兜底与决策 2 列出的保留项。
- **本成员自己让位**（第 4 步）：角色记录说本成员让位后，下一份快照的 `DatabaseRole` 为假、`HoldsSessions` 仍为真、`Decide` 拒绝 `no_known_leader`，不等观察；让位之前开始、之后才返回「本成员是 leader」的观察被丢弃（用可注入的观察函数固定先后）；让位之后开始的观察回答本成员时 `LeaderFresh` 恢复、`RoleEpoch` 前进、`GainedLeadership` 为真；回答别的成员的旧观察照常接受。
- **后台工作者的归属**（第 2c 步，先在 master 上失败）：归属表逐项断言，`startBusinessWorkers` 不启动表外的循环（语法树检查），模块服务缺归属时 `New` 失败；follower 的代际不为运行中的批次起执行器，批次在 `Run` 返回后仍是原状态、没有错误码；换主时旧 leader 确认失去之前它的每个只在 leader 上的工作者都已返回，新 leader 启动其中每一个，不领导的成员一个也不启动，重新获得领导时再启动一次（以工作者自己的启停为信号，不靠等待时间）；重新获得领导的控制器不带上一任期的任何内存表；定时 occurrence 在三个成员同一时刻求值时只执行一次，离线节点在三个成员同一时刻恢复时只被探测一次（多成员 dqlite 夹具，真实 helper）；缺输入文件的成员不启动、不失败批次并写码，文件回来后执行完成并清码，持有中的批次取消后为 `cancelled`、过了窗口为 `expired`；换主间隙里给睡眠部署的请求被挂起，下一个任期唤醒它；失去角色在 drain 上限内记下，卡住的工作者退出之前不开始新任期；按生产时序，一次跑满超时的观察不重启任期，连续两次才结束；回答不是本成员时立即结束，不享受新鲜期；任期开始时卡健康用库里打开的记录替换内存。领导变化、drain 上限与新鲜期的测试经生产的 `superviseTerms` 与 `RunTerm` 驱动。
- **任期交接**（2026-12-09 补充）：`NewPlan` 拒绝没有交接、交接说明为空、以及带交接的每个成员上的工作者；放在 `OnLeader` 却不实现 `LeaderHandover` 的模块服务让 `New` 失败，带交接的 `OnEveryMember` 服务同样失败；`TestEveryLeaderWorkerHasAHandoverCell` 要求社区版每个只在 leader 上的工作者都有交接说明并在交接矩阵里有行或登记的缺口，列出的行必须是矩阵源码里有的；缺口数由预算 `leader_workers_without_handover_cell` 守住。
- **资格确认过期的宽限期**（第 2b 步，先在 master 上失败）：过期而没有否定结论时代际不撤下（同一个代际对象、会话仍在 hub 表里、成员通道上的服务仍在），期间新的业务请求、agent 接入与 readyz 回 503 `proof_expired`，经闸门的写入被拒绝，控制器停下；agent 的上报照常落库；宽限期内续期成功后不重新装配就恢复，一次业务请求立即成功，控制器重新开始领导；**过期前开出的一个慢推理流在跑时**续期成功，下一个业务请求同样立即成功（闸门在有在途事务时也能按同一代际重新打开），而闸门在宽限期里又被别的原因挂起过时不重新打开；宽限期内得到否定结论、或出现别的关闭原因时立即撤下；宽限期用完时撤下。用假时钟与可注入的资格确认结果驱动。L2：在 leader 上制造一次约 2–3 s 的存储卡顿，让同一个成员重新当选，断言业务中断不超过资格确认恢复的时间加一个周期，且 follower 不出现 `leader_unreachable`。
- **成员时钟偏差**（第 2d 步，先在 master 上失败）：
  - 单元测试，注入的时钟与样本：偏差与误差上界的算术；时钟头按 RFC 3339 解析，缺失、为零或格式不对时不是样本；往返 ≥ 1 s 与为负的样本被丢掉；最近 5 次探测里少于 3 个样本不作出结论；已有的结论在连续 3 次探测没有样本后被忘掉，成员开放，记一次告警，再有 3 个样本时重新判断；三次一个样本时，关闭的结论在时钟改好后、`ok` 的结论在时钟跳了后，都在有限次探测内被忘掉，`measured_at` 是中位数取得的时间；隔一次有一次样本时（时钟快 111 s）结论关闭一次后保持关闭，readyz 不翻转，只记一行；回答 503 `not_the_leader` 的探测不产生结论，也不改变已有的结论；中位数不被一个离群样本带偏；超过 30 s 关闭、5–30 s 之间保持关闭、回到 5 s 以内重新开放；换主与本成员成为 leader 时清空并开放；leader 不带时钟头时不判断；级别只在变化时记日志。
  - 三成员（带标签，`dqlite`）：一个 follower 的时钟注入 +111 s，readyz 在约 3 个探测周期内回 503 `clock_skew` 与 `CLUSTER_CLOCK_SKEW`，经它的业务请求回同一个 503，`/healthz`、带令牌的 `/api/v1/healthz`（含 `clock_offset`）与成员通道照常；leader 与另一个 follower 不受影响；时钟恢复后重新开放。
  - HA-N31 重跑：期望从「follower 的带令牌 healthz 提前 401」改为「follower 的 readyz 在约 6 s 内 503 `CLUSTER_CLOCK_SKEW`、healthz 显示约 111 s 的 `clock_offset`」。soak 与 hapool 的时钟用例随后加。
- **L2 三成员**（带标签，需要 helper，在企业仓库的流水线里以 `GPUWORKS_TEST_STRICT=1` 跑，按测试先行一步的矩阵）：kill -9 helper 后 server 以码退出，模拟 `Restart=always` 的监督拉起后成员重新就绪；只断一个 follower 到 leader 的成员通道；**隔离 leader**：它的控制器在新鲜期后停下，持有期后放开会话，`server_dial` 节点在上界内接到多数派的 leader，少数派成员的 readyz 在读取时限内回 503 `request_deadline`，入口在 `fall` 次检查内摘掉它（决策 10）；leader 卷 ENOSPC 后在监督下恢复（GWKS-656 的 dm-delay 配方）。全程检查 readyz 与业务的说法符合决策 3。
- **余量：** 纯函数测试覆盖级别计算（下限、两次采样的回升、阈值上下）；`statfs` 经可注入的接口测试失败与零值；交接选目标（只选 `ok`、交接前复问、冷却期内与维护阶段不是 `serving` 时不交接、都不 `ok` 时不交接并对 `business_write` 回 507）；摄入限流在 `critical` 时生效：遥测流照常被读、日志被丢弃并留下缺口标记、没有堆积的流与协程，恢复后照常入库；`agent_enroll` 类不受 507 影响；集群模式下 `SQLITE_IOERR` 的写入失败不被当成 507。L2：leader 卷用小 loop 设备逐步写满，在 `critical` 时交出 leader，原 leader 不退出；三个成员都小卷时 leader 对管理写入回 507、推理与登录照常、空间释放后恢复。

- **资格确认的时序与 readyz 不等续期**（决策 10）：时序推导是不带标签的纯函数测试（每个档位的数字、Reserve、R ≥ S、`fall × inter ≤ M − 1 s`）；假时钟按 `slow-storage` 的续期用时跑上百个续期周期（含失败一次再成功），readyz 一次也不回 `proof_headroom`；续期正在进行、余量内与过期时 readyz 都立即回答（断言回答时没有任何证明完成、没有等待）；续期一直失败时 readyz 先于业务关闭变为 503。带 `dqlite` 标签的三成员测试用真实 helper 与按 `slow-storage` 推出的时序，在续期进行中检查 readyz 立即 200；另一个三成员测试停掉两个对等方，断言留下的成员的 readyz 在检查超时之内回 503 `request_deadline`（在 master 上失败：读取等满 5 s，回答不带代码；决策 14 起由该决策的验证取代）。

- **承接的条件与过期不重开**（决策 11）：假时钟与真实的 `Reprove`，每次续期回没有答复（没有 leader）。对等方都不回答时，`proof_headroom` 在 W − M 出现、持续不少于 `fall × inter`，接纳在 W 关闭，到 4W 都不再打开；对等方回答时，同样的续期序列让接纳一直保持；对等方先不回答、接纳过期之后又回答时，没有答复的续期不重新打开，只有一次成功的续期打开。每一项都先在 PR 1 上失败（在 PR 1 的代码上补一个空的对等方回答注入点，行为照旧）。对等方计数（不少于 ⌊n/2⌋、任何 HTTP 回答都算、请求以 I 为限）用真实的成员 mTLS 与 httptest 监听器测；带 `dqlite` 标签的三成员测试走生产的拨号，让对等方监听器断开连接，断言没有多数时日志写出原因代码与每个对等方的错误。进行中的续期：对等方回答时接纳越过截止保持，对等方不回答时在截止关闭，对等方停止回答后在最近一次回答 + W 关闭（在没有后台确认的代码上失败）；过期之后对等方一直回答，没有答复的续期也不重新打开。

- **升级的拒绝代码**（决策 13，第 2e 步，先在 master 上失败）：
  - 等待迁移的成员（分类得到 `ErrSchemaUpgradePending`，或启动时阶段为 `upgrading`）对物料请求回 503 `receiver-not-started` 并带 `X-Gpuworks-Material-Awaiting: cluster-upgrade`；阶段为 `frozen`、`recovering` 等与因别的原因关闭的成员不带。批量读取与探测路径都把这个头带回。混跑：旧接收方不带头、旧发送方不认识头，两种都仍算没有答复，不是否定结论。
  - 假时钟与真实的 `Reprove`，三成员：两个对等方都回这个头时记下「被升级挡住」，过期之前 readyz 的 `proof_headroom`、过期之后业务请求、agent 接入与 readyz 都回 503 `CLUSTER_UPGRADE_IN_PROGRESS`、`X-Gpuworks-Refusal: cluster_upgrade` 与 `Retry-After`，宽限期用完、代际撤下之后同样；代际在宽限期内照常保留（决策 9）；一次成功的续期恢复业务并清掉。接纳仍有效时（过期之前）`no_known_leader`、`leader_unreachable` 与 507 `storage_full` 保留各自的代码。一个对等方带头、另一个连接被拒时不记，仍是 `proof_expired`。否定结论回它自己的代码。升级进度在记下期间回 `waiting`。
  - 重新开放：维护阶段读到 `serving` 之后，代际装上、资格确认有效之前，业务请求、readyz、`no_known_leader` 与转发路径上的 `leader_unreachable` 都回升级码，507 `storage_full` 保留它自己的代码；清掉按第 3 条的状态判断（转发的成员还要到 leader 的通道判通），不需要有请求，覆盖这几种次序：探测先判通、代际后装上（通常的次序）；代际先装上、通道还没有一次成功的探测（S10 的尾巴，`leader_unreachable` 仍回升级码）；重新开放期间本成员成为 leader；观察到的 leader 从 L1 换成还没有结论的 L2；经转发得到一次不是拒绝的回答；重新开放期间 leader 经转发回来的 `not_the_leader` 回升级码、`storage_full` 保留；不转发的成员（夹具里的 `withoutReach`）只看 `openUnrecorded()`，不靠 W 清掉；W 之内没打开时回各自的代码；`member_revoked` 立即回它自己的代码；成员之间的回答保留各自的代码。外层链契约表加「被升级挡住」与「重新开放中」两行。
  - L4 S10 的断言 a 按本决策收紧，从第二台 follower 停止起算，不从它回来起算：从它停止之后旧 leader 的第一个非 200 的业务回答，到迁移完成后第一个 200，每个 503 都是 `CLUSTER_UPGRADE_IN_PROGRESS`，唯一的例外是重启空档里的 `proof_expired`：它只允许出现在这台 follower 以等待迁移的身份第一次回答物料请求之前，且不早于 leader 上一次成功续期 + W（从 leader 日志取）；空档里的条数与时长单独报告。正在停止或重启的那台连不上不算回答。起点版本含本补充时才判第 2 条，否则只判第 3 条。

- **失去多数时 readyz 立即回 503**（决策 14，第 2f 步，先在 master 上失败）：
  - 带 `dqlite` 标签、真实 helper、`slow-storage@160ms`（进程的档位与资格确认的时序都按它）的三成员测试：停掉另外两个成员后，从停止起每 0.5 s 对留下的成员发一次 readyz，每次都在 2 s 内回答，并在决策 14「效果」给出的上界内回 503 `no_known_leader`（留下的原是 leader 时从停止起 4.8 s；原是 follower 时从角色记录里的 `election_start` 起 H，进行中的慢写只推迟 `election_start`；各加 1 s 余地）（在 master 上失败：每次 4.5 s，第一次 503 不带这个代码）。同样的断言用于切断一个 follower 的数据库端口与成员通道的情形。有多数、业务库的 4 个连接都被挂住的语句占满时，readyz 仍在 2 s 内回答。不投票的成员的 readyz 不受节点状态影响。
  - 单元，假时钟与注入的角色记录与本地回答（有 leader、没有 leader、不回答、回答超时）：让位后立即 503、竞选超过 H 后 503、`following` 或 `election_won` 后立即恢复、询问超时不改变状态、丢了 `following` 记录时询问回答有 leader 即恢复。读取者：S 的上限、放弃后照常开始下一次、放弃的读取最多 1 个、读取失败、第一次读取之前。回答路径不做 I/O：注入一个挂住的读取与一个挂住的节点询问，readyz 仍立即回答。
  - L4：停两台、少数派分区与隔离 leader 的场景按 2 s 的探测超时重跑；kill leader 的普通选举里报告每个成员回 `no_known_leader` 的次数与时长。

- **按成员的 Raft 进度**（决策 16，第 2h 步）：
  - cluster 包，不带标签：回答按字面字节解码，覆盖正常、版本不对、id 不是所问的成员、状态越界、`last_applied` 大于 `commit_index`、多余或缺少的字、失败回答（按真实网关的 `DQLITE_PARSE` 1005）、超出上限；请求的字节逐字断言；超时与取消。
  - cluster 包，带 `dqlite` 标签、真实 helper：三个成员各自回答，id 与状态对得上，follower 回答的 leader 是 leader；停掉一个 follower 的数据库进程，它的问题回答不了（unknown，不是 0）；在 leader 上写入，读到 leader 的提交索引 C 大于这个 follower 停止前的 `last_applied`；重新启动它，在上界内读到它自己回答的 `last_applied` ≥ C。
  - app 包，带标签：报告的「Raft progress」一节与 `ClusterObservation` 出自同一份观察：端口不通不问、问了不回答、拒绝、回答不是所问成员的、没有成员证书、正常回答各一行，原因代码对得上；各成员同时问（三个成员各自等到三个问题都到达才回答，全都答得上）；「Leader commit index」一行。

## 实施

本 ADR 合入后按决策 8 的步骤实施，每一步一个 PR，每个 PR 先写在 master 上失败的测试，再改代码：

- 第 1 步里还没合入的修复各按自己的单子走；监听器功能的缺口是 GWKS-660（PR #335）。
- 第 2 至第 5 步、第 7 步各一个 PR；第 5 步的 5a 与 5b 分开；第 2b 步（决策 9）一个 PR，不依赖所有者，可在第 2 步之后任何时候做，含闸门按同一代际重新打开与宽限期内控制器的停启。决策 10 一个 PR（GWKS-707），决策 11 在它之上一个 PR，都不依赖所有者；它与第 2b 步都改资格确认与 gate，后合入的一方在前者之上调整（宽限期改取档位的 W）。
- 第 2c 步（决策 2 末段「后台工作者的归属」）一个 PR（GWKS-705），不依赖所有者。
- 第 2d 步（决策 12）一个 PR（GWKS-735），不依赖所有者；控制台成员卡片的显示随后在企业仓库做。
- 第 2e 步（决策 13）一个 PR（GWKS-763），不依赖所有者；升级命令的公告（决策 13 第 4 条）随后在企业仓库做。
- 第 2f 步（决策 14）一个 PR（GWKS-781），不依赖所有者，在决策 10、11 之上；参考入口的修改随同一个 PR 写进运维文档。
- 第 2g 步（决策 15）一个 PR（GWKS-769），不依赖所有者；控制台的文案，以及写着纯文本正文的 `docs/reference/api-conventions.md`、`docs/explanation/control-plane-cluster.md`、`docs/how-to/troubleshooting.md`（连同 `docs-en`）随同一个 PR。企业仓库随后把控制台测试里关闭成员的纯文本夹具（`ui/console/tests/cluster/harness.tsx` 的 `closed`）换成新正文。
- 第 2h 步（决策 16）一个 PR（GWKS-802），不依赖所有者。数据库节点的回答在企业仓库的补丁集里，一个 MR，同时提升 `OSS_REF` 并改 `clustercli` 的测试与 `docs/reference/cli.md`；开源的 PR 不等它：旧的数据库进程下各成员的进度是 unknown。带标签的三成员测试需要带补丁的 helper，所以企业仓库的流水线跑到它时，补丁必须已在同一个构建里。
- 第 6 步与 ADR 0110 的第 3 步同一个 PR 或相邻落地：领导处理器、`EndSessions`、兜底与取代 `observeLeaderOnce` 的电平关闭要一起换掉。
- 每一步的 PR 写明在本地跑了什么、带标签的测试与 L2 在哪里跑（企业仓库的流水线，`GPUWORKS_TEST_STRICT=1`），以及「代价」一节要求的测量。

## 后果

- 文档（同一改动里同步 `docs-en` 同路径页面并更新哈希标记）：[控制面集群的行为与边界](../explanation/control-plane-cluster.md#故障时的行为)写明 readyz 的不变式与三处例外、成员只在服务单元下受支持与 helper 退出后的恢复路径；落地 5b 时拒绝代码表中只出现在 readyz 的代码只保留 `proof_headroom`；[API 参考](../reference/api.md)中 readyz 的说明随之更新并重新生成 `aihelper/apidocs_gen.go`（`make api-docs`，今天它说「业务库不可读……时 503」）；`CONTEXT.md` 增加「成员服务状态」词条；[故障排查](../how-to/troubleshooting.md)中「服务端主机的磁盘已满」补上集群成员的情形（级别、交接、507、日志缺口与指标丢弃、释放空间后的恢复）。ADR 0064 决策 5 已加一行指向本 ADR（随本 ADR 合入）。
- ADR 0106 的探测与判定规则保留（混跑判定按决策 1 修正），归属改到所有者；决策 2 保留。ADR 0096 的退役机制不变，触发由电平改为边沿。
- 决策 12：[控制面集群的行为与边界](../explanation/control-plane-cluster.md)写明成员时钟的要求（与 leader 相差不超过 30 s，超过 5 s 告警）、拒绝代码表加 `clock_skew`；[API 约定](../reference/api-conventions.md)的错误码表加 `CLUSTER_CLOCK_SKEW`；[API 参考](../reference/api.md)的 healthz 字段加 `clock_offset` 并重新生成 `aihelper/apidocs_gen.go`；`CONTEXT.md` 增加「成员时钟偏差」词条。
- 决策 12（2026-12-09 修订，GWKS-958）：时钟判定归成员进程所有，比业务栈的重建活得长。成员材料换期时在进程内重建的业务栈接着用原来的判定和探测窗口，不从「没有判定」重新开始；判定只按本决策的两道门槛或参照的 leader 换了而改变，每次改变都记本决策规定的那一行。
- 决策 13：[控制面集群的行为与边界](../explanation/control-plane-cluster.md#升级集群的表结构)的「窗口内的回答」扩展到从业务停止到重新打开的整段（「直到最后一台被替换，业务都还在」一句与今天的行为不符，已随本补充的 PR 改正为第二台换上之后至多一个资格确认窗口业务就停止）。
- 决策 14：[控制面集群的行为与边界](../explanation/control-plane-cluster.md)的参考入口表把 `slow-storage` 的检查超时改为 2 s，少数派离开入口的时间与「观察不到 leader」一条按决策 14 改写；ADR 0106 决策 2 加一行指向决策 14（随本补充合入）。
- 决策 16：[控制面集群的行为与边界](../explanation/control-plane-cluster.md)写明 `cluster-status` 的「Leader commit index」是 leader 的、「Raft progress」逐个成员给出自己测得的进度，以及怎样据此判断一个成员追上了一次写。
- 会话怎么结束、Online 怎么判定、离线写入归会话迁移 ADR（0110）。存储后端怎么选留给 ADR 0080；`memberstate` 不依赖构建标签，0080 落地时不需要再动它。

## 补充（2026-12-08）：成员到数据库的 SQL 连接，存活上限不随档位放大

**背景。** 三成员集群（`slow-storage@200ms`）上，一个 follower 只与 leader 断开（与另一个 follower 仍相通，多数完好），之后所有成员上需要 leader 的接口挂住约 16 s，随后 leader 与空闲的 follower 以 `proof_headroom` 拒绝，两个成员离开入口 11.5 s（GWKS-907）。原因：被切断的 follower 断开时，正好有一个写事务开在它到 leader 数据库的 SQL 连接上。leader 的写锁要等数据库进程关闭这条连接才释放，其间每个成员的写入都排在它后面，包括时限 5 s、不随档位变化的成员资格授权与资格确认。连接的存活上限（空闲 1 s 后每 1 s 一次 keepalive，加同样长的 `TCP_USER_TIMEOUT`）原来对 Raft 连接与 SQL 连接一样随档位放大，`@200ms` 时 12 s，于是授权与确认都超时，资格确认跌进余量。

18. **SQL 连接的存活上限固定 3 s，只有 Raft 连接随档位放大。**
    - server 拨向成员数据库端口的连接都只承载 SQL（Raft 连接只在数据库进程之间）。成员的数据库连接池、找 leader 与证书核对都经同一个拨号（`dialMember`），server 在自己这一端始终用 3 s，不再随档位放大（`cluster.SQLConnectionLivenessLimit`），并在 ALPN 里提供下面的名字。集群备份与加入前的成员探测各自拨号、不经它：它们是有自己期限的短连接，不持有业务写锁，不改。
    - 数据库进程接受连接时按 TLS ClientHello 区分：server 拨号时在 ALPN 里提供 `gpuworks-dqlite-sql`（`identity.SQLConnectionProtocol`），数据库进程在 `GetConfigForClient` 里看到它就给这条连接 3 s；什么都不提供的（另一个数据库进程的 Raft 连接、不提供它的旧 server）照旧随档位放大。数据库进程不声明任何协议，所以不协商出 ALPN，新旧版本的握手都不变。
    - Raft 连接与成员通道（ADR 0110 决策 10.5）不变：它们随档位放大，是为了不在 leader 让位的同一时刻断开连接，让选举先做出结论。SQL 连接没有这个顾虑：被断开的语句以坏连接返回，database/sql 换连接、重新找 leader 后重试。
    - 混跑：旧 server 拨向新数据库进程，那条连接照旧放大；新 server 拨向旧数据库进程，server 一端是 3 s，数据库进程一端照旧放大。两端都升级之后才完全生效。
    - [ADR 0112](0112-server-unit-kill-mode-mixed.md) 决策 9「等 leader 的终点」里，已连上的语句在 leader 主机停止响应时等的「连接的存活上限」，由此变为不随档位的 3 s。

**取舍。**

- **接受每次切断约 4 s 的写入停顿。** 写事务进行中的成员失联时，leader 的写锁仍要等连接被判死才释放：空闲 1 s 后开始探测，3 个探测没有回答，约 4 s，其间所有成员的写入排队。这在授权的 5 s 时限之内。产品负责人 2026-12-08 接受这个代价。
- **不在数据库进程里另外关闭失联成员的 SQL 会话。** 例如按 Raft 一侧的失联判断提前关闭同一成员的 SQL 连接，能把停顿再缩短，但要在数据库进程里把两类连接按成员关联起来，不做。
- **用 ALPN 区分，不用端口区分。** 另开一个 SQL 端口要改成员地址、证书与防火墙要求；ALPN 只在握手里多一个名字，旧版本两端都忽略它。

**后果。**

- 名字 `gpuworks-dqlite-sql` 是与已发布的数据库进程之间的契约，由 `internal/server/cluster/external_surface_test.go` 钉住。
- [控制面集群的行为与边界](../explanation/control-plane-cluster.md)与企业版的部署说明写明：随档位放大的是 Raft 连接与成员通道，SQL 连接始终 3 s。
- 只缩短对端主机黑洞或宕机时的判死时间。数据库进程被暂停（例如 `SIGSTOP`）时内核仍回答确认与 keepalive，连接上的语句照旧等到它恢复。

## 补充（2026-12-10）：管理面不随业务代际拆装

状态：提议中。解决 GWKS-1091、GWKS-1090；保持 GWKS-1079 的行为。与 [ADR 0137](0137-membership-and-cluster-generation.md) 同日的补充（基准线、投票成员多数、加入者发起的更换）一起实施。

**背景。** 成员的注册监听上有两组路由。
- 业务关闭时也提供的一组，在关闭态的路由器上（`internal/server/app/joined_closed.go:176-213`）：材料接收、注册来源、成员观察与诊断、证书续期。
- 邀请、成员列出与移除与更换（`api.ClusterEnrollmentRouter`，`internal/server/api/cluster_enrollment.go:97-108`），以及加入领取准入用的证书签发，属于业务代际：业务激活时经 `adoptPreparedHandler` 装上（`internal/server/app/member_business_activation_dqlite.go:64`），业务关闭时随代际撤下。

后果：

- 整个集群业务关闭时，管理员无法经接口列出、移除、更换成员，也无法发邀请，现场不能自救（GWKS-1091）。ADR 0148 之后数据档不再关闭成员，但信任根、成员关系与资格确认的到期仍可能关闭全部成员，正是这时最需要管理接口。
- 启动时注册监听有一段空档（GWKS-1090）。成员启动时先开一个只答事实的注册监听（`prepareClosedFactsListener`，`internal/server/app/joined_closed.go:57-67`）。分类阶段装材料时（`assembleClosedMemberMaterials`，`internal/server/app/joined_classification.go:329`）经 `replaceClosedEnrollment`（`joined_closed.go:215`）把它关掉，新的关闭态监听要到 `runJoinedMaterialLifecycle` 里才启动（`internal/server/app/joined_material_lifecycle.go:182-209`）。这段时间同一地址上没有监听，加入请求以「连接被拒绝」失败，加入命令不重试，立即结束。每次重建材料生命周期都会再出现一次。关闭态与业务态之间的切换已经在同一个监听上换处理器（`adoptPreparedHandler`、`withdrawPreparedHandler`，`internal/server/app/enrollment_server.go:99-133`），没有这个空档。

19. **管理面是控制面的一部分，只依赖信任根与数据库，不随业务代际拆装。**
    - **路由归属。** 邀请（`POST /api/v1/cluster/invitations`）、成员（`GET /api/v1/cluster/members`、`POST .../remove`、`POST .../replace`）、加入领取准入与证书恢复（`POST /api/v1/cluster/enrollment/certificate`、`.../recover`），以及 ADR 0137 2026-12-10 补充新增的成员间路由 `POST /_cluster/baseline`、`POST /_cluster/replacement`、`POST /_cluster/members/leave`，都装在关闭态的路由器上：成员进程打开数据库、核对完信任根之后就提供，业务开放与否都一样，下一条列出的关闭原因除外。业务代际不再携带这些路由。
    - **仍然关闭管理面的关闭原因。** 下面这些原因说的是本成员的数据、时钟或身份不可信，不是「业务暂停」，管理路由与业务一样拒绝：
      - 被取代（ADR 0137 决策 15）：回 `CLUSTER_DATA_SUPERSEDED`。包括 `enrollment/certificate` 与 `.../recover`：旧数据里还承认、恢复时已吊销的密钥，不会从被取代的成员拿到新证书。
      - 时钟偏差超过上限（决策 12）：回 `CLUSTER_CLOCK_SKEW`，读写都拒绝，因为邀请的期限与会话的到期都用本成员的时钟（`tx.NowFunc()`、`managementSessionByHash(..., time.Now())`）。
      - 本成员不在准入中或准入被吊销（成员关系的原因），以及本成员有信任根档的否定结论（ADR 0148 决策 3）：回 503 `CLUSTER_UNAVAILABLE`，参数 `reason` 为本成员的关闭原因。
      - 成员间的读路由同样适用，逐类写明：基准线路由（`/_cluster/baseline`）在上面这些原因下都拒绝，被取代成员的应有集合来自旧数据，身份不可信的成员给出的清单也不可信。持有方的字节路由（ADR 0148 决策 1）在被取代时拒绝（旧数据里还承认恢复时已吊销的密钥）；时钟偏差超限时只拒绝还不是数据库成员的调用方（读取窗口按本成员的时钟判断，ADR 0137 2026-12-10 补充决策 19）；有信任根档否定结论时照常给，因为读的一方按摘要核对字节。本成员没有准入或准入已被吊销时同样拒绝。这些拒绝说的是持有者自己，不是调用方，所以回 503，带「无结论」的拒绝标签（名字以 ADR 0148 决策 1 为准），码与上面相同：`CLUSTER_DATA_SUPERSEDED`、`CLUSTER_CLOCK_SKEW`、`CLUSTER_UNAVAILABLE`（参数 `reason`）；关闭原因的码放在 ADR 0148 决策 1 为持有方路由定下的拒绝码响应头里，取回方按头里的码判断，不解析正文；取回方换下一个持有者。结果按「送达、没有结论、ReadForbidden、NotHeld」的优先顺序判断：没有持有者给出字节、而有持有者回了 503 或 429，或带码的 403 与 404 同时出现，或有持有者回了 200 而正文在传输中失败时，这一项的结果是没有结论；`ReadForbiddenError` 要求至少一个带码的 403，且其余每个被问的持有者都回了带码的 403 或不可达；正文完整到达而摘要不符或超长的持有者，在本次取回里按不可达算。没有结论是 ADR 0137 决策 19 规定的取回四种结果之一，类型为 `*memberdata.NoVerdictError`，既不是 `NotHeldError` 也不是 `ReadForbiddenError`；加入者重试它直到 `CLUSTER_JOIN_BASELINE_STALLED`，`STALLED` 带上持有者的关闭码，已在集群里的成员把它与 NotHeld 一样处理。被问的持有者只取自在读取点上准入未吊销的成员，所以已被移除、仍在运行的成员回的 503 挡不住加入。403 `MATERIAL_READ_FORBIDDEN` 只用于调用方自己的准入（已吊销、过了读取窗口等）。持有方一侧的实现落在 ADR 0148 决策 1。
      其余关闭原因（资格确认到期、别的来源的材料或信任根结论、升级保持）都不关管理面。契约测试对每个管理路由逐个断言：上面几种关闭态下拒绝并带对应的码，其余关闭态下由本成员回答。
    - **一个进程一个注册监听。** 注册监听在进程里只开一次：启动时开的事实监听就是之后的注册监听，事实、关闭态、业务态的路由都经同一个处理器原子换装，`replaceClosedEnrollment` 的关、开不再出现，材料生命周期重建时也一样。两个阶段的 TLS 配置若不同，经 `tls.Config.GetConfigForClient` 换装，不重开监听；换装时先替换基础处理器，再发布放宽后的 `activeTLS`（从 `RequireAndVerifyClientCert` 切到 `VerifyClientCertIfGiven`），避免无证书的首次加入者在切完 TLS、尚未装好注册路由的瞬间看到 404（2026-12-19 修订，GWKS-1090）。业务切换时 `adoptPreparedHandler` 拒绝 TLS 变化（`sameEnrollmentTLS`）的规则不变。实施时先核对启动的两个阶段 TLS 配置是否确实不同。
    - **加入命令的重试。** 连接层在加入自己的期限内退避重试，单次请求的连接层重试总时长另以 90 秒为上限（`min(调用方期限, now + 90 s)`，与加入阶段 503 重试的 90 秒上限对齐，更短的调用方期限仍优先；2026-12-20 补充，GWKS-1090）：连接被拒绝；握手之前或握手中连接被重置或读到 EOF，且没有收到任何 TLS 告警。2026-12-19 修订（GWKS-1090 重开）：启动分类完成前的事实监听继续保留 `RequireAndVerifyClientCert` 证书校验要求；对尚未持有成员证书、凭邀请令牌或 CSR 发起的首次领证与证书恢复调用（`POST /api/v1/cluster/enrollment/certificate` 与 `.../recover`，已完成服务端证书与固定根证书核验且客户端未出示证书），在加入期限内额外对 TLS 1.3 的 `certificate_required`（告警码 116）退避重试——RFC 8446 与 Go `crypto/tls` 在服务端握手阶段拒绝空客户端证书并发出该告警，此时服务端 HTTP 层尚未读取或处理任何请求字节，因此重试安全。收到其他任何 TLS 告警（包括 `bad_certificate`、`certificate_revoked`、`unknown_ca`）、已持证的 mTLS 调用收到任何 TLS 告警（含 `certificate_required`），或核对服务端证书失败，仍立即失败；证书、准入、密钥被拒绝仍立即失败（ADR 0137 决策 8）。
    - **数据库读写。** 管理员会话的核对只读复制库（`ManagementSessionByHash`）。业务写入屏障（`InstallBusinessWriteBarrier`）只挡 `withBusinessWriteTx` 一类路径（`internal/server/store/business_write_barrier.go`），不挡读，也不挡 `clusterWriteTransaction`。签发邀请与写入更换绑定留在 `clusterWriteTransaction`，保留写入守卫：本成员自己的准入必须有效（`internal/server/store/replicated_writer_guard.go`）。它们今天就不在屏障下；实施时加测试，断言业务关闭的成员上签发成功。领取、吊销照旧经成员关系事务。
    - **数据库不可用时**（本成员失去多数、数据库还在启动），这些路由回 503 `CLUSTER_UNAVAILABLE` 与 `Retry-After`，不回 404，也不回 401。这些路由在集群身份读不到时已经用这个码（`internal/server/api/cluster_enrollment.go:113-120`），不另起新码。今天 `claimsFromRequest`（`internal/server/api/cluster_enrollment_auth.go:17-50`）把 `ManagementSessionByHash` 的任何错误都当作没有会话，回 401，客户端会因此丢掉有效的会话。鉴权改为区分「库读不到」与「没有这个会话」，前者先回 503。404 只表示路由不存在（ADR 0137 决策 7 的 `serves_no_route`）。文案的 en/zh 与代码同一改动。
    - **路径分类。** 决策 4 的表只覆盖公开监听。注册监听另有一类 `cluster_management`：本成员回答，不看业务是否开放（上面的关闭原因除外），不转发。
    - **改变的已有决定。** 决策 17 的「关闭业务准入」只撤下业务代际，不再连带管理面（上面列出的关闭原因除外）。邀请、成员与领取准入的路由从「业务激活时经 `adoptPreparedHandler` 装上」改为常驻在关闭态的路由器上；ADR 0137 决策 18 的「只在有自己数据库节点的成员上注册」不变。
    - **安全论证：业务关闭的成员提供管理路由。**
      - 鉴权不变：平台管理员会话加 `server.configure`，核对只读复制库；过期、被撤销的会话照常拒绝。
      - 数据、时钟或身份不可信的成员不提供，见上面的关闭原因。被取代的成员若照常回答，旧数据目录就能在旧集群里签发邀请、移除成员，还能给恢复时已吊销的密钥发证书。
      - 写入守卫保留：准入已被吊销、却还在数据库成员中的成员（ADR 0137 决策 6 说的 GWKS-460 时间窗、`force`、恢复）写不进邀请与绑定。
      - 每个写入都要数据库多数提交：在少数一侧的成员写不进去，回 503 `CLUSTER_UNAVAILABLE`。所以关闭的成员经这些路由能做的事，不超过一个开放的成员在同一个多数下能做的。
      - 加入领取准入（证书签发）在关闭时照常：凭一次性邀请令牌，校验与开放时相同；签发者属于上面的关闭原因时同样不签。
      - 不在网络上新增登录入口；没有会话时用下一条的本地命令。
    - **业务关闭期间取得新的管理会话：本地命令（产品负责人 2026-12-10 决定：做法 (b)，由命令行自己授权；另外的 (a)、(c) 见取舍）。** 关闭前已经登录的会话在有效期内照常可用（核对只读库）。登录本身是业务路由，整个集群关闭时没有会话的管理员用这条命令。
      - **命令** `gpuworks admin-session`，与 `reset-password` 并列。在成员主机上以 root 执行就是授权，没有再一步的批准。参数：`--user USER`（默认 `admin`），`--data DIR`（与 `reset-password` 同样的查找顺序）。
      - **怎么签发。** 副本库同一时刻只属于 server 进程（副本库上的维护命令要求 server 已停止），所以这条命令不像 `reset-password` 那样经 `app.ServingBackend` 自己打开数据库（那要求 server 已停止，且集群成员上拒绝），而是经本机 server 的本地套接字 `<data>/admin-session.sock` 请求签发；业务关闭的成员上 server 进程照常在运行。server 在打开数据库之后就监听它，与管理面一样不随业务代际拆装；套接字按对端的 uid 判断（Linux 的 `SO_PEERCRED`），只接受 uid 0，别的用户连上即拒，不靠文件权限。套接字文件在 `memberdata` 的登记表里登记为本成员的、不复制的数据（ADR 0148 决策 3），server 监听之前先删掉残留的那个。Linux 上套接字路径至多 108 字节，`--data` 很长时 `<data>/admin-session.sock` 放不下；所以两端都经数据目录的一个打开的描述符寻址（`/proc/self/fd/<n>/admin-session.sock`），路径长短与 `--data` 无关，测试用一个超过 108 字节的数据目录。不用抽象命名空间的套接字：任何进程都能先占用那个名字。这条路径的规则：server 在监听的整个生命期里保持数据目录的描述符打开，并防止 `*os.File` 的终结器把它关掉，否则描述符号被重用时，这条路径会指向别的文件；Go 的 `UnixListener` 在 `Close` 时按同一路径删除套接字，所以关闭时先关监听、再关描述符（或者 `SetUnlinkOnClose(false)` 之后用 `unlinkat` 删除）；残留的套接字只在拿到数据目录的锁之后才删。非 Linux 的构建与不带集群运行时的构建没有控制面集群：server 不监听这个套接字，命令以 `ADMIN_SESSION_NOT_A_MEMBER` 结束。server 用 `CreateManagementSession` 为这个账户建会话：它在复制库上的普通事务里写入，受写入守卫约束（本成员自己的准入须有效，`internal/server/store/replicated_writer_guard.go`），不在业务写入屏障下（屏障只在 `withBusinessWriteTx` 一类路径上），所以业务关闭的成员上照常能写；要数据库多数提交。实施时给它加一个带期限的上下文（10 秒），测试在业务关闭的成员上断言写入成功。
      - **会话。** 只属于 `--user` 指定的、已存在的账户（默认租户里的账户，ADR 0094 决策 3），不新建任何应急账户；账户须是平台管理员、未停用、未锁定，经 `AccountRefusal` 检查，与登录时相同（ADR 0100 决策 7）。时效固定 15 分钟（空闲与最长时效都是 15 分钟，是常量，不新增事实），不续期，过了要再执行一次命令。命令把会话凭据与到期时刻打印到标准输出：凭据作为管理会话 cookie，用于注册监听上的 `cluster_management` 路由，业务开放时也可用于控制台。凭据不写日志、不写文件。
      - **审计。** server 按仓库现有的审计做法写一行 `audit=true` 的日志（与插件管理、维护日志的应用同一种）：动作 `local_admin_session`、账户、执行者（命令带来的 `SUDO_USER`，没有时为 `root`）、本成员、会话到期时刻，不含凭据。[ADR 0104](0104-audit-events.md) 的审计表落地之后，同一次签发还在建会话的同一事务里追加一条 `auth.sign_in` 事件（经 `store.Audit`，`credential_ref` 是这个会话的引用；没有网络对端，`client_addr` 为空）；在那之前只有这一行日志。
      - **拒绝都带码，不挂起。**
        - 不是 root：`ADMIN_SESSION_ROOT_REQUIRED`，在连套接字之前。
        - 数据目录不是集群成员的（没有成员身份）：`ADMIN_SESSION_NOT_A_MEMBER`，提示单机用 `reset-password`。
        - 本机 server 没在运行（套接字不存在或连不上）：`ADMIN_SESSION_SERVER_NOT_RUNNING`。
        - 本成员属于上面的关闭原因：被取代回 `CLUSTER_DATA_SUPERSEDED`，时钟偏差超限回 `CLUSTER_CLOCK_SKEW`，不在准入中、准入被吊销或有信任根档否定结论回 `CLUSTER_UNAVAILABLE` 带 `reason`。
        - 账户不存在、不是管理员、已停用或已锁定：`ADMIN_SESSION_USER_REFUSED`，参数 `reason`（`not_found`、`not_admin`、`disabled`、`locked`）。
        - 10 秒内凑不到数据库写入多数：`CLUSTER_UNAVAILABLE`。
        每种拒绝都以非 0 退出。各码的 en/zh 文案、CLI 参考（`docs/reference/cli.md`）里这条命令的说明，都与代码同一改动。
      - **为什么安全。** 能以 root 登录成员主机的人本来就能停、改这个成员，读它的主密钥；这条命令没有给他更多。它不在网络上开新的口令入口；会话时效短，且有审计。

**取舍。**

- **业务关闭期间取得会话的另外两种做法**（不采用）：(a) 在注册监听上提供管理员登录，复用控制台的口令规则与限速，等于在网络上新开一个口令入口；(c) 不提供，只能用关闭之前的会话，整个集群关闭时没有会话的管理员就无法自救。
- **管理面常驻，还是业务关闭时临时装上。** 临时装上要在关闭的那一刻再装一套路由，等于把今天的切换再做一次。常驻之后，管理面的可用性只取决于数据库、信任根与上面列出的关闭原因。
- **为什么管理写入不受业务写入屏障约束。** 屏障防的是没有资格的成员写业务数据。邀请与绑定的写入在 `clusterWriteTransaction` 里，由写入守卫约束（本成员的准入必须有效）；被取代、时钟偏差过大、身份不可信的成员按上面的关闭原因不提供这些路由。

**测试计划。**

- 关闭态的成员上，每个 `cluster_management` 路由的鉴权、成功、参数错误与 404/405，wire JSON 与开放态相同。
- 关闭原因：被取代、时钟偏差过大、不在准入中、有信任根否定结论时，每个管理路由拒绝并带对应的码；资格确认到期、升级保持时照常回答；被取代的成员上 `recover` 不给恢复时已吊销的密钥发证书。
- 业务关闭的成员上签发邀请与绑定成功；准入已被吊销、却还在数据库成员中的成员上，签发被写入守卫拒绝。
- 带标签的用例（真实数据库辅助程序）：三个成员全部业务关闭（例如让资格确认到期），管理员在一个成员主机上以 root 执行 `gpuworks admin-session` 取得会话，用它列出成员、移除一个成员、签发邀请，新成员能领取准入并加入。
- 本地会话命令：不是 root、数据目录不是成员的、server 没在运行、被取代、时钟偏差超限、账户的每个 `reason`、失去多数（10 秒内以 `CLUSTER_UNAVAILABLE` 结束，不挂起），各回各的码；套接字拒绝 uid 不是 0 的对端；成功时会话 15 分钟后失效、不能续期，在业务关闭的成员上也能写入，审计行存在且不含凭据。
- 启动时（事实监听到关闭态监听）与重建材料生命周期时，持续发起的加入请求没有连接层失败；变异：恢复 `replaceClosedEnrollment` 的关、开，用例出现连接被拒绝。
- 加入命令的重试：连接被拒绝、无告警的重置会重试；无客户端证书的首次领证/恢复调用在源成员启动分类前遇到 TLS 1.3 `certificate_required` 时在期限内退避重试，直至源成员保留事实监听证书校验的前提下切到关闭态注册路由后自动成功；带 `bad_certificate`/`certificate_revoked`/`unknown_ca` 告警、已持证的 mTLS 调用遇到告警、服务端证书核对失败立即失败。
- 数据库失去多数时，管理路由回 503 `CLUSTER_UNAVAILABLE`，带有效会话的请求不回 401，也不回 404；全量路由清单里这些路由的类为 `cluster_management`。
