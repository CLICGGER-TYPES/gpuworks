package deployment

import (
	"errors"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/messages"
)

// TestCreateShortCircuitsConflictingContainerEnvBeforePlacement verifies that
// a create request with a variable in both env and env_unset fails immediately
// in checkRequest rather than falling through to automatic node picking, node
// filtering, or distributed parallelism calculation.
func TestCreateShortCircuitsConflictingContainerEnvBeforePlacement(t *testing.T) {
	var svc Service
	state := &createState{
		s:      &svc,
		ctx:    t.Context(),
		caller: testCaller,
		req: &dto.DeployRequest{
			Name:          "env-conflict",
			ServedName:    "env-conflict",
			PlacementMode: "auto",
			ContainerOverrides: map[string]any{
				"env":       map[string]any{"HF_HUB_OFFLINE": "1"},
				"env_unset": []string{"HF_HUB_OFFLINE"},
			},
		},
	}
	err := state.checkRequest()
	var product *messages.ProductError
	if KindOf(err) != KindInvalid || !errors.As(err, &product) || product.Code() != messages.ErrorContainerEnvSetAndUnset {
		t.Fatalf("checkRequest() = %v, want invalid %s", err, messages.ErrorContainerEnvSetAndUnset)
	}
	if got := product.Params()["key"]; got != "HF_HUB_OFFLINE" {
		t.Fatalf("params.key = %v, want HF_HUB_OFFLINE", got)
	}
}
