package api

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/chipmatch"
	"gpuworks.ai/gpuworks/internal/server/inferencecatalog"
	"gpuworks.ai/gpuworks/internal/server/placement"
	"gpuworks.ai/gpuworks/internal/server/store"
)

func TestGFX1151CollectionImportEvaluateAndCreate(t *testing.T) {
	raw, err := os.ReadFile("../../../build/inference-templates/gfx1151/rocm-models.yaml")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ repo, engine, spec, scenario string }{
		{"Qwen/Qwen3.8-27B", "vllm", "bf16-vllm-034-gfx1151", "throughput"},
		{"Qwen/Qwen3.8-27B", "sglang", "bf16-sglang-rocm724-gfx1151", "throughput"},
		{"jcbtc/Inkling-2-Mini-CIRU-Halo-Agent-gfx1151", "callable", "ciru-vllm-034-inkling-gfx1151", "throughput"},
		{"turboderp/Qwen3.8-Flash-Next-exl3", "callable", "exl3-crucible-0.39.0-gfx1151", "balanced"},
	} {
		t.Run(tc.spec, func(t *testing.T) {
			h, _ := evaluateFixtureWorld(t)
			h.d.Online = func(string) bool { return true }
			imported := httptest.NewRecorder()
			h.importInferenceTemplates(imported, httptest.NewRequest(http.MethodPost, "/api/v1/inference-templates/import", bytes.NewReader(raw)))
			if imported.Code != http.StatusOK {
				t.Fatalf("import: %d %s", imported.Code, imported.Body.String())
			}
			st := h.d.Store
			const node = "amd-collection"
			n, err := st.RegisterNode(node, store.HashToken("fixture"), node)
			if err != nil {
				t.Fatal(err)
			}
			status := proto.NodeStatus{Sys: proto.SysInfo{Hostname: node, OS: "linux", Arch: "amd64", RuntimeDriver: "docker", GPUVendor: "amd", Framework: "rocm", FrameworkVersion: "10.0"}, GPUs: []proto.GPUInfo{{Name: "Radeon 8060S", Vendor: "amd", ArchID: "gfx1151", Healthy: true, MemoryTotalBytes: 128 << 30}}}
			if err := st.UpdateNodeStatus(node, status); err != nil {
				t.Fatal(err)
			}
			template, err := st.InferenceModelByModelID(tc.repo)
			if err != nil {
				t.Fatal(err)
			}
			m, err := st.UpsertModel(&store.Model{Name: tc.repo, Source: "huggingface", SourceID: tc.repo, Operations: `[{"type":"openai.chat"}]`, WeightBytes: 51 << 30})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := st.UpsertModelFile(&store.ModelFile{NodeID: n.ID, ModelID: m.ID, State: proto.MFPresent, Path: "/models/fixture"}); err != nil {
				t.Fatal(err)
			}
			body, err := json.Marshal(map[string]any{"name": "gfx1151-test", "served_name": "gfx1151-test", "model_id": m.ID, "template_id": template.ID, "template_spec_source": "user", "node_uuid": node, "target_vendor": "amd", "engine": tc.engine, "scenario": tc.scenario})
			if err != nil {
				t.Fatal(err)
			}
			for _, ep := range []struct {
				path    string
				handler http.HandlerFunc
				status  int
			}{{"/api/v1/evaluate", h.evaluate, 200}, {"/api/v1/deployments", h.createDeployment, 201}} {
				rec := httptest.NewRecorder()
				ep.handler(rec, asDeploymentCaller(httptest.NewRequest(http.MethodPost, ep.path, bytes.NewReader(body))))
				var resp struct {
					Spec  string `json:"template_spec_name"`
					Image string `json:"image"`
				}
				if rec.Code != ep.status || json.Unmarshal(rec.Body.Bytes(), &resp) != nil || resp.Spec != tc.spec || !strings.HasPrefix(resp.Image, "swr.cn-southwest-2.myhuaweicloud.com/gpuworks/gpuworks-runner") || !strings.Contains(resp.Image, "@sha256:") {
					t.Fatalf("%s: want %d and %s, got %d %.1200s", ep.path, ep.status, tc.spec, rec.Code, rec.Body.String())
				}
				if ep.status == http.StatusCreated && strings.HasPrefix(tc.spec, "exl3-crucible-") {
					checkCruciblePlaygroundImages(t, h, m.ID, template.ID, n.ID, node, resp.Image)
				}
			}
		})
	}
}

