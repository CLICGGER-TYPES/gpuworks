package engine

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/agent/runtime"
	"gpuworks.ai/gpuworks/internal/commandlog"
	"gpuworks.ai/gpuworks/internal/proto"
)

// delayedStartupLogDriver delays or updates startup-stage log reads so tests
// can exercise phase-aligned sampling, slow log reads, and cancellation.
type delayedStartupLogDriver struct {
	*livenessDriver
	outputMu      sync.RWMutex
	output        string
	holdFirst     bool
	ignoreCancel  bool
	stageCalls    atomic.Int32
	stageActive   atomic.Int32
	stageMax      atomic.Int32
	stops         atomic.Int32
	removes       atomic.Int32
	stageStarted  chan struct{}
	stageReturned chan struct{}
	release       chan struct{}
	releaseOnce   sync.Once
}

func newDelayedStartupLogDriver(output string, holdFirst, ignoreCancel bool) *delayedStartupLogDriver {
	return &delayedStartupLogDriver{
		livenessDriver: newLivenessDriver(),
		output:         output,
		holdFirst:      holdFirst,
		ignoreCancel:   ignoreCancel,
		stageStarted:   make(chan struct{}),
		stageReturned:  make(chan struct{}),
		release:        make(chan struct{}),
	}
}

func (d *delayedStartupLogDriver) setOutput(output string) {
	d.outputMu.Lock()
	d.output = output
	d.outputMu.Unlock()
}

func (d *delayedStartupLogDriver) currentOutput() string {
	d.outputMu.RLock()
	defer d.outputMu.RUnlock()
	return d.output
}

func (d *delayedStartupLogDriver) unblock() {
	d.releaseOnce.Do(func() { close(d.release) })
}

func (d *delayedStartupLogDriver) Logs(ctx context.Context, id string, follow bool, tail int) (io.ReadCloser, error) {
	// The startup stage reads the exit-sized tail; other diagnostics use
	// smaller tails and must not consume the held stage sample.
	if tail != exitTailLines {
		return io.NopCloser(strings.NewReader(d.currentOutput())), nil
	}
	active := d.stageActive.Add(1)
	defer d.stageActive.Add(-1)
	for {
		max := d.stageMax.Load()
		if active <= max || d.stageMax.CompareAndSwap(max, active) {
			break
		}
	}
	first := d.stageCalls.Add(1) == 1
	if first {
		close(d.stageStarted)
		if d.holdFirst {
			if d.ignoreCancel {
				<-d.release
			} else {
				select {
				case <-ctx.Done():
					close(d.stageReturned)
					return nil, ctx.Err()
				case <-d.release:
				}
			}
		}
		close(d.stageReturned)
	}
	return io.NopCloser(strings.NewReader(d.currentOutput())), nil
}

func (d *delayedStartupLogDriver) Stop(ctx context.Context, id string) error {
	d.stops.Add(1)
	return d.livenessDriver.Stop(ctx, id)
}

func (d *delayedStartupLogDriver) Remove(ctx context.Context, id string) error {
	d.removes.Add(1)
	return d.livenessDriver.Remove(ctx, id)
}

func closedPort(t *testing.T) int {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := listener.Addr().(*net.TCPAddr).Port
	_ = listener.Close()
	return port
}

// A start that waits minutes for its engine has nothing but the transport
// result to show until the engine binds its API port: connection_refused says
// neither what it is doing nor whether it is progressing. Delayed log output
// that appears after container start must appear on the first 10s heartbeat
// (with credentials redacted and trailing OSC/whitespace lines skipped), and
// consecutive heartbeats must stay identical when the stage has not changed.
func TestStartupHealthWaitingNamesTheEngineStageForFreshStart(t *testing.T) {
	t.Parallel()
	driver := newDelayedStartupLogDriver("", false, false)
	e, log := newLivenessEngine(t, driver)
	spec := runningSpec("health-engine-stage", closedPort(t))
	spec.StartTimeout = 60
	name := containerName(spec.UUID)
	if _, err := driver.Run(t.Context(), runtime.WorkloadSpec{Name: name}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan bool, 1)
	go func() { done <- e.probeAndReportStartup(ctx, spec, name, true, true) }()
	// Simulate an engine that starts printing only a few seconds after launch,
	// including a trailing OSC+whitespace line that must not hide the stage.
	time.AfterFunc(2*time.Second, func() {
		driver.setOutput("Loading model weights\nUsing max model len 262144 (token hf_abcdefghijklmnopqrstuvwxyz0123)\n\x1b]0;title\x07   \n")
	})
	deadline := time.NewTimer(26 * time.Second)
	defer deadline.Stop()
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		var waits []string
		for _, s := range log.snapshot() {
			if s.State == proto.InstStarting && s.Phase == proto.PhaseHealthCheck {
				waits = append(waits, s.Message)
			}
		}
		if len(waits) >= 3 {
			cancel()
			if <-done {
				t.Fatal("cancelled startup declared ready")
			}
			if waits[0] != "waiting for engine health" {
				t.Fatalf("initial report = %q, want the generic startup report", waits[0])
			}
			if waits[1] != waits[2] {
				t.Fatalf("consecutive heartbeats changed for clock ticks: %q", waits)
			}
			if !strings.Contains(waits[1], "result=connection_refused") || !strings.Contains(waits[1], "engine log: Using max model len 262144") {
				t.Fatalf("first heartbeat missed delayed engine stage: %q", waits[1])
			}
			if strings.Contains(waits[1], "hf_") {
				t.Fatalf("engine log line kept a token: %q", waits[1])
			}
			return
		}
		select {
		case <-deadline.C:
			t.Fatal("did not receive two consecutive 10s health reports naming the engine stage")
		case <-ticker.C:
		}
	}
}

