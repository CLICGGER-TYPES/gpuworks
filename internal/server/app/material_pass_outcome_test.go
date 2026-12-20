//go:build linux && dqlite

package app

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"syscall"
	"testing"
	"time"

	dqlitedriver "github.com/canonical/go-dqlite/v3/driver"

	"gpuworks.ai/gpuworks/internal/server/materialdigest"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// Every outcome a failed replication pass can have is decided here: each has
// a failure that produces it, and whether it closes the member. An outcome
// added without a row here fails, and so does a row for an outcome the
// production list lacks; a failure nothing classifies is unclassified and
// closes, under its own id.
func TestEveryMaterialPassOutcomeIsDecided(t *testing.T) {
	members := []store.ClusterTransportMember{
		{ID: 1, EnrollmentOrigin: "https://a.invalid"},
		{ID: 2, EnrollmentOrigin: "https://b.invalid"},
		{ID: 3, EnrollmentOrigin: "https://c.invalid"},
	}
	grown := append(slices.Clone(members), store.ClusterTransportMember{ID: 4, EnrollmentOrigin: "https://d.invalid"})
	unreachable := &url.Error{Op: "Post", URL: "https://fixture.invalid", Err: syscall.ECONNREFUSED}
	rows := map[materialPassOutcome]struct {
		err    error
		closes bool
	}{
		passPendingUnpublished:       {fmt.Errorf("self-check: %w", errMaterialInventoryUnpublished), false},
		passPendingMember:            {&materialMemberPending{member: 4, source: 1, digest: "d", err: errMaterialNeverReceived}, false},
		passPendingPeersUnbound:      {&store.MaterialPeersUnboundError{Configured: 3, Bound: 1}, false},
		passPendingCheckpoint:        {checkpointBusyFixture(), false},
		passPendingUnreachable:       {unreachable, false},
		passPendingUndecided:         {fmt.Errorf("grant: %w", dqlitedriver.ErrNoAvailableLeader), false},
		passPendingMembershipChanged: {materialMembershipChangedDuring("full replication", 1, "https://a.invalid", grown), false},
		passPendingRewritten:         {fmt.Errorf("persist: %w", &materialLocalDigestMismatch{Class: MaterialMemberIdentity, Path: "/data/cluster-enrollment/server.pem", err: errMaterialTransferDigestMismatch}), false},
		passPendingMaintenance:       {store.ErrMaintenanceNotServing, false},
		passMemberAbsent:             {materialMembershipChangedDuring("full replication", 1, "https://a.invalid", members[1:]), true},
		passCanceled:                 {context.Canceled, true},
		passVerdict:                  {fmt.Errorf("transfer: %w", errMaterialTransferDigestMismatch), true},
		passUnclassified:             {errors.New("a failure nobody classified"), true},
	}
	if len(rows) != len(materialPassOutcomes) {
		t.Fatalf("%d decided outcomes, %d in production: %v", len(rows), len(materialPassOutcomes), materialPassOutcomes)
	}
	for _, outcome := range materialPassOutcomes {
		row, ok := rows[outcome]
		if !ok {
			t.Fatalf("outcome %q has no row", outcome)
		}
		if got := materialPassOutcomeOf(row.err); got != outcome {
			t.Errorf("%v: outcome %q, want %q", row.err, got, outcome)
		}
		if outcome.closes() != row.closes || materialReplicationFailureInvalidates(row.err) != row.closes {
			t.Errorf("outcome %q closes=%v invalidates=%v, want %v", outcome, outcome.closes(), materialReplicationFailureInvalidates(row.err), row.closes)
		}
	}
	if materialPassOutcomeOf(nil) != "" || materialReplicationFailureInvalidates(nil) {
		t.Fatal("no failure has an outcome")
	}
	if !materialPassOutcome("added_later").closes() {
		t.Fatal("an outcome outside the set must close")
	}
	// A join is pending only when every branch is, and then takes the first
	// branch's outcome; otherwise it is the first closing branch's.
	for _, tc := range []struct {
		err  error
		want materialPassOutcome
	}{
		{errors.Join(rows[passPendingMembershipChanged].err, unreachable), passPendingMembershipChanged},
		{errors.Join(unreachable, rows[passVerdict].err), passVerdict},
		{fmt.Errorf("pass: %w", errors.Join(rows[passPendingMembershipChanged].err, rows[passMemberAbsent].err)), passMemberAbsent},
		{emptyJoin{}, passUnclassified},
		{fmt.Errorf("probe: %w", &materialMemberWithoutOrigin{member: 4}), passPendingUnreachable},
		{fmt.Errorf("restart: %w", store.ErrMaintenancePhaseChanged), passPendingMaintenance},
		{fmt.Errorf("restart: %w", errMaterialRestartPointerChanged), passVerdict},
		{errors.Join(store.ErrMaintenanceNotServing, errMaterialRestartPointerChanged), passVerdict},
		{errors.Join(dqlitedriver.Error{Code: 5, Message: "database is locked"}, errMaterialTransferDigestMismatch), passVerdict},
		{errors.Join(context.Canceled, errMaterialTransferDigestMismatch), passVerdict},
	} {
		if got := materialPassOutcomeOf(tc.err); got != tc.want {
			t.Errorf("%v: outcome %q, want %q", tc.err, got, tc.want)
		}
	}
}

