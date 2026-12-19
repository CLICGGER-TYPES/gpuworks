package hub

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/rpccontext"
)

func silentRPCHub(nodeUUID string, clusterMember bool) (*Hub, *Session) {
	session := &Session{
		NodeUUID: nodeUUID,
		pending:  make(map[uint64]chan proto.Envelope),
		closed:   make(chan struct{}),
	}
	session.sendFn = func(_ string, _ uint64, _ any) error { return nil }
	h := &Hub{
		clusterMember: clusterMember,
		sessions:      map[string]*Session{nodeUUID: session},
	}
	session.hub = h
	return h, session
}

// On a control-plane cluster member, a request-scoped read-only node RPC
// carrying the admission wait budget W (5 s) must answer within W with a coded
// retryable 503 NODE_RECONNECTING refusal while the agent session stays open
// by design during a brief network flap (GWKS-908).
func TestClusterMemberReadOnlyRPCOnSilentSessionReturnsRetryableRefusalAtW(t *testing.T) {
	for _, tc := range []struct {
		name            string
		method          string
		explicitTimeout time.Duration
	}{
		{name: "fs.list with default timeout", method: proto.RPCFSList},
		{name: "runtime-images list with 1m explicit timeout", method: proto.RPCImageRuntimeList, explicitTimeout: time.Minute},
		{name: "runtime-images inspect with 1m explicit timeout", method: proto.RPCImageRuntimeInspect, explicitTimeout: time.Minute},
		{name: "storage files list with 30s explicit timeout", method: proto.RPCStorageFilesList, explicitTimeout: 30 * time.Second},
		{name: "model inspect dir with default timeout", method: proto.RPCModelInspectDir},
		{name: "image inspect with default timeout", method: proto.RPCImageInspect},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				h, sess := silentRPCHub("node-flap", true)
				ctx := rpccontext.WithAdmissionWait(context.Background(), rpccontext.AdmissionWaitBudget)
				if tc.explicitTimeout > 0 {
					var cancel context.CancelFunc
					ctx, cancel = rpccontext.WithTimeout(ctx, tc.explicitTimeout)
					defer cancel()
				}
				start := time.Now()
				_, err := h.CallNode(ctx, "node-flap", tc.method, nil)
				elapsed := time.Since(start)
				if elapsed != rpccontext.AdmissionWaitBudget {
					t.Fatalf("elapsed = %s, want %s (err=%v)", elapsed, rpccontext.AdmissionWaitBudget, err)
				}
				var refusal *messages.Refusal
				if !errors.As(err, &refusal) {
					t.Fatalf("err = %T (%v), want *messages.Refusal", err, err)
				}
				if refusal.Code() != messages.ErrorNodeReconnecting || !refusal.Retry() || refusal.RetryAfter != 2*time.Second {
					t.Fatalf("refusal = code=%q retry=%v after=%s, want %s retry=true after=2s",
						refusal.Code(), refusal.Retry(), refusal.RetryAfter, messages.ErrorNodeReconnecting)
				}
				if got := refusal.Params()["node"]; got != "node-flap" {
					t.Fatalf("refusal params.node = %v, want node-flap", got)
				}
				if !errors.Is(err, context.DeadlineExceeded) {
					t.Fatalf("refusal should wrap context.DeadlineExceeded, got %v", err)
				}
				if sess.isClosed() {
					t.Fatal("silent read RPC refusal must leave the agent session open")
				}
				if pending := len(sess.pending); pending != 0 {
					t.Fatalf("pending RPCs leaked: %d", pending)
				}
			})
		})
	}
}

