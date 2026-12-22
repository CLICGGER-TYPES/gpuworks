package planning

import (
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/chipmatch"
	"gpuworks.ai/gpuworks/internal/server/deploy"
	"gpuworks.ai/gpuworks/internal/server/inferencecatalog"
	"gpuworks.ai/gpuworks/internal/server/store"
)

func TestPCIeQwenTemplateLaunch(t *testing.T) {
	st, err := store.Open("file:kunlun-launch-simulation?mode=memory&cache=shared", bus.New())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	for _, tc := range []struct {
		name, path string
		cards      int
	}{
		{"27B PCIe TP2", "../../../build/inference-templates/kunlun-pcie-tp2/catalog/models/qwen/qwen3.8-27b/model.yaml", 2},
		{"27B legacy PCIe", "../inferencecatalog/seed/catalog/models/qwen/qwen3.8-27b/model.yaml", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw, err := os.ReadFile(tc.path)
			if err != nil {
				t.Fatal(err)
			}
			var model inferencecatalog.InferenceModel

			if err := yaml.Unmarshal(raw, &model); err != nil {
				t.Fatal(err)
			}
			i := slices.IndexFunc(model.Specs, func(spec inferencecatalog.InferenceSpec) bool {
				return spec.GPUs.Vendor == "kunlunxin"
			})
			if i < 0 {
				t.Fatal("template has no Kunlun spec")
			}
			spec := model.Specs[i]
			if tc.cards == 2 {
				for name, want := range map[string]bool{"P800 PCIe": true, "Kunlunxin P800 PCIe": true, "P800 OAM": false} {
					got := chipmatch.Evaluate(chipmatch.GPU{Name: name, Vendor: "kunlunxin"}, chipmatch.Predicate{Name: spec.GPUs.Name, Vendor: spec.GPUs.Vendor})
					if got.Matched != want {
						t.Errorf("card %s: matched=%v, want %v", name, got.Matched, want)
					}
				}
			}
			resolver, err := json.Marshal(spec.Placement)
			if err != nil {
				t.Fatal(err)
			}
			hardware, err := json.Marshal(spec.GPUs)
			if err != nil {
				t.Fatal(err)
			}
			req := kunlunReviewRequest(t)
			req.Selection = deploy.CatalogSelection{
				Image: spec.Image, Placement: resolver, GPUs: hardware,
				Entrypoint: spec.Entrypoint, ExtraArgs: spec.Args, Env: spec.Env,
				DockerArgs: spec.DockerArgs, WeightBytes: spec.WeightBytes, PreStartScript: spec.PreStartScript,
			}
			req.Source.Image = spec.Image
			req.Node.RuntimeDriver = "docker"
			req.Node.GPUs = nil
			req.APIPort = 30000
			var selected []int
			for index := range tc.cards {
				card := "P800 PCIe"
				req.Node.GPUs = append(req.Node.GPUs, store.GPU{
					Index: index, UUID: fmt.Sprintf("kunlun-%d", index), Name: card,
					Vendor: "kunlunxin", ArchID: "kl3", MemoryTotal: 96 << 30,
				})
				selected = append(selected, index)
			}
			req.Placement, err = ParsePlacement(map[string]any{"gpus": selected})
			if err != nil {
				t.Fatal(err)
			}
			for _, preview := range []bool{true, false} {
				req.Preview = preview
				plan, refusal, err := PlanTemplateLaunch(t.Context(), st, storeNetworks(st), req.Node, req, req.Selection)
				if err != nil {
					t.Fatalf("preview=%t: %v", preview, err)
				}
				if refusal != nil || plan.Output.Result.Plan == nil || len(plan.Output.Result.Plan.GPUIndexes) != tc.cards {
					t.Fatalf("preview=%t: refusal=%+v result=%+v", preview, refusal, plan.Output.Result)
				}
				argv := " " + strings.Join(plan.Resolved.Argv, " ") + " "
				if !strings.Contains(argv, fmt.Sprintf(" --tensor-parallel-size %d ", tc.cards)) {
					t.Fatalf("preview=%t: unexpected argv %s", preview, argv)
				}
			}
		})
	}
}
