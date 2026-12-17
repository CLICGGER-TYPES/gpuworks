# ADR 0113: Uninstall Recognizes the Product's Own Drop-ins: It Removes Them by Declared Name, and Every Other `.conf` Still Refuses

Date: 2026-12-03 · Status: Accepted, implemented. Supplements the install hooks of [ADR 0070](0070-extension-tiers-and-edition-boundary.md) decision 2 and the rule for drop-ins written by hooks in [ADR 0092](0092-host-identity-root-steps-run-system-tools.md) decision 7; takes effect together with the `kill-mode.conf` of [ADR 0112](0112-server-unit-kill-mode-mixed.md). Fixes GWKS-610.

- On 2026-12-03 the product owner decided four points: an edited product drop-in is removed on uninstall and listed in the plan (decision 5); open-source v26.12.0 is affected too, and the fix is backported to 26.12.1 (Consequences); `uninstall` refuses cluster members, and a host left with a failed join's `.join` marker gets manual steps only (decision 8); operator overrides that do not touch identity keep blocking uninstall (first item of What This ADR Does Not Do).
- 2026-12-10: `serve` no longer reads the three old environment variables; the list in decision 2 stays.
- 2026-12-12: decision 2 amended (GWKS-455), accepted by the product owner on 2026-12-17: the allowlist gains `TimeoutStopSec=`, for the enterprise `stop-timeout.conf` beside member units ([ADR 0112](0112-server-unit-kill-mode-mixed.md) decision 10, enterprise ADR 0055 decision 10).

## Background

Before `gpuworks uninstall` deletes `gpuworks.service`, it has to establish that the unit belongs to this installation; a drop-in can change the unit's `ExecStart=` and `User=`, so uninstall refuses whenever it sees any `.conf` in systemd's search paths. Yet the product itself writes drop-ins beside the server's unit: the core `host-identity.conf` (since v26.12.0), the enterprise `license-host-identity.conf` (single servers and members), and the `kill-mode.conf` the enterprise `cluster upgrade` writes (members only, ADR 0112 decision 6). So no server installed with systemd could be uninstalled, open source included; the existing cases' fixtures never put a drop-in on disk, so nobody noticed.

Cluster members had a further gap: `uninstall` did not refuse a member, a member's unit is not named `gpuworks.service`, and uninstall went on treating the member directory as a detached installation.

The root cause is architectural: the core did not know which drop-ins the product wrote.

## Decision

1. **The product's drop-in names are declared in code, with no separate record; single servers and members each have a set.**
   - Whoever writes drop-ins implements `selfinstall.DropInOwner` and lists every name it has ever written for the server's unit. Once a name has been written it stays declared, including a name no longer written, so later releases recognize the files earlier releases left behind.
   - **The single-server set**, for `gpuworks.service.d/`: the core's `host-identity`, plus the names this build's install hooks declare.
   - **The member set**, for `gpuworks-cluster-<hash>.service.d/`: `kill-mode`, plus the names the enterprise cluster commands declare; only the enterprise cluster commands write beside a member's unit, so they define the set, and the core provides only the constants and the check functions. `kill-mode` is not in the single-server set.
   - **Names are checked at write time**: a name the writer has not declared is an error, and no command runs. A hook that forgot to declare fails at `install`.
   - Not an install record: an installation is read from the machine and recorded nowhere else.

