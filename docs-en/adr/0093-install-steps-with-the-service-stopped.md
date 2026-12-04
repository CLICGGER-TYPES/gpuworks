# ADR 0093: A Separately Built Server Can Add Install Steps That Run With the Service Stopped; a Build With the Cluster Runtime Uses One to Convert a SQLite Main Database to a Single-Member Replicated Database

Date: 2026-12-01 · Status: Accepted (adds a `cli.Options` extension point to [ADR 0070](0070-extension-tiers-and-edition-boundary.md), used by the cluster runtime of [ADR 0080](0080-cluster-engine-behind-a-runtime-seam.md); does not change the `InstallHook` contract). Amendment proposed on 2026-12-03: an enterprise binary's `install` and `upgrade` convert a SQLite single node, upgrades driven by an already-shipped binary are refused with a code, and the community edition's `upgrade` and console upload do not change; it replaces decisions 3 and 7 and the last item of Consequences and amends two points of decision 2; see "Amendment (2026-12-03)" at the end

## Background

A separately built server adds to the command line through `cli.Options`: modules, extra subcommands, and install hooks (`selfinstall.InstallHook`). An install hook is a host step. `install` runs it before writing the service definition and starting the service, and `upgrade` runs it after staging the new release and before stopping the service. Either way, the previous service may still be running.

In a build with the cluster runtime (`linux && dqlite`), a single node's main database is a single-member replicated database (`gpuworks.db.dqlite`). Such a build refuses to start over an existing SQLite main database (`gpuworks.db`) and does not convert it itself (`store/runtime_dqlite.go`). The offline conversion function `store.ImportRuntimeSQLite` exists: it converts in place, keeps a consistent backup of the database and archives the source. But no command or install step calls it, so a SQLite single node switched to a build with the cluster runtime does not start.

The conversion has preconditions that none of the existing install hooks can meet:

- The service must be stopped: the conversion needs the database to itself, and old binaries do not honor the runtime lock.
- It must run as the user the service runs as: the replicated database directory must be owned by the uid running the service (`runtime_dqlite.go`), while `install` runs as root.
- The source must be at the current schema: an older database is first migrated with the SQLite backend.
- The original `master.key` must be there: the conversion never generates a new key.
- The data directory must hold no unfinished restore or conversion.

Only the new build's own binary can do this. `upgrade` runs the installed, older binary:

- it takes only the archive member named `gpuworks` (`stageUpgradeBinary`);
- it starts the new binary itself, probes it for 60 seconds, and restores its snapshot when the probe fails.

On that path the only code of the new build that runs before the probe is `serve`. There is no database helper `gpuworks-dqlite` beside `serve`, because the old `upgrade` does not place one. Even with one, a conversion longer than 60 seconds would have the snapshot restored over a half-converted directory.

A single-member replicated database used to exist only on cluster members installed with `cluster install`, and the ordinary command line still treats the data directory as holding a SQLite file:

- When `install`, `upgrade` and a rollback hand the tree to the service account, they run `chmod -R g+rwX` over the whole data directory and set setgid on its directories (`selfinstall/user.go:104-107`). The replicated database directory must be reachable by its owner only (`store/runtime_options.go:146-147`), so a single-member replicated database installed by `install` is refused at the service's next start.
- `reset-password`, `migrate`, plugin commands and extra subcommands only know `gpuworks.db` and open it with SQLite.
- The snapshots of `upgrade` and the console upgrade were designed for SQLite only.

## Decision

1. **Stopped-service steps: `selfinstall.ServiceStoppedStep`, registered through `cli.Options.ServiceStoppedSteps`.**

   ```go
   type ServiceStoppedStep interface {
       // Check is read-only; pending means Apply has work to do.
       Check(ctx context.Context, run Runner, layout Layout) (pending bool, err error)
       // Apply runs while the service is stopped.
       Apply(ctx context.Context, run Runner, layout Layout, account ServiceAccount) error
   }
   ```

   - `ServiceAccount` is the user the service runs as: its name, its uid, and the gid of the unit's `Group=` (used by the process-credentials branch; for sudo see decision 4) (the user's primary group without one; 0 for a root service; whoever runs `install` for a detached one). `Check` gets no account: on a fresh install the service account is created after `Check`.
   - Steps run in the order registered.
   - Both methods must be idempotent, because running `install` again after a failure repeats them.
   - A build that registers no stopped-service step has the same command-line behaviour as before.

2. **Order inside `install`.** Applies only to builds that register stopped-service steps.

   > Only in builds that register stopped-service steps: step 4's pending-install record is now also written by `upgrade`; `install` takes the upgrade lock and, in step 4 when it writes the record, removes this installation's console upgrade marker. See R2 and R3 of "Amendment (2026-12-03)" at the end (proposed).

   1. **Cluster members.** In a build with stopped-service steps, `install` always refuses the data directory of a control-plane cluster member (`selfinstall.ClusterMember`), whether or not a step has work, and changes nothing. Members are installed and upgraded by the cluster commands.
   2. **`Check`.** Runs after preflight and before the binary is replaced and `server.yaml` or data is written; a refusal leaves all of them untouched. Migrating a legacy shared root and recording layout changes happen before preflight, as before.
   3. **Stop and confirm.** Only when a step reports `pending` does `install` stop the service. It first confirms the snapshot fits (the sizes of its members within the free space of the filesystem holding `backups/`), then stops the existing installation's service, using the service mode that installation recorded. With no installation on record (a database in the data directory but no `server.yaml`), preflight's address check stands in for the stop; when `--skip-check` skipped it, install refuses. After the stop it confirms that the listen addresses in `server.yaml` are released, as `upgrade`'s `checkAddrsReleased` does. If they are not, it refuses and starts the service that was running again.
   4. **Snapshot.** The same snapshot `upgrade` takes, written to `backups/` and named after the installed release (`unknown` with no installation on record): the old binary, `gpuworks.db` with its `-wal` and `-shm`, `master.key`, and `server.yaml`. Nothing has changed yet, so the snapshot is a complete way back, also from an in-place migration of an older schema later.

      **The way-back record.** The way back follows `.gpuworks-pending-install.json` in the data directory and is never guessed from release ids, because an open-source build and a separately built server of one tag report the same one. The record is not a fact about the installation. It describes one install that has not completed, in four fields:
      - `snapshot`: the snapshot that install took before it changed anything;
      - `replaced_sha256`: the sha256 of the binary inside that snapshot (the one being replaced);
      - `installed_sha256`: the sha256 of the binary that install put in place;
      - `data`: a fingerprint of the database content, that is the sha256 of `gpuworks.db` and of its `-wal` (a missing `-wal` counts as an empty one), and whether the replicated database exists. It is refreshed to what a failure after the stop left. `-shm` and modification times are left out: a step's `Check` that opens the database read-only rewrites `-shm` and, after a clean close, creates an empty `-wal`, and neither is a change of data. `install` reads the whole database for its snapshot anyway, so the hash costs about the same (around 150 MiB/s on a loaded build machine).

      After the stop, `install` follows this table. "The one the recorded install put in place, database unchanged" means the installed binary's sha256 equals `installed_sha256` and the database fingerprint equals `data`.

      | Record | Snapshot | Installed binary and database | Action | Record becomes |
      |---|---|---|---|---|
      | present | present | the one the recorded install put in place, database unchanged | reuse the recorded snapshot, take none | `installed_sha256` set to this binary, `data` to the current one |
      | present | absent | the one the recorded install put in place, database unchanged | the way back is the cold backup; take none (it would hold the failed build) | as above |
      | present | any | `replaced_sha256` (A restored by hand) | fresh snapshot | a new record |
      | present | any | anything else (D upgraded to since, or a changed database) | fresh snapshot | a new record |
      | absent | — | not this binary | fresh snapshot | a new record |
      | any | — | this binary, outside the first two rows | fresh snapshot (keeps the newest data); the way back is the cold backup, since that snapshot holds this release's binary | removed |

      A new record is `{the fresh snapshot, the binary it holds, this binary, the database now}`. After a fresh snapshot every step's `Check` runs again, since writing it may have used up space a step needs. A refusal then removes that snapshot and starts the service that was running again. Refusals around the stop claim only that this run changed nothing; when the record shows an earlier run already replaced the binary, they say so and name the way back.

      The record is removed after any of these events, because no install is pending any more:
      - `install` completes (the service started and passed its health check);
      - an `install` finds no step reporting work and completes with a healthy service (when an `Apply` succeeded but the service did not start, the recorded snapshot is still the way back);
      - a command-line `upgrade` succeeds;
      - a console upgrade is confirmed.

      A record that was not removed cannot make `install` reuse an out-of-date snapshot. This covers an upgrade or install by an older binary that does not know the record, and a service that started but never became healthy:
      - a binary installed since differs from `installed_sha256`;
      - a server that ran on the database changed its fingerprint.

      If either does not match, the table falls through to "anything else" and takes a fresh snapshot.
   5. **Install as usual.** Replace the binary, write `server.yaml`, run the install hooks, write the service definition, hand the tree to the service account.
   6. **`Apply`, then start.** Before the service starts, `Apply` runs with the `ServiceAccount`.

   On any failure after the stop and before the service starts (not only `Apply`'s, but also writing the configuration, the install hooks, the service definition and the hand-over), `install` does not start the service and returns at once; the service stays stopped. The error names three things: the cause, the snapshot path, and how to restore from the snapshot (with the service stopped, put the snapshot's `bin/gpuworks`, `data/*` and `server.yaml` back, then handle a half-done conversion as the `recovery.txt` in its operation directory says). `install` does not switch back to the previous release by itself: when the conversion fails, the service stays stopped and the data is untouched, and the operator decides whether to go back or fix the cause and run it again.

   When no step reports `pending` (for example, repairing an installation that is already replicated), `install` is the same as before: no stop, no snapshot, and a restart at the end.

