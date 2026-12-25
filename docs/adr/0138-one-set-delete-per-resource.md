# ADR 0138: 每种资源只有一个按集合写的删除函数，删除分「立即」和「标记」两种形态，由路由决定、不由数据量决定，写锁每个事务不超过 100 ms

日期：2026-12-08 · 状态：已接受

## 背景

server 里有 30 多条删除路径（节点、部署、实例、Slurm/Kubernetes 条目、模型、存储、镜像、模板、云账号、benchmark、优先级类……），每种资源删法各不相同：

1. **形态不一。** 只有 `DeleteModels` 按 `docs/dev/batch-operations.md`「规模」写：整批一次读、一个事务、条目间 savepoint（`store/model_delete.go:94-192`）。其余是逐条函数加逐条循环：节点删除对每个引用部署调一次 `deleteDeploymentTx`（`store/node_delete.go:160-170`），部署删除逐个删实例（`store/deployment_delete.go:50-60`），带节点删除 Slurm 条目是 1 + N + 1 个事务（先吊销条目，再对每个节点调一次 `DeleteNode`，最后删条目，`api/slurm_delete.go:68-139`），中途失败留下一个已吊销、删了一部分节点的条目，没有任何东西去收尾（`api/slurm_delete.go:105-108`）。两个 sweep 也是一个节点一个事务（`slurmsweep/sweep.go:120`、`app/kube_nodes.go:116`）。
2. **代价随规模增长。** 删一个节点约 20 条语句，其中 5 条按没有前导索引的列过滤（`model_files`、`image_nodes`、`storage_nodes`、`storage_node_states` 的 `node_id`，以及 `deployments.node_ids` 文本列表）。把 1000 个节点放进一个事务（ADR 0104 分支上的 `DeleteSlurmClusterWithNodes`）在本机约 2.5–5.6 s，是「规模」100 ms 写锁目标的 25–56 倍；单写者在集群里共享，这段时间里所有心跳和 agent 写入都在等。
3. **拒绝的形状有五种。** 部署列表加 `deletable_with_deployments`（`NODE_IN_USE`、`MODEL_IN_USE`、`SLURM_CLUSTER_NODES_IN_USE`），id 列表（`STORAGE_IN_USE`），拼接的名字字符串（`INFERENCE_*_REFERENCE`），无参数（`IMAGE_IN_USE`、`PRIORITY_CLASS_IN_USE`、`*_HAS_NODES`），以及没有产品码的通用 409（`ErrProviderInUse`、`ErrBenchmarkActive`、`ErrCacheDeletionPending`、`ErrStateChanged`）和一个 `fmt.Errorf`（`store/node_delete.go:179`）。镜像、benchmark、云账号的判断在写事务之外（`store/images.go:357-362`、`store/benchmark.go:139-145`、`api/provider_delete.go:18`）。
4. **规则有副本。** `DeleteStorage` 重写了一遍模型删除（`store/storage_delete.go:49-61`），存储的三张子表按 `node_id` 和按 `storage_id` 各删一遍；云账号删除绕过 `removeProviderInstances`（`store/provider.go:67`）；节点删除漏掉 `pstate_node_hold`、`pstate_fleet_capacity_keep`。
5. **内存状态靠调用方遗忘。** `CardHealth.ForgetNode`、`KickNode`、`slurm.ListChanged` 只在两个 handler 里调（`api/node_delete.go:132-145`、`api/slurm_delete.go:128-133`），sweep 和创建回滚删掉的节点不会被遗忘；Slurm、Kubernetes、云账号、模板删除不发总线事件。
6. **已有两种资源是两步删的：** 部署先置 `deleting`、回 202，controller 拆完实例后删行（`api/deployments.go:149-160`、`controller/controller.go:495`）；缓存文件先置 `MFDeleting` 再完成（`store/cache_deletion.go:17,59`）。

ADR 0104 决定 2 要求每个请求点名的对象在写事务里记一条 `ok` 事件，级联带走的子对象不记。ADR 0094/0099 要求租户行走租户句柄，平台数据删除时跨租户的引用检查走 `acrossTenants` 并逐个登记。

## 决策

