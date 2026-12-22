package messages

// Node requirement product error codes: where a deployment may run, decided in
// package planning and passed on by the api layer.
const (
	// ErrorNodeRequirementsInvalid: the requirements a request states cannot
	// be stored ({detail}).
	ErrorNodeRequirementsInvalid = "NODE_REQUIREMENTS_INVALID"
	// ErrorNodeRequirementsUnmet: a node the request names does not satisfy
	// the deployment's requirements ({detail}).
	ErrorNodeRequirementsUnmet = "NODE_REQUIREMENTS_UNMET"
	// ErrorPlacementStrategyInvalid: placement_strategy is not one of the
	// strategies ({strategy}).
	ErrorPlacementStrategyInvalid = "PLACEMENT_STRATEGY_INVALID"
	// ErrorDeploymentNeverFits: no node of the pool ({pool} nodes, {shapes}
	// hardware shapes) could run a replica even with nothing else on it;
	// {node} refused for {reason}. {memory_contract_hint} (true, otherwise
	// absent) says the refusal is the weight-derived memory estimate alone,
	// which a template's placement contract could replace.
	ErrorDeploymentNeverFits = "DEPLOYMENT_NEVER_FITS"
	// ErrorDeploymentRankNeverFits: rank {rank} of a multi-node or PD
	// deployment could not run on {node} even with nothing else on it, for
	// {reason}, whose own params are {reason_params} and English text, when it
	// has one, {detail}. A PD deployment also
	// names the {role}, and the {unit} (from zero) when the role has several.
	ErrorDeploymentRankNeverFits = "DEPLOYMENT_RANK_NEVER_FITS"
	// ErrorGPUUtilizationTooLow: the engine share of a whole GPU is below its estimated startup requirement.
	ErrorGPUUtilizationTooLow = "GPU_MEMORY_UTILIZATION_TOO_LOW"
	// ErrorNodeRequirementsNotEditable: the deployment's replicas are not
	// placed from a pool ({shape}: multi_node or pd), so it has no node
	// requirements to edit.
	ErrorNodeRequirementsNotEditable = "NODE_REQUIREMENTS_NOT_EDITABLE"
	// ErrorPlacementModeShape: the placement mode of a single-node
	// deployment, which states its placement in its node requirements.
	ErrorPlacementModeShape = "PLACEMENT_MODE_SHAPE"
	// ErrorNodeReplacementInvalid: the node replacement wait is neither 0
	// (never) nor {minimum} to {maximum} seconds.
	ErrorNodeReplacementInvalid = "NODE_REPLACEMENT_INVALID"
	// ErrorUnitPlacementNone: no group of nodes can take the deployment now;
	// how many nodes there are ({nodes}) and how many each check left out
	// ({unmet}, {cordoned}, {offline}, {busy}, {no_network}), and the largest
	// group short of the ranks ({largest}).
	ErrorUnitPlacementNone = "UNIT_PLACEMENT_NONE"
	// ErrorAutoPlacementPDMultiNode: an automatic PD request has a role whose
	// units span nodes ({role}); those name their nodes.
	ErrorAutoPlacementPDMultiNode = "AUTO_PLACEMENT_PD_MULTI_NODE"
	// ErrorPlacementGPUNotOnNode: the request names GPU index {gpu_index},
	// which node {node} ({node_gpus} usable GPUs) does not have.
	ErrorPlacementGPUNotOnNode = "PLACEMENT_GPU_NOT_ON_NODE"
	// ErrorPlacementNumberInvalid: a number the request's placement states at
	// {field} ({value}) is below {minimum}: a parallel degree is at least
	// one, a GPU index at least zero. An unstated degree is left out, never
	// written as zero.
	ErrorPlacementNumberInvalid = "PLACEMENT_NUMBER_INVALID"
	// ErrorPlacementParallelCardsMismatch: the stated degrees need {required}
	// GPUs (TP {tp} × PP {pp} × DP {dp}), which does not fit the {gpus} cards
	// the placement pins on each of {nnodes} nodes ({pinned} in all): across
	// nodes the degrees must use every pinned card, and on one node one
	// replica must fit in the pinned cards. {field} is placement.tp.
	ErrorPlacementParallelCardsMismatch = "PLACEMENT_PARALLEL_CARDS_MISMATCH"
	// ErrorPlacementGPUDuplicate: the request's placement pins card {gpu}
	// twice at {field} (the second statement); a card is pinned once.
	ErrorPlacementGPUDuplicate = "PLACEMENT_GPU_DUPLICATE"
	// ErrorPlacementGPUCountRejected: the template's placement rule does not
	// take the {requested} cards per node the request states at {field}
	// (placement.tp or placement.gpus); on cards like those of node {node},
	// which has {node_gpus} of them (the template's cards of the same memory), it takes
	// {accepted} (a list of counts, none above {node_gpus}). {detail} is the
	// rule's own reason.
	ErrorPlacementGPUCountRejected = "PLACEMENT_GPU_COUNT_REJECTED"
	// ErrorPlacementGPUCountExceedsNode: as ErrorPlacementGPUCountRejected,
	// but every count in {accepted} is more than the {node_gpus} cards node
	// {node} has: the launch needs a node with more cards, or another spec.
	ErrorPlacementGPUCountExceedsNode = "PLACEMENT_GPU_COUNT_EXCEEDS_NODE"
)
