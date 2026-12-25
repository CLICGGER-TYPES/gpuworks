# 控制面集群的行为与边界

本文说明三成员控制面集群在成员故障时怎样表现，以及这一版不做什么。

社区发行版不含集群运行时，也没有集群命令：集群引擎留在本仓库的 `dqlite` 构建标签后，默认构建不编入。安装命令、数据库辅助程序 `gpuworks-dqlite` 及其原生构建由带集群运行时的发行版提供，安装步骤见该发行版的文档。

## 组成

```mermaid
flowchart LR
  Clients["用户 / API 客户端 / GPU 节点 Agent"] --> Entry["稳定入口（HAProxy 或 keepalived VIP，按 /api/v1/readyz 选路）"]

  subgraph Cluster["三成员控制面集群（投票多数：2/3）"]
    subgraph M1["成员 1（数据库 Leader）"]
      S1["gpuworks server（业务 + 调度与控制循环）"]
      D1[("gpuworks-dqlite（Leader）")]
      S1 --> D1
    end
    subgraph M2["成员 2（Follower）"]
      S2["gpuworks server（转发业务 + 中继 Agent）"]
      D2[("gpuworks-dqlite（Follower）")]
      S2 --> D2
    end
    subgraph M3["成员 3（Follower）"]
      S3["gpuworks server（转发业务 + 中继 Agent）"]
      D3[("gpuworks-dqlite（Follower）")]
      S3 --> D3
    end
    S2 ==>|"成员通道 mTLS 转发"| S1
    S3 ==>|"成员通道 mTLS 转发"| S1
    D1 <-->|"Raft 双向 TLS 复制"| D2
    D1 <-->|"Raft 双向 TLS 复制"| D3
    D2 <-->|"Raft 双向 TLS 复制"| D3
  end

  Entry --> S1
  Entry --> S2
  Entry --> S3
```

- 三个成员各运行一个 `gpuworks` server。server 是纯 Go 程序；数据库由它启动的辅助程序 `gpuworks-dqlite` 承载，三个辅助程序之间用成员证书做双向 TLS，复制同一个数据库。
- 三个成员都是投票成员，写入需要其中两个确认。
- 用户和 agent 只访问一个稳定入口（负载均衡或 keepalived VIP）。成员地址不是受支持的入口。
- 默认构建和 macOS 仍是单个 SQLite 节点，不加入集群。

## 故障时的行为

- **失去一个成员**：其余两个继续服务。入口应当依据 `GET /api/v1/readyz` 把请求转给返回 200 的成员。
- **入口的健康检查**：`/api/v1/readyz` 按成员此刻的状态立即回答，不等资格确认续期。资格确认按集群的存储档位（`gpuworks cluster-status` 输出里的「存储档位」）续期；剩余时间少于这个档位的就绪余量（入口检查的 `fall × inter` 加 1 秒：`standard` 5 秒，`slow-storage` 7 秒）时，以及期限已到、而一次续期还在进行，且成员最近确认过、对等方仍在回答时，readyz 回 503，正文是 `CLUSTER_MEMBER_NOT_READY`（`retry` 为 `true`），带 `Retry-After: 2` 和 `X-Gpuworks-Refusal: proof_headroom`，成员健康检查的 `business_ready`、`entry_candidate` 同为 false。这段时间里业务照常处理，到达的请求不因余量被拒：这个成员快要停止接纳，入口应在余量之内把它摘掉。续期成功后 readyz 立即不再因余量回 503（只要它不是在自己窗口的末尾才完成）。没有答复、而成员最近确认过、对等方仍在回答的续期延续准入（见下面），这时 readyz 也可能不经成功的续期就回到 200。准入因期限用完而没有得到答复关闭时，业务请求与 readyz 都回 `proof_expired`（见下面「资格确认用完而没有否定结论时，业务代际保留一个资格确认窗口」）。续期被数据库拒绝时立即关闭，不保留窗口，回 `member_revoked`、`cluster_identity_conflict` 或 `cluster_data_superseded`。续期得到否定结论或无法归类的答复时，前一次确认的期限还没到就用到这个期限为止，此后没有答复的续期不再延续它；期限过后才到的这类答复立即关闭，不保留窗口，回 `proof_missing`。成员处在集群升级中、升级挡住续期或升级之后重新开放时，余量内回的是升级窗口的回答（见下面「升级集群的表结构」）。成员上 readyz 先看资格确认，没有问题时才回它自己的其他拒绝（`no_known_leader`、`leader_unreachable`、`clock_skew`、`request_deadline`）。在资格确认上，readyz 与业务准入只在余量这一段不一致，是有意的（[ADR 0147](../adr/0147-one-cluster-refusal-and-console-reconnect.md)）。例行续期不会让剩余时间跌进余量，包括慢存储上一次失败后重试的续期。所以入口检查的 `fall × inter` 不超过余量减 1 秒。readyz 回答时不读数据库，各档位的检查超时都是 2 秒。参考值：

  | 档位 | HAProxy | keepalived `vrrp_script` |
  |---|---|---|
  | `standard` | `inter 2s fall 2 rise 2`，`timeout check 2s` | `interval 2`、`fall 2`、`rise 2`、`timeout 2` |
  | `slow-storage`（含 `slow-storage@<延迟>`） | `inter 2s fall 3 rise 2`，`timeout check 2s` | `interval 2`、`fall 3`、`rise 2`、`timeout 2` |

  入口健康检查按 `/api/v1/readyz` 的回答分三类（[ADR 0153](../adr/0153-access-address-is-a-replicated-setting.md) 决策 6）：

  | 类 | `/api/v1/readyz` 的回答 | 入口应当 |
  |---|---|---|
  | 就绪 | 200，正文 `{"status":"ready"}` | 正常转发 |
  | 应答 | 503 且带 `X-Gpuworks-Refusal`（成员自己的闸门给出的拒绝，包括升级窗口的 `cluster_upgrade` 与 `business_reads_unavailable`），并且代码不是要运维处理的持久拒绝（`member_revoked`、`cluster_identity_conflict`、`target_not_current`、`forward_peer_not_admitted`、`cluster_data_superseded`） | 没有就绪成员时仍转给它，让客户端拿到带码、带 `Retry-After` 的 503 |
  | 无应答 | 连接被拒绝、超时（检查超时 2 s）、其他任何状态，503 不带该头，或带的是持久拒绝 | 不转发 |

  以下为入口健康检查参考配置（以 `standard` 档位为例，`slow-storage` 档位将 `fall` 改为 `3`）。HAProxy 需 2.2 及以上（按状态码加头判断需要多条 `http-check expect`）：每个成员配主、备两行，主服务器只认 200，全部主服务器不可用时由 `backup` 接管并将带非持久 `X-Gpuworks-Refusal` 的 503 原样转给客户端（例如集群升级窗口里的 `CLUSTER_UPGRADE_IN_PROGRESS`），而不是直接断连；低于 2.2 的版本只能按仅认 200 的单检查形态配置，在集群升级窗口全部成员关闭业务期间会把所有后端摘除并返回 `<NOSRV>` 断连：

  ```haproxy {tab="HAProxy" group="lb" value="haproxy"}
  backend gpuworks_cluster
    mode http
    option allbackups
    option httpchk
    http-check send meth GET uri /api/v1/readyz
    http-check expect status 200
    timeout check 2s
    default-server inter 2s fall 2 rise 2
    server member1 10.0.0.11:8800 check
    server member2 10.0.0.12:8800 check
    server member3 10.0.0.13:8800 check
    server member1-answering 10.0.0.11:8800 backup track gpuworks_answering_check/member1
    server member2-answering 10.0.0.12:8800 backup track gpuworks_answering_check/member2
    server member3-answering 10.0.0.13:8800 backup track gpuworks_answering_check/member3

  backend gpuworks_answering_check
    mode http
    option httpchk
    http-check send meth GET uri /api/v1/readyz
    http-check expect status 503
    http-check expect hdr name x-gpuworks-refusal
    http-check expect ! hdr name x-gpuworks-refusal value -m reg ^(member_revoked|cluster_identity_conflict|target_not_current|forward_peer_not_admitted|cluster_data_superseded)$
    timeout check 2s
    default-server inter 2s fall 2 rise 2
    server member1 10.0.0.11:8800 check
    server member2 10.0.0.12:8800 check
    server member3 10.0.0.13:8800 check
  ```

  ```conf {tab="keepalived" value="keepalived"}
  vrrp_script chk_gpuworks_readyz {
    script "/usr/bin/curl -fsS --max-time 2 http://127.0.0.1:8800/api/v1/readyz >/dev/null"
    interval 2
    timeout 2
    fall 2
    rise 2
  }
  ```

  - **后台业务库读取**：readyz 报告的业务库读取由成员在后台做，用它自己的数据库连接，不排在业务的连接后面；每次以档位的续期时限为限（`standard` 1.5 秒，`slow-storage` 5 秒），超过时 readyz 回 503 `request_deadline`，最近一次读取失败、本代际第一次读取尚未完成或读取者未运行时回 503，带 `X-Gpuworks-Refusal: business_reads_unavailable` 与 `Retry-After: 2`（仍属「应答」类，不会被入口当成失联成员）。没超过时限的慢读取不让 readyz 变 503，`fall 3` 让慢存储上一次卡顿不摘掉成员。
  - **失去多数的判定与摘除**：失去多数的成员由它自己的数据库节点判定——节点因收不到多数的回答而让位，或没有 leader 超过 `max(选举超时, 2 秒)`（`standard` 与 `slow-storage` 2 秒，`slow-storage@160ms` 2.4 秒，`slow-storage@200ms` 3 秒）时，readyz 立即回 503 `no_known_leader`，每次都在 2 秒内回答。不投票的成员（stand-by、spare）不受影响。
  - **多成员停机与慢存储表现**：另两个成员都停掉时，留下的原 leader 在一到两个选举超时后让位（`slow-storage` 0.75–1.5 秒，`@160ms` 2.4–4.8 秒），原 follower 或被切进少数派的 follower 在一到两个选举超时后开始竞选、再过上面的保持时间（`slow-storage` 2.75–3.5 秒，`@160ms` 4.8–7.2 秒；有慢写进行中时再加上那次写的时长），入口随后在 `fall` 次检查内摘掉它。慢存储上只停一个成员时，leader 也可能因一次慢写而让位，在新 leader 选出之前短暂回 `no_known_leader`；只要短于 `fall × inter`，入口不摘它。日志里记一行 `this member's database node knows no leader; readyz answers no_known_leader`，恢复时记 `this member's database node knows a leader again`。
  - **少数派关闭 vs 共用存储卡顿**：少数派的对等方都不回答它，没有答复的续期不再延续资格确认：`standard` 上次成功后约 10 秒、`slow-storage` 约 22 秒起 readyz 回 `proof_headroom`，约 15 秒、约 29 秒时业务关闭，此后只有一次成功的续期能重新开放。共用存储卡顿时对等方照常回答，没有答复的续期仍延续资格确认，最多到上次成功后 4 个资格确认窗口（`standard` 60 秒，`slow-storage` 116 秒），卡顿不让入口池整体被摘。推导见 [ADR 0109](../adr/0109-member-serving-state.md) 决策 10 与决策 14。
