package benchexec

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/testenv/memdb"
)

// endpoint is an OpenAI-compatible target whose chat requests hold until
// the client gives up, so an execution against it keeps running until its
// context ends. It counts the chat requests per run model.
type endpoint struct {
	*httptest.Server
	mu    sync.Mutex
	chats map[string]int
	open  atomic.Int32
}

func newEndpoint(t *testing.T) *endpoint {
	t.Helper()
	e := &endpoint{chats: map[string]int{}}
	e.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			http.NotFound(w, r)
			return
		}
		e.mu.Lock()
		e.chats[r.Header.Get("Authorization")]++
		e.mu.Unlock()
		e.open.Add(1)
		defer e.open.Add(-1)
		// The server notices the client leave only once the body is read.
		_, _ = io.Copy(io.Discard, r.Body)
		<-r.Context().Done()
	}))
	t.Cleanup(e.Close)
	return e
}

// sent reports whether any chat request was sent with key.
func (e *endpoint) sent(key string) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.chats["Bearer "+key] > 0
}

type termFixture struct {
	st      *store.Store
	bus     *bus.Bus
	exec    *Executor
	target  *endpoint
	tok     string
	overlap time.Duration
}

func newTermFixture(t *testing.T) *termFixture {
	t.Helper()
	b := bus.New()
	st, err := store.Open(memdb.DSN(t, ""), b)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	tok := filepath.Join(t.TempDir(), "tokenizer.json")
	if err := os.WriteFile(tok, []byte(`{"model":{"vocab":{"a":0,"b":1}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	f := &termFixture{st: st, bus: b, target: newEndpoint(t), tok: tok, overlap: time.Hour}
	f.exec = New(Deps{Store: st, Bus: b, ArtifactDir: t.TempDir(), Overlap: func() time.Duration { return f.overlap }})
	return f
}

// run creates a server-origin run against the endpoint whose requests carry
// key; state, when set, records the run as it is instead of admitting it.
func (f *termFixture) run(t *testing.T, key, state string) *store.BenchmarkRun {
	t.Helper()
	// A plaintext key, as early releases stored it, reads back as itself.
	run, err := f.st.InTenant(store.DefaultTenantID).CreateBenchmarkRun(&store.BenchmarkRun{
		Name: key, TargetKind: "external", BaseURL: f.target.URL, Model: "m", APIKey: key, LoadOrigin: "server", State: state,
		Dataset: `{"kind":"random","input_tokens":8,"output_tokens":4}`, Mode: "grid", TokenizerRef: f.tok,
		Search: `{"concurrency":[1],"isl":[8],"osl":[4],"requests_per_point_multiplier":1,"warmup_requests":1}`,
	}, store.BenchmarkConflictStart)
	if err != nil {
		t.Fatal(err)
	}
	return run
}

func (f *termFixture) state(t *testing.T, id uint) *store.BenchmarkRun {
	t.Helper()
	run, err := f.st.GetBenchmarkRun(id)
	if err != nil {
		t.Fatal(err)
	}
	return run
}

// startTerm runs one term until the returned end is called; end waits for
// RunTerm to return.
func (f *termFixture) startTerm() (end func()) {
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { f.exec.RunTerm(ctx); close(done) }()
	return func() { cancel(); <-done }
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// A term executes the admitted server runs; when it ends every execution
// has returned and nothing wrote an ending: the run is still running. The
// next term fails it as interrupted and executes what was admitted since.
func TestATermEndsItsExecutionsAndTheNextFailsThem(t *testing.T) {
	f := newTermFixture(t)
	first := f.run(t, "first", "")
	end := f.startTerm()
	eventually(t, "the first run's requests", func() bool { return f.target.sent("first") })
	if got := f.state(t, first.ID); got.State != "running" || got.StartedAt == nil {
		t.Fatalf("executing run: %q started %v", got.State, got.StartedAt)
	}
	term := f.exec.currentTerm()
	end()
	if left := term.executing(); len(left) != 0 {
		t.Fatalf("RunTerm returned with executions %v still running", left)
	}
	// The client gave up on every request when the term returned; the
	// endpoint sees the connections close shortly after.
	eventually(t, "the endpoint to see every request end", func() bool { return f.target.open.Load() == 0 })
	if got := f.state(t, first.ID); got.State != "running" || got.EndedAt != nil {
		t.Fatalf("after the term: %q ended %v, want running and no ending written", got.State, got.EndedAt)
	}

	second := f.run(t, "second", "")
	end = f.startTerm()
	defer end()
	eventually(t, "the second run's requests", func() bool { return f.target.sent("second") })
	if got := f.state(t, first.ID); got.State != "failed" || got.Error != store.BenchmarkErrorServerRestarted {
		t.Fatalf("interrupted run: %q %q", got.State, got.Error)
	}
	if got := f.state(t, second.ID); got.State != "running" {
		t.Fatalf("admitted run: %q, want executed", got.State)
	}
}

// A pending server run written by an older server, never admitted, may have
// sent load already: the first term fails it instead of executing it.
func TestTheFirstTermFailsPendingRunsFromBeforeTheQueue(t *testing.T) {
	f := newTermFixture(t)
	legacy := f.run(t, "legacy", "pending")
	end := f.startTerm()
	defer end()
	eventually(t, "the legacy run's failure", func() bool { return f.state(t, legacy.ID).State == "failed" })
	if got := f.state(t, legacy.ID); got.Error != store.BenchmarkErrorServerRestarted {
		t.Fatalf("legacy pending: %q", got.Error)
	}
	time.Sleep(100 * time.Millisecond)
	if f.target.sent("legacy") {
		t.Fatal("the legacy run was executed")
	}
}

// A run a previous term claimed during the overlap is failed once the
// overlap has passed; this term's own executions are not.
func TestTheOverlapSweepFailsWhatAPreviousTermClaimed(t *testing.T) {
	f := newTermFixture(t)
	f.overlap = 300 * time.Millisecond
	mine := f.run(t, "mine", "")
	end := f.startTerm()
	defer end()
	eventually(t, "this term's execution", func() bool { return f.target.sent("mine") })
	// The previous leader's term, still within its context, claimed a run
	// after this term's first sweep: it is running, and not here.
	theirs := f.run(t, "theirs", "running")
	eventually(t, "the overlap sweep", func() bool { return f.state(t, theirs.ID).State == "failed" })
	if got := f.state(t, mine.ID); got.State != "running" {
		t.Fatalf("this term's run: %q", got.State)
	}
}

// Cancel stops this term's execution and waits for it; without a term it
// returns at once.
func TestCancelStopsThisTermsExecution(t *testing.T) {
	f := newTermFixture(t)
	if err := f.exec.Cancel(1); err != nil {
		t.Fatalf("no term: %v", err)
	}
	run := f.run(t, "cancel", "")
	end := f.startTerm()
	defer end()
	eventually(t, "the run's requests", func() bool { return f.target.sent("cancel") })
	if err := f.st.InTenant(store.DefaultTenantID).CancelBenchmarkRun(run.ID, "canceled by user"); err != nil {
		t.Fatal(err)
	}
	if err := f.exec.Cancel(run.ID); err != nil {
		t.Fatal(err)
	}
	if ex := f.exec.currentTerm().lookup(run.ID); ex != nil {
		t.Fatal("the execution is still registered after Cancel returned")
	}
	eventually(t, "the endpoint to see every request end", func() bool { return f.target.open.Load() == 0 })
	if got := f.state(t, run.ID); got.State != "canceled" {
		t.Fatalf("canceled run: %q", got.State)
	}
}

// A cancel written to the store with no call to Cancel, as one written in this
// process by another path would be, reaches the term through the bus: the
// execution stops, leaves the term and the run stays canceled.
func TestACancelSeenOnTheBusStopsTheExecution(t *testing.T) {
	f := newTermFixture(t)
	run := f.run(t, "bus-cancel", "")
	end := f.startTerm()
	defer end()
	eventually(t, "the run's requests", func() bool { return f.target.sent("bus-cancel") })
	if err := f.st.InTenant(store.DefaultTenantID).CancelBenchmarkRun(run.ID, "canceled by user"); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the execution to leave the term", func() bool { return f.exec.currentTerm().lookup(run.ID) == nil })
	eventually(t, "the endpoint to see every request end", func() bool { return f.target.open.Load() == 0 })
	if got := f.state(t, run.ID); got.State != "canceled" {
		t.Fatalf("canceled run: %q", got.State)
	}
}

// A queued run is admitted when the run holding it back ends, and executed
// in the same term.
func TestAQueuedRunStartsWhenItsHolderEnds(t *testing.T) {
	f := newTermFixture(t)
	holder := f.run(t, "holder", "")
	queued, err := f.st.InTenant(store.DefaultTenantID).CreateBenchmarkRun(&store.BenchmarkRun{
		Name: "queued", TargetKind: "external", BaseURL: f.target.URL, Model: "m", APIKey: "queued", LoadOrigin: "server",
		Dataset: holder.Dataset, Mode: "grid", TokenizerRef: f.tok, Search: holder.Search,
	}, store.BenchmarkConflictQueue)
	if err != nil || queued.State != "queued" {
		t.Fatalf("queued: %v %v", queued, err)
	}
	end := f.startTerm()
	defer end()
	eventually(t, "the holder's requests", func() bool { return f.target.sent("holder") })
	if got := f.state(t, queued.ID); got.State != "queued" {
		t.Fatalf("held back: %q", got.State)
	}
	if err := f.st.InTenant(store.DefaultTenantID).CancelBenchmarkRun(holder.ID, "canceled by user"); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the queued run's admission and claim", func() bool {
		got := f.state(t, queued.ID)
		return got.State == "running" && got.AdmittedAt != nil
	})
	eventually(t, "the queued run's requests", func() bool { return f.target.sent("queued") })
}

// partialEndpoint completes completeFirst streaming requests immediately, then
// holds subsequent requests until the client cancels, so tests can interrupt a
// point after real results and detail records have accumulated.
func newPartialEndpoint(t *testing.T, completeFirst int) (*httptest.Server, *atomic.Int32, *atomic.Int32) {
	t.Helper()
	var completed, blocked atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			http.NotFound(w, r)
			return
		}
		_, _ = io.Copy(io.Discard, r.Body)
		if int(completed.Add(1)) <= completeFirst {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"ok\"}}]}\n\ndata: {\"choices\":[],\"usage\":{\"prompt_tokens\":8,\"completion_tokens\":2}}\n\ndata: [DONE]\n\n"))
			return
		}
		completed.Add(-1)
		blocked.Add(1)
		defer blocked.Add(-1)
		<-r.Context().Done()
	}))
	t.Cleanup(srv.Close)
	return srv, &completed, &blocked
}

func TestTermEndAbandonsPartialPointAndDiscardsDetailStaging(t *testing.T) {
	f := newTermFixture(t)
	srv, completed, blocked := newPartialEndpoint(t, 3)
	run, err := f.st.InTenant(store.DefaultTenantID).CreateBenchmarkRun(&store.BenchmarkRun{
		Name: "term-end", TargetKind: "external", BaseURL: srv.URL, Model: "m", LoadOrigin: "server",
		Dataset: `{"kind":"random","input_tokens":8,"output_tokens":4}`, Mode: "grid", TokenizerRef: f.tok,
		Search: `{"concurrency":[1],"isl":[8],"osl":[4],"requests_per_point_multiplier":10,"warmup_requests":0}`, KeepDetail: true,
	}, store.BenchmarkConflictStart)
	if err != nil {
		t.Fatal(err)
	}
	end := f.startTerm()
	eventually(t, "three requests completed and the fourth in flight", func() bool {
		return completed.Load() == 3 && blocked.Load() == 1
	})
	// The staging file exists while the point is running.
	staged := DetailStagingPath(f.exec.d.ArtifactDir, run.ID, 1)
	if _, err := os.Stat(staged); err != nil {
		t.Fatalf("expected staging file while point is running: %v", err)
	}
	endStart := time.Now()
	end()
	if elapsed := time.Since(endStart); elapsed > 2*time.Second {
		t.Fatalf("term drain took %v, want fast exit after abandoning partial point", elapsed)
	}
	points, err := f.st.InTenant(store.DefaultTenantID).ListBenchmarkPoints(run.ID)
	if err != nil {
		t.Fatal(err)
	}
	// The initial curve sample creates a running placeholder row before the
	// term ends, but abandoning the partial point writes no final summary,
	// evidence, or detail reference.
	for _, p := range points {
		if p.State != "running" || p.Success != 0 || p.LongTail != "" || p.DetailPath != "" || p.EndedAt != nil {
			t.Fatalf("term-ended run should not persist a partial point summary, got %+v", p)
		}
	}
	entries, err := os.ReadDir(f.exec.d.ArtifactDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("term-ended run should discard staging without publishing detail, found %d artifact(s)", len(entries))
	}
}

func TestUserCancelPreservesPartialPointAndDetail(t *testing.T) {
	f := newTermFixture(t)
	srv, completed, blocked := newPartialEndpoint(t, 3)
	run, err := f.st.InTenant(store.DefaultTenantID).CreateBenchmarkRun(&store.BenchmarkRun{
		Name: "user-cancel", TargetKind: "external", BaseURL: srv.URL, Model: "m", LoadOrigin: "server",
		Dataset: `{"kind":"random","input_tokens":8,"output_tokens":4}`, Mode: "grid", TokenizerRef: f.tok,
		Search: `{"concurrency":[1],"isl":[8],"osl":[4],"requests_per_point_multiplier":10,"warmup_requests":0}`, KeepDetail: true,
	}, store.BenchmarkConflictStart)
	if err != nil {
		t.Fatal(err)
	}
	end := f.startTerm()
	defer end()
	eventually(t, "three requests completed and the fourth in flight", func() bool {
		return completed.Load() == 3 && blocked.Load() == 1
	})
	if err := f.st.InTenant(store.DefaultTenantID).CancelBenchmarkRun(run.ID, "canceled by user"); err != nil {
		t.Fatal(err)
	}
	if err := f.exec.Cancel(run.ID); err != nil {
		t.Fatalf("Cancel: %v", err)
	}
	points, err := f.st.InTenant(store.DefaultTenantID).ListBenchmarkPoints(run.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(points) != 1 || points[0].State != "canceled" || points[0].Success != 3 || points[0].DetailPath == "" {
		t.Fatalf("user-canceled run must preserve partial point and detail, got %+v", points)
	}
	if _, err := os.Stat(filepath.Join(f.exec.d.ArtifactDir, points[0].DetailPath)); err != nil {
		t.Fatalf("published detail missing: %v", err)
	}
	if _, err := os.Stat(DetailStagingPath(f.exec.d.ArtifactDir, run.ID, 1)); !os.IsNotExist(err) {
		t.Fatalf("staging file should be removed after publish: %v", err)
	}
}
