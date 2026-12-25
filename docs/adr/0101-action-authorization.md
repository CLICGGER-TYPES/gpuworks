# ADR 0101: 核心路由各自声明动作；核心给出角色上限，扩展只能按租户与账号收紧

日期：2026-12-02 · 状态：已接受，部分实施（见实施状态）；修订 [ADR 0081](0081-role-gated-plugin-routes.md) 决策 1、5、6、9 与其实施顺序第 1 步、[ADR 0085](0085-external-identity-connectors.md) 决策 4、[ADR 0071](0071-installable-extensions.md) 决策 11（以 `role` 为 `admin` 为条件的契约改指平台管理员；`PLUGIN_ACTION_FORBIDDEN` 改为 `ACTION_NOT_ALLOWED`）；依赖 [ADR 0094](0094-tenant-as-ownership-scope.md) 第 2、3 步与 [ADR 0084](0084-extension-levels-and-table-kind-registry.md) 实施步骤 1、2；表的类别沿用 ADR 0071 决策 8 到 11，资源归属见 [ADR 0099](0099-resource-ownership-classified.md)。

- 2026-12-08：第 5 步里扩展路由「缺省为平台」由 [ADR 0136](0136-tenant-accounts-sign-in-and-compatibility.md) 决策 7 提前到 ADR 0094 第 3 步，`Scope` 仍随第 5 步。
- 2026-12-11 修订：决策 5 加缺省成员回退行，只作用于同一推送方没有给账号行的成员。
- 2026-12-12 修订：租户管理员仍受租户硬限制行与自己的账号行约束，角色按请求时判断（决策 5、6）；尚未实施。
- 2026-12-13 修订：非默认租户只在有扩展设定租户容量的安装上新建；没有扩展设定时不能新建租户，已有的租户不受影响（[ADR 0136](0136-tenant-accounts-sign-in-and-compatibility.md) 决策 11.4）。

## 背景

核心管理接口只认 `users.role` 的 `admin` 与 `user`。谁能调哪条路由散在几种写法里：路由上的 `managementAdmin`（161 处，不满足时回 403 `ADMINISTRATOR_REQUIRED`）、处理器里只在部分请求体上要求管理员的 `requireManagementAdmin`、`internal/server` 生产代码里 20 处直接比较 `Role == "admin"`（`api` 14 处，`proxy/playground.go` 2 处，`pluginbridge/forward.go` 1 处，store 3 处），以及把「能否写」投到 DTO 动作字段上的 `canRequestAdminWrite`。没有挂 `managementAdmin` 的路由对任何登录用户开放，其中有八十多条管理写操作（节点、云账号、部署、模型、AI 配置）；所有权检查只有 API key、批处理与平台令牌三处；`GET /analytics/key-usage` 把每一把 key 的用量返回给任何登录用户。

扩展路由已经有动作名（编译模块的 `RouteSpec.Action`、插件清单的 `RouteDecl.Action`），但插件路由的授权点 `authorizeDynamic` 总是通过。ADR 0081 把核心路由留给保留的表种类 `roles.core_actions`（没有 schema）。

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
   - 模型是所有租户共用的平台目录（ADR 0099）：`models.read` 是目录范围，其余模型动作是平台范围；默认租户的成员照旧能注册与分发模型。`models.delete`（删模型、删存储里的副本、从节点清副本）是管理员级。建部署时把模板的权重模型登记进目录算 `deployments.create` 的一部分，不另要 `models.create`。
   - `nodes.access` 是 SSH 凭据与平台密钥、节点连 server 的地址、重新生成节点令牌、恢复探测与连接诊断；管理网络的角色归 `networks.manage`，为拉取代理重启节点容器运行时归 `pull.manage`。
   - `fleet.read` 是跨整个机群、按节点与卡汇总、不能按租户过滤的读（仪表盘计数、调度看板与历史、监控总览、`/metrics/query`、`/gpus`、`/dgpus`、`/analytics/gpus`、`/peer-transfers`），所以是平台范围；能从部署推出的读（`monitor.read`、`usage.read`）是租户范围。
   - `usage.read_keys` 单列：`/analytics/key-usage` 是分析接口里唯一列出别的账号的对象的（决策 10）。
   - 给 key 绑优先级与给基准测试选优先级是同一个动作 `priority_classes.assign`：两者都要管理员，作用的都是平台数据优先级类。
   - `users.read` 是账号列表与外部身份的读；`users.manage` 是其余账号路由，含 ADR 0100 的锁定、解锁与吊销一个账号的全部 key。
   - `audit.read` 是审计事件的读与导出（租户管理员只看本租户）；`audit.verify` 是平台范围，因为哈希链跨租户（ADR 0104 决策 10）。
   - `batches.read_all` 与 `apikeys.manage_all` 不对应路由，由处理器向同一个函数问（决策 4）。

