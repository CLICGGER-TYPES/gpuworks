//go:build linux && dqlite

package cluster

import (
	"context"
	"testing"
	"time"
)

// TestHeadroomCoordinatorProactiveHandoverOnRealThreeMemberCluster starts a
// three-voter cluster with the real gpuworks-dqlite helper and proves that
// when the leader's data directory headroom hits critical, it proactively
// transfers leadership to an ok voter (never a low voter) while staying alive
// as a follower (ADR 0109 decision 7).
func TestHeadroomCoordinatorProactiveHandoverOnRealThreeMemberCluster(t *testing.T) {
	requireDatabaseHelper(t)
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()

	dbs := handoverCluster(t, ctx, 3)
	leaderDB := dbs[0]
	lowPeerID := dbs[1].ID
	okPeerID := dbs[2].ID
	const MiB = int64(1 << 20)

	coord := NewHeadroomCoordinator(HeadroomCoordinatorConfig{
		DataDir: t.TempDir(),
		Node:    leaderDB.HandoverNode(),
		StatFS:  func(string) (int64, int64, error) { return 500 * MiB, 40 * MiB, nil },
		SnapshotSize: func() int64 {
			return 0
		},
		AskPeer: func(_ context.Context, id uint64) (StorageHeadroom, error) {
			if id == okPeerID {
				return headroomAt(HeadroomOK, 350), nil
			}
			return headroomAt(HeadroomLow, 100), nil
		},
		MaintenanceServing: func(context.Context) (bool, error) { return true, nil },
		IsolatedHandovers:  true,
	})

	h, err := coord.SampleOnce(ctx)
	if err != nil {
		t.Fatalf("SampleOnce: %v", err)
	}
	if h.Level != HeadroomCritical {
		t.Fatalf("sampled level = %s, want critical", h.Level)
	}
	if coord.StorageFull() {
		t.Fatal("StorageFull should be false after proactive handover succeeded")
	}

	newLeader := agreedLeader(t, ctx, dbs)
	if newLeader != okPeerID {
		t.Fatalf("new leader = %d, want ok voter %d (old=%d, low=%d)", newLeader, okPeerID, leaderDB.ID, lowPeerID)
	}
	// Old leader stays alive and responsive as a follower.
	if m, err := leaderWithin(ctx, leaderDB, 5*time.Second); err != nil || m.ID != okPeerID {
		t.Fatalf("old leader query after handover = %+v, %v; want leader %d", m, err, okPeerID)
	}
}
