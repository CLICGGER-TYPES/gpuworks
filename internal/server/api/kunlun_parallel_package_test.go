package api

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/deploy"
	"gpuworks.ai/gpuworks/internal/server/imagecatalog"
	"gpuworks.ai/gpuworks/internal/server/inferencecatalog"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/planning"
	"gpuworks.ai/gpuworks/internal/server/store"
)

func TestKunlunParallelTemplateImportedTopology(t *testing.T) {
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
	for rank, node := range []string{"p800-a", "p800-b", "p800-four"} {
		count := 8
		if node == "p800-four" {
			count = 4
		}
		registerKunlunCatalogNode(t, r.store, node, rank, count)
	}
	attachKunlunTestNetwork(t, r.store, "p800-a", "p800-b", "p800-four")
	index := r.do("GET", "/api/v1/inference-templates/index", nil)
	if index.Code != http.StatusOK || !strings.Contains(index.Body.String(), "两机同编号") || !strings.Contains(index.Body.String(), "identical indexes") {
		t.Fatal("the template picker index must explain the shared physical GPU indexes in both locales")
	}
	rdma := map[string]any{"env": map[string]string{"BKCL_RDMA_NICS": "rdma0"}}
	for _, id := range []string{"qwen/qwen3-0.6b", "qwen/qwen3.8-27b"} {
		tpl, err := r.store.InferenceModelByModelID(id)
		if err != nil {
			t.Fatal(err)
		}
		if id == "qwen/qwen3-0.6b" {
			for _, nnodes := range []int{1, 2} {
				t.Run(fmt.Sprintf("site-PP2/%d-nodes", nnodes), func(t *testing.T) {
					name := fmt.Sprintf("pcie-pp2-%d", nnodes)
					req := map[string]any{"name": name, "served_name": name, "engine": "vllm", "target_vendor": "kunlunxin", "template_id": tpl.ID, "template_spec_source": "user", "template_spec_name": fmt.Sprintf("fp16-kunlun-pp2-%dnode", nnodes), "nnodes": nnodes, "node_uuid": "p800-a", "placement": map[string]int{"tp": 1, "pp": 2}}
					if nnodes == 2 {
						req["node_uuids"] = []string{"p800-a", "p800-b"}
						req["container_overrides"] = rdma
					}
					body, err := json.Marshal(req)
					if err != nil {
						t.Fatal(err)
					}
					rec := r.do("POST", "/api/v1/evaluate", body)
					var eval dto.EvaluateResponse
					if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &eval) != nil || !eval.OK {
						t.Fatalf("evaluate: %d %+v %.600s", rec.Code, eval.Errors, rec.Body.String())
					}
					if len(eval.RankCommands) != nnodes {
						t.Fatalf("got %d rank commands, want %d", len(eval.RankCommands), nnodes)
					}
					for _, rank := range eval.RankCommands {
						checkSmallQwenRankDefaults(t, rank)
						pp, _ := deploy.LaunchFlag(rank.Command, "--pipeline-parallel-size")
						if pp != "2" || !strings.HasSuffix(rank.Image, "@sha256:53d8be9962c0bc323653b7621c908797c12a53b0c847916216f713c79ae68e37") {
							t.Fatalf("PP %s image %s", pp, rank.Image)
						}
					}
					if rec = r.do("POST", "/api/v1/deployments", body); rec.Code != http.StatusCreated {
						t.Fatalf("create: %d %.600s", rec.Code, rec.Body.String())
					}
				})
			}
		}
		if id == "qwen/qwen3.8-27b" {
			for _, tc := range []struct {
				name, cardKey, resource string
			}{
				{"automatic", "", messages.ErrorDistributedTemplateRejected},
				{"preview-echo", "gpu_indexes", messages.ErrorDistributedTemplateRejected},
				{"missing-netdev", "gpus", "BKCL_RDMA_NICS"},
				{"different-indexes", "gpus", "PLACEMENT_GPU_NOT_ON_NODE"},
			} {
				t.Run(tc.name, func(t *testing.T) {
					selection := map[string]any{"tp": 8, "pp": 1}
					if tc.cardKey != "" {
						selection[tc.cardKey] = []int{4, 5, 6, 7}
					}
					req := map[string]any{"name": tc.name, "served_name": tc.name, "engine": "vllm", "target_vendor": "kunlunxin", "template_id": tpl.ID, "template_spec_source": "user", "template_spec_name": "bf16-vllm-kunlun-pcie-two-node-tp8", "nnodes": 2, "node_uuids": []string{"p800-a", "p800-b"}, "placement": selection}
					node := "p800-a"
					if tc.name == "different-indexes" {
						node = "p800-four"
						req["node_uuids"] = []string{"p800-a", node}
					}
					if tc.name != "missing-netdev" {
						req["container_overrides"] = rdma
					}
					body, err := json.Marshal(req)
					if err != nil {
						t.Fatal(err)
					}
					rec := r.do("POST", "/api/v1/evaluate", body)
					var eval dto.EvaluateResponse
					if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &eval) != nil || eval.OK {
						t.Errorf("evaluate %s: %d OK=%t errors=%v", tc.name, rec.Code, eval.OK, eval.Errors)
					}
					rec = r.do("POST", "/api/v1/deployments", body)
					if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), tc.resource) || !strings.Contains(rec.Body.String(), node) {
						t.Fatalf("create %s: %d %.600s", tc.name, rec.Code, rec.Body.String())
					}
				})
			}
			for _, tc := range []struct {
				name            string
				tp, pp          int
				cards           []int
				refusal         string
				overrideBudgets bool
			}{
				{"TP8 whole group", 8, 1, []int{4, 5, 6, 7}, "", false},
				{"TP8 alternate physical numbering and explicit budgets", 8, 1, []int{0, 1, 2, 3}, "", true},
				{"TP8 incomplete group", 8, 1, []int{3, 4, 5}, messages.ErrorPlacementParallelCardsMismatch, false},
				{"TP8 reshaped to TP4 PP2", 4, 2, []int{4, 5, 6, 7}, messages.ErrorDistributedTemplateRejected, false},
				{"TP2 breakable graph", 2, 1, []int{6}, "", false},
				{"TP2 explicit budgets", 2, 1, []int{7}, "", true},
			} {
				t.Run(tc.name, func(t *testing.T) {
					spec, image, visible := "bf16-vllm-kunlun-pcie-two-node-tp8", "registry.example.invalid/gpuworks/qwen-tp8:20261026", "0,1,2,3"
					if tc.tp == 2 {
						spec, image, visible = "bf16-vllm-kunlun-pcie-two-node-tp2", "registry.example.invalid/gpuworks/qwen-rdma-tp2:20261018", "0"
					}
					name := fmt.Sprintf("pcie-replay-tp%d-index%d", tc.tp, tc.cards[0])
					request := map[string]any{"name": name, "served_name": name, "engine": "vllm", "target_vendor": "kunlunxin", "template_id": tpl.ID, "template_spec_source": "user", "template_spec_name": spec, "nnodes": 2, "node_uuids": []string{"p800-a", "p800-b"}, "container_overrides": rdma, "placement": map[string]any{"tp": tc.tp, "pp": tc.pp, "gpus": tc.cards}}
					wantContext := "auto"
					want := deploy.LaunchConfig{MaxModelLen: -1}
					if tc.overrideBudgets {
						want = deploy.LaunchConfig{MaxModelLen: 4096, MaxNumSeqs: 4, MaxNumBatchedTokens: 1024}
						request["quick_params"] = map[string]int{"max_model_len": want.MaxModelLen, "max_num_seqs": want.MaxNumSeqs, "max_num_batched_tokens": want.MaxNumBatchedTokens}
						wantContext = strconv.Itoa(want.MaxModelLen)
					}
					body, err := json.Marshal(request)
					if err != nil {
						t.Fatal(err)
					}
					rec := r.do("POST", "/api/v1/evaluate", body)
					var eval dto.EvaluateResponse
					if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &eval) != nil || eval.OK != (tc.refusal == "") {
						t.Fatalf("evaluate %d OK=%t errors=%+v body=%.1100s", rec.Code, eval.OK, eval.Errors, rec.Body.String())
					}
					if tc.refusal != "" {
						rec = r.do("POST", "/api/v1/deployments", body)
						var refused struct {
							Code   string
							Params map[string]any
						}
						if rec.Code != http.StatusBadRequest || json.Unmarshal(rec.Body.Bytes(), &refused) != nil || refused.Code != tc.refusal {
							t.Fatalf("invalid pinned rank: %d %s", rec.Code, rec.Body.String())
						}
						if tc.refusal == messages.ErrorPlacementParallelCardsMismatch {
							if refused.Params["required"] != float64(8) || refused.Params["pinned"] != float64(6) {
								t.Fatalf("card count refusal: %+v", refused)
							}
						} else if refused.Params["node"] != "p800-a" {
							t.Fatalf("rank selection refusal: %+v", refused)
						}
						return
					}
					if len(eval.RankCommands) != 2 {
						t.Fatalf("ranks=%d", len(eval.RankCommands))
					}
					var wire struct {
						Commands []map[string]json.RawMessage `json:"rank_commands"`
					}
					if err := json.Unmarshal(rec.Body.Bytes(), &wire); err != nil || len(wire.Commands) != 2 {
						t.Fatalf("rank_commands wire: %v, %v", wire, err)
					}
					for rank, cmd := range eval.RankCommands {
						if string(wire.Commands[rank]["rdma_rails"]) != `["mlx5_0:1"]` {
							t.Fatalf("rank %d rdma_rails = %s", rank, wire.Commands[rank]["rdma_rails"])
						}
						if !slices.Equal(cmd.GPUIndexes, tc.cards) || cmd.Env["BKCL_RDMA_NICS"] != "rdma0" || cmd.NetworkInterface != "rdma0" || !slices.Contains(cmd.RDMARails, "mlx5_0:1") {
							t.Fatalf("rank %d: indexes=%v interface=%s rails=%v", rank, cmd.GPUIndexes, cmd.NetworkInterface, cmd.RDMARails)
						}
						if cmd.Image != image || cmd.Headless != (rank == 1) || cmd.Env["CUDA_VISIBLE_DEVICES"] != visible {
							t.Fatalf("rank=%d image=%s headless=%t mask=%s", rank, cmd.Image, cmd.Headless, cmd.Env["CUDA_VISIBLE_DEVICES"])
						}
						for flag, want := range map[string]string{"--tensor-parallel-size": strconv.Itoa(tc.tp), "--dtype": "float16", "--node-rank": strconv.Itoa(rank), "--nnodes": "2", "--max-model-len": wantContext} {
							if v, _ := deploy.LaunchFlag(cmd.Command, flag); v != want {
								t.Fatalf("rank=%d %s=%s want %s", rank, flag, v, want)
							}
						}
						for flag, budget := range map[string]int{"--max-num-seqs": want.MaxNumSeqs, "--max-num-batched-tokens": want.MaxNumBatchedTokens} {
							value, present := deploy.LaunchFlag(cmd.Command, flag)
							if present != tc.overrideBudgets || (present && value != strconv.Itoa(budget)) {
								t.Fatalf("rank %d %s = %q, present=%t, override=%t, budget=%d", rank, flag, value, present, tc.overrideBudgets, budget)
							}
						}
						if !slices.Contains(cmd.Argv, "--enable-prefix-caching") || slices.Contains(cmd.Argv, "--no-enable-prefix-caching") {
							t.Fatalf("rank %d: prefix caching not enabled", rank)
						}
						if slices.Contains(cmd.Argv, "--enforce-eager") != (tc.tp == 8) {
							t.Fatalf("rank=%d eager mode mismatch", rank)
						}
					}
					rec = r.do("POST", "/api/v1/deployments", body)
					var d dto.Deployment
					if rec.Code != http.StatusCreated || json.Unmarshal(rec.Body.Bytes(), &d) != nil {
						t.Fatalf("create %d %.600s", rec.Code, rec.Body.String())
					}
					dep, err := r.store.GetDeployment(d.ID)
					if err != nil {
						t.Fatal(err)
					}
					if dep.TemplateSpecName != spec || dep.NNodes != 2 || dep.Image != image {
						t.Fatalf("saved %s %s %d", dep.TemplateSpecName, dep.Image, dep.NNodes)
					}
					var saved deploy.LaunchConfig
					if err := json.Unmarshal([]byte(dep.QuickParams), &saved); err != nil {
						t.Fatal(err)
					}
					if saved.MaxModelLen != want.MaxModelLen || saved.MaxNumSeqs != want.MaxNumSeqs || saved.MaxNumBatchedTokens != want.MaxNumBatchedTokens {
						t.Fatalf("saved context/sequences/batched tokens = %d/%d/%d, want %d/%d/%d", saved.MaxModelLen, saved.MaxNumSeqs, saved.MaxNumBatchedTokens, want.MaxModelLen, want.MaxNumSeqs, want.MaxNumBatchedTokens)
					}
					if tc.tp == 2 && !strings.Contains(dep.CatalogSelectionSnapshot, "b820b4b11a3f65fbe644f63f8a652d82d5f9249b88296f9c6f558dc168367ef8") {
						t.Fatal("stored graph profile lost its measured communicator asset")
					}
				})
			}
		}
		for _, top := range []struct{ tp, pp int }{{2, 1}, {1, 2}, {2, 2}, {4, 1}} {
			name := fmt.Sprintf("qwen-%d-tp%d-pp%d", tpl.ID, top.tp, top.pp)
			t.Run(fmt.Sprintf("%s/TP%d_PP%d", id, top.tp, top.pp), func(t *testing.T) {
				source, spec := "user", "bf16-vllm-kunlun-p800-parallel"
				if id == "qwen/qwen3.8-27b" {
					spec = "bf16-vllm-kunlun-p800-xre502146-two-node"
				}
				req := map[string]any{"name": name, "served_name": name, "engine": "vllm", "target_vendor": "kunlunxin", "template_id": tpl.ID, "template_spec_source": source, "template_spec_name": spec, "nnodes": 2, "node_uuids": []string{"p800-a", "p800-b"}, "container_overrides": rdma, "placement": map[string]int{"tp": top.tp, "pp": top.pp}, "quick_params": map[string]int{"data_parallel_size": 1}}
				body, err := json.Marshal(req)
				if err != nil {
					t.Fatal(err)
				}
				rec := r.do("POST", "/api/v1/evaluate", body)
				var eval dto.EvaluateResponse
				if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &eval) != nil || !eval.OK || len(eval.RankCommands) != 2 {
					t.Fatalf("evaluate %d errors=%v missing=%v ranks=%d body=%.600s", rec.Code, eval.Errors, !eval.OK, len(eval.RankCommands), rec.Body.String())
				}
				for rank, cmd := range eval.RankCommands {
					if id == "qwen/qwen3-0.6b" {
						checkSmallQwenRankDefaults(t, cmd)
					}
					for flag, want := range map[string]int{"--tensor-parallel-size": top.tp, "--nnodes": 2, "--node-rank": rank} {
						if value, ok := deploy.LaunchFlag(cmd.Command, flag); !ok || value != strconv.Itoa(want) {
							t.Errorf("%s rank %d: got %q", flag, rank, value)
						}
					}
					pp, hasPP := deploy.LaunchFlag(cmd.Command, "--pipeline-parallel-size")
					if (hasPP || top.pp != 1) && pp != strconv.Itoa(top.pp) {
						t.Errorf("pp rank %d: %q", rank, pp)
					}
					visible := "0"
					if top.tp*top.pp == 4 {
						visible = "0,1"
					}
					if cmd.Env["CUDA_VISIBLE_DEVICES"] != visible {
						t.Errorf("rank %d: local visibility %q, want %q", rank, cmd.Env["CUDA_VISIBLE_DEVICES"], visible)
					}
					if dp, ok := deploy.LaunchFlag(cmd.Command, "--data-parallel-size"); ok && dp != "1" {
						t.Errorf("rank %d: engine DP = %s, want 1", rank, dp)
					}
					if cmd.Headless != (rank == 1) || slices.Contains(cmd.Argv, "--headless") != (rank == 1) {
						t.Errorf("headless rank %d: %v", rank, cmd.Headless)
					}
				}
				rec = r.do("POST", "/api/v1/deployments", body)
				var d dto.Deployment
				if rec.Code != 201 || json.Unmarshal(rec.Body.Bytes(), &d) != nil {
					t.Fatalf("create %d %.650s", rec.Code, rec.Body.String())
				}
				stored, err := r.store.GetDeployment(d.ID)
				if err != nil || stored.NNodes != 2 || stored.TemplateSpecName != spec {
					t.Fatalf("saved deployment missing chosen topology/template: %v", err)
				}
				var place planning.Placement
				if json.Unmarshal([]byte(stored.Placement), &place) != nil || place.TP != top.tp || place.PP != top.pp {
					t.Fatalf("saved topology %q, want TP%d PP%d", stored.Placement, top.tp, top.pp)
				}
			})
		}
		t.Run(id+"/reject_PP4", func(t *testing.T) {
			source, spec := "user", "bf16-vllm-kunlun-p800-parallel"
			if id == "qwen/qwen3.8-27b" {
				spec = "bf16-vllm-kunlun-p800-xre502146-two-node"
			}
			name := fmt.Sprintf("unsupported-pp4-%d", tpl.ID)
			req := map[string]any{"name": name, "served_name": name, "engine": "vllm", "target_vendor": "kunlunxin", "template_id": tpl.ID, "template_spec_source": source, "template_spec_name": spec, "nnodes": 2, "node_uuids": []string{"p800-a", "p800-b"}, "container_overrides": rdma, "placement": map[string]int{"tp": 1, "pp": 4}}
			body, err := json.Marshal(req)
			if err != nil {
				t.Fatal(err)
			}
			rec := r.do("POST", "/api/v1/evaluate", body)
			var eval dto.EvaluateResponse
			if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &eval) != nil || eval.OK {
				t.Fatalf("PP4 evaluate %d: %.650s", rec.Code, rec.Body.String())
			}
			rec = r.do("POST", "/api/v1/deployments", body)
			if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "TP2/PP2") {
				t.Fatalf("PP4 create: %d %.650s", rec.Code, rec.Body.String())
			}
		})

		if id == "qwen/qwen3.8-27b" {
			t.Run("pinned rank uses resolver variables in its launch command", func(t *testing.T) {
				var spec store.InferenceSpecRow
				if err := r.store.DB().Where("model_id = ? AND source = ? AND name = ?", tpl.ID, "user", "bf16-vllm-kunlun-p800-xre502146-two-node").First(&spec).Error; err != nil {
					t.Fatal(err)
				}
				spec.ID, spec.Source, spec.Name = 0, "user", "rank-variable"
				spec.Args = `["--tensor-parallel-size","${RANK_TP}"]`
				spec.Env = "{}"
				rule := map[string]string{"language": "starlark", "resolver": "def resolve(gpu):\n    return {\"RANK_TP\": gpu.tensor_parallel}\n"}
				b, err := json.Marshal(rule)
				if err != nil {
					t.Fatal(err)
				}
				spec.Placement = string(b)
				if err := r.store.UpsertInferenceSpec(&spec); err != nil {
					t.Fatal(err)
				}
				body, err := json.Marshal(map[string]any{"name": "pinned-rank-vars", "served_name": "pinned-rank-vars", "engine": "vllm", "target_vendor": "kunlunxin", "template_id": tpl.ID, "template_spec_source": "user", "template_spec_name": spec.Name, "nnodes": 2, "node_uuids": []string{"p800-a", "p800-b"}, "container_overrides": rdma, "placement": map[string]any{"tp": 2, "pp": 1, "gpus": []int{0}}})
				if err != nil {
					t.Fatal(err)
				}
				res := r.do("POST", "/api/v1/evaluate", body)
				var preview dto.EvaluateResponse
				if res.Code != 200 || json.Unmarshal(res.Body.Bytes(), &preview) != nil || !preview.OK || len(preview.RankCommands) != 2 {
					t.Fatalf("evaluate %d %s", res.Code, res.Body.String())
				}
				for _, rank := range preview.RankCommands {
					if tp, ok := deploy.LaunchFlag(rank.Command, "--tensor-parallel-size"); !ok || tp != "2" {
						t.Fatalf("%s command: %s", rank.NodeUUID, rank.Command)
					}
				}
				res = r.do("POST", "/api/v1/deployments", body)
				if res.Code != 201 {
					t.Fatalf("create %d %s", res.Code, res.Body.String())
				}
			})
			t.Run("single node profile refuses two unpinned nodes", func(t *testing.T) {
				const name = "single-card-on-two-hosts"
				body, err := json.Marshal(map[string]any{"name": name, "served_name": name, "engine": "vllm", "target_vendor": "kunlunxin", "template_id": tpl.ID, "template_spec_source": "upstream", "template_spec_name": "bf16-vllm-kunlun-p800-xre502146", "nnodes": 2, "node_uuids": []string{"p800-a", "p800-b"}, "container_overrides": rdma, "placement": map[string]int{"tp": 2, "pp": 1}})
				if err != nil {
					t.Fatal(err)
				}
				preview := r.do("POST", "/api/v1/evaluate", body)
				var eval dto.EvaluateResponse
				if preview.Code != 200 || json.Unmarshal(preview.Body.Bytes(), &eval) != nil || eval.OK {
					t.Fatalf("evaluate %d %s", preview.Code, preview.Body.String())
				}
				create := r.do("POST", "/api/v1/deployments", body)
				if create.Code != 400 || !strings.Contains(create.Body.String(), messages.ErrorDistributedTemplateRejected) {
					t.Fatalf("create %d %s", create.Code, create.Body.String())
				}
				var n int64
				if err := r.store.DB().Model(&store.Deployment{}).Where("name = ?", name).Count(&n).Error; err != nil || n != 0 {
					t.Fatalf("stored=%d error=%v", n, err)
				}
			})
			t.Run("pinned cards cannot reshape the effective launch", func(t *testing.T) {
				const name = "pinned-topology-mismatch"
				body, err := json.Marshal(map[string]any{"name": name, "served_name": name, "engine": "vllm", "target_vendor": "kunlunxin", "template_id": tpl.ID, "template_spec_source": "user", "template_spec_name": "bf16-vllm-kunlun-p800-xre502146-two-node", "nnodes": 2, "node_uuids": []string{"p800-a", "p800-b"}, "container_overrides": rdma, "placement": map[string]any{"tp": 4, "pp": 1, "gpus": []int{0, 1}}, "extra_args": "--tensor-parallel-size 1 --pipeline-parallel-size 4"})
				if err != nil {
					t.Fatal(err)
				}
				preview := r.do("POST", "/api/v1/evaluate", body)
				var eval dto.EvaluateResponse
				if preview.Code != 200 || json.Unmarshal(preview.Body.Bytes(), &eval) != nil || eval.OK {
					t.Fatalf("evaluate: %d %s", preview.Code, preview.Body.String())
				}
				create := r.do("POST", "/api/v1/deployments", body)
				if create.Code != 400 || !strings.Contains(create.Body.String(), "LAUNCH_TOPOLOGY_MISMATCH") {
					t.Fatalf("create: %d %s", create.Code, create.Body.String())
				}
				var count int64
				if err = r.store.DB().Model(&store.Deployment{}).Where("name = ?", name).Count(&count).Error; err != nil || count != 0 {
					t.Fatalf("stored %d deployments, err=%v", count, err)
				}
			})
			t.Run("valid layout can wait for occupied cards", func(t *testing.T) {
				nodes := []string{"p800-a", "p800-b"}
				for _, uuid := range nodes {
					node, err := r.store.NodeByUUID(uuid)
					if err != nil {
						t.Fatal(err)
					}
					occupant, err := createDeployment(r.store, &store.Deployment{Name: "busy-" + uuid, NodeID: node.ID, Engine: "vllm"})
					if err != nil {
						t.Fatal(err)
					}
					_, err = r.store.CreateInstance(&store.Instance{UUID: "busy-" + uuid, DeploymentID: occupant.ID, NodeID: node.ID, State: proto.InstRunning, GPUIndexes: "[0,1,2,3,4,5,6,7]"})
					if err != nil {
						t.Fatal(err)
					}
				}
				body, err := json.Marshal(map[string]any{"name": "valid-waiting", "engine": "vllm", "target_vendor": "kunlunxin", "template_id": tpl.ID, "template_spec_source": "user", "template_spec_name": "bf16-vllm-kunlun-p800-xre502146-two-node", "nnodes": 2, "node_uuids": nodes, "container_overrides": rdma, "placement": map[string]int{"tp": 1, "pp": 2}})
				if err != nil {
					t.Fatal(err)
				}
				rec := r.do("POST", "/api/v1/deployments", body)
				if rec.Code != http.StatusCreated {
					t.Fatalf("busy PP2 create: %d %.650s", rec.Code, rec.Body.String())
				}
			})
		}

	}
}

