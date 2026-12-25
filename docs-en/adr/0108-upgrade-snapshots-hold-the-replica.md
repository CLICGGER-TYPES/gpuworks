# ADR 0108: Upgrade Snapshots Take the Single-Member Replicated Database Directory as One Unit, Copied While It Is Stopped and Swapped Back Whole on Restore

Date: 2026-12-02 · Status: Accepted, implemented 2026-12-03 (GWKS-605, GWKS-606; supplements the console upgrade and `upgrade` snapshots of [ADR 0040](0040-signed-multi-source-distribution.md); amends the snapshot members of [ADR 0093](0093-install-steps-with-the-service-stopped.md) decision 2 step 4; resolves items 2 and 3 of the Consequences of [ADR 0093](0093-install-steps-with-the-service-stopped.md)).

- 2026-12-04 amendment to decision 2: the helper goes into the snapshot and comes back on a rollback, implemented 2026-12-04; see "Amendment (2026-12-04)" at the end.
- 2026-12-08 amendment (proposed, implemented 2026-12-09): the console refuses the shared-root layout as `shared_root`; see "Amendment (2026-12-08)" at the end.

## Background

In a build with the cluster runtime, the main database of a single server is the single-member replicated database directory `gpuworks.db.dqlite` (Raft metadata, member identity, log segments and Raft snapshots, written by the helper `gpuworks-dqlite`). Only a copy of it taken as a whole, while no process writes it, is a database that can be opened again.

Both upgrade paths were designed for SQLite only: the console upgrade takes an online snapshot of the current connection, which is refused on a replicated database and fails with a 500 without a code (and even if it succeeded, a rollback would leave a SQLite file beside the replicated database); the snapshot members of the command-line `upgrade` are only the SQLite set of files, so a rollback cannot bring the replicated database back.

On 2026-12-02 the user settled three points: the console upgrade stays supported on a single server with a replicated database; on the console path the replicated database is copied by the new release's first start, before it opens the database (decision 5); and the replaced replicated database is deleted once the restore completes (decision 6).

A multi-member cluster takes neither path (the console refuses with `cluster_member`, `upgrade` with `ErrClusterMember`); `cluster upgrade` handles it.

## Decision

1. **What the main database is depends on the build and the files together.** On the console path the running server states whether its serving backend is the replicated database (`selfinstall` is a leaf package and does not depend on store). The command-line path looks only at files: with `gpuworks.db` it takes the SQLite set, with `gpuworks.db.dqlite` it takes that directory, and with both it takes both (after a restore the state is as before the upgrade, and the next start judges it by the existing rules). Multi-member clusters are out of scope; no code is added.

2. **The snapshot members gain the replicated database directory.**
   - The directory is archived whole, in its own layout, as `data/gpuworks.db.dqlite/`; a symbolic link or special file is refused and no snapshot is written.
   - Member order: the database (the SQLite set, the replicated directory), `master.key`, `server.yaml`, the helper `bin/gpuworks-dqlite` (when present), and the binary last. The three snapshots (command line, `install` after stopping the service, console) use one member list. (2026-12-04 amendment)
   - The runtime lock `gpuworks.db.runtime.lock` and the helper lock `gpuworks.db.dqlite.helper.lock` are not archived: they are not data.
   - ~~The helper is not archived~~: superseded by "Amendment (2026-12-04)".
   - With a single member, the helper writes nothing outside the replica directory: `<dir>.helper-tls` (only with transport encryption), `cluster-enrollment/config.json`, `gpuworks.db.join`, `gpuworks.db.maintenance` and `.material-*` exist only on cluster members, which are excluded; the Unix socket is an abstract address, not a file. A file added beside the replica directory later is checked against this list to decide whether it goes into the snapshot.
   - This amends ADR 0093 decision 2 step 4: the snapshot `install` takes after stopping the service also includes the replicated directory.