3. **`upgrade` and the console upgrade run no stopped-service step.**

   > Replaced by R1 to R3 of "Amendment (2026-12-03)" at the end (proposed); the original text is kept.

   - `upgrade` is run by the installed binary, whose steps belong to the old release. Started from an open-source or older build, it has no steps at all, so a check run by it cannot stop the upgrades that need stopping.
   - Converting inside `upgrade` is not safe either. The snapshot `upgrade` restores when the new release does not start holds only the SQLite files: converting inside `upgrade` and then rolling back leaves a published replicated directory beside the restored `gpuworks.db`, which the next conversion refuses. Nor should a conversion be bound by the 60-second probe.
   - So data changes that need the service stopped happen only in `install`. An upgrade to a build with the cluster runtime over a SQLite main database ends with the new server not starting and `upgrade` rolling back as usual; the refusal in the log (decision 7) names the `install` to run.

4. **Running as the service account: `Command.As`.** `selfinstall.Command` gains `As *ServiceAccount`, and `ExecRunner` then runs the command with that uid and gid:
   - when the effective user is root, by setting the process credentials, with no supplementary groups;
   - when the effective user is that account, as it is;
   - otherwise through `sudo -u '#<uid>' -- env -i <environment> <command>`, with no `-g`: sudo gives the account its own primary group and its supplementary groups from the group database (initgroups). Whatever the account's primary group, a sudoers rule that allows running as that account (the usual `(ALL) ALL` included) allows this; a `-g` other than the primary group is refused by such rules. The native files the conversion writes are owner-only, so their group does not matter, and the hand-over afterwards gives the whole tree to the service group.

   A command with `As` gets a fixed minimal environment (`PATH`, `HOME=/`, `LANG=C`), and its working directory is the one the caller names (the conversion step uses the data directory). Through sudo, `env -i` clears the variables sudo adds, so the child sees the same environment whether root runs it directly or it goes through sudo, and nothing of the caller's, such as `GPUWORKS_DQLITE_BIN` or `GPUWORKS_MASTER_SECRET`, reaches it.

   A stopped-service step that works on the database uses it to run the installed binary again; the database work happens in that child, and new files belong to the service account from the start. The child runs the very binary that is about to serve, so the database is migrated to the schema it will use.

5. **A replicated database directory counts as an existing database.** When the data directory holds only `gpuworks.db.dqlite` and no `gpuworks.db`, `install` treats it as an existing database too: it neither asks for nor records an initial admin password.

6. **When the tree is handed to the service account, the replicated database stays owner-only.**
   - `install`, `upgrade` and a rollback still share the whole data directory with the service group.
   - After that, `gpuworks.db.dqlite` and the conversion operation directories (`.gpuworks-sqlite-import-*`, which hold a copy of `master.key`) get `chmod -R go-rwx`, and setgid is cleared on their directories.
   - Their owner becomes the service account as usual.

   This applies to every build: a data directory without a replicated database is unaffected.

7. **A build with the cluster runtime that refuses a SQLite main database says how to fix it.**

   > Replaced by R4 of "Amendment (2026-12-03)" at the end (proposed); the original text is kept.

   - The refusal is a `*store.SQLiteConversionRequiredError` carrying the database path and the install directory.
   - The English text: unpack this release and run its binary's `install --dir <install directory>`, which converts the database before the service starts; the source was left unchanged.
   - It only reaches the server log and the start failure's output, so it has no product code.

8. **The conversion is decided and done in one place, behind `linux && dqlite`.** `store.InspectRuntimeSQLite(dataDir)` is read-only, for `Check`; `store.ConvertRuntimeSQLite(ctx, dataDir)` is for `Apply`. Both use the same table, and every result is typed, for callers to tell apart with `errors.As`:

   | Data directory | Result |
   |---|---|
   | `gpuworks.db.maintenance` (an unfinished conversion) or the restore marker | `*RuntimeConversionInterruptedError`; nothing changes |
   | both `gpuworks.db` and `gpuworks.db.dqlite` | `*RuntimeConversionConflictError`; nothing changes |
   | only `gpuworks.db.dqlite` | nothing to convert |
   | neither | nothing to convert (fresh install) |
   | only `gpuworks.db` | to convert |

   When there is something to convert, `InspectRuntimeSQLite` first checks what would make the conversion fail. If any of these does not hold, it returns a `*RuntimeConversionPreconditionError` with the reason and its parameters:
   - `master.key` exists and is not empty (an installation that provides its key only through `GPUWORKS_MASTER_SECRET` is not supported: the variable does not reach the conversion process);
   - the source's schema version is not newer than this build's;
   - the filesystem of the data directory has at least three times the size of `gpuworks.db` plus `-wal` free. One copy is the consistent backup `backup.db`; the replicated directory holds up to two, because the imported rows are first written to the Raft log and dqlite then takes a snapshot of them, and the two coexist for a while. The source is archived by rename and takes no extra space. `install`'s snapshot is not counted here; decision 2 step 3 checks it separately. If the space the snapshot took after `Check` makes the recheck inside `Apply` fail, the source is untouched and the snapshot is the way back.

   `ConvertRuntimeSQLite` runs as the service account. It first checks that the data directory is its own (`install` hands the tree to the service account before `Apply`; when the service account is root or the service is detached it does not, and an owner mismatch is refused with `ConversionOwner`). Then, when the source lacks any migration this build knows, it migrates it in place to the current schema with the SQLite backend, and finally hands it to `ImportRuntimeSQLite`. A source with every migration is never opened for writing, so on a failure it is unchanged byte for byte; a migrated source has `install`'s snapshot as its way back. On success it returns the operation directory; on failure a `*RuntimeConversionError` with the database path and the operation directory.

   Failure codes and their text belong to the build that registers the step: the command line has no locale, and the core only provides the typed results with parameters. The values of `RuntimeConversionReason` are internal selectors, never on the wire; the build maps each to its own UPPER_SNAKE product code (ADR 0067).

## Extension level

- Today: the only install-time extension is the install hook, which runs while the service is still up. Hooks are compiled into the same binary and registered through `cli.Options`, one seam: L1 ([ADR 0084](0084-extension-levels-and-table-kind-registry.md) decision 1).
- Target: stopped-service steps are L1 too. The core decides:
  - when they run;
  - what state the service is in and whether there is a snapshot;
  - which user they run as.

  The build only decides what to do. Nothing is opened to L2 or L3, so the criteria need no point-by-point answer. A build that registers no stopped-service step behaves as before.

## Trade-offs

- **Converting in `install` vs at `serve` start.** Converting at start would cover an `upgrade` started by an old binary, but that path has no database helper, and a conversion longer than the 60-second probe would have the snapshot restored over a half-converted directory, which is not safe. Converting in `install` asks the operator to run `install` with the new package's binary: one command more, in exchange for no time limit, a stopped service on failure, and a snapshot to go back to.
- **A new extension point vs letting an install hook stop the service.** A hook knows neither the service mode (systemd, nohup, launchd) nor the service account; stopping the service from a hook would copy the core's service management. The core stops, confirms, snapshots and drops privileges; the build only writes the data step.
- **Running as the service account vs running as root and changing owners afterwards.** Changing owners after a root conversion needs to know every file of the replicated database. The helper decides its file layout itself, and the core should not enumerate it on its behalf. Run as the service account, the files are right from the start.
- **Process credentials or `sudo -u` vs `setpriv`.** `setpriv` may be missing on minimal systems, and run as root it carries the caller's whole environment into the child. `install` already relies on root or sudo, so no dependency is added.
- **Switching back automatically vs stopping.** Switching back would be easiest for the operator, but the behaviour on a failed conversion is decided: the service stays stopped, the data is untouched, and the output names the cause and the recovery steps. With the snapshot, going back is a few documented commands rather than only the cold backup taken before.

## Consequences

