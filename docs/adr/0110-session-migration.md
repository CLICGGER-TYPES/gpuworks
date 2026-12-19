# ADR 0110: 会话迁移——一个 `End(reason)`，按原因决定子资源，换主不依赖先后

日期：2026-12-02 · 状态：已接受，尚未实施；2026-12-03 的补充（决策 2 的 `revoked` 一行与等待一列、决策 3.2 末项、决策 2 停止一条的宽限期、「不采用的方案」）由产品负责人 2026-12-03 接受，其中决策 2 停止一条的宽限期已由 ADR 0109 第 2b 步实施，其余尚未实施（产品负责人 2026-12-02 逐条决定 T1–T5；修订 [ADR 0024](0024-data-lane-no-ctrl-fallback.md)「数据通道是 ctrl 会话的子资源」的落实方式；修订 [ADR 0096](0096-inference-streams-survive-a-session-move.md) 决策 1 的「四种情形」与决策 6 的原因；依赖 [ADR 0109](0109-member-serving-state.md) 的成员状态快照与边沿）；2026-12-03 的第二项补充（决策 9，旧会话结束之后排空的报告按种类处理，GWKS-661）已接受（按产品负责人授权的规则决定，经本地评审 r1 修订），尚未实施；2026-12-04 随实现细化决策 9 中 G7（GWKS-690）与 G9（GWKS-692）的修法与剩余窗口，已实施；2026-12-04 的第三项补充（决策 10，经成员通道中继的会话由 leader 自己判断存活，GWKS-708；修订 [ADR 0106](0106-follower-readiness-follows-the-forward-path.md) 决策 5 的等待与「探测失败不中断进行中的流」、ADR 0096 退役的「不设时限」；第 4 项的范围与第 5 项经本地评审 r1 修订）按产品负责人的规则决定（企业版尚未发布，取正确的行为，不受兼容约束），与实现同一个 PR；2026-12-04 的第四项补充（GWKS-744，决策 2 的 `stopping` 一行与停止一条的「进程停止」，落实 [ADR 0074](0074-node-connection-state-from-sessions.md) 2026-12-04 修订对控制面重启的适用范围）按产品负责人授权的规则决定，与实现同一个 PR，由产品负责人合入时接受；2026-12-05 的第五项补充（决策 11，经成员通道到达的会话因连接结束而结束时 leader 不写节点离线，真正消失的 agent 由过期清扫写下，GWKS-746；第 8 项 leader 进程内的中继改接时以 `leader_changed` 结束本地会话；修订决策 2「写节点离线」一列与 `leader_changed` 的来源、停止一条的末句与决策 3.5，落实 ADR 0074 2026-12-04 修订对成员重启的适用范围）由产品负责人 2026-12-05 接受（方案 A，并要求与实现同一个 PR，滚动升级与成员重启不能让用户重新提交工作），第 8 项按同一要求补充，与实现同一个 PR，由产品负责人合入时接受；2026-12-05 的第六项补充（决策 12，离线写推迟一个由两端判死的时间差与 agent 重连节奏推出的宽限期，期间重新登记就不写，决策 3.5 的待写记录由它落实，GWKS-786；修订决策 2「写节点离线」一列、决策 3.2 的只读依赖、决策 3.5 的等待与代价、决策 7 的状态归属、决策 11.3、11.5 与 11.8、取舍 T4 与实施第 4 步）产品负责人 2026-12-06 接受，已实施（#545）；2026-12-05 的补充（决策 10.6，经成员通道的当前数据通道由 leader 自己判断存活，只判断 leader 到转发成员这一段，判为不通时关闭并经 ctrl 通知 agent 重拨，GWKS-770；修订决策 10 取舍中不单独检查当前通道的一条与决策 5 的「线格式不变」）由产品负责人 2026-12-06 接受，已实施（#583）；2026-12-05 的补充（决策 10.7，控制连接经成员通道、数据通道直连 leader 时由 leader 判断当前数据通道的存活，GWKS-783，S20；时限 10 s 由产品负责人 2026-12-05 决定）提议中，尚未实施；2026-12-07 的补充（决策 11 第 6 项里「数据库进程收到中断后交接」改为 `Database.Close` 在中断之前交接，与实现对齐，GWKS-765）由产品负责人 2026-12-07 接受，已实施；2026-12-07 的补充（决策 10.8，控制连接与数据通道都直连 leader 时由 leader 判断当前数据通道的存活，时限与第 6 项相同、只看 pong 与读到的字节，切断之后开出的请求在 W = 5 s 内得到可重试的 503，GWKS-820；修订决策 10 取舍中「直连的当前通道也不做」一条、决策 10.7 的不适用条件与 ADR 0023 对这一种失败的重试选择）产品负责人 2026-12-07 接受（Q14；代理入口选 a），已实施（#592）；2026-12-08 的补充（决策 10.9，数据通道的重拨在退役快速重试窗口之外被回 `stale_session` 时，agent 结束控制连接并重新登记，GWKS-807；含 GWKS-921：节点失去多数派的成员立即拒绝 agent 连接、agent 等数据通道 hello 的回答至多 10 s；修订 ADR 0096 决策 3 中 `stale_session` 之后回到通常退避的一半）提议中，与实现同一个 PR，已实施（#663）；2026-12-08 决策 10.7 被 10.8 取代（10.8 的适用范围扩到控制连接经成员通道、数据通道直连 leader 的组合，3 s，只看 pong 与读到的字节，GWKS-783，用户 2026-12-08 选 B），与实现同一个 PR，已实施（#663）；2026-12-09 的补充（决策 12.1 不服务成员通道的集群成员与单机 server 相同、不开宽限期，12.6 到期之后没有回答的观察不丢记录、继续等，12.8 的丢弃日志只记看到别的成员领导的一种，GWKS-981）修正决策 12 已实施行为的缺陷，提议中，与实现同一个 PR，已实施（#714）；2026-12-18 的补充（决策 12.5 与 12.6 收紧 GWKS-981 留下的窗口：本成员的数据库节点失去 leader 时按纯内存 `LocalLeadership` 丢掉待写离线记录，`SetNodesOfflineAt` 改为条件写、不覆盖 `last_seen_at` 晚于 `endedAt` 的行且不为跳过的节点发布离线事件，GWKS-1012）与实现同一个 PR

## 背景

控制面集群里业务只在领导数据库的成员上，agent 会话也只在那里（`internal/server/app/member_forward.go:26-35`）。leader 一换，全部 agent 会话都要从一个进程迁到另一个进程。这次迁移从来没有定成一个协议：旧 leader、入口成员上的中继、agent 各按自己的周期反应，会话的每条结束路径各自决定数据通道怎么处理。ADR 0096 用「退役」保住进行中的推理流，但它是在已有的结束路径上逐条打补丁：#311 三条，GWKS-645（#323）补第四条，GWKS-655 是第五条。

结束路径（代码基线 master `435631884`；`hub/` 指 `internal/server/hub/`）：

| # | 路径 | 位置 | 数据通道今天的结局 |
|---|---|---|---|
| 1 | ctrl 读循环自行结束：agent 断开、ctrl yamux keepalive 失败、中继换成员或整体关闭（leader 上看到的都是这一条） | `hub/session.go:301`（`defer markClosed`）→ `hub/hub.go:479` `cleanup` | `watchData` 见 `closed` 后按能力退役（`endLaneOfEndedSession`，`session_closed`，#323） |
| 2 | 写 ctrl 失败：流已关闭，或 30 s 写超时（`hub/session_write.go:10`） | `hub/session_write.go:35-39` → `Session.Close`（`hub/session.go:519`） | **一律关闭**，不看能力（GWKS-655）。与 1 竞争：谁先到谁定结局 |
| 3 | 握手中 `Registered` 写失败（已登记之后） | `hub/session.go:285-287` → 经 2；`hub/hub.go:457-462` 注销 | 关闭（经 2） |
| 4 | 握手失败（登记之前）：坏令牌、协议不符、被替换的中继身份、鉴权存储暂时不可用（`session.go:221-224`）、smoke 握手（`:240-250`，不算失败，同一出口） | `hub/hub.go:457-462` | 没有通道 |
| 5 | 本成员不再是 leader | `app/member_forward.go:420-423` 每 500 ms 一次 → `DropSessions`（`hub/lane_retire.go:287`）→ `closeRetiringData` | 按能力退役（`leader_changed`）；会话已因 1 自行结束时找不到会话 |
| 6 | 同一节点重新登记 | `hub/hub.go:506` `register`，在 `h.mu` 内调 `closeRetiringData` | 按能力退役（`session_replaced`） |
| 7 | `Kick`：重新生成节点令牌（`api/nodes_core.go:440`）、删除节点（`api/node_delete.go:143`）、删除 Slurm 节点（`api/slurm_delete.go:130`）、Kubernetes 与 Slurm 节点离开集群后的清扫（`app/kube_nodes.go:129`，`app/app.go:275`） | `hub/push.go:357-361` → `Session.Close` | 一律关闭。（2026-12-03 更正：初稿写「没有任何调用方」，是只搜了直接调用、漏了作为函数值传出的五处） |
| 8 | 业务代际停止、进程退出 | `StopSessions`（`hub/session_lifetime.go:80`）取消会话工作的 ctx → 网络连接关闭 → 经 1 | 关闭（退役要 `sessionWork.begin`，此时已失败，`hub/lane_retire.go:233-236`）。资格确认一过期（`proof_expired`）整个代际就停止，同一个成员很快重新当选时也是如此（2026-12-03 补充，见决策 2 停止一条） |
| 9 | 入口成员上的中继端结束：换 leader（`hub/agent_relay.go:383-390`）、读写出错、`AgentRelay.Close`（`:97`，本成员关闭成员通道时）、GWKS-633 分支的 `AgentRelay.DropAll`（到 leader 的成员通道判为不通时） | `relayEnd.close`（`hub/agent_relay.go:230`） | 中继不碰数据通道；leader 上表现为 1，成员通道被分区时要等 keepalive（约 10 s + 30 s，`hub/yamux.go:40-41`）或 2 |
| 10 | `server_dial` 会话结束 | ctrl 经 1；登记之后拨号方 ctx 取消 `hub/hub.go:321-324`；数据通道循环看 `s.closed`（`hub/serverdial_lanes.go:93`） | 关闭（不声明能力） |
| 11 | 数据通道在会话结束之后才挂上 | `serveDataLane` 查到会话、回 ack、建 yamux 后才 `attachData`（`hub/lane.go:277,312`）；`server_dial` 同理（`hub/serverdial_lanes.go:172-175`） | `attachData` 起的 `watchData` 立即看到 `closed`，按 1 处理（#323） |
| — | 通道级：数据通道被替换 | `hub/lane.go:161` `endReplacedLane` | 按能力退役（`lane_replaced`） |
| — | 通道级：确认已死 | `hub/lane.go:202` `detachDataIfCurrent` | 关闭 |
| 12 | leader 上经成员通道中继的会话不再回答 ping（2026-12-04 补充，决策 10） | `hub/relay_liveness.go` `watchRelay` | 本补充之前没有这条路径：要等 9 那一行的 keepalive 或 2；之后关闭（`relay_lost`） |

问题不在某一条，而在结构：会话没有一个结束动作，结局取决于哪条路径先到。2 与 1 同时发生时（旧 leader 正在写、中继关了它那一端），先到的是 2 就关闭、是 1 就退役；5 与 9 谁先到决定了 GWKS-645。新加一种子资源或一种结束原因，都要改 N 处。另外，会话结束时 `deregister` 无条件把节点写成离线（`hub/hub.go:559`），在换主时可能盖掉新 leader 刚写的在线（`:525`）。

GWKS-631（入口成员停止）在本 ADR 下的映射：入口停止是 9，leader 上是 1（`session_closed`）；数据通道经同一个入口转发（`proxyTo`），一起断掉，leader 上是 `lane_dead` 或随会话结束；agent 经另一个入口重连，得到新会话。重连时长由入口的重新分发决定（GWKS-632），503 与 409 已由 #271、#305 修掉，零间隔（agent 同时连两个成员，或 leader 跨成员保持会话）属于另一项架构取舍，本 ADR 不改。

## 决策

1. **一个会话只有一个 `End(reason)`。** `hub.Session` 去掉导出的 `Close`，以及 `closeRetiringData`、`endLaneOfEndedSession`；`Hub.Kick` 保留，改为 `End(revoked)`（2026-12-03 更正，见背景第 7 行）。所有结束路径都调 `End`。`End` 幂等，第一个原因生效，后来者什么都不做。
   - **同步部分**，按顺序，只做连接与通道，不做存储读写：
     1. 在 `dataMu` 内记下「已结束」与原因，摘下当前数据通道（`dataLaneRoute` 不再看到它）；
     2. 关闭 `closed`（等在会话上的开流、`server_dial` 的数据通道循环随之醒来）；
     3. 关闭 ctrl 流与 ctrl 的 yamux；
     4. 按决策 2 的表处理摘下的通道（退役是起一个协程，ADR 0096）。
   - **异步部分**留在会话自己的协程里（`serveSession` 的 `cleanup`，`hub/hub.go:467-472`），各会话并行：排空报告队列、从表里移除（只在表里还是自己时）、`fenceReports`、各队列的 `forget`、按表的「写离线」一列写库、`onNodeGone`。所以对 N 个会话调 `End`（决策 3 的边沿）只花 N 次关连接的时间，不串行做 N 个写事务；会话在排空期间仍在表里，上面的开流得到 `errCtrlSessionClosed`，`OpenTunnel` 改等节点的下一个会话（ADR 0024 2026-11-27 补充）。
   - **锁：** `End` 不在 `h.mu` 或任何会话锁内调用；同步部分只取 `dataMu`，不取 `h.mu`。`register` 在 `h.mu` 内把旧会话换下、记下它，`h.mu.Unlock()` 之后才调 `old.End(session_replaced)`；旧会话之后的 `deregister` 发现表里已是新会话，不写任何东西。
   - **晚到的通道：** `attachData` 在 `dataMu` 内看到「已结束」时不挂上，按会话结束的原因对这条新通道执行决策 2 的策略（退役或关闭）。`serveDataLane` 与 `dialServerDialDataLane` 都经 `attachData`，两处都覆盖。`watchData` 只处理「通道自己先关」。

2. **结束原因 → 子资源策略只有一张表，`End` 查表执行，调用方不自己处理通道与在线状态。**

   | 原因 | 来自 | 当前数据通道（声明 `datalane.retire`） | 已在退役中的通道 | 写节点离线 | agent 得知什么 | 等这个节点的会话的开流（2026-12-03 补充） |
   |---|---|---|---|---|---|---|
   | `session_closed` | 1、9、10 的 ctrl 结束 | 退役 | 照常跑完 | 决策 3.5，期限按决策 12（集群里推迟一个重连宽限期，期间重新登记就不写）；经成员通道到达的不写（决策 11） | 退役通道上的 `lane.retire`；直连的 agent 与中继被关闭（`AgentRelay.Close`、`DropAll`）时另看到 ctrl 断开；中继改接时看不到 | 在 5 s 预算内照常等节点的下一个会话（agent 会重连到本成员）；本成员不持有会话时按决策 3.2 末项立即回答 |
   | `ctrl_write_failed` | 2（流已关闭）、3 | 退役 | 照常跑完 | 决策 3.5，期限按决策 12（集群里推迟一个重连宽限期，期间重新登记就不写）；经成员通道到达的不写（决策 11） | 同上 | 同上 |
   | `ctrl_write_timeout` | 2（30 s 写超时，即流自己的写截止，按 `errors.Is(err, yamux.ErrTimeout)` 判断。会话级的 keepalive 超时与连接写超时（`yamux.ErrKeepAliveTimeout`、`ErrConnectionWriteTimeout`，`Timeout()` 同样为真）说明连接已断，按 `ctrl_write_failed` 处理，与读循环的 `session_closed` 同为退役，结局不依赖先后。2026-12-03 更正：初稿写「按 `net.Error` 的 `Timeout()` 判断」，会把这两种也判成写超时） | **关闭** | 照常跑完 | 决策 3.5，期限按决策 12（结束时刻） | 连接关闭，agent 照常重连 | 同上 |
   | `leader_changed` | 决策 3.1 的边沿与兜底；leader 进程内的中继改接时连接结束给出的 `session_closed`、`ctrl_write_failed`、`handshake_failed`（决策 11.8） | 退役 | 照常跑完 | 否 | `lane.retire`；中继改接 | **立即回可重试的 503**：下一个会话在别的成员上，本成员等不到 |
   | `stopping`（2026-12-04 补充，GWKS-744） | 8 中的进程停止（单机 server 与成员的升级、重启）：`Hub.MarkStopping` 之后连接结束给出的 `session_closed`、`ctrl_write_failed`、`handshake_failed` 改记为它 | 退役 | 照常跑完 | 否 | 连接随进程停止关闭，agent 照常重连到下一个进程 | 等待随请求结束，而不是等到下一个会话（它不会来到这个进程）：单机在 HTTP 优雅关停之后才结束会话，仍在等待的开流随优雅关停结束断开（ADR 0059 2026-11-13 修订第 4 项）；成员撤下代际时取消它接纳的请求，等待随之结束 |
   | `session_replaced` | 6 | 退役 | 照常跑完 | 否（表里已是新会话） | 旧通道上的 `lane.retire`；新会话照常 | 转到新会话（ADR 0024 的按节点等待） |
   | `handshake_failed` | 4，含决策 3.2 的拒绝登记 | 关闭 | 不会有 | 否（从未登记） | 握手里已写的 `reject`（如有）；拒绝登记不写 | 不涉及（会话从未登记） |
   | `revoked`（2026-12-03 补充） | 7 | 关闭 | **关闭** | 决策 3.5，期限按决策 12（结束时刻） | 连接关闭；旧令牌或已删除的节点在重连时被拒 | 照常等满预算后 503，与今天相同（令牌重新生成后旧 agent 以旧令牌重连被拒 `bad_token`，除非它被重新接入；节点已删除时同样等不到） |
   | `relay_lost`（2026-12-04 补充） | 12：leader 在经中继的会话自己的 ctrl yamux 上发的 ping 在上限内没有回答（决策 10.1） | **关闭** | 照常跑完 | 不写（决策 11；它只出现在经成员通道到达的会话上） | 什么都收不到（路径已断）；入口成员按 ADR 0106 的判定结束它中转的会话（决策 10.3），agent 经入口重连 | 在 5 s 预算内照常等节点的下一个会话（agent 经别的成员重连回本成员） |
   | 通道级 `lane_replaced` | 数据通道被替换 | 退役 | 照常跑完 | — | 旧通道上的 `lane.retire` | — |
   | 通道级 `lane_dead` | 确认已死 | 关闭 | — | — | 无（通道已断） | — |

   - 没有声明能力的会话（旧 agent、`--data-lane=false`、`server_dial`）每一行都是关闭，与今天相同。
   - 「照常跑完」指通道还在回答 ping：退役中的通道不再回答时，在决策 10.4 的上限内关闭（2026-12-04 补充）。
   - 退役的含义、`tunnel` 白名单、不设时限、agent 侧至多 4 条，全部沿用 ADR 0096。server 侧每个节点的上限是：agent 仍保留的退役通道（至多 4 条），加上半开、等 keepalive 结束的（约 40 s），加上被永不结束的 `tunnel` 流占着的（ADR 0096「不设时限」，不变）。一次换主在旧 leader 上每个声明能力的节点至多多一条，与 0096 的 `leader_changed` 相同。
   - 停止（8）不再有自己的原因，也不在 `StopSessions` 里逐个调 `End`：取消 ctx 后连接关闭，会话经 1 以 `session_closed` 结束，`retireLane` 的 `begin` 失败而关闭当前通道，退役中的通道由 `drainRetiredLane` 的 ctx 关闭（`hub/lane_retire.go:269-273`）。结局就是「全部关闭」，与今天相同；只有日志里的原因不精确，不值得一个串行循环。
     - **进程停止不写离线（2026-12-04 补充，GWKS-744）。** 停止有两种：进程停止（单机 server 或成员的升级、重启），与成员继续运行、只停业务代际（资格确认被拒、成员不在列表等）。前者按 [ADR 0074](0074-node-connection-state-from-sessions.md) 2026-12-04 修订的适用范围（含重启），会话结束不写节点离线：App 在关闭任何连接之前调 `Hub.MarkStopping`（单机在 `stopRun` 的第一步；成员在 Run 的 ctx 结束时先标记当前业务代际的 hub，成员里的其他部分（资格确认的 worker、代际的排空、Run 自己的等待）在标记之后才看到停止，此后才激活的代际在 `StartSessions` 之后也标记），此后连接结束给出的 `session_closed`、`ctrl_write_failed`、`handshake_failed` 记为 `stopping`，按上表不写离线。`revoked`、`leader_changed`、`session_replaced`、`relay_lost` 与连接仍在时的 `ctrl_write_timeout` 保留各自的原因。`stopRun` 随即关闭全部连接并 `StopSessions`，退役的通道很快随之关闭：进程停止不为 `tunnel` 流另留排空时间。后者不标记，结局照旧（`session_closed`，写离线）。确认真正消失的 agent 仍由过期清扫写离线，不变。本条只管停止的进程自己持有的会话：经一个停止的非 leader 成员中继到 leader 的会话，在 leader 上以 `session_closed` 结束；今天按决策 3.5 写离线，直到 agent 经别的成员重连回来，因为 leader 分不清停止的入口成员与消失的 agent。决策 11（2026-12-05 补充，GWKS-746）让它不写离线，真正消失的 agent 由过期清扫写下。
     - **资格确认过期而没有否定结论时不停止（2026-12-03 补充，2026-12-03 已接受，由 ADR 0109 第 2b 步实施）。** 停止的条件按 ADR 0109 决策 9 区分拒绝与过期：资格确认过期、最近一次确认没有否定结论时，代际进入一个证明窗口 W 的宽限期（随档位变化：`standard` 15 s，`slow-storage` 29 s，见 ADR 0109 决策 10），不调 `StopSessions`，会话一个都不结束、不调 `End`，数据通道与退役中的通道照常；宽限期内新的业务请求与 agent 接入由入口以 `proof_expired` 拒绝，经闸门的写入被拒绝，控制器停下；agent 的上报不经闸门，照常落库（与今天撤下排空时相同，见 0109 决策 9）。宽限期内续期成功，什么都不结束；得到否定结论、出现别的关闭原因或宽限期用完时，与今天一样停止，本条照旧。换主不受宽限期影响：会话照常由领导处理器以 `leader_changed` 结束（决策 3.1）。不变式是 0109 决策 9 的：没有有效资格确认就不接纳新的业务请求、不提交经业务写入闸门的写入。失败场景（soak 第 4 轮）：一次存储卡顿后同一个成员约 2.6 s 后重新当选，资格确认在卡顿中过期、1.1 s 后已恢复，但停止与重新装配用了约 11 s，其间全部会话被结束、agent 重连，安静期内出现一次 12.8 s 的业务中断；按本条，会话不动，中断约 1.1 s。
   - **GWKS-655 在这张表下的结果：** 旧 leader 写 ctrl 时中继关了它那一端，2 以 `ctrl_write_failed` 先到，或 1 以 `session_closed` 先到，或 3.1 以 `leader_changed` 先到，结局都是退役，`tunnel` 流跑完。GWKS-645 同理，包括通道晚于结束才挂上的 11。
   - 退役日志的 `reason` 取自这张表：原有的四个值不变（文档与 soak 判定已按它们检索），新增 `ctrl_write_failed`，让 soak 能单独数这一类（GWKS-655 的要求）；`ctrl_write_timeout` 不退役，记在 `agent disconnected` 这一行新增的 `reason` 上。

