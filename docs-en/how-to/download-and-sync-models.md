# Download, Cache, and Sync Models Between Nodes

This guide explains how to register a model, download it to a selected storage, or adopt files already on a node so that the model is available for deployment.

**Use case**: Obtain models from Hugging Face or ModelScope, register an offline directory, or reuse a model already on another node. For HTTP directory sources, see [Import from an HTTP Directory](import-from-http.md); for copying between nodes, see [Sync Models and Images](peer-sync-models.md).

**Prerequisites**:

- When downloading, registering a node path, or copying between nodes, the nodes involved are online. See [Connect Nodes](connect-nodes.md). Registering only a public model source does not require an existing target node.
- Public downloads: the node can access the selected source (Hugging Face or ModelScope), or you have configured a proxy and site rules (mirror sites or internal proxies) for it under **Settings → Online pulls**. See [Configure Image and Model Pulls](configure-pull-settings.md).
- Peer sync: at least one online node holds a complete copy, and both endpoints can connect directly (automatic copying also requires them to be in the same sync group). For all prerequisites, see [Sync Models and Images Between Nodes](peer-sync-models.md).

## Register and Download a Model

In the model repository, open the online catalog, choose ModelScope or Hugging Face, and search by model name or repository ID. Use the register button on a result to confirm or edit its display name. The registered model then appears in the repository. If a template matches the selected weights and revision, select **Deploy** above the README to open the deployment form for that spec. When offline or when you already know the repository ID, use **Register model** in the page header.

1. Open **Models**, click **Register model**, select Hugging Face or ModelScope, and enter the **Source ID**, such as `Qwen/Qwen3-8B`.
2. To specify a version, enter the **Revision** under advanced options. If left blank, the platform default branch is resolved first; when a commit is obtained, the model is pinned to it. ModelScope's `main` is normalized to `master`. Click **Confirm registration** and check the source and resolved revision in the list.
3. Click **Download to…** in the model row and select a writable storage. For local storage, also select online target nodes; each node downloads its own copy. For shared storage, the model is downloaded only once. Select one online node with write access and access to the model source to perform the download. To change the node for an active download, cancel it first, then select a new node and restart the download.
4. Click **Download** and view progress for the target storage or node in the model details. The target copy is usable as a complete downloaded copy only after its status becomes `present`. If a download fails, check the reason before retrying.

During downloads, progress events update presence summaries and percentages for the current model page without repeatedly loading the full model list. Terminal states and model creation, changes or deletion still refresh the list. Background progress does not overwrite model fields being edited.

A revision belongs to the selected source platform; a Hugging Face commit may not exist on ModelScope. Use a revision verified on that platform when pinning a version. Catalog updates do not rewrite a registered model's source or revision. If an existing model has an invalid revision, register the correct version and select that model when deploying.

When you register a Hugging Face / ModelScope model, a metadata read failure may produce only a notice; registration does not mean the weights have been downloaded. **Download to…** explicitly downloads from the registered source. To use complete files on another node, use **Copy to…**.

In the model details, click **Cancel download** on a storage or node row to stop an active public download. The state becomes `canceled`; downloaded data is kept for a resumable retry. Deleting or stopping an inference service cancels downloads that service started when no other active service needs them. Downloads started separately from the models page continue. A local-storage download canceled this way starts again, and resumes, when a later deployment needs the model on that node; a download canceled by hand on the models page is not restarted by a deployment and needs **Download to…** again. A download already canceled before this version cannot be told apart from the operator’s, so it is kept canceled and needs **Download to…** too. If the writer is offline, cancellation is saved and applied on reconnect. Changing a shared download writer requires the previous writer to acknowledge that it has stopped writing.

Downloads support resume, multiple connections, and rate limiting. A copy is reported as `present` only when all files exist, their sizes match, and the directory structure is valid.
There is no task-level download deadline. Each HTTP request lasts at most 15 minutes. After a timeout, the download attempts to resume from the downloaded portion; retry counts and address-switching conditions are described below.

