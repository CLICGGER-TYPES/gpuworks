# ADR 0096: 数据通道换新时旧通道退役而不关闭，进行中的推理流跑完为止

日期：2026-12-02 · 状态：提议中（修订 [ADR 0024](0024-data-lane-no-ctrl-fallback.md) 中「数据通道被替换时旧通道关闭」一处；修订 `docs/explanation/control-plane-cluster.md`「边界」中「leader 变化时……进行中的推理请求中断」一条）

## 背景

控制面集群里，agent 会话只放在领导数据库的那个成员上（`internal/server/app/member_forward.go` 文件头）。agent 的控制通道（ctrl）在所有成员上都经过中继（`hub/agent_relay.go`）：leader 换了，中继最迟在下一次观察（每 500 ms 一次，再加 250 ms 的复查）把这条连接接到新的 leader，用同一个会话 id 重放 hello，agent 看不到断开。数据通道（data）不经过中继：落到非 leader 成员时，整条 WebSocket 被转发到拨号那一刻的 leader（`member_forward.go:proxyTo`），之后一直钉在那个成员上。推理网关的 `/v1` 请求由 server 在数据通道上开 `tunnel` 流送到 agent（`proxy.go` → `hub.OpenTunnel` → `Session.openStream`）。

leader 一换，旧 leader 的 `observeLeaderOnce` 调用 `hub.DropSessions`，`Session.Close` 立刻关掉数据通道的 yamux（不发 GoAway 帧；流上的错误文本是 go-yamux 的 `ErrSessionShutdown`，即 `sent go away, code: 0`），网关把响应截断（`copy_error="data lane ... closed under an open stream: sent go away"`）。旧 leader 进程本身仍在运行，业务代际并不随领导权结束；除了这一下关闭，没有别的东西会中断它正在转发的请求。

2026-12-01 的 12 小时 soak（三成员、每 30 分钟一个故障）里，故障窗口之外被切断的慢流有 189 条：111 条在 35 次计划外的 leader 切换时（存储与虚拟机卡顿触发），78 条在 15 次 VIP 漂移时。VIP 漂移那一类里，一部分是旧 TCP 真的断了；另一部分是 agent 先重拨数据通道、约 3 秒后控制通道因 keepalive 超时重连，`hub.register` 关掉被替换的会话，把刚接上的健康数据通道也关了（`hub.go` 替换旧会话处；数据通道替换处 `lane.go:attachData` 同理）。

产品负责人 2026-11-13 定下的要求：只有推理转发（`/v1`）必须不断；控制台、终端、日志跟随、模型与镜像传输可以断，由调用方自己管状态；不设排空时限，已有的流按原样跑到自然结束，新请求去新的地方；做不到的旧 agent 不支持，接受。

## 决策

