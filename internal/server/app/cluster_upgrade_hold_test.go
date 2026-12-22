//go:build linux && dqlite

package app

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	dqlitedriver "github.com/canonical/go-dqlite/v3/driver"

	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/materials"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// The rule 2 condition on one renewal's peers (ADR 0109 decision 13): every
// asked peer voted or said it awaits the upgrade, at least one awaited, and
// their votes would have made the majority. A backup read that never
// started was not asked.
func TestRenewalBlockedByAnUpgradeOnlyWhenEveryOtherPeerVoted(t *testing.T) {
	awaiting := materials.NewMaterialPeerAwaitsUpgrade(errRemoteMaterialBatchUnavailable)
	refused := fmt.Errorf("dial: %w", errors.New("connection refused"))
	bare := errRemoteMaterialBatchUnavailable
	for _, tc := range []struct {
		name     string
		required int
		peers    []error
		ended    error
		want     bool
	}{
		{"both peers await", 1, []error{awaiting, awaiting}, errCandidateMaterialNoMajority, true},
		{"the backup never started", 1, []error{awaiting}, errCandidateMaterialNoMajority, true},
		{"one awaits, one refused the connection", 1, []error{awaiting, refused}, errCandidateMaterialNoMajority, false},
		{"one awaits, one answered 503 without the header", 1, []error{awaiting, bare}, errCandidateMaterialNoMajority, false},
		{"one awaits, one cut by the window", 1, []error{awaiting, context.Canceled}, errCandidateMaterialNoMajority, false},
		{"no peer awaits", 1, []error{bare, bare}, errCandidateMaterialNoMajority, false},
		{"five members, one awaits and nobody else voted", 2, []error{awaiting, awaiting}, errCandidateMaterialNoMajority, true},
		{"five members, too few would vote", 2, []error{awaiting}, errCandidateMaterialNoMajority, false},
		{"five members, one voted and one awaits", 2, []error{nil, awaiting}, errCandidateMaterialNoMajority, true},
		{"a verdict", 1, []error{awaiting, errors.New("material bytes differ")}, errors.New("material bytes differ"), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			record := &renewalPeers{}
			ctx := withRenewalPeers(t.Context(), record)
			for i, err := range tc.peers {
				renewalPeerAnswered(ctx, uint64(i+2), err)
			}
			renewalPeerStepEnded(ctx, tc.required, tc.ended)
			if got, peers := record.BlockedByUpgrade(); got != tc.want || len(peers) != len(tc.peers) {
				t.Fatalf("blocked=%t peers=%v, want %t", got, peers, tc.want)
			}
		})
	}
	// A proof outside a renewal records nothing and does not fail.
	renewalPeerAnswered(t.Context(), 2, awaiting)
	renewalPeerStepEnded(t.Context(), 1, errCandidateMaterialNoMajority)
}

