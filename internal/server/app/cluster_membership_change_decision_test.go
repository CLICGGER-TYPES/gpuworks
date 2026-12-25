//go:build linux && dqlite

package app

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/cluster"
	"gpuworks.ai/gpuworks/internal/server/store"
)

func TestMaterialPeersUnboundOutcomeIsPendingNonClosing(t *testing.T) {
	err := &store.MaterialPeersUnboundError{Configured: 3, Bound: 1}
	got := materialPassOutcomeOf(err)
	if got != passPendingPeersUnbound {
		t.Fatalf("materialPassOutcomeOf(MaterialPeersUnboundError) = %q, want %q", got, passPendingPeersUnbound)
	}
	if materialReplicationFailureInvalidates(err) {
		t.Fatal("pending_peers_unbound must not immediately close the bound member")
	}
}

type decisionFakeMembershipDB struct {
	members  []cluster.Member
	leader   cluster.Member
	proofs   []cluster.QuorumProof
	proofIdx int
	ops      []string
}

func (f *decisionFakeMembershipDB) Members(context.Context) ([]cluster.Member, error) {
	return slices.Clone(f.members), nil
}

func (f *decisionFakeMembershipDB) Leader(context.Context) (cluster.Member, error) {
	return f.leader, nil
}

func (f *decisionFakeMembershipDB) QuorumProof(context.Context) (cluster.QuorumProof, error) {
	if len(f.proofs) == 0 {
		return cluster.QuorumProof{LeaderID: f.leader.ID, Term: 1}, nil
	}
	idx := f.proofIdx
	if idx >= len(f.proofs) {
		idx = len(f.proofs) - 1
	}
	f.proofIdx++
	return f.proofs[idx], nil
}

func (f *decisionFakeMembershipDB) Transfer(_ context.Context, id uint64) error {
	f.ops = append(f.ops, "transfer")
	for _, m := range f.members {
		if m.ID == id {
			f.leader = m
		}
	}
	return nil
}

func (f *decisionFakeMembershipDB) Assign(_ context.Context, id uint64, role string) error {
	f.ops = append(f.ops, "assign:"+role)
	for i := range f.members {
		if f.members[i].ID == id {
			f.members[i].Role = role
		}
	}
	return nil
}

func (f *decisionFakeMembershipDB) Remove(_ context.Context, id uint64) error {
	f.ops = append(f.ops, "remove")
	f.members = slices.DeleteFunc(f.members, func(m cluster.Member) bool { return m.ID == id })
	return nil
}

