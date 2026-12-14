# ADR 0101: 核心路由各自声明动作；核心给出角色上限，扩展只能按租户与账号收紧

日期：2026-12-02 · 状态：已接受，第 1、2、4 步已实施，第 3、5 步部分实施，其余尚未实施（依赖 [ADR 0094](0094-tenant-as-ownership-scope.md) 第 2、3 步与 [ADR 0084](0084-extension-levels-and-table-kind-registry.md) 实施步骤 1、2；修订 [ADR 0081](0081-role-gated-plugin-routes.md) 决策 6（拒绝码 `PLUGIN_ACTION_FORBIDDEN` 改为 `ACTION_NOT_ALLOWED`）、决策 9 与它的实施顺序第 1 步；把以 `role` 为 `admin` 为条件的契约改为平台管理员：ADR 0081 决策 1、5，[ADR 0085](0085-external-identity-connectors.md) 决策 4（`IDENTITY_PROTECTED_USER`），ADR 0071 决策 11（插件管理路由）；表的类别规则沿用 [ADR 0071](0071-installable-extensions.md) 决策 8 到 11；资源归属的分类见 [ADR 0099](0099-resource-ownership-classified.md)；第 5 步里扩展路由「缺省为平台」由 [ADR 0136](0136-tenant-accounts-sign-in-and-compatibility.md) 决策 7 提前到 ADR 0094 第 3 步，`Scope` 随第 5 步）；2026-12-11 修订：决策 5 加缺省成员回退行，只作用于同一推送方没有给账号行的成员；2026-12-12 修订：更正上一修订，租户管理员仍受租户硬限制行与自己的账号行约束，角色按请求时判断，决策 6 与实施状态第 7 步随之补充，尚未实施

## 背景

核心管理接口今天只认两个角色：`users.role` 的 `admin` 与 `user`。谁能调哪条路由，分散在几种写法里：

- 路由上挂 `managementAdmin`（`internal/server/api/api.go` 里 161 处，另有 `plugins.go` 与 `plugin_overrides.go` 的路由组、账号路由组、`dynamic_extension.go` 里插件路由 `admin` 与 `admin_session` 的链，`cluster_enrollment_auth.go` 还为控制面集群的独立监听另写了一份；`terminal.go` 的终端处理器在路由检查之外再认证一次），不满足时回 403 `ADMINISTRATOR_REQUIRED`；
- 处理器里调 `requireManagementAdmin`，只在请求体的某个取值下要求管理员：本地导入镜像（`images_archive_url.go`）、建 key 时绑定优先级（`apikeys.go`）；`putSetting`（`provider.go`）里改终端策略与部署策略（`settings_deployment.go`）的两处则重复了路由本身的 `managementAdmin`；
- 直接比较 `Role == "admin"`（`internal/server` 生产代码里 20 处，`internal/server/api` 占 14 处）：管理员看到所有人的 key（`apikeys.go` 的 `apiKeyDTOs` 与 `requireAPIKeyOwner`）与批处理（`batches.go` 的 `BatchCaller.All`），看到带接入令牌的命令（`kube.go`、`slurm.go`、`nodes_core.go`），以及基准测试选优先级（`benchmark_priority.go`）等；`internal/server/api` 之外还有试用场的网关入口（`proxy/playground.go`：只有管理员的请求保留优先级类请求头，也只有管理员的请求算作评测来源）、插件主体的 `platform_admin`（`pluginbridge/forward.go`）与 store 里账号行的角色方法；
- `canRequestAdminWrite`（`auth.go`）把「能否写」投到 DTO 的动作字段上，例如推理模板的 `CanDelete`。

没有挂 `managementAdmin` 的路由对任何登录用户开放：今天有八十多条管理写操作是这样，包括节点的 11 条写（改运行时、标签、调度开关、驱逐、删除）、云账号的 11 条写、部署的全部写、模型的注册与分发、AI 配置的增删改。所有权检查只在三处：API key（`requireAPIKeyOwner`）、批处理（`BatchCaller`）、平台令牌（只看自己的）。`GET /analytics/key-usage`（`analytics.go` 的 `getKeyUsage`，`analytics/usage.go` 的 `KeyUsage`）把每一把 key 的用量返回给任何登录用户。

扩展路由那边已经有动作名：编译模块的 `api.RouteSpec.Action`（`internal/server/api/extension.go`，今天只用于路由清单）与插件清单 `RouteDecl.Action`（`pkg/extapi/manifest.go`，`<包 id>.<动词>`）；`RouteInventory`（`route_inventory.go`）为扩展路由打印 `[access=]` 与 `[action=]`。插件路由的授权点 `authorizeDynamic`（`dynamic_extension_proxy.go`）总是通过。ADR 0081 为插件路由定了 `access: role` 与两张授权表，把核心路由留给保留的表种类 `roles.core_actions`（`pkg/extapi/permission.go` 的 `reservedTableKinds`，没有 schema）。

ADR 0094 第 3 步之后会有非默认租户与租户管理员。到那时，「登录了就能调」意味着一个租户的成员能改平台的节点与云账号。要给租户划出能做的事，又不能让任何现有安装的行为变化，需要三样东西：每条核心路由说清它做什么（动作），核心说清每种角色最多能做什么（上限），以及扩展按自己的组织结构再收紧的地方。核心只认两级归属：租户与账号（ADR 0094）；部门、项目这类更深的组织由扩展展开成按租户、按账号的行。

## 决策

