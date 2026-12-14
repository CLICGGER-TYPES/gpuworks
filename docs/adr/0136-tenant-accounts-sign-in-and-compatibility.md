# ADR 0136: 非默认租户的账号由核心路由管理，平台管理员按 `tenant_id` 作用于各租户，登录落在工单的租户；扩展路由缺省为平台范围；租户兼容检查按版本比较

日期：2026-12-08 · 状态：已接受，决策 1、2、7、8、10 已实施，其余尚未实施；决策 11.4 与 11.7 于 2026-12-13 修订，决策 11.8 与 11.9 同日新增（所有者决定），决策 11.1 的 DTO 同日随 ADR 0100 的租户停用加 `disable`（细化 [ADR 0094](0094-tenant-as-ownership-scope.md) 第 3 步与决策 6、7.4，修订其决策 8 的「按租户回答功能可用性」一行与决策 9 的「settings 拆出」一条和 9.4 的总线隔离；把 [ADR 0101](0101-action-authorization.md) 实施顺序第 5 步里扩展路由「缺省为平台」提前；补充 [ADR 0100](0100-account-and-tenant-states.md) 决策 4 与 [ADR 0085](0085-external-identity-connectors.md) 决策 5）

## 背景

ADR 0094 第 3 步让会话、凭证与登录带租户，并允许建第一个非默认租户。动手前对照现有 ADR，有几件事没有定，或者照原文做不了：

- 没有 ADR 定义怎样建账号、设角色、由管理员重置密码。ADR 0094 决策 7.3 假定「别的租户的账号由该租户的管理员重置」，ADR 0100 决策 4 要求平台管理员能解锁租户的最后一个管理员，但没有一条路由能做到。
- 平台管理员的会话在默认租户里；它怎样指明要操作哪个租户的账号，没有规定。
- 登录前怎样确定租户只写了「按路径或域名」；连接器的登录入口出现在哪个租户的登录页、一次登录最后落在哪个租户，没有规定。
- ADR 0094 决策 6 把租户能否删除留给第 3 步。
- 连接器经 `host.accounts` 完成登录（ADR 0085）。这组操作只作用于默认租户，要让它们在租户内工作，同时不把每个完成登录的变体都复制一份带租户的。
- ADR 0101 决策 7 规定扩展动作缺省为平台范围，但 `RouteSpec.Scope` 在它的第 5 步才来。第 3 步一旦让非默认租户的凭证生效，编译模块与插件的路由今天只看角色，非默认租户的管理员就能调平台范围的扩展路由。
- ADR 0094 决策 7.4 要求的三条兼容检查，照原文有一条永远不会触发（见决策 7），另两条要选拒绝码和版本比较的方式。
- ADR 0094 决策 8 的「按租户回答功能可用性」指向 ADR 0084 决策 6「或单独的 ADR」，两者都没有；决策 9 要在第 3 步从 `settings` 拆出租户的部分（如登录策略），但登录策略在 `server.yaml`（`auth.local_password`、`auth.external.provision`），不在 `settings`；决策 9.4 把 `Host.Bus()` 是否隔离留给第 3 步。

## 决策

1. **账号由核心路由管理。** 建本地账号、设角色、管理员重置密码都是核心 API 的路由，属于动作 `users.manage`（ADR 0101 决策 1）。平台管理员可以作用于任何租户的账号，租户管理员只能作用于自己租户的账号：目标账号经租户句柄读，别的租户的 id 是 404 `USER_NOT_FOUND`（ADR 0094 决策 4）。
   1. 角色由一对路由设置：`POST /api/v1/users/{id}/grant-admin` 与 `POST /api/v1/users/{id}/revoke-admin`，不带请求体，都属于 `users.manage`（管理员级别、租户范围），像停用与启用、锁定与解锁一样成对。授予管理员是一项变更，在平台限制下被拒；撤销是一项缩减，照常可用（ADR 0100 决策 6）。对已是管理员的账号授予、对成员撤销，原样回答 200。
   2. 在默认租户里，两条路由不论调用方是谁都回答 409 `PLATFORM_ADMIN_ROLE_FIXED`：默认租户的管理员就是平台管理员（ADR 0101 决策 3），授予会多出一个平台管理员，撤销会少一个（本地管理员在内）。所以第二个平台管理员目前没有任何 API 路径；这件事留待以后决定（另一条命令或另一个 ADR），本 ADR 不决定。
   3. 建账号是 `POST /api/v1/users`，请求体 `{username, password?, display_name?}`，返回 201 与账号。建出的总是成员，管理员角色只经第 1 条的 `grant-admin` 授予，这样角色只在一处设置。用户名是 1 到 64 个字符、首尾无空白、不含控制或不可见字符的文本，在租户内唯一；不合规是 400 `USERNAME_INVALID{max}`，已被占用是 409 `IDENTITY_USERNAME_TAKEN{username}`（与连接器建号同一个码）。不给 `password` 时账号没有本地密码，只能经之后链接的外部身份登录。管理员重置密码是 `POST /api/v1/users/{id}/password`，请求体 `{password}`，返回账号；它删除该账号的全部会话，平台令牌与 API key 不变。不能用它改自己的密码（409 `OWN_PASSWORD_RESET`）：自己的密码经 `POST /api/v1/auth/password` 改，那里要证明当前密码。也不能用它改本地管理员的密码（409 `LOCAL_ADMIN_PASSWORD_RESET`）：本地管理员是身份源不可达时还能登录的账号（ADR 0071 决策 11），别的管理员不能经设密码接管它，它自己改，或由运维在服务端用 `gpuworks reset-password` 重置。两者的密码都按密码规则校验（`PASSWORD_LENGTH` 等）。`auth.local_password: local_admin` 时，带密码的建账号与重置密码都是 409 `LOCAL_PASSWORD_DISABLED`，不带密码的建账号照常。两者都给出权限，在平台限制下按改动拒绝。