2. **核心路由在一张路由表里声明动作，路由清单打印它。** 表放在 `internal/server/api`，键是 `"METHOD pattern"`；扩展路由沿用已有的声明位置（`RouteSpec.Action`、清单的 `RouteDecl.Action`）。动作在构建路由器时绑在处理链上，请求时不查表。按条件注册的路由（如 `/api/v1/playground/v1/*`，动作 `playground.use`）也进路由清单。
   - 不带动作的路由是一份显式的封闭清单：不经管理认证的路由（登录与登录选项、`readyz`、`GET /branding`、按接入令牌访问的 kube 与 slurm 路由、agent 连接、安装脚本、`/v1/*` 数据面的推理接口与控制台文件）、账号自己的路由（`auth/me`、`auth/activity`、`auth/password`、`notices` 的读与标记已读、`console/manifest`、`healthz`、`events`）与静态字典（`engines`、`accelerator-vendors`）。
   - 另有只用于审计的动作码 `auth.sign_in`、`auth.sign_out`、`audit.trim` 与各人对自己账号所做的事（`auth.password`、`auth.display_name`、`auth.mfa_enroll_start`、`auth.mfa_enroll_confirm`、`auth.mfa_remove`、`auth.notices_read`）（[ADR 0104](0104-audit-events.md) 决策 6）：它们不授予也不拒绝任何东西，不算在 82 个里，上限函数不看它们，`actions.restrictions` 的行点名它们时按未知动作拒绝。
   - `/v1` 批处理路由带动作：四条写（`POST /v1/batches`、`POST /v1/batches/{id}/cancel`、`POST /v1/files`、`DELETE /v1/files/{id}`）是成员级的 `batches.submit`，其余读是 `batches.read`；控制台的 `POST /api/v1/batches` 仍是管理员级的 `batches.create`。它们按 key 所属的账号与租户执行角色上限与收紧，所以受限账号不能用自己的 API key 绕过；推理 API key 认证与批处理的所有者检查（ADR 0073）照旧。`/v1` 的推理接口不带动作，按账号的控制是 [ADR 0102](0102-count-limits-and-resource-scope.md) 在网关上的上限。
   - 测试保证：每条路由要么在表里要么在清单里；表里没有已不存在的键；每个动作的级别与今天那条路由有没有 `managementAdmin` 一致。新增核心路由而没有动作，测试失败。已下线、只回「已移除」的路由保留原来的动作与级别。

3. **角色上限是核心的定义，是（角色、是否默认租户、动作类别）的纯函数。**

   | 调用方 | 上限 |
   |---|---|
   | 平台管理员：默认租户里 `role` 为 `admin` | 全部动作，经跨租户视图作用于每个租户 |
   | 默认租户的成员：`role` 为 `user` | 级别为成员的全部动作，含平台范围的，即今天的权利 |
   | 租户管理员：非默认租户里 `role` 为 `admin` | 范围为租户的全部动作与范围为目录的动作，只作用于本租户 |
   | 非默认租户的成员 | 范围为租户或目录、级别为成员的动作 |

   默认租户的成员保留今天的全部权利，包括节点与云账号的写：收紧它会改变现有安装的行为，要收紧的站点由扩展推一行限制（决策 5，`tenant_id` 为 1、`user_id` 为 0）。

   以 `role` 为 `admin` 为条件的现有契约，从此指平台管理员：ADR 0081 决策 1（平台管理员总是通过）与决策 5（`platform_admin` 只看核心角色），ADR 0085 决策 4（`IDENTITY_PROTECTED_USER`），ADR 0071 决策 11（插件管理路由要 `platform_admin`）。插件主体的 `platform_admin` 由上限函数得出，租户管理员得到 false；主体在清单 schema 2 里加上 `tenant_id`（第 5 步）。

