package scheduler

// Reason is the shared explanation unit (feeds instance_events and the topo graph).
type Reason struct {
	Code    string         `json:"code,omitempty"`
	Params  map[string]any `json:"params,omitempty"`
	Message string         `json:"message,omitempty"` // legacy persisted fallback
	Score   int            `json:"score,omitempty"`
	// ManualGPUSelection means choosing this group of whole cards explicitly
	// would turn the estimated shortfall into a warning.
	ManualGPUSelection bool `json:"-"`

	// cardsTaken preserves the live capacity refusal when its explanation
	// names a different way to make room, for controller retry decisions.
	cardsTaken bool
}

// Stable reason codes are part of the server/frontend wire contract. Product
// text for these codes lives in the UI locale resources.
const (
	// ReasonRuntimeUnavailable is no longer produced — a node whose runtime
	// cannot run instances (it cannot use the cards, or never came up) is
	// cordoned instead (store.Node.RuntimeGPUBlocked) — but it stays defined
	// because recorded refusals carry it.
	ReasonRuntimeUnavailable                 = "runtime_unavailable"
	ReasonRuntimeUnsupported                 = "runtime_unsupported"
	ReasonLaunchFeaturesUnknown              = "launch_features_unknown"
	ReasonRuntimeUnreported                  = "runtime_unreported"
	ReasonAcceleratorFeatureUnsupported      = "accelerator_feature_unsupported"
	ReasonPDImageUnsupported                 = "pd_image_unsupported"
	ReasonPDMooncakeImageUnsupported         = "pd_mooncake_image_unsupported"
	ReasonDGPUQuotaImageUnsupported          = "dgpu_quota_image_unsupported"
	ReasonAcceleratorDeviceSelectionRequired = "accelerator_device_selection_required"
	ReasonServingUnavailable                 = "serving_unavailable"
	ReasonDtypeUnsupported                   = "dtype_unsupported"
	ReasonDtypeUnsupportedDetail             = "dtype_unsupported_detail"
	ReasonPartitionUnavailable               = "partition_unavailable"
	ReasonInsufficientDisk                   = "insufficient_disk"
	// The node's vendor does not provide a feature the deployment asks for
	// ({vendor}): engine sleep, ranks on several nodes, a KV disk tier.
	ReasonSleepUnsupportedOnNode     = "sleep_unsupported_on_node"
	ReasonMultiNodeUnsupportedOnNode = "multi_node_unsupported_on_node"
	ReasonPDUnsupportedOnNode        = "pd_unsupported_on_node"
	ReasonKVDiskUnsupportedOnNode    = "kv_disk_unsupported_on_node"
	// ReasonKVBackendUnsupportedOnNode: the node's vendor cannot run the
	// deployment's KV offload backend (ADR 0069).
	ReasonKVBackendUnsupportedOnNode = "kv_backend_unsupported_on_node"
	// ReasonKVDiskKernelTooOld: the launch's image runs its KV disk tier only
	// on a kernel of at least {min_kernel}, and the node runs {kernel}
	// (ADR 0098).
	ReasonKVDiskKernelTooOld      = "kv_disk_kernel_too_old"
	ReasonInsufficientRuntimeDisk = "insufficient_runtime_disk"
	// ReasonInsufficientManagedDirDisk: the disk the node keeps managed
	// directories on cannot hold the template's declared directories on top
	// of the disk reserve (and the image and weights when they share it).
	ReasonInsufficientManagedDirDisk = "insufficient_managed_dir_disk"
	// ReasonAgentCapabilityMissing: the launch uses a platform facility only
	// the node's agent provides (a template's dirs, the peers file a template
	// references), and the agent does not announce it (Params capability,
	// node): it is older than the facility. Planning decides it from the
	// resolved launch (planning.agentCapabilityRefusal).
	ReasonAgentCapabilityMissing = "agent_capability_missing"
	// No card takes work, and why, from the operator's side: the node has
	// no card of its own (none at all, or all lent to virtual machines or
	// held by another driver), its cards are held by processes outside the
	// platform, or none is at a health level that serves.
	ReasonNoOwnedGPU              = "no_owned_gpu"
	ReasonGPUsHeldOutsidePlatform = "gpus_held_outside_platform"
	// ReasonHeldOutsidePlatformSleep: the only cards that could take the
	// partition are shared with processes outside the platform, and a
	// deployment that sleeps could not be woken there while they run.
	ReasonHeldOutsidePlatformSleep = "held_outside_platform_sleep"
	// ReasonHeldOutsidePlatformNotAllowed: cards that could take the
	// partition ({gpus}, {count} on {node}) are shared with processes
	// outside the platform, and no operator enabled scheduling on them or
	// chose them for this deployment.
	ReasonHeldOutsidePlatformNotAllowed = "held_outside_platform_not_allowed"
	// ReasonGPUsHeld: the cards that could take the request ({gpus},
	// {count} on {node}) are held out of scheduling by an extension, which
	// an operator cannot lift; each card's own view says why
	// (store.Store.CardHoldOf).
	ReasonGPUsHeld = "gpus_held"
	// ReasonForeignSharedGPUsUsed: the chosen group includes cards shared
	// with processes outside the platform ({gpus}, {count}, up to
	// {foreign_gib}) because no card free of them could take the request.
	ReasonForeignSharedGPUsUsed     = "foreign_shared_gpus_used"
	ReasonNoHealthyGPU              = "no_healthy_gpu"
	ReasonNoFreeGPU                 = "no_free_gpu"
	ReasonFiltersPassed             = "filters_passed"
	ReasonGPUUtilizationTooLow      = "gpu_memory_utilization_too_low"
	ReasonNoFit                     = "no_fit"
	ReasonSleepResidueBlocksStartup = "sleep_residue_blocks_startup"
	ReasonTPHeadCountNotDivisible   = "tp_head_count_not_divisible"
	ReasonInsufficientSharedGPUs    = "insufficient_shared_gpus"
	ReasonInsufficientEmptyGPUs     = "insufficient_empty_gpus"
	// ReasonPinnedGPUsUnavailable: other deployments ({holders}) hold the
	// GPUs an operator pinned a rank to on the node ({node}, {gpus}); the
	// deployment waits for them.
	ReasonPinnedGPUsUnavailable = "pinned_gpus_unavailable"
	// ReasonPinnedGPUsTooFew: the deployment's replicas ({replicas}) are
	// more than the whole cards an operator pinned them to on {node}
	// ({gpus}) hold at once ({maximum}, {per_replica} cards each); the rest
	// never start there.
	ReasonPinnedGPUsTooFew = "pinned_gpus_too_few"
	// ReasonExternalResourceUnavailable: the platform the node runs on (a
	// cloud's GPU leases) refused to reserve the resources behind the cards
	// the replica was planned on ({node}, {gpus}); nothing was started, and
	// the replica is placed again later. Only a provider.ReservationRefusedError
	// is recorded so; a failure on this side fails the reconcile.
	ReasonExternalResourceUnavailable = "external_resource_unavailable"
	// ReasonCountLimitReached: the generation would take its tenant past a
	// count limit an extension pushed ({dimension}, {gpu_model} for a
	// limit of one GPU model, {level}, {limit}, {used}, {asked}; ADR 0102
	// decision 3.2); nothing was started or reserved, and the replica waits
	// until the tenant holds less or the limit rises. What runs is never
	// stopped to make room.
	ReasonCountLimitReached = "count_limit_reached"
	// ReasonTenantDisabled: the deployment's tenant is disabled (ADR 0100
	// decision 5); nothing was started or reserved, and the replica waits
	// until the tenant is enabled. What runs is never stopped.
	ReasonTenantDisabled  = "tenant_disabled"
	ReasonTopologyNVLink  = "topology_nvlink"
	ReasonTopologyNUMA    = "topology_numa"
	ReasonTopologySameCPU = "topology_same_cpu"
	ReasonTopologyCross   = "topology_cross"
	ReasonTopologySingle  = "topology_single"
	ReasonPacking         = "packing"
	ReasonTightFit        = "tight_fit"
	// ReasonPlacementPreference: the catalog's placement contract ranked this
	// candidate above the others it accepted ({preference}, {count}). Emitted
	// only when the contract stated a non-zero preference.
	ReasonPlacementPreference = "placement_preference"
	// ReasonDegradedGPUsUsed: the chosen group includes GPUs at warning level
	// ({gpus}, {count}) because the fully healthy GPUs could not take the
	// request.
	ReasonDegradedGPUsUsed     = "degraded_gpus_used"
	ReasonPlacementRejected    = "placement_rejected"
	ReasonEnginePortsExhausted = "engine_ports_exhausted"
	// ReasonEnginePortTaken: the API port the deployment's own command
	// states ({port}) is held on the node ({node}) by another instance or a
	// listener its agent reports.
	ReasonEnginePortTaken = "engine_port_taken"
	// ReasonImageDriverTooOld: the node's NVIDIA driver ({driver}) is below
	// the floor ({minimum_driver}) of the platform's own CUDA image the
	// deployment runs ({image}, {framework} {framework_version}); the image
	// cannot start there, so the node is not a candidate (ADR 0019,
	// 2026-12-02 amendment). Params also name the node.
	ReasonImageDriverTooOld    = "image_driver_too_old"
	ReasonImageDeliveryFailed  = "image_delivery_failed"
	ReasonImageDeliveryWaiting = "image_delivery_waiting"
	// ReasonImageSourceForbidden: the pull source rules that apply to the
	// node ({node}) leave it nothing to pull the image ({image}) from.
	ReasonImageSourceForbidden = "image_source_forbidden"
	// ReasonWeightsFetchForbidden: the pull source rules that apply to the
	// node ({node}) leave nowhere to download the model ({model}) from, and
	// no peer or storage has it for the node.
	ReasonWeightsFetchForbidden = "weights_fetch_forbidden"
	ReasonInvalidRequest        = "invalid_request"
	// ReasonPoolEmpty: no node of the deployment's candidate pool can take a
	// replica now - the counts say how many nodes there are ({nodes}), how
	// many its node requirements exclude ({unmet}), how many are cordoned or
	// draining ({cordoned}) and how many are offline ({offline}).
	ReasonPoolEmpty = "pool_empty"
	// ReasonNodeCordoned: a replica that names its node ({node}) waits while
	// an operator has stopped scheduling on it.
	ReasonNodeCordoned = "node_cordoned"
	// ReasonWaitingOnNode: placed on {node}, but waiting there ({stage}).
	ReasonWaitingOnNode = "waiting_on_node"
	// ReasonPoolNoFit: the pool's best candidates ({tried} of {candidates})
	// were each planned and none had room; {node} and {first} are the best
	// one and why it refused.
	ReasonPoolNoFit = "pool_no_fit"
	// ReasonWaitingForYield: the replica fits on {node} once deployments
	// sharing its cards by yield policy give them up ({holders}: each one's
	// {deployment} and the terms it gives way on: {at_once}, or once idle
	// {idle_sec} or, taking turns, at the end of {max_serve_sec}); the
	// residency arbiter puts them to sleep by those terms.
	ReasonWaitingForYield = "waiting_for_yield"
	// ReasonDGPUStartupMemory: legacy wire code retained for persisted
	// scheduling history.
	ReasonDGPUStartupMemory = "dgpu_startup_memory"
	// ReasonDGPUStartupBudgetExceeded: estimated per-GPU startup memory
	// ({required_gib} GiB) exceeds the engine's effective startup budget
	// ({budget_gib} GiB) inside a {quota_gib} GiB dGPU slice.
	ReasonDGPUStartupBudgetExceeded = "dgpu_startup_budget_exceeded"
	// ReasonReservedForSleepers: the replica would fit on {node}'s cards
	// {gpus} but deployments asleep there ({sleepers}: each one's {deployment}
	// and yield {policy}) keep them for a request's wake, and the replica's
	// deployment does not share cards with them (its policy is never).
	ReasonReservedForSleepers = "reserved_for_sleepers"
	// ReasonDoesNotWaitForYield: the replica would fit on {node}'s cards
	// {gpus} were the awake deployments there asleep, but its deployment
	// never yields, so it waits for none of them: {holders} would give way
	// to one that shares cards, {blockers} never yield (each one's
	// {deployment} and yield {policy}). Only the deploy form's evaluation
	// states it.
	ReasonDoesNotWaitForYield = "does_not_wait_for_yield"
	// ReasonHeldByNonYielding: the replica would fit on {node}'s cards {gpus}
	// were the awake deployments there asleep, but {blockers} do not yield to
	// its deployment (each one's {deployment} and yield {policy}); {holders}
	// would, each with its {policy} and the terms of waiting_for_yield. Only
	// the deploy form's evaluation states it.
	ReasonHeldByNonYielding = "held_by_non_yielding"
	// ReasonModelUnavailable: a model the replica reads ({model}) is stuck on
	// its node ({node}) - its acquisition failed or waits for an operator to
	// choose a source ({state}, {detail}).
	ReasonModelUnavailable = "model_unavailable"
	// ReasonStorageUnavailable: the storage the model would come from does
	// not apply to the node or is not ready there ({storage}, {reason}).
	ReasonStorageUnavailable = "storage_unavailable"
	// ReasonModelExceedsCacheLimit: the model alone is larger than the node's
	// cache cap for an nfs_cache storage.
	ReasonModelExceedsCacheLimit = "model_exceeds_cache_limit"
	// ReasonCacheFullInUse: the node's cache cap is taken by models that
	// cannot be evicted, typically ones running deployments read.
	ReasonCacheFullInUse = "cache_full_in_use"
	// ReasonModelMissingInStorage: a shared storage does not hold the model.
	ReasonModelMissingInStorage = "model_missing_in_storage"
	// ReasonStorageDisabled: the node lacks the model and the storage is
	// read-only, so nothing can be put there.
	ReasonStorageDisabled = "storage_disabled"
)

// CardsTaken reports whether a node's refusal is for want of cards that
// instances on it hold: none free, too few empty or shared, none with the
// memory left, or the card a whole-card grant took. Cards given back by an
// instance that leaves the node can lift it; nothing else about the node
// changes.
func CardsTaken(reason Reason) bool {
	if reason.cardsTaken {
		return true
	}
	switch reason.Code {
	case ReasonNoFreeGPU, ReasonNoFit, ReasonInsufficientEmptyGPUs, ReasonInsufficientSharedGPUs, ReasonGPUWholeAllocated:
		return true
	}
	return false
}
