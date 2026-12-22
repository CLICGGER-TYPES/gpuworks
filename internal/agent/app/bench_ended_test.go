package app

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/proto"
	fakehandler "gpuworks.ai/gpuworks/test/fake-engine/handler"
)

// countedTarget is an OpenAI-compatible engine that counts the completions a
// benchmark sends it: a run executed again is a second round of them.
func countedTarget(t *testing.T) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var completions atomic.Int32
	engine := fakehandler.New(fakehandler.Options{Model: "m", ResponseText: "ab", PromptTokens: 8, CompletionTokens: 4})
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/chat/completions" || r.URL.Path == "/v1/completions" {
			completions.Add(1)
		}
		engine.ServeHTTP(w, r)
	}))
	t.Cleanup(target.Close)
	return target, &completions
}

func endedTestSpec(t *testing.T, id uint, url string) proto.BenchmarkSpec {
	return proto.BenchmarkSpec{
		ID: id, DesiredState: "running", TargetURL: url, Model: "m", Mode: "grid", TokenizerRef: agentBenchmarkTestTokenizer(t),
		Dataset: json.RawMessage(`{"kind":"random","input_tokens":8,"output_tokens":4}`),
		Search:  json.RawMessage(`{"concurrency":1,"requests_per_point_multiplier":2}`),
	}
}

// benchSender is one ctrl connection's sender: what it records is what the
// agent sent on that connection. A test that drops a connection's record
// models a yamux stream reset by the session's end, which loses what it had
// buffered after the send succeeded, so the agent does not queue it again.
type benchSender struct {
	mu  sync.Mutex
	all []proto.BenchmarkStatus
}

func (s *benchSender) send(kind string, value any) error {
	st, ok := value.(proto.BenchmarkStatus)
	if kind != proto.TStatusBenchmark || !ok {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.all = append(s.all, st)
	return nil
}

func (s *benchSender) states() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []string
	for _, st := range s.all {
		if len(st.DetailChunk) == 0 {
			out = append(out, st.State)
		}
	}
	return out
}

func (s *benchSender) terminal(t *testing.T) proto.BenchmarkStatus {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		s.mu.Lock()
		for _, st := range s.all {
			if st.State == "done" || st.State == "failed" || st.State == "canceled" {
				s.mu.Unlock()
				return st
			}
		}
		s.mu.Unlock()
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("no terminal status sent; sent %v", s.states())
	return proto.BenchmarkStatus{}
}

// waitBenchIdle waits until no run executes on the engine.
func waitBenchIdle(t *testing.T, e *benchEngine) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		e.mu.Lock()
		idle := len(e.executions) == 0
		e.mu.Unlock()
		if idle {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("a benchmark execution did not finish")
}

// A run's terminal status that was in flight when its session ended is lost
// with the session; the server still lists the run as running when it replays
// the desired state to the agent's next session. The agent does not execute
// the run again (that would be a second round of load on the target): it
// sends the terminal status it reported once more, on the new session (ADR
// 0110 decision 9, G7).
func TestReplayedRunThatEndedResendsItsTerminalStatusInsteadOfRunningAgain(t *testing.T) {
	target, completions := countedTarget(t)
	n := &NodeRuntime{log: slog.Default()}
	n.bench = newBenchEngine(n.link.reportBenchmark, n.log)
	spec := endedTestSpec(t, 51, target.URL)
	replay := proto.DesiredState{Benchmarks: []proto.BenchmarkSpec{spec}}

	old := &benchSender{}
	n.Bind(old.send)
	n.OnStateSync(context.Background(), replay)
	original := old.terminal(t)
	waitBenchIdle(t, n.bench)
	ran := completions.Load()
	if original.State != "done" || ran == 0 {
		t.Fatalf("the run ended %q after %d completions", original.State, ran)
	}
	n.Unbind()

	next := &benchSender{}
	n.Bind(next.send)
	n.OnStateSync(context.Background(), replay)
	resent := next.terminal(t)
	waitBenchIdle(t, n.bench)
	time.Sleep(50 * time.Millisecond)
	if got := completions.Load(); got != ran {
		t.Fatalf("the replay executed the run again: %d completions, %d before", got, ran)
	}
	if got := next.states(); len(got) != 1 || got[0] != "done" {
		t.Fatalf("the new session was sent %v, want the terminal status alone", got)
	}
	if resent.ID != original.ID || resent.PointCount != original.PointCount || resent.StopReason != original.StopReason {
		t.Fatalf("resent %+v, want the original terminal %+v", resent, original)
	}

	// The server applied it and retires the run: a later replay that lists
	// it again is a new instruction.
	n.OnStateUpdate(context.Background(), proto.StateUpdate{RemovedBenchmarks: []uint{spec.ID}})
	if len(n.bench.ended) != 0 {
		t.Fatalf("a retired run is still remembered: %+v", n.bench.ended)
	}
	n.OnStateSync(context.Background(), replay)
	waitBenchIdle(t, n.bench)
	if got := completions.Load(); got <= ran {
		t.Fatal("a run listed after the server retired it did not execute")
	}
}