3. **换主的迁移顺序：各方独立，结果不依赖先后。**
   1. **旧 leader 在自己的状态边沿上结束会话，另有电平兜底。**
      - 快路径：会话的结束不单独订阅。app 的**领导处理器**是 `memberstate.Owner.Watch` 上唯一同时管控制器与会话结束的订阅方（ADR 0109 决策 2）。每一次回调按同一条规则、依次：
        1. `memberstate.CrossedLoss(prev, cur)`（`prev` 按领导者行事，而 `cur` 不再如此或 `RoleEpoch` 前进了；`RoleEpoch` 在 `DatabaseRole` 每次由真变假时加一，所以合并掉的「新鲜 → 过期 → 新鲜」也算一次失去，控制器会重启）时取消正在运行的控制器，等它退出最多 5 s（随档位放大），然后在同一个有上限的 context 里照今天一样 `NoteSchedulingLeadership(false)`（0109 决策 2）；
        2. `memberstate.LostSessions(prev, cur)`（仍按 `LeaderEpoch`）时调 `Hub.EndSessions(leader_changed)`；
        3. `memberstate.GainedLeadership(prev, cur)`（按 `RoleEpoch`）时等上一任期的控制器退出（不设上限；第 1 步已经取消了它，所以这一步会结束）、开始调度领导、启动控制器、重置 `server_dial` 退避（决策 3.6）。
        4. 处理完把 `cur` 记为「已处理到的快照」（一次原子写），供兜底读。处理器的 `Watch` 按业务代际订阅，并且要等上一代的控制器退出之后才订阅：第一次回调 `prev` 为空，「已处理到的快照」随这一代的 hub 一起重置（为空）。

        合并的「失去又重新当选」（`prev` 是自己@e、`cur` 是自己@e+2）因此先取消上一任期的控制器、再结束会话、再开始新的领导，不会挂住。`LostSessions` 可能晚于失去角色才成立（少数派的旧 leader 在持有期 `HoldWindow` 之后才放开会话，0109 决策 2 与其 T3），那时第 2 步在那一次回调里结束会话。`EndSessions` 在 `h.mu.RLock` 内取一份会话列表，放锁后逐个调 `End`（只关连接，决策 1）。hub 不知道 0109。
      - 第一次回调 `prev` 为空，`LostSessions` 等于「此刻不持有会话」，晚订阅（新代际的 hub 在已不领导时才建好）也会结束遗留的会话；`LostSessions(prev, cur)` 是 `(!Holds(cur) && (prev == nil || Holds(prev) || prev.LeaderEpoch != cur.LeaderEpoch)) || (Holds(prev) && Holds(cur) && prev.LeaderEpoch != cur.LeaderEpoch)`（`Holds` 即 `HoldsSessions`，0109 决策 2），`LeaderEpoch` 在 `Leader` 于两个非零 id 之间变化、`LeaderHeld` 由真变假时都加一；所以中间的快照被合并时，丢失又夺回（自己 → 别人 → 自己）与别人 → 自己 → 别人都触发，这时结束的会话由中继以同一会话 id 重新登记回来，等同 `leader_changed` 加一次重登记。
      - 先停控制器再结束会话是尽力而为，不是栅栏：旧控制器的非调度写入（普通连接池上的约 40 个 `Set*`）照样能提交，卡过上限的控制器也照样能写，与今天相同（0109 决策 2）。经中继的会话不受这段等待影响（中继自己改接，旧 leader 上是 `session_closed`，结局相同）；`server_dial` 会话最晚在这个上限之后结束。
      - 兜底：`hub/session_end.go` 里一个 500 ms 的循环，在 `!holdsSessions()`、还有未结束的会话、并且下面两条之一成立时，调 `EndSessions(leader_changed)`（0109 决策 2）：
        - `handledThrough() != nil && handledThrough().SessionsVersion == Load().SessionsVersion`：处理器已按顺序处理过当前这一版与会话有关的状态，兜底只补它漏掉的竞态；`handledThrough()` 为空算没处理过。`SessionsVersion` 只在 `Leader`、`LeaderFresh`、`LeaderHeld`、`LeaderEpoch`、`RoleEpoch`、`DatabaseRole` 变化时前进（0109 决策 1）：按快照指针比几乎永远不等（内容不变的重新发布每秒约两次），按全部内容的版本比也不行（资格确认续期约每 4 s、余量采样每 10 s 都让它前进，「卡住」那一条永远等不到）。用「已处理到哪一版」而不用「正在处理」的标志，是因为所有者替换快照之后、处理器标记自己开始处理之前有一个窗口，只看标志的兜底会在那里抢在控制器停下之前结束会话。
        - `now - Load().SessionsSince > 5 s × 档位`（`SessionsSince` 是这一版第一次发布的单调时间，0109 决策 1）：处理器卡住时兜底照样动作，会话不会被永远留住。hub 不自己记时间。

      这是 0109 的棘轮唯一放行的电平式兜底（0109 决策 2）。「未结束的会话」是 hub 的一个原子计数：`register` 在 `h.mu` 内、与插入表同时加一，并在插入之前置会话的原子标志 `registered`；`End` 第一次生效时只在 `registered` 为真时减一（登记之前就失败的握手不减）；生命周期表每一行断言它回到 0。往上漂只多一次空的 `EndSessions`，往下漂会悄悄关掉兜底，所以要断言。所以已结束、还在排空的会话不会让它每 500 ms 复制一次会话表；代价是三次原子读。循环由 `StartSessions` 经 `sessionWork.begin` 启动、计在会话工作里，ctx 取消时退出；`holdsSessions` 为空（单机）时不启动。它只防边沿被漏掉（订阅时机、实现缺陷），是 `server_dial` 会话不会卡在旧 leader 上的保证：那种会话没有中继，agent 也不让第二条控制连接顶替当前那条（`agent/conn/serverdial_lanes.go:93-94`）。
   2. **不持有会话的成员不登记会话。** `Hub` 构造时拿到三个只读函数（决策 7）：`holdsSessions func() bool`，app 传 `memberstate.HoldsSessions(owner.Load())`（一次原子读）；`handledThrough func() *memberstate.Snapshot`，app 传领导处理器「已处理到的快照」（一次原子读），只给兜底用；`observationsStarted`，给决策 3.5 的离线写用（2026-12-05 补充：按决策 12.6 在记录到期之后使用，另加「最近一次成功观察的序号与 leader」）。单机 server 都不传，`holdsSessions` 恒为真。三处检查，最后一处是栅栏：
      - **升级之前**：`Hub.ServeWS`（直连的 agent，以及别的成员经成员通道转来的中继连接）对 ctrl 连接先查，不持有就回 HTTP 503，不做 WebSocket 升级与握手。中继的 `attach` 因此失败，按 `relayAttachRetry` 250 ms 重试，首次接入与已接上的一样（`hub/agent_relay.go:304-309`），不把 agent 的连接拆掉。进程内管道由 `memberAgentRelay.attach` 按同一份快照的 `RelayTarget` 选择（`app/member_agent_relay.go:55-62`），不持有时不会选它。数据通道同样先查，不持有就回 503，不进 3 秒 hello 等待（`hub/lane.go:289`）；agent 按 ADR 0096 决策 3 的快速重试处理 503。
      - **握手里、写库之前**：`recordHandshakeFacts`（`hub/session.go:277`）之前再查一次，不持有就按握手失败结束，不写握手事实。
      - **`register` 内**：在 `h.mu` 内、插入表之前查。ADR 0109 先原子替换快照、再关闭旧快照的各个通道，`EndSessions` 的列表也在 `h.mu` 内取，所以每一次登记要么被拒，要么出现在边沿之后那次 `EndSessions` 的列表里。被拒的登记经握手失败结束，不回 `reject`（`reject` 会让 agent 进入 5 分钟退避）；中继已接上过的 250 ms 后重试，首次接入的经 `relayRefused`（`hub/agent_relay.go:337-338`）结束连接、agent 按通常的退避重连（1 s，再被拒时 2 s、4 s）。前两处检查让这种情形只剩检查与登记之间的几毫秒。
      - **不持有会话的成员不让开流等会话（2026-12-03 补充，2026-12-03 已接受）。** ADR 0024 的按节点等待（`hub/session_wait.go:190,263-290`，5 s 预算）在本成员不持有会话时没有意义：节点的下一个会话会登记到别的成员。规则：进入等待时 `!holdsSessions()`，立即以 `ErrDataLaneUnavailable` 回答（代理映射为带 `Retry-After` 的可重试 503，`message` 为 `agent session moved to another member`）；已经在等的，`EndSessions` 每次运行都唤醒 `h.waits` 里所有节点的等待者（不只是这次结束的会话所在的节点），醒来后再查一次，不持有就同样立即回答。只唤醒这次结束的节点不够：中继先改接时，旧 leader 上的会话在 `holdsSessions()` 仍为真时以 `session_closed` 结束（0109 决策 1 末段的立即让位也不改变 `HoldsSessions`），开流随即等「这个节点的下一个会话」；之后的 `EndSessions` 只遍历表里还在的会话，这些节点不会被单独通知。等待者先登记等待、再查 `holdsSessions`，查与登记之间的边沿不会漏掉。唤醒全部等待者每次边沿一次，数量就是此刻在等的开流数。本成员仍持有会话时（agent 断开后会重连到这里）照旧等满预算。这是决策 2 表最后一列的规则，只读 `holdsSessions`，不新增状态。失败场景（soak 第 4 轮）：leader 让位后它在约 3 s 里接纳的 23 个推理请求，在本成员上等一个已经被中继移到新 leader 的会话，8–10 s 后才得到 503；按本条（加上 0109 决策 1 末段的立即让位），它们立即得到可重试的 503。把这类从未开出的请求转给新 leader（不回 503）不采用，见「不采用的方案」。
      - `HoldsSessions(s)` 是 `s.Leader == 0 || (s.Leader == s.Self && s.LeaderHeld)`（0109 决策 2），`Snapshot.Leader` 只随**成功**的观察改变。一次成功的观察说 leader 是别人时为假，与今天关闭会话的条件相同（`member_forward.go:420`）；新增的一种是少数派的旧 leader：观察一直失败、超过持有期（10 s × 档位，0109 的 T3，产品负责人 2026-12-02 确认）后也为假，会话随之以 `leader_changed` 结束、登记被拒。它不是 0109 的业务就绪：观察过了新鲜期（`LeaderFresh` 为假）时 0109 以 `no_known_leader` 拒绝新的 agent 控制连接，`HoldsSessions` 在持有期内仍为真，已有的会话保留——持有期内留着旧的、不收新的，与本决策一致。
   3. **中继独立改接。** 入口成员的中继读同一个所有者的 `memberstate.RelayTarget(Load())`（`LeaderFresh` 时为 `Leader`，否则为 0、等待，与今天的 `observedLeader` 相同），在 `LeaderChanged()` 上等变化（只在 `SessionsVersion` 前进时关闭，资格确认续期与余量采样不会唤醒 1000 条中继），取代 250 ms 的复查（ADR 0109 决策 2）；只有一个非零、且不同于当前这一端的 `RelayTarget` 才算换了成员，才关旧端、接新端（`hub/agent_relay.go:364-398`）。它先于还是晚于 3.1 都可以：先关旧端，旧 leader 上是 `session_closed`；晚关，是 `leader_changed`；结局相同。中继与 hub 读同一个所有者，所以中继不会按新快照接到旧 leader 的进程内管道上、而旧 leader 的 hub 按旧快照放行（`app/member_agent_relay.go:55-62`）。
   4. **数据通道随会话结束，在任何成员上都一样。** 数据通道只在 leader 的 hub 上终结，非 leader 成员只是逐字节转发这条 WebSocket（`member_forward.go:proxyTo`）。旧 leader 的 `End` 退役它并在上面发 `lane.retire`，或者它晚于结束才挂上、由 `attachData` 按同一策略处理（决策 1）；agent 经入口重拨，按 ADR 0096 决策 3 与 ADR 0024 的 3 秒 hello 等待接到新 leader 上中继重放出来的会话。
   5. **只有持有会话的成员写节点离线；离线写与重新登记互斥。** 表中「写节点离线」为「决策 3.5」的几行，在会话自己的协程里、`fenceReports` 之后执行。这里有两个竞争：
      - **跨成员**：中继先于旧 leader 观察到换主，旧 leader 上的会话以 `session_closed` 结束，此刻 `holdsSessions()` 仍为真；它的离线写可能落在新 leader 的 `register` 写在线（`hub/hub.go:525`）之后。
      - **同一 leader**：agent 断开后 0–250 ms 内重连回同一个 leader（网络抖动；持有其中继的入口成员停止，GWKS-631，这时每个经中继的节点同时发生），新会话的在线写先落，旧会话的离线写后落。今天离线写紧跟出表，通常先于重连；但 `fenceReports` 在慢存储上要等在途的报告写完，同样可能晚到。

      2026-12-05 补充（决策 12，产品负责人 2026-12-06 接受，已实施）：本项的待写记录与它和重新登记的互斥由决策 12 落实，记录是决策 12.3 的 `offlineGrace`（自带锁，不在 `h.mu` 下），期限按决策 12.1；「结束之后开始的观察」移到期限之后（决策 12.6）；下面的「代价」与「剩下的窗口」按决策 12 读。

      决定（产品负责人 2026-12-02，T4 方案 1）：按节点的待写离线记录让离线写与重新登记互斥，写之前再等一次「结束之后开始的观察」。`holdsSessions()` 为假时不写；单机 server 的结果与今天相同；不写离线时 `onNodeGone` 与各队列的 `forget` 照做（只动本进程内存）。

      - hub 在 `h.mu` 下持有 `pendingOffline map[string]*pendingOffline`（按节点 UUID），一条记录是 `{owner *Session, writing bool, cancel, done chan struct{}}`。会话出表时（只在表里还是自己时）在同一次 `h.mu` 内放入自己的记录。会话出表的两处都走这个协议：`serveSession` 的 `cleanup`，以及握手里已经登记、`Registered` 写失败的那条出错路径（`hub/hub.go:457-462`），后者不再直接写离线。
      - `register` 在 `h.mu` 内取出这个节点的记录：还没开始写的，删掉并关闭它的 `cancel`（取消，等待中的所有者立即醒来，不用等满上限）；已经在写的，记下它的 `done`，放锁后、写在线之前等它（一次写事务）。同一节点的两个握手（重复的 agent）可以等同一个 `done`。
      - 结束的会话在集群里先等观察：在 `Superseded()` 上循环，直到某份快照来自会话结束之后才**开始**的那次观察，或等满随档位放大的 3 s，`cancel` 关闭或会话工作的 ctx 取消时不等。「之后开始」按观察序号比，不按时钟比：会话结束时记下 `n = Owner.ObservationsStarted()`（app 以只读函数传入，一次原子读，存进 `sessionEnd.observedBefore`），等到一份 `ObservationSeq > n` 的快照（R13；失败的尝试也占号，所以「之后开始」的成功观察一定带更大的号；`ObservationSeq` 单调，比当前快照旧的结果被所有者丢弃，定时器发布的快照沿用上一个号，都不会误满足 `> n`）。不比时钟：那要求结束时刻与 `ObservedAt` 出自同一个单调时钟，一经 `.UTC()`/`.In()` 就失去单调读数，测试注入的 `h.now` 又与所有者的时钟无关。单机 server 不等。
      - 然后在 `h.mu` 内认领：记录还是自己的、且 `holdsSessions()` 为真，才置 `writing`、放锁写离线；写完（或决定不写）在 `h.mu` 内删掉自己的记录、关闭 `done`。`done` 只由所有者关闭、只关一次；记录已被取消的所有者什么都不做，`done` 不关也无妨，没有人会等一条没被认领的记录。
      - 两个竞争都消掉：同一 leader 上的重连取消或等待离线写，在线写总在后面；跨成员的情形由「结束之后开始的观察」告诉旧 leader 它已不持有会话。只用一次「下一份快照」不够：旧 leader 在换主之前发出、很慢才返回的那次观察（超时 2 s，慢档位更长）会在会话结束之后发布「仍是自己」。
      - 记录只在内存里，不新增持久化事实；寿命从出表到写完或下一次登记，至多等待上限加一次写；`StopSessions` 等会话工作结束，所以停止之后不剩记录。节点在等待中被删除时，离线写更新 0 行，无害。
      - 剩下的窗口：观察在等待上限内一直失败（旧 leader 不知道换主），仍会写，由新 leader 上的首次状态上报纠正，与今天相同。
      - 代价：集群里 agent 真的掉线时，离线标记最多晚约 3 s（慢档位按倍数）写入（2026-12-05 补充：直连会话按决策 12 晚一个宽限期加一次观察）；调度的失联宽限（`StaleAfter` 90 s、控制器的 watching 规则）远长于它。
      - **经成员通道到达的会话与 leader 进程内中继的改接（2026-12-05 补充，决策 11）。** 经成员通道到达的会话以 `session_closed`、`ctrl_write_failed` 或 `relay_lost` 结束时不写离线，不放待写记录、不等观察，它们的 agent 真的掉线时离线由过期清扫写下（决策 11.4），不是约 3 s；leader 进程内中继改接造成的结束是 `leader_changed`（决策 11.8），也不写。跨成员的竞争因此在滚动升级与换主的正常路径上不再出现；本条剩下要管的是 agent 自己断开后很快重连回同一个 leader（同一 leader 竞争）、直连的会话，以及旧 leader 的观察一直失败、仍以为自己领导的情形。

   6. **`server_dial` 跟随持有者重拨。** `RunServerDialReconnect` 是不分 leader 的业务后台循环（`app/business_workers.go:39`），followers 也在拨，失败一直累积到 5 分钟一档（`hub/hub.go:381-383`），换主后新 leader 可能要等 5 分钟才拨它的 `server_dial` 节点；决策 3.2 之后 followers 的成功拨号也会变成失败。改为：
      - 每一轮读一次 `owner.Load().DatabaseRole`（`Leader == Self && LeaderFresh`，0109 决策 2），为假就跳过这一轮，不拨、不计失败；少数派的旧 leader 因此不再拨。单机 server 不传，照常拨。
      - 领导处理器在第 3 步（`GainedLeadership`，按 `DatabaseRole`，0109 决策 2）启动新控制器之后，调一次新的 `Hub.ResetServerDialBackoffAll()`，下一轮立即拨全部节点（每个节点的拨号本来就各自限并发与超时）。
      - 到达的上限：新 leader 在选举后约 2–6 s 就开始拨，但少数派的旧 leader 要到持有期满才放开这些节点，agent 又不接受第二条控制连接，所以一个 `server_dial` 节点换到新 leader 要等旧 leader 的持有期满，再等新 leader 的下一次重拨：标准档与慢存储档约为持有期加 10 s（约 20 s），@200ms 档要 2–3 个退避步，约 40–90 s（0109 决策 2 的 `server_dial` 一行；持有期 10 s × 档位）。

   不变式（L2 与 soak 断言，见验证）：每个成员上打开的数据通道数等于表中会话挂着的加上退役中的（决策 8 的计数）；一次换主之后，每个声明能力的 agent 在有限时间内在新 leader 上恰有一条当前数据通道；以 `leader_changed` 结束、或结束时本成员已不持有会话的会话，不把节点写成离线。

4. **数据通道不改走中继。**

   分析留下的问题是让中继也改接数据通道，由同一个执行者同时搬两条通道。好处是真的：agent 在换主时不用重拨数据通道，`stale_session`、`no_known_leader` 与 ADR 0096 决策 3 的 3 秒快速重试都用不上；新 leader 上的会话不再有一段 `none` 态，数据面的流不会在这几秒里挤上 ctrl（ADR 0024 要防的正是这个，0096 把它当作接受的代价）。

   不采纳，理由：
   - **入口成员的开销按字节算。** 今天非 leader 成员把数据通道当一条升级后的连接逐字节拷贝，每条通道两个协程，不解析 yamux。改走中继，入口成员要终结 agent 的数据 yamux、在到 leader 的另一条 yamux 上逐流拼接：每个推理请求多三个协程（`relaySplice`）、一次开流，两侧各一份最大 16 MiB 的自适应接收窗口。每个推理请求、每个模型与镜像传输的字节都多过两层 yamux，正是规模规约里「逐请求触发的路径」，而控制面集群「不增加容量」（`control-plane-cluster.md`），这份开销没有收益来抵。
   - **退役要在中继里再实现一遍。** 中继要在换主时保留旧 leader 那一端直到上面没有 `tunnel` 流、新流走新端，还要吃掉旧 leader 发来的 `lane.retire`。hub 上的退役仍要为直连与 `server_dial` 保留，于是有两份退役实现。
   - **要动成员通道的协议。** 中继要把 `DataHello` 带到 leader，滚动升级期间成员版本不同，要在成员通道上协商能力；本 ADR 不需要任何协议改动。
   - **它修的不是这批缺陷。** 645、655 与 0096 那一类都是「结局取决于先后」，决策 1–3 不搬数据通道就消掉了它们。
   - 0096 已以明确的理由拒绝把会话预先标为双通道（「取舍」最后一条），本 ADR 不重开。

   剩下的 `none` 窗口：agent 收到退役通知后快速重试约 3 s（`agent/conn/datalane_retire.go:37-39`），之后回到数据通道的通常退避（至多 30 s）；慢档位上观察新鲜期放大到 6–12 s，窗口可能这么长。这期间新开的数据面流（`logtail`、模型、镜像、遥测，不只 `tunnel`）走 ctrl（`hub/lane.go:77-82`），只有已经等在 `OpenTunnel` 里的等通道。为让重新考虑的条件可以量，新会话第一次挂上数据通道时，`data lane attached` 一行记 `since_registered_ms` 与此前在 ctrl 上开过的数据面流数（`ctrlDataPlaneStreams`）。重新考虑的条件：L2 或三成员 soak 里这个窗口的 p99 超过 5 s（ADR 0024 的等待预算），或窗口内 ctrl 上的数据面流造成心跳或 RPC 超时。

   2026-12-04 补记（GWKS-711）：快速重试窗口之后，带 `Retry-After` 或拒绝代码（`X-Gpuworks-Refusal`）的 503/429 不再进通常退避，agent 按 `Retry-After` 等待（只带代码时 2 s，至少 1 s、至多 10 s，另加至多一半的随机量）并重置退避；`member_revoked`、`cluster_identity_conflict`、`target_not_current` 例外，仍走通常退避。所以成员观察滞后时，窗口里的重试间隔约 2–3 s，而不是涨到 30 s。拒绝代码头因此不只是诊断：agent 依赖它是否存在，以及代码是否是这三个之一（`control-plane-cluster.md` 的“控制面恢复后 agent 多快重连”）。

5. **线格式不变。**（2026-12-05 补充、2026-12-06 接受的决策 10.6 新增 `data.lane_lost` 消息与 `data.ack` 的可选字段 `lane_id`，见该项。）agent 协议不改：`lane.retire`、`datalane.retire`、`DataHello`、`stale_session` 原样使用；成员通道不改：拒绝登记用 HTTP 503 或关闭连接表达，中继已有的重试处理它。混合版本与 ADR 0096 决策 7 相同；新 server 只是在更多路径上退役，对不认识能力的 agent 仍然关闭。新版之前的 leader 保留它电平式的 `DropSessions`，单独也能工作。soak 判定要认识新原因 `ctrl_write_failed`。

6. **本 ADR 对 ADR 0109 的要求。** 逐条对照 ADR 0109（未注明的都在其决策 2）：

   | # | 要求 | 0109 |
   |---|---|---|
   | R1 | `HoldsSessions(s) = s.Leader == 0 \|\| (s.Leader == s.Self && s.LeaderHeld)`；`Leader` 只随成功观察改变，第一次成功观察之前为 0 | 决策 1 的字段表、决策 2：有 |
   | R2 | 先原子替换快照，再关闭旧快照的通道 | 有 |
   | R3 | `Watch` 第一次回调 `prev` 为空（订阅时按电平），之后按发布顺序；允许合并；`LostSessions` 对合并安全（`LeaderEpoch` 在 `Leader` 换人与 `LeaderHeld` 由真变假时加一），覆盖别人 → 自己 → 别人；`CrossedLoss`、`GainedLeadership` 按 `RoleEpoch`（`DatabaseRole` 每次由真变假加一） | 有，带性质测试 |
   | R4 | 同一订阅方的回调串行、不重叠，在它自己的协程里运行；慢回调不挡所有者，也不挡别的订阅方 | 有，带测试 |
   | R5 | 每次成功观察都发布新快照；`Superseded()` 每次发布都关闭（决策 3.5 等它），`Changed()` 只在 `ObservedAt`、`ObservationSeq` 以外的字段变化时关闭（`Watch` 等它），`LeaderChanged()` 只在 `SessionsVersion` 前进时关闭（中继等它）；`LeaderFresh`、`LeaderHeld` 的到期由所有者的定时器发布 | 有 |
   | R6 | 中继、转发、hub、控制器读同一个所有者；中继读 `RelayTarget`，等 `LeaderChanged()` | 有 |
   | R7 | 所有者在成员进程启动时建好，早于第一个业务代际与它的 hub；`holdsSessions` 在 hub 构造时给定 | 有 |
   | R8 | 一个领导处理器，按业务代际订阅、等上一代的控制器退出后才订阅，每次回调同一条规则：`CrossedLoss` → 取消控制器、`NoteSchedulingLeadership(false)`（至多等 5 s × 档位）；`LostSessions` → `EndSessions`；`GainedLeadership` → 等旧控制器退出（不设上限）→ 启动 → 重置 `server_dial` 退避；处理完记下「已处理到的快照」；顺序是尽力而为 | 有 |
   | R9 | 决策 3.1 的兜底是「`hub/` 里不再有观察服务状态的定时器」棘轮唯一放行的一处（`hub/session_end.go`），放行条件是 `handledThrough()` 非空且 `SessionsVersion` 与 `Load()` 相同，或 `now - Load().SessionsSince > 5 s × 档位` | 有 |
   | R10 | `GainedLeadership` 与 `server_dial` 按 `DatabaseRole` | 有 |
   | R11 | （撤回：原为「`ObservedAt` 是观察开始的单调时间」，决策 3.5 改按 R13 的序号比，不再比时钟） | — |
   | R12 | 快照带 `SessionsVersion`（只在 `Leader`、`LeaderFresh`、`LeaderHeld`、`LeaderEpoch`、`RoleEpoch`、`DatabaseRole` 变化时前进）与 `SessionsSince`（这一版第一次发布的单调时间）；处理器处理完每次回调后原子地记下「已处理到的快照」，以只读函数（`handledThrough`）给 hub | 决策 1 的字段表、决策 2：有 |
   | R13 | 快照的 `ObservationSeq`（尝试开始时取号，失败的尝试也占号，单调：比当前快照旧的结果被丢弃，定时器发布的快照沿用上一个号）与 `Owner.ObservationsStarted()`；决策 3.5 据此判断「结束之后开始的观察」 | 决策 1 的字段表、决策 2 的接口：有 |

   0109 改动这些条目时须同时修订本 ADR。

7. **状态的所有者（ADR 0066 的写法用在 server 上）。**
   - **会话的结束状态归 `hub.Session`。** `closed`、`closeOnce` 与新的结束原因同一时刻失效，收成一条记录 `sessionEnd{once, reason, observedBefore, done}`（`observedBefore` 是决策 3.5 在结束时记下的 `ObservationsStarted()`），另加原子标志 `registered`（兜底计数用）；结束原因 `revoked` 在同一张表里，额外关闭这个节点所有退役中的通道：不论是哪个会话退役的，也不论表里此刻有没有这个节点的会话（删除节点时常常没有）。会话自己的 `lanes` 只记它自己退役的通道，到不了先前会话留下的，所以由 `Hub` 按节点记录退役中的通道（见下一条）；`Kick` 先 `End(revoked)`，再关闭这个节点的全部退役通道（2026-12-03 更正：初稿写「遍历 `lanes`」，范围比本条要求的窄）。与 `Kick` 并发开始的退役不在这次关闭里：另一种结束先拿到第一原因（ctrl 断开、`DropSessions`）、并发的 `register`、晚到通道的退役、`retireLane` 在 `begin` 与登记之间的一小段。为这个窗口划界的是退役通道不接新流（server 不再在上面开流，agent 开的流在接受时就被重置），所以漏掉的通道上只有撤销那一刻已经开着的 `tunnel` 跑到结束，暴露面与 `Kick` 前一刻开出的请求相同；关掉它要按节点记撤销标记，是新增状态，不做。这比今天的 `Kick` 更强（今天只关当前通道）：凭证被收回或节点被删除后，这个节点的任何通道都不该再承载流量，退役中通道上的推理流也一样；「已结束」与原因要在 `dataMu` 内可读（决策 1 的晚到通道），所以记录由 `dataMu` 保护，`done` 通道照旧供不取锁的一方等待。当前通道与各通道记录（`data`、`lanes`）已在 `Session` 上。退役中的通道仍由它们自己的等待协程持有、计在会话工作里（ADR 0096），计数见决策 8。
   - **表的成员关系归 `Hub`**：注销照旧在会话自己的协程里；`Hub` 加三个只读依赖 `holdsSessions`、`handledThrough` 与 `observationsStarted`，构造时给定、不再改（ADR 0066 决策 5、8）；加一个原子计数「未结束的会话」（决策 3.1 的兜底）；加按节点的 `pendingOffline`（决策 3.5），与 `sessions` 同在 `h.mu` 下、同一个键，由写离线的会话、`register` 与 `StopSessions` 清理（2026-12-05 补充：改为决策 12.3 的具名类型 `offlineGrace`，自带锁，锁序 `h.mu` 在前，由到期扫描、`register` 与 `StopSessions` 清理）；加按节点的退役通道索引 `retiring`（只在内存，用自己的锁，不在 `h.mu` 下）：`retireLane` 把退役计入会话工作之后登记，退役返回时（自行结束、被 `revoked` 关闭或 `StopSessions`）注销，节点的最后一条退役通道离开时连同键一起删掉；`revoked` 在锁外关闭其中这个节点的全部通道（2026-12-03 补充，随决策 7 上一条的更正）。`hub` 今天没有字段分类测试，本 ADR 的实现加上 `TestEveryHubFieldIsClassified`。`server_dial` 的「本成员是 leader」由 app 以同一种只读函数传给重拨循环。
   - **服务状态归 ADR 0109 的所有者**；订阅与接线在 app。`memberForward` 去掉 `sessions`、`drop` 两个依赖。
   - **agent 侧不变**：退役中的通道集合 `conn.RetiringLanes` 仍归 agent 进程（ADR 0096）。
   - 不给 `Controller`、`NodeRuntime` 加字段，不碰 controller，`controller_struct_*` 预算不受影响。`hub.Session` 没有字段分类测试（不像 `Engine`、`Controller`），本 ADR 不新增，只保证字段数不增。新代码放 `hub/session_end.go`：`session.go`（594 行）、`hub.go`（576 行）只删不加。新代码取时间用 `h.now`（`bare_time_now_ctrl_hub` 预算）。

8. **可观察。**
   - 每个 hub 维护两个计数（原子量，不进库）：`dataLanesOpen`（数据通道的 yamux 在 `serveDataLane`、`dialServerDialDataLane` 建好时加一，`CloseChan` 触发时减一）与 `dataLanesRetiring`（`drainRetiredLane` 开始时加一、返回时减一；与决策 7 的按节点退役索引是同一个生命周期，可以直接由它求和）；挂着的数由表算出。`Hub.DataLaneCounts() (open, attached, retiring int)` 读它们，读时遍历一次表，只在被问时发生。
   - 成员观察已经答 `agent_connections`（`app/cluster_upgrade_route.go:67-71`），在它旁边加 `data_lanes{open, attached, retiring}`，L2 与 soak 逐成员轮询，断言安静时 `open == attached + retiring`（建立与关闭的瞬间允许差一）。DTO 按 API 契约规约补字面 JSON 与 round-trip 测试。
   - 日志：`agent disconnected` 加 `reason`；退役日志的原因见决策 2；`data lane attached` 的首次挂上字段见决策 4。

