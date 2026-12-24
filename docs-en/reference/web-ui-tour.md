# Console Page Tour

The web console is a single-page application bundled with the server binary. This page lists all pages by their group in the left menu. The Chinese source uses the Chinese interface labels for page names; this translation uses the English UI labels. Paths are the paths in the browser address bar (frontend routes), and descriptions of content within a page cover tabs and panels at the same path. Routes are defined in `ui/src/App.tsx`, the menu in `ui/src/navigation.tsx`, and the Chinese labels are in `ui/src/i18n/locales/zh/`.

Screenshots show the English UI.

Conventions:

- “Page name” uses the menu item label. A page title that differs from the menu label is noted separately.
- Detail pages have no menu item and are accessible only from a list. They appear under their parent menu here.
- Path segments containing `:` are variables. The `*` in `/inference-templates/*` is a model ID containing a slash, such as `org/model`.
- Menu highlighting uses only the first path segment, so `/monitor/d/3` still highlights “Monitor Center”.

Click any screenshot below to browse the core console pages in a zoomable gallery:

```gallery
![Overview](../assets/screenshots/readme/overview.webp) # Overview: heterogeneous GPU capacity and platform status
![Monitor Center](../assets/screenshots/readme/monitor.webp) # Monitor Center: latency breakdown, concurrency, throughput, and KV cache
![Usage Analytics](../assets/screenshots/readme/usage.webp) # Usage Analytics: token consumption by hour, API key, and model
![Scheduling Analysis](../assets/screenshots/readme/scheduling.webp) # Scheduling Analysis: multi-model GPU sharing residency timeline
![PD Disaggregation](../assets/screenshots/readme/pd.webp) # PD Disaggregation: prefill/decode KV handoff and live requests
![Network Test](../assets/screenshots/readme/network.webp) # Network Test: RDMA and HCCS card-to-card reachability matrix
![Benchmark Report](../assets/screenshots/readme/benchmark.webp) # Benchmark Report: concurrency sweep throughput and TTFT curves
![Inference Templates](../assets/screenshots/readme/templates.webp) # Inference Templates: verified launch specs by accelerator and engine
![GPU Health & AI Assistant](../assets/screenshots/readme/health-ai.webp) # GPU Health & AI Assistant: one-click diagnostics for abnormal cards
```

## Global Shell

By default, the top bar title combines the product name with “Cluster Management Platform”; the screenshots show “GPUWorks Cluster Management Platform”. You can customize it under **Settings → General → Branding**. “Overview” sits at the top of the left menu, above five groups: “Monitoring & Analytics”, “Compute”, “Models”, “Inference”, and “Administration”.

Monitoring and analytics come first, then the compute and models that inference depends on, then inference, with administration last. New features are added at the end of their group, so existing entries keep their place. “Collapse menu” at the bottom folds the menu into an icon bar; the choice is saved in the browser.

The menu lists only the pages the account can use: each entry names the actions its page reads with, and an entry none of whose actions the console manifest lists (`actions` of `GET /api/v1/console/manifest`) is not shown. For example, an account of a non-default tenant sees only Model Repository, Inference Templates, Images, Inference Services, Batches, Evaluations and API Tokens, and the console opens on Model Repository. When the manifest cannot be read, or does not answer within 10 seconds, these entries all show and each page says what it cannot read. Extension pages then also show without waiting, the notice of a limited server appears only once the manifest answers, and the start page may first be `/dashboard`; when the late answer (or a later successful reread) arrives the menu narrows to it, and a viewer still on a start page chosen that way moves to the one the answer gives. Either way, the server refuses every call the manifest would have hidden; the “Tenants” entry shows only when the manifest grants `tenants.manage`. An account without `apikeys.read` sees only the platform API tokens on the API Tokens page. On that page the button that changes a token's priority shows only when the manifest grants `priority_classes.assign`, so not while the manifest cannot be read; a token's usage figures link to Usage analytics only when it grants `usage.read`, so an account of a non-default tenant manages its tenant's inference tokens there without either.

| Entry | Location | Purpose |
|---|---|---|
| Sign in to the console | Every path displays the sign-in page when you are not signed in; visiting `/login` or a tenant's sign-in page `/t/<slug>/login` after signing in redirects to the first menu entry (usually `/dashboard`) | Sign in with an administrator account. If you forget your password, see `reset-password` in [Install and Upgrade the Control Plane](../how-to/install-server.md) |
| Switch language | Right side of the top bar | Switch the interface language |
| Sign out | Icon on the right side of the top bar | End the current session |
| Page not found | Any undefined path | Displays “No resource matches the address you visited.” |
| `/` | Root path | Redirects to the first built-in page of the menu: `/dashboard` when the account can read the dashboard, otherwise the first built-in page the manifest allows; an extension's menu entry is never the start page |
| AI Assistant | No separate path: a persistent right sidebar opens through “AI Assistant” in the top bar or ⌘I / Ctrl+I. AI buttons on models, failed instances, unschedulable deployments, and node details start the corresponding task directly in the sidebar | When empty, lists tasks available on the current page and highlights objects that need attention. Shows platform checks first, then streams AI analysis and suggests follow-up questions after the response. Configure “AI Services” in “Settings” before using AI analysis; see [Use the AI Assistant](../how-to/use-ai-helper.md) |

