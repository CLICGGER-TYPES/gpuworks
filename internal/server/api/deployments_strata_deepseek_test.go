package api

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"testing"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/deploy"
	"gpuworks.ai/gpuworks/internal/server/imagecatalog"
	"gpuworks.ai/gpuworks/internal/server/inferencecatalog"
	"gpuworks.ai/gpuworks/internal/server/inferencecatalog/seed"
	"gpuworks.ai/gpuworks/internal/server/planning"
	"gpuworks.ai/gpuworks/internal/server/store"
)

func TestStrataDeepSeekEvaluateAndCreateAdmission(t *testing.T) {
	const modelID = "ista-daslab/deepseek-v4.1-flash-1017-strata"
	catalog, digest, err := seed.CatalogWithDigest()
	if err != nil {
		t.Fatal(err)
	}
	var fixture inferencecatalog.FlatCatalog
	for _, m := range catalog.Models {
		if m.ModelID == modelID {
			fixture.Models = append(fixture.Models, m)
		}
	}
	if len(fixture.Models) != 1 {
		t.Fatal("missing built-in Strata DeepSeek template")
	}

	for _, tc := range []struct {
		name, nodes, reason string
	}{
		{"cross-node", `"nnodes":2,"node_uuids":["strata","worker"]`, "Strata DeepSeek supports one node per instance"},
		{"dual-gpu", `"nnodes":1,"node_uuid":"strata","placement":{"gpus":[0,1],"tp":2}`, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := newAcquisitionStore(t)
			if _, err := imagecatalog.SyncSeed(st.ImageCatalogRepo()); err != nil {
				t.Fatal(err)
			}
			if err := inferencecatalog.ReconcileUpstreamCatalog(st, fixture, digest); err != nil {
				t.Fatal(err)
			}
			template, err := st.InferenceModelByModelID(modelID)
			if err != nil {
				t.Fatal(err)
			}
			for rank, id := range []string{"strata", "worker"} {
				if _, err := st.RegisterNode(id, store.HashToken("token"), id); err != nil {
					t.Fatal(err)
				}
				card := proto.GPUInfo{Index: 0, Name: "Quadro RTX 8000", Vendor: "nvidia", ArchID: "sm_75",
					ComputeCapability: "7.5", DriverVersion: "580.65.06", MemoryTotalBytes: 48 << 30, Healthy: true}
				gpus := []proto.GPUInfo{card}
				if tc.name == "dual-gpu" {
					card.Index = 1
					card.Name, card.ArchID, card.ComputeCapability = "NVIDIA GeForce RTX 3080", "sm_86", "8.6"
					card.MemoryTotalBytes = 20 << 30
					gpus = append(gpus, card)
				}
				if err := st.UpdateNodeStatus(id, proto.NodeStatus{
					Sys:  proto.SysInfo{Hostname: id, Arch: "amd64", OS: "linux", RuntimeDriver: "docker", GPUVendor: "nvidia", Framework: "cuda", FrameworkVersion: "13.0", DiskTotalKB: 1 << 30},
					GPUs: gpus, Network: testManagement(fmt.Sprintf("10.0.0.%d", rank+1)),
				}); err != nil {
					t.Fatal(err)
				}
			}
			h := &apiHandlers{d: Deps{Store: st, Online: func(string) bool { return true }}}
			request := fmt.Sprintf(`{"name":%q,"served_name":%q,"template_id":%d,"template_spec_source":"upstream","template_spec_name":"iq2-xxs-strata-nvidia","engine":"callable","placement_mode":"manual",%s}`,
				tc.name, tc.name, template.ID, tc.nodes)
			eval, status, create := fitParityAnswers(t, h, request)
			if tc.reason == "" {
				if string(eval["ok"]) != "true" || status != http.StatusCreated {
					t.Fatalf("evaluate=%s create=%d %s", eval["errors"], status, create)
				}
				assertStrataDeepSeekLaunch(t, st)
				return
			}
			var refusal struct {
				Code string
			}
			if err := json.Unmarshal([]byte(create), &refusal); err != nil {
				t.Fatal(err)
			}
			quotedReason, err := json.Marshal(tc.reason)
			if err != nil {
				t.Fatal(err)
			}
			if string(eval["ok"]) != "false" || status != http.StatusBadRequest || refusal.Code == "" ||
				(!bytes.Contains(eval["errors"], quotedReason) && !bytes.Contains(eval["plan"], quotedReason)) ||
				!bytes.Contains([]byte(create), quotedReason) {
				t.Fatalf("evaluate ok=%s errors=%s plan=%s create=%d %s", eval["ok"], eval["errors"], eval["plan"], status, create)
			}
			rows, err := st.ListDeployments()
			if err != nil || len(rows) != 0 {
				t.Fatalf("refused deployment was persisted: %d rows, %v", len(rows), err)
			}
		})
	}
}

