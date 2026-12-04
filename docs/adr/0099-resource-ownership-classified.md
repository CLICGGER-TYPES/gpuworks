# ADR 0099: 第 2 步：资源表的归属分类，子表从父行得出租户

日期：2026-12-02 · 状态：已接受，第 1、2、7 步已实施，其余尚未实施（细化 [ADR 0094](0094-tenant-as-ownership-scope.md) 决策 7.2 与决策 9 的「第 2 步分类」清单；修订其决策 1，让子表从父行得出租户，并修订决策 6 里第 2 步要改写的历史迁移清单；[ADR 0100](0100-account-and-tenant-states.md) 与 [ADR 0103](0103-metering-facts.md) 依赖本 ADR 的 key 与部署归属，[ADR 0101](0101-action-authorization.md) 定谁能写平台数据，[ADR 0102](0102-count-limits-and-resource-scope.md) 定租户能用目录里的哪些条目）

## 背景

ADR 0094 第 1 步让账号与外部身份带上了租户，把 34 个资源类型留给第 2 步分类：在那之前它们都写 `// Ownership: tenant.`，列在 `scripts/check_architecture.sh` 的 `ownership_tenant` 里，再加上「步骤已定」的 `APIKey`、`APIKeyDeployment`。分类要看代码里这些表实际怎样被用：

- 部署没有属主列。服务名不是唯一键，但新建部署时 `servedNameFree`（`store/deployment_requirements.go`）拒绝已被占用的名字（`SERVED_NAME_IN_USE`，参数里带着占用者的名字）；网关的路由表把所有部署按服务名分组（`proxy/route_table.go` 的 `byName`），找不到时回退到 `Store.DeploymentsByServedName`，批处理用 `DeploymentsServingName`。
- 模型权重在物理上共享：目录由 `ModelArtifactPath`（`store/model_path.go`）从来源、来源 id、revision 与子目录算出，共享存储上同一路径只能有一个模型（`idx_mf_shared_path`、`sharedModelPathConflict`），模型本身按 `idx_model_source_id_casefold` 全局唯一。
- `InstanceEvent` 是最大的表：`store/event_retention.go` 记着 100 万行约 600 MB 时，按时间一条语句删掉一半要占住唯一的写连接 47 秒。事件比实例与部署活得久（迁移 87 的说明），按 `deployment_id`、`instance_uuid` 读。
- `ClientRequestClaim` 没有迁移建它，也没有调用方。
- `ux.db`、`stats.db`、`logs.db`、`metrics.db` 不经 Store 的 GORM 连接，行上记的是部署、实例、key 与账号的 id。

ADR 0094 决策 1 要求每一行租户数据都存 `tenant_id`。照字面做，`InstanceEvent`、`DeploymentNodeRequirement` 这些只跟着父行存在的表都要存一个能从父行推出的事实，最大的那张还要在迁移的事务里重建。

## 决策

