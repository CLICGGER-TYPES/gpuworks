package proxy

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/proxy/storeplane"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/testenv/memdb"
)

// The gateway answers a cluster refusal in OpenAI's error body with the
// refusal's code, params and text, and takes Retry-After and the refusal
// header from the type (ADR 0147 decision 2).
func TestWriteClusterRefusalWire(t *testing.T) {
	r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	for _, tc := range []struct {
		name       string
		refusal    *messages.Refusal
		body       string
		retryAfter string
		reason     string
	}{
		{
			name:       "retryable with a reason",
			refusal:    messages.Retryable(messages.ErrorClusterMemberNotReady, 1200*time.Millisecond, map[string]any{"node": "n1"}, "member business service is not ready").Because("generation_changed"),
			body:       `{"error":{"message":"member business service is not ready","type":"server_error","code":"CLUSTER_MEMBER_NOT_READY","param":null,"params":{"node":"n1"}}}`,
			retryAfter: "2",
			reason:     "generation_changed",
		},
		{
			name:    "persistent without a reason",
			refusal: messages.Persistent(messages.ErrorClusterMemberNotReady, nil, "member business service is not ready"),
			body:    `{"error":{"message":"member business service is not ready","type":"server_error","code":"CLUSTER_MEMBER_NOT_READY","param":null}}`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			rec.Header().Set("Retry-After", "9")
			writeClusterRefusal(rec, r, tc.refusal)
			if rec.Code != http.StatusServiceUnavailable || rec.Body.String() != tc.body+"\n" {
				t.Fatalf("status=%d body=%q, want 503 %q", rec.Code, rec.Body.String(), tc.body)
			}
			for name, want := range map[string]string{
				"Content-Type": "application/json", "Retry-After": tc.retryAfter, proto.RefusalHeader: tc.reason,
				"Cache-Control": "no-store", "X-Content-Type-Options": "nosniff",
			} {
				if got := rec.Header().Get(name); got != want {
					t.Errorf("%s = %q, want %q", name, got, want)
				}
			}
			if rec.Header().Get("X-Request-ID") == "" {
				t.Error("the refusal names no request")
			}
		})
	}
}

// clusterRefusingHub refuses every tunnel the way the hub will once a node's
// session is missing (ADR 0147 decision 5): nothing was sent to the node.
type clusterRefusingHub struct{ refusal *messages.Refusal }

func (h clusterRefusingHub) OpenTunnel(context.Context, string, string) (net.Conn, error) {
	return nil, fmt.Errorf("open tunnel: %w", h.refusal)
}
func (clusterRefusingHub) Online(string) bool       { return true }
func (clusterRefusingHub) Reconnecting(string) bool { return false }

// A refusal reaching the reverse proxy's error handler is answered as the
// refusal, not as an upstream failure with the transport's text.
func TestProxyAnswersATunnelRefusalAsTheRefusal(t *testing.T) {
	st, err := store.Open(memdb.DSN(t, "proxy_cluster_refusal"), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := st.Close(); err != nil {
			t.Error(err)
		}
	})
	model, err := st.UpsertModel(&store.Model{Source: "huggingface", SourceID: "org/refused", Revision: "main", Name: "refused"})
	if err != nil {
		t.Fatal(err)
	}
	node, err := st.RegisterNode("refusing-node", store.HashToken("node"), "refusing-node")
	if err != nil {
		t.Fatal(err)
	}
	dep, err := createDeployment(st, &store.Deployment{ModelID: model.ID, NodeID: node.ID, ServedName: "refused", Engine: "vllm", State: "active"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreateInstance(&store.Instance{UUID: "refused-instance", DeploymentID: dep.ID, NodeID: node.ID, State: proto.InstRunning, APIPort: 30000}); err != nil {
		t.Fatal(err)
	}
	apiKey, err := st.InTenant(store.DefaultTenantID).CreateAPIKey("proxy-cluster-refusal", 0)
	if err != nil {
		t.Fatal(err)
	}
	// The cause behind the refusal names a member's address and the
	// network's words: logged, never in the message an API key reads (ADR
	// 0147 decision 3 A).
	cause := errors.New("dial tcp 192.0.2.7:9001: connect: connection refused")
	refusal := messages.Retryable(messages.ErrorClusterMemberNotReady, 3*time.Second, nil, "member business service is not ready").Because("no_business_generation").Wrapping(cause)
	var logs strings.Builder
	p := New(storeplane.New(st), storeNetworks(st), clusterRefusingHub{refusal}, slog.New(slog.NewTextHandler(&logs, nil)), 0)
	t.Cleanup(p.Close)

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"refused"}`))
	req.Header.Set("Authorization", "Bearer "+apiKey)
	rec := httptest.NewRecorder()
	p.Handler()(rec, req)
	want := `{"error":{"message":"member business service is not ready","type":"server_error","code":"CLUSTER_MEMBER_NOT_READY","param":null}}` + "\n"
	if rec.Code != http.StatusServiceUnavailable || rec.Body.String() != want {
		t.Fatalf("status=%d body=%q, want 503 %q", rec.Code, rec.Body.String(), want)
	}
	if got := rec.Header().Get("Retry-After"); got != "3" {
		t.Fatalf("Retry-After = %q, want 3 from the refusal", got)
	}
	if got := rec.Header().Get(proto.RefusalHeader); got != "no_business_generation" {
		t.Fatalf("refusal header = %q, want no_business_generation", got)
	}
	if !strings.Contains(logs.String(), "192.0.2.7:9001") {
		t.Fatalf("the cause was not logged: %s", logs.String())
	}
}
