//go:build linux && dqlite

package app

import (
	"context"
	"errors"
	"math"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// joinCheck is the step one of a join's material checks stopped at and its
// cause; a check that was ready has neither.
type joinCheck struct {
	stage candidateProofFailureStage
	cause error
}

// joinThroughProof runs member index's join wait on its real proof, through
// the exit a join's check calls (checkJoinedStoreMaterialReadiness). fault,
// when set, runs once inside the proof's first peer request: after the
// opening grant and before the closing one, and before the peer answers.
// settle, when set, runs before every check with the number of checks made
// so far.
func (f *candidateGrantFixture) joinThroughProof(t *testing.T, ctx context.Context, index int, fault func() error, settle func(checks int) error) (bool, []joinCheck, error) {
	t.Helper()
	return f.joinThroughProofFaulting(t, ctx, index, fault, settle, false)
}

// joinThroughProofAfterAnAnswer is joinThroughProof with fault run once a
// peer has answered the proof's first peer request and before that answer
// reaches the proof: the remote step has its answer, and the closing grant
// sees what fault changed.
func (f *candidateGrantFixture) joinThroughProofAfterAnAnswer(t *testing.T, ctx context.Context, index int, fault func() error) (bool, []joinCheck, error) {
	t.Helper()
	return f.joinThroughProofFaulting(t, ctx, index, fault, nil, true)
}

func (f *candidateGrantFixture) joinThroughProofFaulting(t *testing.T, ctx context.Context, index int, fault func() error, settle func(checks int) error, answered bool) (bool, []joinCheck, error) {
	t.Helper()
	var once sync.Once
	faulted := make(chan error, 1)
	f.mu.Lock()
	f.before, f.served = nil, nil
	if fault != nil {
		hook := func() { once.Do(func() { faulted <- fault() }) }
		if answered {
			f.served = func(int, *httptest.ResponseRecorder) { hook() }
		} else {
			f.before = hook
		}
	}
	f.mu.Unlock()
	defer func() {
		f.mu.Lock()
		f.before, f.served = nil, nil
		f.mu.Unlock()
	}()
	var checks []joinCheck
	ready, err := awaitJoinedMaterialsWith(ctx, func(checkCtx context.Context) (bool, error) {
		if settle != nil {
			if err := settle(len(checks)); err != nil {
				t.Fatalf("settle before check %d: %v", len(checks)+1, err)
			}
		}
		ready, err := checkJoinedStoreMaterialReadiness(checkCtx, f.stores[index], f.bundles[index], f.databases[index].ID, Config{DataDir: filepath.Dir(f.receivers[index].Root())})
		stage, cause := checkCtx.Value(candidateProofMetricsKey{}).(*candidateProofRecorder).Failure()
		checks = append(checks, joinCheck{stage: stage, cause: cause})
		return ready, err
	})
	if fault != nil {
		select {
		case faultErr := <-faulted:
			if faultErr != nil {
				t.Fatal(faultErr)
			}
		default:
			t.Fatal("the proof never reached its peer requests, so nothing changed between its grants")
		}
	}
	return ready, checks, err
}

// refusedKeyOf is the key a grant's refusal names, "" for any other error.
func refusedKeyOf(err error) string {
	var refusal *store.ClusterAdmissionRefusal
	if errors.As(err, &refusal) {
		return refusal.Key
	}
	return ""
}

// GWKS-453 review: a join's proof grants the same keys twice, once before
// its byte checks and once after them. A member list that changes during
// the check is no answer (ADR 0095 decision 17), and so is a grant the
// database gave no verdict on, whichever of the two grants meets it; only
// the opening grant followed that rule, and the closing grant, whose window
// spans every remote byte check, ended the join at once. Each case here
// runs member 0's join wait on its real proof against three real voters,
// changes the cluster between or before the grants, and settles it on a
// later check. A cluster that does not serve and a refusal of this member
// still end the join at once.
func TestNativeAJoinWaitsThroughEitherGrantWhileTheMemberListChanges(t *testing.T) {
	saved := joinMaterialRetry
	joinMaterialRetry = 10 * time.Millisecond
	t.Cleanup(func() { joinMaterialRetry = saved })
	f := newCandidateGrantFixture(t)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Minute)
	defer cancel()
	db := f.stores[0].DB().WithContext(ctx)
	expected := f.expected()
	third := func(t *testing.T) store.ClusterAdmission {
		t.Helper()
		var admission store.ClusterAdmission
		if err := db.Where("key_fingerprint = ?", f.keys[2]).First(&admission).Error; err != nil {
			t.Fatal(err)
		}
		return admission
	}
	product := func(err error) (string, map[string]any) {
		var product *messages.ProductError
		if !errors.As(err, &product) {
			return "", nil
		}
		return product.Code(), product.Params()
	}

	t.Run("the opening grant refuses another member's key", func(t *testing.T) {
		// A damaged admission row of the third member: the grant refuses its
		// key and names it. The row is repaired before the third check.
		admission := third(t)
		repair := func() error {
			return db.Model(&store.ClusterAdmission{}).Where("key_fingerprint = ?", f.keys[2]).UpdateColumn("material_grant_sequence", admission.MaterialGrantSequence).Error
		}
		// A phase that fails leaves the next one a repaired row.
		t.Cleanup(func() {
			if err := repair(); err != nil {
				t.Error(err)
			}
		})
		if err := db.Model(&store.ClusterAdmission{}).Where("key_fingerprint = ?", f.keys[2]).UpdateColumn("material_grant_sequence", int64(math.MaxInt64)).Error; err != nil {
			t.Fatal(err)
		}
		// A row that is never repaired keeps the join waiting until its
		// deadline, which names the key the grant refused.
		bounded, stop := context.WithTimeout(ctx, 10*time.Second)
		ready, checks, err := f.joinThroughProof(t, bounded, 0, nil, nil)
		stop()
		code, params := product(err)
		if ready || len(checks) < 2 || code != messages.ErrorClusterJoinMaterialsCheckPending || params["stage"] != "membership_grant" ||
			params["cause_class"] != "admission_rejected" || params["refused_key"] != f.keys[2] {
			t.Fatalf("a row never repaired: ready=%v after %d checks, %s %v (%v)", ready, len(checks), code, params, err)
		}
		ready, checks, err = f.joinThroughProof(t, ctx, 0, nil, func(checks int) error {
			if checks != 2 {
				return nil
			}
			return repair()
		})
		if !ready || err != nil || len(checks) != 3 {
			t.Fatalf("ready=%v err=%v after %d checks %+v, want ready after 3", ready, err, len(checks), checks)
		}
		for _, check := range checks[:2] {
			if check.stage != proofStageMembershipGrant || refusedKeyOf(check.cause) != f.keys[2] {
				t.Fatalf("a check stopped at %s (%v), want membership_grant refusing the third member's key", check.stage, check.cause)
			}
		}
	})

	t.Run("the closing grant gets a failure response", func(t *testing.T) {
		const trigger = "join_closing_grant_failure"
		drop := func() error { return db.Exec("DROP TRIGGER IF EXISTS " + trigger).Error }
		t.Cleanup(func() {
			if err := drop(); err != nil {
				t.Error(err)
			}
		})
		ready, checks, err := f.joinThroughProof(t, ctx, 0, func() error {
			return db.Exec("CREATE TRIGGER " + trigger + " BEFORE UPDATE OF material_grant_sequence ON cluster_admissions WHEN NEW.key_fingerprint='" + f.keys[2] + "' BEGIN SELECT RAISE(ABORT, 'injected closing grant failure'); END").Error
		}, func(checks int) error {
			if checks != 1 {
				return nil
			}
			return drop()
		})
		if !ready || err != nil || len(checks) != 2 {
			t.Fatalf("ready=%v err=%v after %d checks %+v, want ready after 2", ready, err, len(checks), checks)
		}
		if checks[0].stage != proofStageClosingGrant || store.Causes(checks[0].cause, store.CauseFailureResponse) == 0 {
			t.Fatalf("the first check stopped at %s (%v), want closing_grant with a failure response", checks[0].stage, checks[0].cause)
		}
	})

	t.Run("the closing grant finds a member changed", func(t *testing.T) {
		// The grant succeeds and the third member's origin is not the one the
		// opening grant saw. The origin is put back before the second check.
		admission := third(t)
		restore := func() error {
			return db.Model(&store.ClusterAdmission{}).Where("key_fingerprint = ?", f.keys[2]).UpdateColumn("enrollment_origin", admission.EnrollmentOrigin).Error
		}
		t.Cleanup(func() {
			if err := restore(); err != nil {
				t.Error(err)
			}
		})
		ready, checks, err := f.joinThroughProof(t, ctx, 0, func() error {
			return f.stores[0].SetClusterEnrollmentOriginForVerifiedKey(ctx, expected, f.keys[2], "https://127.0.0.1:1")
		}, func(checks int) error {
			if checks != 1 {
				return nil
			}
			return restore()
		})
		if !ready || err != nil || len(checks) != 2 {
			t.Fatalf("ready=%v err=%v after %d checks %+v, want ready after 2", ready, err, len(checks), checks)
		}
		if checks[0].stage != proofStageClosingGrant || checks[0].cause != nil {
			t.Fatalf("the first check stopped at %s (%v), want closing_grant with no cause", checks[0].stage, checks[0].cause)
		}
	})

	t.Run("a cluster that does not serve ends the join at once", func(t *testing.T) {
		leader := f.leaderStore(t, ctx)
		serving, err := leader.ReadMaintenancePhase(ctx)
		if err != nil {
			t.Fatal(err)
		}
		frozen, err := leader.TransitionMaintenancePhase(ctx, serving, store.MaintenanceFreezing)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if _, err := leader.TransitionMaintenancePhase(ctx, frozen, store.MaintenanceServing); err != nil {
				t.Error(err)
			}
		})
		ready, checks, err := f.joinThroughProof(t, ctx, 0, nil, nil)
		code, params := product(err)
		if ready || len(checks) != 1 || code != messages.ErrorClusterJoinMaterialsNotReady || params["stage"] != "membership_grant" ||
			!errors.Is(err, store.ErrMaintenanceNotServing) {
			t.Fatalf("ready=%v after %d checks %+v, %s %v (%v)", ready, len(checks), checks, code, params, err)
		}
	})

	t.Run("a revocation during the remote step is no answer", func(t *testing.T) {
		// The third member's admission is revoked before a peer answers the
		// remote byte check. The holders then refuse its manifest with
		// MATERIAL_READ_FORBIDDEN, which is no verdict on the bytes (ADR
		// 0148 decision 1): the check is unanswered, and the next one no
		// longer counts the third member.
		admission := third(t)
		t.Cleanup(func() {
			if err := db.Model(&store.ClusterAdmission{}).Where("key_fingerprint = ?", f.keys[2]).UpdateColumn("revoked_at", admission.RevokedAt).Error; err != nil {
				t.Error(err)
			}
		})
		ready, checks, err := f.joinThroughProof(t, ctx, 0, func() error {
			_, err := f.stores[0].RevokeClusterAdmission(ctx, expected.ClusterID, f.keys[2])
			return err
		}, nil)
		if !ready || err != nil || len(checks) != 2 {
			t.Fatalf("ready=%v err=%v after %d checks %+v, want ready after 2", ready, err, len(checks), checks)
		}
		if checks[0].stage != proofStageRemoteQuorum || !proofClusterLost(checks[0].cause) {
			t.Fatalf("the first check stopped at %s (%v), want remote_quorum with no answer", checks[0].stage, checks[0].cause)
		}
	})

	t.Run("the closing grant refuses another member's key", func(t *testing.T) {
		// The third member's admission is revoked once a peer has answered
		// the remote byte check, before its answer arrives. The closing
		// grant refuses its key, and the next check no longer counts it.
		ready, checks, err := f.joinThroughProofAfterAnAnswer(t, ctx, 0, func() error {
			_, err := f.stores[0].RevokeClusterAdmission(ctx, expected.ClusterID, f.keys[2])
			return err
		})
		if !ready || err != nil || len(checks) != 2 {
			t.Fatalf("ready=%v err=%v after %d checks %+v, want ready after 2", ready, err, len(checks), checks)
		}
		if checks[0].stage != proofStageClosingGrant || refusedKeyOf(checks[0].cause) != f.keys[2] {
			t.Fatalf("the first check stopped at %s (%v), want closing_grant refusing the third member's key", checks[0].stage, checks[0].cause)
		}
	})

	t.Run("a refusal of this member ends the join at once", func(t *testing.T) {
		// Revoked before the join: the opening grant refuses this member's
		// key. A revocation between the grants cannot reach the closing one,
		// because every peer the proof asks grants this member's key for the
		// request first and refuses it there.
		if _, err := f.stores[0].RevokeClusterAdmission(ctx, expected.ClusterID, f.keys[0]); err != nil {
			t.Fatal(err)
		}
		ready, checks, err := f.joinThroughProof(t, ctx, 0, nil, nil)
		code, params := product(err)
		if ready || len(checks) != 1 || code != messages.ErrorClusterJoinMaterialsNotReady || params["stage"] != "membership_grant" ||
			!store.RefusesMember(err, f.keys[0]) {
			t.Fatalf("ready=%v after %d checks %+v, %s %v (%v)", ready, len(checks), checks, code, params, err)
		}
	})
}
