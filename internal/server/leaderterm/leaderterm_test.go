package leaderterm

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"
)

func noop(context.Context) {}

// kept is the handover of the test workers: they keep nothing across terms.
var kept = Forgets("a test worker keeps nothing between terms")

func TestNewPlanSplitsByPlacementInOrder(t *testing.T) {
	p, err := NewPlan(
		Leader("a", kept, noop),
		Every("b", "reads this member's own files", noop),
		Leader("c", kept, noop),
	)
	if err != nil {
		t.Fatal(err)
	}
	names := func(ws []Worker) string {
		var out []string
		for _, w := range ws {
			out = append(out, w.Name)
		}
		return strings.Join(out, ",")
	}
	if got := names(p.LeaderOnly()); got != "a,c" {
		t.Fatalf("leader-only = %s", got)
	}
	if got := names(p.EveryMember()); got != "b" {
		t.Fatalf("every member = %s", got)
	}
}

// A worker without a placement, a reason where one is needed, a name or a
// Run is refused, and so is a name used twice: registration is where a
// worker's placement is decided.
func TestNewPlanRefusesAnUnplacedOrUnexplainedWorker(t *testing.T) {
	for _, tc := range []struct {
		name    string
		workers []Worker
		want    string
	}{
		{"zero placement", []Worker{{Name: "x", Run: noop}}, "worker x has no placement"},
		{"unknown placement", []Worker{{Name: "x", Placement: Placement(9), Run: noop}}, "worker x has no placement"},
		{"every member without reason", []Worker{Every("x", " ", noop)}, "worker x runs on every member without saying why"},
		{"leader with reason", []Worker{{Name: "x", Placement: LeaderOnly, Reason: "why", Handover: kept, Run: noop}}, "worker x runs only on the leader and needs no reason"},
		{"leader without handover", []Worker{{Name: "x", Placement: LeaderOnly, Run: noop}}, "worker x runs only on the leader without saying what the next term makes of the work a term had in flight"},
		{"leader resuming from nowhere", []Worker{Leader("x", Resumes(" "), noop)}, "worker x runs only on the leader without saying what the next term makes of the work a term had in flight"},
		{"leader forgetting without why", []Worker{Leader("x", Forgets(""), noop)}, "worker x runs only on the leader without saying what the next term makes of the work a term had in flight"},
		{"every member with handover", []Worker{{Name: "x", Placement: EveryMember, Reason: "why", Handover: kept, Run: noop}}, "worker x runs on every member, which has no terms to hand over between"},
		{"no name", []Worker{Leader("", kept, noop)}, "worker 0 has no name"},
		{"no run", []Worker{Leader("x", kept, nil)}, "worker x has no Run"},
		{"twice", []Worker{Leader("x", kept, noop), Every("x", "r", noop)}, "worker x is registered twice"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, err := NewPlan(tc.workers...)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v; want %q", err, tc.want)
			}
			if len(p.LeaderOnly())+len(p.EveryMember()) != 0 {
				t.Fatalf("a refused plan carries workers: %+v", p)
			}
		})
	}
}

func TestPlacementString(t *testing.T) {
	if LeaderOnly.String() != "leader_only" || EveryMember.String() != "every_member" || unplaced.String() != "unplaced(0)" {
		t.Fatal(LeaderOnly.String(), EveryMember.String(), unplaced.String())
	}
}

// A handover says which of the two it is and its text; the zero one is
// neither, and a plan keeps the handover a worker was registered with.
func TestHandoverSaysWhichAndWhy(t *testing.T) {
	r, f := Resumes("the open rows"), Forgets("a cache")
	if !r.Resumes() || f.Resumes() || (Handover{}).Resumes() {
		t.Fatal(r.Resumes(), f.Resumes(), (Handover{}).Resumes())
	}
	if r.String() != "resumes: the open rows" || f.String() != "forgets: a cache" || (Handover{}).String() != "no handover" {
		t.Fatal(r.String(), f.String(), (Handover{}).String())
	}
	if r.Text() != "the open rows" || f.Text() != "a cache" {
		t.Fatal(r.Text(), f.Text())
	}
	p, err := NewPlan(Leader("a", r, noop), Leader("b", f, noop))
	if err != nil {
		t.Fatal(err)
	}
	if got := p.LeaderOnly(); got[0].Handover != r || got[1].Handover != f {
		t.Fatalf("plan handovers = %v, %v", got[0].Handover, got[1].Handover)
	}
}

// traceLog records a term's starts and stops and lets a test wait for one.
type traceLog struct {
	mu      sync.Mutex
	running map[string]bool
	changed chan struct{}
}

func newTraceLog() *traceLog {
	return &traceLog{running: map[string]bool{}, changed: make(chan struct{}, 64)}
}

func (l *traceLog) trace(name string, running bool) {
	l.mu.Lock()
	l.running[name] = running
	l.mu.Unlock()
	l.changed <- struct{}{}
}

func (l *traceLog) wait(t *testing.T, ok func(map[string]bool) bool) {
	t.Helper()
	for {
		l.mu.Lock()
		done := ok(l.running)
		l.mu.Unlock()
		if done {
			return
		}
		select {
		case <-l.changed:
		case <-time.After(10 * time.Second):
			t.Fatal("trace did not reach the expected state")
		}
	}
}

