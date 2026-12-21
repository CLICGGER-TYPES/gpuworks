# ADR 0156: 控制面持久化采用单机 SQLite（GORM）与集群 dqlite，并以窄接口与类型化模式保持可替换性

日期：2026-12-21 · 状态：已接受

## 背景

GPUWorks 的目标部署形态是两个静态单二进制（`gpuworks` 服务端与 `gpuworks-agent` 节点代理，均以 `CGO_ENABLED=0` 构建），开箱零外部依赖即可完成安装、升级与运维。在这一前提下，控制面持久化需要同时满足三项要求：

1. **单机零运维**：无需单独安装和照料外部数据库进程即可提供事务一致的状态存储。
2. **控制面高可用集群**：多成员部署时提供强一致复制存储与选主，且主服务端二进制仍保持 `CGO_ENABLED=0`（唯一使用 cgo 的制品是独立的 `gpuworks-dqlite` 辅助子进程，经纯 Go 客户端连接，见 [ADR 0080](0080-cluster-engine-behind-a-runtime-seam.md)）。
3. **高吞吐观测数据与控制面主库分离**：指标（`metrics.db`）、日志（`logs.db`）、网关逐请求记录（`ux.db`，[ADR 0042](0042-gateway-request-records.md)）及分析口径统计（`stats.db`，[ADR 0055](0055-long-term-statistics.md)）不挤占主库与 Raft 共识写路径，按成员本地 SQLite 运行并经双副本增量同步与备份保障持久性（[ADR 0120](0120-member-local-data-in-a-cluster.md)、[ADR 0155](0155-observability-durability-and-backup.md)）。

如果上层业务直接耦合到底层 ORM 句柄、SQLite 方言特性或无类型的 JSON 字段，一旦集群规模或企业需求触及单写者上限，将无法在可控成本内替换或演进存储后端。因此需要把现状决策、保护可替换性的不变量以及明确的退出条件写成正式记录。

## 决策

1. **单机主库采用纯 Go SQLite（`glebarez/sqlite`）+ GORM**，开启 WAL 模式并分离读写连接池；全仓统一驱动，不混用 `modernc` 等其他 SQLite 驱动。
2. **控制面集群主库采用 dqlite**，由 `internal/server/cluster` 监管 `gpuworks-dqlite` 子进程、经纯 Go `go-dqlite` 客户端访问，并位于 `linux && dqlite` 构建标签及运行时接缝之后（[ADR 0080](0080-cluster-engine-behind-a-runtime-seam.md)）。
3. **观测与长期分析数据留在独立本地 SQLite 库**（`metrics.db`、`logs.db`、`ux.db`、`stats.db`），不并入控制面主库，仅把计费/计量等强一致事实写入主库（[ADR 0103](0103-metering-facts.md)）。
4. **通过以下结构不变量保持存储层可替换**，不由业务代码直接绑定 SQLite 或 GORM 细节。

## 必须守住的不变量

- **窄消费接口而非裸 `*store.Store`**：领域规则包与业务包（如 `planning`、`deployment`、`proxy/plane`、`storageremount`）通过自己声明的窄读/写接口消费持久化数据，不把 `*store.Store` 扩散到全仓（由 `store_concrete_importers`、`planning_concrete_store_refs`、`proxy_store_handle_refs` 棘轮守护）。
- **零 `*gorm.DB` 泄漏**：`internal/server/store` 之外的生产代码不得持有或调用 `*gorm.DB`；`DB()`、`ReadDB()`、`ReadinessDB()` 仅限测试使用（由 `store_db_accessor_callers = 0` 守护）。所有写事务与事务后事件发布均收敛在 `store` 显式方法中，禁止使用 ORM 钩子发布事件。
- **类型化列与不透明 JSON 快照（[ADR 0032](0032-typed-columns-json-as-opaque-snapshot.md)）**：持久化事实默认用带类型的列与表；JSON 列仅允许作为整体读写的不透明快照，必须对应唯一具名 Go 类型并写明注释（`store_text_columns_undocumented = 0`），禁止在 SQL 层解析 JSON 字段（`store_sql_json_lines` 只降不升至 0）。`store` 实体与 `api/dto` 严格分离，不混用。
- **租户归属与集合迁移显式化**：每张核心表声明 `// Ownership:` 并通过租户句柄访问（[ADR 0094](0094-tenant-as-ownership-scope.md)、`store_entities_without_ownership = 0`、`store_tenant_tables_outside_handles = 0`）；表结构版本以显式迁移标记集合表示（[ADR 0134](0134-schema-is-the-set-of-migration-markers.md)），不依赖运行时隐式 `AutoMigrate` 推断外部库状态。
- **单写者事务有界**：高频事件合并与批量写入，按集合删除的单个写事务持锁不超过 100 ms（[ADR 0138](0138-one-set-delete-per-resource.md)），读热路径通过快照或窄查询避免全表扫描。

## 退出条件

满足以下任一条件时，应启动为控制面主库增加外部关系型数据库后端（如 PostgreSQL）的正式设计与评审：

1. **单写者吞吐触顶**：在完成事件合并、批量写入与快照缓存后，面向 1000 节点 / 3000 实例目标规模的压测中，主库写事务仍持续出现写入准入排队 p99 > 200 ms、超过单写者承载上限，或单个删除/状态写事务无法稳定维持在 100 ms 以内。
2. **共识与拓扑超出 dqlite 适用边界**：产品需要超过 5 个投票成员、跨广域网/跨地域多活控制面写入，或存储停顿频繁超出 [ADR 0125](0125-storage-stalls-against-the-election-timeout.md) 的最高存储档位容忍度。
3. **外部托管库成为硬性交付要求**：客户或平台合规明确要求将控制面主状态托管于外部高可用 RDBMS（如托管 PostgreSQL），而不是内嵌复制数据库。

## 不采用的方案

- **默认要求外部 PostgreSQL / MySQL**：显著抬高单机与中小规模集群的部署与运维门槛，违背「单二进制零外部依赖」的产品定位。
- **把指标、日志与逐请求明细合并进主库**：高写入频率的观测数据会直接放大 SQLite 锁竞争与 dqlite Raft 日志复制开销，拖垮控制面写入。
- **在全仓移除 GORM 并重写所有查询为手写 SQL**：当前收益低且风险高；通过把 GORM 严格封闭在 `internal/server/store` 内部并用窄接口隔离调用方，即可在未来引入新后端时按接口替换实现，而不必现在付出重写成本。

## 后果

- 单机与控制面集群继续保持极简交付，且不引入额外外部数据库运维负担。
- 现有 `scripts/arch-constraints.txt` 中的存储边界棘轮（`store_db_accessor_callers`、`store_concrete_importers`、`planning_concrete_store_refs`、`store_sql_json_lines`、`store_text_columns_undocumented`、`store_tenant_tables_outside_handles`）共同构成可替换性的机械防线。
- 若未来触发退出条件，只需在 `internal/server/store` 内部实现新的方言/存储后端并保持窄接口与迁移集合语义一致，上层业务与 API 契约无需推翻重写。