1. **每种资源一个按集合写的删除函数，是这种资源删除规则的唯一实现。**
   - 形如 `deleteXsTx(tx, ids, opt) (xDeletion, []ItemResult, error)`，不导出；单个删除是一个元素的集合。请求入口 `DeleteXs(a store.Audit, ids, opt)` 开事务、调它、记审计、提交、发布；内部路径（sweep、controller、回滚、reaper）调不带 `store.Audit` 的未导出方法（ADR 0104 决定 2）。
   - 函数内顺序固定：先做全部读（集合本身 `WHERE id IN ?`；每个引用问题一条分组查询，或沿用 `deploymentReferences` 的两条查询），给每一项定结果（可删、`not_found`、拒绝）；再按从叶到根级联，每张子表对整个可删集合一条 `DELETE ... WHERE parent_id IN ?`，置空也是一条 `UPDATE ... WHERE col IN ?`；然后一条多行插入写墓碑；最后删本集合的行。
   - 子对象本身是资源的（节点 → 空闲部署 → 实例；存储 → 模型），调子资源自己的集合函数，不在父资源里写子资源表的 SQL。`deleteInstanceRecords` 逐个调用改为 `deleteInstancesTx(tx, ids)`；`DeleteStorage` 改调 `deleteModelsTx`；云账号经 `removeProviderInstances`。
   - 语句条数与集合大小无关。`IN` 列表经一个助手按 500 个 id 切开，所以严格说是每 500 项每张表多一条，在批量上限 200 之内不变。
   - 资源之间的级联是一张无环的归属图，由登记表（决定 7）声明：`Slurm/Kubernetes 条目 → 节点 → 空闲部署 → 实例`，`存储 → 模型 → 空闲部署 → 实例`，`云账号 → 云实例行（解除节点关联，不删节点）`，`镜像系列 → 镜像版本`，`模板 → 规格行`。整棵树的读都在第一次写之前完成，树上任一处拒绝都在删除任何东西之前拒绝该项。
   - 句柄由级联的根决定：根是平台数据（节点、模型、存储、条目）时，对租户行的读和删走 `acrossTenants`，每个这样的函数登记在 `scripts/arch-constraints.md`；根是租户数据（租户删自己的部署）时整棵树走租户句柄。平台表上的语句用普通 `tx`，去掉今天不需要的 `acrossTenants` 包裹。

2. **删除只有两种形态，由资源种类和请求形式决定，同一路由永远回同一种状态码，不按数据量切换。**
   - **立即：** 一个写事务完成读、判定、级联、墓碑、审计事件，提交后发布事件、做事后副作用，回 200/204（批量回 `items[]`）。用于请求的工作量受请求本身约束的情形：单个对象，或至多 `batch_limit` 个对象，且每个对象的级联是固定条数的集合语句。
   - **标记：** 第一个事务判定、在根行上写删除中标记（根行上的一个状态值，不建新表）、记审计事件、提交，回 202 和处于删除中状态的对象。资源的属主（它的 service、sweep 或 reconciler）随后做外部副作用，并以每事务至多 `reapChunk` 个子对象的分块删除子对象，分块之间让出写者；最后一块删根行。用于两种情形：根拥有的子资源个数不受请求约束（条目的 N 个节点、部署的实例），或某个外部副作用必须先于删行完成。
   - 标记行就是持久记录：重复同一个 `DELETE` 找到标记，回同样的 202，不再记事件（ADR 0104 决定 3，无变化不记）；不需要批次表、条目表、幂等键；不提供中途停止。分块里遇到被新引用的子对象时只拒绝那一个，根保持删除中，DTO 显示阻塞原因，阻塞原因读时从同一组引用读算出，不持久化。
   - 今天的归属：

     | 形态 | 资源 |
     |---|---|
     | 立即 | 节点、Slurm 条目（无节点）、Kubernetes 条目、云账号、模型及模型批量、存储、网络与挂载、镜像版本与系列、模板、API key（软撤销）、平台 token、benchmark、优先级类、批次文件、调度顺序、云租约等其余删除 |
     | 标记（已有） | 部署（`deleting`）、缓存文件（`MFDeleting`） |
     | 标记（新增） | 带节点删除的 Slurm 条目：`slurm_clusters.deleting_at`，由 Slurm sweep 分块收尾；单节点上的模型副本、共享存储里的模型：改走 `MFDeleting` 路径，不再先 RPC 后删行 |
     | 先副作用后删除（封闭例外） | 节点的 SSH 卸载、云实例的厂商删除、插件包文件：失败后重试同一请求或由已有同步收敛（决定 5） |

   - sweep 和创建回滚是内部路径，按 `reapChunk` 分块调集合函数，不再一个节点一个事务。

