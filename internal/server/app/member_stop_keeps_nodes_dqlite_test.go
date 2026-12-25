//go:build linux && dqlite

package app

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/cluster"
	"gpuworks.ai/gpuworks/internal/server/hub"
	"gpuworks.ai/gpuworks/internal/server/materials"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// A member whose process stops (a rolling upgrade or a restart) holds its
// agents' sessions in the hub of its business generation, and must leave
// their nodes online (GWKS-744, ADR 0074 2026-12-04 amendment). A generation
// that closes while the member keeps running still writes them offline.

// memberStopFixture is a store with one node and the hub of a member's
// business generation, which the node's agent connects to.
type memberStopFixture struct {
	st    *store.Store
	hub   *hub.Hub
	node  *store.Node
	token string
	// gone is closed when the hub takes the node's session out of its
	// table, after it wrote the node offline or chose not to.
	gone     chan struct{}
	goneOnce sync.Once
}

func newMemberStopFixture(t *testing.T) *memberStopFixture {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "business.db"), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	node, token, err := st.CreateNodePending("member-stop")
	if err != nil {
		t.Fatal(err)
	}
	f := &memberStopFixture{st: st, hub: hub.New(st, slog.New(slog.DiscardHandler)), node: node, token: token, gone: make(chan struct{})}
	f.hub.SetCardCheckSinks(nil, func(uuid string) {
		if uuid == node.UUID {
			f.goneOnce.Do(func() { close(f.gone) })
		}
	})
	t.Cleanup(f.hub.StopSessions)
	return f
}

// serve opens the hub on a listener of its own and connects the agent to it.
func (f *memberStopFixture) serve(t *testing.T) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(f.hub.ServeWS))
	t.Cleanup(srv.Close)
	f.connect(t, srv.URL)
}

// connect starts the agent against url and waits for its session.
func (f *memberStopFixture) connect(t *testing.T, url string) {
	t.Helper()
	runOpsAgent(t, url, f.node.UUID, f.token, &opsAgentHandlers{})
	opsEventually(t, "the agent's session", func() bool {
		row, err := f.st.NodeByUUID(f.node.UUID)
		return err == nil && row.State == store.NodeStateOnline && f.hub.Online(f.node.UUID)
	})
}

// nodeAfterEnd waits for the session to leave the hub and reads the node.
func (f *memberStopFixture) nodeAfterEnd(t *testing.T) string {
	t.Helper()
	select {
	case <-f.gone:
	case <-time.After(30 * time.Second):
		t.Fatal("the hub never reported the node's session gone")
	}
	row, err := f.st.NodeByUUID(f.node.UUID)
	if err != nil {
		t.Fatal(err)
	}
	return row.State
}

func TestAStoppingMemberLeavesItsGenerationsNodesOnline(t *testing.T) {
	for _, tc := range []struct {
		name string
		mark bool
		want string
	}{
		{name: "the member's process stops", mark: true, want: store.NodeStateOnline},
		{name: "the generation closes, the member runs on", want: store.NodeStateOffline},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newMemberStopFixture(t)
			f.hub.StartSessions()
			f.serve(t)
			member := &App{ha: &memberRuntime{}}
			g := &closedBusinessGeneration{owner: member, business: &App{store: f.st, hub: f.hub}, setupDone: make(chan struct{}), done: make(chan struct{})}
			if err := member.retainClosedBusiness(g); err != nil {
				t.Fatal(err)
			}
			if tc.mark {
				member.markServerStopping()
			}
			f.hub.StopSessions()
			if got := f.nodeAfterEnd(t); got != tc.want {
				t.Fatalf("node state after the stop = %s, want %s", got, tc.want)
			}
		})
	}
}