1. **分类。** 「存」指行上有 `tenant_id` 列；「从父行」指不加列，租户取父行的；租户数据之外都是平台数据。

   | 类型 | 归属 | 理由 |
   |---|---|---|
   | `Deployment` | 租户，存；另存属主账号 `owner_account_id`（决策 3：建它或克隆它的账号） | 根：调度、网关路由与列表都按它过滤 |
   | `DeletedDeployment` | 租户，存；删除部署的事务里从部署复制 | 部署删掉之后，用量、事件与独立存储里的历史靠它认租户 |
   | `Instance` | 租户，存；从部署复制，动态检查核对两者相等，与 `LinkIdentity` 从用户复制同理 | 小（规模目标约 3000 个活的），调度、网关与 ADR 0102 的计数按租户、按节点过滤，按 uuid 读时不必 join；属主账号取部署的，不加列 |
   | `APIKey` | 租户，存；从用户复制，没有用户的 `default` key 属于默认租户 | ADR 0094 决策 4 |
   | `Batch`、`BatchFile` | 租户，存 | 属主可能是 key（`api_key_id`），也可能是账号（`user_id`，0 表示没有），没有唯一的父行；创建者记在 `user_id` |
   | `BenchmarkRun` | 租户，存；从创建者复制 | 外部目标（`BaseURL`）没有部署；创建者记在 `created_by` |
   | `UsageHourly`、`UsageDaily` | 租户，存；主键加上 `tenant_id` | 计量行比 key、账号与部署都活得久（保留 31 天与 400 天）；租户是请求时的租户（ADR 0103） |
   | `DeploymentNodeRequirement`、`LifecycleSchedule` | 租户，从部署 | 与部署同删（`deleteDeploymentTx`） |
   | `InstanceEvent` | 租户，从部署；部署删掉之后从 `DeletedDeployment` | 最大的表，不重建 |
   | `InstanceModelFile` | 租户，从实例 | 与实例同删（`deleteInstanceRecords`） |
   | `BenchmarkPoint` | 租户，从基准测试 | 跟着 `run_id` |
   | `BatchMetadata` | 租户，从批处理 | 跟着 `batch_id` |
   | `APIKeyDeployment` | 租户，从两个父行：key（`api_key_id`）与部署（`deployment_id`）；写范围时核对部署的租户等于 key 的 | 主键是（key、部署），两个父行同属一个租户；删部署时按 `deployment_id` 删它（`store/apikey_scope.go` 的 `dropDeploymentGrants`） |
   | `NoticeRead` | 租户，从账号 | 跟着 `user_id` |
   | `Model`、`ModelFile` | 平台 | 所有租户共用的平台目录：权重在物理上共享，按租户各一行要么撞上 `idx_mf_shared_path`，要么下载两次；租户能部署目录里的哪些条目由 ADR 0102 的资源范围决定 |
   | `InferenceModel`、`InferenceSpecRow` | 平台 | 推理目录，`model_id`、（`model_id`、`source`、`name`）全局唯一；`source = user` 的自定义模板暂时也在其中，租户私有的模板以后单独决定 |
   | `ImageSeries`、`Image`、`ImageNode` | 平台 | 节点上拉好的一个镜像服务所有租户；系列名与 `image_ref` 全局唯一 |
   | `PullSourceRule`（及 `Endpoint`、`Requirement`）、`PullProxy`（及 `Requirement`）、`SyncGroup`（及 `Requirement`）、`SourceCredential` | 平台 | 节点怎样拉取：按节点标签选择，凭据按 host 唯一；与存储、网络同类（ADR 0094 决策 9） |
   | `UsageRolledDay`、`UsageRollupState` | 平台 | 汇总的簿记（哪天已汇总、实时累计从何时开始），整台安装一个答案；现有的 `// Ownership: tenant.` 改正 |
   | `TerminalSession` | 平台 | 节点访问的审计记录：开终端与读记录都只给管理员（`api.go` 的 `managementAdmin`），行上记着用户名，账号没了也读得懂 |

   - `ClientRequestClaim` 从清单里去掉，类型与 `ErrClientRequestOperationMismatch` 删除。`cluster/maintenance_checkpoint_schema.go` 里的 `client_request_claims` 是冷维护检查点线上格式（版本 1、schema 136）的表清单，是字符串，不引用这个类型；那份清单本来就列着今天已不存在的表（如 `legacy_jobs`），保持不变。
   - 之后的清单：租户数据 22 个（第 1、3 步的 5 个，存列的 9 个，从父行的 8 个），平台数据 85 个（今天平台清单上的 67 个，加上改归平台的 18 个），合起来 107 个，比今天四份清单上的 108 个少了删掉的那一个。从父行的类型写 `// Ownership: tenant, from <父类型>.`（如 `// Ownership: tenant, from Deployment.`），`scripts/check_architecture.sh` 为它们另列一份清单，预算 `store_entities_without_ownership`（0）同样核对父类型。

