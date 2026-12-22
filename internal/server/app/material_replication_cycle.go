//go:build linux && dqlite

package app

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"gorm.io/gorm"

	"gpuworks.ai/gpuworks/internal/server/store"
)

// replicateMaterialCycle verifies installed state anew only between mandatory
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
func (a *App) replicateMaterialCycle(ctx context.Context, bundle *enrollmentBundle, sourceID uint64, sourceKey string, expected store.ClusterIdentity, grant store.ClusterMembershipGrant, installedDigest string, sameMembers, forceInstall bool, carried materialVeto) error {
	return a.replicateMaterialCycleWith(ctx, bundle, sourceID, sourceKey, expected, grant, installedDigest, sameMembers, forceInstall, carried,
		checkMaterialReplicationRestart,
		replicateRequiredMaterialsObserving,
	)
}

func (a *App) replicateMaterialCycleWith(
	ctx context.Context,
	bundle *enrollmentBundle,
	sourceID uint64,
	sourceKey string,
	expected store.ClusterIdentity,
	grant store.ClusterMembershipGrant,
	installedDigest string,
	sameMembers, forceInstall bool,
	carried materialVeto,
	checkRestart func(context.Context, string, *store.Store, *enrollmentBundle, uint64, string, store.ClusterIdentity, store.ClusterMembershipGrant, *materialScanStability) (store.MaterialManifestRecord, error),
	replicate func(context.Context, string, *store.Store, *enrollmentBundle, string, bool, *slog.Logger, func(context.Context) error, func(MaterialInventory) error, func(store.MaterialManifestRecord)) error,
) error {
	veto := carried
	if err := ctx.Err(); err != nil {
		return veto.result(err)
	}
	// Every full pass completes this member's data-class files and cleans
	// up, also one whose self-check finds the publication current and
	// stops there; the holder routes open after the first (ADR 0148
	// decisions 1 and 4).
	a.takeOverBatchFiles(ctx, bundle)
	a.completeMaterialsLogged(ctx, bundle, sourceID)
	selfChecked := sameMembers && installedDigest != "" && !forceInstall
	// judgeOwn says the periodic check did not judge this member's own
	// files: it found them changing, or the member is alone and has no peer
	// to confirm with. The pass then judges its scan against its own
	// publication before it may copy or publish anything (ADR 0148
	// decision 3).
	judgeOwn := false
	checkCtx := withOwnCanonicalReplicaObserver(withMaterialDigests(ctx, a.currentMaterialDigests()), a.observeOwnCanonicalReplica)
	if selfChecked {
		pointer, err := checkRestart(checkCtx, a.cfg.DataDir, a.store, bundle, sourceID, sourceKey, expected, grant, &a.materialStability)
		judgeOwn = errors.Is(err, errMaterialOwnRewritten) || errors.Is(err, errMaterialRestartAlone)
		a.logMaterialMembersPending(err)
		if canceled := ctx.Err(); canceled != nil {
			if materialCycleHasLiveCause(err) {
				if materialReplicationFailureInvalidates(err) {
					a.invalidateCandidateMaterialEligibilityOutcome(closeMaterialCheck, materialPassOutcomeOf(err).verdict())
				}
				return veto.result(errors.Join(err, canceled))
			}
			return veto.result(canceled)
		}
		if err == nil && pointer.Digest == installedDigest {
			a.materialRestartConfirmed(grant.Authorized(), sourceID, pointer.Digest)
			return veto.result(nil)
		}
		if err == nil {
			err = errors.New("periodic material check observed a different installed manifest")
		}
		if materialReplicationFailureInvalidates(err) {
			// Repairing the bytes cannot erase this failure or revive the
			// previous proof. A new readiness proof must establish authority.
			a.invalidateCandidateMaterialEligibilityOutcome(closeMaterialCheck, materialPassOutcomeOf(err).verdict())
			veto = veto.with(err, closeMaterialCheck)
		}
		// A member that answered "not received" is asked again by this
		// pass's installation, after the pass pushed it what it lacks: a
		// refusal there of a manifest the pass did not push to it is the
		// verdict (pushedMaterialRefusal), so it is never skipped forever.
		var pending *materialMemberPending
		if errors.As(err, &pending) {
			forceInstall = true
		}
	}
	if err := ctx.Err(); err != nil {
		return veto.result(err)
	}
	if errors.Is(veto.err, errMaterialSSHHostKeysMalformed) {
		// Never publish a corrupted ssh-hostkeys.json as the new trust root,
		// whether found by the startup check (carried) or the periodic restart check.
		return veto.result(nil)
	}
	replicateCtx := withMaterialLocalCopyObserver(
		withMaterialPeerNotReceived(ctx, &a.materialPeerNotReceived),
		materialLocalCopyObserver{
			onFileCopied: func(path string) {
				a.materialStability.clearMismatchPath(materialRelativePath(a.cfg.DataDir, path))
			},
			onAllCopied: func() {
				a.materialStability.clearMismatches()
				a.materialUnstableObserved(time.Now().UTC(), a.materialStability.unstableCount())
			},
		},
	)
	err := replicate(replicateCtx, a.cfg.DataDir, a.store, bundle, installedDigest, forceInstall, a.log, a.yieldWarmMaterialBatch,
		func(inventory MaterialInventory) error {
			now := time.Now().UTC()
			// The periodic check judges this member's own material against
			// its publication; a pass it skipped judges the scan instead, so
			// such a difference is a verdict on every pass, enforced when
			// the pass publishes (ADR 0095 decision 3). New material alone
			// is not one.
			if (!selfChecked || judgeOwn) && veto.err == nil {
				err := checkOwnPublishedMaterial(checkCtx, a.cfg.DataDir, a.store, sourceID, sourceKey, expected, inventory, &a.materialStability)
				a.materialUnstableObserved(now, a.materialStability.unstableCount())
				if errors.Is(err, errMaterialOwnRewritten) {
					// Files still being written are neither published nor
					// judged; the next pass scans them again.
					return err
				}
				if err != nil && materialReplicationFailureInvalidates(err) {
					a.invalidateCandidateMaterialEligibilityOutcome(closeMaterialCheck, materialPassOutcomeOf(err).verdict())
					veto = veto.with(err, closeMaterialCheck)
					if errors.Is(err, errMaterialSSHHostKeysMalformed) {
						// Never publish a corrupted ssh-hostkeys.json as the new trust root.
						return err
					}
				}
			}
			return nil
		},
		func(pointer store.MaterialManifestRecord) {
			// The holder routes serve this member's new publication, and
			// refuse a push of its secrets, from now (ADR 0148 decision 1).
			if holders := a.currentMaterialHolders(); holders != nil && a.enrollment != nil && a.enrollment.materialReceiver != nil {
				holders.notePublished(expected.ClusterID, a.enrollment.materialReceiver.root, pointer)
			}
			a.enforceAtPublication(&veto)
		})
	a.observeMaterialLocalDigestMismatch(err)
	return veto.result(err)
}

