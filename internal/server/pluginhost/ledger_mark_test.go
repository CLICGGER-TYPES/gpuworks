package pluginhost

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/rpccontext"
	"gpuworks.ai/gpuworks/pkg/extapi"
	"gpuworks.ai/gpuworks/pkg/pluginsdk"
)

// ledgerCall sends a call of method to plugin id on a context of its own
// with a write ledger opened, as a plugin route's request carries one, and
// returns what the call failed with and how many calls it marked.
func ledgerCall(h *Host, id, method string, sign Signer) (int64, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	ctx, ledger, end := rpccontext.OpenLedger(ctx)
	defer end()
	req, _ := http.NewRequestWithContext(ctx, method, "/r/x", nil)
	resp, err := h.DoSigned(ctx, id, req, Class{}, sign)
	if err == nil {
		_ = resp.Body.Close()
	}
	return ledger.Marks(rpccontext.CallSend), err
}

// Every call is marked on the request's write ledger before it is sent,
// whatever its method: a plugin route declares no effect, and a GET may
// write (ADR 0147 decision 3 B).
//
// go test ./internal/server/pluginhost -run TestEveryCallIsMarkedBeforeItIsSent
func TestEveryCallIsMarkedBeforeItIsSent(t *testing.T) {
	h, _ := newTestHost(t, &fakeSpawner{config: okHandler("acme_backup")}, nil, fastTiming())
	_ = h.Start(testSpec(t, "acme_backup"))
	waitStatus(t, h, "acme_backup", inState(StateRunning))
	for _, tc := range []struct {
		method string
		marks  int64
	}{{http.MethodPost, 1}, {http.MethodPut, 1}, {http.MethodPatch, 1}, {http.MethodDelete, 1}, {http.MethodGet, 1}, {http.MethodHead, 1}, {http.MethodOptions, 1}} {
		if marks, err := ledgerCall(h, "acme_backup", tc.method, nil); err != nil || marks != tc.marks {
			t.Fatalf("%s: err %v, marked %d, want %d", tc.method, err, marks, tc.marks)
		}
	}
}

// A busy plugin refuses a call before it is marked: PLUGIN_BUSY says the
// call never left, and the request's ledger stays empty (ADR 0147
// decision 2).
//
// go test ./internal/server/pluginhost -run TestABusyPluginRefusesBeforeTheCallIsMarked
func TestABusyPluginRefusesBeforeTheCallIsMarked(t *testing.T) {
	release := make(chan struct{})
	entered := make(chan struct{}, 1)
	sp := &fakeSpawner{config: func(int) pluginsdk.Config {
		c := sdkConfig("acme_backup")
		c.Handler = http.HandlerFunc(func(_ http.ResponseWriter, _ *http.Request) {
			entered <- struct{}{}
			<-release
		})
		return c
	}}
	h, _ := newTestHost(t, sp, nil, fastTiming())
	spec := testSpec(t, "acme_backup")
	spec.MaxConcurrency = 1
	_ = h.Start(spec)
	waitStatus(t, h, "acme_backup", inState(StateRunning))
	held := make(chan int64, 1)
	go func() {
		marks, _ := ledgerCall(h, "acme_backup", http.MethodPost, nil)
		held <- marks
	}()
	<-entered
	if marks, err := ledgerCall(h, "acme_backup", http.MethodPost, nil); productCode(t, err) != messages.ErrorPluginBusy || marks != 0 {
		t.Fatalf("busy call = %v, marked %d, want PLUGIN_BUSY and nothing marked", err, marks)
	}
	close(release)
	if marks := <-held; marks != 1 {
		t.Fatalf("the call that held the slot marked %d, want 1", marks)
	}
}

// A call refused before it is sent leaves the ledger empty: a plugin the
// host does not know, one that cannot be run now (runFor's refusal), and a
// call the server could not sign. Each is PLUGIN_UNAVAILABLE, a refusal
// (ADR 0147 decision 2).
//
// go test ./internal/server/pluginhost -run TestAPluginNotReachedBeforeTheSendLeavesTheLedgerEmpty
func TestAPluginNotReachedBeforeTheSendLeavesTheLedgerEmpty(t *testing.T) {
	sp := &fakeSpawner{config: okHandler("acme_driver"), spawnErr: func(int) error { return errors.New("exec format error") }}
	timing := fastTiming()
	timing.CrashloopCount, timing.CrashloopRetry = 1, time.Hour
	h, _ := newTestHost(t, sp, nil, timing)
	_ = h.Start(onDemandSpec(t, "acme_driver"))
	waitStatus(t, h, "acme_driver", inState(StateIdle))
	if marks, err := ledgerCall(h, "acme_driver", http.MethodPost, nil); productCode(t, err) != messages.ErrorPluginUnavailable || marks != 0 {
		t.Fatalf("crashlooping plugin = %v, marked %d", err, marks)
	}
	if marks, err := ledgerCall(h, "acme_unknown", http.MethodPost, nil); productCode(t, err) != messages.ErrorPluginUnavailable || marks != 0 {
		t.Fatalf("unknown plugin = %v, marked %d", err, marks)
	}

	h2, _ := newTestHost(t, &fakeSpawner{config: okHandler("acme_backup")}, nil, fastTiming())
	_ = h2.Start(testSpec(t, "acme_backup"))
	waitStatus(t, h2, "acme_backup", inState(StateRunning))
	stale := func(extapi.Digest, []byte, http.Header) error {
		return Unavailable("acme_backup", string(StateRunning), errors.New("plugin build changed since the route was matched"))
	}
	if marks, err := ledgerCall(h2, "acme_backup", http.MethodPost, stale); productCode(t, err) != messages.ErrorPluginUnavailable || marks != 0 {
		t.Fatalf("unsigned call = %v, marked %d", err, marks)
	}
}

// A call that failed after it was marked keeps its mark, so the API does
// not answer it as a refusal: here the plugin's connection went away before
// the request's headers were written, PLUGIN_UNAVAILABLE as before, but
// marked (ADR 0147 decisions 2 and 3 B).
//
// go test ./internal/server/pluginhost -run TestACallThatFailsAfterItIsMarkedStaysMarked
func TestACallThatFailsAfterItIsMarkedStaysMarked(t *testing.T) {
	sp := &fakeSpawner{linger: true, config: okHandler("acme_backup")}
	timing := fastTiming()
	timing.HealthEvery = time.Hour // the broken connection below must not be probed away
	h, _ := newTestHost(t, sp, nil, timing)
	_ = h.Start(testSpec(t, "acme_backup"))
	waitStatus(t, h, "acme_backup", inState(StateRunning))
	conn := h.get("acme_backup").currentRun().conn
	_ = sp.proc(1).serve.Close()
	for deadline := time.Now().Add(5 * time.Second); conn.cc.CanTakeNewRequest(); {
		if time.Now().After(deadline) {
			t.Fatal("the closed connection still takes requests")
		}
		time.Sleep(time.Millisecond)
	}
	if marks, err := ledgerCall(h, "acme_backup", http.MethodPost, nil); productCode(t, err) != messages.ErrorPluginUnavailable || marks != 1 {
		t.Fatalf("a call on a connection gone before the request = %v, marked %d, want PLUGIN_UNAVAILABLE marked once", err, marks)
	}
}
