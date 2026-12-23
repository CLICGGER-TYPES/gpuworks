# Deploy Models and Understand Scheduling Results

This guide explains how to deploy a model as a callable inference service, check placement results, and adjust the node scope after deployment.

**Prerequisites**:

- At least one online node. See [Connect Nodes](connect-nodes.md).
- A complete model copy that the target node can read (fully downloaded or registered), or a model that can be downloaded or copied to the target node. See [Download, Cache, and Sync Models Between Nodes](download-and-sync-models.md).
- The required runtime image can be acquired on the target node. For offline environments, see [Deploy in an Offline Environment](deploy-offline.md).

## Steps

### Select a Model and Runtime Scheme

![Inference templates and model runtime scheme selection view](../assets/screenshots/readme/templates.webp)

On the deployment page, select a registered model or search for a specific model in the built-in catalog, then select a runtime scheme. Models and schemes are searched separately; schemes with the same name are distinguished by source and name. If the catalog does not contain the combination you need, use your own image and configuration.

Chip filtering in the template list checks vendor, model name, applicable compute capability and architecture ID, and honors catalog unsupported rules. More specific matching recipes come first. A missing or different architecture ID does not pass because the GPU has the same name. Template detail warnings and the default engine use the same rules; the platform evaluates node selection for command previews.

The deployment page's **Chip compatible** recommendations are scoped to the selected node, or to online nodes of the target vendor when no node is pinned. They indicate matching hardware in that scope; they do not guarantee availability of manually assigned GPUs, memory or other deployment constraints. After changing the node or vendor, wait for the new scope's result. The current draft's deployment evaluation remains authoritative.

If the form displays **This deployment will expose no inference API**, first set the required APIs on the **Models** page. If neither the model nor the selected template recipe declares any APIs, the deployment does not appear in the Playground and cannot have health checks enabled. APIs declared by the template recipe are assigned to models with no APIs, including models whose API list is `[]`, whose task was not identified at registration, or whose APIs were subsequently cleared. Models that already have APIs remain unchanged.

### Select a Deployment Shape and Nodes

