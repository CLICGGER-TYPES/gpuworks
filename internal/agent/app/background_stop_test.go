package app

import (
	"context"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

// heldSource is a node-log source whose one stream carries a line and whose
// Close, which the follower calls as its stream ends, blocks until release:
// a follower still busy with its end-of-stream steps.
type heldSource struct {
	release chan struct{}
	closing chan struct{}
	once    sync.Once
}

type heldStream struct {
	io.Reader
	s *heldSource
}

// Close is called more than once, as a stream's is (by the reader of the
// stream and by the follower); each call waits for release.
func (h heldStream) Close() error {
	h.s.once.Do(func() { close(h.s.closing) })
	<-h.s.release
	return nil
}

func (s *heldSource) Stream(ctx context.Context, _ []string, _ NodeLogPosition) (io.ReadCloser, error) {
	pr, pw := io.Pipe()
	go func() {
		_, _ = io.WriteString(pw, "dockerd[1]: level=warning msg=\"alert 1\"\n")
		<-ctx.Done()
		_ = pw.Close()
	}()
	return heldStream{Reader: pr, s: s}, nil
}

// StartBackground hands back when the work that writes the agent's state
// directory after the agent's context ends has finished: the node-log
// follower, which saves its position as its stream ends. Until then the
// agent has not stopped, and whoever owns the state directory (a test's
// TempDir, an uninstall) must not take it away.
func TestStartBackgroundSaysWhenTheNodeLogFollowerHasStopped(t *testing.T) {
	n := newNodeRuntime(slog.New(slog.NewTextHandler(io.Discard, nil)), nil, filepath.Join(t.TempDir(), "models"), "none", metricsOnlyProber{}, nil)
	source := &heldSource{release: make(chan struct{}), closing: make(chan struct{})}
	n.logs.journal = source
	n.Bind(func(string, any) error { return nil })
	ctx, cancel := context.WithCancel(context.Background())
	stopped := n.StartBackground(ctx, "node-stop")
	t.Cleanup(func() { cancel(); <-stopped })

	cancel()
	select {
	case <-source.closing:
	case <-time.After(10 * time.Second):
		t.Fatal("the follower did not end its stream")
	}
	select {
	case <-stopped:
		t.Fatal("the background work was reported stopped while the follower was still ending its stream")
	case <-time.After(50 * time.Millisecond):
	}
	close(source.release)
	select {
	case <-stopped:
	case <-time.After(10 * time.Second):
		t.Fatal("the background work was never reported stopped")
	}
	// Stopped means the position is on disk and nothing writes after it.
	if _, err := os.Stat(filepath.Join(n.stateDir, nodeLogPositionFile)); err != nil {
		t.Fatalf("position file once stopped: %v", err)
	}
}

// An agent that does not stand for its machine (NoNodeLogs) has no node log
// to follow: no follower runs, so nothing is written to its state directory
// for one, while it runs or after it stops.
func TestAnAgentWithoutNodeLogsKeepsNoPosition(t *testing.T) {
	n := newNodeRuntime(slog.New(slog.NewTextHandler(io.Discard, nil)), nil, filepath.Join(t.TempDir(), "models"), "none", metricsOnlyProber{}, nil)
	n.logs.journal = NoNodeLogs
	n.Bind(func(string, any) error { return nil })
	ctx, cancel := context.WithCancel(context.Background())
	stopped := n.StartBackground(ctx, "node-no-logs")
	select {
	case <-stopped:
	case <-time.After(10 * time.Second):
		t.Fatal("an agent with no node log to follow never reported its follower stopped")
	}
	cancel()
	if left, _ := filepath.Glob(filepath.Join(n.stateDir, nodeLogPositionFile+"*")); len(left) != 0 {
		t.Fatalf("position files of an agent without node logs: %v", left)
	}
}

// waitStopped waits for the background work, but not past its limit: a
// follower that cannot end must not keep the agent from stopping.
func TestWaitStoppedIsBounded(t *testing.T) {
	done := make(chan struct{})
	close(done)
	if !waitStopped(done, time.Second) || !waitStopped(nil, time.Second) {
		t.Fatal("work that had stopped, or was never started, was waited for in vain")
	}
	start := time.Now()
	if waitStopped(make(chan struct{}), 30*time.Millisecond) || time.Since(start) > 5*time.Second {
		t.Fatal("work that never stops was reported stopped, or waited for without bound")
	}
}