4. **今天的角色判断都改成这一个函数，默认租户的答案逐字节不变。** `managementAdmin`、`requireManagementAdmin`、处理器里的 `Role` 比较与 `canRequestAdminWrite` 都改为问同一个函数「这个调用方能不能做动作 X」，`internal/server/api` 之外的也在内（试用场保留优先级类请求头与算作评测来源问 `priority_classes.assign`；插件主体的 `platform_admin` 见决策 3）。
   - 路由级的检查站在今天 `managementAdmin` 所在的位置，在 `managementAuth`、`sessionOnly` 与 `readTokensRead` 之后，所以 401 与各种 403 的先后不变；它读已经解析好的身份，不再认证一次。长连接按现在的节奏重新认证，然后用新的身份再问这个函数。
   - 处理器里只在部分请求体或部分视图上需要的第二个动作，在处理器里问同一个函数并点名动作：本地导入镜像要 `images.manage`，绑优先级要 `priority_classes.assign`，带接入令牌的节点与集群视图要 `nodes.access` 与 `clusters.manage`，看所有人的 key 与批处理要 `apikeys.manage_all` 与 `batches.read_all`，限制横幅里的链接要 `plugins.manage`，控制面集群的邀请要 `server.configure`。
   - 拒绝的码：调用方缺的只是级别（动作是管理员级，调用方不是管理员）时，仍回今天的 403 `ADMINISTRATOR_REQUIRED`；因范围或收紧被拒时回 403 `ACTION_NOT_ALLOWED`，参数 `action`（扩展的动作另带 `extension`）。默认租户在没有收紧行时只会出现前一种，所以答案与今天相同。
   - 默认租户管理员与成员在每条路由上的状态与码，由遍历路由清单的契约测试钉住。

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
   - 角色是请求时的事实。表与快照都不记角色，推送状态不读账号的角色；检查按认证时从账号行读出的角色判断调用方是租户管理员还是成员，再取对应的集合。账号被授予或撤销管理员（[ADR 0136](0136-tenant-accounts-sign-in-and-compatibility.md) 决策 1）之后，不需要重新推送，也不需要重编快照：写下变更的进程从下一个请求起按新角色算，控制面集群的其他成员在凭证缓存的界限内跟上（[ADR 0085](0085-external-identity-connectors.md) 决策 7）。
   - 平台管理员不受这张表约束，与 ADR 0081 决策 1 和取舍一节的理由相同：他能卸载推表的包、覆盖限制，拦住他什么也挡不住，却会让没有其他管理员的站点无人能管理。本地管理员因此也在约束之外（ADR 0071 决策 11）。租户管理员受租户硬限制行与自己的账号行约束，不受缺省成员回退行约束；成员受全部三类行约束，包括默认租户的成员。
   - 不是特权表，与 `node_holds`、`count_limits`（ADR 0102）、`held_actions.rules`（ADR 0105）一样：推送要管理员批准 `push:actions.restrictions`，风险等级 high，不需要证书授予。理由：它只能收紧，推得再多也放不松任何东西，最坏的结果是挡住账号，而管理员能看见、覆盖或卸载。编译模块经 ADR 0084 决策 6 的进程内入口推它；插件包推它要等线上 schema 冻结（扩展等级第 7 条）。推送时，未知的动作名、点名一个没有声明该动作的扩展，或平台范围的核心动作出现在非默认租户的行上，整表以 `PLUGIN_WIRE_INVALID` 拒绝，`user_id > 0` 与 `default_member = true` 同时出现按上面以 `PLUGIN_STATE_REJECTED` 拒绝，都不悄悄丢弃；账号不属于行上租户的行什么也匹配不到（与 ADR 0102 的规则相同），不拒绝整表。行数上限写在种类描述里。
   - 按限制类处理（ADR 0071 决策 8、9）：推表的扩展掉线、停用或包文件损坏时，行照常生效，永不过期；只有卸载才释放，卸载预览按 ADR 0081 决策 8 的方式说出受影响的账号数（租户行不按账号计，回退行不计）。管理员可以按 ADR 0071 决策 10 覆盖一行（只能放松），离线时用 `gpuworks plugin pstate clear <id> actions.restrictions`。
   - 持久化每行一条带类型的记录（所有者、租户、账号、命名空间），允许集合是整体读写的一个具名 Go 类型 `ActionSet`（排好序的动作名）。缺省成员回退行有自己的键，覆盖与卸载预览按键点名它；回退行的键是 `<tenant_id>/default_member/<extension>`。它的存在由一个只增不降的核心版本标记 `pstate.actions.restrictions.default_member` 宣告（ADR 0071 决策 16），认识核心标记而不认识它的版本在启动、离线 `pstate clear` 与任期开始读推送状态时都以 `PLUGIN_STATE_TOO_NEW` 拒绝，因为它会让只受回退行约束的成员多出能力。没有账号的调用方（`UserID` 为 0）角色为 `user` 时也受回退行约束，这是有意的。

   不用 ADR 0081 保留的 `roles.core_actions`：那个名字是授权类，按角色键取并集，把推送的角色授予核心动作；这张表是限制类，按（租户、账号、命名空间）取交集，同时管核心动作与扩展动作。用同一个名字，名字说的与表做的就不一致。

