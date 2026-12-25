# ADR 0155: 控制面集群观测数据的持久化、双副本同步与备份恢复

日期：2026-12-19 · 状态：已接受 · GWKS-1155 · 修订 [ADR 0120](0120-member-local-data-in-a-cluster.md) 决策 4.1

## 背景

在三成员控制面集群中，四份成员本地 SQLite 数据库（`<数据目录>/{metrics,logs,ux,stats}.db`）全部登记在 `internal/server/memberdata/registry.go` 中，以 WAL 模式运行（1 个写连接 + 4 个只读连接池）：

- **`metrics.db`**（`tsdb`）：单文件（`series` + 带 rowid 的 `samples`），默认保留 72 小时；`obsfan` 在换主重叠桶上通过 `mergeRange` 选取单个成员的真实样本。
- **`logs.db`**（`logstore`）：按 UTC 自然日分表 `logs_YYYYMMDD` 加 5 个索引与 FTS5 全文索引，默认保留 72 小时；`obsfan` 对直方图与总数直接**相加**、按成员游标合并分页，**不做行级去重**。
- **`ux.db`**（`uxstore`）：按 UTC 自然日分表 `req_YYYYMMDD` 及 5 分钟 `WITHOUT ROWID` 汇总表（`grid_`、`cnt_`、`lat_`），默认保留 7 天 / 2 GiB 上限，并携带由 `readyDataFiles` 校验的 `tenancy` 与 `NamedIDs`；`obsfan` 对所有 5 分钟汇总表直接**相加**，**不做去重**。
- **`stats.db`**（`statsdb`）：体积小（百兆以内），按天保留最长 400 天；仅保留分析口径的卡时与容量表（`gpu_time_*`、`gpu_capacity_*`；服务质量、GPU 利用率与调度活动汇总已迁入复制库）。每个在线成员各自从复制库采样，**不走扇出**。

[ADR 0120](0120-member-local-data-in-a-cluster.md) 决策 4.1 原本规定这四份原始数据不做复制、集群备份显式排除它们。由此存在两类历史丢失缺口：

1. **单成员永久丢失或替换**：该成员曾任 leader 期间接收的 `metrics.db`、`logs.db`、`ux.db` 历史永久消失；新加入成员从空的 `stats.db` 开始。
2. **全集群备份与离线恢复**：集群备份跳过全部四份数据库，离线恢复后 100% 丢失历史指标曲线、日志、请求分布以及最长 400 天的分析用卡时统计。

核心约束：由于 `obsfan` 对 `logs.db` 与 `ux.db` 的计数与聚合直接相加且不去重，将成员 A 的原始行混写入成员 B 的主表会在双方同时在线时导致双倍计数。来自其他成员的历史副本必须按来源成员隔离存放。

## 决策

### 1. 覆盖全部四份数据库，按数据特性分两层

- **第一层（`metrics.db`、`logs.db`、`ux.db`）**：纳入**在线双副本增量同步**与**集群备份恢复**。
- **第二层（`stats.db`）**：纳入**启动/加入时对等补齐 + 每小时补洞**与**集群备份恢复**，继续留在成员本地，不迁入 dqlite 复制库（与 [ADR 0120](0120-member-local-data-in-a-cluster.md) 决策 4.3 及 [ADR 0103](0103-metering-facts.md) 保持一致）。

### 2. 单成员丢失容错：按来源隔离的影子库增量游标同步与仅回退扇出读取

