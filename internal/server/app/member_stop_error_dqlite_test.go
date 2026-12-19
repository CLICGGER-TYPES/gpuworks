//go:build linux && dqlite

package app

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/server/tracecontext"
	"gpuworks.ai/gpuworks/internal/server/traceexport"
	"gpuworks.ai/gpuworks/internal/server/uxrecord"
)

func TestClosedBusinessDrainTracksSubstepAndReportsStopCode(t *testing.T) {
	var logs bytes.Buffer
	log := slog.New(slog.NewTextHandler(&logs, nil))
	st, err := store.Open(filepath.Join(t.TempDir(), "stop-step.db"), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	block := make(chan struct{})
	workers := &businessWorkers{
		app:           &App{},
		acctCancel:    func() {},
		acctDone:      closedChan(),
		metricsCancel: func() {},
		metricsDone:   closedChan(),
		logsCancel:    func() {},
		logsDone:      closedChan(),
	}
	workers.bg.start(func() { <-block })

	setupDone := make(chan struct{})
	close(setupDone)
	gen := &closedBusinessGeneration{
		owner:     &App{store: st, memberState: memberState{businessHTTP: newBusinessHandlerGate()}},
		business:  &App{},
		setupDone: setupDone,
		done:      make(chan struct{}),
		workers:   workers,
	}
	a := &App{log: log, store: st, memberState: memberState{businessHTTP: newBusinessHandlerGate()}}
	if err := a.retainClosedBusiness(gen); err != nil {
		t.Fatal(err)
	}
	defer func() {
		close(block)
		_ = a.stopClosedBusiness(context.Background())
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 80*time.Millisecond)
	defer cancel()
	stopErr := a.stopClosedBusiness(ctx)
	if !errors.Is(stopErr, context.DeadlineExceeded) {
		t.Fatalf("stopClosedBusiness = %v, want DeadlineExceeded", stopErr)
	}
	wrapped := memberStopError(log, "stop_joined_business_generation", a.closedBusinessDrainStep(), "stop joined business generation", stopErr)
	if !errors.Is(wrapped, context.DeadlineExceeded) {
		t.Fatalf("wrapped error lost DeadlineExceeded: %v", wrapped)
	}
	if !strings.Contains(wrapped.Error(), "stop joined business generation") {
		t.Fatalf("wrapped error lost stage text: %v", wrapped)
	}
	var pe *messages.ProductError
	if !errors.As(wrapped, &pe) {
		t.Fatalf("wrapped error has no ProductError: %v", wrapped)
	}
	if pe.Code() != messages.ErrorClusterMemberStopTimedOut {
		t.Fatalf("code = %q, want %q", pe.Code(), messages.ErrorClusterMemberStopTimedOut)
	}
	if pe.Params()["step"] != "stop_joined_business_generation" {
		t.Fatalf("params.step = %v, want stop_joined_business_generation", pe.Params()["step"])
	}
	if pe.Params()["substep"] != "business_workers_stop.background_workers" {
		t.Fatalf("params.substep = %v, want business_workers_stop.background_workers", pe.Params()["substep"])
	}
	logged := logs.String()
	for _, want := range []string{
		`msg="cluster member stop step failed"`,
		"step=stop_joined_business_generation",
		"substep=business_workers_stop.background_workers",
		"code=" + messages.ErrorClusterMemberStopTimedOut,
	} {
		if !strings.Contains(logged, want) {
			t.Fatalf("log missing %q:\n%s", want, logged)
		}
	}
}

func TestWithdrawMemberLogsStepAndCodeOnTimeout(t *testing.T) {
	var logs bytes.Buffer
	log := slog.New(slog.NewTextHandler(&logs, nil))
	st, err := store.Open(filepath.Join(t.TempDir(), "withdraw-step.db"), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	reqTracker := newMaterialRequestTracker()
	if _, ok := reqTracker.begin(); !ok {
		t.Fatal("failed to begin material request")
	}
	defer reqTracker.end()

	a := &App{
		log:   log,
		store: st,
		memberState: memberState{
			enrollment: &enrollmentServer{materialRequests: reqTracker},
		},
	}
	err = a.withdrawMember(40 * time.Millisecond)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("withdrawMember = %v, want DeadlineExceeded", err)
	}
	var pe *messages.ProductError
	if !errors.As(err, &pe) {
		t.Fatalf("withdrawMember error has no ProductError: %v", err)
	}
	if pe.Code() != messages.ErrorClusterMemberStopTimedOut || pe.Params()["step"] != "withdraw_material_requests" {
		t.Fatalf("got code=%q params=%+v, want %q step=withdraw_material_requests", pe.Code(), pe.Params(), messages.ErrorClusterMemberStopTimedOut)
	}
	if !strings.Contains(logs.String(), "step=withdraw_material_requests") || !strings.Contains(logs.String(), "code="+messages.ErrorClusterMemberStopTimedOut) {
		t.Fatalf("log missing step/code:\n%s", logs.String())
	}
}

func TestClosedBusinessDrainBoundsHangingTraceExporter(t *testing.T) {
	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	collector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case entered <- struct{}{}:
		default:
		}
		select {
		case <-r.Context().Done():
		case <-release:
		}
	}))
	defer func() {
		close(release)
		collector.Close()
	}()

	exp := traceexport.New(traceexport.Options{
		Client:     collector.Client(),
		FlushEvery: 10 * time.Millisecond,
		CloseWait:  traceexport.DefaultCloseWait,
	})
	if err := exp.Configure(traceexport.Config{Enabled: true, Endpoint: collector.URL, SampleRatio: 1}); err != nil {
		t.Fatal(err)
	}
	exp.Observe(uxrecord.Request{
		Trace: tracecontext.Span{Trace: tracecontext.TraceID{2}, ID: tracecontext.SpanID{2}, Flags: tracecontext.FlagSampled},
	})
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("exporter did not reach collector")
	}

	st, err := store.Open(filepath.Join(t.TempDir(), "telemetry-drain.db"), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	setupDone := make(chan struct{})
	close(setupDone)
	owner := &App{store: st, memberState: memberState{businessHTTP: newBusinessHandlerGate()}}
	gen := &closedBusinessGeneration{
		owner:     owner,
		business:  &App{telemetry: &telemetryService{exporter: exp}},
		setupDone: setupDone,
		done:      make(chan struct{}),
	}
	start := time.Now()
	gen.BeginStop()
	if err := gen.Wait(context.Background()); err != nil {
		t.Fatalf("drain returned %v", err)
	}
	if took := time.Since(start); took > generationTelemetryCloseWait+time.Second {
		t.Fatalf("drain with hanging trace exporter took %s, want <= %s", took, generationTelemetryCloseWait+time.Second)
	}
}

func closedChan() <-chan struct{} {
	ch := make(chan struct{})
	close(ch)
	return ch
}