// A failed run is an end the run reached itself and is resent when it is
// listed again.
func TestReplayResendsAFailedRun(t *testing.T) {
	var sent []proto.BenchmarkStatus
	var mu sync.Mutex
	e := newBenchEngine(func(st proto.BenchmarkStatus) { mu.Lock(); sent = append(sent, st); mu.Unlock() }, slog.Default())
	failing := endedTestSpec(t, 52, "http://127.0.0.1:1")
	failing.Search = json.RawMessage(`{"concurrency":"many"}`)
	e.SetDesiredFull(context.Background(), []proto.BenchmarkSpec{failing})
	waitBenchIdle(t, e)
	e.SetDesiredFull(context.Background(), []proto.BenchmarkSpec{failing})
	waitBenchIdle(t, e)
	deadline := time.Now().Add(5 * time.Second)
	for {
		mu.Lock()
		n := len(sent)
		mu.Unlock()
		if n >= 2 || time.Now().After(deadline) {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	time.Sleep(50 * time.Millisecond)
	mu.Lock()
	defer mu.Unlock()
	if len(sent) != 2 || sent[0].State != "failed" || sent[1].State != "failed" || sent[1].Message != sent[0].Message {
		t.Fatalf("statuses = %+v, want the failure and its resend", sent)
	}
}

// A canceled run ended because the server withdrew it. Its canceled status
// is reported after the cancel RPC let go of the run, so it must not be
// remembered as an end: listed again, the run executes.
func TestACanceledRunListedAgainExecutes(t *testing.T) {
	engine := fakehandler.New(fakehandler.Options{Model: "m", ResponseText: "ab", PromptTokens: 8, CompletionTokens: 4})
	var completions atomic.Int32
	firstStarted := make(chan struct{})
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" && r.URL.Path != "/v1/completions" {
			engine.ServeHTTP(w, r)
			return
		}
		if completions.Add(1) == 1 {
			// A streaming answer that never ends, held until the
			// cancellation reaches it.
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			w.(http.Flusher).Flush()
			close(firstStarted)
			<-r.Context().Done()
			return
		}
		engine.ServeHTTP(w, r)
	}))
	t.Cleanup(target.Close)
	statuses := &benchSender{}
	e := newBenchEngine(func(st proto.BenchmarkStatus) { _ = statuses.send(proto.TStatusBenchmark, st) }, slog.Default())
	spec := endedTestSpec(t, 53, target.URL)
	e.ApplyUpdate(context.Background(), []proto.BenchmarkSpec{spec}, nil)
	select {
	case <-firstStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("the run did not start")
	}
	if running, err := e.Cancel(context.Background(), spec.ID); err != nil || !running {
		t.Fatalf("cancel running=%v err=%v", running, err)
	}
	if got := statuses.terminal(t); got.State != "canceled" {
		t.Fatalf("terminal = %+v, want canceled", got)
	}
	waitBenchIdle(t, e)
	canceledAt := completions.Load()

	e.ApplyUpdate(context.Background(), []proto.BenchmarkSpec{spec}, nil)
	waitBenchIdle(t, e)
	if got := completions.Load(); got <= canceledAt {
		t.Fatalf("a canceled run listed again did not execute: %d completions, %d at cancellation", got, canceledAt)
	}
	if got := statuses.states(); got[len(got)-1] != "done" {
		t.Fatalf("statuses = %v, want the rerun to end done, not a resent cancellation", got)
	}
}

// The server can reuse a deleted run's ID. A run listed under a remembered ID
// with another spec is another run, and it executes.
func TestARunIDListedWithAnotherSpecExecutes(t *testing.T) {
	target, completions := countedTarget(t)
	statuses := &benchSender{}
	e := newBenchEngine(func(st proto.BenchmarkStatus) { _ = statuses.send(proto.TStatusBenchmark, st) }, slog.Default())
	spec := endedTestSpec(t, 54, target.URL)
	e.SetDesiredFull(context.Background(), []proto.BenchmarkSpec{spec})
	statuses.terminal(t)
	waitBenchIdle(t, e)
	ran := completions.Load()

	reused := spec
	reused.Model = "another-model"
	e.SetDesiredFull(context.Background(), []proto.BenchmarkSpec{reused})
	waitBenchIdle(t, e)
	if completions.Load() <= ran {
		t.Fatal("a different run under a reused ID did not execute")
	}
}

// The memory is bounded and forgets what the server stopped listing: a full
// replay without the run, its removal and its cancellation.
func TestEndedRunsAreBoundedAndForgotten(t *testing.T) {
	e := newBenchEngine(func(proto.BenchmarkStatus) {}, slog.Default())
	e.mu.Lock()
	for id := uint(1); id <= maxEndedBenchmarks+3; id++ {
		e.rememberEndedLocked(proto.BenchmarkSpec{ID: id}, proto.BenchmarkStatus{ID: id, State: "done"})
	}
	_, oldest := e.ended[1]
	_, newest := e.ended[maxEndedBenchmarks+3]
	size, order := len(e.ended), len(e.endedOrder)
	e.mu.Unlock()
	if size != maxEndedBenchmarks || order != maxEndedBenchmarks || oldest || !newest {
		t.Fatalf("size=%d order=%d oldest kept=%v newest kept=%v", size, order, oldest, newest)
	}

	listed := proto.BenchmarkSpec{ID: maxEndedBenchmarks + 3}
	e.SetDesiredFull(context.Background(), []proto.BenchmarkSpec{listed})
	e.mu.Lock()
	size = len(e.ended)
	e.mu.Unlock()
	if size != 1 {
		t.Fatalf("a full replay kept %d unlisted runs", size-1)
	}
	e.ApplyUpdate(context.Background(), nil, []uint{listed.ID})
	e.mu.Lock()
	e.rememberEndedLocked(proto.BenchmarkSpec{ID: 7}, proto.BenchmarkStatus{ID: 7, State: "done"})
	size = len(e.ended)
	e.mu.Unlock()
	if size != 1 {
		t.Fatalf("a removed run is still remembered: %d", size)
	}
	if _, err := e.Cancel(context.Background(), 7); err != nil {
		t.Fatal(err)
	}
	if len(e.ended) != 0 || len(e.endedOrder) != 0 {
		t.Fatalf("a canceled run is still remembered: %+v", e.ended)
	}
}
