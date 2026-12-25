# ADR 0094: 租户是核心数据的归属边界，账号按租户各自独立

日期：2026-12-01 · 状态：已接受；第 1 步已实施，第 2 步见 [ADR 0099](0099-resource-ownership-classified.md) 的实施状态，第 3 步部分实施（见 [ADR 0136](0136-tenant-accounts-sign-in-and-compatibility.md)）；决策 9 的四条约束已生效。修订 [ADR 0085](0085-external-identity-connectors.md) 决策 2，补充其决策 4、5 与 [ADR 0071](0071-installable-extensions.md) 决策 11、16；扩展等级的说法见 [ADR 0084](0084-extension-levels-and-table-kind-registry.md)。

- 2026-12-02：决策 1（子表从父行得出租户）、决策 6 的历史迁移清单与第 2 步分类由 [ADR 0099](0099-resource-ownership-classified.md) 细化与修订。
- 2026-12-02（2026-12-09 接受）：决策 9.4 由 [ADR 0103](0103-metering-facts.md) 修订（扩展的读以调用请求为界）。
- 2026-12-08：第 3 步由 [ADR 0136](0136-tenant-accounts-sign-in-and-compatibility.md) 细化（账号管理、登录落点、租户只停用不删除、7.4 三条检查的落地）；决策 8 的「按租户回答功能可用性」一行、决策 9 的「settings 拆出」一条与 9.4 的总线隔离由它修订。
- 2026-12-13：能否建第二个租户由 [ADR 0136](0136-tenant-accounts-sign-in-and-compatibility.md) 决策 11.4 决定：没有扩展设定租户容量时只允许默认租户，不能新建，已有的租户不受影响。
- 2026-12-23：决策 9.4 由 [ADR 0104](0104-audit-events.md) 决策 5 修订：编译模块追加审计事件时可以指明对象所在的租户。

## 背景

一台 server 今天只服务一个使用方：用户名全局唯一，外部身份按（来源、主体）全局唯一，管理员的列表接口返回全部行。本 ADR 之前，`CONTEXT.md` 在自定义模板一条里写着「产品无租户」。

要支持的一种部署形态是多个互相隔离的使用方共用一台 server：每一方有自己的账号、自己的身份源、自己看到的部署与用量。这要求核心数据有归属，而归属只能由核心提供：用户、会话、外部身份、部署、API key 与按 key 的 token 用量在核心库里，逐请求记录与 GPU、服务质量等长期统计在 `ux.db`、`stats.db` 等独立存储里；扩展只经 Store 方法与 Host 接口读写它们（ADR 0071、ADR 0084），无法在自己的表里替核心做隔离。

事后补上归属，常见的失败有：

- 单一使用方的假设藏在路由里：例如某个登录起点只认「唯一一个启用的身份源配置」，第二方启用后，第一方就登不上。
- 外部身份键全局唯一：一个人只能属于一方，而冲突本身还会泄露他在别处有账号。
- 隔离靠事后给查询补条件：每一条漏掉的查询都是越权读，补的时候已经有大量查询要逐条检查。

GPUWorks 跑在 SQLite 与 dqlite 上，没有行级安全，隔离只能做在 Store 边界，由检查兜底。

今天没有任何安装有第二个租户，也没有任何代码能创建一个。在那之前的任何时候，每一行都属于同一个租户，把唯一键改成带租户的复合键都不会遇到冲突数据。所以现在没有必要改表；现在要做的是定下概念和账号模型，并让新代码从现在起不再把门关死。

## 决策

1. **核心表分两类：租户数据与平台数据。** 一行租户数据只属于一个租户。归属是单值，存在该行的 `tenant_id` 列上，不另建「实体—租户」映射表：映射表加不上「只属于一个」的约束，也表达不了「在租户内唯一」。平台数据是必须跨租户的数据，不属于任何租户，也不属于默认租户；现有表里属于平台数据的见决策 9。成员关系、共享与访问权限是多对多，将来用关系表，不在本 ADR。

