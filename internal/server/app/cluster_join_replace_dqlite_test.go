//go:build linux && dqlite

package app_test

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/cluster"
	"gpuworks.ai/gpuworks/internal/testenv"
)

// readinessWatch polls members' readyz until stopped and keeps, per member,
// the longest time it answered anything but 200 without a break. It also
// records every change of a member's answer with its time, so that a
// failure can say which member stopped being ready, when, with which
// refusal, and for how long.
type readinessWatch struct {
	stop    context.CancelFunc
	done    chan struct{}
	mu      sync.Mutex
	longest map[string]time.Duration
	// refusals are the readyz refusal codes each member answered with.
	refusals map[string]map[string]int
	// changes are the members' readyz answers each time one changed.
	changes []readinessChange
	// ended is when end stopped the watch.
	ended time.Time
}

// readinessChange is a member's readyz answer from at until its next change:
// its status (0 when it did not answer) and its refusal code.
type readinessChange struct {
	member  string
	at      time.Time
	status  int
	refusal string
}

func (c readinessChange) String() string {
	return fmt.Sprintf("%s %s %d %s", c.at.Format("15:04:05.000"), c.member, c.status, c.refusal)
}

func watchReadiness(members ...*servedMember) *readinessWatch {
	ctx, cancel := context.WithCancel(context.Background())
	w := &readinessWatch{stop: cancel, done: make(chan struct{}), longest: map[string]time.Duration{}, refusals: map[string]map[string]int{}}
	go func() {
		defer close(w.done)
		since := map[string]time.Time{}
		last := map[string]readinessChange{}
		for ctx.Err() == nil {
			for _, m := range members {
				now := time.Now()
				status, refusal := readyAnswer(m)
				if ctx.Err() != nil {
					return
				}
				if previous, seen := last[m.name]; !seen || previous.status != status || previous.refusal != refusal {
					change := readinessChange{member: m.name, at: now, status: status, refusal: refusal}
					last[m.name] = change
					w.mu.Lock()
					w.changes = append(w.changes, change)
					w.mu.Unlock()
				}
				if refusal != "" {
					w.mu.Lock()
					if w.refusals[m.name] == nil {
						w.refusals[m.name] = map[string]int{}
					}
					w.refusals[m.name][refusal]++
					w.mu.Unlock()
				}
				if status == http.StatusOK {
					delete(since, m.name)
					continue
				}
				if since[m.name].IsZero() {
					since[m.name] = now
				}
				w.mu.Lock()
				w.longest[m.name] = max(w.longest[m.name], now.Sub(since[m.name]))
				w.mu.Unlock()
			}
			select {
			case <-ctx.Done():
			case <-time.After(250 * time.Millisecond):
			}
		}
	}()
	return w
}

// readyAnswer is m's readyz status and refusal code.
func readyAnswer(m *servedMember) (int, string) {
	response, err := (&http.Client{Timeout: 3 * time.Second}).Get(m.base() + "/api/v1/readyz")
	if err != nil {
		return 0, "no_answer"
	}
	response.Body.Close()
	return response.StatusCode, response.Header.Get(proto.RefusalHeader)
}

func (w *readinessWatch) end() map[string]time.Duration {
	w.stop()
	<-w.done
	w.mu.Lock()
	defer w.mu.Unlock()
	w.ended = time.Now()
	return w.longest
}

// history is, after end, every change the watch saw, in order, and the
// spells in which a member answered anything but 200: from the change that
// left 200 to the next change back, or to the end of the watch, with every
// answer the member gave in between.
func (w *readinessWatch) history() (changes []readinessChange, unready []string) {
	w.mu.Lock()
	changes, ended := slices.Clone(w.changes), w.ended
	w.mu.Unlock()
	from := map[string]readinessChange{}
	spell := func(start readinessChange, until time.Time) string {
		var answers []string
		for _, change := range changes {
			if change.member == start.member && !change.at.Before(start.at) && change.at.Before(until) {
				answers = append(answers, fmt.Sprintf("%d %s", change.status, change.refusal))
			}
		}
		return fmt.Sprintf("%s from %s for %s (%s)", start.member, start.at.Format("15:04:05.000"), until.Sub(start.at).Round(time.Millisecond), strings.Join(answers, ", "))
	}
	for _, change := range changes {
		start, out := from[change.member]
		switch {
		case change.status == http.StatusOK && out:
			unready = append(unready, spell(start, change.at))
			delete(from, change.member)
		case change.status != http.StatusOK && !out:
			from[change.member] = change
		}
	}
	for _, change := range changes {
		if start, out := from[change.member]; out && start == change {
			unready = append(unready, spell(start, ended))
		}
	}
	return changes, unready
}

