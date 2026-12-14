# ADR 0142: 管理面的访问收紧：管理面与终端按来源网段限定，登录可加 TOTP，放宽限制的动作逐次要第二因素

日期：2026-12-11 · 状态：提议中（与 [ADR 0141](0141-node-holds-its-own-boundary.md) 互补：0141 处理 server 主机失守，本 ADR 处理管理员账号或会话被盗；登录方式沿用 [ADR 0085](0085-external-identity-connectors.md)、[ADR 0136](0136-tenant-accounts-sign-in-and-compatibility.md)，来源地址的解析沿用 [ADR 0012](0012-public-url-resolution-order.md) 的 `TrustedProxies`；维护命令开库方式沿用 [ADR 0107](0107-maintenance-commands-open-the-served-backend.md)）

## 背景

偷到管理员口令或会话的人今天能做的事：

- **控制台登录只有用户名与密码。** `POST /api/v1/auth/login`（`api/auth.go`）有失败限流（`api/auth_throttle.go`），没有第二因素；密码正确时限流清零这个账号的失败计数（`CheckAccepted` 分支）。连接器登录（`GET /api/v1/auth/complete`）的二次验证由身份源负责。
- **会话能做的事没有第二道门槛。** 被盗的会话可以给管理员链接一个自己控制的外部身份（`POST /api/v1/users/{id}/identities`）、建管理员、改别人的密码、发平台令牌，从此有一条不经密码的登录路径。
- **Web 终端打开的是 root shell。** `GET /api/v1/nodes/{uuid}/terminal` 只要求登录会话与 `nodes.terminal` 权限。`TerminalSettings`（`store/terminal.go`）只有一个总开关与并发、空闲上限，存在设置里，`settings.manage` 就能改；解析失败时回到默认值，即全部放开。
- **管理面可以绑到单独的地址，但不能按来源限定。** `server.yaml` 的 `listen.console`、`listen.agent`、`listen.gateway` 已经把三种功能分到各自的地址（`serverconfig/listen.go` 的 `FunctionOf`），由接受连接的成员在 `app/listener.go` 的 `listenerEntry` 里判断，早于转发给主节点、早于 `platformGuard`。单网卡的主机、或运维与业务同网段时，只靠绑定地址分不开。
- `FunctionOf` 把节点在接入时用接入令牌调用的路由归为 `console`：`/api/v1/kube/enroll`、`/api/v1/kube/conflict`、`/api/v1/slurm/enroll`、`/api/v1/slurm/gpu-nodes`，以及根下的 `/kube/manifest.yaml`、`/kube/check.sh`、`/slurm/setup.sh`、`/slurm/check.sh`、`/slurm/token-status`（`api/api.go`）。所以把 `listen.console` 绑到运维网段，Kubernetes 与 Slurm 节点就接不进来。

来源地址已有统一的解析：`auth.ProxyTrust.ClientAddr`（`auth/proxytrust.go`）只采信 `TrustedProxies` 列出的代理送来的转发头。

被盗的是管理员账号或会话时，凡是这个会话自己就能撤掉的限制都不算限制。所以本 ADR 的每一项都回答：同一个被盗的会话能不能把它撤掉。

## 决策

1. **管理面按来源网段限定，在接受连接的地方判断。**
   - `server.yaml` 加 `security.management_allowed_networks`（CIDR 列表，空表示不限）。只能在配置文件里设，改了要重启：锁住自己时登录主机改文件即可恢复，被盗的会话也改不了它。
   - 列表不接受回环地址（启动校验拒绝），解析结果为回环地址的请求也从不匹配任何条目：同机的入口代理不带转发头时，所有客户端都解析为回环地址，无法与 SSH 隧道区分，而默认的 `trusted_proxies` 就信任回环地址，`gpuworks expose` 还能在运行时打开同机入口。经 SSH 隧道管理的部署把隧道指向 server 自己的网卡地址（`ssh -L 8800:<server 地址>:8800`），并把那个地址列进去。
   - 判断在 `listenerEntry` 里：`FunctionOf` 为 `console` 的请求，来源（`ClientAddr`，`listenerEntry` 为此拿到 `ProxyTrust`）不在列表里时回一个不带正文的 403，不进转发、不进 `platformGuard`，不暴露产品与地址。拒绝经与 `notServedAnswer` 相同的 `businessChain` 写访问日志（来源、路径、`management_source_refused`），所以「为什么打不开控制台」查 server 日志就有答案。
   - 集群里每个成员按自己的配置判断。文档要求各成员配置一致；成员的观测值新增 `management_networks_digest`（列表的规范化摘要），由集群命令显示是否一致；这是外部构建依赖的面，同一改动更新 `internal/server/cluster/external_surface_test.go`。
   - `FunctionOf` 把上面列出的接入路由改归 `agent`：它们用接入令牌或节点令牌认证，本来就不是管理面。访问日志按 `FunctionOf` 的分类随之改变，同一改动覆盖。经扩展注册、用 `AccessPublic` 暴露在 `/api/v1` 下的路由仍归 `console`；节点要调用它们的扩展，自己说明部署要求。这些写进升级说明。

