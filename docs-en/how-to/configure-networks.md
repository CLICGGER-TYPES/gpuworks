# Configure Node Networks

Specify which networks nodes with multiple interfaces use for storage sync, compute traffic (multi-node inference and PD KV transfer), and serving traffic, then use internal tests to check connectivity and bandwidth between nodes. Creating a network only declares the purpose of an existing network; it does not configure switches, interface addresses, or wiring.

Before you start, sign in with an administrator account and confirm that the relevant nodes are [connected](connect-nodes.md) and have reported their network inventories. Prepare for the network type you plan to use:

- **Host Ethernet**: Nodes already have usable addresses on the target network.
- **Host RDMA**: Nodes have ACTIVE InfiniBand or RoCE ports; the interfaces associated with RoCE ports also need IPv4 addresses. Bandwidth tests require a runnable `ib_write_bw`; see [Internal Tests](#内部测试) for tool requirements.
- **Accelerator RDMA**: The ports on Ascend cards have configured addresses and UP links, and the agent can read them with `hccn_tool`.

For deployment steps, see [Multi-Node Inference](multi-node-inference.md) and [PD Disaggregation](pd-disaggregation.md). For the design and inference rules of network objects, see [ADR 0030](../adr/0030-network-objects.md) and [ADR 0027](../adr/0027-rdma-network-inference.md).

## Listen Addresses and How Others Connect

The server neither stores nor infers its external address (see [ADR 0025](../adr/0025-server-holds-no-external-address.md)).
The **Listen addresses** card under Settings → Network & security (the `listen.*` settings in `server.yaml`; see the [configuration reference](../reference/configuration.md#在控制台修改监听地址) for how to change them) only determines which `IP:port` addresses the server binds to **locally**. Callers choose whether to connect through a domain name, reverse proxy, or NAT forwarding.
UI fields that require a server address are prefilled with the address currently used by your browser. You can change it to a domain name or reverse proxy address; the corresponding API field, `server_url`, must be supplied explicitly.
Changing `listen.agent` affects **already installed** agents: they only dial the address in their installation command. If that address no longer forwards to the new listen address, they go offline until forwarding is fixed or the agents are reinstalled.

Open **Network guide** under **Compute → Networks** for example topologies of a simple deployment and a deployment with dedicated networks. Hover over a numbered item or its table row to highlight the corresponding path and see where to configure it and what it controls. To inspect interfaces, addresses, and connectivity in your environment, open a network from the resource list.

The Attached to column shows names for up to five attachments. For larger sets, it shows separate counts for directly attached nodes and labels. Select the counts to open the network overview. The resolved node count includes nodes matched by labels.

## Networks

![Node network management and topology view](../assets/screenshots/readme/network.webp)

1. Open **Compute → Networks**, click **New network**, enter a name, select the roles and type, and configure selectors as described below. A network can carry multiple roles; Accelerator RDMA, HCCS and UB can only carry the Compute role.
2. Click **Save** to open the new network's details page. Attach it to the target nodes as described in [Attach to Nodes or Labels](#加载到节点或标签).
3. In the node list on the details page, check the actual IP addresses and interfaces; for RDMA networks, also check the bootstrap addresses and HCAs. An orange exclamation mark indicates configuration that is not in effect or is unavailable. Check the reason and correct it first.
4. To verify paths between nodes, run an [internal test](#内部测试). Successfully saving a network declaration does not mean the physical links work. Running instances continue to use the network they started with; changes apply the next time they start.

Fields used when creating a network:

- **Roles** (multiple selections allowed): **Storage sync** (synchronizes models and images between nodes), **Compute** (NCCL/Gloo for multi-node inference and KV transfer for PD disaggregation), and **Serving** (gateway access to inference instances). Select all three for an all-in-one network.
- **Type**: **Host Ethernet** (`host_ethernet`), **Host RDMA** (`host_rdma`), **Accelerator RDMA** (`accelerator_rdma`), **Accelerator HCCS** (`accelerator_hccs`), or **Accelerator UB** (`accelerator_ub`). Host RDMA covers both InfiniBand and RoCE. Each node's type is detected automatically from the link layer of its RDMA ports and shown on its row; an orange exclamation mark appears if different link layers are detected within the same network. Accelerator RDMA uses the RoCE ports built into accelerator cards (Ascend NPUs); Accelerator HCCS uses the HCCS/HIXL fabric on A3/910C; see [the sections below](#加速器-hccs-网络a3910c-灵衢链路). The type determines the NCCL/UCX/HCCL settings and device injection for the compute network. Only nodes on the same network object are considered mutually reachable.
- **Default selector** (required only for Host Ethernet): Enter a **Default CIDR**. Traffic uses an interface whose address falls within it. An interface name (supports the `*`, `?`, and `[...]` wildcards) is needed only when the subnet alone cannot distinguish interfaces.
- Host RDMA and all accelerator networks **require no selectors**; see below. **Advanced** contains only an optional bootstrap CIDR.

### RDMA Networks: Automatic Bootstrap and HCA Inference

Each node on an RDMA network uses two things:

- **HCA** (rail): An RDMA port that carries data, such as `mlx5_0:1`. A RoCE port's **HCA IP** is the IPv4 address of its interface, which RoCE v2 uses to establish connections. InfiniBand ports do not need an IP and display “—”.
- **Bootstrap IP**: A TCP address for handshakes (NCCL out-of-band communication, Gloo, the vLLM master address, and ib_write_bw connection parameter exchange). Data does not pass through it. It does not have to be on the RDMA interface.

After nodes are attached, values are inferred for each node from the network inventory reported by its agent:

| | Rule |
|---|---|
| HCA | Select ACTIVE ports. If the node has InfiniBand ports, select only InfiniBand; otherwise, select RoCE. RoCE ports require an IPv4 address on their interface. Keep only the group with the highest speed (use interface speed for RoCE), excluding, for example, 1G management ports. |
| Bootstrap | Select in this order: the bootstrap specified on the node; if a bootstrap CIDR is set on the network, an interface whose address falls within it (leave it empty and warn if none matches; do not fall back); the address of the first HCA's interface; for InfiniBand without IPoIB, the management network address. |

Expand a node in the network overview. The indented details show that node’s bootstrap IP, HCAs, and HCA IPs, marked **Auto** or **Manual**:

- Click ✕ next to an HCA to remove it. By default, this removes it from **every** node on the network that uses it (HCAs on each node must be paired one to one). You can select the option to remove it from this node only. **Add HCA** lets you select from the ports reported by that node; unavailable ports show the reason (inactive or no IPv4 address on the interface). After the first addition or removal, the node's HCA list is fixed to the list at that moment (**Manual**) and no longer changes with the inventory. **Back to auto** restores inference. You cannot remove a node's last HCA; detach the node if you no longer need it on the network.
- **Change** next to bootstrap lets you select an interface on that node that has an address; **Back to auto** clears the override.
- These changes are stored only in the node attachment. For a node attached through a label, the first change creates a node attachment for it.

A RoCE address can also belong to a bridge, bond, or VLAN. The agent cross-checks each port's GID, its named interface, and the interface's current addresses. The server uses the matching IPv4 address as the HCA IP and an automatic bootstrap candidate, rather than taking the interface's first address. Speed still comes from the physical port and its physical interface, not the aggregate bond speed. This association requires support in both server and agent; older reports or missing valid GIDs retain the original physical-interface inference. Address discovery does not prove connectivity between nodes; run the internal tests to verify it.

Inferred nodes show the following warnings (orange exclamation marks): no usable RDMA port, no bootstrap address, an unavailable manually specified HCA, or inconsistent HCA counts across nodes.

### Accelerator RDMA Networks: Ports Built Into Accelerator Cards

Each Ascend 910 card has a built-in RoCE port that the host kernel cannot see (it is absent from both the interfaces and RDMA ports in the network inventory) and that can only be accessed with `hccn_tool`. HCCL over RoCE uses these ports for cross-host collectives. There is no setting to redirect it to host interfaces, and it does not fall back automatically. Therefore, **Ascend multi-node deployments must share an accelerator network**; otherwise, they are rejected (`COMPUTE_NETWORK_ACCELERATOR_REQUIRED`).

Each node on an Accelerator RDMA network also uses two things:

- **Rail**: An accelerator card, written as `npu3` (card 3). The agent reads its address, link state, and speed with `hccn_tool` and refreshes them every minute. The **Accelerator ports** table in **Network inventory** on the node details page lists all of them.
- **Bootstrap IP**: A host address for handshakes (HCCL communication domain setup, Gloo, and the vLLM master address). Host processes cannot bind to the address of an accelerator port, so this must be an address on a host interface.

| | Rule |
|---|---|
| Rail | Accelerator cards with an UP link and a configured IPv4 address, ordered by card number. |
| Bootstrap | Select in this order: the bootstrap specified on the node; if a bootstrap CIDR is set on the network, a host interface whose address falls within it; the management network address. |

Adding and removing rails, changing the bootstrap, and the meanings of **Auto / Manual** are the same as for Host RDMA networks. **Add HCA** lists the node's accelerator cards.

This type **can only carry the Compute role**: storage sync and serving run as host processes, which cannot bind to accelerator port addresses. These two roles are disabled in the form, and the API returns `NETWORK_TYPE_ROLE_INVALID`.

The network only declares that these nodes' accelerator ports are connected. It does not determine which cards an instance uses: the instance uses the cards selected by scheduling, and reachability between any two cards depends on the wiring. If two machines are connected directly by matching card numbers, only cards with the same number can reach each other. Addresses do not reveal this (cards on both machines can be on the same subnet).

### Accelerator HCCS Networks: A3/910C LingQu Fabric

An A3/910C node exposes its LingQu HCCS/HIXL fabric through the accelerator
cards' vNICs. The agent reads each card's vNIC address and link state with
`hccn_tool -vnic -g`, and validates a peer with
`hccn_tool -i <card-index> -hccs_ping -g address <peer IP>`. The cards are
still represented as accelerator rails, but an HCCS network selects the HCCS
protocol rather than the RoCE `-ping` command.

Each node uses the same card rail and host bootstrap concepts as Accelerator
RDMA. The network type is the fabric declaration; it does not require editing
`/etc/hccn.conf`, and the agent refreshes the observed card addresses and link
state automatically. HCCS networks can carry only Compute and are selected
automatically by deployment and card tests once the network is attached.

### Direct Accelerator UB networks

For a 1DMESH fabric within one SuperPod, check that `hccn_tool -g -dev_info -i <card index>` lists UP UB ports on each host. The agent reads the domain, device IDs and endpoint identifiers (EIDs) from `/etc/hccl_rootinfo.json` and matches peers using the driver topology. Ethernet ports and UBoE uplinks are excluded.

Create an **Accelerator UB** network with the **Compute** role and attach both nodes in the same domain. The host handshake can still use the management address. Seeing UB in a single node's topology does not attach a multi-host network. Each participating agent must report UB endpoints.

Cross-host preflight matches endpoints for card pairs that communicate. Multi-host TP requires links between all participating nodes. Cross-host P/D requires links between prefill and decode and between ranks of each multi-host instance. Independent instances of the same role need no direct links to each other. P/D on a single host requires no cross-host UB links.

Cross-host P/D preflight verifies that every pinned card belongs to the selected network. For a rank with automatic card selection, it checks all candidate cards against the rank's peers. If an endpoint is missing or ports disagree, inspect the reported cards and topology on both hosts. When you pin network cards, use those cards for deployment. Matching topology alone cannot establish collective or KV transfer success. Transfers also depend on the container's communication libraries and endpoint configuration.

### Attach to Nodes or Labels

In the network details, click **Attach nodes** in the node table toolbar, select one or more nodes, and click **Save**.

The **Overview** tab lists the nodes of a dedicated network in a paginated table. **Loaded nodes** shows the total number of nodes in the table. The configured label count and **Manage labels** appear below the heading. Each row shows the roles, attachment source and attachment time. For host RDMA networks, the summary shows the node’s resolved bootstrap IP for this network and its HCA port count. Accelerator networks show the bootstrap IP and card count. Use the button before the node name or click the row background to expand it. The expanded row shows the bootstrap interface, per-port addresses and configured overrides, and lets you add or remove HCAs. Ethernet rows show the interface and IP address and indicate when no IP was resolved. Expanded accelerator rows show the RoCE or HCCS address or the directly connected UB card, depending on the selected network type. The port count includes manually assigned ports that are currently unusable. Expand the row to check their status.

Search across pages by part of a node name, UUID, interface name, HCA name, IP address or node label (for example, `rack=east`). The role and attachment source columns each support multiple selections and can be combined with the search. The management network’s resolved nodes table also supports cross-page search and label filtering. Use the row actions to edit or detach a direct node attachment. For nodes attached by label, the source column shows the matching rule. Edit the rule in **Manage labels** above the table. Changing an attachment label affects all nodes matched by that rule.

Open **Manage labels**, enter a label key and value in the form, and click **Save** to add a rule. The same dialog lets you search and detach existing rules, including those that currently match no nodes. Click **Edit** on a rule to fill the form with its key and value, change the fields, and click **Save** to update that rule. Direct attachments that have not resolved to nodes can also be viewed and managed separately.

A network can be attached to any number of nodes and node labels. Each node ultimately uses only one network for each role:

1. Direct node attachments take precedence over label attachments.
2. If multiple networks for the same role match at the same priority, the earliest attachment takes effect. The node details page and the node list on the network details page show an orange exclamation mark beside that node; hover over it to see which networks are not in effect.

Detaching a direct node attachment removes its overrides and causes the node to be resolved again. If a label rule on this network takes over the role, the node stays in the table and its attachment source changes to that label.

**Attach nodes** lets you select multiple nodes at once. Failure for an individual node (for example, a deleted node) does not affect the others. Results are listed for each node, and nodes that are already attached count as successful.

When attaching a Host Ethernet network to a node, you can override the default selector by specifying an interface or IP. For Host RDMA and all accelerator networks, you can specify a bootstrap interface or IP on the node (see the previous sections) and add or remove rails in the node list. Overrides are validated against the agent's reported network inventory; values absent from the inventory also show an orange exclamation mark. You can save even when the node is offline.

**Loaded networks** on the node details page lists the network, interface, IP, and HCAs actually used by this node for each role. **Network inventory** contains the interfaces, addresses, speeds, and RDMA ports the agent reads from sysfs, plus the accelerator ports read with `hccn_tool` on Ascend nodes. Only physical interfaces and virtual interfaces with addresses (bridges, bonds, and VLANs) are reported.

### Management Network

Every node is on the built-in **Management network**. Its address is the local address the node uses to connect to the server (when connecting through 127.0.0.1 or an HTTP proxy, the address of the default-route interface is used instead), reported automatically by the agent. The management network has no corresponding network object and cannot be deleted, modified, or attached; it appears as the first row in the network list. The list and detail header show only the roles the management network carries on at least one node. It carries any role without an attached network. On each node, you can separately disable the management network's permission to carry storage sync, compute traffic, or serving. All are enabled by default, and changes apply only to new instances (administrator access required):

- The node table on the management network details page has a switch column for each role, allowing individual changes. If a role is enabled but already carried by a dedicated network, the switch is marked **Carried by a dedicated network**.
- On the same page, search by name or address, filter by node label, and select nodes (or **Select filtered**) for a bulk edit. For each role, select **Keep / Allow / Deny**. Only the selected roles are changed, and the update succeeds or fails for all nodes together.
- You can also toggle the roles for a node in the **Management network** card on its **Networks** page. When the management network carries serving, traffic goes through the agent tunnel; the serving network forwarder is not enabled.

The **Management network** card also shows the connection source seen by the server. If it differs from the management network address, it is marked **Behind NAT**; this is informational only.

### How Each Role Takes Effect

**Storage sync: confirm the path used by both ends**

Model and image copies between nodes select a network per node pair: a shared storage-sync network takes precedence. Without one, the management network is used only if both ends allow it to carry storage sync. Automatic copying occurs only within the same [sync group](configure-pull-settings.md#同步组); manual sync is not restricted by sync groups.

The receiver listens only on the selected network's IP, and the sender connects from its own IP on that network. Among candidate sync sources, nodes that share a storage-sync network with the target appear first and are recommended.

If the two ends have no usable common path, no direct node-to-node connection is made. Automatic copying skips that source, and the replica pulls the image or downloads the model itself. Manually selecting that source returns `NO_STORAGE_PATH`.

When every direct candidate fails to establish a TCP connection, the server may relay models or images if both nodes allow **storage sync** on the management network and upgraded agents have independent data connections available. For upgraded agent-initiated connections and server-initiated enrollment over SSH, relay uses a data connection separate from the control connection. Private addresses need not be mutually reachable, and random ports need not be individually mapped. Older agents and nodes using a single connection support direct transfer only. Upgrade and enable independent data connections for relay; unavailable data connections never cause archive traffic to fall back to the control connection. Disabling management-network storage sync on either node denies relay. For direct-only operation, keep a shared dedicated storage-sync network and disable that permission.

Relay is only a fallback for TCP connection failure before transfer begins. TLS, token, and transfer-verification failures do not trigger a switch. Disconnected transfers must retry the whole task from the beginning; resume is not supported. Relay retains end-to-end encryption and rate limits. It permits one active task per node and two per server process, sharing an aggregate 64 MiB/s budget per process; lower operator or sync-group limits still apply. **Test transfer connection** for images identifies the direct or relay probe path; server sync logs record the actual model path. See [Peer Sync](peer-sync-models.md).

TCP internal tests below always check real direct connectivity between the selected addresses. Successful relay does not change a failed TCP test. Archive relay does not provide NCCL/Gloo or RDMA connectivity. Compute- and serving-network requirements also remain unchanged.

**Compute: check the network actually used by the entire group**

If all nodes in a multi-node deployment share one compute network, they use it. If there is no compute network shared by all nodes (none are attached, only some are attached, or nodes belong to different compute networks):

- If all nodes allow the management network to carry compute traffic, the entire group falls back to it, and evaluation reports a `COMPUTE_NETWORK_FALLBACK` warning.
- If any node disallows compute traffic on the management network, the deployment is rejected (`COMPUTE_NETWORK_NONE` / `COMPUTE_NETWORK_MIXED` / `COMPUTE_NETWORK_MISMATCH`). To prevent fallback, disable the management network's permission to carry compute traffic on these nodes.

Check the actual communication addresses and devices in the command preview and instance details. Each rank's `VLLM_HOST_IP` uses its own IP on the selected network, and rank 0's address is used as the master. For host networks, NCCL/Gloo is configured for the selected interface. **Compute network** in a multi-node instance's details shows the network, interface, and IP that rank actually used at startup, and indicates fallback when it uses the management network.

Behavior and restrictions by type:

- **Host Ethernet**: Sets `NCCL_IB_DISABLE=1` and uses TCP.
- **Host RDMA**: Sets `NCCL_NET=IB`, provides all HCAs to NCCL and the first HCA to UCX, and exposes `/dev/infiniband` and the required locked-memory permissions to the container. Startup fails if the container cannot see the verbs devices; it does not silently fall back to TCP. Environment variables of the same name set by a template or user still take precedence. runveil (runtime identifier `udocker`) cannot expose RDMA devices to containers and cannot use this type of compute network (`COMPUTE_NETWORK_RUNTIME`).
- **Accelerator RDMA**: Provides HCCL with the bootstrap IP and interface, and mounts the host's `/etc/hccn.conf` read-only. It uses accelerator ports and does not inject `/dev/infiniband`. Ascend multi-node deployments must share an accelerator network (`COMPUTE_NETWORK_ACCELERATOR_REQUIRED`), with at least one usable card on each node (`COMPUTE_NETWORK_NO_CARDS`).
- **Accelerator HCCS**: Selects Mooncake/HIXL's `hccs:device` path for A3/910C, and automatically sets the HCCS initialization and Fabric Memory parameters. It still mounts `/etc/hccn.conf` read-only for the Ascend runtime, while the KV path uses HCCS rather than RoCE.
- **Accelerator UB** mounts `/etc/hccl_rootinfo.json` and `/usr/local/Ascend/driver/topo` read-only for HCCL and selects the `PEER2PEER` link priority. It does not generate or replace HiXLEP configuration required by the image.

PD disaggregation also checks the KV transfer network according to the mode:

- Cross-machine `vllm-ascend-mooncake-hccl` requires an Accelerator RDMA, HCCS or UB network (`PD_NETWORK_ACCELERATOR_REQUIRED`).
- Modes that use UCX or the Mooncake transfer engine (`vllm-nixl-ucx`, `sglang-nvidia-nixl-ucx`, `vllm-mooncake`) cannot use an accelerator network (`PD_NETWORK_HOST_REQUIRED`).
  `vllm-mooncake` uses Mooncake's `rdma` protocol on a Host RDMA network and `tcp` on other networks.
- PD deployments that support sleep cannot use a Host RDMA network for KV transfer (`PD_SLEEP_RDMA_UNSUPPORTED`); creation is rejected. If an RDMA network is attached after creation, the deployment remains unschedulable with the same reason. Ordinary multi-node deployments that use RDMA for collective communication are not subject to this restriction; see the limitations in [sleep / wake](sleep-wake.md).

For specific variables and container arguments, see [Deployment Launch Parameter Sources](../reference/deployment-launch-sources.md#拓扑).

**Serving: verify the forwarding port from the server to the node**

The serving network firewall must allow traffic from the server to `19443/tcp` on the node's serving IP. The agent provides TLS forwarding on this port. The gateway connects using a per-instance token and forwards to the instance's loopback port. Callers continue to use an API key through the gateway and do not access this forwarding port directly.

When a node has a serving network, it is **accessed only through that network, with no fallback to the agent tunnel**:

- After an instance is scheduled to the node and before its container starts, the server connects to this port and completes a TLS handshake. If it is unreachable, the instance fails with a reason.
- If the serving network becomes unreachable for a running instance, requests fail immediately. Check the address and status in **Serving network forwarder** on the node details page; hover over an unreachable status to see the reason.

The server does not bind a source address when dialing; it selects one according to its local routing table. If it has a serving network interface on the same subnet, it usually uses that interface.

Without a serving network, nodes that allow the management network to carry serving use the agent tunnel. If this permission is disabled and no serving network exists, the scheduler does not place instances on the node (`serving_unavailable`).

After networks, attachments, or node labels change, the server sends updated configuration to online nodes. Running instances are unaffected and use the new network only the next time they start.

## Node Proxies and Download Addresses

Node outbound proxies (`http_proxy` / `https_proxy` / `no_proxy`) and model/image download addresses (mirrors, internal proxies, and disabling origin fallback) are not configured here. They are separate from the storage-sync, compute, and serving networks described above. Configure them by node label under Settings → Online pulls, in **Proxy** and **Source rules**, respectively. Node details include a read-only **Pull proxy** card showing the proxy this node actually uses and its dockerd status. For rules, proxies, examples, and troubleshooting, see [Configure Image and Model Pulls](configure-pull-settings.md). For the dockerd proxy on Docker nodes, see the [dockerd section](configure-pull-settings.md#dockerd).

Every 10 seconds, the agent collects transmit and receive rates, errors, and congestion for each interface and RDMA port, as well as node traffic by role. For metric names, labels, and measurement definitions, see [Network Metrics](../reference/network-metrics.md).

- The network inventory and RDMA port tables on the node's **Networks** page show real-time rates for the last two minutes.
- The **Monitoring** tab on network details pages (including the management network) charts that network's traffic, errors, and congestion per node, with selectable periods from 15 minutes to 24 hours.

## Internal Tests

Storage-sync, compute, and management network details pages have an **Internal test** tab. First determine which path you want to verify, then prepare the corresponding tools and scope.

### Select the Test Method and Scope

| Goal | Test method | What it verifies |
|---|---|---|
| Verify connectivity, RTT, or TCP throughput between host addresses | TCP | Selected Ethernet addresses; bootstrap addresses on RDMA networks |
| Check the bandwidth of each host RDMA HCA | RDMA bandwidth (ib_write_bw) | The host's RDMA path; this is not equivalent to validating NCCL inside a container |
| Check reachability between Ascend cards with matching numbers | Card reachability · same-named cards | Only pairs of cards with matching numbers |
| Determine the actual wiring between Ascend cards with different numbers | Card reachability · full card matrix | All card pairs between the selected nodes |

The management network provides only TCP tests, covering all nodes that have reported management network addresses, even if dedicated networks have taken over all of its roles.

Choose which node pairs to test:

- **All pairs**: Covers every node pair. TCP and RDMA bandwidth tests use ordered node pairs: N nodes produce N×(N−1) pairs in N−1 rounds. Up to 128 nodes per test.
- **Ring**: Nodes are arranged in a circle by name. Each tests the next, and the last tests the first, for N pairs. TCP and RDMA bandwidth tests finish in one round, with each node sending and receiving exactly once. Ring is selected by default for more than 16 nodes. Up to 1024 nodes per test.

Ring tests can detect problems with individual nodes or HCAs, but cannot detect connectivity failures that occur only between nonadjacent nodes, such as a fabric split into two halves where adjacent nodes happen to be in the same half. See below for accelerator card pairing and test duration.

### Prepare TCP or Host RDMA Tests

**TCP** connects from the source node's address on the network to a temporary port on the target node's corresponding network address and measures authenticated-handshake RTT. Optionally, it measures throughput for a few additional seconds. Each node sends and receives only one stream per round. On RDMA networks, TCP uses only the bootstrap interface.

**RDMA bandwidth (ib_write_bw)** first checks the HCAs and tools:

- Each node pair starts a server on the target HCA, then connects from the source HCA. HCAs measure bandwidth in parallel. HCA IPs on the same subnet are paired first (including point-to-point /30 and /31 subnets); the rest are paired in order. Extra HCAs fail with “This HCA has no HCA to pair with on the other node”. The handshake uses the target node's bootstrap address.
- RoCE uses an IPv4 RoCE v2 GID, matching the default selection in NCCL 2.21 and later. If the RoCE interface has no IPv4 address, the test reports failure directly rather than letting the tool select a GID itself.
- The tool first uses `ib_write_bw` from the host's `PATH`, then the version bundled with the agent. The bundled version dynamically links to the host's `libibverbs` and `librdmacm` and can run once userspace libraries such as rdma-core or MLNX_OFED are installed. If neither version can run, the affected nodes are listed before the test starts, and the test also fails with “Cannot run ib_write_bw; install perftest”. The package manager installs the userspace libraries along with perftest.

TCP and RDMA bandwidth tests run on the agent host, covering the actual paths for storage sync and Host Ethernet compute networks. They do not validate the NCCL path of inference ranks inside containers. The NCCL version in a custom image or `NCCL_IB_GID_INDEX` may cause a container to select a different GID. If RoCE tests pass but container communication fails, check [NCCL GID and RoCE configuration](https://docs.nvidia.com/deeplearning/nccl/user-guide/docs/env.html#nccl-ib-gid-index) for the image's version. Do not assume that GID index 0 always represents a particular RoCE version.

### Prepare Accelerator RDMA Tests

- **TCP** verifies only the bootstrap addresses used for handshakes; it does not pass through accelerator ports.
- **Card reachability · same-named cards** (`card_ping`, default) has cards with matching numbers on two nodes ping each other, such as `npu3` to `npu3`. It is suitable for routine checks.
- **Card reachability · full card matrix** (`card_matrix`) has every card on one node ping every card on another node. Use it to verify wiring when setting up the network. You cannot determine reachability between different card numbers from addresses alone.

The agent runs `hccn_tool -i <card-index> -ping` for Accelerator RDMA or
`hccn_tool -i <card-index> -hccs_ping` for Accelerator HCCS to test
reachability. UB probes use `hccn_tool -t -ub_ping` with the two facing EIDs. These tests do not measure bandwidth. A reply proves bidirectional reachability, so
each pair of nodes is tested only once: N×(N−1)÷2 pairs for All pairs and N
pairs for Ring.

UB tests probe only card pairs with matching direct endpoints. Pairs without a match appear as “Not tested” and do not count toward the probe total. Empty rounds are skipped.

Tests stagger nodes and cards across rounds, with each card sending only one ping at a time. An unreachable probe waits up to 3 seconds per round. Estimated duration is based on the number of rounds, not the sum of all individual probes. Use the following table to choose the scope:

| 24 nodes × 8 cards | Probes | Rounds | Maximum duration |
|---|---|---|---|
| Ring + same-named cards | 192 | 1 | 3 seconds |
| Ring + full card matrix | 1536 | 8 | 24 seconds |
| All pairs + same-named cards | 2208 | 12 | 36 seconds |
| All pairs + full card matrix | 17664 | 96 | 4.8 minutes |

When the selected nodes have no card pairs to probe, both estimation and start return `NETWORK_TEST_NO_PROBES`. No run is created. Check the accelerator ports and network attachments. If card names do not match, try the full card matrix.

The form shows the node count, probe count, round count, and estimated maximum duration. A combination cannot start if rounds × 3 seconds exceeds 10 minutes (`NETWORK_TEST_TOO_LONG`). Reduce the scope or switch to Ring or same-named cards.

### Start a Test

1. Select the test method, **Nodes** (all nodes on the network, selected nodes, or filter by label), and **Pairs** (All pairs or Ring). At least two nodes are required. To test TCP throughput, select **Measure throughput** and set the seconds per pair.
2. Check the address, HCA, and tool notices before starting: nodes without an address (bootstrap for RDMA) or a usable HCA are listed. For card tests, also check the estimated duration. Correct configuration that affects this test, then click **Start test**.
3. Wait for the results. Inspect the node-pair measurements, or open the issue summary to locate affected pairs. Use the result descriptions below to fix wiring, addresses, or tools. Run the same scope again to confirm the problems are resolved.

Each network retains its 10 most recent results. Tests in progress when the server restarts are marked as interrupted.

### View TCP and RDMA Bandwidth Results

The results show the latest test start date and time in the browser’s time zone. Summary cards show the test scope and outcomes. Card connectivity tests report card-pair counts.

All pairs opens the **Global matrix** by default. Rows identify source nodes and columns identify targets. Each cell represents one direction. The headers stay visible as you scroll. Hover over a truncated name to see it in full. Filter by source name, target name, and one or more statuses together. For example, selecting only partial results shows RDMA pairs for which some rails passed and others failed in the same direction. Ring tests list the directed pairs that were tested. Drag the horizontal scrollbar at the bottom of the matrix to inspect other target nodes, or focus a cell and use the arrow keys.

**Average RDMA bandwidth** includes only the rails that passed. If three rails measure 90, 95, and 100 Gbps and the fourth fails, the pair shows 95 Gbps with 3/4 rails passed. A pair with no passing rails has no bandwidth reading. Click a result or press Enter to inspect the HCAs and IP addresses at both ends of each rail, its bandwidth, and any failure reason. TCP shows the measured throughput for that direction when throughput testing is enabled, or reachability when only connectivity was tested.

The count on **Issue summary** is the number of distinct problems grouped by node, HCA, and reason. Expand a problem to see the affected directed pairs, then select a pair for details.

An administrator can select **Remove HCA** on a failed rail to change the port selection for this network. By default, confirming removes the named port from every node attachment on this network that currently uses it. For an issue confined to one node, select the option to remove it from that node only. If any affected node would lose its last HCA, the entire operation is rejected. Check the resulting HCA lists in the network overview. The physical ports keep their settings and running instances continue to use their startup configuration. Existing test results retain their original measurements. Rerun the same scope to verify the new configuration.

### View Accelerator Card Reachability Results

The full card matrix helps you decide which cards to select for deployment. When testing only same-named cards, “All same-named” only proves reachability between cards with matching numbers; it does not establish reachability for other combinations. Results represent only the moment of the test. Retest after wiring or links change.

| Shape | Meaning | Conclusion |
|---|---|---|
| All cards | Every card pair is reachable | Any combination of card numbers can be used |
| Same-named only | Only cards with matching numbers are reachable (direct wiring by card number, or separate planes by card number) | Select the same card numbers at both ends |
| Partly tested | Some UB card pairs lacked matching endpoints and at least one tested pair answered | Check both inventories and the measured results |
| Partly reachable | Only some pairs answered, without a same-name pattern | Wiring is irregular; select cards based on each node pair's results |
| None | No tested card pair answered. Skipped pairs remain untested | Check accelerator port links and addresses |
| Not tested | A node is offline, has no cards, has no matching card numbers, or has no matching UB endpoints | Check the reason for that node pair |

Node-pair status is determined by shape: All cards and Same-named only both support deployment and count as **Passed**; Partly reachable and Partly tested count as **Partial**; None and Not tested count as **Failed**.

If most node pairs have the same shape, the results give the corresponding conclusion and identify pairs that differ to help locate wiring or configuration problems. In the node-pair overview, All pairs shows a node × node table, and Ring shows a list; each cell displays that pair's shape.

Click or press Enter to open a node pair: the full card matrix shows a source-card × target-card grid, while same-named cards shows a list of individual pairs. Hover to see both addresses, RTT, or the failure reason. When testing only one node pair, this grid is shown directly.

<!-- translation-source-sha256: 51bfbaa0eaf8df0684e8466c9fe4f5b46218c11fcba5b700eacd9ddf07af8e52 # Configure Node Networks -->

<!-- translation-source-sha256: f86ca878e35d506706467b3701dd69cea29e7f8d9eb2cb5292bfe1c53eeef018 ## Listen Addresses and How Others Connect -->

<!-- translation-source-sha256: 398803ab117d7ca6d95410e3b3f2a631375fd2dd42acb3a3c864504c64fa7fc0 ## Networks -->

<!-- translation-source-sha256: e29db6c90ea54bf69cc9862576dd61beb68a020bc9f3e886444f89f88ad7ef9a ### RDMA Networks: Automatic Bootstrap and HCA Inference -->

<!-- translation-source-sha256: 2720319769851e50cdba66e5751c0889f113636e1555450f7b373cea1191e52a ### Accelerator RDMA Networks: Ports Built Into Accelerator Cards -->

<!-- translation-source-sha256: 0fb560905054db1c05783b855f3deccc5bbc6f01dde86d695b7f4cb8d682a258 ### Accelerator HCCS Networks: A3/910C LingQu Fabric -->

<!-- translation-source-sha256: 9dfcfc987fdac30603a8991644a005c42c863787c297351bdb6131b0a33a5854 ### Direct Accelerator UB networks -->

<!-- translation-source-sha256: f68edbf2f301185dff62c96d90f43e534330ed9a2d512db6135bc599392ac7b8 ### Attach to Nodes or Labels -->

<!-- translation-source-sha256: c3136ed3923b073bb6353e84976ce0b3ad560b20d3fae18cea73d0b5e16c6f61 ### Management Network -->

<!-- translation-source-sha256: 0134ce7f926e34f382f2f6a41bb83a087125cf04b38b11b879c313ace7226e82 ### How Each Role Takes Effect -->

<!-- translation-source-sha256: f4d28139b4d5ffe22f969a2e82a105e335f04b849682783557daaad2bce9e1a6 ## Node Proxies and Download Addresses -->

<!-- translation-source-sha256: a5c5abd191d70bdb36cbf7f045ffdaf9fbffe1630fb73a230dabe788485b6c7f ## Internal Tests -->

<!-- translation-source-sha256: 983faa02172551ad56ac40f9510358512a0c1ab9b2481994f00589059405b0c5 ### Select the Test Method and Scope -->

<!-- translation-source-sha256: 2fc0ec62b4c6a3be0ed677ccb932ec77b792f2a7acd690bd1242bee457a2641f ### Prepare TCP or Host RDMA Tests -->

<!-- translation-source-sha256: b11a758a7e4dbf2ba80059bc8173641ac1c58e3a84956091027f2723876412ae ### Prepare Accelerator RDMA Tests -->

<!-- translation-source-sha256: 6e819baf37cc033ab44953d750e83cbb810249809470476402dae3eb094ec5b1 ### Start a Test -->

<!-- translation-source-sha256: e3d1fe28d0b35e820330c39f628e2dc6ace0adcb28a2ea1c6383e929acf5e5dd ### View TCP and RDMA Bandwidth Results -->

<!-- translation-source-sha256: 4af56421dadd370bc5a29bf5161ea4951e2fb49d8bb27c1ee3f1fe8631cbf6e5 ### View Accelerator Card Reachability Results -->
