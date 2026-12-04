# ADR 0117: 四层入口用 PROXY protocol 告诉 server 客户端是谁，成员转发显式带上解析好的客户端

日期：2026-12-04 · 状态：提议中（修订 [ADR 0049](0049-expose-trusts-same-host-connector.md) 决策 3；GWKS-643、GWKS-703）

## 背景

server 有三处要知道客户端是谁：登录失败限流（按客户端地址分桶）、访问日志里管理写入的 `client_addr`，以及节点的 `last_remote_addr`（节点详情的来源地址，管理网卡卡片据它判断节点是否在 NAT 后）。它们都从 `auth.ProxyTrust.ClientAddr` 或 hub 的同一套规则取地址：socket 对端，或者对端在 `trusted_proxies` 里时 `X-Forwarded-For` 中最近的一个不在名单里的地址。

这有两个缺口。

**四层入口后面看不到客户端（GWKS-643）。** 控制面集群的入口按企业版文档跑 TCP 模式（HAProxy `mode tcp`，TLS 透传），因为 agent 的 WebSocket 不能被缓冲，请求也不能被重放。云厂商的网络型负载均衡、F5 的四层虚拟服务同理。四层入口不改 HTTP，也就加不了 `X-Forwarded-For`，成员看到的对端永远是入口自己：

- 所有经入口的登录共用一份限流额度。一个人连续输错，同一成员上其他人的登录也一起退避，最长 15 分钟，等于一个不需要凭据的拒绝服务；
- 访问日志里每一次管理写入、每一次登录的 `client_addr` 都是入口，追溯不到人；
- 每个节点的 `last_remote_addr` 都是入口，管理网卡卡片把每个节点都判成 NAT 后。

**成员转发丢掉了解析结果（GWKS-703）。** 非 leader 成员把业务请求经成员通道转给 leader，用的是 `httputil.ReverseProxy.Rewrite`。设了 `Rewrite` 时，Go 会先删掉出站请求的 `Forwarded`、`X-Forwarded-For`、`X-Forwarded-Host`、`X-Forwarded-Proto`。成员只补了 socket 对端（`X-Gpuworks-Member-Remote-Addr`）和"客户端是否用了 TLS"，没有补它按自己的 `trusted_proxies` 解析出的客户端。leader 看到的是"来自某个对端、没有转发头"的请求：

- HTTP 模式入口（Nginx、七层负载均衡）后面的三成员集群，只有恰好落到 leader 的请求拿到客户端地址，落到其他成员的都记成入口；
- 入口终止 TLS、以 HTTP 转给成员时，`X-Forwarded-Proto: https` 在转发中丢失，leader 算出的来源是 `http://…`，与浏览器的 `Origin: https://…` 对不上，经非 leader 成员的控制台写请求被来源检查拒绝，会话 Cookie 也不带 `Secure`；
- agent 会话中继已经带上了按 `trusted_proxies` 解析过的地址，但 leader 收到后又按自己的名单判了一次，两处的名单不一致时结论也不一致。

哪些地址是四层入口，从现有配置推不出来：`trusted_proxies` 说的是"可以带转发头"，不是"必须带 PROXY 头"；`gpuworks install` 默认把回环写进 `trusted_proxies`，复用它会要求本机所有调用都先发 PROXY 头。所以需要一个新的配置项。

## 决策

1. **新配置项 `proxy_protocol_from`**（`server.yaml`，命令行 `--proxy-protocol-from`，逗号分隔；不加环境变量）：四层入口连接 server 时用的源地址，每项是一个 IP 或 CIDR。和 `trusted_proxies` 一样在启动时读，改了重启生效。列表为空时，除以 PROXY 头签名开头的连接改为直接关闭（原来回 400 或 TLS 握手失败）之外，与原来一样。它与 `trusted_proxies` 是两张独立的表，互不复用。

