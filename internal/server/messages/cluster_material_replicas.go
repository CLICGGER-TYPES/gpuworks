package messages

import "fmt"

// Control-plane cluster material canonical replica integrity codes:
//
//   - ErrorClusterMaterialReplicaRepaired: a corrupted canonical replica on
//     this member was atomically replaced with verified bytes received via
//     replication.
//   - ErrorClusterMaterialOwnReplicaCorrupt: this source member's own
//     canonical replica did not match its published manifest at runtime,
//     closing eligibility as a negative verdict until repaired.
const (
	ErrorClusterMaterialReplicaRepaired   = "CLUSTER_MATERIAL_REPLICA_REPAIRED"
	ErrorClusterMaterialOwnReplicaCorrupt = "CLUSTER_MATERIAL_OWN_REPLICA_CORRUPT"
)

// ClusterMaterialReplicaRepaired are the parameters of
// ErrorClusterMaterialReplicaRepaired.
type ClusterMaterialReplicaRepaired struct {
	Digest        string
	Reason        string
	ExpectedBytes int64
	ObservedBytes int64
	Count         uint64
}

// Params are the code's parameters on the wire.
func (p ClusterMaterialReplicaRepaired) Params() map[string]any {
	return map[string]any{
		"digest":         p.Digest,
		"reason":         p.Reason,
		"expected_bytes": p.ExpectedBytes,
		"observed_bytes": p.ObservedBytes,
		"count":          p.Count,
	}
}

// ClusterMaterialReplicaRepairedFallback is the English text of
// ErrorClusterMaterialReplicaRepaired, matching the client's English copy.
func ClusterMaterialReplicaRepairedFallback(p ClusterMaterialReplicaRepaired) string {
	return fmt.Sprintf("A corrupted canonical material replica (%s) on this member (%s; expected %d bytes, saw %d bytes) was atomically replaced from replication (%d repaired since start). Check this member's disk.",
		p.Digest, p.Reason, p.ExpectedBytes, p.ObservedBytes, p.Count)
}

// ClusterMaterialOwnReplicaCorrupt are the parameters of
// ErrorClusterMaterialOwnReplicaCorrupt.
type ClusterMaterialOwnReplicaCorrupt struct {
	Digest        string
	Class         string
	Path          string
	Reason        string
	ExpectedBytes int64
}

// Params are the code's parameters on the wire.
func (p ClusterMaterialOwnReplicaCorrupt) Params() map[string]any {
	return map[string]any{
		"digest":         p.Digest,
		"class":          p.Class,
		"path":           p.Path,
		"reason":         p.Reason,
		"expected_bytes": p.ExpectedBytes,
	}
}

// ClusterMaterialOwnReplicaCorruptFallback is the English text of
// ErrorClusterMaterialOwnReplicaCorrupt, matching the client's English copy.
func ClusterMaterialOwnReplicaCorruptFallback(p ClusterMaterialOwnReplicaCorrupt) string {
	return fmt.Sprintf("This source member's own canonical material replica for %s (%s, %s, expected %d bytes) failed runtime verification (%s); member readiness is closed. Check this member's disk and restore the replica.",
		p.Class, p.Path, p.Digest, p.ExpectedBytes, p.Reason)
}