// A generation that activates after the member began to stop has its hub
// marked as it opens admission (startGenerationSessions, the step
// activateClosedBusiness takes), so its sessions keep their nodes too; the
// same generation activated on a member that is not stopping writes them
// offline.
func TestAGenerationActivatedWhileTheMemberStopsKeepsItsNodesOnline(t *testing.T) {
	for _, tc := range []struct {
		name     string
		stopping bool
		want     string
	}{
		{name: "activated after the mark", stopping: true, want: store.NodeStateOnline},
		{name: "activated on a running member", want: store.NodeStateOffline},
	} {
		t.Run(tc.name, func(t *testing.T) {
			member := &App{ha: &memberRuntime{}}
			if tc.stopping {
				member.markServerStopping() // nothing retained yet
			}
			f := newMemberStopFixture(t)
			member.startGenerationSessions(f.hub)
			f.serve(t)
			f.hub.StopSessions()
			if got := f.nodeAfterEnd(t); got != tc.want {
				t.Fatalf("node state after the generation's stop = %s, want %s", got, tc.want)
			}
		})
	}
}

// hubGeneration is a business generation over the fixture's hub. Its drain
// stops the hub's sessions, as closedBusinessGeneration.drain does, from its
// own goroutine. Its mark gives whatever else ends the session first a
// second to do so before it marks the hub: if anything in the member reacts
// to the stop before the mark, the session ends unmarked.
type hubGeneration struct {
	f        *memberStopFixture
	once     sync.Once
	stopping atomic.Bool
	began    atomic.Bool
	done     chan struct{}
}

