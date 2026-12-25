package dto

// DebugSessionStart opens a debug session. Zero duration or size takes the
// server's default (DebugSessionLimits).
type DebugSessionStart struct {
	DurationSeconds int      `json:"duration_seconds,omitempty"`
	MaxBytes        int64    `json:"max_bytes,omitempty"`
	DeploymentIDs   []uint   `json:"deployment_ids,omitempty"`
	NodeUUIDs       []string `json:"node_uuids,omitempty"`
}

// DebugSessionState is the open debug session, or the last one (nil before
// the first), with the bounds a new one may take.
type DebugSessionState struct {
	Session *DebugSession      `json:"session"`
	Limits  DebugSessionLimits `json:"limits"`
}

// DebugSessionLimits are the server's debug session bounds.
type DebugSessionLimits struct {
	DefaultDurationSeconds int   `json:"default_duration_seconds"`
	MinDurationSeconds     int   `json:"min_duration_seconds"`
	MaxDurationSeconds     int   `json:"max_duration_seconds"`
	DefaultMaxBytes        int64 `json:"default_max_bytes"`
	MaxMaxBytes            int64 `json:"max_max_bytes"`
	NodeMaxBytes           int64 `json:"node_max_bytes"`
	RequestMaxBytes        int64 `json:"request_max_bytes"`
	KeepDays               int   `json:"keep_days"`
}

// DebugSession is a debug session as it stands.
type DebugSession struct {
	ID            string             `json:"id"`
	StartedBy     string             `json:"started_by"`
	StartedAt     string             `json:"started_at"`
	Until         string             `json:"until"`
	MaxBytes      int64              `json:"max_bytes"`
	DeploymentIDs []uint             `json:"deployment_ids"`
	Nodes         []DebugSessionNode `json:"nodes"`
	Open          bool               `json:"open"`
	// Ended is why a closed session ended: deadline, size_limit, stopped,
	// leader_change (its leadership term ended) or server_stopped.
	Ended          string `json:"ended,omitempty"`
	EndedAt        string `json:"ended_at,omitempty"`
	ServerLogBytes int64  `json:"server_log_bytes"`
	RequestBytes   int64  `json:"request_bytes"`
	Requests       int64  `json:"requests"`
}

// DebugSessionNode is one node's part: collecting, skipped (offline, or an
// agent without debug sessions: reason offline / unsupported) or failed.
type DebugSessionNode struct {
	UUID   string `json:"uuid"`
	Name   string `json:"name"`
	State  string `json:"state"`
	Reason string `json:"reason,omitempty"`
}

// DiagnosticsBundleStart begins a diagnostics collection. From and To are
// RFC 3339; both empty is the last hour. Doctor (default true) runs each
// collected node's diagnosis. With no node named, the nodes of the chosen
// instances (and deployments' instances) are collected. Startup has the
// server choose the window and the nodes left out, and the instances, so
// that the collection covers the deployments since their startup.
type DiagnosticsBundleStart struct {
	From          string   `json:"from,omitempty"`
	To            string   `json:"to,omitempty"`
	DeploymentIDs []uint   `json:"deployment_ids,omitempty"`
	InstanceUUIDs []string `json:"instance_uuids,omitempty"`
	NodeUUIDs     []string `json:"node_uuids,omitempty"`
	Startup       bool     `json:"startup,omitempty"`
	Doctor        *bool    `json:"doctor,omitempty"`
}

// DiagnosticsBundles lists the kept collections, newest first, with the
// bounds a new one may take. On a control-plane cluster each member keeps
// the collections it made and the list asks every member (ADR 0120
// decision 3); Coverage names the members that did not answer, whose
// collections are not listed. It is absent when every member answered,
// and on a single server.
type DiagnosticsBundles struct {
	Bundles        []DiagnosticsBundle        `json:"bundles"`
	Limits         DiagnosticsBundlesLimits   `json:"limits"`
	SuggestedScope *DiagnosticsSuggestedScope `json:"suggested_scope,omitempty"`
	Coverage
}