2. **子表可以从父行得出租户（修订 ADR 0094 决策 1）。** 只有同时满足下面三条才可以：
   1. 父行是租户数据，且租户永不改变。部署不在租户之间移动，要换租户就删了重建；部署删掉之后，`DeletedDeployment` 带着它的租户，所以比部署活得久的事件仍有父行可查。
   2. 子表上的每条语句都经租户句柄的方法发出，这个方法先在租户内读出父行，或者带着句柄刚读出的父行 id（例如 `deleteDeploymentTx` 删子表时用的部署 id）。
   3. 两层检查都覆盖子表。静态的一层：`store_tenant_tables_outside_handles` 把子表也算进去，数不经句柄方法的语句。动态的一层：store 在 `tenantOwnedTables` 旁边记一份子表到父表的映射（子表、外键列、父表；`instance_events` 的父表是 `deployments` 与 `deleted_deployments`；`api_key_deployments` 有两个外键，经 `api_key_id` 到 `api_keys`、经 `deployment_id` 到 `deployments`）。租户句柄标记的语句落在子表上时，`WHERE` 顶层必须有外键列的 `= ?` 或 `IN ?`，或者有到父表的子查询、join，并且其中带着 `父表.tenant_id = ?` 与句柄的租户；检查再用自己的、不受检查的语句读出点名的父行，有一个不属于句柄的租户就拒绝，所以不是句柄读出来的 id（别的租户的 id）过不去。插入同样核对新行的父行。子表上的原生 SQL（`instance_timeline.go` 的窗口查询）只允许在绑定了父行 id 的句柄方法里，检查按绑定的 id 核对；否则像今天一样拒绝。`api_key_deployments` 有两个父表：经 `api_key_id` 到 `api_keys`，经 `deployment_id` 到 `deployments`（`store/apikey_scope.go` 里 `dropDeploymentGrants` 按部署删，`APIKeyGrants` join `deployments` 读）。语句按哪个外键过滤，检查就读出那个父行核对；join 到哪个父表，就要求那个父表带租户谓词；插入时两个父行都核对。

   - 把租户存到子表上违反仓库的持久化规则：它能从父行推出。`instance_events` 要么在迁移事务里重建约 600 MB、占住唯一的写连接，要么带 `DEFAULT 1` 加列，留下 ADR 0094 决策 6 要避免的默认值。子表的读本来就带着父行 id，按租户过滤不多一次查询。
   - 事件的写入方一律带部署。查过的写入方：`AddInstanceEventCode` 从实例行复制 `deployment_id`（`store/deploy.go`；调用方有 `store/instance_transitions.go`、`store/instance_runtime_failure.go`），直接调 `addEventTo` 的也从实例行或部署 id 填它（`store/residency_events.go` 的 `recordInstanceRemoved`、`store/deploy.go` 的 `createInstance` 与睡眠回滚、`store/deployment_priority.go`）；`AddDeploymentEventCode`（`store/deploy.go`）遇到部署 id 0 直接返回，controller 的调度与故障转移事件（`controller/units.go`、`controller/node_failover.go`）、存储事件（`store/storage_events.go`）与运维事件（`api/operator_events.go`）都经它按部署写；成批建实例的 `CreateInstances`（`store/instance_create.go`，由 `controller/unit_launch.go` 的 `persistGeneration` 调）同样从实例复制。没有写入方写节点级事件，调度结果在实例出现之前也记在部署上。会写出 0 的只有两个没有生产调用方的方法：`Store.AddInstanceEvent`（只给实例 id）与 `SchedulingTx.RecordUnschedulable`（部署 id 不检查），两个方法删除。写入方的签名带上部署的租户（或部署本身）：调用方手里本来就有部署行或实例行（实例存着租户），写一条事件不多一次读；`AddDeploymentEventCode` 今天只收部署 id，改为同时收租户。第 2 步起写入方必须带部署：事件经部署所在租户的句柄插入，动态检查按子表规则读出父行，部署 id 0 没有父行，被拒绝。
   - 已有的 `deployment_id` 为 0 的行（迁移 87 回填时实例已不在、补不回部署的历史行）是平台事件，不属于任何租户，只经平台管理员的跨租户视图读，随保留期删掉。
   - 句柄方法从此跑在逐事件、逐上报的路径上（事件插入、实例状态更新、用量写出），所以 `markTenant`、`markAcrossTenants` 移进带 `tenantguard` 标签的文件，没有标签的构建里什么都不做，生产语句不多一次分配。

