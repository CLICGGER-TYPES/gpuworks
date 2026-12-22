package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/testenv/memdb"
	"gpuworks.ai/gpuworks/pkg/model/modelmetadata"
)

const offlineCommit = "25d1d1fa49de445ab1f3a41f3537d7dad222826e"

func registerPathRig(t *testing.T, name string, answer func(params map[string]any) (json.RawMessage, error)) (*apiHandlers, *store.Store) {
	t.Helper()
	st, err := store.Open(memdb.DSN(t, name), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if _, err := st.RegisterNode("node-1", store.HashToken("t"), "node"); err != nil {
		t.Fatal(err)
	}
	calls := 0
	t.Cleanup(func() {
		if calls != 1 {
			t.Errorf("inspected the directory %d times, want 1", calls)
		}
	})
	return &apiHandlers{d: Deps{Store: st, CallNode: func(_ context.Context, _, method string, params any) (json.RawMessage, error) {
		if method != proto.RPCModelInspectDir {
			t.Fatalf("unexpected rpc %s", method)
		}
		calls++
		return answer(params.(map[string]any))
	}}}, st
}

func registerPath(t *testing.T, h *apiHandlers, id uint) {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, fmt.Sprintf("/api/v1/models/%d/register-path", id), strings.NewReader(`{"node_uuid":"node-1","path":"/models/Qwen3"}`))
	req = req.WithContext(chiRouteContext(req.Context(), map[string]string{"id": fmt.Sprint(id)}))
	rec := httptest.NewRecorder()
	h.registerModelPath(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
	}
}

// A Hugging Face model registered while offline has no metadata; registering
// the directory copied onto a node fills it from the directory, and pins the
// commit the huggingface download left there.
func TestRegisterPathCompletesAnOfflineModelFromItsCopy(t *testing.T) {
	var asked map[string]any
	h, st := registerPathRig(t, "api_register_path_complete", func(params map[string]any) (json.RawMessage, error) {
		asked = params
		report := modelmetadata.Report{
			Entries:   []modelmetadata.Entry{{Path: ".", Format: "transformers"}},
			ConfigRaw: `{"architectures":["Qwen3ForCausalLM"],"model_type":"qwen3","torch_dtype":"bfloat16","max_position_embeddings":40960}`,
			README:    "# Qwen3",
		}
		return json.Marshal(modelmetadata.DirInspection{Path: "/models/Qwen3", SizeBytes: 4096, Revision: offlineCommit, Report: report, Findings: report.Findings()})
	})
	model, err := st.UpsertModel(&store.Model{Source: "huggingface", SourceID: "Qwen/Qwen3-8B", Revision: "main", Name: "Qwen3"})
	if err != nil {
		t.Fatal(err)
	}
	registerPath(t, h, model.ID)
	if len(asked) != 2 || asked["local_registration"] != true || asked["path"] != "/models/Qwen3" {
		t.Fatalf("the node was not asked for the directory's metadata: %v", asked)
	}
	got, err := st.GetModel(model.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Arch != "Qwen3ForCausalLM" || got.WeightBytes != 4096 || got.ContextLength != 40960 || got.README != "# Qwen3" || got.Meta == "" || got.Precision != "bfloat16" {
		t.Fatalf("model after register-path = %+v", got)
	}
	if got.Revision != offlineCommit {
		t.Fatalf("revision = %q, want the download's commit", got.Revision)
	}
}

// A model that has its metadata keeps it: the directory fills only what is
// missing. Registration still inspects the selected directory.
func TestRegisterPathKeepsTheMetadataAModelHas(t *testing.T) {
	var asked map[string]any
	h, st := registerPathRig(t, "api_register_path_keep", func(params map[string]any) (json.RawMessage, error) {
		asked = params
		return inspectionAnswer(t, "/models/Qwen3", 4096, recognizedReport), nil
	})
	model, err := st.UpsertModel(&store.Model{Source: "huggingface", SourceID: "Qwen/Qwen3-8B", Revision: offlineCommit, Name: "Qwen3", Arch: "Qwen3ForCausalLM", Meta: `{"model_type":"qwen3"}`, WeightBytes: 8 << 30})
	if err != nil {
		t.Fatal(err)
	}
	registerPath(t, h, model.ID)
	if len(asked) != 2 || asked["local_registration"] != true || asked["path"] != "/models/Qwen3" {
		t.Fatalf("a model with metadata bypassed directory validation: %v", asked)
	}
	got, _ := st.GetModel(model.ID)
	if got.Meta != model.Meta || got.Arch != model.Arch || got.WeightBytes != 8<<30 || got.Revision != offlineCommit {
		t.Fatalf("model after register-path = %+v", got)
	}
}

// A known model's metadata must not let an arbitrary node directory bypass
// validation or create a registered file row.
func TestRegisterPathRejectsInvalidDirectoryMetadataBeforePersisting(t *testing.T) {
	for _, tc := range []struct {
		name        string
		report      *modelmetadata.Report
		check, path string
	}{
		{name: "older agent"},
		{name: "no model", report: &modelmetadata.Report{}, check: modelmetadata.CheckNoModelEntry},
		{name: "component", report: &modelmetadata.Report{Component: true}, check: modelmetadata.CheckModelComponent},
		{name: "incomplete", report: &modelmetadata.Report{Entries: []modelmetadata.Entry{{Path: ".", Incomplete: true, Missing: []string{"missing.safetensors"}}}}, check: modelmetadata.CheckDeclaredFileMissing, path: "missing.safetensors"},
		{name: "multiple", report: &modelmetadata.Report{Entries: []modelmetadata.Entry{{Path: "first"}, {Path: "second"}}}, check: modelmetadata.CheckMultipleModelEntries, path: "first"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, st := registerPathRig(t, "api_register_invalid_"+tc.name, func(params map[string]any) (json.RawMessage, error) {
				if len(params) != 2 || params["local_registration"] != true || params["path"] != "/models/parent" {
					t.Fatalf("unexpected directory inspection: %v", params)
				}
				if tc.report == nil {
					return nil, proto.UnknownRPCMethod(proto.RPCModelInspectDir)
				}
				return inspectionAnswer(t, "/models/parent", 999, *tc.report), nil
			})
			model, err := st.UpsertModel(&store.Model{Source: "huggingface", SourceID: "Qwen/Qwen3-8B", Revision: offlineCommit, Name: "Qwen3", Arch: "Qwen3ForCausalLM", Meta: `{"model_type":"qwen3"}`, WeightBytes: 100})
			if err != nil {
				t.Fatal(err)
			}
			req := httptest.NewRequest(http.MethodPost, "/api/v1/models/1/register-path", strings.NewReader(`{"node_uuid":"node-1","path":"/models/parent"}`))
			req = req.WithContext(chiRouteContext(req.Context(), map[string]string{"id": fmt.Sprint(model.ID)}))
			rec := httptest.NewRecorder()
			h.registerModelPath(rec, req)
			if tc.report == nil {
				requireDirHTTPError(t, rec, http.StatusConflict, messages.ErrorAgentUpgradeRequired)
			} else {
				findings := requireDirHTTPError(t, rec, http.StatusConflict, messages.ErrorModelDirectoryRejected)
				requireFailedFinding(t, findings, tc.check, tc.path, "")
			}
			files, err := st.ModelFilesForModel(model.ID)
			if err != nil || len(files) != 0 {
				t.Fatalf("invalid registration persisted files=%+v err=%v", files, err)
			}
		})
	}
}