2. **平台管理员用 `?tenant_id=` 指明租户。** `/api/v1/users…` 路由接受查询参数 `tenant_id`，只对平台管理员有效：它让这次请求在该租户里读写账号，不改变调用方自己的租户。其他调用方带这个参数一律 403 `ACTION_NOT_ALLOWED`（`action` 为路由的动作），即使它指的是调用方自己的租户，这样参数的意思只有一种。不带时是调用方自己的租户。

3. **登录前按路径上的 slug 确定租户，没有租户列表。** 非默认租户的登录页是 `/t/<slug>/login`；`/login` 是默认租户。公开的租户列表会把一台共用 server 上的全部租户列出来，所以不提供选择器。知道 slug 的人能在登录页上看到租户的名字。按域名确定租户（`tenants` 加域名列，按 Host 头查找）以后再做，不改本条。
   1. 密码登录这样带租户（2026-12-10 补）：`POST /api/v1/auth/login` 的请求体多一个可选的 `tenant`（slug），不给时是默认租户；`GET /api/v1/auth/sign-in-options?tenant=<slug>` 回答那个租户登录页的登录方式，并多一个 `tenant: {slug, name}`。slug 不存在时，`sign-in-options` 回答 404 `TENANT_NOT_FOUND`（知道 slug 才能看到名字，本条已接受这一点），登录回答与用户名或密码错误相同的 401，不说出租户是否存在。`GET /api/v1/auth/me` 多一个 `tenant: {id, slug, name, sign_in_path}`，控制台据此显示登录后实际所在的租户（决策 4），退出登录后回到 `sign_in_path`。失败的登录按租户里的账号限流，与同一账号的改密码共用计数。连接器登录带租户（决策 4、6）不在这一步。

4. **一次登录落在工单的租户，登录页的租户只是提示。** 连接器的登录入口出现在每个租户的登录页上，除非模块用 `Host.SetSignInTenants` 收窄。从 `/t/x/login` 开始的登录把 `x` 作为提示交给连接器；连接器签发的登录工单写明账号所在的租户，会话就在那个租户里，不论从哪个登录页开始。这样一个目录连接器可以从 `/login` 把各分支机构的人登录到各自的租户。

5. **租户不删除，只停用。** 租户行没有删除路径，`tenant_id` 也不加外键：可删除的归属边界会让它拥有的行变成孤儿（ADR 0094 决策 2 对默认租户的理由同样适用于每个租户）。停用按 ADR 0100 的租户状态。slug 出现在登录路径里，创建后不能改；显示名可以改。

6. **`host.accounts` 只增不改。** 连接器完成登录的方式收敛到一个出口：模块在 `*accounts.Accounts` 上算出登录结果（建号、链接或拒绝），再交给一个 `Host.FinishSignIn`；在租户内操作经 `Accounts().In(tenant)`。已有的 `CompleteSignIn` 与 `Accounts()` 保持签名，仍作用于默认租户，编译模块与插件按自己的节奏迁移。具体签名与只链接不建号的完成方式一起定，在实施它的改动里写进本 ADR。

7. **扩展路由在声明范围之前一律是平台范围。** ADR 0101 第 5 步的 `RouteSpec.Scope` 与清单 `scope` 之前，编译模块的路由与插件的动态路由按平台范围问上限函数（`auth.RoleCeiling`）：非默认租户的调用方，管理员与成员都一样，得到 403 `ACTION_NOT_ALLOWED`，点名路由的动作与扩展；默认租户的答案逐字节不变。控制台清单不给非默认租户的调用方列扩展的导航项。这条必须在第一个非默认租户的凭证生效之前上线。