2. **列出即必须，未列出即不准。** server 的所有公共监听器（控制台、agent 接入、推理网关共用的端口，包括单成员与集群成员）对每个连接：
   - 对端在列表里：连接必须以 PROXY protocol v1 或 v2 头开始。没有头、头不合法，或 5 秒内没读完，连接直接关闭，不回任何字节，并记一条告警（谁连的、为什么、该改哪边）；
   - 对端不在列表里：连接若以 PROXY 头的签名开始（v1 的 `PROXY `，v2 的 12 字节签名），关闭并告警；否则照常服务。为此只读到能判断有没有签名为止（TLS 与 HTTP 的第一个字节就能判断），不另设截止时间；
   - 只在 TCP 连接上读一次，在 TLS 握手之前：入口透传的 TLS 照常在成员上终止，证书不搬到入口。

   不设"列出的来源可带可不带"的宽松模式：HAProxy 漏了 `send-proxy-v2` 时，健康检查当场失败、成员被摘掉，而不是悄悄退回"所有人都是入口"的老样子。

3. **头的读法。** v1 只接受 `TCP4`、`TCP6` 和 `UNKNOWN`，整行不超过 107 字节、以 CRLF 结尾，地址与族一致、端口是 0 到 65535 的十进制且无前导零。v2 只接受版本 2、命令 `LOCAL` 或 `PROXY`、地址族 `AF_UNSPEC` 或 TCP over IPv4/IPv6，整个头不超过 4 KiB，扩展（TLV，例如 HAProxy 的 `crc32c`）跳过不用。`LOCAL`（入口自己的健康检查）、v1 `UNKNOWN`、v2 `AF_UNSPEC` 不指名客户端，这个连接仍以 socket 对端为准。UNIX 族、UDP、其他版本与命令一律关闭。IPv4 映射的 IPv6 地址按 IPv4 记。

4. **头只改"客户端是谁"，别的都以 socket 为准。**
   - 被头指名的连接，`RemoteAddr` 是头里的源地址，于是 `r.RemoteAddr`、限流、访问日志的 `client_addr`、终端审计的 `client_ip`、hub 的 `last_remote_addr` 都是真实客户端，不用逐处改；
   - `LocalAddr` 始终是 socket 的本地地址。监听器按它判断这个连接服务哪些功能（控制台、agent、网关），头里的目的地址（入口的 VIP）不参与任何判断；server 仍不持有外部地址（[ADR 0025](0025-server-holds-no-external-address.md)）；
   - socket 对端（入口自己）随请求保留：访问日志的 `peer_addr` 写入口，`auth.PeerAddr` 报入口；
   - 同机信任（[ADR 0049](0049-expose-trusts-same-host-connector.md) 的"来自本机"）只看 socket，被头指名的连接永远不算来自本机：头里写 `127.0.0.1` 或本机地址都拿不到它，入口和 server 在同一台机器上也拿不到，因为连接上的字节是客户端的，不是入口的；
   - 被入口转来的连接没有直接对端，`trusted_proxies` 与同机信任都不适用于它：头指名的地址不是任何 socket，不管它是什么（`install` 默认列入的 `127.0.0.1`、`::1` 尤其如此），这个连接上的 `X-Forwarded-*` 一律不采信。这对所有非 `LOCAL` 的 PROXY 命令都成立，包括不指名客户端的 v2 `AF_UNSPEC` 与 v1 `UNKNOWN`：它们的 `RemoteAddr` 仍是入口，但字节是客户端的。只有 `LOCAL`（入口自己的连接）按普通的直接对端判断。所以链式入口（Nginx → 四层入口 → server）拿到的客户端是 Nginx，要看到浏览器，Nginx 也应发 PROXY 头，或者改为直接转给 server。

5. **列表的校验。** 每项必须是 IP 或 CIDR，不能带接口区（`%eth0`），不能覆盖回环地址（`127.0.0.0/8`、`::1`）或未指定地址（`0.0.0.0`、`::`），不能是全网段（`/0`）。不合格时 `server.yaml` 读不进来，命令行给的值让 `serve` 启动失败，而不是忽略其中一项：一张能让任何人冒充任何客户端的表，或者一张漏掉一项、让那个入口后面的人都被当成入口的表，都比起不来更糟。

