package app

import (
	"bytes"
	"encoding/json"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"testing"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
)

func TestCommunityImportConfigureRechecksResources(t *testing.T) {
	r := newImportRig(t)
	raw := importFixture(t, "signed/P1-R12.gpuworks-catalog.tar.gz")
	p, _ := r.preview(t, raw)
	if p.CanDeploy {
		t.Fatal("new store has no capacity")
	}
	node, err := r.db.RegisterNode("h20", "local-token", "node")
	requireImport(t, err)
	ok := true
	requireImport(t, r.db.UpdateNodeStatus("h20", proto.NodeStatus{GPUProbeOK: &ok, GPUs: []proto.GPUInfo{{UUID: "gpu-0", Name: "NVIDIA H20", Vendor: "nvidia", Index: 0, ComputeCapability: "9.0", MemoryTotalBytes: 96 << 30, Healthy: true}}}))
	requireImport(t, r.db.SetNodeState("h20", store.NodeStateOnline))
	img, err := r.db.UpsertImage(&store.Image{ImageRef: p.Image, Engine: "vllm", Enabled: true})
	requireImport(t, err)
	_, err = r.db.UpsertImageNode(&store.ImageNode{NodeID: node.ID, ImageVersionID: img.ID, State: store.ImageStatePresent})
	requireImport(t, err)
	model, err := r.db.UpsertModel(&store.Model{Source: "huggingface", SourceID: "Qwen/Qwen3-8B", Revision: "b968826d9c"})
	requireImport(t, err)
	_, err = r.db.UpsertModelFile(&store.ModelFile{ModelID: model.ID, NodeID: node.ID, State: proto.MFPresent, Path: "/data/qwen"})
	requireImport(t, err)
	ready, _ := r.preview(t, raw)
	if !ready.CanDeploy {
		t.Fatalf("still blocked: %v", ready.Blockers)
	}
	requireImport(t, r.db.SetNodeState("h20", store.NodeStateOffline))
	meta := confirmData(t, ready, "configure")
	w := r.send(r.request(t, raw, meta, "configure", ""))
	expectImport(t, w, 422, messages.ErrorCommunityBlocked)
	if copies, err := r.db.CommunityCopies(t.Context()); err != nil || len(copies) != 0 {
		t.Fatal("silently saved a blocked configure request")
	}
	requireImport(t, r.db.SetNodeState("h20", store.NodeStateOnline))
	result := importResponse(t, r.send(r.request(t, raw, meta, "configure", "")))
	if result.Next != "configure" || result.Reused {
		t.Fatal("wrong intent")
	}
	for table, want := range map[string]int64{"community_operations": 1, "community_copies": 1, "model_files": 1, "models": 1, "image_versions": 1, "deployments": 0, "instances": 0} {
		var count int64
		requireImport(t, r.db.DB().Table(table).Count(&count).Error)
		if count != want {
			t.Fatalf("%s count %d, want %d", table, count, want)
		}
	}
	// Refreshing the caller's role must precede returning a cached success.
	requireImport(t, r.db.DB().Model(&store.User{}).Where("username = ?", "admin").Update("role", "user").Error)
	w = r.send(r.request(t, raw, meta, "configure", ""))
	if w.Code != 403 && w.Code != 401 {
		t.Fatalf("lost management access but got %d", w.Code)
	}
	if bytes.Contains(w.Body.Bytes(), []byte(result.CopyID)) {
		t.Fatal("leaked prior result after demotion")
	}
}

func TestCommunityImportMultipartBoundaries(t *testing.T) {
	r := newImportRig(t)
	raw := importFixture(t, "signed/P1-R12.gpuworks-catalog.tar.gz")
	p, _ := r.preview(t, raw)
	meta := confirmData(t, p, "import_only")
	form := func(parts ...string) *httptest.ResponseRecorder {
		t.Helper()
		var body bytes.Buffer
		writer := multipart.NewWriter(&body)
		for _, field := range parts {
			if field == "file" {
				f, err := writer.CreateFormFile(field, "plan.tar.gz")
				requireImport(t, err)
				_, err = f.Write(raw)
				requireImport(t, err)
			} else if field == "large" {
				requireImport(t, writer.WriteField("metadata", string(make([]byte, (64<<10)+1))))
			} else {
				requireImport(t, writer.WriteField(field, string(meta)))
			}
		}
		requireImport(t, writer.Close())
		req := httptest.NewRequest("POST", "/api/v1/community/imports", &body)
		req.Header.Set("Authorization", "Bearer "+r.token)
		req.Header.Set("Idempotency-Key", "test")
		req.Header.Set("Content-Type", writer.FormDataContentType())
		return r.send(req)
	}
	for _, bad := range [][]string{{"file"}, {"metadata"}, {"file", "metadata", "metadata"}, {"file", "file", "metadata"}, {"url", "file", "metadata"}} {
		expectImport(t, form(bad...), 400, messages.ErrorCommunityRequest)
	}
	expectImport(t, form("file", "large"), 413, messages.ErrorCommunityTooLarge)
	req := r.request(t, raw, meta, "test", "")
	req.Header.Add("Idempotency-Key", "other")
	expectImport(t, r.send(req), 400, messages.ErrorCommunityKey)
	req = r.request(t, raw, meta, "test", `"1"`)
	req.Header.Add("If-Match", `"2"`)
	expectImport(t, r.send(req), 412, messages.ErrorCommunityRevision)
	req = httptest.NewRequest(http.MethodPost, "/api/v1/community/imports", bytes.NewReader(meta))
	req.Header.Set("Authorization", "Bearer "+r.token)
	req.Header.Set("Content-Type", "application/json")
	expectImport(t, r.send(req), 403, messages.ErrorCommunityOffline)
	r.counts(t, 0, 0, 0)
	first := importResponse(t, form("file", "metadata"))
	second := importResponse(t, r.send(r.request(t, raw, meta, "test", "")))
	if second != first {
		t.Fatal("multipart field order changed retry")
	}
	r.counts(t, 1, 1, 1)
	var op store.CommunityOperation
	requireImport(t, r.db.DB().First(&op).Error)
	if op.TicketHash == nil || *op.TicketHash == p.PreviewToken || bytes.Contains(op.Result, []byte(p.PreviewToken)) || !json.Valid(op.Result) {
		t.Fatal("operation persisted a credential or invalid result")
	}
	var response dto.CommunityImportResult
	requireImport(t, json.Unmarshal(op.Result, &response))
	if response != first {
		t.Fatal("unexpected persisted result")
	}
}
