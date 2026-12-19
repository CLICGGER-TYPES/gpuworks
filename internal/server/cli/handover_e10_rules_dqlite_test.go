//go:build linux && dqlite && hamatrix

package cli

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func writeMemberLog(m *clusterServeMember, line string) error {
	f, err := os.OpenFile(m.log, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.WriteString(line); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}

func appendMemberLog(t *testing.T, m *clusterServeMember, line string) {
	t.Helper()
	if err := writeMemberLog(m, line); err != nil {
		t.Fatal(err)
	}
}

func leaderChangedLine(at time.Time, oldLeader, newLeader, self uint64, leads bool) string {
	return fmt.Sprintf("time=%s level=INFO msg=\"cluster database leader changed\" old_leader=%d new_leader=%d term=2 this_member=%d leads=%t\n",
		at.Format(time.RFC3339Nano), oldLeader, newLeader, self, leads)
}

func termStartedLine(at time.Time) string {
	return fmt.Sprintf("time=%s level=INFO msg=\"starting controller on local database leader\"\n", at.Format(time.RFC3339Nano))
}

func termStoppedLine(at time.Time) string {
	return fmt.Sprintf("time=%s level=INFO msg=\"stopping controller after local scheduling role lost\"\n", at.Format(time.RFC3339Nano))
}

func newFakeThreeMemberCluster(t *testing.T, began time.Time) (*handoverCluster, [3]*fakeMember) {
	t.Helper()
	nop := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	names := [3]string{"seed", "second", "third"}
	var members [3]*fakeMember
	for i, name := range names {
		m := newFakeMember(t, name, nop)
		m.log = filepath.Join(t.TempDir(), name+".log")
		m.began = began
		members[i] = m
	}
	return fakeCluster(members[0], members[1], members[2]), members
}

// TestHandoverLeadershipOtherThanWaitsPastStalePreHandoverLogs verifies that
// after E10's lead step answers, leadershipOtherThan does not accept stale
// pre-handover log lines naming the old leader and waits until all members
// agree on the new leader, the new leader's term has started, and the old
// leader's term has stopped (GWKS-1065).
func TestHandoverLeadershipOtherThanWaitsPastStalePreHandoverLogs(t *testing.T) {
	began := time.Now().UTC().Add(-time.Minute)
	c, members := newFakeThreeMemberCluster(t, began)
	seed, second, third := members[0].clusterServeMember, members[1].clusterServeMember, members[2].clusterServeMember

	// Pre-handover state: every member's log says third (id 3) leads and third
	// runs the only term. This is the exact stale state visible immediately
	// after `lead` returns from the database layer.
	t0 := began.Add(5 * time.Second)
	appendMemberLog(t, seed, leaderChangedLine(t0, 0, 3, 1, false))
	appendMemberLog(t, second, leaderChangedLine(t0, 0, 3, 2, false))
	appendMemberLog(t, third, leaderChangedLine(t0, 0, 3, 3, true))
	appendMemberLog(t, third, termStartedLine(t0.Add(10*time.Millisecond)))

	if got := c.settledLeader(nil); got != third {
		t.Fatalf("pre-handover settledLeader = %v, want third", got)
	}

	// Simulate asynchronous log arrival after `lead` on seed:
	// 1) seed logs leader change and starts its term (overlap with third's log),
	// 2) third logs leader change and stops its term,
	// 3) second logs leader change.
	writeErr := make(chan error, 1)
	go func() {
		steps := []struct {
			delay time.Duration
			m     *clusterServeMember
			make  func(time.Time) []string
		}{
			{150 * time.Millisecond, seed, func(at time.Time) []string {
				return []string{leaderChangedLine(at, 3, 1, 1, true), termStartedLine(at.Add(10 * time.Millisecond))}
			}},
			{150 * time.Millisecond, third, func(at time.Time) []string {
				return []string{leaderChangedLine(at, 3, 1, 3, false), termStoppedLine(at.Add(10 * time.Millisecond))}
			}},
			{150 * time.Millisecond, second, func(at time.Time) []string {
				return []string{leaderChangedLine(at, 3, 1, 2, false)}
			}},
		}
		for _, step := range steps {
			time.Sleep(step.delay)
			at := time.Now().UTC()
			for _, line := range step.make(at) {
				if err := writeMemberLog(step.m, line); err != nil {
					writeErr <- err
					return
				}
			}
		}
		writeErr <- nil
	}()

	next := c.leadershipOtherThan(t, nil, third, 5*time.Second)
	if err := <-writeErr; err != nil {
		t.Fatal(err)
	}
	if next != seed {
		t.Fatalf("leadershipOtherThan returned %s, want seed", next.name)
	}
	if third.termNow() {
		t.Fatal("third still runs a term when leadershipOtherThan returned")
	}
	if !seed.termNow() {
		t.Fatal("seed does not run a term when leadershipOtherThan returned")
	}
}

// TestHandoverSettledLeaderRequiresFullConvergence ensures settledLeader stays
// nil while members disagree or while two terms overlap, and does not return
// a leader other than previous while previous still leads.
func TestHandoverSettledLeaderRequiresFullConvergence(t *testing.T) {
	began := time.Now().UTC().Add(-time.Minute)
	c, members := newFakeThreeMemberCluster(t, began)
	seed, second, third := members[0].clusterServeMember, members[1].clusterServeMember, members[2].clusterServeMember

	t0 := began.Add(5 * time.Second)
	appendMemberLog(t, seed, leaderChangedLine(t0, 0, 3, 1, false))
	appendMemberLog(t, second, leaderChangedLine(t0, 0, 3, 2, false))
	appendMemberLog(t, third, leaderChangedLine(t0, 0, 3, 3, true))
	appendMemberLog(t, third, termStartedLine(t0.Add(10*time.Millisecond)))

	// Partial handover: seed logs itself as leader and starts its term while
	// third's term has not stopped yet -> not settled.
	t1 := t0.Add(5 * time.Second)
	appendMemberLog(t, seed, leaderChangedLine(t1, 3, 1, 1, true))
	appendMemberLog(t, seed, termStartedLine(t1.Add(10*time.Millisecond)))
	if got := c.settledLeader(nil); got != nil {
		t.Fatalf("settledLeader during split/overlap = %s, want nil", got.name)
	}

	// All members name seed, but third has not stopped its term yet -> not settled.
	t2 := t1.Add(time.Second)
	appendMemberLog(t, second, leaderChangedLine(t2, 3, 1, 2, false))
	appendMemberLog(t, third, leaderChangedLine(t2, 3, 1, 3, false))
	if got := c.settledLeader(nil); got != nil {
		t.Fatalf("settledLeader with two terms running = %s, want nil", got.name)
	}

	// Once third stops its term, leadership settles on seed.
	appendMemberLog(t, third, termStoppedLine(t2.Add(10*time.Millisecond)))
	if got := c.settledLeader(nil); got != seed {
		t.Fatalf("settledLeader after convergence = %v, want seed", got)
	}
}