2. **A product drop-in's content may use only a closed allowlist.** Parsing follows systemd's syntax (comments and blank lines dropped, whitespace around `=`, continuation lines, key names compared whole), and only these are allowed:
   - the section header `[Service]`;
   - `ExecStartPre=`;
   - `KillMode=`;
   - `TimeoutStopSec=`: the value is only a positive decimal integer of one to four digits with no leading zero, followed by `s` (such as `105s`); `0s` (which systemd reads as no limit), other units, fractions, `infinity` and specifiers are refused. A stop bound cannot change what the unit runs, as whom, or which data it reads. The only writer of this form is `selfinstall.StopTimeoutDropIn`, and the enterprise side renders `stop-timeout.conf` only through it;
   - `Environment=`: every word is `name=value`, and the name may not be `GPUWORKS_DATA_DIR`, `GPUWORKS_ADDR` or `GPUWORKS_TRUSTED_PROXIES` (units from before v26.11.0 named the data directory with them; should `serve` ever read another setting from the environment, it joins the list); the only specifier a value may carry is `%n`, and any other `%` or backslash is refused.

   Everything else is refused (`User=`, `Group=`, `EnvironmentFile=`, `BindPaths=` and the like, and lines that cannot be parsed or that systemd would read differently): anything off the list is taken as possibly changing what the unit runs, as whom, or which data it reads. Every content the product has written is on the list. A product drop-in passes the same list before it is written; this is the second rule for drop-ins written by hooks, after ADR 0092 decision 7.

3. **How uninstall classifies a `.conf`.**
   - Only in the unit's own drop-in directory (`<unit name>.d` in the directory of the unit file, identified by its cleaned path and deduplicated) is a file whose name is in the single-server set and whose content passes the allowlist a product drop-in, not an override.
   - A name in the set whose content is not on the allowlist: refused, and the error names the file and its first disallowed line.
   - Every other `.conf` still refuses, including files of the same name in the other search paths and prefix directories: the product writes only to the directory beside the unit.
   - The error lists each refused file. The public entry point's unit passes an empty set, and its behaviour does not change.

