# Upgrades and Version Compatibility

This guide covers console, command-line, and offline upgrades, along with limitations and rollback methods when versions differ.

**When to use this guide**: You have a deployed GPUWorks cluster and need to update the control plane (server), connected nodes (agents), or handle a version mismatch between them. For a first deployment, see [Install and Upgrade the Control Plane](install-server.md). When upgrading a cluster, **upgrade the server first, then upgrade the agents**.

## Pre-Upgrade Checks

- Schedule a maintenance window. Upgrades briefly interrupt the console, gateway, and connections to the affected nodes. In-flight requests disconnect; inference containers on the nodes are usually retained.
- Where possible, wait for long operations such as model downloads, peer sync, and image sync to finish before upgrading.
- Confirm the load origin and access endpoint for evaluations. A server restart marks unfinished evaluations with server-generated load as failed. This recovery rule does not affect agent-generated load, but interruptions to the gateway, target node, or load-generating node can still affect evaluations.
- When upgrading the server, ensure that the control plane installation directory has enough space for backups. The upgrade automatically backs up the main database, configuration, master key, and binary. Not all other data is included; see [Backup Scope](../reference/install-layout.md#探活与备份).

## Upgrade the Server

> [!IMPORTANT]
> **Upgrade order**: Always **upgrade the server first, then the agents**. If an agent upgrade batch still holds active slots or queued nodes, the console blocks server upgrades so the target version does not shift mid-rollout.

Use the console or command line for an online upgrade. If the control plane cannot access the release source, use an offline package. Choose one of the following methods, then continue to [Upgrade the Agent](#升级-agent). If the server already runs the target version, check the agents directly.

### Upgrade Through the Console

Sign in to the console with an administrator account.

1. Open **Settings → Version & updates**, and check the current **Server** version.
2. Choose **release** or **nightly**. Switching channels checks the server and both catalogs. Installing a server version requires separate confirmation.
3. In the **Server** row, click **Select upgrade version**. The running channel lists the installed version and newer builds. Switching channels lists builds published in the selected channel. The drawer initially shows the five most recent entries. For a longer list, click **View all** to search by version or Git commit. Choose a published build, review the running version, target and restart impact, then confirm. Older indexes may list only one build. Each catalog has its own update and upload actions.
4. Wait for the selected version to respond. After five minutes the page checks every 15 seconds. You can also click **Recheck running version**. A confirmed rollback can be acknowledged. If Agents need attention, open **Compute Nodes** and verify their target against the running server.

If the page indicates that console upgrades are unsupported, follow its guidance or use the command-line method below.

### Upgrade Through the Command Line

Run commands in the control plane host's **actual installation directory**, using an account authorized to maintain the installation. On default Linux systemd installations, the installation directory and binary belong to `root:root` (`0755`), so run upgrades with `sudo` (for example `sudo ./gpuworks upgrade`). If the server is the main process of a container, first read [Container Limitations](install-server.md#在容器里运行); do not run upgrade commands inside the container.

1. Check for updates and verify the target installation and version:

   ```bash
   ./gpuworks upgrade --check
   ```

2. After confirming, run the upgrade and wait for it to complete:

   ```bash
   ./gpuworks upgrade
   ```

3. Access `/healthz` on the control plane and confirm that `version` matches the target. If the command reports an error, check the logs and actual version before deciding whether to retry or [roll back](#回滚).

To change the update channel, use an internal release site, or constrain the target version, set the [CLI Options](../reference/cli.md#gpuworks-upgrade) and use the same options for both checking and upgrading. To downgrade from a release channel or replace a local build, explicitly use `--force`. Before downgrading, check [Version Compatibility](#版本不一致时会怎样) below.

If an older installer created the installation with the directory owned by the service account (mode `2775`, whether in `/opt/gpuworks/server` or the shared root `/opt/gpuworks`), run the command-line upgrade as root (`sudo ./gpuworks upgrade`): without ever executing a service-account-writable binary as root, the upgrade first changes the install directory to `root:root` `00755`, isolates the configuration directory, and replaces the binary via a fresh root-owned inode before continuing. Without root privileges the command refuses and prints the exact repair command. Because the install directory is root-owned, the console update card on default Linux systemd installs shows the command-line upgrade command (`shared_root` for `/opt/gpuworks`, `not_writable` for other root-owned install directories). See [Installation Layout](../reference/install-layout.md#权限模型).

### Upgrade With an Offline Package

1. On a machine with internet access, download a release package matching the control plane OS and architecture, along with `SHA256SUMS` for the same version. Verify the package's SHA-256.
2. Choose an execution method:
   - **Console upload**: Under **Settings → Version & updates → Server**, click **Upload release** and select the verified release package.
   - **Command line**: Transfer the release package and checksum file to the control plane host. Verify them again, then enter the installation directory as described above. Replace the placeholder below with the package's absolute path, and first check the version inside the package:

     ```bash
     ./gpuworks upgrade --archive '<absolute-path-to-release-archive>' --check
     ```

     After confirming, run:

     ```bash
     ./gpuworks upgrade --archive '<absolute-path-to-release-archive>'
     ```

> [!CAUTION]
> **Console upload has no second confirmation**: selecting the file immediately begins upload, backup, and restart upgrade. Always verify the OS, architecture, and `SHA256SUMS` beforehand. Do not use `./gpuworks install` from the new package in place of `upgrade`, because that creates no upgrade backup and provides no automatic rollback.

3. Wait for service recovery, then verify in the console or at `/healthz` that the running version matches the target.

You do not need to extract the release package. For verification commands, see [Offline Package Verification](install-server.md#离线升级).

## Upgrade the Agent

Upgrading the control plane does not automatically update agents. Upgrades from the nodes page support Linux and macOS, and the installed version comes from the current server.

```mermaid
flowchart LR
    Start["Start bulk Agent upgrade"] --> Canary["1. Canary first\nUpgrade 1 node and verify"]
    Canary -->|Target version confirmed| Wave["2. Controlled concurrency\nMax 8 global slots / same-deployment mutex"]
    Wave --> Drain["3. Preference drain\nUp to 60s when other replicas are awake"]
    Drain --> Swap["4. In-place replace & restart Agent\n(inference containers usually stay up)"]
    Swap -->|Reconnects on target| OK["Marked succeeded"]
    Swap -->|Timeout| Unknown["Marked unknown outcome\n(5-min slot hold; Agent auto-rolls back)"]
    Unknown -->|2 consecutive unknowns| Pause["Batch auto-pauses\nInvestigate then resume remaining"]
```

**When you upgrade nodes used for multi-node inference and PD disaggregation by hand with the install script or the offline package, upgrade them one at a time, waiting for each node to come back online; through the console, the system never upgrades nodes that serve the same deployment together (see below).** A multi-node deployment node being offline for more than 2 minutes fails the entire current generation of instances.

### Upgrade Through the Console

Use an administrator account. The node must be online; older agents also need access to the server's download address.

1. Open **Compute Nodes**, select the nodes to update, and click **Upgrade selected Agents**. Selection is retained across pages; the toolbar shows the selected count and a clear action. The preview title gives the target version and its release type (with a line below it when the target is not a stable release) and states how many nodes will be upgraded and skipped. The table lists the upgradable nodes first with their current → target version, then the skipped nodes with the reason (already at target, offline, unsupported, or needing manual action).
2. Click **Upgrade N nodes** to start; no separate confirmation checkbox is needed. The Agent restarts during the upgrade: deployments with an available replica on another node are drained first (see below), and in-flight inference requests of the other deployments on that node are cut. Skipped nodes do not hold the batch back; their reasons are recorded in the upgrade details. A different version string may represent a downgrade; unidentifiable target builds such as `dev` cannot be used for bulk upgrades.
3. View total, processed, succeeded, failed, skipped, and unknown-outcome counts, and open per-node results. At most 8 nodes hold upgrade slots across the platform at once (those in flight, plus those whose outcome is unknown within 5 minutes of their timeout), and **Upgrade Agent** in node details shares these slots with batches. Each batch first upgrades one node only: once one of its nodes is confirmed on the target version, it upgrades several at once; when that first node fails, or is still unconfirmed at the transfer timeout plus the confirmation timeout (about 17 minutes by default), the next node goes first at once. Continuing a paused batch creates a new batch, which also upgrades one node first. Nodes that serve the same deployment are never upgraded together: while one of them holds a slot, the others wait in the queue for it to end, and the slot goes to the next queued node that is not held back. "Serve the same deployment" means the deployment has instance records on these nodes (in any state), or its deployment record stores these nodes (the node it was placed on, and the node list of a multi-node or PD deployment, also for a stopped or pending one). Where deployments and instances sit is read at most every 5 seconds, so an instance newly placed on a node in between counts only from the next read; at worst a new generation of instances fails to start on a node being upgraded and the platform retries it. A queued node says in the upgrade details what it waits for: the outcome of its own previous upgrade, the batch's first node, the node it serves a deployment with, or a free slot. While another batch still has queued nodes (a paused batch included) a new batch cannot be created and a single node cannot be upgraded; once only upgrades holding slots remain, a batch can be created and its nodes wait in the queue for a slot. Use **Recent Agent upgrades** in the toolbar to view history; progress records remain available after refreshing the page. The latest 20 completed runs are retained; runs with queued work or an outcome not yet settled are never pruned.
4. Success requires a new formal connection from the target agent version and a normal status report. A node whose transfer or reconnection times out is recorded as having an unknown outcome, and the batch **goes on** with the remaining nodes; nothing is left for an administrator to do. For 5 minutes after the timeout the node still holds its own slot, and the nodes that serve a deployment with it do not start yet; after that it no longer does. The other slots go on with the remaining nodes. The agent itself finishes or rolls back the upgrade within its confirmation window (a node that was off rolls back when it next starts), and only an online, confirmed agent is upgraded again. When the 2 most recently finished nodes of a batch both end with an unknown outcome the batch pauses and its details say why: that usually points at the target version or the network; check, then select **Continue with unfinished nodes**.
   The system settles an unknown outcome by itself, with nothing for an administrator to verify: the node reconnects on the target version, the agent reports a failure or a rollback, the node reconnects on its previous version and stays connected for 30 seconds (the upgrade did not take effect), the node stayed online on its previous version (settled as not having taken effect once the 5-minute hold has passed), or the node has been removed from the platform (once the confirmation deadline has passed). Deleting a node does not settle an upgrade still in progress early: after deleting a Kubernetes or Slurm node, or a forced deletion, the agent on the machine keeps running and joins again under a new identity.
5. **Stop remaining upgrades** cancels the nodes that have not started (queued, and still draining requests before their upgrade was sent); the up to 8 nodes already sent their upgrade remain under observation until they settle. Only upgrades holding slots (in progress, or an unknown outcome less than 5 minutes past its timeout), or a batch that still has nodes to upgrade, make the console reject a server upgrade, keeping the target stable; the refusal says how many hold slots, which one ends last, and at most how many minutes are left. A batch that was stopped, paused or interrupted does not hold the server upgrade.

For older agents that download their binary, the batch package remains pinned during the download. Older server-initiated agents that cannot receive an upgrade package over the connection require the manual procedure below.

Before upgrading, for each deployment on the node that has an awake replica on another online node at that moment, the gateway sends its new requests to those replicas first (shown as "Draining requests" in the progress), and the upgrade waits up to 60 seconds for that deployment's requests running on the node to finish before it is dispatched. This is a preference, not a refusal: a request the other replicas cannot take at the moment (they are full, cooling down after a failed connection, or cannot be reached) still goes to this node, and if the other replicas fall asleep, go offline or are removed during the wait, the deployment leaves the wait at once. So an upgrade never makes an awake model answer 503 or hold requests, nor answer busy because this node is passed over. After dispatch, the other replicas stay preferred while the binary transfers and the Agent restarts, until this upgrade ends (succeeded, failed or unknown outcome); a failed transfer ends the preference at once. So how long the node is passed over depends on the upgrade itself, not on the 60 seconds. If the node reconnects during the wait, the upgrade goes back to the queue and is judged again on the new connection; after this happens twice in a row, the next attempt is dispatched without waiting. If requests are still running after 60 seconds, the upgrade proceeds and the Agent restart interrupts them; while the upgrade is in progress the progress shows "The drain ran out of time with requests still running", once it ends the progress shows the final result instead, and the number of interrupted requests is in the server log. Deployments with no other available replica (a single replica, or other replicas all asleep or offline), multi-node inference deployments and PD-disaggregated deployments do not take part in the wait and, as before, lose their requests during the few seconds of the Agent restart, so upgrading still does not guarantee uninterrupted requests; verify workload recovery one node at a time for multi-node inference and PD disaggregation.

### Nodes of a Kubernetes Cluster

Nodes connected through a DaemonSet are upgraded in a batch like any other: the agent runs from `agent/gpuworks-agent` in the node's state directory (`/opt/gpuworks` by default), and an upgrade replaces that program in place, without changing the DaemonSet or reaching a registry, so private registries and offline clusters are covered too.

- A node the preview marks "State directory not executable" could not start from its state directory (for example, it is mounted noexec) and runs the program built into the image; the batch upgrade skips it. Check the state directory on the node, then delete the node's agent Pod to restart it.
- The image tag is the runtime version and rarely changes. When a release raises it, its release notes say so: after upgrading the server, apply the manifest once more (`kubectl apply` or "Apply to the cluster") and the DaemonSet moves to the new tag; when the cluster uses a private registry or an image imported offline, push the new tag to the registry or import it on each node first.
- A node that joins the cluster later first runs the image's own program and switches to the server's current agent before it registers; it needs no upgrade.

See [Connect a Kubernetes Cluster](connect-kubernetes.md).

### Nodes of a Slurm Cluster

Nodes connected through a cluster entry (an on-premises Slurm cluster, or an E-HPC cluster under a cloud account) are upgraded in batches like other nodes: the agent lives in the node's install directory (`/var/lib/gpuworks` by default), and the upgrade replaces that program in place.

- The health check script `check.sh` is independent of agent upgrades: each interval it only checks whether the agent service is there and installs it when it is not; a node that joins the cluster later first gets the server's current agent version.
- After a server upgrade the connect script itself (the logic of `check.sh`, how it edits `slurm.conf`) may have changed: to put the cluster on the new script, run the connect command again (or “Check and apply” for a cloud account's cluster), which is idempotent; before that you can run the check command (`-s -- --check`) to see what it would change, which changes nothing. When the script directory is not on shared storage, the connect command copies the new script to the nodes.
- Upgrading the server does not change `slurm.conf` and does not rerun the connect script.

See [Connect a Slurm Cluster](connect-slurm-nodes.md).

### Rerun the Installation Script on the Node

If you can sign in to the node, you can also rerun `/install.sh` to update the agent. Use this method if the node is offline or the old version does not support self-upgrade.

1. Retain the old binary, and verify the original node identity and connection configuration. **Reinstallation rewrites the configuration using the supplied parameters and has none of self-upgrade's automatic rollback.**
2. Follow the [Connection Guide](connect-nodes.md#升级) to rerun the installation script with the original connection parameters. Nodes using **Server-initiated connections** use an [Offline Package](connect-nodes.md#离线包).
3. Confirm that the node is back online and its version matches the server, then proceed to the next node.

`gpuworks-agent upgrade` is only for environments where you run the agent manually without a persistent agent service. For options, see the [CLI Reference](../reference/cli.md#gpuworks-agent-upgrade). It runs in the foreground and does not restart the original service. If an agent is already running with the same state directory, the command refuses to run. Nodes with server-initiated connections cannot use it to download upgrades.

## Verify the Results

- The control plane runs the target version, previously online nodes are back online, and upgraded agents match the server version.
- Call an existing model and confirm that it responds normally. In environments with no deployed models, check only versions and node status.

## What Happens When Versions Differ

The server and agent currently enforce no minimum release version check. **Being able to connect does not mean all features are compatible.** You can handle nodes individually during an upgrade, but all should use the target version when finished.

**Support window**: a release line is the `YY.M` part of a version. A version keeps compatibility only for its own release line and the two release lines before it (N-2, [ADR 0122](../adr/0122-compat-code-support-window.md)). This applies between server and agent, to installation shapes (service units, the agent's installation directory and configuration, the installer's directory layout), and to the starting point of an upgrade:

- For example, the server of the next release line supports agents of its own line, 26.12, and 26.11; from the line after that, 26.11 is no longer supported. Builds earlier than v26.11.0 are outside every version's support window.
- To upgrade from a version outside the window, first upgrade to a version inside it, then to the target version. The upgrader does not enforce this.
- A server or agent outside the window is not refused a connection, but the compatibility kept for it is removed with a later release line. After that, some failures it reports show only the English text without a code, some check results may show as skipped or failed, and some operations are refused with a prompt to upgrade.

With a **new server + old agent**, each feature uses the following conditions. If prompted to upgrade, update the relevant node first:

- **Web terminal**: The agent must declare host terminal capability; container terminals also require container terminal capability for the relevant runtime. Without the corresponding capability, the terminal cannot open and prompts that it is unsupported or that you must upgrade the agent.
- **Pull images and load images from URLs**: The agent must support the corresponding operation. Otherwise, pulling or loading fails with a prompt to upgrade the agent.
- **Register existing node model directories, preview local models, and import models from shared storage**: The agent must support `model.inspect_dir`. Otherwise, the request returns `AGENT_UPGRADE_REQUIRED`; upgrade the relevant node's agent first. Both ordinary and forced registration require this capability. Automatic shared-storage scanning remains available, but importing its results requires the agent upgrade. Deleting the files of a registered or imported model needs the same capability (on a shared storage, one writable node with it is enough); without it the request returns `AGENT_UPGRADE_REQUIRED` and neither the files nor the record change.
- **Download models from HTTP directories**: A parseable release version must be at least `1.0.0`. Older versions are rejected with `MODEL_SOURCE_REQUIRES_NEWER_AGENT`. Unparseable versions such as `dev` or bare commits are not rejected by this threshold; the actual download result still determines success.
- **Tokenizer file probing for evaluations**: If the agent does not support file checks, the recorded path is still tried. If loading fails, a tokenizer warning appears, and workloads that permit estimation continue in estimation mode.
- **dGPU**: The agent must report the required safety capabilities or partition probe results in the current format. Without the required report, dGPU is shown as unavailable with a prompt to upgrade the agent. Even after reporting, it must still pass the corresponding backend capability checks.

With an **old server + new agent**, new features may not be available. Avoid keeping this combination long term; upgrade the server first. New agents have removed `model.register_path`, so a server that still calls that RPC cannot register node model directories or import shared-storage models. During a rolling control-plane upgrade, finish upgrading all control-plane members before upgrading agents; pause these registration and import operations while versions are mixed, and pause deleting the files of registered or imported models too: an older server does not check again before deleting, and would remove a parent directory registered with force as a whole.

**Stop every member of a control-plane cluster before upgrading it to this release from an earlier one**: the manifest format members use to replicate key files changes in this release ([ADR 0148](../adr/0148-data-materials-degrade-trust-roots-close.md) decision 2), and members of the two versions cannot run together, so a rolling upgrade is not possible; stop them all, then start each on the new release. If a member does not come back, the manifest of the earlier format it left behind neither closes the other members nor gives their readiness proofs a negative result, and they keep and serve the trust-root files it lists; once that member is upgraded and publishes again, or is removed, the manifest is no longer used.

**A server or agent older than v26.11.0** is outside the support window ([ADR 0122](../adr/0122-compat-code-support-window.md)), and mixing it with the current release is not supported. The current server sends model file tasks with `path` or `rel_path` only, no longer with `target_path`, which only agents older than v26.11.0 read. The current agent checks the model name on an engine's port only against the `served_model_name` the server sends, and no longer parses `--served-model-name` out of the launch command; when the server gives no name (for example a `$variable` in the arguments, or a launch script the server cannot parse) it skips the check. Upgrade both sides to v26.11.0 or later first.

The node list shows **Agent version** by default. Users with a saved layout can enable it in column settings. An offline Agent shows its stored version with a **Last known version** badge. If it has never reported a version, it shows only a **Not reported** badge. Reconnecting updates the classification.

On **Compute nodes**, an eligible older Agent shows **Upgrade available**, a newer Agent shows **Pending alignment**, and unordered nightly or custom builds show **Different build**. Online Agents with a blocker such as a missing package appear under **Currently unavailable for upgrade**. Filter this group to see the reason. The notice at the top of the page gives the number of nodes whose Agent version differs from the server. An administrator selects **Upgrade all** to open the upgrade preview for every node; nothing starts before it is confirmed. **View these nodes** and **See why they cannot upgrade** filter the list to those nodes. The **Agent status** filter in the table toolbar does the same; select **All** to see the full list. **Dismiss this notice** hides the notice for this account and target version in the current browser.

After a successful console upgrade, including an uploaded offline release, **Version and updates** shows counts below the Server row if any online Agents fall into these groups. Select **View compute nodes** to open the list filtered to those nodes, and upgrade them all there or choose which nodes to maintain. If every Agent is offline or already current, the notice stays hidden. It lasts up to 30 minutes, and refreshing preserves the remaining time. Closing it, leaving the page, or confirming an empty or entirely up-to-date fleet ends it. After a CLI upgrade, open Compute nodes to review Agent versions. Use the same page after upgrading from an older console that did not yet offer this notice. The batch preview shows each eligible node’s current and target versions or build IDs and explains skipped offline or up-to-date nodes.

### Database Migrations and Core Version Markers

> [!CAUTION]
> **Database migrations only go forward; reverse migrations are unsupported.** To downgrade, you must restore a pre-upgrade backup snapshot as described in [Rollback](#回滚) rather than replacing the binary with an older release; running an older binary directly is either refused on startup or, on releases older than v26.12.0, breaks account permissions and tenant isolation. Restoring a snapshot loses data written after the snapshot.

Database migrations run automatically when the server starts; no separate command is needed. As security and multi-tenancy features evolve, the database records irreversible **core version markers** (once written, a marker is never deleted or lowered):

| Core version marker | When written & version | Older release behavior & refusal code | Notes |
|---|---|---|---|
| `tenancy` (v1) | Once accounts carry a tenant | Releases from v26.12.0 on that do not know it refuse to start with `PLUGIN_STATE_TOO_NEW` and roll back automatically; releases older than v26.12.0 start, but creating accounts, connector account creation, and linking external identities fail | Restore a pre-upgrade snapshot to downgrade |
| `tenancy` (v2) | Once a second tenant has existed | Releases older than v26.12.0 (or nightly builds before 2026-11-26) are always refused before stopping the service (`SERVER_RELEASE_TOO_OLD_FOR_DATA`, params `release`, `needs`, `marker`, `version`), across `--force`, `--check`, console selection, and uploaded packages | Prevents older builds from serving multi-tenant accounts as one tenant; a single-member replicated DB cannot be read while running, so stop the service first |
| `account_states` (v1) | Once accounts can be locked ([ADR 0100](../adr/0100-account-and-tenant-states.md) decision 9) | Releases from v26.12.0 on that do not know it refuse to start with `PLUGIN_STATE_TOO_NEW`; releases older than v26.12.0 read no marker and let locked accounts sign in again | Never removed even if no account remains locked |
| `account_states` (v2) | Once tenants can be disabled (migration 318) | Releases that know only v1 refuse to start with `PLUGIN_STATE_TOO_NEW`, preventing disabled tenants' accounts from signing in or starting new work | Written on every database, whether or not a tenant was ever disabled |
| `mfa` (v1) | Once accounts can enroll a second factor (migration 319, [ADR 0143](../adr/0143-multi-factor-sign-in.md)) | Releases that do not know it refuse to start with `PLUGIN_STATE_TOO_NEW`; releases older than v26.12.0 read no marker and let enrolled accounts sign in with password alone | Written on every database regardless of enrollment, and never removed |
| `metering` (v1) | Once metering facts are recorded ([ADR 0103](../adr/0103-metering-facts.md) decision 7) | Releases from v26.12.0 on that do not know it refuse to start with `PLUGIN_STATE_TOO_NEW`; releases older than v26.12.0 read no marker and add tokens to metering hours already closed | Written on every database, and never removed |
| `audit` (v1) | Once a build with a compiled module that keeps audit events has opened the database (migration 340, [ADR 0104](../adr/0104-audit-events.md) decision 1) | Builds that know it but record no audit events refuse to start with `AUDIT_REQUIRED` (params `marker`, `stored_version`); releases from v26.12.0 on that do not know it refuse to start with `PLUGIN_STATE_TOO_NEW`; releases older than v26.12.0 are refused before stopping the service with `SERVER_RELEASE_TOO_OLD_FOR_DATA`, however many tenants there are | Prevents writes that go unrecorded; a build without such a module never writes it, and once written it is never removed |
{.full-width}

Diagnostics and auxiliary database compatibility rules:

- **Identifying the refusal cause**: The refused release writes a `msg="server exited"` line to the server log with the code and parameters (`code=PLUGIN_STATE_TOO_NEW params.marker=tenancy params.needs=<release to run>`). On v26.12.0 and earlier that line has only the English text; run the read-only `gpuworks plugin compat` on that release to list the markers and parameters (see the [CLI Reference](../reference/cli.md)).
- **Offline maintenance commands perform the same check**: `gpuworks migrate`, `reset-password`, `plugin` subcommands, and support bundles run the same core version marker check when opening the database; an unknown marker is refused with `PLUGIN_STATE_TOO_NEW`, and a database that keeps audit events with `AUDIT_REQUIRED` when the build records none, without making changes (except the read-only `gpuworks plugin compat`).
- **Observability (`ux.db`) and statistics (`stats.db`) databases**: Neither is included in upgrade backups; handle them separately during [Rollback](#回滚) if incompatible with the older release.
  - Each records the main database's `tenancy` marker version it was written under. If the main database is restored to a snapshot from before that version, the server refuses to start with `DATA_FILE_AHEAD_OF_DATABASE` (parameters `file`, `version`, and `database_version`) so the restored database cannot reuse IDs belonging to another tenant.
  - Restoring a snapshot from after the second tenant was created keeps both sides on the same version and starts normally. On every startup, before recording requests or issuing IDs, the server reads the highest deployment, API key, and account IDs used in those two stores and raises the main database's next IDs above them automatically.
  - While only the default tenant exists, both stores retain their schema versions and earlier releases open them; once a second tenant has been created, their schema versions increase and earlier releases refuse them.

After upgrading to a release that records metering facts ([ADR 0103](../adr/0103-metering-facts.md)), three things change even without any extension: every server process commits one write transaction to the main database each minute, also when there are no requests, to state which hours it has finished writing; card time is recorded a second time in the main database, even when the data retention settings switch card time statistics off, and is included in upgrade backups; and the database carries the core version marker `metering` (see the table above), so an older release that does not know it (for example after `gpuworks upgrade --force`) refuses to start, `upgrade` rolls back automatically after the health probe fails, and to downgrade you restore the pre-upgrade snapshot as described in [Rollback](#回滚). For now the metered card time and the metering periods in the main database are not managed by the data retention settings yet and keep growing over time (one row per deployment and card model each hour).

## If Problems Occur

| Symptom | Action |
|---|---|
| The page reports an upgrade timeout | First check the actual running version, online status, and logs. The server page waits 5 minutes; the agent page waits 2 minutes. A page timeout does not mean the upgrade failed or rolled back. For the control plane, follow [Installation Troubleshooting](install-server.md#排查); for a node, check `agent.log` |
| The upgrade reports an error, the service does not recover, or the new version behaves abnormally | Check the error and logs, then follow the rollback instructions below. Do not judge recovery success solely by a “rolled back” message |
| After an upgrade or a rollback, the management server's system UUID and board serial are unknown to plugins or in support bundles | The server runs as usual; root only failed to copy the two to the service account. Check in the order given in [Control plane installation layout](../reference/install-layout.md#systemd-单元): the usual causes are a host without `/usr/bin/install`, or an old release after a downgrade that cannot read the new drop-in's copies (see step 7 of the rollback below) |

### Rollback

> [!CAUTION]
> **Restoring a snapshot loses all data written after the snapshot**, and neither `ux.db` nor `stats.db` is included in upgrade backups. Use rollback only when the service does not recover after a failed upgrade or the new release has critical issues, and confirm the server process has fully exited before modifying database files.

<details>
<summary>Restore the control plane to a pre-upgrade snapshot</summary>

Run the following commands in the actual installation directory on the control plane host, using an account authorized to maintain the installation. If the server is the main process of a container, first read [Container Limitations](install-server.md#在容器里运行); do not run the stop or restart commands below inside the container.

1. Run `./gpuworks stop` and confirm that the server has exited. If the binary cannot run or the old version does not support `stop`, stop the service using its original service manager. Do not modify the database until you confirm that the server has exited.
2. Select a backup for the target old version from `backups/` in the installation directory and extract it into a temporary directory. Confirm that the backup belongs to this installation, and use its `server.yaml` to verify the actual data directory.
3. Remove the current `gpuworks.db-wal` and `gpuworks.db-shm` from the actual data directory. Restore the backup's `data/` members to the data directory, restore `bin/gpuworks` as `gpuworks` in the installation directory, and restore `server.yaml` to the installation directory. Preserve executable permissions and ensure that the original service account can read and write the restored files.
4. **Handle the observability database only if the old version does not support the existing `ux.db`.** If the logs show `uxstore: file schema version N is newer than M`, or the server refuses to start with `DATA_FILE_AHEAD_OF_DATABASE` (`file` is `ux.db`), with the service stopped, move `ux.db` and any existing `ux.db-wal` and `ux.db-shm` from the actual data directory to a separate directory for safekeeping. They are not included in upgrade backups, and automatic rollback does not handle them. The old version creates a new empty observability database, which does not display the original request observations. If compatible, leave them in place.
5. **Handle the statistics database only if the old version does not support the existing `stats.db`.** If the logs show `stats.db was written by a newer release (schema N, this release reads M)` (the old version refuses to start), or the server refuses to start with `DATA_FILE_AHEAD_OF_DATABASE` (`file` is `stats.db`), then with the service stopped, move `stats.db` and any existing `stats.db-wal` and `stats.db-shm` from the actual data directory to a separate directory for safekeeping. They are not included in upgrade backups, and automatic rollback does not handle them: once the new version has upgraded the statistics database, the old version an automatic rollback restores does not start either, and needs this step before it is started. The old version creates a new empty statistics database: the GPU utilization and card time history in Usage analytics, and the history older than 24 hours in [Scheduling analysis](scheduling-center.md), are not displayed in it; service quality in Usage analytics is filled in again for the days `ux.db` still holds; token usage per token lives in the main database and is restored with the backup. Rolling back after an upgrade from 26.11 to 26.12 is such a case, as is rolling back once a second tenant has been created. If compatible, leave them in place.
6. Run `./gpuworks restart` and check that `version` at `/healthz` matches the target old version. Sign in to the console and confirm that nodes are online and model responses have recovered.
7. **Only in systemd mode, when the old version's host identity drop-in is of the generation where root runs `host-identity-exec`.** The old server reads only `/run/gpuworks/host-identity.json`, which the new drop-in left behind does not write, so the system UUID and the board serial are unknown; the service itself is unaffected. Run `./gpuworks install` once as root, with the same `--dir` and `--service-user` as the original installation (it keeps the values of the existing `server.yaml`), to put the old version's own drop-in back, then run `./gpuworks restart` ([Control plane installation layout](../reference/install-layout.md#systemd-单元)).

</details>

<details>
<summary>Agent automatic rollback and manual rollback</summary>

- A failure during download or verification retains the old binary. It attempts to restore the old version if the new process remains unregistered for more than 6 minutes, or when the fourth start begins after the first three starts failed to register. Crash restarts depend on a service manager such as systemd or launchd; temporary server unreachability can also trigger rollback. After recovery, check the node's failure reason, resolve it, and retry.
- Automatic rollback stops once the new version successfully registers. For a manual rollback, stop the agent on that node, restore the retained `<bin>.old` as the original binary, and start it using the original service method. Verify its version, online status, and model responses.

</details>

## Import an Inference Template From Another Channel

You can reuse a model spec from another release channel without changing the platform’s update channel.

If the management node can reach the release source, open **Inference templates → My Templates** or **Built-in Catalog** and choose **Import Templates → Online templates**. Select Release or Nightly and search by model, spec or engine. Choose **Details** to check the image, hardware requirements, API, monitoring, assets and documentation, then choose **Import**. Only the chosen user spec and its dependencies are added, and the platform keeps its update channel. Deployment details record the channel and version used at creation.

Opening **Online templates** can contact the release source even when automatic update checks are off. Each channel's index is cached for one hour. After an index, download or parsing failure, wait five minutes before retrying. If the catalog changed during import, reload it and review the spec again.

If the release source is out of reach, open the model details in the source installation and choose **Export template** to download a package containing all specs or a single spec. If names overlap, select by source. The package includes configurations, documentation, assets and component model metadata.

In the target installation, an administrator can open **Inference Templates → My Templates** or **Built-in Catalog**, choose **Import Templates → Import local template**, and upload the `.gpuworks-catalog.tar.gz` package or a YAML file.

For a signed original from the marketplace, choose **Import offline package**. When marketplace access is enabled, you can also choose **Import from a marketplace link**, paste the import link and check the exact release. Prepare runtime images and model weights separately and check the node and GPU memory requirements before deploying.

For options and backup layout, see the [CLI Reference](../reference/cli.md#gpuworks-upgrade) and [Installation Layout](../reference/install-layout.md). For the connection mechanism, see [Architecture](../explanation/architecture.md#连接与流).

<!-- translation-source-sha256: de2240a874585c961e840533e91144c4d6f6039756425b0f0dd21e7418ef79ae # Upgrades and Version Compatibility -->

<!-- translation-source-sha256: 8cd0f224807fa6819be174b85d72455d526c1394a3c2701f29e2107922d2b2d7 ## Pre-Upgrade Checks -->

<!-- translation-source-sha256: 9217dd8a2a748c2bff60f62d9d98aaf57c5f7a068c8737e4150e32f67d94ff54 ## Upgrade the Server -->

<!-- translation-source-sha256: 96c845eb42de685c28ce3bc5de13b6212c5866b95f21776d7805b05883cc5412 ### Upgrade Through the Console -->

<!-- translation-source-sha256: 339c018c525132db23cdfb29328c0c103b3cb202a0187f2e9111b00f81705053 ### Upgrade Through the Command Line -->

<!-- translation-source-sha256: cf3b0d7c8b8d5435c83c056e86c28c334ef81e6ced530832cebe8414dc9020ac ### Upgrade With an Offline Package -->

<!-- translation-source-sha256: de835c2f3eba95307ebc29da8019517b44c037ba94828788320b79e96c70a7dd ## Upgrade the Agent -->

<!-- translation-source-sha256: 708e4d867256804234fdd7c46dbcc4324b82c0c8045f232206a13a2c65e4b8b3 ### Upgrade Through the Console -->

<!-- translation-source-sha256: 568d3ff0ac17a9ed890209d30fdc8e9f9f32eeb426f71fc62a24fbf71f9c94da ### Nodes of a Kubernetes Cluster -->

<!-- translation-source-sha256: 0edcca9f1f69dc90201e8fe0fd9766b1cfe3ebfabd1411daac65883c83463959 ### Nodes of a Slurm Cluster -->

<!-- translation-source-sha256: 055276d2e625869088ff0f0825c15cbdbb8030295aabe009de531bd40f76917e ### Rerun the Installation Script on the Node -->

<!-- translation-source-sha256: b5ab0107e2535151e567e4efbd1b31c757bffd26351231b62c5b96cf27896339 ## Verify the Results -->

<!-- translation-source-sha256: d50c098e8bd86b2f810ce3af5bb83c9ae3544718dab1e2e892996bc37ce51aa8 ## What Happens When Versions Differ -->

<!-- translation-source-sha256: 81f80ac4778abf55d19074c8e60be3da264cd30f02b758ff07e7dfeb74949a49 ### Database Migrations and Core Version Markers -->

<!-- translation-source-sha256: 570412a6e5299ba41f2cb3d2e18c0acfc3e666baa9aeb579b840a82bf7f397d7 ## If Problems Occur -->

<!-- translation-source-sha256: 7c03f26b70c06db46693728108f4bcbd28a32584f98a42db728a005751222e07 ### Rollback -->

<!-- translation-source-sha256: 474c51073c99722bc8e43e4dccd9720cf3e2cae8f7df759a9eeb51b3a808395f ## Import an Inference Template From Another Channel -->

<!-- translation-localized-code-block: 3922c94b253dd971ff8ee6ae0ddcc7cfd4f7c28127fe2cdc7a322efe51808c1c 4afd6537a965876c65d49343fb5e1f684063bc8ac4f4c50eda0eac4ed077140b Translate descriptive Chinese placeholders, preserving quotes, command flags, API fields, and actual paths. -->

<!-- translation-localized-code-block: a55f0c19bcc94075a6148de522ad5e9559f13d4ecac8b070a5d0483f303608ab 853eb242efd6c57c33a48c52b2dee9bb32684441a0c5dd7ebbe8746ce3a92f39 Translate descriptive Chinese placeholders, preserving quotes, command flags, API fields, and actual paths. -->

<!-- translation-localized-code-block: b2c1048706bee5d32e153e9ef36e3ce7b42189bca090523e1ed7c1b50d88da6c f3acaa01db464cba6c9dfff4136dad43ac4309fa6a45a601adc0e28bc3fec61c -->
