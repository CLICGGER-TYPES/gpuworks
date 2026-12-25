# Use Storage: Local Directories, NFS, and NFS With Local Cache

This guide explains how to add model storage, import an existing model library, select storage for a deployment, and manage local caches.

Prepare the paths before adding storage. Before a trial mount, scan, or deployment, connect an [online node](connect-nodes.md) that can access the storage. Existing model directories must be readable by the agent, and download or copy destinations must be writable. Adding, editing, scanning and importing, and cleaning up storage require administrator permissions. Choose the storage type based on where files reside and how they are read:

Storage paths and cache directories can be any absolute path; they do not need to be within `storage_probe_roots` in `server.yaml`. A path cannot be `/` or contain `.` or `..` segments or control characters, and cannot be under a denied directory. By default, `/etc`, `/proc`, `/sys`, `/dev`, `/boot`, `/bin`, `/sbin`, `/lib`, `/lib64`, `/usr`, `/run`, `/var/run`, `/var/lib/docker`, `/var/lib/containerd`, and their subdirectories are denied. A host administrator replaces the whole denied list with `storage_denied_paths` in `server.yaml`; it takes effect after a server restart and cannot be changed through the management API or the settings page. See the [configuration reference](../reference/configuration.md#server-配置文件-serveryaml). When a node mounts or probes storage, the path must also be a canonical directory that does not lead elsewhere through symbolic links. Creation, editing, or a trial mount that breaks these rules is rejected: a malformed path with `STORAGE_PATH_INVALID`, a path under a denied directory with `STORAGE_PATH_DENIED`, both naming the refused path; when a saved path later falls under a denied directory, edits that leave the path unchanged can still be saved.

| Type | Where model files reside | How nodes read them | Suitable for |
|---|---|---|---|
| Local storage | A separate directory on each node | Direct reads; each node has its own copy | Small node counts or no dependency on network storage |
| NFS | An NFS export mounted by the agent | Direct reads after mounting; all nodes share one copy | Fast links, many models, and small local disks |
| NFS with local cache | An NFS export | Copy to the node's cache directory first, then read from the cache | Slow links, long-running services, and workloads that must tolerate NFS disconnections |
| Mounted shared directory | A directory already mounted on the node (CephFS, Lustre, or an NFS mount you manage) | Direct reads; the agent does not mount it | Non-root agents or shared file systems other than NFS |

![Storage management page](../assets/screenshots/en/storage.png)

> [!WARNING]
> **Do not point local storage at a shared filesystem**: If a local storage path resides on NFS/NAS/CephFS, the Storage list flags it with an orange exclamation mark—because local storage is tracked per node, deleting a model on one node deletes the copy for every node. Register shared filesystems as **NFS**, **NFS with local cache**, or **Mounted shared directory**.

A new platform installation includes local storage named `default`, with `/opt/gpuworks/models` as its default directory. You can rename it, change its path, or delete it.

A local storage is managed as one copy per node. When a node checks a local storage it also looks at the filesystem its directory is on: on a shared filesystem (NFS, CIFS, FUSE, Ceph, Lustre, GPFS, BeeGFS), such as an Alibaba Cloud E-HPC node's `/opt` on the cluster's NAS, several nodes read and write the same files, and deleting a model on one node deletes it for all. The storage list shows an orange exclamation mark beside the storage's name, whose hover text says on how many nodes this was found and suggests adding it as NFS or a shared directory; on the **Nodes** tab of the storage details those nodes carry the same mark beside their names, whose hover text gives the filesystem type (such as `nfs4`). The storage stays usable; move the directory to a local disk, or register the shared storage as a **Mounted shared directory** instead, and the mark goes away.

To add other local storage or a **Mounted shared directory**, choose the corresponding type under **Storage → Add storage**, then enter the directory and applicable nodes. You can save local storage directly. For a **Mounted shared directory**, first click **Trial mount**, confirm that the directory is readable and the trial succeeds, and then save. After saving, check availability on the nodes. You maintain mounts for pre-mounted directories; the agent neither mounts nor unmounts them. When the directory itself does not exist yet (a new models directory on a cluster's NAS, for example), the trial mount judges its nearest existing parent, which must be on the share (a mount point, or on a network or FUSE filesystem), and the agent creates the directory once the storage is in use; a parent on the local disk means the share is not mounted, so the trial fails and nothing is created, keeping models off the local disk.

Local storage requires a directory. **NFS with local cache** uses `/opt/gpuworks/cache/<storage-name>` when no cache directory is specified. When a non-root agent first connects, the default local storage records a `models` path under its writable state directory for that agent. You can view and change this path in the storage details and edit page; it is not automatically overwritten afterward. If a node reports that its directory is unavailable, set a directory for that node under the storage's **Applies to** settings. You can also override individual nodes when all nodes are selected. Directories do not change with the agent's installation location, and upgrades from older versions retain the locations previously used by each node. See [ADR 0034](../adr/0034-model-files-belong-to-storages.md) for the design.

## Add NFS Storage

For agent-managed NFS mounts, the agent on the node must run as root, have an NFS client installed (`nfs-common` or `nfs-utils`), and be able to reach the export address. For non-root agents or mounts you manage yourself, use a **Mounted shared directory**, or select **Use an existing NFS mount** for the corresponding nodes.

1. Open the **Storage** page, click **Add storage**, and select **NFS** or **NFS with local cache**.
2. Enter the export address (`host:/path`). The default mount point is `/mnt/gpuworks/<storage-name>` and is the same on all nodes. The default mount options are `rw,noatime`.
   The kernel negotiates the remaining options; only allow-listed options are accepted.
3. Choose which nodes use this storage: all nodes, by label (new nodes with the label mount it automatically), or one by one. When selecting nodes one by one, you can set a different mount point for a node,
   or select **Use an existing NFS mount** so the agent neither mounts nor unmounts it. For **NFS with local cache**, also fill in the **Cache configuration**: cache directory, default per-node limit, and node overrides. Then review the confirmation page. The limit is unlimited by default; it is neither a disk reservation nor a cluster-wide quota.
4. Click **Trial mount** and check the read and write results. For agent-managed mounts, the agent first checks the mount point, creating and unmounting nothing, with the same refusals the real mount makes before it mounts: a mount point that already holds another export fails with `source_mismatch`; for an agent running in a Pod, a mount point outside the directories it shares with its node, or one the node already has a mount on that the agent cannot see, fails with `not_shared_with_node`; then it temporarily mounts the storage on one node, reads the root directory, tests writing under `.gpuworks/`, and then unmounts it. With **Use an existing NFS mount**, it checks the existing directory directly. If it fails, check the client, network, permissions, or export path according to the reason. A successful trial on one node does not mean all nodes can use the storage.
5. After saving, check **N/M online nodes ready** on the storage card, and inspect and address any nodes with problems. Nodes needed for deployment should be ready.

If the trial mount succeeds but writing fails (for example, because of `root_squash`), the storage is saved as **Read-only (disabled)**:
you can scan and import models and deploy from it, but you cannot download into it or delete from it.

Changing the mount options affects only nodes that mount the storage afterwards; nodes that already have it mounted keep the options they mounted with and stay available. The **Nodes** tab of the storage details marks such a node by its name, and its **Mount options** row says which options the node mounted with and which ones the storage has now (check `mount_options` is `warn`, code `STORAGE_MOUNT_OPTIONS_OUTDATED`). When the node is offline, has not mounted the storage yet, or holds a mount this agent did not make with known options (mounted by hand or by an older agent), that row says why the options cannot be compared; local storage, mounted shared directories and nodes that **Use an existing NFS mount** have no such check.

To give a node that already has the storage mounted the new options, an administrator clicks **Remount** in that row. The node first mounts the export with the new options in a scratch directory; only if that works does it take the old mount off, mount it with the new options and report at once. The server decides when the button can be clicked:

- the options are outdated, or the node did not report the options it mounted with (a remount makes such a node comparable);
- the node is online and its agent can remount (upgrade an older agent first);
- no running instance on the node reads the storage.

When a download, copy or transfer between nodes still uses the storage, the node refuses and says why, and the old mount is left alone. Instances and transfers that start during a remount wait for it (at most four mount timeouts, 80 seconds by default); one that waits longer fails with `STORAGE_REMOUNTING` and is retried. Downloads and copies do not wait: they queue (the model file shows as pending, noting that the storage is being remounted) and go on once the remount ends. If the trial mount or the unmount fails, the old mount stays usable; if the new mount fails after the old one came off, the storage shows as failed on that node and every storage check retries it with the new options, never the old ones. Only an administrator starts a remount; the platform never remounts by itself.

## Import an Existing Model Library

If the NFS already contains models organized as `<organization>/<repository>/`:

1. Click **Scan and import** on the storage card. A node with a working mount traverses the directories (up to 4 levels deep by default), parses common formats and manifests, and lists model entries. After finding a model, it still checks subdirectories to avoid missing other entries within the repository.
2. Check the model format, task type, identity basis, and reasons for any problems. Select only complete, importable model entries; components and adapters cannot serve as base models. Add missing shards, repair corrupted metadata, or reorganize directories that are too deep or contain multiple models, then scan again.
3. Select the entries and click **Import selected**. The platform checks the directories again, matches existing registrations, or creates new records. Importing only registers files; it neither writes files to the storage nor moves directories.
4. On the **Models** page, confirm each model's identity, storage, and availability, then select a matching inference template. Recognition as a model entry only confirms that its directory structure meets the rules; it does not guarantee support by every engine.

Scan again after the library changes. New directories are marked **New**; imported directories that disappear are marked missing and blocked from new starts. Full recognition requires a newer agent. Older agents use a compatible method of reading text metadata.

### Recognized Formats, Task Types, and Import Boundaries

#### Check Formats and File Completeness

- Recognized formats include Transformers safetensors/bin (including indexed shards), Sentence Transformers, Diffusers pipelines, ModelScope standard configurations and weights, native Mistral format, and GGUF.
- For native Wan2.2-T2V-A14B, select the root containing both denoising experts, text encoder, VAE, and tokenizer. The high- and low-noise experts belong to that model.
- ONNX currently requires `config.json` and `model.onnx` in the same directory. SavedModel requires `saved_model.pb` and `variables/variables.index`.
- GGUF distinguishes models from mmproj/controlvector components and groups shards that use standard names. Different quantizations in separate subdirectories are listed separately. Multiple independent models in one directory prompt you to import from separate directories; they are not combined into one model.

  Without an association manifest, runtime dependencies between root-directory components and quantized entries are not inferred automatically.

Independent subdirectories within a repository are registered as local models using their actual relative paths. They are not automatically associated with subdirectory artifacts from remote downloads that retain the repository hierarchy. Pipeline components such as `audio_vae` and encoders are not listed as standalone models.

Composite models are checked against each component's file requirements:

- For Sentence Transformers, Transformer and Dense components require configuration and weight checks; Pooling and LogitScore require only configuration checks; Normalize does not require a separate directory.
- For Diffusers, model components require configuration, weights, and indexed shards; schedulers require configuration; common CLIP/T5 tokenizers require vocabulary files.

#### Check Tasks and API Capabilities

API capabilities for new models come from structured task declarations: `text-ranking` maps to rerank, while `feature-extraction` and `sentence-similarity` map to embeddings. Model cards support a single task or a task list. ModelScope's `configuration.json` and Sentence Transformers modules also provide task evidence.

When determining tasks, note the following precedence and outcomes:

- Declarations take precedence over the underlying architecture. Directory names and descriptive prose are not used as type rules. Source precedence follows AIOS: explicit model card declarations come first; task-specific modules and model card tags take precedence over ModelScope's generic task configuration; the underlying architecture is used only as a fallback.
- Conflicting evidence at the same priority leaves capabilities empty and displays the reason. Unknown types no longer default to chat.
- Local directory registration uses the same parser. Existing models retain their API capabilities; rescanning, reimporting, and refreshing do not automatically rewrite old records. This release does not add a way to manually override recognition rules.

#### Determine Why an Entry Cannot Be Imported

Both single-model registration and scan-and-import reject confirmed component directories, directories containing multiple models, and recognized entries whose files are missing or cannot be verified. Both paths require metadata to identify exactly one complete model entry in the selected directory; parent directories, non-model directories, and unknown layouts are rejected.

Do not treat an entry as verified complete when either of these messages appears:

- **Component file layout could not be verified**: unknown custom components are not marked complete just because their directories exist. Current weight checks cover standard default filenames and shards; layouts that require extra variant parameters are not inferred automatically.
- **Recognition is incomplete**: the read limit was reached. This is not evidence of corrupted files or missing shards. Large weight indexes are parsed in chunks, retaining only referenced shard paths; GGUF supports reading larger tokenizer metadata.

## Select Storage for a Deployment

The **Model weights** section of the deployment form lists storage options. A deployment does not select where to acquire files; nodes decide according to [pull settings](configure-pull-settings.md):

- **Already on storage X**: one option for each storage that already contains this model and is accessible to the target node. The local storage option replaces the previous **Already present locally** option.
  NFS shows **Read directly**; NFS with local cache shows how much must be cached first. If the mount is unavailable on the target node, the option is disabled and the reason is shown.
- **Save to**: the storage where the node saves a model it needs to acquire, whether by copying within a sync group or downloading. The default storage is preselected; copies are saved only to local storage.

The selected storage only determines where files are saved when acquisition is needed; it does not bind the deployment to that storage. Each node's replica subsequently reads the copy it can access:

```mermaid
flowchart TB
    Start["Replica starts: locate model weights"] --> S1{"Present on local disk?\n(Local storage or warm NFS cache)"}
    S1 -->|Yes| UseLocal["Load directly from local disk"]
    S1 -->|No| S2{"Present on mounted NFS?"}
    S2 -->|Yes| UseNFS["Read directly from NFS"]
    S2 -->|No| S3{"Present on NFS with local cache?"}
    S3 -->|Yes| CacheCopy["Copy into node local cache, then load"]
    S3 -->|No| Acquire["Acquire: sync within group -> fallback to pull settings"]
    Acquire --> SaveTo["Save to chosen storage (fallback to default local storage)"]
```

> [!NOTE]
> **The platform never auto-downloads primary models into NFS**: If **Save to** points to an NFS export that lacks the model, the replica stops with an error rather than downloading separate local copies (the sole exception is missing template components when the primary model is already on shared storage and no **Save to** was chosen).

- If the node already has the files on its own disk, either in local storage or in an existing NFS local cache, it uses them.
- Otherwise, if the files are on NFS mounted by the node, it reads them directly.
- Otherwise, if the files are in NFS with local cache storage, it first copies them to this node's cache.
- Only when none of these are available does it acquire files, first by copying within the sync group, then by downloading if that fails. It saves them to the storage selected during deployment if that storage applies to this node; otherwise, it uses the default storage, then another enabled local storage. When the deployment selected no **Save to** and a shared storage the node can read is being written with this model by a write this deployment started, the node waits for that copy and reads it instead of fetching another; a write someone else started is not waited for.

The platform does not automatically download into NFS. If you select an NFS storage under **Save to** during deployment but it does not contain the model (because a download failed or the model was deleted), the replica stops and explains why.
It does not switch to downloading a separate copy on each node.

The one exception is an inference template's components, such as a text encoder kept apart from the primary model: when the primary model is already on a shared storage and the deployment selects no **Save to**, creating the deployment downloads each component that some target node cannot read into that same shared storage, written by one node. The nodes wait for it and read it there instead of each downloading to its local disk. The deployment itself still records no **Save to**.

This write is visible before and after deploying: **Component weights** in the deployment form lists how each template component is acquired (ready, written into which shared storage, or downloaded by each node), and a component going into a shared storage shows the storage name, the space it takes and how to avoid it. After the create, the deployment timeline records that the component started downloading into the shared storage, naming the writer node. To avoid the write, limit the storage in the node requirements; when the form shows **Save to**, you can also choose a local storage there. Deleting the deployment does not delete this copy; delete it from the storage's file list when needed.

To restrict a deployment to reading from a specific storage, such as NFS only, add "Storage: name" to the deployment's node requirements. Nodes outside that storage's scope are excluded.
Nodes within its scope whose mounts are currently unavailable remain candidates, with the reason shown in the placement details.

After the deployment starts, check the instance details for the storage and host path actually used. **Save to** determines the destination for acquired files; the **storage node requirement** restricts which storage can be read. They serve different purposes.

## Cache Preparation Progress and Recovery

For models on NFS with local cache, instances do not start until the local copy is complete. Check the preparation summary on the Inference Services page. To investigate, open the details and inspect the source-checking, copying, verification, installation, or cache-eviction stage by node, main model and components, and selected storage. Copied bytes update even while an individual weight file is still incomplete. No percentage is shown when the total size is unknown, and estimated time remaining appears only after the rate stabilizes.

Deployment cache filling has no rate limit. For a manual copy from the Models page, you can set a rate limit (MiB/s) for that copy; leaving it empty or setting it to 0 means unlimited. Retrying a failed copy retains its rate limit; subsequent new copies do not inherit it.

Two consecutive minutes without actual progress trigger a no-progress warning. Deliberate waits for rate limiting do not count as blocking. This warning appears separately from "NFS unresponsive" reported by storage health checks, node offline status, and insufficient disk space. If observations have not updated for more than 15 seconds, the node disconnects, or the server restarts, the display returns to waiting for an update instead of retaining a stale rate.

If an older agent lacks complete stage reporting and safe-stop confirmation, follow the [upgrade guide](upgrade-and-compatibility.md) to upgrade the server first, then the agent. Waiting for an update does not confirm an NFS failure.

After a failure, first check capacity, node status, and NFS status, address the problem, and retry in the details. The platform must confirm that the old task has exited before starting a new copy. If the file system remains blocked, repeated clicks do not start a second copy. Partial files resume only when the paths, sizes, and modification times match the source manifest; this does not guarantee full-file checksum verification.

Stopping a deployment withdraws its reference to cache preparation. Copies still needed by other deployments continue. When the last reference is withdrawn, that cache copy is canceled and partial files are retained. Blocked I/O continues to occupy the task slot until it exits. Completed caches remain available for later use.

## Local Cache Capacity

**NFS with local cache** storage has a cache limit calculated per node, with per-node overrides and no limit by default. The platform also reserves some free space on cache disks. Configure it on the **Storage** page; the default is the smaller of 10% of the disk and 50 GiB.

When caching a new model on a node would exceed available space or the limit, the platform evicts caches in order of least recent use. It only evicts caches that no deployment or instance uses, that are not being copied, and that still have authoritative files on NFS. If a single model exceeds the cache limit, it is rejected with a reason; the platform does not silently switch to direct NFS reads.

### Default Policy and Node Overrides

To change cache configuration, open the **Nodes** tab in the storage details and first check the default directory, default limit, and effective configuration of each node. Before lowering a limit, inspect cached, reclaimable, and protected data.

**Before changing a directory**, also confirm the following:

- The change does not move old files. Old files do not count toward the new directory's budget and are not deleted by background cleanup for the new directory.
- If capacity for the new directory has not been reported, the node is offline, or statistics are missing, the capacity impact is unknown.

1. Edit the default policy, or select **Follow default**, **Custom**, or **No limit** for a node. Custom limits support GiB/TiB; unlimited caches remain subject to reserved disk space. The default limit affects only nodes that follow it, and restoring limit inheritance does not reset the directory.

   Node scope and configuration overrides are separate. Setting an override for a node selected by label does not permanently add it to the scope. If the node loses the label, its override remains as **Outside scope** and takes effect again when the node matches. Nodes explicitly selected in the past remain scope members. When changing scope, check existing combinations of labels and individual node selections.

2. For batch changes, filter by name, address, configuration source, or cleanup status, select a fixed set of nodes, and fill in the fields to change. Saving changes only the fields explicitly selected.
3. After saving, check the effective configuration. If a conflict indicates that another administrator has changed the configuration, reopen the latest configuration before editing again.

If refreshing the details fails, existing data remains visible with a warning that it may be out of date; click retry. Polling does not change drafts you are editing.

### Check Cleanup Results and Clear Caches

After saving, check the cleanup status. Cleanup reclaims only copies that are safe to remove. If some data is temporarily protected, it first reclaims the safe portion and shows states such as pending, cleaning, blocked, or failed. Offline nodes wait to recover. For failed cleanup, address the cause and retry.

To reclaim space manually, click **Clear cache** on the storage card to evict all eligible caches. To reclaim only eligible data on specific nodes, select those nodes in the details and clear their caches. This does not guarantee removal of data that is in use, being transferred, or lacks an authoritative copy.

### Handle Blocked Cleanup and Pending Deletion Confirmation

**Cache is full of models in use**: if the disk has enough space but in-use models fill the cache limit, deployment events state this reason. Raise the limit or stop the deployments that use those models.

**Deletion pending confirmation**: after cache deletion times out or fails, model files remain in this state and cannot be used for deployment or copied again. Retrying cleanup or clearing reuses the original deletion identifier, confirms that deletion first, and then replans using the latest capacity.

Until confirmation, deleting the model, node, or storage, or changing related directories or scope, is rejected. Increasing the cache limit can still be saved. If an older agent does not support deletion confirmation, upgrade the agent first; pending records are retained.

The `.gpuworks-evictions/` directory in the agent's state directory holds deletion receipts for local copies and NFS caches. They prevent disconnections, restarts, or delayed retries from deleting replacement models. Retain the receipts with the state directory. While a receipt is pending, the original copy is unavailable for inference. Upgrade the agents on all affected nodes before deleting files. Deletion fails if the file system does not support directory synchronization or the state directory is not writable.

**Retired writer during shared model removal.** An ordinary retry resumes the same operation. HTTP 409 `STORAGE_REMOVAL_PENDING` identifies the original writer in `params.node` and the operation in `params.removal_id`. For a temporary outage, reconnect the original agent and retry. After remounting the same share, the original agent can verify the operation witness and confirm that the model and detached data are absent using read-only operations. Pre-upgrade operations require the matching journal on the original share. Pending copies still count against the node cache budget, and other models can use the remaining capacity.

1. For permanent retirement, power off the original node and revoke its storage access so its agent cannot finish an outstanding command. On the storage backend, verify the original share and the relative path in the response. If weights or detached data remain, establish ownership and preserve them in a separate quarantine directory.
2. Mount the original share on another ready node running the updated agent. New operations leave a witness under `.gpuworks/removals/` on that share. For pre-upgrade operations, `params.verification_directory` identifies the original operation’s journal. If the old operation never created its journal, a storage administrator must independently verify the original volume, target and quarantine on the authoritative export before creating the specified empty journal directory there as their attestation. Preserve existing journals and detached data.
3. With administrator credentials, call `DELETE /api/v1/models/{id}/storages/{storage_id}?retired_node={node}&removal_id={removal_id}`. The server first retries pending cache removals on the cache nodes with their original operation IDs. A surviving agent then verifies the witness and the absence of both the model and detached data using read-only operations. After verification, the server clears the registration and normal node removal can proceed. A different share, a remaining target or a stale confirmation keeps the registration pending.

The server rejects retirement requests while the agent is online. The administrator is responsible for fencing the node at the infrastructure layer before submitting the request. Access logs may include query parameters, so use a non-sensitive record ID for `cache_evidence` and retain evidence in the original record system.

If the original node is online and has remounted the same share read-only, retry the original DELETE. The server requests read-only verification with the original operation ID. Remaining staged data keeps the registration pending.

Retirement recovery may require a decision about a node cache first. After resolving it, retry with the original `retired_node` and `removal_id`.

- HTTP 409 `CACHE_REMOVAL_NOT_STARTED` means eviction of this copy has not started. You may keep the copy and leave recovery pending. To continue, match the node, file ID and path in the model files list and explicitly confirm deletion of that copy.
- HTTP 409 `RETIRED_CACHE_UNVERIFIED` identifies a cache on the fenced writer. On the original cache disk, verify that both `params.path` and the returned `params.staged_path` (if present) are absent, or establish that the media containing them has been destroyed. Retain evidence of this check. Leave the registration pending if the outcome is unknown. Once verified, append `cache_disposition=verified_absent`, `cache_file_id=<params.file_id>`, `cache_path=<params.path>`, `cache_removal_id=<params.cache_removal_id>` and `cache_evidence=<verification record ID>` to the retirement request. URL-encode the values and send `cache_removal_id=` for an empty cache operation ID. A suspended copy may retain resumable partial files in the target directory. Include them in the verification and echo the suspended copy record ID in `cache_removal_id`. The server stores the operator, disposition and evidence reference in `retired_cache_dispositions` in the same transaction that releases the cache registration. The share is verified separately. If that check fails, retry with just the original writer and shared removal ID.

**Permanent retirement during removal of a single node copy**. If removal of a local copy or single NFS cache started before the node went offline, retrying the node copy DELETE returns `RETIRED_CACHE_UNVERIFIED` with the operation ID, original path and staged path. Fence the node at the infrastructure layer. Verify the original media for the original copy and staged data as described above, then call `DELETE /api/v1/models/{id}/nodes/{uuid}?storage_id={storage_id}&retired_node={uuid}` with the same `cache_*` parameters. This request acknowledges one copy and preserves the shared file and copies on other nodes.

If the original directory was replaced before the removal request arrived, the agent reports that the path changed and preserves the data. Verify the paths and restore the confirmed directory before retrying the same operation.

## Switch Between NFS and NFS with Local Cache

**More → Switch to …** in the storage details switches only between these two types; the files on the NFS stay.

Switching from **NFS with local cache** to **NFS** makes the console first remove the caches on each node, as **Clear cache** does, and then change the type. After the switch the nodes no longer manage the cache directories, so anything left there could not be removed any more; while any node cache remains the server refuses the switch, saying how many items remain, on how many nodes, and how many of them are still copying or downloading; the storage's file list shows which items they are, by node. Cleared caches are not restored; when the switch does not happen the storage stays NFS with local cache, and missing caches are copied again at the next start.

Common remaining items and what to do:

- Still copying or downloading: wait for it to finish, or cancel it in the deployment or on the model page, then switch.
- In use by an instance: stop the deployments that use those models.
- A copy that did not complete (failed, canceled, out of disk space, and so on): in the storage's file list, choose **Remove the cache on this node** on that node's row. This also works while the storage is disabled.
- A model kept only in a node cache with no copy on the NFS: put the model back on the NFS first, or delete that copy on the node.
- An unreachable node: wait for it to reconnect. An offline node with no cache of this storage does not stop the switch.

Files left in an old cache directory after a directory change are no longer managed anyway (see [Default Policy and Node Overrides](#默认策略与节点例外)) and do not stop the switch; delete them on the node if needed. The cache directory and limit settings are kept and apply again if you switch back to **NFS with local cache**.

## Share One NFS Across Multiple gpuworks Installations

Each gpuworks installation adds storage and scans and imports models independently. On writable storage, each control plane writes a heartbeat file under `.gpuworks/control-planes/`,
and the storage card shows which other gpuworks installations use it. When deleting model files from shared storage, if another gpuworks installation has been seen within 5 minutes (each refreshes its heartbeat once a minute), the platform displays a warning and requires you to select
**Force delete**. Heartbeats are warnings, not locks. After a forced deletion, other control planes mark the model missing on their next scan, and instances reading directly from NFS fail when restarted.
Agree on one gpuworks installation to write to a library; configure the others as read-only or use **NFS with local cache**.

## Browse Files in Storage

**Model files** lists registered copies. Removing a model from the repository removes its copy records and keeps its directories on disk. To clean up a previously unregistered local copy, select **Browse disk directories** under **Model files**, open the model directory on the correct node, select **Register this model directory**, review the preview and confirm. Back in **Model files**, check the node and path before deleting the files on that node. For a shared library, use the scan and import action to register an existing directory again.

Preview and registration identify the model within the selected storage root. Pipeline components cannot be registered separately. On the same node, a registered directory, its parents and its children cannot be claimed again, even through another local storage. When registering directories with the same name on different nodes, choose another model ID if their known architectures differ. Upgrade the node agent before cleanup so it can resolve the directory in the selected storage.

**Verify a pending local removal while the node is online**. Keep `params.removal_id` from `MODEL_FILE_CHANGED`. After checking that the original path and the staged directory are absent on the original volume, send DELETE for the same copy with its `file_id`, `expected_path` (`expected_root` for a relative path), and `verify_removal_id`. The agent matches the original volume identity recorded when the operation began, then reads the live and staged locations. An ordinary retry also checks the original volume. When rolling forward from a preview build, upgrade both the control plane and the agent before starting new node model removals. For older operations without volume identity, retry cleanup with the original DELETE only when the staged directory still exists and matches the recorded identity. Otherwise use the original-disk verification procedure below after taking the node offline. If the response contains `params.recovery_path`, inspect that staged directory on the node and move any files you need to retain to a separate location. The record stays pending while either location still exists or verification fails.

The confirmation identifies the file row and path on screen. If registration changes, refresh and confirm the new path. Manage nested shared mounts through the shared storage. To correct an older absolute path filed under the wrong local storage, open the original model, register its existing path on the same node and select the local storage that contains it. GPUWorks verifies the directory and corrects that one registration in place.

Administrators can browse the entire storage in its details, download any file or directory, and place files in two areas ([ADR 0053](../adr/0053-storage-files.md)):

- **There are only two writable areas**: `files/` (a general-purpose area for offline datasets, tokenizers, prompt collections, and similar files) and `.gpuworks/apps/` (application data directories).
  Uploading, creating directories, renaming, and deleting are allowed only beneath these two directories. The `files` and `.gpuworks/apps` directories themselves cannot be deleted or renamed; if absent, they are created automatically on the first write.
  Model file directories and the rest of `.gpuworks/` are read-only. Model files are still changed only through model management. Disabling storage makes the entire storage read-only, but browsing and downloading remain available.
- **Nodes**: local storage has a separate directory on each node, so select a node before browsing. For shared storage (NFS, NFS with local cache, or shared directories), the platform selects a node that is online,
  ready, and connected through the data channel to perform the operation. Browsing NFS with local cache shows the NFS itself, not the node cache. The agent on the node must be upgraded to a version that supports storage files.
- **Uploads**: each file is sent in one request. The browser streams it as it reads, and the platform does not write it to its own disk. You can select **Unpack after upload** (tar, tar.gz, zip). Absolute paths, `..`,
  symbolic links, hard links, and device files are rejected, and the total extracted size and entry count are limited. Files are first written to a temporary location under `.gpuworks/incoming/`. Only after they are fully received and extracted are they atomically renamed to the destination.
  A failure or cancellation midway does not leave a partial file at the destination. **Resumable chunked uploads are not supported**: after an interruption, upload the entire file again.
- **Large-file uploads through reverse proxies such as Cloudflare are not supported**: these proxies limit request body size (100 MB on Cloudflare Free and Pro plans). Uploads exceeding the limit are rejected directly by the proxy.
  To upload a large file, connect directly to the gpuworks address, or place the file on a node first and copy it into storage from there.
- **Downloads**: files are downloaded as-is. Directories are archived while streaming, using `.zip` by default or `.tar.gz` if selected, with the directory name as the archive's top-level directory. Symbolic links are not followed; skipped links are listed in
  `SKIPPED_SYMLINKS.txt` inside the archive. The total size of a directory download is not known in advance, so the browser shows only the amount downloaded. If an error occurs midway, the browser only shows "Download failed".
- **Deletion** first moves files to the storage's trash directory, then deletes the bytes in the background, just as with model file deletion.

## Disable Storage

You can disable any storage. Disabled means read-only: model files can no longer be downloaded, copied into it, or deleted, including downloads triggered by deployment. Existing model files can still be deployed as usual.
For **NFS with local cache**, disabling protects the NFS model library. Node caches can still be filled, cleared, and trimmed according to their capacity policy. This also applies to manually disabled storage; caches that are in use, being transferred, or lack an NFS source copy remain protected.
Images are not stored in storage; they reside in each node's container runtime. Disabling storage does not affect image synchronization.

## Notes

- **NFS disconnection**: with a hard mount, instances that have finished loading weights can usually continue serving. Restarts and L2 wake-ups must read the weights again and may block or fail.
  Use **NFS with local cache** for deployments that must not depend on NFS.
- **Recovery from an unresponsive NFS**: when a storage shows **Not responding** on a node, its detail states since when nothing answered and what the agent will do.
  Once the NFS server answers again, the blocked call returns and the storage becomes available at the next check (every 30 seconds).
  A storage that is only slow (every call returns, just later than its time limit) is never unmounted; it is retried and shown as answering too slowly.
  When one single call has been blocked for 3 minutes, an NFS that the agent mounted itself is forced off (`umount -f -l`) and mounted again, and at most once every 3 minutes after that; there is no need to log in to the node or restart the agent. If the mount is already gone (someone unmounted it by hand, for example) while calls are still blocked, the agent gives those calls up and mounts it again.
  In the following cases the agent only reports the reason and does not unmount:
  - Something on the node uses the storage: an instance in any state (running, sleeping, starting, stopping), or a download, copy or peer transfer in progress; while the agent does not yet know which instances the node has, the storage also counts as in use. It is remounted automatically once they are stopped or removed.
  - An NFS with **Use existing mount** selected, an **already mounted shared directory**, or a directory that holds something other than the export the agent recorded (including a second mount stacked on it): remount it on the node yourself.
  - Another filesystem is mounted below the directory: a forced unmount would detach it too, so unmount what is below it on the node first.
  - The same NFS server backs another mount on this node that still answers or is in use: a forced unmount could interrupt that one. The agent acts only when all of its mounts of that server on the node are stuck and unused; otherwise remount by hand on the node when the other mount can be interrupted.
  - 8 calls the agent gave up are still blocked: it stops forcing the mount off; fix the NFS server or the mount, then restart the agent.
  When the remount after a forced unmount fails, the storage shows as failed (server unreachable) and the mount is retried at every check; no task writes to the directory until it is available again.
- **Pre-start check**: before creating a container, the agent checks the model directory, with a 2-second time limit; the engine is not started against an empty directory. A directory that does not exist fails the start with `MODEL_PATH_MISSING`;
  one that does not answer within the limit, or is not a directory, fails it with `MODEL_PATH_UNAVAILABLE`.
- **A record without its files**: when a model copy on a node's own disk (local storage, node cache) is deleted by hand or lost in a reinstall, the platform's record still says "cached".
  When a start fails with `MODEL_PATH_MISSING`, the platform takes back the record this instance read on that node, and the model is acquired again under the deployment's source rules before the next start;
  that one failure counts toward the retry limit as usual. When a node reconnects, the agent also checks the copies it received from other nodes and reports a directory that is gone; the platform takes that record back too.
  A record of a manually registered path is not deleted; it becomes "absent". A shared storage's record is not taken back because one node cannot see it; the storage rescan decides that.
- **The node model root directory** is now part of local storage. To switch disks, change the local storage path or add new local storage; it is no longer configured separately on the node.

<!-- translation-source-sha256: 5d0caa01b97e60257c24755096757c7dc7c9ba64572f7a0945fa344e22cb4432 # Use Storage: Local Directories, NFS, and NFS With Local Cache -->

<!-- translation-source-sha256: 3d0d937371a58d904751fa38ca03ea1f51a95c35bbc8ae15c87781ccfd5a7ecb ## Add NFS Storage -->

<!-- translation-source-sha256: a9160f16b80a6cd23e0c4d59a8eab9ddfe4359f66dab1dcebbf3aef550121cf8 ## Import an Existing Model Library -->

<!-- translation-source-sha256: 7f0f7ac67d2775707d2d118dd27a69ca244feaa08c9c0ca78f7adbace232d9d1 ### Recognized Formats, Task Types, and Import Boundaries -->

<!-- translation-source-sha256: 336ba1bbecbd672919c3f36d753dfffc35db6d78d0a9e496e5a249b30b368b17 ## Select Storage for a Deployment -->

<!-- translation-source-sha256: 12bb1058baa0d3c059106e6ff88c482bad9028731c48b69c84468659d3a0ee3a ## Cache Preparation Progress and Recovery -->

<!-- translation-source-sha256: 909252492f04d3118241be3ee819cdc3a29af2619b174487acdc50e2c566188a ## Local Cache Capacity -->

<!-- translation-source-sha256: aba9dda870dc72a92ac608e0c56da619cc6cbb1ba58eaef8972667c05c4439d8 ### Default Policy and Node Overrides -->

<!-- translation-source-sha256: 623e8a75be70bed0d5395b9ea522d403d4af276f1b06268b4d79a49668ec57f6 ### Check Cleanup Results and Clear Caches -->

<!-- translation-source-sha256: c466da6f297b1f3c8c601e5a2c3f7a07392c8dbf29ba23ac9a9ab4578f9d6157 ### Handle Blocked Cleanup and Pending Deletion Confirmation -->

<!-- translation-source-sha256: aa036bbcf4a4d1dd93dc3ea4bd6ea917ced3d932796d67410f256a41af72b0d8 ## Switch Between NFS and NFS with Local Cache -->

<!-- translation-source-sha256: ea9a5e17e1cac6fc5224092e5b9f78aa66050ce9300e304f0b6063be4100f12d ## Share One NFS Across Multiple gpuworks Installations -->

<!-- translation-source-sha256: 2815c1d8488c609095a781e3b8f1cb0e4023859aa3d8c1f501544c037996f2d5 ## Browse Files in Storage -->

<!-- translation-source-sha256: 5cc3b267c055b2cd86821fe0651951bff9386c5f779252a9ab45e69d652cb282 ## Disable Storage -->

<!-- translation-source-sha256: ee78fee4359e13da5d6b11a8caeaf02bfd99f4d8a9661235a3f8d9e0e595b619 ## Notes -->

<!-- translation-localized-code-block: 39d5e288875ea718d628fa4bd5b7d2fc5c40532b87271fe9e7cd4213578d9066 5ba8e384307c7239dded8e8592d50f8d75055c6d99298e8fb1533abc64d558b5 -->