3. **写锁预算：任何删除的任何一个事务在目标规模下持有写者不超过 100 ms。** 立即形态的批量沿用 `batch_limit`，默认 200，某种资源的规模用例测出 200 超预算时由 server 在列表 DTO 里下发更小的值；标记形态的 `reapChunk` 按资源由规模用例定。节点的首个值在实施第 0 步测出，在测出之前不写数字。超过 `batch_limit` 的点名批量仍回 400 `BATCH_SELECTION_TOO_LARGE`，本 ADR 不新建点名集合的异步批量删除。`docs/dev/batch-operations.md` 在同一变更里明确修订：「同步还是异步」增加第三种答案「标记删除」；「规模」增加「父对象带着个数不受请求约束的子对象删除不是批量：在一个事务里标记，子对象由属主每事务至多一块地删除，块间让出写者；标记行是持久记录，不需要批次表、条目表、幂等键和停止」。

4. **「仍被使用」只有一种拒绝形状，判定只在写事务里。**
   - 一个 Go 类型 `InUseError{Code, Referrers []ReferrerGroup}`，`ReferrerGroup{Kind, Items []{id,name}, Count, DeletableWith bool}`，只由集合函数的读步骤构造。渲染成参数时按种类展开：`params.<kind>s` 是可见列表（只列调用方租户的对象和平台对象，至多 20 个），`params.<kind>_count` 是所有租户的总数，`params.deletable_with_<kind>s` 是标志。调用方从 `count > len(list)` 得知有看不见的引用者，不得知是什么。
   - 产品码按资源保留，不合并成一个通用码。`NODE_IN_USE`、`MODEL_IN_USE`、`SLURM_CLUSTER_NODES_IN_USE` 现有键不变，只增加 `deployment_count`；`STORAGE_IN_USE` 由 id 列表改为 `{id,name}` 列表加计数，两个模板码由拼接字符串改为列表（线上形状变化，控制台在同一提交里跟上）；无参数的码增加计数；四个通用 409 和 `fmt.Errorf` 换成产品码（`PROVIDER_IN_USE`、`BENCHMARK_ACTIVE`、`CACHE_DELETION_PENDING`、状态已变化的码，节点实例拒绝用已有的 `NODE_DELETE_HAS_INSTANCES` 带 `instance_count`），HTTP 状态不变。每个新码同一变更里有 en/zh 文本和 error-codes 一行。
   - 什么算引用者仍由每种资源在它的引用读旁边写明（模板不计已 `deleting` 的部署，节点计），本 ADR 统一形状，不统一语义。状态类拒绝（agent 在线、benchmark 运行中、官方镜像、内置优先级类）保留各自的码，只是挪进事务。
   - handler 可以在读池上先跑同一集合函数的读半部分，仅用于预览（DTO 上的阻塞字段）或在必须先做的外部副作用之前拒绝；它的结论不被信任，事务里的判定才算。不再在写者连接上做事务外读（`NodeDeploymentReferences`、`ImageReferenceCounts`）。

5. **外部副作用不进事务。** 默认在提交之后，按集合函数返回的删除值做，幂等；失败记日志带码，留下的是没有行指向的垃圾，由属主已有的清理收走（没有清理的，在登记表里写明）。必须先于删行完成的副作用走标记形态。先副作用、不打标记的只有决定 2 表里的三项封闭例外，且必须是 ADR 0104 `auditAfterEffect` 清单的子集。

6. **事件、内存状态与墓碑。**
   - 提交之后按删除值每个被删对象发一条 change；标记形态一块发一块的，不会一次 1000 条。订阅方合并。
   - 内存状态的遗忘由总线订阅方做，不由调用方做：`CardHealth.ForgetNode`、`KickNode`、`slurm.ListChanged` 订阅 `NodeFleetTopic` 的 `NodeDeleted`（用 `NodeFleetChangeOf` 读），sweep、回滚、reaper 删的节点同样被遗忘。缺的事件补上：Slurm/Kubernetes 条目、云账号、模板删除。
   - 墓碑只留给删除后仍有人按名字读的对象：`deleted_nodes`（统计、按节点 uuid 键的历史）和 `deleted_deployments`（用量与用量行的租户，ADR 0099 决定 5）。从未注册过的节点（创建回滚）不留墓碑。不新建墓碑表，「谁删了什么」由审计事件的 `object_name` 记。墓碑的保留期另行决定（见后果）。