func checkCruciblePlaygroundImages(t *testing.T, h *apiHandlers, modelID, templateID, nodeID uint, node, pinned string) {
	t.Helper()
	repoAndTag, digest, ok := strings.Cut(pinned, "@")
	if !ok {
		t.Fatalf("missing manifest digest in %q", pinned)
	}
	repo := repoAndTag
	if colon := strings.LastIndex(repoAndTag, ":"); colon > strings.LastIndex(repoAndTag, "/") {
		repo = repoAndTag[:colon]
	}
	for _, tc := range []struct {
		name, image string
		restricted  bool
	}{
		{"digest-only", repo + "@" + digest, true},
		{"different-digest", repo + "@sha256:" + strings.Repeat("0", 64), false},
		{"tag-only", repo + ":rocm7.2.4-gfx1151-sglang0.5.24.dev2437-r2", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dep := createTemplateDeployment(t, h, map[string]any{"name": tc.name, "served_name": tc.name, "model_id": modelID, "template_id": templateID, "template_spec_source": "user", "node_uuid": node, "target_vendor": "amd", "engine": "callable", "scenario": "balanced", "image": tc.image})
			if _, err := h.d.Store.CreateInstance(&store.Instance{NodeID: nodeID, DeploymentID: dep.ID, UUID: tc.name, Image: dep.Image, APIPort: 31234, State: proto.InstRunning}); err != nil {
				t.Fatal(err)
			}
			rec := httptest.NewRecorder()
			h.playgroundModels(rec, asDeploymentCaller(httptest.NewRequest(http.MethodGet, "/api/v1/playground/models", nil)))
			var view dto.PlaygroundCatalog
			if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &view) != nil {
				t.Fatalf("catalog %d: %s", rec.Code, rec.Body.String())
			}
			for _, entry := range view.Models {
				if entry.DeploymentID == dep.ID {
					if slices.Contains(entry.UnsupportedStreamOptions, playgroundContinuousUsageOption) != tc.restricted {
						t.Fatalf("%s: unsupported options %v", tc.image, entry.UnsupportedStreamOptions)
					}
					return
				}
			}
			t.Fatalf("missing deployment %d", dep.ID)
		})
	}
}

