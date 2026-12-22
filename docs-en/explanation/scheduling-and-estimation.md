# Scheduling and GPU Memory Estimation

Deployment requests first pass feasibility filters: whether the node is online, framework support, image/model availability, dGPU capabilities, and
ability to serve traffic. The GPU planner then generates candidate GPU sets, and the scorer ranks them by topology connection quality, GPU packing compactness (smaller tp is preferred), and
GPU memory fit (capacity closer to the requirement scores higher). Every retained and rejected candidate is included in schedule_explain,
and the deployment page and API show the same explanation.

```mermaid
flowchart LR
  Req["Deployment request (materialized LaunchConfig)"] --> Filter["Feasibility Filters (online / framework / image & model / dGPU / serving)"]
  Filter --> Planner["GPU Planner (healthy GPUs first, then warning GPUs; GPU.UsableFor)"]
  Planner --> Scorer["Scorer (interconnect topology / TP compactness / memory fit)"]
  Scorer --> Explain["schedule_explain (unified explanation for kept & rejected candidates)"]
  Filter -.->|"Rejection reason"| Explain
  Planner -.->|"Rejection reason (least demanding candidate)"| Explain
```

Accelerators with fault-level health do not participate in scheduling. Accelerators with warning-level health, such as GPU memory rows pending reset or a Warning from vendor tools, are eligible, but the planner first plans using only healthy GPUs.
It includes warning-level GPUs only when healthy GPUs cannot fit the workload. The selected plan then carries the `degraded_gpus_used` reason and lists the GPUs used.
For health classification and evidence collection, see [Troubleshooting](../how-to/troubleshooting.md#加速卡待复位显存故障等健康状态).

## Node Placement for Single-Node Replicas

Each replica in a single-node deployment (non-PD, `nnodes=1`) selects a node from the candidate pool **every time it starts**, rather than being bound to one node at creation.
The candidate pool consists of online nodes that satisfy the deployment's node requirements (`node_requirements`, including vendor; manual placement uses a `gpuworks.ai/node` requirement).
The controller first ranks the entire pool using a few batch reads: all nodes and their GPUs, GPUs occupied by awake instances on each node, and model file distribution.
It then performs full planning trials on only the first 8 nodes at most, using the same preview as automatic placement on the deployment page: estimation, the scheduler's assessment of the node's resource ledger,
and the template's hardware constraints. It selects the first node that fits. Regardless of pool size, each round requires only these few trials: a round takes about 80 ms with 1,000 nodes and 3,000 instances.

Ranking first considers whether a node appears to have free GPUs, estimated from GPUs occupied by awake instances. This determines trial order, not admission. It then considers the placement policy:
`spread` (the default) favors nodes with the fewest replicas of this deployment; `binpack` favors nodes with the fewest remaining free GPUs that can still fit the workload. Next come model locality
(model files already present > downloading > absent), nodes that have previously run this deployment, and finally, under `spread`, the number of free GPUs followed by node ID for deterministic ordering.
Nodes rejected in this round are ranked last for 2 minutes. If the nodes at the front of the pool cannot fit the workload, the next round tries nodes farther down instead of repeatedly trying the same ones.

**Deployments that can never fit are rejected at request time.** When creating a single-node deployment, the server groups nodes in the candidate pool, whether online or not, by hardware specification:
vendor, CPU architecture, each GPU's model/memory/compute capability, and ability to serve traffic. It selects one node per specification for an unloaded trial:
all GPUs are treated as free and present, and no disk space is consumed. If no specification can fit the deployment, the server returns 400 `DEPLOYMENT_NEVER_FITS`, including the candidate node count,
specification count, and one node's rejection reason: the first node whose cards meet the template's GPU requirement, so that a memory shortfall, say, comes with the required and available memory;
only when no node's cards meet the requirement is it the first node, refused because its cards do not, wherever the nodes whose cards do not meet it come in the list. Deployments that cannot fit only *right now* because GPUs are occupied, GPUs are temporarily unhealthy, disks are temporarily full, or nodes are offline are created normally and wait.
If 1,000 nodes have only three specifications, only three trials are needed. Scaling up does not perform a separate check: the deployment shape and candidate pool were already validated at creation.

Multi-node and PD deployments already name the node of every rank. Creation reads only those nodes and runs the same unloaded trial for each rank. If any rank cannot fit, it returns 400 `DEPLOYMENT_RANK_NEVER_FITS` with the node, rank and reason, plus the role for PD. Otherwise the group could never start in full while the roles that did start kept holding their GPUs. Here too, a deployment that cannot fit only right now is created and waits.

**Manually selected whole GPUs.** Only single-replica deployments currently allow startup above the estimated memory budget. When an operator selects every dedicated GPU needed for a candidate group, the only response to a startup estimate above budget is a `PLANNING_MANUAL_GPU_STARTUP` warning. **There is no upper limit, even when the estimate exceeds physical device memory.** Some engines keep weights in host memory in ways the server cannot estimate accurately. The operator decides whether to proceed. The engine may still run out of memory at startup. Evaluation and creation report the per-device estimate and the lowest admission budget in the group. The controller records one event per instance admitted this way. Restarts preserve the selection and launch arguments.

Single-node and ordinary multi-node deployments use `placement.gpus`, with the same indexes on each node. PD deployments specify `gpus` separately for each role's units and their followers. Warnings identify the node and zero-based rank for distributed and PD launches and the role for PD. With explicit degrees, ordinary deployments need TP × PP × DP ÷ node count GPUs per node. PD uses each role's TP × PP divided by the number of nodes in the unit. EP adds no extra multiplier. SGLang DP attention partitions the TP group. When TP is unset, the scheduler checks the size of each candidate group it tries. Extra cards selected on one node form a pool. Subsets chosen by the scheduler must fit the budget. Selecting only a node or echoing `gpu_indexes` also keeps the estimate check in force.

An explicit per-device memory requirement in a template placement contract is binding. Checks for dGPU quotas, memory sharing, health, allocation, sleeping residue and parallel topology still apply.

For a whole GPU, `gpu_memory_utilization` sets the budget per card. On a 32 GiB card with 7.5 GiB of weights per GPU, 0.2 allows only 6.4 GiB. At 0.3 the weights fit within 9.6 GiB, but estimated startup still needs 11.9 GiB. When the scheduler chooses the GPUs, evaluation reports a failed `gpu_memory_utilization` check for this shortfall. Creating a deployment against a pool of one hardware shape returns `GPU_MEMORY_UTILIZATION_TOO_LOW`. The `weights_fit` parameter indicates whether the per-card weights fit the budget. Increase the fraction and evaluate again to see the new budget.

vLLM's `cpu_offload_gb` (or `--cpu-offload-gb` in the arguments) is deducted from each GPU's weight shard, and the scheduler and the deploy form use the same result. vLLM offloads only decoder layers. The token embedding and output head always stay on the GPU, so the deducted figure never goes below their size, computed from the vocabulary and hidden dimensions. Nothing is deducted for a custom engine command, for a template that declares `runtime_weight_bytes`, or for a model whose config lacks those dimensions or has a vision or audio tower. The same applies when the arguments also contain `--cpu-offload-params`, which offloads only the named parameters, or select the prefetch backend (`--offload-backend prefetch`, `--offload-group-size`), under which vLLM ignores `--cpu-offload-gb`.

When the Engram tables of DeepSeek V4.1 stay in host memory, their size is deducted from the weights as a whole, and the remaining weights are split by TP × PP. The size comes from `engram_num_embeddings` (rows per layer) and `engram_head_dim` (row width) in the model config: one byte per value plus one scale byte per 32 values. The tables of DeepSeek-V4.1-Flash take 188.8 GiB, about 40% of its weights. They are deducted only when the launch arguments state that they stay in host memory: `cpu_offload: true` in vLLM's `--engram-config`, or `placement: cpu` in SGLang's. Nothing is deducted for a custom engine command, for a template that declares `runtime_weight_bytes`, or for a model whose config lacks these two fields. vLLM rounds each TP rank's part of the expert width (`moe_intermediate_size` ÷ TP) up to a multiple of 128, and the estimate counts that padding whenever it deducts the tables. DeepSeek-V4.1-Flash has 2304-wide experts, so TP 2 needs no padding and TP 4 adds about 11% to each GPU's weights. A vLLM deployment whose config lacks `moe_intermediate_size` gets no deduction either.

When a whole-GPU deployment keeps weights in host memory that were not deducted, the deploy form says the estimate may be high. On NVIDIA and AMD GPUs vLLM keeps Engram tables in host memory by default, so arguments that do not mention Engram get the same note.

Otherwise the per-GPU memory requirement is estimated from the registered model's on-disk weight size, so an engine that keeps weights in host memory another way or quantizes at load time can be refused by the estimate. When the estimate itself is the refusal (`no_fit`, the template declares no memory, and the estimate does not fit even an empty card), `DEPLOYMENT_NEVER_FITS` and the evaluation's node reason carry `memory_contract_hint: true`, and the UI says that the template can declare the engine's real per-GPU memory with a placement resolver. See [When the Engine Really Uses Less Memory Than Estimated](../reference/inference-catalog-spec.md#引擎实际显存低于估算时offload加载时量化).

Changing node requirements, through Edit beside Node requirements in deployment details (`PUT /deployments/{id}/requirements`), performs the same check.
The trial uses the deployment's saved configuration and the same code as the controller's candidate trials (`planning.DeploymentLaunch`). With the new requirements, the controller
clears its rejection history for the old pool and selects nodes from the new pool in the next round. The vendor is fixed by the image and cannot be changed.

If no node fits, the replica waits without being persisted or reserving GPUs. The `DEPLOYMENT_UNSCHEDULABLE` event explains why: an empty pool produces
`pool_empty`, with the total node count, counts of nodes that fail the requirements or are offline, and one specific requirement mismatch. If no node in the pool fits, it produces `pool_no_fit`,
with the candidate count, number of nodes tried, best-fitting node, and that node's full rejection reason. If no node in the pool fits outright but some node would fit once deployments sharing its cards give them up, the reason is `waiting_for_yield`; see [How a New Deployment Gets onto a Shared Card](../how-to/scheduling-center.md#新部署怎样放到共用的卡上).

Replicas waiting for a node retry when nodes change: a node coming online, label changes, and similar events immediately trigger rescheduling for all deployments. Each agent's routine status report,
sent once per minute with free GPUs, disk, images, and GPU health, is coalesced by the controller every 2 seconds. Only deployments that have not settled are rescheduled: those with replicas waiting for nodes, starting,
or stopping, or with multi-node or PD configurations. Deployments with the full replica count running are left alone.
A deployment that has just tried a round without finding any node that fits is not retriggered by routine reports for 20 seconds. Nodes coming online, label changes,
node requirement changes, and changes to its own instances still trigger immediate retries. This prevents large numbers of waiting deployments from occupying the controller with the same repeated rejections.

With 1,000 nodes, these reports arrive about 17 times per second. Fully rescheduling on every report would keep the controller
continuously reordering the entire cluster.

**Stopping scheduling and draining.** Before maintaining a node, such as upgrading its driver, replacing a GPU, or taking it out of service, stop scheduling through Scheduling and drain on the node page. The candidate pool lists it separately as
Cordoned and no longer starts new replicas on it. Manually placed multi-node and PD ranks assigned to it also wait with the reason `node_cordoned`; automatically placed ones move to other nodes when the replica is about to start (see [Multi-Node Inference](../how-to/multi-node-inference.md#自动放置与手动放置)). Existing replicas continue serving normally.

Draining also
moves replicas placed there by the candidate pool. For each deployment, it moves one replica at a time: first it starts a replacement replica on another node, temporarily adding one replica in the pool. Only after the replacement is running does the original replica begin draining,
finish in-flight requests, and retire. The number of serving replicas therefore never falls below the count before draining. If the pool cannot fit a replacement, the original replica stays and continues serving, with the reason displayed as usual.

Multi-node and PD replicas also move replacement-first: the replacement goes on a node with the same compute network, the same GPU architecture, and free cards, and the placement is rewritten onto it only once it runs, after which the old replica drains;
with no node to move to, the replica stays and keeps serving. Single-node deployments pinned to this node are not migrated by draining. You can change their node requirements, or use Evict now to remove them immediately
(without waiting for replacements, recreated wherever they fit, without counting toward retries). Resuming scheduling
immediately retries waiting replicas.

Later changes do not retroactively affect replica placement: node labels, GPU replacements, and network changes only affect replicas started afterward; running replicas do not move.
If a replica fails, it is recreated in the pool using the rules above. If a replica's node stays offline longer than the deployment's node-loss rescheduling wait (default 10 minutes), single-node replicas are replaced by the pool, while multi-node and PD replicas move only the lost rank; neither spends retries (see [Reschedule Replicas on Node Loss](../how-to/node-failover.md)). When scaling down, `spread` first removes
replicas from nodes with the most replicas, while `binpack` first removes replicas from nodes with the fewest. Replicas that are not ready are always removed first.
Fixed GPU indices (`placement.gpus`) take effect only when the deployment is pinned to exactly one node. Otherwise, the scheduler selects GPUs on the destination node.

Admission has a single implementation (`GPU.UsableFor`): the planner uses it to decide which candidates to accept, and
messages explaining why there are no candidates come from the same assessment. When no candidate is available, the reported reason is **the actual reason the least resource-intensive candidate was rejected**: tp does not evenly divide the head count,
insufficient GPUs, placement rule rejection, or insufficient GPU memory. It does not independently derive another "insufficient GPU memory" conclusion, which previously produced contradictory messages such as "49.0
GiB required per GPU, 72.0 GiB available per GPU." GPU memory conclusions appear only when memory is actually the bottleneck, and the numbers come from
the candidate that produced the decision, using the smallest eligible GPU on heterogeneous nodes. A candidate the template's placement resolver
refused (a recipe for exactly eight cards refuses two and four on an eight-card node) is not a less demanding option but a shape the recipe never runs:
when the resolver accepted any candidate, the reported reason is one from the candidates it accepted (all eight cards too small, say), and the
resolver's own refusal only when it accepted none.

Parameters such as GPU memory utilization no longer depend on an implicit "value to use when unset." At deployment creation, form fields, custom arguments, and catalog spec args
are materialized into one complete launch configuration (ADR 0020). Estimation, admission, and argv assembly all read it. GPU memory utilization outside (0,1]
is an error, not a fallback: `scheduler.Request.Validate` rejects it, and scheduling returns
`invalid_request`, indicating that a caller bypassed the write boundary.

internal/server/estimate computes the per-GPU memory need: it divides the weights (including multimodal encoder weights) and the multimodal encoder's runtime cache
(estimated by pkg/estimate from the model configuration) evenly across candidate GPUs according to the tensor parallel count, then adds the engine's fixed reserve (see below).
The weight bytes themselves are derived by modelmeta from the model repository's file list or safetensors index and passed as an argument; the estimate
does not parse weights. Estimation divides memory only by tensor parallelism and does not model pipeline parallelism. For PP values and restrictions in multi-node deployments, see [Multi-Node Inference](../how-to/multi-node-inference.md).
Each data-parallel replica holds its own copy of the weights, with one exception: vLLM with `--enable-expert-parallel` (or `-ep`)
and DP > 1. The expert-parallel group is then TP × DP and the routed experts are spread over every replica, so the cards of one replica
hold the non-expert part and only their share of the experts. One replica is then sized as "weights × (10% + 90% ÷ DP)" and divided by TP,
where 10% is the assumed non-expert share (measured large MoE models sit below it, about 3% for DeepSeek-V3 and 8% for Amazon Ergo, so
the estimate errs high); disk admission still counts the whole checkpoint. A model with a larger non-expert part is slightly underestimated,
and its template can state the measured per-GPU memory through its placement resolver.

KV cache bytes per token are not derived from the configuration: they depend on how the engine lays out the cache, which config.json does not state and which engines may count differently. The inference catalog records each engine's own `kv_bytes_per_token` separately by engine
(recorded at a 2-byte element width and generated by scripts/estimate-calib/kv_layout.py); a deployment whose KV dtype is wider or narrower scales it by the ratio. When the KV dtype is `auto` or empty, the compute dtype determines the ratio.

The input shape for estimation comes from pkg/modelconfig. The same architectural facts can be expressed differently across repositories and are normalized when read: layer/head counts
(num_layers, decoder_layers), nesting locations for attention configuration (text_config, llm_config, talker_config,
language_config), hybrid layer types (layer_types, layers_block_type, hybrid_override_pattern,
linear_attn_config), MLA ranks, field names in Mistral's native params.json, and
Python-written Infinity/NaN values in config.json. For documents with multiple stacks, such as Qwen2.5-Omni's thinker/talker, one stack is selected before filling in missing values,
so the talker's head_dim does not leak into the thinker.

Models declaring `kv_cache: false`, such as diffusion models and pure encoders, produce a definitive "no KV cache" result, distinct from "no KV bytes recorded yet."

Shapes for prebuilt models are distributed with the catalog (see `docs/reference/inference-catalog-package.md`), because template deployments
do not register models and the server cannot access restricted repositories. Models registered by users still use the fetched config.json as the source of truth.

The engine's fixed reserve is computed in one place (`ReserveBytes` in internal/server/estimate), and the scheduler, the GPU ledger, and the deploy form all read it.
The reserve is a base plus a driver slice. The base is the engine's own declared reserve when its profile has one (`deploy.Profile.ReserveBase`, such as SGLang);
otherwise it is the measured vLLM figure: with CUDA graphs on, 1330 MiB on Turing/Ampere/Ada and older architectures and 4300 MiB on other architectures
(Hopper, Blackwell, and architectures or vendors that have not been measured); with CUDA graphs off, 410 MiB and 1540 MiB respectively.
The driver slice is memory a process cannot allocate, charged as 768 MiB × GPU memory utilization, including for engines that declare a `ReserveBase`.
Apple Silicon has no driver slice: the declared reserve when there is one, otherwise 2560 MiB. The measurements and the harness are in scripts/estimate-calib/.

Combining per-GPU startup estimation with dGPU physical-card ledger accounting (see [How Scheduling Accounts for a dGPU Instance](dgpu.md#调度怎么算一个-dgpu-实例)), the per-GPU memory budget formulas are:

$$
M_{\text{full}} = \frac{M_{\text{weights}} + M_{\text{mm}}}{\text{TP}} + M_{\text{KV}} + M_{\text{reserve}} + 768 \times u \quad (\text{MiB})
$$

$$
M_{\text{dGPU,NVIDIA}} = Q_{\text{limit}} + 512\text{ MiB}, \qquad M_{\text{dGPU,other}} = Q_{\text{limit}} + M_{\text{reserve}} + 768 \times u \quad (\text{MiB})
$$

- **Full GPU (\(M_{\text{full}}\))**: weights and multimodal cache divided by \(\text{TP}\) + KV cache + engine fixed reserve base (`1330` or `4300 MiB`) + driver slice (`768 × util MiB`).
- **NVIDIA dGPU (\(M_{\text{dGPU,NVIDIA}}\))**: physical card ledger = dGPU memory limit \(Q_{\text{limit}}\) (must cover weights, KV cache, and engine overhead inside the limit) + CUDA context reserve (`512 MiB`).
- **Non-NVIDIA dGPU (\(M_{\text{dGPU,other}}\))** (Ascend, PPU, Hygon, AMD): physical card ledger = dGPU memory limit \(Q_{\text{limit}}\) + full engine fixed reserve base (`4300 MiB`) + driver slice (`768 × util MiB`).

Using the `7.5 GiB` (`7680 MiB`) per-GPU weight example from above, together with an illustrative `2048 MiB` KV cache budget, `gpu_memory_utilization = 0.9` (driver slice `768 × 0.9 ≈ 691 MiB`), and CUDA graphs enabled, the chart below compares full-GPU, NVIDIA dGPU, and non-NVIDIA dGPU accounting:

```echarts {height="340px"}
title:
  text: "Per-GPU Memory Composition & dGPU Accounting Illustration (MiB, CUDA Graphs On, util=0.9)"
  left: center
tooltip:
  trigger: axis
  axisPointer:
    type: shadow
legend:
  bottom: 0
grid:
  left: 64
  right: 24
  top: 56
  bottom: 56
xAxis:
  type: category
  data:
    - "Full GPU (Ampere/Ada)"
    - "Full GPU (Hopper/Non-NVIDIA)"
    - "NVIDIA dGPU"
    - "Non-NVIDIA dGPU"
yAxis:
  type: value
  name: "MiB"
series:
  - name: "Weights / TP (7.5 GiB example)"
    type: bar
    stack: mem
    data: [7680, 7680, 7680, 7680]
  - name: "KV Cache (illustrative)"
    type: bar
    stack: mem
    data: [2048, 2048, 2048, 2048]
  - name: "Engine Fixed Reserve (1330 / 4300)"
    type: bar
    stack: mem
    data: [1330, 4300, 1330, 4300]
  - name: "Driver Slice (768×0.9)"
    type: bar
    stack: mem
    data: [691, 691, 0, 691]
  - name: "CUDA Context (512)"
    type: bar
    stack: mem
    data: [0, 0, 512, 0]
```
The server also checks bf16/fp8/fp4 support by accelerator arch family (the hardware dtype/quantization matrix).
Available space on the model disk comes from models path usage reported by the agent, not total root disk capacity. Unknown or invalid data is treated as
unknown/0 to avoid overcommitting.

Runtime disk space is reserved only when an image actually needs to be pulled. If a live inspect by the agent confirms that the target node already caches the image,
the image size is no longer deducted. Unknown cache status, due to an offline agent or a timeout, is conservatively treated as uncached.

When a template declares managed writable directories (`dirs`), the disk holding them (reported by the agent as `managed_dirs`) must hold the sum of the declared ceilings, the KV disk tier's ceiling (the same kind of managed directory) and the disk reserve, and also the weights to download and the image to unpack when it shares the models root's or the runtime image store's disk; otherwise the node is refused with `insufficient_managed_dir_disk` ([Managed Writable Directories](../reference/inference-catalog-spec.md#dirs托管的可写目录)).

Parallelism is a runtime fact: ordinary specs derive tp from the number of allocated GPUs; multi-node or special topologies express it explicitly through args. This
avoids duplicating tp/nodes in the catalog, where they could conflict with the actual GPU set, and lets the preview and actual controller share ResolveLaunch.

<!-- translation-source-sha256: bd38c0f0c20dc335237c3a9c317b65d7ba4e00f2131c6aae6b62379834184cd3 # Scheduling and GPU Memory Estimation -->

<!-- translation-source-sha256: c362341f98c7611fcc5ac3a2f85d38f6d7c5147ab48328c4ea19c90578313f22 ## Node Placement for Single-Node Replicas -->

<!-- translation-localized-code-block: 02b5119f0236da3c89904ff851966758f1db088ae44f4688419b8bca88f2b37a a923ff9fe97705574232a3f73b9b7448af6b8adb6203e3cf258b25527b88f4f0 -->

<!-- translation-localized-code-block: 796a400052d4f3081a1790e1504b57d1f7a687eb2fc3cf984670b23c77638100 7e082452099420d193cde5c66e990f4e4d86542ab6f06b9256ce429e09eee9d8 -->
