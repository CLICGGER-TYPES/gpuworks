//go:build linux && dqlite

package cluster

import (
	"bytes"
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/canonical/go-dqlite/v3/client"
)

func TestRateLimitedDriverLogFunc(t *testing.T) {
	var buf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	current := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	logFn := newRateLimitedDriverLogFunc("normal", 42, "127.0.0.1:9001", logger, 5*time.Second, func() time.Time {
		return current
	})

	// LogNone must be dropped completely.
	logFn(client.LogNone, "sql trace: %s", "SELECT 1")
	if buf.Len() != 0 {
		t.Fatalf("LogNone produced output: %s", buf.String())
	}

	// First warning emits immediately.
	logFn(client.LogWarn, "server %s: %v", "127.0.0.1:9004", "member key is not authorized for transport")
	lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
	if len(lines) != 1 || !strings.Contains(lines[0], "level=WARN") || !strings.Contains(lines[0], "member key is not authorized for transport") {
		t.Fatalf("unexpected first warning line: %q", buf.String())
	}

	// Repeated warnings within the 5s window (including dynamic "attempt N: "
	// prefixes from go-dqlite's connector) share one bucket and are suppressed.
	current = current.Add(1 * time.Second)
	logFn(client.LogWarn, "attempt 1: server %s: %v", "127.0.0.1:9004", "member key is not authorized for transport")
	current = current.Add(2 * time.Second)
	logFn(client.LogWarn, "attempt 2: server %s: %v\n", "127.0.0.1:9004", "member key is not authorized for transport")
	if got := strings.Count(buf.String(), "\n"); got != 1 {
		t.Fatalf("expected suppressed warnings inside window, got %d lines:\n%s", got, buf.String())
	}

	// A different format template emits independently.
	logFn(client.LogDebug, "server %s: connect to reported leader %s", "127.0.0.1:9001", "127.0.0.1:9004")
	if got := strings.Count(buf.String(), "\n"); got != 2 {
		t.Fatalf("expected distinct format template to emit immediately, got %d lines:\n%s", got, buf.String())
	}

	// Once the interval elapses, the next warning emits with suppressed=2.
	current = current.Add(3 * time.Second)
	logFn(client.LogWarn, "server %s: %v", "127.0.0.1:9004", "member key is not authorized for transport")
	lines = strings.Split(strings.TrimSpace(buf.String()), "\n")
	if len(lines) != 3 || !strings.Contains(lines[2], "suppressed=2") {
		t.Fatalf("expected suppressed=2 after window, got:\n%s", buf.String())
	}
}

func TestRateLimitedDriverLogFuncRespectsLoggerLevelAndKeyCap(t *testing.T) {
	var buf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelWarn}))
	current := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	logFn := newRateLimitedDriverLogFunc("leader", 7, "127.0.0.1:9002", logger, 5*time.Second, func() time.Time {
		return current
	})

	// Debug and Info are skipped when logger level is Warn.
	logFn(client.LogDebug, "debug msg %d", 1)
	logFn(client.LogInfo, "info msg %d", 2)
	if buf.Len() != 0 {
		t.Fatalf("expected debug/info to be skipped at Warn level: %s", buf.String())
	}

	// Distinct format strings beyond dqliteDriverLogMaxKeys share an overflow bucket.
	for i := range dqliteDriverLogMaxKeys + 10 {
		logFn(client.LogWarn, fmt.Sprintf("unique-template-%d %%s", i), "x")
	}
	// First dqliteDriverLogMaxKeys unique keys + 1st overflow emit; remaining 9 overflow are rate-limited.
	wantLines := dqliteDriverLogMaxKeys + 1
	if got := strings.Count(buf.String(), "\n"); got != wantLines {
		t.Fatalf("expected %d lines under key cap, got %d", wantLines, got)
	}
}
