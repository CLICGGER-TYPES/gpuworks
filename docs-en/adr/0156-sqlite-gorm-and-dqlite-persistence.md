# ADR 0156: Control-Plane Persistence with Standalone SQLite (GORM) and Clustered dqlite, Kept Swappable via Narrow Interfaces and Typed Schema

Date: 2026-12-21 · Status: Accepted

## Background

GPUWorks ships as two static single binaries (`gpuworks` server and `gpuworks-agent`, both built with `CGO_ENABLED=0`) that install, upgrade, and operate without external runtime dependencies. Control-plane persistence must simultaneously satisfy three goals:

1. **Zero-ops standalone deployment**: provide transactionally consistent state without requiring operators to provision and manage an external database server.
2. **High-availability control-plane clustering**: provide strongly consistent replicated storage and leader election across multiple members while keeping the main server binary `CGO_ENABLED=0` (the only cgo artifact is the standalone `gpuworks-dqlite` helper subprocess accessed via the pure-Go client; see [ADR 0080](0080-cluster-engine-behind-a-runtime-seam.md)).
3. **Isolation of high-volume observability data from the main database**: metrics (`metrics.db`), logs (`logs.db`), per-request gateway records (`ux.db`, [ADR 0042](0042-gateway-request-records.md)), and analytical statistics (`stats.db`, [ADR 0055](0055-long-term-statistics.md)) stay out of the main database and Raft consensus write path, running as member-local SQLite stores backed by two-copy incremental replication and cluster backups ([ADR 0120](0120-member-local-data-in-a-cluster.md), [ADR 0155](0155-observability-durability-and-backup.md)).

If business packages couple directly to raw ORM handles, SQLite-specific dialect tricks, or untyped JSON blobs, replacing or adding a storage backend later—should fleet scale or enterprise requirements exceed single-writer limits—becomes prohibitively expensive. This ADR records the current persistence choice, the invariants that preserve swappability, and concrete exit conditions.

## Decision

1. **Standalone main persistence uses pure-Go SQLite (`glebarez/sqlite`) + GORM** in WAL mode with separated read/write pools. The entire repository uses one SQLite driver and never mixes in `modernc` or other drivers.
2. **Clustered control-plane persistence uses dqlite**, with `internal/server/cluster` supervising the `gpuworks-dqlite` helper subprocess through the pure-Go `go-dqlite` client behind the `linux && dqlite` build tag and runtime seam ([ADR 0080](0080-cluster-engine-behind-a-runtime-seam.md)).
3. **Observability and long-term analytics remain in dedicated member-local SQLite databases** (`metrics.db`, `logs.db`, `ux.db`, `stats.db`); only strongly consistent billing/metering facts live in the main database ([ADR 0103](0103-metering-facts.md)).
4. **Storage swappability is preserved mechanically** by the structural invariants below rather than by abstracting away SQL prematurely.

## Invariants That Must Hold

- **Narrow consumer interfaces over `*store.Store`**: domain rule and use-case packages (`planning`, `deployment`, `proxy/plane`, `storageremount`, etc.) depend on minimal interfaces they declare rather than spreading concrete `*store.Store` handles across the server (guarded by the `store_concrete_importers`, `planning_concrete_store_refs`, and `proxy_store_handle_refs` ratchets).
- **Zero `*gorm.DB` leakage**: production code outside `internal/server/store` never holds or calls `*gorm.DB`; `DB()`, `ReadDB()`, and `ReadinessDB()` are test-only (guarded by `store_db_accessor_callers = 0`). All write transactions and post-commit event publishing live in explicit `store` methods; ORM hooks are forbidden.
- **Typed columns and opaque JSON snapshots ([ADR 0032](0032-typed-columns-json-as-opaque-snapshot.md))**: persisted facts use typed relational columns and tables by default; JSON columns are allowed only as whole-object opaque snapshots mapped to a single named Go type documented in comments (`store_text_columns_undocumented = 0`), with no SQL queries inspecting JSON internals (`store_sql_json_lines` ratcheting to 0). `store` entities and `api/dto` remain strictly separated.
- **Explicit tenant ownership and migration sets**: every core entity declares `// Ownership:` and tenant-owned tables are accessed through typed tenant handles ([ADR 0094](0094-tenant-as-ownership-scope.md), `store_entities_without_ownership = 0`, `store_tenant_tables_outside_handles = 0`); schema state is represented as an explicit set of migration markers ([ADR 0134](0134-schema-is-the-set-of-migration-markers.md)) rather than relying on implicit runtime `AutoMigrate` inference.
- **Bounded single-writer transactions**: high-frequency events are batched or coalesced, set-based delete transactions hold the writer for at most 100 ms ([ADR 0138](0138-one-set-delete-per-resource.md)), and read hot paths use fleet snapshots or narrow queries to avoid full-table scans.

