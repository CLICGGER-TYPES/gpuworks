//go:build linux && dqlite

package app

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"sync"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/store"
)

type leadershipLossTracker struct {
	mu           sync.Mutex
	running      bool
	starts       int
	acquisitions int
	losses       []error
	notify       chan struct{}
}

func newLeadershipLossTracker() *leadershipLossTracker {
	return &leadershipLossTracker{notify: make(chan struct{})}
}

func (tr *leadershipLossTracker) signalLocked() {
	close(tr.notify)
	tr.notify = make(chan struct{})
}

func (tr *leadershipLossTracker) recordStart() {
	tr.mu.Lock()
	tr.running = true
	tr.starts++
	tr.signalLocked()
	tr.mu.Unlock()
}

func (tr *leadershipLossTracker) recordStop() {
	tr.mu.Lock()
	tr.running = false
	tr.signalLocked()
	tr.mu.Unlock()
}

func (tr *leadershipLossTracker) recordAcquisition() {
	tr.mu.Lock()
	tr.acquisitions++
	tr.signalLocked()
	tr.mu.Unlock()
}

func (tr *leadershipLossTracker) recordLoss(err error) {
	tr.mu.Lock()
	tr.losses = append(tr.losses, err)
	tr.signalLocked()
	tr.mu.Unlock()
}

func (tr *leadershipLossTracker) snapshot() (running bool, starts, acquisitions, losses int) {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	return tr.running, tr.starts, tr.acquisitions, len(tr.losses)
}

func (tr *leadershipLossTracker) wait(t *testing.T, what string, bound time.Duration, ready func() bool) {
	t.Helper()
	timer := time.NewTimer(bound)
	defer timer.Stop()
	for {
		tr.mu.Lock()
		if ready() {
			tr.mu.Unlock()
			return
		}
		ch := tr.notify
		tr.mu.Unlock()
		select {
		case <-ch:
		case <-timer.C:
			t.Fatalf("%s did not happen within %s", what, bound)
		}
	}
}

