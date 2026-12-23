package deployment

import (
	"slices"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/deploy"
)

// Turning remote code on is a new risk when any weights it is loaded from are
// untrusted, the components' of the template included.
func TestEditedLaunchRisksCoverComponentWeights(t *testing.T) {
	for repo, want := range map[string][]string{"someone/encoder": {"spec.components"}, "qwen/encoder": nil} {
		snapshot := deploy.CatalogSelection{
			Engine: "vllm", WeightProvider: "huggingface", WeightRepoID: "qwen/main",
			Components: []deploy.ComponentBinding{{Name: "encoder", Role: "text_encoder", Provider: "huggingface", RepoID: repo}},
		}
		launch := editedLaunch{Image: "gpuworks/gpuworks-runner:test"}
		before, err := launch.highRisks(snapshot)
		if err != nil {
			t.Fatal(err)
		}
		launch.Quick.TrustRemote = true
		after, err := launch.highRisks(snapshot)
		if err != nil {
			t.Fatal(err)
		}
		var added []string
		for id, field := range after {
			if _, ok := before[id]; !ok {
				added = append(added, field)
			}
		}
		if len(before) != 0 || !slices.Equal(added, want) {
			t.Errorf("%s: before %v, added %v, want %v", repo, before, added, want)
		}
	}
}
