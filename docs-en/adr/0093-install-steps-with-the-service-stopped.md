# ADR 0093: A Separately Built Server Can Add Install Steps That Run With the Service Stopped; a Build With the Cluster Runtime Uses One to Convert a SQLite Main Database to a Single-Member Replicated Database

Date: 2026-12-01 · Status: Accepted, implemented 2026-12-01 (adds a `cli.Options` extension point to [ADR 0070](0070-extension-tiers-and-edition-boundary.md), used by the cluster runtime of [ADR 0080](0080-cluster-engine-behind-a-runtime-seam.md); does not change the `InstallHook` contract).

- 2026-12-03 amendment (proposed, core part implemented 2026-12-04, GWKS-693): an enterprise binary's `install` and `upgrade` convert a SQLite single node, upgrades driven by an already-shipped binary are refused with a code, and the community edition's `upgrade` and console upload do not change; it replaces decisions 3 and 7 and the last item of Consequences and amends two points of decision 2; see "Amendment (2026-12-03)" at the end.
- 2026-12-04: how the helper is snapshotted and put in place is replaced by the "Amendment (2026-12-04)" of [ADR 0108](0108-upgrade-snapshots-hold-the-replica.md), which supersedes the three corresponding points of R2.

## Background

A separately built server adds to the command line through `cli.Options`, and its install hook (`selfinstall.InstallHook`) runs while the previous service may still be running. In a build with the cluster runtime (`linux && dqlite`), a single node's main database is a single-member replicated database (`gpuworks.db.dqlite`); such a build refuses to start over a SQLite main database (`gpuworks.db`) and does not convert it itself. The offline conversion exists, but no command calls it.

An install hook can meet none of the conversion's preconditions: the service must be stopped (the conversion needs the database to itself); it must run as the service account (the replicated database directory must be owned by the service uid); the source must be at the current schema; the original `master.key` must be there; and the data directory must hold no unfinished restore or conversion. Only the new build's own binary can do it: `upgrade` runs the installed, older binary, which takes only `gpuworks` out of the archive, places no helper, and restores its snapshot over a possibly half-converted directory when the 60-second health probe fails.

The ordinary command line also still treats the data directory as holding only SQLite files: handing ownership back makes the whole tree group-shared (the replicated database directory must be owner-only), maintenance commands know only `gpuworks.db`, and both kinds of upgrade snapshot were designed for SQLite only.

## Decision