// DiagnosticsSuggestedScope is the server's recommended default scope for a
// new diagnostics collection: recently failed deployments first, falling back
// to recently active deployments when all are healthy, plus their nodes and
// recently active nodes within the collection limits. It is present only when
// the request asks for it (include=suggested_scope).
type DiagnosticsSuggestedScope struct {
	WindowSeconds       int      `json:"window_seconds"`
	DeploymentIDs       []uint   `json:"deployment_ids"`
	FailedDeploymentIDs []uint   `json:"failed_deployment_ids"`
	NodeUUIDs           []string `json:"node_uuids"`
}

// DiagnosticsBundlesLimits are the server's collection bounds.
type DiagnosticsBundlesLimits struct {
	DefaultWindowSeconds int `json:"default_window_seconds"`
	MaxWindowSeconds     int `json:"max_window_seconds"`
	MaxNodes             int `json:"max_nodes"`
	MaxInstances         int `json:"max_instances"`
	KeepDays             int `json:"keep_days"`
}

// DiagnosticsBundle is a collection: running, ready (downloadable) or
// failed. Code says why a failed one failed when the server knows
// (DIAGNOSTICS_COLLECTION_TERM_ENDED, DIAGNOSTICS_COLLECTION_INTERRUPTED,
// DIAGNOSTICS_COLLECTION_STORAGE_FULL); Params carries structured parameters
// for Code when applicable; Error is its English fallback, or the failure's
// own text without a code.
type DiagnosticsBundle struct {
	ID            string                        `json:"id"`
	RequestedBy   string                        `json:"requested_by"`
	CreatedAt     string                        `json:"created_at"`
	FinishedAt    string                        `json:"finished_at,omitempty"`
	From          string                        `json:"from"`
	To            string                        `json:"to"`
	DeploymentIDs []uint                        `json:"deployment_ids"`
	InstanceUUIDs []string                      `json:"instance_uuids"`
	NodeUUIDs     []string                      `json:"node_uuids"`
	Doctor        bool                          `json:"doctor"`
	State         string                        `json:"state"`
	Code          string                        `json:"code,omitempty"`
	Params        *DiagnosticsBundleErrorParams `json:"params,omitempty"`
	Error         string                        `json:"error,omitempty"`
	SizeBytes     int64                         `json:"size_bytes"`
	Items         []DiagnosticsBundleItem       `json:"items"`
	// Member names the control-plane cluster member that keeps the
	// collection, by its database address; absent on a single server.
	Member string `json:"member,omitempty"`
	// ItemsOmitted says the member keeping the collection left its items
	// out of the list to fit the bound of the members' route; the archive
	// holds them all. Items is then empty.
	ItemsOmitted bool `json:"items_omitted,omitempty"`
}

// DiagnosticsBundleItem is one part of a collection, as a check (ADR 0067).
// ID names the kind of part (server_log, node_agent_log, ...), Path its place
// in the archive. Status is pass (collected whole), warn (cut at its size
// bound), skip (not read: the node is offline or its agent predates the read)
// or fail; Code and Params render the reason for every status but pass, and
// Message is the English fallback. Evidence is the failed read's own error
// text.
type DiagnosticsBundleItem struct {
	ID       string                       `json:"id"`
	Path     string                       `json:"path"`
	Status   string                       `json:"status"`
	Code     string                       `json:"code,omitempty"`
	Params   *DiagnosticsBundleItemParams `json:"params,omitempty"`
	Message  string                       `json:"message,omitempty"`
	Evidence string                       `json:"evidence,omitempty"`
	Bytes    int64                        `json:"bytes"`
}

// DiagnosticsBundleErrorParams carries structured parameters for a failed
// collection's Code (ADR 0067).
type DiagnosticsBundleErrorParams struct {
	Path           string `json:"path,omitempty"`
	AvailableBytes *int64 `json:"available_bytes,omitempty"`
	TotalBytes     *int64 `json:"total_bytes,omitempty"`
	Member         string `json:"member,omitempty"`
}

// DiagnosticsBundleItemParams are the values the text of an item's code
// interpolates: the part's path and, for a node's part, the node.
type DiagnosticsBundleItemParams struct {
	Path string `json:"path"`
	Node string `json:"node,omitempty"`
}