## Overview

See at a glance whether the cluster is healthy, how busy the GPUs are, and what needs attention.

![Overview](../assets/screenshots/en/dashboard.png)

| Page name | Path | Purpose | Further reading |
|---|---|---|---|
| Overview | `/dashboard` | Cluster overview: “Platform status” (offline compute nodes, abnormal GPUs, abnormal public/private clouds, active agent sessions, and deployments that can sleep), compute node and deployment statistics cards, “Core GPU metrics” (utilization, temperature, power consumption, and GPU memory usage), and capacity distribution by vendor and label | [View Metrics and Search Logs](../how-to/monitor-and-logs.md) |

## Monitoring & Analytics

Live state, GPU occupancy, and long-term usage, in the order you read them when tracking a problem down.

| Page name | Path | Purpose | Further reading |
|---|---|---|---|
| Monitor Center | `/monitor` | Three levels of operational views: cluster, service, and instance. Includes signal cards at the top, the “Service” table, GPU memory by node, “Cluster token throughput”, and the optional “Metric explorer”. Select a shared time range in the upper right, using a preset or a custom range; a custom range does not refresh automatically. The adjacent search box finds requests across deployments by request ID or trace ID. Click a search result or any row in the request view to see its details | [View Metrics and Search Logs](../how-to/monitor-and-logs.md) |
| Service monitoring (secondary page, titled with the deployment name) | `/monitor/d/:id` | Monitor a single deployment: primary diagnosis, stages in the request path, the “Requests” view (live / historical), “Request accounting (last 5 min)”, TTFT / TPOT and two request distribution charts, the “Replicas” table, and “Logs”. Open it from the service table in “Monitor Center”; “Go to deployment” opens the corresponding deployment | [View Metrics and Search Logs](../how-to/monitor-and-logs.md), [PD Disaggregation Deployment](../how-to/pd-disaggregation.md) |
| Scheduling analysis | `/scheduling` | See who holds each card and what scheduling did: the GPU heatmap (one cell per card, hover for its occupants), deployments waiting for placement and waiting wakes, upcoming schedules in the next 24 hours, residency and switching statistics of deployments sharing cards, and the scheduling history (filter by category, deployment, and time; the deployment names and the yield targets in the history are clickable and open the deployment details) | [Use Scheduling Analysis](../how-to/scheduling-center.md) |
| Usage analytics | `/analytics/:tab` | Long-term statistics: “Token usage” (by API key, deployment, or model), “Service quality”, “GPU utilization” (switch the heatmap between utilization, power, temperature, and GPU memory), and “GPU hours”. View any time range by hour or by day, and export to CSV | [View Usage Analytics](../how-to/analyze-operations.md) |

## Compute

Where the compute comes from: connected public and private cloud platforms, and the compute nodes and GPUs, storage, and networks they and your own machines provide.

![Compute Nodes](../assets/screenshots/en/nodes.png)

![GPU Devices](../assets/screenshots/en/gpus.png)

