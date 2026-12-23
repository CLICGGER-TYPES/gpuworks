// Package deployment holds the deployment use cases: a request comes in,
// and a plan, a deployment row or a ProductError comes out. Nothing here knows
// about net/http. The HTTP handlers in internal/server/api decode a request,
// call a use case and map its answer onto a status and a DTO; the automation,
// batches and the MCP tools call the same use cases instead of going through
// HTTP or keeping a copy of the logic.
//
// Today it holds creating and evaluating a deployment, with every step they
// run - resolving the template and its weights, admitting the model, planning
// placement, preparing the image and the shared download - the orders of a
// deployment's schedule (Schedules), the change of its dGPU quota
// (DGPUQuotas), the changes of one setting that restart nothing
// (SettingChanges: routing, health check, tokenize, node replacement, yield
// policy and placement mode), changing its replicas (ReplicaChanges) and a PD
// deployment's roles (PDChanges), starting, stopping and deleting one
// (Starter, Stopper, Deleter), restarting one (Restarts), an operator's sleep
// and wake orders (SleepOrders), the nodes a deployment's next replica could
// land on and why not the others (Candidates), the nodes suggested for one
// more replica of a multi-node deployment (UnitSuggestions), testing a
// storage's definition on a node (StorageProber) and adding a storage
// (StorageCreator), with the rules of a definition, deleting a storage with
// the models that have no copy elsewhere (StorageDeleter), the control planes
// sharing a storage (StoragePeers), clearing a storage's node caches
// (StorageCacheClearer), deleting a node with its agent and the idle
// deployments that may go with it (NodeDeleter), evicting the replicas on a
// node (NodeEvictor) and listing what still runs there and whether a drain
// moves it (NodeReplicas), registering a model from a public repository or an
// HTTP directory (ModelRegistrar), changing the source id of a model that
// names no repository (ChangeModelSourceID), reading a registered model's
// metadata again (ModelRefresher), which facts a source or a browser gave
// replace a model's (ApplyModelMeta, ApplyBrowserMeta) and why a source gave
// none (ModelSourceNotice), both shared with registering a model, matching the
// inference templates a deployment is made from against accelerators
// (FilterTemplates, DetectedTemplateSupport, OnlineCardsIn, ResolveChip), and
// the deployment read model the list, the monitor and the batches share
// (StoreRows, ListRows, and EffectiveState, the one state every page shows for
// a deployment). The requests and previews are the API's own types (api/dto):
// the use cases answer exactly what the API sends.
//
// Some validators and helpers are exported only because handlers that still
// live in api - editing a deployment, restarting one instance, the node and
// storage actions - run the same checks. They move here with those handlers.
package deployment