9. **旧会话结束之后排空的报告按种类处理（2026-12-03 补充，GWKS-661；已接受：按产品负责人授权的规则决定，经本地评审 r1 修订）。** 以 `leader_changed`、`session_closed` 或 `relay_lost`（决策 10）结束的会话仍在排空报告队列（决策 1 的异步部分），`applyCurrent`（`hub/session_reports.go:36-46`）只看会话是否还在本进程的表里，而排空发生在出表之前，所以旧 leader 写下的实例、节点、模型文件或镜像报告可能落在新 leader 已写的更新报告之后。一律丢弃被评审否决（B8，见「不采用的方案」）。规则：
   - **事件类从不因会话结束而丢弃：** 评测状态（含点位结果、warmup、警告）、曲线样本，实例终态，模型文件与镜像操作带 `transfer_id` 的结果。它们只受库里已有守卫的约束（下表），会话结束之后不再看表的检查（见决策点）。明细块例外：它仍在表的检查之下，见下表与 [ADR 0118](0118-benchmark-detail-publishes-only-whole-streams.md)。
   - **状态类按已有事实排序，较新才写：** 只用已经持久化或已经在线上携带的事实，逐种类查过。除了各自的字段，有一个通用的做法：同一会话的报告在 agent 那里是全序，并按接收顺序写入（`hub/session_report_queue.go:126-149`），所以本会话上一份报告写下之后，行就停在它写的值上；会话结束之后，行若已不是这个值，就有别人（新会话写下 agent 更晚的事实，或服务端写下它拥有的状态）写过，这份报告更旧，不写。比较的是行里已有的列，「上一份写了什么」只记在内存里。
   - **只对「最新者胜、并且代码能证明会重发」的种类丢弃陈旧报告。** 「重发」指被丢掉的那一份所含的事实一定会由 agent 在之后发给新会话的报告带到，内容不比它旧。
   - **不新增任何持久化字段。** 既不能按已有事实排序、也证明不了会重发的部分照写，列为剩余缺口并写明后果（本条末尾）。依据是根目录开发规约「修改和新增数据结构必须谨慎：只有在确实必要，并且无法从任何现有数据直接推断、间接推导或计算得到时，才允许新增数据结构」，以及写操作收敛进 `store` 显式方法（下面的谓词都加在已有的 store 方法里，不用 ORM 钩子）；评测一侧依据[评测信息与报告规范](../dev/benchmark-reporting-standard.md)「信息分类与保留要求」（执行结果与完整性、吞吐与负载过程要可追溯，优先复用已有事实）、「请求与会话的数量对账」与「各类信息共有的属性」（来源与完整性要标明，缺失不能装作完整）。唯一新增的是一张内存表「本会话对每个对象上一份报告写了什么」（见决策点）：它无法从库里推出（库里的值可能已被别人改写，这正是要检测的），放在有序队列上、随会话释放，不持久化，`hub.Session` 的字段数不变（决策 7）。

   逐种类（代码基线 master `1a83f55e4`；`hub/`、`store/`、`app/`、`proxy/` 在 `internal/server/` 下，`agent/` 指 `internal/agent/`）。「上一份」指本会话里同一对象的上一份报告：

   | 种类 | 事件 / 状态 | 排序依据（文件:行）或重发证明 | 会话结束之后的行为 |
   |---|---|---|---|
   | 评测状态 `status.benchmark`：状态转换、终态、点位结果、warmup、警告 | 事件 | 已有守卫：终态不被改写（`store/benchmark.go:193-212`），状态转换按条件更新（`:252-259`），点位按 `(run_id, seq)` 写入（`:114-126`），警告取并集（`:226-242`）。不重发：agent 只在发送本身失败时排队（`agent/app/control.go:151-165`），只在新连接的 `Bind` 里重放（`:22-40`），经中继的迁移没有 `Bind`；`SetDesiredFull` 不重发已发过的点（`agent/app/bench.go:35-51`） | 照写，不看表的检查。新增：运行已是 `done`/`failed` 时，迟到的点位按 `(run_id, seq)` 只插入、或填进只有曲线的占位行（`state = running`），不覆盖已有结果，并在同一事务里按库里的终态文档（`run.Progress`，即终态的 `mustJSON(st)`，`:223`）重算结论（`store/benchmark_verdict.go:30-60`），提交后以 `status` 为原因发布变化，让读结论的一方重新读取。写法取自 `canceled` 已有的 `preserveCanceledBenchmarkPoint`（`store/benchmark_canceled_point.go:14-51`：`ON CONFLICT DO NOTHING`、只填 `state = running` 的占位行、保留 `curve`），有三处不同：接受 agent 发的任一点位终态 `done`/`failed`/`canceled`（`internal/benchrun/benchrun.go:290-298`；那个函数只收 `canceled`，`:16`）；父行谓词是 `state IN ('done','failed')`（那个函数是 `state = 'canceled'`，`:25`）；同一事务里重算结论（那个函数不算，只发 `point`，`:48`）。运行状态、`ended_at` 不动 |
   | 评测进度文档（`benchmark_runs.progress`，`running → running`，`store/benchmark.go:223,252`） | 状态，最新者胜 | 重发：每一份评测状态都整体替换这一列；运行在 `running` 时 agent 之后一定还会发状态（进度至多每秒一次，`internal/benchrun/benchrun.go:333`，每个点位的结果与终态），发给新会话 | 结束之后 `running → running` 不再替换这一列；同一份报告里的点位、样本、警告照上一行写入。warmup 没有自己的列，只在这份文档里（`store/entities_benchmark.go:30`），所以报告带 warmup 时，用已有的 `retainBenchmarkWarmup` 把它合并进库里那一份，以读到的 `progress` 为条件更新（与运行已取消时合并 warmup 的写法相同，`store/benchmark.go:194-201`）。即使这次合并没写成，warmup 阶段之后的状态与终态都会再带上全部 warmup 记录（`internal/benchrun/warmup.go:23-24`），最终能补回 |
   | 评测曲线样本（`Sample`，`AppendBenchmarkCurveSample`） | 事件 | 无排序字段：样本时间是写入它的成员的接收时间（`hub/session_reports.go:162`），`ProcessSample` 不带时间（`pkg/bench/metrics/metrics.go:84-93`）；终态之后照样可追加（`store/benchmark_curve.go:65-72`） | 照写，不看表的检查；缺口 G2 |
   | 评测明细块（`DetailChunk`、`DetailFinal`） | 事件 | `DetailSeq` 在线上；块写进接收成员本地的暂存文件，第 s 块只在暂存长度正好是 s × 64 KiB 时写入（ADR 0118 决策 1） | 仍在表的检查之下：会话仍在表里时照写进暂存；已不在表里（同一成员上被替换）时不写。缺块由暂存长度推出，不另记标记；只发布完整的流或带截断标记的前缀，并加运行警告 `BENCHMARK_DETAIL_PARTS_MISSING`（ADR 0118 决策 1、3；缺口 G3、G8） |
   | 实例终态（`proto.InstanceFinishedStates`） | 事件 | 已有守卫：完成态、`removing`、`draining` 不被改写，谓词在 UPDATE 里（`store/deploy.go:753-778`） | 照写，不看表的检查 |
   | 实例的其余报告（带 `state`）：转换、进度、`running`、端口、睡眠、测量、资产确认、换卡 | 状态 | 上一份写下的 `state`、`phase`、`progress`、`bytes_done`，以及上一份写过时的 `sleep_level`（全量路径 `store/deploy.go:656-692`，批量路径 `store/instance_progress.go:52-61`，都是已有的列） | 结束之后：两条路径的 UPDATE 都加上「这些列仍等于上一份」（全量路径加在 `store/deploy.go:778`，与 `state NOT IN blockedStates` 并列；批量路径加在 `:61`），不成立就不写，包括时间线事件。批量路径照旧把谓词不成立的报告退到全量路径（`hub/session_report_queue.go:170-172`）：新阶段的第一份也是仅含进度的报告，走批量路径（`:175-181`），在 `:61` 的谓词上一定不成立，靠退到全量路径写成一次转换；全量路径带着同一个比较交换，在批量路径上比较交换不成立的那一份到全量路径上同样不写，所以退过去不会多写任何东西。没有上一份或 ABA 时照写，缺口 G1；陈旧终态的后果另见 G9 |
   | 实例运行时观察（`status.instance` 不带 `state`，只带 `runtime_observation`；agent 只有这一种不带 `state` 的实例报告，`agent/engine/runtime_observation.go:52`） | 状态 | 上一份写下的 `runtime_observation.container.observed_at_unix_ms`（线上携带，随观察 JSON 持久化，`proto/instance.go:443`，`store/deploy.go:709-721`）。比相等，不比先后：它取自 agent 的墙上时钟（`agent/engine/runtime_observation.go:88,126`），回拨时先后不可靠 | 结束之后：库里那份观察的这个值等于上一份（都没有也算相等）才写，UPDATE 以读到的 `runtime_observation` 为条件；没有上一份时照写，缺口 G4 |
   | 模型文件带 `transfer_id` 的终态（下载、同节点复制、点对点同步的 `present`、`failed`、`absent`、`insufficient_disk`） | 事件 | 已有：`transfer_id` 每次准备换一个（下载与复制 `store/model_files.go:390,405`，点对点在 `BeginModelSync` 带入，`:345-352`），守卫在 `:255-260`；就绪的行不被非就绪报告改写（`:277-281`），条件更新（`:328`） | 照写，不看表的检查；会话已不在表里时不记内存里的复制与重试观察（`h.copies.Record`、`h.retries.Record`，`hub/model_file_status.go:9-16`：它们对终态只做删除，会删掉替代会话的观察） |
   | 模型文件非终态帧（`pending`、`downloading`、`syncing` 等） | 状态 | 已有：`transfer_id` 跨传输排序（同上）；同一次传输内用上一份写下的 `state` 列 | 结束之后：行的 `state` 等于上一份才写（`UpdateModelFileStatus` 已按读到的 `state` 条件更新，`:328`，再要求读到的值等于上一份）；没有上一份时照写，缺口 G5 |
   | 登记模型的复查（`acquisition = registered`，`present`/`absent`，不带 `transfer_id`，`agent/app/modelfiles.go:180-191`） | 状态，最新者胜 | 重发：每次期望状态回放都对每个任务调 `reconcileModelFile`（`agent/app/control.go:224-226`），登记模型的行都生成任务（`store/model_file_task.go:54-89`），复查报告是终态、进度闸门立即送出（`agent/app/progress_gate.go:97`）；存储未就绪时在存储恢复后补报。边角：目录存在但结构无效时复查不发任何报告（只有 `err == nil` 与 `IsNotExist` 两个分支），被丢掉的那一份不会被重发，但它说的事实此时已经不成立，丢掉不会让库里变得更错 | 结束之后丢弃 |
   | 镜像操作带 `transfer_id` 的结果与进度帧（`present`、`failed`、`pulling`、`syncing`） | 结果为事件，进度为状态 | 已有：`transfer_id`、`last_transfer_id`、已结束的传输不被重新打开、条件更新（`store/images.go:731-742,799`）；同一传输内较旧的字节数由下一帧（至多每秒一次）覆盖 | 结果照写，不看表的检查；进度帧照写 |
   | 不带 `transfer_id` 的镜像报告：排队提示（`agent/app/images.go:130-139`）、删除后的 `absent`（`agent/app/image_remove.go:39-41`）、不带传输号的加载结果 | 状态 | 上一份写下的 `ImageNode.state`。另外：排队提示改由 agent 带上这次操作已有的 `transfer_id`（`ImageNodeStatus.TransferID`，线上已有；三处调用方都有它，`agent/app/image_pull.go:35`，`image_load_url.go:96`，`image_load_path.go:76`），由上一行的守卫排序 | 结束之后：行的 `state` 等于上一份才写（`ApplyImageNodeStatus` 已按读到的 `state` 条件更新，`store/images.go:799`）；没有上一份时照写，缺口 G6 |
   | 节点状态 `status.node`（含镜像清单） | 状态，最新者胜（按节点只留最新一份，`hub/statusqueue.go:14-21`） | 无排序字段：库里的时间是写入时刻（`store/node_status.go:33,56-57`）。重发：agent 在同一条连接上每 60 s 上报（`agent/conn/conn.go:379-390`），中继改接不换这条连接；新连接立即上报一次（`agent/conn/connection_lifecycle.go:204`） | 结束之后丢弃 |
   | 存储状态 `status.storage` | 状态，最新者胜（节点的全量列表，`proto/storage.go:104-108`） | 无排序字段。重发：每个新会话（直连重连、中继改接、`server_dial`）都由 `pushInitialState` 回放期望状态（`hub/hub.go:486`；中继见 `hub/agent_relay.go:23-31`），`Storages` 恒不为空（`store/deploy.go:1065`），agent 收到后强制上报一次（`agent/app/storages.go:121-162,167-183,218-233`），内容在回放之后采集 | 结束之后丢弃 |
   | 心跳 | 不经 `applyCurrent`（`hub/statusqueue.go:191-198`） | — | 不变 |

   **服务端对实例 `state`/`phase` 的写入（核对比较交换不会挡住它们期待的覆盖）。** 新建时 `pending`（`store/notify_reconcile.go:45`）；`SetInstanceState` 只用于 `removing`（`controller/controller.go:403,431,442`，`controller/units.go:374`，`api/deployments_units.go:100`）；`SetInstanceFailed` 写 `failed` 并清掉非睡眠的 `phase`（`store/instance_runtime_failure.go:115-175`）；`transitionInstances` 写 `draining` 或 `removing`（`store/instance_transitions.go:33-52`，调用方在 `controller/units.go:120`、`controller/rolling.go:64`、`controller/node_drain.go:59`、`api/nodes_scheduling.go:238`、`api/instances_lifecycle.go:75`、`store/deployment_replicas.go:39`、`store/instance_transitions.go:142,179`）；Kubernetes 节点离开时写 `removing`（`store/kube_cluster_instance_ops.go:90-91`）。`removing`、`draining`、`failed` 今天就挡住非终态的 agent 报告（`store/deploy.go:753-778`）；`pending` 之后的第一份报告没有上一份，照写。所以没有哪一种服务端写入要靠一份已结束会话的报告来覆盖；新会话的报告不受比较交换约束，照常覆盖。睡眠意图只写睡眠相关的列（`store/deployment_sleep.go:221-260`），不写 `state`/`phase`。

   **决策点。**
   - **结束在连接关闭时记下。** 握手成功（已 `register`）之后，在 `serveSession`（`hub/hub.go:478`）里起一个计入会话工作的等待者，`<-ysess.CloseChan()` 后调 `End(session_closed)`；不在会话建立时（`hub/hub.go:443`）起：那时还没有握手，握手中断开会让等待者抢在握手出错路径之前结束会话，`End` 第一次生效时 `registered` 为假、「未结束的会话」不减，随后 `register` 又把一个已结束的会话插进表里、计数加一再也减不回来，原因也从 `handshake_failed` 变成 `session_closed`。`CloseChan()` 关闭后一直保持关闭，晚启动不会漏掉关闭；同一个协程先 `register` 后启动等待者，`registered` 对它一定可见。第一个原因生效，已经因别的原因结束的不受影响，`End` 自己关 `ysess` 时这个调用什么都不做。中继关掉它那一端（`relayEnd.close`，`hub/agent_relay.go:230-236`）、agent 断开、keepalive 失败，都立即关闭旧 leader 上 ctrl 的 yamux 会话。不以读循环退出为准：读循环在有序队列满时阻塞在 `push`（`hub/session_report_queue.go:69-72`，深度 1024，`hub/session_reports.go:28`），在慢存储上可能很久不退出，期间结束记录一直没有，本条的保护全部失效。读循环退出时那次 `End(session_closed)`（决策 1）保留，作为幂等的兜底。这修订决策 1 中路径 1 的结束时刻；副作用：中继关掉它那一端时，连接关闭与 ctrl 写失败几乎同时发生，等待者通常先把原因定为 `session_closed`，两者在决策 2 的表里结局相同（都退役）；所以 soak 里 `ctrl_write_failed` 的计数（GWKS-655 要求单独数）此后只覆盖「写失败先于连接关闭被发现」的那一类，多数换主结束计为 `session_closed`，判定按此调整，不把 `ctrl_write_failed` 变少当作回归。`leader_changed` 今天就在关闭 ctrl 之前标记结束（`DropSessions` → `closeRetiringData` → `Close` → `markClosed`，`hub/lane_retire.go:158-172,287-297`，`hub/session.go:519-539`），决策 3.1 的 `EndSessions` 顺序相同。
   - **`applyCurrent` 按种类判断。** 签名改为带种类，写入函数多一个参数，带上「已结束」与上一份。在 `reportMu` 内：`nodeID` 为零时不写（不变）；`ended` 为「结束记录已关闭（非阻塞地读决策 7 的 `sessionEnd.done`）或会话已不在表里」；`ended` 为假时照今天的路径写。`ended` 为真时：事件类照写，不看表的检查（store 的守卫负责排序：节点归属与终态守卫、`blockedStates`、`transfer_id`）；状态类只在会话仍在表里时按上表处理（丢弃、比较交换或不替换），已不在表里时与今天一样不写，因为替代它的会话说的一定比它新。节点状态与存储状态经全 hub 的合并队列写，排队的那一份带着它的会话（`queuedNodeStatus.session`、`queuedStorageStatus.session`），读的是那个会话的结束记录。
   - **「上一份写了什么」的内存表。** 放在会话的有序队列（`reportQueue`）上，由工作者独占，不加锁：工作者每处理一份带比较交换的报告（实例、模型文件、镜像），先取出这个对象的上一份交给 store，再记下这一份写的值，被拒的也照记（下一份因此同样被拒，方向安全）。不在入队时记：进度报告在队列里会被原地替换（`hub/session_report_queue.go:62-67`），被替换掉的那一份从未写过；`q.last` 只为进度合并维护，全量路径的任务会把它删掉（`:84`），不能拿来用，合并语义不改。每个实例有两项，各自成链、互不覆盖：一项给带 `state` 的报告（`state`、`phase`、`progress`、`bytes_done`、`sleep_level`），一项给只带观察的报告（`observed_at_unix_ms`）；全量路径只在 `st.State != ""` 时写状态列（`store/deploy.go:656-692`），只带观察的报告不写它们，反之亦然，一份报告只更新自己那一项，否则观察报告会覆盖状态链的上一份，下一份状态报告的比较交换就会误判。表的大小是这个节点的实例数的两倍加模型文件与镜像数，随队列释放。
   - **结束之后的写入至多越过一次写事务。** `End` 不取 `reportMu`（决策 1），已经通过检查、正在写的那一次照常写完：有序队列一次只跑一个任务（`hub/session_report_queue.go:126-149`；一次实例进度批量至多 256 份，`:12`），每个合并队列一个工作者（`hub/statusqueue.go:96-128`），所以每个节点每个队列至多一次写事务越过结束时刻。节点状态的这一份至多 60 s 后被下一次周期上报覆盖；存储状态的这一份若晚于回放后的强制上报落库，要到下一次变化或下一次连接才纠正。
   - **`End` 之后入队。** 今天 `pushReport` 在会话已关闭时放弃入队（`hub/session_reports.go:64-73`，`hub/session_report_queue.go:59-89` 的 `abandon`），读循环手里刚解码的那一条（可能是评测状态）就此丢掉。改为：事件类在结束之后照常入队，队列满时等工作者腾出位置；只有状态类按 `abandon` 放弃。队列要到读循环退出之后才由 `drainReports` 关闭，所以不会等一个已关闭的队列；多等的至多是一次写事务。
   - **同一成员上被替换（`session_replaced`）。** `register` 先把旧会话移出表（`hub/hub.go:495-527`），只等在途的那一次写（`:516-521`）。按上面的规则，旧会话剩下的事件类照写，状态类与今天一样不写。事件类的 hub 内存副作用只有：已结束会话自己的 `rememberAssetDigests`（`hub/push.go:243`），发给已关闭会话、无害失败的 `PushUpdate`（`hub/session_reports.go:191-193`），`onMetrics` 以接收时间写下的 `gpuworks_bench_*` 时序点（`:183-189`，无害），以及上面已排除的复制观察与明细块。资格确认宽限期内会话不结束（决策 2 停止一条），本条不涉及。
   - 接收时记在内存的事实不受影响：卡检查与隔离标志在读循环里记下（`hub/statusqueue.go:236-245`），被丢弃的节点状态照样计入。

   **剩余缺口**（不新增字段做不到，照写或不变；每条写明后果）：
   - **G1 实例：没有上一份，或 ABA。** 比较交换管不到两种情形。一是本会话里这个实例的第一份报告：会话刚建立不久又结束（连续两次换主），或新部署的实例第一份报告还在排空里。二是 ABA：新会话恰好写回了与上一份相同的列值，例如上一份是 `running`（睡眠级别 0），陈旧的这一份是睡眠后的 `running`（级别 1），而新会话在唤醒之后又写了 `running`（级别 0），陈旧的睡眠报告随之落库。后果与原来的 G1 相同但窗口小得多：行回到旧状态并多一条时间线事件（事件只追加，`store/deploy.go:900`）；回到非 `running` 时网关不再路由到这个副本（`proxy/route_select.go:178`），被标为睡眠时按睡眠处理，直到 agent 下一次报告它（下一次转换、存活检查、睡眠或唤醒，或下一次全量同步）。
   - **G2 曲线样本时间。** 样本时间 `T` 是写入成员的接收时间，不是 agent 的测量时间；跨成员的一次迁移里，旧成员排空的那些样本按旧成员的时钟追加，可能排在新成员的样本之后，曲线上出现时间倒序的点。后续要求（目前没有实现，`store/benchmark_curve.go:19-21` 只记了 Unix 毫秒）：报告按规范「来源」把 `T` 标为服务端接收时间。
   - **G3 明细块分在两个成员的磁盘上（GWKS-691）。** 一个点位的明细跨一次迁移时，前面的块在旧成员、后面的块在新成员。与陈旧排序无关，早于本 ADR；由 [ADR 0118](0118-benchmark-detail-publishes-only-whole-streams.md) 决策 3、5 处理：没有 0 号块的成员不发布，旧成员在会话以 `leader_changed` 结束后发布它的前缀并标为截断，运行带 `BENCHMARK_DETAIL_PARTS_MISSING`。
   - **G4 运行时观察：没有上一份。** 本会话里这个实例的第一份观察照写，可能盖掉新 leader 已写的观察，直到下一次观察刷新（接管时，`agent/engine/reconcile.go:366`，或 server 发起的刷新）。
   - **G5 模型文件非终态帧：没有上一份。** 一次传输在本会话里的第一帧（例如开始时的 `pending`/`downloading`）晚于新会话为同一传输写下的终态落库时，`transfer_id` 与条件更新都放行，行重新显示为进行中且不再有字节，直到这一行被重新准备（新的 `transfer_id`）或 agent 再报告这个键。
   - **G6 不带 `transfer_id` 的镜像报告：没有上一份，或旧 agent。** 本会话里这个镜像的第一份报告照写；没有升级的 agent 发的排队提示仍不带传输号。一份陈旧报告晚于新 leader 写下的结果落库时，行回到 `pulling`/`syncing` 或 `absent`；清单上报不覆盖传输中的状态（`store/node_image_presence.go:79-84`），回到传输中的要到这个节点上这个镜像的下一次操作，回到 `absent` 的由下一次清单（至多 60 s）纠正。
   - **G7 结束时刻还在路上的 ctrl 行（早于本 ADR，另立单号 GWKS-690）。** `End` 关闭 ctrl 的 yamux 时，每条流被 `forceClose` 成 `halfReset`（go-yamux v5.1.0 `session.go:335`，`stream.go:104-105,371-383`），接收缓冲里已到达、还没读的数据（ctrl 窗口 256 KiB）直接丢掉，还在中继或 TCP 里的也一样；这是 yamux 关闭的语义，不管是 `End` 自己关闭还是对端断开。界限：已经读进读循环 `json.Decoder` 缓冲区的行，在流被重置之后仍会被解码、交给 `handle`（`hub/session.go:303-311`），其中的事件类照样入队；丢的只是还没离开 yamux 缓冲的部分。agent 的发送已经成功，不会重新排队。两种后果、两种修法：
     - 丢的是终态，或者排空写终态晚于新 leader 构造回放（回放带上 `pending`、`running` 的评测，`store/deploy.go:1123-1126`）：agent 会把这次评测当作新的期望，从头再跑一遍（执行结束时已从 `executions` 删除，`agent/app/bench.go:68-92`），对目标端点重复施压。这一半不需要线上新消息：`benchEngine` 在内存里记下已结束运行的 id 与终态（有上限），期望回放里再出现这个 id 时不重跑，而是重发终态；store 的终态守卫照常处理重复的终态。改在 agent 侧。
       - 落实（2026-12-04，GWKS-690，已实施）：键是运行 id（`BenchmarkSpec.ID`，即 `benchmark_runs.id`）加上这次运行的整份期望（`BenchmarkSpec`），都是线上已有的。`benchEngine` 在运行自己报告 `done` 或 `failed` 时记下期望与那一份终态（`agent/app/bench_ended.go`）；`canceled` 不记：它是 server 撤回期望的结果，再列出就是新的指令。记录在执行出表之前写下，`ensure` 先查记录再查执行，所以结束之后再列出的运行一定不会被第二次启动。回放里同一 id、期望完全相同时不执行，把记下的终态再发一次（发在当前连接上）；id 相同而期望不同（id 被复用，例如换了库的 server）时丢掉记录、照常执行。记录在三处删除：server 应用终态之后从期望里撤下这次运行（`RemovedBenchmarks`，`hub/session_reports.go:193`），全量回放不再列出它，取消 RPC；另有上限 64 条，满了丢最旧的。只在内存里，不持久化：agent 重启时执行本来就随进程结束，评测状态自己的重发队列（`benchPending`，`agent/app/control.go`）也只在内存里，重启之后按今天的行为从头再跑；G7 说的是 agent 还在、会话结束的情形。server 不改：重复的终态由 store 的终态守卫忽略（`store/benchmark.go` 的 `terminalBenchmarkState`），所以终态只生效一次。
     - 丢的是点位或样本：只有端到端确认（agent 保留评测状态，直到 server 确认已写）能补上，是线上的新消息，要单独的 ADR。
   - **G8 同一成员上被替换的会话剩下的明细块与不带传输号的报告。** 明细块不写（仍在表的检查之下）；之后的块与暂存长度对不上，这个点位的明细由暂存长度判为不完整（[ADR 0118](0118-benchmark-detail-publishes-only-whole-streams.md) 决策 1、3）；不带 `transfer_id` 的镜像报告与今天一样被拒（G6 那一类，回到传输中的行等下一次操作）。其余事件类按上面的规则照写。
   - **G9 陈旧的实例终态盖掉已被重新拉起的实例（跨成员的排空早于本 ADR；按产品负责人授权的规则列为缺口；GWKS-692）。** 旧会话的 `failed`/`stopped` 还在排空里，新会话已登记，`pushInitialState` 从库里构造回放；这时库里实例还不是终态，仍在期望里（只有 `failed`、`stopped`、`pending_removal` 不进回放，`store/deploy.go:1093-1099`），agent 的 `SetDesiredFull` → `ensure` → `startOrAdoptEpoch` 重新创建容器（`agent/engine/reconcile.go:149-201`），新会话随后写下 `pending`/`starting`/`running`。之后旧会话排空的终态落库：终态是事件，照写，`blockedStates` 不阻止终态覆盖 `running`（`store/deploy.go:766-778`）。后果：行读作 `failed`/`stopped` 而容器在跑；控制器按失败补副本，账本已释放这些卡，新副本可能排到同一张卡上，直到下一次全量同步把这个实例从期望里去掉、agent 拆掉容器。实例行的 `container_id` 区分不了两次尝试：agent 多数报告里放的是固定的容器名，不是容器 id（`agent/engine/engine.go:398-409`）。触发条件：旧会话的排空慢于新会话的登记、回放与 agent 重新拉起。跨成员的 `leader_changed`/`session_closed` 排空今天就有这个先后；决策 9 让事件类不看表的检查（B5 的选项 a），把它扩大到同一成员上被替换的会话（今天那种会话的终态被表的检查拒绝）。
     - 修法（单独的单号 GWKS-692，不在决策 9 里做）：时间线事件与失败原因照写；只在库里运行时观察的容器 id（`runtime_observation.container.container_id`，每个容器不可变，已随观察 JSON 持久化）与这份终态所结束的那次尝试一致、或没有观察时，才改行的状态。只用已有事实。
     - 落实（2026-12-04，GWKS-692，已实施）。终态要说出它结束的是哪个容器，行要说出它现在是哪个容器，两边都只用已有的字段：
       - agent：`failed` 与 `stopped` 报告的 `container_id`（线上已有的字段）填这次进程的容器的不可变 id，取值就是这个容器的运行时观察发给 server 的那个（`agent/engine/process_facts.go` 的 `containerID`，随进程记录，容器确认消失时一起清掉；在回收容器之前读出）。观察没有发出去（连接不在）、运行时不支持检查、或这次尝试还没有容器（拉镜像、端口、卡、注入等失败）时为空。填的地方：启动后失败（`failAfterContainer`）、运行中退出（`retireStopped`）、睡眠状态不明（原来填容器名）、拆除后的 `stopped`。
       - server（`store/instance_terminal_attempt.go`，在 `updateInstanceStatus` 里）：一份 `failed`/`stopped` 报告带着不可变的容器 id（12 到 64 位十六进制，`proto.IsContainerID`；docker、nerdctl 与 containerd 的 id 都是），而行仍占着副本（`proto.InstanceFillsReplica`：不是 `stopped`、`failed`、`draining`、`removing`、`pending-removal`）时，只有它说的容器是行的 `container_id`、或是行的运行时观察里的容器 id、或行没有观察到容器时，才改行；否则它结束的是更早的一次尝试：只写一条时间线事件 `INSTANCE_EARLIER_ATTEMPT_ENDED`（类型 `state`，参数 `state`、`detail`、`failure` 与它说的 `container_id`），行的状态、失败原因、`failed_at`、卡的占用都不动。这条事件有自己的码，不用 `INSTANCE_STATUS_UPDATED`：调度时间线（`store/residency_timeline.go` 的 `residencyStateCodes`）与用量报告（`store/usage_report.go` 的 `usageLifecycleCodes`）把那个码里的 `state` 当作实例自己的状态，用它会让仍在运行的实例在时间线上从这一刻起不再占卡、在用量报告里多算一次到达 `failed`；新码不在这两张表里。比较写在 UPDATE 的谓词里（`container_id` 与 `runtime_observation` 仍等于读到的值），读与写之间被别的报告改了时重新读、重新判断，至多三次；三次都碰上行又换了容器时，只写上面那条事件并记一条 `Warn` 日志，不静默丢弃（行在这期间一直在换成别的容器，没有一个是这份报告结束的）。
       - 不只用 `container_id` 列：被接管的容器与睡眠报告在这一列写的是确定的容器名（`agent/engine/reconcile.go:16`），同一次尝试的报告在容器名与 `Run` 返回的句柄之间来回，区分不了两次尝试；运行时观察是每个容器都持久化了的唯一不可变身份。`container_id` 列仍算作匹配，是给被接管的容器：它的 `running` 报告写的是容器名，观察写的是 id，新 agent 的终态带 id，与观察比较。报告只带容器名时（升级前的 agent：睡眠状态不明的失败填的是确定的容器名）不做比较、照写：docker 新启动的行里 `container_id` 与观察都是完整 id，容器名与两者都不相等，比较会把这份合法的失败当成更早一次尝试的，行停在 `running`，而 agent 已经关掉网关、不会再报告这个容器的退出。
       - 剩余窗口（G9 的后果不变，窗口缩小到下面三种）：一是不带容器的终态（这次尝试还没有容器，或旧 agent）照写；二是旧容器的终态落在回放之后、新容器的观察写下之前（新会话回放到新容器 `run` 加一次检查，通常几秒），这时行的观察仍是旧容器的，比较成立，照写；三是运行时不支持检查，没有观察到的容器 id，照写。另有一种反方向的窗口：新容器的观察已经发出、但随会话结束丢在 yamux 的缓冲里（G7 那一类：发送成功，agent 不重发），新会话的回放还没让 agent 再发一次，这个新容器就结束了；它的终态带新容器的 id，行里仍是旧容器的观察，于是被当作更早一次尝试的终态，只写事件。后果有上限：行停在 `running`，回放里仍有这个实例，`ensure` 会重新拉起它，新容器的观察与 `running` 随后写下；代价是这次失败只留下一条事件，不计入副本的重试预算。
       - `removing` 不做比较：`removing` 的行只接受 `stopped`（`store/deploy.go` 里 `removing` 一行挡掉其余状态）。一份迟到的、属于更早容器的 `stopped` 至多让行提前几秒变成 `stopped`、提前释放卡（agent 正在拆掉新容器）；反过来，比较若误拒一份合法的 `stopped`（例如上面那种观察丢在缓冲里的情形），行会一直停在 `removing`，删除部署会卡住，比提前几秒释放卡更糟。