func TestGFX1151HalogenOptInRecipes(t *testing.T) {
	raw, err := os.ReadFile("../../../build/inference-templates/gfx1151/halogen-models.yaml")
	if err != nil {
		t.Fatal(err)
	}
	cat, err := inferencecatalog.ParseYAML(raw)
	if err != nil {
		t.Fatalf("parse halogen-models.yaml: %v", err)
	}
	if err := inferencecatalog.ValidateFlatCatalog(&cat); err != nil {
		t.Fatalf("validate halogen-models.yaml: %v", err)
	}
	specOf := func(modelID, specName string) inferencecatalog.InferenceSpec {
		t.Helper()
		for _, m := range cat.Models {
			if m.ModelID == modelID {
				for _, s := range m.Specs {
					if s.Name == specName {
						return s
					}
				}
			}
		}
		t.Fatalf("missing %s / %s", modelID, specName)
		return inferencecatalog.InferenceSpec{}
	}
	for _, tc := range []struct {
		model, spec      string
		reserveMiB       int64
		storage, runtime int64
	}{
		{"halogen-qwen3.8-27b-ht4", "ht4-halogen-0.21.0-gfx1151-32k-throughput", 32768, 14730913406, 0},
		{"halogen-inkling-2-mini", "hgn-halogen-0.20.7-inkling-preview-gfx1151", 49152, 18671999856, 18645538176},
		{"halogen-qwen3.8-flash-next", "hgn-halogen-0.21.0-flash-next-gfx1151", 98304, 310081328969, 69073871712},
	} {
		t.Run(tc.model, func(t *testing.T) {
			spec := specOf("peonist-ai/"+tc.model, tc.spec)
			if spec.WeightBytes != tc.storage || spec.RuntimeWeightBytes != tc.runtime {
				t.Errorf("download/runtime bytes = %d/%d, want %d/%d", spec.WeightBytes, spec.RuntimeWeightBytes, tc.storage, tc.runtime)
			}
			if spec.Placement == nil || !spec.Placement.DockerBridge {
				t.Fatal("Halogen needs an isolated Docker network for its fixed internal port")
			}
			predicate := chipmatch.Predicate{Vendor: spec.GPUs.Vendor, ArchID: spec.GPUs.ArchID, CC: spec.GPUs.CC, Name: spec.GPUs.Name}
			for _, arch := range []string{"gfx1151", "gfx1100", "gfx942", ""} {
				gpu := chipmatch.GPU{Vendor: "amd", ArchID: arch}
				if got := chipmatch.Evaluate(gpu, predicate).Matched; got != (arch == "gfx1151") {
					t.Errorf("AMD %q matched = %v", arch, got)
				}
			}
			for _, gpu := range []placement.GPU{{Count: 1, NNodes: 1}, {Count: 2, NNodes: 1}, {Count: 1, NNodes: 2}} {
				res, err := placement.Resolve(context.Background(), spec.Placement.Resolver, gpu)
				if err != nil {
					t.Fatal(err)
				}
				if gpu.Count == 1 && gpu.NNodes == 1 {
					if res.Reason != "" || res.GPUMemoryMiBPerDevice != tc.reserveMiB {
						t.Errorf("single GPU placement = %+v, want %d MiB", res, tc.reserveMiB)
					}
				} else if res.Reason == "" {
					t.Errorf("unexpectedly admitted %d GPU(s) per node on %d node(s)", gpu.Count, gpu.NNodes)
				}
			}
		})
	}
	t.Run("inkling-vision-prestart", func(t *testing.T) {
		spec := specOf("peonist-ai/halogen-inkling-2-mini", "hgn-halogen-0.20.7-inkling-preview-gfx1151")
		tower := filepath.Join(t.TempDir(), "inkling2-mini-vision.hgn")
		t.Setenv("HALOGEN_INK_VISION", tower)
		check := func() {
			t.Helper()
			out, err := exec.Command("sh", "-c", spec.PreStartScript).CombinedOutput()
			if err == nil || !strings.Contains(string(out), tower) {
				t.Fatalf("pre-start = %v, %q; want failure naming %s", err, out, tower)
			}
		}
		check()
		if err := os.WriteFile(tower, []byte("HGN1"), 0o600); err != nil {
			t.Fatal(err)
		}
		check()
	})
	t.Run("flash-next-vision-prestart", func(t *testing.T) {
		spec := specOf("peonist-ai/halogen-qwen3.8-flash-next", "hgn-halogen-0.21.0-flash-next-gfx1151")
		dir := t.TempDir()
		checkpoint := filepath.Join(dir, "qwen38-flash-next-v2.hgn")
		vision := filepath.Join(dir, "qwen38-flash-next-vision.hgn")
		t.Setenv("HALOGEN_CHECKPOINT", checkpoint)
		t.Setenv("HALOGEN_VISION_TOWER", "1")
		if out, err := exec.Command("sh", "-c", spec.PreStartScript).CombinedOutput(); err == nil || !strings.Contains(string(out), vision) {
			t.Fatalf("missing vision pre-start = %v, %q; want failure naming %s", err, out, vision)
		}
		if err := os.WriteFile(vision, []byte("HGN1"), 0o600); err != nil {
			t.Fatal(err)
		}
		if out, err := exec.Command("sh", "-c", spec.PreStartScript).CombinedOutput(); err == nil || !strings.Contains(string(out), "897916416 bytes") {
			t.Fatalf("wrong-size vision pre-start = %v, %q; want failure naming expected byte size", err, out)
		}
		t.Setenv("HALOGEN_VISION_TOWER", "0")
		if out, err := exec.Command("sh", "-c", spec.PreStartScript).CombinedOutput(); err != nil {
			t.Fatalf("disabled vision pre-start failed: %v, %q", err, out)
		}
	})
}