// The awaiting header comes back from the batch read and the probes as no
// answer, never a verdict, and only on a 503 that carries the not-started
// label as well; a sender that does not know the header sees the 503 it saw
// before.
func TestAwaitingHeaderComesBackAsNoAnswer(t *testing.T) {
	with := statusResponse(http.StatusServiceUnavailable)
	with.Header.Set(materialAwaitingHeader, materialAwaitingClusterUpgrade)
	batch := remoteMaterialBatchUnavailable(with)
	if !peerAwaitsUpgrade(batch) || !errors.Is(batch, errRemoteMaterialBatchUnavailable) || !proofClusterLost(batch) {
		t.Fatalf("batch 503 with the header: awaits=%t unavailable=%t lost=%t", peerAwaitsUpgrade(batch), errors.Is(batch, errRemoteMaterialBatchUnavailable), proofClusterLost(batch))
	}
	if vote, err := materialPeerVote(fmt.Errorf("peer 2: %w", batch)); vote || err != nil {
		t.Fatalf("a peer awaiting the upgrade voted %t or ended the proof: %v", vote, err)
	}
	if peerAwaitsUpgrade(remoteMaterialBatchUnavailable(statusResponse(http.StatusServiceUnavailable))) {
		t.Fatal("a batch 503 without the header awaits the upgrade")
	}
	// What a member awaiting the upgrade really sends: the not-started label
	// and the header. The batch read keeps both: still no answer in the
	// proof, an unavailable peer in a replication pass (GWKS-873), and the
	// renewal records the peer as awaiting the upgrade.
	labelled := statusResponse(http.StatusServiceUnavailable)
	labelled.Header.Set(materialRefusalHeader, materialRefusalNotStarted)
	labelled.Header.Set(materialAwaitingHeader, materialAwaitingClusterUpgrade)
	both := fmt.Errorf("peer 2: %w", remoteMaterialBatchUnavailable(labelled))
	if !peerAwaitsUpgrade(both) || !errors.Is(both, errRemoteMaterialBatchUnavailable) || !proofClusterLost(both) || !peerUnreachable(both) {
		t.Fatalf("batch 503 with the label and the header: awaits=%t unavailable=%t lost=%t unreachable=%t",
			peerAwaitsUpgrade(both), errors.Is(both, errRemoteMaterialBatchUnavailable), proofClusterLost(both), peerUnreachable(both))
	}
	if vote, err := materialPeerVote(both); vote || err != nil {
		t.Fatalf("a labelled peer awaiting the upgrade voted %t or ended the proof: %v", vote, err)
	}
	record := &renewalPeers{}
	renewalPeerAnswered(withRenewalPeers(t.Context(), record), 2, both)
	if len(record.Peers()) != 1 || record.Peers()[0].Outcome() != renewalPeerAwaiting {
		t.Fatalf("the renewal recorded %+v, want peer 2 awaiting the upgrade", record.Peers())
	}
	for _, tc := range []struct {
		status        int
		label, header string
		awaits, noAns bool
	}{
		{http.StatusServiceUnavailable, materialRefusalNotStarted, materialAwaitingClusterUpgrade, true, true},
		{http.StatusServiceUnavailable, materialRefusalNotStarted, "", false, true},
		{http.StatusServiceUnavailable, materialRefusalNotStarted, "something-else", false, true},
		{http.StatusServiceUnavailable, "", materialAwaitingClusterUpgrade, false, false},
		{http.StatusForbidden, materialRefusalNotStarted, materialAwaitingClusterUpgrade, false, false},
	} {
		response := statusResponse(tc.status)
		if tc.label != "" {
			response.Header.Set(materialRefusalHeader, tc.label)
		}
		if tc.header != "" {
			response.Header.Set(materialAwaitingHeader, tc.header)
		}
		err := fmt.Errorf("probe material member 2: %w", newMaterialReceiverStatus(response, "remote material probe did not confirm current bytes"))
		if peerAwaitsUpgrade(err) != tc.awaits || peerUnreachable(err) != tc.noAns {
			t.Errorf("HTTP %d label %q header %q: awaits=%t unreachable=%t", tc.status, tc.label, tc.header, peerAwaitsUpgrade(err), peerUnreachable(err))
		}
	}
}