1. **动作是代码里的一份封闭词汇，形式为 `<资源>.<动词>`。** 词汇在核心代码里，只增不改，因为持久化的行与路由清单黄金文件都点名它：动作名不删除、不改名；它在插件包第一次需要推表时随表的线上 schema 进 `pkg/extapi`（扩展等级第 7 条）；一个动作以后要拆开时，旧名继续覆盖拆出来的动作，已经点名旧名的行照旧生效。每个动作在代码里带两项类别，不由路由各自判断：
   - **范围**：`租户`（动作作用于租户数据，ADR 0094 决策 1）、`目录`（读所有租户共用的平台目录，ADR 0099）、`平台`（作用于平台数据或整台安装）。
   - **级别**：`成员`或`管理员`，等于今天这条路由要不要管理员。同一个动作的所有路由级别相同；今天同一资源同一类操作里有的要管理员、有的不要时，动作按此拆开，这是拆分的唯一理由。

   词汇如下（82 个；「目录」只用于三个读动作；`audit.read` 与 `audit.verify` 随 [ADR 0104](0104-audit-events.md)、`tenants.manage` 随 [ADR 0100](0100-account-and-tenant-states.md)、`limits.read` 随 [ADR 0102](0102-count-limits-and-resource-scope.md)、`held_actions.*` 随 [ADR 0105](0105-held-actions.md) 的路由一起加入）：

   | 资源 | 成员级 | 管理员级 | 范围 |
   |---|---|---|---|
   | `deployments` | `read` `create` `update` `operate` `delete` | | 租户 |
   | `instances` | `read` `operate` | | 租户 |
   | `benchmarks` | `read` `run` `delete` | | 租户 |
   | `batches` | `read` `submit` | `read_all` `create` `cancel` | 租户 |
   | `apikeys` | `read` `manage` | `manage_all` | 租户 |
   | `usage` | `read` `read_keys` | | 租户 |
   | `monitor` | `read` | | 租户 |
   | `logs` | `read` | | 租户 |
   | `playground` | `use` | | 租户 |
   | `ai` | `ask` | | 租户 |
   | `mcp` | `call` | | 租户 |
   | `users` | | `read` `manage` | 租户 |
   | `platform_tokens` | `manage` | | 租户 |
   | `audit` | | `read` | 租户 |
   | `audit` | | `verify` | 平台 |
   | `held_actions` | `read` `cancel` `collect`（只作用于自己发起的） | `decide` | 租户 |
   | `limits` | `read` | | 租户 |
   | `tenants` | | `manage` | 平台 |
   | `models` | `read`（目录）`create` `update` `distribute` | `delete` | 平台 |
   | `images` | `read`（目录）`distribute` | `manage` | 平台 |
   | `templates` | `read`（目录） | `manage` | 平台 |
   | `nodes` | `read` `update` `operate` `delete` | `enroll` `access` `terminal` | 平台 |
   | `fleet` | `read` | | 平台 |
   | `clusters` `agent_upgrades` `pull` | `read` | `manage` | 平台 |
   | `storages` | `read` | `manage` `files` | 平台 |
   | `networks` | `read` | `manage` `test` | 平台 |
   | `pull_credentials` | | `manage` | 平台 |
   | `priority_classes` | `read` | `manage` `assign` | 平台 |
   | `providers` | `read` `manage` `instances` | | 平台 |
   | `settings` | `read` | `manage` | 平台 |
   | `ai` | `configure` | | 平台 |
   | `mcp` | | `configure` | 平台 |
   | `server` | | `upgrade` `configure` | 平台 |
   | `diagnostics` | | `manage` | 平台 |
   | `plugins` | | `read` `manage` | 平台 |

   几处拆分与归并的依据：
   - 模型与镜像、模板一样是所有租户共用的平台目录（ADR 0099），所以 `models.read` 是目录范围，其余模型动作是平台范围；默认租户的成员照旧能注册与分发模型（`POST /models` 等今天不要管理员）。`models.delete` 含删除模型、删除某个存储里的副本与从节点清掉副本，这三条今天都要管理员；注册与分发不要。建部署时可能把模板的权重模型登记进平台目录，按 ADR 0099 这算 `deployments.create` 的一部分，不另要 `models.create`。
   - `nodes.access` 是 SSH 凭据与平台密钥、节点连 server 的地址、重新生成节点令牌、恢复探测与连接诊断（都要管理员）；`nodes.update`、`nodes.operate`、`nodes.delete` 今天不要管理员。管理网络承担哪些角色（`management-roles`）归 `networks.manage`，重启节点的容器运行时（`pull_settings.go` 的 `restartNodeRuntime`，为了让拉取代理生效）归 `pull.manage`。
   - `fleet.read` 单列：跨整个机群的读（仪表盘计数、调度看板与历史、监控总览、`/metrics/query`、`/gpus`、`/dgpus`、`/analytics/gpus`、`/peer-transfers`）。它们的答案按节点与卡汇总，不能按租户过滤，所以是平台范围；能从部署推出的读（`monitor.read`、`usage.read`）是租户范围。
   - `usage.read_keys` 单列：`/analytics/key-usage` 是分析接口里唯一列出别的账号的对象的（决策 10）。
   - 给 key 绑优先级（`PUT /apikeys/{prefix}/priority`、建 key 时的 `priority`）与给基准测试选优先级（`benchmark_priority.go`）是同一个动作 `priority_classes.assign`，而不是 key 与基准测试各一个：两者都要管理员，作用的都是平台数据优先级类。
   - `users.read` 是账号列表与外部身份的读（`GET /users`、`GET /users/{id}/identities`）；`users.manage` 是其余的账号路由：停用与启用、链接与解除外部身份，以及 ADR 0100 加上的锁定与解锁和 `POST /api/v1/users/{id}/revoke-api-keys`（在一个事务里吊销一个账号的全部 key）。后者归 `users.manage`，不另设动作，因为它是管理员管理账号的一部分，与停用同级同范围。
   - `audit.read` 是 `GET /api/v1/audit-events` 与导出 `GET /api/v1/audit-events/export`：租户管理员读与导出本租户的事件，平台管理员读与导出全部租户的事件（可带 `tenant_id` 收窄）。`audit.verify` 是 `POST /api/v1/audit-events/verify`，平台范围：审计事件的哈希链跨租户，校验要读每个租户的行，所以租户管理员没有它（ADR 0104 决策 10）。
   - `batches.read_all` 与 `apikeys.manage_all` 不对应路由：今天「管理员看所有人的」写在处理器里（`BatchCaller.All`、`requireAPIKeyOwner`），由处理器向同一个函数问（决策 4）。

2. **核心路由在一张路由表里声明动作，路由清单打印它。** 表放在 `internal/server/api`，键是 `"METHOD pattern"`，与 `classifyPlatformRoute`（`platform_limit.go`）的分类表同一种写法；扩展路由沿用已有的声明位置（`RouteSpec.Action`、清单的 `RouteDecl.Action`）。路由在构建路由器时按键查表，动作绑在这条路由的处理链上，请求时不再查表、不拼字符串。`fullRouteInventory`（`router_inventory_test.go`）与 `RouteInventory` 给核心路由也打印 `[action=]`。按条件注册的路由也要数到：`/api/v1/playground/v1/*` 只在 `d.PlaygroundV1 != nil` 时注册（`api.go`），今天的路由清单里没有它；它的动作是 `playground.use`，路由清单测试构建路由器时给出 `PlaygroundV1`，让每一条按条件注册的路由都进清单。不带动作的路由是一份显式的封闭清单：不经管理认证的路由（登录与登录选项、`readyz`、`GET /branding`、按接入令牌访问的 kube 与 slurm 路由、agent 连接、安装脚本、`/v1/*` 数据面的推理接口与控制台文件）、账号自己的路由（`auth/me`、`auth/activity`、`auth/password`、`notices` 的读与标记已读、`console/manifest`、`healthz`、`events`）与静态字典（`engines`、`accelerator-vendors`）。另有四个只用于审计的动作码 `auth.sign_in`、`auth.sign_out`、`auth.password` 与 `audit.trim`：前三个给登录、退出与改密码的审计事件命名，`audit.trim` 给保留期修剪留下的锚点行命名（[ADR 0104](0104-audit-events.md) 决策 6）；它们不授予也不拒绝任何东西，不算在上面的 82 个里，上限函数不看它们，`actions.restrictions` 的行点名它们时按未知动作拒绝。`/v1` 数据面上批处理接口的路由（`batch/v1.go` 的 `V1Routes`）也带动作：四条写（`POST /v1/batches`、`POST /v1/batches/{id}/cancel`、`POST /v1/files`、`DELETE /v1/files/{id}`，文件只作批处理的输入）是 `batches.submit`，其余的读是 `batches.read`。控制台的 `POST /api/v1/batches` 仍是管理员级的 `batches.create`：今天两者的规则就不同，持 key 的人都能经 `/v1` 提交，所以分成两个动作，`batches.submit` 是成员级。这些路由按 key 所属的账号与租户（`APIKeyIdentity` 的 `UserID` 与 ADR 0099 加上的租户）执行角色上限与收紧：`batches.submit` 与 `batches.read` 是租户范围的成员级动作，所以默认租户里没有任何调用方的答案变化；推理 API key 的认证与批处理的所有者检查（ADR 0073）照旧。`actions.restrictions` 的行对它们生效，所以一个行里没有 `batches.submit` 的账号不能用自己的 API key 绕过；平台管理员的 key 照样不受约束。没有行时行为不变，检查是同一个快照的一次查找。`/v1` 的推理接口仍不带动作，按账号的控制是 [ADR 0102](0102-count-limits-and-resource-scope.md) 在网关上的上限。测试保证三件事：每条路由要么在表里要么在清单里；表里没有已不存在的键；每个动作的级别与今天那条路由有没有 `managementAdmin` 一致。新增一条核心路由而没有动作，测试失败。已下线、只回「已移除」的路由（`nodeNetworkRemoved`、`registryCredentialsRemoved`）保留原来的动作与级别，因为今天成员调其中要管理员的几条得到的是 403，而不是「已移除」。

