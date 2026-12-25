# Control Plane Installation Layout

Use this page to look up the defaults, directory and file permissions, credential files, systemd units, backup contents, and interactive prompt defaults produced by `gpuworks install`. For installation, upgrade, and uninstallation procedures, see [Install and Upgrade the Control Plane](../how-to/install-server.md). For command-line options, see [CLI and Installation Scripts](cli.md#gpuworks-install). For `server.yaml` keys, see [Configuration Reference](configuration.md).

## Defaults

| Item | Default |
|---|---|
| Installation directory | `/opt/gpuworks/server`; on macOS, `~/gpuworks/server` (the home directory of the user who performs the installation, or of `SUDO_USER` under `sudo`) |
| Listen address | `<default-route-interface-IP>:8800` |
| Data directory | `<dir>/data` |
| Logs | `<dir>/logs/gpuworks-server.log`, 10 MB × 20 rotations |
| Backups | `<dir>/backups`, retaining the latest 3 sets |
| Service | systemd unit `gpuworks.service`, running as system user `gpuworks`; on macOS, no service is registered by default and the server runs as a nohup background process (`serve --supervise`); only `--autostart` writes the launch daemon `/Library/LaunchDaemons/ai.gpuworks.server.plist`, running as the user who performs the installation |
| Trusted proxies | `127.0.0.1/32,::1/128` |

The installation directory is a subdirectory of the agent's default directory (`/opt/gpuworks` on Linux, `~/gpuworks` on macOS). When you install the control plane and agent on the same machine, their binaries, state, and data do not overwrite each other.

A leading `~`, `~/x`, or `~user/x` in `--dir`, `--data`, `--logs`, and in the answer to the `install directory` prompt expands to that user's home directory.

The listen address uses the IP of the local default route's outbound interface and port 8800. If no default route is found, it uses the first IPv4 address on a non-loopback, non-virtual interface. Specifying only `:port` for `--addr` binds to `0.0.0.0`.

## Directory Layout

```filetree {title="/opt/gpuworks/server/ Control Plane Directory Layout"}
/opt/gpuworks/server/                          # root:root 0755 on Linux systemd with non-root service user (not writable by service account)
├── gpuworks                                   # Installed binary (root:root 0755; replaced atomically by root via private staging dir)
├── server.yaml -> server-config/server.yaml   # Controlled relative compatibility alias (regular file for nohup/macOS/root service)
├── server-config/                             # Owned by service account (2775; holds server.yaml for atomic Web UI saves)
│   └── server.yaml                            # Configuration: listen addresses, data directory, logs, trusted proxies, etc.
├── .upgrade.lock                              # Upgrade mutex lock (root:root 0600; single-link regular file)
├── .upgrade-staging/                          # Upgrade staging dir (0700 private to upgrade runner; removed after upgrade)
├── gpuworks.pid                               # nohup mode only
├── tmp/                                       # Owned by service account (nohup/console staging and temp files)
├── backups/                                   # Owned by service account (upgrade snapshot archives <release_id>-<UTC_timestamp>.tar.gz)
├── logs/                                      # Owned by service account (server logs gpuworks-server.log[.1..20])
└── data/                                      # Owned by service account (2775; sensitive files 0660/0600)
    ├── gpuworks.db                            # Main database (with -wal / -shm)
    ├── server.lock                            # Exclusive lock held while serve runs; holds its pid
    ├── master.key                             # Credential encryption key
    ├── initial-credentials                    # Initial password record
    ├── install-history.jsonl                  # Installation/upgrade and layout migration audit log
    ├── plugins/                               # Plugin packages (<id>/pkg/<version>/, <id>/pkg/current, <id>/control.json, <id>/data/)
    └── logs.db                                # Other data files (metrics.db / ux.db / stats.db / images/ / catalog-packages/)
```

`gpuworks plugin` manages `data/plugins/`: a package is unpacked into `.incoming-*.partial/` and verified there, renamed to `<id>/pkg/<version>/` only when every check passes (files 0444, executables and directories 0555), and made current by replacing `<id>/pkg/current` with a rename; the previous version stays for rollback, and the `*.partial` an interruption leaves is removed by the next install. `<id>/data/`, `<id>/tmp/` and `<id>/snapshots/` are the plugin's own directories (0700), kept on uninstall; `--purge` moves the whole `<id>/` to `.trash/<id>-<time>/`. Before an upgrade, with the plugin stopped, the data directory is copied to `<id>/snapshots/<time>-<version>/` (`data/` and `snapshot.json`: the version it came from and the data marker then), written as `.partial` and renamed; the newest 2 are kept, and a purge moves them away with `<id>/`. While an upgrade is in progress `<id>/upgrade.json` (`from`, `to`, `snapshot`, `started`, 0600) exists; it is removed once the upgrade passes its health gate or rolls back, a server that finds it at startup first rolls back to `from` (see [Extension Points](../dev/extensions.md#管理接口)), and an uninstall removes it. `.index/<publisher>/` holds imported package indexes. `maintenance.jsonl` is the offline maintenance journal (0600, owned by the data directory's owner): `gpuworks plugin clock reset` and `pstate clear`, run by root with the server stopped, each append one line, which the server applies and empties at its next start; an entry that fails to apply stays until the start after that (see [CLI Reference](cli.md#维护日志)).

A package that declares `host_setup` also has files outside the data directory, written by root (see [host setup](../dev/extensions.md#主机配置)): `gpuworks plugin host-setup`, `gpuworks install` and `upgrade` write them, and `gpuworks uninstall` removes them:

| Path | Contents |
|---|---|
| `/etc/udev/rules.d/70-gpuworks-plugin-<id>.rules` | One udev rule file per package (0644) matching the USB devices the package declares by vendor and product id, setting their `/dev/bus/usb` node and hidraw nodes to group `gpuworks-usb`, mode 0660; no symlinks |
| `/etc/gpuworks/plugins/<id>.applied` | The applied record (0644, owned by root): the digest of the host steps root applied. The server accepts only a record owned by root and writable by no group or other user, so the service account cannot forge one although it owns the plugins directory |
| System group `gpuworks-usb` | The service's device group: `install` and `upgrade` put it in the service unit's `SupplementaryGroups=`, and `plugin host-setup` adds the service account to it; kept on uninstall |

These paths are host-wide and named by package id only: `install`, `upgrade`, `uninstall` and `--prune` match them to this installation's data directory and remove what another installation on the same host wrote, so only one installation per host applies host setup.

`gpuworks serve` holds an exclusive flock on `data/server.lock` for its whole life and writes its pid into it. A second server on the same data directory waits 10 seconds, then refuses to start and reports the holder's pid; offline commands whose effect a running server's in-memory state would quietly undo, such as `plugin uninstall`, `enable` and `disable`, refuse when they cannot take the lock (see [CLI Reference](cli.md#gpuworks-plugin)). The lock belongs to the process, so the kernel releases it when the process crashes; the file existing does not mean a server is running, and the pid in it may belong to a server that has exited: a pid is reported only when that process is alive, otherwise the message names the lock file. Only servers from this version on hold the lock: during a rolling upgrade, offline commands take it beside a server of an earlier version, so stop that server yourself first.

`server.yaml` resides in the installation directory, rather than the data directory, so restoring the database to another machine does not carry over the old machine's listen address.

`server.yaml` and the installation directory itself provide the inputs for repeated installations and upgrades:

- `upgrade` reads the information it needs from the existing installation, so you do not need to supply the installation options again:
  - **Installation directory**: Uses the directory specified by `--dir`. If unspecified, it uses the installation directory that contains the currently running binary, or the default directory if it cannot determine that directory.
  - **Service mode**: Checks for a systemd unit or launchd plist that points to this binary.
  - **Service user**: Reads `User=` from the systemd unit or `UserName` from the plist.
  - **Current version**: Queries the installed binary.
- Running `install` again preserves the existing `server.yaml` values and overrides them only when you explicitly provide the corresponding command-line options.
  install writes only the listen address, data directory, log file, log rotation, and trusted proxy settings. It preserves keys it does not manage, such as `ssh_proxy` and `metrics_retention`, unchanged.

### Control Plane Installed in the Agent's Shared Root

Both the default dedicated directory and the shared root keep the install directory and binaries owned by root; the difference is that `/opt/gpuworks` also holds colocated agent files. For an existing control plane installed directly in `/opt/gpuworks`, a repair install or an actual upgrade likewise moves the configuration to `/opt/gpuworks/server-config/server.yaml` with the controlled relative alias at `/opt/gpuworks/server.yaml`, while leaving colocated agent foreign entries untouched and recording them in the audit log. The service uses the actual configuration path; the binary, PID, upgrade lock, backups, and working directory for relative paths remain associated with the original installation directory.

```filetree {title="/opt/gpuworks/ Permission Boundaries After Shared-Root Migration"}
/opt/gpuworks/                                 # root:root 0755 (setgid cleared; not writable by service account)
├── gpuworks                                   # root:root 0755 (replaced only by root via private staging dir)
├── server.yaml -> server-config/server.yaml   # Controlled relative compatibility alias
├── .upgrade-staging/                          # 0700 private to upgrade runner (removed after upgrade)
├── server-config/                             # Owned by service account (holds server.yaml for atomic Web UI saves)
│   └── server.yaml
├── tmp/ / backups/ / data/ / logs/            # Owned by service account (existing data and audit log preserved)
└── gpuworks-agent*                            # Colocated agent foreign entries kept untouched and logged
```

> [!WARNING]
> **Key operational limits in the shared root**
> - **Console upgrades are disabled**: A control plane installed in `/opt/gpuworks` reports `shared_root` in the console and must be upgraded via `sudo /opt/gpuworks/gpuworks upgrade`. New installs should use the dedicated default `/opt/gpuworks/server`.
> - **Use four octal digits to clear setgid**: When repairing permissions manually, run `sudo chmod 00755 /opt/gpuworks` (GNU `chmod 0755` preserves `2755` on directories).

The shared root remains owned by root and unwritable by the ordinary service. Only the dedicated configuration directory is handed to the control-plane service. Web settings still save through a temporary file and atomic replacement, without granting access to agent binaries, helper libraries, or cache directories. Migration preserves existing comments and unmanaged keys. Arbitrary links, conflicting private files, and dangling aliases are rejected rather than treated as migration inputs.

Older installers handed all of `/opt/gpuworks` to the service account (owner `gpuworks:gpuworks`, mode `2775`). A repair install or actual upgrade run as root or with `sudo` tightens permissions as follows:

- **Permission migration and audit**: First changes the shared root itself to `root:root`, `0755` (clearing setgid), prints one line per change, and records an `action: layout` entry in the install history (`layout_changes` lists each path with uid, gid, and mode before and after; the configuration move is logged separately). Only the shared root itself changes: `server-config/`, the upgrade lock, `tmp/`, `backups/`, and the data and log directories stay owned by the service account, while the binary in the shared root stays `root:root`, `0755` (root runs `sudo gpuworks upgrade` and pre-start hooks) and is not handed to the service account.
- **Pre-migration safety checks**: Because the service account could replace any entry before migration, each server entry is verified before recursive permission updates: symlinks not created by root or the current operator (the data or log directory may be a root-owned symlink to another disk), wrong entry types, files with more than one hard link, and any symlink or hard link at `server.yaml` are refused with the offending path. The directory itself must be owned by root, the current operator, or the service account, not writable by others, not a symlink, under trusted parents, and free of extra ACLs; otherwise nothing is changed.
- **Preserving foreign entries**: Entries belonging neither to the server nor to root (older installers also handed a colocated agent's files to the service account) are left untouched, each logging a warning and a `foreign_entry_kept` record (with owner and mode) in the same `action: layout` entry for operator review.
- **Missing privileges, read-only checks, and rollback**: Without root or `sudo`, the run refuses and prints the exact command: retry with `sudo /opt/gpuworks/gpuworks upgrade`, or run `sudo chown root:root /opt/gpuworks && sudo chmod 00755 /opt/gpuworks` manually (GNU `chmod` clears setgid on directories only with an extra leading `0`; `chmod 0755` leaves `2755`). `upgrade --check` and upgrades without a version change are read-only and do not migrate. A failed upgrade rollback restores the old binary, database, and configuration while keeping the migrated directory layout—rollback never reverts the directory to `2775` (the previous release runs normally on the migrated layout). If migration stops partway, rerun the same command to finish it.

The service account cannot replace the binary in the shared root, and an upgrade before migration must first hand the directory back to root, so a control plane installed there shows console upgrades as unavailable (`shared_root`, whether or not the directory is writable at the moment); the page offers the command line `sudo /opt/gpuworks/gpuworks upgrade` and says that new installs default to `/opt/gpuworks/server`, which has no such limit. `not_writable` is only for another install directory the service account cannot write.

In the shared root a command-line upgrade does not stage the new release in the service account's `tmp/`: the downloaded package and the unpacked binary go to `/opt/gpuworks/.upgrade-staging/` (`0700`), which only the account running the upgrade can enter. Before the move, the upgrade checks that the staging directory is still the private one it created and that the binary still has the content it unpacked (SHA-256); otherwise it refuses the replacement and rolls back. It then makes the binary `root:root`, `0755`, moves it into place, sets the same owner and mode on the installed binary again, and only then starts the service. The staging directory is deleted when the upgrade finishes; if it already exists and is not a private directory of root or the current operator, the upgrade refuses to run. An account other than root cannot create the staging directory in the root-owned shared root, so the command-line upgrade there must run as root.

`upgrade --check` and upgrades without a version change do not migrate files. If the currently installed installer predates this repair, use the binary from a new release package to repair the original installation directory. The configuration archive member remains named `server.yaml`. Ordinary uninstall retains the configuration and compatibility alias; only `--purge` deletes the controlled configuration and alias, without recursively deleting the shared root.

On macOS, if you choose this shared root for the control plane, configuration purge first verifies that the current process can restore files through native filesystem operations. If permissions are insufficient, it refuses the purge and asks you to run the entire uninstall command as root, avoiding an unsafe privileged link fallback.

## Permission Model

On default Linux systemd installations (non-root service account `gpuworks`), **root-executed code is strictly separated from service-account-writable data**: the installation directory itself and executable binaries belong to `root:root` (`0755`), while the service account owns only the runtime subdirectories it needs to write. This guarantees that root-executed commands (`sudo <dir>/gpuworks upgrade`, `stop`, `restart`, `uninstall`, `version`, etc.) never execute files writable or replaceable by the service account:

| Object | Permissions |
|---|---|
| Linux systemd installation directory `<dir>` | `root:root` `0755` (setgid cleared; not writable by service account, preventing binary replacement or top-level file creation) |
| Installed binaries (`<dir>/gpuworks`, `<dir>/gpuworks-dqlite`) and `.upgrade.lock` | Binaries `root:root` `0755` (single-link regular files; replaced atomically by root via `.upgrade-staging/`); `.upgrade.lock` is `root:root` `0600` (`O_NOFOLLOW`, rejecting symlinks and hard links) |
| Service runtime subdirectories (`server-config/`, `data/`, `logs/`, `backups/`, `tmp/`) | `gpuworks:gpuworks` `2775` (group-writable + setgid on directories; new files inherit the platform group `gpuworks`) |
| Ordinary configuration files (`server-config/server.yaml`) | `0664` for shared Linux installations (`<dir>/server.yaml` is a root-owned relative symlink); macOS removes group write permission |
| Database, `master.key`, `initial-credentials`, and backup archives | `0600` by default; `0660` for an explicitly authorized Linux platform group |
| `data/install-history.jsonl` | `0600` standalone, or `0660` with a trusted Linux service group |
| systemd unit / launchd plist | `0644` (the plist is owned by `root:wheel`, as required by launchd) |

- **Automatic migration of legacy installations**: Older default installs granted `gpuworks:gpuworks` `2775` on `<dir>` and `0775` on `<dir>/gpuworks`. Running `upgrade` or a repair `install` migrates them **without ever executing a service-account-writable binary as root**: it changes `<dir>` to `root:root` `00755`, isolates `server.yaml` under `server-config/server.yaml` with a controlled relative symlink, replaces any service-writable binary via a **new root-owned `0755` inode** (refusing files with more than one hard link so an already-open write file descriptor cannot mutate the binary after an in-place `chown`/`chmod`), and appends an `action: layout` audit entry with coded, parameterized check results (`INSTALL_DIR_OWNERSHIP_MIGRATED`, `INSTALL_CONFIG_ISOLATED`, `INSTALL_BINARY_OWNERSHIP_MIGRATED`, etc.). A failed upgrade rollback keeps the migrated root-owned directory boundary; if the pre-upgrade binary came from an untrusted legacy layout, rollback does not silently bless it as root-owned and warns the operator to replace it via `sudo <new-pkg>/gpuworks install --dir <dir>`.
- **Privilege boundary for install and upgrade**: When `install` runs as an operator, it uses `sudo` to create directories, create the service account, write the binary and systemd unit, run `systemctl`, hand only the service runtime subdirectories to the service group, and lock `<dir>` and binaries to `root:root` `0755`. Because `<dir>` is root-owned, the console update card on default Linux systemd installs reports `not_writable` and provides the command `sudo <dir>/gpuworks upgrade` (`nohup`, container `serve --supervise`, `--service-user root`, and macOS `launchd` have no separate unprivileged service-account boundary and continue supporting console upgrades).
- In systemd mode, the operator is added to the reserved platform group `gpuworks`, allowing routine maintenance on service data subdirectories (such as reading logs or running `reset-password`) after `newgrp gpuworks` or a re-login; `upgrade` requires `sudo` for binary replacement, directory permissions, and `systemctl`.
- nohup mode has no privileged steps: the process runs as the caller and the caller owns the directory, with the sole exception of initially creating the `/opt` directory. The nohup process belongs to the installer: if root installs it, only root can restart it with `gpuworks restart --dir <install-dir>`.
- Preflight requirements: root or usable `sudo` (otherwise, installation falls back to nohup with a warning; if `sudo` is also unavailable and `--dir` is not writable, installation is refused with a prompt to use a user-level directory); the target port is not occupied by another process (except the current installation); and the filesystem containing the installation directory has at least 2 GiB free. For Linux systemd with a non-root service user, `--data` and `--logs` must not point to `<dir>` itself or an ancestor directory (preventing recursive ownership grants from making `<dir>` writable by the service account).

Sensitive files default to owner-only access (`0600`). A Linux systemd installation explicitly bound to this binary and a non-root service account may use its trusted service group (`0660`); group membership grants access to platform credentials. macOS and standalone servers do not implicitly trust ordinary primary groups. Startup, install and upgrade harden existing credentials, databases and sidecars, and recognized backups; temporary database snapshots are owner-only. Failure to protect a file stops the operation: repair the reported owner/service-group permissions and retry. Generated passwords are not written to service logs.

The authorized group is the reserved platform group `gpuworks`, not an arbitrary primary group of a custom service account. The systemd unit explicitly records `Group=gpuworks`, and actual file GIDs must match it. Legacy default-service installations can retain their existing `gpuworks` operator-group authorization; unknown installations stay owner-only. Rolling back to an unfixed binary may reintroduce its older permissive behavior; upgrade to a fixed release again. If preflight finds legacy files that the operator lacks permission to harden, installation or upgrade is refused before stopping the service; retry as the file owner or root. Privileged writes require a validated trusted directory; if directory validation fails, run the complete command as the owner or root.

> [!IMPORTANT]
> **Sensitive files and POSIX ACL boundary**
> - Members of the reserved `gpuworks` group can access `0660` sensitive files (databases, `master.key`, backups). Add only trusted operators to this group; macOS and standalone servers enforce owner-only `0600`.
> - Shared database directories and sensitive directory chains on Linux **reject** extended or default POSIX ACLs to prevent permission leakage via file replacement or sidecar inheritance. If preflight reports an ACL error, inspect and clear extraneous ACLs with `getfacl` / `setfacl -b` before retrying.

On Linux, group authorization first clears POSIX extended ACLs from sensitive files. Shared database directories, directories used for privileged writes, and sensitive directory chains receiving installation group permissions reject extended or default POSIX ACLs, preventing extra access through file replacement or sidecar inheritance. If the error identifies an ACL, review and remove unnecessary ACLs before retrying.

## Credential Files

Unit files are globally readable, so the initial password is **not** written to the unit file. Instead, it is stored in `<data>/initial-credentials` (JSON, `0600` / `0660`, plaintext):

```json
{"user": "admin", "password": "...", "created_at": "2026-09-10T09:00:00Z"}
```

```mermaid
flowchart LR
    CheckDB{"gpuworks.db exists?"}
    CheckDB -->|Yes| Skip["Skip password resolution\nUse gpuworks reset-password"]
    CheckDB -->|No| P1["1. --password flag"]
    P1 -->|Unset| P2["2. GPUWORKS_ADMIN_PASSWORD"]
    P2 -->|Unset| P3["3. Prompt / initial-credentials"]
    P3 -->|Empty or non-TTY| P4["4. Random generation"]
    P1 -->|Set| Save["Create admin on first start\nWrite initial-credentials"]
    P2 -->|Set| Save
    P3 -->|Set| Save
    P4 --> Save
    Save --> Cleanup["Auto-delete file after password change"]
```

Password precedence during install:

1. `--password`;
2. The `GPUWORKS_ADMIN_PASSWORD` environment variable (displayed for confirmation in interactive mode; if rejected, the installer continues to prompt);
3. An interactive prompt (with echo disabled; pressing Enter generates a random password; no prompt if an admin account already exists);
4. A randomly generated password when `--quiet` is set or stdin is not a terminal.

When the service starts for the first time, password precedence for creating the admin account is `GPUWORKS_ADMIN_PASSWORD` > the `initial-credentials` file > random generation. If you run `gpuworks serve` directly without install, you can set the initial password through the environment variable. The password ultimately used is written back to that file. `GPUWORKS_ADMIN_PASSWORD` is read only when creating the admin account. After the account it records changes its password (in the console or with `reset-password`), the server or the command tries to delete the file, whose password no longer works; a failure is only logged as a warning, so remove the file by hand then. A record for another account is left in place.

If `gpuworks.db` already exists in the data directory, the admin account is considered to exist: password processing is skipped, the database and accounts remain unchanged, and `--password` is ignored with a prompt to use `gpuworks reset-password` instead.

## Interactive install Prompts

When output is a terminal and `--quiet` is not set, install first prints a banner (a block-style version when the terminal locale is UTF-8; otherwise, plain ASCII), then prompts for each item. Press Enter to accept the default in parentheses:

| Prompt | New installation default | Existing installation default | When supplied on the command line |
|---|---|---|---|
| `install directory` | `/opt/gpuworks/server`; `~/gpuworks/server` on macOS | Same as on the left (`--dir` determines the directory) | `--dir` skips the prompt |
| `listen address` | Detected `<IP>:8800` | First console listen address in `server.yaml` | `--addr` skips the prompt |
| `start the service automatically` | `yes`; `no` on macOS | `no` if the original installation uses nohup; otherwise `yes`. On macOS, `yes` if the original installation has a launch daemon; otherwise `no` | `--autostart` or `--no-systemd` skips the prompt |
| `Admin password` (echo disabled, final step) | Random | No prompt if the database already has an admin account | No prompt if `--password` is supplied or `GPUWORKS_ADMIN_PASSWORD` is confirmed |

- Entering only a port number for the listen address preserves the default address and replaces only the port. Other input must use `IP:port`; otherwise, the prompt repeats.
- Answering `yes` to automatic startup is equivalent to `--autostart`, and `no` to `--no-systemd`. Only `yes`/`y`/`no`/`n` are accepted.
- When `--quiet` is set or stdin is not a terminal, no banner or prompts are shown, and all defaults are used. The final summary is still printed, including the administrator credentials.

## systemd Unit

The service unit reads the server configuration through `server.yaml`; it does not contain these configuration values or passwords:

- `ExecStart=<dir>/gpuworks serve --config <dir>/server-config/server.yaml` (Linux systemd with a non-root service user uses the isolated configuration path while `<dir>/server.yaml` remains a controlled relative symlink; `--service-user root`, nohup, and macOS use `<dir>/server.yaml` directly); nohup mode runs the same command line, with identical logging, data, and health check behavior.
- `User=` is the service account specified by `--service-user`; `Restart=always`, `RestartSec=3`, and `RestartPreventExitStatus=3` (exit status `3` marks an unrecoverable stop that systemd must not blindly restart); `TimeoutStopSec=30` allows ongoing model and image sync operations time to shut down gracefully; a control-plane cluster member on a storage tier slower than `slow-storage` has a longer one, scaled with the tier ([ADR 0112](../adr/0112-server-unit-kill-mode-mixed.md) decision 10).
- `KillMode=mixed`: `systemctl stop` sends SIGTERM to the server alone, which stops the child processes it started in its own order: it drains requests and stops plugins, a cluster member then withdraws from the cluster, and the database helper (on a cluster member or a single-member replica) stops last. Once the server has exited, or `TimeoutStopSec` runs out, systemd sends SIGKILL to whatever is left in the unit's cgroup, including the whole subtree delegated to the server. No child process outlives the server; it is just no longer signalled before the server has stopped it ([ADR 0112](../adr/0112-server-unit-kill-mode-mixed.md)). The agent unit uses `KillMode=process`, so that it does not kill the inference containers it started.
- `Delegate=yes` hands the unit's cgroup to the server, which moves itself into a `server` child cgroup of it and gives each plugin a cgroup with memory, CPU and process limits ([Extension points: trampoline](../dev/extensions.md#跳板gpuworks-plugin-exec)). Console upgrades leave the unit untouched; without delegation, the RSS watchdog bounds plugin memory.
- `LimitCORE=0`: disables core dumps for the service and its child processes (including the `gpuworks-dqlite` database helper) so a crash does not write in-memory credentials or the replicated database to a file core dump; only override `LimitCORE=` in a systemd drop-in together with `GPUWORKS_DQLITE_ALLOW_CORE=1` temporarily while investigating a crash (see [Configuration Reference](configuration.md#server-读取的变量)).
- When the unit is rewritten: the command-line `install` writes the unit; in systemd mode, every command-line `upgrade` rewrites it and runs `daemon-reload` before stopping the service, so that stop already follows the new unit. The rewrite uses the binary that runs `upgrade`, which is the installed, older release: the first command-line `upgrade` onto a release that changed the unit still writes the old unit, and the next command-line `upgrade` or `install` writes the new one. For example, while the unit has no `KillMode=mixed` yet, that stop still follows the default control-group. A console upgrade runs as the service account and does not rewrite the unit.
- The drop-in `/etc/systemd/system/gpuworks.service.d/host-identity.conf` (0644, written only in systemd mode by the command-line `gpuworks install` and `gpuworks upgrade`, removed by `uninstall`; the detached and launchd modes have none) copies the two files the kernel lets only root read to the service account before every start ([host identity](../dev/extensions.md#管理-server-的主机身份)):

  ```ini
  # Written by gpuworks install: copies the host identity files only root may read.
  [Service]
  Environment=GPUWORKS_HOST_IDENTITY_DIR=/run/gpuworks/host-identity.gpuworks.service
  ExecStartPre=-+/usr/bin/install -d -m 0755 -o root -g root /run/gpuworks
  ExecStartPre=-+/bin/rm -rf /run/gpuworks/host-identity.gpuworks.service
  ExecStartPre=-+/usr/bin/install -d -m 0755 -o root -g root /run/gpuworks/host-identity.gpuworks.service
  ExecStartPre=-+/usr/bin/install -m 0440 -o root -g gpuworks /sys/class/dmi/id/product_uuid /run/gpuworks/host-identity.gpuworks.service/product_uuid
  ExecStartPre=-+/usr/bin/install -m 0440 -o root -g gpuworks /sys/class/dmi/id/board_serial /run/gpuworks/host-identity.gpuworks.service/board_serial
  ```

  Permissions and security boundaries for this drop-in:

  - **Minimal privileged execution**: When the service account is root, the group is `root`. `+` runs each step as root and `-` lets the server start even if a step fails (for example on hardware without `board_serial`). Root runs only coreutils `install` and `rm` on fixed paths, never the server binary or anything writable by the service account ([ADR 0092](../adr/0092-host-identity-root-steps-run-system-tools.md)).
  - **Dedicated copy directory and read-only copies**: The copy directory `/run/gpuworks/host-identity.gpuworks.service` is dedicated to this unit (unit name rendered literally with no systemd specifiers) and passed via `Environment=`. The steps ensure `/run/gpuworks` is `root:root` `0755`, remove any existing entry at the unit's copy directory (removing only the symlink itself if symlinked, without affecting other units), recreate it as `root:root` `0755` (independent of `UMask=`), and copy each file as `root:gpuworks` `0440` so the service account can read but never modify, replace, or delete it.
  - **Trust verification and quoting**: The server reads the copies once at startup and reuses them for its entire lifetime, accepting only root-owned files not writable by group or others under directories meeting the same criteria (`host-identity.json` likewise), preventing stale files left under a prior owner of `/run/gpuworks` from being trusted. `/run` is a memory filesystem cleared at every boot. Group names with spaces or `%` are quoted under the same rules as `ExecStart`; names with `$` or line breaks are rejected.
  A console upgrade runs as the service account and does not write the drop-in, and the command-line `gpuworks upgrade` runs the hooks of the binary that is running. So a drop-in an earlier release installed (which runs the copy of the server binary beside it, `host-identity-exec`, as root, writing `/run/gpuworks/host-identity.json`) stays until this release or a later one runs the command-line `install` (a repeat install) or `upgrade` as root: the new drop-in then replaces the old one, and `host-identity-exec` is removed. Until then the server still fills the two values from `host-identity.json`. Every command-line upgrade rewrites `gpuworks.service` and runs `daemon-reload`, so that a new drop-in takes effect at the restart; a hand edit to the unit file is overwritten, so put your own changes in a drop-in of your own. Uninstall recognises the drop-ins the product writes: `host-identity.conf` in `gpuworks.service.d/` (and `license-host-identity.conf` in the enterprise edition) are removed once the unit is gone (edited or not, each listed in the plan), then an earlier release's `host-identity-exec`, and the directory once it is empty; any other `.conf` in that directory, or a drop-in in another systemd search path, is taken as an operator's own override, and uninstall refuses, listing each one, until it has been checked and removed ([ADR 0113](../adr/0113-uninstall-removes-product-drop-ins.md)); the copies in `/run/gpuworks/`, which only root and the service group can read, stay until a reboot clears them.
  After a downgrade to a release of the old drop-in's generation (root runs `host-identity-exec`), the old server reads only `/run/gpuworks/host-identity.json`, which the new drop-in left behind does not write, so the system UUID and the board serial are unknown, and the server runs as usual. Run the command-line `./gpuworks install` of that release once more as root, with the same `--dir` and `--service-user` as the original installation (a repeat install keeps the values of the existing `server.yaml`), to put its own drop-in back, then restart the service.
  When the two are unknown, check in this order. `ls -l /run/gpuworks/host-identity.gpuworks.service/` normally lists `product_uuid` (and `board_serial` on hardware that has one), each `root gpuworks` and `-r--r-----`. When the directory is missing or empty, check `ls -l /usr/bin/install /bin/rm` first: install the distribution's coreutils if one is missing, then run `systemctl restart gpuworks`. When both tools are there, check `systemctl cat gpuworks`: it should include `host-identity.conf` with the content above; if it does not, or that file still names `host-identity-exec`, run the command-line `install` once more as root. The journal rarely shows the cause: every step carries `-`, so a failure does not stop the start. The `Process:` lines of `systemctl status gpuworks` list each step's exit status, and a step that failed is recorded as failed and ignored (for example `status=1/FAILURE` for the step of a `board_serial` the hardware lacks); when the program itself is missing, older systemd records a failure too (`status=203/EXEC`), while newer versions (such as 255) skip the step and record `status=0/SUCCESS`, with no error in the journal, so go by the files in `/run/gpuworks/host-identity.gpuworks.service/`. A copy that appears only while the server runs is read after a restart of the service.

The unit is written only when root or usable `sudo` is available, `systemctl` exists, and `/run/systemd/system` actually exists (a container with systemctl installed but no systemd does not qualify). On macOS, the launchd plist below is written only with `--autostart` (or a `yes` answer to the prompt, or when reinstalling over an installation that has a launch daemon). Otherwise, installation uses a nohup background process with a PID file.

## launchd plist (macOS)

On macOS, the systemd unit's equivalent is the launch daemon `/Library/LaunchDaemons/ai.gpuworks.server.plist` in the system domain. It likewise points only to `server.yaml` and contains no settings or passwords:

- `ProgramArguments` matches the unit's `ExecStart`. `UserName` is the user who performs the installation (taken from `SUDO_USER` under `sudo`), rather than root, and no dedicated account is created. `--service-user` is ignored on macOS, with a warning if you explicitly specify a different account. The service runs as root only when root itself performs the installation.
- `RunAtLoad` + `KeepAlive`: starts at boot and restarts 3 seconds after exiting (`ThrottleInterval`), corresponding to the unit's `Restart=always`; `ExitTimeOut` of 30 seconds corresponds to `TimeoutStopSec`. `AbandonProcessGroup` is not set, so child processes exit with the server.
- The environment variable `GPUWORKS_LAUNCHD=1` tells the server that launchd manages it, enabling upgrades and restarts from the console (launchd starts it again after it exits).
- `StandardErrorPath` is `<dir>/logs/gpuworks-server.stderr.log`, which captures only output before server logging opens and runtime output during crashes.
  Normal logs go to the rotating `gpuworks-server.log`. If `gpuworks-server.stderr.log` exceeds the rotation size limit, it is cleared at startup.
- The installation tree belongs to the runtime user (`chown -R <user>:<primary-group>`); the user is not added to any group.

## Health Checks and Backups

- After starting the service, install and upgrade poll `/healthz` for up to 60 seconds. The probe uses the loopback address corresponding to the listen address (`127.0.0.1` for a wildcard address).
- In nohup mode, this wait ends early if the process has already exited. This mode has no supervisor: once the process left running at startup disappears, nothing can respond, so waiting for the full timeout only delays rollback (for example, if a new version exits immediately because a dynamic library is missing or it rejects a configuration setting). Both systemd units and launchd plists restart a crashed server, so the full 60 seconds allows retries and does not end early in those modes.
- Backups use `backups/<release_id>-<UTC_timestamp>.tar.gz` and contain, in order, the database (`data/gpuworks.db` including `-wal` / `-shm`; for a single-member replicated database, the whole `data/gpuworks.db.dqlite/` directory), `data/master.key`, `server.yaml`, the database helper `bin/gpuworks-dqlite` (when there is one beside the binary), and `bin/gpuworks` last. They exclude other data directory contents such as models and images, as well as lock files. `upgrade` runs the install hooks only after the snapshot, and a rollback puts the helper back with the binary; once a command-line rollback has put the snapshot back, the install history records `rolled_back`. The replica is copied only while no process holds `gpuworks.db.runtime.lock` and `gpuworks.db.dqlite.helper.lock`; in a console upgrade, the new version's first start adds it to the snapshot before it opens the database.
- Restore puts data back first and the binary last. A SQLite snapshot first deletes the old database's WAL/SHM files to prevent a write-ahead log produced by the new version from being replayed against the old schema, and writes no restore journal. A snapshot with a replica first writes the restore journal `data/.restore-in-progress`, extracts the snapshot's replica to `.gpuworks.db.dqlite.restore`, moves the current one to `.gpuworks.db.dqlite.replaced`, swaps it in, deletes any SQLite file beside it, and finally deletes the replaced replica and the journal. While the journal exists the store refuses to open the database, and the next start (or `upgrade`) finishes the restore from it.
- A build that registers stopped-service steps (the open-source build has none; see the amendment of [ADR 0093](../adr/0093-install-steps-with-the-service-stopped.md)):
  - `upgrade` asks the staged release for its stopped-service steps (`service-stopped-steps`). When they have work, the order is: staging (with the archive's `gpuworks-dqlite`), `check`, stopping the service, the snapshot, `check` again, writing `data/.gpuworks-pending-install.json` and removing `tmp/upgrade-pending.json`, putting the binary and the helper in place, `apply`, starting, probing. A failure after `apply` is not rolled back: the service stays stopped, and the error gives the snapshot's path and the new archive's `install --dir`; the step commands' output is in `logs/service-stopped-steps-<time>.log`.
  - `install` takes the upgrade lock, and removes the console upgrade marker the same way when it writes its record.
  - A build that serves the replicated database rolls back at once at the first start after a console upgrade that finds a SQLite main database: it restores the snapshot's `master.key`, `server.yaml` and binary, leaves the database and its `-wal` and `-shm` as they are, and records a rolled-back upgrade.
- Each installation and upgrade appends an audit line to `<data>/install-history.jsonl`: action, result, release, operator (taken from `SUDO_USER` under `sudo`), and time. Failures also include `previous_release_id` and the error. The file is created before the installation tree is handed to the service account, so it belongs to that account and a console upgrade, which the service account confirms itself, can append to it. Failing to write the audit line does not fail an installation or upgrade: a console upgrade is still confirmed, and the service log records a `console upgrade confirmed without an install history entry` warning.

## Logs and Rotation

The server writes to both stderr and `<dir>/logs/gpuworks-server.log`. Logs rotate at 10 MB and retain 20 rotations (adjustable through install's `--log-max-size` / `--log-keep`; when running `serve` directly, use `--log-file`, with an empty string to write only to stderr). Rotation is implemented natively and does not depend on logrotate. In systemd deployments, `journalctl -u gpuworks` shows the same output.

In launchd deployments, the file receiving stderr has no rotation mechanism. When the server detects that stderr is a regular file, it writes normal logs only to the rotating log file (see the previous section). If the log directory is not writable, it falls back to stderr without preventing startup.

When a write to the log file fails (for example, on a full disk), the file stops and records still go to stderr. The file is retried every 30 seconds; once that works, a `log file writes resumed` line comes first, carrying the number of records dropped (`dropped`), when writing stopped (`since`) and why (`err`), with no restart needed. The agent's log file behaves the same way.

When the server exits because of an error, such as an occupied listen address, it records the reason in the same log with `msg="server exited"`. In nohup mode, stderr points to `/dev/null`, so this log is the only place to see the reason.

## Agent Configuration File

This section covers the agent on a node, rather than the control plane. The agent's startup configuration is stored in only one place: `gpuworks-agent.conf` in the state directory (default: `/opt/gpuworks`; `~/gpuworks` on macOS). The file has permissions `0600` and contains the node token. Only `gpuworks-agent configure` writes it (called by the installation script; see [CLI](cli.md#gpuworks-agent-configure)), rewriting the entire file on every installation.

```
# gpuworks agent configuration, written by `gpuworks-agent configure`.
SERVER=https://gpuworks.example.com:8800
TOKEN=<node-token>
CONNECT_MODE=agent_dial
LISTEN=
RUNTIME_DRIVER=
MOUNT_ROOT=
UDOCKER_BUNDLE=
```

- Each line uses `KEY=value`. Values are read literally, without quoting, escaping, or variable expansion. Lines starting with `#` and blank lines are skipped; unknown keys are ignored, so files written by a newer installation script do not prevent older agents from starting.
- `SERVER` is populated only for `agent_dial` nodes; it is empty for `server_dial` nodes, which never connect to the server. `LISTEN` applies only to `server_dial` and defaults to `0.0.0.0:18800`.
- Every startup method runs only `gpuworks-agent run --state <state>`:

| Startup method | Command |
|---|---|
| systemd unit `gpuworks-agent.service` | `ExecStart=<dir>/gpuworks-agent run --state <state>`; the rest of the unit (`ExecStartPre`, `KillMode=process`, `Restart=always`, `RestartSec=3`) is independent of the configuration |
| nohup | `nohup <dir>/gpuworks-agent run --state <state>`; `<state>/agent-restart.sh` (`0700`) is a restart script for the same command; the PID is in `<state>/gpuworks-agent.pid` |
| launchd (macOS) | `ProgramArguments` is `<dir>/gpuworks-agent run --state <state>`, with plist permissions 0600 |
| Restart after a manual `gpuworks-agent upgrade` | `run --state <state>`; only older agents without a configuration file include the full set of arguments |

- The token therefore does not appear in `ps`, `systemctl cat gpuworks-agent`, the plist, or `agent-restart.sh`.
- To change the configuration, rerun installation (or `configure`), then restart the agent. For temporary overrides, use command-line flags or environment variables (see [`run`](cli.md#gpuworks-agent-run) for precedence).
- A missing file is not an error: older agent installations do not have it and continue to run from their own command-line arguments. Upgrading the binary does not change their startup method; they migrate to the file only after you rerun the installation script.
- `gpuworks-agent uninstall` also deletes this file.
- When the installation script, SSH wizard preflight checks, or out-of-band recovery need to identify the server or token associated with an agent on a host, they read this file (and read the older agent's command line only if the file is missing). For the design rationale, see [ADR 0051](../adr/0051-agent-launch-configuration-file.md).

<!-- translation-source-sha256: 79c5127eb69f9f1057bb34d2ed7802355cab37fbe8b5d7b1bc5cd02aa4bce0d4 # Control Plane Installation Layout -->

<!-- translation-source-sha256: 81aa1d8e680d1990ee0b0ac22653cff0d49bf6d712aa6ed313dd2025b4e5755b ## Defaults -->

<!-- translation-source-sha256: 0ce050e2daef99a99f8143809954bcce6e314412c06aa816c423b20e254b7611 ## Directory Layout -->

<!-- translation-source-sha256: 2d00378446cf130b98461a38afc4b4cd28c325eae5df5e4a1a1cd29239452eae ### Control Plane Installed in the Agent's Shared Root -->

<!-- translation-source-sha256: fa61c7cef132c966b6d789beeca1399345d4ce029504539cc2717e42eb012e7b ## Permission Model -->

<!-- translation-source-sha256: 74a7e7c11b70e8fcba73c531df06bb8602a4144acc9015724ae304fe6e7ec8f2 ## Credential Files -->

<!-- translation-source-sha256: 5bec77008dd27bc084c4d4d6c054df69acb034965d65899ae0cad17e979e11cc ## Interactive install Prompts -->

<!-- translation-source-sha256: 63c4dc379c22b6bc658cefe37957f77aa82b4cb89de58032cb510142dadd7ef2 ## systemd Unit -->

<!-- translation-source-sha256: 9e299898626f679ce3525b0c8b233af42dc19771fbd9992fa6e108fa99ed92e2 ## launchd plist (macOS) -->

<!-- translation-source-sha256: a9dc8d33098e5989232445929304f1d9ed017c08453cbcb18e2d971a43b0be12 ## Health Checks and Backups -->

<!-- translation-source-sha256: c669e1bc87948b3799b28d392546a6c210eb15272e40220e1eed4fa4613c1bf8 ## Logs and Rotation -->

<!-- translation-source-sha256: d8bd9f7b2259ad221d5a309b17db9227de9804409a8f53e4acbe5f514aa5c258 ## Agent Configuration File -->

<!-- translation-localized-code-block: c6b6ce89dbc52d72f93dd4fc6838fc3757140f088cac9a38a6807f68ea1c7460 dc38de6062766a1c0e2009c9e24ea258bc9dafc621568b0d8eb93dd6f5f596ff -->

<!-- translation-localized-code-block: 28bb28622a3ca50d75d36e6145158e5c40e155c65a2ce82dd2fa77da2c84fe2a 48e96f4465511b8f73b218b89aa8acb76be2376a57a62eb1d3ad7abf8de3fc9b -->

<!-- translation-localized-code-block: e5bc756de41ae0df1f3a995e0eeeda7941b57f8f61ba0551e92a28ea4957bacf 31ac350b6a1cf2e1038aea8a491d63fd5503c0f65cf3a089c55d10eebe2eda45 -->

<!-- translation-localized-code-block: 0a0c78856b3bcc2f70519eaf27daec112ac8a20c1388e0ac5809fef7c3958d06 5126a8bc98f3780a7a6b25daeaa58a61a8cacb4075ece9e6bf89f05f91ec4fd7 Translate explanatory node-token placeholder -->