// GWKS-453: a member that joins while a source's replication pass runs
// changes the live list between the pass's opening and closing grants. The
// pass used to end in an error nothing classified, and every serving source
// closed its business for that pass. A list that grew, shrank or saw a
// peer's record change around this member is the next pass's work; only a
// list without this member closes it, as between passes (ADR 0095 decision 16).
func TestAMembershipChangeDuringAPassClosesOnlyAMemberThatLeft(t *testing.T) {
	self := store.ClusterTransportMember{ID: 1, EnrollmentOrigin: "https://a.invalid"}
	peer := store.ClusterTransportMember{ID: 2, EnrollmentOrigin: "https://b.invalid"}
	joiner := store.ClusterTransportMember{ID: 4, EnrollmentOrigin: "https://d.invalid"}
	moved := store.ClusterTransportMember{ID: 2, EnrollmentOrigin: "https://moved.invalid"}
	for _, during := range []string{"full replication", "manifest transfer", "remote probe", "restart check"} {
		for _, tc := range []struct {
			name    string
			current []store.ClusterTransportMember
			closes  bool
		}{
			{"a member joined", []store.ClusterTransportMember{self, peer, joiner}, false},
			{"a peer left", []store.ClusterTransportMember{self}, false},
			{"a peer moved", []store.ClusterTransportMember{self, moved}, false},
			{"this member left", []store.ClusterTransportMember{peer, joiner}, true},
			{"this member moved", []store.ClusterTransportMember{{ID: 1, EnrollmentOrigin: "https://elsewhere.invalid"}, peer}, true},
		} {
			err := materialMembershipChangedDuring(during, self.ID, self.EnrollmentOrigin, tc.current)
			var changed *materialMembershipChanged
			if !errors.As(err, &changed) {
				t.Fatalf("%s, %s: untyped %v", during, tc.name, err)
			}
			if got := materialReplicationFailureInvalidates(fmt.Errorf("pass: %w", err)); got != tc.closes {
				t.Errorf("%s, %s: closes=%v, want %v (%v)", during, tc.name, got, tc.closes, err)
			}
		}
	}
}

// A publication the store refused because the live list no longer matches
// the peers it verified is the next pass's work; any other refusal keeps
// its own outcome.
func TestAPublicationRefusedForAChangedListIsPending(t *testing.T) {
	if got := materialPassOutcomeOf(materialPublicationFailure(fmt.Errorf("publish: %w", store.ErrMaterialManifestMembershipChanged))); got != passPendingMembershipChanged {
		t.Errorf("changed list: outcome %q", got)
	}
	if got := materialPassOutcomeOf(materialPublicationFailure(store.ErrMaterialManifestNoMajority)); got != passPendingUndecided {
		t.Errorf("no majority: outcome %q", got)
	}
	other := errors.New("material manifest source size differs")
	if materialPublicationFailure(other) != other || materialPublicationFailure(nil) != nil {
		t.Error("a publication failure that is not a changed list was rewritten")
	}
}

// emptyJoin is a join with no branches, which errors.Join never builds.
type emptyJoin struct{}

func (emptyJoin) Error() string   { return "empty join" }
func (emptyJoin) Unwrap() []error { return nil }

func TestMaterialPassOutcomeClassifiesDigestCacheNoVerdictAsUndecided(t *testing.T) {
	cases := []struct {
		name string
		err  error
	}{
		{"pending", fmt.Errorf("own canonical check: %w", materialdigest.ErrPending)},
		{"changed", fmt.Errorf("own canonical check: %w", materialdigest.ErrChanged)},
		{"stale", fmt.Errorf("own canonical check: %w", &materialdigest.StaleError{Path: "material-replicas/aa/aaa", Age: 90 * time.Second, Limit: 45 * time.Second})},
		{"closed", fmt.Errorf("own canonical check: %w", materialdigest.ErrClosed)},
	}
	for _, tc := range cases {
		if got := materialPassOutcomeOf(tc.err); got != passPendingUndecided {
			t.Errorf("%s: materialPassOutcomeOf = %q, want %q", tc.name, got, passPendingUndecided)
		}
		if materialReplicationFailureInvalidates(tc.err) {
			t.Errorf("%s: transient digest cache error invalidated eligibility", tc.name)
		}
	}
}

// GWKS-873: an authenticated peer 404 (holds_no_copy or serves_no_route) is a
// typed no-verdict answer (ADR 0137 decision 7), so a replication pass keeps
// the source open as pending_undecided instead of falling into unclassified
// and closing business admission. A verdict joined with it still closes.
func TestMaterialPassOutcomeClassifiesPeerUnansweredAsUndecided(t *testing.T) {
	for _, reason := range []peerUnansweredReason{peerHoldsNoCopy, peerServesNoRoute} {
		err := fmt.Errorf("read back material batch from member 7: %w", &materialPeerUnanswered{reason: reason, status: 404})
		if got := materialPassOutcomeOf(err); got != passPendingUndecided {
			t.Errorf("%s: materialPassOutcomeOf = %q, want %q", reason, got, passPendingUndecided)
		}
		if materialReplicationFailureInvalidates(err) {
			t.Errorf("%s: peer unanswered 404 closed the source", reason)
		}
		joined := errors.Join(err, errMaterialTransferDigestMismatch)
		if got := materialPassOutcomeOf(joined); got != passVerdict {
			t.Errorf("%s joined with verdict: materialPassOutcomeOf = %q, want %q", reason, got, passVerdict)
		}
		if !materialReplicationFailureInvalidates(joined) {
			t.Errorf("%s joined with verdict: did not close the source", reason)
		}
	}
}
