package deployment

import (
	"testing"

	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/planning"
	"gpuworks.ai/gpuworks/internal/server/sleep"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// A refused wake says who keeps the memory: awake occupants before other
// sleepers, other tenants' by count alone, and nobody when neither explains
// it (the room went to replicas woken before it in the same request, or the
// card was not described).
func TestWakeRefusalSaysWhoKeepsTheMemory(t *testing.T) {
	const cannot = "GPU [0] on node gpu3 cannot take the sleeping instance back: 9.0 GiB short"
	for _, tc := range []struct {
		name       string
		short      sleep.Shortfall
		code, text string
		heldBy     string
		canYield   bool
		others     any
	}{
		{"nobody", sleep.Shortfall{}, messages.ErrorWakeInsufficientGPUMemory, cannot, planning.WakeHeldByUnknown, false, nil},
		{"occupants before sleepers", sleep.Shortfall{Occupants: []string{"newcomer", "other"}, Sleepers: []string{"big"}},
			messages.ErrorWakeInsufficientGPUMemory, cannot + "; stop or sleep newcomer, other first", planning.WakeHeldByOccupants, true, nil},
		{"sleepers", sleep.Shortfall{Sleepers: []string{"big"}},
			messages.ErrorWakeInsufficientGPUMemory, cannot + "; the sleeping deployments big keep part of its memory, stopping them frees it", planning.WakeHeldBySleepers, false, nil},
		{"another tenant's occupant", sleep.Shortfall{OtherTenantOccupants: []uint{8}},
			messages.ErrorWakeInsufficientGPUMemory, cannot + "; a deployment of another tenant holds part of its memory", planning.WakeHeldByOccupants, true, 1},
		{"other tenants, one awake and asleep there", sleep.Shortfall{OtherTenantOccupants: []uint{8}, OtherTenantSleepers: []uint{8, 9}},
			messages.ErrorWakeInsufficientGPUMemory, cannot + "; 2 deployments of other tenants hold part of its memory", planning.WakeHeldByOccupants, true, 2},
		{"a process outside the platform", sleep.Shortfall{HeldOutside: true}, messages.ErrorWakeGPUHeldOutside,
			"GPU [0] on node gpu3 is held by a process outside the platform; the sleeping instance stays asleep until it is gone", planning.WakeHeldByUnknown, false, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.short.NeedBytes = 9 << 30
			err := wakeRefused([]planning.WakeRefusal{{
				Node: &store.Node{UUID: "n1", Hostname: "gpu3"}, Instances: []store.Instance{{UUID: "a-1"}},
				Verdict: planning.WakeVerdict{Shortfalls: []sleep.Shortfall{tc.short}},
			}})
			if KindOf(err) != KindConflict || !containsProductCode(err, tc.code) || err.Error() != tc.text {
				t.Fatalf("err = %v (kind %d), want %s %q", err, KindOf(err), tc.code, tc.text)
			}
			params := productParams(t, err)
			if params["held_by"] != tc.heldBy || params["can_yield"] != tc.canYield || params["other_tenants"] != tc.others {
				t.Fatalf("params = %v", params)
			}
		})
	}
}