- **失去多数成员**：剩下的成员拒绝管理写入，返回 503；不会缩小成员集合来继续写。
- **复制库里的设置在每个成员上生效**：
  - **同步范围与时效**：数据保留、请求追踪导出、镜像拉取的源规则、同步组与代理存在复制数据库里，经任何成员保存都对三个成员生效。保存它的成员立即按新值做，其余成员最多 5 秒后跟上：按新的保留期清理本成员的日志、指标与请求记录，按新的配置导出追踪，按新的规则拉取。
  - **读库失败时的降级策略**：读不到数据库时，数据保留与追踪导出沿用正在生效的值，不退回默认值；拉取设置读不到时这次拉取规划失败、稍后重试，不会退回直连。成员启动或换主时读不到这些设置，也不会把默认值写回复制库。
  - **凭证与全局开关**：经任何成员吊销的 API key、改过的 key 授权范围和停用的用户，在其他成员上最多 5 秒后也按新状态处理；成员读不到数据库时最多 30 秒：它 30 秒内没能成功重读的 key 按暂时不可用拒绝（503，不是 401），重读成功后恢复。更新通道、自动检查更新、用量上报、出站策略、登录策略（`auth`）与会话时长同样存在复制库里、全集群一份，不再读各成员 `server.yaml` 里的这几项，见[控制面集群上的集群级设置](../reference/configuration.md#控制面集群上的集群级设置)。只有监听地址仍是每个成员自己 `server.yaml` 里的，控制台不能修改（见「边界」）。
- **调度跟随数据库 leader**：只有持有数据库 leader 的成员运行调度和控制循环；leader 变化后由新的 leader 接手。没有单独的调度租约。新的 leader 接手时调度代际前进；原 leader 还没停下的放置（新副本的实例；多节点或 PD 部署因节点丢失、排空、自动重选或定时扩缩容而换到的节点）写入时按它自己的调度代际核对，代际已变就整体不提交，它为这次放置向云平台预留的卡随之释放，副本由新的 leader 放置，同一张卡上不会出现两个副本；被拒的定时扩缩容与领导者中途停下的定时动作一样，这一次不记失败、也不再执行（[ADR 0109](../adr/0109-member-serving-state.md) 决策 2）。
- **业务由数据库 leader 所在的成员提供**：其他成员收到业务请求（管理接口、控制台、`/v1` 推理、agent 接入）后，经成员之间的双向 TLS 通道原样转给它，所以经入口访问时落在哪个成员上结果都一样。`/healthz` 和 `/api/v1/readyz` 由收到请求的成员自己回答；`/healthz` 在成员业务关闭时也回 200，只是不带节点数和连接数（见 [API 参考](../reference/api.md)）。暂时观察不到 leader 的成员对业务请求回 503，没有任何内容被提交，客户端可以重发；入口不重放已经发出的请求，只在连接建立失败时改连别的成员。观察不到 leader 的成员 readyz 不因此改变，因为选举期间每个成员都观察不到 leader；只有本成员的数据库节点判定失去多数时 readyz 才回 503 `no_known_leader`（见上面「入口的健康检查」）。
- **到 leader 的成员通道不通的成员不就绪**（依据见 [ADR 0106](../adr/0106-follower-readiness-follows-the-forward-path.md) 与 [ADR 0110](../adr/0110-session-migration.md) 决策 10）：
  - **探测与判定**：不是 leader 的成员每 2 秒经成员通道探测一次观察到的 leader（超时 2 秒，不随存储档位放大），连续 2 次失败（连不上、超时、leader 在这条通道上不接纳本成员）后判定不通；如果整轮只是连接被拒绝或被重置（leader 进程被杀死时的样子），还要等到第一次失败之后一次选举的时长（3 秒，随存储档位放大），免得选举期间所有成员一起不就绪。探测成功 1 次即恢复。leader 和能到达它的其他成员不受影响，入口只摘掉这一个成员。
  - **判定后的业务与连接处理**：`/api/v1/readyz`、新的 agent 连接和业务请求立即回 503，拒绝代码 `leader_unreachable`，不再把业务转过去挂住；本成员带鉴权的 `/api/v1/healthz` 里 `business_ready`、`entry_candidate` 为 false，升级进度里业务开放为 false。判定时它到 leader 的全部连接被关闭（单次失败只关空闲连接），转发中回应尚未开始的请求得到 503 `leader_unreachable`（带 `Retry-After`），已开始回应的流被截断。通道两端还启用与数据库成员连接相同的 keepalive（空闲 1 秒后每秒探测，3 次无应答由内核关闭，随存储档位放大），切断后在等回答的转发通常约 4 秒内即得 503（慢读对端不受影响）。转发失败记 `request not forwarded to the leader`，通道断开与恢复分别记 `route to the database leader is down`（带 `connections_closed`）与 `route to the database leader carries again`。
  - **中转 agent 会话与少数派场景**：同一次判定也结束它中转的 agent 会话（只结束一次，不早于首次失败探测后一次选举的时长），agent 经入口重连到能到达 leader 的成员（leader 被杀选举期间看到新 leader 时不结束，中转自行接过去）。观察过期不算看到新 leader：切到少数派、观察不到 leader 的成员照旧探测最后观察到的 leader（不据此测时钟），判定与结束中转会话照常，新的 agent 连接回 503 `no_known_leader`，只有 `readyz` 在没有已知 leader 时保持原样。
  - **leader 侧的主动清理**：leader 不等该成员——对经成员通道中继来的 agent 会话，leader 每秒 ping 一次，3 秒无应答即结束会话（日志 `relayed agent session stopped answering on the member route`、`agent disconnected` 带 `reason=relay_lost`），数据通道随之关闭，未开始回应的推理请求立即得可重试 503（已开始的流截断），后续请求最多等 5 秒待节点经别的成员重连。
  - **控制与数据通道分路时**：若 agent 的数据通道经该成员转发而控制连接走了别的路，会话本身不受影响。leader 每秒 ping 一次该数据通道，只要 ping 有回答、读到字节，或转发成员内核在 1.5 秒内确认过即算存活；ping 后满 3 秒均无进展则关闭（切断后至多约 4.5 秒，日志 `relayed data lane stopped answering on the member route`；agent 到转发成员那一段留给 agent keepalive）。未开始回应的推理请求得可重试 503，并经控制连接通知 agent 立即重拨数据通道（agent 记 `the server found the data lane dead; dialing a new one`），后续请求至多等 5 秒；不经该成员的数据通道不受影响。
- **成员通道的地址跟随当前成员**：每个成员经成员通道转发时用的对端地址，取自它最近一次资格确认的成员列表（成员数据库地址的端口加 1），每 0.5 秒对照一次：之后加入的成员（离线恢复的种子再接纳新成员、扩容、替换成员）在本成员下一次资格确认后即可接收转发，换了地址的成员改用新地址并关闭到旧地址的连接，离开的成员不再出现在路由里；列表与路由一致时什么都不改，已有连接保留。资格确认过期（存储停顿）期间路由保持原样。路由有变化时记一行 `member routes follow the confirmed membership`（`added`、`moved`、`removed` 是成员 id）。不需要为此重启成员。
- **时钟与 leader 相差太大的成员不就绪**（依据见 [ADR 0109](../adr/0109-member-serving-state.md) 决定 12）：
  - **采样与窗口**：不是 leader 的成员每次经成员通道探测 leader 时，用 leader 回答里的墙上时间测一次时钟偏差（往返超过 1 秒的样本丢弃），取最近 5 次探测里样本（至少 3 个）的中位数；样本不足以重新判断时保持已有结论，最多保持 3 次探测（连续 3 次无新中位数或无样本时忘掉结论、照常开放并记警告；隔一次有样本则保持）。
  - **阈值与动作**：偏差超过 5 秒记警告；超过 30 秒（登录票据有效期 60 秒的一半）后，`/api/v1/readyz`、agent 接入和业务请求立即回 503，拒绝代码 `clock_skew`、产品码 `CLUSTER_CLOCK_SKEW`、带 `Retry-After: 2`，带鉴权的成员健康回答里 `business_ready`、`entry_candidate` 为 false，升级进度里业务开放为 false；回到 5 秒以内才恢复。
  - **参照与观测**：leader 是参照，从不因时钟拒绝；`/healthz` 不受影响，带鉴权的成员健康回答里的 `clock_offset` 给出偏差、不确定度、参照的 leader 和状态。已测得有效偏差的 follower 在本机核对管理会话、Bearer 令牌和平台令牌到期时间时按 leader 校准时间（并以最近一次有效探测的 leader 时间加本机单调时钟流逝作下界），使时钟偏快且已关闭就绪的 follower 在会话按 leader 时钟仍有效时仍能返回 200 与 `clock_offset`，偏慢或回调时钟时也不会放过已过期凭据。leader 自己与多数成员的偏差及据此交出 leader 目前不做。
- **向不能提交写入的成员发写请求，或数据库正在换主**：语句没有运行时返回 503 `CLUSTER_LEADER_CHANGING`，带 `Retry-After: 1`，没有任何内容被提交，客户端可以重发；`COMMIT` 已经发出、答复丢失时返回 500 `CLUSTER_WRITE_OUTCOME_UNKNOWN`，写入可能已经生效，先读回结果再决定是否重做（见 [API 约定](../reference/api-conventions.md)）。
- **数据库 leader 正在做检查点**：
  - **自动重发**：数据库 leader 整理预写日志（检查点或 SQLite 重建 WAL 索引，两者占用同一把锁）期间，收到的语句在执行前即被拒绝（`SQLITE_BUSY`，`checkpoint in progress`）。因语句未执行，server 会在同一连接上重发（含 `BEGIN`、`COMMIT`、读写及仲裁快照读），所在事务不受影响。数据库的其他忙回答（如写者被占用超过忙等时间）来自已执行的语句，不重发。
  - **时限与失败码**：重发总时长取本存储档位最长的选举计时且至少 1 秒（`standard` 1 秒，`slow-storage` 1.5 秒）。超时仍被拒绝时管理接口回 503，产品码 `CLUSTER_DATABASE_CHECKPOINT_BUSY`（参数 `statement`、`attempts`、`waited_ms`），未提交任何内容，客户端可重发。调用方取消时等待立即结束；成员停止的截止时间不截断已在 leader 连接上的等待（[ADR 0112](../adr/0112-server-unit-kill-mode-mixed.md) 决策 9）。
- **成员尚未开放业务**（刚启动、与多数失联，或材料尚未校验完成）：业务请求和 `/api/v1/readyz` 都返回 503 `CLUSTER_MEMBER_NOT_READY`（正文形状见 [API 约定](../reference/api-conventions.md)），带 `Retry-After: 2`。
- **控制面恢复后 agent 多快重连**：成员关闭、正在停止、观察不到 leader 或到 leader 的成员通道不通时，给 agent 接入（`/api/v1/agent/connect`，WebSocket 升级之前）的 503 都带下表的拒绝代码，状态会自己结束的还带 `Retry-After`（一般是 2 秒，集群升级期间是 5 秒）；`member_revoked`、`cluster_identity_conflict`、`cluster_data_superseded`、`target_not_current` 要运维处理才会结束，不带 `Retry-After`。agent 的控制通道和数据通道这样重连：
  - **收到带 `Retry-After` 或拒绝代码的 503 或 429**：按 `Retry-After` 等待（只带拒绝代码时按 2 秒），不少于 1 秒、不多于 10 秒，再加至多一半的随机量（所以最长 15 秒），并把退避从头算。上面四个要运维处理的代码不在此列，见下面最后一条。
  - **server 接受了（回了注册确认）并服务了至少 10 秒的会话断开**（例如 leader 换了）：在 0 至 1 秒内随机选一个时刻重连，退避从头算，不管之前的停机让退避涨到了多少。注册后不到 10 秒就被断开的会话按退避逐级拉长，所以接受了又立刻断开的 server 不会被连续重拨。
  - **连接得不到控制面的回答**（没有 HTTP 回答：拒绝连接、复位、超时、TLS 失败；或入口自己回的、两个头都没有的 5xx）：上一个被服务过的会话断开后的 10 分钟内，等待依次取 1、2、4、5、5……秒的后一半里的随机值，即至多 5 秒；10 分钟足以覆盖全部停机后错峰启动、逐个替换成员和集群升级的关闭窗口，超过之后说明控制面不是在重启，而是长期不在（地址变了、被撤掉），回到通常的 1、2、4……30 秒，免得整个机群一直每几秒探测一次。从没被服务过的 agent 也按通常的序列。
  - **控制面回答了并拒绝，却没说何时再来**（401/403 这类鉴权拒绝及其他 4xx；上面四个要运维处理的代码，即使带了 `Retry-After`；带 `Retry-After` 或拒绝代码的其他 5xx）：通常的 1、2、4……30 秒，被服务过的会话断开后的 10 分钟内也一样，不缩短到 5 秒；握手里 node token 被拒绝仍等 5 分钟。

  `/api/v1/readyz` 在时刻 T 转为 200 之后，agent 多久重新连上取决于入口：
  - **直连成员或 keepalived VIP**（agent 的连接直接到达成员，成员的 503 原样到 agent）：在大约一个 `Retry-After` 内，一般 T 之后 2 至 3 秒，集群升级结束后 5 至 7.5 秒。
  - **按 readyz 摘除成员的负载均衡**（例如 HAProxy `inter 2s fall 2 rise 2`）：全部成员都不就绪时，入口把它们都摘掉，agent 只得到复位或入口自己的 503，收不到成员的 `Retry-After`。入口要在连续 `rise` 次检查成功（上例约 4 秒）后才把成员放回，agent 再在至多 5 秒内连上，所以是 T 之后至多“入口放回成员的时间 + 5 秒”，上例约 9 秒。上一个被服务过的会话断开超过 10 分钟的 agent，以及从没连上过的 agent，最多还要多等一个 30 秒的退避。

  数据通道在退役通知后的约 3 秒里对 503 快速重试（[ADR 0096](../adr/0096-inference-streams-survive-a-session-move.md)），比 `Retry-After` 更快，这段时间里以它为准。agent 只看这两个头在不在，以及代码是不是上面四个要运维处理的，不依赖其他代码的取值。server 对 agent 接入没有准入限流：控制面恢复时整个机群的注册在上面的时间窗里摊开，没有更多的削峰。server 主动拨号（`server_dial`）的 agent 不拨出，不受影响。
- **成员启动时数据库暂时答不上来**：另一个成员正在恢复，或全部停机后错峰启动时，数据库对成员启动时的读取（身份与表结构、扩展模块的表结构、维护阶段、对加入时收到的目录包的数据库引用；读这些包本身的文件不在此列）可能回答忙（`SQLITE_BUSY` 及其恢复中的变体）或中断（`SQLITE_INTERRUPT`）。成员不退出，业务保持关闭（`/api/v1/readyz` 回 503），间隔逐步拉长到 5 秒重新读取，读到后照常开放业务；日志里先记一行 `cluster database cannot answer this member's startup read yet`，仍在等待时每 30 秒再记一行，带读取的步骤（`step`）、已尝试次数、已等待时长和原因，读到之后记一行 `cluster database answered this member's startup read after waiting`。失去多数时同样等待，不缩小成员集合。数据库损坏、表结构或集群身份不符仍让 server 拒绝启动。
- **成员为什么拒绝了请求**：上面这种 503，以及 leader 对未被接纳的成员转来的请求所回的 403，都带响应头 `X-Gpuworks-Refusal`，值是下表中的一个代码；状态会自己结束的 503 另带 `Retry-After`。它在鉴权之前给出，只含代码，不含地址和身份。带令牌的 `GET /api/v1/healthz` 在出现过拒绝之后多一个 `business_refusals` 字段，按代码给出进程启动以来的次数。两者是给运维和采集工具看的诊断信息，代码可能随版本变化，不要让客户端依赖它们；本产品的 agent 只看这个头是否存在、代码是否是 `member_revoked`、`cluster_identity_conflict`、`cluster_data_superseded`、`target_not_current` 之一（见上面“控制面恢复后 agent 多快重连”），这四个代码的含义不会改变。

  | 代码 | 含义 |
  |---|---|
  | `no_business_generation`、`generation_changed`、`no_business_handler` | 成员的业务处理还没装上，或在请求途中被撤下 |
  | `cluster_upgrade` | 集群升级期间业务关闭 |
  | `proof_missing`、`proof_expired`、`proof_stopped`、`proof_run_canceled`、`proof_canceled`、`proof_not_eligible` | 成员当前没有有效的资格确认 |
  | `member_revoked` | 数据库拒绝了这个成员的接纳：它已被撤销 |
  | `cluster_identity_conflict` | 数据库属于另一个集群，或它的协议版本与这个程序的不同 |
  | `cluster_data_superseded` | 同一集群的另一个成员的代际更高：本成员的数据是集群恢复之前的（产品码 `CLUSTER_DATA_SUPERSEDED`，也出现在 `/api/v1/readyz`），直到进程停止，见下面“备份是手动的” |
  | `sessions_not_routable`、`target_not_current` | 成员不能接收会话调用，或它的目标版本不是当前版本 |
  | `no_known_leader`、`not_the_leader`、`leader_unreachable` | 最近几秒没有观察到 leader，或本成员的数据库节点判定失去多数（这时也出现在 `/api/v1/readyz`）；转来的请求到了不是 leader 的成员；转给 leader 失败，或到 leader 的成员通道被判定不通（这时也出现在 `/api/v1/readyz`） |
  | `clock_skew` | 本成员的时钟与 leader 相差超过 30 秒（产品码 `CLUSTER_CLOCK_SKEW`，也出现在 `/api/v1/readyz`），回到 5 秒以内后自动恢复 |
  | `storage_full` | 本成员是 leader、数据目录余量为 `critical` 且没有 `ok` 的投票成员可交出领导权时，管理接口的写入（`business_write`）回 507 `SERVER_STORAGE_FULL`；读、推理（`/v1`）、登录（`/api/v1/auth/`）、agent 接入与 `/api/v1/readyz` 照常 |
  | `forward_peer_unidentified`、`forward_not_ready`、`forward_peer_undecided`、`forward_peer_not_admitted` | leader 一侧：转发方没有成员证书；成员通道未就绪；对转发方的资格得不到答复；转发方未被接纳（403） |
  | `stopping` | server 进程，或接纳这个请求的业务代际，正在停止；不计入 `business_refusals`，因为回答它的进程或代际正在离开，之后没有人读这个计数 |
  | `proof_headroom`、`request_deadline` | 只出现在 `/api/v1/readyz`：资格确认的剩余时间少于就绪余量（成员快要停止接纳）；后台的业务库读取超过了档位的时限 |
  | `business_reads_unavailable` | 只出现在 `/api/v1/readyz`（非持久，带 `Retry-After: 2`）：后台业务库读取最近一次失败；本代际的第一次读取尚未完成；后台读取者没有在运行；或单机上 `Store` / `AuthSigner` 尚未就绪 |
  | `other` | 表中没有的原因 |
- **成员为什么关闭了业务**：成员关闭业务接纳时，在日志里留一行 `closed business admission`，其中 `caller` 是下表中的一个原因，`first_of_period` 说明它是不是这一段关闭期的第一次。同一段关闭期里每个原因只记一行；成员已经关闭之后，资格确认自己的失败不再记这一行，而是记在 `candidate material proof failed while business admission is closed` 里。恢复时记一行 `candidate material proof succeeded after business admission closed`，其中 `close_callers` 是这段时间里出现过的原因个数。`caller` 的值只会是表里的词，不含函数名和行号；按旧形式（例如 `caller=app.(*materialEligibility).Reprove:422`）匹配日志的采集脚本需要改成匹配这些词。与拒绝代码一样，它们是诊断信息，可能随版本变化。

  | `caller` | 含义 |
  |---|---|
  | `proof_failed` | 一次资格确认得到了否定结论，或者得到的答复无法归类 |
  | `proof_expired` | 上一次资格确认的有效期用完了 |
  | `proof_canceled`、`proof_context_ended`、`proof_run_canceled` | 进行中的资格确认被取消；在窗口结束前就结束了；或者超出了窗口，但此前没有成功过的证明，或者有过拒绝；确认还没开始，后台任务就结束了 |
  | `proof_stopped`、`member_stopping` | 资格确认的后台任务被停止；成员正在停止自己的业务 |
  | `transport_refresh_refused`、`writer_refused` | 成员间连接的资格刷新得到了否定结论；数据库拒绝了一次写入，成员已不被接纳 |
  | `member_absent`、`own_origin_changed`、`origin_registered` | 成员不在观察到的成员名单里；成员的登记地址与已登记的不一致；有成员登记了变化后的地址 |
  | `material_probe_rejected`、`material_startup_rejected`、`material_check_rejected`、`material_pass_rejected` | 信任根档关键文件的检查得到了否定结论：对已发布清单的探测、启动后的第一轮同步、对已安装文件的定期检查、一轮同步 |
  | `other` | 表中没有的原因 |
- **成员数据目录余量与提前交出 leader**（[ADR 0109](../adr/0109-member-serving-state.md) 决策 7）：每个成员每 10 秒对数据目录做一次 `statfs` 并查看 Raft 目录里最新快照文件的大小 `S`（下限 64 MiB）。可用空间低于 `16 MiB + 2 × S`（最小 144 MiB）为 `low`，低于 `8 MiB + S`（最小 72 MiB）为 `critical`；回到更好的级别需要连续两次采样都高于阈值。级别变化时在边沿记一行日志（码 `MEMBER_STORAGE_LOW` 或 `MEMBER_STORAGE_CRITICAL`），带令牌的 `/api/v1/healthz` 的 `storage_headroom`（含诊断检查 `member_storage_headroom`：`ok` 为 `pass`、`low` 为 `warn`、`critical` 为 `fail`）与 `cluster-status` 的 `Storage headroom` 一节给出同一级别；leader 每 30 秒经成员通道提问其他成员的级别并向平台管理员显示控制台横幅。余量不进 `/api/v1/readyz`（`critical` 的 follower 仍可跟随并在空间释放后追上）。leader 进入 `critical` 且维护阶段为 `serving` 时，交接前再次向候选投票成员核对级别，向仍为 `ok` 的投票成员交出领导权（与存储停顿交接共用 5 分钟冷却）；没有 `ok` 的投票成员可交时，leader 继续领导，在此期间对 `business_write` 回 507 `SERVER_STORAGE_FULL`（`X-Gpuworks-Refusal: storage_full`），推理、登录、agent 接入与读照常，同时丢弃并计数指标、照常读取并丢弃日志并按实例与来源周期写入 `warn` 级缺口标记行（`gpuworks: N log lines from <起> to <止> were dropped: member storage critical`），级别回到 `low` 或 `ok` 后自动恢复。
- **存储短暂卡顿**：

```mermaid
stateDiagram-v2
    [*] --> Serving: 成员资格与关键文件证明有效
    Serving --> Grace: 证明到期且无否定结论（存储卡顿 / 暂未答复）
    note right of Grace
        保留 agent 会话与数据通道
        新业务 / readyz 回 503 proof_expired
        窗口: standard 15s / slow-storage 29s
    end note
    Grace --> Serving: 窗口内续期成功（免重新装配）
    Grace --> Withdrawn: 窗口用完 / 否定结论 / 成员停止（5s 排空 -> 503）
    Serving --> Withdrawn: 关键文件不一致 / 成员被撤销（503 member_revoked）
    Withdrawn --> Serving: 问题消除后重新装配并证明通过
```

  - **资格续期宽限**：成员凭最近一次确认过的成员资格接纳请求，后台每隔几秒续期，单个请求不等待它，所以几秒卡顿不会拒绝或拖慢请求。续期得不到答复（卡顿、超时、找不到 leader）时，只要至少一半其他成员仍回答本成员，就继续接纳请求，满 4 个资格确认窗口（`standard` 60 秒，`slow-storage` 116 秒）仍未续上才关闭；与其他成员都断开的成员在一个窗口（15 秒、29 秒）用完时关闭（[ADR 0109](../adr/0109-member-serving-state.md) 决策 11）。
  - **关键文件同步与发布**：向其他成员同步关键文件时，超时、找不到 leader 或一时得不到多数应答不关闭成员；仅当文件与已校验内容不一致、缺失或读不出时才关闭。停机时被命令改写本成员关键文件（如 `gpuworks cluster-storage-tier --set` 改写 `cluster-enrollment/config.json`）后，重启首次检查会按否定结论关闭，同一轮同步随即重新发布（提交时再关闭一次旧发布上的确认），下一次资格确认后即重新开放。关键文件分两档（[ADR 0148](../adr/0148-data-materials-degrade-trust-roots-close.md)）。信任根（主密钥、成员身份、SSH 主机密钥固定、agent 覆盖程序）列在来源发布的清单里，关键文件方面只有它们的否定结论关闭成员：接收新文件、装上新发布或发布新清单都不关闭（新字节写在已确认字节旁边，不替换），其他成员的下一次资格确认按新的发布核对。
  - **数据档文件**：数据档文件（离线镜像、目录包、评测分词器与请求明细、模型图标、批处理文件）不进清单，也从不关闭成员：每个成员每次完整同步时按数据库里的行推导自己应有的文件，缺的按摘要向持有它的成员取回，取不到时只有用到它的请求失败，下一轮再取；行不再引用的文件在连续两次推导都不需要、且写下已超过一个完整同步间隔后删除。
  - **待复制文件宽容**：发布时一时不可达的成员恢复后若回 `MATERIAL_MANIFEST_NOT_RECEIVED` 且库中无回执，来源按待复制处理并在同一轮补发，不关闭来源。确认时逐个问完所有成员再下结论，任一成员的否定结论都会关闭来源。其他成员拒绝确认时，日志写明接收方的码：

  | 码 | 接收方发现了什么 |
  |---|---|
  | `MATERIAL_MANIFEST_NOT_RECEIVED` | 从来没收到过这份清单：清单本身没有索引行，或所列某个文件没有索引行、路径上也什么都没有。自检时有回执也按待复制处理，同一轮的完整复制重新推送并安装；完整复制里，这一轮没有把清单推给它的成员这样回答时关闭来源 |
  | `MATERIAL_MANIFEST_NOT_CURRENT` | 收到过但对不上：字节缺失或不同、主密钥不同、清单指针或成员关系不符、数据目录不可用 |
  | `MATERIAL_MANIFEST_INTERRUPTED` | 检查没得出结论就停了（还没开始接收、拿不到授权、数据库或连接中断），按不可达处理 |
  | `MATERIAL_MANIFEST_INSTALL_FAILED`、`MATERIAL_MANIFEST_NOT_INSTALLED`、`MATERIAL_MANIFEST_CHANGED_DURING_CHECK` | 装不上清单里的文件；装好的文件与清单不符；检查的内容在回答前变了 |
- **资格确认用完而没有否定结论时，业务代际保留一个资格确认窗口**（[ADR 0109](../adr/0109-member-serving-state.md) 决策 9）：
  - **宽限期内不撤业务代际**：资格确认有效期用完且最近一次确认没有得到否定结论（如续期卡在存储上）时，成员保留 agent 会话与数据通道、成员间通道与后台工作，只停调度与控制循环。窗口内（`standard` 15 秒，`slow-storage` 29 秒）业务请求、新 agent 接入、其他成员转发的请求与 `/api/v1/readyz` 回 503 `proof_expired`，管理写入被拒，agent 上报照常落库。
  - **恢复与撤下**：窗口内一次续期成功即立即恢复业务、重启控制循环（无需重新装配）；无答复的续期既不恢复也不撤下；出现否定结论、其他关闭原因、成员停止或窗口用完，则撤下业务并在之后重新装配。撤下时先拒新请求，已接纳请求（含推理流）最多再排空 5 秒（agent 会话保留），超时截断，未开始回答的回 503 `generation_changed` 与 `Retry-After`（成员停止的 5 秒排空与监听器 5 秒关闭并行不相加，之后 10 秒内停下业务，更慢档位随档位加长，见 [ADR 0112](../adr/0112-server-unit-kill-mode-mixed.md)）。日志分别记 `material proof ran out with no verdict`、`material proof is valid again inside the grace window` 与 `material proof grace window ran out`。
- **成员被撤销或失联之后**：
  - **写入**：已被撤销的成员即使仍能连到数据库 leader，写入也在提交前被拒绝，随后它关闭自己的业务；与多数失联的成员本来就提交不了。检查本身失败（写入权被占用、找不到 leader、连接中断、超时）不算拒绝，原样返回给调用方。决定成员资格本身的写入、向空数据库载入备份或导入数据、以及 server 启动时自己的工作不经过这项检查。
  - **读请求和推理请求**：数据库答复本成员已被撤销时立即关闭；后台资格确认按节拍运行（`standard` 5 秒，`slow-storage` 10 秒），被拒后请求回 503 `member_revoked`（此前几秒若先因写拒或重启关闭，代码为 `proof_missing`）。只有针对本成员自己的拒绝才立即关闭（他成员被撤销或维护阶段不触发）。运行中撤销单个成员仅通过移除或更换成员（先离库再撤销，ADR 0137 决策 6）；仅撤销但仍在成员集合里的数据库成员会被其余成员排除在名单外，并由 leader 上的释放工作者按成员 ID 自动移出（不满足安全移除条件时记日志，由管理员按 `member_id` 移除）。续期一直无答复时，对等方仍应答则最多服务 4 个窗口（60/116 秒），失联则 1 个窗口（15/29 秒）后关闭，期间按最后数据应答。日志排查见[排障指南](../how-to/troubleshooting.md#控制面集群的成员拒绝请求)。
  - **成员之间的连接**：凭一个资格确认窗口（15 秒、29 秒）内确认过的成员名单接纳；确认不了时最长沿用到 4 个窗口（60 秒、116 秒），与成员自己接纳请求的上限相同；因此存储卡顿期间被撤销的成员，最长 4 个窗口内仍会被其他成员接受。提交撤销的那个成员立即丢弃名单。已经建立的连接只在建立时核对一次。

## 边界

下面这些是这一版的限制。

- **进行中的流不续传**。故障切换时，已经打开的流式回答、镜像或模型传输随持有它的成员断开；客户端需要重新发起。请求被转发之后发生的失败不会被重试。
- **leader 变化时 agent 保持连接，进行中的推理请求跑完为止，其余的流中断**（[ADR 0096](../adr/0096-inference-streams-survive-a-session-move.md)、[ADR 0110](../adr/0110-session-migration.md) 决策 12）：
  - **会话中继与推理流保活**：agent 的连接留在接受它的成员上，由该成员接入 leader；leader 切换后，该成员改接到新 leader，agent 只再收到一次完整期望状态。已在转发的 `/v1` 推理请求留在原数据通道上跑到结束（原 leader 不再开新流，等流全部结束再关闭），agent 同时向新 leader 重建数据通道；这要求默认的数据通道开启且非 `server_dial`（旧版 agent、`--data-lane=false` 与 `server_dial` 节点上的进行中推理仍中断）。
  - **切换窗口与控制台行为**：切换期间（实测约一秒到数秒）节点可能短暂显示“连接中”，新推理请求可能回 503，等待回答的调用及其他流（日志跟随、终端、传输）中断。控制台实时日志与实时更新会按 `Retry-After` 自动重连（通常不重复已有日志行）；Web 终端不自动重连，因为重连会开新 Shell，页面说明原因并提供「重新连接」。计划外的换主会在页面上方向平台管理员提示何时、从哪个成员换到哪个成员、为什么、该检查什么，可按次确认，24 小时后自动收起；正常停止、升级与成员变更引起的换主不提示。接管时间与原因见「设置 › 版本与更新」的当前版本信息。原因由交出领导权的成员在交接前告诉接手的成员；没有送到时（例如它还是旧版本）显示原因未知，请看它的日志。若接受 agent 连接的成员本身停止，agent 会重连且经其转发的流中断。
  - **断网宽限与容量边界**：agent 与 leader 断网判死（约 30–40 秒）后会话结束，但节点在重连宽限期内（`standard`/`slow-storage` 20 秒，更慢档位按比例放大）经入口在任意成员重连成功就始终保持在线；超时未归才写离线（失联计时仍从会话结束算起）。运行中的实例不受影响。全部业务流量仍经单一 leader，集群提供可用性而非横向扩容。
- **成员密钥在移除或更换成员、加入准入的读取窗口过期、以及从备份恢复时被吊销**。移除、更换与过期准入释放都在运行中吊销（ADR 0137 决策 6、19）：每个运行中的成员在下一次刷新传输策略时（约 1 秒）把吊销写进自己的数据库连接策略，之后的新连接拒绝被吊销的密钥。未进入数据库成员且已过读取窗口的准入，由 leader 上的释放工作者每 30 秒自动吊销，或在同一地址领取新邀请前先行释放；移除后吊销未完成的成员也会在约 30 秒内自动完成吊销。移除或更换的接口等每个成员确认之后才答复，最多等 10 秒；没有确认的成员（例如停着的）在答复的 `revocation_undelivered` 里列出，它们启动时补上，再发一次同样的请求会重新确认。已经建立的连接不切断，所以旧成员要停掉。恢复要求所有成员停机，恢复出来的那个成员从启动起就拒绝被吊销密钥的数据库连接。被吊销的成员自己，写入立即被拒绝，业务在它下一次资格确认时关闭（几秒）。
- **没有恢复时间保证**。故障后恢复写入需要一次 leader 选举和成员重新开放业务，耗时取决于存储的同步写延迟和网络。慢盘上会明显变长；这里不给出任何保证的秒数。安装时确定的[存储档位](#存储档位)决定选举等待时间，它列出的是恢复目标，不是保证。
- **三个成员的存储同时停顿、超过任何档位时，业务会中断**。最长的停顿超过任何档位能容忍的 2.4 秒时，停顿期间没有能提交的 leader，业务请求失败、进行中的流中断，停顿结束后还要一次选举并重新开放业务，中断多长取决于停顿多长。这是环境的限制：产品在这种情形下给出的只有[存储停顿告警](#存储停顿告警)的 `CLUSTER_STALLS_TOO_LONG_FOR_ANY_TIER`，下一步是换更快的存储或负载更低的主机（[ADR 0125](../adr/0125-storage-stalls-against-the-election-timeout.md) 决策 8）。
- **成员不能用单机的命令升级、重启或停止**。`gpuworks upgrade`、`gpuworks restart`、`gpuworks stop` 和控制台里的升级只作用于一台 server，不认识成员自己的服务单元、它的数据库辅助程序和其他成员；在集群成员的安装目录上它们会直接拒绝，不做任何改动。集群用提供集群的发行版的 `gpuworks cluster upgrade` 升级；成员的启停通过它自己的服务单元进行。控制台里的「保存监听地址」与「立即重启」（`PUT /api/v1/server/listen`、`POST /api/v1/server/restart`）在成员上同样拒绝，回 409 `SERVER_SETTING_PER_MEMBER`、不做任何改动：请求落在哪个成员由集群决定，而监听地址与重启都是每个成员自己的。改监听地址要在该成员的主机上编辑它的 `server.yaml`，再经各成员的服务单元逐台重启（一次只重启一个，等集群恢复三个投票成员、该成员就绪后再重启下一个）。
- **集群上不提供功能体验**。体验环境是在处理请求的那台 server 上另起的进程和数据目录，放在集群上只会在某一个成员上运行，换主后留在原成员上，再开一次会在新 leader 上起第二套。所以集群上四个体验接口（`/api/v1/experience` 及其下的 `enabled`、`reset`、`password`）都回 409 `EXPERIENCE_CLUSTER_MEMBER`，控制台不显示体验卡片；要演示请用单机 server。依据见 [ADR 0120](../adr/0120-member-local-data-in-a-cluster.md) 决策 6.5。
- **成员停止时先排空、撤出，最后停辅助程序；时限内停不完的停止以 `failed` 结束**（[ADR 0112](../adr/0112-server-unit-kill-mode-mixed.md)）：
  - **停止顺序与时限**：成员服务单元使用 `KillMode=mixed`，`systemctl stop`/`restart` 与升级换台只给 server 发 SIGTERM。server 先排空进行中请求（5 秒后断开未结束连接），再停下业务（`standard`/`slow-storage` 最多 10 秒），撤出成员，最后自己停辅助程序（等待时限 15 秒；停下后记 `database node stopped`，带 `duration_ms` 与 `exit=interrupt|killed`）。更慢档位按延迟与 50 ms 之比放大等存储的步骤（`slow-storage@200ms` 下业务 25 秒、辅助程序 60 秒，`TimeoutStopSec` 为 105 秒；默认 30 秒），外层 5 秒排空与等 leader 的 5 秒不变。空闲成员一秒内停完并以 `inactive` 结束，server 退出后 systemd 用 SIGKILL 清理残留进程。停止过的 server 进程不在同一进程里重跑。
  - **主动交出领导权**：停辅助程序前，若本成员是数据库 leader 且还有别的投票成员，先请数据库进程主动交接给 Raft 选出的投票成员（优先日志已追上者，不看就绪状态），避免其余成员等一次选举超时。交接排在停止中写入结束、连接池关闭之后，最多等最长选举计时（`slow-storage@160ms` 4.8 秒，最少 1 秒）。日志按结果记 `database leadership handed over`（`CLUSTER_LEADERSHIP_HANDED_OVER`）、`database leadership handover skipped`（`CLUSTER_LEADERSHIP_HANDOVER_SKIPPED`，`reason=not_leader|no_other_voter`）或 `database leadership not handed over`（`CLUSTER_LEADERSHIP_NOT_HANDED_OVER`，`reason=node_unreachable|refused|timed_out|no_successor`，随后照常停止并由其余成员选举）。
  - **有多数派与无多数派时的停止中写入**：停止开始 5 秒后，仍在找 leader 或排队等写入的调用在再等一个选举窗口后放弃；已连到 leader 的写入从不截断，因此有多数派时会话结束、插件状态与最后一次用量落库照常提交。无多数派时（如另两个成员已停或故障）写入提交不了：未发出的记 `a write of the stopping member was not sent`（读仅 Debug 级记 `a read of the stopping member was not sent`），提交途中失联的记 `the outcome of a write of the stopping member is unknown`，每行带 `class`（用量的最后一次落库为 `final_usage`，其余为 `other`）；最后汇总 `the stopping member gave up database calls it could not complete without a database leader`（带各类合计 `writes_not_sent`、`writes_outcome_unknown`、`reads_not_sent`，以及其中用量最后一次落库的 `final_usage_writes_not_sent`、`final_usage_writes_outcome_unknown`），停止仍以 0 退出、`inactive` 结束；最后不到一分钟的用量增量可能丢失（`final token usage flush failed`），但不会重复计算。
  - **超时与失败收尾**：若进行中工作在时限内停不完（如忽略取消的请求或用满余量的插件），server 非零退出、单元以 `failed` 结束（错误 `stop joined business generation` 或 `close server resources`）。发生停止失败或超时时，失败处即刻记录 `cluster member stop step failed`（带 `step`、可选 `substep`、`code` 与 `err`），进程退出日志 `server exited` 同样携带稳定错误码 `CLUSTER_MEMBER_STOP_TIMED_OUT`（超时）或 `CLUSTER_MEMBER_STOP_FAILED`（其余失败）及 `params.step`（业务排空阶段再附 `params.substep`）；超过 `TimeoutStopSec` 则由 systemd 发 SIGKILL 记 `timeout`。被杀的辅助程序留下的 Raft 日志仍保持一致，下次启动照常恢复。
- **少于三个成员不受支持，也不要手工移除成员**。集群只剩两个成员时，数据库辅助程序只保留一个投票成员，另一个成员不再接收数据，再有一台故障集群就停止服务。成员所在的主机故障后，把它留在成员集合里：三个投票成员剩下两个，仍能提交写入。列出、移除与更换成员有管理接口（ADR 0137 决策 6），企业版命令与真机验证之前，主机故障后仍把它留在成员集合里。成员离开、失去投票权，或有投票成员连不上时，集群状态报告显示 `Overall: degraded` 并写明原因，不再显示 `ready`；集群还在组建时不算：最近一次准入成员后的五分钟内，且从未吊销过成员。

> [!CAUTION]
> **禁止从拷贝的数据目录或虚拟机快照启动任何成员。**
>
> 被移除成员留下的数据目录原样再启动也选不出 leader、不会对外服务（多个被移除成员一起启动亦然），前提是每次配置变更最多差一个投票成员、变更均经 Raft 日志，且**任何成员的持久状态永不回退**（ADR 0137 决策 17）。从拷贝目录或虚拟机快照启动任何成员（不论是否已被更换）都会使持久状态回退、破坏 Raft 保证：回退成员可能与其他成员选出 leader 导致已提交写入丢失，或带着旧数据另成一个集群。要回到过去的状态，必须使用下面的集群备份与恢复。

- **备份是手动的，恢复要停掉整个集群**：
  - **在线备份与前置核对**：集群不自动备份。任一成员可在集群正常服务时将数据库完整镜像、主密钥、集群身份以及数据库引用的数据档文件（目录包、离线镜像、评测 tokenizer 与请求明细、模型图标、批处理文件）连同 SSH 主机指纹、agent 覆盖文件按成员读取路径写成一个归档。写归档前先核对信任根档文件：缺失信任根文件拒绝备份（`CLUSTER_BACKUP_MATERIAL_MISSING`，列全部缺失文件），信任根文件不可读或非普通文件亦拒绝（`CLUSTER_BACKUP_MATERIAL_INVALID`），不留半份归档；本机缺失的数据档文件会先在期限内从可达成员按摘要取回，仍取不到的不进归档并在清单与命令输出中逐个列出（类别、键、`MATERIAL_NOT_ON_THIS_MEMBER`），备份不因此失败（[ADR 0148](../adr/0148-data-materials-degrade-trust-roots-close.md)）。SSH 主机指纹与 agent 覆盖文件不被库引用，有则打入归档并按清单核对。单机 `gpuworks upgrade` 备份不适用于集群（复制库不接受其快照方式）。
  - **离线恢复与重新加入**：恢复时必须停掉全部成员，由取备份的成员重建数据目录（原路径或另一个空目录均可），其余两个成员重新加入。恢复先核对归档里的信任根档文件完整且一致，否则拒绝并不留痕迹；归档中缺失的数据档文件不拒绝恢复，启动后由后台补齐在持有者在线时取回。恢复出的成员仅保留归档副本记录（不保留旧成员副本记录、回执与清单发布），另两成员加入后重新发布清单并同步，因此非原种子或不同数据目录路径亦可恢复。归档中名实不符的复制副本（损坏缓存）会被丢弃并以 `CLUSTER_RESTORE_REPLICA_COPY_DISCARDED` 报告个数与路径（恢复照常完成，应检查原盘）。归档之后的写入和登录会话在恢复后不存在。

> [!CAUTION]
> **恢复之后，各成员恢复之前的数据目录严禁再用来启动成员**，应当删除（需保留时移出服务单元使用的路径）。
>
> 恢复会向复制库与恢复出的成员身份写入更高的**集群代际**（后加入成员从复制库取得，见 [ADR 0137](../adr/0137-membership-and-cluster-generation.md)）。成员每次资格确认时经注册监听器询问其他成员的代际（每成员 2 秒超时，不随存储档位放大；首次开放业务前等待本轮问完，之后后台询问）：
> - 旧数据目录启动的成员只要问到或被问到同集群更高代际的任一成员，即拒绝开放业务（已开放的在下一次资格确认时关闭）：`readyz`、业务请求与 agent 接入回 503，拒绝代码 `cluster_data_superseded`、产品码 `CLUSTER_DATA_SUPERSEDED`（参数 `generation`、`superseding_generation`、`peer`），不带 `Retry-After`，日志记 `this member's data is superseded by a restore of the cluster; it refuses business`，直至进程停止（旧数据成员仍可能在库里选出 leader，但绝不开放业务）。
> - 若联系不到任何恢复出的成员（均停机或网络不通）则无法察觉并照常开放；判定不落盘，重启后需重新问到才会再关闭。恢复更早无代际版本的备份不写代际，升级后重新备份才具备该保护；恢复后不可降级到不认识 `generation` 字段的版本。
- **首次启动慢**。新数据库上的迁移逐个提交并同步到多数成员。
- **集群上不能装插件**。插件包与它的安装记录还不在成员之间复制，装上的包只会在一个成员上，换主后新 leader 上没有它。所以集群成员上，插件的安装与升级（控制台、接口与 `gpuworks plugin install`、`upgrade`）以 `PLUGIN_CLUSTER_UNSUPPORTED` 拒绝；数据目录装有插件时，建集群与准备加入以 `CLUSTER_PLUGINS_INSTALLED` 拒绝并列出插件，先卸载再执行（[ADR 0120](../adr/0120-member-local-data-in-a-cluster.md) 的修订（2026-12-09））。
- **只支持 Linux amd64 成员**；辅助程序是唯一使用 cgo 的制品。

## 成员证书

成员之间的每一条连接都是双向 TLS：数据库辅助程序之间的复制、server 对数据库的连接、成员通道、注册监听器上的成员路由。每次建立连接都按当前时间校验对方的成员证书，过期的证书连不进来。依据见 [ADR 0119](../adr/0119-member-certificate-renewal.md)。

```mermaid
flowchart LR
    Issued["签发 / 续期\n有效期 365 天"] --> Renew["剩余不足 122 天\n自动向 leader 申请续期"]
    Renew --> Hot["server 连接热生效\n（新连接立即可用）"]
    Hot --> Restart["在旧证书到期前逐台重启成员\n（让数据库辅助程序加载新证书）"]
    Restart --> Backup["重启完成后重做一次集群备份"]
    Renew -.->|停机错过到期时间| Expired["证书过期无法续期\n移除成员并重新加入"]
```

> [!IMPORTANT]
> **续期后必须逐台重启成员并重做备份**：当前版本的数据库辅助程序只在启动时读取成员证书。收到 `database process presents an earlier member certificate` 日志后，请在旧证书到期前逐台重启成员（每次重启一台，待集群恢复三个投票成员并就绪后再重启下一台），全部完成后重新做一次集群备份。

- **有效期**：每个成员证书都是 365 天，首节点初始化、加入、续期都一样。
- **续期**：剩余不足 122 天（三分之一个有效期）时，成员用当前证书向数据库 leader 申请续期，换来的新证书用同一个密钥，覆盖同样的地址，有效期重新算满 365 天。新证书写进 `<数据目录>/cluster-enrollment/server.pem` 以及数据库自己的两份副本。server 自己的连接不重启就换上新证书，之后建立的连接出示它，已经建立的连接不受影响。
- **续期之后要重启一次成员**：这一版的数据库辅助程序只在启动时读取证书，续期之后它在复制连接上仍出示旧证书，直到这个成员重启。所以每个成员续期之后，要在旧证书到期之前重启它一次，一次只重启一个，等集群恢复三个投票成员、该成员就绪后再重启下一个；不重启的话，旧证书到期时这个成员的复制连接就断开。日志 `database process presents an earlier member certificate` 和 `certificate_expires_at` 都会提示这件事。辅助程序支持重新读取证书之后，这一步就不再需要。
- **续期之后重做一次备份**：备份里存的是备份那一刻的证书。续期之前取的备份带着旧证书，旧证书到期之后不能再用它恢复。
- **日志**：续期成功记 `member certificate renewed`。失败记 `member certificate renewal failed`，被拒绝记 `member certificate renewal refused`（`code=CLUSTER_CERTIFICATE_RENEWAL_REFUSED`：成员已被吊销，或接纳记录与证书不符），都带 `expires_in_days`，按 1 分钟起、最长 1 小时的间隔重试。数据库辅助程序还在出示旧证书时，记 `database process presents an earlier member certificate`，要在 `database_not_after` 之前重启这个成员。续期之后仍落在集群根证书最后 122 天里时记 `WARN` 的 `member certificate renewal is limited by the cluster authority's expiry`（带 `not_after`），不每分钟重试，12 小时后再看；已安装的证书文件读不出或校验不过时记 `WARN` 的 `installed member certificate is not taken; this member keeps presenting its current one`（带 `not_after` 与 `err`），成员继续出示内存里的证书。
- **看到期时间**：带令牌的 `GET /api/v1/healthz` 里的 `certificate_expires_at` 是这个成员出示的证书中最早的到期时间。离现在不足 122 天说明续期一直没有成功。`cluster-status` 的 `Member certificates` 一节（诊断包里的状态报告同样有）每个成员一行：这次握手读到的、它在注册监听器和数据库端口上出示的证书中最早的到期时间与剩余天数；进入最后三分之一的有效期（续期本该已经发生）标 `warn`，已经过期的标 `critical`。两处都没读到这个成员的证书时写 `unknown` 并写明每处的原因：端口不通、`not a member certificate of this cluster`（不是本集群根证书签发的）、`another member's key`（出示的是别的成员的密钥）、`a certificate for another host`（没有 leader 报的成员密钥可比时，证书不是签给连上的这个地址的）、`no certificate read`（握手没完成）。
- **过期之后**：证书已经过期的成员（例如停机超过了到期时间）不能再续期，日志记 `member certificate expired`。其余两个成员照常服务。把它从集群里移除，清掉这台主机的集群状态，再用新邀请让它重新加入；它会得到新的密钥和证书。两个成员同时过期时集群已经失去多数，只能从备份恢复。
- **降级到不能续期的版本**：首节点第一次续期时，把副本库目录里的传输标记 `gpuworks.db.dqlite/.transport-required` 改写成不含证书的新形式。此后换回不能续期的版本，旧版本按含证书的旧形式核对标记，对不上就拒绝打开数据库。要降级，先在这个成员停机时把标记改回旧形式：把 `gpuworks.db.dqlite/.transport/` 里的 `config.json`、`ca.pem`、`member.pem`、`member.key` 依次写成「字节数:内容」，对整串算 SHA-256，十六进制加一个换行写进 `.transport-required`，属主不变、权限 0600。加入的成员没有传输标记，不受影响。
- **集群根证书**有效期 10 年，这一版不能轮换。

## 存储档位

集群的每次提交都要等多数成员完成一次同步写。数据库在一段时间联系不上 leader 后重新选举，这段时间由存储档位决定，三个成员必须相同。档位在安装时确定，由首节点记录在 `<数据目录>/cluster-enrollment/config.json` 的 `storage_tier` 里（`standard` 不写该键），其余成员加入时从集群取得。

| 档位 | follower 发起选举前的等待 | 适用存储 | 杀掉 leader 进程后的恢复目标 |
|---|---|---|---|
| `standard` | 150–300 ms | 同步写不出现 150 ms 以上停顿 | 10 秒 |
| `slow-storage` | 0.75–1.5 s | 同步写有数百毫秒到数秒的停顿（如共享的网络存储） | 6 秒 |

恢复目标来自小样本实测，不是对其他存储的保证。三个成员的存储同时停顿数秒时，两个档位都会有请求失败。

带延迟后缀的档位规则（如 `slow-storage@100ms`）：

- **格式与兼容**：档位名后可写整数毫秒（10–200），一种时间只有一种写法——等于档位原值（`standard` 10 ms、`slow-storage` 50 ms）直接写作该档位，其余一律写在 `slow-storage` 上（`standard@50ms` 记为 `slow-storage`）。仅本版本及之后认识带延迟写法，更早的 server 读到会拒绝启动。
- **随延迟推导的数据库计时**：心跳间隔 = 延迟 × 1.5；选举超时 = 延迟 × 15（leader 超时收不到多数应答即让位，follower 等一到两个选举超时发起选举）。成员资格授权的重试时间（两个选举超时加一次提交，2.2–4.7 秒；延迟约 140 ms 以上时选举可能长于此上限）与恢复目标（加上两个多出的选举超时）随之联动。
- **超过 50 ms 时的联动与固定项**：延迟超过 50 ms 时，业务层 leader 观察有效期（3 秒 → 100 ms 时 6 秒、200 ms 时 12 秒）与成员间 Raft/成员路由断连计时（同为 3/6/12 秒）按比例放大，避免正常选举导致全员拒服。成员连 leader 执行 SQL 的连接固定 3 秒不放大（防止失联写事务长时间卡住 leader 写锁而拖垮 5 秒时限的授权与证明写入）。成员资格授权本身的 5 秒时限（4.7 秒重试上限由此而来）与材料资格证明窗口也不随延迟变化。
- **生效与滚动变更**：server 启动时读取配置，修改后须重启生效；三成员应保持一致，逐个重启并存的条件是较慢一方的 3 个心跳间隔不超过较快一方的选举超时。企业版通过 `gpuworks cluster-storage-tier` 查看和变更。

## 数据库 leader 为什么换了：角色记录

数据库 leader 每换一次，在途的业务请求、终端和日志跟随会被切断，agent 的会话要向新的 leader 重新登记。每个成员的 server 日志（集群安装的成员是 `<安装目录>/logs/server.log`；[收集诊断信息](../how-to/troubleshooting.md#控制面集群诊断包里有三个成员的记录)把三个成员的都带走，放在 `members/<成员>/` 下，角色记录另抽出为 `role-events.log`）都记下本成员的数据库进程在 Raft 里做了什么、为什么，一直开着，不需要调试构建：

- `cluster database role event`：数据库进程的一条角色记录。`observed_at` 是事情发生的时间（数据库进程的时钟，纳秒），日志行自己的时间晚不到一秒。
- `cluster database leader changed`：本成员认到了新的 leader。写明原来的 leader（`old_leader`）、新的 leader（`new_leader`，成员 id）、任期（`term`）、本成员是不是新的 leader（`leads`）、本成员看到的原因（`reason`）和本成员没有 leader 的时长（`without_leader_ms`，按数据库进程的单调时钟量，不受校时影响）。
- `cluster database leader kept after a campaign`：本成员发起过选举，但随后跟随的还是原来的 leader（`leader`），任期没有变。它不是 leader 变化，查 leader 变化时只看上一条。同一个成员丢掉 leader 又重新当选是一次变化：上一条里 `old_leader` 与 `new_leader` 相同，`old_term` 与 `term` 不同。
- `business follows a new database leader`：本成员业务层开始把请求发给新 leader（`agent_sessions_closed` 为主动关闭以促使重连的会话数，依据见 [ADR 0110](../adr/0110-session-migration.md) 决策 11）：
  - **数据通道退役**：声明了 `datalane.retire` 的 agent 数据通道不随会话立即关闭，而是等推理流跑完后再关，起止分别记 `data lane retiring`、`data lane retired`（带 `reason=leader_changed`、`tunnel_streams`、`notice=sent|failed`（`sent` 仅表示已交 yamux 发送队列）与 `duration`）。
  - **中继改接与断连原因**：若中继先于本次观察将会话移到新 leader，`agent_sessions_closed` 为 0（本成员中继改接记 `reason=leader_changed`，他成员中继来的会话退役记 `reason=session_closed`）。旧 leader 写 ctrl 时中继断开记 `reason=ctrl_write_failed`（数据通道仍退役）；agent 30 秒不读 ctrl 写超时则直接关闭不退役。原因同时记在 `agent disconnected` 的 `reason` 上。
  - **退役通道失联与停机不写离线**：经成员通道到达的退役通道不再答 ping 时约 4 秒内关闭（记 `retiring data lane stopped answering` 及同一 `notice`），未开始回答的推理请求回可重试 503、已开始的截断；直连 leader 的退役通道不做该检查。成员停止时自有会话以 `reason=stopping` 结束、中继会话在 leader 以 `session_closed` 结束，且带 `relayed=true` 的会话以 `session_closed`/`ctrl_write_failed`/`relay_lost` 结束时都不写节点离线（真不归来的 agent 在末次心跳后约 90–120 秒由过期清扫标离线）。

`event` 的取值：

| `event` | 谁写 | 含义与要看的字段 |
|---|---|---|
| `state` | 每个成员 | 角色变化，`old` → `new`（`FOLLOWER`、`CANDIDATE`、`LEADER`，`UNAVAILABLE` 是启动前和停止后）；`id`、`address` 是本成员 |
| `election_start` | 发起选举的成员 | `reason=election_timeout`：这么久没听到 leader（`since_leader_contact_ms`，不小于选举超时 `timeout_ms`）；`reason=transfer_requested`：原 leader（`from`）要求它接手 |
| `election_retry` | 候选成员 | 一轮选举没拿到多数票，再来一轮 |
| `pre_vote_won`、`election_won` | 候选成员 | 预投票通过；当选，`votes`/`voters` 是得票与投票成员数，`term` 是新任期 |
| `vote_reply` | 被请求投票的成员 | `candidate` 是谁，`granted=1/0`，不给票时 `reason` 是 `has_leader`（它还听得到 leader）、`local_term_higher`、`log_or_earlier_vote`、`installing_snapshot`；`disrupt_leader=1` 表示这是一次交接 |
| `step_down` | 原 leader | `reason=no_majority_contact`：一个选举超时内没有收到多数成员的应答，`peer_ack_age_ms` 是每个其他成员 `id:角色:上次应答距今毫秒`（`-1` 为从未应答）；`reason=higher_term`：`from` 那个成员已经进入更高的任期 |
| `term_bump` | 跟随的成员 | 从 `from` 听到更高的任期 |
| `following` | 跟随的成员 | 开始跟随 `leader`（`leader_address`）；同一个 leader 在新任期重新当选时也写 |
| `transfer_start`、`transfer_end`、`transfer_timeout` | 原 leader | 把 leader 交给 `to`；`result=leadership_left` 是交出去了，`still_leader` 是没交成 |
| `membership_request`、`configuration` | leader；每个成员 | 成员集合或角色的变更请求（`op=add/assign/remove`）；收到的新成员表 `members=id:角色,…` |
| `snapshot_take`、`snapshot_install` | 每个成员 | 做了一次快照、装入了 leader 发来的快照；`took_ms` 是用时，`status` 是 `ok`、`failed`（带 `code`）或 `unfinished`。不到 250 毫秒的每 10 分钟只写一条 |
| `slow_step` | 每个成员 | 数据库进程主循环里的一步用了 `took_ms` 毫秒（达到 100 毫秒才写）：`step` 是 `recv`（处理一条消息）、`tick`、`apply`（应用已提交的日志，`entries` 条）、`fsm_apply`（其中一条）、`snapshot_begin`、`snapshot_restore`。这一步进行时本成员既不发心跳也不应答 leader |
| `loop_late` | 每个成员 | 数据库进程的主循环晚了 `late_ms` 才轮到（进程没被调度，或循环里有一步太久）；达到 250 毫秒才写 |
| `slow_log_write` | 每个成员 | 一次 Raft 日志落盘用了 `ms` 毫秒；达到 500 毫秒才写 |
| `local_append_failed`、`failstop` | 写本地日志失败的成员 | 从 `index` 起的一次 Raft 日志落盘失败（`code` 是 Raft 的错误码，磁盘满是 22，其他 I/O 错误是 18），而其他投票成员已经提交了其中的条目（`commit`，本成员已落盘到 `last_stored`）。这些条目本成员既不能丢，也存不下，于是停止参与集群（`failstop`），数据库进程以状态 75 退出，server 随之退出并写一条 `dqlite helper stopped code=CLUSTER_DATABASE_LOCAL_WRITE_FAILED`，带数据目录 `path` 和它所在文件系统的 `available_bytes`、`total_bytes`。服务单元重新拉起这个成员后，它从磁盘上已有的日志接着向 leader 追。两条都按错误记录，不占每分钟 240 条的上限（见下文）；一次停止可能有几条 `local_append_failed`（每个待完成的写一条），`failstop` 只有一条 |
| `peer_connect_failed`、`peer_send_failed` | 每个成员 | 到另一个成员（`peer`、`peer_address`）的连接失败（第 `attempts` 次）、发送失败 |
| `peer_connected`、`peer_accepted`、`peer_disconnected` | 每个成员 | 到另一个成员的连接建立（试了 `attempts` 次，用时 `took_ms`）、接受了它连过来的连接、连接断开（`dir=out` 是本成员连出去的，`dir=in` 是对方连进来的） |
| `peer_io` | 原 leader；发起选举的成员 | 每条记录最多两个成员，成员多时连写几条；数据库进程记住最先见到的八个成员。紧跟 `step_down reason=no_majority_contact`（`trigger=step_down`）和 `election_start reason=election_timeout`（`trigger=election_start`）：每个其他成员 `id:send=…:sent=…:recv=…:out=<状态>/<毫秒>:in=<条数>/<毫秒>`。`send` 是上一条给它的消息交给连接距今多少毫秒，`sent` 是上一次写完成距今，`recv` 是上一次从它读到消息距今（`-1` 为从未）；`out` 是连出去的连接的状态（`up`、`trying`、`down`）和进入该状态多久，`in` 是它连进来的连接数和上次变化多久 |
| `tcp` | 每个成员 | 内核对数据库进程持有的每条 TCP 连接的记录，按对端地址和方向汇总：除了成员之间的连接，本成员自己的 server 和其他成员的 server 连到数据库端口的连接也算在内，所以会有一条对端是本成员自己地址的 `/in`。`peers=<地址>/<out 或 in>;…`：连接数 `n`，上次发出数据、收到数据、收到确认距今的毫秒（`sent`、`recv`、`ack`），重传定时器 `rto`（毫秒）与已退避的次数 `backoff`，未确认的包数 `unacked`，往返时间 `rtt_us`；`max_rto`、`max_backoff`、`max_unacked`、`retrans`（重传包数）是上一条 `tcp` 记录以来的最大值和累计。角色变化之后必写一条（`trigger=role_change`）；平时只在有连接正在重传，或重传定时器达到半个选举超时（不低于 400 毫秒，内核的最小值是 200 毫秒）时写，每 10 秒至多一条（`trigger=interval`） |
| `health` | 每个成员 | 一段时间内量到的最大延迟：主循环晚到（`loop_late_max_ms`）、日志落盘（`log_write_max_ms`）、某个跟随成员两次应答的间隔（`ack_gap_max_ms`，`ack_gap_peer_<id>_max_ms`）、leader 两条消息的间隔（`leader_gap_max_ms`）；`*_over=a/b/c/d` 是达到 100、250、750、3000 毫秒的次数。角色变化之后必写一条（`trigger=role_change`），平时每分钟只在超过选举超时的一部分时写（`trigger=interval`） |
| `app` | 每个成员 | 数据库进程自己的告警（调整角色、加入集群） |
| `proxy_closed` | 每个成员 | 一条经本成员到它自己数据库节点的连接没有道别就断了；健康的集群每秒有好几条，所以每 10 分钟只写一条并带略去的条数 |
| `dropped` | 每个成员 | 有记录没写出来：`reason=reader_behind` 是 server 没来得及读，`library_queue_full` 是数据库进程内的队列满了 |

**日志限流与排序机制**：

- **按类节流**：重复出现的情况（`loop_late`、`slow_log_write`、`slow_step`、单成员连接失败、同一 `app` 告警）每 10 秒写一条，带 `suppressed` 计数。失联成员反复选举产生的 `election_start`、`election_retry`、`pre_vote_won`、对同一候选的 `vote_reply`、候选/跟随间 `state`、角色变化后 `health`，以及按成员和方向计的 `peer_connected`/`peer_accepted`/`peer_disconnected`，均先照常写 6 条，之后每 10 秒一条（选举类安静满 1 分钟后重置）。
- **每分钟总量上限**：server 对普通角色记录每分钟最多记 240 条（超出计数并在下一分钟记 `cluster database role events suppressed suppressed=…`）；`step_down`、`election_won`、`following`、`dropped`、`local_append_failed`、`failstop`、进出 `LEADER` 的 `state`、伴随让位/选举/角色变化的 `peer_io` 与 `tcp` 以及 leader 变化汇总单列限额每分钟 1200 条（每种首条必写，超出记带 `kind=leadership` 的抑制行）。
- **异步交出与时序**：数据库进程将记录写入内存定长队列、另一线程每 0.2 秒交出一次（写不出则丢弃并计数，绝不阻塞 Raft 主循环）；相邻日志行顺序可能与实际发生差零点几秒，排先后请以 `observed_at` 为准。

**怎么读一次 leader 变化**：先在三个成员的日志里找同一时刻的 `cluster database leader changed`，`reason` 说的是这个成员自己看到的；说 `not seen by this member` 时到另外两个成员的日志里看。然后按下面对照：

| 看到的记录 | 结论 |
|---|---|
| 原 leader：`step_down reason=no_majority_contact`，`peer_ack_age_ms` 里两个成员都超过选举超时（下面三行按紧跟它的 `peer_io`、`tcp` 细分） | 原 leader 一个选举超时内没收到应答。再看它此前的 `health`、`loop_late`、`slow_log_write`：`loop_late` 大是它自己没被调度；都正常则是网络或另外两个成员的问题，到它们的日志里看同一时刻的 `loop_late`、`slow_log_write` |
| 其后的 `peer_io trigger=step_down`：两个成员 `send`、`sent` 都小（不到一个心跳间隔的几倍），`out=up`，`recv` 超过选举超时 | 发出去了，没有回来。看同一时刻的 `tcp`：`backoff` 大于 0、`max_rto` 接近或超过选举超时、`unacked` 不为 0，是包在网络上丢了、内核在重传，重传间隔比选举超时长；`tcp` 正常则对端收到了但没有应答，到对端的日志里看 `loop_late`、`slow_step`、`slow_log_write` |
| 其后的 `peer_io`：`send` 或 `sent` 本身就超过选举超时 | 本成员没有发：`send` 大是主循环没有产生心跳（看 `loop_late`、`slow_step`），`send` 小而 `sent` 大是写卡在连接上 |
| 其后的 `peer_io`：`out=trying` 或 `out=down`，此前有 `peer_disconnected`、`peer_connect_failed` | 连接正在重建。`peer_connected` 的 `took_ms`、`attempts` 是重建用了多久 |
| 某个跟随成员：`election_start reason=election_timeout`，原 leader 没有 `step_down`，而是随后 `step_down reason=higher_term from=<那个成员>` | 那个跟随成员这么久没听到 leader 就发起了选举。看它的 `since_leader_contact_ms` 和此前的 `health`（`leader_gap_max_ms`）、`loop_late`：自己的循环晚到，说明是它这一侧的问题；循环正常而 leader 的消息间隔大，是 leader 那一侧或两者之间的网络 |
| 原 leader：`transfer_start`，目标成员：`election_start reason=transfer_requested` | 有人要求交接（升级命令，或成员正常停止） |
| 某个成员的数据库进程刚启动：`following` 之后不到一秒出现 `slow_step step=apply entries=<N> took_ms=<几千>`，随后 `loop_late` | 重启的成员在第一次听到 leader 时，把上一次快照之后的全部日志（最多约 1024 条）在主循环里一次应用完，这几秒里它不应答。用时随条数增长，与数据库总大小无关。此时若另一个成员也不在，leader 会因为收不到多数应答而让位 |
| 原 leader 的日志在那一刻中断，重新开始于 `state old=UNAVAILABLE` | 原 leader 的进程退出或被重启 |
| 原 leader 中断前最后是 `local_append_failed` 与 `failstop`，随后 `dqlite helper stopped code=CLUSTER_DATABASE_LOCAL_WRITE_FAILED` | 原 leader 写不进自己的日志（`code=22` 是磁盘满），停下并退出。看 `available_bytes`；清出空间后服务单元拉起的成员自己追上，不需要别的操作。另外两个成员照常选出新 leader，已确认的写入都在 |

例子（三个成员，原 leader 的数据库进程被冻结 2 秒）。跟随成员的 `health` 里自己的循环正常（`loop_late_max_ms=23`），原 leader 恢复后的第一条记录是 `loop_late late_ms=1990`：问题在原 leader 自己这一侧。

```text
# member 13029695054750815211 (10.240.4.6), a follower: it stopped hearing the leader and won the election
time=2026-11-23T22:50:56.000Z level=WARN msg="cluster database role event" observed_at=2026-11-23T22:50:55.994851832Z event=election_start reason=election_timeout term=2 leader=12341872649424584096 since_leader_contact_ms=1257 timeout_ms=1193
time=2026-11-23T22:50:56.000Z level=INFO msg="cluster database role event" observed_at=2026-11-23T22:50:55.995559204Z event=pre_vote_won term=2 next_term=3
time=2026-11-23T22:50:56.000Z level=WARN msg="cluster database role event" observed_at=2026-11-23T22:50:56.000035853Z event=health trigger=role_change election_timeout_ms=750 loop_late_max_ms=23 loop_late_n=565 loop_late_over=0/0/0/0 log_write_max_ms=32 log_write_n=330 log_write_over=0/0/0/0 leader_gap_max_ms=164 leader_gap_n=651 leader_gap_over=83/0/0/0 leader_gap_peer_12341872649424584096_max_ms=164
time=2026-11-23T22:50:56.203Z level=INFO msg="cluster database role event" observed_at=2026-11-23T22:50:56.019313298Z event=election_won term=3 votes=2 voters=3
time=2026-11-23T22:50:56.203Z level=INFO msg="cluster database leader changed" old_leader=12341872649424584096 new_leader=13029695054750815211 term=3 this_member=13029695054750815211 leads=true reason="this member started an election: election_timeout since_leader_contact_ms=1257 timeout_ms=1193" observed_at=2026-11-23T22:50:56.019320067Z without_leader_ms=24
time=2026-11-23T22:50:56.819Z level=INFO msg="business follows a new database leader" new_leader=13029695054750815211 this_member=13029695054750815211 leads=true learned="leader observation" agent_sessions_closed=0 old_leader=12341872649424584096 since_last_observation_ms=2381

# member 12341872649424584096 (10.240.4.7), the leader before: its own loop was 1990 ms late, then it met the higher term
time=2026-11-23T22:50:56.828Z level=WARN msg="cluster database role event" observed_at=2026-11-23T22:50:56.751267272Z event=loop_late late_ms=1990 period_ms=75
time=2026-11-23T22:50:56.829Z level=WARN msg="cluster database role event" observed_at=2026-11-23T22:50:56.754016735Z event=step_down reason=higher_term was=leader term=2 new_term=3 from=3297041220608546238 from_address=10.240.4.5:9061
time=2026-11-23T22:50:56.829Z level=INFO msg="cluster database role event" observed_at=2026-11-23T22:50:56.765822683Z event=following leader=13029695054750815211 leader_address=10.240.4.6:9061 term=3
time=2026-11-23T22:50:56.829Z level=INFO msg="cluster database leader changed" old_leader=12341872649424584096 new_leader=13029695054750815211 term=3 this_member=12341872649424584096 leads=false reason="this member stepped down: higher_term from=3297041220608546238 new_term=3" observed_at=2026-11-23T22:50:56.765822683Z without_leader_ms=11
```

## 存储停顿告警

> [!TIP]
> **告警判定与处置速查**：单成员在最近 15 分钟内有 3 分钟的日志落盘或主循环延迟超过 `选举超时 ÷ 1.25` 即触发告警（纯提示，不自动换档、不影响 readyz）。
> - `CLUSTER_STALLS_EXCEED_TIER`：按建议用 `gpuworks cluster-storage-tier --set` 逐台滚动升档，或停全群后 `--offline` 一步到位。
> - `CLUSTER_STALLS_TIER_RECORDED`：更慢档位已记录，重启成员生效。
> - `CLUSTER_STALLS_TOO_LONG_FOR_ANY_TIER`：停顿超过 2.4 秒上限，须升级磁盘或降低主机 I/O 负载。

成员用自己的 `health` 角色记录判断本成员的存储是否跟得上档位（[ADR 0125](../adr/0125-storage-stalls-against-the-election-timeout.md)）。数据库辅助程序在日志写达到选举超时的五分之四、主循环晚到达到选举超时的四分之一、或 `ack_gap`/`leader_gap` 达到选举超时的一半时写出那一分钟的 `health`（本成员卸任 leader 或发起、重试选举时也写一条，带此前测得的值）；server 读每一条（包括超过每分钟 240 条上限、没写进日志的），取本成员自己的两项：日志写 `log_write_max_ms` 与主循环晚到 `loop_late_max_ms`，较大的一项超过选举超时 ÷ 1.25（`slow-storage` 是 600 毫秒）时，这一分钟算作超过。`ack_gap` 与 `leader_gap` 量的是别的成员，不计入。日志写的写出门槛与 server 的门槛相同，所以日志写超过门槛的每一分钟 server 都能看到。

- 最近 15 分钟里有 3 分钟超过，告警成立，server 日志写一行 `WARN` 的 `cluster database storage stalls past the storage tier`；之后连续 15 分钟没有超过才解除，写一行 `INFO` 的 `cluster database storage stalls cleared`。窗口在 server 内存里，server 重启后清空；数据库进程被原地重启时保留。
- 重启与升级中的停顿不计入：数据库进程启动后、在首次看到 leader 之前及之后 90 秒内的记录，以及本成员等待集群升级期间与之后 75 秒内的记录，都直接丢弃。启动时重放日志、加入集群、选举带来的停顿不说明存储慢（全员停机错峰启动时，先启的成员在形成多数、首次看到 leader 后才开始重放与选举，因此 90 秒从首次看到 leader 起算）；数据库进程每分钟读一次测量值，90 秒盖住带着这些停顿的第一条记录，之后的停顿照常计入。所以重启本身不会带来换档建议，一次启动之后告警最快约 4 分钟成立；重启几分钟后仍有的停顿是存储本身的。
- 告警给出三种码之一：`CLUSTER_STALLS_EXCEED_TIER` 给出能盖住这些停顿的档位与逐个成员重启时依次换到的档位（`cluster-storage-tier --set`，或停止全部成员后加 `--offline` 一次到位）；`CLUSTER_STALLS_TIER_RECORDED` 说本成员记录的档位已经够用，重启即生效；`CLUSTER_STALLS_TOO_LONG_FOR_ANY_TIER` 说停顿超过了任何档位能容忍的 2.4 秒，要换更快的存储或负载更低的主机。建议的档位与安装检查用同一条规则：选举超时不短于最长停顿的 1.25 倍。
- 按建议换档位：按给出的档位依次执行 `gpuworks cluster-storage-tier --set <档位>`，每一步都逐个成员重启（每一步只换到与当前档位能并存的最慢档位，见上面的「存储档位」；跨度过大的一步命令会拒绝），或停止全部成员后加 `--offline` 一次换到最终档位。换完重启后窗口清空，新档位下有新的停顿才会再告警。
- 在哪里看：带令牌的 `/api/v1/healthz` 的 `storage_stalls`；`cluster-status` 的 `Storage stalls` 一节（逐个成员向注册监听问一次，数据库端口不通的成员不问；有成员告警或答不上来时每个成员一行，没有告警的写 `none`，答不上来的与旧版本的成员写 `unknown`），末尾给出整个集群需要的档位（能盖住各成员最长停顿的档位，成员已记录、待重启的更慢档位不被退回）。企业版控制台的集群页同样显示这条告警与建议的档位。
- 告警只是提示：不影响 readyz、业务准入和入口候选，也不自动更换档位。
- leader 自己的停顿超过选举超时时交出领导（[ADR 0125](../adr/0125-storage-stalls-against-the-election-timeout.md) 决策 9）：本成员是 leader、窗口计入的一条记录的停顿超过这条记录的选举超时时，它问其他投票成员 5 分钟内有没有这样的停顿，把领导交给记录干净、id 最小的那个；每个成员两次交接之间至少 5 分钟。每次记一行带码的日志，都带 `member`、`stall_ms`、`log_write_max_ms`、`loop_late_max_ms`、`election_timeout_ms`：
  - 交出去了：`WARN` 的 `database leadership handed over after a stall`，码 `CLUSTER_LEADERSHIP_HANDED_OVER_AFTER_STALL`，另带接手的 `leader` 与各成员的答复 `members`；
  - 数据库拒绝或请求失败：`WARN` 的 `database leadership handover after a stall refused`，码 `CLUSTER_LEADERSHIP_STALL_HANDOVER_REFUSED`，带选中的 `target`、`members` 与 `err`，下一条记录再试；
  - 没有交：`database leadership kept after a stall`，码 `CLUSTER_LEADERSHIP_KEPT_AFTER_STALL`，`reason` 是 `no_clean_member`（`WARN`，`members` 里每个成员的答复是 `clean`、`stalled`、`unobserved`、`no_answer`、`question_unknown` 或 `not_asked`；其中 `unobserved` 表示该成员仍在启动宽限及首个可计入周期内，或仍在集群升级宽限内，尚未建立干净的停顿观测记录）、`node_unreachable`（`WARN`，带 `err`）、`handed_over_recently`（`INFO`，带 `retry_after_ms`）或 `not_leader`（`INFO`，带此刻的 `leader`）。

## 成员追上了没有：Raft 进度

`cluster-status` 的 `Leader commit index` 是 leader 一次新屏障的索引，在每个成员上看到的都是 leader 的这个数，说明不了本成员自己到了哪里。每个成员自己的进度在 `Raft progress` 一节，每个成员一行，由那个成员自己的数据库节点回答（[ADR 0109](../adr/0109-member-serving-state.md) 决策 16）：

```text
Raft progress:
  3297041220608546238 192.0.2.5:9061 applied=1520 stored=1520 commit=1520 term=3 state=leader leader=3297041220608546238 observed_at=2026-12-07T06:12:03.418Z
  12341872649424584096 192.0.2.7:9061 applied=1388 stored=1388 commit=1388 term=3 state=follower leader=3297041220608546238 observed_at=2026-12-07T06:12:03.431Z
  13029695054750815211 192.0.2.6:9061 unknown (not_asked: database connection refused)
```

- `applied` 是本成员已应用到状态机的最后一条，`stored` 是本成员磁盘上的最后一条（正在装入 leader 发来的快照时为 0），`commit` 是本成员知道的提交索引，`state` 与 `leader` 是本成员的角色与它知道的 leader（`none` 为不知道；正在交出 leader 的 leader 也写 `none`），`observed_at` 是回答到达运行 `cluster-status` 的主机时那台主机的时间（UTC）。
- 判断一个成员追上了一次写：那次写确认之后运行一次 `cluster-status`，记下 `Leader commit index`；之后这个成员的 `applied` 不小于它时，就追上了。经这个成员的业务读会转给 leader，证明不了它已经应用。追上的用时没有承诺的上界：取决于积压的条数、是否经过一次重启（写盘失败的 follower 以 75 退出、由服务单元拉起）和存储档位。
- `unknown` 不是 0，括号里是原因的代码和说明：`not_asked` 是数据库端口不通、没有问；`no_transport` 是本成员没有可用的成员证书或传输策略，谁都没问；`timeout` 是在时限内没有回答；`no_answer` 是连接失败或断开；`refused` 是数据库进程回了失败（早于这个问题的数据库进程回 `code 1005 unrecognized cluster format`）；`unusable` 是回答不是所问成员自己的，或数不合理。刚启动、还没有应用任何条目的成员回答的 `applied=0` 是测得的 0。
- 本成员与数据库端口通的成员同时各问一次，用本成员的成员证书，时限取探测超时与 5 秒中较短的一个，所以一个不回答的成员只让这次观察多等一个时限。企业版读的集群观察（`ClusterObservation`）里每个成员带同样的值（`RaftProgress`，问不到时为空，`RaftProgressUnknown` 给出原因代码）。带令牌的 `/api/v1/healthz` 不给这一项。

## 数据库辅助程序的协议版本

server 启动辅助程序时读它的一行就绪声明，其中 `protocol` 是辅助程序实现的协议版本。server 只接受自己支持的版本；版本不同或声明里没有版本时拒绝启动数据库，错误信息写出两边的版本。辅助程序与 server 要成对安装。

辅助程序运行中退出时 server 跟着退出（标准错误里一行 `dqlite helper exited unexpectedly`），由服务单元把两者一起拉起。辅助程序因写本地日志失败而停下时以状态 75 退出（见上面的 `failstop`）；认得这个状态的 server 退出时写明失败码 `CLUSTER_DATABASE_LOCAL_WRITE_FAILED` 和数据目录，不认得的 server 把它当作一次普通的意外退出。这个状态不属于协议版本：两边版本不同不影响启动。`cluster-status` 问各成员 Raft 进度的问题同样不属于协议版本：早于它的辅助程序回失败，server 记 `unknown`。

## 升级集群的表结构

带新迁移的版本不能逐台滚动上线：三个成员共用一个数据库，迁移一执行，表结构对三台同时生效。集群用一个短的维护窗口完成这一步：

```mermaid
sequenceDiagram
  actor Op as gpuworks cluster upgrade（企业版命令）
  participant M1 as 成员 1（数据库 Leader）
  participant M2 as 成员 2
  participant M3 as 成员 3
  participant Client as 业务 / 控制台

  Note over Op,M3: 阶段 0：逐台替换为新程序（先用 lead 交出主成员）
  Op->>M2: 替换为新版本并重启（业务关闭，登记新迁移列表）
  Op->>M3: 替换为新版本并重启（第 2 台等待后，旧成员无法续期也暂停业务）
  Op->>M1: 替换为新版本并重启（三成员迁移列表一致）

  Note over Op,M3: 阶段 1–3：经成员注册监听器（mTLS）在 Leader 执行维护窗口
  Op->>M1: 1. begin（维护阶段 serving → upgrading）
  Client->>M1: 业务请求 / readyz
  M1-->>Client: 503 CLUSTER_UPGRADE_IN_PROGRESS（控制台轮询 upgrade-progress）
  Op->>M1: 2. migrate（核心与扩展模块待执行迁移逐条原子提交；换主可重试）
  Op->>M1: 3. finish（维护阶段 upgrading → serving）
  M1-->>M2: 各成员感知 serving，无需重启自行重新开放业务
  M1-->>M3: 各成员感知 serving，无需重启自行重新开放业务
  Client->>M1: 控制台自动刷新，恢复正常服务
```

表结构是数据库记录的迁移标记的集合（版本号加名字），不是最高版本号。迁移按合入顺序而不是编号顺序进入构建：一个构建可能带 266 而没有 265，下一个构建两个都有，它打开的数据库就差 265。数据库的每个标记都是某个程序认得的迁移、并且缺了这个程序的一些迁移（不论缺的在列表的哪个位置）时，数据库落后于这个程序；缺的迁移在窗口里执行，编号更低的排在已执行的更高编号之后执行，和单机 server 启动时一样。成员报告与窗口记录的位置带全部标记的摘要，标记数和最高版本相同、中间不同的两个程序报告的位置不同。`gpuworks cluster upgrade` 判断新版本是否改表结构时比较的是两个 server 的 `database-migrations`，不是最高版本号（[CLI 参考](../reference/cli.md)，[ADR 0134](../adr/0134-schema-is-the-set-of-migration-markers.md)）。

- **换上新程序的成员先等待**（[ADR 0109](../adr/0109-member-serving-state.md) 决策 13）：
  - **等待与业务停止时机**：新版本 server 能在旧表结构上启动——它继续提供数据库副本、保持业务关闭，并在库里记下自己的迁移列表。其余成员照常提供业务，但资格确认需要多数成员核对物料而等待中的成员不参与；因此在三成员集群中，第二台换上新程序后，剩下那台至多一个资格确认窗口（`standard` 15 秒，`slow-storage` 29 秒）后也会停服，直至全部替换且迁移完成。比库表结构旧的程序、或缺少库中已有扩展模块的程序仍拒绝启动。
  - **等待期的统一升级拒绝码**：等待中的成员对物料请求回带 `X-Gpuworks-Material-Awaiting: cluster-upgrade` 的拒绝；剩下那台若仅因回此头的成员凑不够票而续期失败，会把 `proof_headroom`、`proof_expired`、`proof_missing`、`proof_stopped`、`no_business_generation` 换为窗口内的 `CLUSTER_UPGRADE_IN_PROGRESS` 回答、升级进度回 `waiting`，并记 `material proof is blocked by a cluster upgrade`。第二台重启中尚未应答的空档若先过期，仍回 `proof_expired`；否定结论、需运维处理的状态、`stopping`、磁盘满保留各自原码。
- **三步由数据库主成员执行**，每一步都要求三个成员报告的是同一份迁移列表：
  1. 开始：维护阶段从 `serving` 进到 `upgrading`。从这一刻起任何成员都不再接受业务写入，包括还在运行旧程序的成员。
  2. 迁移：核心的迁移和各扩展模块自己的迁移中未执行的部分依次执行一次，每个迁移与它的标记在同一个事务里提交。新版本多出一个模块时，它的表也在这一步建立。中途换主或失败后，在新的主成员上重做这一步，已提交的迁移会被跳过。
  3. 完成：维护阶段回到 `serving`，成员不需要重启，各自重新打开业务。
- **窗口内的回答**：每个成员对业务请求（包括 `/api/v1/readyz`）回 503，产品码 `CLUSTER_UPGRADE_IN_PROGRESS`，带 `Retry-After`。`/healthz` 照常回 200，正文是业务关闭时的那一份。因升级关闭过业务的成员读到维护阶段回到 `serving` 之后，在业务真正打开之前仍这样回答资格确认、代际与 leader 的过渡拒绝（`proof_*`、`no_business_generation`、`no_known_leader`、`leader_unreachable`，以及经转发回来的 leader 的 `no_known_leader`、`not_the_leader`、`forward_peer_undecided`），至多一个资格确认窗口。「真正打开」指代际已装上、资格确认有效，并且转发的成员到 leader 的成员通道已经得到一次计数的回答；经转发得到一次正常回答也算；出现否定结论或要运维处理的状态时立即改回各自的代码。
- **窗口内看进度**：
  - **免登录进度接口**：每个成员在业务监听上回答 `GET /api/v1/cluster/upgrade-progress`（业务开关均答，无需登录，因为窗口内无法查业务库校验会话）。内容仅含状态码（`idle`、`rolling`、`waiting`、`window`、`migrating`、`unobserved`）、本成员业务是否打开、已应用与目标迁移数、成员总数与已就位数，不含地址、版本和错误原文，同一秒内共用一次读取。表结构不变的滚动升级期间，应答成员经成员路由询问他成员构建：存在不同构建时回 `rolling`，已就位数为运行同构建的成员数（不含重启无应答者，见 [ADR 0123](../adr/0123-member-file-stream.md) 决策 6）。
  - **控制台展示**：已打开的控制台收到带 `CLUSTER_UPGRADE_IN_PROGRESS` 的 503 后，自动切到「控制面正在升级」页并轮询上述进度接口，成员恢复服务后自动重新加载；窗口内用浏览器直接新打开控制台时，成员会返回一张自带全部内容的进度页，HTTP 状态码仍为 503。
- **中止**只在还没有迁移被执行时可用，维护阶段回到 `serving`；这时成员要换回原来的程序。迁移执行之后没有退路，只能从升级前的备份恢复，所以升级前必须有备份。
- **替换主成员之前先交出主成员身份**：
  - 注册监听器提供 `lead` 步骤：目标成员向当前数据库主成员请求交接，成为新主后才回答，让原主可以平滑停机而不触发选举超时。仅在维护阶段为 `serving` 且程序与表结构一致时接受；10 秒内未完成则带原因返回、原主不变。
  - 交接期间进行中的集群备份不受损：备份在读取前后各核对一次主成员，若换主或中断则短暂重试，三次失败才报错、不留半份归档。`status` 另带本成员持有的 `agent_connections` 数（说不准时省略），升级命令据此排序以减少 agent 重连次数。
- **这些步骤由成员自己的注册监听器提供**，调用方要出示集群成员的证书，也就是要在成员主机上以安装账户执行。业务关闭时管理会话不可用，所以它们不走管理接口。
- **以单成员方式运行的成员只回答状态**。只有一个成员的集群，它的成员一直这样运行；创建集群的那个成员在其他成员加入之后、自己下一次启动之前也是这样。它照常回答其他成员和集群命令向每个成员问的问题（状态、成员发现、仲裁事实、它在诊断采集里的那一份）；`begin`、`migrate`、`finish`、`abort`、`lead` 在它这里被拒绝，回答里带理由，集群不变。集群里已有其他成员时，这个成员重启一次后即可参与升级；只有一个成员的集群在新程序启动时应用迁移，`gpuworks cluster upgrade` 不需要它执行任何步骤。

目前的限制：

- 成员每次启动都报告自己的程序，等待升级期间每隔几秒重报一次。某个成员在窗口内被换成另一个版本的程序并启动后，它的报告随之改变，后面的步骤会被拒绝。不带这项功能的旧版本不会报告，这种情况察觉不到；迁移完成之后它会因为表结构比它新而拒绝启动。
- 成员停机时它最后一次报告仍然有效，只要多数成员在最近 30 秒内重报过，步骤就继续，停机的成员回来后再追上。
- 逐台替换程序并依次调用这些步骤的是提供集群的发行版的 `gpuworks cluster upgrade`；这个仓库的构建没有这条命令，控制台界面也暂不提供一键触发集群升级的入口。此外，若前置负载均衡按 `/api/v1/readyz` 在窗口期把全部成员摘除，客户端会收到负载均衡自身的 503（除非入口层保留对成员或自定义维护页的转发），成员自带的 503 进度页仅在请求到达成员时直接呈现。

## 换构建之后的数据改写

单机 server 每次启动、对外服务之前做的几件事，在集群里分两类（[ADR 0151](../adr/0151-start-steps-in-a-cluster.md)）：

- **每个数据库只做一次的数据改写由数据库 leader 在每个任期开始时执行**（决策 5）：部署优先调度开关的一次性修正（做过就有完成记录，不再读），以及旧网络设置里的代理转为代理条目（旧设置行不在了就是做完）。成员装配业务代际时不做这些改写。某一步失败（换主之后数据库常常一时忙）时，leader 在本任期内从 2 秒起加倍、最长每小时重试一次，日志记 `a data step of the database failed; retried`（带 `step`）；任期先结束的由下一个任期重做。
- **内嵌镜像目录与推理模板目录由数据库 leader 在全体成员构建一致后重放**（决策 1–4）：每个成员装配业务代际时只把自己二进制内嵌的推理目录包落到本机 `catalog-packages/`，不改写数据库（决策 3；之后加入或缺包的成员按数据档物料向持有者取回）。数据库 leader 在任期开始时读一次 `official_catalogs.seeded_build`：与当前构建一致时什么都不写、也不询问其他成员（保留同一构建上管理员上传或在线更新的目录，决策 4）。与当前构建不同时，leader 在任期内周期性经成员通道（`GET /_member/build`）询问已确认成员关系里的全部成员（含 spare；不可达或业务关闭的成员不回答，一律视作未就位，不比较构建新旧，决策 2）。存在混跑或未应答成员期间，目录停在之前的构建，leader 在日志记 `WARN` 行 `embedded catalog replay is waiting for all cluster members to run this build`（带 `reason`、`total_members`、`matching_members`、`mismatched_members`、`unanswered_members`），并在带令牌的 `GET /api/v1/healthz` 里给出 `catalog_replay`（不影响 `/api/v1/readyz` 与业务准入）。待全部已确认成员都报告同一构建后，leader 用与单机相同的实现重放内嵌镜像目录与推理模板目录并写下 `official_catalogs.seeded_build`，清除 `catalog_replay` 并记 `INFO` 行 `embedded catalogs replayed for cluster build`；重放中途换主且尚未记录构建时，新 leader 幂等地从头重做。只有一个成员的集群照单机在启动时重放。