10. **经成员通道中继的会话由 leader 自己判断存活（2026-12-04 补充，GWKS-708；按产品负责人的规则决定：企业版尚未发布，取正确的行为，不受兼容约束）。**

   失败场景（三成员 soak，成员通道切断一类）：agent 经 follower F 接入，入口把它的两条连接都交给 F，F 把控制连接中继到 leader、把数据通道逐字节转发过去；随后丢弃 F 到 leader 的成员通道（tcp/9002）上的包 60 s。F 自己 5 s 内 readyz 变成 503 `leader_unreachable`（ADR 0106），这是对的；但另外两个没被切断的成员上，切断后约 11 s 内发出的每个对话都挂满客户端的 30 s（每个成员 21–22 个失败），最后几个得到 503 `data lane unavailable`。原因：
   - leader 上这个会话的传输是 F 的成员通道连接。它被丢包之后，leader 只剩两个存活判断：yamux keepalive（10 s 一次，等回答至多 30 s，`hub/yamux.go:40-41`）与 30 s 写超时。在那之前 leader 照样在这个会话的数据通道上开隧道，开流只是写进本地发送队列，所以「成功」，然后等不到回答。
   - F 结束它中转的会话，要等 `memberReachDropAfter`（`Stretch(memberLeaderFresh)`，标准档 3 s；2026-12-05 修订：不再加一个探测间隔，见 ADR 0106 决策 6，`app/member_forward_reach.go`）：从这一轮第一次失败的探测开始算，且不早于通道判为不通（readyz 变 503 的同一次判定）。标准档丢包时判定在 4–6.5 s，晚于下限，结束就在判定那一刻；@160 时下限 9.6 s、@170 时 10.2 s，结束等到下限；agent 0.4 s 后经别的成员重连。
   - 新会话登记时旧会话以 `session_replaced` 结束（决策 2），旧数据通道被退役：上面的 59 个隧道跑到 29 s 后通道自己断开。退役日志的 `notice=sent` 只说明通知写进了本地 yamux 的发送队列，不说明送达。

   规则：
   1. **leader 自己判断，在会话自己的连接上 ping。** leader 对经成员通道到达的 agent 控制连接（成员通道上的 `/api/v1/agent/connect`，`lane=ctrl` 与不带 `lane` 的单通道连接都算；成员通道给这类请求带上中继标记 `hub.WithRelayedSessionID`，单通道的会话标识为空）起一个计入会话工作的协程（`hub/relay_liveness.go`）：每 1 s 在这个会话的 ctrl yamux 上发一次 ping，3 s 内没有回答，就以 `relay_lost` 结束会话。回答 ping 的是入口成员上中继的 yamux（`AgentRelay` 终结 agent 的连接，到 leader 的是它自己的一个 yamux），所以 ping 检查的正是 F 到 leader 这一段里承载这个会话的那条连接。上限：最后一次回答之后至多 1 s + 3 s = 4 s，与 F 自己的判定（ADR 0106：每 2 s 探测一次、超时 2 s、连续 2 次失败；丢包时在切断后 4–6.5 s）同一量级，并且不晚于它。直连的 agent 与 leader 自己进程内的中继（`ServeRelayedConn`，2026-12-05 起为 `RelayInProcess`，决策 11.8）不做：前者走广域网，3 s 的门槛会误判，仍由 keepalive 判断；后者是进程内的管道，没有可断的网络。两个值不随存储档位放大：路径上没有存储。
      - 选它，不选「leader 复用自己到 F 的成员通道健康」：今天只有 follower 探测 leader（ADR 0106），leader 不探测 follower，复用就要新加反方向的探测与按成员的状态；而且那条探测走成员通道连接池里任意一条连接，证明不了承载这个会话的那条连接还通（池里可以有新连接而这条已经卡住，反过来也一样）。ping 走会话自己的 yamux，结论只关于这条连接，不新增任何状态。代价是每个经中继的会话每秒一个 12 字节的帧与一个短命的协程，1000 个会话约每秒 1000 帧，与 keepalive 同一类开销。
   2. **判定之后。** `End(relay_lost)`，决策 2 表的新行：
      - 当前数据通道**关闭**，不退役：它多半也经同一个成员转发（上面的场景正是如此），退役只会让上面的隧道跑到超时。关闭时 go-yamux 重置这条通道的全部流，进行中隧道的读写立即以 `ErrDataLaneUnavailable` 失败（`hub/lane_stream.go` 的 `classify`），网关对**回应还没有开始**的请求回可重试的 503 `DATA_LANE_UNAVAILABLE`，带 `Retry-After: 2`（`proxy/proxy.go` 的 `ErrorHandler`）；回应已经开始的流（例如已发出 SSE 头的流式对话）被截断，客户端看到回应提前结束，不是 503，网关也不重试。已经在退役中的通道照常（决策 10.4 管它们在死路上的情形）。
      - 新的开流在 5 s 预算内等这个节点的下一个会话（ADR 0024 的按节点等待，PR #271 的语义，`hub/session_wait.go`）：`awaitDataLane` 在 `closed` 上醒来，`openTunnel` 改等同一节点的下一个会话，agent 经别的成员重连回本成员时得到它。
      - `End` 先关 ctrl 的 yamux，再关 ctrl 流：连接已经不通时，单独关一条流可能等在已满的发送队列上（go-yamux 的 `sendMsg` 对流的关闭不设时限），先关会话会把它的流一起结束，结束不被死掉的路径拖住。
   3. **F 一侧（修订 ADR 0106 决策 5 的等待）。** 通道判为不通（readyz 变 503 的同一次判定）时就结束中转的会话，但不早于这一轮失败的第一次探测开始之后的一个 leader 观察有效期（3 s，随档位放大）。丢包时第一次失败的探测要等满 2 s 超时，判定在它开始之后约 4 s，晚于这个下限，所以结束就在判定那一刻（切断后 4–6.5 s，原来约 9–11 s）。这是 `standard` 档位；2026-12-05 补充、2026-12-06 接受的探测不随档位放大（[ADR 0106](0106-follower-readiness-follows-the-forward-path.md) 决策 6），慢档位上下限晚于判定，结束等到下限。leader 被杀死时探测立即失败，判定可能在第一次失败之后约 2 s 就成立，这个下限仍给选举留出时间，期间观察到新的 leader 就取消，由中继自己把会话接过去（0106 原有的保护）。不新增状态：`memberReach` 记「不通从何时起」的字段改为记这一轮第一次失败探测的开始时间。
      - **2026-12-19 修订（GWKS-826、GWKS-980）：**（1）对出现过非拒绝失败（丢包/超时/403）的一轮，中继会话在通道判为不通（`reach.down`）时立即结束，不再额外等拉伸后的 `memberReachDropAfter` 下限（避免持有 VIP 的被切成员在慢存储档位上拖延重新登记超过 6 s）；全被拒绝的一轮（leader 进程被杀死）仍由 `judgeable()` 在下限前保持未判死，选举期间照常保留中继会话。（2）集群成员在服务端 `Hello.Caps` 中宣告 `ctrl.liveness`：`AgentRelay` 面向 agent 的 `lane=ctrl` 一侧按 1 s 间隔 / 3 s 超时做 yamux ping 存活检查，双通道 `agent_dial` 的 agent 侧 `lane=ctrl` 连接按 1 s 间隔 / 5 s 超时做 yamux ping 存活检查（严格大于决策 10.8 的 4 s 直连数据通道判死窗口，确保短时切断恢复后保留同一控制会话，同时在 VIP 漂移导致同机 agent 本地 TCP 被静默黑洞时在 6 s 内重连）；单机部署、`server_dial` 与单通道连接不启用。
   4. **退役不在死路上一直等（修订 ADR 0096 退役的「不设时限」）。** 经成员通道到达的退役中的通道（成员通道给 `lane=data` 的 agent 接入带上与控制连接同一个中继标记，hub 记在这条通道的记录上）同样每 1 s ping 一次，3 s 没有回答就关闭，上面的隧道同样立即得到可重试的 503，日志记一行 `retiring data lane stopped answering`。它补上第 2 项管不到的先后：F 的探测因为连接被拒绝而很快失败时，F 的判定与 agent 的重连可能早于 leader 的判定，旧会话先以 `session_replaced` 结束，通道在已断的路径上退役。通道还在回答时，退役照旧不设时限（ADR 0096）。`notice` 的取值不改（soak 判定与文档按它检索），含义仍是「已交给发送队列」，`docs/explanation/control-plane-cluster.md` 已经这样写；没有送达的通知，它的通道由本项在上限内关闭；`retiring data lane stopped answering` 一行带同一个 `notice`，`sent` 之后出现这一行就说明通知可能没有送到。
      - 直连 leader 的通道（agent 经自己的网络直接到 leader）退役时不 ping，照旧由 yamux keepalive 判断、不设时限（ADR 0096），理由与第 1 项不对直连会话做检查相同：ping 走 agent 自己的广域网，上行慢时 pong 排在 agent 的 TCP 发送缓冲里的回应数据后面（10 Mbps 上 4 MiB 约 3.3 s），3 s 的门槛会把健康的通道当成断了，截断 0096 要保护的流。
      - 经成员通道的退役通道，ping 同样要经过 agent 到入口成员那一段：慢上行的 agent 经 F 接入时，它的退役通道仍可能被误判关闭。这一段的成员通道部分另有第 5 项的套接字界限兜着。重新考虑的条件：soak 或现场出现窗口外（成员通道没有被切断）的 `retiring data lane stopped answering`；那时去掉本项的 ping，只留第 5 项的套接字界限（它只看成员通道这一段）。
   5. **成员通道的连接有存活界限（2026-12-04 评审 r1 补充，r2 修订；真机 S19 第一次保持）。** follower 转给 leader 的业务请求不是 agent 会话，第 1、4 项管不到：切断之后、判定之前（4–6.5 s，慢档位更长）转发出去的请求复用了连接池里已经被黑洞的 keep-alive 连接，挂到客户端自己 30 s 超时，服务端没有任何日志。规则：
      - 成员通道两端（转发代理拨出的连接、成员通道监听接受的连接）都套用数据库成员连接的 keepalive，**不带**它的 `TCP_USER_TIMEOUT`（`cluster.ConfigureMemberRouteSocket`：空闲 1 s 后每 1 s 一个 keepalive 探测，`limit = Stretch(3 s)` 个探测没有回答就由内核关闭）。keepalive 由对端内核回答，与对端进程是否在 GC、存储是否卡顿无关，所以长时间不出第一个字节的非流式生成不会被误判。
      - keepalive 管住的：连接上没有未确认的数据时（池里空闲的连接；请求已被确认、正在等回答的转发，S19 正是这一种），路径被黑洞后约 1 s + `limit`（默认 4 s）由内核关闭，leader 一侧接受的连接同理，与第 1、4 项的 ping 互为兜底。
      - keepalive 管不住的：连接上有未确认的数据时内核不发 keepalive，只按重传上限（约 15 分钟）放弃。这一种由判定兜住：follower 一侧的连接在判定时全部关闭（下一条）；经中继的会话与经成员通道的退役通道在 leader 一侧由第 1、4 项的 ping 结束。剩下的是 leader 往一个被切断的 follower 写普通回应：那条写与它的处理器挂到 leader 内核的重传上限，或到客户端（在 follower 那边已经得到 503）的请求结束为止；按取舍接受，见末尾。
      - 为什么不照搬数据库的 `TCP_USER_TIMEOUT`：Linux 对零窗口同样套用这个界限，接收端进程不读满 `limit`，发送端内核就断开连接，哪怕对端内核一直在确认（本地内核实测：接收端停读 3.4 s、慢读 3.3 s 被断开）。成员通道上跑的是带流控的大流量：经 follower 的上传遇到 leader 存储卡顿、经 follower 的下载遇到慢客户端、逐字节转发的数据通道上的模型与镜像推送遇到 agent 较慢的链路，消费端停顿 3 s 以上是常态。数据库成员连接的读取方是 dqlite 进程，读得及时，那里保留原样。
      - 实际黑洞下的上限要在 soak 上量：回环测试做不出不回 ACK 的对端，只能证明选项与判定的行为。
      - 判为不通（就绪变 503 的那次判定）时，follower 关闭它拨到这个 leader 的**全部**连接，不只是空闲的（拨出时记在一个按成员的内存集合里，连接关闭时移出，不持久化）。这修订 ADR 0106 「探测失败不中断进行中的流」：一次失败的探测仍只关空闲连接；判定之后，经这条路径的流与请求都被结束。它覆盖内核仍认为连接活着的情形（路径上的用户态代理、对端进程不回答而内核照常确认）。
      - 被结束的转发由代理的 `ErrorHandler` 回答：回应还没有开始时，503 带拒绝代码 `leader_unreachable` 与 `Retry-After`；客户端已经离开时也记一行 `request not forwarded to the leader`（带成员、方法、路径、`client_gone` 与错误）。回应已经开始的流被截断。
      - 转发的上限：切断之后，请求已被确认、在等回答的转发约 1 s + `limit`（默认 4 s）由内核结束；还有数据没被确认的（大的上传正在发送）至多到判定（切断后约 4–6.5 s，随档位放大）。之后的新请求在入口成员上立即得到 503 `leader_unreachable`（ADR 0106）。
      - 考虑过、未采用的方案：
        - HTTP/2 PING：成员通道固定 HTTP/1.1，因为 Go 的 HTTP/2 不能把连接交给 WebSocket 升级，而中继的 ctrl 与数据通道都靠升级。
        - 较短的 `ResponseHeaderTimeout`：非流式生成在第一个字节之前可以等几分钟，任何短于它的门槛都会结束健康的请求。
        - 只靠套接字界限、去掉第 1 项的 ping：内核确认不说明入口成员上的中继进程还在处理这个会话（中继卡住时内核照常确认），而 ping 由中继的 yamux 回答；两者各管一层，保留两者。
        - 判定时只关空闲连接（今天的做法）：在途的转发要挂到客户端超时，正是 S19 的现象。
        - 沿用数据库的 `TCP_USER_TIMEOUT`（本项第一稿，评审 r2 退回）：零窗口也受这个界限，健康但消费端停顿的连接会被断开，见上。设一个远大于可接受停顿的值（几分钟）对黑洞也没有意义：判定已经在 4–6.5 s 关掉 follower 一侧。
        - 对所有退役通道 ping（本补充第一稿）：见第 4 项，直连的通道走广域网，会误判。

   6. **经成员通道的当前数据通道同样由 leader 自己判断存活（2026-12-05 补充，2026-12-06 接受，已实施，GWKS-770；修订本决策取舍中「不对仍是当前通道的数据通道单独做」一条，与决策 5 的「线格式不变」）。** 失败场景（三成员 soak，`slow-storage@160ms`，S02）：入口把一个 agent 的控制连接交给一个能到达 leader 的成员（或 leader 自己），把它的数据通道交给 follower F；随后切断 F 到 leader 的成员通道。会话自己的连接照常回答 ping，第 1 项不结束它；数据通道经 F 逐字节转发，承载这个节点的全部推理流，却不再通。第 4 项只管退役中的通道，于是当前通道只能等 F 自己的判定（随档位放大，约 15 s）关掉转发的连接，三个成员（leader 与 F 在内）上发往这个节点的对话各失败 30/120 次，中断 15.5 s：不论请求从哪个成员进来，都由 leader 经这条通道转给节点。规则：
      - leader 对经成员通道到达、挂为会话当前数据通道的通道（`serveDataLane` 带中继标记的那一种，记录上的 `viaMemberRoute`）同样每 1 s ping 一次，3 s 里 leader 到 F 这一段既没有回答也没有别的迹象（见下）就判为不通，与第 1、4 项同一组值，不随存储档位放大；开销与第 1 项同一类，1000 条经中继的通道约每秒 1000 帧，另有读 `TCP_INFO` 的开销（见下）。通道不再是当前通道（被替换、会话结束、自己断开）时这项检查结束，之后是退役的检查（第 4 项）或什么都不做。
      - 判为不通时按 ADR 0024 处理，会话不结束：通道以 `lane_dead` 关闭（与开流时确认通道已死相同，`detachDataIfCurrent`），上面的隧道立即以 `ErrDataLaneUnavailable` 失败，回应还没开始的请求得到可重试的 503；新开流在 5 s 内等这个会话的下一条数据通道（`awaitDataLane`）。不以 `relay_lost` 结束会话：会话自己的连接还通，结束它会让节点重新登记、ctrl 上的东西全部重来，而断的只是这条通道；控制连接与数据通道同经 F 时，两项各自计时，谁先到谁生效，结局相同：通道关闭、会话以 `relay_lost` 结束；先到的若是本项，发往 agent 的通知落在同一条已断的路径上，无害。
      - 关闭在被切断的路径上送不到 agent，F 判定之前 agent 那一端的通道看起来还活着。所以 leader 在会话的 ctrl 流上发一条 `data.lane_lost`，agent 关闭它的当前数据通道并立即重拨，由入口重新分配（ADR 0024 的重新挂上）。消息用通道的标识指明是哪一条：`serveDataLane` 回给 agent 的 `data.ack` 带上 `lane_id`（新随机值，与会话标识同样生成），`data.lane_lost` 带同一个 `lane_id`；agent 只在它指的是自己的当前通道时才关闭，指的是已被替换的通道时忽略，所以晚到的通知不会关掉新通道；空的 `lane_id` 永远不匹配，旧 server 的 `data.ack` 不带标识，挂上的通道不会被任何通知关掉。两个字段都是新增的、可选的：旧 agent 不认识 `data.lane_lost`，按未知消息忽略，它的通道照旧等 F 的判定关掉；旧 server 的 `data.ack` 不带正文，新 agent 照旧工作，只是收不到这个通知。不新增能力位：旧 agent 收到通知无害，不需要协商。
      - 日志：`relayed data lane stopped answering on the member route; closed it and asked the agent for a new one`（带 `node`、`session_id`、`lane_id`、`unanswered_for`）；agent 一侧 `the server found the data lane dead; dialing a new one`。
      - 上限：切断之后至多 1.5 s + 3 s = 4.5 s 关闭通道（见下面「被切断的这一段上」），不论切断时有没有还没回答的 ping、通道在切断前忙不忙（在报告窗口的内核上，切断时窗口已经为零的除外，见下面「本项不判断」）；agent 收到通知后立即重拨（数据通道干净结束之后的第一次重拨不等），入口把它分给能到达 leader 的成员时，在 5 s 的重新挂上等待之内接上。影响只限于数据通道经 F 的 agent：别的 agent 的通道不经过 F，不受影响。
      - 入口把重拨再次分给 F 时：F 判定之前，F 照样把它转给 leader，拨号挂在被切断的路径上，直到 agent 的拨号超时或 F 判定后关掉它，agent 再按退避重拨；这部分取决于入口的分配，本项不改，ADR 0106 的判定（见 [ADR 0106](0106-follower-readiness-follows-the-forward-path.md)）让入口在判定之后不再选 F。
      - 判断的是 leader 到 F 这一段，不是 agent 自己的网络：pong 由 agent 回答，要过 agent 的广域网，agent 的上行或下行被同一主机上别的流量占满、或 agent 那一端停住时，pong 可以很久不来，而 leader 到 F 这一段好好的；只看 pong 会把这种情形当成成员通道被切断。所以 ping 没有回答期间，以下任何一条在某次取样时成立，这条通道就算还在回答：
        - 收到 pong；
        - 自 ping 或上一次进展以来从 agent 一侧读到过任何字节（上行的传输，pong 排在它后面）；
        - F 的内核在最近 1.5 s 内确认过这条连接上的任何东西（Linux `TCP_INFO` 的 `tcpi_last_ack_recv`）：leader 写出的数据，或 keepalive 探测。leader 一端的成员通道连接空闲 1 s 后每 1 s 发一次 keepalive 探测（第 5 项），所以这一段健康时空闲的通道也每秒有一次确认；1.5 s 留出一次探测的往返与调度余量；
        - F 通告的接收窗口为零、并且回答了最近一次零窗口探测（`tcpi_snd_wnd` 为 0、`tcpi_probes` 为 0）：F 的中继因为 agent 那一端不读而停读，这是反压，不是切断。`tcpi_snd_wnd` 从 Linux 6.2 起才有；在没有 `snd_wnd` 的内核上（6.2 之前，例如 EL8 的 4.18 与 6.2 之前的 Ubuntu LTS 内核，受支持的主机里不少），推送中 agent 那一端停住超过约 3 s 的通道判为不通，与本项之前相同。内核拷贝了多少 `tcp_info` 由 `getsockopt` 返回的长度给出，按长度判断，不按内核版本号。
      - 取样与计时：ping 没有回答期间每 1 s 取样一次，上面任何一条成立就是一次进展，3 s 从这次取样重新算起；从 ping 或最后一次进展起满 3 s 都不成立，判为不通。只在期限到时比较不够：ping 之后、切断之前还有进展时，切断之后的第一个期限会把它算进去，再给一整个 3 s。读数经成员通道 server 的 `ConnContext` 到达 hub：它把接受的连接（TLS 之下是 TCP）放进请求上下文，与中转标记 `WithRelayedSessionID` 同一条路径，hub 从中取出读数函数。不是 Linux（没有 `TCP_INFO`）、连接下面不是 TCP、或读取失败时没有这些读数，只看 pong 与读到的字节，那时 agent 一侧的拥塞仍会被当成不通。只在 ping 没有回答期间的取样时读 `TCP_INFO`（发 ping 时只记读到的字节数）：pong 在第一次取样之前回来的通道不读；每条 ping 迟迟没有回答的通道至多每秒读一次，1000 条这样的通道约每秒 1000 次 `getsockopt`；只是内存里的计数与读数，不持久化。
      - 被切断的这一段上：leader 写出的 ping 与数据得不到确认，keepalive 也不发（有未确认的数据时内核不发 keepalive）或得不到回答，最后一次确认在 1.5 s 后过期；之后 3 s 判为不通。上限：切断之前的最后一次确认至多再算 1.5 s，之后 3 s，所以切断之后至多 4.5 s；切断时没有还没回答的 ping、最后一次确认又已经过期的通道（例如在 6.2 之前的内核上，窗口为零的推送：零窗口探测已退避到 1.5 s 以上）是下一次 ping 之后 3 s，至多 4 s。
      - 本项不判断、留给别的机制的：
        - 切断时窗口已经为零（agent 那一端早已停住，F 的接收缓冲满了；只在报告窗口的内核上，更早的内核见上，至多 4 s）：leader 只在内核下一次零窗口探测得不到回答时才看到，而窗口一直为零时探测的间隔从重传超时开始翻倍、最长 120 s。这时由 F 自己对成员通道的判定（ADR 0106 决策 6，4–6.5 s，不随档位放大）关闭它转发的连接，agent 在它与 F 之间那段好的连接上看到关闭、立即重拨。
        - F 的中继卡住，或 agent 那一端没了（agent 到 F 那一段断了）：leader 到 F 这一段照常确认，本项判它还在。agent 那一端由 agent 自己的 yamux keepalive（约 30–40 s）发现、重拨，新通道替换旧通道；leader 一端的这条通道再由 go-yamux 的 ping 超时（30 s，`ConnectionWriteTimeout`）关闭。这不比本项之前差：那时这两种情形同样只有 keepalive 能发现。
        - 下行推送不再有下限速率：慢推送时 F 的窗口在零与很小之间来回，leader 到 F 这一段每次都有确认或零窗口回答，不会被当成不通（回环连接上的测量见测试）。
        - 与内核 keepalive 的先后：leader 一端的成员通道连接带 keepalive（第 5 项，`standard` 档位 3 个探测），空闲的通道这一段被切断之后，内核约在最后一次确认之后 4 s 自己中止连接，与本项的 3.5–4.5 s 相近。内核先到时通道照样关闭（`watchData` 把它取下），只是不经本项、不发 `data.lane_lost`，agent 等 F 的判定（4–6.5 s）才重拨；慢档位上探测次数随档位放大，本项先到。
        - 数据进展的保护也有上限：go-yamux 的一次 ping 最多等 30 s，之后按错误返回，这里当作没有回答；同一个超时也让 yamux 的 keepalive 关闭这条连接，所以 pong 排在推送后面超过 30 s 的通道在那时关闭，与本项之前相同。
      - 测试：判定规则在 hub 上用测试设定的读数验证（每一条信号单独都让通道保持打开；确认过期、零窗口探测没有回答、读不到时只看 ping）。在真实的 TCP 连接上（leader、F 的中继、agent 三段，私有的网络命名空间里，以 iptables 丢包切断 leader 到 F 这一段；leader 一端带与生产相同的成员通道 keepalive，`standard` 档位 3 个探测）：agent 那一端停住时，空闲的通道、agent 不读的推送（F 的窗口为零、零窗口探测有回答）、agent 慢读的推送都保持打开，超过四个超时；空闲的通道随后被切断，在 4.5 s 加 0.3 s 计时余量之内关闭，会话不结束：带与生产相同的 keepalive 时由本项或内核的中止关闭（两者相竞，见上），keepalive 次数足够大时由本项关闭并发出 `data.lane_lost`（切断时窗口已经为零的情形归 F 的判定，不在这里计时）。同样三种通道不读 leg、只看 pong 与读到的字节时都在一个超时后被关闭（对照用例）。`tcp_info` 的两种长度（带与不带 `snd_wnd`）用伪造的长度单独验证，不依赖 CI 的内核。pong 在第一次取样之前回来时不读 `TCP_INFO`。ping 发出之后读到字节、随后切断：判定在 ping 之后 1 s + 3 s 之内，只在期限到时比较的写法要 6 s。这些用例需要在新的网络命名空间里拿到 root，CI 以 root 运行，缺少时跳过（`GPUWORKS_TEST_STRICT=1` 下失败）。
      - 误判的代价：
        - leader 到 F 这一段在 1.5 s + 3 s 里没有任何确认、而路径其实还通（例如 F 进程所在的主机整体停顿），健康的当前通道被关闭，上面的隧道得到可重试的 503，agent 重拨一次。
        - 重新考虑的条件：soak 或现场出现成员通道没有被切断时的 `relayed data lane stopped answering`（与第 4 项相同）。
      - 选它，不选「当前通道不通时以 `relay_lost` 结束整个会话」：后者也会让 agent 重连，但把只断了数据通道的情形放大成会话结束、节点重新登记与期望状态重放，和 ADR 0024「数据通道是会话的子资源、独立重连」相反。也不选「只关通道、不通知 agent」：agent 要等 F 的判定或自己的 keepalive（至多约 40 s）才重拨，新开流等满 5 s 后仍得到 503，健康成员上的推理照样中断到 F 判定为止。
   7. **控制连接经成员通道、数据通道直连 leader 时，当前数据通道同样由 leader 判断存活（2026-12-05 补充，提议中，GWKS-783，S20；时限由产品负责人 2026-12-05 决定；修订本决策取舍中「直连的当前通道也不做」一条，只限这一种组合；2026-12-08 被第 8 项取代，见本项末尾）。** 失败场景（三成员 soak，`slow-storage@170ms`，S20，切断入口到 leader 业务端口的路径 40 s）：一个 agent 的控制连接经 follower 中继到 leader，入口却把它的当前数据通道直接接到 leader。切断让这条直连的通道成了黑洞；会话经 follower 的那一段照常回答 ping，第 1 项不结束它；第 6 项只管经成员通道的通道。leader 在恢复之后约 4 s 才由 keepalive 发现通道断了（`data lane detached`），所有成员上发往这个节点的对话失败 69–80/149 次，中断 35–40 s。规则：
      - 适用条件：会话的控制连接带中继标记（成员通道给的 `hub.WithRelayedSessionID`，第 1 项检查的那一种），而当前数据通道直接到达 leader 的公开监听。以下都不适用：
        - 控制连接直连，或经 leader 自己进程内的中继（`hub.RelayInProcess`，决策 11.8，不带中继标记），而数据通道也直连：本项起草时不做快速检查、由 keepalive 判断（切断 agent 一侧的网络会同时断掉两者）；2026-12-07 起归第 8 项，时限 3 s。
        - 数据通道经成员通道：归第 6 项，不论控制连接从哪里来。
        - 单通道的会话（旧 agent、`--data-lane=false`）没有数据通道，只有第 1 项；`server_dial` 会话从不带中继标记。
      - 机制与第 6 项相同，读的是这条连接本身：每 1 s 在通道上 ping；ping 没有回答期间每 1 s 取样，第 6 项的四条信号（收到 pong、读到任何字节、对端内核在最近 1.5 s 内确认过任何东西、对端通告零窗口并回答了最近一次零窗口探测）任何一条成立就算还在回答；判为不通时以 `lane_dead` 关闭，会话不结束（ADR 0024），经 ctrl 发 `data.lane_lost`（带 `lane_id`），agent 立即重拨。公开监听的连接没有成员通道那样 1 s 的 keepalive，所以检查启动时 leader 给这条连接设同样的 keepalive（空闲 1 s 后每 1 s 一次），探测次数设得足够大（30 次），不让 keepalive 自己先于本项的时限关闭连接；空闲的通道因此每秒有一次确认，与第 6 项相同。检查结束时（通道被替换、退役或关闭）leader 把这条连接的 keepalive 设回公开监听原来的值，退役的直连通道照旧按原来的 keepalive 发现。代价：每条受检查的通道每秒在广域网上有一对 ping 与 pong，空闲时至多再加一个不带数据的探测与它的确认（内核从最后一次收到数据起计空闲，所以探测多在 ping 还没有回答时发出）；1000 条通道约每秒 1000 对 ping、至多 1000 对探测。
      - 对端是谁取决于入口：入口只做地址转换时，对端是 agent 自己主机的内核，确认与零窗口回答都要过 agent 的广域网；入口是四层或七层代理时（例如 HAProxy 的 tcp 模式，带或不带 PROXY protocol，或终结 WebSocket 的反向代理），对端是入口：入口到 leader 这一段被切断时照常判为不通，而 agent 到入口那一段断了时入口照常确认，本项判它还在，由入口自己的健康检查与 agent 的 yamux keepalive（约 30–40 s）发现，与第 6 项「agent 到 F 那一段断了」相同。
      - 读数的接缝：公开监听的两处 server（`app.go` 的业务监听与加入成员时的材料监听）共用的 `ConnContext`（`connFunctions`）剥掉 TLS、连接跟踪与 PROXY protocol 三层包装，把底下的 TCP 连接放进请求上下文，与第 6 项用同一个上下文键与同一个读数函数；这个键因此不再只由成员通道设置，代码里按「接受的套接字」命名，不再叫 relayed。检查本身仍只对上面的组合启动；读数函数也只在这时构造：今天 `websocket.go` 在查到会话之前就为每条 `lane=data` 连接调用读数函数，改为在 `serveDataLane` 查到会话、看到它的控制连接经成员通道（会话记录上的 `sessionPath.memberRoute`）或数据通道本身经成员通道之后才构造。每条公开连接只多一个上下文值、没有系统调用；与第 6 项相同，只在 ping 没有回答期间的取样时读 `TCP_INFO`：pong 及时回来的通道不读，ping 迟迟没有回答的通道至多每秒一次，1000 条这样的通道约每秒 1000 次 `getsockopt`。不是 Linux、连接下面不是 TCP、或读取失败时没有这些读数，只看 pong 与读到的字节。
      - 时限：从 ping 或最后一次进展起 **10 s** 都没有上面的信号，判为不通；切断之后至多 1.5 s + 10 s = 11.5 s，不论切断时有没有还没回答的 ping（切断时窗口已经为零的除外，见下）。这个数由产品负责人 2026-12-05 决定（每 1 s ping，10 s 内既无回答也无进展即判为不通）。与第 6 项的 3 s 不同的理由：第 6 项判断的是 leader 到 F 这一段，F 与 leader 同在机房，agent 那一侧的拥塞看不到；这里没有 F，这条连接本身就是 agent 的广域网（或入口之后的那一段），agent 主机的上行或下行被别的流量占满时，确认、零窗口回答与 pong 都排在别人的数据后面，3 s 会把健康的通道当成不通。3 s 考虑过而不采用，代价见「不采用的方案」与「取舍」T6。10 s 把 S20 的 35–40 s 中断缩到约 11.5 s 加重拨的时间，排队不到 10 s 不误判。
      - 本项不判断的：切断时窗口已经为零（agent 那一端早已停读，对端的接收缓冲满了）。leader 只在内核下一次零窗口探测得不到回答时才看到，探测间隔退避、最长 120 s；这里没有 F 的判定来接手：本项还没有回答的那次 ping 在 go-yamux 的 30 s（`ConnectionWriteTimeout`）后失败，当作没有回答，由本项（或同一个超时下 yamux 自己的 keepalive）关闭通道，从 agent 停读起约 31 s，与本项之前同一量级。只有切断时 agent 恰好停读的通道是这样；接受，不另设上限：再加一个上限就要按窗口为零的时长判断，而 agent 停读本身不是切断。
      - 时限按检查取（`livenessCheck`）：第 1、4、6 项仍是 3 s，本项 10 s，第 8 项（2026-12-07 补充）3 s；日志的 `unanswered_for` 写这项检查自己的时限。
      - 实现要新加的：`livenessCheck` 的一个新值与按检查取的超时（今天 `livenessPingTimeout` 是全局的，日志的 `unanswered_for` 也读它）；`attachDataVia` 对这种组合也建立「当前通道」的信号（今天只在 `viaMemberRoute` 时建立）；`connFunctions` 剥掉三层包装、把 TCP 连接放进上下文；读数函数从 `websocket.go` 移到 `serveDataLane`；检查开始时设、结束时恢复这条连接的 keepalive；`WithRelayedConn` 与 `relayedLeg` 按「接受的套接字」改名。
      - 与第 1 项各自计时：控制连接那一段也断了时，第 1 项先以 `relay_lost` 结束会话，通道随会话结束，本项不再起作用；本项只在会话自己的连接还通时生效。
      - 重拨落在哪里取决于入口，本项不改：入口把重拨分给 follower 时，通道经成员通道挂上，此后归第 6 项，在 5 s 的重新挂上等待之内接上；入口仍把它分给 leader、路径还断着时，拨号不会很快失败：被黑洞的连接每次要等 agent 的 15 s 拨号超时（四层或七层代理的入口取决于它自己的连接超时与重新分配设置），再按退避（1 s 起、翻倍、至多 30 s）重拨，新开流等满 5 s 后得到可重试的 503，直到入口自己的健康检查不再选这条路径或路径恢复。「约 11.5 s 加重拨的时间」只对落在能到达 leader 的成员上的重拨成立。误判时（路径其实还通，只是 agent 的上行或下行排队超过 10 s）重拨同样可能落在 follower 上，之后归第 6 项；第 6 项只判断 leader 到 F 那一段，agent 一侧的排队不会让它关闭这条通道。
      - 下行推送没有下限速率，理由与第 6 项相同（慢推送时对端每次都确认或回答零窗口探测）。
      - 日志：`direct data lane of a relayed session stopped answering; closed it and asked the agent for a new one`（带 `node`、`session_id`、`lane_id`、`unanswered_for`），第 6 项的那一行不变；`data lane attached` 一行带 `via_member_route`，从日志可以确认通道的来路。
      - 重新考虑的条件：soak 或现场在没有切断时出现这一行（时限太短，或上行排队比预计的长）；或者这种组合下的切断中断明显长于 11.5 s 加重拨的时间。
      - 测试：hub 上控制连接带中继标记、数据通道直连时，10 s 都没有信号就关闭并发出通知，10 s 之前不关；控制连接直连或经进程内中继、数据通道直连时本项 10 s 的检查不启动（2026-12-07 起那是第 8 项的组合）；时限内任何一条信号都让通道保持打开。公开监听的 `ConnContext` 在真实的回环 TCP 连接上、经 TLS、连接跟踪与 PROXY protocol 包装后仍取到读数，检查启动后这条连接带上 1 s 的 keepalive。在私有网络命名空间里的真实连接上：agent 那一端停住时空闲的通道保持打开超过 10 s；切断后在 11.5 s 加 0.3 s 计时余量之内由本项关闭（钉住上限）；判为不通后经成员通道重新挂上的通道改由第 6 项检查。
      - **2026-12-08 起被第 8 项取代（GWKS-783，用户 2026-12-08 选 B）。** 本项没有实施。用户 2026-12-08 决定把第 8 项的适用范围扩到本项的组合：控制连接带中继标记、数据通道直连 leader 时，当前数据通道同样按第 8 项检查，时限 3 s，只看 pong 与读到的字节，不读 `TCP_INFO`、不改这条连接的 keepalive，日志沿用第 8 项那一行。理由与第 8 项相同：agent 连到哪个成员由入口决定，对用户来说两种连法没有区别，切断之后开出的请求同样要在 W = 5 s 内得到回答；按本项的 10 s 做不到，代理入口后面 agent 一侧的切断还会挂到 keepalive（上面「对端是谁」一条）。代价就是第 8 项已经接受的那些（agent 停住或上行排队超过 3 s 时健康的通道被关闭、立即重拨），本项为它选 10 s 的理由（「不采用的方案」的 3 s 一条、取舍 T6）不再适用。本项上面的规则作为当时的提议保留，不实施。
   8. **控制连接与数据通道都直连 leader 时，当前数据通道同样由 leader 判断存活，时限与第 6 项相同，只看 pong 与读到的字节（2026-12-07 补充，产品负责人 2026-12-07 接受（Q14；代理入口选 a），已实施（#592；2026-12-08 扩到第 7 项的组合由 #663 实施），GWKS-820；修订本决策取舍中「直连的当前通道也不做」一条、第 7 项「以下都不适用」的第一条，以及 ADR 0023 对这一种失败的重试选择；2026-12-08 适用范围扩到第 7 项的组合，取代第 7 项，GWKS-783，用户 2026-12-08 选 B）。** 失败场景（三成员测试集群，带决策 10.6 实现的包，S20 与 S23，直连各成员业务端口的探针，不经测试入口自己的时限）：一个 agent 的控制连接与当前数据通道都直接接在 leader 上。切断 leader 与这个 agent 之间的路径（S20 在 leader 一侧切断，S23 切断 agent 到入口），已经落在这条通道上的对话请求一直挂着，直到会话自己的 keepalive 结束会话，才一齐得到 503 `data lane unavailable`：S20 至多 32–37 s，S23 为 28.7–39.1 s；文件下载至多 22 s 后才得到 `STORAGE_FILE_DATA_LANE_UNAVAILABLE`。会话结束之后开出的请求照常在 5 s 内得到回答（503，或等到重新登记）。同一个切断，经成员通道的通道由第 6 项在约 4.5 s 内关闭；两端都直连的这一种没有任何检查（第 7 项明确不适用）。经 follower 中继的切断 0 失败。规则：
      - 适用条件：server 作为控制面集群的成员运行（leader 持有会话），当前数据通道直接到达 leader 的公开监听，不论会话的控制连接从哪里来：直连，经 leader 自己进程内的中继 `hub.RelayInProcess`（决策 11.8），或带中继标记、经成员通道（2026-12-08 起，原第 7 项的组合）。以下不适用：
        - 数据通道经成员通道：归第 6 项，不论控制连接从哪里来。
        - 单通道的会话（旧 agent、`--data-lane=false`）没有数据通道。
        - `server_dial` 会话：两条连接由 leader 拨出，不经公开监听，照旧由 keepalive 判断。
        - 单机 server（不是集群成员）：照旧由 keepalive 判断，见「不做的事」。
      - 信号只有两条：收到 pong，或自 ping 或上一次进展以来从这条通道的 WebSocket 消息正文读到过任何字节（在 `websocket.NetConn` 之上计数，与第 6 项的 `activityConn` 相同，读到的是 agent 的 yamux 帧）。WebSocket 控制帧（ping、pong、close）与 TLS 之下的字节不算，所以终结 WebSocket 的代理自己发出或回答的控制帧不会让通道保持打开。每 1 s 在通道上 ping；ping 没有回答期间每 1 s 取样，任何一条成立就是一次进展，3 s 从这次取样重新算起；从 ping 或最后一次进展起满 **3 s** 都不成立，判为不通，以 `lane_dead` 关闭，会话不结束（ADR 0024），经 ctrl 发 `data.lane_lost`（带 `lane_id`），agent 收到后关闭当前通道并立即重拨。3 s 不随存储档位放大：路径上没有存储，与第 6 项相同。
      - 不看对端内核的确认与零窗口回答（第 6、7 项的另外两条信号）：入口是四层或七层代理时（例如 HAProxy 的 tcp 模式、只做转接的代理或终结 WebSocket 的反向代理），leader 这条连接的对端是入口，agent 到入口那一段被切断（S23 的形态）时入口照常确认，靠确认判断就会把通道当成还活着，请求挂到 keepalive。只看 pong 与读到的字节，判断的就是 agent 自己，不论入口是地址转换还是代理，S20 与 S23 两种切断都在上限内判出。因此本项不读 `TCP_INFO`，也不改这条连接的 keepalive，不需要第 7 项的读数接缝。
      - 上限与请求的回答（W = 5 s）：切断时没有还没回答的 ping（最近一次 pong 已回来）的，下一次 ping 至多 1 s 后发出，它起算时已包含切断之前读到的全部字节，之后 3 s 判为不通；切断时有还没回答的 ping 的，切断之前读到的字节至多在下一次取样（1 s 内）记为进展，之后 3 s 判为不通。两种情形都是切断之后至多 1 s + 3 s = 4 s 关闭通道，与第 1 项的上限相同。关闭时通道上回应还没开始的请求立即得到可重试的 503 `DATA_LANE_UNAVAILABLE`（文件下载为 `STORAGE_FILE_DATA_LANE_UNAVAILABLE`，网关的 `Retry-After` 与码都是今天的）；关闭之后新开的请求在 5 s 的重新挂上等待（`awaitDataLane`）里等下一条通道，等不到时得到同一个 503。网关的重试（ADR 0023，`retryTransport`，至多 3 次）不再选同一个节点上的副本：开流或回应开始之前以 `ErrDataLaneUnavailable` 失败之后（开流时等不到通道，或通道在请求上关闭、回应还没开始），同一个请求的重试跳过这个节点上的其余副本，只在别的节点的副本之间重试，没有时立即回 503（同一条通道，再等一个 5 s 不会有别的结局）。没有这一条，一个节点上有两三个副本时同一个请求要依次各等 5 s，至多约 15 s；这条对第 6、7 项关闭的通道同样适用。所以切断之后开出的请求在开出后 5 s 之内得到回答：关闭之前开出的在关闭时（至多切断后 4 s），关闭之后开出的在等待结束或通道重新挂上时。切断之前回应已经开始的流被截断，与第 6 项相同。
      - 通知送不到时：控制连接与通道同在被切断的路径上，`data.lane_lost` 送不到 agent，agent 一侧的通道与控制连接要等 agent 自己的 keepalive（约 30–40 s）才断开、重拨；leader 一侧的会话也照旧由 keepalive 结束。本项不因此结束会话：leader 分不清「两者同断」与「只断了通道这条连接」，后者结束会话会让节点重新登记、ctrl 上的东西全部重来（第 6 项的理由）。这段时间新开的请求每个等满 5 s 得到 503；会话结束之后按今天的规则回答（503 或等到重新登记）。只断了通道这条连接时（例如入口按连接分发、两条连接走了不同的路径），通知送到，agent 立即重拨，与第 6、7 项相同。
      - 代价（产品负责人 2026-12-07 接受）：
        - agent 进程停住约 3–4 s 以上（随停住时处在 ping 周期的哪一点，4 s 及以上一定会；CPU 被占满、读循环卡住、被调试器或 `SIGSTOP` 停下）而它的内核照常确认时，pong 不来、也读不到字节，健康的通道被关闭：回应还没开始的请求得到可重试的 503，进行中的流被截断；会话不结束，agent 恢复之后收到 `data.lane_lost`（控制连接还通）并重拨，通道重新挂上。第 6、7 项正是为了这种情形才把内核的确认算作信号；agent 停住期间这条通道本来也不前进，所以代价主要是被截断的流。
        - agent 主机的上行或下行被同一主机上别的流量占满、而这条通道自己没有在传数据时，pong 排在别人的数据后面，3 s 里没有信号，健康的通道同样被关闭，回应还没开始的请求得到 503，等第一个字节的非流式长生成被截断；控制连接还通，agent 立即重拨；拥塞持续时反复发生。这正是第 7 项为它的组合选 10 s 的理由（第 7 项「不采用的方案」的 3 s 一条）。本项的 3 s 由 W = 5 s 推出：时限为 t 时，切断之后开出的请求至多挂 1 s + t，W = 5 s 要求 t ≤ 4 s，取第 6 项的 3 s，留出调度余量。
        - 网关重试跳过同一节点上的其余副本：通道恰在第一次等待结束后重新挂上时，同一节点上的另一个副本本来可以接下这个请求，现在要客户端重发。
        - 跳过也用于回应开始之前在请求上关闭的通道（与开流失败是同一个决定：那个节点的通道失败了；team-lead 按 Q14/T7 的决定这样理解，不另请产品负责人决定）：一个节点上有多个副本时，通道在回应开始之前关闭的请求只会去别的节点的副本，或者得到带码的 503，即使 agent 立即重拨也是如此。回应已经开始之后一切照旧：不重试，客户端看到回应提前结束，与第 6 项相同。
        - 重新考虑的条件：soak 或现场在没有切断时出现本项的日志行（agent 停住或上行排队比预计的多）。
      - 与第 7 项的关系：2026-12-07 时第 7 项的组合（控制连接经成员通道、数据通道直连）仍是 10 s、仍看内核的确认，同一个切断两端都直连时 5 s 内回答、第 7 项的组合要至多约 11.5 s。2026-12-08 用户选 B（GWKS-783）：本项的适用范围扩到这一组合，3 s，只看 pong 与读到的字节，日志沿用直连的那一行，第 7 项被本项取代；理由同本项（agent 连到哪个成员由入口决定，用户看不出区别）。代价同本项「代价」一条：agent 主机排队超过 3 s、通道自己没有在传数据时健康的通道被关闭，第 7 项正是为避开它选了 10 s。
      - 开销：本项之后，集群里每条当前数据通道（`server_dial` 会话除外）都由第 6、7、8 项中的一项检查。每条受本项检查的通道每秒一对 ping 与 pong，1000 条约每秒 1000 对；不读 `TCP_INFO`、不加 keepalive 探测；只是内存里的计数，不持久化。
      - 日志：`direct data lane stopped answering; closed it and asked the agent for a new one`（带 `node`、`session_id`、`lane_id`、`unanswered_for`），第 6、7 项的两行不变。
      - 实现：`livenessCheck` 的一个新值，超时 3 s，判断时不取读数（只看 pong 与读到的字节）；`attachDataVia` 对这种组合也建立当前通道的信号；集群成员的身份由 app 在构造 hub 时传入（单机不传，不检查）；网关的重试跳过开流或回应开始之前以 `ErrDataLaneUnavailable` 失败的节点上的其余副本。本项依赖第 6 项的 `lane_id`、`data.lane_lost` 与关闭路径；第 6 项已接受、尚未实施，没有先实施时本项的实现带上它列出的部分。不依赖第 7 项。
      - 测试：
        - `hub`，不带标签，真实 WebSocket 与 go-yamux、真实 agent 连接：控制连接直连、经 `RelayInProcess`、以及经另一个成员的中继（2026-12-08 起），数据通道直连时，3 s 都没有 pong 也没有读到字节就关闭并发出 `data.lane_lost`，3 s 之前不关；pong 或读到的字节让通道保持打开；切断之后测试一直向 leader 发 WebSocket ping 帧，通道仍按时关闭；请求上下文里带着读数函数（第 6 项的 `WithRelayedConn`，或第 7 项实施后的接受套接字）且读数显示对端刚确认过时（第 6、7 项会因此保持打开），本项仍按时关闭，且不调用读数函数；单机 server 与 `server_dial` 不检查。
        - 网关：通道判为不通之前开出、回应还没开始的对话在关闭时得到 503 `DATA_LANE_UNAVAILABLE`，关闭之后开出的在 5 s 等待结束时得到同一个 503；同一个节点上有两个副本、别的节点上没有时，请求在开出后 5 s 之内得到 503，不依次等两个 5 s；另有一个副本在健康的节点上时，重试跳过同一节点上的第二个副本、落到健康节点的副本上并成功；文件下载得到 `STORAGE_FILE_DATA_LANE_UNAVAILABLE`。按码断言，不按文本。
        - 私有网络命名空间里的真实连接，leader、一个只做转接的四层代理、agent 三段（代表代理入口）：切断代理到 agent 那一段（S23 的形态，代理到 leader 那一段照常确认），通道在 4 s 加 0.3 s 计时余量之内由本项关闭，会话不结束；切断之后开出的请求每个都在开出后 5 s 加计时余量之内得到 503。切断代理到 leader 那一段（S20 的形态）同样在 4 s 加余量之内关闭。agent 进程停住超过 3 s（测试里让 agent 的读循环停下）时通道被关闭、会话不结束，恢复之后 agent 收到 `data.lane_lost` 并重新挂上通道（钉住接受的代价）。在 master 上，这些请求挂到 keepalive。缺少 root 时跳过（`GPUWORKS_TEST_STRICT=1` 下失败）。
        - 测试集群：S20 与 S23 的直连探针按 W 判。

   9. **数据通道的重拨被回 `stale_session` 时，agent 结束控制连接并重新登记（2026-12-08 补充，提议中，已实施（#663），GWKS-807、GWKS-921；修订 [ADR 0096](0096-inference-streams-survive-a-session-move.md) 决策 3「3 秒后仍可能被拒，这时退回通常的退避」中 `stale_session` 的那一半，与 ADR 0024 不改协议、`stale_session` 拒绝逻辑不变的说法相容：拒绝逻辑不变，变的是 agent 怎么对待它）。** 失败场景（三成员测试集群，`slow-storage@170ms`，S02；同形的还有 S17）：agent 的控制连接经 follower F 中继，切断 F 到 leader 的成员通道。leader 在切断后约 3 s 以 `relay_lost` 结束这个会话（第 1、2 项），但结束送不到 agent：agent 的控制连接止于 F，F 要到第 3 项的下限（随档位放大，@170ms 约 12 s）才放下它。其间数据通道经别的成员重拨到 leader，leader 在 3 秒 hello 等待（`dataHelloSessionWait`）之后仍没有这个标识的会话，回 `stale_session`；agent 把它当作可重试的拒绝，按退避重拨，控制连接照旧挂在 F 上。多数派成员上发往这个节点的推理失败 22/120 次，间隙 11.5 s。规则：
      - agent 的一次数据通道拨号被回 `stale_session`，并且这次拨号不是在退役之后的快速重试窗口（ADR 0096 决策 3，约 3 s）里发起的，agent 立即结束这条控制连接，按丢失会话重连：控制连接以 `stale_session` 为原因结束（agent 的连接事件 `reason`），不按握手拒绝处理（那要等 5 分钟）；会话服务满 10 s 的，在 1 s 内随机重拨，不满的按通常退避（`agent/app/reconnect_policy.go`）。
      - 退役窗口里发起的拨号不适用，按发起时刻判断，不按回答时刻：leader 刚换、中继还没把会话改接到新 leader 时，`stale_session` 是暂时的，3 秒 hello 等待会把回答推到窗口之后，按回答时刻会把正在搬家的会话误当成已经结束。
      - 为什么可以这样判断：leader 只在等过 3 s 仍没有这个标识的会话时，或者节点的会话已经换成另一个标识时，才回 `stale_session`（`hub/lane.go` 的 `serveDataLane`）。两种情形下，leader 上都已经没有这条控制连接的会话；连接留着，节点只会一直没有会话。不新增线格式、能力位或持久化事实。
      - 上限：leader 结束会话时关闭当前数据通道（第 2 项）。通道不经 F 时，agent 立即看到关闭并立即重拨；leader 在 3 秒 hello 等待之后回 `stale_session`，agent 在 1 s 内重拨控制连接，经入口落到能到 leader 的成员上，然后登记、挂上数据通道。所以从 `relay_lost` 到重新登记至多约 3 s + 1 s 加一次往返，在 S17 的 6 s 上界之内。通道也经 F 时，agent 要等 F 关掉它转发的连接（成员通道的套接字界限，第 5 项）才会重拨；在那之前本项不起作用。
      - 本项管不到的：入口把重拨分给 F 本身时（例如 F 持有 VIP），F 判定之前转发挂在被切断的路径上，判定之后回 503 `leader_unreachable`，都不是 `stale_session`。这时照旧等第 3 项的下限，或者等入口不再选 F。中继成员在下限之前主动放下 leader 已经结束的会话（GWKS-826）要改第 3 项的下限，不在本补充内。
      - 代价：leader 被杀死、或者交出领导权时，若中继在新 leader 上改接会话超过 3 秒 hello 等待，而 agent 的旧通道又是自己断开、而不是收到退役通知（被杀死的 leader 发不出通知），agent 的那次重拨不在退役窗口里，会结束控制连接、重新登记，而不是等中继无感地改接。代价是一次重新登记和期望状态重放，与本决策取舍中「F 的判定早于选举结束时，F 中转的 agent 各重连一次」同一类。
      - 前提是回 `stale_session` 的成员领导。被切到少数派的旧 leader 在切断之后还短暂观察到自己领导，入口交给它的数据通道原来直达它的 hub，读节点令牌要等多数派，切断恢复、它已不领导之后才在 3 秒等待之后回 `stale_session`（GWKS-921，leader 被隔离的场景，agent 63 s 没有数据通道）；按本项这会结束 agent 在新 leader 上健康的控制连接。所以同一补充里另有两条：
        - 成员的数据库节点失去多数派、或超过保持期不知道 leader 时（readyz 回 `no_known_leader` 的同一判定，[ADR 0109](0109-member-serving-state.md) 决策 14），它对两条通道的 agent 连接（以及不带 `lane` 的单通道连接）一律立即回 503 `no_known_leader`，不进 hub（`app/member_agent_relay.go` 的 `serveAgentConnect`）。agent 照常退避，经入口落到能服务它的成员上。保持期之内（一次普通的选举）照旧。
        - agent 等数据通道 hello 的那一行回答至多 10 s（`dataLaneAckWait`：3 秒会话等待加一次令牌读取），过时关闭这次连接，按超时结束这次拨号（`reason=timeout`，`stage=wait_registered`），照通常退避重拨，控制连接不动。
        - 剩下的窗口是节点判为失去多数派之前已经进了 hub 的那次拨号：它的等待受 10 s 的界限；若回答已不领导的成员在恢复后回的 `stale_session`，代价是一次重新登记，与上一条同类。界限：这样的拨号只能在切断到旧 leader 因失去多数派下台之间进 hub（约一次选举超时，随档位放大；之后按上一条立即拒绝），agent 又至多等 10 s，所以已不领导的成员回的 `stale_session` 只在切断在这 10 s 之内恢复时才到达 agent，每次切断至多让一个 agent 重新登记一次；切断更久时 agent 在 10 s 时挂断，按退避重拨，控制连接不动。
      - 老 agent（没有本项）照旧：控制连接等 F 第 3 项的下限，或 agent 自己的 keepalive（约 30–40 s）。上限就是第 3 项的下限加重连，@170ms 约 12 s，不在 6 s 之内。
      - 日志：agent 一侧一行 `the server holds no session for this connection; registering again`，之后是通常的 `connection ended`（`reason=stale_session`）与 `reconnecting`。
      - 测试：`hub`，不带标签，真实 agent 连接代码与两个 `AgentRelay`：控制连接经 F 中继，数据通道经 G 转发，切断 F 到 leader，leader 以 `relay_lost` 结束会话后，agent 的数据通道被回 `stale_session`，agent 结束控制连接，经 G 重新登记并挂上数据通道，F 不再持有它的连接，时限为 hello 等待加 1 s 再加余量；master 上节点一直没有会话。`agent/conn`：退役窗口之外的 `stale_session` 让 `Run` 以 `stale_session` 原因返回，不是握手拒绝；窗口里发起的拨号照旧快速重试，窗口之后才结束；503 照旧退避，控制连接不动；hello 10 s 无回答时 agent 挂断，按退避重拨，控制连接不动。`app`（`dqlite` 标签，不打开存储）：节点失去多数派或超过保持期时，两条通道与单通道的 agent 连接都得到 503 `no_known_leader` 且不进 hub，保持期之内照旧。

   取舍：
   - 入口把同一个 agent 的两条连接分给不同成员时（按连接分发），控制连接经 F、数据通道经健康的成员 G，`relay_lost` 也会关闭那条健康的数据通道，上面的推理流得到可重试的 503 而不是跑完。按产品负责人的规则接受：判为「传输已断」时按已断处理。重新考虑的条件：soak 或现场出现入口把一个 agent 的两条连接分给不同成员，并且 `relay_lost` 时它的数据通道仍在回答 ping；那时改为按通道自己的 ping 决定退役还是关闭（第 4 项的检查已经在跑）。
   - 误判的代价：一个健康但 3 s 不回 ping 的中继会话被结束，中继在 250 ms 后以同一会话标识重新接上（`relayAttachRetry`），进行中的隧道得到可重试的 503。
   - leader 被杀死、F 的判定比选举结束早过第 3 项的下限时，F 中转的 agent 各重连一次，而不是由中继无感地接到新的 leader。
   - 慢档位上 F 的判定随档位放大，leader 的 4 s 不放大：leader 先结束会话，新开流的 5 s 等待可能等不到 F 结束中继之后 agent 的重连，得到 503；仍比挂满 30 s 好。
   - 不对直连的 agent 做快速存活检查，直连的退役通道与直连的当前通道也不做（第 7、8 项除外；理由见第 1、4 项）。经成员通道的当前数据通道原来也不单独做（以为它的结局随会话，第 2 项），2026-12-05 的补充（第 6 项，2026-12-06 接受）改为单独做：入口可以把会话与通道分给不同成员，通道断了会话还通；同一天的第 7 项（提议中）在控制连接经成员通道时，对直连的当前数据通道也做，时限 10 s（产品负责人 2026-12-05 决定）；2026-12-07 的第 8 项（产品负责人 2026-12-07 接受，Q14）在控制连接也直连时对直连的当前数据通道也做，时限 3 s。于是集群里每一条当前数据通道（`server_dial` 会话除外）都有检查；直连的会话本身与直连的退役通道仍不做。2026-12-08 起第 7 项被第 8 项取代（GWKS-783，用户选 B）：控制连接经成员通道、数据通道直连时同样是 3 s，只看 pong 与读到的字节。
   - leader 往被切断的 follower 写回应（第 5 项）：路径断开时那条连接上有未确认的数据，keepalive 不发，没有 `TCP_USER_TIMEOUT`，所以 leader 一侧的写与它的处理器挂到路径恢复（follower 已在判定时关掉自己那一端，leader 的重传收到 RST，写立即失败）、内核重传上限（约 15 分钟）或请求自己的期限，取最早的。回应还没开始的请求，客户端在 follower 那边早已得到 503；回应已经开始的流，客户端看到的是截断。代价是 leader 上一个协程与一条连接；挂住的是网关转发的推理回应时，网关的租约与这个实例的在途计数要到处理器返回才释放，期间忙时拒绝把它算作在途，副本的排空（agent 升级、驻留）也要等它，至多等到各自的排空上限。重新考虑的条件：soak 上出现这类连接堆积；那时给成员通道设一个远大于可接受停顿的 `TCP_USER_TIMEOUT`，或在 leader 一侧对写设期限。
   - 判定时关闭全部连接（第 5 项）：在判定为假的时候（leader 两次 2 s 内没有回答探测，而连接其实还通），经这个 follower 的流也被结束，客户端可以重发；ADR 0106 原来为此只关空闲连接。换来的是在途请求不会在已断的路径上挂到客户端超时。

