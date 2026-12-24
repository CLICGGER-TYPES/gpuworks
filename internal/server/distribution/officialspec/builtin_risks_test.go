package officialspec

import (
	"slices"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/inferencecatalog/seed"
)

// builtinLocalRisks are the high risks of the built-in templates that only
// this server's rules find: the code, with the variable for a risk of the
// environment. The official releases are made from these templates, so whoever
// imports or deploys one is asked to accept these beside the risks its
// signature declares. A line that has to be added for a harmless setting is a
// mistake in the rules. No template shows a container option (docker_option),
// a variable that reaches the node (host_access_env) or a model at an unusual
// path (model_mount).
var builtinLocalRisks = []string{
	"bundled_files",
	"code_loading_env LD_LIBRARY_PATH", // the vendor libraries of the GLM-5.4 image for PPU
	"code_loading_env NCCL_NET_PLUGIN",
	"code_loading_env PYTHONPATH",
	"code_loading_env VLLM_PLUGINS",
	"custom_entrypoint", // the command line of a callable adapter
	"download_source_env VLLM_USE_MODELSCOPE",
	"pre_start_argv",
	"third_party_image",         // an alternative image source
	"third_party_mutable_image", // an alternative image source
	"trust_remote_code",         // weights beside the first source
}

func TestBuiltinTemplatesShowOnlyKnownLocalRisks(t *testing.T) {
	catalog, err := seed.Catalog()
	if err != nil {
		t.Fatal(err)
	}
	found := map[string]string{} // a risk and the first spec that shows it
	for _, model := range catalog.Models {
		for _, spec := range model.Specs {
			signed := signedExposures(spec, WeightSummary(spec.Weights))
			for _, risk := range DeploymentRisks(spec) {
				if risk.Level != "high" || slices.Contains(signed, risk) {
					continue
				}
				line := risk.Code
				if risk.Field == "spec.env" {
					name, _, _ := strings.Cut(risk.Value, "=")
					line += " " + name
				}
				if found[line] == "" {
					found[line] = model.ModelID + " " + spec.Name + ": " + risk.Value
				}
			}
		}
	}
	for line, spec := range found {
		if !slices.Contains(builtinLocalRisks, line) {
			t.Errorf("a built-in template now asks to accept %q (%s)", line, spec)
		}
	}
	for _, line := range builtinLocalRisks {
		if found[line] == "" {
			t.Errorf("no built-in template shows %q any more", line)
		}
	}
}
