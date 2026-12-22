package deployment

import (
	"encoding/json"
	"slices"
	"strings"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/deploy"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// PlaygroundInputModalities intersects the model declaration with the limits
// on replicas that can serve it. An undeclared model retains the Playground's
// legacy attachment support for every input the launch did not disable.
func PlaygroundInputModalities(dep *store.Deployment, declared string, instances []store.Instance, sleeping bool) []string {
	var modalities []string
	if json.Unmarshal([]byte(declared), &modalities) != nil || len(modalities) == 0 {
		modalities = nil
	}
	if dep.Engine != deploy.EngineVLLM || len(modalities) == 1 && modalities[0] == "text" {
		return modalities
	}
	var selection struct {
		WeightRepoID string `json:"weight_repo_id"`
	}
	if dep.CatalogSelectionSnapshot != "" {
		_ = json.Unmarshal([]byte(dep.CatalogSelectionSnapshot), &selection)
	}
	for i := range instances {
		in := &instances[i]
		if in.State != proto.InstRunning || in.Headless || in.APIPort <= 0 {
			continue
		}
		desired, err := in.DesiredState()
		if err != nil || !sleeping && (in.SleepLevel > 0 || desired.DesiredSleep > 0) {
			continue
		}
		args := playgroundEngineArgs(desired.ResolvedLaunch)
		languageOnly, imageDisabled := deploy.VLLMInputRestrictions(args)
		if languageOnly || textOnlyChatTemplate(args, selection.WeightRepoID) {
			if modalities == nil {
				return []string{"text"}
			}
			return slices.DeleteFunc(modalities, func(value string) bool { return value != "text" })
		}
		if imageDisabled {
			if modalities == nil {
				modalities = []string{"text", "audio", "video"}
			} else {
				modalities = slices.DeleteFunc(modalities, func(value string) bool { return value == "image" })
			}
		}
	}
	return modalities
}

func playgroundEngineArgs(launch proto.ResolvedLaunch) []string {
	// Older structured launches omit command_mode. Image-entry launches also
	// carry their engine flags directly in argv.
	if launch.CommandMode == "" || launch.CommandMode == string(deploy.CommandImageEntry) {
		return launch.Argv
	}
	return deploy.LaunchEngineArgs(deploy.EngineVLLM, launch)
}

// The published optimized profile uses a native text-only template for
// Infomaniak weights. The catalog adapter preserves that limit. The Google
// weights offered for the same profile support image input and a custom
// template takes precedence over the catalog or checkpoint's native one.
// Remove this repository-specific fallback once catalog weight sources can
// declare per-source input_modalities overrides directly.
func textOnlyChatTemplate(args []string, weightRepo string) bool {
	if !strings.EqualFold(weightRepo, "Infomaniak-AI/vllm-translategemma-27b-it") {
		return false
	}
	path, custom := deploy.LaunchFlag(args, "--chat-template")
	return !custom || path == "/tmp/gpuworks-translategemma.jinja"
}
