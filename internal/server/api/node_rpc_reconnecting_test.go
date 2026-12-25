package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/rpccontext"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// Every node-scoped read route registered with NODE_RECONNECTING in
// refusalsBeforeWork answers a coded retryable 503 NODE_RECONNECTING with
// Retry-After when CallNode/InspectImage hits W on a silent agent session,
// with its handler ledger opened and zero mutating sends recorded (GWKS-908,
// ADR 0147 decision 2).
func TestNodeReadRPCReconnectingIsARefusalBeforeWork(t *testing.T) {
	reconnecting := func(nodeUUID string) error {
		return messages.Retryable(
			messages.ErrorNodeReconnecting,
			2*time.Second,
			map[string]any{"node": nodeUUID},
			"node "+nodeUUID+" did not answer within 5s; retry shortly",
		).Wrapping(context.DeadlineExceeded)
	}
	var st *store.Store
	rig := newRefusalRig(t, func(d *Deps) {
		st = d.Store
		d.Online = func(string) bool { return true }
		d.NodeCaps = func(string) []string { return []string{proto.CapStorageFiles} }
		d.NodeStreams = &fakeStorageStreams{}
		d.CallNode = func(ctx context.Context, uuid, method string, _ any) (json.RawMessage, error) {
			if !proto.ReadOnlyRPC(method) {
				rpccontext.Sending(ctx, rpccontext.RPCSend)
			}
			return nil, reconnecting(uuid)
		}
		d.InspectImage = func(_ context.Context, _ uint, uuid string) (proto.ImageInspectResult, error) {
			return proto.ImageInspectResult{}, reconnecting(uuid)
		}
	})
	storageID := st.DefaultLocalStorageID()
	if err := st.ApplyStorageStatus(1, proto.StorageStatusReport{Storages: []proto.StorageStatus{{
		ID:       storageID,
		State:    proto.StorageStateReady,
		Path:     "/var/lib/gpuworks",
		Writable: true,
	}}}); err != nil {
		t.Fatal(err)
	}
	evictModel, err := st.UpsertModel(&store.Model{
		Source:      "local",
		SourceID:    "org/evict-check",
		Revision:    "local",
		Name:        "evict-check",
		WeightBytes: 1 << 20,
	})
	if err != nil {
		t.Fatal(err)
	}
	evictFile, err := st.RegisterModelFile(store.FileRef{ModelID: evictModel.ID, StorageID: storageID, NodeID: 1}, "/models/evict-check", 1<<20)
	if err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		route  string
		method string
		path   string
		body   string
	}{
		{
			route:  "GET /api/v1/nodes/{uuid}/fs",
			method: http.MethodGet,
			path:   "/api/v1/nodes/1/fs?path=/",
		},
		{
			route:  "GET /api/v1/images/nodes/{uuid}/runtime-images",
			method: http.MethodGet,
			path:   "/api/v1/images/nodes/1/runtime-images",
		},
		{
			route:  "POST /api/v1/images/nodes/{uuid}/runtime-images/inspect",
			method: http.MethodPost,
			path:   "/api/v1/images/nodes/1/runtime-images/inspect",
			body:   `{"runtime":"docker","ref":"repo/img:v1","identity":"sha256:abc"}`,
		},
		{
			route:  "POST /api/v1/images/{id}/nodes/{uuid}/inspect",
			method: http.MethodPost,
			path:   "/api/v1/images/1/nodes/1/inspect",
		},
		{
			route:  "GET /api/v1/storages/{id}/files",
			method: http.MethodGet,
			path:   fmt.Sprintf("/api/v1/storages/%d/files?node_uuid=1", storageID),
		},
		{
			route:  "POST /api/v1/models/local/preview",
			method: http.MethodPost,
			path:   "/api/v1/models/local/preview",
			body:   `{"node_uuid":"1","path":"/models/demo"}`,
		},
		{
			route:  "POST /api/v1/models/local",
			method: http.MethodPost,
			path:   "/api/v1/models/local",
			body:   `{"node_uuid":"1","path":"/models/demo","name":"demo"}`,
		},
		{
			route:  "POST /api/v1/models/{id}/register-path",
			method: http.MethodPost,
			path:   "/api/v1/models/1/register-path",
			body:   `{"node_uuid":"1","path":"/models/demo"}`,
		},
		{
			route:  "DELETE /api/v1/models/{id}/nodes/{uuid}",
			method: http.MethodDelete,
			path:   fmt.Sprintf("/api/v1/models/%d/nodes/1?file_id=%d&expected_path=%s", evictModel.ID, evictFile.ID, url.QueryEscape(evictFile.Path)),
		},
	}

	for _, tc := range cases {
		rig.watch.reset()
		rec := rig.send(tc.method, tc.path, tc.body)
		if rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("%s: status = %d %s, want 503", tc.route, rec.Code, rec.Body.String())
		}
		if got := rec.Header().Get("Retry-After"); got != "2" {
			t.Fatalf("%s: Retry-After = %q, want 2", tc.route, got)
		}
		var body struct {
			Code   string         `json:"code"`
			Retry  *bool          `json:"retry"`
			Params map[string]any `json:"params"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatalf("%s: decode body %q: %v", tc.route, rec.Body.String(), err)
		}
		if body.Code != messages.ErrorNodeReconnecting || body.Retry == nil || !*body.Retry || body.Params["node"] != "1" {
			t.Fatalf("%s: body = %+v, want code=%s retry=true node=1", tc.route, body, messages.ErrorNodeReconnecting)
		}
		expectRefusalBeforeWork(t, rig.watch, tc.route, messages.ErrorNodeReconnecting)
	}

	// Contrast: a mutating RPC route whose ledger recorded a send turns a
	// refusal into 500 CLUSTER_WRITE_OUTCOME_UNKNOWN without Retry-After.
	rig.watch.reset()
	rec := rig.send(http.MethodPatch, "/api/v1/nodes/1/runtime", `{"runtime":"docker"}`)
	if rec.Code != http.StatusInternalServerError || rec.Header().Get("Retry-After") != "" {
		t.Fatalf("mutating RPC refusal: status=%d Retry-After=%q body=%s, want 500 without Retry-After",
			rec.Code, rec.Header().Get("Retry-After"), rec.Body.String())
	}
	var unknown struct {
		Code string `json:"code"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &unknown); err != nil || unknown.Code != messages.ErrorClusterWriteOutcomeUnknown {
		t.Fatalf("mutating RPC refusal body = %s, want %s", rec.Body.String(), messages.ErrorClusterWriteOutcomeUnknown)
	}
}

