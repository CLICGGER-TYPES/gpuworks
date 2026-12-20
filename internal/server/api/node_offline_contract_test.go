package api

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/messages"
)

// nodeOfflineHubErr simulates hub.nodeNotConnected / hub.sessionClosed: a
// wrapped NODE_OFFLINE ProductError carrying the node UUID param.
func nodeOfflineHubErr(nodeUUID, text string) error {
	return messages.NewProductError(messages.ErrorNodeOffline, text+": "+nodeUUID, map[string]any{"node": nodeUUID})
}

type offlineModelTransfersStub struct {
	ModelTransfers
	err error
}

func (s offlineModelTransfersStub) Probe(context.Context, uint, string, string) error { return s.err }

// Node FS, model/image sync probes, node doctor, node runtime, and node upgrade
// all answer 409 NODE_OFFLINE with the node param when hub reports a missing or
// closed session — never 409 CONFLICT with raw English text (GWKS-916).
func TestNodeEndpointsMapSessionEndedErrorsToNodeOffline(t *testing.T) {
	for _, tc := range []struct {
		name     string
		routeErr error
	}{
		{"node not connected", nodeOfflineHubErr("1", "node not connected")},
		{"session closed mid-RPC", nodeOfflineHubErr("1", "node session closed")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rig := newRefusalRig(t, func(d *Deps) {
				d.Online = func(string) bool { return true }
				d.CallNode = func(context.Context, string, string, any) (json.RawMessage, error) {
					return nil, tc.routeErr
				}
				d.ModelTransfers = offlineModelTransfersStub{err: tc.routeErr}
				d.PeerSync.ProbeImage = func(context.Context, uint, string, string) error {
					return tc.routeErr
				}
			})

			cases := []struct {
				method string
				path   string
				body   string
			}{
				{http.MethodGet, "/api/v1/nodes/1/fs?path=/", ""},
				{http.MethodPost, "/api/v1/models/1/nodes/1/sync/probe", `{"source_node":"2"}`},
				{http.MethodPost, "/api/v1/images/1/nodes/1/sync/probe", `{"source_node":"2"}`},
				{http.MethodPost, "/api/v1/nodes/1/doctor", `{}`},
				{http.MethodPatch, "/api/v1/nodes/1/runtime", `{"runtime":"auto"}`},
				{http.MethodPost, "/api/v1/nodes/1/upgrade", `{}`},
			}
			for _, c := range cases {
				rec := rig.send(c.method, c.path, c.body)
				var got struct {
					Code   string         `json:"code"`
					Error  string         `json:"error"`
					Params map[string]any `json:"params"`
				}
				if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
					t.Fatalf("%s %s: decode %q: %v", c.method, c.path, rec.Body.String(), err)
				}
				if rec.Code != http.StatusConflict || got.Code != messages.ErrorNodeOffline || got.Params["node"] != "1" {
					t.Errorf("%s %s = %d code=%q params=%v body=%s, want 409 %s node=1",
						c.method, c.path, rec.Code, got.Code, got.Params, rec.Body.String(), messages.ErrorNodeOffline)
				}
				if rec.Header().Get("Retry-After") != "" || rec.Header().Get(proto.RefusalHeader) != "" {
					t.Errorf("%s %s: offline 409 carried Retry-After=%q refusal=%q",
						c.method, c.path, rec.Header().Get("Retry-After"), rec.Header().Get(proto.RefusalHeader))
				}
			}
		})
	}
}
