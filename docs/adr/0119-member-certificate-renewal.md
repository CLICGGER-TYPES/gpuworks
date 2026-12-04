# ADR 0119: 成员证书在到期前三分之一时向数据库 leader 续期，新证书原子写入并由每次握手重新读取

日期：2026-12-04 · 状态：提议中（GWKS-704，P1；产品负责人 2026-12-03 定的规则：企业版尚未发布，按正确的行为实现，不考虑兼容）

## 背景

控制面集群的成员之间全部走双向 TLS：数据库辅助程序之间的复制、server 对数据库的连接、成员通道（业务转发、agent 中转）、注册监听器上的成员路由与材料同步。每次握手都按当前时间校验对方的成员证书（`identity.Trust.VerifyMember`、`TLSConfigs` 的 `VerifyConnection`）。

成员证书由集群根证书签发，有效期却不一致，而且没有任何续期：

- 种子成员在 `cluster-init` 时拿到 365 天（`identity.MaxMemberLifetime`）；
- 加入的成员在注册（`/api/v1/cluster/enrollment/certificate`）和找回（`.../recover`）时只拿到 30 天；
- 开源和企业版里都没有续期或重新签发的路径。

结果是：加入后约 30 天，两个加入成员的证书同时过期，它们与任何成员的新握手全部失败。复制、成员通道、转发与中转都断开，集群失去多数。soak 集群的成员现在就带着 30 天证书。

## 决策

1. **所有成员证书用同一个有效期：365 天**（`identity.MemberLifetime`，等于既有的上限 `MaxMemberLifetime`）。种子初始化、注册、找回、续期都用它。
   - 证书过期不是这里的吊销手段：吊销靠接纳记录（`cluster_admissions.revoked_at`）和传输策略，被吊销的密钥即使持有有效证书也连不进来。短有效期换不来安全，只多出到期失败的机会，而到期失败的代价是失去多数。
   - 一年配合三分之一的续期窗口（决策 2），续期失败之后还有约四个月的余量。这段时间足够运维看到告警（决策 6）、修好网络或等到下一次重启，也足够一个只在启动时读取证书的数据库辅助程序在下一次升级时换上新证书（决策 5）。
   - 不选 90 天这类短有效期。那是给没有吊销手段的公网证书用的，这里两种吊销手段都有。
   - 新证书的起始时间比签发方的时钟早 1 小时（`identity.MemberIssueBackdate`，原来是 5 分钟）。成员之间的 TLS 按各自的时钟校验有效期，没有别的容差；续期之后成员立即出示新证书，时钟比签发方慢的成员要等到自己的时钟过了起始时间才接受它。1 小时容得下 NTP 失灵一段时间的偏差（soak 曾出现 +144 秒），而起始时间提前不延长证书的有效期（到期时间仍从签发方的时钟算起），也不放宽吊销。
   - 签发时仍受根证书有效期截断（`IssueMemberWithAdditionalHost`）。
2. **剩余有效期不足一个有效期的三分之一时续期**（`identity.MemberRenewalWindow = MemberLifetime/3`，约 122 天）。
   - 窗口按 `MemberLifetime` 计算，不按证书自己的有效期计算。所以升级前签发的 30 天证书在新版本第一次检查时就落在窗口里，启动后立即续期（见后果中的存量集群）。
   - 每个成员的 server 进程跑一个续期循环（`memberCertificateRenewer`）。不到期时下一次检查在进入窗口的时刻，最多间隔 12 小时；续期失败后按 1、2、4…分钟退避，上限 1 小时。
   - 循环随成员的服务一起运行：已建立业务的单机成员在 `memberRuntime.start` 里启动，关着业务的已加入成员在 `runJoinedMaterialLifecycle` 里启动。业务关着时也续期，因为业务可能正是因为别的成员证书出了问题才关的。还在等待表结构分类、没有可用存储的成员（`legacyClosed`）不续期：它做不了多数确认的写入，分类完成后才开始。
   - 签发截止于根证书到期，所以根证书最后 122 天里续期后仍在窗口内。这时不每分钟重试，记一行 `member certificate renewal is limited by the cluster authority's expiry`，12 小时后再看（见决策 8）；证书已经与根证书同时到期的，不再请求续期，因为续期只能签出同样的到期时间。
   - 已安装的证书文件读不出或校验不过时，每次检查记一行 `installed member certificate is not taken`，成员继续出示内存里的证书。请求方时钟比签发方慢 1 小时以上时，新证书在请求方看来尚未生效，不会被采用，错误里写明时钟落后。