3. **存列的表按 ADR 0094 决策 6 迁移。** 9 张表都重建，不加列：`tenant_id` 为 `NOT NULL`、带 `CHECK (tenant_id > 0)`、没有默认值，旧行以 `tenant_id = 1` 复制，带自增的表（`deployments`、`instances`、`api_keys`、`benchmark_runs`）把 `sqlite_sequence` 的高水位带过去。`usage_hourly` 的主键变为（`hour_ms`、`tenant_id`、`api_key_id`、`user_id`、`deployment_id`、`source`），`usage_daily` 同样以 `day` 打头；主键是写出时 `ON CONFLICT` 的目标（`addUsageTx`、`RollupUsageDay`），租户在键里，一行就永远不会把两个租户的用量加在一起，即使快照恢复后 key 的 id 被重新发出（ADR 0094 决策 7.4）。主键本来就变，SQLite 只能重建。
   - 对这些实体在已有表上调 `AutoMigrate` 的历史迁移，改为按冻结的形状只建缺失的表、只加点名的列：`Deployment` 10 处（基线、`migrations.go` 8 处、`migration_legacy_schema.go` 1 处），`Instance` 7 处（基线与 `migrations.go` 6 处），`APIKey` 1 处（基线），`BenchmarkRun` 4 处（`migrations.go`），`Batch`、`BatchFile` 各 1 处（迁移 187），`UsageHourly`、`UsageDaily`、`DeletedDeployment` 各 1 处（迁移 170）。只经 `Migrator().AddColumn` 加点名列的迁移（如 `migration_api_key_revoked.go`）不用改。`Model`、`ModelFile`、`Image` 与 `APIKeyDeployment`（迁移 193）不加列，所以不改写，ADR 0094 决策 6 第 2 步的清单相应缩小。
   - 部署另存属主账号 `owner_account_id`：建部署的账号，创建时从调用方复制（`api/deployments_usecase.go` 调 `deployment.Service.Create`，会话与平台令牌都点名一个账号）。克隆（`POST /api/v1/deployments/{id}/clone`）今天在处理器里复制行（`api/deployments.go` 的 `cloneDeployment` 调 `CreateDeploymentWithRequirements`），绕过 `deployment.Service.Create`；实施状态第 3 步（部署那一组）把它改成 `deployment` 包里与创建并列的用例，克隆的属主是调用方，不是原部署的属主：否则一个账号能把自己的克隆记到别的账号的上限与计量上，克隆一个迁移之前的部署（属主 0）还能躲开账号的上限。之后只有租户内由管理员明确转移才改属主；第 2 步没有转移的路由。它是无法推出的事实：今天部署不记谁建的。它必须是同一租户的账号，由动态检查核对，与外部身份的链接核对用户的租户同理；账号不会被删除，只会停用，所以属主一直读得到。迁移之前已有的部署记 0（没有记下属主），只归到租户，不算在任何账号上；列为 `NOT NULL`、没有默认值，但不带 `CHECK (owner_account_id > 0)`：旧行正当地是 0，而 GORM 给没赋值的 uint 写进 0（ADR 0094 决策 6），所以列本身拦不住忘了写属主的插入。拦它的是检查：动态检查（`tenantguard`）拒绝插入 `owner_account_id` 为 0 的部署，只有这一步的迁移给旧行写 0；静态的一层另数在 `deployment` 包的创建与克隆用例之外插入 `Deployment` 的地方，上限 0。它只用于计数上限（ADR 0102）与计量（ADR 0103）的归属，不决定可见性：租户之内每个账号仍看得到租户的全部行，ADR 0101 给的是按账号的动作集合，不是按对象的所有权。实例的账号取部署的，不加列；批处理的创建者在 `user_id`，基准测试的在 `created_by`。
   - 唯一键：这 9 张表除了随机生成的列，都没有全局唯一的文本键。`Instance.UUID`、`APIKey.Prefix`、`Batch.ID` 与 `BatchFile.ID`（`batch/service.go` 的 `randomID`，结果文件的 id 由批处理 id 哈希得出）按 ADR 0094 决策 9.2 的方式按 `Type.Field` 豁免；预算 `store_global_unique_account_keys`（0）的类型清单加上这 9 张表。代码里的唯一检查也收进租户：`servedNameFree` 只看本租户的部署，`SERVED_NAME_IN_USE` 不会说出别的租户的部署名。
   - 索引按 ADR 0094 决策 5：按整个租户列出或计数的读，加以 `tenant_id` 打头、后接排序列的索引（如 `deployments (tenant_id, served_name)`，`usage_hourly (tenant_id, hour_ms)`，`usage_daily (tenant_id, day)`，`batches (tenant_id, created_at, id)`）。已按账号或 key 过滤的索引（`idx_batches_user_created`、`idx_usage_hourly_key`）不变：账号与 key 本身只属于一个租户。按账号计数（ADR 0102）的读另加 `deployments (tenant_id, owner_account_id)`、`api_keys (tenant_id, user_id)` 与 `batches (tenant_id, user_id)`。跨租户视图仍用原来的有序索引。

4. **网关按 key 的租户路由。**
   - `APIKeyIdentity` 加上 `TenantID`，随 key 一起读出、一起缓存。按前缀找 key 是跨租户句柄的（b）类；找到之后按 key 的租户读它的账号，`store_credential_owner_reads` 从 6 降到 5，`apiKeyOwnerRefused` 不再经跨租户句柄。
   - 一把 key 只能用它的租户的部署：`scope.Allows` 之外再要求部署的租户等于 key 的。所以 key 的租户总等于它用到的部署的租户：受限 key 的范围在写入时核对（决策 1 的 `APIKeyDeployment`），不受限的 key 经路由表只看得到本租户的部署；用量行的租户因此没有两个来源要取舍。今天不受限的 key 不把身份放进请求（`proxy/key_scope.go` 的 `withKeyScope`，nil 表示全部）；第 2 步起每个请求都带租户：key 的租户，试验场是登录账号的租户，管理员开放的免 key 网关是默认租户。
   - 路由表的分组键改为（租户、服务名），仍从跨租户的 `RoutingDeployments`、`RoutingInstances`（`store/list_joins.go`）每个版本建一次快照，请求路径上只多比一个整数。`DeploymentsByServedName` 与 `DeploymentsServingName` 带上租户。`/v1/models` 只列 key 的租户的名字。别的租户的服务名对这把 key 来说不存在，答 `MODEL_NOT_FOUND`；`MODEL_ACCESS_DENIED` 只留给本租户内、key 范围之外的部署。
   - 用量的累加键（`rollup.UsageKey`）带上请求的租户。
   - 只有默认租户时，每把 key、每个部署都在租户 1，答案与今天相同。

