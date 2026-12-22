package engine

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/proto"
)

// adoptEngine is a vLLM engine in a container the agent finds already
// running. While loading, its API server is not up yet and every connection
// ends without an answer, as with a port nobody listens on. Once loaded it
// answers /health, the boolean sleep probe (failing the next sleepFailures
// probes with 503, or every probe while sleepBroken) and the sleep orders.
type adoptEngine struct {
	mu            sync.Mutex
	loading       bool
	asleep        bool
	sleepFailures int
	sleepBroken   bool
	// healthStalls /health requests are held until the client gives up (an
	// event loop busy with a long batch); healthBusy more answer 503.
	healthStalls int
	healthBusy   int
	calls        []string
}

func (a *adoptEngine) serve(t *testing.T) int {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		a.mu.Lock()
		a.calls = append(a.calls, r.Method+" "+r.URL.RequestURI())
		if r.URL.Path == "/health" && !a.loading && a.healthStalls > 0 {
			a.healthStalls--
			a.mu.Unlock()
			<-r.Context().Done()
			return
		}
		defer a.mu.Unlock()
		if r.URL.Path == "/health" && !a.loading && a.healthBusy > 0 {
			a.healthBusy--
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		if a.loading {
			conn, _, err := w.(http.Hijacker).Hijack()
			if err == nil {
				_ = conn.Close()
			}
			return
		}
		switch {
		case r.URL.Path == "/is_sleeping":
			if a.sleepBroken || a.sleepFailures > 0 {
				if a.sleepFailures > 0 {
					a.sleepFailures--
				}
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			if a.asleep {
				_, _ = w.Write([]byte("true"))
			} else {
				_, _ = w.Write([]byte("false"))
			}
		case r.URL.Path == "/sleep":
			a.asleep = true
		case strings.HasPrefix(r.URL.Path, "/wake_up"):
			a.asleep = false
		}
	}))
	t.Cleanup(server.Close)
	return (&sleepHTTPServer{server: server}).port(t)
}

func (a *adoptEngine) set(fn func(*adoptEngine)) { a.mu.Lock(); fn(a); a.mu.Unlock() }

func (a *adoptEngine) called(prefix string) int {
	a.mu.Lock()
	defer a.mu.Unlock()
	n := 0
	for _, call := range a.calls {
		if strings.HasPrefix(call, prefix) {
			n++
		}
	}
	return n
}