3. **Copy only while the database is stopped, and prove it is stopped with the locks.**
   - Before copying, take the runtime lock and then the helper lock without creating files, and release them once the copy is done; if either is held the copy is refused (a server, a maintenance command or a helper still uses the database). The locks go with the file descriptions, so there is no "stale lock".
   - Taking the locks is retried for up to 10 seconds. That bounds only the delivery of `Pdeathsig` to the helper after the server exits, not a slow close: when the service manager stops the service or the console restarts it, the server has already waited for the helper to exit.
   - A replicated directory without its lock file is an anomaly and is refused; no lock file is created on its behalf (a lock file created by root would keep the service account out for good).
   - No online copy of a running replicated database: a stopped directory is exactly what a restart after a crash would see, and a single member loses no acknowledged write.

4. **Command-line `upgrade`: copy after stopping the service.** The snapshot is written after the service is stopped and its listen address is confirmed released. Before stopping, it checks that the snapshot fits (the same check as `install`, a conservative estimate), and refuses with nothing changed if it does not. The database may still grow after the check; writing the snapshot then fails, and `upgrade` starts the old version again as it already does. A rollback stops the service before restoring (an unhealthy new server still holds the runtime lock); when the stop fails or the lock stays held, it neither restores nor starts, and prints the snapshot path and the restore steps.

5. **Console upgrade: copied by the new release's first start, before it opens the database.** A running server cannot stop its own database and copy it, so the replicated part is deferred until the old server has exited:
   - **Staging (old release)** takes no database snapshot, only `master.key`, `server.yaml` and the binary, and the upgrade marker records `replica_pending: true` (an older marker has no such key and reads as `false`; it cannot be derived from anything else).
   - **Count first, then copy.** Every start of the new release counts itself in `GuardStart` first and then looks at `replica_pending`: when the count is past the limit and the copy has not happened, it is handled as a failed copy; otherwise it takes the locks by decision 3, checks space (during the rewrite the old archive and the temporary archive exist together, and pruning waits until the upgrade is confirmed, so the old archive's size, the size of the other members unpacked from it and the replica directory's size together must not exceed the free space of the filesystem holding `backups/`), copies, rewrites the original snapshot's non-replica members together with the newly copied directory into one new archive (a temporary file then renamed), and clears `replica_pending`. A process that dies mid-copy cannot loop forever: the count still grows, and when it runs out the release falls back. Data written between staging and the old server's exit is in the snapshot too.
   - **A failed copy** (a held lock, no space, a read or write error, the count used up): the new release does not open the database and falls back at once: it restores only `master.key`, `server.yaml` and the binary (the database was not touched), records a failed upgrade and exits, and the service manager starts the old release. The console only shows "rolled back"; no code is needed.
   - **An error in `GuardStart` keeps the database closed.** When the marker carries `replica_pending`, or the data directory holds a journal written under this decision, any error of `GuardStart` makes `serve` exit non-zero before building the app; it never opens or migrates a replicated database with no snapshot. The service manager retries when it starts it again.
   - **A marker discarded as another release's** that carries `replica_pending` is deleted together with its snapshot, which has no database.
   - **Protocol version.** The console upgrade protocol `ConsoleUpgradeProtocol` goes up to 2, meaning "the first start completes the replicated database snapshot". When the main database is a replicated one, the target must have protocol 2; a SQLite main database still needs only 1. Otherwise it is refused with `*ConsoleProtocolError` and the product code `SERVER_UPGRADE_CONSOLE_PROTOCOL_TOO_OLD` (parameters `release`, `required`), before the snapshot and the binary swap, with nothing changed; the text points to `gpuworks upgrade --archive` on the host.
   - The SQLite online snapshot function returns an error saying it applies to SQLite only when used on a replicated database.