func readinessLines(changes []readinessChange) string {
	lines := make([]string, len(changes))
	for i, change := range changes {
		lines[i] = change.String()
	}
	return strings.Join(lines, "\n")
}

// joinedMembers reads the membership through the join's own database node.
func joinedMembers(t *testing.T, db *cluster.Database) []cluster.Member {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	members, err := db.Members(ctx)
	if err != nil {
		t.Fatal(err)
	}
	return members
}

// GWKS-453: replacing a member by adding before removing has four members
// for a while. The fourth member's join waited for a voting role that the
// database does not give a fourth member and timed out. While it joined,
// the three serving members took the grown member list for a negative
// answer in their material replication and proofs, and all three stopped
// being ready at the same time. The join now completes with the fourth
// member as a spare beside three voters and its material in place, and no
// serving member stops being ready because a member joins: every readyz
// answer of the three during the join is 200.
//
//	GPUWORKS_DQLITE_BIN=<gpuworks-dqlite> GPUWORKS_TEST_STRICT=1 CGO_ENABLED=0 \
//	  go test -tags dqlite,nosqlite3 -count=1 -run '^TestAFourthMemberJoinsAsASpareWhileTheOthersKeepServing$' ./internal/server/app
func TestAFourthMemberJoinsAsASpareWhileTheOthersKeepServing(t *testing.T) {
	requireServedDatabaseHelper(t)
	t.Setenv("GPUWORKS_MASTER_SECRET", "")
	start, end := testenv.ReserveEnginePorts(t)
	ports := proto.PortRange{Start: start, End: end}
	seed, second, third := newServedMember(t, "seed", ports), newServedMember(t, "second", ports), newServedMember(t, "third", ports)
	seed.seed(t)
	formServedCluster(t, seed, second, third)
	servedEventually(t, "all three members ready before the join", 2*time.Minute, func() bool {
		return seed.ready() == http.StatusOK && second.ready() == http.StatusOK && third.ready() == http.StatusOK
	})

	fourth := newServedMember(t, "fourth", ports)
	watch := watchReadiness(seed, second, third)
	began := time.Now()
	session, observed := fourth.joinObserved(t, seed)
	took := time.Since(began)
	watch.end()
	changes, unready := watch.history()
	t.Cleanup(func() { _ = session.Close() })
	t.Logf("fourth member's join took %s and observed %+v; readyz changes of the serving members:\n%s", took, observed, readinessLines(changes))

	if observed.Role != "spare" || observed.Voters != 3 || observed.FaultTolerant || !observed.MaterialsReady {
		t.Fatalf("the fourth member's join observed %+v, want a spare beside three voters with its materials", observed)
	}
	members := joinedMembers(t, session.Database())
	voters := 0
	for _, member := range members {
		if member.Role == "voter" {
			voters++
		}
	}
	if len(members) != 4 || voters != 3 || !slices.ContainsFunc(members, func(m cluster.Member) bool { return m.ID == observed.ID && m.Role == "spare" }) {
		t.Fatalf("membership after the fourth join: %+v", members)
	}
	if len(unready) != 0 {
		t.Errorf("serving members stopped being ready while the fourth member joined: %s", strings.Join(unready, "; "))
	}
}

// GWKS-453: a replacement is needed when a member is down, and the join
// probed every member and failed on the first that did not answer. The
// join now goes on past the stopped member, the leader promotes the new
// member in the stopped member's place, and the join completes as a voter
// in a set of three.
//
//	GPUWORKS_DQLITE_BIN=<gpuworks-dqlite> GPUWORKS_TEST_STRICT=1 CGO_ENABLED=0 \
//	  go test -tags dqlite,nosqlite3 -count=1 -run '^TestAMemberJoinsWhileAVoterIsDown$' ./internal/server/app
func TestAMemberJoinsWhileAVoterIsDown(t *testing.T) {
	requireServedDatabaseHelper(t)
	t.Setenv("GPUWORKS_MASTER_SECRET", "")
	start, end := testenv.ReserveEnginePorts(t)
	ports := proto.PortRange{Start: start, End: end}
	seed, second, third := newServedMember(t, "seed", ports), newServedMember(t, "second", ports), newServedMember(t, "third", ports)
	seed.seed(t)
	formServedCluster(t, seed, second, third)

	third.stop(t)
	servedEventually(t, "seed ready with the third member down", 2*time.Minute, func() bool { return seed.ready() == http.StatusOK })

	replacement := newServedMember(t, "replacement", ports)
	session, observed := replacement.joinObserved(t, seed)
	t.Cleanup(func() { _ = session.Close() })
	t.Logf("replacement observed %+v", observed)
	if observed.Role != "voter" || observed.Voters < 3 || !observed.FaultTolerant {
		t.Fatalf("the replacement's join observed %+v, want a voter in a set of three", observed)
	}
}
