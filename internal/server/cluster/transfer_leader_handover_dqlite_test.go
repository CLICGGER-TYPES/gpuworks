//go:build linux && dqlite

package cluster

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/cluster/identity"
	"gpuworks.ai/gpuworks/internal/server/cluster/storagetier"
	"gpuworks.ai/gpuworks/internal/server/rpccontext"
)

// Idle pooled connections carry the IdentityEpoch they were opened under:
// same-leader observation jitter leaves IsValid() true, while a genuine leader
// change (IdentityEpoch advance) immediately marks them invalid so database/sql
// discards them before sending BEGIN (GWKS-931).
func TestTransactionSQLConnInvalidatesIdleConnsOnIdentityChangeOnly(t *testing.T) {
	start := time.Unix(4000, 0)
	l := newNodeLeadership(start)
	l.foundOtherIdentity(start.Add(10*time.Millisecond), 1, "127.0.0.1:9001")
	epoch, _ := l.identityEpochState()
	conn := &transactionSQLConn{leadership: l, identityEpoch: epoch}

	if !conn.IsValid() {
		t.Fatal("fresh connection reported invalid")
	}
	// Same-leader jitter must keep the connection valid.
	l.lost(start.Add(20*time.Millisecond), false)
	l.foundOtherIdentity(start.Add(30*time.Millisecond), 1, "127.0.0.1:9001")
	if !conn.IsValid() {
		t.Fatal("same-leader jitter invalidated pooled connection")
	}
	// Genuine leader transfer (1 -> 2) invalidates the old-leader connection immediately.
	l.foundOtherIdentity(start.Add(40*time.Millisecond), 2, "127.0.0.1:9002")
	if conn.IsValid() {
		t.Fatal("genuine leader change did not invalidate old-leader pooled connection")
	}
}

// Voluntary handover role events (step_down, state leaving LEADER, transfer_end
// with leadership_left) wake queryNodeLeader promptly so stale-leader detection
// does not wait for the 500ms polling interval (GWKS-931).
func TestRoleTrackerWakesLeaderQueryOnTransferAndStepDown(t *testing.T) {
	for _, tc := range []struct {
		name   string
		record string
	}{
		{"step_down", at(100) + " event=step_down reason=higher_term term=2 new_term=3 from=2"},
		{"state_left_leader", at(100) + " event=state old=LEADER new=FOLLOWER term=2 id=1 address=a"},
		{"transfer_end_left", at(100) + " event=transfer_end to=2 result=leadership_left term=2 after_ms=120"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tracker, l := trackedLeadership(t)
			tracker.record(at(10) + " event=state old=FOLLOWER new=LEADER term=2 id=1 address=a")
			// Drain any prior wake signal.
			select {
			case <-l.queryWake():
			default:
			}
			tracker.record(tc.record)
			select {
			case <-l.queryWake():
			default:
				t.Fatalf("role event %q did not wake local leader query", tc.name)
			}
		})
	}
}