6. **执行点读一个快照：一次原子读加 map 查找，放行路径零分配。** 快照由推送状态在每次替换时按决策 5 编好，值是每个命名空间的允许集合。成员与租户管理员各一组（账号 map 与租户 map）：成员那组并进缺省成员回退行，租户管理员那组不带回退行，所以租户管理员不能借用成员的账号 map；账号条目对该租户受限的每个命名空间都带一个已经并好的集合，所以有账号条目时只查它，不会因为账号行只在别的命名空间而跳过租户行或回退行。没有回退行时两组相同。

   检查是上限函数（只比较角色、租户与动作类别），再按请求时的角色选一组，先查账号 map、没有条目时查租户 map，至多两次 map 查找；拒绝用的 `ACTION_NOT_ALLOWED` 在构建路由与编译快照时建好。热路径不调 Store、不做 I/O、不拿锁，放行路径零分配。
   - 平台令牌按它所属的账号取有效集合；读令牌只能读、`sessionOnly` 拒绝令牌，这两条照旧各自检查。
   - AI 助手与 MCP 的读经同一个路由器、以提问的用户身份进行，所以自动受同样的检查；`AIReadable` 与 `assistantGuard` 的规则照旧。

7. **扩展路由用同一个检查，位置在功能门控之后。** 编译模块的链与插件路由都问同一个函数，动作是路由声明的 `Action`。它排在功能门控之后、转发之前：隐藏的功能仍先回 404，禁止动作的 403 不暴露一个隐藏功能的存在（ADR 0081 决策 6）。只缺级别的拒绝留在门之前（见取舍）。
   - 扩展动作的级别来自路由的访问级别：`admin` 与 `admin_session` 为管理员级，`member` 为成员级；`access: role` 的路由按 ADR 0081 只对平台管理员与被授予的角色开放，那就是它的上限，本表只在其上再收紧。还没有包授予角色时（ADR 0081 实施顺序第 1 步的空快照），它只对平台管理员开放，其余调用方在功能门控之后回 `ACTION_NOT_ALLOWED`。
   - 扩展动作的范围由路由声明：编译模块的 `RouteSpec` 加 `Scope`，插件清单的路由加 `scope`（`tenant` 或 `platform`），缺省为平台，所以一个扩展不声明时，它的路由不对非默认租户开放。清单字段与 ADR 0081 的 `access: role` 进同一个清单 schema 2。
   - 编译模块的路由从此必须带 `Action`，且以自己的扩展名开头。这是对编译模块契约的一次收紧，过渡见扩展等级第 7 条；过渡期之后，不满足的路由在 `Router` 构建时失败。
   - 拒绝一律回 403 `ACTION_NOT_ALLOWED`（参数 `action`、`extension`；只缺级别的拒绝仍回 `ADMINISTRATOR_REQUIRED`，见取舍一节），包括 `access: role` 的路由没有被授予的情况：这修订 ADR 0081 决策 6，以 `ACTION_NOT_ALLOWED` 取代那里的 `PLUGIN_ACTION_FORBIDDEN`。客户端对「你不能做动作 X」只需认一个码。
   - 这也修订 ADR 0081 决策 6 的最后一句：其余访问级别的路由也读这张表的快照；没有行时，答案与今天逐字节相同。也修订决策 9：`roles.core_actions` 继续保留、不给 schema，核心动作不按推送的角色授予；扩展要表达「审计员只能读」这类角色，按决策 5 把角色展开成按账号的行。

