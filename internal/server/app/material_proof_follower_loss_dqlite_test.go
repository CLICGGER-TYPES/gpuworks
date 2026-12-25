//go:build linux && dqlite

package app

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/cluster/storagetier"
)

// Killing one follower in a three-member cluster while the leader and the other
// follower still form a live 2/3 majority must never starve the leader's
// material proof or hold admission/scheduling out (GWKS-910).
func TestLeaderMaterialProofSurvivesOneKilledFollower(t *testing.T) {
	f := newCandidateGrantFixture(t)
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()

	// Find which member currently leads and pick one follower to kill.
	leader, err := f.databases[0].Leader(ctx)
	if err != nil {
		t.Fatalf("observe initial leader: %v", err)
	}
	leaderIdx := -1
	followerIdx := -1
	for i, db := range f.databases {
		if db.ID == leader.ID {
			leaderIdx = i
		} else if followerIdx < 0 {
			followerIdx = i
		}
	}
	if leaderIdx < 0 || followerIdx < 0 {
		t.Fatalf("could not identify leader (%d) and follower among 3 members", leader.ID)
	}

	// Prove on the leader first while all three members are alive.
	proveLeader := func(pctx context.Context) (bool, error) {
		return checkJoinedStoreMaterialReadiness(pctx, f.stores[leaderIdx], f.bundles[leaderIdx], f.databases[leaderIdx].ID, Config{DataDir: filepath.Dir(f.receivers[leaderIdx].Root())})
	}
	if ready, err := proveLeader(ctx); !ready || err != nil {
		t.Fatalf("initial leader proof: ready=%t err=%v", ready, err)
	}

	// Simulate SIGKILL of one follower: drop its material listener and close its
	// database node so only 2/3 members (leader + surviving follower) remain.
	f.down[followerIdx].Store(true)
	if err := f.databases[followerIdx].Close(); err != nil {
		t.Fatalf("stop follower %d database: %v", followerIdx, err)
	}

	timing := materialProofTimingFor(storagetier.Standard)
	// Repeated renewals on the leader must keep succeeding well within the proof
	// window with the remaining 2/3 majority, and leadership must not be lost.
	for round := range 3 {
		roundCtx, roundCancel := context.WithTimeout(ctx, timing.Window())
		started := time.Now()
		ready, err := proveLeader(roundCtx)
		took := time.Since(started)
		roundCancel()
		if !ready || err != nil {
			t.Fatalf("leader proof round %d after follower loss failed in %s: ready=%t err=%v", round+1, took, ready, err)
		}
		if took > timing.Window()/2 {
			t.Fatalf("leader proof round %d took %s (window=%s), stalled by dead follower", round+1, took, timing.Window())
		}
	}

	after, err := f.databases[leaderIdx].Leader(ctx)
	if err != nil {
		t.Fatalf("observe leader after follower loss: %v", err)
	}
	if after.ID != leader.ID {
		t.Fatalf("leader changed from %d to %d after killing one follower", leader.ID, after.ID)
	}
}
