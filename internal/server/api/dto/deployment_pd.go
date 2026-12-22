package dto

// DeploymentPD is the PD section of a deployment (ADR 0028).
type DeploymentPD struct {
	Mode          string `json:"mode"`
	Fallback      string `json:"fallback"`
	KVLoadFailure string `json:"kv_load_failure"`
	// State is not_ready, partial or running; Short says some role has fewer
	// ready instances than desired.
	State string             `json:"state"`
	Short bool               `json:"short"`
	Roles []DeploymentPDRole `json:"roles"`
}

// DeploymentPDRole is one role: its TP, its units and how many are ready.
type DeploymentPDRole struct {
	Role    string `json:"role"`
	TP      int    `json:"tp"`
	PP      int    `json:"pp,omitempty"`
	Desired int    `json:"desired"`
	// Ready counts the role's units the gateway would route to now: running,
	// on online nodes, every rank of a multi-node unit up, and awake.
	Ready int `json:"ready"`
	// Asleep counts the role's units the gateway refuses for sleep, which is
	// why Ready can be short of Desired with nothing down. It is the
	// deployment's asleep_replicas split by role.
	Asleep int `json:"asleep,omitempty"`
	// MayBeEmpty says the mode runs with no instance of the role: it may be
	// scaled to zero and sleep on its own.
	MayBeEmpty bool               `json:"may_be_empty"`
	Units      []DeploymentPDUnit `json:"units"`
}

// DeploymentPDUnit is one desired instance of a role: its leader's node and
// GPUs, and the follower ranks of a multi-node instance in rank order.
type DeploymentPDUnit struct {
	SelectedGPUs []int `json:"selected_gpus,omitempty"`

	NodeUUID      string             `json:"node_uuid"`
	NodeName      string             `json:"node_name,omitempty"`
	GPUs          []int              `json:"gpus,omitempty"`
	Followers     []DeploymentPDRank `json:"followers,omitempty"`
	PlacementWait *ScheduleReason    `json:"placement_wait,omitempty"`
	// FailedAttempts is how many launches of the unit failed (its spent
	// retry budget); LastFailure is the newest one's message, the English
	// fallback of LastRuntimeFailure, its coded reason (the shape of
	// Instance.RuntimeFailure; absent for a row without one).
	FailedAttempts     int             `json:"failed_attempts,omitempty"`
	LastFailure        string          `json:"last_failure,omitempty"`
	LastRuntimeFailure *ProductMessage `json:"last_runtime_failure,omitempty"`
	// RetryExhausted: the unit has no instance and the controller gave up
	// rebuilding it; POST /deployments/{id}/units/retry gives the budget back.
	RetryExhausted bool `json:"retry_exhausted,omitempty"`
}

// DeploymentPDRank is one follower rank of a multi-node PD instance.
type DeploymentPDRank struct {
	SelectedGPUs []int `json:"selected_gpus,omitempty"`

	NodeUUID string `json:"node_uuid"`
	NodeName string `json:"node_name,omitempty"`
	GPUs     []int  `json:"gpus,omitempty"`
}