1. **Stopped-service steps: `selfinstall.ServiceStoppedStep`, registered through `cli.Options.ServiceStoppedSteps`.** A step has two methods: `Check` is read-only and reports `pending` (`Apply` has work to do); `Apply` runs while the service is stopped, as the service account (`ServiceAccount`: the user name the service runs as, its uid, and the gid of the unit's `Group=`). `Check` gets no account (on a fresh install the account is created after it). Steps run in registration order; both methods must be idempotent (rerunning `install` after a failure runs them again). A build that registers no step behaves on the command line as before.

2. **Order within `install`.** Applies only to builds that register stopped-service steps.

   > Only in builds that register stopped-service steps: the pending-install record of step 4 is now also written by `upgrade`; `install` takes the upgrade lock and removes this installation's console upgrade marker when it writes the record in step 4. See amendments R2 and R3.

   1. **Cluster members.** A data directory of a control-plane cluster member is always refused and nothing is touched; members are installed and upgraded by the cluster commands.
   2. **`Check`.** Runs after the preflight checks and before the binary is replaced or `server.yaml` or data are written; a refusal leaves all of them untouched. Migrating a legacy shared root and recording layout changes happen before the preflight checks, as before.
   3. **Stop and confirm.** The service is stopped only when some step reports `pending`: first confirm the snapshot fits (the sizes of its members within the free space of the filesystem holding `backups/`), then stop the service the way the existing installation record says; with no installation record, the preflight check of the listen addresses stands in (refused under `--skip-check`). After the stop, confirm every listen address is released; if not, refuse and start the previous service again.
   4. **Snapshot.** The same kind of snapshot `upgrade` takes (for members, per [ADR 0108](0108-upgrade-snapshots-hold-the-replica.md)), taken before anything changes; it is a complete way back.

      **The record of the way back.** The way back is decided by the pending-install record `.gpuworks-pending-install.json` in the data directory, never guessed from release names (a community build and a separate build of the same tag report the same release name). The record describes only an install that has not completed, not a fact about the installation, and holds four items: `snapshot` (the snapshot taken before any change), `replaced_sha256` (the binary inside the snapshot, the one replaced), `installed_sha256` (the binary that install put in place), and `data` (a fingerprint of the database content: the sha256 of `gpuworks.db` and of its `-wal`, a missing `-wal` counting as an empty one, plus whether the replicated database directory exists; `-shm` and modification times are left out: a step's `Check` that opens the database read-only still rewrites `-shm` and, after a clean close, creates an empty `-wal`, and neither is a change of data). `data` is refreshed after a failure that follows the stop.

      After the stop, `install` follows this table. "The one the recorded install put in place, database unchanged" means the installed binary's sha256 equals `installed_sha256` and the database fingerprint equals `data`.

      | Record | Snapshot | Installed binary and database | Action | Record becomes |
      |---|---|---|---|---|
      | present | present | the one the recorded install put in place, database unchanged | reuse the recorded snapshot, take none | `installed_sha256` set to this binary, `data` to the current one |
      | present | absent | the one the recorded install put in place, database unchanged | the way back is the cold backup; take none (it would hold the failed build) | as above |
      | present | any | `replaced_sha256` (A restored by hand) | fresh snapshot | a new record |
      | present | any | anything else (D upgraded to since, or a changed database) | fresh snapshot | a new record |
      | absent | — | not this binary | fresh snapshot | a new record |
      | any | — | this binary, outside the first two rows | fresh snapshot (keeps the newest data); the way back is the cold backup, since that snapshot holds this release's binary | removed |

      A new record is `{the fresh snapshot, the binary it holds, this binary, the database now}`. After a fresh snapshot every step's `Check` runs again (the snapshot may have used up space); a refusal then removes that snapshot and starts the previous service again. Refusals around the stop claim only that this run changed nothing; when the record shows an earlier run already replaced the binary, they say so and name the way back.

      The record is removed once no install is pending any more: `install` completes (the service started and passed its health check); no `Check` reports `pending` any more and this `install` completes with a healthy service (when an `Apply` succeeded but the service did not start, the recorded snapshot is still the way back); a command-line `upgrade` succeeds; a console upgrade is confirmed. A record left behind (an upgrade run by an older binary that does not know the record, a service that came up but failed its health check) never makes `install` reuse a stale snapshot: if the binary or the database fingerprint does not match, it falls to the "anything else" row and takes a fresh snapshot.
   5. **Install as usual.** Replace the binary, write `server.yaml`, run the install hooks, write the service definition, hand ownership back.
   6. **`Apply`, then start.**

   Any failure after the stop and before the service starts makes `install` return at once without starting the service, which stays stopped; the error names the cause, the snapshot path and the steps to restore from it. `install` does not switch back to the previous release on its own; the operator decides whether to go back or to fix the cause and rerun. When no step reports `pending`, `install` behaves as before: no stop, no snapshot, and a restart at the end.

3. **`upgrade` and console upgrades do not run stopped-service steps.** (Replaced by amendments R1–R3.) Original decision: `upgrade` is run by the old binary, whose steps belong to the old release and cannot stop the upgrade they are meant to stop; converting inside `upgrade` is not safe either (rollback restores only the SQLite files, and the 60-second probe limit should not bound a conversion). So data changes that need the service stopped happen only in the new package binary's `install`.

4. **Run as the service account: `Command.As`.** A command with `As` runs with the service account's uid: as root, the process credentials are set directly (no supplementary groups); as that account already, it runs unchanged; otherwise it runs through `sudo -u '#<uid>' -- env -i <environment> <command>` without `-g` (letting sudo give the account its own primary and supplementary groups, so common sudoers rules allow it). A command with `As` gets a fixed minimal environment (`PATH`, `HOME=/`, `LANG=C`); none of the caller's variables (such as `GPUWORKS_DQLITE_BIN` or `GPUWORKS_MASTER_SECRET`) are passed on, and the child sees the same environment through root and through sudo. A step that touches the database uses it to run the installed binary again: new files are born owned by the service account, and the database is migrated to the schema of the binary that will serve it.

5. **A replicated database directory counts as an existing database.** When the data directory holds only `gpuworks.db.dqlite` and no `gpuworks.db`, `install` likewise treats it as an existing database: it neither asks for nor writes an initial administrator password.

6. **When ownership is handed back, the replicated database is owner-only.** `install`, `upgrade` and rollback still make the whole data directory group-shared when they hand ownership back; after that they run `chmod -R go-rwx` on `gpuworks.db.dqlite` and on the conversion's work directories (`.gpuworks-sqlite-import-*`, which hold a copy of `master.key`) and clear setgid on the directories inside them; the owner becomes the service account as usual. This applies to every build; a data directory without a replicated database is not affected.

7. **A build with the cluster runtime that refuses a SQLite main database says how to fix it.** (Replaced by amendment R4.) Original decision: the refusal is a typed error carrying the database path and the install directory, whose English text points to "unpack the release package and run `install --dir` with the binary in it"; it appears only in the server log and the start failure output, and the command line has no locale, so the core gives it no product code.

8. **The conversion is decided and carried out in one place, behind `linux && dqlite`.** The read-only decision (for `Check`) and the execution (for `Apply`) share one decision table, and both results are typed so callers tell them apart with `errors.As`:

   | Data directory | Result |
   |---|---|
   | has `gpuworks.db.maintenance` (an earlier conversion did not finish) or a restore marker | interrupted; nothing is touched |
   | has both `gpuworks.db` and `gpuworks.db.dqlite` | conflict; nothing is touched |
   | has only `gpuworks.db.dqlite` | no conversion needed |
   | has neither | no conversion needed (fresh install) |
   | has only `gpuworks.db` | conversion needed |

   When a conversion is needed, the decision checks its preconditions first and refuses with a precondition error carrying a reason and parameters when one fails: `master.key` exists and is not empty (installations relying only on `GPUWORKS_MASTER_SECRET` are not supported); the source schema version is not newer than this build's; the free space on the data directory's file system is at least three times `gpuworks.db` plus `-wal` (one consistent backup, and at most two copies for the replicated database; the source is archived by rename and takes no extra space).

   The execution runs as the service account: it first confirms that it owns the data directory, then, if the source lacks migrations, migrates it in place to the current schema with the SQLite backend, and finally imports it. A source that already has every migration is never opened for writing, so on failure the source files are byte-for-byte unchanged; a migrated source has the `install` snapshot as its way back.

   Failure codes and texts belong to the build that registers the step: the core gives only typed errors with parameters, whose reason values are internal values used to pick a code and never go on the wire, and the build maps them to its own UPPER_SNAKE product codes ([ADR 0067](0067-runtime-outcomes-as-codes.md)).

## Extension level

Stopped-service steps, like install hooks, are L1 ([ADR 0084](0084-extension-levels-and-table-kind-registry.md) decision 1). The core decides when they run, the state of the service and whether there is a snapshot while they run, and whom they run as; the build decides only what they do. They are not opened to L2 or L3.

## Trade-offs

- **Convert in `install` vs convert when `serve` starts.** Converting at start would also cover an `upgrade` launched by an old binary, but that path has no helper, and a conversion longer than 60 seconds would have the snapshot restored over a half-converted directory. `install` costs one more command and buys no time limit, a stopped service on failure, and a snapshot to go back to.
- **A new extension point vs letting the install hook stop the service.** The hook does not know the service manager or the service account; letting it stop the service would copy the core's service management.
- **Run as the service account vs run as root and change the owner afterwards.** Changing the owner means enumerating every file of the replicated database; the file layout belongs to the helper, and the core should not enumerate it on the helper's behalf.
- **Process credentials or `sudo -u` vs `setpriv`.** `setpriv` may be missing on trimmed systems, and it passes the caller's environment to the child.
- **Switch back to the previous release automatically vs stay stopped.** When the conversion fails, the service is stopped, the data is untouched and there is a snapshot; switching back is a few documented commands.

## Consequences

- In a build that registers stopped-service steps, `install` stops the service when there is work to do, and the downtime includes the snapshot and the conversion, which grow with the database.
- The check after the stop looks only at listen addresses; an old server process listening elsewhere and ignoring the runtime lock is invisible to it, so the install manual requires stopping every server process first.
- **Three gaps a single-member replicated database has on the ordinary command line.** Until they are closed, the release build for ordinary single nodes cannot be switched to a build with the cluster runtime; the first release that makes single nodes use a replicated database by default must also include [ADR 0108](0108-upgrade-snapshots-hold-the-replica.md) and [ADR 0112](0112-server-unit-kill-mode-mixed.md):
  1. Maintenance commands (`reset-password`, `migrate`, plugin commands, extra subcommands, `uninstall`'s resource list) open the database only as SQLite and create an empty SQLite file next to the replicated database. Handled by [ADR 0107](0107-maintenance-commands-open-the-served-backend.md).
  2. The console upgrade snapshot was not designed for a replicated database. Handled by [ADR 0108](0108-upgrade-snapshots-hold-the-replica.md).
  3. The `upgrade` snapshot holds only the SQLite group of files, so rollback cannot bring the replicated database back. Handled by [ADR 0108](0108-upgrade-snapshots-hold-the-replica.md).
- `upgrade` does not replace the database helper (no effect while the helper protocol version is unchanged; ADR 0108's amendment of 2026-12-04 changed this so the helper is put in place with each upgrade).
- (Replaced by amendment R2.) Original text: an `upgrade` launched by a binary that does not know stopped-service steps, targeting a build with the cluster runtime, has no early check and fails only after the 60-second probe; this ADR does not take the approach of asking the staged binary.

## Amendment (2026-12-03): An Enterprise Binary Converts a SQLite Single Node When It Upgrades It; the Community Edition's `upgrade` and Console Upload Do Not Change

Status: Proposed (core part implemented 2026-12-04, GWKS-693). This section replaces decisions 3 and 7 and the last item of Consequences, and amends two points of decision 2, both only in builds that register stopped-service steps: the pending-install record is also written by `upgrade` (R2); an `install` with stopped-service steps takes the upgrade lock and removes this installation's console upgrade marker when it writes the record (R3).

### The product owner's decisions

1. **Option A (2026-12-03; GWKS-583, enterprise ADR 0039).** The enterprise edition ships one package, shared by single nodes and three-member clusters, whose main database is only the single-member replicated one; upgrading a SQLite single node with this package converts it, the same way `install --dir` does.
2. **An upgrade driven by an already-shipped binary does not need to convert (2026-12-03).** An `upgrade` run by the installed old binary, and a console upload on an already-shipped server, are refused with a code that points to the new package's `install --dir`.
3. **`upgrade` does not affect the community edition (2026-12-03).** A community build's `upgrade` and console upload are exactly as today: no new probe, failure mode or refusal; the automatic conversion happens only when the binary running the upgrade is an enterprise one.

The mechanism below is this amendment's proposal, not the product owner's decision.

### Background

Under decision 3, only the new package binary's `install --dir` converts. When an existing SQLite single node reaches the new package through `upgrade --archive` or a console upload, the new server does not start and is rolled back automatically, with the reason only in the server log. Shipped code cannot be changed, so it can neither run the new package's `install` nor refuse early; the only new code that runs after it is the new server itself (and, for a console upload, the new binary's `GuardStart` on every start).

### Decision

**R0. Every new behavior sits behind an extension the build registers; the core provides only the neutral seam.** Two switches decide all the behavior this amendment adds. An open-source build has neither, so its command line and server are byte-for-byte as today:

| Switch | Who has it | What it decides |
|---|---|---|
| 1. The running build registers stopped-service steps (as in decision 1) | enterprise | `upgrade`'s step probe and orchestration, the `service-stopped-steps` subcommand (R2), the protocol gate for a replicated-database target (R6), `install`'s upgrade lock (R3); removing the console marker and recording "superseded" only when a step reports `pending` |
| 2. The running build cannot open a SQLite main database (its serving backend is the replicated database, as in [ADR 0108](0108-upgrade-snapshots-hold-the-replica.md) decision 1) | enterprise (`linux && dqlite`) | the step-back on the first start after a console upgrade (R3) |

Switch 2 must be a value fixed at build time, not one that depends on an opened database (the console upgrade guard reads it before the database is opened).

A neutral seam is added as well: `cli.Options.ErrorCodes func(error) error`, the build's error-code mapping. The core routes errors through it in three places: the log line when `serve` fails to start, the `Error` of the install history, and the output of `upgrade`, `install` and maintenance commands; the core itself gives only typed errors and adds no product code; without a mapping (open source) errors are output unchanged. **The mapping's contract:** it decides by type only (`errors.As`) and never parses text ([ADR 0067](0067-runtime-outcomes-as-codes.md) decision 7); it gives a code by wrapping the original error with `messages.WrapProductError`, so the original type is still reachable with `errors.As`; it returns errors it does not recognize unchanged; it only adds a code and never changes whether something fails or its exit code. `selfinstall` is a leaf package, so `cli` passes the mapping in as a parameter.

**R1. Convert only on paths where an enterprise binary holds the way back.**

| Path | What happens | See |
|---|---|---|
| `install` and `upgrade` run by an enterprise binary | convert after stopping the service | decision 2, R2 |
| `upgrade` run by a community binary, whatever the target | as today. When the target is an enterprise package: the new server refuses before changing anything, and the old `upgrade` rolls back as usual | R4 |
| `upgrade` run by an already-shipped enterprise SQLite binary | as the row above | R4 |
| console upload on an already-shipped server | a community edition with the edition check refuses with `SERVER_EDITION_MISMATCH` (unchanged); otherwise the new enterprise binary refuses with a code on its first start and steps back at once | R3 |
| enterprise binary swapped in by hand | refused with a code on every start | R4 |

Switching from the community edition to the enterprise edition uses the enterprise package's `install --dir` (enterprise ADR 0039 decision 3), or `upgrade --archive` run by the binary in the enterprise package. Converting within the old `upgrade`'s 60-second probe is not safe, for the reason in the first trade-off.

**R2. An enterprise binary's `upgrade` runs the target release's stopped-service steps (replaces decision 3).** Takes effect only when the running build registers stopped-service steps.

- **The steps belong to the staged new release, not to the binary running `upgrade`.** The runner and the target can differ (for example, installing a community package with the new enterprise package's binary), so `upgrade` asks the staged binary, the same way it already asks for `edition`.
- **The hidden subcommand `service-stopped-steps` exists only in builds that register stopped-service steps** (an unknown subcommand in community builds): `version` prints `{"protocol":1}`; `check --dir` runs each step's `Check`; `apply --dir --user --uid --gid` runs each step's `Apply` (dropping to the given service account through `Command.As`). It prints one line of JSON: to go on, `{"pending":true|false}` or `{"done":true}`; a refusal is `{"code","params","message"}`; exit code 0 is an answer, 1 a refusal, 2 an unknown usage.
- **Protocol number.** The runner accepts only protocol numbers it knows; a target that answers `version` with another number or a non-integer, or then cannot answer `check`, is refused with a typed error, nothing changed, pointing to the target package's `install --dir`. A target that does not answer `version` (no JSON line on stdout: the community edition, enterprise releases before this amendment, or `version` itself failing or timing out) has no steps, as today. Changing the format of that JSON line raises the protocol number. The console upgrade protocol `ConsoleUpgradeProtocol` and the console's two gates (SQLite ≥1, replicated database ≥2) do not change.
- **The helper is staged and verified together with the binary.** When the archive holds `gpuworks-dqlite`, `upgrade` takes it out with `gpuworks` at staging and puts it beside the staged binary, checked the same way as the binary. A step's `Check` and `Apply` may assume only that `gpuworks` and `gpuworks-dqlite` sit next to the binary. (The original "placed only when there are steps" and its two reasons are replaced by the "Amendment (2026-12-04)" of [ADR 0108](0108-upgrade-snapshots-hold-the-replica.md): the helper goes into the snapshot, is put in place before the binary on every upgrade, and is put back on rollback.)

Only when the staged release answers `pending` does the order change:

1. Cluster members are refused as usual.
2. After staging and checking the edition, run the staged binary's `check`; a refusal has changed nothing and leaves the service alone.
3. Hooks, ownership handover, stopping the service, confirming the listen addresses, writing the snapshot (members per ADR 0108); after the snapshot run `check` once more, and on a refusal remove the snapshot and start the previous service.
4. Write the pending-install record (as in decision 2 step 4) and at the same time remove this installation's console upgrade marker. **The marker is removed only in this step**; a refusal in any earlier step leaves it alone (the service started again may be exactly the new release of an unconfirmed console upgrade, which relies on the marker to count starts and roll back). Before removing it, look at it: when the marker's `to` equals the installed release, record a failed upgrade in the install history whose reason is "superseded by `upgrade`" (for `install`, "superseded by `install`"), carrying the marker's `backup`, and print "earlier way back: <backup>".
5. Put the binary and the helper in place, hand ownership back, and run the installed binary's `apply`.
6. Start the service and probe it within 60 seconds; the conversion finishes before the start, so the probe limit covers only the start.

**Failure.** The rules are those of `install`: a failure before a step changes data leaves the previous release running; a failure after that does not switch back automatically. Any failure after step 4: refresh the database fingerprint in the record (a later `install --dir` reuses this snapshot); **do not restore the snapshot** (it holds no replicated database, so restoring it makes the next conversion refuse with a conflict and loses the writes made after the conversion); the service stays stopped; the error is `*selfinstall.UpgradeHeldError` with the step's code wrapped inside unchanged, and its text names the snapshot path and "fix the cause, then run this package's `install --dir`", without suggesting to rerun `upgrade`; the install history records a failed upgrade that was not rolled back.

**Interruptions during `apply`.** The goal is that a terminal hang-up does not interrupt the conversion:
- `apply` runs in its own process group, and the commands it starts through `Command.As` stay in that group; each command `install`'s `Apply` starts through `Command.As` runs in its own process group.
- `upgrade` and `install` catch and discard SIGINT, SIGTERM and SIGHUP until `apply`/`Apply` returns (not SIG_IGN, or the children would not receive the SIGTERM used to abort); the steps after it use a context that these signals do not cancel.
- The sudo branch uses `sudo -n`, and `sudo -n true` runs before the service is stopped; when a password is needed the command is refused and nothing changes.
- The steps' commands write their standard error to a separate log, `logs/service-stopped-steps-<time>.log` (owned by the service account from creation); standard output carries only the final JSON line, written after the conversion finishes.
- A conversion is aborted by sending SIGTERM to the matching process group; the result is the same as aborting on cancellation: the conversion stops at a checkpoint, keeps `.maintenance`, and is handled by `recovery.txt`.
- Only on the sudo branch with sudo's `use_pty` does the command run in another session. There it depends on `service-stopped-steps apply` to forward the signal: its cancellation sends SIGTERM through `cmd.Cancel`, not the SIGKILL that `exec.CommandContext` sends by default. No `WaitDelay` is set: after forwarding, it waits until the child exits, since closing the database and syncing directories take time that grows with the database and no single limit fits every database.
- Where to send it: for `upgrade`, the process group of the `apply` process (`gpuworks service-stopped-steps apply`), `kill -TERM -<pid of apply>`; the conversion child and the `gpuworks-dqlite` it starts are in that group, and the helper also has `Pdeathsig`. `apply` refuses and exits 1, and `upgrade` reports `UpgradeHeldError` and refreshes the record. For `install`, the process group of the step command that is running (for example `gpuworks convert-sqlite`), `kill -TERM -<pid of that command>`; `Apply` returns an error, and `install` leaves the service stopped, refreshes the record and names the snapshot and the recovery steps. An operator who does not want to wait sends SIGKILL, with the same result.
- `systemctl stop gpuworks` has no effect during the conversion: the service was stopped before `apply`, and the conversion runs in the session that runs `upgrade`, not in the service unit's cgroup. If someone runs `systemctl start` during the conversion, the new binary cannot take the runtime lock the import holds; it exits and is restarted every 3 seconds, harmlessly.
- The three outcomes after an interruption: converted, as usual; stopped during the import, `.maintenance` is left, to be handled with `recovery.txt`; stopped during the SQLite migration before the import, there is no marker and the source is partly migrated, and the next `install --dir` counts the missing migrations again, continues the migration where it stopped, and then imports.
- None of the above helps when the whole cgroup is ended: host shutdown, `loginctl terminate-session`, distributions with `KillUserProcesses=yes`, and running `upgrade` through `systemd-run` or another unit each send SIGTERM and then SIGKILL to the whole scope or unit. The guide suggests running the upgrade in tmux or nohup.

**`upgrade --check` does not change.** It returns before staging and does not report whether a conversion would happen.

**R3. A console upload does not convert.**

- **Uploading on an already-shipped server.** A community edition with the edition check refuses an enterprise package with `SERVER_EDITION_MISMATCH` (unchanged); otherwise the old server stages, snapshots, swaps the binary and exits as before, and the new binary handles what follows.
- **When to step back.** The new binary's `GuardStart` decides after counting the start and before opening the database, and steps back when all four hold: there is an upgrade marker for this release; this build cannot open a SQLite main database (only enterprise builds meet this, so a community build's `GuardStart` does not change); the configured main database path holds a SQLite database; it is not a cluster member.
- **Step back at once instead of after three starts.** Restore only `master.key` and `server.yaml` from the snapshot, write the install history, and write the binary last. **The database is never touched**: the main database and its `-wal` and `-shm` stay as they are (the old server may have been killed without a checkpoint, and this build never opened the database, which is newer than the online copy in the snapshot). The history is written before the binary and records a failed upgrade that was rolled back, whose `Error` is the refusal's text through the error-code mapping; if interrupted midway, the next start steps back again. Then remove the marker and exit, and the service manager starts the old release. If the step-back itself fails, keep the marker, write the log, exit, and do not open the database.
- **The old console can only show "rolled back"**; the reason and the way out are only in the server log and the install history. So the enterprise guide's troubleshooting table gains a row: after a console upload, "rolled back" with a main database that is still SQLite means running the new package's `install --dir`.
- **Uploading on the new release adds no check before swapping the binary.** An enterprise release build cannot open SQLite, so its runtime main database is always the replicated one and there is nothing to check; the exceptions (enterprise SQLite packages from before option A, enterprise untagged development builds) are caught by the new binary's step-back on its first start. The console path adds no 409, and the core's `docs/reference/api.md` does not change.
- **Then run the new package's `install --dir`.** An `install` with stopped-service steps removes this installation's console upgrade marker when it writes the record in decision 2 step 4, and records an unconfirmed upgrade it supersedes as in R2 step 4 (otherwise, after a successful conversion, `GuardStart` would fall back to the old rule and could restore the SQLite snapshot next to the replicated database). It takes the upgrade lock before `Check` and holds it until the health check ends, excluding `upgrade`, console staging and `uninstall`. Both apply only in the enterprise edition (switch 1).

**R4. A start that does not convert is refused with a code (replaces decision 7).** Where no path can convert (an `upgrade` run by a community or already-shipped enterprise binary, a binary swapped by hand), the enterprise `serve` still refuses a SQLite main database where it opens the database, changing nothing. The error is still the core's `*store.SQLiteConversionRequiredError`, given a code by the enterprise error-code mapping. Its text first gives the way out that holds in every state: unpack this release's package and run the `install --dir <install directory>` in it; `upgrade --archive` follows as the equivalent form; last, it says the source database was not changed; it does not say "upload from the console". Maintenance commands that meet it are likewise given a code through the mapping ("no code" in [ADR 0107](0107-maintenance-commands-open-the-served-backend.md) means the core defines none).

**R5. When the work directory can be removed.** After a successful conversion and once the new release is confirmed running, `original.db` and `backup.db` in the work directory and the pre-conversion snapshot in `backups/` are the same way back. `recovery.txt` is written by phase: before activation, do not remove it; after activation, it can be removed once the new release is confirmed running. Nothing removes it automatically, and the console does not prompt.

**R6. Going back to the SQLite release from before the conversion.**
- **Going back uses only the snapshot or a cold backup.** The steps: stop the service; put back the pre-conversion snapshot from `backups/` (the old binary, `gpuworks.db`, `master.key`, `server.yaml`); move `gpuworks.db.dqlite` and the operation directory away; start. Data written after the conversion is not in the snapshot and is gone after going back.
- **An `upgrade` over a replicated database requires the target release's console upgrade protocol to be ≥2** (protocol 2 means snapshots and restores carry the replicated database, as in [ADR 0108](0108-upgrade-snapshots-hold-the-replica.md) decision 5). Effective only behind switch 1. Otherwise it refuses with `*selfinstall.ReplicaTargetError`, nothing changed, with text giving the real condition (the target's snapshot does not carry the replicated database, and older builds would also start on an empty database) and pointing to the snapshot way back.
- **New code cannot stop three misuses**: running the old package's own `install --dir`, running `upgrade --archive` with the old package's binary, and swapping the old binary back by hand; older builds create an empty database, and the result can be recovered without loss: stop the service and delete the new `gpuworks.db`, `-wal` and `-shm`; the replicated database is still there unchanged. The guide says to go back only with the snapshot. **No on-disk marker** is added to stop them: a placeholder that could stop old binaries would have to be known by every open, snapshot, restore and uninstall path in new code.

**R7. The community edition does not change; cluster members are refused as usual; build tags.**
- **The community edition** neither registers stopped-service steps nor serves from a replicated database: `upgrade` stages no helper, probes nothing, writes no record and has no protocol gate; console staging and the protocol gates do not change; `GuardStart` has no step-back branch; `install` takes no upgrade lock and does not remove the console marker; `service-stopped-steps` is an unknown subcommand; there is no error-code mapping; no product code or HTTP error is added.
- **Cluster members**: `upgrade` refuses with `ErrClusterMember` as usual, the console refuses with `cluster_member` as usual, and R3's step-back conditions exclude members too.
- **Build tags**: the seam itself carries no build tag and takes effect according to the switches; deciding and running the conversion stay behind `linux && dqlite` (decision 8); untagged builds and tests do not need the helper.

### Error types and product codes

The core adds no product code and gives only typed errors; all five types appear only on enterprise paths, and the enterprise error-code mapping (R0) maps them to the enterprise edition's own codes and en/zh texts.

| Type | When |
|---|---|
| `*store.SQLiteConversionRequiredError` (existing) | a SQLite main database met off a path that can convert (R3, R4); only behind `linux && dqlite` |
| `*selfinstall.UpgradeHeldError` | `upgrade` fails after running the steps; the service stays stopped and is not rolled back automatically (R2) |
| `*selfinstall.StagedStepsError` | a target that answered `version` cannot answer `check` or `apply` (R2) |
| `*selfinstall.ReplicaTargetError` | the main database is replicated and the `upgrade` target's protocol is <2 (R6) |
| `*selfinstall.UnreadableRecordError` | `install` meets a pending-install record that is there but cannot be read: it does not know what the previous run changed, so it refuses before stopping the service and taking a snapshot, and does not let a new snapshot take its place |

An unreadable record is a type in one place only: the refusal before the service stops returns `*selfinstall.UnreadableRecordError`. When a step's `check` refuses first (or another refusal that says this run changed nothing), the error is the step's or that refusal's own; the unreadable record and the candidate snapshots appear only in the text of its "this run changed nothing" clause, and the code stays the step's.

The steps' own codes (the enterprise `DATABASE_CONVERSION_*`) are passed on unchanged by the core through that JSON line, without recognizing any text. The console path adds no HTTP error.

### The contract between builds and steps

Open source specifies only the parts the core depends on: a build that registers stopped-service steps answers `service-stopped-steps version|check|apply` as R2 says; a step's `Check` and `Apply` may assume only that the staged `gpuworks` and `gpuworks-dqlite` sit next to the binary; the error-code mapping follows R0's contract. Both contracts have contract tests in `internal/testenv/extmodule` ([ADR 0070](0070-extension-tiers-and-edition-boundary.md) decision 11). Changes to the enterprise implementation are recorded in the amendments of enterprise ADR 0039.

### Trade-offs

- **New behavior behind a seam the enterprise edition registers vs a core change for every build.** The latter would raise the console upgrade protocol, probe the staged binary on every upgrade, and add product codes and a 409; the product owner required that the community edition's `upgrade` be unaffected.
- **A `version` only the enterprise edition answers vs raising the console upgrade protocol.** `version` exists only in builds that register steps, so community builds change nothing.
- **The build's error-code mapping vs codes defined by the core.** These errors appear only on enterprise paths; codes defined by the core would make the community edition carry codes it never returns.
- **The console checks before swapping the binary vs no check.** There is no case to handle on any build.
- **Upgrades driven by an already-shipped binary: refuse vs convert in the new release.** The latter would need a refreshed console snapshot, a per-file decision table and a manually cleared "held" state for `GuardStart`, and the helper embedded in the server; the product owner decided conversion is not needed, and refusing is deterministic.
- **Console: step back on the first start vs after three starts.** This build never opened the database; waiting for three starts only adds 12 seconds and three identical log lines.
- **Ask the staged binary vs use only the runner's own steps.** The runner and the target can differ; the cost is one hidden subcommand and one line of JSON.
- **Take the helper out when staging vs embed it in the server.** Embedding would require every tagged compile to fetch the helper first and embed it per architecture, adding about 8 MiB.
- **Ignore terminal interrupts during `apply` vs abort on cancellation.** Aborting on Ctrl-C would turn a conversion that could have finished into a half-done state to handle by hand with `recovery.txt`; to abort deliberately, send SIGTERM to the process group.
- **No on-disk marker**: the reason is in R6.

### Consequences

- The community build's command line and server do not change; the difference is only in the code: the seam is there, but nothing registers it.
- When an enterprise command-line upgrade needs a conversion, the downtime includes the snapshot and the conversion.
- During a conversion three things exist at once: the snapshot, the work directory (`backup.db` and `original.db`) and the replicated database (at most two copies); `Check` and the snapshot check each verify space.
- `upgrade` and console uploads driven by an already-shipped binary still fail and roll back; on an already-shipped server the console cannot show the reason. The release notes say "unpack the new package and run `install --dir` (or `upgrade --archive`) with the binary in it".
- In the enterprise edition the pending-install record is written in two places, `install` and `upgrade`, and when it is removed does not change; both remove this installation's console upgrade marker when they write the record, and superseding an unconfirmed console upgrade leaves a history entry carrying its `backup`.

<!-- translation-source-sha256: b0fdcdab865e7da4cf3054593cf3294d0a9b2e5aafde8670e82fc91a43ce1323 # ADR 0093: A Separately Built Server Can Add Install Steps That Run With the Service Stopped; a Build With the Cluster Runtime Uses One to Convert a SQLite Main Database to a Single-Member Replicated Database -->

<!-- translation-source-sha256: b7801f6d36a7194bc6f189dd8b4d469c00607fabcbb7874774ab8eeef39659f3 ## Background -->

<!-- translation-source-sha256: 91d0c9d0d8c4c7f4114741096297a8f0261e80a7748a090d9e68c90e21dee38d ## Decision -->

<!-- translation-source-sha256: 84a25665853ffb840b448d5f92e6dc2e1c548c54658a897dca89332cdfa6bd51 ## Extension level -->

<!-- translation-source-sha256: 90d2798d36545c8d14121a0d76b413a34c600dfd6d54bc49c44093edc2a7ac15 ## Trade-offs -->

<!-- translation-source-sha256: b429f0e932cbf2fd686b079ab6f30e2bb9d81386b619e6338a541b238926c3b8 ## Consequences -->

<!-- translation-source-sha256: e63b8956816de75fb2c3c98e52f7c26a582ee0221cda8b15c677383783b0a806 ## Amendment (2026-12-03): An Enterprise Binary Converts a SQLite Single Node When It Upgrades It; the Community Edition's `upgrade` and Console Upload Do Not Change -->

<!-- translation-source-sha256: 3274f84c7cd6029e09908da98cfe806e9f0d17225623a86cdd012a800e64f059 ### The product owner's decisions -->

<!-- translation-source-sha256: 5ab7bde821a021ff4f1cc7055cffcbe37afea551cf87a8142974336cd8d9bdd0 ### Background -->

<!-- translation-source-sha256: 923a4d1716a81823f78681a1cebc59c917cd08f3f662a791e82da64110dd24e2 ### Decision -->

<!-- translation-source-sha256: 55bde444e321b062559d99b123e97c218dd275924497af10cbed0a68fb2ddeca ### Error types and product codes -->

<!-- translation-source-sha256: a8b779c8ab68725f16f73e45afbe3f6f3f50623af35e36a3760fab234475c1bc ### The contract between builds and steps -->

<!-- translation-source-sha256: 13daae1cf22267054958ed9e038c6df219bc67b8e0ff5fb9f053a3fedb562bcf ### Trade-offs -->

<!-- translation-source-sha256: 4686d3d02de45f620e2ee73bdad5fade183a1ca25c7f7a91e288c3ade99eb56d ### Consequences -->