7. **登记表、测试和预算守住这条规则。**
   - 登记表 `store/deleters.go`：每种资源一行，写形态、集合函数、直接级联、拥有的表（各自是删、置空还是保留及原因）、引用者规则一句、`batch_limit` 或 `reapChunk`。
   - `TestDeleteRegistryCoversEveryTable`：每张迁移登记的表，要么属于某种资源（删、置空或保留），要么标为保留期数据、永不删除或外部所有并写原因；新表不写就失败。这条防的正是 `pstate_*` 被漏删。
   - `TestEveryDeleteFollowsTheRule`，按登记表逐种：1 项与 40 项的语句条数相等（测试专用的 GORM 回调计数，每项 savepoint 和审计插入单独计）；被拒绝的项返回 `*InUseError` 或登记的状态码，其余项照删；事务未提交时总线上没有发布；最后一条语句注入失败后所有行和审计事件都不在；级联图无环；每条语句 `EXPLAIN QUERY PLAN` 不出现对有过滤列索引的表的全表扫描（`deployments.node_ids` 文本扫描在白名单上，注明每事务一次）。
   - `TestEveryDeleteRouteIsOnTheRule`：`fullRouteInventory` 里每个 `DELETE` 路由和每个 `POST .../batch-delete` 要么对应登记表一行，要么在写明原因的封闭清单 `deleteRoutesNotResources` 上，要么在待迁移清单上。待迁移清单的条数是预算 `delete_routes_pending`（`scripts/arch-constraints.txt`，`max`），起点是测试落地时的实数，迁移结束时为 0，与 ADR 0104 的 `audit_routes_pending` 同一机制。
   - 规模用例 `TestDeleteNodesChunkHoldsTheWriterBriefly` 仿照 `TestDeleteModelsAtTheLimitHoldsTheWriterBriefly`（`store/model_delete_batch_scale_test.go:48`）：1000 节点、带真实 GPU/模型文件/镜像行的夹具上删一块，同时跑心跳写入，持锁 100 ms 以内；它是 `reapChunk` 的门。
   - 不用按文本数 `store` 里 `.Delete(` 调用点的度量：137 处里多数是保留期、会话、推送状态和缓存，计数衡量的是噪声。

8. **审计。** 立即形态：每个点名且被删除的对象在事务里一条 `ok` 事件（`recordAudits`），每个被拒绝的条目一条带码与对象的 `refused`（ADR 0104 决策 3；2026-12-24 订正，原文为不记），`not_found` 的、级联带走的不记。标记形态：接受时在第一个事务里对根记一条 `ok`；属主的分块和最后删根行是内部步骤，不记（ADR 0104 决定 4 不记 reconcile）。标记形态的 `ok` 表示「已接受并承诺完成」，与 `deployments.delete` 今天的含义相同；完成与否看行是否还在，停滞在 DTO 上可见。不需要修订 ADR 0104。

9. **索引按测量加。** `model_files(node_id)` 和 `image_nodes(node_id)` 加（行数是模型或镜像版本 × 节点，每次节点删除都扫；写入发生在下载、驱逐和镜像清单变化时，不在心跳路径上）。`storage_nodes(node_id)`、`storage_node_states(node_id)` 只在第 0 步测出它们在一块里占得多时加。`model_files(storage_id)` 和 `deployments.node_ids` 不加（存储删除单个且少见；文本列表索引帮不上，一个事务扫一次 3000 行）。每个索引是一个增量迁移，带结果结构、幂等重开、迁移中途注入失败三项测试。

## 后果

- 单个、批量、级联、内部路径共用一份实现，副本消失；最坏写锁持有从秒级降到一块的预算；带节点删除 Slurm 条目不再是一个 1002 个事务的 HTTP 请求，中途失败也有属主收尾。
- API 变化：`DELETE /slurm/clusters/{uuid}?with_offline_nodes=true` 由 204 改为 202，条目显示删除中；单节点模型副本和共享存储模型的删除在文件移除完成前即返回（202 还是现状态码加删除中状态，实施时随控制台定）；四个通用 409 有了产品码；`STORAGE_IN_USE` 和两个模板码参数形状变化；无参数的码增加计数。
- 每加一种资源都要在登记表写一行；这正是目的。
- 标记删除可能停在删除中（某个子对象被新引用），这种状态可见、可重试，比今天看不见、没人收尾的半删状态好。
- 不在本 ADR 内：Kubernetes 条目带节点删除（今天拒绝，以后加则用标记形态）；标记删除的取消；保留期路径（不是资源删除，不审计；其中两条不合 R1 形状另行修）；网络删除是否该查引用（产品问题）；墓碑保留期（必须长于卸载后的 agent 仍可能用旧身份重连的时间）。
- `DeleteModels` 的 savepoint 回退保留，实施时证明它在单写者事务内是否可达，不可达则删。

## 被否决的方案