3. **角色上限是核心的定义，是（角色、是否默认租户、动作类别）的纯函数。**

   | 调用方 | 上限 |
   |---|---|
   | 平台管理员：默认租户里 `role` 为 `admin` | 全部动作，经跨租户视图作用于每个租户 |
   | 默认租户的成员：`role` 为 `user` | 级别为成员的全部动作，含平台范围的，即今天的权利 |
   | 租户管理员：非默认租户里 `role` 为 `admin` | 范围为租户的全部动作与范围为目录的动作，只作用于本租户 |
   | 非默认租户的成员 | 范围为租户或目录、级别为成员的动作 |

   默认租户的成员保留今天的全部权利，包括节点与云账号的写：收紧它会改变现有安装的行为，要收紧的站点由扩展推一行限制（决策 5，`tenant_id` 为 1、`user_id` 为 0）。非默认租户从 ADR 0094 第 3 步起才存在，所以第 3 步之前，函数的非默认分支对任何安装都走不到。

   以 `role` 为 `admin` 为条件的现有契约，从此指平台管理员：ADR 0081 决策 1（平台管理员总是通过）与决策 5（`platform_admin` 只看核心角色），ADR 0085 决策 4（连接器不能停用、恢复管理员，`IDENTITY_PROTECTED_USER`），ADR 0071 决策 11（插件管理路由要 `platform_admin`）。插件主体的 `platform_admin`（`pkg/extapi/principal.go`，今天由 `pluginbridge/forward.go` 按 `Role == "admin"` 填）改由上限函数得出，租户管理员得到 false；主体在清单 schema 2 里加上 `tenant_id`（实施状态第 5 步）。第 3 步之前两者的答案相同。

4. **今天的角色判断都改成这一个函数，默认租户的答案逐字节不变。** `managementAdmin`、`requireManagementAdmin`、处理器里的 `Role` 比较与 `canRequestAdminWrite` 都改为问同一个函数「这个调用方能不能做动作 X」。`internal/server/api` 之外的也在内：`proxy/playground.go` 的两处改为问 `priority_classes.assign`（保留优先级类请求头、把请求算作评测来源），否则非默认租户的管理员也是 `admin`，会拿到只属于平台的动作；`pluginbridge/forward.go` 的 `platform_admin` 见决策 3。
   - 路由级的检查站在今天 `managementAdmin` 所在的位置，在 `managementAuth`、`sessionOnly` 与 `readTokensRead` 之后，所以每条路由 401 与各种 403 的先后不变。它读 `managementAuth` 已经解析好的身份，不再像 `requireManagementAdmin` 那样再认证一次；长连接（`events.go`、`terminal.go`、`plugins_logs.go` 经 `managementStreamAllowed`）仍按现在的节奏重新认证，然后用新的身份再问这个函数。
   - 处理器里只在部分请求体或部分视图上需要的第二个动作，在处理器里问同一个函数并点名动作：本地导入镜像要 `images.manage`，绑优先级要 `priority_classes.assign`，带接入令牌的节点与集群视图要 `nodes.access` 与 `clusters.manage`，看所有人的 key 与批处理要 `apikeys.manage_all` 与 `batches.read_all`，限制横幅里的链接要 `plugins.manage`，控制面集群的邀请（`cluster_enrollment.go` 的独立监听）要 `server.configure`。`putSetting` 里重复路由检查的两处删去，路由的 `settings.manage` 已经覆盖。
   - 拒绝的码：调用方缺的只是级别（动作是管理员级，调用方不是管理员）时，仍回今天的 403 `ADMINISTRATOR_REQUIRED`；因范围或收紧被拒时回 403 `ACTION_NOT_ALLOWED`，参数 `action`（扩展的动作另带 `extension`）。默认租户在没有收紧行时只会出现前一种，所以答案与今天相同。
   - 一个契约测试遍历路由清单，对每条路由分别以默认租户的管理员与成员调用，核对状态与码与今天完全相同；处理器里的第二个动作各有一个测试。