2. **默认租户永远存在。** 第 1 步的迁移建表 `tenants` 并写入默认租户（id 1，slug `default`），它不能删除：可删除的归属边界会让它拥有的行变成孤儿。只有一个租户的安装与引入租户之前行为完全相同：用户名、外部身份、登录与列表都不变。

3. **账号按租户各自独立。** 一个账号只属于一个租户；同一个人在两个租户里是两个账号，各有自己的密码、角色、停用状态与外部身份链接。用户名与外部身份在租户内唯一：（租户、用户名）、（租户、来源、主体）。
   - 选它而不是「一个全局身份、加入多个租户」：租户管理员能完整管理自己的账号（停用、改密码、链接外部身份）而不影响别的租户；一个租户看不出某人是否在别的租户有账号；停用一个租户的账号不需要判断它在别处是否还有效。
   - 代价：同一个人在两个租户要分别登录。各租户用自己的身份源时，这只是两次单点登录。
   - 这个选择不可逆：以后要改成全局身份加成员关系，需要合并账号，而两个账号的密码、角色与停用状态可能互相冲突。所以它在第一行代码之前定下。
   - 跨租户管理员也是账号，属于默认租户，由角色表示，而不是由「没有租户」表示，所以 `users.tenant_id` 可以声明为 `NOT NULL`。本地管理员是整台安装的恢复身份（ADR 0071 决策 11），`local_admin` 只能在默认租户里为真，由 `CHECK (local_admin = 0 OR tenant_id = 1)` 保证；最后一个启用的本地管理员不能停用（`LAST_LOCAL_ADMIN`，见 `CONTEXT.md`「停用账号」），所以它在默认租户里数，也就是按整台安装计。

4. **Store 的读写限定在一个租户内，按 id 读也带租户。** 账号与外部身份的读写经一个绑定租户的 store 句柄进行。句柄上的每条读、改、删都带租户谓词，插入在行上写好租户。用户 id 是全表自增，一个 id 只对应一行；但这一行可能属于别的租户，所以按 id 读必须带租户谓词，来自别的租户的 id 读出来是「不存在」。有了租户管理员之后，这就是访问检查本身，不是可以省掉的纵深防御。
   - 凭证行（API key、管理会话、平台令牌、登录票据）自己也存一份 `tenant_id`，签发时从用户行复制：按凭证读账号时才能带上租户谓词，而不是先不带租户读出用户、再看它属于谁。没有用户的 key（`EnsureDefaultAPIKey` 建的 `default`）属于默认租户。凭证带上租户之前（API key 到第 2 步、其余到第 3 步），按凭证读账号在默认租户里读并把租户谓词写出来，这样的调用点由一个只减不增的预算计数。
   - `user_identities.tenant_id` 同理存一份：SQLite 不能跨表建唯一键。每条插入路径都从所链接的用户行复制租户，动态检查（决策 5）在测试中核对两者相等。

