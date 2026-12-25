package cluster

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/messages"
)

// handoverNode is a database node for the handover tests: three voters, led
// by self until a transfer it accepts. Each call can be made to fail.
type handoverNode struct {
	mu                                sync.Mutex
	leader                            uint64
	votersErr, leaderErr, transferErr error
	transfers                         []uint64
}

func (n *handoverNode) node(self uint64) HandoverNode {
	return HandoverNode{
		Self: self,
		Leader: func(context.Context) (uint64, error) {
			n.mu.Lock()
			defer n.mu.Unlock()
			return n.leader, n.leaderErr
		},
		Voters: func(context.Context) ([]uint64, error) {
			n.mu.Lock()
			defer n.mu.Unlock()
			if n.votersErr != nil {
				return nil, n.votersErr
			}
			return []uint64{3, 1, 2}, nil
		},
		Transfer: func(_ context.Context, id uint64) error {
			n.mu.Lock()
			defer n.mu.Unlock()
			if n.transferErr != nil {
				return n.transferErr
			}
			n.transfers = append(n.transfers, id)
			n.leader = id
			return nil
		},
	}
}

func (n *handoverNode) handedTo() []uint64 {
	n.mu.Lock()
	defer n.mu.Unlock()
	return append([]uint64(nil), n.transfers...)
}

type handoverClock struct {
	mu sync.Mutex
	at time.Time
}

func (c *handoverClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.at
}

func (c *handoverClock) advance(d time.Duration) {
	c.mu.Lock()
	c.at = c.at.Add(d)
	c.mu.Unlock()
}

type handoverLogs struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *handoverLogs) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *handoverLogs) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

func newTestHandover(t *testing.T, node HandoverNode, ask func(context.Context, uint64) (PeerStalls, error)) (*stallHandover, *handoverClock, *handoverLogs) {
	t.Helper()
	clock := &handoverClock{at: time.Date(2026, 12, 8, 9, 0, 0, 0, time.UTC)}
	logs := &handoverLogs{}
	h := newStallHandover(t.Context(), node, ask, &leadershipHandovers{}, clock.now,
		func() *slog.Logger { return slog.New(slog.NewTextHandler(logs, nil)) })
	t.Cleanup(h.stop)
	return h, clock, logs
}

var leaderStall = StallPastElection{LogWrite: 3 * time.Second, LoopLate: 40 * time.Millisecond, ElectionTimeout: 2400 * time.Millisecond}