5. **独立存储第 2 步不加列。** `ux.db`、`stats.db`、`logs.db`、`metrics.db` 的行，归属从部署、实例或 key 推出：部署的租户读 `deployments`，删掉的读 `deleted_deployments`；`ux.db` 的逐请求记录另有 key 与账号；`logs.db` 的实例日志按实例（实例行，实例删掉之后是记着这个 uuid 与部署的事件），`metrics.db` 按序列的 `deployment`、`instance` 标签。节点、卡与卡型的表（`gpu_hourly`、`gpu_capacity_*`、`sched_card_*`、`sched_reason_*`）、节点日志与节点、卡的序列是平台数据。
   - 按租户读时，租户句柄给出这个租户的部署 id（含删掉的）与 key id，类型由 store 定义、只有句柄能构造；这些存储里按租户回答的读方法只收这个类型，按 `deployment_id IN` 过滤，现有以 `deployment_id` 打头的索引服务它。它们不经 GORM，决策 5 的动态检查管不到，由类型兜底：手写的 id 列表到不了按租户的读方法。读整台安装的方法名以 `AcrossTenants` 结尾，列进跨租户句柄的清单。
   - 不加列的理由：这些库不在快照里，可以整体丢弃重建（ADR 0055 决策 5），给它们改表的成本换不来别的保障；快照恢复后 id 重发的风险由 ADR 0094 决策 7.4 第 3 步给它们写的 `tenancy` 标记处理。

6. **第 2 步新增的跨租户调用点与改到租户句柄的接口。** 下面这些必须看所有租户，属于（c）类，逐个按文件与函数写进 `scripts/arch-constraints.md`：
   - 网关路由表：`store/list_joins.go` 的 `RoutingDeployments`、`RoutingInstances`（`proxy/route_table.go`）；
   - 卡的占用与规划：`planning/cards.go`（`HeldGPUs`）、`planning/fleet_cards.go`（`FleetCards`、`FleetAllocations`，读 `store/fleet_ledger.go` 的 `LiveInstances` 与 `ListDeployments`），卡不分租户地被占用；
   - 调度：`store/deploy.go` 的 `InstancesForNode`（`planning`、`agentupgrade/drain.go`），以及 `controller/unit_launch.go` 的 `persistGeneration` 读部署、建实例的路径。`store/scheduling.go` 的 `WithSchedulingTx` 今天没有生产调用方，ADR 0103 给它一个（卡时写出，靠它的调度代数检查挡住过期的 leader，同一分钟不记两次）；它保留，`SchedulingTx` 上留下的 `InstancesForNode`、`InstancesForDeployment` 与 `GetDeployment` 是（c）类调用点，它写到的每张租户数据表都经该行所在租户的句柄写，跨租户句柄不插入；
   - controller 的观察与收敛：`store/observation.go` 的 `DeploymentsForObservation`、`RewriteObservations`，`store/deployment_settle.go` 的 `DeploymentSettleFacts`，以及 agent 上报更新实例行；
   - agent 升级：`agentupgrade/slots.go` 经 `store/deployments_on_nodes.go` 的 `DeploymentsOnNodes`；
   - 保留期与删除：`DeleteEventsBefore`（`store/event_retention.go`）、`RetainUsage`（`store/usage_stats.go`）、`UnfinishedBatches` 与 `DeleteBatchOutputsBefore`（`store/batches.go`）、`DeleteNoticeReadsExcept`（`store/notice_reads.go`）；平台数据删除时的引用检查：`store/node_delete.go`（`nodeReferences`、`DeleteNodeAndDeployments`）、`store/model_delete.go`（`modelReferences`、`DeleteModel`）；`Host.NodeFleetWork` 的每节点实例计数（`store/node_work.go`，可恢复实例要读的部署与实例在 `store/node_work_recovery.go` 的 `readRecoveryRows`）；
   - 基准测试的冲突检查（`api/benchmark_conflict.go`）读所有租户进行中的运行；与别的租户的运行冲突时，拒绝里不带那次运行的 id 与名字。

   平台流程写租户数据时（调度建实例、写调度事件），用读出的部署的租户打开租户句柄写，跨租户句柄仍不插入。计量的写出也照这条，没有例外：ADR 0103 把一次写出的行按租户分组，在同一个事务里经各租户的句柄写（句柄只是语句上的标记，不是另一个连接）；按天汇总（`RollupUsageDay`）同样按租户经句柄写。今天把整张租户数据表返回给任何登录用户的接口改到租户句柄上：部署列表（`api/deployments_list.go` 的 `listRows`）、基准测试列表（`api/benchmarks.go`）、试验场的模型（`api/playground.go`），以及实例、事件、批处理（`BatchCaller.All` 变为整个租户）与用量分析（`GET /api/v1/analytics/key-usage`）。接口取调用方的租户只经 `api` 包里一个从请求得出租户的函数；会话在第 3 步才带租户，在那之前它答默认租户，`store_default_tenant_uses` 不因第 2 步增加。网关与批处理已经有 key 的租户。