1. **退役代替关闭。** server 换下一条数据通道（下面四种情形）时，不再调用 `Close`，而是让它退役：
   - 不再在上面开新流：退役通道从会话里摘掉，`dataLaneRoute` 看不到它。不发 yamux GoAway：go-yamux v5 收到正常 GoAway 时 `handleGoAway` 返回 `ErrRemoteGoAway`，`recv` 随即关闭整个会话（`session.go:691-695, 829-833`），会把要保住的流一起关掉。agent 在退役通道上新开的流（遥测流）由 server 直接 reset：`acceptDataStreams`（`hub/telemetry.go`）今天照常接收，需要加上「所在通道已退役」的判断。
   - 上面已经开着的 `tunnel` 流照常转发，直到它自己结束（引擎写完、客户端断开或任一端 reset）。PD 的 KV 引导（`pd_bootstrap.go`）也走 `tunnel`，同样保留。
   - 其余所有种类的流按白名单处理：只有 `tunnel` 保留，`tunnel` 以外的数据通道 kind 一律 reset，以后新增的 kind 也如此，除非修订本 ADR（现有的有：`logtail`、`model.*`、`image.*`、`file.large_read`、`peer.relay.*`、`storage.*`、`agent.upgrade`、`diagnostics.read` 以及遥测流）。它们本来允许中断，且日志跟随这类流没有自然结束点，留着会让通道永远退不完。
   - server 已经半关（`Close`）、只等 agent 那端结束的非 `tunnel` 流不再记录，也就不被 reset，按它自己的结束退出，例如 server 写完后关闭、agent 还在 docker load 的 `image.write`。这类流都有自然的结束点，不会让通道永远退不完。
   - 上面一个流都不剩时关闭 yamux。没有时限，与 2026-11-13 的决定一致；yamux 自己的 keepalive 照旧工作，对端真的不在了，通道会因 keepalive 失败而关闭，流随之结束。
   - 业务代际停止（`StopSessions`）与进程退出时，退役通道与当前通道一起关闭，不需要单独的集合：每条数据通道的 WebSocket 由 `ServeWS` 绑在会话工作的 ctx 上（`websocket.go`，`AfterFunc`），退役时 `serveDataLane` 继续停在这条通道的 `CloseChan` 上、留在会话工作里，业务代际停止取消 ctx 就会关掉它。

   四种情形：
   - 成员不再领导数据库（`observeLeaderOnce` 里原来的 `DropSessions`；它在有会话时每 500 ms 运行一次，退役必须幂等）。会话照旧从本成员的 hub 表里移除、控制面那一端照旧关闭，只有数据通道改为退役。
   - 同一节点的控制通道重新登记，`hub.register` 替换旧会话，包括中继在成员间链路断开后以同一个会话 id 重新接到同一个 leader 的情形（`relay_replaced.go`）。
   - 同一会话重拨数据通道，`attachData` 替换旧通道。
   - 控制通道自己先结束、数据通道还挂在会话上（2026-12-02 补充，原因 `session_closed`）：数据通道同样退役，没有声明能力的会话关闭它（`hub/lane_retire.go` 的 `endLaneOfEndedSession`）。

   第四种情形的依据（2026-12-02 补充）：这一点放在会话自身：控制通道无论由谁结束（中继换成员、中继整体丢弃连接、读循环出错、hub 清理会话或握手失败），会话都标记为已关闭，数据通道随之结束，不依赖具体的调用方。leader 换了以后，中继每 250 ms 复查一次服务成员，可能先于旧 leader 自己每 500 ms 一次的观察，关掉它到旧 leader 的那一端；旧 leader 上的会话于是自行注销，随后的 `DropSessions` 找不到它。数据通道不经过中继，原先既不退役也不关闭：agent 没有收到任何通知，一直用着这条绑在已不存在的会话上的通道，不会重拨，新 leader 上的会话就一直没有数据通道，需要它的请求（如存储文件传输）持续 503。数据通道是控制会话的子资源（ADR 0024），不比会话活得长。

2. **只对声明了能力的 agent 这样做。** agent 在 `Hello.Caps` 里声明 `datalane.retire`（新增常量 `proto.CapDataLaneRetire`），表示它会配合决策 3。agent 在启用了数据通道（`--data-lane` 开着、且不是 `server_dial` 接入）时声明。`server_dial` 节点的数据通道由 server 拨出（`hub.runServerDialDataLane`），重连由 server 发起，不经过中继与成员转发，本 ADR 的通知与重拨对它不适用，留在今天的行为；Hello 在数据通道建立之前发出，所以这个能力只表示「会用数据通道并会处理退役」，不保证通道连得上。没有声明的会话（旧 agent、`--data-lane=false`、`server_dial`）保持今天的 `Close`。

   server 不需要再向 agent 宣告能力：中继只把第一个成员的 hello 交给 agent（`agent_relay.go:attachOnce`），后来的成员说什么 agent 都看不到；退役通知只在 agent 声明了能力时才发，agent 收到就说明对端支持。

