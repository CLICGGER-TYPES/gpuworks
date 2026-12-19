package seed

import (
	"slices"
	"strconv"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/deploy"
)

// A cold start of DeepSeek-V4.1-Flash-1214 on eight PPU-ZW810E cards can keep
// rank 0 in DeepGEMM JIT while the other ranks wait for its NCCL ID; a field
// run lost all seven after the default 600 s wait. Each spec states both
// waits at its own startup limit, so the platform deadline decides first and
// a later change to that limit has to update the waits with it.
func TestDeepSeekV41PPUWaitsLastTheStartupLimit(t *testing.T) {
	engine, err := deploy.SelectEngine(deploy.EngineSGLang)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"w4a8-sglang-ppu-810e-tp8-dspark", "fp4-sglang-ppu-810e-tp8-1m"} {
		t.Run(name, func(t *testing.T) {
			_, spec := catalogSpec(t, "deepseek-ai/deepseek-v4.1-flash-1214", name)
			launch, err := deploy.ResolveLaunch(deploy.ResolveLaunchInput{
				Engine: engine,
				Params: deploy.Params{
					ModelPath: "/model", APIPort: 30000,
					TensorParallel: 8, TemplateArgs: spec.Args, TemplateEnv: spec.Env,
				},
				PlacementVariables: ppuResolve(t, spec, 8).Variables,
				APIContract:        spec.API,
			})
			if err != nil {
				t.Fatal(err)
			}
			command := append(slices.Clone(launch.Entrypoint), launch.Argv...)
			limit := strconv.Itoa(spec.StartTimeoutSec)
			for _, flag := range []string{"--dist-timeout", "--watchdog-timeout"} {
				if got, count := commandFlagValue(command, flag), commandFlagCount(command, flag); got != limit || count != 1 {
					t.Errorf("%s launched %s %q %d time(s), want %s once to match start_timeout_sec: %v", name, flag, got, count, limit, command)
				}
			}
		})
	}
}