// A blocked proof: the five refusals its stall gives answer as the upgrade,
// every other keeps its code; a gate whose proof is not blocked is as before.
func TestBlockedProofAnswersOnlyItsStallAsTheUpgrade(t *testing.T) {
	var journal bytes.Buffer
	hold := newClusterUpgradeHold(slog.New(slog.NewTextHandler(&journal, nil)))
	gate := newBusinessHandlerGate()
	gate.refusals = newBusinessRefusals()
	gate.hold = hold
	answer := func(reason string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		gate.refuse(rec, httptest.NewRequest(http.MethodGet, "/api/v1/nodes", nil), reason)
		return rec
	}
	stall := []string{"headroom", "expired", refusalProofMissing, "stopped", refusalNoGeneration}
	own := []string{refusalMemberRevoked, refusalIdentityConflict, refusalProofNotEligible, refusalClockSkew, refusalStopping,
		refusalNoKnownLeader, refusalLeaderUnreachable, "run_canceled", refusalProofCanceled, refusalRequestDeadline}
	for _, reason := range append(append([]string{}, stall...), own...) {
		if rec := answer(reason); rec.Header().Get(businessRefusalHeader) != refusalCodeOf(reason) {
			t.Fatalf("not blocked, %s: refusal %q", reason, rec.Header().Get(businessRefusalHeader))
		}
	}
	hold.renewed(true, false, []renewalPeerOutcome{materials.NewRenewalPeerOutcome(2, renewalPeerAwaiting), materials.NewRenewalPeerOutcome(3, renewalPeerAwaiting)})
	for _, reason := range stall {
		assertUpgradeAnswer(t, "blocked, "+reason, answer(reason))
	}
	for _, reason := range own {
		if rec := answer(reason); rec.Header().Get(businessRefusalHeader) != refusalCodeOf(reason) {
			t.Fatalf("blocked, %s: refusal %q, want its own code", reason, rec.Header().Get(businessRefusalHeader))
		}
	}
	if !strings.Contains(journal.String(), `peers="2=awaits_upgrade,3=awaits_upgrade"`) {
		t.Fatalf("the block is not logged with each peer:\n%s", journal.String())
	}
	// A verdict ends it, and says so.
	hold.verdict(closeProofFailed)
	if hold.isBlocked() || answer("expired").Header().Get(businessRefusalHeader) != refusalProofExpired {
		t.Fatal("a verdict left the proof blocked by the upgrade")
	}
	if !strings.Contains(journal.String(), "no longer blocked") {
		t.Fatalf("the end of the block is not logged:\n%s", journal.String())
	}
	// A renewal that does not meet the condition ends it as well.
	hold.renewed(true, false, nil)
	hold.renewed(false, false, []renewalPeerOutcome{materials.NewRenewalPeerOutcome(2, renewalPeerAwaiting), materials.NewRenewalPeerOutcome(3, renewalPeerOther)})
	if hold.isBlocked() {
		t.Fatal("a renewal with another cause left the proof blocked")
	}
}

// While blocked the member's upgrade progress waits, whatever its own
// migrations say; business_open is as it is.
func TestBlockedProofWaitsInTheUpgradeProgress(t *testing.T) {
	hold := newClusterUpgradeHold(nil)
	progress := newClusterUpgradeProgress(&fakeUpgradeProgress{status: upgradeFacts(store.MaintenanceServing, 246, 246)})
	progress.hold = hold
	if doc := progress.document(t.Context(), true); doc.State != clusterUpgradeIdle {
		t.Fatalf("not blocked: %q", doc.State)
	}
	hold.renewed(true, false, nil)
	progress.at = time.Time{}
	if doc := progress.document(t.Context(), true); doc.State != clusterUpgradeWaiting || !doc.BusinessOpen {
		t.Fatalf("blocked: state %q open %t", doc.State, doc.BusinessOpen)
	}
}