func TestMembershipChangeDecision23TermCommitRetriesAndDecision24StepDown(t *testing.T) {
	// Decision 23: if term changes across the term barrier commit, the barrier
	// is committed again in the new term before calling Remove.
	db := &decisionFakeMembershipDB{
		members: []cluster.Member{
			{ID: 1, Address: "10.0.0.1:9001", Role: "voter"},
			{ID: 2, Address: "10.0.0.2:9001", Role: "voter"},
			{ID: 3, Address: "10.0.0.3:9001", Role: "voter"},
			{ID: 4, Address: "10.0.0.4:9001", Role: "spare"},
		},
		leader: cluster.Member{ID: 1, Address: "10.0.0.1:9001", Role: "voter"},
		proofs: []cluster.QuorumProof{
			{LeaderID: 1, Term: 5},
			{LeaderID: 2, Term: 6}, // term changed during first commit!
			{LeaderID: 2, Term: 6},
			{LeaderID: 2, Term: 6}, // stable on second commit!
		},
	}
	barriers := 0
	mc := MembershipChange{
		db:     db,
		retire: RetiredByVoteRule,
		online: func(context.Context, cluster.Member) bool { return true },
		commitTerm: func(context.Context) error {
			barriers++
			db.ops = append(db.ops, "commit_term")
			return nil
		},
	}
	if err := mc.Remove(t.Context(), 4, "", false); err != nil {
		t.Fatalf("Remove with term change: %v", err)
	}
	if barriers != 2 || !slices.Equal(db.ops, []string{"commit_term", "commit_term", "remove"}) {
		t.Fatalf("barriers=%d ops=%v, want 2 commits then remove", barriers, db.ops)
	}

	// Decision 24: removing the current leader steps down leadership to another
	// answering voter BEFORE committing term barrier and calling Remove.
	db2 := &decisionFakeMembershipDB{
		members: []cluster.Member{
			{ID: 1, Address: "10.0.0.1:9001", Role: "voter"},
			{ID: 2, Address: "10.0.0.2:9001", Role: "voter"},
			{ID: 3, Address: "10.0.0.3:9001", Role: "voter"},
			{ID: 4, Address: "10.0.0.4:9001", Role: "spare"},
		},
		leader: cluster.Member{ID: 1, Address: "10.0.0.1:9001", Role: "voter"},
	}
	mc2 := MembershipChange{
		db:     db2,
		retire: RetiredByVoteRule,
		online: func(context.Context, cluster.Member) bool { return true },
		commitTerm: func(context.Context) error {
			db2.ops = append(db2.ops, "commit_term")
			return nil
		},
	}
	if err := mc2.Remove(t.Context(), 1, "", false); err != nil {
		t.Fatalf("Remove leader: %v", err)
	}
	if !slices.Equal(db2.ops, []string{"transfer", "commit_term", "remove"}) || db2.leader.ID == 1 {
		t.Fatalf("leader remove ops=%v leader=%+v", db2.ops, db2.leader)
	}

	// Decision 22/24: Replace demotes an unresponsive voter BEFORE promoting the
	// successor so no 4-voter state with a dead voter ever occurs.
	db3 := &decisionFakeMembershipDB{
		members: []cluster.Member{
			{ID: 1, Address: "10.0.0.1:9001", Role: "voter"},
			{ID: 2, Address: "10.0.0.2:9001", Role: "voter"},
			{ID: 3, Address: "10.0.0.3:9001", Role: "voter"},
			{ID: 4, Address: "10.0.0.4:9001", Role: "spare"},
		},
		leader: cluster.Member{ID: 1, Address: "10.0.0.1:9001", Role: "voter"},
	}
	mc3 := MembershipChange{
		db:     db3,
		retire: RetiredByVoteRule,
		online: func(_ context.Context, m cluster.Member) bool { return m.ID != 3 }, // voter 3 is dead
		commitTerm: func(context.Context) error {
			db3.ops = append(db3.ops, "commit_term")
			return nil
		},
	}
	if err := mc3.Replace(t.Context(), 3, 4, "", false); err != nil {
		t.Fatalf("Replace dead voter: %v", err)
	}
	wantOps := []string{"commit_term", "assign:spare", "commit_term", "assign:voter", "commit_term", "remove"}
	if !slices.Equal(db3.ops, wantOps) {
		t.Fatalf("replace dead voter ops=%v, want %v", db3.ops, wantOps)
	}
}

func TestStepDownLeaderNeverFallsBackToExcludeAndFailsOnTimeout(t *testing.T) {
	// Only other answering voter is exclude (J=4): must refuse ErrRemovalBreaksQuorum
	// rather than transferring leadership to J.
	db := &decisionFakeMembershipDB{
		members: []cluster.Member{
			{ID: 1, Address: "10.0.0.1:9001", Role: "voter"},
			{ID: 2, Address: "10.0.0.2:9001", Role: "voter"}, // offline
			{ID: 4, Address: "10.0.0.4:9001", Role: "voter"}, // exclude (J)
		},
		leader: cluster.Member{ID: 1, Address: "10.0.0.1:9001", Role: "voter"},
	}
	mc := MembershipChange{
		db:     db,
		retire: RetiredByVoteRule,
		online: func(_ context.Context, m cluster.Member) bool { return m.ID != 2 },
	}
	if _, _, err := mc.TransferLeadershipAway(t.Context(), 1, 4); !errors.Is(err, ErrRemovalBreaksQuorum) {
		t.Fatalf("TransferLeadershipAway with only exclude online: got %v, want ErrRemovalBreaksQuorum", err)
	}
	if len(db.ops) != 0 {
		t.Fatalf("expected no transfer ops when only exclude is online, got %v", db.ops)
	}

	// If leadership does not leave id before ctx deadline, stepDownLeaderIfRemoving
	// must return a timeout error instead of returning (successor, true, nil).
	stickyDB := &stickyLeaderDB{
		members: []cluster.Member{
			{ID: 1, Address: "10.0.0.1:9001", Role: "voter"},
			{ID: 2, Address: "10.0.0.2:9001", Role: "voter"},
			{ID: 3, Address: "10.0.0.3:9001", Role: "voter"},
		},
		leader: cluster.Member{ID: 1, Address: "10.0.0.1:9001", Role: "voter"},
	}
	mcSticky := MembershipChange{
		db:     stickyDB,
		retire: RetiredByVoteRule,
		online: func(context.Context, cluster.Member) bool { return true },
	}
	shortCtx, cancel := context.WithTimeout(t.Context(), 150*time.Millisecond)
	defer cancel()
	if _, transferred, err := mcSticky.TransferLeadershipAway(shortCtx, 1, 0); err == nil || transferred {
		t.Fatalf("expected timeout error when leader never steps down, got transferred=%v err=%v", transferred, err)
	}
}