// A controller that loses the database leadership to another member records
// the loss and returns, on three real voters: the member's local-only
// scheduling pool cannot reach the database while another member leads, and
// the loss used to wait on it until this member led again (19 s to 47 min in a
// soak). When this member leads again its controller starts at once and the
// scheduling generation advances once per new leadership acquisition.
func TestControllerLeadershipLossToAnotherMemberReturnsOnRealVoters(t *testing.T) {
	f := newCandidateGrantFixture(t)
	ctx, cancel := context.WithTimeout(t.Context(), 120*time.Second)
	defer cancel()
	leader := -1
	for i, db := range f.databases {
		l, err := db.Leader(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if l.ID == db.ID {
			leader = i
		}
	}
	if leader < 0 {
		t.Fatal("no member leads the database")
	}
	other := (leader + 1) % len(f.databases)
	st := f.stores[leader]

	tracker := newLeadershipLossTracker()
	supervised, stop := context.WithCancel(ctx)
	defer stop()
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		// Match runLeaderController's role handling and observation error
		// tolerance (leaderFreshness) so transient dqlite RPC errors under load
		// do not cause spurious loss/reacquire generation advances, while an
		// explicit remote-leader answer (false, nil) still ends the term at once
		// (GWKS-1118).
		superviseTerms(supervised, false, st.LocalSchedulingLeader, func(run context.Context) {
			tracker.recordStart()
			defer tracker.recordStop()
			<-run.Done()
		}, slog.New(slog.NewTextHandler(io.Discard, nil)), termTiming{
			interval:    100 * time.Millisecond,
			observation: 2 * time.Second,
			tolerance:   leaderFreshness,
		}, func(lead bool) error {
			if lead {
				err := st.BeginSchedulingLeadership(supervised)
				if err == nil {
					tracker.recordAcquisition()
				}
				return err
			}
			err := st.NoteSchedulingLeadership(supervised, false)
			tracker.recordLoss(err)
			return err
		}, nil, nil)
	}()
	defer func() { stop(); <-stopped }()

	tracker.wait(t, "the controller starting on the leader", 10*time.Second, func() bool {
		return tracker.starts >= 1
	})
	_, _, acqAtBefore, lossesAtBefore := tracker.snapshot()
	before, err := st.SchedulingGeneration(ctx)
	if err != nil {
		t.Fatal(err)
	}

	// handTo has member to take the leadership, as the product hands it over,
	// asking again until it leads and every member names it: on a loaded
	// machine a single transfer can fail while a member catches up, or an
	// election can briefly move leadership between polls.
	handTo := func(to int) {
		t.Helper()
		var lastErr error
		for {
			if err := store.TakeDatabaseLeadership(ctx, f.databases[to]); err != nil {
				lastErr = err
			} else {
				allAgreed := true
				for _, db := range f.databases {
					probeCtx, probeCancel := context.WithTimeout(ctx, 5*time.Second)
					l, err := db.Leader(probeCtx)
					probeCancel()
					if err != nil {
						lastErr = err
						allAgreed = false
						break
					}
					if l.ID != f.databases[to].ID {
						lastErr = fmt.Errorf("member %d saw leader %d, want %d", db.ID, l.ID, f.databases[to].ID)
						allAgreed = false
						break
					}
				}
				if allAgreed {
					return
				}
			}
			select {
			case <-ctx.Done():
				t.Fatalf("the handover to member %d: %v (last error: %v)", f.databases[to].ID, ctx.Err(), lastErr)
			case <-time.After(100 * time.Millisecond):
			}
		}
	}

	runningBeforeOther, _, _, lossesBeforeOther := tracker.snapshot()
	handTo(other)
	var lossErr error
	tracker.wait(t, "recording the leadership loss while another member led", 6*time.Second, func() bool {
		if tracker.running || len(tracker.losses) == 0 || len(tracker.losses) < tracker.starts {
			return false
		}
		if runningBeforeOther && len(tracker.losses) <= lossesBeforeOther {
			return false
		}
		lossErr = tracker.losses[len(tracker.losses)-1]
		return true
	})
	if lossErr != nil {
		t.Fatalf("recording the loss to another member: %v", lossErr)
	}
	if err := st.RejectStaleSchedulingGeneration(ctx); err == nil {
		t.Fatal("after the loss the former leader may still schedule")
	}

	// Read the cluster's current generation while other leads (before leader
	// regains it), so any legitimate extra Raft transitions that occurred under
	// load before this point are accounted for rather than masked.
	genWhileOtherLeads, err := f.stores[other].SchedulingGeneration(ctx)
	if err != nil {
		t.Fatal(err)
	}
	_, startsBeforeRegain, acqBeforeRegain, lossesBeforeRegain := tracker.snapshot()
	minWhileOther := before + uint64(acqBeforeRegain-acqAtBefore)
	maxWhileOther := minWhileOther + uint64(lossesBeforeRegain-lossesAtBefore)
	if genWhileOtherLeads < minWhileOther || genWhileOtherLeads > maxWhileOther {
		t.Fatalf("generation while other member led = %d, want in [%d, %d] (before=%d, acq_delta=%d, loss_delta=%d)",
			genWhileOtherLeads, minWhileOther, maxWhileOther, before, acqBeforeRegain-acqAtBefore, lossesBeforeRegain-lossesAtBefore)
	}

	handTo(leader)
	tracker.wait(t, "the controller starting again on the regained leader", 10*time.Second, func() bool {
		return tracker.starts > startsBeforeRegain
	})
	// Stop the supervisor before reading the final generation and counts so no
	// further role callback can race between the two reads. Canceling supervised
	// exits cleanly without invoking onRole(false).
	stop()
	<-stopped
	got, err := st.SchedulingGeneration(ctx)
	if err != nil {
		t.Fatal(err)
	}
	_, totalStarts, totalAcq, totalLosses := tracker.snapshot()
	regainedAcq := totalAcq - acqBeforeRegain
	extraLosses := totalLosses - lossesBeforeRegain
	minWant := genWhileOtherLeads + uint64(regainedAcq)
	maxWant := minWant + uint64(extraLosses)
	if regainedAcq < 1 || got < minWant || got > maxWant {
		t.Fatalf("generation after leading again = %d, want in [%d, %d] (before=%d, while_other_led=%d, regained_acquisitions=%d, extra_losses=%d, total_starts=%d, total_acquisitions=%d, total_losses=%d)",
			got, minWant, maxWant, before, genWhileOtherLeads, regainedAcq, extraLosses, totalStarts, totalAcq, totalLosses)
	}
	if got != before+1 {
		t.Logf("observed %d acquisitions and %d losses (before=%d, while_other_led=%d, after=%d, losses_before_regain=%d) during real-voter handovers",
			totalAcq, totalLosses, before, genWhileOtherLeads, got, lossesBeforeRegain)
	}
}