// The target is the first voting member whose own record is clean; a member
// that stalled past the election timeout within the interval, one that does
// not answer in time, and one whose program does not know the question are
// passed over, and so is this member and every member that does not vote.
func TestStallHandoverPicksAVotingMemberWithACleanRecord(t *testing.T) {
	for _, tc := range []struct {
		name    string
		answers map[uint64]func(context.Context) (PeerStalls, error)
		want    []uint64
		members string
	}{
		{
			name: "the first clean member",
			answers: map[uint64]func(context.Context) (PeerStalls, error){
				2: func(context.Context) (PeerStalls, error) { return PeerStalls{}, nil },
				3: func(context.Context) (PeerStalls, error) { return PeerStalls{}, nil },
			},
			want: []uint64{2}, members: `members="2=clean,3=clean"`,
		},
		{
			name: "a member that stalled within the interval is passed over",
			answers: map[uint64]func(context.Context) (PeerStalls, error){
				2: func(context.Context) (PeerStalls, error) {
					return PeerStalls{Stalled: true, Since: 4 * time.Minute}, nil
				},
				3: func(context.Context) (PeerStalls, error) {
					return PeerStalls{Stalled: true, Since: LeadershipHandoverInterval}, nil
				},
			},
			want: []uint64{3}, members: `members="2=stalled,3=clean"`,
		},
		{
			name: "no answer in time, and a program that does not know the question",
			answers: map[uint64]func(context.Context) (PeerStalls, error){
				2: func(ctx context.Context) (PeerStalls, error) { <-ctx.Done(); return PeerStalls{}, ctx.Err() },
				3: func(context.Context) (PeerStalls, error) { return PeerStalls{}, ErrStallsQuestionUnknown },
			},
			members: `members="2=no_answer,3=question_unknown"`,
		},
		{
			name: "a member whose answer is an error is not clean",
			answers: map[uint64]func(context.Context) (PeerStalls, error){
				2: func(context.Context) (PeerStalls, error) { return PeerStalls{}, errors.New("member 2 answered 503") },
				3: func(context.Context) (PeerStalls, error) { return PeerStalls{}, nil },
			},
			want: []uint64{3}, members: `members="2=no_answer,3=clean"`,
		},
		{
			name: "both stalled",
			answers: map[uint64]func(context.Context) (PeerStalls, error){
				2: func(context.Context) (PeerStalls, error) { return PeerStalls{Stalled: true}, nil },
				3: func(context.Context) (PeerStalls, error) { return PeerStalls{Stalled: true, Since: time.Minute}, nil },
			},
			members: `members="2=stalled,3=stalled"`,
		},
		{
			name: "stalled peer and freshly started unobserved peer keep leadership",
			answers: map[uint64]func(context.Context) (PeerStalls, error){
				2: func(context.Context) (PeerStalls, error) {
					return PeerStalls{Stalled: true, Since: 20 * time.Second}, nil
				},
				3: func(context.Context) (PeerStalls, error) { return PeerStalls{Unobserved: true}, nil },
			},
			members: `members="2=stalled,3=unobserved"`,
		},
		{
			name: "unobserved peer is passed over for an observed clean peer",
			answers: map[uint64]func(context.Context) (PeerStalls, error){
				2: func(context.Context) (PeerStalls, error) { return PeerStalls{Unobserved: true}, nil },
				3: func(context.Context) (PeerStalls, error) { return PeerStalls{}, nil },
			},
			want: []uint64{3}, members: `members="2=unobserved,3=clean"`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake := &handoverNode{leader: 1}
			var asked sync.Map
			h, _, logs := newTestHandover(t, fake.node(1), func(ctx context.Context, id uint64) (PeerStalls, error) {
				asked.Store(id, true)
				answer, ok := tc.answers[id]
				if !ok {
					t.Errorf("asked member %d, which does not vote or is this one", id)
					return PeerStalls{}, errors.New("not a voter")
				}
				return answer(ctx)
			})
			handed := h.attempt(t.Context(), leaderStall)
			if got := fake.handedTo(); handed != (len(tc.want) > 0) || !equalIDs(got, tc.want) {
				t.Fatalf("handed=%v to %v, want %v\n%s", handed, got, tc.want, logs)
			}
			if !strings.Contains(logs.String(), tc.members) || !strings.Contains(logs.String(), "log_write_max_ms=3000") {
				t.Fatalf("log does not judge the members as %q:\n%s", tc.members, logs)
			}
			line := "code=" + messages.ErrorClusterLeadershipHandedOverAfterStall + " member=1 leader="
			if len(tc.want) > 0 {
				line += strconv.FormatUint(tc.want[0], 10) + " stall_ms=3000"
			} else {
				line = "code=" + messages.ErrorClusterLeadershipKeptAfterStall + " reason=no_clean_member member=1 stall_ms=3000"
			}
			if !strings.Contains(logs.String(), line) || !strings.Contains(logs.String(), "election_timeout_ms=") {
				t.Fatalf("log has no line %q:\n%s", line, logs)
			}
		})
	}
}

// Every failure of the node keeps the leadership, says so, and does not count
// as a handover: the next record tries again at once.
func TestStallHandoverKeepsTheLeadershipWhenTheNodeFails(t *testing.T) {
	clean := func(context.Context, uint64) (PeerStalls, error) { return PeerStalls{}, nil }
	for _, tc := range []struct {
		name   string
		break_ func(*handoverNode)
		log    string
	}{
		{"the voters cannot be listed", func(n *handoverNode) { n.votersErr = errors.New("leader connection reset") }, "code=" + messages.ErrorClusterLeadershipKeptAfterStall + " reason=node_unreachable"},
		{"who leads cannot be read", func(n *handoverNode) { n.leaderErr = errors.New("leader connection reset") }, "code=" + messages.ErrorClusterLeadershipKeptAfterStall + " reason=node_unreachable"},
		{"the leadership moved meanwhile", func(n *handoverNode) { n.leader = 3 }, "code=" + messages.ErrorClusterLeadershipKeptAfterStall + " reason=not_leader member=1"},
		{"the transfer is refused", func(n *handoverNode) { n.transferErr = errors.New("a leadership change is in progress") }, "code=" + messages.ErrorClusterLeadershipStallHandoverRefused + " member=1 target=2"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake := &handoverNode{leader: 1}
			tc.break_(fake)
			h, _, logs := newTestHandover(t, fake.node(1), clean)
			h.stalled(leaderStall)
			h.runs.Wait()
			if got := fake.handedTo(); len(got) != 0 {
				t.Fatalf("handed over to %v", got)
			}
			if !strings.Contains(logs.String(), tc.log) {
				t.Fatalf("log does not say %q:\n%s", tc.log, logs)
			}
			// Repaired, the next record hands over without waiting out
			// the interval.
			fake.mu.Lock()
			fake.leader, fake.votersErr, fake.leaderErr, fake.transferErr = 1, nil, nil, nil
			fake.mu.Unlock()
			h.stalled(leaderStall)
			h.runs.Wait()
			if got := fake.handedTo(); !equalIDs(got, []uint64{2}) {
				t.Fatalf("after the failure: handed to %v\n%s", got, logs)
			}
		})
	}
}