// A term starts every worker on the term's context and returns only once
// every one has returned, including one that takes a while to stop.
func TestRunTermStartsEveryWorkerAndWaitsForAllToReturn(t *testing.T) {
	log := newTraceLog()
	release := make(chan struct{})
	stopped := make(chan struct{})
	slow := func(ctx context.Context) {
		<-ctx.Done()
		<-release
		close(stopped)
	}
	block := func(ctx context.Context) { <-ctx.Done() }
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		RunTerm(ctx, []Worker{Leader("slow", kept, slow), Leader("block", kept, block)}, log.trace)
	}()
	log.wait(t, func(r map[string]bool) bool { return r["slow"] && r["block"] })
	cancel()
	log.wait(t, func(r map[string]bool) bool { return !r["block"] })
	select {
	case <-done:
		t.Fatal("the term returned while a worker was still stopping")
	default:
	}
	close(release)
	<-done
	<-stopped
	log.mu.Lock()
	defer log.mu.Unlock()
	if log.running["slow"] || log.running["block"] {
		t.Fatalf("running after the term = %v", log.running)
	}
}

// Two terms run on fresh contexts: the second starts its workers again and
// the first one's workers are gone before it does.
func TestRunTermTwiceRunsEachTermFresh(t *testing.T) {
	var mu sync.Mutex
	starts := 0
	inTerm := 0
	maxInTerm := 0
	w := Leader("w", kept, func(ctx context.Context) {
		mu.Lock()
		starts++
		inTerm++
		maxInTerm = max(maxInTerm, inTerm)
		mu.Unlock()
		<-ctx.Done()
		mu.Lock()
		inTerm--
		mu.Unlock()
	})
	for range 2 {
		log := newTraceLog()
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan struct{})
		go func() { defer close(done); RunTerm(ctx, []Worker{w}, log.trace) }()
		log.wait(t, func(r map[string]bool) bool { return r["w"] })
		cancel()
		<-done
	}
	if starts != 2 || maxInTerm != 1 || inTerm != 0 {
		t.Fatalf("starts=%d max=%d left=%d", starts, maxInTerm, inTerm)
	}
}

func TestRunTermWithoutWorkersOrTraceReturns(t *testing.T) {
	RunTerm(t.Context(), nil, nil)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	RunTerm(ctx, []Worker{Leader("w", kept, func(ctx context.Context) { <-ctx.Done() })}, nil)
}

type termKey struct{}

// Current names a term while its workers run: its calls' context carries
// the term's values, outlives the term by Grace (for the final writes), and
// then ends, so a worker that waits on it still returns. No term is named
// between terms.
func TestCurrentNamesTheTermUntilItsWorkersReturn(t *testing.T) {
	const grace = 50 * time.Millisecond
	c := &Current{Grace: grace}
	if c.Context() != nil {
		t.Fatal("a term is named before any runs")
	}
	ctx, end := context.WithCancel(context.WithValue(context.Background(), termKey{}, "term 1"))
	defer end()
	inTerm := make(chan context.Context, 1)
	var ended time.Time
	var waited time.Duration
	worker := Leader("w", kept, func(ctx context.Context) {
		calls := c.Context()
		inTerm <- calls
		<-ctx.Done()
		ended = time.Now()
		<-calls.Done() // a call made without a context, still waiting
		waited = time.Since(ended)
	})
	done := make(chan struct{})
	go func() { defer close(done); c.RunTerm(ctx, []Worker{worker}, nil) }()
	calls := <-inTerm
	if calls.Value(termKey{}) != "term 1" {
		t.Fatal("the calls' context does not carry the term's values")
	}
	if calls.Err() != nil {
		t.Fatal("the calls' context ended while the term runs")
	}
	end()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the term's worker did not return after the term and its grace ended")
	}
	if waited < grace {
		t.Fatalf("the calls' context ended %v after the term; want the grace %v", waited, grace)
	}
	if c.Context() != nil {
		t.Fatal("a term is named after its workers returned")
	}
}

// With no grace the calls end with the term.
func TestCurrentWithoutGraceEndsTheCallsWithTheTerm(t *testing.T) {
	c := &Current{}
	ctx, end := context.WithCancel(context.Background())
	got := make(chan context.Context, 1)
	go c.RunTerm(ctx, []Worker{Leader("w", kept, func(ctx context.Context) { got <- c.Context(); <-ctx.Done() })}, nil)
	calls := <-got
	end()
	select {
	case <-calls.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("the calls' context outlived the term")
	}
}

func TestCurrentRecordsTermStartAndClearsBetweenTerms(t *testing.T) {
	c := &Current{}
	if !c.StartedAt().IsZero() {
		t.Fatalf("StartedAt before any term = %v, want zero", c.StartedAt())
	}
	runOne := func() time.Time {
		before := time.Now().UTC()
		ctx, end := context.WithCancel(context.Background())
		seen := make(chan time.Time, 1)
		done := make(chan struct{})
		go func() {
			defer close(done)
			c.RunTerm(ctx, []Worker{Leader("w", kept, func(ctx context.Context) {
				seen <- c.StartedAt()
				<-ctx.Done()
			})}, nil)
		}()
		got := <-seen
		after := time.Now().UTC()
		if got.IsZero() || got.Location() != time.UTC || got.Before(before) || got.After(after) {
			t.Fatalf("StartedAt during term = %v (%v), want UTC within [%v, %v]", got, got.Location(), before, after)
		}
		end()
		<-done
		if !c.StartedAt().IsZero() {
			t.Fatalf("StartedAt after term ended = %v, want zero", c.StartedAt())
		}
		return got
	}
	first := runOne()
	time.Sleep(2 * time.Millisecond)
	second := runOne()
	if !second.After(first) {
		t.Fatalf("second term StartedAt (%v) did not advance past first (%v)", second, first)
	}
}