// Exercise the launch inputs read from a newly created deployment, using
// synthetic node paths in place of the six large GGUF inputs.
func assertStrataDeepSeekLaunch(t *testing.T, st *store.Store) {
	t.Helper()
	const quay = "quay.io/gpuworks/gpuworks-runner:cuda13.0-strata0.1.59-r5@sha256:d4b3454c31294edd3db35883ac77d380915c43173557bce084442afde6fac1e9"
	const dockerHub = "gpuworks/gpuworks-runner:cuda13.0-strata0.1.59-r5@sha256:d4b3454c31294edd3db35883ac77d380915c43173557bce084442afde6fac1e9"
	rows, err := st.ListDeployments()
	if err != nil || len(rows) != 1 {
		t.Fatalf("deployments = %d, %v", len(rows), err)
	}
	deployment := &rows[0]
	selection, err := deploy.DecodeCatalogSelection([]byte(deployment.CatalogSelectionSnapshot))
	if err != nil {
		t.Fatal(err)
	}
	wantMounts := []string{"/model", "/models/deepseek-shard2", "/models/deepseek-shard3",
		"/models/deepseek-shard4", "/models/deepseek-engram", "/models/deepseek-dspark"}
	if len(selection.Components) != len(wantMounts) {
		t.Fatalf("bound %d GGUF components, want %d", len(selection.Components), len(wantMounts))
	}
	paths := &planning.ModelPaths{Components: map[uint]string{}}
	for i, component := range selection.Components {
		if component.MountPath != wantMounts[i] || component.StoreModelID == 0 || paths.Components[component.StoreModelID] != "" {
			t.Fatalf("component %d has incorrect or duplicate model binding: %+v", i, component)
		}
		paths.Components[component.StoreModelID] = "/srv/models/" + component.Name
	}
	node, err := st.NodeWithGPUs("strata")
	if err != nil {
		t.Fatal(err)
	}
	request, _, primary, err := planning.DeploymentLaunch(deployment, nil, node, nil, paths)
	if err != nil {
		t.Fatal(err)
	}
	if primary != "/srv/models/target" || request.ModelMount != wantMounts[0] ||
		len(request.ComponentMounts) != len(wantMounts)-1 {
		t.Fatalf("primary = %q -> %q, auxiliary mounts = %+v", primary, request.ModelMount, request.ComponentMounts)
	}
	for i, mount := range request.ComponentMounts {
		component := selection.Components[i+1]
		if mount.Source != paths.Components[component.StoreModelID] || mount.Target != wantMounts[i+1] || !mount.ReadOnly {
			t.Fatalf("auxiliary mount %d = %+v", i, mount)
		}
	}
	plan, err := planning.ImagePullPlanFor(st, nil, planning.LaunchSourceFromDeployment(deployment), node, selection)
	if err != nil || deployment.Image != dockerHub || !slices.Equal(plan.Refs(), []string{quay, dockerHub}) {
		t.Fatalf("image = %q, pull refs = %v, err = %v", deployment.Image, plan.Refs(), err)
	}
}
