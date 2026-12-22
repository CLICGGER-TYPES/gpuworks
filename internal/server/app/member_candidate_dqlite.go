//go:build linux && dqlite

package app

import (
	"context"
	"gpuworks.ai/gpuworks/internal/server/materials"
	"log/slog"
	"os"
	"path/filepath"
	"time"

	"gpuworks.ai/gpuworks/internal/server/cluster"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// newCandidateMaterialEligibility is the closed member's request-path
// material gate input. The business assembly owner must run it with the App
// lifetime and call Invalidate on observed membership or material changes.
// Constructing it does not open any business route by itself.
func newCandidateMaterialEligibility(a *App) *materials.Eligibility {
	log := slog.Default()
	if a != nil && a.log != nil {
		log = a.log
	}
	eligibility := newJournalledMaterialEligibility(a, log, time.Now, a.CandidateMemberReadyMeasured)
	// An unanswered renewal carries admission over only while the peers
	// still answer this member (ADR 0109 decision 11).
	eligibility.SetPeerContact(a.peersAnswer(time.Now, processMaterialProofTiming().Interval()))
	if a != nil && a.store != nil {
		eligibility.SetLeaderWatch(a.store.WatchDatabaseNodeLeader)
	}
	return eligibility
}

// newJournalledMaterialEligibility builds the proof worker around measure and
// has the member's journal told what each attempt ended on and what the
// worker made of it.
func newJournalledMaterialEligibility(a *App, log *slog.Logger, now func() time.Time, measure func(context.Context) (bool, materials.CandidateProofMetrics, error)) *materials.Eligibility {
	if now == nil {
		now = time.Now
	}
	tier := cluster.ProcessStorageTier()
	timing := materialProofTimingFor(tier)
	prove := func(ctx context.Context) (bool, error) {
		ready, metrics, err := measure(ctx)
		if metrics.Total.Duration > timing.SlowRenewal() {
			// S is an assumption of the proof timing; a renewal slower
			// than it is warned on and counted with its stage breakdown so
			// operators can diagnose proof_headroom proactively (ADR 0109
			// decision 10, amendment of 2026-12-12).
			slowCount := uint64(1)
			if a != nil {
				slowCount = a.currentProofRenewals().RecordSlow(now(), string(tier), timing.SlowRenewal(), ready, metrics)
			}
			stages := materials.ProofRenewalStagesFromMetrics(metrics)
			log.Log(ctx, slog.LevelWarn, "candidate material proof completed",
				"ready", ready,
				"err_class", closedMemberErrorClass(err),
				"failure_stage", metrics.FailureStage,
				"failure_class", metrics.FailureClass,
				"tier", string(tier),
				"slow_renewal_ms", timing.SlowRenewal().Milliseconds(),
				"total_ms", float64(metrics.Total.Duration)/float64(time.Millisecond),
				"slow_renewals", slowCount,
				"enrollment_ms", stages.EnrollmentMS,
				"digest_admission_ms", stages.DigestAdmissionMS,
				"membership_grant_ms", stages.MembershipGrantMS,
				"pointer_check_ms", stages.PointerCheckMS,
				"local_hash_ms", stages.LocalHashMS,
				"installed_paths_ms", stages.InstalledPathsMS,
				"remote_batch_ms", stages.RemoteBatchMS,
				"remote_probe_ms", stages.RemoteProbeMS,
				"metrics", metrics,
			)
		} else {
			log.Log(ctx, slog.LevelDebug, "candidate material proof completed",
				"ready", ready,
				"err_class", closedMemberErrorClass(err),
				"failure_stage", metrics.FailureStage,
				"failure_class", metrics.FailureClass,
				"total_ms", float64(metrics.Total.Duration)/float64(time.Millisecond),
				"metrics", metrics,
			)
		}
		if a != nil {
			a.admissionJournal.attempted(ready && err == nil, closedMemberErrorClass(err), metrics.FailureStage, metrics.FailureClass, metrics.Total.Duration)
		}
		return ready, err
	}
	eligibility := materials.NewEligibility(now, prove, materialReproofInterval)
	eligibility.SetProofTiming(timing)
	if a != nil {
		eligibility.SetOnOutcome(func(proved bool) {
			a.admissionJournal.outcome(log, proved)
			a.proofOutcome(proved)
		})
	}
	return eligibility
}

// processMaterialProofTiming is the proof timing of the storage tier this
// process runs: the tier its installation records, or for a joining member
// the one the cluster told it, set before the database node starts.
func processMaterialProofTiming() materialProofTiming {
	return materialProofTimingFor(cluster.ProcessStorageTier())
}

// CandidateMemberReady proves that this closed App is currently admitted and
// has the canonical material bytes needed by the live cluster. This is an
// on-demand, potentially expensive network and disk proof; callers must bound
// their context and must not invoke it on every business request.
func (a *App) CandidateMemberReady(ctx context.Context) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if a == nil || !a.joinedClosed || a.legacyClosed || a.store == nil {
		materials.RecordCandidateProofStage(ctx, materials.ProofStageMemberNotClosed, nil)
		return false, nil
	}
	bundle, memberID, key, cause := a.candidateEnrollmentWithCause(ctx)
	if bundle == nil {
		return ownEnrollmentVerdict(ctx, key, cause)
	}
	// A member whose data a restore superseded stays refused; one that is
	// not yet asks the other members once it has read the membership
	// (docs/adr/0137-membership-and-cluster-generation.md).
	if watch := a.generationWatch(); watch != nil {
		if err := watch.Err(); err != nil {
			materials.RecordCandidateProofStage(ctx, materials.ProofStageDataSuperseded, err)
			return false, err
		}
		ctx = withClusterGenerationRound(ctx, func(ctx context.Context, members []store.ClusterTransportMember, self uint64) error {
			return a.askClusterGeneration(ctx, bundle, watch, members, self)
		})
	}
	// Trust-root files whose fingerprint has not changed are not read again;
	// due ones are re-read by the cache's refresher, never here. Each proof
	// loads the current session's cache and first replaces its admission set
	// with what the publications list now (ADR 0109 decision 10, amendment
	// of 2026-12-12). A failed admission read leaves the last set: keys
	// outside it are read here, uncached. The read is its own stage: it
	// reads the publications and every manifest's canonical copy, though
	// no trust-root material content. It does not reuse the manifests the
	// proof parses below: the proof reads only the other members'
	// publications, after this set must already stand (the received
	// manifests' copies are checked through the cache), while the set also
	// holds this member's own publication and the holder's recent manifests.
	if cache := a.currentMaterialDigests(); cache != nil {
		admissionStarted := materials.CandidateProofStart(ctx)
		err := materials.AdmitDigests(ctx, a.store.MaterialRepo(), a.currentMaterialHolders(), cache, bundle.info.ClusterID)
		materials.CandidateProofObserve(ctx, materials.ProofDigestAdmission, admissionStarted, 0)
		if err != nil {
			a.log.Debug("material digest admission read failed", "err", err)
		}
		ctx = materials.WithDigests(ctx, cache)
	}
	ctx = materials.WithOwnCanonicalReplicaObserver(ctx, a.observeOwnCanonicalReplica)
	// Membership is established by the material checker against a fresh live
	// snapshot. The route supplies only the local member ID, never authority.
	ready, err := checkJoinedStoreMaterialReadiness(ctx, a.store, bundle, memberID, a.cfg, a.log)
	if err != nil || !ready {
		return ready, err
	}
	current, currentID, currentKey, cause := a.candidateEnrollmentWithCause(ctx)
	if current == nil {
		return ownEnrollmentVerdict(ctx, currentKey, cause)
	}
	if currentID != memberID || currentKey != key || current.info != bundle.info {
		materials.RecordCandidateProofStage(ctx, materials.ProofStageEnrollmentChangedDuringProof, nil)
		return materialReadinessFailure(ctx)
	}
	return true, nil
}