1. Select the chip vendor and replica shape: single-node, multi-node, or PD disaggregation. For the configuration details of multi-node and PD, see [Multi-Node Inference](multi-node-inference.md) and [Deploy with PD Disaggregation](pd-disaggregation.md).
2. Select a placement mode; all three shapes use the same control:

   | Mode | How nodes are selected |
   |---|---|
   | **Automatic** | Single-node: each time a replica starts, select a candidate node with enough resources; you can further restrict the scope under **Only these nodes**. Multi-node and PD: at creation the platform picks nodes from free cards for the ranks or units the request leaves out (each replica, and each PD deployment, is picked inside one compute network and one GPU architecture), the picked nodes are written into the deployment, and when a unit starts it is planned again against the current free cards and only moves if it does not fit. The page shows the candidate count and the current estimated node and GPU selection for the first replica |
   | **Manual** | Single-node: pin the deployment to one node, with optional GPU indexes. Multi-node and PD: you specify the node of every rank and every P / D unit (and for PD optionally cards) and they are pinned as written; only a lost node is still handled by [node-loss rescheduling](node-failover.md) |

   Under automatic placement, when the image you enter is registered in the image catalog and the catalog says which vendor it is for (a Hygon DTK image, say), nodes are picked from that vendor's nodes only, and other vendors' nodes are shown as a vendor mismatch; when none of that vendor's nodes can take it, the deployment is not placed on another vendor's node. Stating another vendor as well (`target_vendor` or a node requirement) is refused (`NODE_REQUIREMENTS_INVALID`). Choosing the node by hand is not restricted this way: an image that does not match the node's vendor only shows a notice (`IMAGE_OVERRIDE_INCOMPATIBLE`). An edit that changes the image of an automatically placed deployment follows the same rule: the new image's vendor must be the vendor the deployment stored, and an edit cannot change the stored vendor. A single-node deployment that node requirements narrowed to one node under automatic placement is stored the same as one whose node was chosen by hand, so an edit treats it as manually placed and a new image only shows a notice.

   Existing multi-node and PD deployments are all manual. For the order in which automatic placement picks nodes, the re-pick when a unit starts, and its limits, see [Multi-Node Inference](multi-node-inference.md#自动放置与手动放置) and [Deploy with PD Disaggregation](pd-disaggregation.md#自动放置与手动放置).

3. Set node labels and **Hardware and network** requirements as needed, including GPU model, architecture, compute network, storage sync network, and serving network. Multiple selections within a category require a match to any one option; different requirements must all be satisfied. Manual selection cannot bypass these requirements. Set parallelism, the dGPU memory limit, and the replica count as needed.

**Placement options** decide who comes first among otherwise equal candidates: single-node defaults to Spread, preferring nodes with fewer replicas of this deployment, and you can also select Binpack to fill nodes with fewer remaining resources first. See [Scheduling and GPU Memory Estimation](../explanation/scheduling-and-estimation.md#单机副本落在哪台节点). Multi-node and PD deployments default to Binpack when no strategy is given (automatic or manual): they take a whole group of cards at once, and packing leaves whole empty nodes for the next deployment. For an automatically placed PD deployment under Binpack, if one node can take all its units they all go on that node; with Spread, prefill and decode avoid sharing a node where they can. Node requirements are rechecked before each replica starts. Changes to labels, GPUs, or networks do not automatically move running instances.

### Confirm the Launch Configuration, Image, and Weights

1. Enter common parameters in **Quick Deploy**, or switch to **Expert Deploy** for all parameters. Both views share the same draft; switching does not reset environment variables, mounts, or manual commands. Unchanged controls use defaults. Enter flags outside the dictionary as custom arguments. For the difference between **Unset** and **Clear**, and how conflicts are handled, see [Deployment Launch Configuration Semantics](../explanation/launch-config.md#未设置与清除).
2. Confirm the runtime image. You can enter a private or specialized image address directly without first registering it in the image catalog. Changing the image preserves the current parameters and launch mode. By default, the engine generates the command; you can also explicitly select the image entrypoint or a manual command. For the differences, see [Command Modes](../explanation/launch-config.md#命令模式的三档). A manual command must state `--port ${GPUWORKS_API_PORT}`; for the platform variables it can use and an example, see [Ports and Platform Variables in a Manual Command](../explanation/launch-config.md#手工命令的端口与平台变量). To fix the port, write a port number in the custom arguments or the manual command; see [Choosing the API Port](../explanation/launch-config.md#指定-api-端口). A notice appears when image compatibility is unknown; known resource and placement conflicts still need to be resolved.
3. Confirm the weight provider (Hugging Face or ModelScope) and the **Save to** storage. [Pull Settings](configure-pull-settings.md) determine the actual download addresses and peer copying for models and images. If automatic scheduling has not selected a node, the page indicates that acquisition happens after scheduling. Once nodes are specified, review the acquisition estimate for each node. For storage restrictions, see [Select Storage at Deployment](storages.md#部署时选存储).
4. Set **Health check** and the timeout threshold as needed. Health checks are enabled by default for new deployments that support chat, text completion, embedding, reranking, or System One decision APIs. The default threshold is 60 seconds, configurable from 1–600 seconds.

Health checks send one minimal request through the gateway every minute. Chat and text completion use “1” with a one-token limit. Embeddings use “1”. Reranking pairs the query “1” with one document containing “1”. A decision request asks one yes/no question about the state “1”. When a model offers both chat and reranking, the health check uses reranking.

A deployment whose last check came while no replica was ready is checked again within about 10 seconds of a replica becoming ready, without waiting for the next minute. Checks do not restart or remove replicas and are excluded from the gateway's request, token, and latency statistics. The engine's own metrics may still include these requests.

Check results mean the following:

- **Healthy**: Responded within the threshold.
- **Timed out**: Exceeded the threshold.
- **Failed**: Returned an error or could not connect to the replica.
- **No replica**: No available awake replica; no request is sent.
- **Checking**: Enabled but not yet checked, or the last result was **No replica** or **Failed** while no replica was ready and a replica is ready now; the recheck has not run yet.

The three types of information displayed side by side in the Inference Services list and details serve different purposes:

- **Status** describes how the deployment is running.
- **Health** is the result of the latest minimal request.
- **Replicas** shows **running / desired** counts. A single health result cannot represent the readiness of all replicas.

Saved layouts that retain the old default column order are updated automatically, preserving widths, hidden columns, and page size. Manually reordered layouts are preserved. By default, the Inference Services list places **Status** after the name and **API model name** in the former status-column position. Use the filter icon in the **Compute nodes** header to select one or more actual runtime nodes. Services on any selected node are included, and the node filter can be combined with the status filter. The server filters before pagination. Multi-replica, distributed, and PD services match their actual instance nodes; services without an actual runtime node do not match a node filter. Active filters appear in the toolbar and can be cleared individually or together.

### Evaluate and Deploy

1. Wait for evaluation of the current draft to finish. Resolve errors beside fields or at the page level, and review the GPU memory breakdown, token capacity, and scheduling explanation.
2. Check the command, configured environment, preparation scripts, mounts, and container arguments. Multi-node commands are displayed and copied by rank; do not concatenate scripts for multiple ranks into one command. After changing the configuration, wait for the new evaluation result before submitting.

   The configured environment in the command preview contains only variables produced by this configuration, not the container's final process environment. The image catalog does not store launch configuration; deployments start from the template and the current inputs. For the relationship between the configured environment and the image's built-in environment, see [Configured Environment and Image Environment](../explanation/launch-config.md#配置环境与镜像环境).

3. Click deploy, then open the details to observe model preparation, image acquisition, and instance startup status. When waiting for nodes, review the reason and closest matching nodes, or click **View candidate nodes** to inspect each node's constraints.
4. Once the instance is ready, send a request using the call example in the details or the Playground, and confirm that you receive the expected response. If startup fails, use the retained instance and logs to check the image, model files, ports, and runtime, then adjust parameters and retry. See [View Metrics and Search Logs](monitor-and-logs.md).

   Minimal verification command against the OpenAI-compatible gateway (replace `<server>`, `<inference-token>`, and `<served-model-name>`):

   ```bash
   curl -fsS http://<server>:8800/v1/chat/completions \
     -H "Authorization: Bearer <inference-token>" \
     -H "Content-Type: application/json" \
     -d '{"model":"<served-model-name>","messages":[{"role":"user","content":"Reply with OK."}],"max_tokens":16}'
   ```

   Expected response is HTTP 200 with a JSON payload containing `choices[0].message.content` and `usage`:

   ```json
   {
     "id": "chatcmpl-...",
     "object": "chat.completion",
     "model": "<served-model-name>",
     "choices": [{"index": 0, "message": {"role": "assistant", "content": "OK."}, "finish_reason": "stop"}],
     "usage": {"prompt_tokens": 12, "completion_tokens": 2, "total_tokens": 14}
   }
   ```

For parameter sources and SGLang's automatically generated logging environment and preparation scripts, see [Deployment Launch Parameter Sources](../reference/deployment-launch-sources.md) and [SGLang Logging](../explanation/sglang-logging.md), respectively.

**Expose tokenize** is enabled by default in the form. The gateway forwards `/v1/tokenize` and `/v1/detokenize` to the deployment's engine, excluding them from request statistics. You can toggle this in the details at any time without restarting. See [Tokenization API](../reference/openai-gateway.md#分词tokenize).

**Request priority** is on by default in the form: the engine queues requests by priority, and only the gateway decides a request's priority. When the engine, accelerator or launch arguments do not support it, the reason is shown next to the switch; when the inference template's scheduling arguments conflict, one click switches to compatible ones. See [Request Priority](../explanation/request-priority.md).

## Adjust After Deployment

In the service overview, change the desired replica count of a single-node deployment and click **Apply**. When health checks are enabled, enter a threshold from 1 to 600 seconds and click **Save**. You can cancel a pending edit.

- **Edit a deployment**: Click **Edit** in the deployment details. The deploy page opens with the current configuration (at `/deploy?edit=<id>`); the form, VRAM evaluation, and command preview are the same as on create, and the evaluation does not count the GPU memory held by the deployment's own instances. The model, template, engine, vendor, and served model name cannot be edited; to change them, click **Clone and modify** to create a new deployment from the current configuration. A deployment created from a marketplace template cannot be cloned; deploy the template again instead. After you click **Review changes**, the confirmation lists each field's old value, new value, and how it takes effect:
  - Deployment name, replica count, routing, health check, tokenize, start timeout, node requirements, and similar settings **take effect at once** without restarting instances.
  - Launch parameters, extra arguments, image, container parameters, parallelism, request priority, and similar settings **rebuild replicas**. Choose rolling replacement (the default with several replicas and at least one serving), rebuilding all at once (the default with one replica, or while starting or failed; service is interrupted), or save only and apply at the next restart. A stopped deployment is only saved, with an option to start after saving; a sleeping deployment can be woken and rebuilt with the new configuration. Turning dGPU on or off, or changing the partition backend, can only rebuild everything at once; the confirmation warns that service will be interrupted.
  - For a deployment that failed to start, click **Modify parameters and retry** beside the failure message, correct the parameters, and rebuild everything; retry counts start over.

  An edit starts from the configuration the deployment stores: parameters you do not change keep their values, and template changes made after the deployment are not brought in. If someone else changed the deployment after you opened it, saving asks you to reload. A GPU index means a card on one node only: changing the node in an edit clears the cards chosen before, so choose again or let the scheduler pick; a request naming a card the new node does not have returns 400 `PLACEMENT_GPU_NOT_ON_NODE`. See [Edit a Deployment](../reference/api.md#编辑部署).
- **Node scope for single-node deployments**: Click **Edit** beside **Node requirements** in the details to change nodes, labels, or the Spread/Binpack strategy. Saving affects only replicas started afterward; restart an existing replica to place it again. If no node can accommodate the deployment under the new requirements, the change is rejected and the original requirements remain. The vendor determined by the image cannot be changed here. For multi-node and PD deployments, use **Edit replicas** to change rank nodes; an automatically placed one can also switch its placement mode there, see below.
- **Choose nodes when adding single-node replicas**: In **Edit replicas**, select **First placement nodes**, or add `place_on` to `PUT /api/v1/deployments/{id}/replicas`. It decides only where the new replicas start the first time; afterward they behave like any other replica. See [Reschedule Replicas on Node Loss](node-failover.md#单机扩容时指定首次放置节点).
- **Switch the placement mode of multi-node and PD**: `PUT /api/v1/deployments/{id}/placement-mode` with `{"mode": "auto"}` or `{"mode": "manual"}` switches between automatic and manual without restarting instances; units keep their current nodes, and the new mode decides what happens the next time a unit starts. Switching to automatic also drops the cards PD units were pinned to (the scheduler picks them at launch). A single-node deployment returns 400 `PLACEMENT_MODE_SHAPE`, because its placement is in its node requirements. `placement_mode` in the deployment detail shows the current mode.
- **Node-loss rescheduling wait**: Once a node has been offline longer than this (default 10 minutes, 0 for never), its replicas move to other nodes automatically. See [Reschedule Replicas on Node Loss](node-failover.md).
- **Schedules and yield policies**: A sleep-capable deployment can sleep, wake, or change its single-node replica count on chosen weekdays and times, and can share cards with other deployments by yield policy (never yield automatically, yield when idle, yield on a turn, yield anytime). See [Use Scheduling Analysis](scheduling-center.md).
- **Health checks**: Enable, disable, or change the threshold in the details without restarting. The API is `PUT /api/v1/deployments/{id}/health-check`. Deployments that exist before an upgrade have health checks disabled by default.
- **Routing across replicas**: The default is `least_request`. Use `PUT /api/v1/deployments/{id}/routing` with request `{"routing_policy": "..."}` to change it to `prefix_affinity` or `failover`. The routing policy is not an engine launch parameter; changing it does not restart instances.

## Fixed Port, Direct Engine Access, and Engine API Key

You usually need none of these: callers reach the model through the gateway and authenticate with a platform API key, the platform assigns the engine's port, and the engine binds only the loopback address. Use them only when a program on the node must reach the engine directly, bypassing the gateway. For the full rules, see [Choosing the API Port](../explanation/launch-config.md#指定-api-端口) and [Engine API Key](../explanation/launch-config.md#引擎-api-key).

**Limitations**

- A fixed port applies only to single-node, non-PD deployments. A multi-node or PD deployment that states a port number is refused (`API_PORT_MULTI_RANK`).
- Only one replica on a node can use the port: a multi-replica deployment pinned to one node is refused. With automatic placement, nodes where the port is taken are left out; when no node is free, the replica keeps waiting, and the platform does not switch to another port.
- When the port is outside the engine port range, the platform cannot see in advance who holds it; a conflict surfaces only in the port check before launch (`ENGINE_PORT_REFUSED`).
- When the port is inside the engine port range, a rolling replacement or crash retry can be blocked once by an old replica's listener that has not been released yet; the replica backs off and retries, and an automatically placed deployment may move to another node.
- The platform does not check `--host`. With `0.0.0.0`, the engine is reachable on every network interface of the node (containers use the host network).
- The platform recognizes only an `--api-key` written as a literal value in the command, and vLLM's `VLLM_API_KEY` environment variable (set in the deployment's environment variables). When the key is written as a shell variable, evaluation gives an `ENGINE_API_KEY_UNRESOLVED` warning; when a manual script runs its own `export VLLM_API_KEY=…`, the platform cannot read it and gives no warning. In both cases the platform calls the engine without the key, and requests through the gateway get 401.
- The key is stored as written in the deployment's configuration, visible to every user who can view or edit the deployment; the launch facts API redacts it.
- `--api-key` protects only the engine's OpenAI API. vLLM's development endpoints such as `/sleep` and `/wake_up` are not protected by it, and SGLang's admin endpoints use a separate `--admin-api-key`, for which the platform sends no key.

**Recommendations**

- Fix the port only when you need direct access, and prefer a port outside the engine port range that you know is free on the node; to scale out, have at least as many nodes as replicas.
- To reach the engine directly over the node network, write `--host 0.0.0.0` together with `--api-key`, and use a firewall or security group to admit only the sources that need direct access.
- Write the key directly in `--api-key` in the custom arguments or the manual command, not as a variable.
- Gateway callers do not need this key; they keep using a platform API key.

## Multiple Deployments for the Same Model Name

All replicas in a deployment have the same shape: tensor parallelism, GPU count per replica, and launch parameters are the same for every replica ([editing the deployment](#部署后调整) moves them all to the new configuration together). When scaling out, each node is evaluated against the same configuration. A node with larger GPUs does not get a lower TP value, and a single-node replica is not split across two machines. To run the same model with different configurations on different hardware (for example, tp=2 on RTX 2080 Ti and tp=1 on RTX 8000, or serving on both NVIDIA and Ascend), create a separate deployment for each hardware configuration.

The public model name (`served_name`) is unique across deployments. If an existing deployment (running or stopped) uses a name, creating or cloning with that name returns 409 `SERVED_NAME_IN_USE`, with the deployment using it identified in the parameters. A deployment being deleted no longer reserves its name, so you can immediately recreate it with the same name. The deployment form prefills the public model name with the model name, `-`, and four random lowercase letters or digits (such as `Qwen3-0.6B-x7k2`). You can manually change it. If you leave it empty, the server uses the model name and returns 409 if that name is already in use. A clone also appends a random suffix in the same format to the original name.

Deployments created before this rule that already share a name remain unchanged. The gateway does not distribute traffic among them: requests go to the **most recently created deployment that can currently respond**. Older deployments take over only when all newer deployments cannot respond (all replicas are sleeping, failed, or still starting). Request distribution among replicas within a deployment still follows that deployment's routing policy.

To let several hardware configurations share the traffic for one model name, give each deployment a different model name and place a router in front of the gateway that aggregates multiple backends under one model name, such as [LiteLLM](https://docs.litellm.ai/docs/routing):

```yaml
model_list:
  - model_name: qwen3-8b            # Model name exposed to clients
    litellm_params:
      model: openai/qwen3-8b-2080   # served_name of the GPUWorks deployment
      api_base: http://<server>/v1
      api_key: <gpuworks API key>
  - model_name: qwen3-8b
    litellm_params:
      model: openai/qwen3-8b-rtx8000
      api_base: http://<server>/v1
      api_key: <gpuworks API key>
```

With this arrangement, each deployment still has separate metering, sleep behavior, and scaling. Refer to the router's documentation for distribution policies, weights, and retries.

## Common Issues

If submission fails, the error appears on the page with one of the following stable error codes. For more troubleshooting, see [Troubleshooting](troubleshooting.md).

| Error code | Meaning and action |
|---|---|
| `UNIT_PLACEMENT_NONE` | No group of nodes can take an automatically placed multi-node or PD request now (HTTP 409). The parameters give the total node count and how many nodes each check left out (`unmet` node requirements not met, `cordoned`, `offline`, `busy` not enough free cards, `no_network` no usable compute network); `largest` is how many available nodes the largest group in one compute network and architecture has (fewer than the rank count, so it cannot form a replica). Satisfy the item with the largest count, or place manually |
| `AUTO_PLACEMENT_TP_REQUIRED` | An automatic multi-node request has no `placement.tp`, so the platform does not know how many cards each node needs; fill in TP (and PP) |
| `AUTO_PLACEMENT_PD_MULTI_NODE` | An automatically placed PD unit must fit one node; a role's unit with `followers` (spanning nodes) must name its nodes, or do not use automatic placement |
| `PLACEMENT_GPU_DUPLICATE` | The same card is pinned twice (`params.gpu`). Pin each card once |
| `PLACEMENT_GPU_COUNT_REJECTED` | The template's placement rule takes only fixed card counts per node and the request states another (`params.accepted` lists the counts it takes that the node has the cards for). Change TP or the pinned cards to one of them, or choose another spec |
| `PLACEMENT_GPU_COUNT_EXCEEDS_NODE` | Every count the rule takes (`params.accepted`) is more than the node's cards usable together (`params.node_gpus`). Choose a node with enough cards, or another spec |
| `PLACEMENT_PARALLEL_CARDS_MISMATCH` | The stated TP does not fit the pinned cards: across nodes TP×PP×DP must equal the cards pinned per node × the node count; on one node one replica's TP×PP×DP must not exceed the pinned cards. Change the degrees or the pinned cards, or leave TP out |
| `PLACEMENT_GPU_NOT_ON_NODE` | The request names a GPU index the selected node does not have (`params` gives the node `node`, the index `gpu_index`, and the node's usable card count `node_gpus`), typically cards carried over from the previous node after a node change. Choose cards again, or name none and let the scheduler pick |
| `AUTOMATIC_PLACEMENT_STALE` | Resources were taken after evaluation (for example, another deployment filled GPU memory), or a selected node no longer satisfies the node requirements, invalidating automatic placement. The server does not silently choose another node. Return to the deployment page, evaluate again, and resubmit |
| `ACQUISITION_CANDIDATE_STALE` | The storage specified in the request no longer exists, or the selected weight provider (Hugging Face / ModelScope) is no longer in the template. Evaluate again and resubmit; the server does not substitute another choice |
| `LAUNCH_CONFIG_CONFLICT` | A form field and extra arguments (`extra_args`) specify different values for the same parameter. The error lists both values; keep only one of them |
| `LAUNCH_CONFIG_UNSET_CONFLICT` | A parameter is disabled (cleared) in the form but is still specified in extra arguments. Remove that value or enable the parameter again |
| `NODE_REQUIREMENTS_NOT_EDITABLE` | Multi-node and PD deployments list nodes by rank and have no editable node requirements. Use “Edit replicas” to change their nodes |
| `NODE_REQUIREMENTS_UNMET` | The selected node does not satisfy the deployment's node requirements (labels, vendor, and so on). Select a matching node or adjust the requirements |

<!-- translation-source-sha256: 77ce487427a40545d777f3aaf4965af1b1c557f8f125b6109822e601cdd82914 # Deploy Models and Understand Scheduling Results -->

<!-- translation-source-sha256: 6cfa09824c0d3b553216504929fd6587e9bdeca2c4bf9c0ef6bd66feab35e307 ## Steps -->

<!-- translation-source-sha256: f9d5289630217c81857f0872a8631b9ea6f493ea4d2279ff9c152adc7977050b ### Select a Model and Runtime Scheme -->

<!-- translation-source-sha256: d43c43ea3502d5ba7102dd532ca69e4ea51484a67c75e632520476bdbb1f21bf ### Select a Deployment Shape and Nodes -->

<!-- translation-source-sha256: 7b15764a14b0e3a4867c8cdea69c9e5bab18e83bdee6ab4c59ba4ee16adb74f5 ### Confirm the Launch Configuration, Image, and Weights -->

<!-- translation-source-sha256: 7b9ff5246b12e4821035c5745d00506772062e03bf010396aa2694e0f44282c0 ### Evaluate and Deploy -->

<!-- translation-source-sha256: 1d89f5fe30d57322ed4035694e324a8b831dc3c651d432929732b9f43592b1a2 ## Adjust After Deployment -->

<!-- translation-source-sha256: 35f9ff133664aef04f7de5194f6c8bf58f12b96f2e88bb4386ccc0fe6dcab377 ## Fixed Port, Direct Engine Access, and Engine API Key -->

<!-- translation-source-sha256: 1a4e1afd2c69c68470bf769500786511b52a9df9f4da82ad578cdb98a0acaaa7 ## Multiple Deployments for the Same Model Name -->

<!-- translation-source-sha256: 5963673547ae5ea82c8ada770ad6eefa882495b28a11a44f1cbb2b75ebb12590 ## Common Issues -->

<!-- translation-localized-code-block: cecd8015d4612a1f9bb5f1f34a444b628298baaef6cf0aa50e9f24e52223ef59 2eca6fe9debf904933bca30c634d23893748e9056fed432b7e218da180ec9c2f -->

<!-- translation-localized-code-block: ab42d825840f1249f921374f3187e3e64f98d2385008fb5157963e457b2ba914 3428adbefa2df404062778157c7e56b7bc497d03fc3700e84561c453164aece7 -->

<!-- translation-localized-code-block: 3f7bcea4babb3aa89f5841e7e49c5ec9ed2447d48c4ddd7fc3ec19b3540848b3 ec505cd5af4bae19eef698a2786536dfd7864a08dbf0655c03da288a7a89e580 Translate Chinese code comments, preserving executable statements, parameter values, and paths. -->