func TestNodeEvictWithoutNodeRPCIsARefusalBeforeWork(t *testing.T) {
	var st *store.Store
	rig := newRefusalRig(t, func(d *Deps) {
		st = d.Store
	})
	storageID := st.DefaultLocalStorageID()
	if err := st.ApplyStorageStatus(1, proto.StorageStatusReport{Storages: []proto.StorageStatus{{
		ID:       storageID,
		State:    proto.StorageStateReady,
		Path:     "/var/lib/gpuworks",
		Writable: true,
	}}}); err != nil {
		t.Fatal(err)
	}
	evictModel, err := st.UpsertModel(&store.Model{
		Source:      "local",
		SourceID:    "org/evict-no-rpc",
		Revision:    "local",
		Name:        "evict-no-rpc",
		WeightBytes: 1 << 20,
	})
	if err != nil {
		t.Fatal(err)
	}
	evictFile, err := st.RegisterModelFile(store.FileRef{ModelID: evictModel.ID, StorageID: storageID, NodeID: 1}, "/models/evict-no-rpc", 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	rig.watch.reset()
	path := fmt.Sprintf("/api/v1/models/%d/nodes/1?file_id=%d&expected_path=%s", evictModel.ID, evictFile.ID, url.QueryEscape(evictFile.Path))
	rec := rig.send(http.MethodDelete, path, "")
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d %s, want 503", rec.Code, rec.Body.String())
	}
	var body refusalAnswerBody
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode body %q: %v", rec.Body.String(), err)
	}
	if body.Code != ErrorNodeRPCUnavailable || body.Retry == nil || *body.Retry {
		t.Fatalf("body = %+v, want code=%s retry=false", body, ErrorNodeRPCUnavailable)
	}
	expectRefusalBeforeWork(t, rig.watch, "DELETE /api/v1/models/{id}/nodes/{uuid}", ErrorNodeRPCUnavailable)
}
