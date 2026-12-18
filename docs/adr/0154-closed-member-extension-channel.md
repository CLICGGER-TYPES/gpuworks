# ADR 0154: 成员注册监听上的关闭态扩展通道与独立进程成员客户端

日期：2026-12-18 · 状态：已接受 · GWKS-1196

## 背景

控制面集群里，编译进单独构建 server 的扩展模块（`app.Module`）原本只有两条成员间通道：`Host.AskMember`（`/_member/ask/<module>`）与 `Host.SendMemberFile`（`/_member/file/<module>`）。这两条通道挂在成员业务路由（`memberForward`）上，随业务代际的启停而开放或关闭。

在两类维护场景下，业务路由不可用：

1. **成员业务处于关闭态。** 例如集群升级遇到表结构变化时，已替换到新构建的成员因迁移数超前于数据库而保持业务关闭，维护窗口期间全体成员都不开放业务，此时 `/_member/` 不监听。
2. **调用方是脱离 `gpuworks serve` 的独立进程。** 需要在成员停服或重启期间继续运行的运维命令或受管临时单元没有运行中的 `Host`，只能凭本机数据目录中的成员证书与注册材料去询问或驱动其他成员。

与此同时，每个成员的注册监听（enrollment listener，默认 9443 端口）在整个进程生命周期内持续在线，且已经承载 `/_cluster/quorum-facts`、`/_cluster/quorum-discovery`、`/_cluster/upgrade`、`/_cluster/diagnostics`、`/_cluster/storage-stalls`、`/_cluster/generation` 与 `/_cluster/materials` 等只依赖本地目录、成员证书或本地数据库会话的路由。

## 决策

1. **在 `app.Module` 上增加两个可选接口，只表达机制、不带业务语义。**
   - `app.ClosedMemberAnswerer`：`AnswerClosedMember(ctx context.Context, cfg Config, question []byte) ([]byte, error)`，用于有界问答。
   - `app.ClosedMemberStreamer`：`StreamClosedMember(ctx context.Context, cfg Config, question []byte, w http.ResponseWriter) error`，用于跨成员流式输出（例如传输大于单次问答上限的归档文件）。
   - 两个接口无构建标签限制，在任意构建下均可实现；只有带 `linux && dqlite` 集群运行时的注册监听才会调度它们。

2. **在注册监听上挂载 `/_cluster/x/<module>` 与 `/_cluster/x/<module>/stream`。**
   - 路径前缀常量 `enrollment.ClusterExtensionPrefix = "/_cluster/x/"` 与路径校验函数 `enrollment.ParseClusterExtensionPath` 定义在 `internal/server/enrollment`。模块名严格遵守 `[a-z][a-z0-9_]{1,31}`，拒绝路径穿越、编码斜杠、空名或多余路径段。
   - 两条路由通过 `registerMemberObservation`（及无 `joinedRaft` 时的关闭态装配路径）挂载，并在 `listenerObservationPath` 中放行 `ClusterExtensionPrefix` 前缀，从而在关闭态成员、开放态成员以及单成员（seed）注册监听上均保持可达。
   - **鉴权不依赖数据库主节点**：复核调用方 TLS 客户端证书是否由本集群 CA 签发（`bundle.trust.VerifyMember`），并用本机 `transport_policy.json` 校验该密钥指纹当前处于已准入状态（复用 `clusterDiagnosticsAdmitted`）。无证书、未准入或已吊销成员返回 `403 Forbidden`；未注册或未实现对应接口的模块返回 `404 Not Found`；非 `POST` 返回 `405 Method Not Allowed`。
   - **有界问答（`POST /_cluster/x/<module>`）**：请求体与应答体均受 `app.MemberQuestionLimit`（64 KiB）约束；请求超限返回 `413 Request Entity Too Large`，模块返回错误或应答超限返回 `503 Service Unavailable`。
   - **流式应答（`POST /_cluster/x/<module>/stream`）**：请求体仍受 `MemberQuestionLimit` 约束（超限返回 `413`）；沿用 `cluster_diagnostics_route.go` 的模型，使用单并发槽（并发占满时立即返回 `429 Too Many Requests`）与独立写截止时间（不受注册监听 15 秒默认写超时截断）。若模块在写出响应头之前失败，返回 `503`；若在写出响应头之后失败，以 `http.ErrAbortHandler` 中止连接，使对端感知为不完整流而非静默截断。

3. **在 `internal/server/app` 导出供独立进程使用的成员双向 TLS 客户端函数。**
   - `AskClosedMember(ctx, cfg, peerOrigin, peerKeyFingerprint, module, question) ([]byte, error)`
   - `StreamClosedMember(ctx, cfg, peerOrigin, peerKeyFingerprint, module, question, dst io.Writer) error`
   - `ClusterUpgradeStepOnPeer(ctx, cfg, peerOrigin, peerKeyFingerprint, action, timeout) (enrollment.ClusterUpgradeResponse, error)`
   - `DiscoverClusterPeers(ctx, cfg, timeout) ([]ClusterPeerEndpoint, error)`
   - 前三个函数从本地 `cluster-enrollment/` 读取集群身份与成员证书，强制要求规范 HTTPS `peerOrigin` 与非空 `peerKeyFingerprint`，在 TLS 1.3 握手中同时钉扎集群 CA 指纹与对端成员公钥指纹（SPKI SHA-256），全部复用 `enrollment.Client` 的传输层，不引入新的不受管 HTTP 客户端。
   - `DiscoverClusterPeers` 从本地注册材料、成员发现（`/_cluster/quorum-discovery` / 多数派事实）与持久化成员表（`cluster.yaml`）解析每个成员的 `ID`、`Address`、`Role`、`Self`、`EnrollmentOrigin` 与 `KeyFingerprint`；在没有数据库主节点或发现不可达时退回到本地持久化成员表与端口推导，不报错。
   - 非 `linux && dqlite` 构建提供签名一致的桩函数，返回需要原生 Linux dqlite 构建的错误，由 `cluster_command_surface_test.go` 在所有构建上共同守护。

## 不采用的方案

- **在业务关闭期间继续开放 `/_member/` 路由。** `/_member/` 承载依赖已打开业务代际与数据库会话的成员转发和业务问答；在表结构不匹配或业务关闭期间保持它开放会破坏「业务代际关闭即全部业务能力收口」的边界。
- **允许独立客户端省略 `peerKeyFingerprint`。** 仅钉扎集群 CA 只能证明对端是集群成员，不能防止地址配置错误或代理把请求送往另一台成员；强制钉扎目标成员公钥指纹可确保指令与流式读取只落在预期成员上。
- **在核心里为具体运维工作新增专用 `/_cluster/*` 路由。** 不同发行构建的维护动作和格式属于扩展模块；机制中立的 `/_cluster/x/<module>` 让核心保持薄且稳定，同时由契约测试钉住全部安全与并发边界。

## 后果

- 编译进单独构建 server 的模块可以在成员业务关闭、甚至整个集群失去数据库主节点期间，继续接受已准入成员发来的有界问答与流式拉取，并由脱离 `gpuworks serve` 的独立进程安全调用。
- 本地 `transport_policy.json` 在无主节点期间不会从数据库刷新，因此该通道的吊销新鲜度与 `/_cluster/diagnostics` 一致：在主节点恢复并刷新策略前，最近已被吊销但本地策略尚未同步的成员仍按本机策略判定。
- 真实三成员 dqlite 契约测试（`internal/testenv/extmodule/contract_closed_member_test.go`）守住关闭态可用、无主节点可用、未准入 403、超大请求 413 与公钥钉扎等全部承诺。