// materialRestartConfirmed clears any in-flight local copy-mismatch streaks
// and per-peer pushed-manifest refusal streaks once a startup or periodic
// self-check confirms every peer and local file matches digest.
func (a *App) materialRestartConfirmed(members []store.ClusterTransportMember, sourceID uint64, digest string) {
	a.materialStability.clearMismatches()
	a.materialUnstableObserved(time.Now().UTC(), a.materialStability.unstableCount())
	a.observeMaterialPeersConfirmed(members, sourceID, digest)
}

func (a *App) observeMaterialLocalDigestMismatch(err error) {
	var mismatch *materialLocalDigestMismatch
	switch {
	case errors.As(err, &mismatch):
		a.materialStability.recordMismatch(materialRelativePath(a.cfg.DataDir, mismatch.Path))
		a.materialUnstableObserved(time.Now().UTC(), a.materialStability.unstableCount())
	case err == nil:
		a.materialStability.clearMismatches()
		a.materialUnstableObserved(time.Now().UTC(), a.materialStability.unstableCount())
	}
}

// publishLoneMaterialManifest publishes the manifest of a member alone in
// its configuration, with no peer to verify it, and calls onPublished when
// the pointer is new.
func publishLoneMaterialManifest(ctx context.Context, st *store.Store, expected store.ClusterIdentity, routeID uint64, localKey, digest string, size int64, onPublished func(store.MaterialManifestRecord)) error {
	published, err := st.MaterialManifestBySource(ctx, int64(routeID))
	if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
		return err
	}
	pointer := store.MaterialManifestRecord{SourceMemberID: int64(routeID), ClusterID: expected.ClusterID, SourceKey: localKey, Digest: digest, Bytes: size}
	same := err == nil && published.SourceMemberID == pointer.SourceMemberID && published.ClusterID == pointer.ClusterID && published.SourceKey == pointer.SourceKey && published.Digest == pointer.Digest && published.Bytes == pointer.Bytes
	if err := materialPublicationFailure(st.PublishMaterialManifest(ctx, expected, routeID, localKey, digest, size, nil)); err != nil {
		return err
	}
	if !same && onPublished != nil {
		onPublished(pointer)
	}
	return nil
}

// Context cancellation may coincide with an independently observed live failure.
// Only an error tree containing exclusively context leaves is pure cancellation.
func materialCycleHasLiveCause(err error, cancellation ...error) bool {
	if err == nil {
		return false
	}
	if joined, ok := err.(interface{ Unwrap() []error }); ok {
		for _, cause := range joined.Unwrap() {
			if materialCycleHasLiveCause(cause, cancellation...) {
				return true
			}
		}
		return false
	}
	if wrapped, ok := err.(interface{ Unwrap() error }); ok {
		return materialCycleHasLiveCause(wrapped.Unwrap(), cancellation...)
	}
	if len(cancellation) > 0 {
		return err != cancellation[0]
	}
	return err != context.Canceled && err != context.DeadlineExceeded
}

func shouldMaterializeManifest(force bool, installedDigest, currentDigest string, transferred bool) bool {
	return force || installedDigest != currentDigest || transferred
}

func materialInstallationDue(now, lastInstall time.Time, interval time.Duration, sameMembers bool) bool {
	return !sameMembers || lastInstall.IsZero() || now.Before(lastInstall) || now.Sub(lastInstall) >= 15*interval
}

// A successful full pass gives new local references a five-tick upper bound.
// A shorter remote verification pass finds lost copies without rescanning the
// source or reinstalling unchanged consumer paths on every tick.
func materialReplicationDue(now time.Time, interval time.Duration, lastFull, lastProbe time.Time, sameMembers bool) (full, probe bool) {
	if !sameMembers || lastFull.IsZero() || now.Before(lastFull) || now.Sub(lastFull) >= materialFullSyncTicks*interval {
		return true, false
	}
	if lastProbe.IsZero() || now.Before(lastProbe) || now.Sub(lastProbe) >= 2*interval {
		return false, true
	}
	return false, false
}