5. **扩展收紧用一种新的限制类表 `actions.restrictions`。**
   - 行是 `{tenant_id, user_id, default_member, extension, allow}`（`default_member` 缺省为 `false`）：
     - `user_id` 为 0、`default_member` 为 `false` 表示租户硬限制行，作用于这个租户里受这张表约束的每个账号，租户管理员与成员都在内；
     - `user_id` 为 0、`default_member` 为 `true` 表示**缺省成员回退行**（2026-12-11 补充），只作用于这个租户的成员（`role` 为 `user`），从不作用于租户管理员，且只在同一个推送方没有为该账号在同一个命名空间推 `user_id > 0` 的账号行时生效；
     - `user_id > 0`、`default_member` 为 `false` 表示该具体账号的限制行，租户管理员与成员都受它约束；`user_id > 0` 同时 `default_member` 为 `true` 是非法组合，表体校验以 `PLUGIN_STATE_REJECTED`（规则 `relation`）整表拒绝；
     - `extension` 为空表示 `allow` 列的是核心动作，否则是这个扩展声明过的动作；`allow` 是允许的动作集合。行引用核心 id，不引用名字（ADR 0071 决策 8）。
   - 一个账号对某个命名空间（核心，或一个扩展）的有效动作集合，是角色上限与每个推送方的贡献之交。跨推送方取交集，即 ADR 0084 决策 5 的「全体放行」合并：多个扩展的答案只会收紧（ADR 0084 决策 4），装一个扩展放不松另一个扩展推的行。缺少的行不收紧（全集）。单个推送方在这个命名空间的贡献：
     - 对租户管理员，是该推送方的租户硬限制行 ∩ 该推送方对这个账号的账号行（有时）。缺省成员回退行从不作用于租户管理员，所以租户管理员的有效集合与 2026-12-02 定下的一样：上限 ∩ 租户硬限制行 ∩ 账号行。
     - 对成员，是该推送方的租户硬限制行 ∩（该推送方对这个账号的账号行；没有账号行时是该推送方的缺省成员回退行）。有没有账号行按推送方推的行判断，在管理员覆盖之前：账号行被覆盖释放时，这一项是全集，回退行不补上来，因为覆盖只能放松（ADR 0071 决策 10）。
     没有行就是上限，所以没有任何扩展时行为与今天相同。只有允许集合、没有拒绝行：核心以后新增的动作，对已经受限的命名空间默认不放行，受限的账号不会因为升级而多出能力。
   - 角色是请求时的事实。表与快照都不记角色（推送状态不读账号的角色，见实施状态第 4 步）；检查按认证时从账号行读出的角色（`auth.Claims.Role`）判断调用方是租户管理员还是成员，再取对应的集合。账号被授予或撤销管理员（[ADR 0136](0136-tenant-accounts-sign-in-and-compatibility.md) 决策 1）之后，不需要重新推送，也不需要重编快照：写下变更的进程从下一个请求起按新角色算，控制面集群的其他成员在凭证缓存的界限内跟上（[ADR 0085](0085-external-identity-connectors.md) 决策 7）。
   - 平台管理员不受这张表约束，与 ADR 0081 决策 1 和取舍一节的理由相同：他能卸载推表的包、覆盖限制，拦住他什么也挡不住，却会让没有其他管理员的站点无人能管理。本地管理员因此也在约束之外（ADR 0071 决策 11）。租户管理员受租户硬限制行与自己的账号行约束，不受缺省成员回退行约束；成员受全部三类行约束，包括默认租户的成员。
   - 不是特权表，与 `node_holds`、`count_limits`（ADR 0102）、`held_actions.rules`（ADR 0105）一样：推送要管理员批准 `push:actions.restrictions`，风险等级 high，不需要证书授予。理由：它只能收紧，推得再多也放不松任何东西，最坏的结果是挡住账号，而管理员能看见、覆盖或卸载。编译模块经 ADR 0084 决策 6 的进程内入口推它；插件包推它要等线上 schema 冻结（扩展等级第 7 条）。推送时，未知的动作名或点名一个没有声明该动作的扩展，整表以 `PLUGIN_WIRE_INVALID` 拒绝，`user_id > 0` 与 `default_member = true` 同时出现按上面以 `PLUGIN_STATE_REJECTED` 拒绝，都不悄悄丢弃；账号不属于行上租户的行什么也匹配不到（与 ADR 0102 的规则相同），不拒绝整表。行数上限写在种类描述里。
   - 按限制类处理（ADR 0071 决策 8、9）：推表的扩展掉线、停用或包文件损坏时，行照常生效，永不过期；只有卸载才释放，卸载预览按 ADR 0081 决策 8 的方式说出受影响的账号数。管理员可以按 ADR 0071 决策 10 覆盖一行（只能放松），离线时用 `gpuworks plugin pstate clear <id> actions.restrictions`。
   - 持久化每行一条带类型的记录（所有者、租户、账号、命名空间；缺省成员回退行在另一张表里，所有者、租户、命名空间，另记写它的那次推送的摘要），允许集合是整体读写的一个具名 Go 类型 `ActionSet`（排好序的动作名）。

   不用 ADR 0081 保留的 `roles.core_actions`：那个名字是授权类，按角色键取并集，把推送的角色授予核心动作；这张表是限制类，按（租户、账号、命名空间）取交集，同时管核心动作与扩展动作。用同一个名字，名字说的与表做的就不一致。

6. **执行点读一个快照：一次原子读加 map 查找，放行路径零分配。** 快照由推送状态在每次替换时按决策 5 编好，值是每个命名空间的允许集合，核心动作是按序号的位集。成员与租户管理员各一组 map：
   - 成员一组：账号 map 只为至少一个推送方给了账号行（按推送的行，在覆盖之前）的账号编，值是所有推送方的租户硬限制行 ∩ 各推送方的该账号行 ∩ 在这个命名空间没有给该账号行（按推送的行）的推送方的缺省成员回退行；租户 map 是所有推送方的租户硬限制行 ∩ 所有推送方的缺省成员回退行，给没有任何账号行的成员。
   - 租户管理员一组：账号 map 是成员那张的变体，不带任何缺省成员回退行，值是所有推送方的租户硬限制行 ∩ 各推送方的该账号行；租户 map 只是所有推送方的租户硬限制行。租户管理员不能借用成员的账号 map，因为那张已经并进了别的推送方的回退行。
   - 账号 map 的条目对这个租户在该组租户 map 里受限的每个命名空间都带一个集合（按上面的值），所以有账号条目时只查它，不会因为账号行只在别的命名空间而跳过租户行或回退行。
   - 没有缺省成员回退行时两组相同；今天的实现还没有回退行，只编一组，而且是今天的形状：先查租户 map、再查账号 map（实施状态第 7 步）。

   检查是上限函数（只比较角色、租户与动作类别），再按请求时的角色选一组，先查账号 map、没有条目时查租户 map，至多两次 map 查找；拒绝用的 `ACTION_NOT_ALLOWED` 每个动作一个，在构建路由与编译快照时建好。热路径不调 Store、不做 I/O、不拿锁，`testing.AllocsPerRun` 证明放行路径零分配。
   - 平台令牌按它所属的账号取有效集合；读令牌只能读、`sessionOnly` 拒绝令牌，这两条照旧各自检查。
   - AI 助手与 MCP 的读经同一个路由器、以提问的用户身份进行（`ai_reader.go` 的 `aiReader`、`mcp.go` 的 `apiReaderFor`），所以自动受同样的检查；`AIReadable` 与 `assistantGuard` 的规则照旧。