5. **检查分两层，随第 1 步一起上线。**
   - 静态的一层是 `scripts/check_architecture.sh` 的一个预算：数 store 生产代码里不经租户辅助函数、直接查询租户数据表的地方，上限 0。它要用类型信息，不能只匹配文本：除了 SQL 文本里点名租户数据表的地方（`Table()`、`Raw`/`Exec` 里的语句，不分大小写，含 `FROM` 列表里逗号之后的表），GORM 还从模型或目标的类型得出表（`tx.First(&u, id)` 的文本里根本没有表名），要按 go/types 找出以租户数据实体为模型或目标的读、改、删。
   - 动态的一层是 store 的 GORM 回调，用构建标签对整个测试套件开启（不只 store 包的测试），`make test` 与 CI 都带它。它在语句执行之前检查：读、改、删里每一个租户数据表的引用都带着句柄自己的租户值，而不只是 `WHERE` 之后出现过 `tenant_id`；表从 GORM 的表表达式读，带别名的表、按关联名的 join 与 join 条件里的子查询也在检查之内，读不清的就拒绝；插入的每一行，`tenant_id` 都等于句柄的租户。测试套件至少有一部分跑在非默认租户上，否则所有语句都带着 1，检查看不出租户写错。
   - 不带租户的访问只有三种，只经一个显式的跨租户句柄进行，两层检查只放行这个句柄：
     1. 跨租户视图：名字以 `AcrossTenants` 结尾的方法（决策 9.3）；
     2. 在知道租户之前按凭证找到凭证行本身：按前缀找 API key，按哈希找管理会话、平台令牌与登录票据（含票据的兑换与丢弃）。找到之后读它的账号不在此列，按决策 4 读：凭证带上租户之前读默认租户并计入那个预算，之后读凭证上的租户；
     3. 整台安装的维护与平台流程：启动时的种子（`EnsureAdmin` 数用户、`EnsureDefaultAPIKey` 数 key）、按过期时间的清扫（会话、登录票据），以及调度、对账、网关路由、用量汇总，和平台数据删除时的引用检查（例如删除优先级类时查所有 API key、未完成的批处理与进行中的基准测试，并清掉所有 key 上的引用）。
   - 一张表变成租户数据时，按同样三种把碰它的调用点加进清单。
   - 迁移与内存库的 schema 重放不经句柄，在两层检查之外。
   - 跨租户句柄的调用点在第 1 到第 3 步会增加，所以不是只减不增的预算，而是一份清单：每个调用点连同它属于哪一种写在 `scripts/arch-constraints.md`，清单按文件与所在函数记调用点，不记行号；代码里多出或少了清单上的调用点，检查都失败；新增要在评审里写明理由。
   - 两层都是兜底，不是行级安全，评审仍要看每条新查询。
   - 按租户过滤不能变成全表扫描：租户数据表上带租户的索引以 `tenant_id` 打头，新查询先看 `EXPLAIN QUERY PLAN`。按租户分页或排序的列表要有以 `tenant_id` 打头、后接排序列的索引（`(tenant_id, username)` 这样的唯一键服务不了 `WHERE tenant_id = ? ORDER BY id`；SQLite 的二级索引自带 rowid，所以只按 id 排时单列的 `tenant_id` 索引就够）；网关按（租户、服务名）路由的索引按版本缓存。

6. **`tenant_id` 没有默认值。** 实体写 `gorm:"not null;check:tenant_id > 0"`，不写 `default`：GORM 遇到 `default` 标签会在插入时自己填进 1，忘了写租户的插入就会静默落进默认租户。没有这个标签时，它写进 0，被 `CHECK` 拒绝；不写这一列的插入（原生 `INSERT`、`Omit("tenant_id")`、`Create(map…)`）写进 NULL，被 `NOT NULL` 拒绝。
   - 账号表（`users`、`user_identities`）重建，而不是加列：SQLite 给已有表加 `NOT NULL` 列必须带默认值，升级来的库会留着 `DEFAULT 1`，表定义与新库不一样，忘了写租户的插入在升级来的库里就会静默落进默认租户。重建在迁移的事务里进行，旧行以 `tenant_id = 1` 复制；新库与升级来的库的表定义必须完全相同。重建自增表时要把旧表在 `sqlite_sequence` 里的自增高水位带到新表：只复制行的话，删除过的行的 id 会被重新发出，连同挂在那个 id 上的 API key、平台令牌与用量。
   - `tenant_id` 不建到 `tenants(id)` 的外键：默认租户永不删除，引用不会失效；租户能否删除留给第 3 步（[ADR 0136](0136-tenant-accounts-sign-in-and-compatibility.md) 决策 5：租户只停用不删除，不加外键）。
   - 第 2 步的资源表可能很大，重建还是加列（带 `DEFAULT 1`）在第 2 步逐表决定。留着默认值的表，每一种不写全部列的插入都经辅助函数写出 `tenant_id`，决策 5 的动态检查把它们也算作插入来检查。
   - 历史迁移按当前实体调 `AutoMigrate`：实体有了 `tenant_id` 之后，在已有表上这样做会加一个 SQLite 拒绝的不带默认值的 `NOT NULL` 列，或因为默认值不一致而重建表，升级就停在那次迁移。所以哪一步给某个实体加 `tenant_id`，那一步就把对它在已有表上调 `AutoMigrate` 的历史迁移（含基线）改为只建缺失的表、只加点名的列，并测试从这些迁移之前的版本升级之后的列定义；那一步之后，不再在已有表上对这些实体调 `AutoMigrate`。

