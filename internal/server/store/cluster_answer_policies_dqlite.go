//go:build linux && dqlite

package store

import "gpuworks.ai/gpuworks/internal/server/materials/materialmodel"

var (
	GrantInterrupted                = materialmodel.GrantInterrupted
	GrantUndecided                  = materialmodel.GrantUndecided
	ProofUnanswered                 = materialmodel.ProofUnanswered
	ProofReadUnanswered             = materialmodel.ProofReadUnanswered
	ProofClusterLost                = materialmodel.ProofClusterLost
	ManifestReadUnanswered          = materialmodel.ManifestReadUnanswered
	ManifestRecheckInterrupted      = materialmodel.ManifestRecheckInterrupted
	MaterialIndexUnanswered         = materialmodel.MaterialIndexUnanswered
	ReplicationUndecided            = materialmodel.ReplicationUndecided
	StartupClassificationUnanswered = materialmodel.StartupClassificationUnanswered
	PeerUnreachable                 = materialmodel.PeerUnreachable
)