8. **ADR 0094 决策 7.4 的三条检查这样落地。**
   1. 直接打开库的维护命令（`migrate`、`reset-password`、`plugin` 的子命令、`support-bundle` 与扩展加的命令）在打开（与 serve 一样先补上本构建有而库里没有的迁移）之后、做自己的事之前，做与 serve 启动相同的检查（`compat.CheckStartup`），拒绝时关库退出，命令要做的修改不会发生；只读的 `plugin compat` 不经这个打开，照旧列出标记。集群恢复、地址激活与集群初始化不加检查：它们只写集群元数据，不碰租户数据，之后的 serve 启动会拒绝这份库。
   2. 独立库（`ux.db`、`stats.db`）各加一张一行的 `tenancy` 记录，记着它在主库 `tenancy` 标记的哪个版本下写过，只升不降。这张表是附加的，加它不改文件的 schema 版本（`ux.db` 仍是 2，`stats.db` 仍是 4）：v26.12.0 及以后的版本打开这两个库时只比较 schema 版本，只按日期表名找表，不读这张表，所以只有默认租户时回滚照常打开它们。记录升到 2 时，同一个事务把文件的 schema 版本标为 `ux.db` 3、`stats.db` 5：布局不变，只是让更早的版本按已有的 schema 版本检查拒绝这份文件，因为它从此可能有另一个租户的记录。serve 打开它们时，记录的版本高于主库标记的版本就以 `DATA_FILE_AHEAD_OF_DATABASE`（`file`、`version`、`database_version`）拒绝启动；否则把记录提到主库的版本。原文的条件「独立库有标记而主库没有」不会成立：第 1 步起主库总有 `tenancy` 标记。按版本比较才能认出「主库恢复到了建第二个租户之前的快照」；恢复到建第二个租户之后的快照时，两边都是 2，认不出来，而恢复同样把主库的自增序列退回去（见「后果」）。建第一个非默认租户的流程在运行中把两个独立库的记录提到 2。
   3. 换二进制的拒绝用新码 `SERVER_RELEASE_TOO_OLD_FOR_DATA`（`release`、`needs`、`marker`、`version`），不复用 `SERVER_NEWER_THAN_RELEASE`：后者说的是目标构建不比当前新，`--force` 可以越过；前者说的是数据不允许这个版本，什么开关都越不过。`tenancy` 达到 2 之后，`gpuworks upgrade`（含 `--force` 与 `--check`）、控制台的升级（渠道下载与上传）都拒绝换到地板版本 v26.12.0 之前的发布，控制台的版本列表把它们标为不可选（`reason: "data"`）。只比较版本号的主、次、修订三段：从标签往后描述的构建（`v26.12.0-5-gabc1234`）算在标签之后；没有版本号的 nightly 构建按构建时间，与 v26.12.0 标签所在提交的时间（2026-11-26T12:48:50Z）比较：标记检查（ADR 0071 决策 16）在 2026-11-17 进入主线，渠道从主线构建，所以这个时间之后的 nightly 都带着它；没有构建时间的本地构建算在地板之前。读不出主库标记时，地板之前的发布一律拒绝；数据库不存在时不拒绝。

9. **修订 ADR 0094 决策 8 与 9。**
   1. 「按租户回答功能可用性」推后，不在第 3 步。可用性仍是整台安装一个答案，对每个租户相同，所以答案仍然正确；真要按租户不同时，再按 ADR 0084 决策 6 或单独的 ADR 设计。
   2. 第 3 步不从 `settings` 拆出任何东西。登录策略在 `server.yaml`，是整台安装的；租户各自的登录策略要有需求时另行决定。
   3. `Host.Bus()` 不做租户隔离。携带租户数据的主题在事件里带租户 id（决策 9.4 与 ADR 0100 决策 8 已经这样要求），订阅方按租户过滤。

10. **模块经 `Host` 只读租户。** 编译模块用 `Host.Tenants(ctx, cursor, limit)` 按创建顺序分页读全部租户，用 `Host.TenantBySlug(ctx, slug)` 按 slug 读一个，得到的只有 id、slug、显示名与创建时间，没有租户拥有的任何东西。模块不建、不停用、不改租户：这些只经核心路由（决策 5、ADR 0100），所以一个模块出错不会让租户消失或换名。两个方法都读 Store，不能在钩子里调用；租户状态随 ADR 0100 加进同一个结果。插件的宿主读取（`host.tenants`）等第一个需要它的插件包。