8. **租户之内，对象记下的账号不限制可见性与动作。** 租户之间的边界是 ADR 0094 的租户句柄，动作检查不替代它，也不重复它。在一个租户之内，每个账号看得到租户的全部行。部署会按 ADR 0099 存下建它的账号（`owner_account_id`），但那只是归属，用于计数上限（ADR 0102）与计量（ADR 0103），不限制谁能看到它、谁能对它做什么；核心保留的按账号的所有权只有四种：API key、批处理、平台令牌，以及待批操作的发起人（ADR 0105），没有别的；`apikeys.manage_all`、`batches.read_all` 与 `held_actions.decide` 决定谁能越过它们。核心对一个账号能做的唯一收紧是动作集合。按对象的共享与访问权限是多对多关系（ADR 0094 决策 1），需要另一份 ADR。

9. **非默认租户只读平台数据里它用得到的部分。** 范围为目录的读（`models.read`、`images.read`、`templates.read`）对每个租户开放，内容是共用的目录；登记、修改、分发与删除目录里的东西是平台动作；部署引用的平台数据（它跑在哪些节点上、挂了哪些存储与网络、key 绑的优先级类）随租户范围的 DTO 一起给出，由服务端算好，不经平台范围的读路由。节点列表、存储、网络、拉取设置、云账号、设置、插件、控制面集群与 server 升级都是平台管理员的动作。一个租户范围的页面需要某个平台设置的值（例如试用场需要预览策略）时，服务端把这个值放进该页面自己的 DTO。

10. **`GET /analytics/key-usage` 在非默认租户里只回本租户的 key。** 默认租户保持今天的行为（每个登录用户看到每把 key 的用量），因为改它会改变现有安装；要收起它的站点用一行限制去掉 `usage.read_keys`。按租户的过滤依赖 ADR 0094 第 2 步给用量定的归属。