4. **When and in which order things are removed.** Product drop-ins are deleted only **after** the unit's removal (`disable` → delete the unit file → `daemon-reload`) **has succeeded**; when the removal fails, the unit file is written back and no drop-in has been touched. Then the hooks' uninstall steps run, and last the directory is removed if it is empty (otherwise it stays and is listed in the report's `kept`). `--dry-run` and the plan before confirmation list each of these drop-ins.

5. **An edited product drop-in is removed too, with no comparison against expected content.** Content changes between releases and with host facts, and a console upgrade does not run hooks, so comparing would block exactly the existing installations; command-line `install` and `upgrade` overwrite it in full every time, so keeping on uninstall an edit no upgrade keeps would serve no purpose. Edits that matter for ownership are stopped by decision 2's allowlist.

6. **Existing installations need no migration.** The two sets cover every drop-in the product has written, and all of their contents are on the allowlist; running `uninstall` with a binary containing this ADR is enough.

7. **Downgrades.** A binary from before this ADR still refuses under the old rule; a binary that contains this ADR but does not know a name a later release added refuses only that file and gives its path. Refusing is always the safe direction: an unknown name is treated as an override.

8. **`uninstall` refuses a cluster member, and the error gives the manual steps.**
   - Like `upgrade` and `restart`, it refuses after reading the installation's layout (the data directory may lie outside the install directory) and before computing the uninstall paths. An unfinished join (`gpuworks.db.join`) and a join configuration count as a member too.
   - Removing a member changes the cluster's membership, which a single-server uninstall cannot do; this ADR does not provide it (that belongs to GWKS-453).
   - The refusal message and the [CLI reference](../reference/cli.md#gpuworks-uninstall) give the manual steps:
     1. Stop and disable the unit that runs this install directory: for a member it is `gpuworks-cluster-<first 16 hex characters of the SHA-256 of the install directory's absolute path>.service`; a single server whose join failed may still have `gpuworks.service`.
     2. Delete the unit file and its `.d` directory, then run `systemctl daemon-reload`.
     3. Delete the install directory by hand, plus any data and log directories `server.yaml` points to outside it.
     - If the host is still a voting member, a three-member cluster keeps its majority once it is gone, but until the membership is changed one more failure loses the majority.
   - A later member-removal command uses the same check function and the member set on a member's drop-in directory.

9. **Retrying after an interruption: clean up only when the unit file is absent.** When an earlier uninstall deleted the unit but not all of the drop-ins, product drop-ins in the single-server set whose content is on the allowlist are deleted only when the unit file does not exist **and** systemd answers that the unit is `not-found` (a `.conf` that is not the product's stays and is listed in `kept`). When systemd cannot answer, answers any other state, or the host has no systemd, nothing is touched. "The installation is treated as detached" is not the test: that also holds when the unit runs the binary of another install directory, and cleaning up then would delete another installation's drop-ins.

10. **Enterprise changes** (implementation details and verification records are not in this record): the enterprise hooks and cluster commands declare their names, check names and content at write time by decisions 1 and 2, and the real-systemd case loses its fallback of deleting drop-ins by hand.

## What This ADR Does Not Do

- It does not change the protection of operator overrides: any `.conf` the product did not write still refuses uninstall, even one that only sets something unrelated to ownership such as `LimitNOFILE=`. The product owner decided on 2026-12-03 not to relax this.
- It adds no signature or hash marker to drop-ins and writes no install record (see Trade-offs).
- It provides no command that removes a cluster member (decision 8).
- It does not change the same kind of check agent uninstall makes on `gpuworks-agent.service.d/`: the agent writes no drop-in beside its own unit.
- It does not delete the host-identity copies under `/run`; they stay until reboot as before (ADR 0092).
- It does not change launchd or the detached mode: neither has a unit directory, and hooks write no drop-in there.

## Trade-offs

- **Declared in code vs an install record.** A record is one more piece of data plus handling record and disk disagreeing, it would have to be written on every member, and existing installations would still need a by-name migration rule; declaring in code needs no migration. The cost is that a downgrade may refuse more, which is the safe direction.
- **A self-describing marker vs recognition by name.** Existing unmarked files would remain for a long time and still need recognition by name; detecting edits buys nothing either, since upgrades overwrite them anyway.
- **Verbatim comparison vs an allowlist.** Comparison blocks exactly the existing installations that went through a console upgrade; the allowlist looks only at what the content can do.
- **Allowlist vs denylist.** Each setting a denylist misses gets through; an allowlist that misses something only refuses once too often.
- **An edited product drop-in: remove vs refuse.** Refusing leaves the operator facing a file the product wrote with no clear course of action, and the next upgrade overwrites it anyway; before removal the plan lists each file, and an interactive uninstall asks for confirmation.
- **Only the directory beside the unit vs every search path.** A file of the same name elsewhere was not written by the product and is treated as an override.
- **Checking names at write time vs only at uninstall.** Checked only at uninstall, a mistake surfaces only after it has shipped and someone uninstalls.

## Consequences

- Open-source and enterprise single servers installed with systemd can be uninstalled, existing installations included, with no manual step.
- Install hooks get two more contracts: whoever writes a drop-in for the server's unit declares its name, or the write fails; and the content may use only decision 2's allowlist. [Extension points](../dev/extensions.md#组合方式) states both.
- An operator's own overrides still block uninstall, and the error lists each file.
- Manual edits to a product drop-in are removed on uninstall, as they are overwritten on upgrade.
- `uninstall` no longer goes on for cluster members and for hosts a failed join left marked; they are cleaned up by the manual steps until a member-removal command exists.

<!-- translation-source-sha256: f4377dbb7f4083dbfbf98f53725a8adfb8c8c09442505df491cff54966ccd127 # ADR 0113: Uninstall Recognizes the Product's Own Drop-ins: It Removes Them by Declared Name, and Every Other `.conf` Still Refuses -->

<!-- translation-source-sha256: eda43e5a51a12ee0d7b7941b3e95a86ee4bff07afb4d0c1d8d06114f95101930 ## Background -->

<!-- translation-source-sha256: 87ec8958912c6c055a509754f7ee0cc641e7d27dfa767da2cb57836e7cfa7ded ## Decision -->

<!-- translation-source-sha256: 32bf91aaecd46ac3869c9d02010dc34608568db445553edfa2abb933e9f5ff3d ## What This ADR Does Not Do -->

<!-- translation-source-sha256: 4fb2a240997eaf3e36a28fc7b41f02ea2db5cf266b70b2482d48edfdce144f5d ## Trade-offs -->

<!-- translation-source-sha256: e0f35d8f53a4cde740a630b8b577587d11b1aeeed1ebe3941502764e324a0425 ## Consequences -->