3. **续期走成员路由，发给数据库 leader**：`POST /_cluster/certificate-renewal`，挂在注册监听器上，与 `/_cluster/enrollment-origin` 等成员路由并列；已打开的业务代际与关着业务的成员都提供它。
   - **请求方**：先从多数确认过的成员关系（`GrantClusterMembership`）里找出 leader（`ObservedActionLeader`）登记的注册地址和它的公钥，再用要续期的那张证书做客户端证书发请求，并把服务端钉在这个公钥上。请求体只有 `{csr_pem}`：本成员现有私钥的 CSR，不换密钥。
   - **签发方**依次检查：
     1. 这次 TLS 连接上的客户端证书由集群根证书签发、当前有效（`VerifyMember`）；
     2. CSR 的公钥就是这次连接认证的公钥；
     3. 先读一次本成员看到的接纳（`ClusterAdmissionForVerifiedKey`）：已被吊销或从未接纳的密钥在这里就回 403，不进写队列。被吊销的成员手里的证书在到期之前仍能通过 TLS，否则它可以反复请求，把 leader 的写队列塞满注定被拒绝的授权。这次读只用来拒绝，不用来签发；
     4. 用一次多数确认的写入（`GrantClusterMaterials`）确认这个密钥仍被接纳、没有被吊销，与下发私密材料时相同。只读一次可能在失去多数时读到旧数据，所以签发不靠读；
     5. 在另一次读里取出接纳记录的地址和邀请批准的公开主机名（`ClusterCertificateAuthorization`，这两项在同一个快照里），出示的证书必须覆盖这个地址。它与第 4 步是两个事务：两步之间地址变了回 503；两步之间提交的吊销由这次读的 `revoked_at IS NULL` 挡住；这次读之后才提交的吊销，与签发后再吊销一样，由传输策略拒绝这个密钥。
   - 签发内容只来自接纳记录：地址、批准的公开主机名，有效期为 `MemberLifetime`。CSR 里的 SAN、扩展和请求里的任何其他字段都不采用。新证书必须覆盖旧证书的每一个主机名，否则不签：其他成员按这些主机名连它。
   - **回答**：200 `{certificate_pem}`。拒绝用产品码（ADR 0067）：
     - 403 `CLUSTER_CERTIFICATE_RENEWAL_REFUSED`（新码）：没有出示有效的成员证书，密钥未被接纳或已被吊销，或者接纳记录与出示的证书不符；
     - 400 `CLUSTER_REQUEST_INVALID`：请求体不合法、带了查询参数，或 CSR 不是这次认证的密钥的；
     - 503 `CLUSTER_UNAVAILABLE`：接纳得不到多数确认，或签发失败。可以重试。
   - 签发方记一行 `renewed a member certificate`（成员公钥、地址、新的到期时间）或 `refused to renew a member certificate`（状态、码、原因）。
   - 为什么发给 leader：判断要靠一次多数确认的写入，leader 是集群正常时一定能完成这次写入的成员；从多数确认的成员关系里选，也能把服务端钉在确定的公钥上。为什么不在本地自签：今天每个成员都持有根证书私钥，本地签发技术上可行，但签发判断会分散到每个成员；集中到一条路由上，签发只有一处，日志在签发方，以后要让加入成员不再持有根证书私钥时，续期不用改。为什么不复用公开的 `.../certificate/recover`：那是注册应答丢失时找回证书用的，不认证连接，也不做多数确认的写入。
4. **新证书原子写入每一份副本，先写数据库的，最后写注册材料里的**（`memberCertificateRenewer.install`）：
   1. 种子成员的传输包 `<db>.dqlite/.transport/member.pem`（`cluster.InstallMemberCertificate`）；
   2. 数据库辅助程序启动时用的 `<db>.dqlite.helper-tls/cert.pem`；
   3. 注册材料 `cluster-enrollment/server.pem`。

   每个文件都是写好同目录的临时文件、同步、`rename` 覆盖、再同步目录，读的一方只会看到旧证书或新证书。`server.pem` 最后写：下一次检查读的就是它，所以中途中断的续期会重新申请，写完它的续期就是完整的。

   写入前用钉住的根证书、本成员私钥和地址校验新证书；对不上的不写。传输包的标记文件 `.transport-required` 原来把证书也算进身份。现在只绑定集群、根证书和成员密钥（`config.json`、`ca.pem`、`member.key`）。旧形式的标记仍然认，第一次续期时先把它改写成新形式，再换证书，所以两步之间中断时，包仍然能打开。