type stickyLeaderDB struct {
	members []cluster.Member
	leader  cluster.Member
}

func (s *stickyLeaderDB) Members(context.Context) ([]cluster.Member, error) {
	return slices.Clone(s.members), nil
}
func (s *stickyLeaderDB) Leader(context.Context) (cluster.Member, error) { return s.leader, nil }
func (s *stickyLeaderDB) Transfer(context.Context, uint64) error         { return nil }
func (s *stickyLeaderDB) Assign(context.Context, uint64, string) error   { return nil }
func (s *stickyLeaderDB) Remove(context.Context, uint64) error           { return nil }

func TestShouldRollbackFailedReplacementJoinRules(t *testing.T) {
	cases := []struct {
		name           string
		lRemoved       bool
		step2Initiated bool
		stillInRaft    bool
		verified       bool
		wantRollback   bool
	}{
		{"before step 2 and L confirmed present", false, false, true, true, true},
		{"before step 2 and membership unverified", false, false, false, false, true},
		{"before step 2 on restart after L already left", false, false, false, true, false},
		{"after step 2 initiated and L confirmed present", false, true, true, true, true},
		{"after step 2 initiated and L absent (removed before revoke failed)", false, true, false, true, false},
		{"after step 2 initiated and membership unverified", false, true, false, false, false},
		{"lRemoved already true", true, true, false, true, false},
	}
	for _, tc := range cases {
		if got := shouldRollbackFailedReplacementJoin(tc.lRemoved, tc.step2Initiated, tc.stillInRaft, tc.verified); got != tc.wantRollback {
			t.Errorf("%s: got %v, want %v", tc.name, got, tc.wantRollback)
		}
	}
}

func TestPartialBoundPeersBelowVoterMajorityInterruptsProof(t *testing.T) {
	// 5 configured voters -> majority is 3, so required peers = 2 (excluding
	// self). With only 2 bound voters (self + 1 bound peer), 0 < len(peers)=1 <
	// required=2 must return materialProofInterrupted instead of passing an
	// impossible quorum to runCandidatePeerQuorum.
	grant := store.NewClusterMembershipGrant(
		[]store.ClusterTransportMember{
			{ID: 1, Address: "10.0.0.1:9001", Role: "voter", KeyFingerprint: "k1"},
			{ID: 2, Address: "10.0.0.2:9001", Role: "voter", KeyFingerprint: "k2"},
		},
		[]cluster.Member{
			{ID: 1, Address: "10.0.0.1:9001", Role: "voter"},
			{ID: 2, Address: "10.0.0.2:9001", Role: "voter"},
			{ID: 3, Address: "10.0.0.3:9001", Role: "voter"},
			{ID: 4, Address: "10.0.0.4:9001", Role: "voter"},
			{ID: 5, Address: "10.0.0.5:9001", Role: "voter"},
		},
	)
	peers, required := store.MaterialMajority(grant, 1)
	if len(peers) != 1 || required != 2 {
		t.Fatalf("MaterialMajority: len(peers)=%d required=%d, want 1 and 2", len(peers), required)
	}
	if !(len(peers) < required && len(peers) > 0) {
		t.Fatal("precondition violated: expected 0 < len(peers) < required")
	}
	ready, err := materialProofInterrupted(t.Context(), proofStageRemoteQuorum)
	if ready || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected interruption (ready=false, DeadlineExceeded), got ready=%v err=%v", ready, err)
	}
}
