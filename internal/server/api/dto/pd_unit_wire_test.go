package dto

import (
	"encoding/json"
	"reflect"
	"testing"
)

// TestDeploymentPDUnitPlacementWaitWire locks down the literal wire JSON for
// DeploymentPDUnit.PlacementWait when present and verifies it is omitted when nil.
func TestDeploymentPDUnitPlacementWaitWire(t *testing.T) {
	for _, tc := range []struct {
		name string
		in   DeploymentPDUnit
		wire string
	}{
		{
			name: "waiting on pinned cards",
			in: DeploymentPDUnit{
				NodeUUID: "node-prefill",
				GPUs:     []int{0},
				PlacementWait: &ScheduleReason{
					Code: "pinned_gpus_unavailable",
					Params: map[string]any{
						"gpus":    []any{float64(0)},
						"holders": []any{map[string]any{"deployment": "chat-bot", "state": "running"}},
						"node":    "node-prefill",
					},
				},
			},
			wire: `{"node_uuid":"node-prefill","gpus":[0],"placement_wait":{"code":"pinned_gpus_unavailable","params":{"gpus":[0],"holders":[{"deployment":"chat-bot","state":"running"}],"node":"node-prefill"}}}`,
		},
		{
			name: "omitted when nil",
			in:   DeploymentPDUnit{NodeUUID: "node-decode", GPUs: []int{1}},
			wire: `{"node_uuid":"node-decode","gpus":[1]}`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := marshalString(t, tc.in); got != tc.wire {
				t.Fatalf("marshal\n got %s\nwant %s", got, tc.wire)
			}
			var back DeploymentPDUnit
			if err := json.Unmarshal([]byte(tc.wire), &back); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(back, tc.in) {
				t.Fatalf("round trip = %+v, want %+v", back, tc.in)
			}
		})
	}
}