// seedAdmissionFailure reads the answer to a seed member's direct read of
// its own admission. The database's refusal of this member comes back with
// the member's key. Any other error is the cause without a key, so that a
// read the database did not answer is classified as no answer and not as
// "not ready", which the worker latches.
func seedAdmissionFailure(admission store.ClusterAdmission, err error, key string) (refusedKey string, cause error, failed bool) {
	switch {
	case store.RefusesMember(err, key):
		return key, err, true
	case err != nil:
		return "", err, true
	case admission.InvitationHash != "":
		// Admitted by an invitation that is not yet claimed as a member.
		return "", nil, true
	}
	return "", nil, false
}

// ownEnrollmentVerdict is how the proof fails on the member's own enrollment
// check. It passes the same filter as the proof's body; here that changes
// nothing, since the refusal was already matched to this key.
func ownEnrollmentVerdict(ctx context.Context, key string, cause error) (bool, error) {
	ready, err := materialProofFailure(ctx, key, cause)
	return thisMembersVerdict(key, ready, err)
}

// CandidateMemberReadyMeasured runs the same on-demand proof and returns its
// aggregate cost even when readiness fails, without retaining metrics.
func (a *App) CandidateMemberReadyMeasured(ctx context.Context) (bool, materials.CandidateProofMetrics, error) {
	recorder := &materials.CandidateProofRecorder{}
	ctx = context.WithValue(ctx, materials.CandidateProofMetricsKey{}, recorder)
	started := time.Now()
	ready, err := a.CandidateMemberReady(ctx)
	metrics := recorder.Snapshot()
	metrics.Total = materials.CandidateProofStage{Calls: 1, Duration: time.Since(started)}
	return ready, metrics, err
}