11. **租户由平台管理员经核心路由建与改（2026-12-10 补，所有者决定）。** 四条路由都属于动作 `tenants.manage`（平台范围、管理员级别，ADR 0101 决策 1），所以只有平台管理员能调，非默认租户的调用方得到 `ACTION_NOT_ALLOWED`。
   1. `GET /api/v1/tenants` 按 id 顺序列出全部租户（默认租户在内），带 `page`、`page_size` 时只读那一页，形状与其他分页列表相同，另加列表级的 `actions: {can_create}` 与 `create_refusal`（不能建时是一条通知 `{code, params}`，能建时为 `null`）。`POST /api/v1/tenants` 建租户，返回 201；`GET /api/v1/tenants/{id}` 读一个；`PATCH /api/v1/tenants/{id}` 只改 `name`。租户的 DTO 是 `{id, slug, name, state, disable, created_at, sign_in_path, actions: {can_rename, can_disable, can_enable}}`：`state` 为 `enabled` 或 `disabled`，`disable` 是停用时的 `{reason, disabled_at}`、启用时为 `null`；`can_disable` 在非默认租户已启用时为真，`can_enable` 在租户已停用且平台没有被限制为只读或锁定时为真，停用与启用的路由见 ADR 0100（2026-12-13 修订）；控制台只在租户页上提供停用与启用，租户页按 11.7 的 `tenants_available` 出现；`sign_in_path` 是默认租户的 `/login` 或别的租户的 `/t/<slug>/login`。行与 DTO 是两个类型。
   2. slug 是 2 到 32 个字符的 `[a-z0-9-]`，以字母开头，不以 `-` 结尾，在全部租户里唯一（`default` 已被默认租户占用），创建后不能改（决策 5）。不合规是 400 `TENANT_SLUG_INVALID{min, max}`，已被占用是 409 `TENANT_SLUG_TAKEN{slug}`。`name` 按显示名的规则（不超过 128 个字符、不含控制字符），且不能为空，否则 400 `TENANT_NAME_INVALID{max}`。
   3. 第一个管理员有两条路，都由决策 1 的代码设角色，角色只在一处设置：建租户的请求体可带可选的 `admin: {username, password?, display_name?}`，在建租户的同一个事务里按 `POST /api/v1/users` 的规则建这个账号，再按 `grant-admin` 的规则让它成为管理员，任何一步被拒都什么也不建，拒绝码与那两条路由相同；或者先建租户，再用 `POST /api/v1/users?tenant_id=` 与 `grant-admin?tenant_id=`。
   4. 能建多少个租户由一张只由编译模块推送的表 `tenant_capacity@1` 决定：`{max_tenants, refuse}`，`max_tenants` 是整数或 `null`（这一方不设上限），数的是全部租户（默认租户在内），`refuse` 是超出时给出的通知 `{code, params}`，码按推送方的声明。几方都推时取最小的 `max_tenants`，用那一方的 `refuse`。没有一方的表生效时，核心只允许默认租户：上限是 1，拒绝是核心自己的码 `TENANT_CAPACITY_NOT_SET`（没有参数，英文原文说没有扩展设定租户容量），回答的形状与推送方的拒绝相同（409）（2026-12-13 修订，所有者决定；原文为「没有人推时不设上限」）。所以只有生效的表（`max_tenants` 为 `null` 的也算）能让人建第二个租户；推送方撤回、不再安装或不再编译进来，都回到这个缺省。判断在建租户的写事务里数租户行，超出时回 409，码与参数就是 `refuse`。这张表只限制新建：调低到已有的租户数之下，已有的租户一个也不动。列表的 `can_create` 与 `create_refusal` 由同一个判断算出，所以控制台在提交之前就显示拒绝。这里只说容量，不说为什么有这个容量。
   5. 建租户是一项变更，不是增长：平台被限制（只读或锁定）时按变更拒绝，`create_refusal` 同样给出这条拒绝；计数上限（ADR 0102）与节点的扣留不管它，一个新租户不占任何资源。
   6. 建第一个非默认租户的那个流程把 `tenancy` 标记与 `ux.db`、`stats.db` 的记录提到 2（决策 8.2），都在回答 201 之前；独立库的记录由回答这次请求的 server 提升，集群里其余成员的独立库在它们下一次 serve 打开时按主库的标记提升（决策 8.2 的比较）。它不记自增高水位：主库的自增序列在 serve 打开时按独立库的行提升（见「后果」里的修订）。
   7. 租户页在开源控制台里，不看角色。菜单项按控制台清单的 `tenants_available` 显示：调用方有 `tenants.manage`，并且现在能建租户，或者已有默认租户之外的租户，server 才给出 `true`，否则不给这个字段（2026-12-13 修订，所有者决定；原文为按清单里是否给出 `tenants.manage` 显示）。所以没有一方设定租户容量、只有默认租户的安装不显示这个菜单；已有别的租户的安装仍显示，用来查看与改名。在决策 11.8 的读回之前，只有默认租户的安装不给出这个字段，菜单项到控制台下一次读清单（定时重读或回到前台）时出现。页面本身仍按 `tenants.manage` 显示，不做任何判断：能不能建、拒绝什么、上限多少，都来自 server 的 DTO，不能建时显示列表的 `create_refusal`。
   8. 一个成员在它的领导任期读回推送状态之前，不知道生效的租户容量：它在这之前加载的快照可能早于别的成员在任期里提交的推送。这段时间里建租户一律拒绝，回 503 与 `Retry-After: 1`，码 `TENANT_CAPACITY_NOT_READ`（没有参数）；列表的 `can_create` 为 `false`，`create_refusal` 是这条拒绝。任期结束时回到这个状态。不用决策 11.4 的缺省拒绝顶替它：在推送方确实设了容量的安装上，那条拒绝会错说没有扩展设定容量；可重试的 503 说的是实情，与计数上限读回之前的 `COUNT_LIMITS_NOT_READ`（ADR 0102）同一个做法（2026-12-13 新增，所有者决定）。
   9. 只由编译模块推送的种类（`tenant_capacity`，以及 `count_limits` 与 `action_restrictions`）只数编译进来的模块的表。插件包不能推这些种类，它的 id 也不能与编译进来的模块重名；但一个模块不再编译进来之后，用它的 id 装的插件包不能继承它留下的表：否则在没有任何模块的构建上，一张留下的 `max_tenants: null` 就会放开建租户（2026-12-13 新增，所有者决定）。

## 扩展等级

- 决策 6 只增加 `host.accounts` 的操作与 `Host` 的方法，已有操作保持签名与行为（ADR 0085「扩展等级」第 7 条）。
- 决策 10 只给 `Host` 增加两个读方法，以后增加字段（如租户状态）只加在结果里，不改签名。
- 决策 7 收紧扩展路由在非默认租户上的可达性；默认租户的调用方不受影响，非默认租户在第 3 步之前不存在，所以没有已有调用方的行为变化。扩展要对租户开放路由，等 ADR 0101 第 5 步的 `Scope`。
- 决策 11 新增一种只由编译模块推送、带版本的表 `tenant_capacity@1`；以后的版本只加字段，没有一方的表生效时只允许默认租户（2026-12-13 修订，原文为「没有推送方时不设上限」）。模块仍然不建、不改租户（决策 10 不变），它只能限制能建多少个。

