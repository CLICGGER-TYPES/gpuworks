package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/agent/modelscan"
	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/pkg/model/modelmetadata"
)

func requireDirHTTPError(t *testing.T, w *httptest.ResponseRecorder, status int, code string) []dto.ModelDirFinding {
	t.Helper()
	var response struct {
		Code   string `json:"code"`
		Params struct {
			Findings []dto.ModelDirFinding `json:"findings"`
		} `json:"params"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	if w.Code != status || response.Code != code {
		t.Fatalf("want HTTP %d %s, got %d %s", status, code, w.Code, w.Body.String())
	}
	return response.Params.Findings
}

func requireDirError(t *testing.T, err error, code string) []dto.ModelDirFinding {
	t.Helper()
	var productErr *messages.ProductError
	if !errors.As(err, &productErr) || productErr.Code() != code {
		t.Fatalf("want %s, got %v", code, err)
	}
	findings, _ := productErr.Params()["findings"].([]dto.ModelDirFinding)
	return findings
}

func requireFailedFinding(t *testing.T, findings []dto.ModelDirFinding, check, path, detail string) {
	t.Helper()
	for _, f := range findings {
		if f.Check == check && f.Status == proto.CheckFail && f.Path == path && strings.Contains(f.Detail, detail) {
			return
		}
	}
	t.Fatalf("missing failed check %q at %q with detail %q: %+v", check, path, detail, findings)
}

func TestLocalRegistrationRejectsKnownMissingShard(t *testing.T) {
	root := t.TempDir()
	for n, b := range map[string]string{"config.json": `{"architectures":["ExampleForCausalLM"]}`, "model.safetensors.index.json": `{"weight_map":{"a":"part-a.safetensors","b":"part-b.safetensors"}}`, "part-a.safetensors": "weights"} {
		if err := os.WriteFile(filepath.Join(root, n), []byte(b), 0600); err != nil {
			t.Fatal(err)
		}
	}
	report, err := modelscan.ParseMetadata(context.Background(), root)
	if err != nil || len(report.Entries) != 1 || !report.Entries[0].Incomplete {
		t.Fatalf("bad fixture %+v %v", report, err)
	}
	st, err := store.Open(filepath.Join(t.TempDir(), "db"), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	node, err := st.RegisterNode("quality-review", store.HashToken("fixture-token"), "quality-review")
	if err != nil {
		t.Fatal(err)
	}
	h := apiHandlers{d: Deps{Store: st, CallNode: func(ctx context.Context, uuid, method string, params any) (json.RawMessage, error) {
		if method != proto.RPCModelInspectDir {
			t.Fatalf("unexpected %s", method)
		}
		p := params.(map[string]any)
		mount := ""
		if _, scoped := p["storage_id"]; scoped {
			mount = filepath.Dir(root)
		}
		in, err := modelscan.InspectDir(ctx, mount, p["path"].(string))
		if err != nil {
			return nil, err
		}
		return json.Marshal(in)
	}}}
	body, _ := json.Marshal(map[string]string{"node_uuid": node.UUID, "path": root})
	w := httptest.NewRecorder()
	h.registerLocalModel(w, httptest.NewRequest(http.MethodPost, "/api/v1/models/local", strings.NewReader(string(body))))
	shared, err := st.CreateStorage(&store.Storage{Name: "shared", Type: proto.StorageNFS, Enabled: true, AllNodes: true, Path: filepath.Dir(root), Export: "example:/models"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	_, err = h.importOne(context.Background(), shared, node, filepath.Dir(root), dto.StorageImportItem{RelPath: filepath.Base(root), Source: "local", SourceID: "incomplete"})
	storageFindings := requireDirError(t, err, messages.ErrorModelDirectoryRejected)
	requireFailedFinding(t, storageFindings, modelmetadata.CheckDeclaredFileMissing, "part-b.safetensors", "")
	localFindings := requireDirHTTPError(t, w, http.StatusBadRequest, messages.ErrorModelDirectoryRejected)
	requireFailedFinding(t, localFindings, modelmetadata.CheckDeclaredFileMissing, "part-b.safetensors", "")
	if models, err := st.ListModels(); err != nil || len(models) != 0 {
		t.Fatalf("models = %+v, err = %v", models, err)
	}
}

func TestImportAdmissionAcrossEntrypoints(t *testing.T) {
	for _, tc := range []struct {
		name                string
		report              *modelmetadata.Report
		localOK, storageOK  bool
		check, path, detail string
	}{
		{name: "complete", report: &modelmetadata.Report{Entries: []modelmetadata.Entry{{Path: ".", Format: "transformers"}}}, localOK: true, storageOK: true},
		{name: "missing shard", report: &modelmetadata.Report{Entries: []modelmetadata.Entry{{Path: ".", Incomplete: true, Missing: []string{"part-b.safetensors"}}}}, check: modelmetadata.CheckDeclaredFileMissing, path: "part-b.safetensors"},
		{name: "unreadable nested index", report: &modelmetadata.Report{Entries: []modelmetadata.Entry{{Path: ".", Incomplete: true}}, Issues: []modelmetadata.Issue{{Path: "encoder/model.safetensors.index.json", Code: "metadata_unreadable", Detail: "unexpected EOF"}}}, check: "metadata_unreadable", path: "encoder/model.safetensors.index.json", detail: "unexpected EOF"},
		{name: "unknown component", report: &modelmetadata.Report{Entries: []modelmetadata.Entry{{Path: ".", Incomplete: true}}, Issues: []modelmetadata.Issue{{Path: "encoder", Code: "unverified_component", Detail: "custom.Encoder"}}}, check: "unverified_component", path: "encoder", detail: "custom.Encoder"},
		{name: "component only", report: &modelmetadata.Report{Component: true}, check: modelmetadata.CheckModelComponent},
		{name: "multiple entries", report: &modelmetadata.Report{Entries: []modelmetadata.Entry{{Path: "a"}, {Path: "b"}}}, check: modelmetadata.CheckMultipleModelEntries, path: "a"},
		{name: "unknown explicit layout", report: &modelmetadata.Report{}, check: modelmetadata.CheckNoModelEntry},
		{name: "older agent"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, entrance := range []string{"local", "storage"} {
				t.Run(entrance, func(t *testing.T) {
					st, err := store.Open(filepath.Join(t.TempDir(), "db"), bus.New())
					if err != nil {
						t.Fatal(err)
					}
					defer st.Close()
					node, err := st.RegisterNode("node", store.HashToken("token"), "node")
					if err != nil {
						t.Fatal(err)
					}
					root := t.TempDir()
					modelPath := filepath.Join(root, "model")
					// A local adoption and a shared-library import use distinct
					// roots. The local fixture must represent a directory the agent
					// can actually inspect through the local RPC.
					sharedRoot := root
					if entrance == "local" {
						sharedRoot = t.TempDir()
					}
					shared, err := st.CreateStorage(&store.Storage{Name: "shared", Type: proto.StorageNFS, Enabled: true, AllNodes: true, Path: sharedRoot, Export: "example:/models"}, nil)
					if err != nil {
						t.Fatal(err)
					}
					h := apiHandlers{d: Deps{Store: st, CallNode: func(_ context.Context, uuid, method string, params any) (json.RawMessage, error) {
						if uuid != node.UUID {
							t.Fatalf("wrong node %s", uuid)
						}
						if method != proto.RPCModelInspectDir {
							t.Fatalf("unexpected RPC %s", method)
						}
						p := params.(map[string]any)
						if p["path"] != modelPath {
							t.Fatalf("unexpected path: %v", p)
						}
						if entrance == "storage" {
							if len(p) != 2 || p["storage_id"] != shared.ID {
								t.Fatalf("unexpected storage scope: %v", p)
							}
						} else if len(p) != 2 || p["local_registration"] != true {
							t.Fatalf("unexpected local inspection params: %v", p)
						}
						if tc.report == nil {
							return nil, proto.UnknownRPCMethod(method)
						}
						return inspectionAnswer(t, modelPath, 123, *tc.report), nil
					}}}
					accepted := tc.localOK
					code := messages.ErrorModelDirectoryRejected
					if tc.report == nil {
						code = messages.ErrorAgentUpgradeRequired
					}
					var findings []dto.ModelDirFinding
					if entrance == "local" {
						_, _, previewErr := h.buildLocalModelPreview(context.Background(), node.UUID, modelPath, admitStrict, 0)
						if (previewErr == nil) != accepted {
							t.Fatalf("preview error=%v accepted=%v", previewErr, accepted)
						}
						if !accepted {
							requireDirError(t, previewErr, code)
						}
						body, _ := json.Marshal(map[string]string{"node_uuid": node.UUID, "path": modelPath})
						w := httptest.NewRecorder()
						h.registerLocalModel(w, httptest.NewRequest(http.MethodPost, "/api/v1/models/local", strings.NewReader(string(body))))
						if !accepted {
							findings = requireDirHTTPError(t, w, http.StatusBadRequest, code)
						} else if w.Code != http.StatusCreated {
							t.Fatalf("HTTP=%d body=%s", w.Code, w.Body.String())
						}
					} else {
						accepted = tc.storageOK
						_, err := h.importOne(context.Background(), shared, node, root, dto.StorageImportItem{RelPath: "model", Source: "local", SourceID: "model"})
						if (err == nil) != accepted {
							t.Fatalf("import error=%v accepted=%v", err, accepted)
						}
						if err != nil {
							findings = requireDirError(t, err, code)
						}
					}
					models, err := st.ListModels()
					if err != nil {
						t.Fatal(err)
					}
					wantCount := 0
					if accepted {
						wantCount = 1
					}
					if len(models) != wantCount {
						t.Fatalf("persisted %d models, want %d", len(models), wantCount)
					}
					if tc.check != "" {
						requireFailedFinding(t, findings, tc.check, tc.path, tc.detail)
						if tc.check == modelmetadata.CheckMultipleModelEntries {
							requireFailedFinding(t, findings, tc.check, "b", "")
						}
					}
					var fileCount int64
					if err := st.DB().Model(&store.ModelFile{}).Count(&fileCount).Error; err != nil {
						t.Fatal(err)
					}
					if !accepted && fileCount != 0 {
						t.Fatalf("rejected import wrote %d file bindings", fileCount)
					}
				})
			}
		})
	}
}