// An adopted container may already have served. Its runtime tail has no
// startup boundary, so old serving output must not be shown as current stage;
// the transport diagnostic remains intact.
func TestStartupHealthWaitingNamesTheEngineStageNotForAdoption(t *testing.T) {
	t.Parallel()
	driver := newDelayedStartupLogDriver("old completed request: GET /v1/chat/completions 200\n", false, false)
	e, log := newLivenessEngine(t, driver)
	spec := runningSpec("health-stage-adopted", closedPort(t))
	spec.StartTimeout = 60
	name := containerName(spec.UUID)
	if _, err := driver.Run(t.Context(), runtime.WorkloadSpec{Name: name}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan bool, 1)
	go func() { done <- e.probeAndReportStartup(ctx, spec, name, false, false) }()
	deadline := time.NewTimer(14 * time.Second)
	defer deadline.Stop()
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		var waits []string
		for _, s := range log.snapshot() {
			if s.State == proto.InstStarting && s.Phase == proto.PhaseHealthCheck {
				waits = append(waits, s.Message)
			}
		}
		if len(waits) >= 1 {
			cancel()
			if <-done {
				t.Fatal("cancelled adoption declared ready")
			}
			if !strings.Contains(waits[0], "result=connection_refused") {
				t.Fatalf("adopted wait lost transport diagnostic: %q", waits[0])
			}
			if strings.Contains(waits[0], "engine log:") || strings.Contains(waits[0], "completed request") {
				t.Fatalf("adopted wait showed old serving output as startup stage: %q", waits[0])
			}
			if driver.stageCalls.Load() != 0 {
				t.Fatalf("adoption read the runtime tail %d times, want 0", driver.stageCalls.Load())
			}
			return
		}
		select {
		case <-deadline.C:
			t.Fatal("did not receive an adopted wait report")
		case <-ticker.C:
		}
	}
}

// A slow runtime log read must not hold the readiness loop past the startup
// deadline. The engine becomes healthy while a stage sample is still pending;
// the probe must report running without failing or reclaiming the container.
func TestStartupHealthStageReadDoesNotDelayReadiness(t *testing.T) {
	t.Parallel()
	driver := newDelayedStartupLogDriver("Loading weights\n", true, true)
	e, log := newLivenessEngine(t, driver)
	port := closedPort(t)
	spec := runningSpec("health-stage-delayed", port)
	spec.StartTimeout = 13
	name := containerName(spec.UUID)
	if _, err := driver.Run(t.Context(), runtime.WorkloadSpec{Name: name}); err != nil {
		t.Fatal(err)
	}
	done := make(chan bool, 1)
	go func() { done <- e.probeAndReport(t.Context(), spec, name) }()
	select {
	case <-driver.stageStarted:
	case <-time.After(12 * time.Second):
		t.Fatal("startup stage read was not started")
	}
	// The sample is held longer than the remaining startup budget. The readiness
	// loop must observe the healthy endpoint before that budget expires.
	listener, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", port))
	if err != nil {
		t.Fatal(err)
	}
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})}
	go func() { _ = server.Serve(listener) }()
	defer server.Close()
	select {
	case running := <-done:
		if !running {
			t.Fatal("healthy engine was not reported running")
		}
	case <-time.After(4 * time.Second):
		t.Fatal("blocked stage read delayed readiness")
	}
	if failed := log.states(proto.InstFailed); len(failed) != 0 {
		t.Fatalf("healthy engine reported failed: %+v", failed)
	}
	if stops, removes := driver.stops.Load(), driver.removes.Load(); stops != 0 || removes != 0 {
		t.Fatalf("healthy engine was reclaimed: stops=%d removes=%d", stops, removes)
	}
	driver.unblock()
	select {
	case <-driver.stageReturned:
	case <-time.After(5 * time.Second):
		t.Fatal("stage reader did not exit after the start ended")
	}
}