3. **每次退役都由被退役的通道自己通知 agent。** server 退役一条通道之前，先在这条通道上开一个新种类的流 `lane.retire`（`proto.LaneFor` 映射到数据通道，server 开、agent 收，没有负载）。四种情形一律如此：中继以同一个会话 id 重新登记时，agent 看不到任何断开，只有这个通知能让它知道要重拨。agent 收到后：
   - 退役的是**通知到达的那条通道**。它若是 agent 当前的数据通道，agent 把它移入「退役中」，关闭它上面的遥测流（日志批次在 agent 侧有界缓冲，遥测流重新绑定时与之后每 2 秒重发，没有回执，ADR 0064），并用当前会话 id 重拨一条新的数据通道（`DataHello` 不变），首次重拨前等 0–250 ms 的随机时间（与控制通道快速重连的 `fastReconnectJitter` 同一量级）；它若已不是当前通道（agent 自己先重连了），只把它移入「退役中」。
   - 退役中的通道继续接受 server 开来的流（避免已经在途的开流请求悬空；server 不会再主动开新流），继续处理已开的 `tunnel` 流。agent 不因通道上没有流而关闭它，等 server 关闭（决策 1：server 那端一个流都不剩时关闭 yamux）。`handleTunnel` 不依赖连接的 ctx，流只随它的 yamux 会话结束。
   - 新通道经负载均衡入口到达某个成员，由它转发给它眼中的 leader。中继在新 leader 上用同一个会话 id 重放了 hello，新通道按 id 接上；新 leader 还没登记这个会话时，ADR 0024 补充的 3 秒 hello 等待覆盖这段先后。转发成员对 leader 的看法过时时，新通道可能被拒：旧 leader 以 `not_the_leader`、或转发成员以 `no_known_leader` 回 503（原因只在 `X-Gpuworks-Refusal` 头里，`business_refusal.go`），或者新 leader 的 3 秒 hello 等待以 `stale_session` 结束。对因通知而退役后发起的重拨，agent 遇到 503 或 `stale_session` 不按通常的退避等待，每次隔 200 ms 加 0–200 ms 的随机抖动再试，持续约 3 秒（与成员对 leader 看法的 3 秒新鲜度窗口相当），之后回到通常的退避。慢盘上 leader 观察本身会变慢，3 秒后仍可能被拒，这时退回通常的退避，数据面请求在这段时间按 `none` 态走控制通道（见取舍）。agent 不必区分 503 的具体原因。抖动的理由：一次 leader 切换会让全部声明能力的 agent 几乎同时收到通知，每次重拨到达 leader 都要按令牌读一次库（`hub/node_auth.go` → `store.NodeByTokenHash`），新 leader 还没登记会话时还要占一个最长 3 秒的 hello 等待，而这正是 leader 刚换、存储可能还在卡顿的时候；不加抖动，整个 fleet 会同步重拨。今天数据通道干净结束后立即重拨、不加抖动（`datalane.go` 中 `dataLaneBackoff(0)` 为 0），所以这一条比现状更平缓。

   agent 自己发起的重连同样改为退役：控制通道重连时，旧 `Conn` 的数据通道不再随 ctrl 一起取消，而是移入「退役中」。「退役中」归 agent 进程所有，不归某一次连接（`agent.go` 每次重连新建 `Conn`）。agent 进程退出时一切照旧结束。

   退役通道由 server 关闭、agent 只等（2026-12-03 补充，GWKS-664）：原先 agent 也在自己那端一个流都不剩时关闭退役通道。go-yamux（v5.1.0）的 `Stream.Close` 在流的最后一段数据与 FIN 还排在会话的发送队列里时，就把流从会话里移走（`NumStreams` 随即少一个），`Session.Close` 不把队列写完。agent 写完一个 `tunnel` 流的响应尾部并关闭它之后、发送循环写出这些字节之前，agent 若恰好看到零流并关闭通道，server 收到的是 `stream reset: connection closed: EOF`，推理响应的结尾（例如最后一个 SSE 块与 `[DONE]`）丢失，违背本 ADR「`tunnel` 流跑完」的承诺。server 是最后读完响应的一方，它那端零流时字节已经到达，所以只由 server 在零流时关闭。server 发出 `lane.retire` 通知后只半关它（`CloseWrite`）：通知流一直算在 server 那端的流数里，直到 agent 处理完通知、关掉自己那端；整个关掉会让它立即不再计数，零流关闭可能抢在 agent 读到通知之前，agent 看到的就是通道结束而不是退役，重拨不走决策 3 的快速重试。agent 侧仍会结束退役通道的情形不变：决策 4 的条数上限、agent 进程退出、yamux keepalive 失败（对端真的不在了），以及 server 关闭连接。混合版本（决策 7）不受影响：旧 server 不退役，在会话被替换或结束时直接关闭通道；单机旧 server 那端已关闭，agent 那端随之结束。