// During and immediately after a voluntary transfer-leader handover on a real
// 3-member cluster, neither the old leader nor the newly elected leader may
// stall writers behind a stale BEGIN / writer admission queue for 5–7 s
// (GWKS-931, card E4t).
func TestVoluntaryTransferLeaderDoesNotStallWritersOnOldOrNewLeader(t *testing.T) {
	requireDatabaseHelper(t)
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()

	trust, policy, fixtures := authorizedDatabaseFixtures(t, 3)
	dbs := make([]*Database, 3)
	for i := range fixtures {
		fixtures[i].config.StorageTier = storagetier.Standard
		if i > 0 {
			fixtures[i].config.Seeds = []string{fixtures[0].config.Address}
		}
		if err := identity.PublishTransportPolicy(fixtures[i].policyPath, 0, policy); err != nil {
			t.Fatal(err)
		}
		dbs[i] = openAuthorizedFixture(t, ctx, trust, fixtures[i])
	}
	conversionWait(t, ctx, "all 3 members are voters", func() bool {
		members, err := dbs[0].Members(ctx)
		if err != nil || len(members) != 3 {
			return false
		}
		for _, m := range members {
			if m.Role != "voter" {
				return false
			}
		}
		return true
	})

	// Identify the initial leader and target follower for transfer-leader.
	var oldIdx, targetIdx int
	conversionWait(t, ctx, "initial leader elected", func() bool {
		l, err := dbs[0].Leader(ctx)
		if err != nil || l.ID == 0 {
			return false
		}
		oldIdx, targetIdx = -1, -1
		for i, db := range dbs {
			if db.ID == l.ID {
				oldIdx = i
			} else if targetIdx < 0 {
				targetIdx = i
			}
		}
		return oldIdx >= 0 && targetIdx >= 0
	})
	oldLeader := dbs[oldIdx]
	newLeader := dbs[targetIdx]

	// Create table and warm pooled writer connections on BOTH oldLeader and
	// newLeader so both pools hold live idle connections pointing at oldLeader
	// right before transfer-leader (the exact precondition of GWKS-931).
	if _, err := oldLeader.SQL.ExecContext(ctx, "CREATE TABLE IF NOT EXISTS handover_writes (id INTEGER PRIMARY KEY AUTOINCREMENT, member TEXT, seq INTEGER)"); err != nil {
		t.Fatalf("create table: %v", err)
	}
	warmWrite := func(db *Database, label string, seq int) error {
		wctx := rpccontext.WithAdmissionWait(ctx, rpccontext.AdmissionWaitBudget)
		tx, releaseConn, err := BeginBoundedWriterTransaction(wctx, db.SQL, nil)
		if err != nil {
			return err
		}
		defer func() {
			if releaseConn != nil {
				releaseConn()
			}
		}()
		if _, err := tx.ExecContext(wctx, "INSERT INTO handover_writes(member, seq) VALUES (?, ?)", label, seq); err != nil {
			_ = tx.Rollback()
			return err
		}
		return tx.Commit()
	}
	if err := warmWrite(oldLeader, "warm-old", 1); err != nil {
		t.Fatalf("warm write on old leader: %v", err)
	}
	if err := warmWrite(newLeader, "warm-new", 1); err != nil {
		t.Fatalf("warm write on target follower: %v", err)
	}
	conversionWait(t, ctx, "both members observe initial leader", func() bool {
		return oldLeader.NodeLeader().LeaderID == oldLeader.ID && newLeader.NodeLeader().LeaderID == oldLeader.ID
	})

	// Run concurrent writers on BOTH oldLeader and newLeader across the
	// voluntary transfer-leader handover, recording the worst single-write
	// latency on each member.
	stopWriters := make(chan struct{})
	var maxOldNS, maxNewNS atomic.Int64
	var wg sync.WaitGroup
	runWriters := func(db *Database, label string, maxNS *atomic.Int64) {
		for worker := range 4 {
			wg.Add(1)
			go func(w int) {
				defer wg.Done()
				seq := 0
				for {
					select {
					case <-stopWriters:
						return
					default:
					}
					seq++
					started := time.Now()
					_ = warmWrite(db, fmt.Sprintf("%s-%d", label, w), seq)
					dur := time.Since(started).Nanoseconds()
					for {
						prev := maxNS.Load()
						if dur <= prev || maxNS.CompareAndSwap(prev, dur) {
							break
						}
					}
					time.Sleep(5 * time.Millisecond)
				}
			}(worker)
		}
	}
	runWriters(oldLeader, "old", &maxOldNS)
	runWriters(newLeader, "new", &maxNewNS)

	// Let writers get in flight, then perform voluntary transfer-leader.
	time.Sleep(40 * time.Millisecond)
	transferStart := time.Now()
	if err := oldLeader.Transfer(ctx, newLeader.ID); err != nil {
		close(stopWriters)
		wg.Wait()
		t.Fatalf("Transfer(%d -> %d): %v", oldLeader.ID, newLeader.ID, err)
	}
	transferTook := time.Since(transferStart)
	t.Logf("voluntary transfer completed in %s", transferTook.Round(time.Millisecond))

	// Wait until both members observe the new leader, then stop load and verify
	// immediate post-handover writes on BOTH oldLeader and newLeader succeed fast.
	conversionWait(t, ctx, "both members observe new leader after transfer", func() bool {
		return oldLeader.NodeLeader().LeaderID == newLeader.ID && newLeader.NodeLeader().LeaderID == newLeader.ID
	})
	time.Sleep(100 * time.Millisecond)
	close(stopWriters)
	wg.Wait()

	maxOld := time.Duration(maxOldNS.Load())
	maxNew := time.Duration(maxNewNS.Load())
	t.Logf("max write latency across handover: oldLeader=%s newLeader=%s", maxOld.Round(time.Millisecond), maxNew.Round(time.Millisecond))
	// Writers must never stall for 5–7s behind a stale BEGIN / writer admission queue.
	const maxAllowedDuringHandover = 3 * time.Second
	if maxOld > maxAllowedDuringHandover {
		t.Fatalf("old leader write stalled %s across voluntary handover (limit %s)", maxOld, maxAllowedDuringHandover)
	}
	if maxNew > maxAllowedDuringHandover {
		t.Fatalf("new leader write stalled %s across voluntary handover (limit %s)", maxNew, maxAllowedDuringHandover)
	}

	// Post-handover writes on BOTH oldLeader and newLeader must commit quickly.
	for _, tc := range []struct {
		name string
		db   *Database
	}{
		{"old_leader", oldLeader},
		{"new_leader", newLeader},
	} {
		started := time.Now()
		if err := warmWrite(tc.db, "post-"+tc.name, 999); err != nil {
			t.Fatalf("post-handover write on %s failed: %v", tc.name, err)
		}
		if took := time.Since(started); took > time.Second {
			t.Fatalf("post-handover write on %s took %s, want < 1s", tc.name, took)
		}
	}
}