// waitCalls waits until the engine has been asked prefix at least n times.
func (a *adoptEngine) waitCalls(t *testing.T, prefix string, n int, within time.Duration) {
	t.Helper()
	deadline := time.Now().Add(within)
	for a.called(prefix) < n {
		if time.Now().After(deadline) {
			a.mu.Lock()
			defer a.mu.Unlock()
			t.Fatalf("engine was asked %q fewer than %d times: %v", prefix, n, a.calls)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// adoptRunning starts a fresh agent engine, as after an agent restart, that
// finds spec's container already running and receives a full state sync.
func adoptRunning(t *testing.T, spec proto.InstanceDesiredState) (*Engine, *livenessDriver, *statusLog) {
	t.Helper()
	driver := newLivenessDriver()
	driver.containers[containerName(spec.UUID)] = &livenessContainer{running: true}
	e, log := newLivenessEngine(t, driver)
	e.SetDesiredFull(context.Background(), []proto.InstanceDesiredState{spec})
	return e, driver, log
}

func inFlight(e *Engine, uuid string) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.inFlightLocked(uuid)
}

func noReport(t *testing.T, log *statusLog, states ...string) {
	t.Helper()
	for _, state := range states {
		if got := log.states(state); len(got) > 0 {
			t.Fatalf("unexpected %s report: %+v", state, got)
		}
	}
}

// A full state sync while a sleepable engine is still loading (an agent
// restart, a reconnect, a server restart) adopts its container. The sleep
// probe cannot answer yet; the instance must stay under the startup watcher,
// turn running once the engine answers healthy, and get the prewarm a fresh
// start would have had, because the engine has served nothing yet.
func TestAdoptedLoadingSleepableEngineIsWatchedUntilHealthy(t *testing.T) {
	engine := &adoptEngine{loading: true}
	spec := runningSpec("adopt-loading", engine.serve(t))
	spec.Sleepable = true
	e, _, log := adoptRunning(t, spec)

	// Two rounds of the startup probe: past the adoption check.
	engine.waitCalls(t, "GET /health", 3, 10*time.Second)
	noReport(t, log, proto.InstOptimizing, proto.InstFailed, proto.InstRunning)
	if !inFlight(e, spec.UUID) {
		t.Fatal("the adoption attempt ended while the engine was still loading: nothing watches it")
	}

	engine.set(func(a *adoptEngine) { a.loading = false })
	running := log.waitFor(t, proto.InstRunning, 1)
	if running[0].SleepLevel != 0 {
		t.Fatalf("running report = %+v, want awake", running[0])
	}
	waitWatched(t, e, spec.UUID)
	if engine.called("POST /sleep?level=1") != 1 || engine.called("POST /wake_up") != 1 {
		t.Fatalf("engine that had not served was not prewarmed once: %v", engine.calls)
	}
	e.mu.Lock()
	process := e.processOfLocked(spec.UUID)
	e.mu.Unlock()
	if !process.sleepKnown || process.sleepLevel != 0 || !process.prewarmed {
		t.Fatalf("process facts after adoption = %+v", process)
	}
	for _, st := range log.states(proto.InstOptimizing) {
		if strings.Contains(st.Message, "sleep state probe failed") {
			t.Fatalf("adoption reported the sleep probe of a loading engine: %+v", st)
		}
	}
}

// The container of an adopted engine that is still loading exits. The startup
// watcher sees it and fails the instance, so the controller can rebuild it.
func TestAdoptedLoadingSleepableEngineExitIsReported(t *testing.T) {
	engine := &adoptEngine{loading: true}
	spec := runningSpec("adopt-loading-exit", engine.serve(t))
	spec.Sleepable = true
	e, driver, log := adoptRunning(t, spec)

	engine.waitCalls(t, "GET /health", 2, 10*time.Second)
	driver.exit(containerName(spec.UUID), 1, false)
	failed := log.waitFor(t, proto.InstFailed, 1)
	if failed[0].UUID != spec.UUID || failed[0].RuntimeFailure == nil || failed[0].RuntimeFailure.Code != proto.ErrorContainerExited ||
		!strings.Contains(failed[0].Message, "container exited (code 1)") {
		t.Fatalf("exit of the loading engine = %+v", failed[0])
	}
	noReport(t, log, proto.InstOptimizing, proto.InstRunning)
	if driver.exists(containerName(spec.UUID)) {
		t.Fatal("the exited container was not reclaimed")
	}
	waitIdle(t, e, spec.UUID)
}

// An adopted engine still loading whose instance is removed: the watcher ends
// with the attempt and nothing reports a failure.
func TestAdoptedLoadingSleepableEngineRemovedEndsTheWatch(t *testing.T) {
	engine := &adoptEngine{loading: true}
	spec := runningSpec("adopt-loading-removed", engine.serve(t))
	spec.Sleepable = true
	e, driver, log := adoptRunning(t, spec)

	engine.waitCalls(t, "GET /health", 2, 10*time.Second)
	e.ApplyUpdate(context.Background(), nil, []string{spec.UUID})
	log.waitFor(t, proto.InstStopped, 1)
	waitIdle(t, e, spec.UUID)
	noReport(t, log, proto.InstOptimizing, proto.InstFailed, proto.InstRunning)
	if driver.exists(containerName(spec.UUID)) {
		t.Fatal("the removed instance's container was left behind")
	}
}

// An adopted engine that already answers healthy has served: it is not
// prewarmed again, and a level this agent applied itself is not replaced by
// the boolean probe's answer.
func TestAdoptedHealthySleepableEngineKeepsItsState(t *testing.T) {
	t.Run("new agent process", func(t *testing.T) {
		engine := &adoptEngine{}
		spec := runningSpec("adopt-healthy", engine.serve(t))
		spec.Sleepable = true
		e, _, log := adoptRunning(t, spec)
		log.waitFor(t, proto.InstRunning, 1)
		waitWatched(t, e, spec.UUID)
		if n := engine.called("POST /sleep") + engine.called("POST /wake_up"); n != 0 {
			t.Fatalf("a serving engine was prewarmed again: %v", engine.calls)
		}
		e.mu.Lock()
		process := e.processOfLocked(spec.UUID)
		e.mu.Unlock()
		if !process.sleepKnown || process.sleepLevel != 0 || !process.prewarmed {
			t.Fatalf("process facts after adoption = %+v", process)
		}
		noReport(t, log, proto.InstOptimizing, proto.InstFailed)
	})
	// Only an API server that is not there yet means loading. An engine
	// that is slow to answer or answers 503 at adoption is up and may be
	// serving, so a cold sleep/wake would cut its requests in flight.
	for _, tc := range []struct {
		name string
		set  func(*adoptEngine)
	}{
		{"health times out once", func(a *adoptEngine) { a.healthStalls = 1 }},
		{"health answers 503 twice", func(a *adoptEngine) { a.healthBusy = 2 }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			engine := &adoptEngine{}
			tc.set(engine)
			spec := runningSpec("adopt-slow-"+strings.ReplaceAll(tc.name, " ", "-"), engine.serve(t))
			spec.Sleepable = true
			e, _, log := adoptRunning(t, spec)
			log.waitFor(t, proto.InstRunning, 1)
			waitWatched(t, e, spec.UUID)
			if n := engine.called("POST /sleep") + engine.called("POST /wake_up"); n != 0 {
				t.Fatalf("a serving engine slow to answer at adoption was prewarmed again: %v", engine.calls)
			}
			e.mu.Lock()
			process := e.processOfLocked(spec.UUID)
			e.mu.Unlock()
			if !process.sleepKnown || process.sleepLevel != 0 || !process.prewarmed {
				t.Fatalf("process facts after adoption = %+v", process)
			}
			noReport(t, log, proto.InstOptimizing, proto.InstFailed)
		})
	}
	t.Run("known L2 kept on a re-adopt", func(t *testing.T) {
		engine := &adoptEngine{asleep: true}
		spec := runningSpec("adopt-known-l2", engine.serve(t))
		spec.Sleepable = true
		spec.DesiredSleep = 2
		driver := newLivenessDriver()
		driver.containers[containerName(spec.UUID)] = &livenessContainer{running: true}
		e, log := newLivenessEngine(t, driver)
		e.mu.Lock()
		e.setSleepLevelLocked(spec.UUID, 2)
		e.processLocked(spec.UUID).prewarmed = true
		e.mu.Unlock()
		e.SetDesiredFull(context.Background(), []proto.InstanceDesiredState{spec})
		running := log.waitFor(t, proto.InstRunning, 1)
		waitIdle(t, e, spec.UUID)
		if running[0].SleepLevel != 2 {
			t.Fatalf("re-adopted sleeper reported level %d, want 2", running[0].SleepLevel)
		}
		e.mu.Lock()
		level := e.processOfLocked(spec.UUID).sleepLevel
		e.mu.Unlock()
		if level != 2 {
			t.Fatalf("known L2 was overwritten with %d", level)
		}
		if n := engine.called("GET /is_sleeping") + engine.called("POST /sleep") + engine.called("POST /wake_up"); n != 0 {
			t.Fatalf("a re-adopt with a known level probed or ordered the engine: %v", engine.calls)
		}
	})
}

// An adopted engine answers healthy but its sleep probe fails. Its level
// is unknown, and reporting it running would guess one, so the startup
// watcher keeps it: a probe that answers on a later round brings it to
// running without a prewarm; one that never answers within the start timeout
// fails it like an engine that never turned healthy.
func TestAdoptedHealthySleepableEngineSleepProbeFailure(t *testing.T) {
	t.Run("transient", func(t *testing.T) {
		engine := &adoptEngine{sleepFailures: 2}
		spec := runningSpec("adopt-probe-transient", engine.serve(t))
		spec.Sleepable = true
		e, _, log := adoptRunning(t, spec)
		engine.waitCalls(t, "GET /is_sleeping", 1, 5*time.Second)
		noReport(t, log, proto.InstOptimizing, proto.InstFailed)
		if !inFlight(e, spec.UUID) {
			t.Fatal("the adoption attempt ended on a failed sleep probe: nothing watches the instance")
		}
		running := log.waitFor(t, proto.InstRunning, 1)
		waitWatched(t, e, spec.UUID)
		if running[0].SleepLevel != 0 || engine.called("GET /is_sleeping") != 3 {
			t.Fatalf("running = %+v after probes %v", running[0], engine.calls)
		}
		if n := engine.called("POST /sleep") + engine.called("POST /wake_up"); n != 0 {
			t.Fatalf("a serving engine was prewarmed again: %v", engine.calls)
		}
		noReport(t, log, proto.InstOptimizing, proto.InstFailed)
	})
	t.Run("never answers", func(t *testing.T) {
		engine := &adoptEngine{sleepBroken: true}
		spec := runningSpec("adopt-probe-broken", engine.serve(t))
		spec.Sleepable = true
		spec.StartTimeout = 1
		e, driver, log := adoptRunning(t, spec)
		failed := log.waitFor(t, proto.InstFailed, 1)
		f := failed[0].RuntimeFailure
		if f == nil || f.Code != proto.ErrorEngineHealthTimeout || !strings.Contains(f.Detail, "/is_sleeping") {
			t.Fatalf("broken sleep probe failure = %+v (%+v)", failed[0], f)
		}
		noReport(t, log, proto.InstOptimizing, proto.InstRunning)
		waitIdle(t, e, spec.UUID)
		if driver.exists(containerName(spec.UUID)) {
			t.Fatal("the failed instance's container was not reclaimed")
		}
	})
}

// An API port nothing is bound to yet (vLLM before its server starts) is
// refused: that, too, is an engine still loading.
func TestAdoptedEngineOnARefusedPortIsLoading(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := listener.Addr().(*net.TCPAddr).Port
	_ = listener.Close()
	e, _ := newLivenessEngine(t, newLivenessDriver())
	if !e.adoptedEngineLoading(context.Background(), runningSpec("refused", port)) {
		t.Fatal("a refused API port was taken for an engine that has served")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if e.adoptedEngineLoading(ctx, runningSpec("refused", port)) {
		t.Fatal("a cancelled adoption decided the engine is loading")
	}
}