## 取舍

- 决策 2 用查询参数而不是独立的 `/tenants/{id}/users…` 路由：路由表、动作与上限只有一份，平台管理员与租户管理员走同一组处理函数。代价是每条 `/users…` 路由都要处理这个参数，由一个共用函数解析并在路由测试里逐条钉住。
- 决策 4 让连接器决定租户：一个目录服务可以同时服务多个租户；代价是登录页上的租户名字不保证就是落点，控制台在登录之后显示实际的租户。
- 设角色不另设动作 `users.assign_role`（这样扩展的 `actions.restrictions` 行可以让租户管理员管账号而不能任命管理员）：ADR 0101 决策 1 拆分动作的唯一理由是级别不同，两者都是管理员级别、租户范围，另设动作要先修订那一条；现在没有要这样收紧的扩展。有了这样的需求时再修订 ADR 0101 决策 1。
- 决策 8.2 不在加记录时就提高独立库的 schema 版本：那样从这个版本回滚到任何更早的版本，都要移开 `ux.db` 与 `stats.db`、丢掉其中的历史，即使从没有过第二个租户；而这个拒绝只在有第二个租户之后才有用。
- 决策 8.3 的 nightly 按构建时间判断，若有人在地板时间之后从旧分支构建 nightly，会被当成地板之后；渠道只从主线构建，这种构建不在渠道里。
- 决策 11.4 的 `max_tenants` 数全部租户（默认租户在内），而不是只数另建的：判断与列表用同一个数，不用为默认租户另算；推送方想说「另外能建几个」时自己加 1。决策 11.3 的 `admin.password` 与 `POST /api/v1/users` 一样可选：经链接的外部身份登录的管理员不需要本地密码；代价是不给密码又没有链接时，这个管理员要等链接之后才能登录。

## 后果

- 第一个非默认租户可以建之前，决策 1、2、7 与决策 8 的三条都要在同一个发布里。
- 建租户的流程在建第一个非默认租户时就把 `ux.db` 与 `stats.db` 的记录提到 2，不等下一次启动：否则这之间回滚，更早的版本仍会打开已经有第二个租户的记录的文件。这一步要有测试。
- 补充上一条（2026-12-10）：在控制面集群里，建租户时立即提升的只是回答这次请求的那个成员的 `ux.db` 与 `stats.db`；其他成员的文件在各自下一次 serve 打开时按主库的 `tenancy` 标记提升（决策 8.2 的比较）。这之间若在那样的成员上把二进制换成租户之前的版本，它会打开自己的文件。受支持的升级与回滚（`gpuworks upgrade`、控制台升级）按数据地板拒绝这样的版本（决策 8.3），所以这个缺口只经不受支持的换二进制方式打开，是 ADR 0094 决策 7.4 已接受的剩余风险的一例；不为它另建经消息总线通知各成员提升的机制。
- 决策 8.2 认不出恢复到建第二个租户之后的快照：主库与独立库的记录都是 2，可恢复把主库的自增序列退回快照时的值，之后新建的部署与 key 会重新用上独立库里别的租户的记录所点名的 id（ADR 0094 决策 7.4 说的风险）。这一处由建租户的那一组补上，与建租户的接口一起落地：独立库在 `tenancy` 记录旁记下主库各张表的自增高水位（独立库不在快照里，恢复不会把它退回去）；serve 打开时，主库哪张表的序列低于记下的高水位，就在一个事务里把它提上去，不拒绝启动，也不要运维做什么。测试恢复到建第二个租户之后的快照：不重用任何 id，再打开一次什么都不改。哪张表的 id 不是自增序列给的、提不上去，就停下来另作决定。
- 修订上一条（2026-12-10）：高水位不在建租户时记下，也不记在独立库里，而在 serve 打开时从独立库的行读出。建租户时记下的高水位漏掉此后才发出的 id，而之后新建的部署、key 与账号正是恢复后会被重用的那些；从行读出是准确的，也不怕崩溃，因为没有一条要和行一起写下的记录。做法：serve 打开时，在记录请求、发出任何 id 之前，读出 `ux.db` 与 `stats.db` 的行点名的最大部署、API key 与账号 id，在一个写事务里把主库 `deployments`、`api_keys`、`users` 的自增序列提到不低于它们；都不低时什么也不写，所以再打开一次什么都不改。不论有几个租户都这样做。每个最大值都是一次索引查找：`ux.db` 每天的请求表为此加 `user_id` 索引，`stats.db` 的六张部署汇总表加 `(deployment_id, 时间)` 索引，都是附加的，不改 schema 版本。保留期删掉的行不影响：没有存活的行点名的 id，重用无害。三张表都是 AUTOINCREMENT（有 `sqlite_sequence` 行）；哪张不是，启动以错误停下。集群里每个成员从自己的独立库读出最大值，经唯一的写入者提升，从不直接写主库。集群恢复不带独立库（恢复要求目标数据目录为空，其他成员从空目录重新加入，归档里没有 `ux.db` 与 `stats.db`），所以这个缺口在集群上不存在。
- 只有默认租户时，从这个版本回滚到更早的版本不用动 `ux.db` 与 `stats.db`。建过第二个租户之后，更早的版本拒绝打开它们，回滚要按回滚文档移开，丢掉其中的历史：这是 ADR 0094 决策 7.4 选定的做法，拒绝靠旧版本已有的 schema 版本检查。
- 会话与平台令牌带租户之后，非默认租户的凭证就能用了，而租户范围动作（ADR 0101 决策 1）的处理器还没有都只在调用方的租户里读写。建第一个非默认租户之前，每个租户范围动作的处理器都要做到这一点；已知还没有做到的：
  - `logs.read` 的日志搜索、上下文与直方图（`/api/v1/logs/…`）读所有租户的实例的日志；
  - [ADR 0099](0099-resource-ownership-classified.md) 实施状态里「建第一个非默认租户之前还剩的」各条：监控、AI 助手与 MCP 的整台安装视图，以及其余几条；
  - `store_default_tenant_uses` 计数的、转给默认租户的账号方法的其余调用方。
