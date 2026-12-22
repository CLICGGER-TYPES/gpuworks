package api

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"slices"
	"testing"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/deploy"
	"gpuworks.ai/gpuworks/internal/server/imagecatalog"
	"gpuworks.ai/gpuworks/internal/server/inferencecatalog"
	"gpuworks.ai/gpuworks/internal/server/store"
)

func TestKunlunSingleNodeTP8(t *testing.T) {
	r := newOfficialCatalogRun(t)
	if _, err := imagecatalog.SyncSeed(r.store.ImageCatalogRepo()); err != nil {
		t.Fatal(err)
	}
	var archive bytes.Buffer
	if err := inferencecatalog.PackPackage(&archive, os.DirFS("../../../build/inference-templates/kunlun-p800-qwen-parallel/catalog")); err != nil {
		t.Fatal(err)
	}
	if rec := r.do("POST", "/api/v1/inference-templates/import", archive.Bytes()); rec.Code != http.StatusOK {
		t.Fatalf("import %d %s", rec.Code, rec.Body.String())
	}
	const node = "pcie-eight"
	if _, err := r.store.RegisterNode(node, store.HashToken(node), node); err != nil {
		t.Fatal(err)
	}
	var cards []proto.GPUInfo
	for i := range 8 {
		cards = append(cards, proto.GPUInfo{Index: i, UUID: fmt.Sprintf("pcie-%d", i), Name: "P800 PCIe", Vendor: "kunlunxin", ArchID: "kl3", MemoryTotalBytes: 96 << 30, Healthy: true})
	}
	if err := r.store.UpdateNodeStatus(node, proto.NodeStatus{Sys: proto.SysInfo{Hostname: node, OS: "linux", Arch: "amd64", RuntimeDriver: "docker", GPUVendor: "kunlunxin", Framework: "xre"}, Network: testManagement("192.0.2.10"), GPUs: cards}); err != nil {
		t.Fatal(err)
	}
	model, err := r.store.InferenceModelByModelID("qwen/qwen3.8-27b")
	if err != nil {
		t.Fatal(err)
	}
	all := []int{0, 1, 2, 3, 4, 5, 6, 7}
	for _, tc := range []struct {
		name      string
		tp, pp    int
		indexes   []int
		extraArgs string
		wantOK    bool
	}{
		{"automatic-with-cards", 8, 1, all, "", false},
		{"preview-only", 8, 1, nil, "", false},
		{"four-cards", 4, 1, all[:4], "", false},
		{"eight-cards-wrong-layout", 4, 2, all, "", false},
		{"advanced-args-wrong-layout", 8, 1, all, "--tensor-parallel-size 4 --pipeline-parallel-size 2", false},
		{"eight-cards", 8, 1, all, "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			placement := map[string]any{"tp": tc.tp, "pp": tc.pp}
			if tc.indexes == nil {
				placement["gpu_indexes"] = all
			} else {
				placement["gpus"] = tc.indexes
			}
			req := map[string]any{"name": tc.name, "served_name": tc.name, "node_uuid": node, "engine": "vllm", "target_vendor": "kunlunxin", "nnodes": 1, "template_id": model.ID, "template_spec_source": "user", "template_spec_name": "bf16-vllm-kunlun-p800-single-node-tp8", "placement": placement, "extra_args": tc.extraArgs}
			if tc.name == "automatic-with-cards" {
				req["placement_mode"] = "auto"
			}
			body, err := json.Marshal(req)
			if err != nil {
				t.Fatal(err)
			}
			rec := r.do("POST", "/api/v1/evaluate", body)
			var eval dto.EvaluateResponse
			if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &eval) != nil || eval.OK != tc.wantOK {
				t.Fatalf("evaluate %d: %+v", rec.Code, eval.Errors)
			}
			if tc.wantOK {
				if len(eval.RankCommands) != 1 {
					t.Fatalf("expected one node command, got %d", len(eval.RankCommands))
				}
				rank := eval.RankCommands[0]
				tp, _ := deploy.LaunchFlag(rank.Command, "--tensor-parallel-size")
				ctx, _ := deploy.LaunchFlag(rank.Command, "--max-model-len")
				if rank.Headless || tp != "8" || ctx != "auto" || rank.Env["CUDA_VISIBLE_DEVICES"] != "0,1,2,3,4,5,6,7" || !slices.Contains(rank.Command, "--enable-prefix-caching") {
					t.Fatalf("unexpected TP8 rank: %+v", rank)
				}
			}
			rec = r.do("POST", "/api/v1/deployments", body)
			want := http.StatusBadRequest
			if tc.wantOK {
				want = http.StatusCreated
			}
			if rec.Code != want {
				t.Fatalf("create: got %d want %d: %.500s", rec.Code, want, rec.Body)
			}
		})
	}
}
