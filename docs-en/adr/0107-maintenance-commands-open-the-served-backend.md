# ADR 0107: Commands That Open the Main Database Outside Serve Open It With the Backend the Build Serves; a Replicated Database Belongs to One Process at a Time, and Its Database Process Runs Only as Its Owner

Date: 2026-12-02 · Status: Proposed, implemented 2026-12-02 (GWKS-603, GWKS-604; carries out item 1 of the Consequences of [ADR 0093](0093-install-steps-with-the-service-stopped.md); in the direction of [ADR 0080](0080-cluster-engine-behind-a-runtime-seam.md)).

- 2026-12-03 (GWKS-653): `support-bundle` also opens the main database with the backend the build serves.
- 2026-12-12 (GWKS-1056): the SQLite checklist snapshot is retried within its limit when it meets a write, and every `unknown` of `server.database` carries a code and params; see the 2026-12-12 amendment after the decisions.

## Background

In a build with the cluster runtime (`linux && dqlite`), the main database of a single server is a single-member replicated database, `gpuworks.db.dqlite`, and there is no `gpuworks.db`. `serve` picks its backend by build, but the commands that open the main database outside `serve` (`reset-password`, `migrate`, every `plugin` subcommand and the host-step hook, extra commands, `uninstall`'s resource checklist, `support-bundle`) all treated it as SQLite: on a replicated database they either reported that the database does not exist, created an empty SQLite database beside it (so the next start was refused), or took "could not read" as a pass (`plugin compat`).

A replicated database differs from a SQLite file in three ways that decide how these commands change:

- **It belongs to one process at a time.** Opening it starts the database process `gpuworks-dqlite` and holds the runtime lease (`<db>.runtime.lock`), which `serve` holds while it runs. SQLite lets a maintenance command open the same file beside a running server; a replicated database does not.
- **The files the database process writes are accessible only to the owner.** The replicated database's directory is owner-only (ADR 0093 decision 6). Running the database process as another account (root included) leaves files the owner cannot read, so `store` refuses to open it when the owner is not the effective user.
- **A cluster member is not a single server.** A member that is joining, a registered seed member and a member of a multi-member cluster are maintained by the cluster commands and cannot be opened as a single member.

## Decision

1. **`app` gives the serving backend, and the command line takes it from one place.** `app.ServingBackend()` is the only source of the build's serving backend, used by both `serve` and the maintenance commands, so they cannot pick different backends. Every maintenance path in `cli` takes the backend through one unexported method; when ADR 0080 passes the backend through `cli.Options`, only that method changes. It is not in `store` (`store` does not choose a backend at compile time), and `cli` gets no build tag.

2. **Maintenance commands have one opening entry, `store.OpenMaintenance`, which opens with the serving backend.** `migrate`, `reset-password`, `plugin` and `Env.OpenMaintenanceStore` all go through it. SQLite is as before. A replicated database, in this order:
   1. **A read-only judgement before the lease, creating nothing.** No data directory, or no `gpuworks.db.dqlite`, is refused (`NoDatabaseError`): maintenance commands never create a replicated database, `migrate` included; `serve` creates it on its first start. A `gpuworks.db` is refused as `serve` refuses it (`SQLiteConversionRequiredError`). An owner that is not the effective user, when the current user is not root either, is refused (`DatabaseOwnerError`).
   2. **Take the runtime lease**, without creating the data directory; a held lease is refused (`DatabaseInUseError`).
   3. **Check step 1 again under the lease**, and refuse an unfinished join, maintenance or restore, and a multi-member directory or one with a transport identity (`ClusterMemberDatabaseError`).
   4. **Open**: the database process runs as the replicated database's owner (decision 4) and runs the core migrations, the default data and the extension migrations, as `serve` does at start; it does not do the business writes of a start.

   **The two read-only places** (`plugin compat`'s version markers and `uninstall`'s resource checklist) also open by backend and go through steps 1 to 3, without migrating or checking the schema version (`compat` exists to read a newer database with an older binary). "Read-only" on a replicated database means no business data is written: the database process itself writes Raft term and vote records, and may append log entries when it becomes leader.

   **`store.OpenWith` itself refuses to create a SQLite file beside a replicated database** (when the target file does not exist and `<path>.dqlite` does, it returns `ReplicatedDatabaseError` and creates nothing). This holds for every SQLite opener, not only maintenance commands.

3. **Membership has one judgement, made under `server.lock`.**
   - The judgement is `install`'s existing `selfinstall.ClusterMember`: registered, joining and multi-member all count as members and are maintained by the cluster commands, including a registered seed with one member.
   - On the replicated path the order is: decision 2 step 1's read-only judgement → take `server.lock` → judge membership → take the lease by decision 2. A directory with no replicated database is refused at step 1, before `server.lock` even appears. Not every cluster command takes `server.lock`; what keeps member directories out is decision 2 step 3's check under the lease.
   - **A lock file is not a path to another file.** `server.lock` and the lease file are opened without following symlinks and must be regular files with a single name, or are refused; root hands only a lock file it owns, which it has just created, to the data directory's owner, and never chowns a file that already belongs to another account.
   - The order matches `serve`: `server.lock` first, then the lease; a `serve` restarted while a maintenance command runs waits for `server.lock` (up to 10 seconds) rather than failing at once on the lease. Both locks are released when the store closes.

4. **The database process runs only as the replicated database's owner: when root runs the command, only the database process drops privilege.**
   - When the current user is root and the replicated database's owner is not, the database process starts as the owner and group of the replicated database's directory, with no supplementary groups; the `gpuworks` process itself stays root.
   - **The relaxation and the drop are one value.** Only the maintenance entry and the two read-only entries compute, under the lease, "run the database process as uid X, gid Y" and pass it down explicitly, and the owner check accepts "the current user is root and the database process runs as the owner" for that one opening only. `serve`, the cluster commands and every other caller do not pass it; the strict owner check is unchanged for them, and their database process has no credential.
   - **The target of the drop is taken under the lease without following symlinks.** The uid and gid come from an `Lstat` of the canonical path `<db>.dqlite`; a symlink or a non-directory is refused. The database process is given this same canonical path. Its owner must equal the data directory's owner, or it is refused. So the database process runs as root only when the data directory itself belongs to root: the data directory's owner cannot swap `.dqlite` for another account's directory to make root start the database process as that account.
   - **A dropped database process gets only a fixed minimal environment** (`PATH`, `HOME=/`, `LANG=C` and the role record switch `GPUWORKS_RAFT_RECORDS=1`) and does not inherit the caller's (the same uid can read a process's environment, so secrets exported in a root shell must not reach the service account that way); without a drop the environment is unchanged.
   - The drop concerns only the database process: the `gpuworks` process writes no file itself in a single-member replicated directory with no transport identity.
   - So `sudo gpuworks reset-password`, `migrate`, every `plugin` subcommand, `uninstall`, `host-setup` and extra commands complete in one process, with arguments, working directory and environment variables (`SUDO_USER`, `GPUWORKS_DATA_DIR`) unchanged; `clock reset` and `pstate clear` still require root and record `SUDO_USER`; `host-setup` still checks manifests in the root process.
   - A user that is neither the owner nor root is refused with `DatabaseOwnerError`, whose text says to run with `sudo` or as the owner; there is no automatic escalation through `sudo`. When the database process fails to start as the owner, the refusal names the database process's path and says to run the installed binary.
   - SQLite is unchanged: no drop, and success or failure follows the file's own permissions.

