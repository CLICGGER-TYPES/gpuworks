package dto

import "time"

// MemberMaterialReplicas reports canonical replica integrity findings on one
// control-plane cluster member: an active runtime corruption of this source
// member's own canonical replica (cleared once runtime checks confirm all own
// canonical replicas again) and the latest atomic repair of a corrupted
// canonical replica performed by replication since process start.
type MemberMaterialReplicas struct {
	OwnCorrupt   *MemberMaterialOwnReplicaCorrupt `json:"own_corrupt,omitempty"`
	LastRepaired *MemberMaterialReplicaRepaired   `json:"last_repaired,omitempty"`
}

// MemberMaterialOwnReplicaCorrupt is the active coded finding when a source
// member's own canonical replica fails runtime verification
// (CLUSTER_MATERIAL_OWN_REPLICA_CORRUPT).
type MemberMaterialOwnReplicaCorrupt struct {
	Code          string    `json:"code"`
	Digest        string    `json:"digest"`
	Class         string    `json:"class"`
	Path          string    `json:"path"`
	Reason        string    `json:"reason"`
	ExpectedBytes int64     `json:"expected_bytes"`
	Since         time.Time `json:"since"`
}

// MemberMaterialReplicaRepaired is the coded record of the most recent
// corrupted canonical replica atomically replaced by replication since process
// start (CLUSTER_MATERIAL_REPLICA_REPAIRED).
type MemberMaterialReplicaRepaired struct {
	Code          string    `json:"code"`
	Digest        string    `json:"digest"`
	Reason        string    `json:"reason"`
	ExpectedBytes int64     `json:"expected_bytes"`
	ObservedBytes int64     `json:"observed_bytes"`
	Count         uint64    `json:"count"`
	RepairedAt    time.Time `json:"repaired_at"`
}
