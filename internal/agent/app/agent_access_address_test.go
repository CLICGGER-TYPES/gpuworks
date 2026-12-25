package app

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/agent/gpu"
	"gpuworks.ai/gpuworks/internal/agent/runtime/recording"
	"gpuworks.ai/gpuworks/internal/agentconf"
)

// TestAgentRunRevertsAcrossFastDialFailures verifies that WatchActiveSwitch
// keeps running across fast dial errors (connection refused) and reconnect
// backoff sleeps, and reverts gpuworks-agent.conf to the previous address once
// the 10–20 minute window is entered and the previous server answers entry-proof.
func TestAgentRunRevertsAcrossFastDialFailures(t *testing.T) {
	stateDir := t.TempDir()

	// Find a port that immediately refuses connections.
	deadLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	deadURL := "http://" + deadLn.Addr().String()
	_ = deadLn.Close()

	// Previous server answers real /api/v1/entry-proof and observes agent reconnect.
	reconnectedToPrev := make(chan struct{}, 1)
	prevSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/entry-proof":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"kind": "single", "proof": "valid-hmac-hex"})
		case "/api/v1/agent/connect":
			select {
			case reconnectedToPrev <- struct{}{}:
			default:
			}
			w.WriteHeader(http.StatusServiceUnavailable)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer prevSrv.Close()

	if err := agentconf.Write(stateDir, agentconf.Config{Server: deadURL, Token: "tok-1"}); err != nil {
		t.Fatal(err)
	}
	// Seed an active unconfirmed switch recorded 11 minutes ago (inside 10–20m revert window).
	now := time.Unix(1700000000, 0)
	recRaw, _ := json.Marshal(map[string]any{
		"target":        deadURL,
		"previous":      prevSrv.URL,
		"switched_at":   now.Add(-11 * time.Minute).Unix(),
		"reverts":       0,
		"reported":      false,
		"active_switch": true,
	})
	if err := os.WriteFile(filepath.Join(stateDir, "access-address.json"), recRaw, 0o600); err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	curTime := now
	var sleeps atomic.Int32
	a := New(Config{
		ServerURL: deadURL,
		Token:     "tok-1",
		StateDir:  stateDir,
		Driver:    recording.New(filepath.Join(stateDir, "calls.json")),
		Prober:    gpu.NoAccelerator{},
		NodeLogs:  NoNodeLogs,
	}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	a.now = func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return curTime
	}
	// Keep the agent waiting in reconnect backoff until WatchActiveSwitch cancels
	// the iteration context on revert.
	a.wait = func(ctx context.Context, _ time.Duration) bool {
		sleeps.Add(1)
		<-ctx.Done()
		return false
	}

	runCtx, cancel := context.WithCancel(t.Context())
	defer cancel()
	runDone := make(chan error, 1)
	go func() {
		runDone <- a.Run(runCtx)
	}()

	select {
	case <-reconnectedToPrev:
	case <-time.After(5 * time.Second):
		cancel()
		t.Fatalf("timed out waiting for agent to revert and dial previous server (sleeps=%d)", sleeps.Load())
	}
	cancel()
	<-runDone

	conf, err := agentconf.Load(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	if conf.Server != prevSrv.URL {
		t.Fatalf("reverted SERVER = %q, want %q", conf.Server, prevSrv.URL)
	}
}
