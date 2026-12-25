# ADR 0151: In a cluster, the once-per-build and once-per-database start steps belong to the leader

2026-12-16 · Accepted (by the product owner on 2026-12-17); decisions 1–4 take effect only together with the rule "a member that lacks a data-class file degrades instead of closing its business" (a separate proposal, not yet accepted), and until then a cluster replays neither catalog; decisions 5 and 6 (GWKS-1193) do not depend on that rule and take effect on their own; amends ADR 0040 decision 5 and ADR 0120 decision 7.2 · GWKS-1179, GWKS-1193

## Background

A single server owns its database and does a few things at every start, before it serves. Once per build: when the build differs from the one that last replayed the embedded catalogs, it replays the image catalog and the inference template catalog embedded in this build and records the build they came from (ADR 0040, decision 5); it puts the embedded catalog package in place locally. Once per database: the rewrites of stored data a new build brings.

A member of a multi-member control-plane cluster does not own the database. When a member assembles a business generation, other members may be serving from the same data, so a business generation does none of these rewrites. But the steps were not given to anyone else either: only a single server, and a cluster of one member, do them at start. After a multi-member cluster is upgraded to a new build, the catalogs stay those of the old build, the recorded build does not change, and the data rewrites the new build brings do not happen.

A cluster upgrade comes in two kinds: one that changes the schema has a window in which every member has its business closed; one that does not replaces the members one after the other, with members of the old and the new build serving at the same time.

## Decision

1. **In a cluster the leader replays the embedded catalogs.** The leader replays the image catalog and the inference template catalog embedded in its build and records the build they came from; this is leader-only work: when the condition (decision 2) already holds at the start of a term it replays, and when it does not it keeps checking during the term and replays once it holds. A single server still replays at start, before it serves, and shares one implementation with the cluster and the offline migration command. Why: the database is shared by all members and can have only one writer; the last step of a rolling upgrade usually brings no new term, so one look at the start of a term is not enough.

2. **No replay while builds are mixed.** The replay runs only when every member reports the same build as the leader. "Every member" is every member of the confirmed membership, a spare included; a member that cannot be reached and a member whose business is closed both give no answer, and either means "not yet". Builds are not compared for newer or older. Why: a member of the old build that comes to lead during an upgrade does not write the old catalogs back.

