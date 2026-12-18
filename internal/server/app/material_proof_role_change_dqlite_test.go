//go:build linux && dqlite

package app

import (
	"context"
	"fmt"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/store"
)

// GWKS-1137: the database changes roles by itself. It promotes a member
// that joins and a spare, and demotes a voter that stops answering. When
// that happened between a proof's opening and closing grants, the closing
// grant saw the same members with other roles, which was neither growth nor
// shrinkage, and the proof ended as a negative verdict; a join then failed
// at closing_grant at once. A change of role alone is the same member list
// (ADR 0095 decision 16): the proof completes. A member that left is still
// an interruption, and a known member whose key changed still a verdict.
//
//	GPUWORKS_DQLITE_BIN=<helper> go test -tags dqlite,nosqlite3 -count=1 -run TestARoleChangeBetweenAProofsGrantsIsTheSameMembers ./internal/server/app
func TestARoleChangeBetweenAProofsGrantsIsTheSameMembers(t *testing.T) {
	member := func(id uint64, role, key string) store.ClusterTransportMember {
		return store.ClusterTransportMember{ID: id, Address: fmt.Sprintf("127.0.0.1:%d", 9000+id), Role: role, KeyFingerprint: key, EnrollmentOrigin: "https://m.invalid"}
	}
	opening := []store.ClusterTransportMember{member(1, "voter", "k1"), member(2, "voter", "k2"), member(3, "spare", "k3")}
	ctx := context.Background()
	for _, tc := range []struct {
		name        string
		closing     []store.ClusterTransportMember
		same        bool
		interrupted bool
	}{
		{"a voter demoted to spare", []store.ClusterTransportMember{member(1, "voter", "k1"), member(2, "spare", "k2"), member(3, "spare", "k3")}, true, true},
		{"a spare promoted to voter", []store.ClusterTransportMember{member(1, "voter", "k1"), member(2, "voter", "k2"), member(3, "voter", "k3")}, true, true},
		{"a promotion and a demotion", []store.ClusterTransportMember{member(1, "voter", "k1"), member(2, "spare", "k2"), member(3, "voter", "k3")}, true, true},
		{"a member joined beside a promotion", append([]store.ClusterTransportMember{member(1, "voter", "k1"), member(2, "voter", "k2"), member(3, "voter", "k3")}, member(4, "spare", "k4")), false, true},
		{"a member left beside a demotion", []store.ClusterTransportMember{member(1, "voter", "k1"), member(2, "spare", "k2")}, false, true},
		{"a known member's key changed beside a promotion", []store.ClusterTransportMember{member(1, "voter", "k1"), member(2, "voter", "k2"), member(3, "voter", "other")}, false, false},
	} {
		if got := sameMembersAsideFromRoles(opening, tc.closing); got != tc.same {
			t.Errorf("%s: same members=%v, want %v", tc.name, got, tc.same)
		}
		interrupted, err := materialMembershipInterrupted(ctx, nil, opening, tc.closing)
		if interrupted != tc.interrupted || (interrupted && !store.ProofUnanswered.Unanswered(err)) || (!interrupted && err != nil) {
			t.Errorf("%s: interrupted=%v err=%v, want interrupted=%v", tc.name, interrupted, err, tc.interrupted)
		}
	}

	// The same on a real cluster: the role changes while the proof reads its
	// peers, between its two grants.
	f := newCandidateGrantFixture(t)
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	if ready, metrics, err := f.prove(ctx); !ready || err != nil {
		t.Fatalf("baseline proof: ready=%v metrics=%+v err=%v", ready, metrics, err)
	}
	roleOf := func(id uint64) string {
		t.Helper()
		members, err := f.databases[0].Members(ctx)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range members {
			if m.ID == id {
				return m.Role
			}
		}
		t.Fatalf("member %d is not in the configuration %+v", id, members)
		return ""
	}
	target := f.databases[2].ID
	for _, step := range []struct{ name, to string }{{"demotion", "spare"}, {"promotion", "voter"}} {
		from := roleOf(target)
		assigned := make(chan error, 1)
		f.mu.Lock()
		f.before = func() {
			f.mu.Lock()
			f.before = nil
			f.mu.Unlock()
			assigned <- f.databases[0].Assign(ctx, target, step.to)
		}
		f.mu.Unlock()
		ready, metrics, err := f.prove(ctx)
		var assignErr error
		select {
		case assignErr = <-assigned:
		default:
			t.Fatalf("%s: the proof read no peer batch, so nothing changed between its grants", step.name)
		}
		if assignErr != nil {
			t.Fatalf("%s: assigning %s: %v", step.name, step.to, assignErr)
		}
		// The role the closing grant saw: the leader adjusts roles on its own
		// schedule, and a role put back before the closing grant would make
		// this case prove nothing.
		if now := roleOf(target); now != step.to || now == from {
			t.Fatalf("%s: member %d is %q after the proof, want %q (was %q); the change did not stand across the closing grant", step.name, target, now, step.to, from)
		}
		// Under ADR 0137 decision 21, a role-only change between opening and
		// closing grants interrupts the proof (neither a negative verdict nor
		// passing with a stale voter set), and the next proof completes cleanly.
		if ready || !store.ProofUnanswered.Unanswered(err) {
			t.Fatalf("%s between the grants: ready=%v stage=%q class=%q err=%v, want interrupted proof", step.name, ready, metrics.FailureStage, metrics.FailureClass, err)
		}
		if ready, metrics, err := f.prove(ctx); !ready || err != nil {
			t.Fatalf("%s follow-up proof: ready=%v metrics=%+v err=%v", step.name, ready, metrics, err)
		}
	}
}
