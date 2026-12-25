package dto

// ClusterBaselineRequest is POST /_cluster/baseline (ADR 0137 decision 19).
type ClusterBaselineRequest struct {
	Cursor string `json:"cursor,omitempty"`
}

// ClusterBaselineItem is one item in a cluster join baseline export.
type ClusterBaselineItem struct {
	Class        string `json:"class"`
	Key          string `json:"key"`
	ConsumerPath string `json:"consumer_path"`
	Size         int64  `json:"size"`
}

// ClusterBaselineResponse is one page of POST /_cluster/baseline.
type ClusterBaselineResponse struct {
	ReadPoint              string                `json:"read_point"`
	Items                  []ClusterBaselineItem `json:"items"`
	NextCursor             string                `json:"next_cursor,omitempty"`
	TotalBytes             int64                 `json:"total_bytes"`
	WindowRemainingSeconds int64                 `json:"window_remaining_seconds"`
}

// ClusterReplacementRequest is POST /_cluster/replacement (ADR 0137 decision 22).
type ClusterReplacementRequest struct {
	OwnID string `json:"own_id"`
}

// ClusterReplacementResponse is the response of POST /_cluster/replacement.
type ClusterReplacementResponse struct {
	Stage                  string `json:"stage"`
	ReplacesKeyFingerprint string `json:"replaces_key_fingerprint"`
	TargetMemberID         string `json:"target_member_id,omitempty"`
	Completed              bool   `json:"completed"`
}