7. **平台目录照旧共享；第 2 步不改租户标记。**
   - 每个租户照今天这样读模型、镜像与模板。平台数据的写：非默认租户里只有平台管理员能写（ADR 0101 的角色上限），默认租户的成员保持今天的权限。租户能部署目录里的哪些条目由 ADR 0102 的资源范围决定，没有这张表时一切照旧。
   - 删除平台数据时的引用检查（`DeleteModel`、`DeleteNodeAndDeployments`）仍读所有租户（（c）类）。拒绝里只点名调用方租户的部署，别的租户的部署只给个数，参数 `other_tenants`；连同空闲部署一起删的选项，只有引用它的部署全在调用方的租户里、或调用方是平台管理员时才删，否则整个删除被拒绝。第 3 步之前所有部署都在默认租户里，行为不变。
   - 建部署会写平台目录：按模板建部署时，`deployment/templates.go` 与 `deployment/template_artifacts.go` 调 `UpsertModel`，登记模板的权重模型。登记它算 `deployments.create` 的一部分：这样建出的目录行是平台数据，所有租户共用；审计事件把它记作第二个对象（事件写到哪里见 [ADR 0104](0104-audit-events.md) 决策 2）。所以非默认租户只能经模板往目录里加条目，从不经 `models.create`。
   - 核心标记 `tenancy` 保持版本 1。早于第 1 步的发布已经被它拒绝；第 1 步的发布认识版本 1，能在第 2 步的数据上启动，但那时只有默认租户，读不到别的租户的数据，而它往重建过的表里插入时不写 `tenant_id`，被 `NOT NULL` 拒绝，失败看得见，不会写错，与 ADR 0094 决策 7.4 对第 1 步接受的情形相同。降级仍只走快照恢复。第 3 步建第一个非默认租户时提到版本 2。

## 扩展等级

现在的等级：L1。归属是一处定义：实体的归属注释、`scripts/check_architecture.sh` 里的封闭清单与 store 里的子表映射，由预算守住。目标等级：L1，不开放。

1. 已经是 L1 了吗？本 ADR 之后是：每个核心类型只在一份清单里，子表的父行只在一处映射里。
2. 变化来自外部吗？不。核心表归谁不因站点或发布者而不同，停在 L1。
3. 判断在热路径上吗？是：网关路由、调度与放置。所以按租户过滤只在核心的快照与句柄里，不交给扩展。
4. 会在 GPU 容器或宿主上执行代码、授予设备吗？不会。
5. 要真机验证吗？不要。
6. 对没有扩展的 server 有用、或至少行为不变吗？是：只有默认租户时，每个答案与今天相同。
7. 愿意承担契约成本吗？不新增契约。`Host.NodeFleet`、`NodeInventory`、`NodeFleetWork` 读的是平台事实，不变；扩展自己的表按部署 id 记行的，归属由扩展说明（ADR 0094 决策 9），可以照决策 2 从部署得出。

## 取舍

- **子表从父行得出，而不是每张表存列**：换来不重建最大的表、不存能推出的事实；代价是检查要认识父子关系，读子表的方法要先在租户内读出父行或拿着父行 id。
- **`Instance` 存列，而不是从部署得出**：它小、重建便宜，又是调度、网关和计数按租户与节点过滤的表；代价是一个复制的事实，由动态检查核对与部署相等，与 `user_identities.tenant_id` 相同。
- **模型归平台，而不是归租户**：换来同一份权重只下载一次、只占一个目录；代价是一个租户看得见目录里所有的模型，限定谁能部署哪些交给 ADR 0102 的资源范围。租户私有的模型要另算路径并重复下载，到有需要时再决定。
- **自定义模板暂归平台**：今天的模板保持全局唯一，不必改唯一键；代价是一个租户写的模板别的租户也看得见，在租户私有模板单独决定之前，非默认租户里只有平台管理员能写它。
- **部署存属主账号，而不是从别处推出**：账号的上限要有归属，而部署今天不记谁建的，推不出来；代价是一列和创建、克隆时的复制，旧部署没有属主，只归到租户。
- **独立存储不加列**：换来不迁移可以丢弃的库；代价是按租户读时带一组部署 id，按租户的统计读多一个 `IN` 列表。
- **终端会话归平台**：它是节点访问的审计，节点是平台数据；代价是租户管理员看不到自己成员开过的终端，而今天开终端本来就只有管理员能做。