5. **热加载：TLS 配置通过回调出示证书，每次握手前看一眼文件有没有变化。**
   - `identity.MemberCertificate` 持有私钥和当前证书。配置不再放固定的 `Certificates`，而是用 `GetCertificate`、`GetClientCertificate` 回调；给了文件路径时，每次握手先比较文件的 inode、大小和修改时间，变了就读新文件，校验通过（同一密钥、当前有效、覆盖原有主机名、不早于当前证书到期）才换上。读不出来或校验不过时继续出示原证书，`Rejected()` 给出原因。
   - 已经在握手中的连接用它开始时拿到的证书完成，不受替换影响。已建立的连接不会因为证书替换而断开，与吊销时的规则相同。
   - 用到它的地方：
     - server 对数据库的连接（`StartAuthorizedDatabase` 改用 `RuntimeTransportPolicy.MemberTLSConfigs`，`DatabaseConfig.TLSCertPath` 指向传输包或 `server.pem`）；
     - 注册监听器、成员通道的服务端（`enrollmentBundle.tls` 的 `GetCertificate`）；
     - 成员通道与材料同步的客户端（`bundle.getClientCertificate`）。
   - 同一份 `server.pem` 被多个 `enrollmentBundle` 读取（关着业务的成员、每个业务代际），各自在下一次使用时读到新文件。
   - **数据库辅助程序**是另一个进程，不在本仓库。服务端把新证书写进它的 `cert.pem`。辅助程序如果在握手时重新读取这个文件（企业版的改动，见后果），复制连接就立即换上新证书；如果只在启动时读取（这一版的辅助程序就是这样），就要等到下一次重启：每个成员续期之后，要在旧证书到期之前重启一次，一次一个。server 每次检查时与自己的辅助程序做一次握手，读出它实际出示的证书（`cluster.Database.PresentedCertificate`）。两者不同时记一行 `database process presents an earlier member certificate`，带辅助程序证书的到期时间和处理办法：辅助程序只在启动时读取证书，在那之前重启这个成员一次，一次一个。决策 6 的到期时间也取两者中较早的一个；这次握手没有答复时（辅助程序正在重启、超时），沿用上一次观测到的证书，不把到期时间报成 server 自己的。
6. **失败时让人看得见。**
   - 续期失败记 `member certificate renewal failed`。被拒绝时记 `member certificate renewal refused`，带 `code=CLUSTER_CERTIFICATE_RENEWAL_REFUSED`。两行都带尝试次数、下次重试的间隔、到期时间和剩余天数 `expires_in_days`。
   - 带令牌的 `GET /api/v1/healthz` 在成员答复里新增 `certificate_expires_at`（RFC 3339，UTC），即本成员出示的证书中最早的到期时间。离现在不足 122 天（三分之一个有效期）就说明续期一直没成功。公开的 `/healthz` 不带它。
   - 为什么要新增这个字段：企业版高可用页的数据来源是 `GET /api/v1/x/cluster/status`，由 `app.ClusterObservation` 组成，里面只有成员角色、数据库端口和注册监听器的探测结果；`/api/v1/healthz` 的成员答复里只有 `live`、`business_ready`、`schedulable`、`entry_candidate` 和拒绝计数。现有的接口数据都推不出证书什么时候到期，它只在成员本地的证书文件里。这个字段只在应答时从证书推出，不持久化，不新增任何存储的数据结构。
7. **离线超过到期时间的成员只能重新加入。**
   - 它的证书过期之后，没有任何成员接受它的握手，它也就不能再通过成员路由续期。它的续期循环不再发请求，每次检查记一行 ERROR `member certificate expired`，说明要用新邀请重新加入。进程在证书过期之后才启动时，读取注册材料就失败，错误里同样写明 `member certificate expired before it was renewed; re-join this member with a new invitation` 和到期时间。
   - 恢复步骤：其余两个成员仍有多数，集群照常服务。
     1. 把这个成员从集群里移除。移除成员的命令归 GWKS-453；在它提供之前，按 ADR 0113 决策 8 的手工步骤进行；
     2. 在这台主机上清掉它的集群状态（成员密钥、注册材料、数据库目录）；
     3. 在 leader 上签发新邀请，按注册步骤重新加入。

     重新加入会生成新的成员密钥：旧密钥留有记录，不能再被接纳（`ClaimClusterInvitation`）。新证书按决策 1 有 365 天。
   - 如果两个成员同时过期，集群已经失去多数，签发方做不了多数确认的写入，也就不能签发。这时只能按集群备份的恢复步骤，从备份恢复出一个成员，其余成员重新加入。
8. **根证书到期不在本 ADR 范围内。** 根证书有效期 10 年（`NewAuthority`）。最早的集群在 2036-11 前后到期；成员证书的签发会被截断到根证书到期为止，之后整个集群都无法握手。根证书的轮换另立 ADR，应在 2035 年底之前完成。

