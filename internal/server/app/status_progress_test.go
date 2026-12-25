//go:build linux && dqlite

package app

import (
	"context"
	"crypto/tls"
	"strings"
	"sync"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/cluster"
)

// Every member's own Raft progress comes from its own database port, over the
// member transport, and the report and the observation show the same answer
// (docs/adr/0109-member-serving-state.md decision 16). The leader's commit
// index stays the leader's.
func TestStatusShowsEachMembersOwnRaftProgress(t *testing.T) {
	f := newStatusProofFixture(t)
	f.leader.answer = func() []byte { return statusProofBody(f.proof(5)) }
	f.leader.progress = func() []byte {
		return statusProgressBody(cluster.RaftProgress{ID: 3, State: "leader", Term: 5, Leader: 3, Commit: 77, Stored: 77, Applied: 77})
	}
	// A follower that is behind: it has stored what the leader committed
	// and has not applied all of it.
	f.follower.progress = func() []byte {
		return statusProgressBody(cluster.RaftProgress{ID: 2, State: "follower", Term: 5, Leader: 3, Commit: 77, Stored: 77, Applied: 70})
	}
	// This member's database process predates the question.
	before := time.Now().UTC().Truncate(time.Millisecond)
	text, err := ObserveClusterStatus(context.Background(), Config{DataDir: f.root}, "", 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range []string{
		"Leader commit index: 77\n",
		"Raft progress:\n  1 " + f.self.address + " unknown (refused: code 1005 unrecognized cluster format)\n",
		"  2 " + f.follower.address + " applied=70 stored=77 commit=77 term=5 state=follower leader=3 observed_at=",
		"  3 " + f.leader.address + " applied=77 stored=77 commit=77 term=5 state=leader leader=3 observed_at=",
	} {
		if !strings.Contains(text, line) {
			t.Fatalf("missing %q\n%s", line, text)
		}
	}
	if f.self.asked.Load() != 1 || f.follower.asked.Load() != 1 || f.leader.asked.Load() != 1 {
		t.Fatalf("progress questions: self=%d follower=%d leader=%d", f.self.asked.Load(), f.follower.asked.Load(), f.leader.asked.Load())
	}
	for _, line := range strings.Split(text, "\n") {
		at := strings.Index(line, "observed_at=")
		if at < 0 {
			continue
		}
		observed, err := time.Parse("2006-01-02T15:04:05.000Z07:00", line[at+len("observed_at="):])
		if err != nil || observed.Before(before) || observed.After(time.Now().UTC()) || observed.Location() != time.UTC {
			t.Fatalf("observed_at in %q: %v %v", line, observed, err)
		}
	}

	got, err := (&Host{name: "probe", cfg: Config{DataDir: f.root}}).ClusterObservation(context.Background(), 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	progress := map[uint64]ClusterObservedMember{}
	for _, member := range got.Members {
		progress[member.ID] = member
	}
	self, follower, leader := progress[1], progress[2], progress[3]
	if self.RaftProgress != nil || self.RaftProgressUnknown == nil || *self.RaftProgressUnknown != (ClusterRaftProgressUnknown{Reason: ClusterProgressRefused, NodeCode: 1005}) {
		t.Fatalf("self = %+v", self)
	}
	if follower.RaftProgress == nil || follower.RaftProgressUnknown != nil || follower.RaftProgress.ObservedAt.IsZero() {
		t.Fatalf("follower = %+v", follower)
	}
	follower.RaftProgress.ObservedAt = time.Time{}
	if *follower.RaftProgress != (ClusterRaftProgress{State: ClusterRaftFollower, Term: 5, Leader: 3, Commit: 77, Stored: 77, Applied: 70}) {
		t.Fatalf("follower progress = %+v", *follower.RaftProgress)
	}
	if leader.RaftProgress == nil || leader.RaftProgress.Applied != 77 || leader.RaftProgress.State != ClusterRaftLeader {
		t.Fatalf("leader = %+v", leader)
	}
}

// What is not known is said to be unknown, with the reason, and never shown
// as a zero: a member whose port refuses is not asked, one that does not
// answer in time and one whose answer is another node's are unknown, and a
// node that has applied nothing yet answers a measured zero.
func TestStatusRaftProgressKeepsUnknownApartFromZero(t *testing.T) {
	f := newStatusProofFixture(t)
	f.leader.answer = func() []byte { return statusProofBody(f.proof(5)) }
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	f.leader.progress = func() []byte { <-release; return nil }
	// The member that just started: no leader known, nothing applied.
	f.self.progress = func() []byte {
		return statusProgressBody(cluster.RaftProgress{ID: 1, State: "follower", Term: 5})
	}
	// The follower's port answers for another node.
	f.follower.progress = func() []byte {
		return statusProgressBody(cluster.RaftProgress{ID: 9, State: "follower", Term: 5, Leader: 3, Commit: 77, Stored: 77, Applied: 77})
	}
	text, err := ObserveClusterStatus(context.Background(), Config{DataDir: f.root}, "", 500*time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range []string{
		"  1 " + f.self.address + " applied=0 stored=0 commit=0 term=5 state=follower leader=none observed_at=",
		"  2 " + f.follower.address + " unknown (unusable: answered by node 9, not 2)\n",
		"  3 " + f.leader.address + " unknown (timeout: no answer within 500ms)\n",
	} {
		if !strings.Contains(text, line) {
			t.Fatalf("missing %q\n%s", line, text)
		}
	}

	f.follower.stop()
	text, err = ObserveClusterStatus(context.Background(), Config{DataDir: f.root}, "", 500*time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	if want := "  2 " + f.follower.address + " unknown (not_asked: database connection refused)\n"; !strings.Contains(text, want) {
		t.Fatalf("missing %q\n%s", want, text)
	}
	if f.follower.asked.Load() != 1 {
		t.Fatalf("a member whose port refused was asked: %d", f.follower.asked.Load())
	}
}

// Without the member's certificate nothing is asked, and every member says
// why.
func TestStatusRaftProgressNeedsTheMemberTransport(t *testing.T) {
	database, stop := openStatusPort(t)
	t.Cleanup(stop)
	root := writeStatusRaft(t, statusIdentity(7, database, 0), statusMembers(statusIdentity(7, database, 0)), map[string]string{"metadata1": "m", "0000000000000001-0000000000000001": "s"})
	writeStatusEnrollment(t, root, closedStatusPort(t))
	asked := 0
	previous := statusProgressRead
	t.Cleanup(func() { statusProgressRead = previous })
	statusProgressRead = func(context.Context, *tls.Config, string, uint64) (cluster.RaftProgress, error) {
		asked++
		return cluster.RaftProgress{}, nil
	}
	text, err := ObserveClusterStatus(context.Background(), Config{DataDir: root}, "", time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if want := "Raft progress:\n  7 " + database + " unknown (no_transport: no member certificate is recorded)\n"; !strings.Contains(text, want) || asked != 0 {
		t.Fatalf("asked=%d, missing %q\n%s", asked, want, text)
	}
}

// The members are asked at once: three members that each wait until every
// question has arrived all answer, which they could not if one were asked
// after another. A member that does not answer so costs one deadline.
func TestStatusAsksEveryMembersProgressAtOnce(t *testing.T) {
	f := newStatusProofFixture(t)
	f.leader.answer = func() []byte { return statusProofBody(f.proof(5)) }
	previous := statusProgressRead
	t.Cleanup(func() { statusProgressRead = previous })
	var mu sync.Mutex
	asked := 0
	all := make(chan struct{})
	statusProgressRead = func(ctx context.Context, _ *tls.Config, _ string, id uint64) (cluster.RaftProgress, error) {
		mu.Lock()
		if asked++; asked == 3 {
			close(all)
		}
		mu.Unlock()
		select {
		case <-all:
			return cluster.RaftProgress{ID: id, State: cluster.RaftStateFollower, Term: 5, Leader: 3}, nil
		case <-ctx.Done():
			return cluster.RaftProgress{}, ctx.Err()
		}
	}
	text, err := ObserveClusterStatus(context.Background(), Config{DataDir: f.root}, "", 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"1", "2", "3"} {
		if !strings.Contains(text, "  "+id+" ") || strings.Contains(text, "unknown (timeout") {
			t.Fatalf("member %s was not answered together with the others\n%s", id, text)
		}
	}
}

// A caller that has already given up does not make a member look slow, and a
// caller's deadline shorter than the probe timeout is the bound a timeout
// reports.
func TestStatusRaftProgressFollowsTheCallersContext(t *testing.T) {
	previous := statusProgressRead
	t.Cleanup(func() { statusProgressRead = previous })
	asked := 0
	statusProgressRead = func(ctx context.Context, _ *tls.Config, _ string, _ uint64) (cluster.RaftProgress, error) {
		asked++
		<-ctx.Done()
		return cluster.RaftProgress{}, ctx.Err()
	}

	gone, cancel := context.WithCancel(t.Context())
	cancel()
	p := askStatusProgress(gone, &tls.Config{}, "member", 2, 3*time.Second)
	if p.known || p.unknown.Reason != ClusterProgressNotAsked || asked != 0 {
		t.Fatalf("cancelled caller: progress %+v, asked %d; want not_asked without a question", p, asked)
	}

	short, cancelShort := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancelShort()
	p = askStatusProgress(short, &tls.Config{}, "member", 2, 3*time.Second)
	if p.known || p.unknown.Reason != ClusterProgressTimeout || asked != 1 {
		t.Fatalf("short caller deadline: progress %+v, asked %d; want one question that timed out", p, asked)
	}
	if p.unknown.Within <= 0 || p.unknown.Within > 200*time.Millisecond {
		t.Fatalf("reported bound %s, want the caller's 200ms deadline, not the 3s probe timeout", p.unknown.Within)
	}
}

// When every member runs a protocol-1 database helper without the
// raft-progress capability, every member refuses CLUSTER format 3 with code
// 1005. cluster-status and ClusterObservation still succeed and report every
// member's progress as unknown with refusal code 1005.
func TestStatusDegradesCleanlyWhenEveryMemberLacksRaftProgress(t *testing.T) {
	f := newStatusProofFixture(t)
	f.leader.answer = func() []byte { return statusProofBody(f.proof(5)) }

	text, err := ObserveClusterStatus(context.Background(), Config{DataDir: f.root}, "", 2*time.Second)
	if err != nil {
		t.Fatalf("ObserveClusterStatus: %v", err)
	}
	for _, want := range []string{
		"Leader commit index: 77\n",
		"  1 " + f.self.address + " unknown (refused: code 1005 unrecognized cluster format)\n",
		"  2 " + f.follower.address + " unknown (refused: code 1005 unrecognized cluster format)\n",
		"  3 " + f.leader.address + " unknown (refused: code 1005 unrecognized cluster format)\n",
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("missing %q\n%s", want, text)
		}
	}

	got, err := (&Host{name: "probe", cfg: Config{DataDir: f.root}}).ClusterObservation(context.Background(), 2*time.Second)
	if err != nil {
		t.Fatalf("ClusterObservation: %v", err)
	}
	if len(got.Members) != 3 {
		t.Fatalf("members = %d, want 3", len(got.Members))
	}
	for _, member := range got.Members {
		if member.RaftProgress != nil || member.RaftProgressUnknown == nil ||
			*member.RaftProgressUnknown != (ClusterRaftProgressUnknown{Reason: ClusterProgressRefused, NodeCode: 1005}) {
			t.Fatalf("member %d = %+v, want unknown refused code 1005", member.ID, member)
		}
	}
}