- **拓扑与副本数**：采用环形同步拓扑（`A→B`、`B→C`、`C→A`），每份成员历史总计 2 份副本；目标对端离线超过 2 分钟或返回 `507` 时自动故障转移到下一个健康对端。
- **按来源隔离存储**：对端副本存放在 `<数据目录>/obs-replicas/<origin-member-id>/{metrics,logs,ux}.db`（启用 `PRAGMA auto_vacuum = INCREMENTAL`），与本成员主库完全隔离，并登记在 `internal/server/memberdata/registry.go`。
- **仅回退扇出读取（`obsfan.Reader`）**：
  - 优先查询所有在线成员的主库：成员在线并应答时零额外开销、零重复计数。
  - **仅当**某个来源成员离线、已离群或来自灾备恢复且未作为在线成员应答时，才查询该来源的影子副本库（在线集群中在持有副本的存活对端里选择水位最高的一份；灾备恢复后直接读取本机 `<数据目录>/obs-replicas/<origin-member-id>/`）。
  - 按来源隔离完整保留日志行号 `id` 与 `ContextLogs` 锚点、`ux` 请求游标 `seq` 以及聚合求和的精确性。
  - 本成员的保留策略（`DataRetention`）同步作用于 `<数据目录>/obs-replicas/*/*.db`，并在已离群/恢复来源的三份库均清空后回收空目录。
- **零表结构迁移的增量同步**：每 30–60 秒（RPO ≤ 60 秒）通过只读连接池按顺序游标扫描（`samples.rowid`、`logs_YYYYMMDD.id`、`req_YYYYMMDD.seq` 及 5 分钟汇总桶），经 zstd-1 压缩通过双向 TLS `POST /_member/obs-sync/<origin>/<store>` 发送，追赶带宽上限 20 MiB/s。

### 3. 集群备份与恢复：默认开启的 v2 归档、在线 `VACUUM INTO` 与按来源恢复布局

- **注册监听在线快照端点**：在成员注册监听（enrollment listener）上挂载 `POST /_cluster/observability/snapshot`，沿用 `/_cluster/diagnostics` 与 `/_cluster/material-replicas/` 的双向 TLS 集群 CA + 本机 `transport_policy.json` 鉴权模型，在成员业务关闭或无主节点期间同样可用。端点采用单并发槽（占满回 `429`），先检查目标临时目录所在磁盘可用空间（`可用空间 >= 估算库体积 + 预留余量`；不足回 `507`），再执行在线 `VACUUM INTO` 生成无 WAL、紧凑的只读快照文件流式返回，并在退出或出错时立即清理临时文件。
- **归档格式 v2 与默认开启策略**：
  - 备份归档版本升级为 `format: 2`；`InspectClusterBackup` 与 `RestoreClusterMember` 同时兼容读取 `format: 1` 与 `format: 2` 归档。
  - 默认包含全部四份观测数据库；提供 `ExcludeObservability`（CLI `--exclude-observability`）显式关闭，并提供总字节上限 `ObservabilityMaxBytes`（默认 **4 GiB**，CLI `--observability-max-mb`）。
  - 归档内按成员与库路径存放：`observability/member-<id>/{metrics,logs,ux,stats}.db`。在 `ObservabilityMaxBytes` 预算内按全集群优先级 **`stats.db` → `ux.db` → `metrics.db` → `logs.db`** 依次收录。
  - 对端离线时若存在本机或对端 `obs-replicas/<member-id>/` 影子副本，备份可从影子副本回退采集。