## Exit Conditions

Revisit this decision and design an external relational database backend (such as PostgreSQL) for the control plane when any of the following occurs:

1. **Single-writer throughput ceiling**: after batching, coalescing, and snapshot caching, load tests at the 1000-node / 3000-instance scale target still experience sustained p99 write-admission waits > 200 ms, exceed single-writer throughput, or cannot keep delete/state write transactions within the 100 ms ceiling.
2. **Consensus or topology beyond dqlite's envelope**: deployments require more than 5 voting members, multi-region active-active control-plane writes, or storage stalls that repeatedly exceed the highest storage tier tolerance in [ADR 0125](0125-storage-stalls-against-the-election-timeout.md).
3. **External managed RDBMS requirement**: enterprise or compliance deployments require bringing an externally managed RDBMS (such as managed PostgreSQL/RDS) for control-plane state rather than embedded replicated storage.

## Rejected Alternatives

- **Requiring external PostgreSQL or MySQL by default**: raises installation and operational complexity for standalone and small-to-medium GPU clusters, conflicting with the single-binary zero-ops product goal.
- **Storing metrics, logs, and per-request traces in the main database**: high-frequency observability writes would amplify SQLite lock contention and dqlite Raft log replication overhead, degrading control-plane responsiveness.
- **Removing GORM across the entire store today in favor of handwritten SQL**: high rewrite cost with low immediate return; confining GORM strictly inside `internal/server/store` behind narrow consumer interfaces already enables swapping or adding a backend without rewriting callers.

## Consequences

- Standalone and clustered installations keep minimal operational overhead without external database dependencies.
- The storage ratchets in `scripts/arch-constraints.txt` (`store_db_accessor_callers`, `store_concrete_importers`, `planning_concrete_store_refs`, `store_sql_json_lines`, `store_text_columns_undocumented`, `store_tenant_tables_outside_handles`) mechanically enforce swappability on every change.
- If an exit condition is triggered, a new SQL dialect/backend can be implemented behind `internal/server/store` and its narrow consumer interfaces while preserving upper-layer business logic and HTTP API contracts.

<!-- translation-source-sha256: 7d3484383f8c6aa2921b08e85007e84207091009d2ecdf1604319b24ccadfe10 # ADR 0156: Control-Plane Persistence with Standalone SQLite (GORM) and Clustered dqlite, Kept Swappable via Narrow Interfaces and Typed Schema -->

<!-- translation-source-sha256: 7d1acd373a241335da7c1bb88078527b38e9871bd546c59edfd2281c7625524d ## Background -->

<!-- translation-source-sha256: e76adab87ca98879b4f9db6c0147e858144457f618006226bc4ca8f32709d174 ## Decision -->

<!-- translation-source-sha256: d88c6d3650022b545a4085b3d3175bb470a21bff01450ac1ff67d788df7cf957 ## Invariants That Must Hold -->

<!-- translation-source-sha256: de5a756759ee105e11f61923983613983bcca508005293e04ccdf4dc4928f1bd ## Exit Conditions -->

<!-- translation-source-sha256: c4b30f427172d8ad699578c55b27ee9b0811db365f31721b85adb1f6c88ba3bf ## Rejected Alternatives -->

<!-- translation-source-sha256: c6c08613eb702a4e97975cb22e19cc7d177307b70f6f42fa1d442e25d9936a0c ## Consequences -->