// Rule 3 on its own: a member that closed for the upgrade and reads serving
// answers the reopening's refusals as the upgrade for at most W, until
// business opens, a verdict or an operator's state; a member that was only
// frozen does not.
func TestReopeningAfterAnUpgradeEndsWhenBusinessOpensOrTheWindowPasses(t *testing.T) {
	const window = 15 * time.Second
	newGate := func() (*businessHandlerGate, *clusterUpgradeHold, *time.Time) {
		at := time.Now()
		hold := newClusterUpgradeHold(nil)
		hold.now = func() time.Time { return at }
		gate := newBusinessHandlerGate()
		gate.refusals = newBusinessRefusals()
		gate.hold = hold
		hold.setBusinessOpen(gate.openUnrecorded)
		return gate, hold, &at
	}
	refusal := func(gate *businessHandlerGate, reason string) string {
		rec := httptest.NewRecorder()
		gate.refuse(rec, httptest.NewRequest(http.MethodGet, "/api/v1/nodes", nil), reason)
		return rec.Header().Get(businessRefusalHeader)
	}
	reopened := []string{"expired", refusalProofMissing, refusalNoGeneration, "headroom", "stopped", refusalNoKnownLeader, refusalLeaderUnreachable}

	t.Run("awaiting the schema, then serving", func(t *testing.T) {
		gate, hold, at := newGate()
		hold.awaitSchema()
		if !hold.awaitsUpgrade() {
			t.Fatal("a member ahead of the schema does not await the upgrade")
		}
		hold.observePhase(store.MaintenanceServing, window)
		if hold.awaitsUpgrade() || !hold.reopening() {
			t.Fatalf("serving: awaits=%t reopening=%t", hold.awaitsUpgrade(), hold.reopening())
		}
		for _, reason := range reopened {
			if got := refusal(gate, reason); got != refusalClusterUpgrade {
				t.Fatalf("reopening, %s: %q", reason, got)
			}
		}
		if got := refusal(gate, refusalStopping); got != refusalStopping {
			t.Fatalf("reopening, stopping: %q", got)
		}
		*at = at.Add(window)
		if got := refusal(gate, refusalNoKnownLeader); got != refusalNoKnownLeader || hold.reopening() {
			t.Fatalf("after W: %q reopening=%t", got, hold.reopening())
		}
	})
	t.Run("the upgrading phase, then serving", func(t *testing.T) {
		_, hold, _ := newGate()
		hold.observePhase(store.MaintenanceUpgrading, window)
		if !hold.awaitsUpgrade() {
			t.Fatal("the upgrading phase does not await the upgrade")
		}
		hold.observePhase(store.MaintenanceServing, window)
		if !hold.reopening() {
			t.Fatal("serving after the upgrading phase does not reopen")
		}
	})
	t.Run("frozen, then serving", func(t *testing.T) {
		gate, hold, _ := newGate()
		hold.observePhase(store.MaintenanceFrozen, window)
		if hold.awaitsUpgrade() {
			t.Fatal("a frozen member awaits the upgrade")
		}
		hold.observePhase(store.MaintenanceServing, window)
		if hold.reopening() || refusal(gate, refusalProofMissing) != refusalProofMissing {
			t.Fatal("a member that was only frozen reopens as an upgrade")
		}
	})
	t.Run("an operator's state", func(t *testing.T) {
		gate, hold, _ := newGate()
		hold.awaitSchema()
		hold.observePhase(store.MaintenanceServing, window)
		if got := refusal(gate, refusalMemberRevoked); got != refusalMemberRevoked {
			t.Fatalf("member_revoked: %q", got)
		}
		if hold.reopening() || refusal(gate, refusalProofMissing) != refusalProofMissing {
			t.Fatal("member_revoked did not end the reopening")
		}
	})
	t.Run("a verdict", func(t *testing.T) {
		_, hold, _ := newGate()
		hold.awaitSchema()
		hold.observePhase(store.MaintenanceServing, window)
		a := &App{memberState: memberState{businessHTTP: &businessHandlerGate{hold: hold}}}
		a.closeBusinessAdmission(closeMaterialCheck)
		if hold.reopening() {
			t.Fatal("a verdict did not end the reopening")
		}
	})
	t.Run("the generation is installed on a valid proof", func(t *testing.T) {
		gate, hold, _ := newGate()
		hold.awaitSchema()
		hold.observePhase(store.MaintenanceServing, window)
		gate.requireMaterialEligibility()
		eligibility := newMaterialEligibility(nil, func(context.Context) (bool, error) { return true, nil }, time.Hour)
		if ready, err := eligibility.Reprove(t.Context()); !ready || err != nil {
			t.Fatal(ready, err)
		}
		gate.setMaterialEligibility(eligibility)
		installed := make(chan struct{})
		go func() {
			gate.setBusinessHandler(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
			close(installed)
		}()
		select {
		case <-installed:
		case <-time.After(5 * time.Second):
			t.Fatal("installing the generation did not return")
		}
		if hold.reopening() {
			t.Fatal("the reopening outlived the generation that opened business")
		}
	})
	t.Run("business opens", func(t *testing.T) {
		gate, hold, _ := newGate()
		hold.awaitSchema()
		hold.observePhase(store.MaintenanceServing, window)
		gate.requireMaterialEligibility()
		eligibility := newMaterialEligibility(nil, func(context.Context) (bool, error) { return true, nil }, time.Hour)
		gate.setMaterialEligibility(eligibility)
		// The generation is installed before the proof: still closed.
		gate.setBusinessHandler(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
		if !hold.reopening() {
			t.Fatal("the reopening ended before business opened")
		}
		if ready, err := eligibility.Reprove(t.Context()); !ready || err != nil {
			t.Fatal(ready, err)
		}
		a := &App{memberState: memberState{businessHTTP: gate}}
		a.proofOutcome(true)
		if hold.reopening() {
			t.Fatal("the reopening outlived business opening")
		}
	})
}

// On the public path the forwarder's no_known_leader and leader_unreachable
// answer as the upgrade while the member reopens, and as themselves
// otherwise.
func TestForwardRefusalsDuringAReopening(t *testing.T) {
	hold := newClusterUpgradeHold(nil)
	forward := newMemberForward(nil, newBusinessRefusals(), nil, nil, nil)
	forward.hold = hold
	refusal := func(reason string) string {
		rec := httptest.NewRecorder()
		forward.refusePublic(rec, httptest.NewRequest(http.MethodGet, "/api/v1/nodes", nil), reason)
		return rec.Header().Get(businessRefusalHeader)
	}
	for _, reason := range []string{refusalNoKnownLeader, refusalLeaderUnreachable} {
		if got := refusal(reason); got != reason {
			t.Fatalf("not reopening, %s: %q", reason, got)
		}
	}
	hold.awaitSchema()
	hold.observePhase(store.MaintenanceServing, time.Minute)
	for _, reason := range []string{refusalNoKnownLeader, refusalLeaderUnreachable} {
		if got := refusal(reason); got != refusalClusterUpgrade {
			t.Fatalf("reopening, %s: %q", reason, got)
		}
	}
	// A blocked proof alone does not change them: before the proof runs out
	// they are not the upgrade's doing.
	blocked := newClusterUpgradeHold(nil)
	blocked.renewed(true, false, nil)
	forward.hold = blocked
	if got := refusal(refusalLeaderUnreachable); got != refusalLeaderUnreachable {
		t.Fatalf("blocked, leader_unreachable: %q", got)
	}
}

// Rule 3 through the startup phase loop: a member that waited out the
// upgrading phase reads serving and leaves the loop; until its business
// opens, its refusals still say the upgrade. Before this the loop cleared
// the upgrade's answer on serving, and the member answered proof_missing.
func TestReopeningAfterTheUpgradingPhaseAnswersAsTheUpgrade(t *testing.T) {
	var st *store.Store
	s := &classifiedJoinedSession{classify: func(ctx context.Context, b *bus.Bus) (*store.Store, bool, error) {
		var err error
		st, err = store.Open(filepath.Join(t.TempDir(), "classified.db"), b)
		if err != nil {
			return nil, false, err
		}
		if err := st.DB().Exec("UPDATE maintenance_phase SET phase = 'upgrading', revision = revision + 1 WHERE id = 1").Error; err != nil {
			return nil, false, err
		}
		return st, false, nil
	}}
	a := joinedClassificationApp(t, s)
	gate := a.businessHTTP
	gate.refusals = newBusinessRefusals()
	gate.hold = newClusterUpgradeHold(nil)
	t.Cleanup(func() { _ = a.Close() })
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- a.prepareJoinedMaterialRuntime(ctx) }()
	readyz := func() *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		gate.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/readyz", nil))
		return rec
	}
	// Opening and migrating the store takes most of a minute under -race.
	deadline := time.Now().Add(2 * time.Minute)
	for !gate.clusterUpgrade.Load() {
		if time.Now().After(deadline) {
			t.Fatal("the member never read the upgrading phase")
		}
		time.Sleep(10 * time.Millisecond)
	}
	assertUpgradeAnswer(t, "readyz in the upgrading phase", readyz())
	if err := st.DB().Exec("UPDATE maintenance_phase SET phase = 'serving', revision = revision + 1 WHERE id = 1").Error; err != nil {
		t.Fatal(err)
	}
	select {
	case <-done:
		// Past the loop: this fixture has no enrollment material to go on.
	case <-time.After(10 * time.Second):
		t.Fatal("the member did not leave the phase loop on serving")
	}
	if gate.clusterUpgrade.Load() {
		t.Fatal("the window's own answer outlived the upgrading phase")
	}
	assertUpgradeAnswer(t, "readyz after serving, before business opens", readyz())
	rec := httptest.NewRecorder()
	gate.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/deployments", nil))
	assertUpgradeAnswer(t, "a business write after serving, before business opens", rec)
}