- **数据层非致命降级语义**（与 [ADR 0148](0148-data-materials-degrade-trust-roots-close.md) 一致）：某个成员离线、超出字节上限、磁盘余量不足或单库快照失败绝不阻断核心集群备份，而是在 `Manifest.MissingObservability`（`{member_id, store, code}`）中记录对应原因码（`CLUSTER_BACKUP_OBSERVABILITY_PEER_UNAVAILABLE`、`CLUSTER_BACKUP_OBSERVABILITY_OVER_CAP`、`CLUSTER_BACKUP_OBSERVABILITY_LOW_DISK`、`CLUSTER_BACKUP_OBSERVABILITY_SNAPSHOT_FAILED`）。
- **恢复布局与租户/序列防线**：
  - 恢复成员自身的归档库（`observability/member-<selfID>/{metrics,logs,ux}.db`）恢复到 `<数据目录>/{metrics,logs,ux}.db`。
  - 其他成员的归档库（`observability/member-<otherID>/{metrics,logs,ux}.db`）恢复到 `<数据目录>/obs-replicas/<otherID>/{metrics,logs,ux}.db` 并标记为灾备恢复快照，使恢复后的单成员节点（以及后续从空目录重新加入的新成员）立即可以无缝读取原集群全部成员的历史且不发生重复计数。
  - 归档中全部成员的 `stats.db` 通过确定性合并（`statsdb.MergeInto`：小时/天分析表按列取 `MAX` 或样本更多者、合并 `rolled_days`、保留 `tenancy` 与 `NamedIDs` 最大值）合入 `<数据目录>/stats.db`。
  - 启动时的 `readyDataFiles` 检查扩展至所有恢复出的 `<数据目录>/obs-replicas/*/ux.db`，统一校验 `tenancy` 版本并抬高主库 `deployments`、`api_keys`、`users` 序列下限。

### 4. 存储余量与反压从属于 dqlite 与主库（对齐 ADR 0109 决策 7）

- `obs-replicas/` 严格从属于 dqlite Raft 日志/快照与本成员主库：
  - 接收端在写入副本前检查 `available - est_growth >= max(ReserveFreeBytes, 2 * dqlite_low_threshold)`。
  - 达到低水位或容量上限时，按最旧优先、库优先级 **`logs` → `metrics` → `ux`** 淘汰副本并执行 `PRAGMA incremental_vacuum`；若仍不足则拒绝接收并返回 `507 OBSERVABILITY_REPLICA_STORAGE_LOW`，发送方自动切换至下一健康对端，绝不阻塞 `obsingest` 主写入路径。
  - 达到危急水位时，立即紧急清退 `obs-replicas/` 以保护 dqlite Raft 日志与快照。

## 不采用的方案

- **忽略 `logs.db` 或 `stats.db`，或将 `stats.db` 迁入 dqlite**：放弃 `logs.db` 或 `stats.db` 无法解决灾备后排障与 400 天卡时分析断档；将分析用卡时迁入 dqlite 会把低优先级的本地分析写入引入 Raft 共识路径，违背 ADR 0103 与 ADR 0120 决策 4.3。
- **不可变按小时 SQLite 分段文件同步**：需要把三套存储引擎全部重写为多文件架构，RPO 退化为 15–60 分钟，且传输包含 B-tree/FTS5 索引页带来 3–5 倍线缆放大。
- **在 `obsingest` 热路径上实时双写对端**：对端抖动或慢盘会拖慢 agent 遥测与网关请求采集，且对端重启后仍需磁盘追赶机制。
- **仅做集群备份、不做在线双副本同步**：无法应对单成员宿主机永久损毁或成员替换时的历史丢失。
- **备份直接拷贝 WAL 文件，或在灾备恢复时离线 SQL 合并多 GiB FTS5 日志表**：直接拷贝正在写入的 WAL 数据库会产出损坏文件；在紧急恢复窗口离线重建多 GiB 的 FTS5 表耗时不可控，而按来源落入 `obs-replicas/` 是常数时间文件移动。

## 后果

- 第一阶段（集群备份 v2、在线 `VACUUM INTO` 快照端点、按来源恢复布局、`stats.db` 确定性合并、本地 `obs-replicas/` 扇出回退读取与保留清理）直接消除全集群备份恢复后的观测历史丢失。
- 第二阶段（在线双副本增量游标同步与跨对端影子副本回退查询）进一步消除单成员永久丢失或替换时的历史断档。
- 第三阶段（接收端 507 故障转移与紧急清退、保留状态诊断接口、产品错误码与界面展示、千节点规模验证）补齐存储安全护栏与运维可观测性。
- v1 与 v2 备份归档均由 `InspectClusterBackup` 与 `RestoreClusterMember` 兼容读取，升级前制作的旧归档仍可正常恢复。
