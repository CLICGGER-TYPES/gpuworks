// Package messages defines language-neutral product messages shared by the
// server's domain services and API layer. Human-readable text belongs to the
// client locale resources; the wire contract contains only a stable code and
// interpolation parameters.
package messages

// WarningSeverity controls presentation independently of whether creation is allowed.
type WarningSeverity string

const (
	SeverityWarning WarningSeverity = "warning"
	SeverityError   WarningSeverity = "error"
)

// Warning is a non-blocking, language-neutral product warning.
type Warning struct {
	Severity WarningSeverity `json:"severity,omitempty"`

	Code   string         `json:"code"`
	Params map[string]any `json:"params,omitempty"`
}

// Warning codes used by deployment evaluation.
const (
	WarningVLLMOmniMissing    = "VLLM_OMNI_MISSING"
	WarningVLLMOmniUnverified = "VLLM_OMNI_UNVERIFIED"

	WarningModelNotFound                   = "MODEL_NOT_FOUND"
	WarningImageOverrideIncompatible       = "IMAGE_OVERRIDE_INCOMPATIBLE"
	WarningImageEngineDefaultIncompatible  = "IMAGE_ENGINE_DEFAULT_INCOMPATIBLE"
	WarningImageOverrideUnverified         = "IMAGE_OVERRIDE_UNVERIFIED"
	WarningImageDigestUnverified           = "IMAGE_DIGEST_UNVERIFIED"
	WarningImageCatalogNoMatch             = "IMAGE_CATALOG_NO_MATCH"
	WarningImageCatalogUnavailable         = "IMAGE_CATALOG_UNAVAILABLE"
	WarningPlanningEngineUnavailable       = "PLANNING_ENGINE_UNAVAILABLE"
	WarningPlanningGPUArchCaution          = "PLANNING_GPU_ARCH_CAUTION"
	WarningPlanningModelWeightUnknown      = "PLANNING_MODEL_WEIGHT_UNKNOWN"
	WarningImagePartitionProfileUnbuilt    = "IMAGE_PARTITION_PROFILE_UNBUILT"
	WarningImagePartitionProfileUnverified = "IMAGE_PARTITION_PROFILE_UNVERIFIED"
	WarningImageCatalogNoMatchDomestic     = "IMAGE_CATALOG_NO_MATCH_DOMESTIC"
	WarningImageCatalogUnavailableDomestic = "IMAGE_CATALOG_UNAVAILABLE_DOMESTIC"
	// WarningImageDriverCompatibility: the node's driver is outside what
	// the image's framework version asks for. Advisory (ADR 0019). Params:
	// framework, framework_version, driver, driver_requirement; level and
	// the English reason are a fallback only.
	WarningImageDriverCompatibility = "IMAGE_DRIVER_COMPATIBILITY"
	// WarningImageDriverUnverified: the automatically chosen image's
	// framework ({framework} {framework_version}) cannot be checked against
	// the node's driver: the driver or the version is not reported, or no
	// compatibility rule covers it. Advisory; level and reason are a
	// fallback only.
	WarningImageDriverUnverified = "IMAGE_DRIVER_UNVERIFIED"
	// WarningImageDriverTooOld: the platform's own CUDA image ({image},
	// {framework} {framework_version}) needs driver {minimum_driver} or
	// newer and the node reports {driver}; it cannot start there, so the
	// resolution is blocking (ADR 0019, 2026-12-02 amendment).
	WarningImageDriverTooOld = "IMAGE_DRIVER_TOO_OLD"
	// WarningTemplateImagePinnedByRuntimePatch: the request runs a template
	// spec that patches its own runtime - a pre-start script or assets
	// pinned to the engine sources of its own image ({image}) - on another
	// image ({requested}). The catalog records that such a step exists but
	// not what it does, so the platform states the risk rather than deciding:
	// the patch may refuse the other image's sources and fail the start.
	WarningTemplateImagePinnedByRuntimePatch = "TEMPLATE_IMAGE_PINNED_BY_RUNTIME_PATCH"
	// WarningTemplateImageOverridden: the request runs a template spec on
	// another image ({requested}) than the template's own ({image}). The
	// spec's arguments were validated on its own image; another image's
	// engine may not accept them and fail the start. Advisory: the image
	// is the deployer's choice. A spec that also patches its runtime gets
	// WarningTemplateImagePinnedByRuntimePatch instead, which states the
	// same risk more specifically.
	WarningTemplateImageOverridden = "TEMPLATE_IMAGE_OVERRIDDEN"
	// WarningExtraArgsEngineUnverified: a residual user flag is documented by
	// another engine's dictionary, not this target's. It remains passthrough;
	// dictionary absence is not evidence that the target CLI refuses it.
	// Params: flag, engine, documented_engine.
	WarningExtraArgsEngineUnverified = "EXTRA_ARGS_ENGINE_UNVERIFIED"
	// WarningComputeNetworkFallback: some ranks have a compute network of
	// their own, but not all share it, so the group runs over the management
	// network.
	WarningComputeNetworkFallback = "COMPUTE_NETWORK_FALLBACK"
	// WarningDistributedArchMixed: the ranks of a manual multi-node replica
	// are of one vendor but not one GPU architecture (the key automatic
	// placement groups by). Not refused: tensor parallelism across
	// architectures is known to hang at initialization, pipeline parallelism
	// may work. Params: rank, node, arch, expected_arch.
	WarningDistributedArchMixed = "DISTRIBUTED_ARCH_MIXED"
	// WarningPlanningManualGPUStartup reports a startup estimate above the
	// budget of an explicitly selected group of dedicated GPUs. Params:
	// required_gib, available_gib, rank and node for distributed or PD
	// ranks, role for PD, and unit for multiple instances of the same role.
	WarningPlanningManualGPUStartup = "PLANNING_MANUAL_GPU_STARTUP"
	// WarningPlanningKVBelowContext is an uncertain KV capacity prediction,
	// not a startup/resource refusal. Params: kv_tokens, max_model_len.
	WarningPlanningKVBelowContext = "PLANNING_KV_BELOW_CONTEXT"
	// WarningPlanningGPUsCrossCPU is a plan whose cards share a model while
	// some pair of them talks across CPU sockets (SYS); it runs, limited by
	// that link. Params: gpus, numa, pairs, pair_count.
	WarningPlanningGPUsCrossCPU = "PLANNING_GPUS_CROSS_CPU"
	// WarningDGPUStartupMemory flags a tested configuration that may fail
	// Decode graph capture. Params: quota_gib, utilization, max_utilization.
	WarningDGPUStartupMemory = "DGPU_STARTUP_MEMORY"
	// WarningManualDraftUnavailable: a multi-node or PD draft has no manual
	// command script that runs every rank's own engine command, because ranks
	// of one kind differ in something no platform variable carries (the RDMA
	// device names of two nodes, say). The command cannot be edited from the
	// form; no params.
	WarningManualDraftUnavailable = "MANUAL_DRAFT_UNAVAILABLE"
	// WarningDockerArgHostAccess: a docker arg takes host access (ADR 0129
	// decision 2) and is accepted: the template layer states it, the
	// platform setting container_host_access allows it, or an edit keeps
	// what the deployment already states. Params: arg (the token as
	// written), option. Its refusal is ErrorDockerArgHostAccessRefused.
	WarningDockerArgHostAccess = "DOCKER_ARG_HOST_ACCESS"
	// WarningMountHostPathHostAccess: an extra mount of a protected host
	// directory (ADR 0129 decision 3), accepted the same ways. Params:
	// host_path, protected. Its refusal is
	// ErrorMountHostPathHostAccessRefused.
	WarningMountHostPathHostAccess = "MOUNT_HOST_PATH_HOST_ACCESS"
	// WarningEnvHostAccess: an environment key turns on a vendor runtime's
	// device switch (ADR 0129 decision 8), accepted the same ways as
	// WarningDockerArgHostAccess. Params: key. Its refusal is
	// ErrorEnvHostAccessRefused.
	WarningEnvHostAccess = "ENV_HOST_ACCESS"
	// WarningEnvPlatformOwned: an environment key the platform owns (ADR
	// 0129 decision 8) is accepted because the template layer states it or
	// an edit keeps what the deployment already states. Params: key. Its
	// refusal is ErrorEnvPlatformOwnedRefused.
	WarningEnvPlatformOwned = "ENV_PLATFORM_OWNED"
	// WarningEnvIgnored: an environment key picks the cards a vendor's
	// runtime hands over, which the platform alone decides; the agent makes
	// it unread at every start (ADR 0129 decision 8). Params: key.
	WarningEnvIgnored = "ENV_IGNORED"
	// WarningEnvVendorRuntimeOption: an environment key chooses among what
	// the node's administrator set up for the vendor's runtime, such as
	// extra mount lists (ADR 0129 decision 8). Params: key.
	WarningEnvVendorRuntimeOption = "ENV_VENDOR_RUNTIME_OPTION"
	// WarningEnvPartitionLimitIgnored: on a GPU slice the platform sets the
	// limits; an environment key the slicing library reads for one (its
	// memory limit, its cache path, the library it forwards to) is dropped
	// at every start (GWKS-898). Params: key.
	WarningEnvPartitionLimitIgnored = "ENV_PARTITION_LIMIT_IGNORED"
	// WarningDockerArgAnnotation: a docker arg states an OCI annotation
	// whose key does not ask for CDI devices; the runtime still reads it
	// (ADR 0129 decision 2). One that asks for CDI devices is host access
	// (DOCKER_ARG_HOST_ACCESS_REFUSED). Params: arg (the token as written).
	WarningDockerArgAnnotation = "DOCKER_ARG_ANNOTATION"
	// Container CPU and memory limit warnings (ADR 0121; their error
	// siblings are in container_resources.go).
	// WarningContainerMemoryLimitTight: the memory limit {limit_gib} GiB
	// leaves less than {want_gib} GiB, the floor plus the /dev/shm headroom
	// and the engine's process overhead.
	WarningContainerMemoryLimitTight = "CONTAINER_MEMORY_LIMIT_TIGHT"
	// WarningContainerCPULimitBelowEngineNeed: the CPU limit {limit_cores}
	// cores is below the {required_cores} the API servers, DP ranks and GPU
	// workers need; the engine starts, only slower.
	WarningContainerCPULimitBelowEngineNeed = "CONTAINER_CPU_LIMIT_BELOW_ENGINE_NEED"
)

