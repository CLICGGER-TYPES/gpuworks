# Sync Models and Images Between Nodes

This guide explains how to copy existing models or inference images and check the sync results.

**Use cases**: A complete copy already exists and you want to avoid downloading it again over the public internet, or you need to troubleshoot `NO_STORAGE_PATH`, failed transfer connection tests, or tasks stuck at `download_required`. The manual copying described here is not restricted by sync groups.

**Prerequisites**:

- The source holds a complete copy (a local model is `present` or `registered`, a model on shared storage is `present`, or an image already exists in the runtime). Target model storage is writable and applicable to the execution node.
- **Transfer between nodes**: Both source and target nodes are [online](connect-nodes.md) and share a storage-sync network, or both allow the management network to carry storage-sync traffic. See [Configure Node Networks](configure-networks.md).
- **Copy a model on the same node**: The execution node is online and can read the source storage and write to the target storage. No inter-node storage-sync network is required.
- Automatic copying occurs only between nodes in the same group. For grouping and rate limits, see [Configure Image Pulls](configure-pull-settings.md#同步组).
- For model registration and other acquisition methods, see [Download, Cache, and Sync Models Between Nodes](download-and-sync-models.md).

When a replica starts, a model or image that is missing locally but available on an online node in the same group can be **copied automatically**. If copying fails, the replica falls back to pulling or downloading. **Manual copying** below uses the source node you confirm. If that source becomes unavailable, it does not silently switch nodes or use the public internet.

## Sync a Model or Image

### Models

1. Click **Copy to…** in the corresponding row on the **Models** page. Under **Source**, confirm the local storage and node holding a complete copy. Both completed downloads and complete copies registered from existing paths can be used.
2. Select writable target local storage and a target node. Enter a rate limit in MiB/s if needed. Leave it blank or enter 0 for no additional limit; relay remains subject to the platform cap below.
3. Click **Start copy**. This dialog has no separate **Test transfer connection** step; copying tries a direct connection first. View progress for the target node in model details and confirm that its status is `present` when complete.

**Copy to…** also supports shared storage as a source or target. For a shared target, you do not specify a target node; the platform selects an execution node. If one node can read and write both locations, it copies directly on that node. Otherwise, it transfers between nodes. Do not assume all shared-storage copies use a direct connection between two nodes.

Same-node I/O does not traverse peer or server relay; shared filesystems such as NFS may still use a storage network.

### Images

1. Start a sync from the target node row in image details and confirm the source node.
2. Click **Test transfer connection**. A successful direct or relay probe enables sync, and the success message identifies the path. The test verifies only the TLS and token handshake; it does not transfer image files or create a sync task record. The actual sync performs a new handshake.
3. Enter a rate limit if needed, then start the sync. View progress in the target node row and confirm that the image is imported and shown as available.

Each copy has an independent rate limit. The API field `rate_limit_kib_s` uses KiB/s. Each target has its own rate limit. Active rate limits are cleared when tasks end; failed records retain the last limit for retries.

## Which Network Is Used

The server selects the network for each node pair according to the rules in [Configure Node Networks](configure-networks.md):

```mermaid
flowchart LR
    Pair["Select source & target nodes"] --> Net{"Shared dedicated\nstorage-sync network?"}
    Net -->|Yes| DirectOnly["Try direct transfer\nTLS 1.3 + one-time pin"]
    Net -->|No| Mgmt{"Both allow management\nnetwork for storage sync?"}
    Mgmt -->|No| NoPath["Error: NO_STORAGE_PATH\n(auto-sync falls back to pull)"]
    Mgmt -->|Yes| DirectMgmt["Try direct over mgmt net\nTLS 1.3 + one-time pin"]
    DirectOnly -->|TCP unreachable| RelayCheck{"Mgmt sync allowed &\ndata lane ready?"}
    DirectMgmt -->|TCP unreachable| RelayCheck
    RelayCheck -->|Yes| Relay["Server-relayed encrypted stream\n(no disk spool / 64 MiB/s cap)"]
    RelayCheck -->|No| Fail["Direct failed -> fallback to pull"]
    DirectOnly -->|OK| Done["Target verifies manifest / imports image"]
    DirectMgmt -->|OK| Done
    Relay -->|OK| Done
```

> [!NOTE]
> **Relay budgets and failure cooldown**: Server relay never spools to disk, allows up to 1 active relay per node and 2 per server process, and shares a default 64 MiB/s aggregate budget. An auto-copy pair that ultimately fails enters a **3-hour** in-memory cooldown (cleared on restart); waiting for relay capacity never triggers cooldown.

- A shared storage-sync network takes priority. Otherwise, the management network is used if both nodes allow it to carry storage-sync traffic.
- The target receives only on its address on that network. The source initiates the connection from its own address on the same network and verifies the one-time certificate fingerprint.
- If the nodes have no usable shared network, `NO_STORAGE_PATH` is reported. Automatic copying skips that source and the replica pulls or downloads the resource itself. Manually selecting that source returns the error. For images, use **Test transfer connection** first; for models, rely on the copy task's connection result.
- The selected network is tried directly first. Only when all candidate addresses fail to establish TCP connections may the management server relay the transfer. Both nodes must allow **storage sync on the management network**, support relay, and have an available independent data connection. TLS pinning, token, read/write, or verification failures do not trigger fallback, and transport never switches during a transfer.
- For direct-only operation, disable the management network's **storage sync** permission on either node and configure a shared dedicated storage-sync network. This also denies relay over the management network, preserving network isolation.
- With **agent-initiated connections**, the agent opens another outbound connection to the same server address. With **server-initiated connections**, the server dials the same fixed agent listening port again. Both directions and mixed pairs need no additional relay port mapping; server-initiated agents do not need outbound access to the server. Upgrade both agents and attach independent data lanes. Older or single-lane agents remain direct-only; the control connection never carries the archive.
- Relay does not spool to disk. It permits one active relay per node and two per server process. The default **aggregate relay budget is 64 MiB/s**, shared by concurrent transfers; a lower operator or sync-group limit still applies. This bounds encrypted forwarding inside the server, not physical NIC wire speed.
- For a deployment, an image reaches a node in this order: a direct copy, the replica's own pull through the source rules, then a relay through the management server. If the direct connection cannot be established, that copy fails and the replica pulls the image itself. Only when a pull has failed within the last 3 hours (the replica's pull at start, or the pre-pull ahead of a multi-node launch) and a holder and the target both let the management network carry storage sync is the image copied through the relay, and the replica waits for it. The relay is one path whichever holder feeds it: after a relayed copy fails, the relay is not used for that target for 3 hours from the failure, the replica pulls again and the deployment shows why the pull failed. A relayed copy that could not be started does not count. This is kept in server memory and cleared by a restart. A sync started manually on the Images page and its retries are not bound by this order and may be relayed as soon as the direct connection fails; an unfinished transfer resumed after a server restart may also be relayed.
- During automatic copying, a node pair whose copy ultimately fails enters a 3-hour cooldown in server memory. No further copy attempts are made during that period. Restarting the server clears the cooldown. After an image copy fails because the source could not connect to the target over the management network, other holders reachable only over the management network are not tried during the cooldown either; nodes on a shared storage-sync network are unaffected, and a failure for any other reason cools only that pair.

