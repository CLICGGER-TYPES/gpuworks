//go:build linux && dqlite

package materials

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
	"gpuworks.ai/gpuworks/internal/server/materials/materialmodel"
)

// Every outcome a failed replication pass can have is decided here: each has
// a failure that produces it, and whether it closes the member. An outcome
// added without a row here fails, and so does a row for an outcome the
// production list lacks; a failure nothing classifies is unclassified and
// closes, under its own id.
func TestEveryMaterialPassOutcomeIsDecided(t *testing.T) {
	members := []materialmodel.ClusterTransportMember{
		{ID: 1, EnrollmentOrigin: "https://a.invalid"},
		{ID: 2, EnrollmentOrigin: "https://b.invalid"},
		{ID: 3, EnrollmentOrigin: "https://c.invalid"},
	}
	grown := append(slices.Clone(members), materialmodel.ClusterTransportMember{ID: 4, EnrollmentOrigin: "https://d.invalid"})
	unreachable := &url.Error{Op: "Post", URL: "https://fixture.invalid", Err: syscall.ECONNREFUSED}
	rows := map[PassOutcome]struct {
		err    error
		closes bool
	}{
		PassPendingUnpublished:       {fmt.Errorf("self-check: %w", ErrMaterialInventoryUnpublished), false},
		passPendingMember:            {&MemberPendingError{member: 4, source: 1, digest: "d", err: ErrNeverReceived}, false},
		PassPendingPeersUnbound:      {&materialmodel.MaterialPeersUnboundError{Configured: 3, Bound: 1}, false},
		PassPendingCheckpoint:        {checkpointBusyFixture(), false},
		PassPendingUnreachable:       {unreachable, false},
		PassPendingUndecided:         {fmt.Errorf("grant: %w", dqlitedriver.ErrNoAvailableLeader), false},
		PassPendingMembershipChanged: {materialMembershipChangedDuring("full replication", 1, "https://a.invalid", grown), false},
		PassPendingRewritten:         {fmt.Errorf("persist: %w", &LocalDigestMismatchError{Class: MaterialMemberIdentity, Path: "/data/cluster-enrollment/server.pem", err: ErrTransferDigestMismatch}), false},
		PassPendingMaintenance:       {materialmodel.ErrMaintenanceNotServing, false},
		PassMemberAbsent:             {materialMembershipChangedDuring("full replication", 1, "https://a.invalid", members[1:]), true},
		passCanceled:                 {context.Canceled, true},
		PassVerdict:                  {fmt.Errorf("transfer: %w", ErrTransferDigestMismatch), true},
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
		if got := PassOutcomeOf(row.err); got != outcome {
			t.Errorf("%v: outcome %q, want %q", row.err, got, outcome)
		}
		if outcome.closes() != row.closes || ReplicationFailureInvalidates(row.err) != row.closes {
			t.Errorf("outcome %q closes=%v invalidates=%v, want %v", outcome, outcome.closes(), ReplicationFailureInvalidates(row.err), row.closes)
		}
	}
	if PassOutcomeOf(nil) != "" || ReplicationFailureInvalidates(nil) {
		t.Fatal("no failure has an outcome")
	}
	if !PassOutcome("added_later").closes() {
		t.Fatal("an outcome outside the set must close")
	}
	// A join is pending only when every branch is, and then takes the first
	// branch's outcome; otherwise it is the first closing branch's.
	for _, tc := range []struct {
		err  error
		want PassOutcome
	}{
		{errors.Join(rows[PassPendingMembershipChanged].err, unreachable), PassPendingMembershipChanged},
		{errors.Join(unreachable, rows[PassVerdict].err), PassVerdict},
		{fmt.Errorf("pass: %w", errors.Join(rows[PassPendingMembershipChanged].err, rows[PassMemberAbsent].err)), PassMemberAbsent},
		{emptyJoin{}, passUnclassified},
		{fmt.Errorf("probe: %w", &MemberWithoutOrigin{member: 4}), PassPendingUnreachable},
		{fmt.Errorf("restart: %w", materialmodel.ErrMaintenancePhaseChanged), PassPendingMaintenance},
		{fmt.Errorf("restart: %w", ErrMaterialRestartPointerChanged), PassVerdict},
		{errors.Join(materialmodel.ErrMaintenanceNotServing, ErrMaterialRestartPointerChanged), PassVerdict},
		{errors.Join(dqlitedriver.Error{Code: 5, Message: "database is locked"}, ErrTransferDigestMismatch), PassVerdict},
		{errors.Join(context.Canceled, ErrTransferDigestMismatch), PassVerdict},
	} {
		if got := PassOutcomeOf(tc.err); got != tc.want {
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
	self := materialmodel.ClusterTransportMember{ID: 1, EnrollmentOrigin: "https://a.invalid"}
	peer := materialmodel.ClusterTransportMember{ID: 2, EnrollmentOrigin: "https://b.invalid"}
	joiner := materialmodel.ClusterTransportMember{ID: 4, EnrollmentOrigin: "https://d.invalid"}
	moved := materialmodel.ClusterTransportMember{ID: 2, EnrollmentOrigin: "https://moved.invalid"}
	for _, during := range []string{"full replication", "manifest transfer", "remote probe", "restart check"} {
		for _, tc := range []struct {
			name    string
			current []materialmodel.ClusterTransportMember
			closes  bool
		}{
			{"a member joined", []materialmodel.ClusterTransportMember{self, peer, joiner}, false},
			{"a peer left", []materialmodel.ClusterTransportMember{self}, false},
			{"a peer moved", []materialmodel.ClusterTransportMember{self, moved}, false},
			{"this member left", []materialmodel.ClusterTransportMember{peer, joiner}, true},
			{"this member moved", []materialmodel.ClusterTransportMember{{ID: 1, EnrollmentOrigin: "https://elsewhere.invalid"}, peer}, true},
		} {
			err := materialMembershipChangedDuring(during, self.ID, self.EnrollmentOrigin, tc.current)
			var changed *MaterialMembershipChanged
			if !errors.As(err, &changed) {
				t.Fatalf("%s, %s: untyped %v", during, tc.name, err)
			}
			if got := ReplicationFailureInvalidates(fmt.Errorf("pass: %w", err)); got != tc.closes {
				t.Errorf("%s, %s: closes=%v, want %v (%v)", during, tc.name, got, tc.closes, err)
			}
		}
	}
}

// A publication the store refused because the live list no longer matches
// the peers it verified is the next pass's work; any other refusal keeps
// its own outcome.
func TestAPublicationRefusedForAChangedListIsPending(t *testing.T) {
	if got := PassOutcomeOf(MaterialPublicationFailure(fmt.Errorf("publish: %w", materialmodel.ErrMaterialManifestMembershipChanged))); got != PassPendingMembershipChanged {
		t.Errorf("changed list: outcome %q", got)
	}
	if got := PassOutcomeOf(MaterialPublicationFailure(materialmodel.ErrMaterialManifestNoMajority)); got != PassPendingUndecided {
		t.Errorf("no majority: outcome %q", got)
	}
	other := errors.New("material manifest source size differs")
	if MaterialPublicationFailure(other) != other || MaterialPublicationFailure(nil) != nil {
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
		if got := PassOutcomeOf(tc.err); got != PassPendingUndecided {
			t.Errorf("%s: PassOutcomeOf = %q, want %q", tc.name, got, PassPendingUndecided)
		}
		if ReplicationFailureInvalidates(tc.err) {
			t.Errorf("%s: transient digest cache error invalidated eligibility", tc.name)
		}
	}
}

// GWKS-873: an authenticated peer 404 (holds_no_copy or serves_no_route) is a
// typed no-verdict answer (ADR 0137 decision 7), so a replication pass keeps
// the source open as pending_undecided instead of falling into unclassified
// and closing business admission. A verdict joined with it still closes.
func TestMaterialPassOutcomeClassifiesPeerUnansweredAsUndecided(t *testing.T) {
	for _, reason := range []PeerUnansweredReason{PeerHoldsNoCopy, PeerServesNoRoute} {
		err := fmt.Errorf("read back material batch from member 7: %w", &PeerUnanswered{reason: reason, status: 404})
		if got := PassOutcomeOf(err); got != PassPendingUndecided {
			t.Errorf("%s: PassOutcomeOf = %q, want %q", reason, got, PassPendingUndecided)
		}
		if ReplicationFailureInvalidates(err) {
			t.Errorf("%s: peer unanswered 404 closed the source", reason)
		}
		joined := errors.Join(err, ErrTransferDigestMismatch)
		if got := PassOutcomeOf(joined); got != PassVerdict {
			t.Errorf("%s joined with verdict: PassOutcomeOf = %q, want %q", reason, got, PassVerdict)
		}
		if !ReplicationFailureInvalidates(joined) {
			t.Errorf("%s joined with verdict: did not close the source", reason)
		}
	}
}
