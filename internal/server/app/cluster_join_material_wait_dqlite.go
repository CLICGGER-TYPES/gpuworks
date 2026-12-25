//go:build linux && dqlite

package app

import (
	"context"
	"errors"
	"fmt"
	"gpuworks.ai/gpuworks/internal/server/materials"
	"log/slog"
	"time"

	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// joinMaterialRetry is how long a join waits before it checks its material
// again while material is still on its way.
var joinMaterialRetry = 2 * time.Second

// materialOfSource names the source member whose material a proof step was
// checking when it failed.
type materialOfSource = materials.MaterialOfSource

// awaitJoinedMaterials checks a joined member's material until it is ready.
// The join receives the material of the member that invited it; any other
// member that publishes material sends its own in its next full replication,
// which starts when it sees the new member. Until then the check stops at a
// step that only waits for that replication, and the join checks again
// within its deadline. Any other answer ends the join at once with the step
// it stopped at, and a join whose deadline passes while material is still on
// its way fails with the step and the source it waited for: a finished join
// has its material (ADR 0095 decision 17).
func awaitJoinedMaterials(ctx context.Context, session *ClusterRaftSession, cfg Config) (bool, error) {
	// One store for every check: it borrows the session's database, so it is
	// opened once and never closed here (closing would close the session's
	// pools).
	var st *store.Store
	return awaitJoinedMaterialsWith(ctx, func(ctx context.Context) (bool, error) {
		if st == nil {
			opened, ready, err := openJoinedMaterialStore(ctx, session)
			if opened == nil {
				return ready, err
			}
			st = opened
		}
		return checkJoinedMaterialReadiness(ctx, st, session, cfg)
	})
}

func awaitJoinedMaterialsWith(ctx context.Context, check func(context.Context) (bool, error)) (bool, error) {
	began := time.Now()
	var waitingFor joinMaterialWait
	// What the last check that waited stopped on, for the failure at the
	// deadline: a check the deadline cut short names nothing of its own.
	var waitedOn joinPendingCause
	ranOut := func(cause error) error {
		waited := time.Since(began)
		slog.Default().Warn("cluster join ran out of time waiting for material", "stage", waitingFor.stageID(), "source_member", waitingFor.source,
			"waited_s", int64(waited.Seconds()), "cause_class", waitedOn.class, "refused_key", waitedOn.refusedKey)
		return waitingFor.ranOut(waited, waitedOn, cause)
	}
	for {
		recorder := &materials.CandidateProofRecorder{}
		ready, err := check(context.WithValue(ctx, materials.CandidateProofMetricsKey{}, recorder))
		if err == nil && ready {
			return true, nil
		}
		stage, cause := recorder.Failure()
		wait := joinMaterialWait{stage: stage, source: materialSourceOf(cause)}
		if ctxErr := ctx.Err(); ctxErr != nil {
			// The check the deadline cut short names no step of its own.
			if waitingFor == (joinMaterialWait{}) {
				waitingFor = wait
			}
			return false, ranOut(errors.Join(err, ctxErr))
		}
		if !joinMaterialsPending(stage, cause, err) {
			slog.Default().Warn("cluster join material check stopped", "stage", wait.stageID(), "source_member", wait.source, "err", errors.Join(err, cause))
			return false, wait.notReady(errors.Join(err, cause))
		}
		if wait != waitingFor {
			slog.Default().Info("cluster join waits for material", "stage", wait.stageID(), "source_member", wait.source)
		}
		waitingFor = wait
		waitedOn = joinPendingCauseOf(stage, cause, err)
		timer := time.NewTimer(joinMaterialRetry)
		select {
		case <-ctx.Done():
			timer.Stop()
			return false, ranOut(ctx.Err())
		case <-timer.C:
		}
	}
}

// joinMaterialWait is the step a join's material check stopped at and the
// source member it was checking, 0 when the step names none.
type joinMaterialWait struct {
	stage  materials.CandidateProofFailureStage
	source uint64
}

// stageID is the step's id; an interruption that named no step is no_answer.
func (w joinMaterialWait) stageID() string {
	if w.stage == "" {
		return "no_answer"
	}
	return string(w.stage)
}

// ranOut is the failure of a join whose deadline passed while it waited:
// for a named source's material, or at a step that names no source (too few
// members seen, nothing published yet, received replicas not installed yet,
// no answer). At such a step it also
// carries what the last check waited on, when one did.
func (w joinMaterialWait) ranOut(waited time.Duration, on joinPendingCause, cause error) error {
	if w.source == 0 {
		params := map[string]any{"stage": w.stageID(), "waited_s": int64(waited.Seconds())}
		if on.class != "" {
			params["cause_class"] = on.class
		}
		if on.refusedKey != "" {
			params["refused_key"] = on.refusedKey
		}
		return messages.WrapProductError(messages.ErrorClusterJoinMaterialsCheckPending,
			fmt.Sprintf("the join ran out of time after %s while its material check still waited at %s", waited.Round(time.Second), w.stageID()),
			params, cause)
	}
	return messages.WrapProductError(messages.ErrorClusterJoinMaterialsPending,
		fmt.Sprintf("the join ran out of time after %s while material of member %d had not arrived (%s)", waited.Round(time.Second), w.source, w.stageID()),
		map[string]any{"stage": w.stageID(), "source": w.source, "waited_s": int64(waited.Seconds())}, cause)
}

// notReady is the failure of a check that answered; the log line before it
// names the source, when the step has one.
func (w joinMaterialWait) notReady(cause error) error {
	return messages.WrapProductError(messages.ErrorClusterJoinMaterialsNotReady,
		fmt.Sprintf("the joined member's material check stopped at %s", w.stageID()),
		map[string]any{"stage": w.stageID()}, cause)
}

// joinMaterialsPending reports a check that only waits for replication: no
// answer (a lost leader, a member list or a publication that changed while
// it ran), material of a source this member has never received or is still
// receiving (a file's bytes in place before its index row), fewer than two
// members seen yet, a membership grant (the proof's opening or closing one)
// the database did not answer or that refused another member's key, no
// source that has published: no manifest in the cluster at all, as when the
// second member joins a seed that publishes only once it has another
// member, or none of the members' pointers; or replicated consumer paths
// that have not been materialized on disk yet. Everything else, including a
// step nothing classifies, is an answer.
func joinMaterialsPending(stage materials.CandidateProofFailureStage, cause, err error) bool {
	if err != nil {
		return store.ProofUnanswered.Unanswered(err)
	}
	switch stage {
	case materials.ProofStageReceivedManifest, materials.ProofStageRecheckReceivedManifest:
		return errors.Is(cause, materials.ErrNeverReceived) || errors.Is(cause, materials.ErrIndexPending)
	case materials.ProofStageMembershipTooSmall:
		return true
	case materials.ProofStageMembershipGrant, materials.ProofStageClosingGrant:
		// The grant's own answer policy: a leader that changed or could not
		// be reached under it, or a failure response, which a statement
		// interrupted by a leadership change arrives as, says nothing about
		// this member. A refusal of the member returns as err above, so a
		// refusal here is of another member's key: a source removed or
		// replaced between the read of the keys and either grant, a member
		// list that changed during the check. The closing grant repeats the
		// opening one over the same keys after the byte checks, so the same
		// holds for it; it also stops with no cause when it succeeded and
		// found a known member changed, which is that same list change.
		return refusesOnlyAnotherMember(cause) || store.GrantUndecided.Unanswered(cause) ||
			(stage == materials.ProofStageClosingGrant && cause == nil)
	case materials.ProofStageManifestCount, materials.ProofStagePointers:
		return cause == nil
	case materials.ProofStageInstalledPaths:
		return materials.NotInstalled(cause)
	}
	return false
}

// refusesOnlyAnotherMember reports a grant failure that is the refusal of a
// named member key and carries no other verdict: not the cluster out of
// service, not a phase change, not a cancellation, not an identity conflict
// (which is always this member's). thisMembersVerdict lets only a refusal of
// another member's key out without an error, so the key named here is not
// this member's.
func refusesOnlyAnotherMember(cause error) bool {
	var refusal *store.ClusterAdmissionRefusal
	if !errors.As(cause, &refusal) || refusal.Key == "" {
		return false
	}
	return store.Causes(cause, store.CauseCanceled|store.CauseClusterNotServing|store.CausePhaseChanged|store.CauseIdentityConflict) == 0
}

// joinPendingCause is what a check the join waited through stopped on: the
// class of its cause, from the set closedMemberErrorClass lets across the
// diagnostic boundary, and the key a grant refused when it refused another
// member's. Without these a join that waits until its deadline on a grant
// does not say whose admission was refused, or that the database answered
// with a failure response.
type joinPendingCause struct {
	class      string
	refusedKey string
}

// joinPendingCauseOf names a pending check's cause. A step that waits with
// no cause is "none", except a closing grant that found a known member
// changed, which is "member_changed", and replicas not installed yet are
// "not_installed", which the shared classes have no name for. The step's own
// cause is named before
// the check's error, which for no answer is only the signal
// context.DeadlineExceeded.
func joinPendingCauseOf(stage materials.CandidateProofFailureStage, cause, err error) joinPendingCause {
	if cause == nil && err == nil {
		if stage == materials.ProofStageClosingGrant {
			return joinPendingCause{class: "member_changed"}
		}
		return joinPendingCause{class: "none"}
	}
	if stage == materials.ProofStageInstalledPaths && materials.NotInstalled(cause) {
		return joinPendingCause{class: "not_installed"}
	}
	named := joinPendingCause{class: closedMemberErrorClass(err)}
	if cause != nil {
		named.class = closedMemberErrorClass(cause)
	}
	var refusal *store.ClusterAdmissionRefusal
	if refusesOnlyAnotherMember(cause) && errors.As(cause, &refusal) {
		named.refusedKey = refusal.Key
	}
	return named
}

func materialSourceOf(err error) uint64 {
	var of *materialOfSource
	if errors.As(err, &of) {
		return of.Source
	}
	return 0
}
