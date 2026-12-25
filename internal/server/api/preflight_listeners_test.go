package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/testenv/memdb"
)

// The browser may leave at any point of a preflight. Every listener a node
// was asked to open is still told to stop, with its own token, on a call the
// canceled request does not cancel and that ends within five seconds; a stop
// that fails changes nothing in the answer.
func TestPreflightStopsItsListenersAfterTheRequestWasCanceled(t *testing.T) {
	for _, tc := range []struct {
		name string
		// leaveAt is the call during which the request is canceled.
		leaveAt string
		// startB is what node-b answers to the request for its listener; the
		// call fails with the request's cancellation when it is empty.
		startB string
		calls  []string
		codes  []string
	}{
		{
			name: "while probing", leaveAt: "probe node-a", startB: `{"port":29500}`,
			calls: []string{"start node-a", "start node-b", "probe node-a", "probe node-b", "stop node-a", "stop node-b"},
			codes: []string{messages.CheckPreflightProbeFailed, messages.CheckPreflightProbeFailed},
		},
		{
			name: "while a listener opens", leaveAt: "start node-b",
			calls: []string{"start node-a", "start node-b", "stop node-b", "probe node-b", "stop node-a"},
			codes: []string{messages.CheckPreflightListenerFailed, messages.CheckPreflightProbeFailed},
		},
		{
			name: "while a listener opens on another port", leaveAt: "start node-b", startB: `{"port":29501}`,
			calls: []string{"start node-a", "start node-b", "stop node-b", "probe node-b", "stop node-a"},
			codes: []string{messages.CheckPreflightListenerFailed, messages.CheckPreflightProbeFailed},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st, err := store.Open(memdb.DSN(t, "preflight_listeners_test"), bus.New())
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = st.Close() })
			for uuid, host := range map[string]string{"node-a": "10.0.0.1", "node-b": "10.0.0.2"} {
				node, err := st.RegisterNode(uuid, store.HashToken("token-"+uuid), uuid)
				if err != nil {
					t.Fatal(err)
				}
				if err := st.UpdateNodeStatus(node.UUID, proto.NodeStatus{Network: testManagement(host)}); err != nil {
					t.Fatal(err)
				}
			}

			requestCtx, leave := context.WithCancel(context.Background())
			defer leave()
			var calls []string
			opened := map[string]string{}
			callNode := func(ctx context.Context, uuid, method string, params any) (json.RawMessage, error) {
				raw, err := json.Marshal(params)
				if err != nil {
					t.Fatal(err)
				}
				var sent struct {
					Token string `json:"token"`
				}
				if err := json.Unmarshal(raw, &sent); err != nil {
					t.Fatal(err)
				}
				verb := map[string]string{
					proto.RPCNetBenchStart: "start", proto.RPCNetProbe: "probe", proto.RPCNetBenchStop: "stop",
				}[method]
				call := verb + " " + uuid
				calls = append(calls, call)
				if call == tc.leaveAt {
					leave()
				}
				switch verb {
				case "start":
					opened[uuid] = sent.Token
					if uuid == "node-b" {
						if tc.startB == "" {
							return nil, ctx.Err()
						}
						return json.RawMessage(tc.startB), nil
					}
					return json.RawMessage(`{"port":29500}`), nil
				case "probe":
					if ctx.Err() == nil {
						t.Errorf("%s: the probe outlives the canceled request", call)
					}
					return nil, ctx.Err()
				case "stop":
					if requestCtx.Err() == nil {
						t.Errorf("%s: the request was not canceled yet", call)
					}
					if err := ctx.Err(); err != nil {
						t.Errorf("%s: called on an ended context: %v", call, err)
					}
					deadline, bounded := ctx.Deadline()
					if left := time.Until(deadline); !bounded || left > 5*time.Second || left < 2*time.Second {
						t.Errorf("%s: bounded=%v with %s left, want five seconds", call, bounded, left)
					}
					if sent.Token == "" || sent.Token != opened[uuid] {
						t.Errorf("%s: not the token its listener was opened with", call)
					}
					return nil, errors.New("the node did not answer the stop")
				}
				t.Errorf("unexpected method %q", method)
				return nil, errors.New("unexpected method")
			}

			h := apiHandlers{d: Deps{Store: st, Online: func(string) bool { return true }, CallNode: callNode}}
			req := httptest.NewRequest(http.MethodPost, "/api/v1/deployments/preflight",
				strings.NewReader(`{"node_uuids":["node-a","node-b"],"port":29500,"seconds":1}`)).WithContext(requestCtx)
			rec := httptest.NewRecorder()
			h.distributedPreflight(rec, req)

			// The listeners still open at the end are stopped in no order.
			if n := len(calls); n > 2 && strings.HasPrefix(calls[n-2], "stop ") {
				slices.Sort(calls[n-2:])
			}
			if !slices.Equal(calls, tc.calls) {
				t.Errorf("calls = %q, want %q", calls, tc.calls)
			}
			var answer distributedPreflightResponse
			if err := json.Unmarshal(rec.Body.Bytes(), &answer); err != nil {
				t.Fatalf("status=%d body=%s: %v", rec.Code, rec.Body.String(), err)
			}
			var codes []string
			for _, pair := range answer.Pairs {
				codes = append(codes, pair.Code)
			}
			if rec.Code != http.StatusOK || answer.OK || !slices.Equal(codes, tc.codes) {
				t.Errorf("status=%d ok=%v codes=%q, want 200, false and %q", rec.Code, answer.OK, codes, tc.codes)
			}
		})
	}
}
