package app

import (
	"bytes"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/diagnostics"
	"gpuworks.ai/gpuworks/internal/server/logstore"
)

// GWKS-849: an instance's log in a diagnostics collection is the window's
// lines in the order of the time stamped on them, oldest first. A backlog
// the agent sent after a reconnect stands where its time puts it, and when
// the size bound cuts the log, what is kept is the latest by time, not the
// lines that happened to be stored last.
func TestADiagnosticsInstanceLogIsInTimeOrderAndKeepsTheLatest(t *testing.T) {
	logs, err := logstore.OpenSQLite(filepath.Join(t.TempDir(), "logs.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = logs.Close() })
	const uuid = "0123456789abcdef0123456789abcdef"
	start := time.Date(2026, 3, 1, 23, 58, 30, 0, time.UTC) // line 90 is the first of the next day
	line := func(i int) logstore.Entry {
		return logstore.Entry{Instance: uuid, Node: "node-1", Level: logstore.LevelInfo, Source: logstore.SourceInstance,
			TimeMS: start.Add(time.Duration(i) * time.Second).UnixMilli(), Line: fmt.Sprintf("line %03d", i)}
	}
	// Lines 60..119 reach the server first, the last 30 of them in the next
	// day's table; lines 0..59 are the backlog, stored after them.
	var live, backlog []logstore.Entry
	for i := 60; i < 120; i++ {
		live = append(live, line(i))
	}
	for i := range 60 {
		backlog = append(backlog, line(i))
	}
	other := line(30)
	other.Instance = "fedcba9876543210fedcba9876543210"
	for _, batch := range [][]logstore.Entry{live, backlog, {other}} {
		if err := logs.Append(batch); err != nil {
			t.Fatal(err)
		}
	}
	sources := diagnostics.ServerSources{Logs: logs}
	read := func(from, to int, max int64) (lines []string, truncated bool) {
		t.Helper()
		var out bytes.Buffer
		truncated, err := sources.InstanceLogs(t.Context(), uuid, start.Add(time.Duration(from)*time.Second), start.Add(time.Duration(to)*time.Second), &out, max)
		if err != nil {
			t.Fatal(err)
		}
		for _, l := range strings.Split(strings.TrimSuffix(out.String(), "\n"), "\n") {
			lines = append(lines, l[strings.LastIndex(l, "line "):])
		}
		return lines, truncated
	}
	want := func(from, to int) []string {
		var out []string
		for i := from; i <= to; i++ {
			out = append(out, fmt.Sprintf("line %03d", i))
		}
		return out
	}
	lines, truncated := read(10, 100, 1<<20)
	if truncated || strings.Join(lines, "\n") != strings.Join(want(10, 100), "\n") {
		t.Fatalf("the window's log (truncated %v):\n%s", truncated, strings.Join(lines, "\n"))
	}
	// Room for 20 lines (8 bytes of text and 48 of allowance each).
	lines, truncated = read(0, 119, 20*56)
	if !truncated || strings.Join(lines, "\n") != strings.Join(want(100, 119), "\n") {
		t.Fatalf("the cut log (truncated %v) is not the latest 20 lines:\n%s", truncated, strings.Join(lines, "\n"))
	}
	// The backlog alone was stored last: cut, a window that ends inside it
	// still keeps its own latest lines.
	lines, truncated = read(0, 70, 20*56)
	if !truncated || strings.Join(lines, "\n") != strings.Join(want(51, 70), "\n") {
		t.Fatalf("the cut log of a window (truncated %v):\n%s", truncated, strings.Join(lines, "\n"))
	}
}