2. **终端按来源网段与种类限定。**
   - 来源网段放 `server.yaml` 的 `security.terminal_allowed_networks`（空表示同管理面），启动校验同决策 1。
   - 种类开关放 `TerminalSettings`：`host_enabled`、`container_enabled`，默认 `true`，升级保持原状。关闭随时可以；打开（从关到开）是决策 4 的放宽动作。
   - `TerminalSettings` 解析失败时改为全部关闭，设置页给出码 `TERMINAL_SETTINGS_UNREADABLE`。`PUT` 里没带的字段保留原值。
   - 回退到不认识这两个字段的版本时，旧版本只认 `enabled`：两种都关闭时同时写 `enabled=false`，所以「全部关闭」在回退后仍然成立；只关一种在回退后失效，升级说明写明。
   - 判断在 `nodeTerminal` 里、占用并发名额与写会话记录之前：来源不允许返回 403 `TERMINAL_SOURCE_NOT_ALLOWED`，种类关闭返回 403 `TERMINAL_KIND_DISABLED{kind}`（`kind` 只取 `proto.TermTarget*`）。`GET .../terminal/settings` 的预检返回同样的码，控制台只展示。
   - 终端会话记录的 `ClientIP` 不改（仍记 socket 对端，ADR 0104 决策 1）。节点本地策略（ADR 0141 决策 2）是第二道判断。

3. **账号可绑 TOTP；绑定了的账号，任何登录路径都要过第二步。**
   - TOTP 按 RFC 6238：SHA-1、6 位、30 秒，前后各容一个步长。
   - 新表 `user_totps`：一个用户一行，密钥用 `auth.Secretbox` 加密，启用时刻，最后接受的步长，失败计数与锁定截止时刻。接受一个码用条件更新（只在新步长大于已存步长时成功），两个并发请求不会接受同一个码。
   - 新表 `user_totp_recovery_codes`：每行一个哈希与使用时刻，绑定时生成 10 个，只显示一次。
   - **两步登录，第二步之前没有会话。** 已绑定的账号，`POST /api/v1/auth/login` 密码正确后不建会话、不发 JWT，回 200，正文为 `{"next_step": "totp", "ticket": "…"}`：这是登录流程的下一步，不是失败，所以不带失败码（ADR 0067）。连接器登录完成（`GET /api/v1/auth/complete`）时，账号已绑定 TOTP 的，同样不建会话，转到第二步页面；票据只放在 HttpOnly Cookie 里，不进 URL：被盗会话链接的外部身份也绕不过已绑定的第二因素。
   - 票据存在新表 `login_totp_tickets`：只存哈希，绑定浏览器 Cookie，5 分钟过期，一次性，带尝试次数，满 5 次作废。客户端带票据与码（或恢复码）调 `POST /api/v1/auth/login/totp` 完成登录。
   - **限流：** 账号还差第二步时，密码正确不清零这个账号的失败计数。TOTP 失败按账号计数，持久化在 `user_totps` 上（跨重启、跨换主），锁定按登录限流的指数退避加长（`auth_throttle.go`），码 `TOTP_INVALID`、`TOTP_LOCKED`；每次锁定写 server 日志（ADR 0104 实施后为审计事件）。
   - `login_totp_tickets`、`user_totps`、`user_totp_recovery_codes` 的外键都到 `users`，写 `// Ownership: tenant, from User.`；票据与恢复码的哈希按 ADR 0094 决策 9.2 登记为凭据例外（同 `TokenHash`）。同一改动加进 ADR 0094 决策 9 的清单与 `scripts/check_architecture.sh`。
   - 新路由进 `platformRecoveryRoutes`（平台锁定时仍能完成登录）、`notManagementAuthenticated`、`route_sessions`、`route_effects`，带公开路由限速。
   - 已经用密码登录换取 JWT 的脚本，在账号绑定 TOTP 之后不再能登录；升级说明写明，脚本应改用平台令牌。