7. **扩展路由用同一个检查，位置在功能门控之后。** 编译模块的链（`extensionChain`）与插件路由的 `authorizeDynamic` 都问同一个函数，动作是路由声明的 `Action`。它排在功能门控之后、转发之前：隐藏的功能仍先回 404，禁止动作的 403 不暴露一个隐藏功能的存在（ADR 0081 决策 6）。原来 `serve` 先调 `authorizeDynamic` 再查功能，第 5 步把顺序改了过来，`authorizeDynamic` 随之去掉。
   - 扩展动作的级别来自路由的访问级别：`admin` 与 `admin_session` 为管理员级，`member` 为成员级；`access: role` 的路由按 ADR 0081 只对平台管理员与被授予的角色开放，那就是它的上限，本表只在其上再收紧。还没有包授予角色时（ADR 0081 实施顺序第 1 步的空快照），它只对平台管理员开放，其余调用方在功能门控之后回 `ACTION_NOT_ALLOWED`。
   - 扩展动作的范围由路由声明：编译模块的 `RouteSpec` 加 `Scope`，插件清单的路由加 `scope`（`tenant` 或 `platform`），缺省为平台，所以一个扩展不声明时，它的路由不对非默认租户开放。清单字段与 ADR 0081 的 `access: role` 进同一个清单 schema 2。
   - 编译模块的路由从此必须带 `Action`，且以自己的扩展名开头。今天 `RouteSpec.Action` 是可选的（`api/extension.go`），所以这是对编译模块契约的一次收紧，见扩展等级第 7 条的过渡：过渡期之后，不满足的路由在 `Router` 构建时失败。
   - 拒绝一律回 403 `ACTION_NOT_ALLOWED`（参数 `action`、`extension`；只缺级别的拒绝仍回 `ADMINISTRATOR_REQUIRED`，见取舍一节），包括 `access: role` 的路由没有被授予的情况：这修订 ADR 0081 决策 6，以 `ACTION_NOT_ALLOWED` 取代那里的 `PLUGIN_ACTION_FORBIDDEN`。两者都还没有实施，所以没有已发布的客户端要跟着改；客户端对「你不能做动作 X」只需认一个码。
   - 这也修订 ADR 0081 决策 6 的最后一句：其余访问级别的路由也读这张表的快照；没有行时，答案与今天逐字节相同。也修订决策 9：`roles.core_actions` 继续保留、不给 schema，核心动作不按推送的角色授予；扩展要表达「审计员只能读」这类角色，按决策 5 把角色展开成按账号的行。

8. **租户之内，对象记下的账号不限制可见性与动作。** 租户之间的边界是 ADR 0094 的租户句柄，动作检查不替代它，也不重复它。在一个租户之内，每个账号看得到租户的全部行。部署会按 ADR 0099 存下建它的账号（`owner_account_id`），但那只是归属，用于计数上限（ADR 0102）与计量（ADR 0103），不限制谁能看到它、谁能对它做什么；核心保留的按账号的所有权只有四种：API key、批处理、平台令牌，以及待批操作的发起人（ADR 0105），没有别的；`apikeys.manage_all`、`batches.read_all` 与 `held_actions.decide` 决定谁能越过它们。核心对一个账号能做的唯一收紧是动作集合。按对象的共享与访问权限是多对多关系（ADR 0094 决策 1），需要另一份 ADR。

9. **非默认租户只读平台数据里它用得到的部分。** 范围为目录的读（`models.read`、`images.read`、`templates.read`）对每个租户开放，内容是共用的目录；登记、修改、分发与删除目录里的东西是平台动作；部署引用的平台数据（它跑在哪些节点上、挂了哪些存储与网络、key 绑的优先级类）随租户范围的 DTO 一起给出，由服务端算好，不经平台范围的读路由。节点列表、存储、网络、拉取设置、云账号、设置、插件、控制面集群与 server 升级都是平台管理员的动作。一个租户范围的页面需要某个平台设置的值（例如试用场需要预览策略）时，服务端把这个值放进该页面自己的 DTO。

10. **`GET /analytics/key-usage` 在非默认租户里只回本租户的 key。** 默认租户保持今天的行为（每个登录用户看到每把 key 的用量），因为改它会改变现有安装；要收起它的站点用一行限制去掉 `usage.read_keys`。按租户的过滤依赖 ADR 0094 第 2 步给用量定的归属。

11. **控制台不做判断。** DTO 里表示「可以做」的字段（如推理模板的 `CanDelete`）由同一个函数算，包括收紧；控制台清单（`console_manifest.go`）带上调用方的有效动作集合，控制台据此隐藏入口，不另写规则。

## 扩展等级

- 现在：L0。谁能调哪条核心路由散在 161 处 `managementAdmin`、20 处 `Role` 比较与几处处理器内检查里；扩展路由的授权点总是通过。
- 目标：动作词汇与角色上限为 L1（一张路由表、一个函数，接缝外不出现角色字面量）；按租户与账号的收紧为 L2，先只对编译模块（经 ADR 0084 实施步骤 2 的进程内推送），不冻结 `pkg/extapi` 的线上 schema。角色上限本身不开放。
- 准则：
  1. 第 1、2 步之后是 L1，预算 `role_checks_outside_ceiling` 守住。
  2. 是：哪些账号能做什么取决于每个站点的组织结构，变化比发版频繁。
  3. 是，每个管理请求都要判断，所以只开放成表，由核心执行；不提供判定函数（ADR 0084 决策 6）。
  4. 否：不执行代码，不授予设备。
  5. 否：不需要真机验证。
  6. 是：没有扩展时没有行，有效集合等于上限，默认租户逐字节不变；动作表与上限本身对社区版有用：它们给非默认租户一个上限，并让非默认租户的 key 用量只含本租户。默认租户的 key 用量照旧对每个登录用户可见（决策 10），这个泄露在默认租户里没有关掉。
  7. 契约成本：编译模块的 `RouteSpec.Action` 从可选变为必填、并以扩展名开头（决策 7），这是一次破坏性的收紧，树外的模块会注册失败。过渡：一个次版本内，缺 `Action`（或不以扩展名开头）的路由照常注册，记一条点名该路由的警告日志，按 `<扩展名>.<方法的小写>` 计（如 `acme.post`）；之后在注册时拒绝。表本身现在还没有第二个使用方，所以按 ADR 0081 的做法：表先只经进程内推送给编译模块用，规范形式在核心里，可以改；插件包的线上 schema 与它在 `pkg/extapi` 里的动作词汇等到第一个要推它的插件包出现时再冻结，届时带黄金文件与契约测试。动作名本身从第 1 步起只增不改，因为持久化的行与路由清单点名它。

## 取舍