4. **退役通道的数量有上限。** 每个 agent 最多同时保留 4 条退役中的通道（leader 来回切换时才会累积）；第 5 条进入时，agent 立即关闭最早的一条，上面的流中断，并记一行 Warn。上限只在 agent 侧执行，server 从连接关闭得知，那一端随之结束。上限是条数而不是时长，不违背「不设排空时限」：只有在短时间内连续多次切换、且每次都有流没跑完时才会触到。每条退役通道是一个数据通道 profile 的 yamux 会话，窗口最多 16 MiB，上限让最坏情况的内存有界。条数由产品负责人 2026-12-02 确认。

   挤掉哪一条（2026-12-03 补充，GWKS-664）：退役通道改由 server 关闭以后（决策 3 的 2026-12-03 补充），agent 那端已经没有流的通道也要等 server 每秒一次的查看才关闭，在这之前占着名额。第 5 条进入时，agent 先关闭一条自己那端没有流的通道（有多条时关最早的），这条通道上的流都已结束，只差 server 的关闭；没有这样的通道时才关最早的一条。前者记一行 Warn，说明 server 还没有关闭这条通道。一秒内连续多次切换时，这一行也会出现，因为 server 每秒才查看一次；切换间隔超过几秒仍然出现，才说明 server 那端有流没关。

5. **新增的内存结构。** 本决策需要以下只在内存里的结构，都无法由现有数据得出：
   - 每条数据通道记下上面开着的非 `tunnel` 流（server 开出的，以及 server 经 `acceptDataStreams` 接受的遥测流），只记流本身、不记种类，用于退役时把它们 reset。yamux 只知道流的编号，不知道种类；`laneStream` 包装与 `acceptDataStreams` 是现成的挂点。
   - agent 进程持有退役中的通道集合（决策 3、4）。
   - agent 每条遥测流另记一份可不加锁读取的当前流（`telemetryStream.live`）：退役时要关掉通道上的遥测流，而一次被流控卡住的写正持有这条流的锁，关流才能让它返回；等锁最长要等写超时（30 秒）。
   - agent 每次连接记一个退役通知信号（`laneRetirement.notice`），由当前通道上的 `lane.retire` 关闭，唤醒正在服务这条通道的那次拨号，让它转去重拨；哪条是当前通道由已有的 `dataSess` 得出，不另记。
   - server 的零流判断用 go-yamux 的 `NumStreams()`，在退役中的通道上每秒查一次，不另建计数；agent 不做零流判断（决策 3 的 2026-12-03 补充）。

   新代码放在新文件里（`hub/lane_retire.go`、`agent/conn/datalane_retire.go`）：`hub.go`（586 行）、`session.go`（593 行）与 `agent/conn/conn.go`（600 行）都已接近或达到 600 行，不在里面写新逻辑。实现时 `session.go` 只加了记录退役通道的一个字段（594 行），`hub.go` 与 `conn.go` 各把一个函数原样移到新文件（572 行、593 行）。

6. **观察。** 退役开始与结束各记一行 Info 日志（由退役通道自己的等待协程记，不需要集合）：节点、会话 id、原因（`leader_changed` / `session_replaced` / `lane_replaced` / `session_closed`）、退役时 `tunnel` 流数，结束时加上退役时长。不新增指标或表。连接诊断（`node.connection_diagnostics`）不显示退役中的通道。

7. **混合版本。**
   | 退役方 server | agent | 结果 |
   |---|---|---|
   | 新 | 新（声明能力） | 本 ADR |
   | 新 | 旧 | 今天的 `Close` |
   | 旧 | 新 | 旧 leader 照旧关闭通道，流中断；agent 照旧重拨 |
   | 新 | 新，对端是单机旧 server | agent 自己发起的重连照样把旧通道移入「退役中」，旧 server 那端已关闭，通道随即结束，与今天相同 |

## 不做的事