// WarningKubeEnginePortsOutside: an edit of a Kubernetes entry's engine_ports
// left the ports some running instances hold outside the new range. The edit
// is saved and those instances keep their ports; only ports allocated later
// come from the new range. Params: range ("START-END"), instances (instance_uuid,
// deployment and ports, the ports outside the range, of each).
const WarningKubeEnginePortsOutside = "KUBE_ENGINE_PORTS_OUTSIDE"

// Launch warnings: the platform cannot prove a launch will work, or knows it
// depends on host conditions it cannot see. Evaluate reports them; create and
// the controller never fail on them (the engine log and instance state carry a
// real failure).
const (
	// WarningAscendV1CompatMultiNode: the node-local V1 rendezvous of the
	// vLLM-Ascend rc2 A3 compatibility script cannot coordinate ranks on
	// several nodes. Params: nnodes, runtime, image.
	WarningAscendV1CompatMultiNode = "ASCEND_V1_COMPAT_MULTI_NODE"
	// WarningAscendV1CompatDataParallel: the V1 rendezvous with a data-parallel
	// degree above one has not been verified on real hardware. Params: dp,
	// runtime, image.
	WarningAscendV1CompatDataParallel = "ASCEND_V1_COMPAT_DATA_PARALLEL"
	// WarningAscendCompatManualShell: a manual shell command runs next to the
	// compatibility script, so the platform cannot tell which model runner the
	// script patched for. Params: image, runtime.
	WarningAscendCompatManualShell = "ASCEND_COMPAT_MANUAL_SHELL"
	// WarningEngramSharedMemoryRuntime: Engram shared host memory on a runtime
	// that uses the host /dev/shm and ulimits directly. Params: runtime, flag,
	// shm_gib.
	WarningEngramSharedMemoryRuntime = "ENGRAM_SHARED_MEMORY_RUNTIME"
	// WarningEngramConfigUncertain: an Engram configuration whose shared-memory
	// use cannot be proven, on a runtime that uses the host /dev/shm. Params:
	// runtime, flag, shm_gib.
	WarningEngramConfigUncertain = "ENGRAM_CONFIG_UNCERTAIN"
	// WarningEngramManualUnchecked: a manual shell command mentions Engram but
	// cannot be read statically, so its shared-memory settings are not derived.
	// Params: flag.
	WarningEngramManualUnchecked = "ENGRAM_MANUAL_UNCHECKED"
	// WarningManualCommandPortUnstated: a manual shell command of a launch
	// that serves the API neither states the port flag the platform rewrites
	// nor references the API port variable, so the engine listens on its own
	// default port and the instance never becomes healthy unless that default
	// happens to be the assigned port. Params: flag, variable.
	WarningManualCommandPortUnstated = "MANUAL_COMMAND_PORT_UNSTATED"
	// WarningRequestedAPIPortTaken: the API port the deployment's own command
	// states is taken on the node the preview serves from; an automatically
	// placed replica goes to a node where it is free, and waits while there
	// is none. Params: port, node.
	WarningRequestedAPIPortTaken = "REQUESTED_API_PORT_TAKEN"
	// WarningRequestedAPIPortOutsideKubeRange: the API port the deployment's
	// own command states lies outside the engine port range of a Kubernetes
	// entry; a replica placed on its nodes binds it anyway. Params: port,
	// cluster, start, end.
	WarningRequestedAPIPortOutsideKubeRange = "REQUESTED_API_PORT_OUTSIDE_KUBE_RANGE"
	// WarningRequestedAPIPortScaling: the deployment states its API port, so
	// a node holds one replica on it; a replica added later waits while no
	// other node has the port free. Params: port.
	WarningRequestedAPIPortScaling = "REQUESTED_API_PORT_SCALING"
	// WarningEngineAPIKeyUnresolved: the launch gives its engine an API key
	// the platform cannot read (a shell variable), so the gateway and the
	// agent call the engine without it and its API answers 401. Params: flag.
	WarningEngineAPIKeyUnresolved = "ENGINE_API_KEY_UNRESOLVED"
	// WarningAscendSleepExpandableSegmentsDisabled: the template's allocator
	// setting turns expandable segments on, which Ascend sleep mode cannot
	// run with, so the platform turned it off; NPU memory may fragment more.
	// Params: variable, template_value, value.
	WarningAscendSleepExpandableSegmentsDisabled = "ASCEND_SLEEP_EXPANDABLE_SEGMENTS_DISABLED"
)

// NewWarning constructs a warning while keeping empty parameter maps off the
// wire. It is intentionally small so domain packages do not need API helpers.
func NewWarning(code string, params map[string]any) Warning {
	if len(params) == 0 {
		params = nil
	}
	return Warning{Code: code, Params: params}
}

// Issue is a product error or warning in wire form where the two travel in
// lists: the embedded Warning is the stable code and the params that
// interpolate into the client's localized text; Error is the English text, the
// key an error response carries it under.
type Issue struct {
	Warning
	Error string `json:"error"`
}