## 取舍

- **一年有效期、三分之一窗口，还是短有效期、频繁续期**：短有效期能更早发现续期坏了，但每次失败都离失去多数更近。一年配合 122 天的窗口，把发现问题（日志、`certificate_expires_at`）和发生故障拉开四个月。
- **成员路由集中签发，还是本地自签**：见决策 3。代价是续期依赖 leader 的注册监听器可达。leader 不可达时，续期会退避重试，窗口很长，足够等到它恢复或 leader 换人。
- **回调热加载，还是续期后重启**：重启会让这个成员短暂离开复制，也会断开它中转的 agent 会话。回调只影响新握手，代价是每次握手多一次 `lstat`。
- **辅助程序**：在开源仓库里只能写好文件、观测它出示了哪张证书。是否热加载取决于辅助程序本身，所以到期时间按两者中较早的报告，不报虚高的值。

## 后果

- 代码：
  - `identity`：`MemberLifetime`、`MemberRenewalWindow`、`MemberRenewalDue`、`MemberCertificate`、`Trust.MemberTLSConfigs`、`RuntimeTransportPolicy.MemberTLSConfigs`；
  - `cluster`：`InstallMemberCertificate`、标记的新形式、`DatabaseConfig.TLSCertPath`、`Database.PresentedCertificate`；
  - `enrollment`：`ClusterCertificateRenewalPath`、`RenewClusterCertificate`；
  - `app`：续期路由与续期循环，`enrollmentBundle` 改为按当前证书出示；
  - `api`：注册与找回改用 `MemberLifetime`，新码 `CLUSTER_CERTIFICATE_RENEWAL_REFUSED`，`MemberAnswers.CertificateExpiresAt`。
- 注册监听器的路由清单多一条 `POST /_cluster/certificate-renewal`。
- **存量集群（soak）**：成员带的是 30 天证书。换上新版本后，只要证书还没过期，第一次检查就续成 365 天：server 自己的连接立即换上；这一版的辅助程序只在启动时读取证书，所以每个续期了的成员都要在旧证书到期之前重启一次，一次一个（决策 5）。重启之后再取一次集群备份：续期之前取的备份带着旧证书，旧证书到期之后不能再用它恢复。已经过期的成员按决策 7 重新加入。
- **降级的边界是种子成员的第一次续期**：种子续期时把 `.transport-required` 改写成新形式，它不再包含证书。此后换回本 ADR 之前的版本，旧版本按四个文件重算标记，对不上，拒绝打开数据库。只在这之后降级才有这个问题；加入的成员没有传输包，不受影响。要降级时，先把标记改回旧形式：它是 `config.json`、`ca.pem`、`member.pem`、`member.key` 这四个文件依次写成「长度:内容」后的 SHA-256 十六进制加换行（`cluster.transportMarker` 的旧文件列表），在成员停机时写进 `<db>.dqlite/.transport-required`，权限 0600。
- **企业版需要跟进**（不在本改动内）：
  - **辅助程序热加载（续期在复制连接上生效的前提）**：`dqlite/cmd/gpuworks-dqlite/transport.go` 的 `loadTransportTLS` 改用 `identity.NewMemberCertificate(trust, certPEM, keyPEM, now, identity.MemberCertificateOptions{Path: certPath})` 和 `trust.MemberTLSConfigs(member, owner.authorize)`，保留对本成员自己的 `owner.authorize(member.KeyFingerprint())`，再接上 `withPeerLiveness`。改动后辅助程序在每次握手前重新读取 `--cert` 指向的文件。辅助程序协议版本不变：server 不依赖这一点，它观测辅助程序出示的证书。在辅助程序改好之前，soak 集群升级后要在原 30 天证书到期之前再重启一次每个成员。
  - **高可用页**：显示每个成员的证书到期时间，以及「证书 N 天后到期」。剩余不足 122 天时用警告色。数据来源可以是各成员 `/api/v1/healthz` 的 `certificate_expires_at`；也可以在开源的 `ClusterObservedMember` 上加同名字段，值取自 `cluster-status` 已经在做的注册监听器握手（对方证书的 `NotAfter`）。后者需要开源改动，另提。
  - **`cluster-status` 的文字报告**：每个成员加一行证书到期时间。
  - **移除成员的命令**（GWKS-453）：决策 7 的恢复步骤依赖它。
- 文档：[控制面集群](../explanation/control-plane-cluster.md)说明成员证书的有效期、续期、日志与过期后的恢复；[API 参考](../reference/api.md)增加 `certificate_expires_at`；[API 约定](../reference/api-conventions.md)增加新码。