// Two handovers this member starts are at least the interval apart, and one
// runs at a time.
func TestStallHandoverWaitsOutTheIntervalAfterAHandover(t *testing.T) {
	fake := &handoverNode{leader: 1}
	release := make(chan struct{})
	var calls sync.WaitGroup
	calls.Add(1)
	var once sync.Once
	h, clock, logs := newTestHandover(t, fake.node(1), func(ctx context.Context, id uint64) (PeerStalls, error) {
		if id == 2 {
			once.Do(calls.Done)
			select {
			case <-release:
			case <-ctx.Done():
			}
		}
		return PeerStalls{}, nil
	})
	h.stalled(leaderStall)
	calls.Wait()
	// A record while the attempt runs starts no second one.
	h.stalled(leaderStall)
	close(release)
	h.runs.Wait()
	if got := fake.handedTo(); !equalIDs(got, []uint64{2}) {
		t.Fatalf("handed to %v", got)
	}
	// Leading again within the interval, it keeps the leadership.
	fake.mu.Lock()
	fake.leader = 1
	fake.mu.Unlock()
	clock.advance(LeadershipHandoverInterval - time.Second)
	h.stalled(leaderStall)
	h.runs.Wait()
	if got := fake.handedTo(); len(got) != 1 {
		t.Fatalf("handed over again within the interval: %v", got)
	}
	if !strings.Contains(logs.String(), "code="+messages.ErrorClusterLeadershipKeptAfterStall+" reason=handed_over_recently member=1") || !strings.Contains(logs.String(), "retry_after_ms=1000") {
		t.Fatalf("the interval is not logged:\n%s", logs)
	}
	clock.advance(time.Second)
	h.stalled(leaderStall)
	h.runs.Wait()
	if got := fake.handedTo(); !equalIDs(got, []uint64{2, 2}) {
		t.Fatalf("after the interval: handed to %v", got)
	}
}

// A stopped handover starts nothing, and the stop waits for the attempt
// under way, which ends with the stop.
func TestStallHandoverStopWaitsForTheAttempt(t *testing.T) {
	fake := &handoverNode{leader: 1}
	asked := make(chan struct{})
	h, _, _ := newTestHandover(t, fake.node(1), func(ask context.Context, id uint64) (PeerStalls, error) {
		if id == 2 {
			close(asked)
		}
		<-ask.Done()
		return PeerStalls{}, ask.Err()
	})
	stop := h.stop
	h.stalled(leaderStall)
	<-asked
	done := make(chan struct{})
	go func() { stop(); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the stop did not end the attempt")
	}
	h.stalled(leaderStall)
	h.runs.Wait()
	if got := fake.handedTo(); len(got) != 0 {
		t.Fatalf("handed over to %v", got)
	}
}