6. **本机调用不受影响。** 回环不能列入，而本机的命令都经回环连 server：server 在每个用到的端口上总会另外监听 `127.0.0.1`（`serverconfig.Bindings`），`gpuworks install`/`upgrade` 的健康探测（有通配或回环监听时总选回环）、控制台升级的确认（`LoopbackURL`）、`gpuworks expose` 的连接器默认都走它；所以严格模式下它们不需要也不能发 PROXY 头。唯一的例外是入口与 server 在同一台主机：入口用这台主机的地址连 server，这个地址就要列入，从这台主机经该地址直连 server 的调用（例如 agent 的 server 地址写的是本机网卡地址、`expose up --origin` 指向本机网卡地址、在成员上用该地址探测其他成员）会被关闭。文档要求这时改走回环或经入口。

7. **成员转发显式带上解析结果（GWKS-703）。** 非 leader 成员转发一个业务请求时，除原有的 socket 对端与 TLS 标记外，另带三个成员通道内部头：
   - `X-Gpuworks-Member-Client-Addr`：本成员 `ClientAddr` 的结果；
   - `X-Gpuworks-Member-Peer-Addr`：本成员看到的 socket 对端（`PeerAddr`，经四层入口时是入口）；
   - `X-Gpuworks-Member-Client-Origin`：本成员按 `trusted_proxies` 算出的 `scheme://host`（Origin 检查与 Secure Cookie 用的那个）。

   leader 收到后把它们放进请求上下文，`ClientAddr`、`PeerAddr`、`Origin` 直接取用，`Peer` 对这个请求一律为假：任何转发头都不再按 leader 自己的名单判一次。转发出去的 `X-Forwarded-*` 本来就被 `Rewrite` 删掉，leader 也不依赖它们。这六个成员通道头和原有的一样，公共端收到时先删掉（客户端伪造不了），leader 服务前也删掉；算出的来源不是纯 `http(s)://host` 时（HTTP/1.0 不带 Host、可信代理给的 `X-Forwarded-Host` 是逗号列表），成员不发来源头，leader 按请求的 Host 与 TLS 标记自己算，与请求直接落到 leader 时一样；leader 收到的来源头不是纯来源时同样忽略，不回 400。agent 会话中继只带 agent 地址，leader 把它当作客户端，同样不再按自己的名单判。

8. **修订 [ADR 0049](0049-expose-trusts-same-host-connector.md) 决策 3。** "只有一份信任判断"改为两层，各一份：
   - 四层：`proxy_protocol_from` 决定谁的 PROXY 头指名客户端，在连接层判定一次；
   - 七层：`auth.ProxyTrust`（`trusted_proxies` 与 expose 期间的同机信任）决定谁的转发头被采信，控制台的来源与 Secure Cookie、限流、访问日志与 hub 共用它（hub 的 agent 来源改为直接用 `ClientAddr`，不再自己走一遍 `X-Forwarded-For`）；
   - 集群里，解析在接受连接的成员上做一次，结果经成员通道带给 leader。

9. **放在开源核心。** 监听器是核心的一部分，单机放在四层负载均衡后面同样需要；企业版不另开扩展点。

10. **企业版的部分（不在本 ADR 的实现范围）：**
    - `cluster.yaml` 增加入口地址列表，由 `cluster install`/`upgrade` 写进每个成员 `server.yaml` 的 `proxy_protocol_from`，加 HAProxy 机器时也走它；
    - 入口部署说明（`control-plane-cluster.md`「用 HAProxy 做入口」）的 server 行改为 `check send-proxy-v2 check-send-proxy`，写清两端要一起开、可以逐台切换（改一台成员并重启、同时改 HAProxy 对应的 server 行并 reload，其余成员照常服务，代价是这台成员上的 agent 重连一次），以及决策 6 的同机限制，删掉"TCP 模式看不到客户端地址"的已知限制；
    - 三成员验收换成真实 HAProxy 入口，逐台切换一次。

## 取舍