6. **Restore: write the journal first, data before the binary, and swap the replicated database back whole.**
   The restore journal `.restore-in-progress` is one named type, `restoreJournal` (`kind`, `archive`); `kind` has a single value, `upgrade-snapshot`. The store already checks this file before opening a database (`store.CheckRestoreCompleted`), so while the journal exists no server starts on half-restored data, nor creates an empty database because it finds no replica directory.

   **The journal is written only when the snapshot holds replica members.** Steps 1 to 8 below are for such a snapshot; a SQLite-only snapshot is restored as before, see the end of this decision.

   The steps of `restoreBackup`:
   1. **Recognise the journal.** When `.restore-in-progress` exists: if it is a `restoreJournal` of kind `upgrade-snapshot` whose `archive` is this snapshot, it is kept and the restore carries on; an empty file, non-JSON, another `kind` or another snapshot is someone else's, and the restore is refused, touching nothing and never rewriting it.
   2. **Read the archive once.** Check that every member has a place and compute the size to extract; when there are replica members, take the locks under decision 3 and hold them through step 8.
   3. **Write the journal** (created exclusively when absent), before any member is written.
   4. **Extract the replica** (when the snapshot has `data/gpuworks.db.dqlite/`): first remove any `.gpuworks.db.dqlite.restore` left from before, then extract the snapshot's directory there in full, directories `0700` and files `0600`, each fsynced. It is always extracted from scratch, never continued from a half-extracted directory. When the data directory's filesystem cannot hold one extracted replica, step 5 is done first and `.replaced` deleted before extracting: the replaced database is to be deleted anyway (the user's decision), the journal keeps starts out, and an interruption is finished by the next run.
   5. **Move the current replica aside**: rename `gpuworks.db.dqlite` to `.gpuworks.db.dqlite.replaced`. If `.replaced` already exists, an earlier restore went through this step, and the current `gpuworks.db.dqlite` (if any) can only be the copy an earlier step 6 put in, so it is deleted. This holds because step 6 is a single rename.
   6. **Put the replica back**: rename `.restore` to `gpuworks.db.dqlite`.
   7. **Other data members**: when the snapshot has `data/gpuworks.db`, first delete `-wal` and `-shm`, then write it back with its `-wal` and `-shm`; when the snapshot has no SQLite file but has a replica, delete `gpuworks.db` and its `-wal`, `-shm` and `-journal`, which can only be the failed new version's. Then write back `master.key` and `server.yaml`. Each file is written to a temporary file and renamed.
   8. **The binary last**, then delete `.replaced`, fsync the data directory, delete the journal, and finally release the locks. `GuardStart` has released them before the app is built: the store takes the runtime lease again on a new file descriptor in the same process, and flock excludes across descriptors too.

   - **Every step can be run again**: when interrupted, running it again gives the same result as one complete run; wherever the interruption falls, the next binary to start sees the journal first and finishes the restore first, so an old binary never opens a migrated replicated database.
   - A snapshot without a replicated member leaves the existing replicated directory alone.
   - **A SQLite-only snapshot writes no journal** and follows the existing way (delete `-wal` and `-shm` first, each member a temporary file then renamed, the binary last): it can already be redone safely, and a journal would make an old binary that does not know it refuse to start forever after an interruption. A snapshot with a replicated member does not have this problem: the old binary it brings back necessarily knows the journal.

7. **Who owns the restored files, and the next start finishing an interrupted restore.**
   - When root restores (a command-line rollback), every file and directory the restore creates gets the owner and group of the directory it is in at creation; when the service account restores, they are born the service account's. If root is interrupted before handing ownership back, the service account can still finish the restore. When root writes a snapshot, the archive likewise gets the owner of `backups/`, with the mode of the existing policy (`0600`, or `0640` with the service group).
   - Every start's `GuardStart` looks at the restore journal first: a journal of this decision is finished first, then the upgrade marker is handled and the database opened; another's is left alone, and the store refuses as usual and names the file; when the snapshot in the journal is missing or cannot be opened, it exits non-zero and gives the snapshot path.
   - After an interrupted command-line rollback the service stays stopped until the next start finishes the restore. In the old shared-root layout the service account cannot do the last step, so `upgrade` that meets a restore journal of this decision upgrades nothing; it only finishes the restore, hands ownership back, starts the service and exits (the command root runs is in the [command reference](../reference/cli.md#gpuworks-upgrade)). The command-line `upgrade` does not check the target release's console protocol, so a binary on disk from before this decision that sees the journal is refused by the store but cannot finish the restore; a binary from after this decision has to handle it. The console path refuses this layout (for the reason see "Amendment (2026-12-08)").
   - Ownership after the restore is as usual: after a command-line rollback ownership is handed back, and the replicated directory stays owner-only by ADR 0093 decision 6.
   - The file names of the runtime lock, the helper lock and the restore journal are written once each in store, selfinstall and the helper, and one test compares them.

## Trade-offs

- **Copy on the new release's first start vs before the old server exits.** The latter sits on the exit path: under SIGKILL the snapshot is incomplete while the binary is already swapped, and it still needs the new release to recognise it and a protocol bump. In `GuardStart` the copy and the restore share one place and one account, before the database is opened, and falling back after a failure is only a binary swap. The user chose the former.
- **Online image vs cold copy.** Restoring an image would mean running the helper and the cluster restore flow inside `GuardStart`, and losing the writes after staging; a cold copy needs only the files and the two locks.
- **Console refuses a replicated database vs supports it.** Refusing would lose the console upgrade once a single server moved to a replicated database. The user chose to support it; refusal is kept only for targets whose protocol is too old.
- **Rename back vs `renameat2(RENAME_EXCHANGE)`.** An exchange exists only on Linux and still has to handle a half-done swap; a journal plus repeatable steps behaves the same on every platform.
- **Delete the replaced replicated database vs keep it.** The replaced database was migrated by the new release and the old one cannot use it, the same as a SQLite rollback overwriting `gpuworks.db`. The user chose to delete it.

## Consequences

- On a single server with a replicated database, when `upgrade` or a console upgrade cannot start, it returns to the previous release and the replicated data from before the upgrade; the console snapshot holds the writes after staging and before the old server exited (the SQLite console snapshot is still the one taken at staging).
- A known gap is not filled here: after `replica_pending` is cleared, if the rollback restore after the count runs out fails before the journal is written, `serve` still opens the migrated database with the failed release (a separate ticket).
- Snapshots grow (a replicated database is larger than SQLite with the same data); the number kept does not change; `upgrade` before stopping, the console on its first start, and the restore each check space.
- A snapshot with a replicated directory can be restored only by a release from after this decision; on both automatic rollback paths the restore is run by a release from after this decision.
- A build with the cluster runtime from before this decision still fails at staging with a 500 without a code. So the first release that makes single servers use a replicated database by default must already include this decision and [ADR 0112](0112-server-unit-kill-mode-mixed.md).
- The console upgrade protocol goes up to 2: on a replicated database the console cannot install a release with protocol 1; SQLite is not affected.
- (Superseded by "Amendment (2026-12-04)") Neither `upgrade` nor the console upgrade replaces the helper.
- New product code `SERVER_UPGRADE_CONSOLE_PROTOCOL_TOO_OLD`, with en/zh text.

## Amendment (2026-12-04): the helper goes into the snapshot and comes back on a rollback

Status: Accepted (decided by the product owner, GWKS-698), implemented 2026-12-04. Supersedes "the helper is not archived" in decision 2 and "does not replace the helper" in "Consequences".

**Background.** The enterprise edition's install hook puts the helper that sits beside the upgrading binary into the installation directory before the snapshot, and the snapshot did not hold it, so after a rollback the old server sat beside the new helper; once the helper protocol goes up, the server cannot start after a rollback.

**Decision.** The helper is one of the things an upgrade replaces, so it goes into the snapshot, and every rollback path puts it back.

1. **Snapshot members.** When `gpuworks-dqlite` sits beside the binary it is archived as `bin/gpuworks-dqlite`, after `server.yaml` and before `bin/gpuworks`; when it does not, nothing is written (open-source builds' snapshots are unchanged). The three snapshots use one member list.
2. **Restore.** The helper goes back together with the binary, after the data, helper first and binary second. Every rollback path does this:
   - the rollback when a command-line `upgrade` cannot start;
   - the `GuardStart` rollback once a console upgrade has used up its starts;
   - the immediate fallback of ADR 0093 amendment R3 (which leaves the database alone but puts the helper back);
   - the manual restore steps given when `install --dir` fails after stopping the service.
3. **The hook runs after the snapshot.** `upgrade` first renders the service unit again and reloads systemd (under systemd only, so the stop already acts on the new unit, ADR 0112; a launchd plist is not rewritten), stops the service, confirms the addresses are released and writes the snapshot, and only then runs the install hooks, reloads systemd and hands the tree back, before the binary is replaced. A failing hook is handled as a rollback: the snapshot comes back and the previous release starts as usual.
   - For an upgrade with service-stopped steps, the two read-only checks (reading back the snapshot, and checking the staged release again after the snapshot) come before the hook: a refusal deletes the snapshot and starts the original release, with truly nothing changed. A failure after the hooks have run (such as failing to write the pending-install record) is always a rollback from the snapshot, which is no longer removed; a failure after the journal is written still stops as in ADR 0093 amendment R2, without rolling back.
4. **The staged helper is put in place on every upgrade.** When a build that registered service-stopped steps stages the helper from the archive, it puts it in place before swapping the binary whether or not the staged release has steps to do (replacing ADR 0093 amendment R2's "only when there are steps"). The hook runs first and the staged helper is placed afterwards, so the helper in place is the upgrade target's.
5. **History.** After a command-line rollback puts the snapshot back, the installation history entry records `rolled_back: true`, as for a console rollback.

**Consequences.**
- A release that raises the helper protocol can be installed with the command-line `upgrade`, and a failure returns to the old release and the old helper; the console upgrade does not replace the helper, so such a release cannot be installed from the console (it rolls back by the console rules); the console snapshot holds the helper all the same, and its rollback puts back the one installed before staging.
- A failed hook goes from "nothing changed" to "stop the service, write the snapshot, roll back"; whether it can be checked before stopping is left for later.
- When the hook runs the service is stopped, so a plugin host-step hook can open the database as root on a replicated database and run migrations; this happens after the snapshot, so a rollback can restore it.
- Releases from before this amendment cannot restore a snapshot that holds the helper; the enterprise edition is not released yet, so there is no compatibility handling.
- The snapshot gains one file (about 8 MiB).

## Amendment (2026-12-08): the console refuses the shared root as `shared_root`

GWKS-919, proposed, implemented 2026-12-09. Before the write probe, the console first asks whether the installation directory is the shared root (the same check the installer, upgrade and uninstall use), and if so refuses with the reason `shared_root`, whether or not the directory is writable at the moment; other installation directories the service account cannot write still give `not_writable`. Why: the `not_writable` text suggests granting the service account write access, which in the shared root is exactly what would give the service account control of files root runs again; and an unmigrated shared root passes the write probe, so the upgrade would fail only during execution. From `install_dir` the console gives `sudo <install_dir>/gpuworks upgrade`. Restore and handing ownership back are unchanged.

<!-- translation-source-sha256: fbaa420ff0f855c2211fb9d8e64cf47c4109b4d39b41be000296a253860d39f5 # ADR 0108: Upgrade Snapshots Take the Single-Member Replicated Database Directory as One Unit, Copied While It Is Stopped and Swapped Back Whole on Restore -->

<!-- translation-source-sha256: 677386bd53402028f9ee91d5385f8668feef8a1ee9e9c78b9a8612c611863a11 ## Background -->

<!-- translation-source-sha256: 06d32181e08e10441a26ff11ec87f76932467214245192022bf331dbfa1a34a6 ## Decision -->

<!-- translation-source-sha256: c8f2be89d5781a1adf65d496828a996aa4b99513c486dee7bd72b2c0edb43469 ## Trade-offs -->

<!-- translation-source-sha256: 120ff2d9ef6d9eb4dbb2b736aeaaf94a5b2aea5fc11cefd27ddd45438be61060 ## Consequences -->

<!-- translation-source-sha256: 3b5054720b5f010b6e52f12b549081ce2b48b491922c711eff6ed69365fa0361 ## Amendment (2026-12-04): the helper goes into the snapshot and comes back on a rollback -->

<!-- translation-source-sha256: 6ed649843a47c09677d94cfa7394b885da414de03445b795acc7bc0505456ded ## Amendment (2026-12-08): the console refuses the shared root as `shared_root` -->