1. **父对象和全部子对象一个事务**（ADR 0104 分支的做法）：正确、简单，但 1000 节点时持写者 2.5–5.6 s，卡住集群里所有心跳。集合化和索引让数字变小，但代价仍随集合增长。
2. **请求里同步循环分块**（今天的 1 + N + 1）：「规模」禁止同步请求背后的长循环；失败留下没人收尾的半删条目。
3. **按数据量选形态**（级联加权不超过上限就立即，否则转删除作业回 202）：同一路由按数据回 204 或 202，每个调用方和测试都要处理两种；还要一张作业表和一个 runner。标记行本身就有作业需要的一切。
4. **对父对象删除套用异步批量**（批次表、条目表、幂等键、停止，像 `agentupgrade`）：这些在根行上的标记都已具备，删除也不是能停在一半的操作；为一条路由多两张表和一套 API。
5. **外键 `ON DELETE CASCADE`**：把级联藏进一条无法分块、计量的语句，也表达不了驻留事件、墓碑、置空和保留历史；加外键要重建表。
6. **所有资源软删除**：每条读路径和唯一索引都要加谓词，租户守卫多一个过滤，表无限增长。只在根的删除中标记和 API key 的撤销上用。
7. **一个通用的 `RESOURCE_IN_USE` 码**：为省一行本地化文本打断所有已有调用方。
8. **通用的副作用 outbox 表**：重复已有的按资源标记（`deleting`、`MFDeleting`），多出第二个「是否在删除中」的来源。

## 实施状态

第 0–4 步已实施；第 9 步已为节点、部署与实例落地（登记表的三行、三个测试与 `delete_routes_pending`），其余种类的表和路由在两份待迁移清单上。其余步骤尚未实施。按以下可独立合入的步骤，每步对未点名的路由保持行为不变：

0. 测量：节点删除在 1、100、1000 节点下的语句数、全表扫描数和耗时，定 `reapChunk` 首值和要加的索引。
1. 索引（决定 9）。
2. 拒绝类型与新码，文档与本地化；`STORAGE_IN_USE` 和模板码的形状变化与控制台同一提交。
3. 实例集合化；部署删除和节点删除调一次。
4. 节点集合化；sweep、回滚按块调用；遗忘改为 `NodeDeleted` 订阅方；规模用例定 `reapChunk`。
5. 带节点删除 Slurm 条目改为标记形态：`slurm_clusters.deleting_at`、Slurm sweep 收尾、放置暂停、DTO 状态、202；替换 ADR 0104 分支上的单事务 `DeleteSlurmClusterWithNodes`。
6. 镜像、benchmark、云账号的判断挪进事务；云账号经 `removeProviderInstances` 并清租约。
7. 去掉副本：存储改调 `deleteModelsTx`，模板改集合读，补缺的事件。
8. 单节点模型副本和共享存储模型改走 `MFDeleting`。
9. 登记表、三个测试和 `delete_routes_pending`（也可提前到第 1 步以更大的起点落地）。
10. `docs/dev/batch-operations.md` 修订，api.md、error-codes 随各步更新。

决定 9 的两个索引是部分索引：`model_files(node_id) WHERE node_id > 0`、`image_nodes(node_id) WHERE node_id > 0`（迁移 314、315）。SQLite 只在语句自己写出 `node_id > 0` 时才用部分索引，节点删除按节点选行时写这一项（`nodeRowsOf`），其他语句的查询计划都不变；跳过共享存储行的语句写的是 `node_id <> 0`，不匹配。覆盖全部行的索引会改掉别的计划：共享存储的在读实例计数（`model_files.node_id = 0`）会从 `idx_mf_shared_path` 换到节点索引，GROUP BY 还要临时 B 树。

节点的 `reapChunk`（`store.NodeReapChunk`）定为 16，实际是按行数定的预算、以节点数计：一个事务不论大小约 35 ms（读节点、扫 `deployments`、数实例），每个节点再加 1.6–3.7 ms，几乎全是这个节点的 `model_files` 与 `image_nodes` 行的索引维护。标定用的夹具是 1000 个节点、每个节点约 20 份模型副本和 30 个镜像版本：16 个节点约 61–94 ms，25 个节点的均值已是 113 ms。每个节点副本多得多的机群会在同样的节点数下超出预算。后续工作：按行数而不是节点数切块。

与决定 6 的差别：Slurm 条目的列表记忆没有订阅 `NodeDeleted`，`slurm.ListChanged` 已删掉。`Ingest` 本来就比较库里的行数与它记住的行数，被删节点的那一行不在了，下次上报就会把整份列表重新带回来，所以不需要订阅方。没有登记过的节点（创建回滚删掉的待接入节点）不留墓碑这一条尚未实施，现在每个被删的节点都写一行 `deleted_nodes`。处理函数在卸载 agent 之前的预检读部署引用走读池，读实例与模型副本仍在写连接上，和改动前一样；判定以写事务里的为准。