4. **放宽限制的动作逐次要第二因素。**
   - 下列动作的请求必须带一个当场的 TOTP 码（请求字段 `totp_code`），否则 403 `TOTP_CODE_REQUIRED`。一个码只授权一次请求，批量请求算一次请求。动作码另有自己的步长计数（与登录的分开，各自只升不降），所以刚登录完就能做动作，同一个码也不能在两次动作里重放。这些路由一律只收登录会话（`sessionOnly`），平台令牌做不了：
     - 把一种终端从关闭改为打开（`PUT` 终端设置，决策 2）；打开一个终端会话本身不需要码；
     - 打开安全设置里的放行项（ADR 0129 的 `container_host_access`、推理开放访问），安装与信任插件；
     - 解绑自己的 TOTP（另需密码）、重新生成恢复码；
     - 账号与权限：建用户、授予管理员、重置别人的密码、给用户链接外部身份、签发平台令牌；
     - 平台钥的导入与轮换（ADR 0141 决策 7）、节点 token 重签与全部作废（ADR 0141 决策 10）。
   - 不设时间窗：登录后几分钟内被盗的会话，也做不了这些事。
   - 未绑定 TOTP 的账号做这些动作照旧，界面提示绑定；这条约束只保护已绑定的账号，见取舍。哪些动作需要码由 server 判断（路由表登记），控制台按返回的码弹出输入框。

5. **要求平台管理员必须绑定。**
   - `server.yaml` 的 `auth.require_totp`，取值 `none`（默认）或 `platform_admins`，与 ADR 0136 决策 9.2 的登录策略放在同一处；被盗的会话改不了它。
   - 设为 `platform_admins` 时，未绑定的平台管理员在任何登录路径上都不能完成登录（`TOTP_ENROLLMENT_REQUIRED`），绑定只能走带外方式，只拿到密码或外部身份的人没法替他绑上自己的设备：
     - 主机上的 `gpuworks totp enroll --tenant <租户> --user <名字>`：按 ADR 0107 的方式打开库（SQLite 构建上 server 运行时也可用，副本库构建上 server 运行时由 `server.lock` 拒绝），在终端打印密钥与 `otpauth://` URI，确认一次码后生效；
     - 或者另一位已绑定的平台管理员在用户页为他生成一次性绑定码（决策 4 的动作）。绑定码存在新表 `totp_enrollment_codes`：只存哈希，24 小时过期，一次性，`// Ownership: tenant, from User.`。
   - 已发的平台 API token 不受影响：它们打不开终端，也做不了决策 4 的动作（这些路由只收会话）；全部作废走 ADR 0141 决策 10。

6. **丢了设备时的恢复。**
   - 默认租户：`gpuworks reset-password --reset-totp`，只清 TOTP 时可以不改密码（`--keep-password`）。
   - 租户账号：租户管理员经 `DELETE /api/v1/users/{id}/totp`（`users.manage`，租户范围，决策 4 的动作）清除。

## 取舍

- **新增的持久化事实：** TOTP 密钥、恢复码、登录票据、绑定码。它们都无法从别处推出。WebAuthn 更强，但浏览器只在 HTTPS（或 localhost）下提供，许多远程访问的内网部署没有正式证书，先做 TOTP。
- **网段与强制绑定只放配置文件：** 被盗的会话改不了，锁住自己时登录主机就能恢复。代价是改它要登录主机，这本来就是部署时决定、很少改动的事。
- **第二因素只保护已绑定的账号：** 不强制时，未绑定的管理员被盗，攻击者可以替他绑上自己的设备。要堵住这一点就设 `auth.require_totp: platform_admins`。
- **逐次要码比时间窗麻烦：** 连续做几次放宽动作要输入几次码。这些动作本来就少见，换来的是被盗会话在任何时刻都做不了它们。
- **管理面被拒时不返回正文：** 浏览器里看到的只是 403，原因要查 server 日志。

## 后果

- 新码：`TERMINAL_SOURCE_NOT_ALLOWED`、`TERMINAL_KIND_DISABLED`、`TERMINAL_SETTINGS_UNREADABLE`、`TOTP_INVALID`、`TOTP_LOCKED`、`TOTP_ENROLLMENT_REQUIRED`、`TOTP_CODE_REQUIRED`，各带 en/zh 文案。管理面的拒绝不带码（不回正文）。
- 新表四张（`user_totps`、`user_totp_recovery_codes`、`login_totp_tickets`、`totp_enrollment_codes`），各自的迁移按迁移规约测试。
- 新路由（绑定、确认、解绑、恢复码、绑定码、`login/totp`）进全量路由清单，按 API 契约规约测试；决策 4 的动作在路由表里登记为需要码，由测试断言每条都要求。
- 新的成员观测值 `management_networks_digest`；新 CLI 子命令 `gpuworks totp enroll`。
- `FunctionOf` 的改动、`server.yaml` 新键、密码登录脚本的变化写进升级说明与配置参考。

## 实施状态

未实施。顺序：决策 1；决策 2；决策 3 至 6 一起（逐次要码与 TOTP 不能分开交付，否则决策 2 的「打开要第二因素」无从实现）。
