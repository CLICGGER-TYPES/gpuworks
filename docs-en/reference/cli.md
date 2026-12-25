# CLI Reference

GPUWorks provides two command-line programs: `gpuworks` installs, runs, upgrades, and maintains the control plane; `gpuworks-agent`
connects GPU nodes, checks node environments, troubleshoots containers, and runs benchmarks.

This page lists flags, defaults, and key behavior by subcommand. Each command's `--help` (`-h`) output is authoritative. Flag definitions are in
`internal/server/cli` (which `cmd/gpuworks` only calls) and `cmd/gpuworks-agent`, respectively. For environment variables, see the [Configuration Reference](configuration.md).

## Example: Restart the Control Plane

After modifying `server.yaml`, run the following command on **the machine where the control plane is installed** to apply the configuration. You need administrative privileges for that installation.
The command briefly stops the control plane service, starts it using the existing service mode, and checks that it recovers.
The `gpuworks` command must be available in the current `PATH`; otherwise, use its full path in the installation directory, such as `/opt/gpuworks/server/gpuworks restart`.

```bash
gpuworks restart
```

On success, the output looks like this, with the installation's current service mode in parentheses:

```text
gpuworks restarted (systemd)
```

To specify another installation directory, append `--dir /path/to/installation` to the command. For all options and restrictions, see
[`gpuworks restart`](#gpuworks-restart) below. Run `gpuworks restart --help` to view command help.

## Command Overview

| Binary | Subcommand | Purpose | Who Uses It and When |
|---|---|---|---|
| `gpuworks` | [`serve`](#gpuworks-serve) | Run the control plane (Web UI, management API, and OpenAI-compatible gateway) | Started by a systemd unit or nohup; run manually during development |
| | [`install`](#gpuworks-install) | Install itself as a service, write `server.yaml`, start the service, and check health | Operators, for initial deployment or installation repair |
| | [`upgrade`](#gpuworks-upgrade) | Upgrade the installed control plane from a release channel, internal release site, or local release archive, with automatic rollback on failure | Operators, when upgrading the control plane |
| | [`restart`](#gpuworks-restart) | Restart the installed control plane using its current service mode | Operators, after modifying `server.yaml` |
| | [`stop`](#gpuworks-stop) | Stop the installed control plane using its current service mode | Operators, before maintenance or shutdown |
| | [`uninstall`](#gpuworks-uninstall) | Uninstall the control plane, optionally removing configuration and data | Operators, during migration or decommissioning |
| | [`expose`](#gpuworks-expose) | Publish a public endpoint for the console | Operators, when the control plane is behind NAT |
| | [`migrate`](#gpuworks-migrate) | Run migrations and seed the built-in catalog in the specified SQLite database, then exit | Operators/developers, for offline checks or database premigration |
| | [`reset-password`](#gpuworks-reset-password) | Reset the administrator account password | Operators, when the password is forgotten |
| | [`plugin`](#gpuworks-plugin) | Verify, install, list, enable, disable and uninstall plugin packages, show pushed state, import trust and package indexes, check compatibility before a downgrade, correct the plugin clock and release restriction tables offline | Operators; works with the server stopped; enable, disable, uninstall, clock reset and pstate clear require it |
| | `version` | Print the version | Anyone |
| | `edition` | Print the build edition (`community` for the community build); the `version` output does not include it | Anyone; to confirm which build is installed when troubleshooting |
| | `console-upgrade-protocol` | Print the console upgrade protocol number supported by this version (currently `3`: 2 means the first start completes the snapshot of a single-member replicated database, 3 that the version supports the start preflight before an upgrade); versions predating console upgrades do not have this subcommand | Before a console upgrade, the server invokes it on the new binary to be installed |
| | `database-migration` | Print the highest core migration version of this build | The publish script writes it into the channel index; cluster upgrade commands that predate `database-migrations` read it |
| | `database-migrations` | Print every migration of this build as one line of JSON: the version lists of the core and of each extension module, with the digest of their markers (version and name). Migrations reach a build in the order they are merged, not in numbering order, so two builds with the same highest version can differ by a lower-numbered migration; only this list shows it. Earlier versions do not have this subcommand | A cluster upgrade compares the schema of the installed and the new server; the publish script writes it into the channel index |
| `gpuworks-agent` | [`configure`](#gpuworks-agent-configure) | Write startup configuration to `<state>/gpuworks-agent.conf` | Called by the installation script; used for manually connected nodes |
| | [`run`](#gpuworks-agent-run) | Connect to the server and provide node capabilities | Started by the installation script/unit; usually not run manually |
| | [`smoke`](#gpuworks-agent-smoke) | Validate a single connection handshake, then exit | Validation before agent self-upgrade; connectivity troubleshooting |
| | [`upgrade`](#gpuworks-agent-upgrade) | Download a new agent from the server, validate it, and replace the existing agent in place | Node administrators, for manual agent upgrades |
| | [`doctor`](#gpuworks-agent-doctor) | Print node environment self-check results | Troubleshooting node connection, GPU, or runtime issues |
| | [`grant-device-access`](#gpuworks-agent-grant-device-access) | Give a non-root runtime user access to accelerator device nodes | Called automatically by the installation script; used to manually grant missing permissions on rootless runveil nodes |
| | [`bench`](#gpuworks-agent-bench) | Load-test an OpenAI-compatible endpoint | Performance evaluation; the command-line equivalent of the Benchmarks page |
| | [`runveil`](#gpuworks-agent-runveil) | Inspect or enter runveil containers, import image archives | Troubleshooting on runveil nodes; importing an image archive copied onto the node |
| | [`install-service`](#gpuworks-agent-install-service) | Register this binary as a macOS launchd job | Called by the installation script on Mac |
| | [`uninstall`](#gpuworks-agent-uninstall) | Stop and remove the agent service | Decommissioning a node |
| | `version` | Print the version | Anyone |
| Node installation script | [`/install.sh`](#节点安装脚本-installsh) | The `curl \| sh` bootstrap script served by the server | Copy the installation command when adding a node |
| Other | [`gpuworks-image-manifest`](#gpuworks-image-manifest), [`gpuworks-dist`](#gpuworks-dist), [`template-probe`](#template-probe), [`gpuworks-catalog-model-config`](#gpuworks-catalog-model-config) | Catalog, image, and release channel maintenance tools | Catalog maintainers and CI, run from source |

Both `gpuworks` and `gpuworks-agent` print usage and exit with code 2 when no subcommand or an unknown subcommand is supplied. To start the agent, explicitly use `gpuworks-agent run`, even if the server and token are already set through environment variables or a configuration file. Subcommand flags must follow the subcommand. `--help` (`-h`) prints help and exits with code 0.

## gpuworks serve

Run the control plane. Without `--config`, all functionality is served on `--addr`. With `--config`, the specified `server.yaml` is read
(for keys, see the [Configuration Reference](configuration.md#server-配置文件-serveryaml)), and command-line options override the corresponding values in the file.

| Flag | Default | Description |
|---|---|---|
| `--config PATH` | Empty | Path to `server.yaml` |
| `--addr ADDR` | `:8800` | Serve all functionality on this address, replacing the entire `listen` section in the file |
| `--data DIR` | `./data` | Data directory |
| `--db PATH` | `<data>/gpuworks.db` | SQLite path |
| `--trusted-proxies CIDRS` | Empty | Comma-separated proxy IPs/CIDRs allowed to supply `X-Forwarded-For` |
| `--proxy-protocol-from CIDRS` | Empty | Comma-separated source IPs/CIDRs of layer-4 entries; a connection from these addresses must begin with a PROXY protocol header ([Configuration Reference](configuration.md#server-配置文件-serveryaml)) |
| `--metrics-retention DURATION` | `72h` | Retention window for raw metrics and log lines |
| `--log-file PATH` | `<data>/logs/gpuworks-server.log` | Log file; an empty string is treated as unspecified and still writes to the default path |
| `--log-max-size SIZE` | `10MB` | Log rotation threshold (KB/MB/GB, base 1024) |
| `--log-keep N` | `20` | Number of rotated log files to retain |
| `--log-level LEVEL` | `info` | `debug` / `info` / `warn` / `error`; other values are treated as `info` |
| `--stall-report-after DURATION` | `3s` | Record a stall report when a log write or a store operation waits longer than this; `0` turns the reports off |
| `--proxy-max-body-bytes BYTES` | `268435456` (256 MiB) | `/v1` request body limit; exceeding it returns 413 |
| `--recovery-enabled BOOL` | `true` | Enable out-of-band SSH recovery for offline agents |
| `--recovery-grace-period DURATION` | `2m` | Wait time after disconnection before starting SSH recovery |
| `--recovery-initial-interval DURATION` | `30s` | Initial recovery retry interval |
| `--recovery-backoff-multiplier FLOAT` | `2` | Multiplier for the recovery retry interval |
| `--recovery-max-interval DURATION` | `10m` | Maximum recovery retry interval |
| `--recovery-restart-wait DURATION` | `1m` | Wait time for the agent to reconnect after restart or reinstallation |
| `--stale-check-interval DURATION` | `30s` | Interval for checking whether online nodes have become stale |
| `--stale-after DURATION` | `90s` | Mark a node offline when no heartbeat arrives within this duration |
| `--server-dial-reconnect-interval DURATION` | `10s` | Reconnection scan interval for server_dial nodes |
| `--supervise` | `false` | Run as a supervisor instead of running the server directly: start the server using the same binary path and arguments with this flag removed, and restart it 3 seconds after it exits |

Key behavior:

- For the mapping between file keys and flags and for listening rules, see the [Configuration Reference](configuration.md). `--recovery-*`, `--stale-*`, `--proxy-max-body-bytes`, and `--server-dial-reconnect-interval` have no file keys; their defaults are the production values.
- Logs are written to both stderr and a file, with size-based rotation. Logging is configured only through flags and `server.yaml`, with no environment variables.
- The server reads the operator-facing `GPUWORKS_ADMIN_PASSWORD` variable (the initial password when admin is first created) and the `GPUWORKS_USAGE_REPORT=off` override (which disables usage reporting). There is also an internal marker, `GPUWORKS_SUPERVISED=1`, set by the supervisor for its child process (the server removes it from its own environment after reading it and does not pass it to processes it starts). `GPUWORKS_ADDR`, `GPUWORKS_DATA_DIR`, and `GPUWORKS_TRUSTED_PROXIES` are no longer read; `serve` without `--config` refuses to start when one is set; see the Configuration Reference for details.
- On `SIGUSR1`, a loopback-only pprof listener is temporarily opened (first trying `127.0.0.1:6060`, then a random port if it is occupied) and automatically closed after 10 minutes. The actual address is recorded in the log.
- When a log write, a database statement or the begin or commit of a transaction, or a write to the metrics, log or request record store waits longer than `--stall-report-after`, the server takes every goroutine's stack in memory and, once the disk can be written, stores it as `<data>/diagnostics/stalls/stall-<UTC time>.txt` (the newest 20 are kept, at least 1 minute apart), then writes one `process stall recorded` line with the duration and the report path when the stall ends. A process that was not scheduled at all for that long is recorded as `process pause recorded`. See [Troubleshooting](../how-to/troubleshooting.md#server-卡住或偶发变慢时卡顿报告与现场堆栈).
- `SIGINT`/`SIGTERM` trigger graceful shutdown. When the process runs under systemd (`INVOCATION_ID` is present) or is started with `--supervise`, the console's "Restart now" action and console upgrades can make it exit and be restarted by `Restart=always` or the supervisor.

### Process Behavior of `--supervise`

With `--supervise`, the parent process supervises the server child process without reading configuration or opening the database:

- It normally loops through starting the server, waiting for it to exit, and starting it again after 3 seconds. Each start uses the installation path. After a console upgrade renames the new binary to this path, the next start runs the new version, while the parent process continues running the version it originally started with.
- On SIGINT/SIGTERM, it forwards the signal to the server, waits for the server to exit, and then exits with code 0.
- On Linux, the server has a parent-death signal: when the parent is killed by SIGKILL, the server is killed as well. When the parent runs as PID 1, it reaps all orphan processes.
- When the directory referenced by `--config` is the installation directory containing this binary, the parent writes its PID to `<dir>/gpuworks.pid` and removes it on clean exit.

## gpuworks install

Install the current binary as a service: copy it to `--dir`, write `server.yaml` and the service definition, start the service, and check health. For instructions, see [Install and Upgrade the Control Plane](../how-to/install-server.md). For the directory layout, permissions, and credential file, see [Control Plane Installation Layout](install-layout.md).

| Flag | Default | Description |
|---|---|---|
| `--dir DIR` | `/opt/gpuworks/server`; `~/gpuworks/server` on macOS | Installation directory; a leading `~` in `--dir`, `--data`, and `--logs` expands to the home directory |
| `--data DIR` | `<dir>/data` | Data directory; an existing installation retains the value in its `server.yaml` |
| `--logs DIR` | `<dir>/logs` | Log directory; an existing installation retains its current value |
| `--addr IP:PORT` | Default route's outbound IP, port 8800 | Listen address (serving all functionality); specifying only `:port` means `0.0.0.0` |
| `--trusted-proxies CIDRS` | `127.0.0.1/32,::1/128` | Proxies allowed to supply `X-Forwarded-For` |
| `--password PW` | None | Administrator password; see the precedence below when omitted |
| `--service-user USER` | `gpuworks` | systemd service account; `root` means no dedicated account is created. Ignored on macOS: the launch daemon runs as the user performing the installation |
| `--log-max-size SIZE` | `10MB` | Log rotation threshold |
| `--log-keep N` | `20` | Number of rotated log files to retain |
| `--quiet` | `false` | Do not print a banner or prompt; generate a random password if none is supplied (the final summary is still printed) |
| `--autostart` | `true` on Linux, `false` on macOS | Install a systemd unit (a launch daemon on macOS) that starts at boot; an error if given together with `--no-systemd` |
| `--no-systemd` | `false` | Do not use a service manager (systemd, or launchd on macOS); start in the background with nohup instead |
| `--skip-check` | `false` | Downgrade the preflight checks that predict whether the server can run (port in use, disk space, whether the service account can enter the installation directory) to warnings and continue; checks that protect the host are unaffected |

Key behavior:

- Preflight checks: root or usable `sudo` is required (otherwise, fall back to nohup with a warning). Fail if another process occupies the target port, except when it is the current installation. The filesystem containing the installation directory must have at least 2 GiB free. In systemd mode, every existing directory above the installation, data and log directories must let `--service-user` enter it (the `x` bit, judged by owner/group/other; directories with an ACL are not refused), otherwise the install fails, for example under `/root` (`0700`). `--skip-check` downgrades these three checks to warnings; the checks that refuse recursive permission changes on broad directories such as `/`, `/var` or a home directory, or that would widen a sensitive file's ACL, cannot be skipped.
- Privilege escalation: install/upgrade, and reset-password on a SQLite main database, run as the operator, with each privileged step (creating directories and accounts, writing units, and `systemctl`) executed through a separate `sudo` command. `sudo` prompts for a password once and caches it; without a terminal or cached credentials, `sudo` fails immediately instead of hanging. On a replicated main database, run reset-password with `sudo` or as the service account; see [Maintenance commands on a replicated database](#副本库上的维护命令).
- systemd mode: create the `--service-user` system account (or reuse it if it exists) and add the operator to its group (the current terminal requires `newgrp` or a new login). Subsequent upgrade backups and binary replacement no longer require `sudo`, but `systemctl` and the final `chown`/`chmod` still do. reset-password needs no `sudo` on a SQLite main database; when the main database is replicated (a build with the cluster runtime), it needs `sudo` or the service account, see [Maintenance commands on a replicated database](#副本库上的维护命令).
- nohup mode (`--no-systemd`, no running systemd, no root/`sudo`, or no `--autostart` on macOS): ignore `--service-user` (with a warning only if it was given explicitly) and run `serve --supervise --config <dir>/server.yaml` in the background as the invoking user. The supervisor restarts the server when it exits, so console upgrades are supported. It does not automatically recover after a machine or container restart. Start it with `<dir>/gpuworks restart` and stop it with `<dir>/gpuworks stop`, or set this command as the container startup command; see [Run in a Container](../how-to/install-server.md#在容器里运行). On macOS, run `<dir>/gpuworks install --autostart` to switch to starting at boot. The installation summary prints these commands.
- macOS: runs in nohup mode by default, and the default installation directory is `~/gpuworks/server` (the home directory of the user performing the installation, or of `SUDO_USER` under `sudo`). launchd mode (with root/`sudo` and `--autostart`; kept without it when reinstalling over an installation that has a launch daemon) writes `/Library/LaunchDaemons/ai.gpuworks.server.plist` and runs `launchctl bootstrap`. The service runs as the user performing the installation, starts at boot, and is restarted by launchd after exit (supporting console upgrades), and the installation tree belongs to that user. For plist contents, see [Control Plane Installation Layout · launchd Plist](install-layout.md#launchd-plistmacos).
- Interaction: without `--quiet`, print a banner first (block characters when output is a terminal and the locale is UTF-8, otherwise plain ASCII). In a terminal, then ask for the installation directory (a leading `~` in the answer is expanded as well), listen address, whether to start automatically (yes/no; default no on macOS), and finally the administrator password. Items already supplied on the command line are not requested again. Press Enter to accept the default in parentheses (the existing installation's current value or the static default).
- Administrator password precedence: `--password` > environment variable `GPUWORKS_ADMIN_PASSWORD` (displayed and confirmed during interaction) > interactive prompt (Enter generates a random password) > random generation. Write it to `<data>/initial-credentials` (`0600` by default; `0660` for the trusted Linux platform group), not the unit file. If `gpuworks.db` already exists in the data directory, password processing is skipped; `--password` is ignored with a message to use `reset-password`.
- Running the command again repairs the installation: retain the existing `server.yaml` (overwrite values only when explicitly supplied on the command line), replace the binary, recreate the service, and restart it, preserving the contents of the database, `master.key`, and admin account while hardening sensitive file permissions.
- The server does not manage its own external address: APIs for adding nodes, cloud provider installation, and similar operations always require the caller to explicitly supply `server_url`.

## gpuworks upgrade

Fetch the current version from a [release channel](../adr/0040-signed-multi-source-distribution.md) (or use `--base-url` for an internal release site or `--archive` for a local release archive) to replace the installed control plane: stop the service, back up, replace atomically, and check health (60 seconds). On failure, automatically roll back and exit with a nonzero code.

| Flag | Default | Description |
|---|---|---|
| `--dir DIR` | The installation containing this binary (its directory contains `server.yaml` or `install.json`), otherwise the default installation directory (`/opt/gpuworks/server`; `~/gpuworks/server` on macOS) | Installation directory |
| `--data DIR` / `--logs DIR` | Directories recorded at installation | Override the data/log directories |
| `--channel NAME` | `update_channel` in `server.yaml`, or the build-time channel if absent (`nightly` for master builds, `release` for `v*` tag builds) | Channel whose release index to read: `release` (stable releases) or `nightly` (rolling previews); applies only to release channels |
| `--source URL` | Three built-in public sources | Source in release channel format (`<URL>/<channel>/index.json`); repeatable, replaces the built-in sources; used for customer-hosted mirrors |
| `--base-url URL` | Empty | Read from a release site instead (`<URL>/data/release.json` and `<URL>/downloads/`), such as one hosted on an internal network |
| `--archive FILE` | Empty | Local release archive `gpuworks-<release_id>-<os>-<arch>.tar.gz`; makes no network requests |
| `--version ID` | Empty | Expected release ID; error if it differs from the current channel/site version or the archive version, rather than silently upgrading to another version |
| `--keep N` | `3` | Number of pre-upgrade backup sets to retain |
| `--force` | `false` | Allow replacement of a local build without a release ID (`dev` / `-dirty`) |
| `--allow-edition-change` | `false` | Allow installing a release of another edition than the installed one |
| `--check` | `false` | Only report whether a newer version is available; make no changes |
| `--quiet` | `false` | Output only warnings and errors; no output on success |

Key behavior:

- If `--dir` has no `server.yaml` but contains an `install.json` left by a release before v26.11.0, exit with `INSTALLATION_PREDATES_SERVER_YAML`, changing and removing no file (`--check` too); first adopt it with `gpuworks install --dir <dir>` run by the `gpuworks` binary of a v26.11 or v26.12 release package, then upgrade to this release. `install`, `restart`, `stop`, and `uninstall` fail the same way on such an installation. If neither file exists, the installation is considered unadopted; an error instructs you to run `install` first. If already up to date, print a message and exit with code 0.
- Without `--dir`, operate on the installation containing the binary being executed: `/opt/gpuworks1/gpuworks upgrade` upgrades `/opt/gpuworks1` without touching another installation in the default directory. A binary downloaded elsewhere still operates on the default installation directory. At startup, print `upgrading the installation at <dir> (<current-version>, <service-mode>)`.
- After stopping the service, first confirm that the listen address in `server.yaml` has been released. If it is still occupied (for example, another installation on the same machine listens on the same port), fail immediately without backing up or replacing anything, and restart the stopped service unchanged. On Linux, report the occupying process's PID and command line; if it is another gpuworks installation, suggest `--dir <its-install-dir>`. If the process cannot be found, report the version returned by `/healthz` at that address.
- Local builds (`dev` or `-dirty`) are rejected unless `--force` is supplied.
- The edition does not change: the distribution channel accepts only signed indexes of this edition (an index that names no edition is community), and before the service is stopped the new binary is asked for its edition with the `edition` subcommand (an older release that does not know it counts as community). If it differs from the installed binary, the upgrade is refused and nothing is changed; with `--allow-edition-change` it is installed, followed by a reminder to run the new binary's `install` once more so its own install steps are applied. Console upgrades have no such switch and always refuse another edition (`SERVER_EDITION_MISMATCH`).
- `--source`, `--base-url`, and `--archive` are mutually exclusive. `--channel` can only be used with release channels (the default or `--source`).
- If the channel version is older than the current build (for example, when switching from nightly to release), do not downgrade; print a message and exit with code 0. Supply `--force` to install it. Migrations only go forward: when the database holds a core version marker the target release does not know (such as `tenancy`, once accounts carry a tenant, or `account_states`, once accounts can be locked: the database may hold locked accounts, which a release that does not know the marker would let sign in; once tenants can be disabled it is at version 2, and a release that knows only version 1 is refused too; or `mfa`, once accounts can enroll a second factor: a release that does not know it would let such accounts sign in with their password alone), the target refuses to start with `PLUGIN_STATE_TOO_NEW` and the upgrade rolls back automatically when its health probe fails; to downgrade, restore the snapshot as in [rollback in upgrade and compatibility](../how-to/upgrade-and-compatibility.md#回滚). Once a second tenant has existed (`tenancy` at version 2 or above), a target older than v26.12.0 (a nightly build by its build time, before 2026-11-26) reads no marker and would start as usual, so it is refused before the service is stopped (`SERVER_RELEASE_TOO_OLD_FOR_DATA`), `--force` and `--check` alike; once the database keeps audit events (the `audit` marker) such a target is refused the same way, however many tenants there are; it is refused too when the database's markers cannot be read (a single-member replicated database cannot be read while the service runs: run `./gpuworks stop` first), and not when there is no database. A build with the cluster runtime serves the replicated database; when it upgrades a single server still on SQLite, the version markers are read, read-only, from that SQLite file, which is the file this upgrade converts; a file SQLite cannot read counts as markers that cannot be read and is refused the same way, not taken as having no markers.
- Release channels: request `<channel>/index.json` from all sources simultaneously and use the first one whose signature passes verification (ed25519, with the public key compiled into the binary; the source itself does not need to be trusted). Download the archive from that source first. On failure or no new data for 30 seconds, switch to the next source and resume using Range. Finally, verify the size and sha256 against the index. The output identifies the source used. Built-in sources are Alibaba Cloud OSS (`https://gpuworks-dl.oss-cn-shanghai.aliyuncs.com`), Huawei Cloud OBS (`https://gpuworks-dl.obs.cn-east-3.myhuaweicloud.com`), and Cloudflare R2 (`https://dl.gpuworks.ai`). An edition other than community that configures no sources of its own has no release channel: an upgrade without `--source` queries no source and fails, pointing to `--archive` or `--source`.
- `--base-url`: the release site's manifest is unsigned; trust comes from the site's TLS. Verify the archive against the sha256 in the manifest. This mode is for internal release sites.
- `--archive`: extract `gpuworks` from the archive to `<dir>/tmp/`, run its `version` once, and use the release ID in the output as the target version. Subsequent steps match the online path. Before stopping the service, reject archives that cannot be extracted, have the wrong architecture (check the ELF header first rather than attempting execution, so hosts with qemu binfmt installed are also protected), cannot run, or do not report a release ID (local builds). Keep the release archive unchanged. Integrity relies on gzip's built-in check; after copying the archive to the host, verify sha256 yourself against the release's `SHA256SUMS`.
- Use `<dir>/.upgrade.lock` for mutual exclusion; concurrent upgrades fail immediately. Backups include the database (the SQLite file set, or the single-member replicated database directory `gpuworks.db.dqlite` as a whole), `master.key`, `server.yaml`, the database helper `gpuworks-dqlite` (when there is one beside the binary), and binary; a rollback puts the helper back with the binary. Before stopping the service, it checks that the snapshot fits (the replica counts as the sum of its files); the replica is copied only once the service and the database helper have stopped and both locks are held. A rollback first stops the new version that did not come up and then restores; if it cannot be stopped, nothing is restored or started.
- If the restore of a replica during an earlier rollback was interrupted, the data directory holds the restore journal `.restore-in-progress`: `upgrade` installs nothing, finishes the restore from the journal, hands the tree back, starts the service, and exits. A start by the service account also finishes the restore; but when the installation directory is the old shared root (`/opt/gpuworks`, whose binary and directory still belong to root) the service account cannot do the last step and the start exits non-zero, so root runs `sudo <install dir>/gpuworks upgrade --dir <install dir>` to finish it. A binary on disk from an older release that does not know restore journals (the command-line `upgrade` does not check the target release) refuses to start but does not finish the restore; run this command with a binary from a release that knows them.
- Rollback restores the pre-upgrade snapshot, losing writes made during the upgrade window. The backup path is still printed after rollback. Each installation/upgrade appends an audit entry to `<data>/install-history.jsonl`; a failure to write it is only a warning and does not change the upgrade's result.
- Only the control plane is upgraded; agents on nodes are not automatically upgraded with it.

## gpuworks restart

| Flag | Default | Description |
|---|---|---|
| `--dir DIR` | The installation containing this binary (its directory contains `server.yaml` or `install.json`), otherwise the default installation directory (`/opt/gpuworks/server`; `~/gpuworks/server` on macOS) | Installation directory |

- systemd installations use `systemctl stop` + `systemctl restart`. nohup installations first terminate the old supervisor (the server exits with it), then run `serve --supervise --config <dir>/server.yaml` in the background. The command is refused when the supervisor is PID 1 (the container startup command), because stopping it stops the container. `upgrade` and repeated `install` are also refused in this case.
- Both modes first stop the service and confirm that the listen address has been released (if still occupied, report the occupant and fail as with `upgrade`, without restarting), then start the service and wait for `/healthz` to report the installed binary's version. A response from another server at that address does not count as recovery. Use this command after editing `server.yaml` to apply the configuration.
- An installation from before v26.11.0 (with only `install.json`) fails with `INSTALLATION_PREDATES_SERVER_YAML`, changing and removing no file; first adopt it with `gpuworks install --dir <dir>` run by the `gpuworks` binary of a v26.11 or v26.12 release package.
- launchd installations (macOS) use `launchctl bootout`, then `bootstrap` the plist again, applying plist changes.

## gpuworks uninstall

```bash
sudo gpuworks uninstall --dir /opt/gpuworks/server                 # Choose whether to remove data interactively, then confirm uninstallation
sudo gpuworks uninstall --dir /opt/gpuworks/server --yes           # Automation: retain data
sudo gpuworks uninstall --dir /opt/gpuworks/server --purge --yes    # Automation: remove data
gpuworks uninstall --dir /opt/gpuworks/server --purge --dry-run --json
```

| Option | Default | Description |
|---|---|---|
| `--dir DIR` | Same as `restart` | Target installation directory; external data and log directories in the configuration are also recognized |
| `--purge` | `false` | Delete this installation's configuration, data (including the database and `master.key`), backups, and logs; this cannot be undone |
| `--keep-resources` | `false` | Explicitly remove only the component while retaining workloads, nodes, and cloud resources; bypasses resource gates only, never path, process, or service ownership checks |
| `--yes` / `-y` | `false` | Skip interactive selection and final confirmation; execute according to explicit options |
| `--dry-run` | `false` | Print only the cleanup list without stopping services or modifying files; no confirmation required |
| `--json` | `false` | Return only a structured report on stdout; except for previews, also requires `--yes` |
| `--quiet` | `false` | Hide ordinary explanatory output; prompts and confirmation still appear, so this does not replace `--yes` |

Before uninstalling, use `--dry-run --json` to inspect the `checklist`. Each item has a stable `id`, a `status`, a summary, evidence details, and a suggested action. Statuses are `pass`, `warn`, `blocked`, or `unknown`. Completing a preview does not mean that every check passed.

When `server.database` is `unknown` it carries a `code`, some with `params` (a limit, a count), and the reason in `details`; scripts tell the reasons apart by the `code` rather than by parsing the summary. The text output writes the `code` in brackets after the item's id:

| `code` | Meaning |
|---|---|
| `UNINSTALL_DATABASE_IN_USE` | The main database is replicated and a running server holds it. Run `gpuworks stop --dir <installation>` and uninstall again, or pass `--keep-resources` explicitly; `uninstall` does not stop the server to read the checklist |
| `UNINSTALL_DATABASE_NEEDS_CLUSTER_RUNTIME` | The main database is replicated and the build being run cannot read it; run the installed `gpuworks`, built with the cluster runtime |
| `UNINSTALL_DATABASE_CHANGING` | The main database is SQLite and every one of the `params.attempts` attempts to copy it met a write: a running server keeps writing to it. Run `gpuworks stop --dir <installation>` and uninstall again, or pass `--keep-resources` explicitly |
| `UNINSTALL_DATABASE_ROLLBACK_JOURNAL` | A rollback journal lies beside the SQLite database (a write did not finish), so a copy of it would not be consistent. Let the write finish, or start and stop the server once, and try again |
| `UNINSTALL_DATABASE_TOO_LARGE` | The SQLite database file itself (`params.size_mib`) is over the limit of the read-only snapshot (`params.limit_mib`). Stopping the server does not make it smaller: list the deployments, nodes and cloud accounts in the console or through the API first, then pass `--keep-resources` explicitly |
| `UNINSTALL_DATABASE_WAL_TOO_LARGE` | The SQLite database's WAL file (`params.size_mib`) is over the limit of the read-only snapshot (`params.limit_mib`). Stop the server (which writes the WAL back into the database) and uninstall again |
| `UNINSTALL_DATABASE_SNAPSHOT_TIMEOUT` | The SQLite database was not copied and read in the time allowed (`params.seconds` seconds). Try again when the host or its disk is less busy, or stop the server first |
| `UNINSTALL_DATABASE_NOT_READ` | The main database could not be read for another reason (no such file, no read permission, a temporary directory that cannot be written, and so on), given in `details` |
| `UNINSTALL_DATABASE_NOT_INSPECTED` | This uninstall had no way to read the main database, so its resources were not checked |
| `UNINSTALL_DATABASE_NO_OBSERVATIONS` | Reading the main database returned no checklist item at all, which is not the same as no resources |

The checklist of a SQLite database is read from a private copy; the database files of the installation are not touched. The snapshot's limits are 256 MiB for the database or the WAL file and 10 seconds in all. While the server is still running, a copy now and then meets one write (a heartbeat, a checkpoint): it is then taken again after a short pause, up to 5 times and all within those 10 seconds; only meeting a write every time is reported as `UNINSTALL_DATABASE_CHANGING`.

The checklist distinguishes local services and autostart, listening ports, installation/data/backup/log paths and retained items, and deployment, instance, node, and cloud records in the database. Persisted records do not prove that remote processes stopped, GPUs were released, or cloud billing ended. By default, active workloads or unavailable critical resource evidence block uninstallation before services stop or files are deleted. `--yes` skips interaction, not resource checks. Resources are checked again after confirmation and before stopping the service.

To retain workloads while removing only the control plane, explicitly add `--keep-resources`. It does not stop inference instances, delete cloud resources, or replace node uninstallation. Combining it with `--purge` also removes management records and credentials, so first preserve the information needed to manage those resources independently. Passing resource checks does not replace the existing directory and service ownership protections.

- Terminal interaction retains data by default. Without explicit `--purge`, first ask whether to clean up completely, then show the list and request confirmation. Pipelines, scripts, and CI must supply `--yes` or `--dry-run`; otherwise, the command fails before making changes.
- Stop the server and confirm it has exited, disable automatic startup, and remove the associated systemd unit / launchd plist / nohup PID and program files. The associated expose public endpoint is also closed and its unit removed. Services for other installations are retained; cleanup is refused when ownership cannot be determined.
- By default, retain configuration, data, backups, logs, and the service account for reinstallation and recovery. `--purge` removes only known installation assets and retains unknown files. Keep `.upgrade.lock` and its installation directory as mutual-exclusion lock anchors to prevent concurrent upgrades/uninstalls from obtaining different lock files.
- Cleanup refuses dangerous root directories, user home directories, symlinks, mount points, and data paths that encompass the installation directory. A nonempty data directory must contain a recognizable GPUWorks database or master key. Service definitions or data whose ownership cannot be determined require separate inspection first; the command returns failure and retains files not yet removed.
- systemd drop-ins: the drop-ins the product writes in `gpuworks.service.d/` (`host-identity.conf`, and `license-host-identity.conf` in the enterprise edition) are removed once the unit is gone, also when edited by hand, each listed in the plan and in `removed`; the directory goes too once it is empty, and is otherwise in `kept`. Any other `.conf` (an override of a setting unrelated to ownership such as `LimitNOFILE=` included), a file with a product name whose content goes beyond what the product writes, and a drop-in in another search path make uninstall refuse before it changes anything, listing each file. When an earlier uninstall stopped after removing the unit, run it again: with the unit file gone and systemd answering `not-found`, it removes the product drop-ins left behind and keeps every other file ([ADR 0113](../adr/0113-uninstall-removes-product-drop-ins.md)).
- Cluster members: `uninstall` removes a single server only. It refuses a cluster member, and a host whose join failed and left `gpuworks.db.join` or `cluster-enrollment/config.json` in its data directory, and changes nothing. There is no command to remove a member yet; clean up by hand:
  1. Stop and disable the unit that runs this installation directory: a member's is `gpuworks-cluster-<first 16 hex characters of the SHA-256 of the installation directory's absolute path>.service`; a host whose join failed may still use `gpuworks.service`.
  2. Delete the unit file and its `.d` directory, then run `systemctl daemon-reload`.
  3. Delete the installation directory, and the data and log directories `server.yaml` names outside it.

  While this host is still a voting member of the cluster, a three-member cluster keeps its majority once it is gone, but loses it at the next failure until the membership is changed.
- The service account, group, and home directory are not automatically deleted: the account may have existed before installation or be reused by an agent on the same machine. The report lists retained items. If the account home is the installation directory itself, known assets within it are still cleaned up according to the rules above.
- Remote agents, model services, cloud rental machines, and Cloudflare tunnels / DNS are not automatically deleted and must be handled separately; cloud resources may continue to incur charges.
- Exit code `0` indicates that the selected uninstall operation is complete; `1` indicates failure. Run the command again to retry. On failure, retain content that has not yet been safely removed and return the cleanup results completed so far. The `--json` report includes `success`, `error` (on failure), `layout`, `mode`, `service_user`, `purge`, `dry_run`, `already_absent`, `removed`, and `kept`; paths reflect the actual installation.

## gpuworks stop

| Flag | Default | Description |
|---|---|---|
| `--dir DIR` | Same as `restart` | Installation directory |

- systemd installations use `systemctl stop`, and launchd installations use `launchctl bootout`. The unit or plist remains in place, so the service starts normally after a machine reboot; `gpuworks restart` starts it immediately. nohup installations terminate the supervisor (the server exits with it), after which only `gpuworks restart` can start it again.
- Return after the server exits. Refuse execution when the supervisor is PID 1 in a container, for the same reason as `restart`.

## gpuworks expose

Publish a public endpoint for the console: one endpoint per data directory, with only the provider to select. See [Give the Console a Public Address](../how-to/expose-public-address.md).

| Subcommand | Specific Flags | Description |
|---|---|---|
| `expose up` | `--provider` (defaults to the saved selection, or `cloudflare-quick` otherwise), `--systemd`, `--origin URL` | Submit configuration, start the connector service (a background process by default; `--systemd` installs `gpuworks-expose.service`), wait for the endpoint to be ready, then print its address |
| `expose status` | `--url-only` | Print the provider, desired state, current state, and address; `--url-only` writes the address to stdout only when ready |
| `expose down` | None | Close the endpoint: stop cloudflared, after which the connector service exits (wait up to 45 seconds); remove the unit when using `--systemd` |
| `expose rm` | None | Close the endpoint, then delete local configuration and observation files |
| `expose logs` | `-f` | Print the last 200 lines of the connector log; `-f` follows the log |

Every subcommand accepts `--data DIR`.

Key behavior:

- cloudflared runs in a separate connector service (`gpuworks expose run`) and is not managed by the server: server restarts and upgrades do not affect it, and the quick address stays the same. By default, `up` starts the service as a background process, which does not automatically recover after a machine reboot. `--systemd` (requires root) installs it as `gpuworks-expose.service` with startup at boot. The service runs as the owner of the data directory and exits automatically after the endpoint is closed.
- The forwarding target is resolved in this order: `--origin` > the listen address recorded when the server starts (`<data>/expose/server-origin`) > the first console address in `server.yaml` in the installation directory.
- The data directory is resolved in this order: `--data` > `server.yaml` next to the binary > `server.yaml` of the default installation (`/opt/gpuworks/server/server.yaml`; `~/gpuworks/server/server.yaml` on macOS) > `./data`. The matching rule is printed.
- `up` waits for at most 3 minutes. A timeout or Ctrl-C only stops waiting and does not cancel the request (`down` stops it). If the configuration is unchanged and the endpoint still exists, the existing endpoint is reused without issuing a new quick address.
- `status --url-only` exits with a nonzero code unless the connector service is running, its revision matches, and the endpoint is ready. The reason is written to stderr.
- Only `cloudflare-quick` is currently available: its address is temporary and does not support SSE. `up`/`status`/`--url-only` display this notice. `--provider cloudflare-named` currently reports that it is not yet available.
- `rm` only deletes local files, retaining the connector binary cache and logs. It does not change anything on Cloudflare.
- `expose run` is the connector service itself, started by `up` or a systemd unit. The internal subcommand `expose connector-host` is the helper through which the service owns cloudflared. Neither command requires manual execution.

## gpuworks migrate

Run migrations and seed the built-in catalogs in the main database (including system image catalog synchronization, as at server startup), then exit. The main database is opened with the backend this build serves: SQLite, or the replicated database of a build with the cluster runtime (see [Maintenance commands on a replicated database](#副本库上的维护命令)).

| Flag | Default | Description |
|---|---|---|
| `--data DIR` | `./data` | Data directory |
| `--db PATH` | `<data>/gpuworks.db` | Main database path; a replicated database is the `<PATH>.dqlite` directory beside it |

- SQLite: a missing database is created. Replicated: a missing database is refused, not created; the server creates it when it first starts.
- After the migrations it makes the same check as the server's start: a core version marker this build does not know (written by a newer build) is refused with `PLUGIN_STATE_TOO_NEW`, and the command exits; a database that keeps audit events is refused with `AUDIT_REQUIRED` when this build records none. `reset-password`, the `plugin` subcommands (except `compat`), `support-bundle` and extension commands make the same check after opening the database (which first applies missing migrations); when they refuse they exit, and the change the command was to make does not happen.

## gpuworks reset-password

Reset a user's password by modifying the database directly, without going through the server.

| Flag | Default | Description |
|---|---|---|
| `--password PASSWORD` | None: prompts twice in the terminal without echo | New password; required when stdin is not a terminal |
| `--user USER` | `admin` | Username |
| `--data DIR` | See below | Data directory |
| `--db PATH` | `<data>/gpuworks.db` | Main database path; a replicated database is the `<PATH>.dqlite` directory beside it |

- Without `--data`, the data directory is, in order: `data_dir` from the `server.yaml` next to the binary, `data_dir` from the default installation (`/opt/gpuworks/server/server.yaml`; `~/gpuworks/server/server.yaml` on macOS), then `./data`. The installation's database is therefore found regardless of the current working directory.
- The database file must already exist: if it does not, the command reports the path it used and where that path came from, then exits without creating an empty database.
- It also removes all of the user's [two-factor](api.md#两步验证) methods (the way back in after losing an authenticator); the user then signs in with the new password alone and enrolls again if needed.
- When the user is an administrator, the command also restores its local administrator floor (`users.local_admin`, see [Installable extensions](../dev/extensions.md#本地管理员兜底)), so it can sign in and manage plugins even with every plugin down; another user's flag is left as it was.
- On success, if the `initial-credentials` beside the database records this user, the command tries to delete it, since its password no longer works; a failure only prints a warning and does not affect the reset.
- On a SQLite main database, run as the operator; `sudo` is not required. If database permissions are insufficient, the operation fails with the database's own permission error. For a replicated database see [Maintenance commands on a replicated database](#副本库上的维护命令): stop the server, and run with `sudo` or as the service account.
- Do not write passwords or keys to shell history or logs.

## gpuworks admin-session

Request a short-lived (15-minute, non-renewable) platform administrator session as root on a control-plane cluster member host from the running local server, so an operator without an existing session can list, remove, or replace members and issue invitations through the enrollment management routes while cluster business is closed ([ADR 0109](../adr/0109-member-serving-state.md) decision 19).

| Flag | Default | Description |
|---|---|---|
| `--user USER` | `admin` | Existing default-tenant platform administrator username |
| `--data DIR` | Same as `reset-password` | Data directory |

- Must be run as root on the member host (the server enforces peer uid 0 via `SO_PEERCRED`); otherwise exits with `ADMIN_SESSION_ROOT_REQUIRED`.
- Applies only to cluster-runtime builds on a cluster member data directory; otherwise exits with `ADMIN_SESSION_NOT_A_MEMBER` (use `reset-password` on a standalone server).
- Connects to the running server over `<data>/admin-session.sock` (addressed through an open directory fd so `--data` paths longer than 108 bytes work); if the server is not running, exits with `ADMIN_SESSION_SERVER_NOT_RUNNING`.
- The account must be an existing, enabled, unlocked platform administrator in the default tenant; otherwise exits with `ADMIN_SESSION_USER_REFUSED` (`reason`: `not_found`, `not_admin`, `disabled`, `locked`).
- Refuses when the member's management plane is closed due to superseded data (`CLUSTER_DATA_SUPERSEDED`), clock skew (`CLUSTER_CLOCK_SKEW`), revocation/non-admission, or an own trust-root negative verdict (`CLUSTER_UNAVAILABLE` with `reason`), or if a database write majority cannot commit within 10 seconds (`CLUSTER_UNAVAILABLE`).
- Prints the session credential to stdout only (never to logs or files); the server writes an `audit=true` `local_admin_session` audit log line without the credential.

## gpuworks plugin

Verifies, installs, lists, enables, disables and uninstalls signed plugin packages, shows the state a package pushed, imports trust updates, revocation lists and package indexes offline, and checks compatibility before a downgrade. The formats and the verification order are in [Plugin Protocol and Wire Formats](plugin-protocol.md); the design is [ADR 0071](../adr/0071-installable-extensions.md). While the server runs, its plugin host starts and supervises the enabled packages (see [Extension Points](../dev/extensions.md#可安装扩展)); these subcommands handle only the packages and trust in the data directory and start no process.

| Subcommand | Description |
|---|---|
| `install --file PKG.gwpkg [--disabled]` | Reads the package into a staging directory under `<data>/plugins/`, runs every step of the verification order there, and only when all pass moves it to `pkg/<version>/` and switches `current` atomically; the previous version is kept for rollback. Installing the same version with the same signed manifest again only rewrites the control file; the same version with other contents is refused (`PLUGIN_VERSION_CONFLICT`). A plugin data marker newer than the build's `storage.state_version` is refused (`PLUGIN_STATE_TOO_NEW`). A package declaring a feature key another installed package declares is refused (`PLUGIN_FEATURE_TAKEN`); with the server stopped the compiled modules are not loaded, so the command line checks installed packages only, and a key that clashes with a compiled module still stays with the module at boot. Installing from the command line approves the package's permissions and enables it; `--disabled` does not enable a package. Replacing or reinstalling an enabled package keeps it enabled; use `disable ID` explicitly to disable it |
| `list` | Verifies every installed package again (rehashing only files whose size, modification time or inode changed) and lists its id, version, publisher, trust (`project` for a root-issued certificate, `host` for an issuer the host trusts), whether it is enabled, and its state: `ok`, `revoked` (revoked but never stopped by that alone), or `broken: <code>` |
| `verify ID` | Verifies an installed package again (rehashing every file) and prints the result; a package that no longer verifies or is revoked is refused with `PLUGIN_BROKEN`, one not installed with `PLUGIN_NOT_INSTALLED`. Read-only, so it works while the server runs |
| `enable ID` / `disable ID` | Lets the package's server part run, or keeps it from running, from the next server start. `enable` first verifies the package again as `verify` does and refuses a broken one (`PLUGIN_BROKEN`) without changing the switch. Requires the server to be stopped |
| `upgrade --file PKG.gwpkg [--approve]` | Replaces the installed package (the id comes from the package) with the new version: first prints what it asks for that the installed version did not, and what it no longer asks for: permissions (with their risk), roles, capabilities, features, routes, host setup steps and devices. Without `--approve` it stops there, changes nothing and exits non-zero (an unchanged approval hash upgrades at once when the site sets `plugins.policy.auto_approve_unchanged`). Before the upgrade it copies the plugin's data into a snapshot (the newest 2 are kept) and keeps whether the package is enabled; offline there is no health gate, and the new version runs from the next server start. Requires the server to be stopped; while it runs, use `POST /api/v1/plugins/{id}/upgrade` (with the health gate and automatic rollback) |
| `rollback ID [--restore-state]` | Goes back to the previous version; `--restore-state` also restores that version's data and data marker from its snapshot. Without it a previous version older than the data marker is refused with `PLUGIN_STATE_TOO_NEW`, and with no previous version it is `PLUGIN_NO_PREVIOUS_VERSION`. Requires the server to be stopped; while it runs, use `POST /api/v1/plugins/{id}/rollback` |
| `uninstall ID [--purge] [--yes]` | First computes from the database and prints what the uninstall changes (the tables deleted, the nodes released that only it holds, the fleet caps lifted, the features whose availability rows go, and its banners and overrides); without `--yes` it stops there, changes nothing and exits nonzero, and only with `--yes` it uninstalls. Uninstalls: removes the package and its control file, and deletes everything it pushed (its pushed tables, down record and administrator overrides), releasing the nodes it held, so a later install of the same id starts clean. Keeps the plugin's data and its data marker; `--purge` moves the whole directory to `<data>/plugins/.trash/` and deletes the data marker; run with `--purge` on a package uninstalled earlier without it whose data remains, it also first prints the data it clears and touches nothing without `--yes`. When the package is gone but its pushed state remains (an earlier uninstall stopped halfway), running it again deletes the state and exits 0. The package's host setup files belong to root and the service account cannot remove them: when they remain on the host, the command ends by printing `sudo gpuworks plugin host-setup --prune`. The package's floor always stays, so an older build cannot come back by reinstalling. `remove` is its earlier name and still works. Requires the server to be stopped |
| `state ID` | Prints from the database what the id pushed: each table's schema, generation, push time and digest, its rows, its down record and overrides. Read-only; while the server runs it first notes that the rows may be up to one writer tick behind it |
| `trust import FILE [--cert publisher.crt]` | Imports a root-signed trust update, a root-signed revocation list, or a publisher's own revocation list (with that publisher's certificates given by `--cert`); a serial not newer than the one applied is refused (`PLUGIN_TRUST_REPLAYED`) |
| `index import FILE --cert publisher.crt` | Imports a publisher's package index: applies its revocations and floors, saves it under `<data>/plugins/.index/`, and prints which version of each package would be installed and the newer versions this server cannot run (`PLUGIN_NEEDS_NEWER_CORE`) |
| `compat` | Read-only check: without migrating or writing the database, reports the persisted version markers that would make this build refuse to start, and the packages that cannot run because their data marker is newer, they require a capability this server lacks, or their manifest cannot be read. Run it with the older binary before downgrading the server; it exits 1 when it finds anything |
| `host-setup [--id ID \| --prune] [--service-user USER]` | Applies, as root (escalating with `sudo` when needed), the [host setup](../dev/extensions.md#主机配置) that installed packages declare: creates the system group `gpuworks-usb` and adds the service account, writes a udev rule file per package, has udev reload and re-run its rules for devices already plugged in, and writes the root-owned applied record last. Only the steps of packages that verify and are not revoked are used. `--id` handles that package alone (`PLUGIN_NOT_INSTALLED` when it is not installed, `PLUGIN_BROKEN` when it no longer verifies, an error when it has no host steps); `--prune` handles every package and also removes the rule files and records left by packages uninstalled or no longer declaring steps. The service account defaults to the owner of the data directory; once it is newly added to the group, restart the server for it to take effect. A plugin waiting for host setup starts when it is enabled again or the server restarts. Running it again changes nothing. It writes nothing in the data directory, so it runs beside a live server; on any platform but Linux it is refused with `PLUGIN_HOST_SETUP_UNSUPPORTED` |
| `clock reset --to RFC3339 --reason TEXT` | As root, with the server stopped: records a correction of the plugin clock (extclock), for a site whose wall clock once ran ahead and carried the high-water mark into the future. The high-water mark stored in the database must be ahead of the wall clock (otherwise there is nothing to correct and it is refused); `--to` may not be before the wall clock (set the wall clock right first), after the high-water mark (this command only moves the clock back), or more than 366 days before the high-water mark (`PLUGIN_CLOCK_CORRECTION_TOO_LARGE`). The command only appends one entry to the [maintenance journal](#维护日志) and does not change the database; at its next start the server applies it through the online correction path: it writes the audit line, shows the `PLUGIN_CLOCK_CORRECTED` banner (with `by` naming who ran it), plugins read the corrected high-water mark through `GET /host/v1/meta`, and the steps after it un-fire |
| `pstate clear ID KIND --reason TEXT` | As root, with the server stopped: records the release of one restriction table a package pushed (`node_holds` or `fleet_capacity`) and the administrator overrides of it, for when the plugin cannot release it itself. Grants, banners and attestations cannot be cleared this way (`BAD_REQUEST`); only the plugin's next push or its uninstall removes them. The command prints how many rows the package holds now, only appends one entry to the [maintenance journal](#维护日志) and does not change the database; at its next start the server deletes the table and its overrides in one commit and reapplies the scheduling holds. A table that is already gone changes nothing, so running it again is harmless |

Every subcommand takes `--data DIR` (by default found the same way as for `reset-password`), `--db PATH` (default `<data>/gpuworks.db`) and `--config server.yaml` (default: the `server.yaml` next to the binary, then the default installation's; its `plugins` section applies, see [Configuration Reference](configuration.md#插件的信任与站点策略)). They work with the server stopped: the database opens the way the other maintenance commands open it, and `<data>/plugins/` has its own lock. `enable`, `disable` and `uninstall` change state that a running server still holds in memory and would quietly undo, so they require the server to be stopped (as `clock reset` and `pstate clear` do): when they cannot take `<data>/server.lock` (see [Control Plane Installation Layout](install-layout.md)) they exit 2 with `the server (pid N) is running; stop it first` (when the lock file names no live server, so the holder may be another maintenance command, the message names the lock file instead: `another gpuworks process holds <data>/server.lock; …`) and change nothing; once taken, they hold it until they finish, so no server starts meanwhile. The data directory must already exist; it is never created. Every other refusal carries a code (see [Error codes](plugin-protocol.md#错误码) and the `PLUGIN_*` codes), which the log shows as `code=`. When the main database is replicated, every subcommand requires the server to be stopped, see [Maintenance commands on a replicated database](#副本库上的维护命令).

### Maintenance commands on a replicated database

In a build with the cluster runtime, the main database of a single server is a single-member replicated database, `<data>/gpuworks.db.dqlite`, with no `gpuworks.db` ([ADR 0107](../adr/0107-maintenance-commands-open-the-served-backend.md)). `migrate`, `reset-password`, every `plugin` subcommand (including `compat`, `state`, `list`, `verify` and `host-setup`), the resource checklist of `uninstall`, and the subcommands a build adds all open it as a replicated database:

- **The server must be stopped.** A replicated database belongs to one process at a time. While a server runs, these commands cannot take `<data>/server.lock`; they refuse with `the server (pid N) is running; stop it first` and change nothing. That includes the read-only subcommands that run beside a live server on SQLite. A server that starts while one of these commands runs waits for it to finish (for up to 10 seconds).
- **Run as root (`sudo`) or as the service account.** When root runs the command, the database process `gpuworks-dqlite` runs as the owner of the replicated database's directory, with a fixed minimal environment; the command itself stays root, and `SUDO_USER` is recorded as the operator as before. A user that is neither root nor the owner is refused. So is a replicated database whose directory belongs to another account than the data directory, or is a symbolic link.
- **Run the installed binary.** The database process sits beside `gpuworks`; a `gpuworks` unpacked elsewhere reports `gpuworks-dqlite is not installed beside the server executable`.
- **No database is created.** A missing replicated database is refused. When a `gpuworks.db` is still beside it, convert it with the new release's `install`, as the refusal explains. Cluster members (enrolled, joining, with a second member, or with a transport identity) are maintained by the cluster commands; these commands refuse them.
- **"Read-only" means no business data is written.** `plugin compat` and the uninstall checklist neither migrate nor check the schema version, but the database process still writes its own Raft records when it starts.
- **A build without the cluster runtime** refuses a replicated database directory instead of creating a SQLite file beside it, and `plugin compat` refuses too instead of reporting "compatible". Older binaries treat a replicated database as no database, and their `compat` reports "compatible": before downgrading a replicated installation, run `compat` with a release that includes this change.
- **No plugins on a database that became a cluster.** When the database has a cluster identity, `plugin install` and `plugin upgrade` refuse with `PLUGIN_CLUSTER_UNSUPPORTED` before reading the package, and change nothing ([ADR 0120](../adr/0120-member-local-data-in-a-cluster.md)'s amendment (2026-12-09)).
- The host setup step of `install` and `upgrade` runs while the service is still running. When it cannot read the replicated database, it keeps the applied host setup as it is and prints a warning; run `sudo gpuworks plugin host-setup` once the server is stopped.

### Maintenance journal

`clock reset` and `pstate clear` each append one JSON line to `<data>/plugins/maintenance.jsonl` (0600, owned by the data directory's owner, fsynced after the write): `v` (the version, 1), `op` (`clock_reset` or `pstate_clear`), `at` (the wall clock when it ran), `by` (the account that invoked `sudo`, otherwise the current account), `owner` and `kind` (the table cleared), `to` (the instant corrected to) and `reason`. The command itself does not change the database, so a running server cannot undo it.

At every start, after loading pushed state and before starting any plugin, the server applies each entry in order through the same path a running server uses: a clock correction through `State.CorrectClock`, a clear through `State.ClearTable`; each applied entry writes one `audit=true` log line with `op`, `by` and `reason`. Once every entry applied, the journal is emptied. When an entry fails, it stops there: that entry and the ones after it stay in the journal for the next start, the entries applied before it are removed, and the administrator banner `PLUGIN_MAINTENANCE_FAILED` (`op` and the code of the failure: `op` is the entry's `clock_reset` or `pstate_clear`, `journal` when the journal itself cannot be read, or `unknown` for a line that does not decode or names an operation this build does not know; the code is `BAD_REQUEST` for an entry it cannot read) is shown until the next start.

This build compiles in no project root, so for now only packages certified by an issuer trusted in `server.yaml` install; a fork puts in its own roots through `cli.Options.PluginRoots` in its build.

## gpuworks support-bundle

Collects diagnostics without the server, for when the server does not start or the console cannot be reached; the content matches the console's [Collect diagnostics](../how-to/troubleshooting.md#无法登录现场时调试采集与收集诊断信息), except that the nodes' part cannot be collected (the manifest marks them offline). Prints the archive's path when done. The archive is assembled in the directory of `--out`, not in the data directory, so with `--out` on another disk it still works when the server's disk is full.

| flag | Default | Description |
|---|---|---|
| `--data DIR` | As for `reset-password` | Data directory |
| `--db PATH` | `<data>/gpuworks.db` | SQLite path |
| `--log-file PATH` | `<data>/logs/gpuworks-server.log`; for a cluster member see below | Server log file (with its rotated generations) |
| `--since DURATION` | `24h` | Collect this much recent time; ignored with `--from`/`--to` |
| `--from T`, `--to T` | None | Time range (RFC 3339); give both |
| `--deployments IDS` | None | Comma-separated deployment IDs whose records and instance logs to include |
| `--instances UUIDS` | None | Comma-separated instance UUIDs whose logs to include |
| `--out PATH` | `./gpuworks-diagnostics-<id>.tar.gz` | Archive path |
| `--local` | Off | Only on a control-plane cluster member: collect this member alone, without asking the other members |

**On a control-plane cluster member** (its data directory has `cluster-enrollment/config.json` and no `gpuworks.db`): without `--db` the command does not open the database, so it works while the cluster has no leader and while this member's server is not running. It collects this member's log, stall reports and database role records, and asks the other members for their parts with this member's certificate, placing them under `members/<member>/`; each member that does not answer gets a line on standard error and an entry in `members/index.json` and `manifest.json`, and the command still succeeds. The command only reads this host's files and asks the other members' enrollment ports; it waits for no leader: with no leader each probe times out after a few seconds and the command ends as usual. Records only the database holds (`db/`) are marked as failed to read, with the reason; `--deployments` and `--instances` read the database and are refused on a member, so collect those from the console while the cluster serves. Without `--log-file` it looks for `<data>/logs/gpuworks-server.log`, then `<installation>/logs/server.log` (where the cluster installation keeps it; `<installation>` is the data directory's parent), then `<installation>/logs/gpuworks-server.log`. Run it with the cluster's own `gpuworks` (a build that carries the cluster runtime); a build without it reports an error at once. `--local` on a single server's data directory is an error too.

**On a single server whose main database is a single-member replica** (a build that carries the cluster runtime; the data directory holds `gpuworks.db.dqlite` and no `gpuworks.db`): the command opens the database with the backend the build serves, as `reset-password` and the other maintenance commands do ([ADR 0107](../adr/0107-maintenance-commands-open-the-served-backend.md)). With the server stopped, it takes `server.lock` and starts the database process as the replica's owner (also when run as root), and collects what a SQLite single server's collection holds; a server that starts meanwhile waits for it (up to 10 seconds). A replicated database belongs to one process at a time: while the server runs, or when the database cannot be opened, the command does not fail. It says why on standard error, collects the files and logs alone, and marks `db/` as failed to read with the reason; `--deployments` and `--instances` read the database and are then refused. Run it with the installed binary, beside which the database process is installed.

## gpuworks-agent configure

Write the node's startup configuration to `<state>/gpuworks-agent.conf` (permissions `0600`, replacing the entire file). The installation script calls this command after placing the binary. Every agent startup method (systemd units, nohup and `agent-restart.sh`, launchd jobs, and restarts after manual upgrades) executes only `gpuworks-agent run --state DIR` and reads all other configuration from this file.

The node token is read from the first line of standard input rather than passed as an argument, so it does not appear in `ps`, systemd units, or plists. For the file format and fields, see [Installation Layout](install-layout.md#agent-配置文件).

| Flag | Default | Description |
|---|---|---|
| `--state DIR` | None (required) | State directory; the file is written here |
| `--server URL` | Empty | Server base URL; must start with `http://` or `https://`. Required for `agent_dial`; neither required nor recorded for `server_dial` |
| `--connect-mode MODE` | `agent_dial` | `agent_dial` or `server_dial` |
| `--listen ADDR` | `0.0.0.0:18800` for `server_dial` | Listen address for `server_dial`: `host:port` or `:port`, with a port from 1–65535 |
| `--driver NAME` | Empty (automatic detection) | Force a runtime; accepts the same values as `run` |
| `--mount-root DIR` | Empty | Directory for bind-mount sources when running as a non-root user |
| `--udocker-bundle DIR` | Empty | Offline udocker bundle directory |

- Validate with the same rules as `run` before writing: a missing token, a missing server for `agent_dial`, an invalid address or listen port, or newlines or control characters in values cause rejection without writing the file.
- Write a temporary file in the same directory first, then rename it. An agent starting concurrently therefore reads either the old file or the new file, never a partial file.

## gpuworks-agent run

Connect to the server and provide node capabilities. There is only one standard invocation: `gpuworks-agent run --state DIR`. Configuration comes from `gpuworks-agent.conf` in that directory (see [`configure`](#gpuworks-agent-configure)).

Each configuration item is resolved in this order: **command-line flag > environment variable > configuration file > default**. A missing file is not an error: agents from earlier installations do not have this file and still run using command-line arguments or environment variables.

| Flag | Environment Variable | Description |
|---|---|---|
| `--state DIR` | `$GPUWORKS_STATE_DIR` | Directory for state, logs, and models, and the location from which the configuration file is read; see defaults below |
| `--server URL` | `$GPUWORKS_SERVER` | Server base URL; must start with `http://` or `https://`. Required for `agent_dial`; not required for `server_dial` |
| `--token TOKEN` | `$GPUWORKS_TOKEN` | Per-node connection token (obtained by creating a node pending connection in the UI); required |
| `--driver NAME` | `$GPUWORKS_RUNTIME_DRIVER`; automatic detection if empty | Force a runtime: `docker` / `udocker` / `nerdctl` / `host` / `none` |
| `--connect-mode MODE` | `$GPUWORKS_CONNECT_MODE`; defaults to `agent_dial` | `agent_dial` (outbound agent connection) or `server_dial` (server connects directly to the agent's `--listen` port) |
| `--listen ADDR` | `$GPUWORKS_SERVER_DIAL_LISTEN`; defaults to `0.0.0.0:18800` for `server_dial` | Listen address in `server_dial` mode |
| None | `$GPUWORKS_RUNTIME_MOUNT_ROOT`, `$GPUWORKS_UDOCKER_BUNDLE` | Can only come from environment variables or the configuration file's `MOUNT_ROOT` and `UDOCKER_BUNDLE`; the agent sets them for the runtime at startup |
| `--data-lane BOOL` | None | Defaults to `true`. Enable a dedicated high-throughput data channel; set to `false` behind a proxy that only supports a single connection |
| `--image-pull-max-connections N` | `$GPUWORKS_IMAGE_PULL_MAX_CONNECTIONS` | Upper limit of simultaneous connections a runveil (udocker) node opens to each registry host (to the proxy when going through one) when pulling images; `0` or unset means automatic (up to 16), `1` means a single connection, and the largest value is 32; a value out of range makes the agent refuse to start. For registries and proxies that allow only a few connections or rate-limit many; not an everyday setting. See [Limit Connections for Image Pulls](../how-to/configure-pull-settings.md#限制镜像拉取的连接数runveil-节点) |
| `--stall-report-after DURATION` | None | Defaults to `3s`. When a log write waits longer than this, every goroutine's stack is recorded as a stall report (`<state>/stalls/`); `0` turns the reports off |
| `--dcgm MODE` | `$GPUWORKS_DCGM`; defaults to `off` | Optional DCGM SM utilization probe: `off` / `auto` (enabled only when `dcgmi` is on PATH) |

- Default for `--state`: `$GPUWORKS_STATE_DIR`, otherwise `/opt/gpuworks` (if it exists); on macOS, then `~/gpuworks` (if it contains `gpuworks-agent.conf`) and `~/.gpuworks` (if it exists); otherwise `gpuworks` under the user's configuration directory, and finally `./gpuworks-state`.
- `--data-lane`, `--stall-report-after`, `--dcgm` and `--image-pull-max-connections` are not part of the configuration file and are not recorded by `configure`.
- `--driver udocker` selects runveil: `udocker` is the retained driver name (still used in node records and APIs). Its implementation uses native image handling and a launcher that directly invokes the embedded PRoot; the UI displays runveil.
- `--driver host` runs the engine as a host process for macOS (Apple silicon) nodes: Linux containers on macOS run in a virtual machine and cannot access the Metal GPU. The image is a darwin/arm64 environment bundle, which the agent starts directly after extraction.
- If no driver is specified, macOS selects host directly (even if Docker Desktop is available). Other systems detect runtimes in this order: docker (daemon available) > nerdctl > runveil. If none is available, deployments are disabled on the node. An unknown `--driver` value or a runtime unavailable on the current system (`host` on Linux or `udocker` on macOS) logs an error and leaves all runtimes disabled.
- Logs are written to both stderr and `<state>/agent.log` (rotated at 10 MiB, retaining the previous generation as `agent.log.1`). Records at warning level or above are sent to the server's log center. Only the `GPUWORKS_LOG_LEVEL` environment variable controls the log level, which filters both the file and stderr; repeated records are compressed, see [The server's and agent's own logs](../how-to/monitor-and-logs.md#server-与-agent-自身的日志).
- Only one agent runs per state directory at a time: on startup, `run` takes an exclusive lock on `<state>/agent.lock` and writes its PID into it. If the lock is held, it waits up to 15 seconds (covering a service restart where the old process has not exited yet), then reports an error naming the holder's PID and exits. Two processes sharing a state directory share the node's identity and keep replacing each other's connection. An in-place upgrade or rollback that replaces the image with exec releases the lock automatically, and the new image retakes it. An agent in a Kubernetes DaemonSet does not wait; the kubelet restarts it. If the lock cannot be taken for any reason other than another holder (some NFS mounts cannot lock, or the lock file belongs to another user), the agent logs a warning and runs anyway. A refusal to start is also written to `<state>/agent.log`.
- The merged configuration is validated with the same set of rules. A failure immediately reports an error and exits, indicating the configuration file path: a missing token; a missing server for `agent_dial`; a server URL without a scheme or containing credentials, a query string, or a fragment; or an invalid port in the listen address for `server_dial`. A `server_dial` agent only needs a token and listen address. It never connects to the server and neither requires nor uses a server address.

## gpuworks-agent smoke

Use the new binary to validate a connection handshake with the server, then exit without starting any node capabilities. Agent self-upgrade uses this command to validate the downloaded version before replacing the binary.

| Flag | Default | Description |
|---|---|---|
| `--state DIR` | Same as `run` | State directory from which to read the configuration file |
| `--server URL` | Same precedence as `run` (flag > `$GPUWORKS_SERVER` > configuration file) | Server base URL (only checked for a nonempty value; the scheme is not validated) |
| `--token TOKEN` | Same as above, using `$GPUWORKS_TOKEN` | Per-node token |

Exit codes: `0` handshake succeeded; `3` not completed within 10 seconds; `4` rejected by the server (invalid token, etc.); `1` other errors (including missing arguments).

## gpuworks-agent upgrade

Manually upgrade the agent: download the new version from the server, replace the binary in place after smoke validation succeeds, and re-execute it.

| Flag | Default | Description |
|---|---|---|
| `--state DIR` | Same as `run` | Directory from which to read the configuration file; also passed to the replacement `run` |
| `--server URL` / `--token TOKEN` | Same precedence as `run` | Required (from flags, environment variables, or the configuration file) |
| `--driver NAME`, `--connect-mode MODE`, `--listen ADDR` | Same as `run` | With a configuration file, explicitly supplied flags survive into the replacement `run`; unspecified values still come from the environment and file. Older agents without a file retain their existing argument behavior |

- Only Linux is supported. Download from `<server>/dl/gpuworks-agent-linux-<arch>` to `<bin>.new`. Only after `smoke` succeeds within 10 seconds is the old binary renamed to `<bin>.old` and replaced with the new version. A smoke failure leaves the old binary unchanged.
- If an agent is already running with that state directory (resident under systemd or nohup), `upgrade` is rejected before downloading anything: the `run` it would become is outside the original service, and would share the node's identity with the resident agent, each replacing the other's connection. Upgrade a resident agent with "Upgrade Agent" on the Nodes page.
- A `server_dial` agent does not know the server address and cannot download from it: manual `upgrade` is rejected immediately, with a message that upgrades are pushed by the server through the "Upgrade Agent" action on the Nodes page.
- When configuration comes from a file, the replacement `run` carries `--state <dir>` and any explicitly supplied `--server`, `--token`, `--driver`, `--connect-mode` and `--listen`. Environment variables are inherited, file/environment tokens are not promoted into arguments, and the configuration file is not rewritten. Older agents without a configuration file carry `--server --token --connect-mode --state`, plus `--listen` for `server_dial` and `--driver` if a driver is specified. Neither case carries `--data-lane`, `--stall-report-after`, `--dcgm` or `--image-pull-max-connections`. The replacement process inherits the current environment variables, so you can use `GPUWORKS_DCGM` to retain the value of `--dcgm` and `GPUWORKS_IMAGE_PULL_MAX_CONNECTIONS` to retain the value of `--image-pull-max-connections`. There is no corresponding environment variable for `--data-lane` or `--stall-report-after`, which return to their defaults (`true`, `3s`) after a manual upgrade.
- The entire process has a 10-minute budget; only one upgrade is allowed at a time. The replacement process must also register successfully within the confirmation deadline or it rolls back to `<bin>.old`. For agents that support pushed upgrades, the "Upgrade Agent" action on the Nodes page has the server push the binary over the connection, without using `/dl/` or `smoke`. See [Upgrades and Version Compatibility](../how-to/upgrade-and-compatibility.md).

## gpuworks-agent doctor

By default, print a node environment self-check. Use `--state DIR` to select the Agent directory:

- Host, CPU, memory, memory page size and transparent hugepage settings, `/dev/shm` capacity and mount options, root partition capacity, and filesystem type (mount flags: network, noexec, read-only, container layer). "Diagnostics" in node details additionally includes paths such as the model, udocker, and agent directories, and reports checks for runtime initialization failures, `noexec` / read-only mounts, and data in container layers. See [Troubleshooting](../how-to/troubleshooting.md#运行时初始化失败与容器节点的文件系统).
- Availability and versions of `docker`, `python3`, and `dcgmi`.
- GPU: vendor, driver version, and each card's model/GPU memory/architecture/NUMA/health status.
- Runtime plugin detection results and whether device injection can be planned.
- NVIDIA nodes also include a manual diagnostics section: driver and Fabric Manager, CUDA runtime smoke test, inter-card peer access, and multi-GPU NCCL.

`--connectivity` selects lightweight connection checks without GPU, CUDA or NCCL self-checks:

```bash
gpuworks-agent doctor --connectivity --state /opt/gpuworks
gpuworks-agent doctor --connectivity --state /opt/gpuworks --json
```

- Substitute the actual state directory. Precedence matches `run`: explicit flags > this invocation's environment > `gpuworks-agent.conf`. `--server`, `--token` and `--connect-mode` can override it; prefer the file for tokens so credentials do not appear in process arguments.
- The total budget is at most 10 seconds, using the real WebSocket, yamux and identity handshake. DNS, connect, proxy CONNECT and TLS are reported only from actual transport callbacks. Proxy-side DNS, reused connections and other unobserved stages are not filled in as successful.
- Text and JSON identify `source=cli`, the environment of this invocation, not necessarily the running service. JSON reuses `DoctorReport` with `report` and primitive `connection.*` facts. Logs go to stderr, separately from stdout JSON.
- Exit `0` means the listed checks succeeded or a valid `server_dial` outbound check is not applicable; `3` is the total deadline, `4` an explicit server rejection, `1` another failure including invalid configuration, and `2` invalid arguments. Default environment doctor still requires reading the report, not judging hardware health from its exit code.
- `control=smoke_verified` establishes only this short handshake; `data_lane=unverified` means no data test. It starts no second formal Agent or replacement ctrl/data session and closes its own connection on completion or timeout. Smoke on an old Server can still clear an upgrade error; a new Server reserves that for formal sessions. Mixed versions are not guaranteed to cause zero writes.
- History reads only that state's `agent.log` and `agent.log.1`, at most 512 KiB total and 32 new safe events. `connection.last_failure.*` is the latest valid recorded failure with its original time, separate from this test. Optional `last_failure.server_url` and `last_failure.retry_at` retain that event's original target and planned retry time; missing values are not filled from this probe, and an old plan does not establish that the Agent is still waiting. Legacy, missing, rotated or unreadable evidence is unknown/unavailable; raw logs are not emitted. Repeated events are aggregated, so the summary does not enumerate every attempt.

A valid `server_dial` configuration requires a token but no Server URL. It does not dial the control plane from the node; check inbound listening and the reverse network. Online nodes can return runtime observations over existing ctrl from the page without SSH. Offline nodes require the local CLI through the node console.

## gpuworks-agent grant-device-access

Add a non-root runtime user to the groups that own accelerator device nodes so that runveil workloads do not need to run as root.

| Flag | Default | Description |
|---|---|---|
| `--user USER` | None (required) | Non-root runtime user |
| `--state DIR` | Same as `run` | Agent state directory (the runveil driver's root) |
| `--create-user` | `false` | First create the user with `useradd -m` if it does not exist (requires root) |

- Detect local accelerators, determine the device nodes to inject using the same rules as deployment, and identify the owning groups that the user lacks. If no devices require authorization or the user already has read/write permissions, only print an explanation and exit successfully.
- If groups must be added, run as root and execute `usermod -aG <group> <user>`. Restart the agent for the changes to take effect.
- Device nodes owned by root:root that grant the group and others no access at all (some Ascend hosts ship `davinci_manager`, `devmm_svm` and `hisi_hdc` as `root:root 0600`) are first handed to the system group `gpuworks-runtime` (created when missing) with group read/write, and the user is then added to that group. Nodes that already have an owning group or any group/other permission keep the host's settings. Device nodes regain their original modes after a reboot or driver reload: an agent running as root repeats this step before every workload start, while a non-root agent needs this command again after a reboot.
- Applies only to the runveil (`udocker`) driver. The node installation script automatically calls `grant-device-access --state <state> --user udocker --create-user` when running as non-root with available `sudo` and `--driver udocker`.

## gpuworks-agent bench

Load-test an OpenAI-compatible endpoint (the Benchmarks page uses the same built-in Go loadgen; see [Run Benchmarks and Interpret Reports](../how-to/benchmark.md)).

| Flag | Default | Description |
|---|---|---|
| `--url URL` | None (required) | Endpoint base URL |
| `--model MODEL` | None (required) | Model ID |
| `--api-key KEY` | `$OPENAI_API_KEY` | API key |
| `--concurrency N` | `1` | Concurrency (used when `--concurrency-list` is not provided) |
| `--concurrency-list LIST` | Empty | Concurrency grid, such as `1,2,4` |
| `--isl N` | `128` | Target input length (used when `--isl-list` is not provided) |
| `--isl-list LIST` | Empty | Input length grid, such as `128,512` |
| `--osl N` | `32` | Target output length (used when `--osl-list` is not provided) |
| `--osl-list LIST` | Empty | Output length grid, such as `32,128` |
| `--requests N` | `0` (automatic) | Requests per grid point in closed-loop mode; automatic is `concurrency × 2`, or 4/8/8/16 for agentic concurrency 1/2/4/8 |
| `--request-rate-list LIST` | Empty | Open-loop arrival rate grid (req/s), such as `1,2,4`; replaces the concurrency grid when provided |
| `--burstiness F` | `1` | Shape parameter of the gamma distribution for open-loop inter-arrival intervals; 1 is Poisson |
| `--max-in-flight N` | `0` | Maximum in-flight requests in open-loop mode; 0 means unlimited |
| `--point-duration S` | `60` | Arrival duration per open-loop point (seconds); request count = arrival rate × duration, with a minimum of 20 |
| `--warmup-requests N` | `1` | Warmup requests sent and discarded before the first point; 0 disables warmup |
| `--request-timeout S` | `600` | Seconds each request, warmup included, may take before it fails; 10–7200 |
| `--ignore-eos BOOL` | `true` | Include `ignore_eos` in random / agentic requests to generate up to the target output length |
| `--dataset KIND` | `random` | `random` / `multiturn` / `agentic` |
| `--preset NAME` | `agentic-80k-v1` | Agentic input preset: `agentic-{10k,20k,40k,80k,128k,256k,512k,1m}-v1` |
| `--turns N` | `13` | Number of agentic conversation turns |
| `--stream BOOL` | `true` | Use streaming responses |
| `--tokenizer REF` | Empty | Tokenizer path, URL, or `hf://` or `ms://` reference |

- Combine all entries in the concurrency, input length, and output length lists, and run every combination (the Cartesian product). When `--request-rate-list` is provided, its arrival rate list replaces the concurrency list.
  Each combination is a load point. After each point runs, print one summary line: success/failure counts, output and total token throughput, per-user output speed `1000 / TPOT p50`, TTFT p50/p99, TPOT p50, and E2E latency p50/p99.
  Concurrency and length list entries must be positive integers; arrival rates must be positive numbers.
- Execution shares the same engine as the Benchmarks page. For metric definitions, see [Run Benchmarks and Interpret Reports](../how-to/benchmark.md#指标口径).
- Providing `--tokenizer` selects `exact` mode; otherwise the mode is `estimate`. `agentic` requires a tokenizer and defaults to a concurrency grid of `1,2,4,8` when `--concurrency-list` is not provided. Input/output lengths are determined by the preset.

## gpuworks-agent runveil

Troubleshoot runveil nodes and import images by reading and writing the agent's state directory directly, without going through the agent or requiring Python.

Usage: `gpuworks-agent runveil [--state DIR] <command>`. `--state` must appear before the command and has the same default as `run` (including `GPUWORKS_STATE_DIR`).

| Command | Description |
|---|---|
| `ps [-a]` | List containers (NAME/IMAGE/STATUS/PID/CREATED); only running containers by default; `-a` (`--all`) lists all |
| `images` | List images (REPOSITORY/TAG/IMAGE ID/SIZE) |
| `load -i FILE REF` | Register a `docker save` or OCI archive (`.tar` or `.tar.gz`) as the image `REF`; `-i` may also be written `--input` and may come before or after `REF` |
| `exec NAME [CMD [ARG...]]` | Execute a command inside a container with the workload's environment variables, mounts, and GPUs; defaults to `/bin/sh -l`, with the exit code passed through |
| `logs [-f] [-n N] NAME` | Print container output; `-n` (`--tail`) selects the number of trailing lines, defaulting to all; `-f` (`--follow`) follows until the container stops |

- `NAME` can be a unique prefix of a container name. Multiple matches list the candidates and fail.
- Any user who can read the state directory can execute `ps`/`images`/`logs`, with the same results as root. `exec` must run as root or the agent's runtime user (the owner of the container spec file recorded by the agent).
- `REF` is required for `load`: give the full image reference the Images page shows (such as `gpuworks/gpuworks-runner:cuda13.0-sglang0.5.22-r1`). The platform decides whether a node has an image by this reference; the tag recorded in the archive may differ and is not registered separately. Digest references are not accepted. Run it as root or as the owner of `udocker/` in the state directory; new files are given to that owner so the runtime user can read and replace them. The agent need not be stopped: after its next image status report (about one minute) the Images page shows “Present.” On failure no image is registered and the layers already written are removed.
- SIZE in `images` is the compressed size actually stored on the node. Images registered by the old udocker CLI have no manifest, so ID and SIZE display `-`.
- If the state directory contains no runveil state, report an error prompting you to pass `--state` (if the agent's state directory is specified through `GPUWORKS_STATE_DIR` in the unit, set it here as well).
- Exit codes: `0` success; `1` runtime error; `2` usage error.

## gpuworks-agent install-service

macOS only. Register the currently running binary as the launchd job `ai.gpuworks.agent`. The state directory must already contain a valid configuration file written by [`configure`](#gpuworks-agent-configure). If the file is missing or invalid, report an error prompting you to run `configure` first.

| Flag | Default | Description |
|---|---|---|
| `--state DIR` | None (required) | State directory containing the configuration file; also the job's working directory, where `agent.stderr.log` is written |
| `--user USER` | None | User under which to run the LaunchDaemon; required when executing as root, and cannot be root |

- The job's `ProgramArguments` contain only `<binary> run --state <dir>`. The server, token, connection direction, listen address, and driver are not included in the plist; the agent reads them from the configuration file at startup.
- When executed as root, write `/Library/LaunchDaemons/ai.gpuworks.agent.plist` (system domain), remove the user's own LaunchAgent, and transfer ownership of files belonging to other accounts in the state and binary directories to that user. Otherwise, write `~/Library/LaunchAgents/ai.gpuworks.agent.plist` (`gui/<uid>` domain); report an error if the user has no login session.
- Set plist permissions to 0600. Then `bootout` the old job, wait for launchd to release it, and `bootstrap`. Exit with 0 only after `launchctl print` reports the same running PID for several consecutive seconds. Restore the original plist if launchd rejects the new job. If the agent fails to start, report an error with the last few lines of `agent.stderr.log`.

## gpuworks-agent uninstall

| Flag | Default | Description |
|---|---|---|
| `--state DIR` | On Linux, prefer the state directory from the systemd unit; without a unit, use the same default as `run`. On macOS, use the state directory in the launchd job | Agent state directory |

First use `--dry-run` (or `--dry-run --json`) to inspect installation/state ownership, services and processes, autostart, runtime workload candidates, GPU observations, and retained directories. A container name in a shared runtime does not prove that it belongs to this agent. Unavailable runtime evidence is marked unknown. Unsupported or failed GPU queries do not report an idle GPU, and an exited process-group leader does not prove that all workers exited.

| Option | Default | Description |
|---|---|---|
| `--dry-run` | `false` | Preview checks and cleanup scope without stopping services or deleting files |
| `--json` | `false` | Output a structured checklist and result; execution requires `--yes` |
| `--yes` / `-y` | `false` | Skip interactive confirmation, not resource or ownership checks |
| `--keep-resources` | `false` | Explicitly retain workloads and remove only the agent; never bypass service/process ownership or cleanup safety checks |

By default, active workloads and critical unknowns must be addressed before confirmation and uninstallation. Critical resources are checked again after confirmation. Unknown GPU observations are shown explicitly and cannot establish that GPUs were released. Binaries, models, and logs remain; success means that the selected component was removed.

- On Linux, if the unit's state directory matches this directory, first run `disable --now gpuworks-agent.service`, then stop `run` processes with the same binary and explicit `--state` directory (including nohup), and wait for them to exit. Then delete `/etc/systemd/system/gpuworks-agent.service` and run `daemon-reload`. Finally, delete `<state>/identity.json`, the PID file, and `<state>/gpuworks-agent.conf` (which contains the token). If the unit belongs to another state directory (another agent on the same host), leave it untouched and stop only this directory's processes. Refuse to execute if the state directory cannot be read from the unit.
- On restricted container nodes without `CAP_SYS_PTRACE` (such as Vast containers), reading `/proc/<pid>/exe` may fail with a permission error. When a candidate process's command line matches the current binary and `--state`, its `Name` in `/proc/<pid>/status` matches, and `<state>/agent.lock` holds an active exclusive flock recording that PID, uninstall verifies ownership through the lock and completes shutdown and cleanup normally. When `/proc/<pid>/fd` is permission-denied, `agent.listeners.observation` degrades to `warn` instead of blocking uninstallation.
- On macOS, remove the LaunchDaemon and the executor's LaunchAgent (under `sudo`, the user who invoked sudo), and delete `identity.json` and `gpuworks-agent.conf` from their respective state directories. If a LaunchDaemon exists but root permissions are unavailable, report an error and exit with 1.
- Exit with a nonzero status if stopping or cleanup fails or times out. Retain binaries, models, logs, and the state directory.

On Linux, when `agent.safety.processes` is `unknown`, it carries a `code` (and optional `params.pid`), the sanitized OS error class in `details`, and manual stop/cleanup fallback steps in `action`; `--keep-resources` does not bypass installation safety checks:

| `code` | Meaning |
|---|---|
| `UNINSTALL_AGENT_PROC_DIR_UNREADABLE` | `/proc` itself could not be listed, so running agent processes could not be inventoried |
| `UNINSTALL_AGENT_PROCESS_CMDLINE_UNREADABLE` | `/proc/<pid>/cmdline` of process `params.pid` could not be read and `/proc/<pid>/status` could not rule it out as this installation's agent |
| `UNINSTALL_AGENT_PROCESS_EXE_UNREADABLE` | `/proc/<pid>/exe` of candidate process `params.pid` could not be read and ownership could not be confirmed from an active exclusive flock on `<state>/agent.lock` |
| `UNINSTALL_AGENT_EXECUTABLE_UNAVAILABLE` | The running uninstall binary's own executable path could not be resolved |

## Node Installation Script install.sh

The bootstrap script served by the server at `/install.sh`. When you add a node, the UI generates an installation command in the form `curl … | sh -s -- --server … --token …`. For a comparison of connection methods, see [Connect, Upgrade, and Uninstall Nodes](../how-to/connect-nodes.md). The SSH wizard (Linux and Mac) and [offline bundles](../how-to/connect-nodes.md#离线包) also run this same script: the SSH wizard uploads it together with the agent binary and runs it with `GPUWORKS_AGENT_BINARY` pointing to the uploaded binary. There is no longer a separate SSH startup command.

| Parameter | Environment Variable | Default | Description |
|---|---|---|---|
| `--token TOKEN` | None | None (required) | Per-node token; the script contains no built-in cluster-level secrets |
| `--server URL` | None | None | Server base URL; the script contains no built-in address. Required only for `agent_dial`; neither required nor recorded for `server_dial`. If neither `GPUWORKS_AGENT_BINARY` nor `--server` is provided, no binary can be downloaded and an error is reported immediately |
| `--connect-mode MODE` | `GPUWORKS_CONNECT_MODE` | `agent_dial` | Same as `run` |
| `--listen ADDR` | `GPUWORKS_SERVER_DIAL_LISTEN` | `0.0.0.0:18800` for `server_dial` | Same as `run` |
| `--driver NAME` | `GPUWORKS_RUNTIME_DRIVER` | Empty (automatic detection) | Same as `run` |
| `--mount-root DIR` | `GPUWORKS_RUNTIME_MOUNT_ROOT` | Empty | Root directory for runtime bind-mount sources |
| `--udocker-bundle DIR` | `GPUWORKS_UDOCKER_BUNDLE` | Empty | Offline udocker bundle directory |
| `--state DIR` | `GPUWORKS_STATE_DIR` | Same as `--install-dir` | State directory, where the configuration file is written |
| `--install-dir DIR` | `GPUWORKS_INSTALL_DIR` | `/opt/gpuworks`; see below for macOS | Directory containing the agent binary |
| `--supervisor MODE` | None | `systemd` | What keeps the Linux agent running: `systemd` (register `gpuworks-agent.service` if systemd is available and the unit can be written; otherwise use nohup), `nohup` (never modify systemd units), or `keep` (retain the host's current method for this agent: systemd if this node's unit exists; systemd if neither a unit nor `agent-restart.sh` exists; otherwise nohup). Other values produce an error; ignored on macOS |
| `--no-systemd` | `GPUWORKS_NO_SYSTEMD=1` | Off | Equivalent to `--supervisor nohup`: do not register a systemd service; run in the background with nohup. Leave the host's existing `gpuworks-agent.service` and agents in other directories untouched |
| `--clean-existing` | None | Off | Use with nohup (`--no-systemd` or `--supervisor nohup`): when root/passwordless sudo is available, run `disable --now` on the existing `gpuworks-agent.service` and delete it. The UI does not generate this argument |
| `--no-sudo` | None | Off | Install with the caller's own permissions even if `sudo` is available. The SSH wizard passes this when `sudo` cannot take ownership of the selected installation directory and it falls back to a user-writable directory |

- Download from `<server>/dl/gpuworks-agent-linux-<amd64|arm64>` according to `uname -m`. Write to a temporary file first, then replace atomically, leaving the old binary usable if the download fails. If `GPUWORKS_AGENT_BINARY` points to an existing file, copy it instead (used by the SSH wizard and offline bundles; the node does not need access to the server). Unrecognized arguments are ignored.
- After placing the binary, the script uses [`gpuworks-agent configure`](#gpuworks-agent-configure) to record the server, token, connection direction, listen address, driver, mount-root, and udocker-bundle in `<state>/gpuworks-agent.conf` (the token is passed through standard input). All subsequent startup methods use `gpuworks-agent run --state <state>`.
- When running as non-root, elevate privileges only if passwordless `sudo -n` is available. With root permissions and a running systemd, write `gpuworks-agent.service` (`ExecStart=<binary> run --state <state>`, `Restart=always`, `KillMode=process`; reinstalling does not kill inference containers) and start it. Otherwise, run in the background with nohup and write the PID to `<state>/gpuworks-agent.pid`.
- When writing the systemd service, stop the agent started by a previous nohup installation and recorded in the PID file, then delete the PID file and `agent-restart.sh`.
- The nohup branch also writes `<state>/agent-restart.sh` (`0700`, rewritten on every installation). On hosts without systemd, no process supervises the agent; after a crash, use this script to restart it with `nohup <binary> run --state <state>`. Configuration is in the file, so the script contains no token and does not depend on the installation-time environment variables.
- When replacing an existing agent, the script first reads which server it belongs to. If this installation uses systemd and a unit already exists, read the configuration file in the unit's state directory (for older agents without a configuration file, read `--server` from the unit's command line). If unavailable, read the configuration file in this installation's state directory. If the server differs from this installation's `--server`, print a `WARNING` line to stderr and proceed with installation. The same comparison applies to `server_dial` installations, which have no `--server`.
- With non-root + passwordless `sudo` + `--driver udocker`, automatically run [`grant-device-access`](#gpuworks-agent-grant-device-access) after installation to authorize the `udocker` account.
- macOS: only Apple silicon and macOS 15 or later are accepted. Download `gpuworks-agent-darwin-arm64` (`GPUWORKS_AGENT_BINARY` works as above). After writing the configuration, use [`install-service`](#gpuworks-agent-install-service) to register the launchd job. If passwordless `sudo` is unavailable but a terminal is present, `sudo` prompts for a password in the terminal and installs a LaunchDaemon. If neither is available, install a LaunchAgent. If `--install-dir` is not specified, the directory is `~/gpuworks` (the home directory of the user performing the installation, or of `SUDO_USER` under `sudo`), with or without administrator rights. If an earlier installation left an agent (`gpuworks-agent.conf` or the `gpuworks-agent` binary) in `~/gpuworks`, `/opt/gpuworks`, or `~/.gpuworks`, the first directory found in that order is reused. A quoted `~` or `~/x` in `--install-dir` or `--state` expands to the installing user's home directory. The control plane on the same machine defaults to `~/gpuworks/server`, so the two do not overwrite each other.

## Other CLIs

These tools are not included in release packages. Run them from source: `go run ./cmd/<name> …`.

### gpuworks-dist

Generate and verify the release channel directory tree ([ADR 0040](../adr/0040-signed-multi-source-distribution.md)). This tool is called by `scripts/publish_dist.sh` (`make dist-publish`)
and the CI `release-publish` job. rclone handles uploads; this tool does not hold storage credentials.

| Subcommand | Description |
|---|---|
| `assemble -channel C -dist DIR -out DIR [-commit SHA] [-built-at TIME] [-release-id ID]` | Read `gpuworks-<id>-<os>-<arch>.tar.gz` from `DIR` (all packages must have the same release ID; do not read the separate `release.json` files from the two build jobs), and write a new directory tree containing these packages and the image catalog and inference template catalog packages embedded in the current checkout. Sign `<C>/index.json` with the ed25519 seed in the `GPUWORKS_DIST_SIGNING_KEY` environment variable (change the variable name with `-key-env`), and write `<C>/latest`, `<C>/manifest.json` (the same schema 3 projection referenced by `image_catalog` in the index), and `releases/<id>/SHA256SUMS`. Refuse to proceed if `-out` already exists |
| `release-id -dist DIR` | Print the release ID of the release packages in `DIR` (the same rules as `assemble` apply) |
| `adopt -dir DIR -release-id ID` | Verify `releases/<id>/` copied back from a source: each package must match `SHA256SUMS` and belong to `ID`. Print the build time recorded in the package's `INSTALL.txt`; exit with a nonzero status on a mismatch |
| `verify -channel C -source URL … [-release-id ID] [-index FILE] [-full]` | Read the index from each source and verify its signature, check the release ID, and send a HEAD request for each file to check its size. With `-full`, download the files and check their sha256 instead. With `-index`, use a local, unpublished signed index to verify files on each source (without reading the source's own index), for checks before switching channels. Exit with a nonzero status if any source fails |
| `newer -channel C -built-at TIME [-source URL …]` | If a source serves a version in the same channel with a build time later than `TIME`, print it and exit with status 0. Exit with status 1 if none exists, or 2 for other errors. The publish script uses this result to skip older pipelines that finish out of order |
| `prune [-keep N] [-protect ID …] < listing.json` | Read the output of `rclone lsjson -R --files-only <remote>/releases` and print version directories that can be deleted: version tag (`vYY.M.PATCH`) directories are never deleted; of the other (nightly) directories, the latest N (default 30) and protected versions are kept |

### gpuworks-image-manifest

Generate the schema 10 system image catalog from `build/runner-images/matrix.yaml`. The server embeds it as `internal/server/imagecatalog/catalog-seed.json`.
At release time, `image_catalog_v10.path` in the signed index points to this full catalog, including `download_size_bytes` for measured versions. Older servers read the projection for schema 3, 4, 5, 6, 7, 8 or 9 according to the schema they support. For the format and import rules, see [Image Catalog](image-families.md#manifest-格式).

| Flag | Default | Description |
|---|---|---|
| `-in PATH` | None (required) | Build matrix `matrix.yaml` |
| `-out PATH` | `-` (stdout) | Output manifest JSON |
| `-registry REPO` | `gpuworks/gpuworks-runner` | Default repository for the primary reference. The public mirror check for the current matrix accepts only this default |
| `-date YYYY-MM-DD` | Current date (UTC) | Date portion of `catalog_version`; `catalog_version` = `<date>.<first-8-characters-of-content-hash>` |
| `-verify PATH` | None | Instead of generating a manifest, check that every reference in this manifest can be pulled in full; see below |

Each catalogued version has a fixed tag, `<id>-<revision>`. The default primary reference is `gpuworks/gpuworks-runner:<tag>`, with the same tag on Quay and Huawei SWR as alternate sources.
When a `builder: prebuilt` entry explicitly sets `registry_sources`, its primary reference uses the repository before the digest in `artifact` together with the fixed tag.
The list supplies its alternate sources. An empty list (`registry_sources: []`) leaves the primary reference as the only source. Omitting the field keeps the default primary reference and mirrors. The engine, engine version, framework, and
framework version are parsed from the ID. Architectures come from the entry's `platforms` (or the matrix defaults if omitted). The tool exits with an error if an ID does not match the grammar,
if `ENGINE_VERSION`/`FRAMEWORK_VERSION` declared in the matrix do not match the ID, or if a platform combination is unsupported. Output is sorted by family name and then by
`image_ref` for reproducible diffs. Unit tests ensure that the embedded seed and the output generated from the matrix are byte-for-byte identical.

`-verify` performs a pre-release check: first parse the manifest using the server's rules, then, for each version's `image_ref` and every
`registry_sources` entry, anonymously fetch the tag and each platform manifest listed in the index (skipping `unknown/unknown` build attestations), and send a HEAD request
for each config and layer blob. Platform manifest digests in each registry must match those of the canonical reference (SWR rewrites an OCI index as a manifest
list, so a different index digest is normal; platform digests remain unchanged).

If anything cannot be fetched, does not match, or requires credentials, print `FAIL <ref>: <reason>` for each failure
and exit with status 1. This blocks two types of failures that would otherwise surface only when users pull images: a registry has deleted a platform manifest still referenced by a tag (SWR does this when another tag sharing that
platform manifest is deleted), or the catalog lists a revision that was never published or has been deleted.

Docker Hub counts manifest GET requests
against its anonymous pull quota, but does not count HEAD requests. It is therefore checked last, using only HEAD, with content retrieved by digest from other registries.

Two make targets:

| Target | Purpose |
|---|---|
| `make image-manifest` | Regenerate `internal/server/imagecatalog/catalog-seed.json`. Use `IMAGE_MATRIX=<path>` to select a different matrix and `IMAGE_MANIFEST_DATE=<YYYY-MM-DD>` to fix the date |
| `make image-manifest-verify` | Run `-verify` on the committed seed |

### template-probe

An L1/L2/L3 validation tool for the inference template catalog, with JSON output. For the complete flags of each subcommand, run `go run ./cmd/template-probe <subcommand> -h`:

| Subcommand | Purpose | Main Flags |
|---|---|---|
| `l1` | Read only model repository metadata, estimate weight size, and check it against the image capability snapshot | `--source` (`huggingface` / `modelscope`, default: `huggingface`), `--model`, `--revision`, `--endpoint`, `--token-env`, `--image-digest`, `--architectures`, `--quantizations`, `--max-context-length`, `--index-metadata-only`, `--list-weight-files-fallback`, `--timeout` (30s) |
| `l2-command` | Derive the engine startup command from the model's `config.json` | `--engine` (`vllm`/`sglang`), `--model`, `--config` (required; `-` reads stdin), `--argv-json` |
| `l3` | Deploy a template through the server and run acceptance cases, then clean up the deployment | `--server`, `--deployment-json`, `--case-json` (all three required), `--management-token-env`, `--api-key-env`, `--timeout` (45m), `--cleanup-timeout` (5m), `--poll-interval` (2s), `--keep-deployment` |
| `classify` | Classify engine failure logs into deterministic signatures | `--log` (`-` reads stdin), `--include-forward` |
| `alignment` | Compare whether full and truncated probes produce consistent results | `--full-status`, `--full-signature`, `--truncated-status`, `--truncated-signature` |
| `calibrate` | Generate calibration fixtures from hardware calibration records | `--input` (`-` reads stdin), `--output` |

Always pass tokens through environment variables whose names are specified by `--*-env`; tokens do not appear on the command line.

### gpuworks-catalog-model-config

Maintain each model's `model_config` in the inference catalog package (the subset of `config.json` required for GPU memory estimation). By default, only report differences.

| Flag | Default | Description |
|---|---|---|
| `--catalog PATH` | `internal/server/inferencecatalog/seed/catalog` | Catalog package root directory |
| `--fallbacks PATH` | `cmd/gpuworks-catalog-model-config/fallback-sources.json` | Fallback sources for each model (mirror repositories, subdirectories, or manually specified shapes) |
| `--write` | `false` | Write back to `model.yaml`; otherwise, only report |
| `--verify` | `false` | Cross-check the layer counts and attention types in existing blocks against published weight indexes |
| `--only MODEL_ID` | Empty | Limit processing to a single model |
| `--jobs N` | `8` | Number of repositories read in parallel |

- Gated repositories require `export HF_TOKEN=…`. If it is not set, the tool displays a message and treats these repositories as returning 401. The product itself fetches metadata without a token, so predefined models must include their own facts required for estimation.

<!-- translation-source-sha256: 201e0a433d652e54297fff0d12494ee8e9e067fc4a58c576efa1babb109cc7a2 # CLI Reference -->

<!-- translation-source-sha256: e48f15361d91f7b2f52f08c0c47cc942c26fcef3931465b0068745f4003f3da5 ## Example: Restart the Control Plane -->

<!-- translation-source-sha256: 2d4451b1950a507532434a8616c3874860aed563b8018f00e6e77a154906ad02 ## Command Overview -->

<!-- translation-source-sha256: a777464dcaa5ab2e801882ba260ce009faaad87d7306889e1f961d3171182231 ## gpuworks serve -->

<!-- translation-source-sha256: 9354558496572bea467e9a0059214f586dfbea9ed5f2044628f2c64796e28c63 ### Process Behavior of `--supervise` -->

<!-- translation-source-sha256: 9acc4b0b80dab92dd448889f72d6ed540ed36ee615a635ca31df508492127fcd ## gpuworks install -->

<!-- translation-source-sha256: 368068f525772fda7121fbd2dc717e3d2cbba86f60bd6869c5c059f8ae2312b3 ## gpuworks upgrade -->

<!-- translation-source-sha256: acdfdd24ced9d56ffb3601439abb32c569b8332987987b23c805f001994acd27 ## gpuworks restart -->

<!-- translation-source-sha256: f0463666dab9395a30709e6e7bca76932d1ae78d72d0be0eb0ec148ca132445b ## gpuworks uninstall -->

<!-- translation-source-sha256: 79661a67f302a7a9b9e9329d2a0612cda8bd0b8f999fe7181b7c232ade5603a6 ## gpuworks stop -->

<!-- translation-source-sha256: cbb992b64ad03aede3a5133878992ab0c28eecb41f8427845209e69388bfc07e ## gpuworks expose -->

<!-- translation-source-sha256: 589eccaf7a61583a09397b2ebd09e5e221fa58f395f87ca928264511bec22a78 ## gpuworks migrate -->

<!-- translation-source-sha256: 5c69344d93c43707d42a46ca45c3fe05cdad010c7a4dd439604c40a489990018 ## gpuworks reset-password -->

<!-- translation-source-sha256: 807ea698f63ce244c7e347ac5e48c14578464e1c18a0fd24dc4bbdcdfa054eb4 ## gpuworks admin-session -->

<!-- translation-source-sha256: 8ab3f76bb3608709747109c3fb952e6731feca704604241b677e3f0880f4862a ## gpuworks plugin -->

<!-- translation-source-sha256: 7a23a1428c7c79f1645435aa352b7ff08437f18750aa32400d77e6b108251105 ### Maintenance commands on a replicated database -->

<!-- translation-source-sha256: 762521050469bb46a7abbd2d1e614997566572221a86387838656f54066db0df ### Maintenance journal -->

<!-- translation-source-sha256: f52fff78970d94323bbbd1b4d43c93dcadb1c4111ca8fdd0353a127277940cef ## gpuworks support-bundle -->

<!-- translation-source-sha256: 3dd2ae37a11fd7403c31c028058240a2a7b77aec6a47c5a8cf575ba53f2d0a27 ## gpuworks-agent configure -->

<!-- translation-source-sha256: e55796b9f748b9bacd313ac75cfeeb2cd9214cc253d2725c6d4fd317c3a46d48 ## gpuworks-agent run -->

<!-- translation-source-sha256: 1bd943974d27c67cd4e548d103ddbac5430ee786325d1a8e0027dfe15bcb3ae9 ## gpuworks-agent smoke -->

<!-- translation-source-sha256: 5731cc34927db6de988ad28f03ac7dbd4db006e51ac679d9b86172a80f079840 ## gpuworks-agent upgrade -->

<!-- translation-source-sha256: 8d408b85b403d4c022022d4c053abf814e57bd6cc2e2f7d26ddad5eee20a2b47 ## gpuworks-agent doctor -->

<!-- translation-source-sha256: 6b9fac49d2172a7533468857d9496a0770a2a427bbbb4230a933f67a1dde4e37 ## gpuworks-agent grant-device-access -->

<!-- translation-source-sha256: 55f8fa023f84f6c2b6c9fd99ff829a502261751011de7f439e4f84a29e093c06 ## gpuworks-agent bench -->

<!-- translation-source-sha256: 4335e011b68e1ea97118f294ad73e72ed4accd74971a380c450f964f385066b4 ## gpuworks-agent runveil -->

<!-- translation-source-sha256: 0c79f8b4998ff2bb1ced5f353f8a7c76d56a7bbc77a8d693c96e77bc57e33df5 ## gpuworks-agent install-service -->

<!-- translation-source-sha256: bc8710d1cea435e16659d05c0350b81cfd7e57cd7cb33546e81b4bf71b03c47a ## gpuworks-agent uninstall -->

<!-- translation-source-sha256: 1e41be4970bd2d73ce3f79aab2fd5cfe961379c19d28f17b30f480c49798ee94 ## Node Installation Script install.sh -->

<!-- translation-source-sha256: a9d985c3ad4b30c8ba55f100bd0c05aed9ffe6938bcf955647daec83001aabf6 ## Other CLIs -->

<!-- translation-source-sha256: 01fb616b12ff6cfcb58afa0327de1f85ecf47769dd74679aadc960e01cb8aec9 ### gpuworks-dist -->

<!-- translation-source-sha256: 82c736353186310bcfa28e7bd20098283d89102f2a3f19c5217713e73127c822 ### gpuworks-image-manifest -->

<!-- translation-source-sha256: 08e8efd3ebc6584b3186f57ac2f417e31199000da630e50f46ae83751d306a8f ### template-probe -->

<!-- translation-source-sha256: 5097e5778748599ee45f714e05adb57fd7c82829cc8b950352f5c2e642a8065e ### gpuworks-catalog-model-config -->

<!-- translation-localized-code-block: 97428c61d0b0a154e15b86cb32f62698fe47be9a13f5d8d97870a67b551d77de ad2a948283214a4b9cf06c0fbf9e90995a5b4e623c49d1e33386cb49050b110a Translate uninstall command comments. -->