- In a build with stopped-service steps, `install` stops the service when it has work. The downtime includes the snapshot and the conversion and grows with the database. Without work, nothing changes.
- The confirmation after the stop only looks at the listen addresses. An old server process started by hand on other addresses, which does not honor the runtime lock, is not seen; the install manual asks operators to stop every server process first.
- **A single-member replicated database still has three gaps on the ordinary command line, split into four tickets (GWKS-603 to GWKS-606), each with its own ADR.** Until they are closed, the ordinary single-node release build cannot be switched to a build with the cluster runtime. The first release that makes single nodes use the replica by default must also contain [ADR 0108](0108-upgrade-snapshots-hold-the-replica.md) and [ADR 0112](0112-server-unit-kill-mode-mixed.md) (the unit moves to `KillMode=mixed`; otherwise every graceful stop of a single node on the replica ends in `exit 1`).
  1. **Maintenance commands open the database with SQLite only** (`reset-password` is GWKS-603, the rest GWKS-604; for both, the proposed fix is that `store` gives the backend the build serves with).
     - `reset-password` only knows `gpuworks.db`, so the admin password cannot be reset on a replicated database (`cli/main.go:455-476`).
     - `migrate`, plugin commands, extra subcommands (`cli.Env.OpenMaintenanceStore`) and the resource inventory of `uninstall` open `gpuworks.db` with SQLite (`cli/maintenance_store.go:15-16`, `cli/plugin.go:137`, `cli/uninstall.go:104`). This creates an empty SQLite file beside the replicated database, and the next start is refused for it.
  2. **The console upgrade's snapshot was not designed for a replicated database** (GWKS-605). It runs `VACUUM INTO` on the live connection (`store/snapshot.go:30`) and restores into `data/gpuworks.db` (`selfinstall/inservice.go:135-146`). This path was never validated on a replicated database, and a restore leaves a SQLite file beside it.
  3. **The members of `upgrade`'s snapshot are only the SQLite files** (GWKS-606; `selfinstall/backup.go:31-39`). With a replicated main database, the automatic rollback after a failed upgrade does not bring the database back.
- `upgrade` does not replace the database helper. That has no effect while the helper's protocol version (`cluster.HelperProtocolVersion`) stays the same.
- (Replaced by R2 of "Amendment (2026-12-03)" at the end, proposed; the original text is kept.) An `upgrade` started by a binary that knows no stopped-service step, to a build with the cluster runtime, has no early check and fails only after the 60-second probe. Asking the staged binary whether it can open this data directory, as `upgrade` already asks it for its edition line and console upgrade protocol, would be another way; this ADR does not do it.

## Implementation status

Implemented: `ServiceStoppedStep`, `cli.Options.ServiceStoppedSteps`, the points where `install` runs them (refusing cluster members, `Check`, the stop and its confirmation, the snapshot, `Apply`), `Command.As`, counting the replicated database directory as an existing database, keeping it owner-only when the tree is handed over, `SQLiteConversionRequiredError`, and `store.InspectRuntimeSQLite` and `ConvertRuntimeSQLite`. The four tickets under Consequences are outside this ADR's implementation.

## Amendment (2026-12-03): An Enterprise Binary Converts a SQLite Single Node When It Upgrades It; the Community Edition's `upgrade` and Console Upload Do Not Change

Status: Proposed. This section replaces decisions 3 and 7 and the last item of Consequences, and amends two points of decision 2. Both points apply only in builds that register stopped-service steps:
- the pending-install record is now also written by `upgrade` (R2);
- an `install` with stopped-service steps takes the upgrade lock and removes this installation's console upgrade marker when it writes the record (R3).

### The product owner's decisions

1. **Option A (2026-12-03; GWKS-583, enterprise ADR 0039).**
   - The enterprise edition ships one package, shared by single nodes and three-member clusters, whose main database is only the single-member replicated one.
   - Upgrading a SQLite single node with that package converts it. The conversion is the one `install --dir` does: a snapshot first, then the conversion as the service account; on failure the service stays stopped and `recovery.txt` is left.
2. **An upgrade driven by an already-shipped binary does not need to convert (2026-12-03, after 1).**
   - Such upgrades are an `upgrade` run by the installed old binary, and a console upload on an already-shipped server.
   - They are refused with a code that points to the new package's `install --dir`.
3. **`upgrade` does not affect the community edition (2026-12-03, after 2).**
   - In the owner's words: "upgrade 这个不要影响开源版本，只是说他如果是 ee 版本的二进制有这个效果就行" — the upgrade change must not affect the open-source edition; it only needs to take effect when the binary is an enterprise one.
   - So a community build's `upgrade` and console upload behave exactly as today: no new probe, no new failure mode and no new refusal.
   - The automatic conversion happens only when the binary running the upgrade is an enterprise binary.

The mechanism below is this amendment's proposal, not the product owner's decision. It sets out which paths convert, at which step, and what each path does on failure.

### Background

Under decision 3, only `install --dir` run by the new package's binary converts. The enterprise review walked every path by which an existing SQLite single node reaches the new package.

`upgrade --archive` and console upload end the same way:
- the new server does not start;
- an automatic rollback leaves SQLite in place;
- the reason is only in the server log (decision 7), so the operator mostly does not see that `install` is what to run.

When the new package's binary runs `upgrade --archive`, `reapplyInstallHooks` places `gpuworks-dqlite` first. The server still does not start and is rolled back, and an unusable helper is left behind.

Which release's code runs on each path:

| Path | Program that runs the upgrade and owns the way back | When the new release's code runs |
|---|---|---|
| The installed binary runs `upgrade` (`--archive`, `--base-url`, the online channel) | The installed binary: it takes `gpuworks` out, stops, snapshots, swaps the binary and starts; if the probe does not answer within 60 seconds it restores the snapshot | Only the new server's `serve` |
| The new package's binary runs `upgrade` | The new binary | Throughout |
| Console upload | The running server: it stages, snapshots, swaps the binary and exits. The `GuardStart` that runs at every later start is the new binary's | Every start of the new binary, before the database is opened |
| Binary replaced by hand, then `systemctl restart` | None, and there is no snapshot | Only `serve` |

Already-shipped code cannot be changed. So it can neither run the new package's `install` nor refuse early: the only new code that runs after it is the new server itself.

### Decision

**R0. Every new behavior sits behind an extension the build registers; the core provides only the neutral seam.**

Two switches decide all the behavior this amendment adds. An open-source build has neither, so its command line and server are byte-for-byte as today.
- Switch 1 is a `cli.Options` seam of [ADR 0070](0070-extension-tiers-and-edition-boundary.md).
- Switch 2 is not a `cli.Options` seam today. It is `app.ServingBackend().Replicated()`, decided by the `linux && dqlite` build tag; once [ADR 0080](0080-cluster-engine-behind-a-runtime-seam.md) is implemented, the cluster runtime passed through `cli.Options` decides it. `guardConsoleUpgrade` reads it before `app.New`, so it must be a value fixed at build time, not one that depends on an opened database.

| Switch | Who has it | What it decides |
|---|---|---|
| 1. The running build registers stopped-service steps (`cli.Options.ServiceStoppedSteps`, the same as decision 1) | The enterprise edition | The step probe and orchestration in `upgrade` (R2), the `service-stopped-steps` subcommand (R2), the protocol gate for replicated targets (R6), and `install`'s upgrade lock (R3). Removing the console marker and recording a superseded upgrade have a further condition: only in step 4, that is, when a step reports `pending` (R2, R3) |
| 2. The running build cannot open a SQLite main database (its serving backend is the replicated one, as in [ADR 0108](0108-upgrade-snapshots-hold-the-replica.md) decision 1) | The enterprise edition (`linux && dqlite`) | The step-back at the first start after a console upgrade (R3) |

One more neutral seam is added: `cli.Options.ErrorCodes func(error) error`, the build's error-code mapper.
- The core passes errors through it in three places:
  - the log written when `serve` fails to start;
  - the `Error` written into the install history;
  - the output of `upgrade`, `install` and the maintenance commands.
- The core itself gives only typed errors (R7) and adds no product code.
- With no mapper (the open-source build), errors are printed as they are, as today.
- **The mapper's contract.**
  - It decides by type only (`errors.As`) and never parses error text ([ADR 0067](0067-runtime-outcomes-as-codes.md) decision 7).
  - It adds a code by wrapping the original error with `messages.WrapProductError`, so `errors.As` still finds the original type and `codeText` reads the code; an error it does not know is returned as it is.
  - It only adds codes; it does not change whether the error fails, or the exit status.
- **How it reaches the places that write the history.** The install history's `Error` is written by `selfinstall` (`GuardStart`, `upgrade`, `install`), which is a leaf package and does not depend on `cli`. So `cli` passes the mapper into `selfinstall` as a parameter (an argument of `GuardStart` and a field of `Installer`), and `selfinstall` sees only a `func(error) error`.

**R1. The conversion happens only on paths where an enterprise binary owns the way back.**