// candidateEnrollment re-reads the local identity and its seed or persisted
// joined provenance. No cached route or earlier startup proof is authority.
func (a *App) candidateEnrollment(ctx context.Context) (*enrollmentBundle, uint64, string) {
	bundle, id, key, _ := a.candidateEnrollmentWithCause(ctx)
	return bundle, id, key
}

// candidateEnrollmentWithCause also returns a cluster identity read failure.
// One that fails while the database is between leaders says nothing about
// this member; the proof reports it as an interruption, not a negative. When
// the database refuses this member's own admission, the cause is that
// refusal and the key is the member's.
func (a *App) candidateEnrollmentWithCause(ctx context.Context) (*enrollmentBundle, uint64, string, error) {
	started := materials.CandidateProofStart(ctx)
	defer materials.CandidateProofObserve(ctx, materials.ProofEnrollment, started, 0)
	begin, ok := a.store.ClusterSessionRoute()
	if !ok || begin.ID == 0 || ctx.Err() != nil {
		if ctx.Err() == nil {
			materials.RecordCandidateProofStage(ctx, materials.ProofStageEnrollmentNoSessionRoute, nil)
		}
		return nil, 0, "", nil
	}
	bundle, err := readEnrollmentBundle(a.cfg.DataDir, false)
	if err != nil {
		materials.RecordCandidateProofStage(ctx, materials.ProofStageEnrollmentBundleUnreadable, err)
		return nil, 0, "", nil
	}
	if bundle == nil || bundle.trust == nil || bundle.tls == nil || !bundle.hasCertificate() {
		materials.RecordCandidateProofStage(ctx, materials.ProofStageEnrollmentBundleIncomplete, nil)
		return nil, 0, "", nil
	}
	if err := verifyEnrollmentState(ctx, a.store, bundle); err != nil {
		materials.RecordCandidateProofStage(ctx, materials.ProofStageEnrollmentState, err)
		// Never the database's refusal: this check compares the files on
		// this member's disk with an identity row that is written once, so
		// a difference is a finding about the local files. It carries no
		// key and leaves the proof as "not ready".
		return nil, 0, "", err
	}
	key, err := bundle.trust.VerifyMember(bundle.leaf(), time.Now().UTC())
	if err != nil {
		materials.RecordCandidateProofStage(ctx, materials.ProofStageEnrollmentCertificate, err)
		return nil, 0, "", nil
	}
	root, err := filepath.EvalSymlinks(a.cfg.DataDir)
	if err != nil {
		materials.RecordCandidateProofStage(ctx, materials.ProofStageEnrollmentDataDir, err)
		return nil, 0, "", nil
	}
	_, err = os.Lstat(filepath.Join(root, "gpuworks.db.join"))
	switch {
	case err == nil:
		if err := verifyPersistedJoinedEnrollment(a.cfg, bundle); err != nil {
			materials.RecordCandidateProofStage(ctx, materials.ProofStageEnrollmentJoinProvenance, err)
			return nil, 0, "", nil
		}
	case os.IsNotExist(err):
		admission, err := a.store.ClusterAdmissionForVerifiedKey(ctx, bundle.info.ClusterID, key)
		if refusedKey, cause, failed := seedAdmissionFailure(admission, err, key); failed {
			if cause == nil {
				materials.RecordCandidateProofStage(ctx, materials.ProofStageEnrollmentInvitationUnclaimed, nil)
			} else {
				materials.RecordCandidateProofStage(ctx, materials.ProofStageEnrollmentAdmission, cause)
			}
			return nil, 0, refusedKey, cause
		}
	default:
		materials.RecordCandidateProofStage(ctx, materials.ProofStageEnrollmentJoinRecord, err)
		return nil, 0, "", nil
	}
	end, ok := a.store.ClusterSessionRoute()
	if !ok || end.ID != begin.ID {
		materials.RecordCandidateProofStage(ctx, materials.ProofStageEnrollmentRouteChanged, nil)
		return nil, 0, "", nil
	}
	return bundle, begin.ID, key, nil
}