## Relay Resource Budgets and Observations

Relay capacity is temporary management-server pressure. Tasks queue for a relay slot in arrival order, waiting up to one minute at a time while the phase shows "Waiting for relay capacity"; a task still not admitted retries with its selected source and rate and keeps its place in the queue. A task whose nodes are busy does not hold back tasks between other nodes. Relay capacity alone does not trigger the three-hour node-pair cooldown or public download. Cancellation stops the current server coordinator and both endpoints; an old attempt cannot restart the transfer or overwrite a later retry.

By default, forwarding stops and releases its allowance after **two minutes without progress**. Time spent waiting for the server's own bandwidth allowance is excluded. The default **five-minute** confirmation budget begins only after the source direction has actually drained through the server. The aggregate rate and both timeouts are machine settings for this management server; see the [server configuration reference](../reference/configuration.md). Restart after changing them.

Expand a model or image node row to see the observed transport, phase, fallback reason, and relay allowance. The server rate uses an explicit recent window and is shown separately from the target's average receive rate measured since its receiver started. Older agents, a server restart, or a completed attempt may have no current runtime observation. Missing observation means unknown, not transfer failure.

Server counters measure inner TLS stream bytes toward the target and source, including handshake and protocol overhead. They are not verified file bytes and do not include all outer yamux, WebSocket, or TCP overhead. Do not count the server receiving and forwarding the same data as two model copies. File-manifest verification or the target runtime's import result still determines resource readiness.