| Path | What happens | See |
|---|---|---|
| `install` and `upgrade` run by an enterprise binary | Convert with the service stopped | Decision 2, R2 |
| `upgrade` run by an open-source binary, whatever the target | As today. With an enterprise target: the new server refuses before changing anything, and the old `upgrade` rolls back as usual | R4 |
| `upgrade` run by an already-shipped enterprise SQLite binary | As the row above | R4 |
| Console upload on an already-shipped server | Refused with `SERVER_EDITION_MISMATCH` by open-source builds with the edition check (unchanged); otherwise the new enterprise binary refuses with a code at its first start and goes back at once | R3 |
| An enterprise binary put in place by hand | Every start refuses with a code | R4 |

Switching from the open-source edition to the enterprise edition is done with the enterprise package's `install --dir`, as enterprise ADR 0039 decision 3 says. Running `upgrade --archive` with the enterprise package's own binary also works, because then an enterprise binary runs the upgrade.

The installed open-source binary running `upgrade --archive <enterprise package> --allow-edition-change` behaves as today:
- it already prints ``afterwards run `<install directory>/gpuworks install --dir …` `` (`checkEdition`, `selfinstall/edition.go`). That hint points at the installed binary, which after the rollback is the open-source one again, so following it does not convert. By the product owner's decision 3 the open-source hint does not change; the real way out is the new server's log line: unpack this release's package and run its `install --dir` (R4). The enterprise guide says so;
- the new server refuses SQLite and is rolled back after 60 seconds.

Converting inside the old `upgrade`'s 60-second probe is unsafe for the reason the original trade-offs give:
- how long a conversion takes depends on the size of the database and the speed of the disk;
- past 60 seconds, the old `upgrade` stops the conversion in progress and restores a snapshot holding only the SQLite files onto the half-done directory.

**R2. An enterprise binary's `upgrade` runs the target release's stopped-service steps (replaces decision 3).**

This applies only when the running build registers stopped-service steps. An open-source build's `upgrade` stages no helper, probes nothing and writes no record.

The steps belong to the staged new release, not to the binary running `upgrade`. This matters when the two differ. For example, the new enterprise package's binary may be used to install an open-source or older enterprise package; its own steps would then convert a database the target cannot open. So `upgrade` asks the staged binary, the way it already asks for `edition`.

- **Only a build that registers stopped-service steps has the subcommand `service-stopped-steps`.** In an open-source build it is an unknown subcommand, as today.
  - `version` prints `{"protocol":1}`. This is a signal only enterprise builds give; it does not touch the core's console upgrade protocol.
  - `check --dir <install directory>` runs every step's `Check`. The full `Layout` is read from `server.yaml` under `--dir`, as `readInstallation` does.
  - `apply --dir … --user <name> --uid <uid> --gid <gid>` runs as whoever runs it; each step's `Apply` drops to the service account the flags give through `Command.As` (decision 4's three branches).
  - It writes one JSON line:
    - to go on: `{"pending":true}`, `{"pending":false}` or `{"done":true}`;
    - to refuse: `{"code":"…","params":{…},"message":"…"}`.
  - Exit codes: 0 for an answer, 1 for a refusal, 2 for unknown usage.
- **The probe.** `upgrade` first asks the staged binary for `service-stopped-steps version`:
  - **It answers with a version**:
    - The executor accepts only protocol numbers it knows (1 in this amendment). A target answering any other number is refused with `*selfinstall.StagedStepsError` (`Release`, `Detail`), changing nothing, and the text points to the target package's `install --dir`: the two sides may read the `check` and `apply` JSON lines differently.
    - JSON whose `protocol` is not an integer counts as no answer and is likewise refused with `StagedStepsError`.
    - With a matching protocol number, the target must answer `check`. A crash or incomplete output counts as no answer, and is refused with `StagedStepsError`, changing nothing.
  - **It does not answer** (no JSON line on stdout: an open-source release, an enterprise release from before this amendment, or `version` itself failing or timing out): the target has no steps, as today. The probe uses the same timeout as the version query. `version` only prints a constant and should practically never fail; if it does, the result is just today's: the new server refuses and is rolled back after 60 seconds.
  - A later change to the format of these JSON lines raises the protocol number. A newer executor can know the old number too; an older executor refuses the new one instead of parsing it its own way.
  - **The console upgrade protocol `ConsoleUpgradeProtocol` does not change**, and neither do the two gates on console upload (SQLite 1 or higher, replicated 2 or higher).
- **Companion files are staged with the binary.** When the archive holds `gpuworks-dqlite`, `upgrade` takes it out with `gpuworks` at staging and puts it beside the staged binary, checked the same way as the binary.
  - So `check` can find it, and it is put in place with the binary before `apply` (step 5).
  - The steps' contract: `Check` and `Apply` may assume only these two files beside the binary.
  - **The helper is put in place only when there are steps, on purpose.** When the staged release does not answer `pending`, the helper taken out is deleted with the staging directory and the installed helper stays, as today.
  - Always putting it in place would need an amendment to [ADR 0108](0108-upgrade-snapshots-hold-the-replica.md) decision 2 adding the helper to the snapshot members; otherwise a rollback would leave the old binary with the new helper. This amendment does not do that.
  - 0108 leaves the helper out because "`upgrade` does not replace it", and that reason now holds only for upgrades without steps. On the path with steps the previous release is a SQLite build that does not use the helper: after going back with the snapshot by R6, the new helper stays beside the old binary and is never started.
  - A release that raises the helper protocol (`cluster.HelperProtocolVersion`) is still installed with the new package's `install`.

Only when the staged release answers `pending` does the order change:
1. A cluster member is refused as before (`refuseClusterMember`); nothing is touched.
2. After staging and the edition check, the staged binary's `check` runs. A refusal changes nothing: the step's code and text are printed and the service is left alone.
3. Hooks, the ownership handover, the stop, the listen-address check and the snapshot are as today; the snapshot's members follow [ADR 0108](0108-upgrade-snapshots-hold-the-replica.md).
   - After the snapshot, `check` runs again, because writing the snapshot may have used up space the conversion needs.
   - A refusal then removes the snapshot and starts the previous service (as in decision 2, step 4).
4. The pending-install record `.gpuworks-pending-install.json` is written as in decision 2, step 4: the snapshot, the replaced binary, the installed binary, the database fingerprint. This installation's console upgrade marker is removed at the same time: its snapshot is no longer the way back.
   - **The marker is removed only at this step, never on a refusal before it.** When the re-check after the snapshot refuses, it restarts the previous service. That service may be the new release of a console upgrade not yet confirmed, which needs its marker to count starts and roll back.
   - **Before removing the marker it looks at it.** A marker whose `to` is the installed release is a console upgrade not yet confirmed, and its `backup` is the snapshot of the last release that worked. In that case:
     - the install history records a failed upgrade, "superseded by `upgrade`" ("by `install`" for `install`), with that `backup`;
     - the output says "an older way back: <backup>".

     No new data structure is added.
5. The binary and the helper are put in place, with the same ownership rules as `installStagedBinary`. Then the tree is handed over and the installed binary's `apply` runs.
6. The service starts and is probed for 60 seconds. The conversion is finished before the start, so the probe's time limit covers only the start.

**Failures.** The rule is the same as for `install`: a failure before the steps change data leaves the previous release running; a failure after they do is not undone automatically.
- **Refusal at step 2 or 3**: nothing changed, and the previous service keeps running.
- **Any failure after step 4** (`apply` fails, or the start or the probe fails):
  - **The record is refreshed.** First the database fingerprint in the record is refreshed, as `install` does after a failure with the service stopped (`refreshRecordData`, the `leftStopped` branch of `install.go`). So a later `install --dir` by the operator reuses this snapshot, instead of taking a new one and leaving the cold backup as the only way back.
  - **The snapshot is not restored.** It holds no replicated database, so restoring it would put `gpuworks.db` back beside the replicated one; the next conversion would refuse with `CONFLICT`, and the writes made after the conversion would be lost.
  - **The service stays stopped.** When the probe fails, the service manager keeps restarting the service that does not come up.
  - **Output.** The error is `*selfinstall.UpgradeHeldError` (`Release`, `Backup`), with the step's code wrapped inside it unchanged (`messages.WrapProductError`). The text names the snapshot path and "fix the cause, then run this package's `install --dir`". It does not suggest running `upgrade` again: the binary is already in place, so `upgrade` would report that the release is already installed.
  - **History.** The install history records a failed upgrade that was not rolled back.