Downloads first try replacement addresses from applicable site rules, then the original sites allowed by those rules. When retrieving the file list, an unreachable address, an HTTP error, or an unparseable list puts the current address into a 30-minute cooldown and triggers a switch to the next candidate; source rate limiting (429, 503) is instead waited out and retried at the same address, as for file downloads.

During file listing, transient network failures and HTTP 408, 429, 500, 502, 503 and 504 are retried within the attempt limits and backoff policy below. If another candidate remains, two consecutive request timeouts switch sources early; recovery after one timeout keeps the current source. Listing also honors bounded rate-limit waits for 429/503. Cancellation interrupts the wait. Authentication failures (401/403) and missing repositories or revisions are not retried repeatedly at the same address. After a final failure, fix the network or permissions and use **Download to…** again to retry the same model without deleting it. Retrying does not change its source or revision.

When downloading individual files, failures are handled by type:

- **Retry at the same address**: Retryable transport errors, such as connection refusal or reset, TLS handshake timeout, and EOF, source rate limiting (429, 503), and the same temporary statuses as file listing (408, 500, 502, 504; for example the 502 a forwarding entry answers while the server holding the file is briefly unreachable) are retried at the original address first, keeping the chunks already downloaded and resuming from them once it recovers. When rate limited, the node waits for the reset time in the response's `Retry-After` or `RateLimit` header (a `RateLimit` reset gets one second more, so the retry does not arrive just before it; at least the backoff interval, at most 5 minutes and 1 second, one rate-limit window plus that second), and progress marks the wait as the source's meanwhile; these waits count toward the attempts below, so in the worst case one file can wait about 75 minutes at the last address. If more candidates remain, each file gets at most 6 attempts at that address; the final address gets at most 16 attempts. Both counts include the first attempt. Only after attempts are exhausted does the address enter cooldown and the download switch; if no next candidate exists, the task ends as `failed` with the reason and is not restarted on its own. Using **Download to…** again on the Models page then retries it, continuing from the chunks already downloaded (at another address, a branch revision starts over; see "Resume after switching addresses" below).
- **Switch immediately**: Nonretryable source errors, such as HTTP status errors other than those above (including 404 and 401/403) or TLS certificate verification failures, are not retried at the original address. That address immediately enters a 30-minute cooldown, and the download switches to the next candidate.
- **Repeated stalls**: If no response headers or new data arrive for 5 consecutive minutes, the request is cut off and the download attempts to resume. If this happens twice consecutively at the same address and more candidates remain, the address enters cooldown and the download switches. At the final address, no further switch occurs, and the limit of 16 total attempts still applies.
- **Resume after switching addresses**: If the revision is pinned to a commit, downloads can resume after switching addresses; branch-based revisions restart from the beginning when the address changes. If the source does not support Range, resumed downloads also restart from the beginning.

Progress shows the current download site and includes the reason when switching addresses. While a download waits to retry the same address, progress shows, in place of the rate, which attempt comes next of how many, how many seconds until it, and the last failure (or that the source is rate limiting); it shows the rate again once new data arrives. Until all files are in place and verified, progress shows at most 99.9%.