- 这件事由一个只增不减的放行清单检查：非默认租户的调用方只能做清单上的动作，其余动作一律拒绝；每个让处理器只在调用方租户里读写的改动，在同一个改动里把它的动作加进清单，并带上「租户 2 只看到自己的行」的测试；清单与还不在清单上的租户范围动作由预算或测试报告。建租户的接口（第一个非默认租户可以创建的那一步）以「每个租户范围动作都在清单上」为前提，这个检查不通过时不能落地。
- 修订上一条（2026-12-10，所有者决定）：建租户的接口不再以「每个租户范围动作都在清单上」为前提，而是随放行清单当时的样子落地。清单外的动作对非默认租户的调用方一律回答 `ACTION_NOT_ALLOWED`，所以上面列出的、还会读到别的租户的处理器对他们不可达；动作族以后在各自的改动里逐个加入清单。还没加入的动作就是 `pendingTenantActions`（只减不增），它是还关着什么的公开记录。建租户的改动写明非默认租户的用户第一天能用哪些页面。
- 剩下的换二进制方式还包括用较旧的二进制对已有安装执行 `install`（「修复二进制」）：跑的是旧版本自己的代码，本仓库的检查管不到。
- 决策 8.3 之后，存在过第二个租户的安装只能经快照恢复降到 v26.12.0 之前；本仓库管不到的换二进制方式（容器镜像、软件包）仍是 ADR 0094 决策 7.4 写明的剩余风险。
- 修订（2026-12-13，所有者决定）：没有扩展设定租户容量的构建（只有开源核心的构建）不能再建第二个租户。这条只管新建：之前在这样的安装上建好的租户、它们的账号与资源一个也不动，照常登录、查看与改名，租户页的菜单因为它们存在而继续显示。没有推送方的构建靠自己就守住这条，不依赖任何模块：能写租户行的只有默认租户的迁移与 `POST /api/v1/tenants`（`store.CreateTenant` 唯一的生产调用方），它在每个成员读回推送状态之前拒绝（决策 11.8），没有表生效时按缺省拒绝（决策 11.4），留下的表不被同名插件包继承（决策 11.9）；覆盖与 `pstate clear` 只作用于持有表的一方，没有生效的表时改不了缺省；按 `tenant_id` 建账号、登录与连接器只认已有的租户（`TENANT_NOT_FOUND`），没有批量建租户的路由，模块经 `Host` 只读租户（决策 10）。离线导入与恢复整份复制安装自己的数据库，不多出源库里没有的租户；能改数据文件的人能写任何一行，这在 server 的边界之外。

## 实施状态

- 决策 7 已实施（2026-12-08）：`api/extension.go` 与 `api/dynamic_extension.go` 以 `auth.ScopePlatform` 调 `ceilingGuard`，读路由要成员级别、写路由要管理员级别；`console_manifest.go` 对非默认租户的调用方不列扩展导航项。契约测试 `internal/testenv/extmodule/contract_route_scope_test.go`。ADR 0101 第 5 步（2026-12-10）之后，「缺省为平台」仍是零值：路由声明 `api.RouteScopeTenant` 或清单 schema 2 的 `scope: tenant` 时按租户范围问上限函数，契约测试 `contract_tenant_routes_test.go`；只缺级别的拒绝在功能门之前，范围的拒绝在功能门之后。
- 决策 10 已实施（2026-12-10）：`app/extension_host.go` 的 `Host.Tenants` 与 `Host.TenantBySlug`，读 `store.TenantDirectory` 与 `store.TenantBySlug`（`store/tenant_directory.go`，走读连接，按主键分页，每页至多 `store.MaxTenantReadBatch` 个，查询计划不扫表、不建临时 B 树）。契约测试 `TestAModuleReadsTheTenantsFromTheHost`。
- 决策 8 已实施（2026-12-08）：
  1. `cli/maintenance_store.go` 的 `openMaintenanceStore` 在打开之后调 `compat.CheckStartup`，拒绝时关库。
  2. `internal/sqliteutil/tenancy.go` 的一行记录，`uxstore` 与 `statsdb` 打开时附加，不改 schema 版本；记录升到 2 时同一事务把 schema 版本标为 3 与 5（`RaiseTenancy`）；serve 在 `openRequestSinks` 里比较并提升（`app/data_file_tenancy.go`）。建租户时提到 2 的一步已实施（2026-12-10）：`api/tenants.go` 的建租户在 `store.CreateTenant` 提升标记之后调 `ServerSettings.RaiseDataFileTenancy`，即 `readyDataFiles` 返回的提升函数，失败时回 500，租户已建，下一次 serve 打开时补上；契约测试 `TestATenantCapacityRefusesNewTenantsAndKeepsTheRest` 在真实 server 上读两个文件的记录，`app/data_file_raise_test.go` 钉住提升只改租户记录。回答请求的成员以外的成员在下一次 serve 打开时提升自己的文件；经消息总线驱动的提升没有建。
  3. `internal/server/datafloor` 判定地板与拒绝；`selfinstall` 的 `WithReleaseGuard`（`gpuworks upgrade`，在已是目标或超前于渠道的判断之后、`--force` 与 `--check` 之前）与 `InServiceDatabase.ReleaseGuard`（控制台升级）；`server_versions.go` 的 `reason: "data"`（经 `ServerSettings.ReleaseRefusedByData` 问控制台升级用的同一判定）；409 `SERVER_RELEASE_TOO_OLD_FOR_DATA`。