- **成员进程停止时的流。** 成员被停止、被 kill 或被升级替换时，它转发的流仍然中断。升级滚动在替换成员前等不等这些流，属于「升级不断流」另一项决定。
- **VIP 漂移时旧 TCP 的流。** VIP 漂到别的成员后，经旧持有者的 TCP 连接已经不通，上面的流无法挽回。部署方用带连接排空的负载均衡器或稳定的 VIP 健康检查减少漂移；这一类不由本 ADR 解决。
- **控制面那一端的流。** 控制台、终端、日志跟随照旧在会话移动时中断。
- **跨进程的在途计数（已知缺口）。** 退役通道上的流计在旧 leader 进程的网关计数里（`Accountant.InFlight`、`InstancesInFlight`），新 leader 看不到。后果：
  - 驻留仲裁的空闲出让：空闲时间从新 leader 上的评估器开始运行时算起（`automation/automation.go` 的 Run 起点；`residency_restart.go` 说明重启后不回读空闲时间），只有流比空闲时限还长才会被误判为空闲；
  - 分时轮转的让出、新 leader 上发起的 agent 升级排空、控制器对排空中实例的移除（`controller/drain.go` 读 `px.InFlight`）可能在流还没结束时动手，把它切断。
  这与 server 重启后调度状态只在内存里是同一类问题（ADR 0058、0059），本 ADR 不解决，产品负责人 2026-12-02 决定另立 ADR。用引擎自报的 `gpuworks_infer_requests_running` 补这个计数需要先解决接管后没有采样的窗口、引擎卡死时采样一直大于 0、以及它计入不经网关的流量三个问题，另行决定。（2026-12-07 后续决定，GWKS-833：见 [ADR 0109](0109-member-serving-state.md) 决策 2「每个任期开始后先等一个完整空闲窗口，再按空闲做出让、轮转与排空」——新 leader 不跨进程计数，而是在每个任期开始后先等一个由自己观察的完整空闲窗口，再按空闲做出让、轮转与排空；超过该窗口仍在退役通道上运行的流可能被切。）

## 取舍

- **不设时限。** 一个永远不结束的 `tunnel` 流（例如实例自带的 WebSocket 页面）会让一条退役通道一直留到流结束、agent 重启或被决策 4 的上限挤掉。这是 2026-11-13「不设排空时限」的直接后果；决策 6 的日志让它可见。
- **只修数据通道。** 也可以让中继在换 leader 时保留旧端直到旧端没有流（中继按 yamux 流拼接），但中继上只有控制通道的流，推理流不在那里，单靠它没有用。
- **由被退役方通知，而不是新 leader 通知。** 新 leader 也能在控制通道上让 agent 重拨数据通道，但它不知道旧通道上还剩什么，中继以同一会话 id 重连同一 leader 时也没有「新 leader」；由退役的那条通道自己通知，四种情形用同一个机制，消息也不经过中继。
- **新 leader 接上数据通道之前的请求。** 新 leader 上重放出来的会话还没有接上过数据通道，按 ADR 0024 属于 `none` 态，这段时间（一次重拨，加上可能的 3 秒 hello 等待与决策 3 的快速重试，最长约数秒）的数据面请求经控制通道和中继转发，与今天相同。不把这类会话预先标为双通道：Hello 无法知道数据通道将来连不连得上，预先标记会让数据通道总被拒绝的 agent 的每个请求都等 5 秒后 503，违背 ADR 0024 2026-11-27 补充接受的代价。

## 验证

