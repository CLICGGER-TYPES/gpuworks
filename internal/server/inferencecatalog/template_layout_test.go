package inferencecatalog

import (
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/parallelism"
	"gpuworks.ai/gpuworks/internal/server/pdmode"
)

func TestCatalogRejectsAmbiguousOrInvalidTemplateLayouts(t *testing.T) {
	for _, tc := range []struct {
		name                string
		shape               parallelism.MultiNodeShape
		mode, command, want string
	}{
		{"single node", parallelism.MultiNodeShape{Nodes: 1, TP: 2}, "", "", "multi_node requires"},
		{"no degree", parallelism.MultiNodeShape{Nodes: 2}, "", "", "multi_node requires"},
		{"negative pipeline", parallelism.MultiNodeShape{Nodes: 2, TP: 2, PP: -1}, "", "", "multi_node requires"},
		{"negative replicas", parallelism.MultiNodeShape{Nodes: 2, TP: 2, Replicas: -1}, "", "", "multi_node requires"},
		{"PD mixed with ordinary layout", parallelism.MultiNodeShape{Nodes: 2, TP: 2}, "sglang-mooncake", "", "multi_node requires"},
		{"rank blind script", parallelism.MultiNodeShape{Nodes: 2, TP: 2}, "", "exec python3 -m sglang.launch_server", "must distinguish its ranks"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cat, err := ParseYAML([]byte(hygonPDSpecYAML))
			if err != nil {
				t.Fatal(err)
			}
			s := &cat.Models[0].Specs[0]
			s.PDRoles, s.PDMode, s.ManualCommand, s.MultiNode = nil, tc.mode, tc.command, &tc.shape
			if err := ValidateFlatCatalog(&cat); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("want %q, got %v", tc.want, err)
			}
		})
	}
}

func TestCatalogRejectsPolicyWithoutSupportingPDMode(t *testing.T) {
	for _, spec := range []InferenceSpec{
		{PDPolicy: &pdmode.Policies{Fallback: "fail"}},
		{PDMode: "vllm-nixl", PDPolicy: &pdmode.Policies{Fallback: "unknown"}},
		{PDMode: "vllm-nixl", PDPolicy: &pdmode.Policies{KVLoadFailure: "unknown"}},
	} {
		if err := validatePDShape("example/model", &spec); err == nil || !strings.Contains(err.Error(), "pd_policy") {
			t.Fatalf("invalid policy %v: %v", spec.PDPolicy, err)
		}
	}
}