// The window hands on a counted record past the election timeout only while
// the member leads, and remembers when it last counted one whoever led.
func TestStorageStallsHandALeadersStallPastTheElectionTimeout(t *testing.T) {
	s, clock, _ := newTestStalls(t)
	var got []StallPastElection
	stop := s.watchLeaderStalls(func(p StallPastElection) { got = append(got, p) })
	if _, ok := s.sincePastElection(); ok {
		t.Fatal("a new window has a stall past the election timeout")
	}
	// Past the tier's rule (÷ 1.25) but not the election timeout: no.
	s.observeAs(healthRecord("election_timeout_ms=750 log_write_max_ms=700 loop_late_max_ms=3"), time.Time{}, true)
	// Past it, not leading: remembered, not handed on.
	s.observeAs(healthRecord("election_timeout_ms=750 log_write_max_ms=3 loop_late_max_ms=900"), time.Time{}, false)
	if since, ok := s.sincePastElection(); !ok || since != 0 || len(got) != 0 {
		t.Fatalf("since=%s ok=%v handed=%v", since, ok, got)
	}
	clock.advance(2 * time.Minute)
	if since, ok := s.sincePastElection(); !ok || since != 2*time.Minute {
		t.Fatalf("since=%s ok=%v", since, ok)
	}
	// Leading: handed on.
	s.observeAs(healthRecord("election_timeout_ms=750 log_write_max_ms=1900 loop_late_max_ms=3"), time.Time{}, true)
	want := StallPastElection{LogWrite: 1900 * time.Millisecond, LoopLate: 3 * time.Millisecond, ElectionTimeout: 750 * time.Millisecond}
	if len(got) != 1 || got[0] != want {
		t.Fatalf("handed %v, want %v", got, want)
	}
	// A start's own record is neither counted nor handed on.
	clock.advance(time.Minute)
	s.observeAs(healthRecord("election_timeout_ms=750 log_write_max_ms=1900"), clock.now().Add(-time.Second), true)
	if since, _ := s.sincePastElection(); since != time.Minute || len(got) != 1 {
		t.Fatalf("a start's record counted: since=%s handed=%v", since, got)
	}
	stop()
	s.observeAs(healthRecord("election_timeout_ms=750 log_write_max_ms=1900"), time.Time{}, true)
	if len(got) != 1 {
		t.Fatalf("handed after the stop: %v", got)
	}
	// The stop of a replaced receiver leaves the later one in place.
	var later int
	first := s.watchLeaderStalls(func(StallPastElection) { t.Error("the replaced receiver got a record") })
	s.watchLeaderStalls(func(StallPastElection) { later++ })
	first()
	s.observeAs(healthRecord("election_timeout_ms=750 log_write_max_ms=1900"), time.Time{}, true)
	if later != 1 {
		t.Fatalf("the later receiver got %d records", later)
	}
}

// The tracker says the member leads from its own role records: from the state
// record that makes it leader until one that ends it.
func TestRoleTrackerHandsOnStallsOnlyWhileItsMemberLeads(t *testing.T) {
	s, _, _ := newTestStalls(t)
	var got int
	s.watchLeaderStalls(func(StallPastElection) { got++ })
	tracker := newRoleTracker(func() *slog.Logger { return slog.New(slog.NewTextHandler(&bytes.Buffer{}, nil)) })
	tracker.stalls = s
	health := "at=1 event=health trigger=interval election_timeout_ms=750 log_write_max_ms=1900"
	for _, step := range []struct {
		record string
		want   int
	}{
		{"at=1 event=state old=UNAVAILABLE new=FOLLOWER term=3 id=2 address=b:9001", 0},
		{"at=2 event=following leader=1 leader_address=a:9001 term=3", 0},
		{health, 0},
		{"at=3 event=state old=FOLLOWER new=CANDIDATE term=3 id=2 address=b:9001", 0},
		{"at=4 event=state old=CANDIDATE new=LEADER term=4 id=2 address=b:9001", 0},
		{health, 1},
		{"at=5 event=state old=LEADER new=FOLLOWER term=5 id=2 address=b:9001", 1},
		{health, 1},
	} {
		tracker.record(step.record)
		if got != step.want {
			t.Fatalf("after %q: handed %d records, want %d", step.record, got, step.want)
		}
	}
}

func equalIDs(a, b []uint64) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// The node lists only the members that vote, and its leader and transfer are
// the database's own.
func TestDatabaseHandoverNodeListsTheVoters(t *testing.T) {
	var transferred uint64
	d := &Database{ID: 1,
		members: func(context.Context) ([]Member, error) {
			return []Member{{ID: 1, Role: "voter"}, {ID: 2, Role: "stand-by"}, {ID: 3, Role: "voter"}, {ID: 4, Role: "spare"}}, nil
		},
		leader:   func(context.Context) (Member, error) { return Member{ID: 3, Role: "voter"}, nil },
		transfer: func(_ context.Context, id uint64) error { transferred = id; return nil },
	}
	node := d.HandoverNode()
	voters, err := node.Voters(t.Context())
	if err != nil || !equalIDs(voters, []uint64{1, 3}) {
		t.Fatalf("voters %v err=%v", voters, err)
	}
	if leader, err := node.Leader(t.Context()); err != nil || leader != 3 || node.Self != 1 {
		t.Fatalf("leader %d self %d err=%v", leader, node.Self, err)
	}
	if err := node.Transfer(t.Context(), 3); err != nil || transferred != 3 {
		t.Fatalf("transfer: %d err=%v", transferred, err)
	}
	d.members = func(context.Context) ([]Member, error) { return nil, errors.New("no leader") }
	if _, err := node.Voters(t.Context()); err == nil {
		t.Fatal("a failed listing listed voters")
	}
}
