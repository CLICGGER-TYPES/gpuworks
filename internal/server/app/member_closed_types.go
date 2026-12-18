package app

// ClusterPeerEndpoint describes one control-plane cluster member's identity
// and enrollment listener coordinates, resolved from local enrollment
// materials, quorum discovery and persisted cluster membership.
type ClusterPeerEndpoint struct {
	ID               uint64
	Address          string
	Role             string
	Self             bool
	EnrollmentOrigin string
	KeyFingerprint   string
}
