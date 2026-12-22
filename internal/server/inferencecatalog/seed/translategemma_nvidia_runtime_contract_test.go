package seed

import (
	"testing"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/deploy"
)

const translateGemmaTemplatePath = "/tmp/gpuworks-translategemma.jinja"

func TestNVIDIATranslateGemmaLaunchUsesCheckpointAdapter(t *testing.T) {
	cases := []struct {
		model, spec string
	}{
		{"google/translategemma-4b-it", "bf16-small-4b-vllm-nvidia-general"},
		{"google/translategemma-27b-it", "bf16-default-vllm-nvidia-general"},
		{"google/translategemma-27b-it", "bf16-vllm-optimized-vllm-nvidia-general"},
	}
	for _, tc := range cases {
		t.Run(tc.model+"/"+tc.spec, func(t *testing.T) {
			_, spec := catalogSpec(t, tc.model, tc.spec)
			engine, err := deploy.SelectEngine(spec.Engine)
			if err != nil {
				t.Fatal(err)
			}
			input := builtinLaunchInput(engine, spec.GPUs.Vendor, spec,
				launchOption{runtimeDriver: proto.RuntimePreferenceDocker}, 1, 1, nil)
			launch, err := deploy.ResolveLaunch(input)
			if err != nil {
				t.Fatal(err)
			}
			actualTemplate, _ := deploy.LaunchFlag(launch.Argv, "--chat-template")
			if !containsArgumentPair(launch.Argv, "--chat-template-content-format", "openai") ||
				actualTemplate != translateGemmaTemplatePath ||
				launch.PreStartScript == "" || launch.Env["TRANSLATEGEMMA_MODEL_PATH"] != deploy.DefaultModelMount {
				t.Fatalf("the launch must normalize OpenAI messages with the checkpoint's template: %+v", launch)
			}
			if _, imageDisabled := deploy.VLLMInputRestrictions(launch.Argv); imageDisabled {
				t.Fatalf("Google weights support image input in %s: %v", tc.spec, launch.Argv)
			}
		})
	}
}
