package messages

import (
	"fmt"

	"gpuworks.ai/gpuworks/internal/proto"
)

const (
	ErrorDistributedTemplateTPMismatch = "DISTRIBUTED_TEMPLATE_TP_MISMATCH"
	ErrorDistributedTemplateLayout     = "DISTRIBUTED_TEMPLATE_LAYOUT"
	ErrorDistributedTemplateResolver   = "DISTRIBUTED_TEMPLATE_RESOLVER"
	ErrorDistributedTemplateRejected   = "DISTRIBUTED_TEMPLATE_REJECTED"
)

// DistributedGPUCount reports the capacity of the rank that cannot fit the layout.
func DistributedGPUCount(node string, available, required int) *ProductError {
	return NewProductError(ErrorDistributedGPUCount, fmt.Sprintf("node %s has %d GPUs, the parallelism needs %d per node", node, available, required), map[string]any{"node": node, "available": available, "required": required})
}

// TemplateTPMismatch identifies the degree the placement or the final command
// would use in place of the template's global tensor-parallel degree.
func TemplateTPMismatch(required, actual int, source string) *ProductError {
	return NewProductError(ErrorDistributedTemplateTPMismatch,
		fmt.Sprintf("the template requires TP%d, but %s provides TP%d", required, source, actual),
		map[string]any{"required": required, "actual": actual, "source": source})
}

// TemplateResolverFailure reports an error evaluating a rank's resolver or
// interpreting its result.
func TemplateResolverFailure(node string, err error) *ProductError {
	return NewProductError(ErrorDistributedTemplateResolver, fmt.Sprintf("the template resolver failed on node %s: %s", node, err), map[string]any{"node": node, "reason": err.Error()})
}

// TemplateRankRejected reports a resolver's explicit refusal of a GPU set.
func TemplateRankRejected(node, reason string) *ProductError {
	return NewProductError(ErrorDistributedTemplateRejected, fmt.Sprintf("the template rejected the GPU set on node %s: %s", node, reason), map[string]any{"node": node, "reason": reason})
}