- **Interruptions during `apply`.** A conversion can take a long time; the aim is that a terminal disconnect does not interrupt it:
  - **Process group and signals.**
    - The `apply` child runs in its own process group, whose id is its pid, so the terminal's SIGINT and SIGHUP do not reach it. The commands its steps start through `Command.As` (the conversion child, and the `gpuworks-dqlite` that child starts) stay in that group rather than opening another.
    - `upgrade` ignores SIGINT, SIGTERM and SIGHUP until `apply` returns, however many arrive; once `apply` returns it gives them back to whatever handled them before and reports the result as usual. The signals are caught and dropped, not set to SIG_IGN: SIG_IGN would pass through exec to `apply` and its children, which would then not get the SIGTERM used to abort below.
    - The steps after the record (putting the binary in place, `apply`, the start, the probe, the history, the record refresh) run on a context these signals do not cancel: a Ctrl-C pressed during `apply` does not make the start that follows fail.
    - `install`'s `Apply` does the same: it ignores the three signals until `Apply` returns, and the start, probe and record refresh after it run on a context that is not cancelled. `install` runs its steps inside the install process, with no middle layer; each command a step starts through `Command.As` runs in a process group of its own (its id is that command's pid).
    - On the sudo branch the command runs `sudo -n`: it is not in the terminal's foreground process group, so sudo cannot ask for a password and fails instead of stopping in the background. Before stopping the service, `install` and `upgrade` run `sudo -n true` once and refuse, changing nothing, when sudo would ask.
  - **Log and output.**
    - The step command's standard error goes to a separate log file `logs/service-stopped-steps-<time>.log`, apart from the service log.
    - When the core opens it as root, it makes the file the service account's at creation (as [ADR 0108](0108-upgrade-snapshots-hold-the-replica.md) decision 7 does for restore files), so no root-owned file is left in `logs/`. The middle layer writes no file of its own.
    - Standard output carries only the final JSON line, written after the conversion is done. With the parent gone and the pipe broken, no log line written during the conversion hits the broken pipe.
  - **What this does not survive.** None of the above helps when the whole cgroup is ended:
    - host shutdown;
    - `loginctl terminate-session`;
    - distributions with `KillUserProcesses=yes`;
    - running `upgrade` through `systemd-run` or another unit.

    Each of these sends SIGTERM and then SIGKILL to the whole scope or unit. The guide suggests running the upgrade in tmux or nohup.
  - **Aborting a conversion**: send SIGTERM to the right process group.
    - `upgrade`: the process group of the `apply` process (`gpuworks service-stopped-steps apply`), `kill -TERM -<pid of apply>`. Every process in the group gets it directly: the conversion child stays in the group, and so does the `gpuworks-dqlite` it starts. The helper also has `Pdeathsig` and ends when its parent dies. `apply`'s own context is cancelled, it refuses and exits 1, and `upgrade` reports `UpgradeHeldError` and refreshes the record.
    - `install`: the process group of the step command that is running (for example `gpuworks convert-sqlite`), `kill -TERM -<pid of that command>`. `Apply` returns an error, and `install` leaves the service stopped, refreshes the record and names the snapshot and the recovery steps.
    - Only on the sudo branch with sudo's `use_pty` does the command run in another session. There it depends on `service-stopped-steps apply` to forward the signal: its cancellation sends SIGTERM through `cmd.Cancel`, not the SIGKILL that `exec.CommandContext` sends by default.
    - No `WaitDelay` is set: after forwarding, the middle layer waits until the child exits. Closing the database and syncing directories take time that grows with the database, so no single limit fits every database; an operator who does not want to wait sends SIGKILL.
    - Both end the same way: the conversion stops at a cancellation point or where it was killed, keeps `.maintenance`, and is handled with `recovery.txt`. The enterprise guide describes this.
  - **`systemctl stop gpuworks` has no effect during the conversion.** The service was stopped before `apply`, and the conversion runs in the session that runs `upgrade`, not in the service unit's cgroup. If someone runs `systemctl start` during the conversion, the new binary cannot take the runtime lock the import holds; it exits and is restarted every 3 seconds, harmlessly.
  - **The three outcomes after an interruption.**
    - Converted: as usual.
    - Stopped during the import: `.maintenance` is left, to be handled with `recovery.txt`.
    - Stopped during the SQLite migration before the import: no marker, and a partly migrated source. The next `install --dir` counts the missing migrations again, continues the migration where it stopped, and then imports.
- **`upgrade --check` does not change.** It returns before staging and neither downloads nor unpacks the archive, so it does not report whether a conversion would happen. On the real run the conversion check is step 2, and a refusal there has changed nothing.

So `upgrade --archive` run by the enterprise package's binary converts. The leftover helper goes away too: the refusal comes before the hooks.

**R3. A console upload does not convert.**