- **允许集合 vs 拒绝集合。** 拒绝集合在核心新增动作时默认放开，受限的账号随升级多出能力；允许集合默认不放开，代价是扩展要在新动作出现后更新它的行，受限账号在那之前用不到新动作。限制应当默认收紧，所以取允许集合；动作名只增不改、拆分时旧名继续覆盖，把这个代价限在真正新增的能力上。
- **按命名空间分行 vs 一行列出全部动作。** 一行管全部时，只想收紧核心动作的扩展会顺带关掉另一个扩展的全部动作，而它并不知道那个扩展存在。按（核心、各扩展）分行，各管各的命名空间。
- **路由表 vs 在每个 `r.Get` 上标动作。** 标在注册处离代码近，但核心路由分散在 `api.go`、`plugins.go`、登录路由与集群监听里，`classifyPlatformRoute` 已经证明按「方法 + 模式」的表可以在一处审阅，并由测试与路由清单比对。代价是加路由要改两处，测试会指出漏掉的一处。
- **保留 `ADMINISTRATOR_REQUIRED` vs 一律新码。** 一律回 `ACTION_NOT_ALLOWED` 更整齐，但默认租户的成员今天拿到的码会变，客户端与控制台的处理都要跟着改。按原因分两个码，兼容不付代价。
- **默认租户的成员保留今天的权利 vs 借机收紧。** 今天成员能改节点与云账号，多半不是有意设计；但收紧它是一次行为变化，要单独决定并写进升级说明。本 ADR 只给出收紧的手段（一行限制），不替任何安装做决定。
- **平台管理员不受收紧 vs 也受收紧。** 理由同 ADR 0081；需要约束管理员的，靠审计（[ADR 0104](0104-audit-events.md)）与等待批准的操作（[ADR 0105](0105-held-actions.md)），不靠这张表。
- **不复用 `roles.core_actions`**：见决策 5 最后一段。
- **模型只有共用目录 vs 租户私有的模型。** 按 ADR 0099，模型现在是平台目录，非默认租户只能读；租户能不能有自己私有的模型，是以后的决定，到时给 `models` 加租户范围的动作即可，已有动作名不变。
- **主体的 `tenant_id` 在协议主版本 1 里可选 vs 新的主体版本。** 主体是协议主版本 1 冻结的对象，加一个必填字段就是主版本 2，所有已发布的插件都要跟着升。所以 `tenant_id` 是可选字段，只发给清单 schema 2 的包：它们声明了 `scope`，读得懂这个字段，对它们除 `public` 外都必带、大于 0、在 MAC 覆盖的字节里。schema 1 的包收到的主体逐字节不变，测试比对规范字节；它的路由都是平台范围，只有默认租户的账号能到达，不需要知道租户。代价是同一个主版本里主体有两种形状，插件按自己清单的 schema 判断该不该有这个字段。旧的 SDK 严格解码，读到 `tenant_id` 会以未知字段拒绝，这正是它只发给 schema 2 的包的原因；`principal/v1/valid/tenant_member_session.json` 写的是今天的读者，旧读者对它的拒绝不进语料。
- **缺级别的拒绝留在功能门之前 vs 整个上限检查都挪到门之后。** 决策 7 要禁止动作的 403 在隐藏功能的 404 之后。范围的拒绝会暴露功能的存在，所以挪到门之后；只缺级别的拒绝（成员调用管理员的路由，`ADMINISTRATOR_REQUIRED`）今天就在门之前，默认租户的答案依赖这个顺序。全挪过去，默认租户的成员对隐藏的管理员路由就从 403 变成 404，是一次不必要的行为变化。所以分两处：门之前只查级别，门之后查完整的上限（范围在内），再查收紧。这种拒绝不说出功能存在与否，因为它只取决于路由的访问级别。
- **清单 schema 2 是旧类型旁边的新类型 vs 同一个 `Manifest` 上的新字段。** 通用规则原来写「Go 里是旧类型旁边的新类型」。schema 2 只加路由的 `scope` 与访问级别 `role`，复制整个 `Manifest` 会让校验、核验、批准与路由构建都分成两份。所以取同一个类型：先看 `schema`，schema 1 的清单带 `scope` 以未知字段拒绝（`PLUGIN_WIRE_UNKNOWN_FIELD`），带 `access: role` 以枚举之外的值拒绝，与 schema 1 的读者一样；只认 schema 1 的读者照旧以 `PLUGIN_MANIFEST_TOO_NEW` 拒绝 schema 2。规则改写的只是 Go 里的写法，它保证的东西不变：旧读者拒绝新字段，不会悄悄丢掉一条限制。v1 的黄金文件逐字节不变，新增的 v1 黄金文件钉住这两种拒绝。冻结字段的检查（`pkg/extapi/fields_test.go` 的 `TestWireFieldsAreFrozen`）从此只经 `laterWireFields` 接受已冻结类型上的新字段：每一项写明它属于哪个版本，以及让更早的读者碰不到它的东西（拒绝它的黄金文件，或证明只发给新版本读者的测试），`TestLaterWireFieldsNameWhatKeepsEarlierReadersOff` 检查那一项存在。
- **一个黄金文件只在它的版本里被读 vs 也被之后的每个读者读。** 第 5 步给清单加 schema 2，`manifest/v1/invalid/PLUGIN_MANIFEST_TOO_NEW/schema2.json` 对读得懂 schema 2 的读者不再是「太新」。只让每个版本的读者读自己的目录，旧黄金文件在新读者那里就什么都不保证了。所以规则是：一个黄金文件写的是它那个版本的读者怎么做；之后的读者继续接受它接受过的，继续拒绝它拒绝过的。`*_TOO_NEW` 的文件在新读者那里换成内容上的失败，确切的码与字段逐个写进测试的表，不接受「只要拒绝就行」。代价是每加一个版本，都要给它之前的版本留一个读者，并审一遍这张表。黄金文件本身一个也不改。

## 实施状态

第 1、2 步已实施（2026-12-03），第 4 步已实施（2026-12-04），第 3 步部分实施（2026-12-08），第 5 步部分实施（2026-12-10），其余未实施。顺序：

1. 动作词汇（核心代码里）、核心路由的动作表与不带动作的封闭清单；`fullRouteInventory` 与 `RouteInventory` 为核心路由打印 `[action=]`；测试：每条路由有动作或在清单里、表里没有失效的键、动作级别与今天的 `managementAdmin` 一致。同时加上决策 4 的契约测试，记下每条路由对默认租户管理员与成员的状态与码。`make api-docs` 生成的接口参考带上每条路由的动作。行为不变。
   - 已实施。词汇放在 `internal/server/auth`（`action.go`、`action_vocabulary.go`，与要拿来比对的 `Claims` 同包；单独开包会让 `api` 多一个依赖，预算 `api_fanout` 不允许），`testdata/action_vocabulary.golden` 守住只增不改；核心路由的动作表在 `internal/server/api/route_actions_table.go`，不带动作的封闭清单在 `route_actions.go`，`/v1` 批处理路由的动作在 `batch.V1RouteActions`。契约测试的黄金文件是 `internal/server/api/testdata/route_answers.golden`。动作级别与 `managementAdmin` 一致的测试读这份黄金文件：成员恰好在管理员级动作的路由上得到 `403 ADMINISTRATOR_REQUIRED`。接口参考的「路由的动作」一节由 `make api-docs` 从路由表生成，中英文各一份。