- hub 单元测试（真实 go-yamux，不用假会话）：四种情形下，声明能力的会话的旧通道不再接受新流、已开的 `tunnel` 流读写完成、其他种类的流被 reset、最后一个流结束后 yamux 关闭，agent 关掉它那端的 `lane.retire` 通知之前不关闭；未声明能力的会话行为与今天相同（现有 `TestSession_CloseClosesData`、`TestSession_AttachDetachReplace`、`TestMemberThatDoesNotLeadClosesItsAgentSessions` 改为分两种会话断言）。
- agent 单元测试：收到 `lane.retire` 后重拨、退役通道上的流继续、遥测流关闭并在新通道上重开、退役通道在 agent 那端零流时不关闭、server 关闭后结束，且 server 读得慢时 `tunnel` 流关闭前写出的尾部完整到达；控制通道重连时旧数据通道退役而非关闭（现有 `datalane_test.go`「data lane outlived Run」相应改写）。
- 经真实组件链的测试：真实 `AgentRelay` + `memberForward`（`linux && dqlite`）+ 真实 hub 与真实 agent 连接；一个慢流开着时让 leader 换到另一个成员，流完整结束，新请求走新通道；同一会话 id 重新登记到同一 leader 时 agent 重拨数据通道。
- 退役上限：连续 5 次退役时最早一条关闭并记 Warn；有 agent 那端没有流的通道时先关它，记 server 尚未关闭的 Warn。
- server 端的流在 EOF 时关闭（2026-12-03 补充）：退役通道只由 server 在它那端零流时关闭，hub 在数据通道上的每个处理器在对端结束（EOF）后都要关闭自己那端的流。漏关的 server 端流原先被 agent 的零流关闭掩盖，现在会让退役通道一直留到决策 4 的上限或 keepalive 失败；到了上限，agent 关闭这条通道时记 server 尚未关闭的 Warn；切换间隔超过几秒仍出现这一行，就是漏关的可观察信号（决策 4）。
- 规模：重拨带抖动（决策 3）。开发时在 fleet 进程内对 200 个节点一次退役全部数据通道，与同一批节点一次关闭全部会话对比过一次：全部节点重新接上数据通道的时间持平（2.78 s 对 2.78 s），`NodeByTokenHash` 调用 400 次对 421 次，进程 CPU（含 fleet 自身）8.96 s 对 7.93 s。这个对比不作为常驻用例：它只能在一个进程里模拟，测不出 leader 切换时真实的重拨压力；规模影响由三成员 soak 观察。
- 遥测：`lane_replaced` 与 `leader_changed` 之后，新通道上的日志与指标批次照常送达（server 按接受顺序读同一类批次流，旧通道上的遥测流必须已被 reset）。
- `agent/conn` 的错误路径：退役通知到达时重拨失败、退役中的通道被对端关闭、进程退出时退役中的通道关闭（CLAUDE.md 要求 `conn` 覆盖超时、断线、取消与错误传播）。
- 实现 PR 跑 `make test`、`make test-l2`（由 GitHub CI 跑全量），`linux && dqlite` 的组件链测试另行注明在哪里跑。
- 三成员 soak 复测：判定规则 5 的「故障窗口外被切断的流」中，leader 切换一类应为 0；VIP 漂移一类单独报告。

## 后果

- `docs/explanation/control-plane-cluster.md`「边界」改为：leader 变化时，进行中的推理请求（`/v1`）跑完为止，其余流（日志跟随、终端、传输）仍中断；角色记录一节的 `agent_sessions_closed` 字段说明相应调整。
- ADR 0024 的「数据通道被替换时旧通道关闭」一处，对声明了 `datalane.retire` 的会话按本 ADR 执行；0024 正文加一行指向本 ADR。`none` 态不变。
- 文档：`docs/explanation/control-plane-cluster.md` 与 `docs-en` 对应页（含 translation-source-sha256），`docs/adr/README.md` 索引。
- 一个节点在一段时间内可能同时有一条当前数据通道和若干条退役通道，后者不在 hub 的会话表里，不影响节点连接状态（ADR 0074）与期望状态下发。
- 推理请求记录（`ux.db`，每个成员各自一份、不复制）由实际转发请求的成员写入：退役通道上的请求记在旧 leader 上，与今天在 leader 变化前已经转发的请求一样。
- [ADR 0110](0110-session-migration.md) 实施后，会话的结束路径统一为一个 `End(reason)`：决策 1 的四种情形改由 0110 决策 2 的结束原因表决定（另加写 ctrl 失败 `ctrl_write_failed`、通道晚于会话结束才挂上两种），决策 6 的原因加 `ctrl_write_failed`，`DropSessions` 由领导处理器在状态边沿上调用的 `EndSessions` 取代（ADR 0109）。
- [ADR 0110](0110-session-migration.md) 决策 10（2026-12-04 补充，GWKS-708）修订本 ADR 退役的「不设时限」：经成员通道到达的退役中的通道每 1 s 被 ping 一次，3 s 没有回答就关闭，上面回应尚未开始的隧道得到可重试的 503；通道还在回答时仍不设时限，直连 leader 的退役通道不 ping，仍不设时限。
- [ADR 0110](0110-session-migration.md) 决策 10.9（2026-12-08 补充，GWKS-807）修订本 ADR 决策 3「3 秒后仍可能被拒，这时退回通常的退避」中 `stale_session` 的那一半：不在退役之后的快速重试窗口里发起的数据通道拨号被回 `stale_session` 时，agent 结束控制连接并重新登记，不再只按退避重拨数据通道；窗口里发起的拨号照旧，其他拒绝照旧退避。
