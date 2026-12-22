package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"

	"gopkg.in/yaml.v3"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/inferencecatalog"
	"gpuworks.ai/gpuworks/internal/server/store"
)

func TestPlaygroundTurnKwargsFollowTheSelectedTemplate(t *testing.T) {
	const mod = "google/translategemma-4b-it"
	for _, tc := range []struct {
		name       string
		vendors    []string
		operations string
	}{
		{name: "nvidia-first", vendors: []string{"nvidia", "ppu"}},
		{name: "ppu-first", vendors: []string{"ppu", "nvidia"}},
		{
			name:       "custom-model-operations",
			vendors:    []string{"nvidia", "ppu"},
			operations: `[{"type":"openai.chat","endpoint":"/v1/chat/completions","mode":"stream","request_defaults":{"temperature":0.35,"chat_template_kwargs":{"tone":"formal"}}}]`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, _ := evaluateFixtureWorld(t)
			h.d.Online = func(string) bool { return true }
			st := h.d.Store
			var raw inferencecatalog.InferenceModel
			data, err := os.ReadFile("../../../internal/server/inferencecatalog/seed/catalog/models/" + mod + "/model.yaml")
			if err != nil {
				t.Fatal(err)
			}
			if err = yaml.Unmarshal(data, &raw); err != nil {
				t.Fatal(err)
			}
			rows, err := inferencecatalog.ToFlatStoreModels(inferencecatalog.FlatCatalog{Models: []inferencecatalog.InferenceModel{raw}})
			if err != nil {
				t.Fatal(err)
			}
			if err = st.ReconcileInferenceCatalog(rows); err != nil {
				t.Fatal(err)
			}
			tpl, err := st.InferenceModelByModelID(mod)
			if err != nil {
				t.Fatal(err)
			}
			m, err := st.UpsertModel(&store.Model{Name: mod, Source: "huggingface", SourceID: mod, Revision: "10042cb0e6e7fdce748996a71dc3dc432a4e0c89", WeightBytes: 9 << 30, Operations: tc.operations})
			if err != nil {
				t.Fatal(err)
			}
			for _, vendor := range tc.vendors {
				node := "translate-" + vendor
				n, err := st.RegisterNode(node, store.HashToken("example"), node)
				if err != nil {
					t.Fatal(err)
				}
				sys := proto.SysInfo{Hostname: node, OS: "linux", Arch: "amd64", RuntimeDriver: "docker", GPUVendor: vendor, Framework: "cuda", FrameworkVersion: "13.0"}
				gpu := proto.GPUInfo{Vendor: vendor, Name: "NVIDIA H100", ArchID: "sm_90", ComputeCapability: "9.0", MemoryTotalBytes: 96 << 30, Healthy: true}
				spec := "bf16-small-4b-vllm-nvidia-general"
				if vendor == "ppu" {
					sys.Framework = "hggc"
					sys.FrameworkVersion = "13.0"
					gpu.Name = "PPU ZW810E"
					gpu.ComputeCapability = ""
					gpu.ArchID = ""
					spec = "bf16-vllm-ppu-10042cb0"
				}
				if err := st.UpdateNodeStatus(node, proto.NodeStatus{Sys: sys, GPUs: []proto.GPUInfo{gpu}}); err != nil {
					t.Fatal(err)
				}
				if _, err := st.UpsertModelFile(&store.ModelFile{NodeID: n.ID, ModelID: m.ID, Path: "/models/tg", State: proto.MFPresent}); err != nil {
					t.Fatal(err)
				}
				d := createTemplateDeployment(t, h, map[string]any{"name": node, "served_name": node, "template_id": tpl.ID, "model_id": m.ID, "template_spec_name": spec, "node_uuid": node, "engine": "vllm", "target_vendor": vendor})
				if _, err := st.CreateInstance(&store.Instance{UUID: "live-" + node, NodeID: n.ID, DeploymentID: d.ID, Image: d.Image, State: proto.InstRunning, APIPort: 13000}); err != nil {
					t.Fatal(err)
				}
				t.Logf("create HTTP 201 vendor=%s spec=%s shared model=%d deployment=%d", vendor, d.TemplateSpecName, d.ModelID, d.ID)
			}
			rr := httptest.NewRecorder()
			h.playgroundModels(rr, asDeploymentCaller(httptest.NewRequest(http.MethodGet, "/api/v1/playground/models", nil)))
			var v dto.PlaygroundCatalog
			if rr.Code != 200 || json.Unmarshal(rr.Body.Bytes(), &v) != nil {
				t.Fatalf("%d %s", rr.Code, rr.Body)
			}
			seen := 0
			for _, item := range v.Models {
				if item.ID != "translate-nvidia" && item.ID != "translate-ppu" {
					continue
				}
				seen++
				if len(item.Operations) != 1 || item.Operations[0].Type != "openai.chat" {
					t.Fatalf("%s operations = %+v", item.ID, item.Operations)
				}
				op := item.Operations[0]
				kwargs, _ := op.RequestDefaults["chat_template_kwargs"].(map[string]any)
				if item.ID == "translate-ppu" {
					if op.UserTurnKwargs == nil || op.UserTurnKwargs.List != "translation_languages" ||
						kwargs["source_lang_code"] != "en" || kwargs["target_lang_code"] != "es" {
						t.Errorf("PPU lost the selected spec contract: declaration=%+v kwargs=%v", op.UserTurnKwargs, kwargs)
					}
				} else if op.UserTurnKwargs != nil || kwargs["source_lang_code"] != nil || kwargs["target_lang_code"] != nil {
					t.Errorf("NVIDIA inherited PPU parameters: declaration=%+v kwargs=%v", op.UserTurnKwargs, kwargs)
				}
				if tc.operations != "" && (op.RequestDefaults["temperature"] != 0.35 || kwargs["tone"] != "formal") {
					t.Errorf("%s lost model defaults: %v", item.ID, op.RequestDefaults)
				}
			}
			if seen != 2 {
				t.Fatalf("missing deployed models; seen=%d", seen)
			}
		})
	}
}
