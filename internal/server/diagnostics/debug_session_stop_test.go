package diagnostics

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/debuglog"
	"gpuworks.ai/gpuworks/internal/logthrottle"
	"gpuworks.ai/gpuworks/internal/proto"
)

type blockingStartNodes struct {
	entered chan struct{}
}

func (b *blockingStartNodes) Online(string) bool { return true }

func (b *blockingStartNodes) CallNode(ctx context.Context, _ string, method string, _ any) (json.RawMessage, error) {
	if method == proto.RPCDebugStart {
		select {
		case b.entered <- struct{}{}:
		default:
		}
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return json.RawMessage(`{}`), nil
}

type staticScope struct{ nodes []string }

func (s staticScope) DeploymentNodes([]uint) ([]string, error) { return s.nodes, nil }
func (s staticScope) UnknownDeployment([]uint) (uint, bool)    { return 0, false }
func (s staticScope) UnknownNode([]string) (string, bool)      { return "", false }

func TestStartDebugCancelsNodeCallsWhenTermEnds(t *testing.T) {
	nodes := &blockingStartNodes{entered: make(chan struct{}, 1)}
	log, tee, _ := debuglog.NewLogger(slog.NewTextHandler(io.Discard, nil), logthrottle.Options{})
	m := NewManager(t.TempDir(), tee, nodes, staticScope{nodes: []string{"node-1"}}, log)
	termCtx, cancelTerm := context.WithCancel(context.Background())
	termDone := make(chan struct{})
	go func() {
		defer close(termDone)
		m.RunTerm(termCtx, time.Second)
	}()
	// Wait until RunTerm installs m.term.
	deadline := time.Now().Add(2 * time.Second)
	for {
		m.mu.Lock()
		installed := m.term != nil
		m.mu.Unlock()
		if installed {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("RunTerm did not install term context")
		}
		time.Sleep(5 * time.Millisecond)
	}

	started := make(chan DebugSession, 1)
	go func() {
		s, err := m.StartDebug(context.Background(), DebugRequest{NodeUUIDs: []string{"node-1"}, StartedBy: "admin"})
		if err != nil {
			t.Errorf("StartDebug returned unexpected error: %v", err)
			return
		}
		started <- s
	}()
	select {
	case <-nodes.entered:
	case <-time.After(2 * time.Second):
		t.Fatal("StartDebug did not call RPCDebugStart on node")
	}

	begin := time.Now()
	cancelTerm()
	select {
	case s := <-started:
		if len(s.Nodes) != 1 || s.Nodes[0].State != "failed" {
			t.Fatalf("node result = %+v, want failed after term cancel", s.Nodes)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("StartDebug stalled waiting for unresponsive node after term ended")
	}
	<-termDone
	if took := time.Since(begin); took > 2*time.Second {
		t.Fatalf("StartDebug took %s after term end, want < 2s", took)
	}
}
