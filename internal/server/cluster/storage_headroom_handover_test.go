package cluster

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"
)

func headroomAt(level HeadroomLevel, availMiB int64) StorageHeadroom {
	const MiB = int64(1 << 20)
	return StorageHeadroom{
		AvailableBytes: availMiB * MiB,
		TotalBytes:     500 * MiB,
		RequiredBytes:  144 * MiB,
		CriticalBytes:  72 * MiB,
		Level:          level,
		SampledAt:      time.Date(2026, 12, 19, 0, 0, 0, 0, time.UTC),
	}
}

func TestHeadroomCoordinatorHandsOverToOKVoterAfterReasking(t *testing.T) {
	const MiB = int64(1 << 20)
	now := time.Date(2026, 12, 19, 1, 0, 0, 0, time.UTC)
	avail := 50 * MiB
	leading := true

	var mu sync.Mutex
	peerAnswers := map[uint64]StorageHeadroom{
		2: headroomAt(HeadroomLow, 100), // not ok: must NOT be chosen
		3: headroomAt(HeadroomOK, 300),  // ok: eligible
	}
	asked := map[uint64]int{}
	var transferred []uint64

	coord := NewHeadroomCoordinator(HeadroomCoordinatorConfig{
		DataDir: "/data",
		Node: HandoverNode{
			Self:   1,
			Leader: func(context.Context) (uint64, error) { return 1, nil },
			Voters: func(context.Context) ([]uint64, error) { return []uint64{1, 2, 3}, nil },
			Transfer: func(_ context.Context, target uint64) error {
				mu.Lock()
				transferred = append(transferred, target)
				mu.Unlock()
				return nil
			},
		},
		StatFS:       func(string) (int64, int64, error) { return 500 * MiB, avail, nil },
		SnapshotSize: func() int64 { return 0 },
		AskPeer: func(_ context.Context, id uint64) (StorageHeadroom, error) {
			mu.Lock()
			defer mu.Unlock()
			asked[id]++
			return peerAnswers[id], nil
		},
		IsLeader:           func() bool { return leading },
		MaintenanceServing: func(context.Context) (bool, error) { return true, nil },
		Now:                func() time.Time { return now },
		IsolatedHandovers:  true,
	})

	// Seed stale banner cache saying peer 2 was ok: re-ask must catch that
	// peer 2 dropped to low and pick peer 3 instead.
	coord.SetPeerHeadroomForTest(2, headroomAt(HeadroomOK, 300))

	if _, err := coord.SampleOnce(t.Context()); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	gotTransfers := append([]uint64(nil), transferred...)
	asked2, asked3 := asked[2], asked[3]
	mu.Unlock()
	if len(gotTransfers) != 1 || gotTransfers[0] != 3 {
		t.Fatalf("transferred = %v, want [3]", gotTransfers)
	}
	if asked2 == 0 || asked3 == 0 {
		t.Fatalf("re-ask counts = peer2:%d peer3:%d, want both asked", asked2, asked3)
	}
	if coord.StorageFull() {
		t.Fatal("StorageFull should be false after successful handover")
	}

	// Cooldown: within 5 minutes, a second critical sample must NOT transfer.
	now = now.Add(4 * time.Minute)
	if _, err := coord.SampleOnce(t.Context()); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	gotTransfers = append([]uint64(nil), transferred...)
	mu.Unlock()
	if len(gotTransfers) != 1 {
		t.Fatalf("cooldown violated: transferred = %v, want 1", gotTransfers)
	}

	// After 5-minute cooldown passes, handover runs again.
	now = now.Add(2 * time.Minute)
	if _, err := coord.SampleOnce(t.Context()); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	gotTransfers = append([]uint64(nil), transferred...)
	mu.Unlock()
	if len(gotTransfers) != 2 || gotTransfers[1] != 3 {
		t.Fatalf("post-cooldown transferred = %v, want [3 3]", gotTransfers)
	}
}

func TestHeadroomCoordinatorStorageFullWhenNoOKVoterAndRecovers(t *testing.T) {
	const MiB = int64(1 << 20)
	avail := 40 * MiB
	transfers := 0
	maintenanceServing := true

	var maintenanceErr error

	coord := NewHeadroomCoordinator(HeadroomCoordinatorConfig{
		DataDir: "/data",
		Node: HandoverNode{
			Self:     1,
			Leader:   func(context.Context) (uint64, error) { return 1, nil },
			Voters:   func(context.Context) ([]uint64, error) { return []uint64{1, 2, 3}, nil },
			Transfer: func(context.Context, uint64) error { transfers++; return nil },
		},
		StatFS:       func(string) (int64, int64, error) { return 500 * MiB, avail, nil },
		SnapshotSize: func() int64 { return 0 },
		AskPeer: func(_ context.Context, id uint64) (StorageHeadroom, error) {
			if id == 2 {
				return headroomAt(HeadroomLow, 100), nil
			}
			return headroomAt(HeadroomCritical, 50), nil
		},
		IsLeader:           func() bool { return true },
		MaintenanceServing: func(context.Context) (bool, error) { return maintenanceServing, maintenanceErr },
		IsolatedHandovers:  true,
	})

	// Maintenance not serving -> no handover, no storageFull.
	maintenanceServing = false
	if _, err := coord.SampleOnce(t.Context()); err != nil {
		t.Fatal(err)
	}
	if transfers != 0 || coord.StorageFull() {
		t.Fatalf("during maintenance: transfers=%d storageFull=%v, want 0/false", transfers, coord.StorageFull())
	}

	// Transient ReadMaintenancePhase error -> must keep/set storageFull=true (never clear it).
	maintenanceErr = errors.New("database timeout")
	if _, err := coord.SampleOnce(t.Context()); err != nil {
		t.Fatal(err)
	}
	if transfers != 0 || !coord.StorageFull() {
		t.Fatalf("on maintenance read error: transfers=%d storageFull=%v, want 0/true", transfers, coord.StorageFull())
	}
	maintenanceErr = nil

	// Maintenance serving, no ok peer -> no handover, storageFull=true!
	maintenanceServing = true
	if _, err := coord.SampleOnce(t.Context()); err != nil {
		t.Fatal(err)
	}
	if transfers != 0 || !coord.StorageFull() {
		t.Fatalf("no ok peer: transfers=%d storageFull=%v, want 0/true", transfers, coord.StorageFull())
	}

	// Recover to low (2 consecutive samples >= 72 MiB) -> storageFull clears.
	avail = 100 * MiB
	if _, err := coord.SampleOnce(t.Context()); err != nil {
		t.Fatal(err)
	}
	if !coord.StorageFull() {
		t.Fatal("1st recovery sample should still stay critical/storageFull")
	}
	if _, err := coord.SampleOnce(t.Context()); err != nil {
		t.Fatal(err)
	}
	if coord.Headroom().Level != HeadroomLow || coord.StorageFull() {
		t.Fatalf("after 2nd recovery sample: level=%s storageFull=%v, want low/false", coord.Headroom().Level, coord.StorageFull())
	}
}