- **自写解析器而不用 `github.com/pires/go-proxyproto`。** 协议小（只解析，不生成），又是安全边界；那个库有头时 `LocalAddr()` 返回头里的目的地址，会改变监听器按本地地址分功能与同机信任的判断，要再包一层换回来。自写的叶子包 `internal/server/proxyproto` 不依赖本仓库其他代码，带模糊测试，测试样本是真实 HAProxy 2.8 抓下来的字节。
- **列出的来源必须带头。** 代价是入口与 server 同机时，从这台主机经网卡地址直连会被拒（决策 6）。换来的是配置漏一边时当场暴露。
- **不解析未列出来源的头，而是关闭。** 规范要求接收方不猜头在不在；关闭比当作 HTTP 或 TLS 解析失败更容易排查，日志直接说该改哪边。代价是每个未列出来源的连接要先读到首字节才交给 HTTP 或 TLS；这一读在连接自己的协程里，不在 `Accept` 里，不加截止时间，与原来等首字节的行为相同。
- **列出来源的读头截止时间是 5 秒**，与 HAProxy 发头的时机（连上就发）相比很宽；它只防一个连上不发字节的入口占住连接，公共 `http.Server` 没有 `ReadHeaderTimeout`，不能指望它兜底。
- **成员转发带结论而不带证据。** 另一种做法是把原始转发头补回去、让 leader 再判一次，但 leader 的名单不一定与接受连接的成员一致，四层的头也根本到不了 leader。带结论只要求成员之间互信，而成员通道本来就是双向 TLS、只接受被接纳的成员。
- **被入口转来的连接不再适用 `trusted_proxies`。** 代价是链式入口（Nginx → 四层入口 → server）只能看到 Nginx。换来的是头里的地址永远不会变成可信代理：头可以写任何地址，入口所在主机上的本地进程经回环连入口时头里就是 `127.0.0.1`，而 `install` 默认把回环列为可信代理，采信它的转发头就等于让任何人绕过登录限流、伪造客户端与来源。
- **成员中继后，leader 的 `peer_addr` 是接受连接的成员看到的对端（入口），不是成员自己。** 成员之间的转发只是内部一跳，记它没有追溯价值。

## 后果

- 代码：新叶子包 `internal/server/proxyproto`（解析器、来源列表、监听器）；`app` 的公共监听在 `listenAll` 里包一层，`listenerEntry` 给被指名的请求打上入口；`auth` 增加请求的到达方式（被四层入口指名、被成员转发），`ProxyTrust.Origin` 成为来源的唯一计算处；成员转发的头集中在 `member_forward_client.go`。
- 配置：`server.yaml` 新键 `proxy_protocol_from`、`serve --proxy-protocol-from`；[配置参考](../reference/configuration.md)、[命令行参考](../reference/cli.md)、[生产环境部署](../how-to/deploy-production.md)（新增"四层入口（HAProxy TCP 模式）"一节）与[安全模型](../explanation/security-model.md)随之更新。
- 测试：解析器的单元测试（v1/v2、`LOCAL`、TLV、截断、超长、错签名、版本、地址族、端口），用真实 HAProxy 抓下的 v1/v2/健康检查字节；模糊测试；监听器测试（列出 + 头、列出无头、列出不发字节到超时、未列出 + 头、TLS 在头之后、`LocalAddr` 不变、调用方截止时间不被替换、`Accept` 不等头）；app 级测试（经入口时登录限流按客户端分桶、访问日志 `client_addr` 与 `peer_addr`、agent 的 `last_remote_addr`、列出的入口不发头被关闭、回环不需要头且不准发头、不合格的列表让 server 起不来）；成员转发测试（HTTP 入口与四层入口两种情况下，非 leader 成员转发后 leader 看到的客户端、对端与来源）。
- L3 用例（`-tags=docker`）：按摘要固定版本的 HAProxy 容器以 `mode tcp`、`send-proxy-v2`、`check-send-proxy` 放在进程内 server 前面，两个客户端从不同的回环地址经它登录。断言 HAProxy 自己的健康检查只把两端都开的后端判为 UP，只开一端（两个方向）的后端判为 DOWN、请求得不到服务；两个客户端的登录限流互不影响；访问日志的 `client_addr` 是客户端、`peer_addr` 是 HAProxy；经它接入的 agent 的 `last_remote_addr` 是 agent 自己的地址。镜像缺失时拉取，`GPUWORKS_TEST_STRICT=1` 下拉不到算失败。
