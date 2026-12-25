# ADR 0155: Observability Durability, Two-Copy Replication, and Backup/Restore in a Control-Plane Cluster

Date: 2026-12-19 · Status: Accepted · GWKS-1155 · Amends [ADR 0120](0120-member-local-data-in-a-cluster.md) decision 4.1

## Background

In a three-member control-plane cluster, four member-local SQLite databases (`<dataDir>/{metrics,logs,ux,stats}.db`) are registered in `internal/server/memberdata/registry.go` and run in WAL mode (1 writer connection + 4 query-only reader connections):

- **`metrics.db`** (`tsdb`): single file (`series` + rowid `samples`), 72-hour default retention; `obsfan` selects one member's real sample on overlapping failover buckets via `mergeRange`.
- **`logs.db`** (`logstore`): UTC-day tables `logs_YYYYMMDD` with 5 indexes and FTS5 full-text index, 72-hour default retention; `obsfan` **sums** histogram and total counts and merges per-member cursors with **no row-level deduplication**.
- **`ux.db`** (`uxstore`): UTC-day tables `req_YYYYMMDD` plus 5-minute `WITHOUT ROWID` aggregates (`grid_`, `cnt_`, `lat_`), 7-day / 2 GiB default retention, carrying `tenancy` and `NamedIDs` checked by `readyDataFiles`; `obsfan` **sums** all 5-minute aggregate tables with **no deduplication**.
- **`stats.db`** (`statsdb`): small (< 50 MB at scale), 400-day daily retention; holds only analytics card-time and capacity tables (`gpu_time_*`, `gpu_capacity_*`; service quality, GPU utilization, and scheduling activity summaries moved to the replicated database). Sampled locally by every online member with **no fan-out**.

[ADR 0120](0120-member-local-data-in-a-cluster.md) decision 4.1 originally left these four databases unreplicated and excluded them from cluster backups, leaving two durability gaps:

1. **Permanent single-member loss or replacement**: `metrics.db`, `logs.db`, and `ux.db` received while that member led are lost permanently; a newly joined member starts with an empty `stats.db`.
2. **Full cluster backup and offline restore**: cluster backups skipped all four databases, so an offline restore lost 100% of historical metric curves, logs, request distributions, and up to 400 days of analytics GPU-time history.

Key constraint: because `obsfan` sums `logs.db` and `ux.db` counts and aggregates without deduplication, replicating member A's rows into member B's primary tables would double-count whenever both members are online. Replicated peer history must remain isolated per origin member.

## Decision

### 1. Cover all four databases in two tiers

- **Tier 1 (`metrics.db`, `logs.db`, `ux.db`)**: covered by **live two-copy incremental peer replication** and **cluster backup/restore**.
- **Tier 2 (`stats.db`)**: covered by **peer catch-up on startup/join plus hourly gap-fill** and **cluster backup/restore**, remaining member-local outside dqlite (consistent with [ADR 0120](0120-member-local-data-in-a-cluster.md) decision 4.3 and [ADR 0103](0103-metering-facts.md)).

### 2. Single-member-loss durability: per-origin shadow SQLite incremental cursor sync and fallback-only fan-out