11. **经成员通道到达的会话因连接结束而结束时，leader 不写节点离线（2026-12-05 补充，GWKS-746；产品负责人 2026-12-05 接受方案 A，并要求与实现同一个 PR；第 8 项按同一要求补充）。**

   失败场景（HA 矩阵 S10，滚动升级）：agent 经非 leader 成员 F 接入时，F 的中继（`hub/agent_relay.go`）终结 agent 的连接，自己开一条经成员通道到 leader 的连接，leader 在上面跑这个会话。F 正常停止（升级、重启）时，`AgentRelay.Close` 关掉每条中继，leader 上这些会话以 `session_closed` 结束（F 关闭时 leader 正在写 ctrl 的，是 `ctrl_write_failed`），按决策 2 写离线；agent 几秒内经别的成员（或漂移后的 VIP）重连，节点又写回 online。GWKS-744 的 `stopping`（决策 2 停止一条）只管停止的进程自己持有的会话，F 不持有会话，管不到。这在 [ADR 0074](0074-node-connection-state-from-sessions.md) 2026-12-04 修订的范围内（控制面重启，含成员），是缺陷：不修，S10「滚动升级期间不出现 offline」这条断言过不了。

   leader 分不清这几件事：agent 自己的连接结束时，F 的中继关闭它到 leader 的一端（`relayedAgent.close`）；F 停止时，`AgentRelay.Close` 对每条中继做同一件事；两种情形 leader 看到的都是同一条连接的正常关闭。成员通道被切断时是 `relay_lost`（决策 10），同样说不出 agent 还在不在。

   规则：
   1. **会话记下它是否经成员通道到达。** hub 接受控制连接时，按成员通道给的中继标记（`hub.WithRelayedSessionID`，与决策 10.1 决定是否 ping 的是同一个标记，`hub/websocket.go`）在会话上记一个不变的布尔值。leader 自己进程内的中继（`hub.RelayInProcess`，第 8 项）与直连的 agent 不带这个标记。只在内存里，不新增持久化事实。
   2. **这类会话的以下结束不写离线：** `session_closed`、`ctrl_write_failed`、`relay_lost`。它们说的都是「承载会话的那条连接结束了」，在 leader 上说不出是 agent 走了、入口成员停了，还是成员通道断了。
      - 握手中已登记、随后 `Registered` 写失败的那条出错路径（`hub/hub.go` 里握手出错时的 `deregister`）不另列：写失败时 `writeCtrl` 已经以 `ctrl_write_failed` 结束会话（`hub/session_write.go`），之后的 `End(handshake_failed)` 不生效（第一个原因生效，决策 1），所以它按 `ctrl_write_failed` 落在本项；写超时是 `ctrl_write_timeout`，按第 3 项照写离线。ADR 0074 修订第 1 项把这条路径记作 `handshake_failed`，结局（写离线）相同，原因写错了。
      - 原因本身不变：通道策略、`agent disconnected` 一行与退役日志的 `reason` 仍按决策 2 的行（`session_closed` 与 `ctrl_write_failed` 退役，`relay_lost` 关闭），soak 判定按原因的计数不受影响。`agent disconnected` 一行加 `relayed`（经成员通道到达时为 `true`），排查时能看出这次结束为什么没有写离线。
      - 实现上是 `deregister` 的判断从 `endPolicies[reason].keepNode` 扩为 `Session.keepsNode`：「`keepNode`，或会话经成员通道到达、且原因是上面三个之一」（`hub/session_path.go`），表的通道列不动。
   3. **照写离线的：**
      - `revoked`：凭据或节点没了，与路径无关。
      - `ctrl_write_timeout`：连接还在，对端 30 s 不读 ctrl，状态未知（取舍 T1）。
      - 直连的会话（单机 server、`server_dial`），以及 leader 进程内中继里 agent 自己的连接结束：这时由 leader 自己终结 agent 的连接，会话结束就是 agent 的连接结束；leader 自己停止时是 `stopping`，中继改接时是 `leader_changed`（第 8 项）。2026-12-05 补充：集群里直连与 leader 进程内中继的 `session_closed`、`ctrl_write_failed` 推迟一个重连宽限期再写（决策 12）。
   4. **真正消失的 agent 由过期清扫写离线，界限不变。** `stale_nodes` 只在 leader 上跑（`app/business_workers.go`），每 `StaleCheckInterval`（30 s）把库里 online、`last_seen_at` 早于 `StaleAfter`（90 s）的节点写成离线（`store.MarkStaleOffline`）。agent 每 15 s 一次心跳，leader 收到时按自己的时钟记下（`Session.handleHeartbeat`）。所以经非 leader 成员接入的 agent 真的消失（崩溃、停止、断网、关机）时，离线至迟在它最后一次心跳之后 120 s 写下，即消失之后 75–120 s；今天是会话结束时立即写（决策 3.5 实施后晚约 3 s）。
      - 这段时间就是 ADR 0074 修订第 1 项的窗口，界限相同：节点显示 connecting（库里 online、本进程没有会话，0074 决策 2），部署保持上一次的状态，`ready_replicas` 不计入；网关只在 `last_seen_at` 落在最近 30 s 内时为它等会话（`hub.Reconnecting`），之后回 503；清扫写离线会把 `last_seen_at` 推到清扫时刻，所以清扫之后还有一段 30 s 的等待（今天这一段在断开时）。
      - 副本替换与秩的失联宽限按本进程有无会话与 `last_seen_at` 计时（`controller/node_failover.go`、`planning.NodeLost`、`controller/unit_nodes.go` 的 `offlineGraceRemaining`），而写离线本身会移动 `last_seen_at`（`store.SetNodeState` 同时写 `state` 与 `last_seen_at = now`，`MarkStaleOffline` 经它）。今天这类节点的计时从会话结束起算；按本补充，先从最后一次心跳起算（最多早 15 s），清扫写离线时又被推到清扫时刻，即断开之后 75–120 s。所以副本替换（默认 10 min）与秩的失联宽限最多晚约 120 s 生效；`node_replace_after_sec` 短于清扫的部署可能在清扫之前就按最后一次心跳替换。新副本的节点池要求有会话（`planning/pool.go` 的 `Online`），不受影响。
      - 其他读库里 `state` 的地方在这段时间里把这个节点当作 online：放置与校验（`planning/replica_units.go`、`planning/pd.go`、`deployment/distributed.go`、`deployment/evaluate_nodes.go`、`api/deployments_candidates.go`）、`store/storage_state.go`、`resourceclaim/leases.go`，以及同样按 `last_seen_at` 的 Kubernetes 与 Slurm 离线清扫。这与 ADR 0074 修订第 1 项的窗口是同一件事，只是本补充让它成为经 follower 接入的 agent 消失时的常规路径。
      - SSH 旁路恢复只拉起库里 offline 的节点（`store.NodesNeedingRecovery`），所以对这类节点至多晚同样的时间开始。
      - 换主之后，新 leader 的清扫读到的是旧 leader 记下的心跳。在测得偏差时，偏差超过 ADR 0109 决策 12 的硬上限 30 s 的成员关闭就绪，界限因此最多前后移动 30 s；量不到时成员照常服务、偏差的 leader 只被报告（0109 决策 12），这时没有界限。GWKS-747 把心跳改记数据库时间之后不再移动。
   5. **各种情形的结果：**
      - 入口成员正常停止、崩溃或被杀，或成员通道被切断，agent 几秒内经别的成员重连：库里一直是 online，新会话的 `register` 照常写在线。没有离线写与它竞争，决策 3.5 的两个竞争在这类会话上都不存在。
      - agent 与入口成员一起消失：清扫写离线，界限同第 4 项。
      - 只有 agent 与入口成员之间断开：F 在它与 agent 之间的 yamux keepalive 判死之后才结束中继（约 40 s），leader 不写，清扫照第 4 项写。
      - 分区，agent 只到得了 F、F 到不了 leader：leader 以 `relay_lost` 结束、不写；agent 回不来，清扫照第 4 项写。
      - agent 自己重启（agent 升级、`systemctl restart`）且经 F 接入：今天闪一次离线，此后不闪。经 leader 接入的，离线推迟一个重连宽限期，期间重连回来就不写（决策 12）。
      - 换主时中继先于旧 leader 观察到换主（决策 3.3）：旧 leader 上经成员通道到达的会话以 `session_closed` 结束，不写（第 2 项）；旧 leader 进程内中继的会话以 `leader_changed` 结束，不写（第 8 项）。
   6. **S10 可以断言的。** 滚动升级期间，三个成员的存储里都没有写过任何节点的离线；任何成员上的节点读取不出现 offline（可以是 connecting），部署读取不出现 `offline`。带迁移与表结构不变的两种滚动都一样。前提有两条：
      - 升级的起点版本已含本补充与 GWKS-744。滚动先停 follower，作判断的 leader 这时还跑着起点版本（leader 最后升级），所以从不含它的版本升上来的那一次滚动不在保证之内。
      - 每个 agent 在最后一次心跳之后 90 s 内重新登记（即断开之后 75 s 内）。经入口重连到别的成员只要几秒；只认一个成员地址、要等这个成员回来的 agent 不在保证之内。S10 记下每个节点「最后一次心跳到重新登记」的时长，超过时把失败归到它。换主之后这 90 s 按两台的时钟偏差缩短或延长（第 4 项）。

      直连 leader 的 agent（集群里经 leader 进程内的中继）不另设前提，两种停止 leader 的方式先后不同，结局相同：
      - 普通的正常停止，以及带待执行迁移的集群升级（`cluster upgrade` 本身此时不交接，原样替换 leader）：标记在 Run 的 ctx 结束时最先发生（`app/joined_material_lifecycle.go` 的 `cancelAfter`），数据库进程在 Run 返回之后才随 `Database.Close` 停止，leader 在那时才把领导权交出（`Database.Close` 在中断数据库进程之前请本成员的节点把领导权交给它挑的投票成员（有日志已追上的就挑这样的），最多等最长的选举计时，至少 1 秒，没交成就照常停止，见 [控制面集群](../explanation/control-plane-cluster.md#边界) 的停止一条；2026-12-07 补充，GWKS-765）。会话以 `stopping` 结束。
      - 表结构不变的集群升级：`cluster upgrade` 在替换 leader 之前先请一个已替换的成员取得领导权（企业版的升级命令，交接一步在 `swap` 之前），旧 leader 此时还在照常运行、没有标记。会话由领导处理器的 `DropSessions` 或中继改接（每 250 ms 复查目标，`hub/agent_relay.go` 的 `relayTargetRecheck`）结束，两者都是 `leader_changed`（第 8 项）。
   7. **可选的后续，不在本补充内：agent 离开时由 F 告诉 leader。** 第 4 项的 75–120 s 若不可接受，可以让 F 的中继在 agent 自己的连接结束时（`relayedAgent.run` 看到 `agent.CloseChan()`），先在到 leader 的 ctrl 流上写一行「agent 已离开」再关闭，leader 据此立即写离线。方向是失败安全的：这一行丢了（F 崩溃、先后不对、旧版本的 F）只是退回到过期清扫，所以不要确认、不要先后保证；旧版本的 leader 不认识这一行，按未知消息忽略（`Session.handle` 的 `default`，只记 debug）。也可以不加消息，让 F 以一个专用的 WebSocket 关闭码关闭它到 leader 的一端：关闭帧排在同一条连接的全部数据之后，leader 从读错误里取出。leader 一侧据此写离线时，与 agent 经 G 在几毫秒后重新登记竞争，这是决策 3.5 的同一 leader 竞争，所以这次写要走决策 3.5 的待写记录。代价是成员内部多一种 ctrl 消息或关闭码，agent 协议不变。与「不采用的方案」中的 B 方向相反：B 要证明「成员在停止」才能不写，证明不了就写；这一条要证明「agent 走了」才写，证明不了就不写。

   8. **leader 进程内的中继改接时，本地会话以 `leader_changed` 结束（2026-12-05 补充，与本决策同一个 PR）。** 集群里经入口接到 leader 的 agent，由 leader 自己的中继在进程内接到本成员的 hub：`hub.RelayInProcess` 开一对管道、在另一端跑会话，取代 app 原来直接调的 `ServeRelayedConn`（已去掉，测试夹具同样改用 `RelayInProcess`）。中继观察到另一个成员领导时（`relayedAgent.serveEnd` 看到目标变了），先在这条连接上记下「已改接」（`MoveAway`），再关闭它；hub 上这个会话随后因连接结束给出的 `session_closed`、`ctrl_write_failed`、`handshake_failed` 改记为 `leader_changed`。转换与 `stopping` 在 `End` 的同一处，进程停止时 `stopping` 优先。按决策 2 的 `leader_changed` 一行：不写离线，声明能力的数据通道退役，评测明细按 `NodeLeft` 交给新的 leader（ADR 0118 决策 5）。
      - 它与领导处理器的 `DropSessions` 说的是同一件事（本成员不再领导），谁先到结局都一样：决策 3.3 的「结局不依赖先后」对离线写也成立了。改接以前，中继先到时会话以 `session_closed` 结束并写离线，ADR 0074 修订验证里的三成员换主测试因此只能记录、不能断言。
      - 不记「已改接」的关闭照旧：agent 自己的连接结束、中继随之关闭时，按 `session_closed` 写离线（2026-12-05 补充：推迟一个重连宽限期，期间 agent 经别的成员重新登记就不写，决策 12；agent 真的走了时离线晚一个宽限期写下）；中继在停止时关闭（`AgentRelay.Close`）是进程停止，会话为 `stopping`。
      - 对这一种为什么不需要决策 3.5：3.5 要消掉的跨成员竞争，是旧 leader 在自己还不知道换主时写离线。改接只在本成员的中继已经观察到另一个成员领导之后才发生，改接造成的结束于是带着这个事实，不写。经成员通道到达的会话由第 2 项不写。所以滚动升级与换主的正常路径上不再有离线写，3.5 剩下要管的是第 3.5 项写明的几种，不在 S10 的路径上。
      - 只在内存里：一个按连接的原子布尔值，记在会话的 `sessionPath` 上（`hub/session_path.go`），不新增持久化事实，不改线格式。

12. **集群里不经成员通道到达的会话因连接结束而结束时，离线写推迟一个重连宽限期，期间重新登记就不写；决策 3.5 的待写记录由本决策落实（2026-12-05 补充，GWKS-786；产品负责人 2026-12-06 接受，已实施）。**

   失败场景（HA 矩阵 S20，切断 agent 与 leader 之间的网络，slow-storage@170ms）：agent 经入口直接接到 leader，在集群里由 leader 进程内的中继接到本成员的 hub（决策 11.8）。切断后 34–40 s，leader 一侧的 yamux keepalive 判定连接已死，会话以 `session_closed` 结束，按决策 11.8 第三点立即写离线。agent 0.8–7.9 s 后经入口在另一个成员上重新登记（经成员通道中继回同一个 leader），节点又写回 online。这几秒里控制台把节点显示为 offline 或 connecting，自动化与告警按离线判断，而节点上的实例与引擎容器都没动。决策 3.5 的待写记录（尚未实施）管不到这件事：它等的是「结束之后开始的观察」，正常时约 1 s、至多 Stretch(3 s)，要消掉的是两次写的先后，不是重连。

   leader 在这一刻知道的只是「这条连接结束了」，与决策 11 经成员通道到达的会话一样，说不出 agent 还在不在。不同的是，直接接到 leader 的 agent 真的消失（崩溃、断网、关机）是常见情形，它的实例要尽快转移，所以不像决策 11 那样交给过期清扫（75–120 s，见「不采用的方案」），而是只推迟 agent 正常重连所需的时间。

   规则：
   1. **期限。** 表中「写节点离线」为决策 3.5 的会话出表时，一律放一条待写记录（第 3 项），由记录的期限决定何时写：
      - 集群里，不经成员通道、也不是 `server_dial` 的会话（直连，与 leader 进程内的中继）以 `session_closed` 或 `ctrl_write_failed` 结束：期限是结束时刻加宽限期（第 2 项）。握手中已登记、`Registered` 写失败的路径按 `ctrl_write_failed` 落在这里（决策 11.2 第一点）。
      - 集群里的其余几种：`revoked`（凭据或节点没了）、`ctrl_write_timeout`（连接还在、对端 30 s 不读 ctrl，取舍 T1）与 `server_dial` 会话的结束（它的重连由 server 的重拨决定，决策 3.6，与 agent 的节奏无关）：期限是结束时刻，不等宽限期。
      - 单机 server：期限是结束时刻，会话自己的协程在出表时认领并立即写（单机不等观察，决策 3.5），与今天的时刻相同，只是多了与重新登记的互斥。agent 只能回到同一个进程，ADR 0074 的行为不变。
      - 不服务成员通道的集群成员（没有记下的通道身份或没有注册包，与 ADR 0109 决策 14 的就绪读取器同一个条件），与单机 server 相同（2026-12-09 补充，GWKS-981）：它不开成员通道，leader 观察随成员通道的服务启动、在它上面从不运行，第 6 项等的观察永远不会来；没有成员通道也就没有经别的成员中继回来的重连，宽限期要等的那件事不存在。所以它的 hub 不开宽限期，结束时刻就写。补充之前每个成员都开了宽限期，这类成员上到期的记录全部在 Stretch(3 s) 之后被当作「不再领导」丢掉，真正消失的 agent 一直是 online，直到过期清扫。
      - 不写离线的照旧：`leader_changed`、`stopping`、`session_replaced`、从未登记的 `handshake_failed`，以及决策 11 中经成员通道到达的会话。它们不放记录。
   2. **宽限期是 `laneKeepAliveInterval + Stretch(10 s)`**：标准档与 `slow-storage` 档 20 s，@170ms 档 44 s。两部分：
      - **两端判死的时间差**，不随档位变化。agent 与 server 的 ctrl yamux 配置相同（`KeepAliveInterval` 10 s、`ConnectionWriteTimeout` 30 s，`internal/server/hub/yamux.go`、`internal/agent/conn/yamux.go`）：ping 在最后收到一帧或上一次 ping 结束之后 10 s 发出（`extendKeepalive` 在每收到一帧时重置定时器），回答至多等 30 s，所以网络断开后两端各自在 30–40 s 内判死，彼此独立，相差不到一个 `KeepAliveInterval`。leader 先判死时，agent 还要再过这么久才开始重连；关闭连接的消息到不了 agent。
      - **agent 的重连节奏与重新登记**（`internal/agent/app/reconnect_policy.go`），随档位放大。服务满 10 s 的会话结束后，第一次重连在 [0, 1 s) 内随机；没有得到控制面回答时，按近期丢失的序列 1、2、4 s（各取上半段，封顶 5 s）再试，到第三次重试的等待合计至多 1 + 1 + 2 + 4 = 8 s，再加经入口与中继成员重新登记的时间（握手与 `register` 的在线写，标准档约 1–2 s），取 10 s。登记要写库，所以这一部分随存储档位放大（`storagetier.StretchFor`，与成员的其他界限同一个倍数）。
      - S20 测到的 0.8–7.9 s 主要是第一部分（两端判死的先后），在界内。不在界内的：一次连接挂满 15 s 的拨号超时（入口把包黑洞掉），或 agent 的退避已经到了 30 s 一档（不在近期丢失的窗口内）。这时离线在期限到时写下，agent 回来时 `register` 照常写在线，与今天相同。
   3. **记录（取代决策 3.5 在 `h.mu` 下的 `pendingOffline`，同一种事实只有这一张表）。** hub 上一个具名类型 `offlineGrace`，自带锁，按节点 UUID 至多一条 `{owner *Session, endedAt, deadline, observedBefore, fenced, writing, done}`。锁序是 `h.mu` → `offlineGrace` 的锁，锁内不做 I/O。会话在出表的那一次 `h.mu` 内放入自己的记录（只在表里还是自己时），所以 `register` 不会落在出表与放记录之间。所有者放锁之后照旧 `fenceReports`，完成后才置上 `fenced`；扫描只认领已置上的记录（单机由所有者在 `fenceReports` 之后自己写），所以已通过校验、还在途中的报告写（状态上报会写在线）总在离线写之前落下，与今天 `deregister` 的先后相同。`register` 不看 `fenced`，照常取消。同一节点较新的结束替换较旧的、还没开始写的记录；节点同一时刻只有一个会话，条数不超过节点数。`Forget(uuid)` 与 `ForgetAll()` 只动内存，不删已在写的记录（它们的 `done` 由认领者关闭）。记录只在内存里，不新增持久化事实。
   4. **重新登记取消或等待（决策 3.5 的互斥）。** `register` 在把会话放进表的那一次 `h.mu` 内取出这个节点的记录：还没开始写的，删掉（取消）；已经在写的，放锁后等它的 `done`，再写在线。所以同一 leader 上的重连不论先后，在线写总在离线写之后。等待的上限是一个批量写事务（第 5 项，一批至多 `nodeQueueBatchMax` 个节点）；这段时间这个握手还没发出 `Registered`。
      - 取消只来自 agent 自己的重新登记。leader 进程内的中继（决策 11.8）在 agent 的连接结束之后不再把它接回：中继结束到本 hub 的会话，同时它的服务循环被唤醒，这时如果不先看 agent 是否已经走了，循环会用同一个 `session_id` 再开一次会话、重放 agent 的 hello。于是本 hub 为一个已经不在的 agent 登记：记录被取消，节点写回在线，期望状态重放给没有人的连接；agent 自己的会话如果还在表里，则以 `session_replaced` 结束、不放记录。这个空会话随即结束时才重新放记录，结束时刻晚了这一段，`last_seen_at` 也跟着晚。所以中继在打开会话之前、以及接上之后放进 `current` 之前，各看一次 agent 是否已经结束，已经结束就不接（2026-12-05 实现时在 hub 用例里看到 `session_replaced`，查明是这条路径）。
   5. **出表时记下结束时刻；到期由一个协程按批写，不为每个会话开定时器。**
      - 放记录时把 `endedAt` 交给已有的心跳队列（`touchQ`，按节点合并、`TouchNodesAt` 一个事务批量写，不发节点事件），所以宽限期内库里的 `last_seen_at` 是结束时刻，与今天出表时 `SetNodeState` 写下的时刻相同：副本替换与秩的失联宽限（`planning.NodeLost`、`offlineGraceRemaining`）、网关为它等会话（`hub.Reconnecting`，`last_seen_at` 在 30 s 内）与过期清扫都从结束时刻起算，与今天相同。观察照常回答时，宽限期加到期之后的一次观察，在最慢的档位（`storagetier.MaxLatency` 200 ms：10 + 40 s，再加一次观察约 Stretch(3 s) = 12 s，约 63 s）也短于过期清扫的 `StaleAfter`（90 s），清扫不会抢先。观察一直没有回答时记录继续等（第 6 项，2026-12-09 补充），清扫可以先写下离线；之后记录若再写，写的是同样的离线、`last_seen_at` 同样是结束时刻，结果不变。心跳队列是异步落库的：`register` 取出记录时一并丢掉这个节点在队列里尚未落库的结束时刻（`touchQ.forget`），所以同一成员上 `last_seen_at` 不会被晚到的结束时刻拉回；旧 leader 的队列晚于新 leader 的登记落库时，`last_seen_at` 会往回退几秒，到下一次心跳（15 s）为止，无害。
      - hub 的节点队列协程（`RunNodeQueues`）里多一个每秒一次的扫描：在锁内认领到期、且满足第 6 项的记录（置 `writing`），放锁后在一个写事务里把它们写成离线，`last_seen_at` 写各自的 `endedAt`（store 加一个按节点列表、带时刻的离线写；2026-12-18 补充，GWKS-1012：在事务内先读候选行的 `last_seen_at`，跳过库里 `last_seen_at` 已严格晚于 `endedAt` 的节点，只为实际改写的节点发布离线事件）。逐个节点照常发布节点事件；写完在锁内删掉记录、关闭 `done`。认领时表里已有这个节点的会话的，不写、删掉。写失败时记一行警告并丢掉记录：agent 回来时照常写在线，不回来的由过期清扫写下。
   6. **集群里只在「到期之后开始的观察」看到自己领导时才写**（把决策 3.5 的「结束之后开始的观察」移到期限之后；`DropSessions` 不再参与）：
      - 记录到期后第一次扫描时记下 `observedBefore = observationsStarted()`。此后的扫描在成员的 leader 观察里看到一次序号大于它、且 leader 是本成员的成功观察时才认领；看到另一个成员领导时丢掉记录、不写，这个节点归新的 leader，真正消失的 agent 由过期清扫写下（决策 11.4）。到期之后一直没有回答的观察，说明不了谁在领导，不等于看到别人领导：记录继续等（2026-12-09 补充，GWKS-981；此前是 Stretch(3 s) 内没有这样的观察就丢掉）。等待的终点是一次回答（自己领导就写，别人领导就丢）、agent 的重新登记，或业务代际停止时的 `ForgetAll()`；观察长期失败的成员，资格确认随之过期、代际停止，记录随之清掉，过期清扫仍是兜底。每个节点至多一条记录，等待不增加内存的上界。
      - 观察序号由 app 以两个只读函数传入：`observationsStarted() uint64` 与「最近一次成功观察的序号、它的 leader 是否是本成员」。今天由成员的 leader 观察（`app/member_forward.go` 的 `observeLeaderOnce`，每次尝试开始时取号）提供；ADR 0109 的所有者落地后改由它的快照提供（R13），本决策对 R13 的要求与决策 3.5 相同。只在内存里。
      - 业务代际停止（`StopSessions`）时 `ForgetAll()`：节点此后归下一个进程或新的 leader。
      - 剩下的窗口：一次看到自己领导的观察回答之后、离线写提交之前恰好换主，新 leader 上的 `register` 又抢在这次写之前写了在线。这与决策 3.5 剩下的窗口同类，由新 leader 上的首次状态上报纠正（状态上报写在线，`store/node_status.go`）。
      - 等待的终点与剩下的窗口（2026-12-09 补充，GWKS-981；2026-12-18 收紧，GWKS-1012）：本成员的观察长期失败、又仍有有效的资格确认（观察单次超时 2 s 不随档位放大，资格续期随档位放大，两者不严格同步）时，代际不停止，记录一直等。GWKS-981 原先接受了一个罕见窗口：其间 leader 换到别的成员、agent 经它重新登记，之后 leader 又回到本成员、而 agent 的会话还没回到本成员时，本成员下一次看到自己领导的观察会无条件写下这条旧记录，把节点写成 offline 并把 `last_seen_at` 退回到当初的结束时刻。GWKS-1012 以两道防线收紧这个窗口：（1）纯内存本地领导状态（`cluster.Database.LocalLeadership` → `store.Store.DatabaseLocalLeadership` → `hub.ReconnectGraceConfig.LocalLeadership`）：放记录时记下本成员数据库节点当前的失主序号 `LossSeq`（由角色记录与本地节点查询在内存中维护，无网络/SQL I/O）；一旦本成员的数据库节点失去 leader（即使在下一次扫描或观察恢复前又重新成为 leader），`LossSeq` 递增，扫描立即丢掉旧记录且不发写库，并在记录到期时于本节点已知不再领导时同样丢弃；（2）`SetNodesOfflineAt` 条件写：在写事务内先按候选 `uuid` 读出 `last_seen_at` 并在 Go 中以 `time.Time` 比较瞬时（跨 SQLite 与 dqlite 均不受时区和格式影响），只覆盖 `last_seen_at` 为空或不晚于 `endedAt` 的行，跳过的节点保持原状态与更新的 `last_seen_at`、不发布离线事件。两道防线共同关闭上述窗口，并同时挡住「看到自己领导之后、离线写提交之前新 leader 已写入更晚的 `last_seen_at`」的竞态（前提是新 leader 写下的 `last_seen_at` 晚于 `endedAt`；若因两台主机时钟偏差导致新 leader 写下的时间反而不晚于旧 `endedAt`，仍由新 leader 的首次状态上报纠正）。单成员的 runtime 没有业务代际，记录只会等到观察回答自己领导；那里没有别的成员可以登记，不受上面这个窗口影响。成员通道的服务在运行中出错停止时（`ServeMemberSessions` 返回，leader 观察随之停），宽限期仍开着，记录等到 `ForgetAll`、本地失主或重新登记，节点由过期清扫写下，与旧规则下的结局相同，只多占每节点至多一条的内存；就绪读取器在同一路径上一同停止，是 ADR 0109 决策 14 已有的情形。
   7. **其他照旧。** 出表时各队列的 `forget`、`fenceReports`、`onNodeGone` 与 `NodeLeft` 照做（只动本进程内存，或不涉及节点状态）；`agent disconnected` 一行不变。宽限期内节点在库里是 online、本进程没有它的会话，读取显示 connecting（ADR 0074 决策 2）；部署保持上一次的状态。
   8. **可观察。** 推迟之后实际写入离线的节点记一行 `node written offline after the reconnect grace`（`node`、`ended_at`、`grace`），因库里 `last_seen_at` 已更新而被条件写跳过的记一行 `offline write skipped: node has newer last_seen_at`（`node`、`ended_at`），因观察到另一个成员领导或本成员的数据库节点失去领导而丢掉的记一行 `offline write dropped: this member no longer leads`（2026-12-09 补充：没有回答的观察不丢记录；2026-12-18 补充：包含本成员数据库节点失去领导时的丢弃与条件写跳过的日志，见第 6 项）。被重新登记取消的不记：每次正常重连都会发生。
   9. **S20 可以断言的。** agent 在宽限期内重新登记时，库里没有写过这个节点的离线，节点读取不出现 offline（可以是 connecting，与决策 11.6 对 S10 的写法相同）；agent 不回来时，离线在结束之后「宽限期」到「宽限期 + 1 s + 一次观察」之间写下。S20 c 今天把 connecting 也判为失败，按本项改判是判定规则的改变：由 HA 矩阵的负责人在本 ADR 合入之后，在 harness 里单独一个提交改，写明放宽了什么（connecting 不再算失败）、为什么（本项与决策 11.6）、什么条件下收回（无）。

## 不做的事

- ADR 0096 列出的都不变：成员进程停止、VIP 漂移时旧 TCP 上的流、控制面那一端的流、跨进程在途计数。
- 入口成员丢失时的零间隔（GWKS-631 留下的架构取舍）。
- 新 leader 上 `none` 窗口不在本 ADR 缩短（决策 4）。
- 按会话身份做条件写的离线标记（需要新的持久化事实；决策 3.5 用内存记录代替）。
- 单机 server 与 `server_dial` 会话的当前数据通道的快速存活检查（决策 10.8 只在集群成员上、只对经公开监听挂上的通道做）：单机 server 上同一个静默切断照旧由 keepalive 判断，请求挂约 30–40 s。这是本补充对范围的理解，不是产品负责人的决定：产品负责人 2026-12-07 决定的是三成员集群里 agent 两端都直连的那几种切断；`server_dial` 节点的网络切断另有自己的场景与上界，单机 server 没有「转发时 5 s、直连时 37 s」的对比。要扩展时另行决定。

## 不采用的方案

- **把从未开出的请求转给新 leader，而不是回 503（2026-12-03 补充，2026-12-03 已接受：不采用）。** 让位的成员已经接纳、但还没在任何地方开出的推理请求，可以经成员通道再转一次给新 leader，客户端看到的是一次慢一些的成功而不是 503。要做到它需要：
  - 证明这个请求「从未开出」：没有开出隧道流，也没有一个字节送到引擎；在流头写出之后可能失败的每一条路径上（流被 reset、流头已写但没有回答）都要成立。分错一次就会让一次推理完成两次，按两次计费，或者一次工具调用执行两次。
  - 在隧道开出之前把请求体留在内存里；带图片或长提示的请求体在最忙的路径上逐请求占内存，不在上限内的就不能转。
  - 两跳：从 follower 转到旧 leader 的请求会再从旧 leader 转到新 leader，经过两次成员通道、两次准入，计量只能算一次。
  - 改动 ADR 0024（数据通道失败时不在同一条路上重发）、ADR 0109 决策 3（既不是 leader、也不是有通道的 follower 的成员要「转发」）与 `control-plane-cluster.md` 的「边界」，要单独的 ADR。

  决策 3.2 末项与 0109 决策 1 末段已经去掉了 8–10 s 的悬挂，代价只是一次可重试的 503，不改任何已有的规则。重新考虑的条件：本补充落地后，在 `slow-storage@100ms` 的选举超时下重跑三成员 soak，「杀掉一个 follower」这一类故障仍超出预算，并且产品负责人要求推理请求不经客户端重发就挺过一次 leader 变化。

以下几项是决策 9（2026-12-03 补充，GWKS-661）考虑过而不采用的做法：

- **保持现状（GWKS-661 的选项 a）。** 旧 leader 排空的节点状态、存储状态与实例报告会盖掉新 leader 已写的更新事实：节点的卡与镜像清单回到旧的一份，直到下一次周期上报；存储列表回到旧的一份，直到下一次变化；实例行回到旧的阶段，副本不再接流量。这几种都能不加字段地处理（决策 9 的表），没有理由保留。
- **结束之后一律丢弃（ADR 0110 评审 B8）。** 评测状态也经 `applyCurrent` 写入：agent 只在发送本身失败时重新排队、只在新连接的 `Bind` 里重放，经中继的迁移没有 `Bind`，`SetDesiredFull` 不重发已发过的点。丢弃就是永久丢掉点位、样本与终态，违反[评测信息与报告规范](../dev/benchmark-reporting-standard.md)的「执行结果与完整性」与数量对账；丢掉终态还会让 agent 在下一次回放时把整个评测重跑一遍（G7）。实例与模型文件的终态同理，是不会重发的事件。
- **按种类的序号做排序守卫（GWKS-661 的选项 c）。** agent 的每种报告带一个单调序号，库里为每个对象记下已写到的序号：新的线上字段、新的持久化列与迁移，还要处理混合版本里不带序号的旧 agent。决策 9 用已有的列加「本会话上一份写了什么」做比较交换，再加重发证明，覆盖了所有种类，只剩「没有上一份」与 ABA（G1、G4–G6）；按开发规约不新增数据结构。若这些缺口在 soak 里出现，再以单独的 ADR 为其中最小的一种（实例）加序号。
- **按会话身份条件写入。** 在节点行上持久化当前会话 id，报告只在 id 相符时写。这是新的持久化事实，理由与「不做的事」最后一条（离线标记不按会话身份条件写）相同；它也回答不了事件类该不该写。
- **按 `holdsSessions()` 判断，而不按会话的结束记录。** 中继先改接时旧会话以 `session_closed` 结束，那时 `holdsSessions()` 仍为真（决策 3.5 的跨成员竞争），最常见的一种因此被漏掉；结束记录对每个结束原因都成立，也不依赖 0109 观察的时机。
- **以读循环退出作为 `session_closed` 的结束时刻（初稿的做法，评审 r1 B3）。** 读循环在有序队列满时阻塞在 `push`，慢存储上可能很久不退出，期间合并队列与有序工作者照常按「未结束」写入；连接关闭是已有的事实（`ysess.CloseChan()`），中继改接、agent 断开时立即发生。
- **只把规则用于仍在表里的会话，同一成员上被替换的会话照旧被表的检查拒绝、另立单号（评审 r1 B5 的选项 b）。** 那样被替换的会话剩下的评测状态与终态转换会丢，与「事件类从不丢弃」矛盾；单机 server 上任何一次比排空更快的重连、合并的「失去又夺回」之后同一成员上的重新登记，都会碰到。事件类跳过表的检查是安全的：store 的守卫按节点归属与已有事实排序，hub 里的内存副作用已逐一排除（决策 9 决策点最后两项）。唯一的代价是 G9 扩大到这类会话，按产品负责人授权的规则列为缺口，另立单号 GWKS-692 修。
- **复用 `q.last` 作为「上一份」。** 它只为进度合并维护，全量路径的任务会删掉它（`hub/session_report_queue.go:84`），而且在入队时记，被原地替换的进度从未写过；改它会改合并语义。
- **在 `End` 的同步部分里先排空。** 同步部分只关连接与通道、不做存储读写（决策 1），否则一次边沿要对 N 个会话串行做 N 组写事务；排空写下的仍是同一批旧报告，问题不变。
- **比较服务端写下的时间（`last_seen_at`、`updated_at` 等），或按 agent 的 `observed_at_unix_ms` 比先后。** 前者是写入成员的时钟，旧 leader 与新 leader 在不同主机上，决策 3.5 已因同样的理由不比时钟；后者是 agent 的墙上时钟，回拨时较新的观察会被当成较旧。决策 9 只比相等。
- **让 agent 周期重发实例状态，使「没有上一份」也能靠重发关掉（暂不采用）。** 这改变 agent 的上报行为；按 3000 个实例每 60 s 一次，单写者上多约 50 个写事务每秒。G1 在 soak 里出现时再议，与上一条的序号方案一起比较。

以下几项是决策 10.7（2026-12-05 补充，GWKS-783）考虑过而不采用的做法（2026-12-08 第 7 项被第 8 项取代，其中「3 s」一条以第 8 项的信号由此采用，用户 2026-12-08 选 B）：

- **3 s，与第 6 项相同。** 切断时中断约 4.5 s，比 10 s 短约 7 s。不采用（产品负责人 2026-12-05 选 10 s）：这条连接就是 agent 自己的广域网，agent 的上行或下行被同一主机上别的流量占满几秒、而这条通道自己没有在传数据时，确认、零窗口回答与 pong 都排在别人的数据后面，健康的通道被关闭：上面回应还没开始的请求得到可重试的 503，正在等第一个字节的非流式长生成被截断、由客户端重试，拥塞持续时反复发生。
- **不做，仍只靠 keepalive。** 这就是 S20 的 35–40 s 中断：控制连接还通，会话不结束，agent 不知道要重拨。

以下几项是决策 10.8（2026-12-07 补充，GWKS-820）考虑过而不采用的做法：

- **以会话的 keepalive 为界（产品负责人 2026-12-07 没有选的选项 B）。** 两端都直连的切断照旧挂约 35–40 s，矩阵卡片把这一形态的上界改为保活时限。不采用（产品负责人 2026-12-07 选 A）：同一个切断，经成员通道时 5 s 内回答、直连时挂到 37 s，对用户看不出区别；agent 连到哪个成员由入口决定，用户控制不了；上界还随保活参数变化。
- **10 s，与第 7 项相同。** 切断之后至多 11.5 s 才关闭，期间开出的请求挂到关闭，不满足 W = 5 s。
- **与第 6、7 项一样把对端内核的确认与零窗口回答算作信号。** agent 进程停住时不误判，但入口是四层或七层代理时对端是入口，agent 到入口那一段被切断（S23 的形态，测试集群的入口就是这样）时入口照常确认，请求照旧挂到 keepalive，不满足 W。产品负责人 2026-12-07 选择只看 pong 与读到的字节，接受 agent 停住时通道被关闭的代价。
- **保留内核的确认，另把「入口在客户端一侧断开后约 3 s 内关闭它到 server 的连接」写成部署要求。** 取决于每个现场入口的配置，没配好时退回 keepalive，server 自己无法检查；产品负责人 2026-12-07 没有选。
- **代理入口后面的这一形态以 keepalive 为界。** 同一个切断，入口是地址转换时 5 s、是代理时约 37 s；产品负责人 2026-12-07 没有选。
- **判为不通时也结束会话。** 两者同断时会话本来就会由 keepalive 结束；只断了通道这条连接时，结束会话违背 ADR 0024（数据通道是会话的子资源、独立重连），理由同第 6 项。

以下几项是决策 11（2026-12-05 补充，GWKS-746）考虑过而不采用的做法：

- **B：停止的成员先通知 leader，leader 按 `stopping` 结束这些会话。** F 在 `AgentRelay.Close` 之前告诉 leader 它中继的哪些会话要因停止而结束。好处是 agent 真的消失时仍立即写离线。不采用，因为：
  - 只覆盖正常停止。成员崩溃、被 kill、主机掉电、成员通道被切断时没有通知，这些节点照样闪一次离线，而这几种同样是 agent 好好的、几秒内会经别的成员回来的情形；决策 11 对它们一样成立。
  - 要新的成员通道消息，还要先后保证。通知走会话自己的 ctrl 流时，同一条流上先写通知、后关闭，流本身保证先后；但 leader 读到通知之前，别的结束可能先到：leader 写 ctrl 失败（`ctrl_write_failed`），或连接关闭本身（决策 9 以连接关闭为结束时刻，读循环可能卡在满队列上，通知还在缓冲里没被读）。所以 F 要等 leader 确认之后才关闭，确认要有上限，1000 个会话就是 1000 个往返；改成一条带会话清单的成员级请求，单通道的中继会话没有会话标识，要按节点认。更便宜的做法是以专用的 WebSocket 关闭码关闭每条中继：关闭帧排在同一条连接的全部数据之后，不要新消息、不要确认，leader 从连接的读错误里取出；它把成本降下来，但仍只覆盖正常停止（上一条），失败方向也照旧（下一条）。
  - 失败的方向不安全：通知丢了（超时、先后不对、F 在发完之前崩溃），结果是写离线，就是今天的缺陷。决策 11.7 的反方向通知丢了只是退回到过期清扫。
- **所有会话的 `session_closed` 都不写离线（含直连与单机 server）。** server 自己终结 agent 的连接时，结束就是 agent 走了（自己停止时是 `stopping`），没有理由把它们推迟到过期清扫。
- **缩短无会话节点的清扫界限**（例如 leader 上没有它的会话、`last_seen_at` 早于 30 s 就写离线，补回决策 11.4 推迟的时间）：同一条规则也作用于换主与控制面重启之后的窗口，带迁移的升级、慢档位上的重连都可能超过 30 s，于是又出现 ADR 0074 修订要消除的离线。它改的是 0074 修订的界限，要单独决定。
- **按 F 的成员状态判断。** leader 不探测 follower（决策 10.1），成员重启也不改变成员列表，leader 在会话结束的时刻没有一个能说明「F 正在停止」的已有事实。

以下几项是决策 12（2026-12-05 补充，GWKS-786）考虑过而不采用的做法：

- **A：集群里直连会话的 `session_closed`、`ctrl_write_failed` 也不写离线，与决策 11 一样交给过期清扫。** 代码只是 `keepsNode` 多一个条件。代价是一个直接接到 leader、真的死掉的 agent，节点显示 connecting 75–120 s 而不是在结束后不久显示 offline；清扫写离线时把 `last_seen_at` 推到清扫时刻（决策 11.4），副本替换与秩的失联宽限要从那时才开始计，实例的转移因此晚一分钟以上；放置与校验在这段时间里还把它当作 online，SSH 旁路恢复也晚同样的时间。这是最常见的掉线情形（leader 自己的直连 agent），为了遮住 1–8 s 的显示抖动不值得。
- **只把决策 3.5 的观察等待上限加长。** 3.5 等的是观察，与 agent 什么时候回来无关；上限加长后同样是猜的数，而且等待放在会话自己的协程里，`StopSessions` 要等它。
- **宽限期只按 agent 的重连节奏取 `Stretch(10 s)`。** 漏掉两端判死的时间差（至多一个 `KeepAliveInterval`，不随档位变化）：S20 的 0.8–7.9 s 主要就是它，在标准档与 `slow-storage` 档上仍会有一部分改接闪离线。
- **每个结束的会话一个定时器。** 一个入口故障可能让上千个会话同时结束，每个一个定时器、到期时各一个写事务；按秒扫描一次、一个事务写一批，与规模规则一致。
- **宽限期内不动 `last_seen_at`。** 库里会停在最后一次心跳，S20 式的断开里比结束早 34–55 s：副本替换与秩的失联宽限比今天早开始，网关不再为它等会话（`hub.Reconnecting` 要求 `last_seen_at` 在 30 s 内）。出表时经心跳队列记下结束时刻，计时与今天相同。
- **单机与集群用两张表**（单机沿用 3.5 在 `h.mu` 下的 `pendingOffline`，集群另开 `offlineGrace`）：同一个键、同一种事实两张并行的表，违背 ADR 0066；单机只是期限为结束时刻的同一种记录。

## 取舍

T1–T5 都由产品负责人在 2026-12-02 逐条决定，T6 在 2026-12-05 决定，T7 在 2026-12-07 决定，结果写在每一条里。

- **T1 写 ctrl 失败时退役还是关闭：** 产品负责人 2026-12-02 决定，流已关闭（`ctrl_write_failed`）退役，30 s 写超时（`ctrl_write_timeout`）关闭。流已关闭是 655 那一类：agent 在中继后面好好的，只是这一端被拆了，退役让推理流跑完。写超时说明 agent 30 秒没读 ctrl，处于不明状态；退役会让它上面的 `tunnel` 流一直留到 keepalive（约 40 s）或自然结束、没有时限，关闭则立即 reset，还没拿到响应头的请求由网关的连接级重试换副本（ADR 0023）。代价：ctrl 被大块期望状态卡住、数据通道其实健康的 agent，上面的流会被切断。两种情况在本地就能区分，不改线格式。
- **T2 按 `HoldsSessions` 拒绝登记与结束会话。** 真实代价有两处。
  - 新 leader 在第一次成功观察到自己当选之前拒绝登记：一次观察最长 2 s（`memberLeaderObserveTimeout`），正常时窗口约 0.5–2 s；观察失败不改 `Leader`，观察一直失败时拒绝一直持续到第一次成功观察，而这段时间里它的业务本来也在新鲜期过后回 503 `no_known_leader`。今天成员通道在这段时间里本来就以 `not_the_leader` 拒绝（`member_forward.go:255-261`），新增的只是检查与登记之间的缝，以及旧 leader 进程内管道那一条。产品负责人 2026-12-02 决定采用决策 3.2 的升级前检查，让拒绝以 503 出现、中继 250 ms 重试，agent 的连接不被拆掉；`register` 只作栅栏，被它拒绝的首次接入要多一次 1 s 起的重连。
  - 随 0109 的持有期而来：一个真正的 leader 在慢存储上观察一直失败、超过持有期（10 s × 档位）时，`LeaderHeld` 变假，它会以 `leader_changed` 结束全部会话（数据通道照常退役）、拒绝新的登记，直到下一次成功观察；agent 经中继改接，等 `RelayTarget` 重新有值。今天这种 leader 不赶走会话。持有期由 0109 的 T3 决定（产品负责人 2026-12-02 接受 10 s × 档位），本 ADR 不另作决定。
- **T3 数据通道不走中继：** 产品负责人 2026-12-02 决定接受 `none` 窗口（快速重试约 3 s，慢档位上之后按通常退避至多 30 s——2026-12-04 起，带 `Retry-After` 或拒绝代码的拒绝按 `Retry-After` 重试，见决策 4 的补记——期间新开的数据面流走 ctrl），同时按决策 4 记录首次挂上的时延与 ctrl 上的数据面流数，超过决策 4 的条件再议。
- **T4 会话结束时的离线标记：** 产品负责人 2026-12-02 决定选方案 1（决策 3.5）。跨成员与同一 leader 两个竞争都消掉，不新增持久化事实。代价是 hub 多一张按节点的表（有寿命上限、有清理测试）、集群里真掉线的离线标记晚约 3 s（2026-12-05 补充：直连会话按决策 12 晚一个宽限期加一次观察；表是决策 12.3 的 `offlineGrace`）。
  - 未采用的方案 2：不等，出表后立即按 `holdsSessions()` 判断写或不写。没有新状态，同一 leader 的重连与今天一样通常不受影响（离线写紧跟出表）；中继先于旧 leader 观察到换主的那一种仍可能把节点短暂写成离线，由新 leader 上的首次状态上报纠正（今天的行为）。
  - 也不能只加「等一次观察」而不加记录：它把同一 leader 的重连变成必然的竞争，GWKS-631 那种事件里每个经中继的节点都会中。
- **不让开流等会话**（2026-12-03 补充，2026-12-03 已接受）：本成员不持有会话时，等待中的开流立即得到 503，而不是等满 5 s 再得到同一个 503；没有代价，等待在这种情形下不会成功。客户端仍要重发（server 不转给新 leader，见「不采用的方案」）。
- **宽限期中保留会话**（2026-12-03 补充，2026-12-03 已接受）：取舍见 ADR 0109 决策 9。对会话的代价是：宽限期内 agent 连着一个不接纳业务的成员，最多一个证明窗口 W（`standard` 15 s，`slow-storage` 29 s，ADR 0109 决策 10）。
- **旧会话结束之后的报告按种类处理**（决策 9，2026-12-03 补充，已接受）：代价是每次报告写入多一次非阻塞读，每个会话多一个等待连接关闭的协程，有序队列上多一张按对象的内存表（这个节点的实例、模型文件与镜像数）；结束之后节点状态至多晚 60 s 由新会话的周期上报带到，评测进度文档至多晚到下一份评测状态（被丢掉或不替换的那一份本来就更旧）；读循环在结束之后为手里的一条事件类报告至多多等一次写事务。换来的是节点、存储、实例、模型文件与镜像不再被旧 leader 改回去（只剩 G1、G4–G6 的「没有上一份」与 ABA），评测数据不会丢在排空里，包括晚于新会话终态的点位。剩余缺口 G1–G9 写在决策 9 末尾，其中 G3（GWKS-691）由 ADR 0118 决策 3、5 处理，G7（GWKS-690）早于本 ADR、单独跟踪，G9 的修法在 GWKS-692。
- **经中继的会话由 leader 自己判断存活**（决策 10，2026-12-04 补充）：取舍写在决策 10 末尾；代价是每个经中继的会话与每条经成员通道的退役通道每秒一次 ping、成员通道每条连接空闲时每秒一个 keepalive 探测，判定时 follower 上经这条路径的流被结束；换来的是成员通道被切断时：其他成员上回应尚未开始的推理请求在约 4 s 内得到可重试的 503，或在 5 s 内等到 agent 经别的成员重连；被切断的 follower 自己转发、在等回答的请求在约 4 s（keepalive）、至多到判定（4–6.5 s）得到 503 `leader_unreachable`；回应已经开始的流被截断而不是挂满 30 s。
- **T5 纯边沿还是边沿加兜底：** 产品负责人 2026-12-02 决定边沿加兜底（决策 3.1）：兜底每 500 ms 一次原子读加 `RLock` 与 `len`，让漏掉的边沿无害，`server_dial` 也不会卡住；纯边沿要求 0109 的订阅与发布永远正确，一次缺陷就会让 `server_dial` 节点无法换到新 leader。
- **经成员通道到达的会话结束时不写离线**（决策 11，2026-12-05 补充）：代价是经非 leader 成员接入的 agent 真的消失时，节点显示 connecting 75–120 s 而不是立即 offline，SSH 旁路恢复相应晚开始，副本替换与秩的失联宽限最多晚约 120 s 生效，读库里 `state` 的放置与校验在这段时间把它当作 online（决策 11.4）；离线的时效因此取决于 agent 从哪个成员接入（经 leader 接入的照旧立即写）。换来的是成员的正常停止、崩溃、成员通道被切断，以及经 follower 接入的 agent 自己重启，都不再让节点闪离线；决策 3.5 的跨成员竞争对这类会话不存在；结束路径少一次写事务，不新增读、状态与协议。75–120 s 取自已有的过期规则，与 ADR 0074 修订为「agent 随控制面一起消失」接受的界限相同。不可接受时按决策 11.7 补反方向的通知。
- **集群里直连会话的离线写推迟一个重连宽限期**（决策 12，2026-12-05 补充）：代价是直接接到 leader 的 agent 真的消失时，离线晚一个宽限期（标准档与 `slow-storage` 档 20 s，@170ms 档 44 s，最慢的 @200ms 档 50 s）加至多 1 s 的扫描间隔与一次观察写下；`revoked`、`ctrl_write_timeout` 与 `server_dial` 在集群里也晚一次扫描与一次观察，这段时间节点显示 connecting，放置与校验仍把它当作 online，SSH 旁路恢复相应晚开始；副本替换与秩的失联宽限不受影响（`last_seen_at` 记结束时刻）。hub 的待写记录从「出表到约 3 s 后」延长到「出表到宽限期满」，每节点至多一条；多一个每秒一次的扫描，出表时多一次心跳队列的提交。换来的是 agent 在成员之间改接（切断 agent 与 leader 的网络、leader 一侧先判定连接已死）不再让节点闪离线。
- **T6 决策 10.7 的时限**（2026-12-05 补充，GWKS-783）：产品负责人 2026-12-05 决定约 10 s：每 1 s ping，10 s 内既无回答也无进展即判为不通。代价是控制连接经成员通道、数据通道直连 leader 的会话在入口到 leader 的路径被切断时中断约 11.5 s 加重拨的时间（之前 35–40 s），比 3 s 多约 7 s；换来的是 agent 上行或下行排队不到 10 s 时健康的通道不被关闭。第 6 项保留 3 s：它只判断 leader 到转发成员那一段，agent 一侧的排队看不到。3 s 的方案与它的代价见「不采用的方案」。2026-12-08 用户改选 B（GWKS-783）：第 7 项被第 8 项取代，这一组合也是 3 s、只看 pong 与读到的字节，接受上面 3 s 的代价，见 T7 末条。
- **T7 决策 10.8 的范围、时限与信号**（2026-12-07 补充，GWKS-820）：产品负责人 2026-12-07 决定（Q14 的选项 A，代理入口选 a）：控制连接与数据通道都直连 leader 时，切断之后开出的请求同样在 W = 5 s 内得到回答（可重试的 503 或带码的失败），理由是对用户来说两种连法没有区别，agent 连到哪个成员由入口决定。同一天接受的几条：
  - 信号只看 pong 与读到的字节，不看对端内核的确认，这样四层或七层代理入口后面 agent 一侧的切断也在 4 s 内判出。代价：agent 进程停住超过 3 s 时健康的通道被关闭、进行中的流被截断，会话不结束，通道重拨。
  - 时限 3 s（W = 5 s 推出）。代价：agent 主机的上行或下行排队超过 3 s、通道自己没有在传数据时，健康的通道被关闭，回应还没开始的请求得到 503，等第一个字节的非流式长生成被截断；第 7 项正是因此为它的组合选了 10 s。
  - 网关的重试跳过开流或回应开始之前以 `ErrDataLaneUnavailable` 失败的节点上的其余副本（修订 ADR 0023 的重试选择，只限这种失败）。代价：通道恰在第一次等待结束后重新挂上时，同一节点上的另一个副本本来可以接下这个请求，现在要客户端重发。
  - 第 7 项的组合仍是 10 s、仍看内核的确认；是否也改为 3 s 另行决定，不在本补充内。2026-12-08 用户选 B（GWKS-783）：本项的范围扩到这一组合，3 s，只看 pong 与读到的字节，第 7 项被取代。
  - 单机 server 与 `server_dial` 不在范围内，这是本补充对范围的理解（见「不做的事」）。
  换来的：S20 的 32–37 s 与 S23 的 28.7–39.1 s（代理入口后面测得）缩到每个请求在开出后 5 s 内得到回答。

## 验证

- **会话生命周期表驱动测试** `TestEverySessionEndLeavesItsLanesOnce`（`hub/session_end_table_test.go`，不带标签，真实 WebSocket 与 go-yamux、真实 agent 连接，不用假会话；行名用决策 2 的原因）：每条结束路径（1–4、6、8、10、11、通道替换、通道已死、`EndSessions`、兜底）× 是否声明能力 × 通道状态（`none`、`attached`、`attached` 且另有一条退役中通道上开着 `tunnel` 流、`detached`）。每行断言：当前通道退役还是关闭、agent 是否收到 `lane.retire`、`tunnel` 流是否读写完成、非 `tunnel` 流被 reset、退役中的通道是否保留、会话出表、离线标记按表写或不写、日志原因、`DataLaneCounts` 回到 `open == attached + retiring`。通道「恰好结束一次」由 agent 侧的关闭钩子计数。由测试先行的工作提供，沿用 #323 的 `lane_session_end_test.go` 的夹具；`server_dial` 那一行若 hub 的夹具驱动不了，放到 app 或 L2，并在表里写明在哪里。master 上已知错误的格子（GWKS-655 等）随本 ADR 的实现 PR 加入，先在 master 上跑出失败再修，不用 `t.Skip` 占位（`t.Skip` 只用于缺少外部能力）。会话出表发生在排空之后（决策 1），所以「出表、`Online` 为假」按最终状态断言。
- **先后排列**，每对两种先后，用测试接缝固定先后：2 与 1、3.1 与 1、3.1 与 2、6 与 1、**`attachData` 与 `End`**（`serveDataLane` 与 `server_dial` 两条路径）、3.1 与 `register`。断言结局相同；2 先于 1 的一行在 master 上失败（GWKS-655 的回归）。
- **锁：** `register` 替换一个开着通道的会话不死锁（`-race` 下跑，带超时）。
- **规模：** `EndSessions` 对 N=1000 个会话、存储写入全部阻塞时，每个会话的 ctrl 与当前通道在一个上限内（例如 1 s）结束或退役；随后放开存储，离线写按表完成。
- **兜底计数：** 生命周期表每一行结束后「未结束的会话」回到 0；登记之前就失败的握手不改变它。
- **漏掉的边沿：** 不持有时才订阅（第一次回调即结束遗留会话）；丢失又夺回被合并成一步；从未观察到 leader 到第一次观察到别人；少数派的旧 leader 过了持有期才放开会话；关掉订阅只留兜底时，`server_dial` 会话在 500 ms 内结束；所有者发布新一版与会话有关的状态之后、处理器处理它之前兜底不动作（按 `SessionsVersion` 比；`handledThrough()` 为空算没处理过），处理器停控制器期间也不动作、处理完才结束会话；处理器卡住超过 5 s × 档位时兜底照样结束会话；合并的「自己@e → 自己@e+2」不挂住；合并掉的「新鲜 → 过期 → 新鲜」按 `RoleEpoch` 重启控制器；内容不变的重新发布（每秒约两次）、资格确认续期（约每 4 s）与余量采样（每 10 s）都不让兜底失效，也不重置「超过 5 s × 档位」的计时：处理器卡住、资格确认照常每 4 s 续期时，兜底仍在 5 s × 档位之后结束会话；这些发布也不唤醒中继。
- **拒绝登记：** 升级前检查回 503，已接上与首次接入的中继都在 250 ms 后重试、agent 的连接不断；`register` 栅栏被拒时首次接入的 agent 的实际重连时延；边沿之后经进程内管道与成员通道到达的登记都被拒、中继重试后落到新 leader；不持有时握手不写握手事实、数据通道不进 hello 等待。
- **在线状态：**
  - 跨成员：新 leader 先登记、旧 leader 后以 `leader_changed` 或 `session_closed` 结束时，库里节点仍是 `online`（在 master 上失败）；旧 leader 换主前发出的慢观察在会话结束后才返回「仍是自己」时同样不写（R13）。
  - 同一 leader，两种先后：重连的 `register` 先于离线写认领（记录被取消、不写离线），与离线写已在写时 `register` 到达（等它写完再写在线）；两种都以 `online` 结束。用接缝固定先后。
  - 被取消的所有者在 `cancel` 上立即醒来、不写；`Registered` 写失败的出错路径同样经记录，不直接写离线；「之后开始的观察」按序号比（R13）：换主前发出、结束后才返回的慢观察带的是更小的号，不能让离线写通过。
  - 清理：每条 `pendingOffline` 记录在写完、被取消或 `StopSessions` 之后不剩（「结束一个会话后 hub 里没有它节点的记录」，与 `TestForgetDeploymentLeavesNoMemory` 同一写法）；`hub` 新增 `TestEveryHubFieldIsClassified`，按节点的字段写明清理点。
  - 单机 server 断开照常立即写离线；集群里真掉线约 3 s 内写离线（2026-12-05 补充：直连会话按决策 12 的宽限期，见下面决策 12 的验证）。
- **`revoked`**（第 1 步）：`Kick` 关闭当前通道与这个节点退役中的通道（其上的 `tunnel` 流随之中断），包括先前会话留下的退役通道，以及表里没有会话时（删除节点）的退役通道；写离线；生命周期表加 `revoked` 一行，取代 `kick` 一行。
- **不让开流等会话**（第 3 步，先在 master 上失败）：本成员不持有会话时，进入等待的开流立即得到可重试的 503 与 `agent session moved to another member`；已经在等的在 `EndSessions(leader_changed)` 时立即得到同样的回答（用 `parkedHook` 确认它们在等，测量从结束到回答的时间远小于 5 s 预算），**包括先以 `session_closed` 结束、开流已在等同一节点的下一个会话、之后才 `EndSessions` 的先后**；持有会话的成员上，`session_closed` 之后的等待照旧等到同一节点的下一个会话。
- **宽限期中的会话**（0109 第 2b 步）：资格确认过期而没有否定结论时，生命周期表的「停止」行不发生：会话、当前与退役中的通道都不结束、不收到 `lane.retire`；宽限期内到达的评测状态与实例状态照常落库；宽限期以停止结束时与「停止」行相同。
- **旧会话结束之后的报告**（决策 9）：
  - `TestEveryReportKindIsClassified`（`hub`）：`Session.handle`（`hub/session.go:315-359`）里每个经 `applyCurrent` 写入的消息类型、`applyCurrent` 的每个调用方，都对应决策 9 表里的一行；新加一种报告而不归类就失败。
  - 夹具（`hub`，不带标签）：两个 hub 分别代表旧 leader 与新 leader，各自用 `store` 在 `t.TempDir()` 下的同一个 SQLite 文件上打开真实的 `store.Store`（同一进程里重复打开同一文件只做校验，`store/database_files.go:45-56`；WAL 加 `busy_timeout=5000` 让两个写者串行，`store/database_open.go:83-91`）。不用 `:memory:` 或共享缓存：共享缓存的锁立即返回 `SQLITE_LOCKED`、不走 `busy_timeout`，`testenv` 的默认库正是 `:memory:`（`internal/testenv/database_sqlite.go:7`），所以夹具放在 hub 层。生产的 store 方法、hub 的队列与 `applyCurrent` 全走真实代码，不写手工的 store 桩。只在旧 hub 的 `*gorm.DB` 上注册 GORM 回调（同 `hub/session_report_queue_test.go:278` 的做法，测试接缝，不是生产钩子），在事务的**第一条**写语句之前把旧会话排空中的写入扣在一个通道上：扣在第一条写之后会一直占着 SQLite 的写锁，新 store 的写入要等 5 s 再以 `SQLITE_BUSY` 失败。夹具自己断言这一点：扣住期间新 store 的一次写入立即成功。全部先后由通道固定，不睡眠；节点状态的「下一次周期上报」由测试注入一份报告。
  - `TestReportAfterEndFollowsItsKind`（表驱动，行名用决策 9 表的种类，每一行都在）：旧会话收到报告 → 以 `leader_changed` 与 `session_closed` 各结束一次 → 新 hub 上的会话写下同一对象的更新报告 → 放开旧的排空 → 按表断言库里最终的行（照写、丢弃、比较交换或不替换）。另有几组：
    - 点位晚于终态（B1）：新会话先写下 `done` 与结论，旧会话的点位 N 之后落库：点位 N 有一行（只有曲线的占位行被填上，已有结果不被覆盖），结论按含点位 N 的点集重算，运行状态、`ended_at`、`progress` 不变；`failed` 同样；`canceled` 的已有行为不变。
    - 读循环被满队列卡住（B3）：旧会话的有序队列塞满 1024 份、工作者被扣住，中继改接：结束记录在连接关闭时写下，之后才落库的节点状态、存储状态被丢弃，实例与模型文件报告按比较交换处理。
    - 剩余缺口按写明的行为断言：本会话第一份实例报告（照写，G1），ABA 的睡眠例子（照写，G1），第一份观察（G4），一次传输的第一帧（G5），不带传输号的第一份镜像报告（G6）；断言的是缺口的后果，缺口关掉时这些行改为断言不写。
    - 结束之前已在写：回调扣住一份已经通过检查的写入，结束并让新会话写完之后再放开，断言每个节点每个队列至多一次写事务越过结束时刻，节点状态由注入的下一次周期上报纠正。
    - 握手中断开（R2-B2）：agent 在握手进行中断开，「未结束的会话」回到 0，表里没有这个会话，结束原因是 `handshake_failed`。
    - G9：旧会话的 `failed` 被扣住，新会话登记、回放、agent 重新拉起并写下新容器的观察与 `running` 之后放开：行仍是 `running`，时间线多一条带失败原因的终态事件；同一成员上被替换的会话同样（B5 之后）。旧容器的观察还没被新容器的取代时放开：照写（剩余窗口二）。
    - 同一成员上被替换（B5）：旧会话剩下的评测状态、实例终态、带传输号的模型文件终态都落库；它的状态类不写；它的明细块不写，这个点位的明细由暂存长度判为不完整（ADR 0118）；它的模型文件终态不删除替代会话的复制观察。
  - G9 的 store 与 agent 测试（GWKS-692，随修法提交）：`TestLateTerminalReportOfAnEarlierContainerLeavesTheRestartedRow`（`failed` 与 `stopped` 各一次：说的是更早容器时行仍是 `running`、事件带原因与容器 id，说的是行的容器时照常结束）（docker 新启动与被接管两种形态各一组）、`TestTerminalReportAppliesWhenItCannotBeTold`（升级前的 agent 带容器名报告睡眠状态不明、行里是 docker 的完整 id 时照写；不带容器；行没有观察）、`TestLateTerminalReportIsNotAStateOfTheInstance`（迟到终态之后，调度时间线上实例占卡到窗口末尾，用量报告不算它到达 `failed`）、`TestLateTerminalReportLosesToAnObservationWrittenAfterItsRead`（读与写之间被新观察抢先，UPDATE 不写、重读后按更早的尝试处理）、`TestTerminalReportKeptAsItsEventWhenTheRereadsRunOut`；agent 侧 `TestTerminalReportsNameTheReportedContainer`、`TestTerminalReportOmitsAContainerTheServerWasNotTold`、`TestUncertainSleepNamesTheReportedContainer`。
  - G7 的测试（GWKS-690，随修法提交）：`TestReplayedRunThatEndedResendsItsTerminalStatusInsteadOfRunningAgain`（agent：旧连接上发出的终态随连接丢掉，新连接上的回放不再向目标发请求，只重发终态；server 撤下之后再列出照常执行）、`TestReplayResendsAFailedRun`、`TestACanceledRunListedAgainExecutes`（经真实的取消 RPC：`canceled` 在取消放开运行之后才报告，不被记住，再列出照常执行）、`TestARunIDListedWithAnotherSpecExecutes`、`TestEndedRunsAreBoundedAndForgotten`；端到端 `TestReplayedEndedRunIsNotExecutedAgainAndItsEndIsAppliedOnce`（`internal/integrationtest/benchmark`：真实 server 与 agent 之间一条单向延迟 1.5 s 的整形链路，运行在 agent 上结束、终态还在链路上时断开链路，丢的方式与 yamux 流被重置时相同；agent 重连，新会话回放之外再回放两次，重发在第一次生效之前到达三份：目标的请求数不变、运行以 `done` 结束且有结论、运行的变更只有一次）。
  - `TestBenchmarkStatusSurvivesRelayedMove`（评测在经中继的迁移中不丢）：真实的 `AgentRelay` 在两个 hub 前面，`attach` 返回 `net.Pipe` 的一端，另一端交给当前目标 hub 的 `ServeRelayedConn`（`hub/websocket.go:88`），接法与生产的 `app/member_agent_relay.go:55-62` 相同，不另写假的成员。agent 连接发出若干点位（带样本与明细块）与终态；旧会话收到、尚未写入时（回调扣住）中继改接到新 hub，终态经新 hub 先落库，再放开旧的：断言每个点位恰好一行、每个点位都有样本、运行以 `done` 结束且结论包含全部点位，读循环在结束时手里那一条评测状态也落库（结束之后的入队不放弃）；旧会话的节点状态与存储状态没有写入。明细块在改接时分在两个 hub 上，按 ADR 0118 再断言四条：两个 hub 的明细目录里没有同名而字节不同的文件；库里这个点位的路径是旧 hub 发布的前缀或为空；运行带 `BENCHMARK_DETAIL_PARTS_MISSING`；时间线读出 `truncated` 或 `incomplete`。
  - store 层：结束之后的实例比较交换在两条路径上都只在列等于上一份时写，第一份（没有上一份）照常；阶段不同、比较交换成立的仅含进度的第一份，在批量路径上谓词不成立、退到全量路径写成一次转换（含时间线事件）；比较交换不成立的，两条路径都不写；运行时观察以读到的 `runtime_observation` 为条件，读与写之间被别的写入抢先时（GORM 回调插入）不写；评测终态运行上迟到点位的插入与占位行填充、结论重算在同一个事务里；登记模型复查在结束之后丢弃。都按字面的行断言。
  - 单机回归：普通断开时排空里的事件类照写，节点与存储状态在结束之后不写（与今天 `deregister` 里的 `forget` 一致）；推入已满的队列时，结束之后的事件类等到位置，状态类放弃。
  - 以上都在 `-race` 下跑。三成员 soak 另记换主前后评测运行的点位数与计划数之差，按 G7 单列，不算作本条的失败；`ctrl_write_failed` 与 `session_closed` 的计数按决策点里的副作用解读。
- **`server_dial`：** 旧 leader 上的 `server_dial` 会话在边沿上结束，新 leader 不等退避立即重拨；followers 不拨、不累积失败。
- **结构：** 导出面去掉 `Close`（`Kick` 保留，只调 `End(revoked)`）；`hub` 包里一个只看语法树的测试：除 `session_end.go` 外，没有代码对 `Session` 的 `ysess`、`ctrl`、`data` 字段或从 `lanes` 取出的值调 `Close`（`detachDataIfCurrent` 与 `drainRetiredLane` 在被列出的通道级函数里，按函数名而不是文件放行；误报改模式，不加豁免）。
- **L2 三成员故障注入**（需要数据库辅助程序，带 `GPUWORKS_TEST_STRICT=1`，跳过算失败；在开源 CI 跑带标签测试之前，PR 写明在哪里跑过）：kill -9 leader、SIGSTOP leader 2 s（制造写到一半被断开）、只断成员通道、只断入口、`server_dial` 节点在场；全程按决策 8 的计数断言决策 3 的不变式，换主前开出的慢 `tunnel` 流完整结束。
- **三成员 soak：** 沿用 0096 的验收：故障窗口外被切断的流里 leader 切换一类为 0，`ctrl_write_failed` 单独计数；记录决策 4 的首次挂上时延分布。
- 规模（进程级）：边沿上一次遍历会话表、兜底每 500 ms 一次原子读与 `len`，取代每 500 ms 一次的电平关闭；登记多三次原子读；不新增库读写，离线写不增反减。`GPUWORKS_FLEET_NODES=200` 跑 churn 用例对比 server CPU-seconds（单进程到不了 `EndSessions`，上面的规模测试补这一段）。
- **经中继的会话判定死亡（决策 10，2026-12-04 补充）：** `hub` 里不带标签的测试，真实的 agent 连接代码（`agent/conn`）、两个 `AgentRelay`（代表 F 与另一个成员）在同一个 leader hub 前面；中继经 WebSocket 接到 leader 的 `ServeWS`，请求带成员通道的中继标记，数据通道经反向代理到 leader，F 的两段都可以切断。切断是黑洞：写入照常成功，什么都不送达，连关闭也不送达。存活检查的定时器由测试注入，不睡眠。断言：
  - 切断之后，leader 在注入的 1 s 与 3 s 到期时以 `relay_lost` 结束会话，不依赖 F 结束中继；ping 有回答时健康的会话不结束；
  - 进行中的隧道读到 `ErrDataLaneUnavailable`，不等任何别的事件；
  - 结束之后开的隧道在等节点的下一个会话，F 结束中继、agent 经另一个成员重连之后，它在新会话上成功；
  - 另一种先后：F 先结束中继、agent 先重连，旧会话以 `session_replaced` 结束，通道在已断的路径上退役；注入的定时器到期后通道关闭，隧道得到同样的错误。
  - 生命周期表加 `relay_lost` 一行（声明与不声明能力、各种通道状态）；`app`（`linux && dqlite`）：丢包的成员通道在 readyz 变 503 的同一次判定上结束中转的会话，leader 被杀死后的选举期间仍不结束（既有测试按第 3 项的下限修改）。
  - 直连 leader 的退役通道：agent 的上行被扣住、每个存活定时器都立即到期，通道上的流仍跑完，检查从未为它要过定时器（第 4 项）。
  - 经网关：回应还没有开始的推理请求在 `relay_lost` 之后得到 503 `DATA_LANE_UNAVAILABLE` 与 `Retry-After`（真实的 `proxy`、hub 与中继）。
  - `End` 的关闭顺序：yamux 发送队列已满、写入永不完成时，`End` 仍在上限内返回；改回先关 ctrl 流，这个测试挂住。
  - `app`：成员通道两端的连接带 `cluster.ConfigureMemberRouteSocket` 的 keepalive、不带 `TCP_USER_TIMEOUT`（拨出经真实的转发代理）；经 follower 的下载客户端停读 `limit + 2 s`、经 follower 的上传 leader 停读 `limit + 2 s`，都完整到达（设上 `TCP_USER_TIMEOUT` 时两者都失败）；转发在途时切断（用户态黑洞，内核界限不触发），请求在判定的上限内得到 503 `leader_unreachable` 与 `Retry-After`，而不是客户端超时；一次失败的探测不结束流，判定结束它；经 `serveForwarded` 的 `lane=ctrl`、不带 `lane`、`lane=data` 的 agent 接入带中继标记，客户端带的会话标识被去掉，直连 leader 的接入与普通业务不带。
- **经成员通道到达的会话结束时不写离线，leader 进程内的中继改接时以 `leader_changed` 结束（决策 11，2026-12-05 补充）。** `hub` 的测试不带标签，用真实的 agent 连接代码（`agent/conn`）、真实的 `AgentRelay`、真实的 WebSocket 与 go-yamux，`store` 是内存里的真实 SQLite，离线写从 store 的事件总线上数（合并过事件就算失败；读数之前先等一个标记事件穿过同一个订阅，不靠固定等待）。除注明的护栏外，每一条都在没有对应修复时失败（PR 里写明逐条撤回修复后的结果）：
  - 结束表 `TestEverySessionEndLeavesItsLanesOnce` 加「经成员通道到达」的五个结束，连接都带中继标记：`session_closed`、`ctrl_write_failed`、`relay_lost` 保留节点；`ctrl_write_timeout`、`revoked` 照写离线（护栏）。通道一列与直连的同一个结束相同。
  - `TestARelayedNodeStaysOnlineWhileItsAgentMovesMembers`：两个 `AgentRelay` 代表 F 与 G，F 的中继 `Close`（与成员停止时 `CloseMemberSessions` 做的相同），leader 把经 F 的会话移出表之后入口才把 agent 交给 G（所以它确实因连接结束而结束，不是被替换），agent 经 G 重新登记；节点从头到尾没有离线写，`agent disconnected` 一行带 `relayed=true`。
  - `TestAVanishedRelayedAgentGoesOfflineOnTheStaleSweep`：经成员通道的会话结束之后节点仍是 online；最后一次心跳在 `StaleAfter` 以内时 `MarkStaleOffline` 不动它，移到 `StaleAfter` 以前之后写离线（清扫读墙钟，测试改写 `last_seen_at`）。这类节点上部署读作 `running`、清扫之后读作 `offline`，由 ADR 0074 修订的 `deployment` 单元测试覆盖，不重复。
  - `TestTheInProcessRelayMovingAnAgentEndsItsSessionAsLeaderChanged`：一个中继经 `RelayInProcess` 接到两个 hub 中领导的那个，领导换到另一个、旧 hub 自己没有观察到（中继先到）：旧会话以 `leader_changed` 结束、没有离线写，新 hub 登记。撤回 `MoveAway` 时以 `session_closed` 结束。
  - `TestAnAgentLeavingTheInProcessRelayIsWrittenOffline`（护栏）：经 leader 进程内的中继接入的 agent 自己断开，仍以 `session_closed` 立即写离线。
  - `app`（`linux && dqlite`，真实数据库辅助程序，`GPUWORKS_TEST_STRICT=1`）：ADR 0074 修订验证里的 `TestALeaderChangeNeverShowsTheRelayedNodeOffline` 三行（agent 接到 leader、下一个 leader、另一个 follower）由「写过离线时只记录」改为无条件断言没有离线写、读取不出现 offline。这个夹具里旧 leader 的观察通常先于中继，所以撤回第 8 项时它多半仍通过；第 8 项的确定性证明是上面 `hub` 的测试。
  - 没有加三成员「停止一个 follower」的 `dqlite` 测试：现有夹具里 agent 只拨一个固定成员的地址，没有入口可换；成员停止由上面 `hub` 的测试（真实中继的 `Close`）与 S10 的真机滚动覆盖。
  - 规模：结束路径少一次写，不新增读；每个会话多一个值，每次中继改接多一次原子写。
  - S10：按决策 11.6 断言，并记下每个节点「最后一次心跳到重新登记」的时长。
- **集群里直连会话的重连宽限期（决策 12，2026-12-05 补充）。** `hub` 的测试不带标签，真实 WebSocket 与 go-yamux、真实 agent 连接；宽限期、观察序号与扫描时钟由构造时的可选项注入（新增的注入点，所以这些用例在 master 上编译不过，「在 master 上失败」由同一个场景的旧行为证明：master 上同样的断开立即写 `state:offline`）：
  - 经 `RelayInProcess`（S20 的实际路径）的会话以 `session_closed` 结束、宽限期内同一节点经另一个 `RelayInProcess` 重新登记：库里从未写过离线（按节点事件的原因断言，没有 `state:offline`），记录被取消。
  - 两端判死有先后：server 一侧的连接先结束，agent 一侧晚 N s（N 不超过 `KeepAliveInterval`）才发现、再重连，仍不写离线。
  - 没有重新登记：离线在期限之后的第一次「看到自己领导、序号更大」的观察之后写下；`last_seen_at` 从出表起就是结束时刻；宽限期内 `Reconnecting` 为真；副本替换的 `after` 取 60 s、最后一次心跳早于结束 50 s 时，宽限期内不触发替换。
  - 认领之后、写完之前重新登记：在线写等离线写完成，最终是 online；`ForgetAll` 不删已在写的记录，等它的 `register` 不会挂住。
  - 到期之后看到另一个成员领导：不写，记录丢掉；没有回答的观察（多次失败的尝试、任意长的时间）：不写，记录留着，之后一次看到自己领导的观察写下离线，`last_seen_at` 是结束时刻（2026-12-09 补充，GWKS-981）；不服务成员通道的成员的 hub 不开宽限期（`app` 的 `linux && dqlite` 用例，与就绪读取器同一张表）；`StopSessions` 之后不剩记录（`TestEveryHubFieldIsClassified` 与清理测试）。
  - `revoked`、`ctrl_write_timeout`、`server_dial` 与单机：期限是结束时刻。单机与今天同一时刻写；集群里要多等至多一次扫描（1 s）加到期之后的一次观察（约 0.5–2.5 s × 档位）。单机上断开后 0–250 ms 重连回同一进程，在线写在后。
  - 报告先于离线：所有者 `fenceReports` 之前，到期且观察满足的记录也不被认领；置上 `fenced` 之后才被认领。
  - 规模：1000 个会话同时结束、宽限期满，扫描用一个写事务写完（store 的批量离线写按事务计数断言）。fleet 规模用例是单机，走不到推迟的路径，所以本条另在 `hub` 里做；`GPUWORKS_FLEET_NODES=200` 的 churn 照常跑，确认单机出表路径改走记录之后 CPU 不退化。
  - soak：S20 c 按决策 12.9。
- 实现 PR 写明本地跑了什么；`linux && dqlite` 的组件链测试注明在哪里跑。

## 实施

本 ADR 合入后按步骤实施，每一步一个 PR，先写在 master 上失败的测试：

1. `End(reason)` 与原因表（决策 1、2），去掉 `Close`，`Kick` 改为 `End(revoked)`，`register` 放锁后结束旧会话，晚到的通道；GWKS-655 在这一步修复。
2. 兜底计数与可观察（决策 3.1 的「未结束的会话」、决策 8 的通道计数与成员观察字段）。
3. 与 ADR 0109 的领导处理器同步落地：`EndSessions` 接到处理器、兜底、取代 `observeLeaderOnce` 的电平关闭（决策 3.1）；不持有不登记的三处检查与不让开流等会话（3.2）；中继读 `RelayTarget`（3.3）；`server_dial` 按 `DatabaseRole` 重拨与重置退避（3.6）。
4. 离线写（决策 3.5，2026-12-05 补充：按决策 12 实施，见下）。
5. 文档（「后果」中随实现的部分）与三成员 L2、soak 的不变式断言。

资格确认过期的宽限期（决策 2 停止一条）不在这几步里：它由 ADR 0109 的第 2b 步落地，不依赖本 ADR 的其余步骤。

决策 9（2026-12-03 补充，GWKS-661）在第 1 步之后单独一个 PR：它依赖 `End` 记下结束与连接关闭时的等待者。先在 master 上加入 `TestReportAfterEndFollowsItsKind` 里会失败的行（节点状态、存储状态、实例与模型文件被旧会话写回，评测点位晚于终态被丢掉，同一成员上被替换的会话丢掉评测状态），再修。排队提示带上 `transfer_id` 是 agent 侧的一处小改动，随同一个 PR。G7 的「已结束运行重发终态」在 agent 侧，随 G7 的单号单独做。G7（GWKS-690）与 G9（GWKS-692）的修法 2026-12-04 一起提交（一个分支），不依赖决策 9 其余部分的实现：两者都在已有的路径上（agent 的评测期望、store 的实例写入），决策 9 实施之后照样适用。

决策 10（2026-12-04 补充，GWKS-708）与本补充同一个分支、一个 PR：leader 一侧的存活检查与 `relay_lost`、经成员通道的退役通道的存活检查、F 一侧的结束时刻、成员通道连接的存活界限与判定时关闭全部连接，以及 `docs/explanation/control-plane-cluster.md` 的相应说明。它只依赖第 1 步（`End(reason)` 与原因表）。

决策 11（2026-12-05 补充，GWKS-746）与实现同一个 PR，在 GWKS-744（#492）之后：`hub/session_path.go` 的 `sessionPath`、`Session.keepsNode` 与 `RelayInProcess`，`End` 里「已改接」的转换，`deregister` 按 `keepsNode`，`agent disconnected` 的 `relayed`，中继改接前的 `MoveAway`，app 的 `memberAgentRelay` 改用 `RelayInProcess`；`docs/explanation/control-plane-cluster.md` 的相应说明与 `docs-en` 同步。

决策 12（2026-12-05 补充，GWKS-786）在 ADR 合入之后单独一个 PR，同时落实第 4 步：`hub` 的 `offlineGrace`（具名类型、自带锁与 `Forget`、`TestEveryHubFieldIsClassified`）、`deregister` 按期限放记录并把结束时刻交给心跳队列、`register` 取消或等待、`RunNodeQueues` 里的到期扫描与批量写（store 加一个按节点列表、带时刻的离线写）、`StopSessions` 丢掉记录；app 在集群里传入宽限期与两个观察序号的只读函数（今天取自 `observeLeaderOnce`）；`docs/explanation/control-plane-cluster.md` 的相应说明与 `docs-en` 同步。

## 后果

- ADR 0024 的子资源约束由 `End` 一处落实；0024 正文末尾加了一段指向本 ADR。
- ADR 0096 决策 1 的「四种情形」改由决策 2 的表决定；决策 6 的原因加 `ctrl_write_failed`；`DropSessions` 由 `EndSessions` 取代。0096「后果」加了一条指向本 ADR。
- 随实现（`docs/` 只描述当前行为）：`docs/explanation/control-plane-cluster.md` 角色记录一节，`agent_sessions_closed` 改为边沿上结束的会话数、退役原因加 `ctrl_write_failed`、`agent disconnected` 的 `reason`、成员观察的 `data_lanes`，`docs-en` 同步；`CONTEXT.md` 加「退役」与「会话结束原因」两个词条。
- GWKS-655 按决策 2 修复。
- 决策 10（2026-12-04 补充，GWKS-708）修订 ADR 0106 决策 5（中转会话结束的时刻）与「探测失败不中断进行中的流」（判定时关闭到 leader 的全部连接），以及 ADR 0096 退役的「不设时限」（经成员通道、不再回答 ping 的退役通道关闭；直连的不变）；两篇的「后果」各加了一条指向本 ADR。
- 旧 leader 失去持有后仍排空报告队列、把过时的报告写进复制库，是早于本 ADR 的问题，另立 GWKS-661 跟踪，本 ADR 不改：一律丢弃会永久丢掉评测数据点（评测状态也经 `applyCurrent` 写入，经中继的迁移不是新连接，agent 不重放），违反[评测信息与报告规范](../dev/benchmark-reporting-standard.md)。2026-12-03 补充：决策 9 按种类处理它，不一律丢弃；剩余缺口 G1–G9 见决策 9，其中 G3（GWKS-691）早于本 ADR，由 ADR 0118 决策 3、5 处理；G7（GWKS-690）早于本 ADR，另立单号（G7 的「已结束运行重发终态」在 agent 侧，不需要线上新消息；点位的端到端确认要单独的 ADR）；G9 按产品负责人授权的规则列为缺口，修法在 GWKS-692。2026-12-04：G7 的重发终态与 G9 的容器比较已实施，剩余窗口见决策 9 的 G9。
- 决策 11（2026-12-05 补充，GWKS-746）落实 ADR 0074 2026-12-04 修订对成员重启的适用范围，0074 修订「范围」一节的对应一句已指向它。经非 leader 成员接入的 agent 真的消失时，离线只由过期清扫写下（决策 11.4）；leader 进程内中继改接造成的结束是 `leader_changed`（决策 11.8），退役日志与 `agent disconnected` 里原来在这种先后下记为 `session_closed` 的，现在记为 `leader_changed`。
- 决策 12（2026-12-05 补充，GWKS-786）落实决策 3.5 的待写记录（`offlineGrace`，取代 `h.mu` 下的 `pendingOffline`），并把「结束之后开始的观察」移到期限之后；修订决策 11.3、11.5 与 11.8 中「经 leader 接入的立即写离线」：集群里直接接到 leader 的 agent 真的消失时，离线晚一个宽限期写下；在成员之间改接的 agent 不再闪离线。