func TestHeadroomCoordinatorSharesCooldownWithStallHandover(t *testing.T) {
	const MiB = int64(1 << 20)
	now := time.Date(2026, 12, 19, 2, 0, 0, 0, time.UTC)
	shared := &leadershipHandovers{}
	// Simulate a stall handover having just occurred.
	if _, ok := shared.begin(now); !ok {
		t.Fatal("expected initial begin to succeed")
	}
	shared.end(now, true)

	transfers := 0
	coord := NewHeadroomCoordinator(HeadroomCoordinatorConfig{
		DataDir: "/data",
		Node: HandoverNode{
			Self:     1,
			Leader:   func(context.Context) (uint64, error) { return 1, nil },
			Voters:   func(context.Context) ([]uint64, error) { return []uint64{1, 2}, nil },
			Transfer: func(context.Context, uint64) error { transfers++; return nil },
		},
		StatFS:             func(string) (int64, int64, error) { return 500 * MiB, 40 * MiB, nil },
		SnapshotSize:       func() int64 { return 0 },
		AskPeer:            func(context.Context, uint64) (StorageHeadroom, error) { return headroomAt(HeadroomOK, 300), nil },
		IsLeader:           func() bool { return true },
		MaintenanceServing: func(context.Context) (bool, error) { return true, nil },
		Now:                func() time.Time { return now },
	})
	coord.handovers = shared

	// Within 5 minutes of the stall handover: no storage handover.
	now = now.Add(2 * time.Minute)
	if _, err := coord.SampleOnce(t.Context()); err != nil {
		t.Fatal(err)
	}
	if transfers != 0 {
		t.Fatalf("storage handover ran during stall handover cooldown: transfers=%d", transfers)
	}

	// After 5 minutes: storage handover runs.
	now = now.Add(4 * time.Minute)
	if _, err := coord.SampleOnce(t.Context()); err != nil {
		t.Fatal(err)
	}
	if transfers != 1 {
		t.Fatalf("storage handover after cooldown: transfers=%d, want 1", transfers)
	}
}

func TestHeadroomCoordinatorTransferFailureAndBannerPoll(t *testing.T) {
	const MiB = int64(1 << 20)
	leading := true
	transferErr := errors.New("raft busy")
	coord := NewHeadroomCoordinator(HeadroomCoordinatorConfig{
		DataDir: "/data",
		Node: HandoverNode{
			Self:     1,
			Leader:   func(context.Context) (uint64, error) { return 1, nil },
			Voters:   func(context.Context) ([]uint64, error) { return []uint64{1, 2, 3}, nil },
			Transfer: func(context.Context, uint64) error { return transferErr },
		},
		StatFS:       func(string) (int64, int64, error) { return 500 * MiB, 40 * MiB, nil },
		SnapshotSize: func() int64 { return 0 },
		AskPeer: func(_ context.Context, id uint64) (StorageHeadroom, error) {
			if id == 2 {
				return headroomAt(HeadroomOK, 300), nil
			}
			return headroomAt(HeadroomLow, 100), nil
		},
		IsLeader:          func() bool { return leading },
		IsolatedHandovers: true,
	})

	// Transfer fails -> storageFull=true so disk stays protected.
	if _, err := coord.SampleOnce(t.Context()); err != nil {
		t.Fatal(err)
	}
	if !coord.StorageFull() {
		t.Fatal("failed transfer should keep StorageFull active")
	}

	// Banner poll collects peer headrooms while leading.
	coord.PollPeersOnce(t.Context())
	all := coord.AllHeadrooms()
	if len(all) != 3 || all[0].MemberID != 1 || all[1].MemberID != 2 || all[2].MemberID != 3 || all[2].Headroom.Level != HeadroomLow {
		t.Fatalf("AllHeadrooms while leading = %+v", all)
	}

	// When no longer leading, StorageFull clears and peer cache clears on poll.
	leading = false
	if coord.StorageFull() {
		t.Fatal("StorageFull must be false on follower")
	}
	coord.PollPeersOnce(t.Context())
	if peers := coord.PeerHeadrooms(); len(peers) != 0 {
		t.Fatalf("PeerHeadrooms on follower = %+v, want empty", peers)
	}
}