2. 上限函数替换 `managementAdmin`、`requireManagementAdmin`、处理器内的 `Role` 比较与 `canRequestAdminWrite`；处理器内的第二个动作各一个测试；契约测试不变地通过。新增预算 `role_checks_outside_ceiling`（`internal/server/**` 生产代码中、上限函数之外对 `Role` 的字面比较），初值 20（`api` 14 处，`proxy/playground.go` 2 处，`pluginbridge/forward.go` 1 处，store 3 处），这一步结束时为 2：只剩 `store.User` 上定义存储角色的 `IsAdmin` 与 `IsLocalAdmin`，上限函数读它们，其余调用方经上限函数或这两个方法。非默认分支用 `tenantguard` 夹具里的测试租户覆盖，但在 ADR 0094 第 3 步之前没有调用方走到；`ACTION_NOT_ALLOWED` 的文案与错误码文档随这一步加。
   - 已实施。上限函数是 `auth.RoleCeiling`，答案区分「只缺级别」（`ADMINISTRATOR_REQUIRED`）与「范围不在租户之内」（`ACTION_NOT_ALLOWED`）；`auth.Claims` 带上账号的租户（服务端从库里填，不签进令牌，缺省按默认租户读）。注册核心路由时按表把检查绑在处理器前，即原来 `managementAdmin` 的位置；两处都没有的核心路由在构建路由器时失败。编译模块与插件路由的 `admin`、`admin_session` 链、控制面集群邀请（`server.configure`）与长连接的重新认证也问同一个函数。插件主体的 `platform_admin` 由上限函数得出（决策 3），主体的 `tenant_id` 仍随第 5 步加。预算 `role_checks_outside_ceiling` 实测初值 22（本 ADR 数到的 20 处，加上 `app` 里经本地常量 `adminRole` 决定谁看管理员横幅与插件健康横幅的 2 处，这两处也改为问上限函数），这一步之后为 2。非默认分支的测试直接给出带测试租户（id 2）的身份：ADR 0094 第 3 步之前按凭证读账号只读默认租户，别的租户的会话认证不了。
3. 随 ADR 0094 第 2、3 步：非默认租户的会话带租户之后，上限函数的非默认分支生效；`/analytics/key-usage` 按租户过滤（决策 10）；租户范围 DTO 里带上引用的平台数据（决策 9）。
   - 部分实施（2026-12-08）：会话与平台令牌带租户（ADR 0094 第 3 步的迁移 310），账号在凭证的租户里读，上限函数的非默认分支对它们生效；编译模块与插件动态路由按平台范围问上限函数，控制台清单不给非默认租户列扩展导航项（[ADR 0136](0136-tenant-accounts-sign-in-and-compatibility.md) 决策 7，第 5 步的「缺省为平台」提前）。
4. 在 ADR 0084 实施步骤 1、2（种类注册表与编译模块的进程内推送）之后：`actions.restrictions` 的种类描述、校验、持久化、快照与执行；覆盖、`pstate clear` 与卸载预览；`/v1` 批处理路由按 key 的账号查同一个快照；控制台清单的有效动作集合。只开放给编译模块。对 `internal/testenv/extmodule` 的契约测试覆盖：没有行时路由清单与每条路由的答案逐字节不变、交集合并、掉线后仍生效、平台管理员与本地管理员不受约束、热路径零分配。
   - 已实施（2026-12-04）。种类描述在 `internal/server/pushstate/kind_action_restrictions.go`，合并规则是新加的「全体放行」（`mergeIntersect`：同一个键的行取交集）；表体 `extapi.ActionRestrictionsV1` 在 `pkg/extapi`，但种类只给编译模块（`extapi.ModuleTableKinds`）：插件词汇里没有 `push:actions.restrictions`，清单要求它时以 `PLUGIN_WIRE_INVALID` 拒绝，握手不提供 `table.actions.restrictions`，插件即使带着权限推也以 `PLUGIN_STATE_NOT_PERMITTED` 被拒。为了让推送信封能点名这个种类，`kind` 的文法放宽到与 `push:` 权限的对象相同（至多三个以点相连的 lower_snake 词），已有的种类名与黄金文件不变。线上的行按（租户、账号、命名空间）排序、每键一行；校验点名的动作：核心动作在词汇里（只用于审计的名字按未知拒绝），平台范围的动作只出现在默认租户的行上，扩展的动作是它的路由声明过的（编译扩展在构建路由器时交给推送状态，插件包取清单的 `routes[].action`），并以扩展名开头；不满足时整表以 `PLUGIN_WIRE_INVALID` 拒绝。级别不在推送时核对：行按 id 点名账号，推送状态不读账号的角色，检查时角色上限照常先问。持久化为 `pstate_action_restriction`（迁移 264），允许集合是整体读写的 `pstate.ActionSet`。合并后的行编成不可变的 `auth.ActionRestrictions`（核心动作按序号的位集、扩展动作按名字的集合）随快照发布；`managementAuth` 认证时把它放进 `auth.Claims.Restrictions`，`Claims.Decide`（`May` 经它）先问上限、再查至多两次 map，被收紧时回 `ACTION_NOT_ALLOWED`。核心路由的检查（原 `managementAdmin` 的位置）、处理器的第二个动作、`canRequest`、长连接的重新认证都经它；编译扩展与插件路由在功能门之后查各自命名空间的动作（第 5 步之后，插件路由的上限检查同样在功能门之后，带路由的范围）。`/v1` 批处理路由按 key 所属账号的角色与租户（`store.APIKeyIdentity` 加上这两项）和同一个快照检查，拒绝是 OpenAI 错误形状的 403，`code` 为 `ACTION_NOT_ALLOWED`，另带 `params`。控制台清单加 `actions`：调用方此刻能做的核心动作。卸载预览的 `users_affected` 数的是自己那一行会放松的账号（租户行不按账号计）。编译模块从构建里去掉时，它的行与其他种类一样留在库里但不计入。没有行时快照为 nil，`route_answers.golden` 不变；契约测试在 `internal/testenv/extmodule/contract_action_restrictions_test.go`。
5. 扩展路由：`RouteSpec.Scope` 与清单 schema 2 的 `scope`，主体加 `tenant_id`、`platform_admin` 由上限函数得出（与 ADR 0081 实施顺序第 1 步一起）；编译模块的链与 `authorizeDynamic` 在功能门控之后调用同一个检查；不带动作或动作不以扩展名开头的编译路由在过渡的次版本里记警告并按 `<扩展名>.<方法的小写>` 计，之后 `Router` 拒绝它（扩展等级第 7 条）。
   - 部分实施（2026-12-10）。编译模块的 `api.RouteSpec.Scope`（`RouteScopePlatform` 为零值、`RouteScopeTenant`）与清单 schema 2 的 `routes[].scope`（`extapi.ManifestSchema2`；`ManifestSchema` 仍为 1，两个 schema 共用一个 `Manifest` 类型，schema 1 的清单带 `scope` 以未知字段拒绝）；`RouteInventory` 为租户范围的路由打印 `[scope=tenant]`。两条链都分两处检查：功能门之前只拒绝缺级别的调用方（`ADMINISTRATOR_REQUIRED`，默认租户的答案逐字节不变），功能门之后用路由的范围问完整的上限，再查收紧，所以隐藏功能先回 404；`authorizeDynamic` 去掉。清单 schema 2 的 `access: role` 按 ADR 0081 实施顺序第 1 步、以空快照执行：只有平台管理员通过，其余回 `ACTION_NOT_ALLOWED`。主体的 `tenant_id` 只发给清单 schema 2 的包，schema 1 的主体逐字节不变（取舍一节）。还没做：不带动作或动作不以扩展名开头的编译路由的警告与过渡；控制台清单仍不给非默认租户列扩展导航项，租户范围的扩展也一样；助手的路由列表仍按安装列出。