// A pending stage read is cancelled on exit and must not publish a starting
// report after the caller has cancelled startup.
func TestStartupHealthStageReadIsCancelledWithoutLateReport(t *testing.T) {
	t.Parallel()
	driver := newDelayedStartupLogDriver("Loading weights\n", true, false)
	e, log := newLivenessEngine(t, driver)
	spec := runningSpec("health-stage-cancelled", closedPort(t))
	spec.StartTimeout = 60
	name := containerName(spec.UUID)
	if _, err := driver.Run(t.Context(), runtime.WorkloadSpec{Name: name}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan bool, 1)
	go func() { done <- e.probeAndReport(ctx, spec, name) }()
	select {
	case <-driver.stageStarted:
	case <-time.After(12 * time.Second):
		t.Fatal("startup stage read was not started")
	}
	before := len(log.states(proto.InstStarting))
	cancel()
	if <-done {
		t.Fatal("cancelled startup declared ready")
	}
	select {
	case <-driver.stageReturned:
	case <-time.After(5 * time.Second):
		t.Fatal("stage reader was not cancelled")
	}
	time.Sleep(100 * time.Millisecond)
	if got := len(log.states(proto.InstStarting)); got != before {
		t.Fatalf("cancelled stage read published a late starting report: before=%d after=%d", before, got)
	}
	if failed := log.states(proto.InstFailed); len(failed) != 0 {
		t.Fatalf("cancellation reported failure: %+v", failed)
	}
	if calls := driver.stageCalls.Load(); calls > 1 {
		t.Fatalf("stage reader started %d times concurrently, want at most one outstanding sample", calls)
	}
}

// A genuinely unready engine still reaches its startup timeout with the last
// transport observation even while a stage read is pending.
func TestStartupHealthStageReadStillTimesOutUnreadyEngine(t *testing.T) {
	t.Parallel()
	driver := newDelayedStartupLogDriver("Loading weights\n", true, false)
	e, log := newLivenessEngine(t, driver)
	spec := runningSpec("health-stage-unready", closedPort(t))
	spec.StartTimeout = 10
	name := containerName(spec.UUID)
	if _, err := driver.Run(t.Context(), runtime.WorkloadSpec{Name: name}); err != nil {
		t.Fatal(err)
	}
	started := time.Now()
	if e.probeAndReport(t.Context(), spec, name) {
		t.Fatal("unready engine declared ready")
	}
	select {
	case <-driver.stageStarted:
	default:
		t.Fatal("expected stage read to be in flight before timeout")
	}
	if took := time.Since(started); took > 14*time.Second {
		t.Fatalf("pending stage read delayed timeout by %s", took)
	}
	failed := log.states(proto.InstFailed)
	if len(failed) != 1 || failed[0].RuntimeFailure == nil || failed[0].RuntimeFailure.Code != proto.ErrorEngineHealthTimeout || !strings.Contains(failed[0].Message, "result=connection_refused") {
		t.Fatalf("reports = %+v", log.snapshot())
	}
	select {
	case <-driver.stageReturned:
	case <-time.After(5 * time.Second):
		t.Fatal("pending stage reader was not cancelled on timeout")
	}
	driver.unblock()
}

// The engine's line is displayed in the status message, so terminal control
// strings, raw controls, bidi controls and line separators must not pass
// through, pure-OSC/whitespace lines become empty, and the line stays bounded
// after redaction can expand it.
func TestStartupStageTextIsDisplaySafe(t *testing.T) {
	line := "\x1b]0;title\x07\x1b[31mLoading\x1b[0m\u202E \u2028 " + strings.Repeat("x", 400)
	got := stageText(line)
	if !strings.HasPrefix(got, "Loading ") || strings.ContainsAny(got, "\x1b\x07\u202E\u2028") {
		t.Fatalf("stage text is not display-safe: %q", got)
	}
	if len([]rune(got)) > 301 || !strings.HasSuffix(got, "…") {
		t.Fatalf("stage text is not bounded: %d runes, %q", len([]rune(got)), got)
	}
	if blank := stageText("\x1b]0;title\x07   \t "); blank != "" {
		t.Fatalf("pure OSC + whitespace line = %q, want empty", blank)
	}
	redacted := commandlog.Redact(strings.Repeat("x", 292) + " --token=secret-value")
	if !strings.Contains(redacted, "<redacted>") || len([]rune(redacted)) <= 300 {
		t.Fatalf("test input was not expanded by redaction: %q", redacted)
	}
	if got := stageText(redacted); len([]rune(got)) != 301 || !strings.HasSuffix(got, "…") {
		t.Fatalf("redaction-expanded line is not bounded: %q", got)
	}
}