5. **While the service runs, every command that opens the replicated database is refused.**
   - This includes the read-only commands that run beside a running server on SQLite (`plugin list`, `verify`, `state`, `compat`, `host-setup`).
   - The refusal comes from decision 3's `server.lock` (the existing "the server is running; stop it first"; when the lock file names no live pid, it names the lock file); a lease still held after `server.lock` is taken returns `DatabaseInUseError`. Whether the server "is running" is decided by the lease; the earlier check only picks the wording.
   - The exception is the host-step hook in `install` and `upgrade` (it runs while the service is still up): when a package declares host steps and the replicated database cannot be read, it skips applying entirely (no prune), leaves the applied host configuration alone, prints one warning line, and asks the operator to run `plugin host-setup` after stopping the service: refusing would fail the whole `install` or `upgrade`, and applying an empty set with prune would delete all host configuration.
   - The running service does not act on the command's behalf. SQLite is unchanged.

6. **`uninstall`'s resource checklist reads the serving backend.**
   - SQLite: unchanged.
   - Replicated database: opened in the root process by decision 4, querying the same allow-list as SQLite. Starting the database process gets 1 minute of its own; the queries keep 10 seconds.
   - While the service runs `server.database` is `unknown`; the way out is to stop the service first, or to pass `--keep-resources` explicitly; `uninstall` does not stop the service itself to read the checklist (`--dry-run` promises not to stop it). A build without the cluster runtime that meets a replicated database directory is `unknown` too, and says to run the installed binary.
   - `uninstallcheck.Item` carries an optional `code`, so `--json` scripts tell reasons apart without parsing text. The values are declared in `messages` with en/zh text (they arise only on the server side, so not in `proto`):
     - `UNINSTALL_DATABASE_IN_USE`: the service is running;
     - `UNINSTALL_DATABASE_NEEDS_CLUSTER_RUNTIME`: this build cannot open a replicated database;
     - `UNINSTALL_DATABASE_NOT_READ`: any other failure to read, with the reason in `details`.