| Page name | Path | Purpose | Further reading |
|---|---|---|---|
| External Platforms | `/providers` | Unified list of public cloud accounts, ZStack Cloud private clouds, standalone Kubernetes clusters, and Slurm clusters: “Quick Connect” cards, instance sync and grouped views (Standalone instances / Managed Kubernetes / Alibaba Cloud E-HPC), one-click Install Agent, cluster apply/uninstall actions, and filtered deep links; see [External Platforms](#外部平台) below | [Rent Cloud GPUs](../how-to/rent-cloud-gpus.md), [Onboard ZStack Cloud](../how-to/onboard-zstack-cloud.md), [Connect a Kubernetes Cluster](../how-to/connect-kubernetes.md), [Connect a Slurm Cluster](../how-to/connect-slurm-nodes.md), [API: Kubernetes (Cluster Connection)](api.md#kubernetes集群接入), [API: Slurm (Cluster Connection)](api.md#slurm集群接入) |
| Compute Nodes (page title “Nodes”) | `/nodes` | Node list and detail drawer: the “Source” column says which external platform a node joined through (an instance of a cloud account, or a node of a Kubernetes cluster) and opens that platform's row under “External Platforms” (for a node of a cloud account's cluster, the account is expanded and that cluster's group scrolled into view), while a node added by hand says “Added by hand”, and one whose source the server could not read says “Source could not be read”; its header filters by source (a cloud account, a cluster, or added by hand; several may be ticked), and the filter is kept in the address as `?source=`; nodes from Kubernetes also carry the system labels “Kubernetes cluster” and “Kubernetes node”, nodes from a Slurm cluster entry “Slurm cluster” and “Slurm node”, and nodes cordoned by Kubernetes show as stopped by the platform, with the reason, in their scheduling status; on an NVIDIA Kubernetes node whose instances can see every GPU device of the node and are held to their own card by `CUDA_VISIBLE_DEVICES` alone, the status row of the drawer's “Overview” tab carries the “GPU devices are soft-isolated” tag, with the reason and copyable commands to restore strict isolation below it (not shown while the node is offline; see [Connect a Kubernetes Cluster](../how-to/connect-kubernetes.md#加速卡厂商自动识别)); “Add node” (curl installation command or SSH wizard), view hardware/GPU/health, read-only “System labels” generated dynamically by the platform from vendor, model, architecture, networks for each role, the storages that apply, and the cloud provider and region of a rented node, and “Agent” version (including the “Upgrade available” badge and “Upgrade Agent”); edit names and node labels, “Diagnose”, “Terminal”, and delete. The drawer also includes “Out-of-band SSH channel”, “Out-of-band recovery”, and “Pull proxy” (read-only, showing the proxy this node uses and dockerd status; Docker nodes offer “Restart dockerd”), plus “Latest rejection” when the node has a handshake rejection record | [Connect, Upgrade, and Uninstall Nodes](../how-to/connect-nodes.md), [Upgrades and Version Compatibility](../how-to/upgrade-and-compatibility.md), [Configure Node Networks](../how-to/configure-networks.md) |
| Terminal (secondary page, titled “Terminal · node name”) | `/nodes/:uuid/terminal` | Full-screen terminal in a new tab without the menu shell. Opens the node host shell by default; `?target=container&ref=<container-id>` opens an instance container. Access it through “Terminal” in “Compute Nodes” or the instance panel in “Inference Services”. Disable it under “Web Terminal” in “Settings” | [Security Model and Trust Boundaries](../explanation/security-model.md), [Complete REST API Routes](api.md) |
| GPU Devices | `/gpus` | Cluster accelerator resources, allocation status, and live load, filterable by node, vendor, model, and allocation status. Allocation status represents the card's current allocation workload: “Unknown” when its node is disconnected, “Unavailable for allocation” when it accepts no allocations, and otherwise classified by occupancy; the adjacent health badge explains why a card cannot be used. Two tabs: “Physical GPUs” (the “dGPU” column shows the number of slices created on a card and their combined limits; “Memory allocation” in the details uses scheduler accounting to chart each slice, overhead beyond limits, sleeping residue, and remaining memory, with actual whole-card usage marked) and “dGPU” (each slice holding a memory quota and its deployment/instance, including starting and sleeping instances; actual memory uses HAMi statistics and excludes approximately 0.4 GiB of CUDA context; the SM reference is sampled, and detail charts use 1-minute averages; inline “Change quota” changes the parent deployment's memory limit and applies it to running instances on save, but engines that allocate memory at startup require an instance restart on the deployment page to use it; slices that cannot apply it immediately show “X GiB after restart”) | [Enable and Troubleshoot dGPU](../how-to/dgpu.md), [GPU, Detection, Deployment, and dGPU Support Matrix](support-matrix.md) |
| Storage | `/storage` | Add and manage storage (local storage, NFS, NFS with a local cache, and already mounted shared directories): test mounts, node scope and coverage, default and disabled (read-only) settings, per-node mount status, other GPUWorks control planes using the storage, scanning and importing an existing model library, and node cache cleanup. Node disk usage levels and managed usage appear below | [Use Storage](../how-to/storages.md) |
| Networks | `/networks` | Declare storage sync, compute, and serving networks and apply them to nodes or node labels. The list includes the built-in “Management” network. “Network guide” opens a separate page with example topologies and settings for typical deployments | [Configure Node Networks](../how-to/configure-networks.md) |
| Network details (secondary page, titled with the network name) | `/networks/:id` | Three tabs: “Overview” (resolved interfaces/addresses on each node, with edit and delete; the built-in management network is read-only, with roles toggled per node), “Internal test” (TCP tests, plus RDMA bandwidth tests for RDMA networks), and “Monitoring” | [Configure Node Networks](../how-to/configure-networks.md) |

### External Platforms

Path: `/providers`. Manages every source that hands compute machines over to GPUWorks in one list:

- **Four source categories and “Quick Connect”**: covers public cloud accounts, ZStack Cloud private cloud environments, standalone Kubernetes clusters (connected via `kubectl apply`, such as self-managed k3s), and standalone Slurm clusters (connected via a command on the Slurm manager node).
  - “Quick Connect” cards show vendor product names where applicable (“ECS”, “ACK”, “E-HPC” for Alibaba Cloud) or resource kinds (VM, Container, Host, Kubernetes, Slurm), with a link icon to the vendor's website; administrators also see “Kubernetes cluster” and “Slurm cluster” cards.
  - The “Add External Platform” dialog chooses the category tab and vendor, listing connectable resources and onboarding paths: cloud vendors require a name and credentials; Kubernetes clusters take a name, management node address, and node selector (“Advanced” adds namespace, agent image registry/image, RuntimeClass, containerd socket, engine port range, idle return, priority, and preemption; each node detects its own accelerator) and return a `kubectl apply` command; Slurm clusters take a name and management node address (“Advanced” adds run-as account, placeholder job account, install/script directories, sbatch arguments, idle return, and queue timeout) and return both the root connect command and a read-only check command.
- **List columns and account sync**:
  - “Vendor” shows the cloud vendor (“—” for standalone Kubernetes/Slurm), “Platform type” shows Public cloud / Private cloud / Kubernetes / Slurm, “Connects” shows resource kinds, clicking “Nodes joined” opens “Compute Nodes” filtered to those nodes, and “Updated” is hidden by default; empty filter results offer “Clear filters”.
  - The left toolbar offers “Sync All” and “Last synced: <time>”. Cloud account rows have “Edit”, “Sync”, and “Delete” buttons; the delete confirmation notes that instances and clusters are no longer synced, cloud resources are not released, joined nodes remain, and connected cluster entries become standalone entries (nodes keep working, but the platform can no longer apply or uninstall).
- **Expanded cloud account view (Standalone instances / Managed clusters / E-HPC)**:
  - Starts with “Sync” and “Last synced: <time>” (hidden for vendors that do not list instances). Vendors without managed clusters (RunPod, ZStack Cloud, etc.) show an ungrouped instance table; individual instances or hosts have “Install Agent”.
  - Vendors with managed clusters (Alibaba Cloud, DigitalOcean) group rows into collapsible sections:
    1. **“Standalone instances” group**: header shows product tag (e.g., “ECS”), instance count, and joined node count, listing account-owned instances excluding cluster node-pool machines.
    2. **Alibaba Cloud E-HPC cluster groups** (between Standalone instances and managed clusters, read live with “Retry” on failure): header shows cluster name, scheduler version, and status, with “Connect” for unconnected Slurm clusters (non-Slurm schedulers note that only Slurm is supported). Shows cluster ID, region, scheduler, status, compute node count, joined nodes, management address, and script directory; queue-scaled compute nodes are not listed individually. Entries whose cluster no longer exists in the account stay grouped for revocation or deletion.
    3. **Managed Kubernetes cluster groups** (ACK managed / ACK dedicated / DOKS): header shows cluster name, type, status, and any “Shared namespace” badge. Unconnected clusters offer “Connect” to choose “GPU node pools” (all selected by default, at least one kept, multi-vendor supported); connected clusters let administrators “Change” pools (warning when removing a held pool; reapply after saving). Displays two-column “label value” pairs for cluster ID, region, version, API server reachability, GPU node pools, joined nodes (e.g., “Nodes: 2 · NVIDIA ×2”), namespace, card return, and creation time; entries for deleted cloud clusters stay grouped for revocation or deletion.
  - Expanding a standalone Kubernetes cluster shows two-column “label value” pairs for “Connected by”, node selector, namespace, card return, creation time, and joined nodes, plus the connect command while no node has joined.
- **Cluster entry actions and status badges**:
  - Common actions appear directly on standalone rows or cloud cluster headers (“Edit” and “Apply to the cluster” for cloud clusters; “Edit” and “Copy connect command” for standalone clusters), with remaining actions under “More” (uninstall/delete below a divider).
  - Kubernetes actions include “Edit”, “Apply to the cluster”, “Remove from the cluster”, “Copy connect command”, “View manifest”, “Uninstall” (ordered `kubectl` commands), “Revoke”, and “Delete”. Slurm actions include “Edit”, “Check and apply” (for cloud-account clusters: runs a read-only check and shows the plan before applying; disabled with hover reason when unavailable), “Copy setup command”, “View script” (token omitted), “Uninstall”, “Revoke”, and “Delete”.
  - A “Shared namespace” badge warns when another entry may share the namespace in the same cluster; deleting a cluster with active nodes shows the remaining count and links to uninstall. Before the first node joins, status is “Not connected yet”, adding “Troubleshoot” after 10 minutes.
- **URL filters and deep links**: supports `?category=<platform type>`, `?state=<state>`, and `?resource=<resource type>` (`state` is filtered server-side and cloud rows reflect their cluster entries' states), `?open=<row>` to expand a row, and `&cluster=<cluster entry>` to scroll to that cluster group (used by Overview links and Compute Nodes “Source” links). Legacy paths `/zstack` and `/kubernetes` redirect here with the corresponding filters.

## Models

What a deployment picks before it starts: models, inference templates, and runtime images.

![Model Repository](../assets/screenshots/en/models.png)

| Page name | Path | Purpose | Further reading |
|---|---|---|---|
| Model Repository | `/models`, alias `/ai-store/ai-model` | Browse and filter registered models; switch between card and list views. “Register model”, “Refresh models” (reload the list), and per-row actions to download to compute nodes, sync to other compute nodes, “Register an existing path on a node”, and “Delete model” | [Download, Cache, and Sync Models Between Nodes](../how-to/download-and-sync-models.md), [Import Models and Images from an HTTP File Server](../how-to/import-from-http.md) |
| Inference Templates | `/inference-templates` | My Templates opens by default. Find custom templates, private copies, templates saved from deployments and read-only imports here. In My Templates or Built-in Catalog, administrators can choose Import Templates → Import local template to upload YAML files or `.gpuworks-catalog.tar.gz` packages, or Import Templates → Online templates to import a spec from the Release or Nightly channel. Built-in Catalog (`?view=builtin`) keeps the organization, engine and chip filters. Manage watched chips to try other models. With repository access enabled or an offline catalog installed, Marketplace (`?view=market`) lets you combine model, plan and GPU terms. Enter `qwen 5090` to find Qwen plans that support the GeForce RTX 5090. Filter by engine, GPU and source, and compare local versions. Compatible with this cluster checks GPU models only. Select a plan to inspect release differences, resource checks and deployment access. | [Inference Catalog model.yaml Syntax Reference](inference-catalog-spec.md), [Executable Inference Catalog Packages](inference-catalog-package.md) |
| Import market plan | `/community/import` | Open the cluster from the public marketplace and sign in to view the exact release. With marketplace access enabled, administrators can also open Inference Templates and choose Import Templates → Import from a marketplace link. Paste the import link from Get this plan and select View this version. Choose Import offline package for a signed original. If the catalog lacks that release, the cluster verifies the signed details directly. Checks with insufficient evidence stay unknown. Readers can review configuration, files, risks and compatibility. Administrators can select Import only, review changes, acknowledge each high risk and select Confirm import. Upgrades require separate confirmation to replace a copy. Importing the same release reuses the existing copy. When eligible, you can also configure deployment. Exiting configuration keeps the copy without starting an instance. | [Offline Preview of Signed Marketplace Templates](api.md#市场签名方案的离线预览) |
| Imported | `/inference-templates?view=mine&origin=imported` | Select Imported in My Templates to distinguish plans with the same name by publisher and version. Use `copy_id` to open a specific read-only copy. Administrators can export the signed original, make an editable private copy, or delete a copy. Deploying a private copy from the deploy page first lists the risks of that launch, and the deployment is created once every high risk is accepted. A running deployment that references the copy prevents deletion. | [Offline Preview of Signed Marketplace Templates](api.md#市场签名方案的离线预览) |
| Deploy a saved copy | `/deploy?copy_id=…&release_id=…` | Open Deployment configuration, select registered weights and edit only the values to change. Restore the original arguments at any time before submission. Choose Evaluate deployment, review the selected node, command and risks, then choose Confirm and start deployment. Edits require a new evaluation. Retry an uncertain result with the original request. Check instance health in deployment details. Upgrading the copy leaves existing deployments on their original release. | [Offline Preview of Signed Marketplace Templates](api.md#市场签名方案的离线预览) |
| Inference template details (secondary page, titled with the model name) | `/inference-templates/*` | Review or deploy the selected plan. Open **More Plans** to compare other plans for this model by weights and precision, including plans for the original model of a clone. Returning restores the comparison. **Clone** opens the copy in the YAML editor. Under **More**, administrators can delete a user template or, when it has multiple plans, remove just the selected user plan. Built-in plans are protected. References can block deletion. **Usage and monitoring** links to the Playground for supported operations. | [Inference Catalog model.yaml Syntax Reference](inference-catalog-spec.md), [Deploy Models, Select GPUs, and Understand Scheduling Results](../how-to/deploy-models.md) |
| Images | `/images` | Manage runtime images by family, version, and node distribution. Three tabs: “System”, “Community”, and “Custom”; beside them are the current tab's “Catalog Series”, “Catalog Versions”, and “Node Copies” counts (“—” while not yet read or when the read failed). The series table can be searched by series name, vendor, engine, or framework, and the “Vendor” column can be filtered; switching tabs resets the search and filters. “System” is read-only (no editing or deletion; versions can be enabled or disabled), with “Check for updates” and “Upload manifest”. Versions removed from the manifest but still referenced display “Deprecated · N references”. The “Add Community Image” drawer under “Community” lists built-in community repository cards and can list all upstream tags from any repository, searchable by name. “Custom” offers “Add Custom Image” for arbitrary references, with engines including callable and vllm-omni; the add drawer can also parse a `docker save` archive from a URL. Delete community/custom images in their detail drawers. The node distribution table shows image IDs (12-character digests) and update times. On nodes, pull images, sync them from other nodes, or fetch them from a URL; rolling tags offer “Pull again” | [Image Catalog and Inference Image Families](image-families.md), [Deploy in Offline Environments](../how-to/deploy-offline.md), [Import Models and Images from an HTTP File Server](../how-to/import-from-http.md) |

## Inference

Manage deployed services in “Inference Services” and create new ones with “Create Deployment” in its header; run large offline jobs in “Batches”, verify in “Playground”, and quantify performance in “Evaluations”.

![Deploy](../assets/screenshots/en/deploy.png)

![Inference Services](../assets/screenshots/en/deployments.png)

![Playground](../assets/screenshots/en/playground.png)

| Page name | Path | Purpose | Further reading |
|---|---|---|---|
| Inference Services | `/deployments` | View model services, instance status, and sleep operations in one place. “Create Deployment” in the header opens the Deploy page. Each row offers “Open Playground”, “Copy curl”, and copying the API endpoint. “More” includes “Clone Deployment”, “Start Benchmark”, “Save as Inference Template”, instance terminals, and deletion. The detail drawer contains “Deployment Details”, instance events and logs (wrapped by default, full screen, and “Export logs”), “Environment & Mounts”, “Launch facts”, and “Per-GPU Telemetry” (dGPU instances show their own slice's memory/limit and SM reference; whole-card figures include other instances on the same card and are provided for reference). PD deployments also have “PD Disaggregation” | [Deploy Models, Select GPUs, and Understand Scheduling Results](../how-to/deploy-models.md), [Put Instances to Sleep and Wake Them](../how-to/sleep-wake.md) |
| Deploy (secondary page, opened from “Create Deployment” in Inference Services) | `/deploy` | Select a model and compute nodes, validate GPU memory and network requirements, and create an inference service. Two modes: “Quick Deploy” and “Expert Deploy”. Expert mode has “Model and Context”, “Performance”, “Resource Configuration”, and “Runtime Environment” tabs, with “Configuration Evaluation” on the right. With parameters such as `?template=`, the title becomes “Deploy Template: …” and “Clone Template” is available | [Deploy Models, Select GPUs, and Understand Scheduling Results](../how-to/deploy-models.md), [Multi-Node Inference](../how-to/multi-node-inference.md), [PD Disaggregation Deployment](../how-to/pd-disaggregation.md), [Scheduling and GPU Memory Estimation](../explanation/scheduling-and-estimation.md) |
| Batches | `/batches` | Run large sets of requests asynchronously: the list shows each batch's status, endpoint, progress (with the failure count), and creation and expiry times, and can be filtered by status; click a row to open the detail drawer, with the summary, request counts, timeline, and metadata, downloads of the input, output, and error files, and “Cancel batch” (confirmed in the page); “Create batch” uploads a JSONL file (the endpoint is the lines' `url`), and creating and cancelling are administrator-only | [Run Batches](../how-to/batch-api.md), [OpenAI-Compatible Gateway](openai-gateway.md) |
| Playground | `/playground` (the menu opens `/playground/chat`) | Verify deployed models' inference API capabilities. Shows only APIs actually declared by the selected deployment spec. “Refresh Models” is in the upper right; the chat page offers “View Code”. TTFT, TPOT, TPS (single-request decode speed = 1000 / TPOT, excluding prefill), Prefill, and Token below each response update live during generation. If the endpoint does not report usage with each chunk, token counts are estimated from chunk counts and marked “≈”. “Stream options (stream_options)” in the “Parameters” panel lets you disable `include_usage` and `continuous_usage_stats`. When the selected model is asleep, the chat, audio and realtime pages share one notice: for a sleep the platform made (yielding cards) it reads “The model is asleep; sending a request wakes it, and the first one waits a few seconds longer.”; for a sleep by hand or by a schedule it reads “The model was put to sleep by hand or by a schedule, so a request does not wake it. Wake it first.” (the chat page has a “Wake” button; on the audio and realtime pages wake it from the Inference Services page) | [OpenAI-Compatible Gateway](openai-gateway.md), [Install GPUWorks and Deploy Your First Model](../tutorials/getting-started.md) |
| Playground · Chat | `/playground/chat` | Chat completions. The conversation list on the left supports creating, switching, renaming, deleting, and collapsing conversations; a comparison is also a conversation. Conversations are stored in this browser's IndexedDB, isolated by account, with the latest 60 retained. Switching models preserves context, and each response identifies the model that answered. Leaving Playground or switching between single chat and comparison does not interrupt generation; refreshing or closing the tab does, and the response is marked “Interrupted” when you return. Up to 4 responses can generate concurrently over HTTP/1.1 and 12 over HTTP/2/3; exceeding the limit rejects the entire generation attempt. “Follow latest reply” at the top is selected by default, clears automatically when you scroll up, and is selected again when you send a message. Copy code blocks or entire responses, including on HTTP deployments. HTML/SVG code blocks offer “Preview”, rendered in an isolated environment in the right drawer with network requests blocked by default | Same as above; for preview isolation, see [Security Model and Trust Boundaries](../explanation/security-model.md) |
| Playground · Completions | `/playground/completion` | Text completions API (`/v1/completions`): sends the prompt unchanged, without a chat template, and streams the continuation and token count | Same as above |
| Playground · Audio | `/playground/audio` | Audio APIs | Same as above |
| Playground · Vector & Rerank | `/playground/vector` | Semantic search, vector output, and rerank scores. The first three ranks are expanded; all scores and the original rerank response are available | Same as above |
| Playground · Image | `/playground/image` | Image generation API | Same as above |
| Playground · Video | `/playground/video` | Video generation API | Same as above |
| Playground · Realtime | `/playground/realtime` | Realtime API | Same as above |
| Playground · Decision | `/playground/decision` | System One decision API (`/v1/systemone`): starts from the server's example; edit the state (text or JSON, preserving entered text across format toggles and sending `{}` when empty in JSON mode), images (when the model declares image input), audio clips and roles (following server-declared `inputs` for accepted formats, per-clip size limit, clip count ceiling, and count-based default roles such as `input` for one clip and `reference` / `comparison` for two) and questions (yes/no, choice, score with optional `score_values`; choice option keys must be unique and non-numeric); inspect or send the full payload from the “Request JSON” drawer, and view option probabilities, decision, mapped score and confidence per question | Same as above |
| Evaluations | `/evaluations` | Evaluation history list: “New Evaluation” wizard (“Choose Question”, “Set Target”, “Configure Load”); view, “Run Again”, and “Delete” on each row; select multiple evaluations to compare them (up to 5) | [Run Evaluations and Interpret Reports](../how-to/benchmark.md) |
| Evaluation details (secondary page, titled with the evaluation name) | `/evaluations/:id` | Verdict summary for a single evaluation, “Target Under Test”, the “Point Results” table and curves, and report export | [Run Evaluations and Interpret Reports](../how-to/benchmark.md) |
| Evaluation comparison | `/evaluations/compare` | Align multiple evaluations across modes by concurrency (arrival rate for open-loop points). Data without shared points remains as isolated points | [Run Evaluations and Interpret Reports](../how-to/benchmark.md) |

The vector playground provides editable English and Chinese sample inputs in the frontend. Semantic search embeds up to 32 uncached documents per request and sends the query separately. Enter any prefixes or instructions required by the model. For example, E5 expects `query: ` before the question and `passage: ` before each document.

## Administration

Access credentials, log search, and server-level settings.

![API Tokens](../assets/screenshots/en/apikeys.png)

![Logs](../assets/screenshots/en/logs.png)

| Page name | Path | Purpose | Further reading |
|---|---|---|---|
| API Tokens | `/apikeys` | Two cards: “Inference tokens” (`gw-`, for downstream applications to call deployed models) and “Platform API tokens” (`gwp_`, for calling management APIs and MCP as yourself, with read-only or read/write scope, optional expiry, and revocation). Both display the plaintext token only once after creation | [OpenAI-Compatible Gateway](openai-gateway.md), [Connect Through MCP](../how-to/use-mcp.md), [Security Defaults Checklist](security.md) |
| Logs | `/logs` | Search container and infrastructure logs by keyword, instance, level, and time (“Log search”) | [View Metrics and Search Logs](../how-to/monitor-and-logs.md) |
| Tenants | `/tenants` | List every tenant and its sign-in page (`/login` or `/t/<slug>/login`), create a tenant (optionally with its first administrator) and rename one; shown only when the console manifest gives `tenants_available`: the caller is a platform administrator (holds `tenants.manage`) and a tenant can be created now or a tenant besides the default exists. While no extension sets a tenant capacity and no tenant besides the default exists, this entry does not show, typing `/tenants` finds nothing, and the account menu names no tenant (by the manifest's `tenant_shown`). When no tenant can be created the button is disabled and the server's reason is shown | [Complete REST API Routes](api.md) |

### Settings

Path: `/settings`. A second-level menu runs down the left side of the page: the “Settings” title and a search box at the top, then the most used categories without a group name, then two groups, “Image & model sources” and “System”. The right side shows the cards of the selected category; the two columns scroll independently. Search matches card titles, their location, and the fields on a card; picking a result opens that category and scrolls to the card. On narrow screens the menu becomes a drop-down.

URL fragments select a category or tab: `#general`, `#access`, `#inference`, `#integrations`, `#pull` (tabs `#pull-rules`, `#pull-proxies` and `#pull-credentials`), `#sync`, `#updates`, `#data`, and `#diagnostics`. A card's own fragment (such as `#security`, `#telemetry`, `#ssh-key`, `#sync-groups`, or `#data-retention`) opens the category and tab containing the card and scrolls to it. Fragments of places that moved still work: `#pull-settings` opens “Online pulls”, and `#nodes` opens “Inference services” (three of the four cards that were under “Nodes & deployments” are there; the SSH key is under “Network & security”).

#### Most used

**General**

- **Branding**: Set the logo, product name, top bar title, and sign-in page introduction. Leave fields empty to use the built-in defaults. Only administrators can change these settings.
  - Selecting an image opens a cropping page with the whole image selected by default. Drag, zoom, or select a new crop; select “Crop to a square” to lock a 1:1 ratio and preview the actual sidebar appearance.
  - After confirmation, the browser resizes the image to within 256 pixels and compresses it. Small, uncropped SVG files are kept unchanged.
  - **Display locations**: The product name (default `GPUWorks`) appears beside the sidebar logo. The top bar title appears at the upper left (defaults to the product name followed by “Cluster Management Platform”, localized to the interface language). The browser tab title and icon also follow the product name and logo. The left side of the sign-in page displays the logo, product name, and introduction. Custom text appears unchanged and is not translated when the interface language changes.
- **Feature experience mode**: Starts or stops a separate console with simulated nodes and data on the console port +10.

**Network & security**

- **Listen addresses**: Written to `server.yaml`.
- **Security**: three switches, all administrator-only. The first allows Playground HTML previews to make network requests; the second, "Accept /v1 inference requests without a token" (`inference_open_access`, off by default), lets `/v1` accept requests that carry no inference token while a request that presents one is still verified, see [Gateway Authentication](openai-gateway.md#认证); the third, "Allow deployments' container options to take host access" (`container_host_access`, off by default), stops refusing `--privileged`, host devices, mounts of protected host directories and the like in a deployment's own options, see [Host Access from Inference Containers](security.md#推理容器的宿主访问).
- **Outbound access policy**: Whether the management node may reach private hosts, and which private hosts are allowed.
- **Web Terminal**: Enable/disable, idle timeout, and concurrency limit.
- **SSH key**: The platform SSH key.

**Inference services**

- **Deployment**: Cluster default for the instance startup timeout.
- **Request priority**: See [Request Priority](../explanation/request-priority.md).
- **Orphan container cleanup**.

**Integrations**

- **AI Services**.
- **MCP service**: Enable/disable, endpoint, and connection examples. Only administrators can change the toggle.
- **Request trace export (OpenTelemetry)**: Collector address, encrypted headers, sampling ratio, trace links, test spans, and runtime status. Only administrators can change these settings; see [Export Request Traces to OpenTelemetry](../how-to/export-request-traces.md).

#### Image & model sources

**Online pulls**: The settings nodes use when they get images and models from outside registries and model sites, in three tabs:

- **Source rules**: Image rules and model site rules; the site rule drawer offers “Test connectivity”.
- **Proxies**: Ordered proxy entries and “Preview the proxy a node uses”.
- **Credentials**: Image registry and model site credentials.

The template market in **Inference templates** uses FlitAI by default. For private and offline installations, see [Configure the template market repository](../how-to/deploy-offline.md#配置模板市场仓库).

**Sync between nodes**: Sync groups, which decide which nodes copy images and models from each other.

See [Configure Image and Model Pulls](../how-to/configure-pull-settings.md).

#### System

**Version & updates**

View and update the server, system image catalog, and inference template catalog.
- Choose the stable release or rolling preview update channel.
- “Check for new versions automatically” controls whether the server checks automatically. When enabled, checks report the installation identifier, server version, and agent version distribution to the publisher. They additionally report the node count and GPU models only when the User Experience Improvement Program is enabled. Disabling automatic checks stops these checks and their associated reporting; the program's daily reports are controlled separately.
- Current and latest values are displayed separately for the server, system image catalog, and inference template catalog.
- Update either catalog with one click or by uploading a file. Upgrade the server from the console or upload an upgrade package; when this is unsupported, an upgrade command is provided.
- **Header notification**: When automatic version checks are enabled, opening the sign-in page starts a server update check (the server checks externally at most once per hour per channel; the sign-in page itself does not show the results). After sign-in, “Update available” appears in the header when the server or an official catalog has an update. Click it to open “Version and updates” in Settings.

**Data retention**


Set retention periods for raw metric samples, container logs, individual request records, token usage, and long-term statistics. Individual request records also have a storage limit. The page includes toggles for three types of long-term statistics and a statistics time zone, with current storage usage shown beside each item.

Shortening a retention period requires confirmation. Data beyond the new retention period is deleted in the background. Only administrators can change these settings; see [View Usage Analytics](../how-to/analyze-operations.md).

**Diagnostics**: Download a diagnostics bundle, and run a scoped debug capture; see [View Metrics and Search Logs](../how-to/monitor-and-logs.md).

Further reading: [Install and Upgrade the Control Plane](../how-to/install-server.md), [Configure Node Networks](../how-to/configure-networks.md), [Configure Image and Model Pulls](../how-to/configure-pull-settings.md), [Use the AI Assistant](../how-to/use-ai-helper.md), [Connect Through MCP](../how-to/use-mcp.md), and [Configuration and Environment Variables](configuration.md).

## Mapping to the API

Every action on a page uses a REST endpoint under `/api/v1`. See [Complete REST API Routes](api.md) for the full route list. For the fields and decision logic behind upgrade-related UI elements (the “Agent” column and “Upgrade available” badge on the node page), see [Upgrades and Version Compatibility](../how-to/upgrade-and-compatibility.md).

<!-- translation-source-sha256: 60e6def2b2dfcb1188fa594bd2d31a93f09b123df3afafd691da7699822d75ae # Console Page Tour -->

<!-- translation-source-sha256: 96f4c3b2bd1ab2ac36f3fb616a3d6d9e65344c4c30afccf64377f4041a3516ff ## Global Shell -->

<!-- translation-source-sha256: 18ce2e47a8708fa1ce477375ce9e19a373111511b9c6702440a2c1592072d012 ## Overview -->

<!-- translation-source-sha256: c8ab7add5fc324741e85b2c819d5ab53e08dfb62527d8e2b6eee70b22c5b7386 ## Monitoring & Analytics -->

<!-- translation-source-sha256: c8f814da68f9fd2ec23939d222bd87809ff2ee99e853e4d25474d432f2f38677 ## Compute -->

<!-- translation-source-sha256: eeaa102aada1bfdb26f5bcabe3da7ce25a078d31990df7cfe52240c093cb3942 ### External Platforms -->

<!-- translation-source-sha256: fb2ee2b483e3f96c5a4af92eae9642ea41c46ead2dda730de9213d06514e3148 ## Models -->

<!-- translation-source-sha256: 824695f4d2e93958d2fa4d80475c9122464eb25a30825d64871da6f96ae143cc ## Inference -->

<!-- translation-source-sha256: e1d644ef4967138cd723db488ad87374ad5f0670649da36c2099526de83495a4 ## Administration -->

<!-- translation-source-sha256: 715271e14779dea92e46c4c4f51742cf5b27260a4469198135db11581fe0ee00 ### Settings -->

<!-- translation-source-sha256: 04542ee877955cacdd78f381a1d9c1a5386c2a3213b4b8eee639a716d0049038 ## Mapping to the API -->

<!-- translation-localized-code-block: e623309260d242a53cc4f1c54887eb6ad6459e90bc59e6284587be6e98bca2dc b33d3c65c9dbb7fd5fe6501fad166a292edc0d9d7db3b70e3e4007c856329d52 -->