- **Topology and copy count**: ring replication (`A→B`, `B→C`, `C→A`, 2 total copies of each member's history), with automatic failover to the next healthy peer after >2 minutes of outage or `507`.
- **Per-origin isolated storage**: peer replicas live under `<dataDir>/obs-replicas/<origin-member-id>/{metrics,logs,ux}.db` (`PRAGMA auto_vacuum = INCREMENTAL`), completely isolated from this member's primary stores and registered in `internal/server/memberdata/registry.go`.
- **Fallback-only fan-out read path (`obsfan.Reader`)**:
  - Query live primary stores first: zero extra overhead and zero double-counting when live members answer.
  - **Only** when an origin member is offline, departed, or restored and not answering as a live member, query its shadow replica store (in a live cluster, pick the single surviving peer holding the highest watermark for that origin; after disaster recovery, read local `<dataDir>/obs-replicas/<origin-member-id>/` directly).
  - Per-origin isolation preserves log row `id` and `ContextLogs` anchors, `ux` request `seq` cursors, and exact aggregate sums.
  - Local `DataRetention` sweeps also run on `<dataDir>/obs-replicas/*/*.db` and remove empty departed/restored origin directories once all three databases expire.
- **Zero-migration incremental sync**: every 30–60 seconds (RPO ≤ 60s), sequential cursor scans over the read pool (`samples.rowid`, `logs_YYYYMMDD.id`, `req_YYYYMMDD.seq` plus 5-minute buckets), zstd-1 compressed over mTLS `POST /_member/obs-sync/<origin>/<store>`, capped at 20 MiB/s catch-up throughput.

### 3. Cluster backup and restore: default-ON v2 archives, online `VACUUM INTO`, and per-origin restore layout

- **Enrollment listener online snapshot endpoint**: mount `POST /_cluster/observability/snapshot` on the member enrollment listener, using the same mutual-TLS cluster CA and local `transport_policy.json` authentication as `/_cluster/diagnostics` and `/_cluster/material-replicas/`, so it works even while business is closed or no leader is elected. The endpoint enforces a single concurrency slot (`429` when busy), verifies free disk headroom on the scratch filesystem (`available >= est_db_size + reserve`; `507` when insufficient), executes online `VACUUM INTO` into a private scratch file to produce a WAL-free compacted SQLite snapshot, streams the result, and always cleans up scratch files on exit or error.
- **Archive format v2 and default-ON policy**:
  - Bump the written archive format to `format: 2`; `InspectClusterBackup` and `RestoreClusterMember` remain backwards-compatible with both `format: 1` and `format: 2` archives.
  - Include all four observability databases by default, with an explicit `ExcludeObservability` (`--exclude-observability`) opt-out and a total byte cap `ObservabilityMaxBytes` defaulting to **4 GiB** (`--observability-max-mb`).
  - Archive paths follow `observability/member-<id>/{metrics,logs,ux,stats}.db`. Within `ObservabilityMaxBytes`, collect across the cluster in priority order **`stats.db` → `ux.db` → `metrics.db` → `logs.db`**.
  - When a peer is offline, backup may fall back to shadow copies under `obs-replicas/<member-id>/`.
- **Non-fatal data-tier semantics** (aligned with [ADR 0148](0148-data-materials-degrade-trust-roots-close.md)): an offline peer, byte-cap omission, low disk space, or single-store snapshot error never fails the core cluster backup; omitted stores are recorded in `Manifest.MissingObservability` (`{member_id, store, code}`) with stable codes (`CLUSTER_BACKUP_OBSERVABILITY_PEER_UNAVAILABLE`, `CLUSTER_BACKUP_OBSERVABILITY_OVER_CAP`, `CLUSTER_BACKUP_OBSERVABILITY_LOW_DISK`, `CLUSTER_BACKUP_OBSERVABILITY_SNAPSHOT_FAILED`).
- **Restore layout and tenancy/sequence guard**:
  - Restore the restoring member's own archived databases (`observability/member-<selfID>/{metrics,logs,ux}.db`) to `<dataDir>/{metrics,logs,ux}.db`.
  - Restore other members' archived databases (`observability/member-<otherID>/{metrics,logs,ux}.db`) to `<dataDir>/obs-replicas/<otherID>/{metrics,logs,ux}.db` marked as restored pre-restore snapshots, so the restored single-member node (and later newly joined members starting from empty data directories) can immediately read all archived members' history with zero double-counting.
  - Deterministically merge all archived `stats.db` files (`statsdb.MergeInto`: per-column `MAX` / higher-sample selection on hourly and daily analytics tables, union of `rolled_days`, preserving `tenancy` and maximum `NamedIDs`) into `<dataDir>/stats.db`.
  - Extend startup `readyDataFiles` checks across every restored `<dataDir>/obs-replicas/*/ux.db` to enforce `tenancy` compatibility and raise the main database ID sequence floors (`deployments`, `api_keys`, `users`).

### 4. Storage headroom and backpressure subordinate to dqlite and primary data (ADR 0109 decision 7 alignment)

- `obs-replicas/` is strictly subordinate to dqlite Raft logs/snapshots and this member's primary stores:
  - Before accepting replica data, the receiver checks `available - est_growth >= max(ReserveFreeBytes, 2 * dqlite_low_threshold)`.
  - At low headroom or replica cap, evict replicas oldest-first in store order **`logs` → `metrics` → `ux`** with `PRAGMA incremental_vacuum`; if still insufficient, refuse with `507 OBSERVABILITY_REPLICA_STORAGE_LOW` so the sender fails over to the next healthy peer without ever stalling `obsingest`.
  - At critical headroom, emergency-shed `obs-replicas/` immediately to protect dqlite Raft logs and snapshots.

## Rejected alternatives

- **Omitting `logs.db` or `stats.db`, or moving `stats.db` into dqlite**: dropping `logs.db` or `stats.db` leaves post-restore troubleshooting and 400-day GPU-time analytics broken; moving analytics card-time into dqlite pushes local analytics writes onto the Raft consensus path, contrary to ADR 0103 and ADR 0120 decision 4.3.
- **Immutable hourly SQLite segment files**: requires rewriting all three storage engines to multi-file layouts, degrades RPO to 15–60 minutes, and causes 3–5× wire bloat by shipping B-tree and FTS5 index pages.
- **Live dual-write on the `obsingest` hot path**: peer jitter or slow disks risk stalling agent telemetry and gateway request ingestion, and disk catch-up is still needed after peer restarts.
- **Backup-only without live two-copy replication**: leaves single-member permanent loss or replacement unprotected.
- **Raw WAL file copy during backup, or offline SQL merge of multi-GiB FTS5 log tables during restore**: raw copies of live WAL databases corrupt under concurrent writes, and offline FTS5 rebuilds during emergency DR take unbounded time, whereas per-origin `obs-replicas/` restore is a constant-time file placement.

## Consequences

- First delivery stage (v2 cluster backup, online `VACUUM INTO` snapshot endpoint, per-origin restore layout, deterministic `stats.db` merge, local `obs-replicas/` fallback fan-out, and replica retention) immediately closes full-restore observability history loss.
- Second delivery stage (live two-copy incremental cursor replication and cross-peer shadow fallback queries) closes single-member loss and replacement history loss.
- Third delivery stage (receiver 507 failover and emergency shedding, retention diagnostics health, product error codes/UI indicators, and 1000-node scale benchmarks) completes storage guardrails and operational visibility.
- Both v1 and v2 backup archives remain readable by `InspectClusterBackup` and `RestoreClusterMember`, so existing archives created before upgrade restore cleanly.

<!-- translation-source-sha256: 0831d781d9b266ed6b8412367d95c26e64e049f58489b0466aa10c664d21ced5 # ADR 0155: Observability Durability, Two-Copy Replication, and Backup/Restore in a Control-Plane Cluster -->

<!-- translation-source-sha256: 716776b0db3957ea6cf0bb59104fd9273c0410461985232fa5b3dc61315411db ## Background -->

<!-- translation-source-sha256: 137b6c95ad44b3b541e8d897a7a1236c0304f281c6197dae6ae5e642971cd1b4 ## Decision -->

<!-- translation-source-sha256: 475063e71bd33d3861648476ee9c049d32783ee411bb40ad8e43cab14327599e ### 1. Cover all four databases in two tiers -->

<!-- translation-source-sha256: 1a9e6c90ff0234a36a9b12e2b4cac7ad131f5d633c72d158afc3accadd970f25 ### 2. Single-member-loss durability: per-origin shadow SQLite incremental cursor sync and fallback-only fan-out -->

<!-- translation-source-sha256: d94c31a4686ed48c6dc56d574e94b602811f6f757fb0cbea234509d501e440e5 ### 3. Cluster backup and restore: default-ON v2 archives, online `VACUUM INTO`, and per-origin restore layout -->

<!-- translation-source-sha256: e79dd479e68d0a0b3623af6a5a38c0f6bf6f2f3a6c9924015715a0b44fbfcfd9 ### 4. Storage headroom and backpressure subordinate to dqlite and primary data (ADR 0109 decision 7 alignment) -->

<!-- translation-source-sha256: 5d94652d2279f065a471da3872ec5c084171d70a5fa8e551dbecd9c49254560d ## Rejected alternatives -->

<!-- translation-source-sha256: 99987a0b9a5a058ce6c8c708af424c073d4dd0a66ed9a419016d7a861801939b ## Consequences -->
