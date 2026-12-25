//go:build linux && dqlite

package cluster

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// lockedBuffer collects the default logger's records; the helper's reaper
// goroutine may log while the test reads.
type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

func captureDefaultLog(t *testing.T) *lockedBuffer {
	t.Helper()
	logs := &lockedBuffer{}
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })
	return logs
}

// nodeStoppedRecords are the "database node stopped" records in logs.
func nodeStoppedRecords(t *testing.T, logs string) []map[string]any {
	t.Helper()
	var out []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(logs), "\n") {
		if line == "" {
			continue
		}
		var record map[string]any
		if err := json.Unmarshal([]byte(line), &record); err != nil {
			t.Fatalf("log line %q: %v", line, err)
		}
		if record["msg"] == "database node stopped" {
			out = append(out, record)
		}
	}
	return out
}

// Closing a started database stops its process last and says so, with the
// process having exited on the interrupt: the record verification looks for
// to confirm that a server's close reached its last step.
func TestClosingTheDatabaseRecordsTheNodeStopped(t *testing.T) {
	died := expectHelperDeath(t)
	logs := captureDefaultLog(t)
	fakeHelper(t, fakeReady+`exec sleep 60`)
	cfg := DatabaseConfig{Dir: filepath.Join(t.TempDir(), "raft"), Address: "127.0.0.1:9001", Name: "gpuworks.db"}
	db, err := StartDatabase(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	if records := nodeStoppedRecords(t, logs.String()); len(records) != 0 {
		t.Fatalf("a running node was recorded as stopped: %v", records)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	records := nodeStoppedRecords(t, logs.String())
	if len(records) != 1 {
		t.Fatalf("records = %v\n%s", records, logs.String())
	}
	if records[0]["level"] != "INFO" || records[0]["exit"] != "interrupt" {
		t.Fatalf("record = %v", records[0])
	}
	if ms, ok := records[0]["duration_ms"].(float64); !ok || ms < 0 || ms > 2000 {
		t.Fatalf("duration_ms = %v", records[0]["duration_ms"])
	}
	select {
	case err := <-died:
		t.Fatalf("the requested stop was reported as a death: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
}

// A process that ignores the interrupt is killed after the wait, and the
// record says so.
func TestStopDatabaseNodeRecordsAKill(t *testing.T) {
	logs := captureDefaultLog(t)
	fakeHelper(t, `trap '' INT; `+fakeReady+`exec sleep 60`)
	process, _, err := startHelperUntilReady(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := stopDatabaseNode(process, 300*time.Millisecond); err == nil || !strings.Contains(err.Error(), "was killed") {
		t.Fatalf("err = %v", err)
	}
	records := nodeStoppedRecords(t, logs.String())
	if len(records) != 1 || records[0]["exit"] != "killed" {
		t.Fatalf("records = %v", records)
	}
	if ms, ok := records[0]["duration_ms"].(float64); !ok || ms < 300 {
		t.Fatalf("duration_ms = %v, want the wait before the kill", records[0]["duration_ms"])
	}
}

// Closing a started node waits for its helper as long as the node's tier
// gives it (DatabaseConfig.stopWait): a helper that ignores the interrupt on
// slow-storage@100ms is killed after 30 s, not the standard tier's 15 s
// (ADR 0112, decision 10).
//
//	GPUWORKS_TEST_STRICT=1 CGO_ENABLED=0 go test -tags dqlite,nosqlite3 -run TestClosingADatabaseOnASlowTierWaitsItsStretchedHelperStop ./internal/server/cluster/
func TestClosingADatabaseOnASlowTierWaitsItsStretchedHelperStop(t *testing.T) {
	died := expectHelperDeath(t)
	logs := captureDefaultLog(t)
	fakeHelper(t, `trap '' INT; `+fakeReady+`exec sleep 120`)
	cfg := DatabaseConfig{Dir: filepath.Join(t.TempDir(), "raft"), Address: "127.0.0.1:9001", Name: "gpuworks.db", StorageTier: "slow-storage@100ms"}
	if want := 30 * time.Second; cfg.stopWait() != want {
		t.Fatalf("stop wait on %s = %s, want %s", cfg.StorageTier, cfg.stopWait(), want)
	}
	db, err := StartDatabase(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err == nil || !strings.Contains(err.Error(), "was killed") {
		t.Fatalf("Close = %v, want the helper killed after its wait", err)
	}
	records := nodeStoppedRecords(t, logs.String())
	if len(records) != 1 || records[0]["exit"] != "killed" {
		t.Fatalf("records = %v", records)
	}
	if ms, ok := records[0]["duration_ms"].(float64); !ok || ms < 29900 {
		t.Fatalf("duration_ms = %v, want the 30 s wait of the node's tier before the kill", records[0]["duration_ms"])
	}
	select {
	case err := <-died:
		t.Fatalf("the requested stop was reported as a death: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
}