6. 插件包推 `actions.restrictions`：等第一个需要它的插件包。线上 schema 与动作词汇进 `pkg/extapi`，带线上黄金文件与对假插件进程的契约测试（与第 4 步同样的几项）。
7. 缺省成员回退行（2026-12-11 补充，尚未实施）：
   - 线上：`extapi.ActionRestriction` 加 `default_member`（省略为 `false`）。这个种类只给编译模块，线上 schema 要到第 6 步才冻结（扩展等级第 7 条），所以不需要新的表 schema。行的顺序变为租户、账号、`default_member`（`false` 在前）、命名空间；`ActionRestrictionsV1.Validate` 以规则 `relation` 拒绝 `user_id > 0` 与 `default_member = true` 的组合（`PLUGIN_STATE_REJECTED`）。
   - 键：回退行要一个与租户行、账号行都不同的 `RestrictionKey`，因为同一个键的行跨推送方合并，管理员的覆盖按键点名一行（ADR 0071 决策 10），卸载预览也按键比较。（`pstate clear` 不看键：它按所有者与种类释放整张表与这个种类的全部覆盖。）今天的键是 `<tenant_id>/<user_id>/<extension>`（`extapi.RestrictionKey`）。回退行用 `<tenant_id>/default_member/<extension>`，例如 `2/default_member/` 是租户 2 核心命名空间的回退行。代码里没有解析键的地方：键只由 `extapi.RestrictionKey` 拼出、整串比较；租户行与账号行的中间一段总是十进制数，扩展名不含 `/`，所以这个形式不会与已有的键相撞，已有的键与已记下的覆盖不变。
   - 持久化：回退行放进新表 `pstate_action_restriction_default_member`（主键为所有者、租户、命名空间，允许集合是 `ActionSet`），不改 `pstate_action_restriction`。不把 `default_member` 加进旧表的主键：那要重建表，而且回滚后或版本混合的控制面集群里，旧版本的 server 按（所有者、租户、账号、命名空间）读行，认不出回退行：同一个键既有租户硬限制行又有回退行时，读入的表校验出重复的键（`RuleDuplicate`），它以 `ErrCorruptRestriction` 拒绝启动；只有回退行时，它把回退行当作租户硬限制行，拿它约束租户管理员。新表只增，旧版本不读它，回退行在旧版本上不生效，与旧版本本来就不认识回退行一样。旧版本也不删它，所以再加一道不依赖标记的防线（标记见下一条）：每条回退行记下写它的那次推送的摘要（`pstate_owner.Digest`），读入时丢掉摘要与 `pstate_owner` 不同的行。代数做不到这一点：清表与卸载删掉 `pstate_owner` 那一行，之后所有者的推送从新的一张表开始，代数可以重新数到同一个值；带回退行的表的摘要覆盖这些行，没有回退行的表算不出同一个摘要。迁移带结果 schema、重开幂等与中途失败回滚三项测试。
   - 降级：按 ADR 0071 决策 16，存下第一条回退行的同一个事务写核心版本标记 `pstate.actions.restrictions.default_member`（版本 1），之后不删除、不降低，与 `account_states` 相同（[ADR 0100](0100-account-and-tenant-states.md) 决策 9）。这个名字进本构建读得懂的标记（`Markers()` 与 `compat.CoreMarkers`），但不进 `installLocked` 在任期第一次提交时无条件补写的那些，否则升级后第一个任期就会写下它。不认识回退行的版本会让只受回退行约束的成员多出能力，所以认识标记、不认识这个标记的版本以 `PLUGIN_STATE_TOO_NEW` 拒绝启动，离线的 `plugin pstate clear` 也一样；控制面集群里已经在运行的旧版本成员成为 leader 时，任期开始的读（`resume`）同样拒绝，推送状态停在那里，直到它升级。降级按快照恢复。用新的标记名，不提高 `pstate.actions.restrictions` 的版本：推送状态的标记只在库里缺少时写下（`installLocked`），已有的那个不会被提高。标记随实现写进 `docs/how-to/upgrade-and-compatibility.md`。
   - 合并与编译：`combineActionRowsLocked` 今天先把同一个键的行跨推送方取交集。回退行不能这样先并掉，因为它对哪个账号生效取决于同一个推送方在同一个命名空间有没有给这个账号行，所以编译要按推送方知道两样：它的回退行，与它推了哪些账号行（在覆盖之前，见决策 5）。编译出决策 6 的两组 map，这也改了今天的结构：`auth.ActionRestrictions` 今天的账号 map 只装账号行，`Allows` 与 `AllowsExtension` 总是先查租户 map 再查账号 map；按决策 6，账号 map 的值已经并进租户行，查法变为「有账号条目就只用它，没有时查租户 map」，并加上租户管理员用的、不带回退行的那一组。`Claims.Decide` 与 `MayExtension` 按 `Claims.Role` 选组，`bound()` 不变。种类描述的 `changed` 今天只比较按键合并后的 `actionRows`；按键合并丢掉了哪个推送方给了哪个账号行，而决策 5 正取决于它（一个推送方补上账号行，合并后的值可以不变，成员的有效集合却变了）。改为比较每个推送方推的行也不够：覆盖释放一行时，推送的行不变而有效集合变了。所以 `changed` 改为比较编出的决策 6 两组 map，控制台的动作集合才会随之刷新。没有账号的调用方（`UserID` 为 0）照旧只查租户 map，取它的角色那一组；角色为 `user` 时回退行也约束它，这是有意的：它同样是没有账号行的成员。卸载预览的 `users_affected` 不数回退行，与租户行相同（推送状态不读账号）。
   - 契约测试，在 `internal/testenv/extmodule/contract_action_restrictions_test.go`：回退行对没有账号行的新建成员即时生效；它不作用于租户管理员，租户管理员仍受租户行与自己的账号行约束；同一个推送方补上账号行后按账号行生效；另一个推送方推的账号行绕不过本推送方的回退行；一个命名空间的账号行不挡住同一个推送方在别的命名空间的回退行；覆盖释放账号行之后，同一个推送方的回退行不补上来；授予或撤销管理员之后，同一进程的下一个请求按新角色得到答案；一个命名空间的账号行不让账号条目跳过另一个命名空间的租户行；存下回退行之后库里有标记，不认识它的版本拒绝启动，升级后没有回退行时不写标记；摘要与 `pstate_owner` 不同的回退行读入时被丢掉；按 `<tenant_id>/default_member/<extension>` 的覆盖只放松那一行；热路径零分配。
