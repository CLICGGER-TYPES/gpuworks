package hub

import (
	"context"
	"errors"
	"log/slog"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	agentconn "gpuworks.ai/gpuworks/internal/agent/conn"
	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/testenv/memdb"
)

// While the server refuses growth, the first connection of a node that has
// never joined is refused with the refusal's code, its smoke check as well,
// and the node keeps the reason; a node that joined before connects. The
// server's log names the refused node and its token's prefix, as it does for
// other refusals. Once nothing is refused the node joins and its refusal is
// cleared.
//
//	go test ./internal/server/hub -run '^TestAFirstJoinIsRefusedWhileTheServerRefusesGrowth$' -count=1 -v
func TestAFirstJoinIsRefusedWhileTheServerRefusesGrowth(t *testing.T) {
	st, err := store.Open(memdb.DSN(t, "hub_first_join"), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	var logs syncBuffer
	h := New(st, slog.New(slog.NewTextHandler(&logs, nil)))
	var refusal atomic.Pointer[messages.ProductError]
	h.SetJoinRefusal(refusal.Load)
	ts := httptest.NewServer(hServe(h))
	defer ts.Close()
	joined, joinedToken, err := st.CreateNodePending("joined")
	if err != nil {
		t.Fatal(err)
	}
	fresh, freshToken, err := st.CreateNodePending("fresh")
	if err != nil {
		t.Fatal(err)
	}

	join := func(uuid, token string) {
		t.Helper()
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		done := make(chan error, 1)
		c := agentconn.New(agentconn.Credentials{ServerURL: ts.URL, NodeToken: token}, nil, noopHandlers{}, emptyProber{}, slog.New(slog.DiscardHandler))
		go func() { done <- c.Run(ctx) }()
		deadline := time.Now().Add(5 * time.Second)
		for !h.Online(uuid) {
			select {
			case err := <-done:
				t.Fatalf("node %s did not join: %v", uuid, err)
			default:
			}
			if time.Now().After(deadline) {
				t.Fatalf("node %s did not join", uuid)
			}
			time.Sleep(10 * time.Millisecond)
		}
		cancel()
		<-done
		for h.Online(uuid) {
			if time.Now().After(deadline.Add(5 * time.Second)) {
				t.Fatalf("node %s kept its session after its agent stopped", uuid)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	refused := func(token string, smoke bool, code string) {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		c := agentconn.New(agentconn.Credentials{ServerURL: ts.URL, NodeToken: token, Smoke: smoke}, nil, noopHandlers{}, emptyProber{}, slog.New(slog.DiscardHandler))
		var rejected *agentconn.RejectError
		if err := c.Run(ctx); !errors.As(err, &rejected) || rejected.Reason != proto.RejectGrowthRefused || rejected.Code != code {
			t.Fatalf("Run (smoke %v) = %v, want a %s rejection with code %s", smoke, err, proto.RejectGrowthRefused, code)
		}
		if events := h.RecentRejects(); len(events) == 0 || events[0].Reason != proto.RejectGrowthRefused {
			t.Fatalf("recent rejects = %+v", events)
		}
	}

	// Nothing refused: a node joins.
	join(joined.UUID, joinedToken)

	refusal.Store(messages.NewProductError("FAKE_OVER_QUOTA", "over the capacity", map[string]any{"over": 2}))
	refused(freshToken, false, "FAKE_OVER_QUOTA")
	logged := []string{`msg="agent session failed"`, "reason=" + proto.RejectGrowthRefused, "node=" + fresh.UUID, "token_prefix=" + freshToken[:8]}
	for deadline := time.Now().Add(5 * time.Second); !logs.lineWith(logged...); {
		if time.Now().After(deadline) {
			t.Fatalf("no log line with %q in:\n%s", logged, logs.String())
		}
		time.Sleep(10 * time.Millisecond)
	}
	refused(freshToken, true, "FAKE_OVER_QUOTA")
	if h.Online(fresh.UUID) || h.SessionCount() != 0 {
		t.Fatalf("a refused node holds a session: online %v, sessions %d", h.Online(fresh.UUID), h.SessionCount())
	}
	row, err := st.NodeByUUID(fresh.UUID)
	if err != nil {
		t.Fatal(err)
	}
	if row.LastRejectReason != proto.RejectGrowthRefused || row.LastRejectAt == nil || row.State != store.NodeStateConnecting || row.LastSeenAt != nil || row.AgentVersion != "" {
		t.Fatalf("refused node = reason %q at %v, state %s, last seen %v, agent %q; want it still never joined, with the refusal kept",
			row.LastRejectReason, row.LastRejectAt, row.State, row.LastSeenAt, row.AgentVersion)
	}
	// A node that joined before reconnects under the same refusal.
	join(joined.UUID, joinedToken)

	refusal.Store(nil)
	join(fresh.UUID, freshToken)
	if row, err := st.NodeByUUID(fresh.UUID); err != nil || row.LastRejectReason != "" || !row.HasJoined() {
		t.Fatalf("joined node = %+v, %v; want its refusal cleared", row, err)
	}
}

// String is what the log holds so far.
func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// lineWith reports whether one line of the log holds every one of subs.
func (b *syncBuffer) lineWith(subs ...string) bool {
	for _, line := range strings.Split(b.String(), "\n") {
		all := true
		for _, sub := range subs {
			all = all && strings.Contains(line, sub)
		}
		if all {
			return true
		}
	}
	return false
}