11. **控制台不做判断。** DTO 里表示「可以做」的字段（如推理模板的 `CanDelete`）由同一个函数算，包括收紧；控制台清单带上调用方的有效动作集合，控制台据此隐藏入口，不另写规则。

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
- **路由表 vs 在每个 `r.Get` 上标动作。** 核心路由分散在多个注册处，按「方法 + 模式」的表可以在一处审阅，并由测试与路由清单比对。代价是加路由要改两处，测试会指出漏掉的一处。
- **保留 `ADMINISTRATOR_REQUIRED` vs 一律新码。** 一律回 `ACTION_NOT_ALLOWED` 更整齐，但默认租户的成员今天拿到的码会变，客户端与控制台的处理都要跟着改。按原因分两个码，兼容不付代价。
- **默认租户的成员保留今天的权利 vs 借机收紧。** 今天成员能改节点与云账号，多半不是有意设计；但收紧它是一次行为变化，要单独决定并写进升级说明。本 ADR 只给出收紧的手段（一行限制），不替任何安装做决定。
- **平台管理员不受收紧 vs 也受收紧。** 理由同 ADR 0081；需要约束管理员的，靠审计（[ADR 0104](0104-audit-events.md)）与等待批准的操作（[ADR 0105](0105-held-actions.md)），不靠这张表。
- **不复用 `roles.core_actions`**：见决策 5 最后一段。
- **模型只有共用目录 vs 租户私有的模型。** 按 ADR 0099，模型现在是平台目录，非默认租户只能读；租户能不能有自己私有的模型，是以后的决定，到时给 `models` 加租户范围的动作即可，已有动作名不变。
- **主体的 `tenant_id` 在协议主版本 1 里可选 vs 新的主体版本。** 加一个必填字段就是主版本 2，所有已发布的插件都要跟着升。所以 `tenant_id` 是可选字段，只发给清单 schema 2 的包（除 `public` 外都必带、大于 0、在 MAC 覆盖的字节里）；schema 1 的包收到的主体逐字节不变，它的路由都是平台范围，只有默认租户的账号能到达。代价是同一个主版本里主体有两种形状；插件按自己清单的 schema 判断该不该有这个字段；旧的 SDK 严格解码、会以未知字段拒绝 `tenant_id`，这正是它只发给 schema 2 的包的原因；`principal/v1/valid/tenant_member_session.json` 写的是今天的读者，旧读者对它的拒绝不进语料。
- **缺级别的拒绝留在功能门之前 vs 整个上限检查都挪到门之后。** 决策 7 要禁止动作的 403 在隐藏功能的 404 之后。范围的拒绝会暴露功能的存在，所以挪到门之后；只缺级别的拒绝（成员调用管理员的路由，`ADMINISTRATOR_REQUIRED`）今天就在门之前，默认租户的答案依赖这个顺序。全挪过去，默认租户的成员对隐藏的管理员路由就从 403 变成 404，是一次不必要的行为变化。所以分两处：门之前只查级别，门之后查完整的上限（范围在内），再查收紧。这种拒绝不说出功能存在与否，因为它只取决于路由的访问级别。
- **清单 schema 2 是旧类型旁边的新类型 vs 同一个 `Manifest` 上的新字段。** schema 2 只加路由的 `scope` 与访问级别 `role`，复制整个 `Manifest` 会让校验、核验、批准与路由构建都分成两份，所以取同一个类型：schema 1 的清单带 `scope` 以未知字段拒绝（`PLUGIN_WIRE_UNKNOWN_FIELD`），带 `access: role` 以枚举之外的值拒绝；只认 schema 1 的读者照旧以 `PLUGIN_MANIFEST_TOO_NEW` 拒绝 schema 2。通用规则原来写「Go 里是旧类型旁边的新类型」；规则改写的只是 Go 里的写法，它保证的东西不变：旧读者拒绝新字段，不会悄悄丢掉一条限制。已冻结类型上的新字段只经一份登记（`laterWireFields`）接受，每一项写明它属于哪个版本，以及让更早的读者碰不到它的东西（拒绝它的黄金文件，或证明只发给新版本读者的测试）。
- **一个黄金文件只在它的版本里被读 vs 也被之后的每个读者读。** 只让每个版本的读者读自己的目录，旧黄金文件在新读者那里就什么都不保证了。所以规则是：一个黄金文件写的是它那个版本的读者怎么做；之后的读者继续接受它接受过的，继续拒绝它拒绝过的。`*_TOO_NEW` 的文件在新读者那里换成内容上的失败，确切的码与字段逐个写进测试的表，不接受「只要拒绝就行」。代价是每加一个版本，都要给它之前的版本留一个读者，并审一遍这张表。黄金文件本身一个也不改。

## 实施状态

步骤编号被其他文档引用，保持不变。

1. 动作词汇、核心路由的动作表与不带动作的封闭清单，路由清单与接口参考打印动作，默认租户答案的契约测试（已实施，2026-12-03）。
2. 上限函数替换全部角色判断，预算 `role_checks_outside_ceiling` 守住（已实施，2026-12-03）。
3. 随 ADR 0094 第 2、3 步：上限函数的非默认分支生效，`/analytics/key-usage` 按租户过滤（决策 10），租户范围 DTO 带上引用的平台数据（决策 9）（部分实施，2026-12-08）。
4. `actions.restrictions` 的种类、校验、持久化、快照与执行，覆盖、`pstate clear` 与卸载预览，`/v1` 批处理路由，控制台清单的有效动作集合；只开放给编译模块（已实施，2026-12-04）。
5. 扩展路由的 `Scope` 与清单 schema 2 的 `scope`，主体加 `tenant_id`，两条扩展链在功能门之后检查、`authorizeDynamic` 去掉；编译路由缺 `Action` 的过渡（部分实施，2026-12-10：过渡与租户范围扩展的控制台导航未做）。
6. 插件包推 `actions.restrictions`：等第一个需要它的插件包。
7. 缺省成员回退行（决策 5、6 的 2026-12-11 与 2026-12-12 修订）：尚未实施。
