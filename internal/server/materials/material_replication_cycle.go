//go:build linux && dqlite

package materials

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"gpuworks.ai/gpuworks/internal/server/materials/materialmodel"
)

// ReplicateCycle verifies installed state anew only between mandatory
// installations. It restores no business authority and never shares a grant.
//
// carried is a verdict found before the cycle (the startup check), and the
// periodic check below may find another. Either is enforced against proofs
// that ran while the old publication was current: when the cycle commits a
// new publication of this member's material, eligibility is invalidated at
// that moment, and a proof started after it stands on its own. A cycle that
// commits no new publication, because it failed first or because its
// manifest is the one already published (the verdict was about something a
// publication does not change, such as a peer's installed copy), returns the
// verdict, so its pass closes and the next one forces an installation, as
// before.
func (s *Service) ReplicateCycle(ctx context.Context, bundle *Bundle, sourceID uint64, sourceKey string, expected materialmodel.ClusterIdentity, grant materialmodel.ClusterMembershipGrant, installedDigest string, sameMembers, forceInstall bool, carried Veto) error {
	return s.ReplicateCycleWith(ctx, bundle, sourceID, sourceKey, expected, grant, installedDigest, sameMembers, forceInstall, carried,
		CheckReplicationRestart,
		ReplicateRequiredObserving,
	)
}

func (s *Service) ReplicateCycleWith(
	ctx context.Context,
	bundle *Bundle,
	sourceID uint64,
	sourceKey string,
	expected materialmodel.ClusterIdentity,
	grant materialmodel.ClusterMembershipGrant,
	installedDigest string,
	sameMembers, forceInstall bool,
	carried Veto,
	checkRestart func(context.Context, string, materialmodel.Repo, *Bundle, uint64, string, materialmodel.ClusterIdentity, materialmodel.ClusterMembershipGrant, *ScanStability) (materialmodel.MaterialManifestRecord, error),
	replicate func(context.Context, string, materialmodel.Repo, *Bundle, string, bool, *slog.Logger, func(context.Context) error, func(MaterialInventory) error, func(materialmodel.MaterialManifestRecord)) error,
) error {
	veto := carried
	if err := ctx.Err(); err != nil {
		return veto.result(err)
	}
	// Every full pass completes this member's data-class files and cleans
	// up, also one whose self-check finds the publication current and
	// stops there; the holder routes open after the first (ADR 0148
	// decisions 1 and 4).
	s.TakeOverBatchFiles(ctx, bundle)
	s.CompleteMaterialsLogged(ctx, bundle, sourceID)
	repo := s.repo()
	selfChecked := sameMembers && installedDigest != "" && !forceInstall
	// judgeOwn says the periodic check did not judge this member's own
	// files: it found them changing, or the member is alone and has no peer
	// to confirm with. The pass then judges its scan against its own
	// publication before it may copy or publish anything (ADR 0148
	// decision 3).
	judgeOwn := false
	checkCtx := WithOwnCanonicalReplicaObserver(WithDigests(ctx, s.CurrentDigests()), s.ObserveOwnCanonicalReplica)
	if selfChecked {
		pointer, err := checkRestart(checkCtx, s.Host.DataDir, repo, bundle, sourceID, sourceKey, expected, grant, &s.Stability)
		judgeOwn = errors.Is(err, ErrOwnRewritten) || errors.Is(err, ErrRestartAlone)
		s.LogMembersPending(err)
		if canceled := ctx.Err(); canceled != nil {
			if materialCycleHasLiveCause(err) {
				if ReplicationFailureInvalidates(err) {
					s.invalidateOutcome(materialmodel.CloseMaterialCheck, PassOutcomeOf(err).Verdict())
				}
				return veto.result(errors.Join(err, canceled))
			}
			return veto.result(canceled)
		}
		if err == nil && pointer.Digest == installedDigest {
			s.MaterialRestartConfirmed(grant.Authorized(), sourceID, pointer.Digest)
			return veto.result(nil)
		}
		if err == nil {
			err = errors.New("periodic material check observed a different installed manifest")
		}
		if ReplicationFailureInvalidates(err) {
			// Repairing the bytes cannot erase this failure or revive the
			// previous proof. A new readiness proof must establish authority.
			s.invalidateOutcome(materialmodel.CloseMaterialCheck, PassOutcomeOf(err).Verdict())
			veto = veto.with(err, materialmodel.CloseMaterialCheck)
		}
		// A member that answered "not received" is asked again by this
		// pass's installation, after the pass pushed it what it lacks: a
		// refusal there of a manifest the pass did not push to it is the
		// verdict (PushedRefusal), so it is never skipped forever.
		var pending *MemberPendingError
		if errors.As(err, &pending) {
			forceInstall = true
		}
	}
	if err := ctx.Err(); err != nil {
		return veto.result(err)
	}
	if errors.Is(veto.err, ErrSSHHostKeysMalformed) {
		// Never publish a corrupted ssh-hostkeys.json as the new trust root,
		// whether found by the startup check (carried) or the periodic restart check.
		return veto.result(nil)
	}
	replicateCtx := WithLocalCopyObserver(
		WithPeerNotReceived(ctx, &s.PeerNotReceived),
		LocalCopyObserver{
			onFileCopied: func(path string) {
				s.Stability.clearMismatchPath(RelativePath(s.Host.DataDir, path))
			},
			onAllCopied: func() {
				s.Stability.clearMismatches()
				s.unstableObserved(time.Now().UTC(), s.Stability.unstableCount())
			},
		},
	)
	err := replicate(replicateCtx, s.Host.DataDir, repo, bundle, installedDigest, forceInstall, s.Host.Log, s.yieldWarmMaterialBatch,
		func(inventory MaterialInventory) error {
			now := time.Now().UTC()
			// The periodic check judges this member's own material against
			// its publication; a pass it skipped judges the scan instead, so
			// such a difference is a verdict on every pass, enforced when
			// the pass publishes (ADR 0095 decision 3). New material alone
			// is not one.
			if (!selfChecked || judgeOwn) && veto.err == nil {
				err := CheckOwnPublishedMaterial(checkCtx, s.Host.DataDir, repo, sourceID, sourceKey, expected, inventory, &s.Stability)
				s.unstableObserved(now, s.Stability.unstableCount())
				if errors.Is(err, ErrOwnRewritten) {
					// Files still being written are neither published nor
					// judged; the next pass scans them again.
					return err
				}
				if err != nil && ReplicationFailureInvalidates(err) {
					s.invalidateOutcome(materialmodel.CloseMaterialCheck, PassOutcomeOf(err).Verdict())
					veto = veto.with(err, materialmodel.CloseMaterialCheck)
					if errors.Is(err, ErrSSHHostKeysMalformed) {
						// Never publish a corrupted ssh-hostkeys.json as the new trust root.
						return err
					}
				}
			}
			return nil
		},
		func(pointer materialmodel.MaterialManifestRecord) {
			// The holder routes serve this member's new publication, and
			// refuse a push of its secrets, from now (ADR 0148 decision 1).
			if holders := s.CurrentHolders(); holders != nil {
				if rec := s.receiver(); rec != nil {
					holders.notePublished(expected.ClusterID, rec.root, pointer)
				}
			}
			s.EnforceAtPublication(&veto)
		})
	s.ObserveLocalDigestMismatch(err)
	return veto.result(err)
}