3. **Each member provides the embedded catalog package itself, and the reference is written only once decision 2 holds.** Every member of the new build puts its own embedded catalog package in place locally when it assembles a business generation, and the leader has the database reference it only once decision 2 holds. The package remains a replicated material: a member that joins or lacks it later gets it from a holder like any other catalog package. This is an exception to ADR 0120 decision 7.2 (the bytes come from each member's own program, not through the write path that returns a reference after a majority holds them), and ADR 0095 decision 4 is unchanged; the premise is that a member that lacks a data-class file degrades instead of closing its business.

4. **Precedence is unchanged.** On a build change the embedded catalogs replace a catalog the administrator uploaded or updated online, and the same build keeps the last import, as on a single server (ADR 0040, decision 5). A cluster introduces no comparison of catalog versions.

5. **Rewrites of stored data that happen once per database belong to the leader, which runs them at the start of a term.** This ADR covers two: the one-time correction of the priority scheduling switch (it has its own record of being done and reads nothing after that), and turning the proxies of the network settings into proxy entries (it looks for the old settings rows each time and is done when they are gone). Such a step runs without the build condition when the previous build can still read the data it leaves, and under decision 2's condition otherwise; a step whose content changes gets a new record of being done. Tidying deployments' launch configuration is covered by decision 6; deferred: generating the platform SSH key for the first time, removing catalog packages nothing references any more, and what belongs to one member's machine only.

6. **Tidying deployments' launch configuration is performed atomically by the database leader before any business generation assembles (GWKS-1193).** A single server, a single-member cluster, and offline `gpuworks migrate` still tidy at start or during migration, before serving, sharing the same normalization implementation with multi-member clusters. In a multi-member cluster, business generation assembly stays read-only: it refuses to assemble while any row awaits tidying, and continues to fail on unreadable or corrupt rows (never skipping or overwriting them). Rewriting stored rows follows the two upgrade paths, always confined to the database leader's local connection in one atomic transaction (checking the expected maintenance phase and each row's prior values inside the transaction so concurrent writes or leadership loss roll back cleanly):
   - **Upgrades with a schema window**: the database leader runs launch configuration normalization inside the `upgrading` maintenance window immediately after core and extension schema migrations succeed; `finish` verifies no rows remain to tidy before returning the phase to `serving`, refusing to close the window if any remain so `migrate` is retried.
   - **Upgrades without a schema window (rolling replacement or restart after binary swap)**: when the maintenance phase is `serving` and a closed member cannot assemble a business generation because stored rows await tidying, the database leader runs outside business generation assembly and queries every member in the confirmed membership (spares included) over its member-authenticated enrollment listener (`/_cluster/build`). Only once every confirmed member answers with the leader's exact build and reports no open or draining business generation does the leader execute the atomic rewrite; while builds are mixed, any member is unreachable or predates the build question (404), or any member still has business open, the leader waits without writing and logs the reason. Once the atomic rewrite commits, every member passes the read-only check and assembles its business generation.

## Alternatives not adopted

- **Replaying inside the upgrade's schema window.** In the window every member has its business closed and runs the new build, the safest moment; but an upgrade that does not change the schema has no window, and a release that only updates the catalogs is exactly that kind.
- **A last step of the cluster upgrade command.** The operator sees it and its moment is fixed; but it is a second implementation path, it does not run when members are replaced any other way, and a single server and a cluster no longer share one implementation.

## Consequences

- Once every member of a cluster has been replaced by the new build and has its business open, the leader replays within the current term; the replay can run in the middle of a term, while the cluster serves, the same kind of event as an administrator's upload or online update on a serving cluster.
- When the leader changes in the middle of a replay, the build has not been recorded and the new leader starts over; the replay is safe to repeat.
- While a member does not answer, the catalogs stay at the earlier build until it is back, removed or replaced; an operator must be able to see this state. A member that joins, or is put back on another build, after the replay returns the cluster to mixed builds and triggers no replay; when all members move to another build, that build's catalogs are replayed, as when a single server changes build.
- The leader reads the recorded build once at the start of every term; while it differs from its own, it asks every member for its build periodically during the term until the replay is done. On the same build it writes nothing.
- When a new build changes the canonical form of deployment launch configuration, a multi-member cluster no longer deadlocks with every member refusing to assemble a business generation: upgrades with a schema window rewrite rows inside the window on the leader; during a rolling replacement without a schema window, the leader holds off while old-build members are still serving, rewrites all rows atomically once every confirmed member runs the new build with business closed, and every member then opens business automatically. Unreadable rows still block startup until repaired.
- While removal is deferred, each change of build leaves one more catalog package on every member.

<!-- translation-source-sha256: 9a21f1fc483b57f36a4c1adc540a9a8dfd97938bead00f8628af3ac4d598662b # ADR 0151: In a cluster, the once-per-build and once-per-database start steps belong to the leader -->

<!-- translation-source-sha256: af041319eb0c6d5fea8dd02a9aa47fb7b2298f060cad77b7d29613eec5b14015 ## Background -->

<!-- translation-source-sha256: abeae0ee2efeb5c8baa7edab6f4b859fb296fbff21ebf80edf8146c6d6714911 ## Decision -->

<!-- translation-source-sha256: 6ac21c32aaf4364dd09f696baff8276e514daabea5f22f7029563eb020485d34 ## Alternatives not adopted -->

<!-- translation-source-sha256: 5ced07395dfaeb518f4a0a67d09229cef75dc8e08d51217f9e4fdbd97b98ba07 ## Consequences -->
