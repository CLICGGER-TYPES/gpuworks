# PD Disaggregation Deployment

**Use cases**: With long prompts (thousands of tokens) and high concurrency, prefill competes with decode and makes output unstable. Split inference into separate prefill and decode instance groups, optionally across machines.

After completing this guide, you can call the model through a single service name and confirm from handoff events and request details that prefill participated in the request.

**Prerequisites**:

- You are familiar with ordinary deployment. See [Deploy Models, Select GPUs, and Interpret Scheduling Results](deploy-models.md).
- Your hardware and engine meet the requirements of the selected PD mode: `vllm-nixl-ucx` targets NVIDIA and AMD, `vllm-ascend-mooncake-hccl` targets Ascend, `vllm-mooncake` targets Moore Threads S4000 and Hygon DCU (it needs the Hygon vLLM 0.21 image; see [Hygon DCU](#海光-dcu)), `sglang-ppu-mooncake-ipc` targets PPU (P and D must be on the same node), `sglang-ppu-mooncake-rdma` and `vllm-ppu-mooncake-rdma` target PPU with the KV over RoCE NICs (across nodes too), `sglang-hygon-mooncake-rdma` targets SGLang on Hygon DCU with the KV over RDMA NICs (see [Hygon SGLang over Mooncake RDMA](#海光-sglang-经-mooncake-rdma); unverified), and `sglang-nvidia-nixl-ucx` targets SGLang on NVIDIA with the KV over UCX.
- Select `sglang-nvidia-mooncake-rdma` for NVIDIA Mooncake RDMA. This mode supports only `docker` and `nerdctl`. Every node needs NVIDIA peer memory, a routable address and an HCA on the shared `host_rdma` compute network. Configure this unverified mode manually. Check Mooncake logs and the selected HCAs’ transmit and receive counters during validation.
- PPU Mooncake modes: the nodes are on a host RDMA compute network and have `alixpu_peermem` loaded (see [PPU KV over RDMA](#ppu-经-rdma-传-kv)).
- `sglang-hygon-mooncake-rdma`: the nodes of P and D share one host RDMA compute network (even on a single node).
- In the NVIDIA and Hygon modes, KV travels over the compute network when P and D are on different machines; RDMA or Ethernet can be used. In Ascend mode, cross-machine deployments require a shared Accelerator RDMA, HCCS or UB network, and the NPUs hosting prefill and decode must be mutually reachable over that accelerator network. For configuration and validation, see [Configure Node Networks](configure-networks.md).

PD disaggregation splits inference for one model into two instance groups: prefill instances process only the prompt, and decode instances retrieve their KV and then generate tokens one by one. Externally, it remains
one deployment with one service name. Send requests to `/v1` as usual; the gateway coordinates the two instance groups. For the design and tradeoffs, see
[ADR 0028](../adr/0028-pd-disaggregated-deployment.md).

```mermaid
sequenceDiagram
    participant C as "Client"
    participant G as "GPUWorks Gateway"
    participant P as "Prefill Instance"
    participant D as "Decode Instance"

    rect rgb(235, 244, 255)
        note over C,D: "Sequential Handoff (vLLM NIXL / Mooncake)"
        C->>G: "POST /v1/chat/completions"
        G->>P: "Send full prompt (max_tokens=1)"
        P-->>G: "Return kv_transfer_params"
        G->>D: "Forward request with kv_transfer_params"
        D->>P: "Pull KV over compute network (RDMA / TCP)"
        P-->>D: "Return KV Cache"
        D-->>G: "Stream generated tokens"
        G-->>C: "Stream final response"
    end

    rect rgb(240, 250, 240)
        note over C,D: "Concurrent Handoff (SGLang NIXL / Mooncake / IPC)"
        C->>G: "POST /v1/chat/completions"
        par Dispatch concurrently with bootstrap metadata
            G->>P: "Dispatch request (Prefill only)"
        and
            G->>D: "Dispatch request (Wait for KV and Decode)"
        end
        D->>P: "Pull KV using bootstrap metadata"
        P-->>D: "Transfer KV Cache"
        D-->>G: "Stream generated tokens"
        G-->>C: "Stream final response"
    end
```

## When to Use It

- Benefits are greatest with long prompts (thousands of tokens) and high concurrency when prefill competes with decode and destabilizes output. For very short prompts, KV transfer overhead may outweigh
  the benefits. The mean prompt length on the service page's PD card can help you decide.
- For cross-machine NVIDIA deployments, compare RDMA and Ethernet handoff overhead. Do not apply the conditions that allow Ethernet to Ascend mode.
- In NVIDIA mode, P and D can use separate cards on the same node to verify functionality, but this does not represent cross-machine performance.

## Deploy

1. On the deployments page, select **PD disaggregation** under **Node Placement**, then select a PD mode. Available modes come from the engine profiles: vLLM offers `vllm-nixl-ucx` (NVIDIA, AMD),
   `vllm-ascend-mooncake-hccl` (Ascend), `vllm-mooncake` (Hygon and Moore Threads), and `vllm-ppu-mooncake-rdma` (PPU, RDMA); SGLang offers `sglang-ppu-mooncake-ipc` (PPU, same node),
   `sglang-ppu-mooncake-rdma` (PPU, RDMA), `sglang-hygon-mooncake-rdma` (Hygon, RDMA, unverified), `sglang-nvidia-mooncake-rdma` (NVIDIA, RDMA, unverified), and `sglang-nvidia-nixl-ucx` (NVIDIA, UCX).

2. Choose the placement mode (see [Automatic and Manual Placement](#自动放置与手动放置)), set TP separately for prefill and decode, then add instances one by one. In manual mode select a node for each instance and optionally pin cards; in automatic mode an instance may leave its node out and the platform picks it. Each mode has TP rules: `vllm-nixl-ucx` requires
   decode TP ≥ prefill TP, `vllm-ascend-mooncake-hccl` requires the reverse; for the other modes the platform does not compare TP, and the engine pairs unequal TPs itself; a pairing it cannot make fails the instance's start or its first handoff, and the instance log says why. `sglang-hygon-mooncake-rdma` and `sglang-nvidia-mooncake-rdma` also require decode PP to equal prefill PP or be 1 (see [Hygon SGLang over Mooncake RDMA](#海光-sglang-经-mooncake-rdma)).
   When creating a deployment, each of the P and D roles needs at least one instance.

3. To span an instance across multiple nodes, select **Add Node** under that instance. The first node is the leader (serving external requests), and the rest are followers. You must specify TP in this case,
   with TP × PP divided evenly among the nodes. The platform waits until the model and image are ready on every node before starting all ranks together.

4. Select the failure handling policy for the mode so that you do not mistake a successful request for a successful PD handoff:

   | Mode | When P Is Unavailable | When Decode Fails to Retrieve KV |
   |---|---|---|
   | `vllm-nixl-ucx`, `vllm-ascend-mooncake-hccl`, `vllm-mooncake` | Decode completes locally by default (`fallback: decode`); returning 503 (`fail`) is also available | Returns an error by default (`kv_load_failure: fail`); local recomputation (`recompute`) is also available |
   | `sglang-nvidia-nixl-ucx`, `sglang-hygon-mooncake-rdma`, `sglang-nvidia-mooncake-rdma`, `sglang-ppu-mooncake-ipc`, `sglang-ppu-mooncake-rdma` | Only returning 503 is supported; decode cannot perform prefill independently | This setting is unavailable |
   | `vllm-ppu-mooncake-rdma` | Only returning 503 is supported (fallback is unverified) | This setting is unavailable |

   Mode, TP, PP, and KV load failure policy cannot be changed after startup; clone the deployment to change them. Confirm these selections before submitting.

   A template can declare the PD layout: when you select such a template, the form switches to **PD disaggregation**, selects the template's mode, and fills in each role's TP and PP and the instance rows.
   Where an instance spans several nodes, the rows use manual placement with empty follower slots, and you only pick the nodes; when the template ships its own launch command, the command editor is already filled in (manual mode, still editable). For how to write it, see [Inference Catalog Syntax · PD Layout and Manual Command](../reference/inference-catalog-spec.md#pd-版式与手工命令).

5. In Ascend mode, KV uses the selected accelerator network: 910B/910 uses the NPUs' built-in RoCE ports, A3/910C LingQu uses HCCS, and direct 1DMESH links within one SuperPod can use UB. For cross-machine deployment, these nodes must share an Accelerator RDMA, HCCS or UB network (see
   [Configure Node Networks](configure-networks.md)); otherwise, the deployment is rejected. The NPUs hosting prefill and decode must also be mutually reachable over that network. Use
   `hccn_tool -i <card-index> -ping -g address <peer-ip>` for RoCE or
   `hccn_tool -i <card-index> -hccs_ping -g address <peer-ip>` for HCCS. Use
   `hccn_tool -i <card-index> -lldp -g` to inspect the peer of a RoCE port.

   Cross-host UB preflight matches direct endpoints for communicating card pairs. Every pinned card must belong to the selected network. Automatic placement also checks all candidate cards. P/D on a single host requires no cross-host UB links.

   If two machines are directly connected by card number without a switch, P and D must select matching card numbers that are actually connected.
   Run **Card reachability · full card matrix** under the network's **Internal test** to check cabling.
   For each card pair, the system uses the newest valid result from completed tests within 24 hours that match both port addresses.
   If P and D each have one single-node instance with one pinned card, a measured unreachable pair blocks evaluation and creation with `PD_CARD_NETWORK_BLOCKED`.
   Layouts with multiple cards or instances still receive a warning. If valid results are missing, the platform prompts you to retest and allows submission.

6. The preview shows placement, GPU memory, and complete commands for each instance. KV Offload applies only to prefill; decode does not attach a KV cache layer. Do not include
   `--kv-transfer-config` or `--kv-offloading-size` in custom arguments; the platform rejects them.

7. Submit the deployment. In its details, confirm that both P and D roles reach their desired ready counts, then check the handoff self-check result in the prefill instance timeline.
   Send a request through Playground or `/v1/chat/completions`, then check the prefill instance and fallback reason in request details.
   For the vLLM modes, which use sequential handoff, you can also see the “PD prefill” phase. If a fallback reason appears, a successful response does not confirm that disaggregation took effect.
{.steps}

API form: `placement.pd` in `POST /api/v1/deployments`. See the [API Reference](../reference/api.md) for fields.

To write the launch command yourself, click **Edit Command Text** in the command preview. The editor starts from a script the server generates: the prefill and decode commands sit in a
`case` that branches on `${GPUWORKS_PD_ROLE}`, and values known only per instance, such as the side channel address and port, come from variables or from environment variables the platform injects. The command must reference
`${GPUWORKS_PD_ROLE}` (and `${GPUWORKS_NODE_RANK}` or `${GPUWORKS_HEADLESS}` when an instance spans several nodes); otherwise evaluation and creation return
`MANUAL_COMMAND_RANK_BLIND`. See [Manual Commands for Multi-Node and PD Deployments](../explanation/launch-config.md#多机与-pd-的手工命令).

### Kernels that hang UCX

> [!WARNING]
> **Some Linux kernels cause UCX/NIXL to block indefinitely while reading IPv6 routes** (measured on Ubuntu `5.15.0-198` and `-203`). If you manually place `vllm-nixl-ucx` or `sglang-nvidia-nixl-ucx` on an affected node without disabling IPv6 host-wide first, the engine hangs while initializing NIXL, spins one CPU thread at 100%, and the instance never starts.

`vllm-nixl-ucx` and `sglang-nvidia-nixl-ucx` move the KV over the UCX that NIXL bundles. On some kernels (measured on Ubuntu 5.15.0-198 and -203) UCX 1.20-1.22 cannot
find the end of its IPv6 route dump and blocks for good: the engine hangs while initialising NIXL, one thread spins at 100% CPU, and the instance never starts.
The agent probes for this:

- The node detail shows the notice "UCX/NIXL hangs on this node (PD disaggregation unavailable)" with the kernel release and copyable fix commands; the **Diagnose**
  report lists `ucx_netlink_hang` too. A node without the problem has no such field, and after a fix the notice goes away by itself at the next probe (every 15 minutes).
- Automatic placement (including later re-placement and rescheduling after a node loss) **skips** such a node: when the KV goes over an Ethernet parameter network (the
  management network included), no PD instance is put on it. If skipping leaves no node, the usual `UNIT_PLACEMENT_NONE` is returned, with `ucx_netlink_hang` (how many
  nodes were left out) and `ucx_netlink_nodes` (the first few names) in its `params`; the event of a rescheduling that finds no node lists them too.
- When you name the nodes yourself (`placement_mode: manual`), such a node is neither refused nor swapped: evaluate warns (`PD_UCX_NETLINK_HANG`, `params` carry
  `nodes`, `fixes` and `fix`), the deploy form lists the fix commands to copy under that warning in the evaluation summary, and the deployment is created; unless you fix the node first, the engine will likely never finish starting.
- On a host RDMA parameter network nothing is skipped, only warned more softly (`PD_UCX_NETLINK_HANG_RDMA`), because UCX is then held to RDMA transports and may never run that check.
- The fix: turn IPv6 off for the **whole host** on that node (this stops the host using IPv6 altogether; turning it off on single interfaces does not help). Right away,
  until the next reboot:

  ```bash
  sudo sysctl -w net.ipv6.conf.all.disable_ipv6=1 net.ipv6.conf.default.disable_ipv6=1
  ```

  And to keep it across reboots:

  ```bash
  printf 'net.ipv6.conf.all.disable_ipv6=1\nnet.ipv6.conf.default.disable_ipv6=1\n' | sudo tee /etc/sysctl.d/90-gpuworks-ucx.conf && sudo sysctl --system
  ```

  It is fixed upstream in openucx/ucx #12182; once a UCX release that carries it ships in NIXL the workaround is no longer needed. The cause and the trade-off are in
  [ADR 0028](../adr/0028-pd-disaggregated-deployment.md).

### Same-host PPU IPC

`sglang-ppu-mooncake-ipc` requires the Mooncake IPC patch in the image. When the catalog explicitly marks the image as unsupported, both evaluation and creation return `PD_IMAGE_UNSUPPORTED`. For Qwen3-0.6B on PPU, select the patched `hggc13.0-sglang0.5.13-r3`. Both `hggc13.0-sglang0.5.23-r1` and the automatically selected `hggc13.0-sglang0.5.23-r6` lack this patch. For a custom image with no declaration, check its IPC support before deployment.

### PPU KV over RDMA

`sglang-ppu-mooncake-rdma` and `vllm-ppu-mooncake-rdma` use Mooncake to read and write the cards' memory directly through the host's RoCE/IB NICs, so:

- The nodes must be on a **host RDMA** compute network, even for a single-node deployment: only then do the instances get `/dev/infiniband`, unlimited locked memory, and
  `IPC_LOCK`, and the KV uses the HCAs that network declares (SGLang's `--disaggregation-ib-device`, vLLM's `device_name`). Otherwise the deployment is rejected with
  `PD_NETWORK_RDMA_REQUIRED`.
- Every node must load the PPU peer memory module `alixpu_peermem`; without it the NIC fails to register the cards' memory (Mooncake logs
  `Failed to register memory ... Bad address`). Run on the node:

  ```bash
  modprobe alixpu_peermem && echo alixpu_peermem > /etc/modules-load.d/alixpu_peermem.conf
  ```

  The second half loads it at boot. The **GPUDirect RDMA** column in the node's **Health checks** shows each card's state (not loaded is a warning; the card stays schedulable),
  and the **Diagnose** report lists it as well. A manual placement on a node without the module is rejected (`PD_PEER_MEMORY_MISSING`, with the fix command); automatic placement skips those
  nodes, and when nothing fits after skipping them returns `PD_PEER_MEMORY_NONE`, stating how many nodes were left out for it.
- vLLM's MooncakeConnector answers the prefill without handoff parameters, so the gateway composes the decoder's
  `kv_transfer_params` itself from the prefill instance's KV endpoint (`remote_engine_id`, `remote_bootstrap_addr`, and one `transfer_id` per request).
- Neither mode can be sleepable: KV cache memory registered with the NIC cannot be allocated again after waking (`PD_SLEEP_RDMA_UNSUPPORTED`).

## Automatic and Manual Placement

A PD deployment has the same two placement modes as a single-node or multi-node one:

| Mode | Who chooses nodes and cards | How to use it |
|---|---|---|
| **Automatic** | The platform picks the nodes (at creation from free cards, and again when a unit starts and no longer fits); the scheduler picks the cards at launch and they are not written into the placement | `placement_mode: "auto"`; instances in `placement.pd` may omit `node_uuid`. Instances that name a node stay where they are and the platform fills in only the ones that do not |
| **Manual** | You. You write each instance's node (and optionally its cards) and they are pinned as written | Omit `placement_mode`, write `node_uuid` on every instance and `gpus` where needed |

PD deployments that existed before the upgrade are manual. The deployment's `placement_mode` shows the current mode, and `PUT /api/v1/deployments/{id}/placement-mode` switches between the two without restarting instances. Switching to automatic drops every instance's pinned cards, which the scheduler then picks at launch.

### How Automatic Placement Chooses Nodes

P and D exchange KV, so all instances of the PD deployment are chosen inside one compute network and one GPU architecture, and every instance without a node is picked in one go:

1. A group is chosen first: RDMA networks before Ethernet, then the group with more nodes that already hold the model file.
2. Inside the group the placement strategy allocates; PD defaults to `binpack`:
   - **Pack (`binpack`)**: when one node has the free cards for all the instances, they all go on that node and no KV crosses the network; otherwise the instances fill the nodes already in use first and use as few nodes as possible.
   - **Spread (`spread`)**: each instance takes the node with the most free cards, and prefill and decode avoid sharing a node where they can.
3. Nodes that already hold the model file come first under both strategies.

The nodes chosen first pass the ordinary PD validation (mode, TP rule, whether the compute network can carry KV). When no group can take the deployment, creation returns 409 `UNIT_PLACEMENT_NONE` with parameters saying how many nodes each check left out.

Each automatically placed instance must fit on one node. An instance with `followers` (spanning nodes) must name its nodes; a request with such an instance and no nodes returns 400 `AUTO_PLACEMENT_PD_MULTI_NODE`.

For an automatic PD request, the evaluate endpoint returns `auto_placed: true` and previews the nodes that would be picked now; creation picks again.

### Choosing Again When an Instance Starts

The nodes picked are written into the placement, and afterwards the instances are matched, their networks resolved, and node-loss rescheduling and drain applied as usual. When an instance needs to start and has no running instance, the platform plans it again with the current free cards:

- Its nodes are online and can take it: it starts as is.
- Its nodes were cordoned, no longer meet the node requirements, or would refuse the launch (another deployment holds the cards): only the ranks of that instance that do not fit move to other nodes, and the deployment's other instances are neither moved nor restarted. The timeline records `UNIT_PLACED` (`role`, `unit`, `from`, `to`, `reason`).
- Nowhere to go: it keeps its nodes, keeps waiting, and the platform looks again every minute.
- An offline node still follows the wait time in [Reschedule Replicas on Node Loss](node-failover.md), and a drain still starts the new instance before switching; both are the same for automatic and manual deployments.

### Cards Pinned by Manual Placement Are Held

When the cards a manual placement pins are held by other deployments, the instance does not use other free cards on the same node; it waits until the pinned cards are free. The scheduling reason in `DEPLOYMENT_UNSCHEDULABLE` is then `pinned_gpus_unavailable`: it gives the node, the pinned card indexes, and the deployments holding them with the state of their instances on those cards (starting, running, asleep, being removed and so on; only the deployments of this deployment's tenant are named, and other tenants' are only counted), instead of only saying that there are not enough free whole cards. A single-node deployment whose pinned cards are held gets the same reason. To resolve it, stop or move the deployments holding the cards, or switch this deployment to automatic placement so the platform uses free cards. When a pinned card is held by a process outside the platform, is not healthy, or is free but still does not fit (memory, sharing), the scheduler's original reason applies.

## Hygon DCU

`vllm-mooncake` uses vLLM's built-in MooncakeConnector, and the KV is moved by the Mooncake transfer engine that Hygon builds for DTK.

- **Image**: Select the built-in Hygon vLLM 0.21 image `gpuworks/gpuworks-runner:dtk26.04-vllm0.21.0-r4` for PD. Some K100 / BW specs default to vLLM 0.18.1 for ordinary deployments.
  In `-r1`, the connector did not report failed KV pulls: decode still returned 200 with wrong content, `kv_load_failure` did not take effect, and the failed blocks stayed in the prefix cache; r2 fixes this, so do not use r1 for PD deployments.
  `-r2` does not support the hybrid models below; `-r3` runs them but can occasionally zero blocks that are receiving remote KV, so decode answers wrongly; use r4 for hybrid models.
  The Hygon vLLM 0.18.1 r2 image lacks Mooncake. If evaluation or creation returns `PD_MOONCAKE_IMAGE_UNSUPPORTED`, switch to the image above or disable PD disaggregation.
- **Transfer protocol**: The platform chooses it from the compute network shared by P and D: `rdma` on a host RDMA network, and `tcp` on Ethernet, the management network, or a single host.
- **TP**: The platform does not compare them. Only equal TPs have been verified on real hardware; whether unequal TPs pair depends on the vLLM and Mooncake versions in the image, and a pairing that fails shows up at the instance's start or its first handoff.
- **GDN hybrid models** (models with linear attention or Mamba layers, such as Qwen3.5, Qwen3.6 and Qwen3.8): They need the r4 image.
  vLLM turns off its hybrid KV cache manager whenever a KV connector is configured, and these models cannot start without it, so the platform adds
  `--no-disable-hybrid-kv-cache-manager` based on the `layer_types` in the model's `config.json`; a deployment that states `--disable-hybrid-kv-cache-manager` or `--no-disable-hybrid-kv-cache-manager` itself keeps its choice.
  The KV moves as whole pages, and prefill computes up to the second-to-last prompt token while decode recomputes the last one, so decode's `local_compute` counts 1 more token per request.
  On r2 both P and D fail to start with these models (`Hybrid KV cache manager is disabled but failed to convert the KV cache specs to one unified type`).
- **Handoff**: The prefill instance starts a bootstrap server (one extra port of that instance), where each TP rank registers its address.
  Before the gateway first uses a prefill instance, it queries that server for the instance's engine id and caches it; for each request it then generates a transfer id
  and writes it into the `kv_transfer_params` sent to prefill and to decode, and decode pulls the KV from prefill accordingly.
  If the query fails or some TP rank has not registered yet, the gateway skips that prefill instance; when no instance is usable, it applies `fallback` and records the reason `prefill_no_bootstrap`.
- **Self-check**: The connector does not export transferred bytes, so the handoff self-check judges only whether decode answers normally, and records the transport as `unmeasured`.
- **Sleep**: As with NIXL, a sleepable deployment cannot use a host RDMA compute network.
- **Moore Threads** also uses `vllm-mooncake`. The MTT S4000 was tested on one node with two cards at TP 1, vLLM 0.28.1, Mooncake over TCP, and the NHD KV layout. The Hygon image instructions apply only to DCUs.
- **Verification status**: Verified on Hygon K100 (two cards in one node, TP 1, Docker and runveil); cross-node, the `rdma` protocol and TP > 1 are not verified.
  GDN hybrid models are verified on K100 with Qwen3.5-0.8B and `hygon/Qwen3.8-27B-Channel-INT8-w8a8` (two cards in one node, TP 1, `tcp`): the output is identical to a deployment without PD,
  and on a failed pull `fail` returns 500 while decode keeps serving and `recompute` recomputes the correct result; not verified on BW.

### Hygon SGLang over Mooncake RDMA

`sglang-hygon-mooncake-rdma` uses SGLang's Mooncake transfer backend on Hygon DCU (Hygon's SGLang builds for DTK carry the Mooncake transfer engine), and the KV moves over the host's RDMA NICs.
P and D receive the request concurrently and the gateway does not wait for prefill, the same handoff wire as `sglang-nvidia-nixl-ucx`. **This mode is unverified**: evaluation gives a `PD_UNVERIFIED_COMBINATION` warning, and it has not yet been run end to end on the platform.

- **Network**: The nodes must share one **host RDMA** compute network, even on a single node; otherwise `PD_NETWORK_RDMA_REQUIRED` is returned. A sleepable deployment cannot use such a network (`PD_SLEEP_RDMA_UNSUPPORTED`).
  No PPU-style module such as `alixpu_peermem` is needed.
- **TP**: The platform does not compare prefill TP with decode TP. SGLang pairs the roles by their attention TP (TP divided by the attention-dp and attention-cp degrees), which the platform cannot see,
  and the engine handles unequal widths; a pairing it cannot handle makes the decode instance fail at start, and its log gives the reason.
- **PP**: Decode PP must equal prefill PP or be 1 (each decode rank then pulls KV from every prefill pipeline stage); otherwise `PD_PP_DECODE_MISMATCH` is returned.
- **Multi-node instances**: Only the prefill instance's leader starts the bootstrap server, and followers register with it on its port. The platform gives each rank its own port
  (`${GPUWORKS_PD_SIDE_CHANNEL_PORT}`, usually a different number on each), but the SGLang command the platform composes hands a follower the leader's port, without depending on SGLang's own
  sync of the leader's port to every rank (0.5.13 and later). A manual command likewise writes `--disaggregation-bootstrap-port ${GPUWORKS_PD_LEADER_SIDE_CHANNEL_PORT}` on every rank.
- **Environment variables injected by the platform**: only the generic network variables, as for other modes. An instance that spans several nodes gets, on a host RDMA network, `NCCL_IB_HCA` (`device:port`, comma-separated) and
  `NCCL_SOCKET_IFNAME` (the network's interface, which a per-node override may make a name such as `bond1`); a single-node instance gets neither, and the script below then stops with an error. Every PD rank has the launch variable `${GPUWORKS_PD_SIDE_CHANNEL_HOST}` (the address of this rank's node on the network P and D share).
  When the platform composes the command from structured parameters it also writes `--disaggregation-ib-device` (device names, port suffix stripped).
- **Variables a template script derives**: what the Hygon build of SGLang further needs, `MC_TE_FILTERS` (Mooncake's device filter), `ROCSHMEM_ALLOWED_IBV_DEVICES` and
  `ROCSHMEM_BOOTSTRAP_SOCKET_IFNAME` (so ROCSHMEM, which DeepEP uses between nodes, uses only this network) and `SGLANG_HOST_IP` (the address registered with the bootstrap),
  is not injected by the platform; the template's `manual_command` derives it from the generic variables above:

  ```sh
  : "${NCCL_IB_HCA:?needs a multi-node instance on a host RDMA network}" "${NCCL_SOCKET_IFNAME:?needs the network interface}"   # a command substitution swallows set -u, so check first
  IB_DEVICES=$(printf '%s\n' "$NCCL_IB_HCA" | tr ',' '\n' | sed 's/:.*//' | awk 'NF && !seen[$0]++' | paste -sd, -)
  export MC_TE_FILTERS="$IB_DEVICES" ROCSHMEM_ALLOWED_IBV_DEVICES="$IB_DEVICES"
  export ROCSHMEM_BOOTSTRAP_SOCKET_IFNAME="$NCCL_SOCKET_IFNAME" SGLANG_HOST_IP="${GPUWORKS_PD_SIDE_CHANNEL_HOST}"
  ```
- **Default environment**: `SGLANG_ENABLE_HEALTH_ENDPOINT_GENERATION=0`, so the health check does not trigger a generation: a generating check queues a fake request on the prefill side, and a large model's first requests are slow.
- **Scaling**: Both P and D must keep instances; prefill cannot be scaled to 0.

## During Operation

### Status

The deployment shows **Not ready / Partially ready / Running**, derived from each role's desired and ready counts. Prefill intentionally scaled to 0 is not counted as missing.

### Self-Check

After each prefill instance first becomes ready, the platform automatically performs one handoff through the gateway and records
`PD_HANDOFF_VERIFIED` in that instance's timeline (transport is rdma, tcp, local, or unmeasured). If the compute network is RDMA but no RDMA traffic is observed, it records
`PD_HANDOFF_NOT_RDMA`. If the handoff fails, it records `PD_HANDOFF_FAILED`.

### Scale

Open **Scale roles** in deployment details to change the instances for each role (`PUT /api/v1/deployments/{id}/pd`). Removed instances drain before stopping.

- For an automatically placed deployment, new instances may omit their nodes: the platform puts them in the network and architecture the existing instances are in and picks by the placement strategy. Instances that name a node are placed as written and pass the ordinary PD validation together with the others. When no node can take a new instance, 409 `UNIT_PLACEMENT_NONE`.
- `vllm-nixl-ucx`, `vllm-ascend-mooncake-hccl`, and `vllm-mooncake` support scaling prefill to 0. Requests are then intentionally handled entirely by decode and do not count as fallback.
  This differs from still expecting P instances but falling back or returning 503 according to `fallback` when P fails.
- `sglang-nvidia-nixl-ucx`, `sglang-hygon-mooncake-rdma`, `sglang-nvidia-mooncake-rdma`, `sglang-ppu-mooncake-ipc`, `sglang-ppu-mooncake-rdma`, and `vllm-ppu-mooncake-rdma` require instances to remain for both P and D.

### Retry an Instance

Once an instance reaches the consecutive failure limit, the platform stops recreating it. Deployment details show its failure count and latest reason and provide
**Retry**, which clears only that instance's failure record and recreates it without affecting other instances. Removing an instance under **Scale roles** also clears its failure record;
adding it again starts a new count.

### Image and Network Changes

New or recreated instances start with the current image and compute network. Differences from running instances are not blocked (for example, replacing images one at a time for a
canary rollout, or cutting over a network). If the two sides are incompatible or unreachable, handoffs fail, as reflected in self-checks (`PD_HANDOFF_FAILED`) and the fallback rate. Restart the entire group if needed.

### Restart

**Restart** in the deployment details page header (`POST /api/v1/deployments/{id}/restart`, available for all deployment types) recreates all instances using the currently resolved configuration and resets each instance's
retry count. By default, instances are replaced one at a time (other instances continue serving, and the next replacement starts only after the previous instance recovers). Selecting **All at once** stops all instances and recreates them together, interrupting service during the process.

### Monitoring

![PD disaggregation deployment and handoff monitoring view](../assets/screenshots/readme/pd.webp)

The service page's PD card provides:

- **PD Effectiveness**: The proportion of decode prompt tokens received through KV transfer. The denominator includes tokens from transfer, local computation, and cache hits.
  A low value alone does not prove handoff failure. Consider the desired P count, sleep state, fallback reasons, and handoff self-check results together.
- **Fallback rate and top reasons**: The ratio of fallback requests to gateway requests, aggregated by reason. In `vllm-nixl-ucx`, `vllm-ascend-mooncake-hccl`, and `vllm-mooncake`, when P is intentionally scaled to 0 or all P instances are asleep,
  decode handles requests independently and they do not count as fallback.
- **Mean and P95 prefill phase duration** (the gateway's wait for the prefill instance), prefill instance queueing, and mean prompt length;
- **KV transfer**: Mean / P95 transfer time, mean size, throughput, failure count, and expiry count, from the vLLM NIXL connector's `vllm:nixl_*` metrics. These are per-transfer statistics,
  not statistics for individual requests.

  Failures count unsuccessful KV pulls by decode. Expiries count requests whose computed KV the prefill instance had to release because it was not retrieved before the lease expired (30 seconds by default in vLLM 0.30, continuously renewed after decode receives
  the request). This indicates that the request did not reach
  decode after prefill (the client disconnected or handing it to decode failed), or that the decode instance failed.

  The `vllm-ascend-mooncake-hccl` and `vllm-mooncake` connectors do not export these metrics, so the card shows “Not provided by engine.” For `vllm-ascend-mooncake-hccl`, individual transfer times appear only in decode instance logs
  (`KV cache transfer for request … took … ms`).

### Requests

#### View Details and Colored Bars

The PD section of request details shows the prefill instance, prefill phase, that instance's reported queue and Prefill times, and the fallback reason;
requests still in the prefill phase also appear in the in-flight table. For field definitions, see [Request Timeline and Phase Breakdown](../reference/request-timeline.md#6-pd-分离部署).

The vLLM modes all use sequential handoff. The request view lists a separate “PD prefill” segment after “Gateway”; the same segment is simply called “Prefill” in the end-to-end latency breakdown. The decode instance's reported queue time appears as
“KV transfer & queue” (vLLM, vllm-ascend, and vllm-hcu all include the wait for remote KV in queue time), and its reported Prefill appears as “First-token recompute.” In the latency breakdown,
this segment is hidden if it accounts for 1% or less of mean end-to-end latency.

#### Identify Cache Hits

Cache hits for sequential handoff requests (and `cached_tokens` returned to the client) use the prefill instance's value, because decode also counts retrieved KV as cache hits. See [OpenAI-Compatible Gateway](../reference/openai-gateway.md#用量usage).

#### View Traces

In exported OTel traces for sequential handoff, the prefill phase is a `pd.prefill` child span.
`sglang-nvidia-nixl-ucx`, `sglang-hygon-mooncake-rdma`, `sglang-nvidia-mooncake-rdma`, `sglang-ppu-mooncake-ipc`, and `sglang-ppu-mooncake-rdma` call P and D concurrently, and the gateway does not wait for P's response, so there is no separate `pd.prefill` child span.

### Evaluation

By default, evaluations measure end-to-end performance through the gateway. If you specify an instance, they measure that instance directly, and results represent only one ordinary replica.

## Troubleshooting

- **High fallback rate**: Check the gateway's counted reasons (`prefill_unreachable`, `prefill_5xx`, `prefill_no_kv_params`, `prefill_no_bootstrap`, and others) and prefill instance logs.
  `prefill_no_kv_params` usually means the prefill KV connector did not take effect; `prefill_no_bootstrap` occurs only with `vllm-mooncake` and means the gateway could not query the prefill instance's
  bootstrap server, or some TP rank has not registered there yet (see [Hygon DCU](#海光-dcu)).
- **An instance was ready, but requests later keep failing or falling back**: First check instance events and logs. The agent periodically checks running containers;
  if a container exits or disappears, it is treated as failed and the controller recreates it according to the retry policy. Use **Retry** when the retry limit is reached.
  This check is not continuous HTTP health probing. If the container is still running but the engine does not respond, check logs and request errors, then restart or replace the instance through role adjustment if necessary.

<!-- translation-source-sha256: f0d8ba51d3e96ddb7d7c08fb9aa5043b8062082d8681cbfee0b1e78e581cffaf # PD Disaggregation Deployment -->

<!-- translation-source-sha256: b03f6bf81f3808d8b6642103e3de00052f5b11e134fe8f1626afd3e7717d98fd ## When to Use It -->

<!-- translation-source-sha256: 0b09c6810f9d298cf0b6e059b7a45517d83eb76a72731f467d06bc2d0d7d19b1 ## Deploy -->

<!-- translation-source-sha256: 798ccc979da3cc5e1f1b7a33c3ddce7c5ab86819a1df2b1388d9d05ae9e66f3a ### Kernels that hang UCX -->

<!-- translation-source-sha256: afe2d63243c0ebe757b756105044339378c6d3a64ca3d9b2fa6528ab408612e1 ### Same-host PPU IPC -->

<!-- translation-source-sha256: 26eac612232c2bf586fb666ad41efacc1137a6cf91c15aae20487dc934601c71 ### PPU KV over RDMA -->

<!-- translation-source-sha256: c198b0420c795cc1fed41757a97ef4e9f847ecd308cfae3d52329aea58e15b4c ## Automatic and Manual Placement -->

<!-- translation-source-sha256: ab918e0f856854a460427efaa0f465bb444a0388af1c544e5a0ae927c4f57c1b ### How Automatic Placement Chooses Nodes -->

<!-- translation-source-sha256: a6fa4d973cbf77ec863a8927da1ab33b2d378a420907272cc983303ca3c5d872 ### Choosing Again When an Instance Starts -->

<!-- translation-source-sha256: 422aa0f347d24edd694f1830166bb1ccab0dfc5f7bbab82f36a1c47c22637537 ### Cards Pinned by Manual Placement Are Held -->

<!-- translation-source-sha256: 9bb8f7af0d8f0503dd7e1a222c1c1b884212d5d4bd4870b0f3e4116289bfe4ad ## Hygon DCU -->

<!-- translation-source-sha256: 3b8a3298beae39eba2a384d7969d1b86d7e0c981d12a17f019b2d1ae0b79c075 ### Hygon SGLang over Mooncake RDMA -->

<!-- translation-source-sha256: 3dc81d1da52a27e49784cfc374413d3c14e39a79716167a333fe81eea914119e ## During Operation -->

<!-- translation-source-sha256: adf09b53f7d537abfe6a07bc14b6e6ec2e28b806cf35d1cc1a90632147a968c5 ### Status -->

<!-- translation-source-sha256: e11cfd2a94a9df70a3233394de85be27db77a076401389e617e7e8babb2f7889 ### Self-Check -->

<!-- translation-source-sha256: b7a0ac55c8b6bae852bec069bdab53c4ebbb8d416a294baa2b54a0625ca298b1 ### Scale -->

<!-- translation-source-sha256: ae0d77ab05d39213fde4ab7a5b99a2e8c55975c7c1749db2a7251bf41e79b497 ### Retry an Instance -->

<!-- translation-source-sha256: 8af149159e4e87dab034aebda03b7fc14bf6b3252dc48b38d3e5560e498dc473 ### Image and Network Changes -->

<!-- translation-source-sha256: f5e207bec6507f5495eefa6966c166c63375644492cc5d68ff1ec4ea468df814 ### Restart -->

<!-- translation-source-sha256: e809c72ecfdaf67fffe43ed257477a9d742ebc501d092947e50766fff389730e ### Monitoring -->

<!-- translation-source-sha256: 8c1a66ac427e474a1ec9bfc589312a1bf9121696a48095e86c53d866ee8aca7e ### Requests -->

<!-- translation-source-sha256: 2d64e3b060f58d33f320efd2908da6eeecaee18d8b265d96a5b619dc5d86f5ad ### Evaluation -->

<!-- translation-source-sha256: 6645c4523fc0f0b9c496037bc66a3fbb6550e820573fc2928aba32e6b8450042 ## Troubleshooting -->

<!-- translation-localized-code-block: 869879b8688cc1ac780087271cc572c9788f5ff9ccd4f835fa082893d0642e88 da237097883d1aa06378b07d7d0d85e08ccd74e0d8a388d82692f5613b42eae0 -->

<!-- translation-localized-code-block: 2513da8d7e22b4b434e5b388074c523ee6fe392dc62a5486c6f3b2e866546493 900283aac222ec81c58a9b790638cf4b5d10495895e866cd20adbc835c88153e Translate the inline shell comment. -->