// GWKS-763 regression: during post-migration reopening (after serving, before
// business opens), transient database contention (SQLITE_BUSY, SQLITE_INTERRUPT,
// io.ErrUnexpectedEOF, checkpoint busy), earlier-version manifest republication, and
// unclassified safe-default replication failures must NOT clear the reopening
// hold early with why=verdict. Refusals (proof_missing, no_business_generation,
// leader_unreachable) must keep answering CLUSTER_UPGRADE_IN_PROGRESS until
// business opens, while genuine verdicts still clear the hold immediately.
func TestReopeningHoldSurvivesPostMigrationContentionUntilBusinessOpens(t *testing.T) {
	var logs bytes.Buffer
	hold := newClusterUpgradeHold(slog.New(slog.NewTextHandler(&logs, nil)))
	gate := newBusinessHandlerGate()
	gate.refusals = newBusinessRefusals()
	gate.hold = hold
	gate.requireMaterialEligibility()
	hold.setBusinessOpen(gate.openUnrecorded)

	forward := newMemberForward(nil, gate.refusals, nil, nil, nil)
	forward.hold = hold

	// Enter reopening after awaiting schema migration.
	hold.awaitSchema()
	hold.observePhase(store.MaintenanceServing, 31*time.Second)
	if !hold.reopening() {
		t.Fatal("expected reopening hold after serving")
	}

	// 1. Transient DB contention during material proof must classify as
	// unanswered (context.DeadlineExceeded), never as a negative (false, nil)
	// verdict that ends reopening with why=verdict.
	transientProofErrors := []struct {
		name string
		err  error
	}{
		{"sqlite_busy", dqlitedriver.Error{Code: dqlitedriver.ErrBusy, Message: "database is locked"}},
		{"sqlite_interrupt", dqlitedriver.Error{Code: 9, Message: "interrupted"}},
		{"checkpoint_busy", checkpointBusyFixture()},
		{"unexpected_eof", io.ErrUnexpectedEOF},
	}
	a := &App{memberState: memberState{businessHTTP: gate}}
	for _, tc := range transientProofErrors {
		ready, err := materialReadinessFailure(t.Context(), tc.err)
		if ready || !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("materialReadinessFailure(%s) = (%t, %v), want (false, DeadlineExceeded)", tc.name, ready, err)
		}
		if !ownCanonicalErrorUnanswered(t.Context(), tc.err) {
			t.Fatalf("ownCanonicalErrorUnanswered(%s) = false, want true", tc.name)
		}
		elig := newMaterialEligibility(nil, func(context.Context) (bool, error) {
			return materialReadinessFailure(t.Context(), tc.err)
		}, time.Hour)
		elig.SetOnInvalidatedVerdict(a.closeBusinessAdmissionVerdict)
		elig.SetUpgradeHold(hold)
		gate.setMaterialEligibility(elig)
		a.materialEligibility = elig
		_, _ = elig.Reprove(t.Context())
		if !hold.reopening() {
			t.Fatalf("transient proof error %s cleared reopening hold prematurely; logs:\n%s", tc.name, logs.String())
		}
	}

	// 2. Unclassified safe-default replication failures (e.g. SQLITE_BUSY on
	// startup check or pass) still close admission, but must NOT end the
	// reopening hold with why=verdict.
	busyErr := dqlitedriver.Error{Code: dqlitedriver.ErrBusy, Message: "database is locked"}
	if !materialReplicationFailureInvalidates(busyErr) {
		t.Fatal("expected SQLITE_BUSY to keep invalidating admission as safe default")
	}
	if materialPassOutcomeOf(busyErr).Verdict() {
		t.Fatal("expected unclassified SQLITE_BUSY not to be classified as a positive verdict")
	}
	_, _ = a.materialStartupFailure(t.Context(), busyErr)
	if !hold.reopening() {
		t.Fatalf("unclassified startup failure cleared reopening hold prematurely; logs:\n%s", logs.String())
	}
	a.materialReplicationPassFailed(busyErr)
	if !hold.reopening() {
		t.Fatalf("unclassified replication pass failure cleared reopening hold prematurely; logs:\n%s", logs.String())
	}

	// 3. Manifest receiver read hitting SQLITE_BUSY / SQLITE_INTERRUPT answers
	// labelled MATERIAL_MANIFEST_INTERRUPTED rather than an unlabelled verdict.
	for _, cause := range []error{busyErr, dqlitedriver.Error{Code: 9, Message: "interrupted"}, checkpointBusyFixture()} {
		code, _, interrupted := materialManifestRefusalAnswer(manifestNotCurrent, cause)
		if !interrupted || code != messages.ErrorMaterialManifestInterrupted {
			t.Fatalf("manifest refusal for %v = (%q, interrupted=%t), want (%q, true)", cause, code, interrupted, messages.ErrorMaterialManifestInterrupted)
		}
	}

	// 4. An earlier-version peer manifest excluded from proved that republishes
	// during the proof is an upgrade interruption, not a verdict.
	rec1 := store.MaterialManifestRecord{ClusterID: "c", SourceKey: "k1", Digest: "d1-old", Bytes: 10}
	rec1New := store.MaterialManifestRecord{ClusterID: "c", SourceKey: "k1", Digest: "d1-new", Bytes: 12}
	rec2 := store.MaterialManifestRecord{ClusterID: "c", SourceKey: "k2", Digest: "d2", Bytes: 10}
	previous := map[uint64]store.MaterialManifestRecord{1: rec1, 2: rec2}
	proved := map[uint64]store.MaterialManifestRecord{2: rec2} // source 1 skipped as earlier version
	latest := map[uint64]store.MaterialManifestRecord{1: rec1New, 2: rec2}
	if !materialPointersOnlyGrewOrUpgraded(previous, proved, latest) {
		t.Fatal("expected earlier-version source republication to be treated as interrupted")
	}
	// If a proved source itself changed, it is NOT excused.
	rec2New := store.MaterialManifestRecord{ClusterID: "c", SourceKey: "k2", Digest: "d2-new", Bytes: 12}
	if materialPointersOnlyGrewOrUpgraded(previous, proved, map[uint64]store.MaterialManifestRecord{1: rec1, 2: rec2New}) {
		t.Fatal("expected changed proved source not to be excused as upgrade growth")
	}

	// 5. Throughout reopening, proof_missing, no_business_generation, and
	// leader_unreachable all answer CLUSTER_UPGRADE_IN_PROGRESS.
	for _, reason := range []string{refusalProofMissing, refusalNoGeneration} {
		rec := httptest.NewRecorder()
		gate.refuse(rec, httptest.NewRequest(http.MethodGet, "/api/v1/nodes", nil), reason)
		assertUpgradeAnswer(t, "reopening "+reason, rec)
	}
	recLeader := httptest.NewRecorder()
	forward.refusePublic(recLeader, httptest.NewRequest(http.MethodGet, "/api/v1/nodes", nil), refusalLeaderUnreachable)
	assertUpgradeAnswer(t, "reopening leader_unreachable", recLeader)

	if strings.Contains(logs.String(), "why=verdict") {
		t.Fatalf("unexpected why=verdict during healthy post-migration reopening:\n%s", logs.String())
	}

	// 6. Once a proof succeeds and the business generation is installed, the
	// reopening hold clears cleanly on business_open.
	okElig := newMaterialEligibility(nil, func(context.Context) (bool, error) { return true, nil }, time.Hour)
	okElig.SetOnInvalidatedVerdict(a.closeBusinessAdmissionVerdict)
	okElig.SetUpgradeHold(hold)
	gate.setMaterialEligibility(okElig)
	if ready, err := okElig.Reprove(t.Context()); !ready || err != nil {
		t.Fatalf("final proof failed: ready=%t err=%v", ready, err)
	}
	gate.setBusinessHandler(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	if hold.reopening() {
		t.Fatal("reopening hold did not clear after business opened")
	}
	if !strings.Contains(logs.String(), "why=business_open") {
		t.Fatalf("expected why=business_open in logs:\n%s", logs.String())
	}

	// 7. A genuine typed material verdict during reopening still clears immediately.
	hold2 := newClusterUpgradeHold(nil)
	hold2.awaitSchema()
	hold2.observePhase(store.MaintenanceServing, 31*time.Second)
	a2 := &App{memberState: memberState{businessHTTP: &businessHandlerGate{hold: hold2}}}
	a2.materialReplicationPassFailed(errMaterialTransferDigestMismatch)
	if hold2.reopening() {
		t.Fatal("genuine passVerdict did not clear reopening hold")
	}
}