- **Upload on an already-shipped server** (today's open-source and enterprise SQLite single nodes).
  - Open-source builds with the edition check refuse the enterprise package with `SERVER_EDITION_MISMATCH` (unchanged).
  - Otherwise the old server stages as before: a live snapshot, the binary swapped, exit. What happens next is up to the new binary.
  - **When it goes back.** The new binary's `GuardStart` decides after it has counted the start and before the database is opened. It goes back when all four hold:
    - there is an upgrade marker for this release;
    - this build cannot open a SQLite main database;
    - the configured main database path (`cfg.DBPath`, the same file `store` checks when it opens) holds a SQLite database;
    - it is not a cluster member.

    Only enterprise builds meet the second condition, so this has no effect on open-source builds: their `GuardStart` is as today.
  - **It goes back at once, without waiting for three starts.**
    1. Only `master.key` and `server.yaml` are restored from the snapshot; then the install history is written, and the binary comes last.
    2. **The database is not touched at all**: the main database and its `-wal` and `-shm` stay where they are. The step-back does not go through `restoreFiles` and does not call `discardDatabaseLog`, which would delete `-wal` and `-shm`:
       - when the service manager stops the old server, it may SIGKILL it after `TimeoutStopSec` without a checkpoint, so committed transactions may exist only in `-wal`;
       - this build never opened the database, which is newer than the live copy the snapshot took at staging; restoring that copy would lose the writes made after staging.
    3. The install history is written before the binary and records a failed upgrade that was rolled back. Its `Error` is the refusal text passed through the build's error-code mapper (R0): the code, the install directory, and `install --dir`. If the step-back is interrupted between the history and the binary, the next start goes back again, and the history may hold a duplicate entry.
    4. The log gets the same line.
    5. The marker is removed and the process exits, and the service manager starts the previous release.
  - **If the step-back itself fails** (the snapshot is gone, or cannot be written): the marker is kept, the log says so, and the process exits without opening the database. The next start by the service manager tries again.
  - **The old console can show only "rolled back"**, not `install --dir`:
    - the server answering is the old one; its `RollbackResult` returns only the phase, and no endpoint reads the history's `Error`;
    - the reason and the way out are only in the server log and the install history;
    - so the enterprise guide's troubleshooting table gains a row: after a console upload, "rolled back" with a main database that is still SQLite means running the new package's `install --dir`.
- **Upload on a new release: no check before the binary is swapped.**
  - An enterprise release build carrying this amendment (after option A, only `dqlite,nosqlite3` builds ship) cannot open SQLite, so its main database while it runs is always the replicated one. Its stopped-service steps never have work there, and there is nothing to check before the swap.
  - Two exceptions: servers installed from an enterprise SQLite package from before option A (GWKS-583) (the ordinary upgrade package carried no tag), and untagged enterprise development builds (which have no steps). When they upload a new package, the new binary's first-start step-back catches both: the decision is in the new binary, whoever uploads.
  - An open-source build does not change, by decision 3; it refuses the enterprise package with today's edition check.
  - So the console path gains no 409, and the core's `docs/reference/api.md` does not change.
- **An operator who then runs the new package's `install --dir` does not run into the old rollback rule.**
  - An `install` with stopped-service steps removes this installation's console upgrade marker in decision 2's step 4, when it writes the record, as R2 step 4 does. It records a superseded unconfirmed upgrade the same way.
  - Without that removal, after a successful conversion the main database is no longer SQLite, the step-back condition no longer holds, and `GuardStart` falls back to the old rule. With the starts already past the limit, it would restore the SQLite snapshot and the old binary beside the replicated database.
  - **The upgrade lock.** An `install` in a build that registers stopped-service steps takes the upgrade lock `lockUpgrade` before `Check` and holds it until the health check ends, as `upgrade`, console staging and `uninstall` do, so it does not interleave with them.
  - **Removing the marker and recording a superseded upgrade** happen only in step 4, that is, when a step reports `pending` and the record is written. An `install` with nothing to do leaves the marker alone.
  - Both happen only in the enterprise edition (switch 1). An open-source build's `install` does not change.

**R4. Starts that do not convert refuse with a code (replaces decision 7).**

- Where no path can convert, an enterprise `serve` still refuses a SQLite main database where it opens the database, and changes nothing. That covers:
  - an `upgrade` run by an open-source or already-shipped enterprise binary: the way back is in its hands, and it restores the snapshot after 60 seconds;
  - a binary replaced by hand: there is no snapshot, and nobody owns a way back.
- **The error** is still the core `store`'s `*store.SQLiteConversionRequiredError` (`Database`, `InstallDir`). The enterprise error-code mapper turns it into an enterprise code (such as `DATABASE_CONVERSION_REQUIRED`) in the server log, the install history and the maintenance command output.
- **The text.** It first names the way out that holds in every state: unpack this release's package and run its `gpuworks install --dir <install directory>`. `upgrade --archive <package> --dir <install directory>` follows as an equivalent. It ends by saying the source was left unchanged. It does not say "upload it from the console": on an already-shipped server that path does not convert. The type appears only behind `linux && dqlite`, so an open-source build never meets it.
- **Maintenance commands** carry the code the same way, through the mapper. [ADR 0107](0107-maintenance-commands-open-the-served-backend.md) says maintenance refusals have "no code"; that means the core defines none. Under this amendment a build may add codes through its own mapper.
- **The old `upgrade`** itself prints only "upgrade failed and was rolled back" and points to the log file; the code in the log is the way out.

**R5. When the operation directory may be deleted.**

Once a conversion has succeeded and the new release is confirmed running, `original.db` and `backup.db` in the operation directory give the same way back as the pre-conversion snapshot in `backups/`: going back either way loses the writes made after the conversion.

- The `recovery.txt` that `ImportRuntimeSQLite` writes depends on the phase:
  - before activation: as today, do not delete;
  - after activation: it may be deleted once the new release is confirmed running; the pre-conversion snapshot is in `backups/`; the directory takes about two copies of the database.
- Nothing deletes it automatically and the console shows no notice; the guide's space section says this.

**R6. Going back to the SQLite release from before the conversion.**

- **The way back is only the snapshot or the cold backup.** The steps:
  1. stop the service;
  2. put back the pre-conversion snapshot from `backups/` (the old binary, `gpuworks.db`, `master.key`, `server.yaml`);
  3. move `gpuworks.db.dqlite` and the operation directory away;
  4. start.

  Data written after the conversion is not in the snapshot and is gone after going back.
- **`upgrade` over a replicated database requires the target release to speak console upgrade protocol 2 or higher.** The console already has this requirement ([ADR 0108](0108-upgrade-snapshots-hold-the-replica.md) decision 5).
  - **When it applies.** The gate sits behind R0's first switch and applies only in builds that register stopped-service steps. An open-source build's `upgrade` does not have it. An open-source installation's main database is never replicated, and even if someone puts an open-source binary beside a replicated database by hand, its `upgrade` is as today.
  - **Why 2.** Protocol 2 started at `7ebc88b3b` (ADR 0108, 2026-12-02) and means the release's upgrade snapshot and restore carry the replicated database. With a target below 2, the automatic rollback cannot bring the replicated database back when `upgrade` fails.
  - **It also stops something worse.** Builds before `42fdb6e73` (2026-11-21) do not refuse a replicated database; they create an empty one and pass the probe, so the result is an "upgrade succeeded" facing an empty platform. Those builds all answer protocol below 2, or do not know the subcommand.
  - **Two other kinds of target are stopped too**, both harmless or rare:
    - SQLite builds between `42fdb6e73` and `7ebc88b3b`: they refuse the replicated database anyway;
    - older enterprise builds with the cluster runtime speaking protocol 1: legitimate targets, but rare on a single node; their own `install` installs them.
  - **The refusal.** The error is `*selfinstall.ReplicaTargetError` (`Release`, `Protocol`, `Required`); nothing changed. The text states the real condition:
    - the target's upgrade snapshot does not carry the replicated database, so a rollback could not keep it;
    - earlier builds would start on an empty database.

    Then it points to the snapshot.
  - A SQLite build speaking protocol 2 refuses to start on a replicated database, and the rollback has 0108's replicated snapshot, so that case is safe.
- **New code cannot stop three things**; builds before `42fdb6e73` create an empty database in each:
  - running the old package's own `install --dir`;
  - running `upgrade --archive` with the old package's binary: its snapshot does not carry the replicated database (before ADR 0108, GWKS-606);
  - putting the old binary back by hand.

  The enterprise guide says to go back only with the snapshot, and how to recover if it happens: stop the service and delete the new `gpuworks.db`, `-wal` and `-shm`; the replicated database is still there unchanged.
- **No on-disk marker** is added to stop these old binaries.
  - A marker that old binaries do not know can only stop them by putting a placeholder at `gpuworks.db`, such as a directory of that name. Every new path that opens, snapshots, restores or uninstalls the database would then have to know it.
  - The three remaining cases are all misuse, and recoverable without loss.

**R7. The community edition does not change; cluster members are refused as before; build tags.**

- **The community edition.** An open-source build neither registers stopped-service steps nor serves the replicated backend, so:
  - `upgrade` stages no helper and does not probe the staged binary (which receives only today's version query and `edition`). It writes no record and has no protocol gate for replicated databases;
  - console staging is as today (version query, `console-upgrade-protocol`, `edition`), with unchanged protocol gates;
  - `GuardStart` has no step-back branch;
  - `install` takes no upgrade lock and removes no console marker;
  - `service-stopped-steps` is an unknown subcommand;
  - with no error-code mapper, errors are printed as they are;
  - no product code and no HTTP error is added.
- **Cluster members.** `upgrade` still refuses with `ErrClusterMember`, the console with `cluster_member`, and R3's condition excludes members.
- **Build tags.**
  - The seam itself (dispatching the subcommand, the `upgrade` and `install` orchestration, `GuardStart`'s decision, the error-code mapper) carries no build tag; the switches decide whether it acts.
  - Deciding and performing the conversion stays behind `linux && dqlite` (decision 8).
  - Nothing is embedded, so untagged builds and tests need no helper.

### Outcome of each path

| Path | Outcome | What the operator sees |
|---|---|---|
| An open-source binary runs `upgrade`, with any target and any flags | As today (R7) | As today |
| Among them: the installed open-source binary runs `upgrade --archive <enterprise package> --allow-edition-change` | No conversion. The new server refuses before changing anything and is rolled back after 60 seconds; still SQLite (as today) | `checkEdition` still says to run the installed binary's `install --dir` (after the rollback that is the open-source binary, so following it does not convert; this hint does not change); the old `upgrade` prints "upgrade failed and was rolled back" and points to the log; the new server's log has the enterprise code and "unpack this release's package and run its `install --dir`", which is the real way out |
| A single node installed from an old SQLite enterprise package, the installed binary runs `upgrade --archive` | As the row above | As the row above |
| The enterprise package's binary runs `install --dir` (over open source or an old SQLite enterprise node) | Converts (unchanged) | A refusal is the step's code and the service is left alone; a failure leaves the service stopped and names the snapshot and `recovery.txt` |
| The enterprise package's binary runs `upgrade --archive <package> --dir <install directory>` | **Converts** (R2) | A refusal is the step's code and the service is left alone. A failure, or not starting after the conversion, is `UpgradeHeldError` (mapped to the enterprise's code) with the step's code attached; the service stays stopped, and the output names the snapshot and "run `install --dir`" |
| An enterprise binary runs `upgrade` to an open-source release or an enterprise release from before this amendment | The target does not answer `version`, so there are no steps; as today | As today |
| Console upload, open source with the edition check | Refused, nothing changed (unchanged) | 409 `SERVER_EDITION_MISMATCH` |
| Console upload, open source from before the edition check, or enterprise SQLite | No conversion. The new enterprise binary goes back at its first start; the database and its `-wal` and `-shm` are untouched (R3) | The console shows "rolled back" without a reason; the log and the install history have the code and `install --dir`; the enterprise guide's troubleshooting table has this row |
| Console upload, an enterprise server running on a replicated database | As ADR 0108; no conversion (there is nothing to convert) | As today |
| Online channel, `gpuworks upgrade` | Refused until the enterprise channel opens (GWKS-612, unchanged); afterwards it depends on which binary runs it, as the matching `--archive` row | — |
| `--base-url` | As the matching `--archive` row | As the matching row |
| An enterprise binary runs `migrate`, `reset-password` or a plugin command on an unconverted database | Refused, nothing changed | The enterprise code and `install --dir` |
| An enterprise binary put in place by hand, then `systemctl restart` | No conversion; every start refuses and the database is untouched; `Restart=always` restarts every 3 seconds | The enterprise code and `install --dir` in the journal; running the package's `install --dir` recovers, and converts |
| After the conversion, a pre-conversion backup was put back without moving the replicated database away | Refused (unchanged) | `DATABASE_CONVERSION_CONFLICT` (an enterprise code) |
| A cluster member's data directory | Refused (unchanged) | — |
| After the conversion, an enterprise binary runs `upgrade --archive` to a target below protocol 2 | Refused, nothing changed (R6) | `ReplicaTargetError`, pointing to the snapshot |
| After the conversion, an enterprise binary runs `upgrade --archive` to a SQLite package speaking protocol 2 or higher | The old release refuses the replicated database; automatic rollback to the new release and its replicated database (0108) | "upgrade failed and was rolled back" |
| After the conversion, an old SQLite package is uploaded from the console | Refused below protocol 2 (unchanged); from protocol 2, as the row above, with `GuardStart` going back | `SERVER_UPGRADE_CONSOLE_PROTOCOL_TOO_OLD`, or "rolled back" |
| After the conversion, the old package's `install` runs, or the old package's binary runs `upgrade`, or the old binary is put back by hand | Out of new code's reach. Builds after `42fdb6e73` refuse to start; builds before it create an empty database (R6) | The guide says not to, and how to recover |

### Error types and product codes

**The core adds no product code.** It gives only typed errors, which callers tell apart with `errors.As`, as decision 8 and [ADR 0107](0107-maintenance-commands-open-the-served-backend.md) do. All four types appear only on enterprise paths:

| Type | Fields | When |
|---|---|---|
| `*store.SQLiteConversionRequiredError` (existing) | `Database`, `InstallDir` | A SQLite main database met outside a path that converts (R3, R4); only behind `linux && dqlite` |
| `*selfinstall.UpgradeHeldError` | `Release`, `Backup`, wrapping the step's error | `upgrade` failed after running the steps; the service stays stopped and nothing is rolled back automatically (R2) |
| `*selfinstall.StagedStepsError` | `Release`, `Detail` | A target that answered `version` did not answer `check` or `apply` (R2) |
| `*selfinstall.ReplicaTargetError` | `Release`, `Protocol`, `Required` | The main database is replicated and the `upgrade` target speaks protocol below 2 (R6) |

- **Codes.** The enterprise error-code mapper (R0) maps these four types to the enterprise's own codes, for example `DATABASE_CONVERSION_REQUIRED`, `SERVER_UPGRADE_HELD`, `SERVER_UPGRADE_TARGET_CHECK_FAILED` and `SERVER_UPGRADE_TARGET_LACKS_REPLICA_SNAPSHOT`. The codes and their en and zh text live in the enterprise edition.
- **The existing enterprise codes.** The enterprise's existing `DATABASE_CONVERSION_*` codes do not clash with these. They are step codes, which the core passes on unchanged in `service-stopped-steps`'s one JSON line, without reading their text. Decision 8 stands.
- **The console path gains no HTTP error.** The core's `docs/reference/api.md` does not change.

### The contract between builds and steps

The open-source ADR fixes only what the core depends on:
- a build that registers stopped-service steps answers `service-stopped-steps version|check|apply` as R2 says;
- a step's `Check` and `Apply` may assume only the `gpuworks` and `gpuworks-dqlite` that `upgrade` staged beside the binary;
- the error-code mapper decides by type only (`errors.As`) and never parses text; it wraps the original error with `messages.WrapProductError`, and does not change the error's type, whether it fails, or the exit status.
- both contracts have contract tests against fake modules in `internal/testenv/extmodule` ([ADR 0070](0070-extension-tiers-and-edition-boundary.md) decision 11).

The enterprise implementation changes are recorded in the amendment to enterprise ADR 0039, not here.

### Documentation

These change with the implementation. `docs/` describes only what exists, so this lists only what changes:
- **`docs/dev/extensions.md`** (the extension developer guide):
  - `ServiceStoppedSteps` now also makes `upgrade` ask the target release for its steps;
  - the `service-stopped-steps` subcommand and its one JSON line;
  - the `ErrorCodes` mapper;
  - that nothing changes when they are not registered.
- **`docs/reference/install-layout.md`, "probe and backup"**: written as "a build that registers stopped-service steps", so what open-source users see does not change:
  - that build's `upgrade` order;
  - `GuardStart`'s immediate step-back;
  - `install`'s upgrade lock and marker.
- **No change** to `docs/reference/api.md`, the open-source command descriptions in `docs/reference/cli.md`, or `docs/how-to/troubleshooting.md`: an open-source build never returns these errors.
- **The enterprise** installation guide, CLI reference and error codes change with the amendment to enterprise ADR 0039.

### Tests

- **An open-source build is byte-for-byte as today.** Use an `Installer` and a server with no stopped-service steps and no mapper, with a fake runner that records commands (through the production wrapper):
  - for `upgrade --archive` (with an open-source package, or an enterprise package carrying `gpuworks-dqlite`, with and without `--allow-edition-change`) and for console staging:
    - the staged binary gets only today's calls (the version query and `edition`, plus `console-upgrade-protocol` on the console), and no `service-stopped-steps`;
    - no helper is taken out;
    - no record is written;
    - the output, the install history and the snapshot members match today's golden values.
  - `upgrade` has no protocol gate when the data directory holds a replicated database.
  - `GuardStart` on SQLite is as today.
  - `install` takes no upgrade lock.
  - `service-stopped-steps` is an unknown subcommand.
- **A build that registers stopped-service steps (fake steps).**
  - **The probe.** The staged binary is a fake program answering `version` and `check` in the real format. The tests cover:
    - no answer to `version` (treated as no steps);
    - after `version` answers, `check` crashing, giving no JSON, or giving incomplete JSON (`StagedStepsError`, nothing changed);
    - an answer of `{"protocol":2}` (a number it does not know) or `{"protocol":"1"}` (not an integer): `StagedStepsError`, nothing changed, and `check` is never called;
    - `pending` true and false;
    - a refusal code, passed on unchanged.
  - **Order and state after failures.** Assert `upgrade`'s order, and the service state, snapshot, record and output after a failure at each step.
  - **Record refresh.** `apply` fails after the migration, the record's `data` is refreshed, and a following `install --dir` reuses the original snapshot. The same when the start or the probe fails.
  - **The console marker.** On a refusal before the stop, at the address check, or at the re-check after the snapshot, the marker is byte-for-byte unchanged. With a marker whose `to` is the installed release, the history gains a "superseded" entry carrying its `backup`.
  - **The upgrade lock.** `install` refuses, changing nothing, while another process holds the upgrade lock.
  - **Signals.**
    - SIGINT and SIGHUP during `apply`: `upgrade` reports after `apply` returns, and the child is not interrupted.
    - SIGTERM to the process group reaches the child as SIGTERM, and `.maintenance` is kept.
    - After the parent is killed and the pipe is broken, the child still finishes.
    - The log file belongs to the service account.
  - **The helper.** The helper is taken out at staging, and a failed check refuses.
  - **The protocol gate (R6).** Over a replicated database, a protocol-1 target is refused and nothing changed; a protocol-2 target goes ahead.
  - **The error-code mapper.** The mapper is applied to the log, the history and the output, and does not change the exit status; `errors.As` still finds the original type in the mapped error, and `codeText` reads the mapped code.
  - **Contract tests** live in `internal/testenv/extmodule` ([ADR 0070](0070-extension-tiers-and-edition-boundary.md) decision 11): a fake module registers stopped-service steps and an error-code mapper, and the tests assert the subcommand's three answers, the protocol number comparison and the mapper's wrapping; with nothing registered, everything is byte-for-byte the community edition.
- **A build serving the replicated backend: `GuardStart`'s step-back.**
  - **The database is not touched.** The data directory first gets a non-empty `-wal` holding an uncheckpointed transaction (written, then the writer ended without a checkpoint). After the step-back, `gpuworks.db`, `-wal` and `-shm` are byte-for-byte unchanged.
  - **Order.** The history is written before the binary; with a crash injected between them, the next start goes back again with the same result.
  - **The history entry.** Its `Error` carries the code and the install directory, and an old release's `ConfirmedRollback` recognises it.
  - **A failed step-back.** The marker is kept and the database is not opened.
  - **The main database path.** The same decision when the main database path is outside the data directory (`cfg.DBPath`).
  - **When it does not go back.** A cluster member, or no SQLite database at the main database path.
  - **A later `install`.** With a marker past its start limit, `install --dir` converts, and the following start does not restore the snapshot.
- **Tagged, with the real helper, under `GPUWORKS_TEST_STRICT=1`.** The content of `recovery.txt` after activation.
- **On real hosts or L4, under systemd, with results in the PR.**
  - Console upload of the new package from an old SQLite enterprise package: the step-back, with the code in the log and the history.
  - The installed open-source binary runs `upgrade --archive <enterprise package> --allow-edition-change`: as today.
  - The enterprise package's `upgrade --archive`, with a database large enough that the conversion takes more than 60 seconds; the SSH session drops during the conversion, and the conversion still finishes.
  - Going back to the previous SQLite enterprise package after the conversion.

### Trade-offs

- **New behavior behind a seam the enterprise edition registers vs core behavior for every build.**
  - The previous draft let open-source releases with this core switch to the enterprise edition through `upgrade` or the console. That needed:
    - a raised console upgrade protocol and a probe of the staged binary on every upgrade;
    - four new product codes in the core, and a 409 on console upload.
  - The product owner asked that the open-source `upgrade` not be affected, so all of it moves behind the switches.
  - Switching from open source to enterprise is done with the enterprise package's `install --dir` (enterprise ADR 0039 decision 3), or with the enterprise package's binary running `upgrade`.
- **A `version` only enterprise builds answer vs a raised console upgrade protocol.** A raised protocol would have open-source builds answer a new version too, and the console's two gates would have to be reasoned about with it. `version` exists only in builds that register steps, so nothing in an open-source build changes.
- **The build's error-code mapper vs codes defined in the core.** All four errors appear only on enterprise paths: the orchestration in an enterprise binary, or code behind `linux && dqlite`. If the core defined their codes, the open-source edition would carry codes and text it never returns. The mapper leaves codes with the build and gives the core only types, consistent with decision 8.
- **A check before the console swaps the binary vs none.** A running enterprise server is always on a replicated database, so there is nothing to check; an open-source server does not change, by the owner's decision. The check would have no case to handle in any build, so it is not done.
- **Upgrades driven by an already-shipped binary: refuse vs convert in the new release.**
  - Converting inside the old `upgrade`'s 60 seconds, or at the new release's first start after a console upload, would both try to cover these paths. The latter was in an earlier draft of this amendment. It needed:
    - a refreshed console snapshot;
    - a file-based table in `GuardStart`, and a "held" state that only an operator could clear;
    - an enterprise server with the helper embedded.
  - The product owner decided these paths need not convert. A refusal is deterministic: nothing was touched, and the code names the way out.
- **Console: go back at the first start vs wait for three starts.** This build cannot open SQLite and the database was never opened, so waiting for three starts only adds 12 seconds and three identical log lines. Going back at once, without restoring the database, also keeps the writes made after staging.
- **Ask the staged binary vs use only the steps of the binary running `upgrade`.** The two can differ. For example, when the new enterprise package's binary installs an open-source package, its own steps would convert a database the target cannot open. The cost is one hidden subcommand and one JSON line.
- **Take the helper out at staging vs embed it in the server.** `upgrade` already holds the archive, so taking it out is a few lines. Embedding would need the helper before every tagged compile, embedded per architecture, and about 8 MiB more.
- **No response to terminal interruption during `apply` vs stopping on cancellation.** Stopping on Ctrl-C or a terminal disconnect turns a conversion that could have finished into a half-done state to repair by hand from `recovery.txt`. The cost is that Ctrl-C waits for the conversion. To really abort, send SIGTERM to the process group, with the same result as stopping on cancellation.
- **No on-disk marker**: see R6.

### Consequences

- **An open-source build's command line and server do not change.** The only difference is in the code: the seam is there, unregistered.
- **Downtime.** When an enterprise command-line upgrade converts, the service is stopped for the snapshot and the conversion, for as long as the size of the database dictates.
- **Space.** During the conversion three things exist together: the snapshot, the operation directory (`backup.db` and `original.db`) and the replicated database (up to two copies). `Check` and the snapshot check each check their share.
- **An already-shipped binary's `upgrade`, and a console upload, still fail and roll back.** On an already-shipped server the console cannot show why. Release notes say "unpack the new package and run its binary's `install --dir` (or `upgrade --archive`)". They say neither "running `gpuworks upgrade` switches" nor "uploading from the console switches".
- **The pending-install record** is written in two places in the enterprise edition, `install` and `upgrade`; when it is removed does not change. Both remove this installation's console upgrade marker when they write the record, and leave a history entry with its `backup` when they supersede an unconfirmed console upgrade.

### Implementation status

The core part is implemented (GWKS-693):
- R0: `cli.Options.ErrorCodes`, through which go the failure log lines of `serve`, `install`, `upgrade`, the maintenance commands and extra commands, the install history's `Error` (`selfinstall.Installer.WithErrorCodes`, `selfinstall.StartPolicy.ErrorCodes`) and the refusals of `service-stopped-steps`.
- R2: the dispatch of `service-stopped-steps version|check|apply` and its line of JSON (`selfinstall.StepsAnswer`, only in a build that registers stopped-service steps); in `upgrade`, the probe, staging and checking the helper, the check after the snapshot, the record, `apply`'s process group and signals, `UpgradeHeldError` and `StagedStepsError`; `install`'s `Apply` ignores the terminal's signals too. Three safeguards this section does not name were added: the snapshot is read back once written (it unpacks to its end, holds the binary and `master.key`, and holds `gpuworks.db` at its size on disk); the staged binary's answers have time limits and only the last 1 MiB of output is kept; step commands that go through sudo run `sudo -n`, checked before the service stops.
- R3: the immediate rollback of `selfinstall.GuardStartFor` (`StartPolicy.RefuseSQLite`, given only by a build that serves the replicated database); `install` and `upgrade` remove the console upgrade marker and record "superseded" when they write the record; `install`'s upgrade lock.
- R4's text, R5's `recovery.txt`, R6's `ReplicaTargetError`.
- R7: the open-source build's `upgrade` and console staging are held by `testdata/community/*.golden` (the commands, output, history and snapshot members recorded from the code before the seam).

The enterprise part (registering the conversion step and the error-code mapping, the codes and their en/zh text, the guides) is in the amendment to enterprise ADR 0039. The hardware and L4 checks (the last group under "Tests") have not been run.

<!-- translation-source-sha256: 94f49d03f7e962338335c2d59d79b9b368424ab55a27518a4f916f31b29d222f # ADR 0093: A Separately Built Server Can Add Install Steps That Run With the Service Stopped; a Build With the Cluster Runtime Uses One to Convert a SQLite Main Database to a Single-Member Replicated Database -->
<!-- translation-source-sha256: 2aa6fa56bd0e9b0c7b9a88fff813838be32334521e96f05ff064697b8c6e5761 ## Background -->
<!-- translation-source-sha256: 0dd0b9b3b6bae9f03ae3b3797016163f7022a146bf290da9ecb9837a9246e9a1 ## Decision -->
<!-- translation-source-sha256: 4541b6e4d966f7922ef47681a2549af118ae35bcc4ddcd8030971acc26945951 ## Extension level -->
<!-- translation-source-sha256: 56f80d2b4813c5297353e9a46f1f12367e22708c9392b22fa4e02bbdd4d97c74 ## Trade-offs -->
<!-- translation-source-sha256: 1a0b2d8ec2995c131ab416ca926bb76783693e736fb869a6d3f4f13e2311daf4 ## Consequences -->
<!-- translation-source-sha256: b56ce429ec27dd32df4a95d90ee1b878fb9e0177f830bb7d306dadf76bc923fd ## Implementation status -->
<!-- translation-source-sha256: 92b29eb379a26045763259573e18b60cec9d90cbf5f51b02a3af22c94fac238f ## Amendment (2026-12-03): An Enterprise Binary Converts a SQLite Single Node When It Upgrades It; the Community Edition's `upgrade` and Console Upload Do Not Change -->
<!-- translation-source-sha256: 2ea486f9aad418ff1b7847b5894447064a7f44347ae67de979edb79b4ba07607 ### The product owner's decisions -->
<!-- translation-source-sha256: d3082453980e8e4ef94a06508cfd1f333235c973870797cb1d211c647b7da3e5 ### Background -->
<!-- translation-source-sha256: a8151e46a8fdf99792d6da22d2bb10e1b91ebf3c001d63b042e768093ab92c79 ### Decision -->
<!-- translation-source-sha256: 74948d49283b6c57d8de424a8cc0c2eee26b1423031d1a3d640eb7220016b15b ### Outcome of each path -->
<!-- translation-source-sha256: 24dde0c57297f727a8d3cafd03efb51b6283f062dfcd58c1cb3e7ecfe633f71d ### Error types and product codes -->
<!-- translation-source-sha256: 1c674e39f8fc07198982bcdcbdaee1101e078a840099133479c6046e521ef5f6 ### The contract between builds and steps -->
<!-- translation-source-sha256: cac8caf57a1864a69469dc218c0f29f30d1b64d2b6a7a7884715a39082f0cd0c ### Documentation -->
<!-- translation-source-sha256: 502b7950c346f81cd8e284a8249808fd194aa7d9626c65dde7bd251f6220301e ### Tests -->
<!-- translation-source-sha256: 5e35f81fafc95fb55eb703fb48881ff0e52ab86ccca7163a38518431abb562e3 ### Trade-offs -->
<!-- translation-source-sha256: a1504b3c91bae4ea139d63ba925f1d0a5cb477ffa1d49e451c33fdc63224f87d ### Consequences -->
<!-- translation-source-sha256: 733c75df8ab64872a1adb3c5f0db2de3185e462c0577d10a6c50efbab7d54a7f ### Implementation status -->
<!-- translation-localized-code-block: ea7aad9da95c6dd3712757f30a8e3aa14c562b98ea6147f87f6486f6e726e84b 77f8b7d1aa7b6a2ced2a58afe2217b85c42909587c787343223dc19450dd7f80 -->
