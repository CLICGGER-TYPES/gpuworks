package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"gpuworks.ai/gpuworks/internal/agent/modelscan"
	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/pkg/model/modelmetadata"
)

func TestLocalRecoveryHTTP(t *testing.T) {
	st := modelEvictionStore(t, "scope")
	root := t.TempDir()
	scope, err := st.CreateStorage(&store.Storage{Name: "recovery", Type: proto.StorageLocal, Path: root, Enabled: true, AllNodes: true}, nil)
	if err != nil {
		t.Fatal(err)
	}
	var nodes []*store.Node
	for _, name := range []string{"llama", "whisper"} {
		n, err := st.RegisterNode(name, store.HashToken(name), name)
		if err != nil {
			t.Fatal(err)
		}
		if err := st.ApplyStorageStatus(n.ID, proto.StorageStatusReport{Storages: []proto.StorageStatus{{ID: scope.ID, Path: root, State: proto.StorageStateReady, Writable: true}}}); err != nil {
			t.Fatal(err)
		}
		nodes = append(nodes, n)
	}
	write := func(path, body string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write(filepath.Join(root, "pipeline", "model_index.json"), `{"_class_name":"ExamplePipeline","encoder":["transformers","Encoder"]}`)
	component := filepath.Join(root, "pipeline", "encoder")
	model := filepath.Join(root, "weights")
	for _, p := range []string{component, model} {
		write(filepath.Join(p, "config.json"), `{"architectures":["LlamaForCausalLM"]}`)
		write(filepath.Join(p, "model.safetensors"), "weights")
	}
	scoped := true
	h := apiHandlers{d: Deps{Store: st, CallNode: func(ctx context.Context, node, method string, params any) (json.RawMessage, error) {
		p := params.(map[string]any)
		if method != proto.RPCModelInspectDir || p["storage_id"] != scope.ID {
			t.Fatalf("wrong scope %s %#v", method, p)
		}
		path := p["path"].(string)
		report, err := modelscan.ParseMetadataWithin(ctx, root, path)
		if err != nil {
			return nil, err
		}
		reply := modelmetadata.DirInspection{Path: path, SizeBytes: 10, Report: report, Findings: report.Findings()}
		if scoped {
			reply.StorageID = scope.ID
		}
		return json.Marshal(reply)
	}}}
	call := func(preview, force bool, node, path string, want int) map[string]any {
		t.Helper()
		payload := map[string]any{"node_uuid": node, "path": path, "storage_id": scope.ID}
		handler := h.previewLocalModel
		if !preview {
			payload["create_only"] = true
			payload["force"] = force
			handler = h.registerLocalModel
		}
		b, _ := json.Marshal(payload)
		w := httptest.NewRecorder()
		handler(w, httptest.NewRequest("POST", "/", bytes.NewReader(b)))
		if w.Code != want {
			t.Fatalf("%s: %d %s, want %d", path, w.Code, w.Body.String(), want)
		}
		var v map[string]any
		if err := json.Unmarshal(w.Body.Bytes(), &v); err != nil {
			t.Fatal(err)
		}
		return v
	}
	call(true, false, nodes[0].UUID, component, 400)
	call(false, false, nodes[0].UUID, component, 400)
	forced := call(false, true, nodes[0].UUID, component, 400)
	if forced["code"] != messages.ErrorModelDirectoryRejected || forced["params"].(map[string]any)["forceable"] != false {
		t.Fatalf("known component can be forced: %v", forced)
	}
	scoped = false
	call(false, false, nodes[0].UUID, model, 400)
	scoped = true
	call(true, false, nodes[0].UUID, model, 200)
	first := call(false, false, nodes[0].UUID, model, 201)
	write(filepath.Join(model, "config.json"), `{"architectures":["WhisperForConditionalGeneration"]}`)
	refused := call(false, false, nodes[1].UUID, model, 409)
	if refused["code"] != ErrorModelSourceIDTaken || refused["params"].(map[string]any)["model_id"] != first["id"] {
		t.Fatalf("conflict: %v", refused)
	}
	write(filepath.Join(model, "config.json"), `{"architectures":["LlamaForCausalLM"]}`)
	if other := call(false, false, nodes[1].UUID, model, 201); other["id"] != first["id"] {
		t.Fatalf("inconsistent identity: %v", other)
	}
}

func TestLocalRecoveryCorrectsLegacyStorageThroughRegisterPath(t *testing.T) {
	st := modelEvictionStore(t, "reassign")
	m, n := modelEvictionFixture(t, st)
	other, err := st.RegisterNode("peer", store.HashToken("peer"), "peer")
	if err != nil {
		t.Fatal(err)
	}
	a := st.DefaultLocalStorageID()
	root := t.TempDir()
	b, err := st.CreateStorage(&store.Storage{Name: "actual", Type: proto.StorageLocal, Enabled: true, Path: root, AllNodes: true}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.ApplyStorageStatus(n.ID, proto.StorageStatusReport{Storages: []proto.StorageStatus{{ID: a, Path: "/old"}, {ID: b.ID, Path: root, State: proto.StorageStateReady, Writable: true}}}); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(root, "model")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	for name, data := range map[string]string{"config.json": `{"architectures":["LlamaForCausalLM"]}`, "model.safetensors": "fixture"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	original := store.FileRef{ModelID: m.ID, StorageID: a, NodeID: n.ID}
	old, err := st.RegisterModelFile(original, dir, 10)
	if err != nil {
		t.Fatal(err)
	}
	peer, err := st.RegisterModelFile(store.FileRef{ModelID: m.ID, StorageID: a, NodeID: other.ID}, "/elsewhere", 12)
	if err != nil {
		t.Fatal(err)
	}
	scoped := false
	router, token := modelEvictionRouter(t, st, func(ctx context.Context, node, method string, params any) (json.RawMessage, error) {
		if method != proto.RPCModelInspectDir {
			return nil, fmt.Errorf("unexpected %s", method)
		}
		report, err := modelscan.ParseMetadataWithin(ctx, root, dir)
		if err != nil {
			return nil, err
		}
		reply := modelmetadata.DirInspection{Path: dir, Report: report, SizeBytes: 10}
		if id, ok := params.(map[string]any)["storage_id"]; ok && scoped {
			reply.StorageID = id.(uint)
		}
		return json.Marshal(reply)
	})
	for _, want := range []int{409, 200} {
		body, _ := json.Marshal(map[string]any{"node_uuid": n.UUID, "storage_id": b.ID, "path": dir})
		r := httptest.NewRequest("POST", fmt.Sprintf("/api/v1/models/%d/register-path", m.ID), bytes.NewReader(body))
		r.Header.Set("Authorization", "Bearer "+token)
		w := httptest.NewRecorder()
		router.ServeHTTP(w, r)
		if w.Code != want {
			t.Fatalf("scoped %v: %d %s", scoped, w.Code, w.Body)
		}
		if !scoped {
			if _, err := st.ModelFileAt(original); err != nil {
				t.Fatal(err)
			}
		}
		scoped = true
	}
	moved, err := st.ModelFileByID(old.ID)
	if err != nil || moved.StorageID != b.ID || moved.ModelID != m.ID || moved.Path != dir {
		t.Fatalf("moved: %+v %v", moved, err)
	}
	preserved, err := st.ModelFileByID(peer.ID)
	if err != nil || preserved.StorageID != a || preserved.Path != "/elsewhere" {
		t.Fatalf("peer: %+v %v", preserved, err)
	}
}
