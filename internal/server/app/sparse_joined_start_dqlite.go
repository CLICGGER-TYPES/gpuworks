//go:build linux && dqlite

package app

import (
	"context"
	"errors"
	"path/filepath"

	"gpuworks.ai/gpuworks/internal/server/enrollment"
	"gpuworks.ai/gpuworks/internal/server/store"
)

type sparseJoinedStarter interface {
	AwaitingMembershipProof() bool
	WithSparseJoinedLease(context.Context, func(context.Context, string, uint64, string) error) error
	StartProvenSpareRaft(context.Context, store.SparseMembershipProof, []byte, []byte, string, []byte) error
}

// observeSparseQuorumFacts reads fresh, independently authenticated quorum
// facts for a lease-only sparse candidate. Tests may swap it to exercise the
// sparse startup state machine without spawning a database helper.
var observeSparseQuorumFacts = discoverSparseQuorumFacts

// proveAndStartSparseJoinedRaft waits until an independently authenticated
// quorum-backed leader observation proves that this identity-only directory
// belongs to an admitted live spare member, then starts its database process
// under the existing runtime lease. Definitive refusals (a non-spare role on
// an identity-only directory, identity conflict, or absent membership) return
// immediately without starting Raft.
func (a *App) proveAndStartSparseJoinedRaft(ctx context.Context, starter sparseJoinedStarter) error {
	var bundle *enrollmentBundle
	if runtime, ok := a.ha.(*memberRuntime); ok && runtime.bundle != nil {
		bundle = runtime.bundle
	} else {
		var err error
		bundle, err = readEnrollmentBundle(a.cfg.DataDir, false)
		if err != nil {
			return err
		}
	}
	if bundle == nil {
		return errors.New("sparse joined startup requires local enrollment materials")
	}
	materialDir := filepath.Join(a.cfg.DataDir, enrollmentDirectory)
	certPath := filepath.Join(materialDir, "server.pem")
	certificate, err := readJoinMaterialFile(certPath, 128<<10)
	if err != nil {
		return err
	}
	key, err := readJoinMaterialFile(filepath.Join(materialDir, "server.key"), 128<<10)
	if err != nil {
		return err
	}
	waiting := classificationWait{log: a.log, step: "sparse_membership_proof"}
	for {
		var facts enrollment.ClusterQuorumFacts
		leaseErr := starter.WithSparseJoinedLease(ctx, func(leaseCtx context.Context, _ string, _ uint64, _ string) error {
			observed, err := observeSparseQuorumFacts(leaseCtx, a.cfg, bundle)
			if err != nil {
				return err
			}
			facts = observed
			return nil
		})
		if leaseErr != nil {
			if ctx.Err() != nil {
				return leaseErr
			}
			if !waiting.wait(ctx, leaseErr) {
				return leaseErr
			}
			continue
		}
		proof := sparseMembershipProofFromFacts(facts)
		err := starter.StartProvenSpareRaft(ctx, proof, bundle.ca, certificate, certPath, key)
		if err == nil {
			waiting.done()
			if a.log != nil {
				a.log.Info("started joined spare database after live membership proof",
					"leader_id", facts.LeaderID, "term", facts.Term, "index", facts.Index)
			}
			return nil
		}
		if ctx.Err() != nil {
			return err
		}
		if isDefinitiveSparseRefusal(err) {
			if a.log != nil {
				a.log.Error("refusing to start joined database on identity-only directory", "err", err)
			}
			return err
		}
		if errors.Is(err, context.DeadlineExceeded) {
			if !waiting.wait(ctx, err) {
				return err
			}
			continue
		}
		return err
	}
}

func sparseMembershipProofFromFacts(facts enrollment.ClusterQuorumFacts) store.SparseMembershipProof {
	members := make([]store.ClusterTransportMember, 0, len(facts.Members))
	for _, member := range facts.Members {
		members = append(members, store.ClusterTransportMember{
			ID:               member.ID,
			Address:          member.Address,
			Role:             member.Role,
			KeyFingerprint:   member.KeyFingerprint,
			EnrollmentOrigin: member.EnrollmentOrigin,
		})
	}
	return store.SparseMembershipProof{
		ClusterID:          facts.ClusterID,
		CAFingerprint:      facts.CAFingerprint,
		Protocol:           facts.Protocol,
		Term:               facts.Term,
		Index:              facts.Index,
		ConfigurationIndex: facts.ConfigurationIndex,
		LeaderID:           facts.LeaderID,
		Members:            members,
	}
}

func isDefinitiveSparseRefusal(err error) bool {
	return errors.Is(err, store.ErrSparseNonSpareDirectory) ||
		errors.Is(err, store.ErrClusterIdentityConflict) ||
		errors.Is(err, store.ErrClusterAdmissionRejected)
}
