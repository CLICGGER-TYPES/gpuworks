# ADR 0151: In a cluster, the once-per-build and once-per-database start steps belong to the leader

2026-12-16 · Accepted (by the product owner on 2026-12-17); decisions 1–4 take effect only together with the rule "a member that lacks a data-class file degrades instead of closing its business" (a separate proposal, not yet accepted), and until then a cluster replays neither catalog; decision 5 does not depend on that rule and takes effect on its own; amends ADR 0040 decision 5 and ADR 0120 decision 7.2 · GWKS-1179

## Background

A single server owns its database and does a few things at every start, before it serves. Once per build: when the build differs from the one that last replayed the embedded catalogs, it replays the image catalog and the inference template catalog embedded in this build and records the build they came from (ADR 0040, decision 5); it puts the embedded catalog package in place locally. Once per database: the rewrites of stored data a new build brings.

A member of a multi-member control-plane cluster does not own the database. When a member assembles a business generation, other members may be serving from the same data, so a business generation does none of these rewrites. But the steps were not given to anyone else either: only a single server, and a cluster of one member, do them at start. After a multi-member cluster is upgraded to a new build, the catalogs stay those of the old build, the recorded build does not change, and the data rewrites the new build brings do not happen.

A cluster upgrade comes in two kinds: one that changes the schema has a window in which every member has its business closed; one that does not replaces the members one after the other, with members of the old and the new build serving at the same time.

## Decision

1. **In a cluster the leader replays the embedded catalogs.** The leader replays the image catalog and the inference template catalog embedded in its build and records the build they came from; this is leader-only work: when the condition (decision 2) already holds at the start of a term it replays, and when it does not it keeps checking during the term and replays once it holds. A single server still replays at start, before it serves, and shares one implementation with the cluster and the offline migration command. Why: the database is shared by all members and can have only one writer; the last step of a rolling upgrade usually brings no new term, so one look at the start of a term is not enough.

2. **No replay while builds are mixed.** The replay runs only when every member reports the same build as the leader. "Every member" is every member of the confirmed membership, a spare included; a member that cannot be reached and a member whose business is closed both give no answer, and either means "not yet". Builds are not compared for newer or older. Why: a member of the old build that comes to lead during an upgrade does not write the old catalogs back.

3. **Each member provides the embedded catalog package itself, and the reference is written only once decision 2 holds.** Every member of the new build puts its own embedded catalog package in place locally when it assembles a business generation, and the leader has the database reference it only once decision 2 holds. The package remains a replicated material: a member that joins or lacks it later gets it from a holder like any other catalog package. This is an exception to ADR 0120 decision 7.2 (the bytes come from each member's own program, not through the write path that returns a reference after a majority holds them), and ADR 0095 decision 4 is unchanged; the premise is that a member that lacks a data-class file degrades instead of closing its business.

4. **Precedence is unchanged.** On a build change the embedded catalogs replace a catalog the administrator uploaded or updated online, and the same build keeps the last import, as on a single server (ADR 0040, decision 5). A cluster introduces no comparison of catalog versions.

5. **Rewrites of stored data that happen once per database belong to the leader, which runs them at the start of a term.** This ADR covers two: the one-time correction of the priority scheduling switch (it has its own record of being done and reads nothing after that), and turning the proxies of the network settings into proxy entries (it looks for the old settings rows each time and is done when they are gone). Such a step runs without the build condition when the previous build can still read the data it leaves, and under decision 2's condition otherwise; a step whose content changes gets a new record of being done. Deferred: tidying deployments' launch configuration (a business generation refuses to assemble while a row awaits tidying, so it has to happen before any business generation assembles and needs a rule of its own), generating the platform SSH key for the first time, removing catalog packages nothing references any more, and what belongs to one member's machine only.

## Alternatives not adopted

- **Replaying inside the upgrade's schema window.** In the window every member has its business closed and runs the new build, the safest moment; but an upgrade that does not change the schema has no window, and a release that only updates the catalogs is exactly that kind.
- **A last step of the cluster upgrade command.** The operator sees it and its moment is fixed; but it is a second implementation path, it does not run when members are replaced any other way, and a single server and a cluster no longer share one implementation.

## Consequences

- Once every member of a cluster has been replaced by the new build and has its business open, the leader replays within the current term; the replay can run in the middle of a term, while the cluster serves, the same kind of event as an administrator's upload or online update on a serving cluster.
- When the leader changes in the middle of a replay, the build has not been recorded and the new leader starts over; the replay is safe to repeat.
- While a member does not answer, the catalogs stay at the earlier build until it is back, removed or replaced; an operator must be able to see this state. A member that joins, or is put back on another build, after the replay returns the cluster to mixed builds and triggers no replay; when all members move to another build, that build's catalogs are replayed, as when a single server changes build.
- The leader reads the recorded build once at the start of every term; while it differs from its own, it asks every member for its build periodically during the term until the replay is done. On the same build it writes nothing.
- While removal is deferred, each change of build leaves one more catalog package on every member.

<!-- translation-source-sha256: 70a51630c5c67a3c8eae5318ea51c8eacc5f246cb6f9a9a7ac04a4ec3d06e99a # ADR 0151: In a cluster, the once-per-build and once-per-database start steps belong to the leader -->

<!-- translation-source-sha256: af041319eb0c6d5fea8dd02a9aa47fb7b2298f060cad77b7d29613eec5b14015 ## Background -->

<!-- translation-source-sha256: 10c6767aa94cc0ccc997de508d7dfd1442992e2be14f3c4c74b971c2c021007d ## Decision -->

<!-- translation-source-sha256: 6ac21c32aaf4364dd09f696baff8276e514daabea5f22f7029563eb020485d34 ## Alternatives not adopted -->

<!-- translation-source-sha256: b336263c60839a6134a6160a279208627a951f2fcff6800348d979c9d79bbeb8 ## Consequences -->
