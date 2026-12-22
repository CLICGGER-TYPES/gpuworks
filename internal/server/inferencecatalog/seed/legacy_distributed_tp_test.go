package seed

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/deploy"
	"gpuworks.ai/gpuworks/internal/server/parallelism"
	"gpuworks.ai/gpuworks/internal/server/placement"
	"gpuworks.ai/gpuworks/internal/server/planning"
	"gpuworks.ai/gpuworks/internal/server/store"
)

func TestLegacyGranite910BDistributedLaunchKeepsStoredTP(t *testing.T) {
	catalog, err := Catalog()
	if err != nil {
		t.Fatal(err)
	}
	for _, model := range catalog.Models {
		if model.ModelID != "ibm-granite/granite-3.1-8b-instruct" {
			continue
		}
		for _, spec := range model.Specs {
			if !strings.HasPrefix(spec.Name, "bf16-sglang-ascend-") || strings.Contains(spec.Name, "-a3-") {
				continue
			}
			snapshot := deploy.CatalogSelection{
				SpecName: spec.Name, Engine: spec.Engine, Image: spec.Image, ExtraArgs: spec.Args,
			}
			snapshot.Placement, err = json.Marshal(spec.Placement)
			if err != nil {
				t.Fatal(err)
			}
			raw, err := snapshot.Encode()
			if err != nil {
				t.Fatal(err)
			}
			snapshot, err = deploy.DecodeCatalogSelection(raw)
			if err != nil {
				t.Fatal(err)
			}
			result, err := placement.Resolve(t.Context(), snapshot.PlacementResolver(), placement.GPU{
				Count: 2, NNodes: 2, MinMemoryGiB: 32,
			})
			if err != nil || result.Variables["TP_SIZE"] != int64(2) {
				t.Fatalf("expected the Granite resolver's rank-local TP2, got %+v / %v", result, err)
			}
			node := &store.Node{GPUVendor: "ascend", RuntimeDriver: "nerdctl"}
			for i := range 2 {
				node.GPUs = append(node.GPUs, store.GPU{Index: i, Name: "Ascend 910B4", Vendor: "ascend", MemoryTotal: 32 << 30})
			}
			for rank := range 2 {
				plan, err := planning.ResolveAllocatedLaunch(planning.LaunchRequest{
					AsStored: true, Selection: snapshot, Node: node, Engine: spec.Engine, ModelMount: "/model",
					Source:     planning.LaunchSourceFromDeployment(&store.Deployment{Image: spec.Image}),
					Topology:   planning.DistTopology{NNodes: 2, NodeRank: rank, Headless: rank > 0},
					MasterAddr: "192.0.2.1", MasterPort: deploy.DefaultMasterPort,
				}, []int{0, 1}, 2, parallelism.Spec{TP: 4, PP: 1, NNodes: 2}, 30000, result.Variables, 0, false)
				if err != nil {
					t.Fatalf("rank %d: %v", rank, err)
				}
				args := append(slices.Clone(plan.Resolved.Entrypoint), plan.Resolved.Argv...)
				tp := slices.Index(args, "--tp-size")
				if tp < 0 || tp+1 >= len(args) || args[tp+1] != "4" {
					t.Fatalf("rank %d did not launch with stored TP4: %v", rank, args)
				}
			}
			return
		}
	}
	t.Fatal("Granite 3.1 8B 910B fixture missing from the embedded catalog")
}
