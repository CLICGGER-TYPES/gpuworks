package deployment

import (
	"encoding/json"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/deploy"
	"gpuworks.ai/gpuworks/internal/server/imagecatalog"
	"gpuworks.ai/gpuworks/internal/server/messages"
)

func TestPoolingCatalogReleases(t *testing.T) {
	catalog, err := imagecatalog.Seed()
	if err != nil {
		t.Fatal(err)
	}
	for _, series := range catalog.Series {
		if series.Engine != deploy.EngineVLLM && series.Engine != deploy.EngineSGLang {
			continue
		}
		for _, row := range series.Versions {
			version := deploy.ImageEngineVersion(series.Engine, row.ImageRef, row.EngineVersion)
			warnings := deploy.PoolingTaskWarnings(series.Engine, version, []string{"--runner", "pooling"})
			// The V100 runner records the fork's own version (runner matrix),
			// which cannot be compared to upstream vLLM releases.
			if row.EngineVersion == "1cat1.5.1" {
				if len(warnings) != 1 || warnings[0].Code != messages.WarningPoolingTaskUnverified {
					t.Errorf("%s: expected unknown fork support, got %+v", row.ImageRef, warnings)
				}
				continue
			}
			if series.Engine == deploy.EngineSGLang {
				if len(warnings) != 1 || warnings[0].Code != messages.WarningPoolingTaskIncompatible {
					t.Errorf("%s: expected an incompatible flag, got %+v", row.ImageRef, warnings)
				}
			} else if len(warnings) != 0 {
				t.Errorf("%s: unexpected runner warnings: %+v", row.ImageRef, warnings)
			}
		}
	}
}

func TestPoolingMaterializationPreservesCommandOwnership(t *testing.T) {
	for _, tc := range []struct {
		name, extra string
		overrides   map[string]any
		entrypoint  []string
	}{
		{name: "manual command", overrides: map[string]any{"command_mode": "manual", "cmd_display": "python3 custom.py"}},
		{name: "full command replacement", overrides: map[string]any{"cmd_display": "python3 custom.py"}},
		{name: "custom entrypoint", entrypoint: []string{"python3", "custom.py"}},
		{name: "explicit runner", extra: "--runner generate"},
		{name: "explicit legacy task", extra: "--task auto"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := &dto.DeployRequest{ExtraArgs: tc.extra, ContainerOverrides: tc.overrides}
			selection := templateSelection{APIContract: json.RawMessage(`{"operations":[{"type":"openai.rerank"}]}`), Entrypoint: tc.entrypoint}
			result, err := materializeDeployRequest("vllm", req, selection, nil, "0.23.0")
			if err != nil {
				t.Fatal(err)
			}
			joined := strings.Join(append(result.TemplateResidual, result.UserResidual...), " ")
			if strings.Contains(joined, "pooling") || (tc.extra == "" && (strings.Contains(joined, "--runner") || strings.Contains(joined, "--task"))) {
				t.Fatalf("command gained implicit task: %v", joined)
			}
			if tc.extra != "" && joined != tc.extra {
				t.Fatalf("explicit selection changed: %q want %q", joined, tc.extra)
			}
		})
	}
}