Read this process's effective policy, active relays, bandwidth waiting, and cumulative results through authenticated `GET /api/v1/peer-transfers`; filter by `transfer_id` for one attempt. Lifecycle events enter the log center and correlate by transfer ID; aggregate samples reuse existing monitoring. Runtime observations do not reconstruct history across server restarts, and transfer IDs, paths, and node pairs are not unbounded time-series labels.

## Sync Images Across Runtimes

Docker, nerdctl, and runveil nodes can act as either sources or targets for image sync. runveil exports an archive containing an OCI layout plus `manifest.json` (the same structure as Docker 29 `docker save`). Layers are sent as their original compressed bytes from the registry, so the manifest digest matches at both ends. runveil can send only complete images in its own image store; images registered by the older udocker CLI must be pulled or imported again.

## Retry and Recovery

- If the source node is offline or its copy is incomplete, the task fails or remains at `download_required`, with `transfer_error_code` `PEER_SOURCE_UNAVAILABLE`. When the source agent's session with the server ends during the transfer (the agent stopped, hung or lost the network), `transfer_error_code` is `PEER_SOURCE_DISCONNECTED`. Every ending the server decides carries a code, and the page shows the reason by code (the [API reference](../reference/api.md) lists what each code means); a failure the target node reports carries a code too (`PEER_TARGET_DISK_FULL` when it has no room, `PEER_COPY_INVALID` when the copy fails its check, for example), with the node's own text shown as the details. When the source node cannot read its own copy once the send is under way, the code is `PEER_SOURCE_READ_FAILED`: check the copy on the source node, or choose another source. The outcome is the same whichever arrives first, this cause from the source or the target's report that the archive did not arrive whole: a model row stops at `download_required` and an image row is `failed`, with the source node's code and text. After a model copy is cancelled by the target's report, the server still waits 5 seconds for the source's answer and records it when it is the source's refusal for its own copy; it records it likewise when the copy hands the refusal back only after telling the target to stop its receiver (up to 10 seconds). A copy relayed through the server is not waited for after the cancel: if the source had not answered by then, only the target's report remains. When the target also reports a cause it knows itself (`PEER_TARGET_DISK_FULL`, for example), the code and text of the side handled first are kept. An automatically sourced model copy that ends through such a late record stops at `download_required` and does not fall back to the public download on its own; retry it or choose a download. Retry after restoring the original source. To change sources, select a complete copy again and start a new copy task. Retries reuse the source node and last rate limit in the failed record. The backend does not automatically retry ordinary failed tasks with manually selected sources; queueing for temporary relay capacity is the exception. When the source or target node's storage is being remounted and the node's wait for it runs out, a model copy stays syncing (`transfer_error_code` `STORAGE_REMOUNTING`) and tries once more from the same source; if the very next attempt is refused for a remount too, it stops at `download_required`: a refusal by the source records `PEER_SOURCE_UNAVAILABLE`, one by the target records `PEER_TARGET_STORAGE_UNAVAILABLE`.
- You can cancel a model sync from the target node row. The cancellation request stops receiving. If the page reports that stopping is unconfirmed, handle that task first; do not register partial files as a complete copy. Canceling image sync stops receiving and runtime import on the target (`docker load` on Docker). This is not equivalent to resuming a model download.
- A peer sync is coordinated by the server process that started it (in a control-plane cluster, the leader at that time), while the agents on the source and target nodes carry the transfer itself, so the transfer can continue after the coordinating process stops. While that process still coordinates it, a node reconnect keeps the original transfer. When the coordinating process has stopped (restarted, killed, its database helper exited, or its leadership term ended) and the transfer has no outcome, the server the target node is connected to takes it over: an image when its source or target reconnects or on a manual retry, after first asking the target node whether it has the image and marking it ready if so; a model when the new term starts or a node reconnects. If the original transfer's receiver is still running on the target node, the takeover keeps it and waits as long as it keeps receiving data; once it has received nothing for the confirmation wait without a verdict, it is stopped and the task fails. If the receiver is gone, the transfer starts again with the original source node and rate limit. If the source node does not reconnect within 1 minute, the task is marked failed (image) or `download_required` (model) with `transfer_error_code` `PEER_TRANSFER_INTERRUPTED`, and can be retried. A manual retry of such a task stuck in syncing also takes it over.
- After a public-internet download fails, you can still manually sync between nodes if an online node holds a complete copy. The resource does not remain permanently stuck in a failed state.