// Non-read-only RPCs, archive decompression previews (RPCImagePreviewPath),
// background calls without an admission wait budget, and single-server hubs
// keep their full RPC timeout and are not cut at W.
func TestClusterMemberWaitBoundKeepsSlowAndSingleServerTimeouts(t *testing.T) {
	t.Run("non-read-only RPC keeps explicit 1m timeout", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			h, _ := silentRPCHub("node-a", true)
			ctx := rpccontext.WithAdmissionWait(context.Background(), rpccontext.AdmissionWaitBudget)
			ctx, cancel := rpccontext.WithTimeout(ctx, time.Minute)
			defer cancel()
			start := time.Now()
			_, err := h.CallNode(ctx, "node-a", proto.RPCStorageScan, nil)
			if !errors.Is(err, context.DeadlineExceeded) || time.Since(start) != time.Minute {
				t.Fatalf("elapsed=%s err=%v, want 1m DeadlineExceeded", time.Since(start), err)
			}
			var refusal *messages.Refusal
			if errors.As(err, &refusal) {
				t.Fatalf("non-read-only RPC unexpectedly returned refusal: %v", refusal)
			}
		})
	})

	t.Run("RPCImagePreviewPath keeps explicit scan deadline", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			h, _ := silentRPCHub("node-a", true)
			ctx := rpccontext.WithAdmissionWait(context.Background(), rpccontext.AdmissionWaitBudget)
			ctx, cancel := rpccontext.WithTimeout(ctx, proto.ImageArchivePreviewTimeout+5*time.Second)
			defer cancel()
			start := time.Now()
			_, err := h.CallNode(ctx, "node-a", proto.RPCImagePreviewPath, nil)
			want := proto.ImageArchivePreviewTimeout + 5*time.Second
			if !errors.Is(err, context.DeadlineExceeded) || time.Since(start) != want {
				t.Fatalf("elapsed=%s want=%s err=%v", time.Since(start), want, err)
			}
		})
	})

	t.Run("single server keeps 30s default timeout", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			h, _ := silentRPCHub("node-a", false)
			ctx := rpccontext.WithAdmissionWait(context.Background(), rpccontext.AdmissionWaitBudget)
			start := time.Now()
			_, err := h.CallNode(ctx, "node-a", proto.RPCFSList, nil)
			if !errors.Is(err, context.DeadlineExceeded) || time.Since(start) != 30*time.Second {
				t.Fatalf("elapsed=%s err=%v, want 30s DeadlineExceeded", time.Since(start), err)
			}
		})
	})

	t.Run("caller cancellation stays context.Canceled", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			h, _ := silentRPCHub("node-a", true)
			parent, cancel := context.WithCancel(rpccontext.WithAdmissionWait(context.Background(), rpccontext.AdmissionWaitBudget))
			defer cancel()
			go func() {
				time.Sleep(2 * time.Second)
				cancel()
			}()
			start := time.Now()
			_, err := h.CallNode(parent, "node-a", proto.RPCFSList, nil)
			if !errors.Is(err, context.Canceled) || time.Since(start) != 2*time.Second {
				t.Fatalf("elapsed=%s err=%v, want 2s Canceled", time.Since(start), err)
			}
			var refusal *messages.Refusal
			if errors.As(err, &refusal) {
				t.Fatalf("caller cancel should not return refusal: %v", refusal)
			}
		})
	})

	t.Run("read RPC that answers before W succeeds normally", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			h, sess := silentRPCHub("node-a", true)
			done := make(chan struct{})
			sess.sendFn = func(_ string, id uint64, _ any) error {
				go func() {
					defer close(done)
					time.Sleep(3 * time.Second)
					sess.dispatchRPCResp(proto.Envelope{ID: id, D: json.RawMessage(`{"result":{"path":"/","entries":[]}}`)})
				}()
				return nil
			}
			defer func() { <-done }()
			ctx := rpccontext.WithAdmissionWait(context.Background(), rpccontext.AdmissionWaitBudget)
			raw, err := h.CallNode(ctx, "node-a", proto.RPCFSList, nil)
			if err != nil || string(raw) != `{"path":"/","entries":[]}` {
				t.Fatalf("raw=%s err=%v", raw, err)
			}
		})
	})

	t.Run("session close at W boundary preserves sessionClosed rather than NODE_RECONNECTING", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			h, sess := silentRPCHub("node-a", true)
			sess.sendFn = func(_ string, _ uint64, _ any) error {
				time.Sleep(rpccontext.AdmissionWaitBudget)
				return sessionClosed("node-a")
			}
			ctx := rpccontext.WithAdmissionWait(context.Background(), rpccontext.AdmissionWaitBudget)
			_, err := h.CallNode(ctx, "node-a", proto.RPCFSList, nil)
			var refusal *messages.Refusal
			if errors.As(err, &refusal) {
				t.Fatalf("sessionClosed error must not be rewritten to refusal: %v", refusal)
			}
			if err == nil {
				t.Fatal("expected sessionClosed error")
			}
		})
	})
}