- 决策 1、2 已实施（2026-12-10）：路由在 `api/users_role.go`（`grant-admin`、`revoke-admin`）与 `api/users_create.go`（建账号、重置密码），store 的 `TenantStore.GrantAdmin`、`RevokeAdmin`（`store/account_role.go`）与 `CreateLocalUser`、`ResetUserPassword`（`store/account_create.go`）；`?tenant_id=` 由 `api/users_tenant.go` 的 `accountTenant` 一处解析，每条 `/users…` 路由经它取租户句柄，`store.TenantByID` 读租户；码 `PLATFORM_ADMIN_ROLE_FIXED`、`TENANT_NOT_FOUND`、`USERNAME_INVALID`、`OWN_PASSWORD_RESET`、`LOCAL_ADMIN_PASSWORD_RESET`。账号 DTO 的 `actions` 加 `can_grant_admin` 与 `can_revoke_admin`，由 `store.AccountViews` 算出。账号列表带 `page` 或 `page_size` 时经 `TenantStore.UserPage` 只读那一页与租户的账号数。
- 「后果」里的放行清单已实施（2026-12-10）：`auth/action_tenants.go` 的 `tenantActions`，`Claims.Ceiling` 对非默认租户的调用方拒绝清单外的动作（`ACTION_NOT_ALLOWED`，先于级别），放行路径零分配；`api/tenant_allowlist_routes_test.go` 对路由清单里的每一条核心路由，以租户 2 的管理员与成员各问一次，清单外的动作都回答 `ACTION_NOT_ALLOWED`。清单上的每个动作在 `auth/action_tenants_test.go` 的 `tenantActionProofs` 里点名证明它只在调用方租户里读写的测试，测试检查这些测试存在；还不在清单上的租户与目录范围动作列在 `pendingTenantActions`，两者合起来恰好是全部租户与目录范围动作。现在在清单上的：部署、实例、评测、批量任务的读、经 key 提交与控制台建任务（`batches.read`、`batches.submit`、`batches.create`；指定请求优先级类还需要 `priority_classes.assign`）、账号（`users.read`、`users.manage`）、平台令牌、`limits.read`，以及目录的读：模板（`templates.read`，按节点限定兼容性的 `node_uuid` 还需要 `nodes.read`）与模型（`models.read`，没有逐节点与存储的就位明细 `nodes`、`storages`）与镜像（`images.read`，`reference_count` 只数本租户的部署与实例，没有逐节点行）。不点名节点的机群汇总照常给出：镜像的 `present_nodes`、`total_nodes`、`local_runtime_size_bytes`、`local_size_known_nodes`，模型的就位摘要（`GET /api/v1/models/presence` 与分页列表的 `presence`），模板按在线节点的卡算出的 `detected_compatible`、`hardware` 与 `my-chips`；部署表单靠它们挑选模型、模板与目标芯片。
- 租户看得到什么（2026-12-11，沿用所有者对选节点的决定）：默认租户之外的调用方看得到节点名、uuid、卡与分区的事实和状态，以及选节点同样给出的机群规模（候选节点数、规格数、各节点的卡），看不到地址、主机路径、存储 id、网络、agent 的探测原文或其他租户的资源。
- 部署的网络预检、评估与建部署的拒绝已按这条规则处理（2026-12-11）：`api/preflight.go` 对默认租户之外的调用方在读请求与节点之前回 `403 PREFLIGHT_NODES_NOT_VISIBLE`，不调用任何节点（`api/preflight_tenant_test.go`）；`deployment/evaluate_tenant_view.go` 的 `tenantEvaluateView` 在 `Service.Evaluate` 里给这样的调用方保留节点名、uuid（各 rank 与 PD 单元的 uuid 也保留，看得出自动放置选了哪些节点）、节点与卡的判断和预检的码，去掉地址、主机路径、存储、网络名、docker 参数、`explain`、agent 的证据与探测原文、规划失败的原文与睡眠建议（`api/evaluate_tenant_fleet_test.go`、`api/evaluate_tenant_reasons_test.go`、`deployment/evaluate_tenant_view_test.go`）；`Service.Create` 的拒绝去掉同一组参数与诊断（`deployment/tenant_refusal.go`，`api/create_tenant_refusal_test.go`）。另外，控制器启动多机 rank 时与评估预览多 rank 的 PD 单元时，rank 在组网络上没有地址的拒绝有了码 `COMPUTE_NETWORK_NO_ADDRESS`（`planning/dist_topology.go`，对所有调用方）。选节点路由（`nodes.pick`）落地时预检同样接受它。
- 「后果」里自增序列的提升已实施（2026-12-10）：`app/data_file_ids.go` 的 `readyDataFiles` 在 `openRequestSinks` 里先做决策 8.2 的检查，再读 `uxstore` 与 `statsdb` 的 `NamedIDs`（`internal/sqliteutil/named_ids.go`），调 `store.RaiseIDSequences`（`store/id_sequences.go`）。测试 `app/data_file_ids_test.go` 的 `TestReadyDataFilesKeepsARestoredDatabaseFromGivingTheFilesIDsOut`（恢复到建第二个租户之后的快照，含一个成员的文件点名别人没有的 id），查询计划测试在两个库的 `named_ids_test.go`。
- 决策 11 的路由已实施（2026-12-10）：`api/tenants.go`（`GET`、`POST /api/v1/tenants`，`GET`、`PATCH /api/v1/tenants/{id}`，动作 `tenants.manage`），store 的 `CreateTenant`（`store/tenant_create.go`，同一写事务里数租户行并建第一个管理员）、`TenantPage`、`CountTenants`、`RenameTenant`（`store/tenant_manage.go`）；`tenant_capacity@1` 经 `ExtensionDeps.TenantCapacity` 读推送状态的快照。码 `TENANT_SLUG_INVALID`、`TENANT_SLUG_TAKEN`、`TENANT_NAME_INVALID`。契约测试 `internal/testenv/extmodule/contract_tenant_capacity_test.go` 的 `TestATenantCapacityRefusesNewTenantsAndKeepsTheRest`。租户页（决策 11.7）已实施（2026-12-10）：`ui/src/pages/TenantsPage.tsx` 与 `ui/src/pages/tenants/TenantDialogs.tsx`，导航项与页面都按控制台清单的 `actions` 里是否有 `tenants.manage` 显示（`useConsoleActions`、`navGroupsFor`；导航项自 2026-12-13 起另要 `tenants_available`，见下），建租户按钮、拒绝通知与改名都按列表与租户的 `actions` 和 `create_refusal`；测试 `ui/tests/tenantsPage.test.tsx`。
- 决策 3 与 3.1 已实施（2026-12-10）：`api/sign_in_tenant.go`（按 slug 找租户、限流用的账号名、`sign-in-options` 的 `tenant` 参数），`api/auth.go` 的登录在 `TenantStore.AuthenticateUser` 里只查这个租户，`/auth/me` 的 `tenant` 在 `api/users_display_name.go`；测试 `api/sign_in_tenant_test.go`。控制台的 `/t/<slug>/login` 在 `ui/src/pages/LoginPage.tsx`，账号菜单显示租户，退出登录后回到 `sign_in_path`。
- 决策 11.4、11.7 的修订与 11.8、11.9 已实施（2026-12-13）：`pushstate/kind_tenant_capacity.go` 没有生效的表时给出预建的 `tenantCapacityNotSet`，`pushstate/eval.go` 的 `TenantCapacity` 在 `readBack`（`tick.go` 的 `resume` 置位，任期结束清零）之前给出预建的 `tenantCapacityNotRead`，读取零分配（`hotpath_test.go`）；`pushstate/combine.go` 的 `sortedParts` 对只由模块推送的种类只数编译进来的模块的表；`store.CreateTenant` 在事务之前与事务里都以 `ErrTenantCapacityNotRead` 拒绝，没有容量函数时以 `ErrTenantLimitMissing` 拒绝，`api/tenants.go` 回 503 与 `Retry-After`，`ExtensionDeps.TenantCapacity` 为空时同样按缺省拒绝；`api/console_manifest.go` 的 `tenants_available`（`tenantsOffered`：有 `tenants.manage`，并且现在能建或已有非默认租户，后者是一次按主键的读，读失败时不给这个字段并记日志）；控制台的 `navGroupsFor` 按 `NavItem.offer` 读它。码 `TENANT_CAPACITY_NOT_SET`、`TENANT_CAPACITY_NOT_READ`。测试：`pushstate/kind_tenant_capacity_test.go`（没有表、撤回、不再安装、同名插件包、覆盖与清除、任期读回）、`kind_count_limits_test.go` 与 `kind_action_restrictions_test.go`（同名插件包）、`store/tenant_create_test.go`、`store/tenant_import_test.go`、`api/tenants_test.go`（409、503、清单的九种情形），契约测试 `internal/testenv/extmodule/contract_tenant_capacity_default_test.go` 的 `TestWithoutATenantCapacityOnlyTheDefaultTenantIsAllowed`（没有模块、模块未推送、推 1、推 `null`、带模块与不带模块重启），控制台 `ui/tests/consoleExtensionsShell.test.tsx`。
- 决策 4 到 6 尚未实施。