func TestPCIeTP2ImportRequiresExplicitCardPair(t *testing.T) {
	r := newOfficialCatalogRun(t)
	var archive bytes.Buffer
	if err := inferencecatalog.PackPackage(&archive, os.DirFS("../../../build/inference-templates/kunlun-pcie-tp2/catalog")); err != nil {
		t.Fatal(err)
	}
	if rec := r.do("POST", "/api/v1/inference-templates/import", archive.Bytes()); rec.Code != http.StatusOK {
		t.Fatalf("import: %d %s", rec.Code, rec.Body)
	}
	node := "pcie-pair"
	if _, err := r.store.RegisterNode(node, store.HashToken("pair"), node); err != nil {
		t.Fatal(err)
	}
	cards := []proto.GPUInfo{}
	for i := range 2 {
		cards = append(cards, proto.GPUInfo{Index: i, UUID: fmt.Sprintf("pair-%d", i), Name: "P800 PCIe", Vendor: "kunlunxin", ArchID: "kl3", MemoryTotalBytes: 96 << 30, Healthy: true})
	}
	if err := r.store.UpdateNodeStatus(node, proto.NodeStatus{Sys: proto.SysInfo{Hostname: node, OS: "linux", Arch: "amd64", RuntimeDriver: "docker", GPUVendor: "kunlunxin", Framework: "xre"}, Network: testManagement("192.0.2.10"), GPUs: cards}); err != nil {
		t.Fatal(err)
	}
	tpl, err := r.store.InferenceModelByModelID("qwen/qwen3.8-27b")
	if err != nil {
		t.Fatal(err)
	}
	for _, indexes := range [][]int{nil, {0, 1}} {
		request := map[string]any{"name": "tp2-pair", "served_name": "tp2-pair", "engine": "vllm", "target_vendor": "kunlunxin", "node_uuid": node, "template_id": tpl.ID, "template_spec_source": "user", "template_spec_name": "bf16-vllm-kunlun-pcie-tp2-interactive", "placement": map[string]any{"tp": 2, "gpus": indexes}}
		body, err := json.Marshal(request)
		if err != nil {
			t.Fatal(err)
		}
		rec := r.do("POST", "/api/v1/evaluate", body)
		var eval dto.EvaluateResponse
		if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &eval) != nil || eval.OK != (indexes != nil) {
			t.Fatalf("evaluate indexes=%v got %d %s", indexes, rec.Code, rec.Body)
		}
		rec = r.do("POST", "/api/v1/deployments", body)
		if indexes == nil {
			if rec.Code < 400 || rec.Code >= 500 || !strings.Contains(rec.Body.String(), "Select a verified physical card pair") {
				t.Fatalf("automatic create: %d %s", rec.Code, rec.Body)
			}
		} else if rec.Code != http.StatusCreated {
			t.Fatalf("explicit create: %d %s", rec.Code, rec.Body)
		}
	}
}