## 实施状态

第 1、2 步与第 7 步已实施，第 3 至 6 步尚未实施。

- 第 1 步：改归平台的 18 个类型写 `// Ownership: platform.`；8 个子表写 `// Ownership: tenant, from <父类型>.`，两个父行时 `APIKeyDeployment` 写 `from APIKey and Deployment`（两个外键，各到一个父表），`InstanceEvent` 写 `from Deployment or DeletedDeployment`（一个外键，父行在两张表之一）。`scripts/check_architecture.sh` 里 `store` 的清单分为 `ownership_tenant`（存租户的，14 个）、`ownership_tenant_child`（子表，8 个）与 `ownership_platform`（66 个）；`structcount -measure ownership` 认识子表的写法，并核对点名的父类型是本包里在 `ownership_tenant` 上的实体。`ClientRequestClaim` 与 `ErrClientRequestOperationMismatch` 已删除。
- 第 2 步：子表到父表的映射是 `store/entities_tenant.go` 的 `tenantChildTables`（子表、外键列与它可指向的父表；一个外键可以有几张父表，一个子表可以有两个外键），启动时核对父表都在 `tenantOwnedTables` 上；今天它是空的。动态检查（`tenant_guard_child.go`，`tenantguard` 标签）对子表上的语句要求 `WHERE` 顶层、不在 OR 之下有外键列的 `= ?` 或 `IN ?`（也认结构体与 map 条件），或者带父表租户谓词、只选出父表 id 的子查询，或者 `JOIN <父表> ON <父表>.id = <子表>.<外键>` 加上 `<父表>.tenant_id = ?`；按 id 点名的父行由检查自己的语句读出，缺失或属于别的租户都拒绝。插入核对每一行每个外键的父行，改到外键的更新核对新的父行；子表上的原生 SQL 只在句柄方法用 `markParentIDs` 绑定了过滤子表的那一个条件（外键列的 `= ?` 或 `IN ?`，照语句里的写法）与这个条件可取的父行 id 时放行：语句里每一处读子表（`FROM`、`JOIN`、`UPDATE` 之后）的同一层 `WHERE` 顶层都以 AND 带着这个条件、旁边没有 OR，条件占位符上的参数都在绑定的 id 里，绑定的父行由检查读出核对；同一层 `WHERE` 只管它自己那一臂（到 `UNION`、`EXCEPT`、`INTERSECT` 为止），两处读子表不能共用一个 `WHERE`，绑定的条件不带别名，`WHERE` 顶层不能有 `BETWEEN` 或 `CASE`（它们的 AND 不连接两个条件）；关键字只在引号之外认，引号里的名字不算；`deployment_id = ? OR …`、取反的外键、`INSERT`、设置外键的 `UPDATE`、多条语句（`;`）与编号或具名的参数（`?2`、`$1`、`:x`、`@x`）都被拒绝（`tenant_guard_raw.go`）。`WHERE` 里与租户或父行谓词并列的条件，连同 GORM 原样写进去的参数（表达式、原生子查询、名字、切片的每个元素、具名表达式的 map 与结构体的值），都不能在顶层写出 OR、提前闭合括号、留下没闭合的引号或注释掉后面的条件；写进去的名字只能是普通的名字，检查读不懂的参数与子句一律拒绝（`tenant_guard_where.go`）。插入与更新写进去的值同样不能注释掉、结束或带走后面的 `WHERE`，写的列只能是普通的名字；冲突时更新的插入（`ON CONFLICT … DO UPDATE`）只在冲突目标含 `tenant_id`（子表：含每个外键列）时放行，冲突时只能把这些列设为插入行的值，`DO NOTHING` 照旧；租户数据表与子表上不许 `OR REPLACE`，`INSERT`、`UPDATE` 子句不许写到语句之外的表；租户句柄的更新不改行的租户，map 的键不分大小写地核对（`tenant_guard_writes.go`）。子表与租户数据表在语句的任何一处（选出的列、`FROM`、`GROUP BY`、`HAVING`、`ORDER BY`、`RETURNING`、插入与更新写进去的值）与任意深的子查询里出现都被找出。标记只收还没开始写语句的 db（store 的 db、事务或另一个标记），带标签的构建遇到别的 db 直接 panic，两种构建的行为因此相同。`markTenant`、`markAcrossTenants`、`markParentIDs` 在没有标签的构建里原样返回、不分配（`tenant_guard_off_test.go`，只在不带标签时运行）。静态的一层：`scripts/check_architecture.sh` 的 `tenant_handle_child_tables`、`tenant_handle_child_types` 与 `tenant_handle_child_helpers`，`structcount -measure tenantqueries -child` 只认子表辅助函数；今天三者都是空的。检查与度量都只用测试里的夹具表验证（`tenant_guard_child_test.go` 的 `fixture_events`、`fixture_grants`，`scripts/structcount/testdata/tenantqueries/children.go`）。
- 第 3 步接入子表时，跨租户句柄在子表上的原生 SQL 不经 `markParentIDs`：它属于（c）类，按 `scripts/arch-constraints.md` 的清单放行，和今天跨租户句柄在租户数据表上的语句一样，不要求父行谓词。例如 `store/event_retention.go` 的 `DeleteEventsBefore`（经 `deleteEventsOlderThan` 按 `created_at` 成批删 `instance_events`）在那一组的提交里改为经跨租户句柄执行，并作为（c）类写进清单；它的原生 `DELETE` 留在被两层静态检查跳过的句柄文件之外时，算进 `store_tenant_tables_outside_handles`，所以要么移进跨租户句柄的方法，要么由跨租户句柄发出、并由文本度量按清单排除，具体在那一组定。
- 第 7 步：`CONTEXT.md` 的「租户数据」「平台数据」与「租户子表」已随第 1 步更新。