// Product error codes of the deployment use cases (internal/server/deployment):
// creating and evaluating a deployment, and the placement, model, image and
// storage checks they run. The API package aliases the ones its own handlers
// answer with too.
const (
	// ErrorDGPUQuotaImageUnsupported names a selected image that cannot enforce the requested memory quota.
	ErrorDGPUQuotaImageUnsupported = "DGPU_QUOTA_IMAGE_UNSUPPORTED"
	// ErrorServedNameInUse: another deployment serves under the name.
	ErrorServedNameInUse = "SERVED_NAME_IN_USE"
	// ErrorDeploymentOperationsUndeclared: the deployment's model {model}
	// declares no inference operation, so there is no request to show for it.
	ErrorDeploymentOperationsUndeclared = "DEPLOYMENT_OPERATIONS_UNDECLARED"
	// ErrorDeploymentExampleBaseURLInvalid: the base_url an example was asked
	// for is not an http or https origin of at most {max_length} characters
	// (a scheme and a host, no user, path, query or fragment).
	ErrorDeploymentExampleBaseURLInvalid = "DEPLOYMENT_EXAMPLE_BASE_URL_INVALID"
	// ErrorDeploymentEditApplyInvalid: the edit asks to reach the instances
	// in a way ({apply}) its plan does not offer ({options}).
	ErrorDeploymentEditApplyInvalid = "DEPLOYMENT_EDIT_APPLY_INVALID"
	ErrorNodeOffline                = "NODE_OFFLINE"
	ErrorReplicasNegative           = "REPLICAS_NEGATIVE"
	ErrorRoutingPolicyInvalid       = "ROUTING_POLICY_INVALID"
	ErrorDistributedReplicaCount    = "DISTRIBUTED_REPLICA_COUNT"
	ErrorDistributedNodeCount       = "DISTRIBUTED_NODE_COUNT"
	ErrorDistributedTPRequired      = "DISTRIBUTED_TP_REQUIRED"
	ErrorMasterPortInvalid          = "MASTER_PORT_INVALID"
	// ErrorRequestedAPIPortInvalid: the --port a deployment's own command
	// states is not a TCP port. Params: port, minimum, maximum.
	ErrorRequestedAPIPortInvalid = "REQUESTED_API_PORT_INVALID"
	// ErrorRequestedAPIPortAmbiguous: a manual command states several
	// different API ports, so none is the one the platform reserves.
	// Params: ports, flag, variable.
	ErrorRequestedAPIPortAmbiguous = "REQUESTED_API_PORT_AMBIGUOUS"
	// ErrorRequestedAPIPortTaken: the API port a deployment's own command
	// states is taken on the node the operator named, and the deployment
	// runs on that port or not at all. Params: port, node.
	ErrorRequestedAPIPortTaken = "REQUESTED_API_PORT_TAKEN"
	// ErrorRequestedAPIPortReplicas: several replicas pinned to one node
	// would all have to listen on the one API port the command states.
	// Params: port, replicas.
	ErrorRequestedAPIPortReplicas = "REQUESTED_API_PORT_REPLICAS"
	// ErrorAPIPortMultiRank: a multi-node or PD deployment's own command
	// states its API port, while the platform gives each rank its own; the
	// ranks would listen where the gateway does not dial. Params: flag,
	// variable.
	ErrorAPIPortMultiRank         = "API_PORT_MULTI_RANK"
	ErrorDistributedDuplicateNode = "DISTRIBUTED_DUPLICATE_NODE"
	ErrorDistributedNodeOffline   = "DISTRIBUTED_NODE_OFFLINE"
	// ErrorDistributedVendorMismatch: a manual multi-node replica spans GPU
	// vendors, so its ranks cannot form one collective group (ADR 0057,
	// 2026-12-02 revision). Params: rank, node, vendor, expected_vendor.
	ErrorDistributedVendorMismatch              = "DISTRIBUTED_VENDOR_MISMATCH"
	ErrorTemplatePlacementNodeLimit             = "TEMPLATE_PLACEMENT_NODE_LIMIT"
	ErrorDistributedGPUCount                    = "DISTRIBUTED_GPU_COUNT"
	ErrorDistributedParallelIndivisible         = "DISTRIBUTED_PARALLEL_INDIVISIBLE"
	ErrorDistributedPartitionBackendUnavailable = "DISTRIBUTED_PARTITION_BACKEND_UNAVAILABLE"
	ErrorAcquisitionCandidateStale              = "ACQUISITION_CANDIDATE_STALE"
	ErrorAcquisitionImageRequired               = "ACQUISITION_IMAGE_REQUIRED"
	ErrorComputeNetworkNone                     = "COMPUTE_NETWORK_NONE"
	ErrorComputeNetworkMixed                    = "COMPUTE_NETWORK_MIXED"
	ErrorComputeNetworkMismatch                 = "COMPUTE_NETWORK_MISMATCH"
	ErrorComputeNetworkNoAddress                = "COMPUTE_NETWORK_NO_ADDRESS"
	ErrorModelFileChanged                       = proto.ErrorModelFileChanged
	ErrorModelFileSharedMount                   = proto.ErrorModelFileSharedMount
	ErrorModelFilePathOccupied                  = "MODEL_FILE_PATH_OCCUPIED"
	ErrorModelSourceUnavailable                 = "MODEL_SOURCE_UNAVAILABLE"
	ErrorPreflightMinimumNodes                  = "PREFLIGHT_MINIMUM_NODES"
	ErrorPreflightMaximumNodes                  = "PREFLIGHT_MAXIMUM_NODES"
	ErrorPreflightNodeRequired                  = "PREFLIGHT_NODE_REQUIRED"
	ErrorPreflightNodeWhitespace                = "PREFLIGHT_NODE_WHITESPACE"
	ErrorPreflightDuplicateNode                 = "PREFLIGHT_DUPLICATE_NODE"
	ErrorPreflightPortInvalid                   = "PREFLIGHT_PORT_INVALID"
	ErrorPreflightDurationInvalid               = "PREFLIGHT_DURATION_INVALID"
	ErrorPreflightNodeInvalid                   = "PREFLIGHT_NODE_INVALID"
	ErrorPreflightNodeOffline                   = "PREFLIGHT_NODE_OFFLINE"
	ErrorPreflightNodesNotVisible               = "PREFLIGHT_NODES_NOT_VISIBLE"
	ErrorStorageDisabled                        = "STORAGE_DISABLED"
	ErrorCacheRemovalNotStarted                 = "CACHE_REMOVAL_NOT_STARTED"
	ErrorRetiredCacheUnverified                 = "RETIRED_CACHE_UNVERIFIED"
	ErrorStorageRemovalPending                  = "STORAGE_REMOVAL_PENDING"
	ErrorStorageNotWritable                     = "STORAGE_NOT_WRITABLE"
	ErrorStorageUnavailableOnNode               = "STORAGE_UNAVAILABLE_ON_NODE"
	ErrorDeploymentNodeInvalid                  = "DEPLOYMENT_NODE_INVALID"
	ErrorAutomaticPlacementUnavailable          = "AUTOMATIC_PLACEMENT_UNAVAILABLE"
	ErrorAutomaticPlacementStale                = "AUTOMATIC_PLACEMENT_STALE"
	// ErrorImageDriverTooOld: a create or an edit would run the platform's
	// own CUDA image ({image}) on a node ({node}) whose driver ({driver}) is
	// below the image's floor ({minimum_driver}); see WarningImageDriverTooOld.
	ErrorImageDriverTooOld             = "IMAGE_DRIVER_TOO_OLD"
	ErrorTargetVendorInvalid           = "TARGET_VENDOR_INVALID"
	ErrorModelSourceRequiresNewerAgent = "MODEL_SOURCE_REQUIRES_NEWER_AGENT"
	// ErrorFieldInvalid carries a request error that is attributable to a form
	// field but has no more specific stable code; the detail param holds the
	// rule's English fallback.
	ErrorFieldInvalid = "FIELD_INVALID"
	// ErrorEngineInvalid answers an engine the registry does not know.
	ErrorEngineInvalid = "ENGINE_INVALID"
	// ErrorExtraArgsInvalid answers extra-args text the parser cannot read:
	// params reason (deploy.ArgvTextReason) and detail, the English
	// fallback. A command box's text the parser cannot read is
	// ErrorFieldInvalid with the same reason.
	ErrorExtraArgsInvalid = "EXTRA_ARGS_INVALID"
	// ErrorContainerEnvSetAndUnset answers a variable declared in both env
	// and env_unset in a deployment request. Param: key.
	ErrorContainerEnvSetAndUnset = "CONTAINER_ENV_SET_AND_UNSET"
	// ErrorMountContainerPath and ErrorMountHostPath answer extra-mount rows
	// whose path is not an absolute non-root directory; ErrorMountTargetNested
	// answers two mount targets that contain each other.
	ErrorMountContainerPath = "MOUNT_CONTAINER_PATH"
	ErrorMountHostPath      = "MOUNT_HOST_PATH"
	ErrorMountTargetNested  = "MOUNT_TARGET_NESTED"
	// ErrorMountTargetReserved answers a mount target that overlaps a path
	// the platform mounts its own files at (/gpuworks: the peers file, the
	// pre-start wrapper). Params: target, reserved.
	ErrorMountTargetReserved = "MOUNT_TARGET_RESERVED"
	// ErrorMountModelNotFound answers an extra-mount row naming a model that
	// is not registered (any more); model_id is the id the row states.
	ErrorMountModelNotFound = "MOUNT_MODEL_NOT_FOUND"
	// ErrorMountVolumeInvalid answers an extra-mount row whose volume is not
	// a runtime volume name (proto.ValidVolumeName); resource is the volume.
	// The agent refuses such a mount with the same code.
	ErrorMountVolumeInvalid = proto.ErrorMountVolumeInvalid
	// ErrorAutoPlacementTPRequired: an automatic multi-node request states no
	// placement.tp, so how many free GPUs each node needs is unknown.
	ErrorAutoPlacementTPRequired = "AUTO_PLACEMENT_TP_REQUIRED"
	// ErrorInferenceTemplateNotFound names the missing template_id in a request.
	ErrorInferenceTemplateNotFound = "INFERENCE_TEMPLATE_NOT_FOUND"
	// ErrorInferenceSpecNotFound names the unavailable source and spec name.
	ErrorInferenceSpecNotFound = "INFERENCE_SPEC_NOT_FOUND"
	// ErrorInferenceSpecsNoMatch reports that a draft's catalog filters exclude
	// all spec rows. Params: source, engine, scenario.
	ErrorInferenceSpecsNoMatch = "INFERENCE_SPECS_NO_MATCH"
	// ErrorTemplateModelMismatch: the request selects a model (model_id)
	// whose repository id serves none of the template spec's weight sources
	// (repo_id@revision is the source the spec resolved). The server refuses
	// the choice rather than substituting another model.
	ErrorTemplateModelMismatch = "TEMPLATE_MODEL_MISMATCH"
	// ErrorRankWeightsModelNotRankZero: the request names a model (model_id)
	// for a spec with rank-scoped weights, and the model is not rank 0's
	// subfolder (want) of the repository but subfolder: the named model is
	// what rank 0 mounts.
	ErrorRankWeightsModelNotRankZero = "RANK_WEIGHTS_MODEL_NOT_RANK_ZERO"
	// ErrorRankWeightsPDUnsupported: a spec with rank-scoped weights is
	// deployed as PD, whose roles' ranks do not number one group.
	ErrorRankWeightsPDUnsupported = "RANK_WEIGHTS_PD_UNSUPPORTED"
	// ErrorManualCommandRankBlind: a multi-node or PD request's manual
	// command references none of the variables that tell its launches apart,
	// so every rank would start as the same rank in the same role. missing
	// lists the prefixed variable names the command has to reference.
	ErrorManualCommandRankBlind = "MANUAL_COMMAND_RANK_BLIND"
	// ErrorCommandOverrideRankBlind: a multi-node or PD request overrides
	// Cmd outside manual mode. Such an override is one argv every rank would
	// run as written; only a manual command is expanded per rank.
	ErrorCommandOverrideRankBlind = "COMMAND_OVERRIDE_RANK_BLIND"
	// ErrorDistributedParallelismUnavailable: no TP × PP layout fits a manual
	// multi-node draft that left a degree blank. params.node names the rank
	// that refused (every node, for no_layout); params.reason is a scheduler
	// refusal code or a RecommendationReason, and params.reason_params, when
	// present, that reason's own params.
	ErrorDistributedParallelismUnavailable = "DISTRIBUTED_PARALLELISM_UNAVAILABLE"
)