// Digest-pinned images can lack version metadata. Check the effective command
// for every rank so automatic sizing survives import and preview.
func checkSmallQwenRankDefaults(t *testing.T, rank dto.EvaluateRankCommand) {
	t.Helper()
	if rank.Env["VLLM_USE_V2_MODEL_RUNNER"] != "0" {
		t.Fatal("missing V1 runner selection in the evaluated rank environment")
	}
	args := rank.Command
	ctx, _ := deploy.LaunchFlag(args, "--max-model-len")
	graph, _ := deploy.LaunchFlag(args, "--compilation-config")
	var cfg struct {
		Mode string `json:"cudagraph_mode"`
	}
	if ctx != "auto" || !slices.Contains(args, "--enable-prefix-caching") || json.Unmarshal([]byte(graph), &cfg) != nil || cfg.Mode != "PIECEWISE" {
		t.Fatalf("unexpected small Qwen launch: %v", args)
	}
	for _, key := range []string{"--enforce-eager", "--no-enable-prefix-caching", "--max-num-seqs", "--max-num-batched-tokens"} {
		if slices.Contains(args, key) {
			t.Errorf("unexpected rank argument %s", key)
		}
	}
}

func registerKunlunCatalogNode(t *testing.T, st *store.Store, node string, rank, count int) {
	t.Helper()
	if _, err := st.RegisterNode(node, store.HashToken("test"), node); err != nil {
		t.Fatal(err)
	}
	cards := make([]proto.GPUInfo, 0, count)
	for i := range count {
		cards = append(cards, proto.GPUInfo{Index: i, UUID: fmt.Sprintf("kunlun-%d-%d", rank, i), Name: "P800 PCIe", Vendor: "kunlunxin", ArchID: "kl3", MemoryTotalBytes: 96 << 30, Healthy: true})
	}
	if err := st.UpdateNodeStatus(node, proto.NodeStatus{Sys: proto.SysInfo{Hostname: node, OS: "linux", Arch: "amd64", RuntimeDriver: "docker", GPUVendor: "kunlunxin", Framework: "xre"}, Network: kunlunRankInventory(rank), GPUs: cards}); err != nil {
		t.Fatal(err)
	}
}