顺序：

1. 分类落到代码：改归平台的 18 个类型（含 `UsageRolledDay`、`UsageRollupState`）的注释改为 `// Ownership: platform.`，子表写 `// Ownership: tenant, from <父类型>.`；`scripts/check_architecture.sh` 分成三份清单，`store_entities_without_ownership` 保持 0；删除 `ClientRequestClaim`。同一改动给 `CLAUDE.md`「为租户留门」第（1）条与 ADR 0094 决策 9.1 补上子表的写法。不改 schema。
2. 子表与检查的框架，只用测试里的夹具表验证：子表到父表的映射（可以有两个父表）；动态检查认识父行 id 与到父表的子查询、join，并读出父行核对；`markTenant`、`markAcrossTenants` 在没有 `tenantguard` 标签时不做任何事。这一步不把真实的表加进 `store_tenant_tables_outside_handles` 或动态检查的清单：那时它们还没有列，也没有句柄方法，加进去检查就会失败。检查自己的测试：子表语句没有父行谓词被拒绝，点名别的租户的父行被拒绝，带父表租户谓词的子查询放行，原生 SQL 按绑定的 id 核对，两个父表的子表按各自的外键核对。
3. 逐组迁到租户：每组在一个能单独落地的提交里加列（或登记为子表）、改写历史迁移、加句柄方法、移走全部查询，并在同一个提交里把这些表加进 `store_tenant_tables_outside_handles`（0）与动态检查的清单、把跨租户调用点写进清单。顺序：部署、`DeletedDeployment`、实例与它们的子表（同时加 `owner_account_id`、克隆改为用例、`servedNameFree` 收进租户、删掉的两个事件写入方）；API key 与 `APIKeyDeployment`（`store_credential_owner_reads` 降到 5，随第 5 条的网关一起）；批处理与 `BatchMetadata`；基准测试与它的点；用量；`NoticeRead`。重建的表每组一个迁移，测试：结果 schema、重复打开幂等、注入中途失败时 schema 与标记同一事务回滚、自增高水位，以及从 legacy 库与改写过的各历史迁移之前的版本升级之后，表定义与新库完全相同；按租户列表与按账号计数的 `EXPLAIN QUERY PLAN` 没有全表排序。
4. 组与组之外的收尾：`store_global_unique_account_keys` 的类型清单随各组加上存列的表并登记豁免（名字不变，`scripts/arch-constraints.md` 里加一行说明它现在覆盖所有存列的租户数据表）；接口改到租户句柄；建部署与克隆写出调用方为属主，动态检查核对属主与部署同一租户、并拒绝属主为 0 的插入；删除模型与节点的拒绝带 `other_tenants`，跨租户的级联删除只给平台管理员，用第二个租户的夹具测试。测试套件按 ADR 0094 决策 5 至少有一部分跑在非默认租户的夹具上。
5. 网关：`APIKeyIdentity.TenantID`、（租户、服务名）的路由表与回退查询。测试：别的租户的 key 看不到、也打不到这个租户的服务名（`MODEL_NOT_FOUND`），`/v1/models` 只列本租户；只有默认租户时路由清单与 API 的黄金文件不变。按仓库的规模规则用 `GPUWORKS_FLEET_NODES=200` 跑 churn 用例，对比 server 的 CPU 时间。
6. 独立存储：只有句柄能构造的部署与 key 的 id 集合类型，按租户的读方法只收它；读整台安装的方法改名为 `…AcrossTenants` 并写进清单。
7. `CONTEXT.md` 的「租户数据」「平台数据」与新增的「租户子表」随第 1 步的改动一起更新。
