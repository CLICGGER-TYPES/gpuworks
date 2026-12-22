package deploy

import (
	"encoding/json"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/messages"
)

func TestTemplateDockerBridge(t *testing.T) {
	for _, tc := range []struct {
		name       string
		bridge     bool
		unresolved bool
		params     Params
		rejected   bool
	}{
		{name: "legacy distributed host", params: Params{NNodes: 2}},
		{name: "docker", bridge: true, params: Params{RuntimeDriver: "docker"}},
		{name: "draft without node", bridge: true, unresolved: true},
		{name: "unknown runtime at launch", bridge: true, rejected: true},
		{name: "nerdctl", bridge: true, params: Params{RuntimeDriver: "nerdctl"}, rejected: true},
		{name: "multi-node", bridge: true, params: Params{RuntimeDriver: "docker", NNodes: 2}, rejected: true},
		{name: "PD", bridge: true, params: Params{RuntimeDriver: "docker", PD: &PDLaunch{}}, rejected: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := validateLaunchNetwork(ResolveLaunchInput{
				TemplateDockerBridge: tc.bridge, AllowUnresolved: tc.unresolved, Params: tc.params,
			})
			if !tc.rejected {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			if code, _ := messages.HTTPErrorCode(400, err); code != messages.ErrorTemplateDockerBridgeUnsupported {
				t.Fatalf("unexpected refusal %v", err)
			}
		})
	}
}

func TestCatalogSelectionReadsBridgeOnlyWhenDeclared(t *testing.T) {
	for _, tc := range []struct {
		placement string
		bridge    bool
	}{
		{`{"language":"starlark","resolver":"def resolve(gpu): return accept()"}`, false},
		{`{"language":"starlark","resolver":"def resolve(gpu): return accept()","docker_bridge":true}`, true},
	} {
		s := CatalogSelection{Placement: json.RawMessage(tc.placement)}
		if s.DockerBridge() != tc.bridge || s.PlacementResolver() == "" {
			t.Fatalf("invalid placement read for %s", tc.placement)
		}
	}
}