// MaterialRestartConfirmed clears any in-flight local copy-mismatch streaks
// and per-peer pushed-manifest refusal streaks once a startup or periodic
// self-check confirms every peer and local file matches digest.
func (s *Service) MaterialRestartConfirmed(members []materialmodel.ClusterTransportMember, sourceID uint64, digest string) {
	s.Stability.clearMismatches()
	s.unstableObserved(time.Now().UTC(), s.Stability.unstableCount())
	s.ObservePeersConfirmed(members, sourceID, digest)
}

func (s *Service) ObserveLocalDigestMismatch(err error) {
	var mismatch *LocalDigestMismatchError
	switch {
	case errors.As(err, &mismatch):
		s.Stability.recordMismatch(RelativePath(s.Host.DataDir, mismatch.Path))
		s.unstableObserved(time.Now().UTC(), s.Stability.unstableCount())
	case err == nil:
		s.Stability.clearMismatches()
		s.unstableObserved(time.Now().UTC(), s.Stability.unstableCount())
	}
}

// publishLoneMaterialManifest publishes the manifest of a member alone in
// its configuration, with no peer to verify it, and calls onPublished when
// the pointer is new.
func publishLoneMaterialManifest(ctx context.Context, st materialmodel.Repo, expected materialmodel.ClusterIdentity, routeID uint64, localKey, digest string, size int64, onPublished func(materialmodel.MaterialManifestRecord)) error {
	published, err := st.MaterialManifestBySource(ctx, int64(routeID))
	if err != nil && !errors.Is(err, materialmodel.ErrNotFound) {
		return err
	}
	pointer := materialmodel.MaterialManifestRecord{SourceMemberID: int64(routeID), ClusterID: expected.ClusterID, SourceKey: localKey, Digest: digest, Bytes: size}
	same := err == nil && published.SourceMemberID == pointer.SourceMemberID && published.ClusterID == pointer.ClusterID && published.SourceKey == pointer.SourceKey && published.Digest == pointer.Digest && published.Bytes == pointer.Bytes
	if err := MaterialPublicationFailure(st.PublishMaterialManifest(ctx, expected, routeID, localKey, digest, size, nil)); err != nil {
		return err
	}
	if !same && onPublished != nil {
		onPublished(pointer)
	}
	return nil
}

// Context cancellation may coincide with an independently observed live failure.
// Only an error tree containing exclusively context leaves is pure cancellation.
func materialCycleHasLiveCause(err error) bool {
	if err == nil {
		return false
	}
	if joined, ok := err.(interface{ Unwrap() []error }); ok {
		for _, cause := range joined.Unwrap() {
			if materialCycleHasLiveCause(cause) {
				return true
			}
		}
		return false
	}
	if wrapped, ok := err.(interface{ Unwrap() error }); ok {
		return materialCycleHasLiveCause(wrapped.Unwrap())
	}
	return err != context.Canceled && err != context.DeadlineExceeded
}

func ShouldMaterializeManifest(force bool, installedDigest, currentDigest string, transferred bool) bool {
	return force || installedDigest != currentDigest || transferred
}

func MaterialInstallationDue(now, lastInstall time.Time, interval time.Duration, sameMembers bool) bool {
	return !sameMembers || lastInstall.IsZero() || now.Before(lastInstall) || now.Sub(lastInstall) >= 15*interval
}

// A successful full pass gives new local references a five-tick upper bound.
// A shorter remote verification pass finds lost copies without rescanning the
// source or reinstalling unchanged consumer paths on every tick.
func MaterialReplicationDue(now time.Time, interval time.Duration, lastFull, lastProbe time.Time, sameMembers bool) (full, probe bool) {
	if !sameMembers || lastFull.IsZero() || now.Before(lastFull) || now.Sub(lastFull) >= materialFullSyncTicks*interval {
		return true, false
	}
	if lastProbe.IsZero() || now.Before(lastProbe) || now.Sub(lastProbe) >= 2*interval {
		return false, true
	}
	return false, false
}