// The values of ErrorDistributedParallelismUnavailable's params.reason that
// the recommendation itself decides; the UI words each one.
const (
	RecommendationReasonNoLayout = "no_layout"
)

// ErrorDeploymentImageSourcesCurrent: the deployment's record of its
// template's image sources ({deployment}) is not out of date - its template
// spec is gone, it runs another image than the spec's, or the sources
// already match - so there is nothing to refresh (ADR 0038, 2026-12-09
// amendment).
const ErrorDeploymentImageSourcesCurrent = "DEPLOYMENT_IMAGE_SOURCES_CURRENT"

// ErrorDeploymentDeleting: the deployment is being deleted, so a change to
// it is refused.
const ErrorDeploymentDeleting = "DEPLOYMENT_DELETING"

// ErrorDeploymentNotActive: a deployment that is not active ({state}), or
// one of its instances, cannot be restarted.
const ErrorDeploymentNotActive = "DEPLOYMENT_NOT_ACTIVE"

// ErrorRestartStrategyInvalid: a restart's strategy ({strategy}) is neither
// rolling nor all.
const ErrorRestartStrategyInvalid = "RESTART_STRATEGY_INVALID"

// ErrorNodeRPCUnavailable: this server has no way to call its nodes' agents.
const ErrorNodeRPCUnavailable = "NODE_RPC_UNAVAILABLE"