For inter-node transfers, the target agent provides a one-time TLS receiver. Both direct and relayed transfers retain end-to-end TLS 1.3, pinned certificate fingerprints, one-time tokens, and byte-count/SHA256 acknowledgement. A relaying server forwards encrypted bytes only. Relay has no resume support: interrupted transfers must retry the whole task from the beginning.

The image dialog identifies the path used by its connection probe; actual sync selects the path again. For model transfers, check the server sync log's `transport=direct` or `transport=relay` field. TCP internal tests on network pages always measure real node-to-node direct connectivity. A successful relay does not mean the TCP test now passes. This feature transfers model and image files only; it does not provide NCCL/Gloo, RDMA, or distributed-inference network connectivity.

 After a model transfer completes, the file manifest is verified again. An image sync is complete only after the target runtime finishes importing it and confirms that the image exists.

<!-- translation-source-sha256: 9b5d7d3bd17a668de045de2346d4454048bd2f89925f150c353237614a29fad4 # Sync Models and Images Between Nodes -->

<!-- translation-source-sha256: 82b477fd72a0736a0c4aa514b3834e0fe36b512929e1d8143aeb7b7a6157e15c ## Sync a Model or Image -->

<!-- translation-source-sha256: 0a2892032bdafea8ccd96c07c071f28f5208e063abb0cfc023925a9e12f7d405 ### Models -->

<!-- translation-source-sha256: 7f078c6c6591230a56eaff6d9b33d85c579c6e3d8a44f16bee134a1e6384fdbc ### Images -->

<!-- translation-source-sha256: 4f43779e8b308889db3cff44325dfdce5990e3dc7436b27294de476d1c39dabd ## Which Network Is Used -->

<!-- translation-source-sha256: bb318d750bba6876a314ad087fc90b967100aacb1003a570a42a58b95eb8980d ## Relay Resource Budgets and Observations -->

<!-- translation-source-sha256: 8bf7c0a05859949483b6bc26697d7ee10c4c3f1ec55b4d63f86d34a5f1371251 ## Sync Images Across Runtimes -->

<!-- translation-source-sha256: 407be9c11c986add5b32ef0b21b1f09a4ee5cb39fe2f2bb3a18c3c8e42d10fee ## Retry and Recovery -->

<!-- translation-localized-code-block: 92493a951264318a5c912018ab4fec6ad07a87c17144b70e510764618dab34b2 9040cac71eb8baf1869c3731215723ef5538d4a8efe0efcd877d7f55f59fc1e3 -->
