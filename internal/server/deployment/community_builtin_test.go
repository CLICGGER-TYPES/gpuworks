package deployment

import (
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/deploy"
	"gpuworks.ai/gpuworks/internal/server/inferencecatalog/seed"
	"gpuworks.ai/gpuworks/internal/server/placement"
)

// The resolvers of the built-in templates answer with numbers only, and no
// deployment of one asks to accept anything because of its resolver. The
// official releases are made from these templates.
func TestBuiltinResolversAddNoRisk(t *testing.T) {
	catalog, err := seed.Catalog()
	if err != nil {
		t.Fatal(err)
	}
	judged := 0
	for _, model := range catalog.Models {
		for _, spec := range model.Specs {
			if spec.Placement == nil || strings.TrimSpace(spec.Placement.Resolver) == "" {
				continue
			}
			name, source := model.ModelID+" "+spec.Name, spec.Placement.Resolver
			reading := readResolver(source)
			if !reading.numbers || !reading.all {
				t.Errorf("%s: the resolver is not known to answer with numbers only", name)
				continue
			}
			engine, err := deploy.SelectEngine(spec.Engine)
			if err != nil {
				t.Fatal(name, err)
			}
			placed := false
			for _, count := range []int{1, 2, 4, 8, 16} {
				for _, memory := range []float64{16, 24, 32, 48, 64, 80, 96, 128, 141, 192, 288, 512} {
					gpu := placement.GPU{Count: count, Vendor: spec.GPUs.Vendor, MinMemoryGiB: memory, Automatic: true, TensorParallel: count}
					for i := range count {
						gpu.Names, gpu.MemoriesGiB, gpu.Indexes = append(gpu.Names, "card"), append(gpu.MemoriesGiB, memory), append(gpu.Indexes, i)
					}
					for _, gpu.NNodes = range []int{1, 2, 4} {
						answer, err := placement.Resolve(t.Context(), source, gpu)
						if placed || err != nil || answer.Reason != "" {
							continue
						}
						launch := judgedLaunch{template: spec, resolver: reading, input: deploy.ResolveLaunchInput{
							Engine: engine, Image: spec.Image, Entrypoint: spec.Entrypoint, PreStartArgv: spec.PreStartArgv, PreStartScript: spec.PreStartScript,
							TemplateDockerArgs: spec.DockerArgs, TemplateShmBytes: spec.ShmBytes, PlacementVariables: placement.RuntimeVariables(answer, count, count, "/model"),
							Params: deploy.Params{ModelPath: "/model", ServedName: "m", APIPort: 8000, AssignedGPUs: count, TensorParallel: count, NNodes: gpu.NNodes,
								Vendor: spec.GPUs.Vendor, TemplateArgs: spec.Args, TemplateEnv: spec.Env},
						}}
						if spec.ManualCommand != "" {
							launch.input.ContainerOverrides = deploy.ContainerOverrides{CommandMode: "manual", CmdDisplay: spec.ManualCommand}
						}
						launch, err = launch.with(launch.input.PlacementVariables)
						if err != nil {
							t.Fatal(name, err)
						}
						if len(launch.input.PlacementVariables) == 0 {
							t.Errorf("%s: the planned variables make no launch", name)
						}
						own, err := launch.risks()
						if err != nil {
							t.Fatal(name, err)
						}
						shown := map[string]bool{}
						for _, risk := range own {
							shown[risk.ID] = true
						}
						added, err := launch.placedElsewhere(shown)
						if err != nil {
							t.Fatal(name, err)
						}
						for _, risk := range added {
							t.Errorf("%s: the resolver adds %s %s %q", name, risk.Code, risk.Field, risk.Value)
						}
						placed = true
						judged++
					}
				}
			}
			if !placed {
				t.Errorf("%s: no cards were found for the resolver", name)
			}
		}
	}
	if judged == 0 {
		t.Fatal("no template was judged")
	}
}