For the full rules, see [How Nodes Try Candidates in Order](configure-pull-settings.md#节点怎样依次尝试).

HTTP directory sources download only from their own directories and are not rewritten by site rules, but they use the node proxy.

## Register an Existing Directory on a Node

First choose the action based on whether the model is already registered:

| Situation | Action |
|---|---|
| The platform does not yet have this model | Select **Register model** → **Local path on node**, choose a node, enter the directory, click **Parse preview**, and register after confirming the model information |
| A model source is already registered, and you want to add a local copy | Select **Register an existing path on a node** from that model's actions, choose a node, and enter the directory; do not create a separate, unrelated model |

Enter an absolute directory path on the node host. If there are multiple local storages, select the storage that owns the path. The path can be outside the storage root, and registration neither copies nor moves files. After completion, confirm the node, path, and availability in the model details. A `registered` copy is already usable; you do not need to wait for it to become `present`.

If deployment evaluation reports insufficient model disk space, check the named node, storage, target directory, and required/available space. If those weights already exist on that node, follow the link to the current model's details, select **Register an existing path on a node**, and evaluate again after registration. The platform uses registered copies to decide how much additional space is needed; other unregistered directories do not automatically become usable copies. Register the model the deployment actually uses so a separate model with the same name does not leave the deployment pointing to the original source.

When a model copy runs out of disk space during download or transfer, its details retain the directory and capacity information from the original error. Insufficient container runtime disk space requires attention to the filesystem holding images and containers; registering a model directory does not resolve that shortage.

The node checks that the directory is readable, contains nonempty files, and has no incomplete downloads. Registration fails if the directory is missing, empty, or contains unfinished `.part` files; any existing registration remains unchanged. A `.part` / `.part.state` beside a file that is complete (at the size `.part.state` records) is a leftover and does not block registration. Directories identified as components or collections of multiple models, and model entries with missing or unverifiable files, are also rejected. The selected directory must identify exactly one complete model entry through its metadata; parent directories, non-model directories, and unknown layouts are rejected. “Registered” does not guarantee that the selected engine can load the model. For the recognition scope, see [Import an Existing Model Library](storages.md#导入已有的模型库); for requests and status codes, see the [API Contract](../reference/api.md#登记节点已有路径).

Registering a path also fills in missing model metadata (config, README, and size) from that directory without overwriting existing metadata. If the directory was downloaded with `huggingface-cli download --local-dir`, all `.cache/huggingface/download/*.metadata` files point to the same commit, and this is the model's only copy, the model is pinned to that commit. This is the offline import workflow; see [Import Models Offline](configure-pull-settings.md#离线导入模型).

### How a Local Directory's Model ID Is Derived

No file in a directory reliably states which repository it is (`config.json` and the model card name a local path or a base model at best), so **Parse preview** derives the model ID from the path alone. When this path on this node is already registered as a local model, registering it again refreshes that model's metadata and keeps its ID and name rather than deriving them again; any other directory takes the first of these rules that applies:

1. A Hugging Face cache snapshot, `<hub>/models--<org>--<name>/snapshots/<commit>`, is `<org>/<name>`: the cache's directory name states the repository itself, so the template library need not confirm it. The files in a snapshot are links into `../../blobs`; the node reads metadata and sizes from the files the links point to.
2. When the last two path components `<org>/<name>` are a repository the template library knows (a template's model ID or a weight source it declares), that repository is taken; for example `/data/models/Qwen/Qwen3-0.6B` becomes `Qwen/Qwen3-0.6B`. A repository without an org is compared with the last component. A ModelScope cache writes `.` in a name as `___` (such as `Qwen3-0___6B`); either spelling is recognized.
3. Otherwise the directory name is taken; a guess the template library cannot confirm is not. When exactly one repository in the template library has the directory's name (under any org), the preview names it and offers a **Use …** button, but does not fill it in for you: different orgs publish models under the same name, and a wrong ID makes a deployment apply another model's templates, launch arguments and weight check.

A recognized repository is filled in as the template library spells it (such as `Qwen/Qwen3-0.6B`). You can change the model ID before registering; a `POST /api/v1/models/local` call without `source_id` gets the ID these rules derive. Models already registered are not changed, and registering their path again does not change their ID.

A model registered from an HTTP directory takes its source ID from the directory name by default; so does a local directory the template library does not recognize. Such a source ID does not match the repository ID an inference template declares (such as `Qwen/Qwen3-0.6B`), so the template does not recognize the model. Click edit next to **Source ID** in the model details and set it to the repository ID. The source ID of a Hugging Face / ModelScope model is the repository itself and cannot be changed; register it again if needed. Existing copies keep their paths, and copies made or downloaded later are placed in directories named after the new source ID. The change is refused while a copy, download, or removal of the model is in progress, or when another model already uses that source ID. The API is `PATCH /api/v1/models/{id}`.

## How Deployments Obtain Models and Images

Confirm two settings when deploying:

- **Weight source**—When the template declares multiple sources, choose whether to run Hugging Face or ModelScope weights. The template's recommended provider is preselected.
- **Save to**—Choose which storage the node saves the model to when it needs to fetch it. Storage that already holds the model is shown as already having it and does not download it again. For the difference between shared storage and restricting which storage can be read, see [Select Storage for Deployment](storages.md#部署时选存储).

Each node decides how to obtain the model when a replica starts:

- If a complete copy exists locally or in shared storage accessible to the node, use it directly;
- If an online node in the same [sync group](configure-pull-settings.md#同步组) holds a copy, copy it from that node;
- Otherwise, download from the selected source. Download addresses are affected by [site rules and node proxies](configure-pull-settings.md); when rules forbid all candidates, the deployment's scheduling reason is `weights_fetch_forbidden`, and the download API returns 409 `WEIGHTS_FETCH_FORBIDDEN`.

Before automatic scheduling selects a node, the page shows “Images and models are fetched automatically according to pull settings after scheduling”. After automatic scheduling selects nodes, or when nodes are specified for manual placement or multi-node deployment, the page shows an estimate for each node: already present, which node to copy from, and the order in which to pull images or download models. This estimate reflects the current state; the node evaluates it again at startup.

“Already local” is determined by model identity rather than download source: the same repo and revision, or different revisions across sources with identical weight
bytes, architecture, and context length.

Images follow the same decision process: use a local image directly; copy from another online node in the sync group if it has the image; otherwise, pull candidates in order. Candidates come from equivalent copies of the image
(the template's own `image_sources`, sources registered in the image catalog, and the image's own address) and source rules applicable to the node. See
[Configure Image Pulls](configure-pull-settings.md). For template-declared sources, see
[Template Syntax](../reference/inference-catalog-spec.md#image_sources模板声明的镜像来源); using them does not count as deviating from the template.
Cached images no longer count toward the scheduler's runtime disk estimate.

## Peer Sync

On the Models page, use **Copy to…** to select a complete source copy, target storage, and nodes, then start copying. In the image sync page, first run **Test direct connection**. Neither manual operation is restricted by sync groups, and each can have its own rate limit. For transfers between nodes, the source and target connect directly; the server does not relay files. For copies involving shared storage, the platform selects a node that can read the source and write to the target.

After a public download fails, you can still transfer a complete copy from an online node. For the respective operations, network requirements, and recovery steps, see [Sync Models and Images Between Nodes](peer-sync-models.md).

Failed peer sync operations can be retried, and ongoing sync operations can be canceled. Do not register partial files as a complete copy. Deleting a node-local copy requires administrator privileges. The API is
`DELETE /api/v1/models/{id}/nodes/{uuid}`; a model used by an active deployment returns 409.

<!-- translation-source-sha256: dcf3a16568b37a24403054c86f589fccc4e333e5fbbaaf945e822f83e6c0eece # Download, Cache, and Sync Models Between Nodes -->

<!-- translation-source-sha256: 4f7ffc91f1b49828db6190aec6417c0966d82707aa86956062486bf15d6c92b6 ## Register and Download a Model -->

<!-- translation-source-sha256: ed207e5b6a6e9ec040193f014322d1a1ed635bd6030a850ecf53bad4593db757 ## Register an Existing Directory on a Node -->

<!-- translation-source-sha256: f907ef817c4fb326584a7856409be8bd45c64661e1251c865d511f6377094e59 ### How a Local Directory's Model ID Is Derived -->

<!-- translation-source-sha256: 28b1888ec62c94266959f5c23d9e648b5668be41b23905e7a30f134f55ad20af ## How Deployments Obtain Models and Images -->

<!-- translation-source-sha256: 660859b5dcc2384df47e115e52fb5c8d9dafd666fd7506738302da05c7603fe3 ## Peer Sync -->
