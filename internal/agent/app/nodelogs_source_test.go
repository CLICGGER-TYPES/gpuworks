package app

import (
	"context"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// shadowJournalctl puts a journalctl first on PATH that records its argv
// into the returned file and exits, the way journalctl does when it cannot
// watch the journal.
func shadowJournalctl(t *testing.T) (record string) {
	t.Helper()
	dir := t.TempDir()
	record = filepath.Join(dir, "calls")
	script := "#!/bin/sh\necho \"$@\" >> '" + record + "'\n"
	if err := os.WriteFile(filepath.Join(dir, "journalctl"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	return record
}

func journalctlCalls(t *testing.T, record string) []string {
	t.Helper()
	data, err := os.ReadFile(record)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	return strings.Split(strings.TrimSpace(string(data)), "\n")
}

// An agent given NoNodeLogs follows no journal and starts no process; one
// given nothing follows the host's with journalctl (the control that shows
// the shadowed journalctl is what an agent would run).
func TestNoNodeLogsStartsNoJournalctl(t *testing.T) {
	record := shadowJournalctl(t)
	run := func(source NodeLogSource) {
		n := newNodeRuntime(slog.New(slog.NewTextHandler(io.Discard, nil)), nil, t.TempDir(), "none", metricsOnlyProber{}, nil)
		n.logs.journal = source
		if n.logs.journal == nil {
			n.logs.journal = journald{}
		}
		ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
		defer cancel()
		n.logWork().shipNodeLogs(ctx)
	}

	run(NoNodeLogs)
	if calls := journalctlCalls(t, record); len(calls) != 0 {
		t.Fatalf("NoNodeLogs ran journalctl: %q", calls)
	}

	run(nil)
	calls := journalctlCalls(t, record)
	if len(calls) != 1 || calls[0] != "-f -p warning --merge --show-cursor -u docker -u containerd -u ascend-dmi-service" {
		t.Fatalf("the host's journal follower ran %q, want one journalctl -f", calls)
	}
}

// NoNodeLogs' stream carries nothing and ends with its context.
func TestNoNodeLogsStreamEndsWithItsContext(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	rc, err := NoNodeLogs.Stream(ctx, []string{"docker"}, NodeLogPosition{})
	if err != nil {
		t.Fatal(err)
	}
	defer rc.Close()
	got := make(chan []byte, 1)
	go func() {
		data, _ := io.ReadAll(rc)
		got <- data
	}()
	select {
	case data := <-got:
		t.Fatalf("the stream ended before its context: %q", data)
	case <-time.After(50 * time.Millisecond):
	}
	cancel()
	select {
	case data := <-got:
		if len(data) != 0 {
			t.Fatalf("the stream carried %q", data)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("the stream outlived its context")
	}
}