7. **Refusals of maintenance commands add no product code; the three checklist reason codes are declared in `messages` under ADR 0067, with en/zh text.** Refusals of maintenance commands only reach command-line output and logs, and the command line has no locale (as in ADR 0093 decision 7), so the core gives only typed errors: `NoDatabaseError`, `DatabaseOwnerError`, `DatabaseInUseError`, `ClusterMemberDatabaseError`, `ReplicatedDatabaseError`, plus the existing `SQLiteConversionRequiredError`; callers tell them apart with `errors.As`, and an extra command that needs codes maps them to its own (ADR 0067). Decision 6's checklist codes differ: `uninstall --json` is a check result that scripts read, and these codes are declared in `messages`, carry en/zh text, and are written into the command reference.

8. **`plugin compat` no longer takes "could not read" as a pass.** It reads the version markers with the serving backend; a community build that meets a replicated database directory refuses with `ReplicatedDatabaseError`. Older binaries without this ADR still report "compatible", so before downgrading on a replicated database, `compat` has to be run with a release that has this ADR (the command reference says so).

9. **An installation is matched by its data directory.** A maintenance command is recognised as belonging to an installation, and takes its permission policy, by the data directory of `--db`, whether or not the file `gpuworks.db` exists.

## Amendment (2026-12-12): the SQLite checklist is retried within its limit, and an unreadable database carries a code too

Decision 6's "SQLite: unchanged" kept the implementation of the time: the checklist reads a private copy, reads the source again after copying to compare, and gives up when they differ; every failure became one `unknown` with no `code`. While a single server is still running, one write (a heartbeat, a checkpoint) landing between the copy and the comparison had `uninstall --purge` refused, and a rerun passed (GWKS-1056); neither a user nor a script could tell a changing database from a rollback journal, an exceeded limit or an unreadable file, which goes against decision 6's own "a `--json` script should not tell them apart by parsing text" and ADR 0067 decision 1.

1. **A copy that differs is taken again.** Up to 5 times, waiting 0.2 seconds before the second and doubling each time (3 seconds in all), all within the checklist's existing 10-second limit; at the limit it stops without waiting on. Only a difference every time is `unknown`. Other failures (a rollback journal, the size limit, a file that cannot be read) are not retried: waiting changes nothing. The replicated database is read as before.
2. **Every `unknown` of `server.database` carries a code**, with the reason in `details` and the values its text needs (a count, a limit) in the item's new `params` rather than written into the en/zh text; the text output writes the code after the item's id:
   - `UNINSTALL_DATABASE_CHANGING`: every copy met a write (`attempts`);
   - `UNINSTALL_DATABASE_ROLLBACK_JOURNAL`: a rollback journal lies beside the database;
   - `UNINSTALL_DATABASE_TOO_LARGE`: the database file itself is over the snapshot's size limit (`size_mib`, `limit_mib`); stopping the server does not shrink it, so the advice is to list the resources another way and pass `--keep-resources`;
   - `UNINSTALL_DATABASE_WAL_TOO_LARGE`: the WAL is over the limit (the same params); the advice is to stop the server first;
   - `UNINSTALL_DATABASE_SNAPSHOT_TIMEOUT`: it was not finished in the time allowed (`seconds`: the checklist's own limit, or the caller's shorter deadline);
   - `UNINSTALL_DATABASE_NOT_READ`: it cannot be read for another reason. This code used to be for the replicated database only; both backends now share it, and its text no longer says "replicated";
   - `UNINSTALL_DATABASE_NOT_INSPECTED`, `UNINSTALL_DATABASE_NO_OBSERVATIONS`: the uninstall had no way to read the database, or read it and got no checklist item back (these two carried no code before either).
   The three codes decision 6 lists, and "the three checklist reason codes" of decision 7, are these ten; `messages.UninstallDatabaseCodes` lists the params of each code, and the coverage test checks that the text interpolates those and only those.