7. **落地顺序。**
   1. 第 1 步：账号与外部身份带租户（重建两张账号表、句柄、两层检查，写核心标记 `tenancy`，见 7.4）。
   2. 第 2 步：资源表的归属。把决策 9 里「第 2 步分类」的每个类型分为租户数据或平台数据（[ADR 0099](0099-resource-ownership-classified.md) 决策 1），按 key 的 token 用量与独立存储（`ux.db` 的逐请求记录、`stats.db` 的长期统计、日志与指标）的归属也在这一步定：按行存租户，或者从部署或 key 推出。归属租户的表把唯一键改成带租户的复合键。部署的服务名不唯一，但 `/v1` 按它路由；部署归属租户后，路由按 key 的租户解析。不在三步列表里的新租户数据归入第 2 步。
   3. 第 3 步：会话、凭证与登录带租户，第一个非默认租户可以创建（2026-12-13 修订：没有扩展设定租户容量时只允许默认租户，ADR 0136 决策 11.4）。同时要做两件事，缺一不可：
      - 只按用户名找账号的入口永远解析到默认租户，现有客户端与运维命令不受影响：只给 `username` 与 `password` 的密码登录、`gpuworks reset-password`、启动时建第一个管理员与安装时初始凭据的清理。本地管理员只在默认租户里（决策 3），所以按用户名恢复账号只在默认租户里有意义；别的租户的账号由该租户的管理员重置；
      - 租户的 slug 定下格式与保留名，因为它会出现在路径或域名里；`default` 是保留名，归默认租户。
   4. 旧版本不能在租户改动过的数据上运行。即使只有一个租户，第 1 步之后的账号表也不是更早的版本认识的形状：`tenant_id` 不能为空、没有默认值，更早的版本能启动、能探活，新建账号、连接器建号与链接外部身份却都被 `NOT NULL` 拒绝。有第二个租户之后更糟：比第 1 步更早的版本会把两个租户的同名账号当成一个来服务；第 1、2 步的版本只认默认租户，非默认租户的人登不上，而第 1 步的版本还不分资源的租户，默认租户的人能看到别的租户的资源。回滚时运行的是旧版本，所以拒绝只能靠旧版本里已有的检查。
      - 这个检查已经存在（ADR 0071 决策 16）：从 v26.12.0 起，serve 启动时读持久化的版本标记（`plugin_markers` 与 `pstate_marker`），遇到本构建不认识的核心标记一律算更新，以 `PLUGIN_STATE_TOO_NEW` 拒绝启动；`gpuworks plugin compat` 读同一批标记，供降级前检查。
      - 所以重建账号表的迁移在同一个事务里写核心标记 `tenancy`（版本 1），本构建认识它；建第一个非默认租户的同一个事务把它提到版本 2。标记写下后不再删除、不再降低，即使之后只剩默认租户。从 v26.12.0 起、早于第 1 步的发布遇到任何版本的 `tenancy` 都拒绝启动；第 1、2 步的发布认识版本 1，遇到版本 2 拒绝。旧版本拒绝时报的是插件用语的 `PLUGIN_STATE_TOO_NEW`（标记名 `tenancy`）。
      - 不走 serve 启动路径、直接打开库的命令（`diagnostics`、维护命令、集群恢复与地址激活）从第 3 步起做同样的检查；在那之前的发布里它们不检查，降级只走快照恢复。
      - 快照不含 `ux.db` 与 `stats.db`，恢复主库快照之后，这两个库里可能留着别的租户的记录；而主库的自增序列也退回快照时的值，新建的部署与 key 会重新用上那些 id，旧记录就会挂到默认租户新建的行上。所以这两个库也记下 `tenancy`，到版本 2 时提高它们的 schema 版本（ADR 0136 决策 8.2）：旧版本按已有的 schema 版本检查拒绝打开它们，按回滚文档的步骤移开后从空库开始；新版本启动时，若某个独立库记的 `tenancy` 主库没有，同样拒绝，直到移开那个库。
      - 早于 v26.12.0 的发布不认识任何标记，有第二个租户之后会把两个租户的账号混在一起。所以 `tenancy` 达到版本 2 时，本仓库所有换二进制的路径（`gpuworks upgrade --force` 与控制台的升级）拒绝换到早于 v26.12.0 的发布。
      - 本仓库支持的降级只有恢复升级前的快照（[升级与兼容的「回滚」](../how-to/upgrade-and-compatibility.md#回滚)；迁移只向前，不能只替换旧二进制），所以三步可以在同一个发布里，也可以分在不同发布里。换到 v26.12.0 及以后、不认识这个标记版本的发布，旧版本启动即拒绝，升级命令探活失败后自动回滚。
      - 剩下的风险：本仓库管不到的换二进制方式（改容器镜像的版本、手工或经软件包替换二进制，以及命令不在本仓库的换法）在有第二个租户后换到早于 v26.12.0 的发布，不会被拒绝。有第二个租户之后，降级只能恢复快照，不能换到早于 v26.12.0 的发布。

8. **现在不做的事，以及为什么可以以后再做。** 判断标准是以后能否在不改扩展契约、不迁移冲突数据的前提下补上：

   | 项 | 何时 | 理由 |
   |---|---|---|
   | 账号与外部身份的租户列与复合唯一键 | 第 1 步 | 只有一个租户时不会冲突，任何时候改都一样 |
   | API key 的归属 | 第 2 步 | 只有随机生成的唯一键，没有要改的唯一键；加列时按决策 6 改写历史迁移；租户从用户复制（决策 4）；请求记录与用量见 7.2 |
   | 按 key 的 token 用量、逐请求记录、长期统计、日志与指标的归属 | 第 2 步 | 用量在主库；其余在 `ux.db`、`stats.db` 等独立存储里，不经 Store 的 GORM 连接；按行存租户或从部署、key 推出，检查方式随之定 |
   | 模型、部署的服务名与其他带全局名字的表的归属 | 第 2 步 | 先分类；归属租户的改成复合唯一键，只有一个租户时不会冲突；服务名不唯一，路由按 key 的租户解析 |
   | 会话与凭证带租户、登录前确定租户（按路径或域名） | 第 3 步 | 凭证缺少租户时按默认租户读，兼容 |
   | Host 接口在租户内操作账号 | 第 3 步 | 新增 `host.accounts` 操作，只增不改（ADR 0085「扩展等级」第 7 条）；已有操作在第 3 步之后只作用于默认租户 |
   | 按租户回答功能可用性 | 推后（[ADR 0136](0136-tenant-accounts-sign-in-and-compatibility.md) 决策 9.1 修订，原为第 3 步） | 可用性是整台安装一个答案，对每个租户相同，答案仍然正确；要按租户不同时按 ADR 0084 决策 6 设计成表种类，或由单独的 ADR 决定；不新增判定函数 |
   | 跨租户管理员与租户管理员分开 | 第 3 步 | 需要先有带租户的会话 |
   | 租户的创建、停用与管理接口 | 第 3 步 | 只有一个租户时没有可管理的对象 |
   | 一个租户一个数据库 | 不做，除非有物理隔离的硬要求 | 平台数据必须跨租户，只能是「租户数据分库、平台数据共用」的混合形态，而且是装机时的决定，不是运行期开关；隔离做在 Store 边界后，它只是句柄背后的实现 |

9. **约束从本 ADR 起对所有新代码生效**，与实施进度无关。现有的每个核心实体类型（`internal/server/store` 里 87 个，第 1 步再加上 `Tenant`；`store/zstack/cloud` 里 2 个，加上 `store/pstate` 的推送状态表）都在下面三份清单之一里，清单是封闭的（[ADR 0099](0099-resource-ownership-classified.md) 决策 1 已把「第 2 步分类」的类型分好：`APIKeyDeployment` 与另外 7 个类型成为从父行得出租户的子表，18 个改归平台数据，`ClientRequestClaim` 删除；按类型的现行清单在 `scripts/check_architecture.sh`，`store` 里今天是 88 个类型；下面保留本 ADR 当时的清单）：
   - **租户数据，步骤已定**：`User`、`UserIdentity`（第 1 步）；`APIKey`、`APIKeyDeployment`（第 2 步）；`ManagementSession`、`PlatformToken`、`SignInTicket`（第 3 步）；`MFAFactor`、`TOTPFactor`、`MFAChallenge`（[ADR 0143](0143-multi-factor-sign-in.md)，建表即带租户）；`CardTimeHourly`、`CardTimeDaily`（[ADR 0103](0103-metering-facts.md)，建表即带租户）；`QualityHourly`、`QualityDaily`、`SchedDeploymentHourly`、`SchedDeploymentDaily`（[ADR 0120](0120-member-local-data-in-a-cluster.md) 决策 4.3，建表即带租户）；`AuditEvent`（[ADR 0104](0104-audit-events.md) 决策 1，建表即带租户）。
   - **平台数据**：
     - 节点、硬件与节点上的访问：`Node`、`GPU`、`CardHealthEpisode`、`DeletedNode`、`AgentUpgradeRun`、`AgentUpgradeItem`、`NodeSSHCredential`、`PlatformSSHKey`；
     - 节点所在的集群与云厂商接入：`KubeCluster`、`KubeClusterPool`、`SlurmCluster`、`SlurmGPUNode`、`Provider`、`ProviderInstance`、`ProviderBootstrapToken`、`ProviderSSHHostKey`，以及 `store/zstack/cloud` 的 `CloudHost`、`CloudResourceLease`（ZStack Cloud 云主机的发现快照与云主机上资源的预留，和节点一样由多个租户的部署共用）；
     - 节点挂载的存储与网络：`Storage`、`StorageNode`、`StorageNodeState`、`StorageCacheOperation`、`RetiredCacheDisposition`、`Network`、`NetworkAttachment`、`NetworkTestRun`。它们描述节点上挂的东西（挂载点、网卡、RDMA 网络），和节点一样由多个租户的部署共用，所以留在平台、保留全局名字；租户只通过部署用到它们，部署归属租户之后（第 2 步），一个租户看得到哪些存储与网络，由它的部署决定；
     - 控制面集群与复制：`ClusterIdentity`、`ClusterInvitation`、`ClusterAdmission`、`ActionDrainBarrier`、`ActionGrantReservation`、`ActionGrantRosterRecord`、`ActionGrantRosterMemberRecord`、`ActionRosterDrainBarrier`、`MaterialManifestRecord`、`MaterialRemoteReceipt`、`MaterialReplica`、`OfflineBlobGCClaim`、`CommittedNotification`；
     - 调度策略与整台安装的设置：`PriorityClass`、`Setting`、`AIConfig`；
     - 插件信任、版本标记与推送状态：`PluginFloor`、`PluginMarker`、`PluginRevocation`、`PluginTrustRoot`、`PluginTrustSerial`，以及 `pstate.Models()` 列出的全部推送状态表（扩展推的表种类，如 `node_holds`、`availability`）；
     - 租户本身：`Tenant`（`tenants` 表，第 1 步建立；一行就是一个租户，不属于任何租户）；
     - 迁移记录与已退役的表：`SchemaMigration`、`DataStep`（一次性数据步骤的记录）、`NamespaceMigration`、`Profile`；
     - 复制库里的平台级统计汇总与簿记：`GPUHourly`、`GPUDaily`、`GPUNodeHourly`、`GPUNodeDaily`、`GPUModelHourly`、`GPUModelDaily`、`SchedReasonHourly`、`SchedReasonDaily`、`SchedCardHourly`、`SchedCardDaily`、`StatsRolledDay`、`StatsRollupState`、`StatsLocalImport`（[ADR 0120](0120-member-local-data-in-a-cluster.md) 决策 4.3）。
   - **第 2 步分类，在那之前按租户数据对待**：`Deployment`、`DeploymentNodeRequirement`、`DeletedDeployment`、`Instance`、`InstanceEvent`、`InstanceModelFile`、`LifecycleSchedule`、`Model`、`ModelFile`、`InferenceModel`、`InferenceSpecRow`、`Image`、`ImageNode`、`ImageSeries`、`PullSourceRule`、`PullSourceRuleEndpoint`、`PullSourceRuleRequirement`、`PullProxy`、`PullProxyRequirement`、`SyncGroup`、`SyncGroupRequirement`、`SourceCredential`、`Batch`、`BatchFile`、`BatchMetadata`、`BatchResultSegment`、`BenchmarkRun`、`BenchmarkPoint`、`UsageHourly`、`UsageDaily`、`UsageRolledDay`、`UsageRollupState`、`NoticeRead`、`ClientRequestClaim`、`TerminalSession`（每行记着打开终端的用户，第 2 步决定它跟着用户归租户、还是作为平台的审计记录留在平台、再按调用方限定范围）。
   - 扩展自己的表（`Host.Tables()`、命名空间迁移建的表）不是核心表，不在这三份清单里：它们的归属由拥有它的扩展说明；存租户数据的，按租户 id 存。
   - `settings` 里将来属于租户的那部分（如登录策略）在第 3 步拆出。（[ADR 0136](0136-tenant-accounts-sign-in-and-compatibility.md) 决策 9.2 修订：第 3 步不拆；登录策略在 `server.yaml`，不在 `settings`。）
   1. 新的核心表在实体的 Go 文档注释里用一行写明归属：`// Ownership: tenant.` 或 `// Ownership: platform.`（「第 2 步分类」的类型在分类前写 `// Ownership: tenant.`，与它们在那之前按租户数据对待一致）。[ADR 0099](0099-resource-ownership-classified.md) 决策 2 之后，不存 `tenant_id`、从父行得出租户的子表写 `// Ownership: tenant, from <父类型>.`；两个父行时写 `from P and Q`（两个外键，各到一个父表）或 `from P or Q`（一个外键，父行在两张表之一）。新的核心实体类型同时加进上面的一份清单，在同一个改动里。现有的每个核心实体类型从本 ADR 起都带着这行；预算 `store_entities_without_ownership`（上限 0）按语法树检查 `store`、`store/zstack/cloud` 与 `store/pstate` 里带 GORM 标签的导出类型：没有这行注释、注释与清单不符、不在任何清单里或清单上的名字找不到类型的，各算一个。清单的代码形式在 `scripts/check_architecture.sh`，与这里逐项对应；「第 2 步分类」的类型按 ADR 0099 决策 1 分入存租户的租户数据、租户子表与平台数据三份清单，子表点名的父类型必须在存租户的清单上。租户数据表在它所在的那一步统一加 `tenant_id`；那一步已经实施的，新表建表时就带 `tenant_id`；不在三步列表里的归入第 2 步。
   2. 账号实体（「租户数据，步骤已定」的各个类型）上不新增全局唯一键。预算 `store_global_unique_account_keys` 按语法树计数，只减不增；一个唯一键只有在它的列里有 `tenant_id` 列时才算带租户；随机生成的凭证列按 `Type.Field` 显式豁免（今天是 `APIKey.Prefix`、`PlatformToken.Hash` 与两个 `TokenHash` 主键），新增豁免在评审里写明理由。
   3. 租户数据上新的列表方法：在该表带上 `tenant_id` 的那一步之后，挂在绑定租户的句柄上；在那之前照常写成 Store 方法，不另加租户参数，因为加列的那一步要把这张表的全部查询移到租户辅助函数上，决策 5 的静态预算（上限 0）会找出漏掉的。需要跨租户时，另加名字以 `AcrossTenants` 结尾的方法（如 `ListUsersAcrossTenants`），第 1 步起它走跨租户句柄（决策 5）。store 之外不拿 `*gorm.DB`，已有预算 `store_db_accessor_callers`（0）。
   4. 扩展契约里读写租户数据的操作，范围以调用方为界（它声明的来源 `user_identities.source` 且在一个租户内、它所在的租户或一行），不提供租户数据表的整表全量；分页不改变范围。新的总线主题若携带租户数据，事件带上租户 id，订阅方按租户过滤；`Host.Bus()` 给模块的原始总线不做租户隔离；是否隔离、怎样隔离由第 3 步决定（[ADR 0136](0136-tenant-accounts-sign-in-and-compatibility.md) 决策 9.3：不隔离，事件带租户，订阅方过滤）。平台数据不受此限（例如 `Host.NodeFleet` 与 `Host.NodeInventory` 读整个节点集合）。

## 扩展等级

不适用：本 ADR 不开放任何扩展契约。决策 8 里 Host 接口与功能可用性按租户的两项会新增契约，届时按 ADR 0084 的准则评审。

## 取舍

- **列，而不是映射表**：多一列换来数据库能检查的唯一约束和不需要 join 的谓词；代价是每张租户数据表都要迁移一次。
- **一个数据库，而不是每租户一个**：隔离靠 Store 与检查，而不是物理边界。换来跨租户视图、调度与一次迁移；代价是漏掉的谓词就是越权读，所以决策 5 的两层检查都要有。
- **账号按租户，而不是全局身份**：换来租户之间互不可见、各自完整管理；代价是同一个人有多个账号，以后改成全局身份要合并账号。
- **先定概念与约束，再改表**：现在只付一份 ADR 和一条预算的成本；改表等到它能带来价值的那一步。降级的拒绝用已有的版本标记（v26.12.0 起），不需要提前另做。

## 实施状态

- 决策 9 的四条约束已生效：第 1 条由预算 `store_entities_without_ownership`（0）检查，第 2 条由预算 `store_global_unique_account_keys` 计数（初值 3，第 1 步后为 0），第 3 条中「store 之外不拿 `*gorm.DB`」由已有预算 `store_db_accessor_callers`（0）计数，其余由评审执行。
- 第 1 步已实施：账号表重建、核心标记 `tenancy` 版本 1、租户句柄 `Store.InTenant` 与跨租户句柄；决策 5 的静态一层是预算 `store_tenant_tables_outside_handles`（0），动态一层的构建标签是 `tenantguard`（见[测试](../dev/testing.md)）。
- 第 3 步部分实施（凭证带租户、7.4 的三条检查，2026-12-08；租户的建与改随 ADR 0136 决策 11 实施，2026-12-10，2026-12-13 修订），其余见 [ADR 0136](0136-tenant-accounts-sign-in-and-compatibility.md)；没有扩展设定租户容量时不能新建租户，已有的租户不受影响。
- 第 2 步的实施记在 [ADR 0099](0099-resource-ownership-classified.md) 的实施状态里。