func (g *hubGeneration) markStopping() {
	select {
	case <-g.f.gone:
	case <-time.After(time.Second):
	}
	g.f.hub.MarkStopping()
}
func (g *hubGeneration) Stopping() bool { return g.stopping.Load() }
func (g *hubGeneration) BeginStop() {
	g.once.Do(func() {
		g.stopping.Store(true)
		g.began.Store(true)
		go func() {
			g.f.hub.StopSessions()
			close(g.done)
		}()
	})
}
func (g *hubGeneration) Wait(ctx context.Context) error {
	select {
	case <-g.done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// runMember runs a closed member with runtime over the fixture's generation
// until cancel or its own end, which done reports.
func (f *memberStopFixture) runMember(t *testing.T, runtime *memberRuntime) (a *App, g *hubGeneration, cancel context.CancelFunc, done chan error) {
	t.Helper()
	f.hub.StartSessions()
	enrollment, _ := enrollmentListener(t, "127.0.0.1:0", http.NotFoundHandler())
	// Material already received: the member has nothing to assemble.
	enrollment.materialReceiver = materials.NewRawReceiver(t.TempDir(), 7)
	a = &App{
		cfg:         Config{Addr: "127.0.0.1:0"},
		log:         slog.New(slog.DiscardHandler),
		store:       f.st,
		http:        &http.Server{Handler: http.HandlerFunc(f.hub.ServeWS)},
		ha:          runtime,
		memberState: memberState{joinedClosed: true, enrollment: enrollment},
	}
	a.materialEligibility = newMaterialEligibility(time.Now, func(context.Context) (bool, error) { return true, nil }, time.Hour)
	// Proven before Run: a member without a valid proof withdraws its
	// generation (runClosedBusiness), which is not the stop under test.
	if ready, err := a.materialEligibility.Reprove(t.Context()); !ready || err != nil {
		t.Fatalf("the proof = %t, %v", ready, err)
	}
	g = &hubGeneration{f: f, done: make(chan struct{})}
	if err := a.retainClosedBusiness(g); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	done = make(chan error, 1)
	go func() { done <- a.Run(ctx) }()
	opsEventually(t, "the member's listener", func() bool {
		select {
		case err := <-done:
			t.Fatalf("Run returned before the stop: %v", err)
		default:
		}
		return a.Addr() != "127.0.0.1:0"
	})
	return a, g, cancel, done
}

// The member's real stop: its caller cancels Run. The member runs its proof
// worker, whose stop withdraws the business generation (materialEligibility's
// Stop, closeProofStopped, closeBusinessAdmission, BeginStop), and the agent
// is connected through the member's own listener, as agents are, so Run's
// shutdown closes its connection (closeConns). Both follow the caller's
// cancel; the mark comes before either, and the node stays online.
func TestAMemberStoppedByItsCallerMarksBeforeItsGenerationDrains(t *testing.T) {
	f := newMemberStopFixture(t)
	a, g, cancel, done := f.runMember(t, &memberRuntime{})
	f.connect(t, "http://"+a.Addr())
	if g.began.Load() {
		t.Fatal("the generation was withdrawn before the stop")
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Run = %v", err)
		}
	case <-time.After(memberBusinessStopTimeoutFor(cluster.ProcessStorageTier()) + 10*time.Second):
		t.Fatal("Run did not return")
	}
	if !g.began.Load() {
		t.Fatal("the stop never began the generation's drain")
	}
	if got := f.nodeAfterEnd(t); got != store.NodeStateOnline {
		t.Fatalf("node state after the member's stop = %s, want online", got)
	}
}

// A leading member tells the others that it stops only when it was asked to:
// one that ends because its public listener failed did not stop as planned,
// and the new leader must not say so.
func TestOnlyAMemberStoppedByItsCallerAnnouncesItsStop(t *testing.T) {
	for _, tc := range []struct {
		name string
		end  func(a *App, cancel context.CancelFunc)
		want []string
		fail bool
	}{
		{name: "stopped by its caller", end: func(_ *App, cancel context.CancelFunc) { cancel() },
			want: []string{`{"member":1,"term":5,"code":"CLUSTER_LEADERSHIP_HANDED_OVER"}`}},
		{name: "its listener fails", fail: true, end: func(a *App, _ context.CancelFunc) {
			a.lnMu.RLock()
			defer a.lnMu.RUnlock()
			_ = a.lns[0].Close()
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newMemberStopFixture(t)
			changes := cluster.NewLeaderChangesForTest("event=state old=CANDIDATE new=LEADER term=5 id=1 address=192.0.2.1:9443")
			told := make(chan string, 4)
			changes.TellThrough(func(_ context.Context, _ uint64, note []byte) error { told <- string(note); return nil })
			runtime := &memberRuntime{}
			runtime.changes.Store(changes)
			a, _, cancel, done := f.runMember(t, runtime)
			tc.end(a, cancel)
			select {
			case err := <-done:
				if (err != nil) != tc.fail {
					t.Fatalf("Run = %v", err)
				}
			case <-time.After(memberBusinessStopTimeoutFor(cluster.ProcessStorageTier()) + 10*time.Second):
				t.Fatal("Run did not return")
			}
			var got []string
			for wait := time.After(time.Second); ; {
				select {
				case note := <-told:
					got = append(got, note)
					continue
				case <-wait:
				}
				break
			}
			if !slices.Equal(got, tc.want) {
				t.Fatalf("told %v, want %v", got, tc.want)
			}
		})
	}
}

// Whatever follows a cancelAfter context, a context derived from it or a
// callback on it, sees the parent's end only once first has returned. first
// is slow here, so a cancel taken before it would be seen first.
func TestCancelAfterEndsItsContextOnlyOnceFirstReturned(t *testing.T) {
	parent, stop := context.WithCancel(t.Context())
	var marked atomic.Bool
	ctx, cancel := cancelAfter(parent, func() {
		time.Sleep(200 * time.Millisecond)
		marked.Store(true)
	})
	defer cancel()
	child, childCancel := context.WithCancel(ctx)
	defer childCancel()
	seen := make(chan bool, 2)
	context.AfterFunc(ctx, func() { seen <- marked.Load() })
	go func() { <-child.Done(); seen <- marked.Load() }()
	stop()
	for range 2 {
		select {
		case got := <-seen:
			if !got {
				t.Fatal("a follower of the context saw the parent's end before first returned")
			}
		case <-time.After(10 * time.Second):
			t.Fatal("the context did not end with its parent")
		}
	}
	// Its own cancel ends it without first.
	quiet, quietStop := context.WithCancel(t.Context())
	defer quietStop()
	var ran atomic.Bool
	ctx2, cancel2 := cancelAfter(quiet, func() { ran.Store(true) })
	cancel2()
	<-ctx2.Done()
	quietStop()
	time.Sleep(50 * time.Millisecond)
	if ran.Load() {
		t.Fatal("first ran after the context's own cancel")
	}
}