3. A database that is changing is still never taken for the checklist: what is read after a retry is the last copy, which compared equal. `uninstall` still does not stop the server to read the checklist.

## Extension level

No new extension point. `Env.OpenMaintenanceStore` is an existing L1 interface (ADR 0084 decision 1); its signature is unchanged, it only opens on the backend served and gains the typed refusals of decision 2. The exported names a build matches with `errors.As` (`app.ServingBackend`, `store.OpenMaintenance` and the error types of decision 7) are pinned by a surface test.

## Trade-offs

- **Refuse while the service runs vs have the service do it.** Having the service do it needs a local privileged channel, and `reset-password` is used exactly when there are no credentials. The cost: changing a password, migrating, installing a plugin or looking at plugin state on a replicated database all need a brief stop (seconds). The user chose to refuse on 2026-12-02.
- **Drop only the database process vs re-run the whole command as the owner.** On 2026-12-02 the user required commands such as `sudo gpuworks reset-password` to just work on a single server with a replicated database, leaving the mechanism to the implementation. Re-running the whole command has to handle argument and path resolution, passing the password and passing the exit status through, loses `SUDO_USER`, and the commands that need root themselves would need a separate read subcommand that crosses a privilege boundary. The drop only needs confirming that the `gpuworks` process writes no file in the replicated directory and that the database process still ends when its parent exits after the drop; this was verified with the real database process.
- **`migrate` creating a replicated database in an empty directory vs refusing.** Creating it would do the first `serve`'s work; `migrate` exists to upgrade a database that exists. On SQLite, creating an empty database stays.
- **The backend from `store` vs from `app`.** See decision 1.
- **A code for the checklist reason vs text only.** `--json` is read by scripts, and telling reasons apart by text alone forces scripts to parse it.

## Consequences

- On a single server with a replicated database, `reset-password`, `migrate`, every `plugin` subcommand and extra commands require the server to be stopped, and run as root (`sudo`) or the replicated database's owner; `uninstall` either stops the server first or takes `--keep-resources`.
- Running these commands on a replicated database with a binary outside the installation directory finds no database process beside it and fails; the installed binary has to be used.
- When root runs plugin commands, the owner of new files under `<data>/plugins/` does not depend on the backend; this ADR does not change it.
- `store.OpenWith` refuses, for every caller, to create a SQLite file beside a replicated database, and a community build refuses a replicated database directory the same way.
- `support-bundle` is not in this ADR (handled by GWKS-653, see the status line). In a build with the cluster runtime, the experience environment first creates a SQLite database and is then refused by `serve`; this ADR does not change that (a separate ticket).
- This ADR closes the gap in item 1 of the Consequences of ADR 0093 (the maintenance commands opening the database as SQLite only); items 2 and 3 (the two upgrade snapshots) are handled by [ADR 0108](0108-upgrade-snapshots-hold-the-replica.md).

<!-- translation-source-sha256: 47094fcafbbcb212d72a537717e9f07abbaffb97fd6f757532066d0df261169d # ADR 0107: Commands That Open the Main Database Outside Serve Open It With the Backend the Build Serves; a Replicated Database Belongs to One Process at a Time, and Its Database Process Runs Only as Its Owner -->

<!-- translation-source-sha256: a2fda4ef7f7007c865fed5679f096ea80045a9ab0c46e7aba2fdb4d53668c30f ## Background -->

<!-- translation-source-sha256: 957ec3bb5762c1112b558f8923a46f99f9d9ed357035055dc36ab4cfb8f28808 ## Decision -->

<!-- translation-source-sha256: c520b575b218b7bfc6cd47d05b9352d519c71f7bd5f8b984891273d713a3c362 ## Amendment (2026-12-12): the SQLite checklist is retried within its limit, and an unreadable database carries a code too -->

<!-- translation-source-sha256: dc6e43c068387cde2fecc95aaff0a62f8b7293d59b6f8aab0cfe186aae87df69 ## Extension level -->

<!-- translation-source-sha256: 898985b0c97cd3dd3dee22fa3903d9b68bcfd4a389f88c723e7ece610395d839 ## Trade-offs -->

<!-- translation-source-sha256: c09536da9cde0c84e98757d4b2c516ff8293b3021935dab118a11600ff53bc4b ## Consequences -->
