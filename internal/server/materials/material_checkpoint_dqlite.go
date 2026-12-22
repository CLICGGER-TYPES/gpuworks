//go:build linux && dqlite

package materials

import "gpuworks.ai/gpuworks/internal/server/cluster"

// materialCheckpointContention reports a statement the database leader
// refused for its WAL checkpoint, so that it never ran: contention, not a
// finding about material. The cluster package recognises the refusal
// (cluster.RefusedForCheckpoint): CLUSTER_DATABASE_CHECKPOINT_BUSY once the
// native connection gave up waiting, or the gateway's refusal beside the
// context's error when the caller's context ended during the wait.
//
// It must be the only cause: an error that joins more than one cause, as a
// pass that also found a peer unavailable or changed bytes, or a wait whose
// context ended, keeps the classification of its other branches; the
// refusal's own branch is contention.
func materialCheckpointContention(err error) bool {
	return cluster.RefusedForCheckpoint(err)
}
