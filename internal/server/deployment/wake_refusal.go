package deployment

import (
	"fmt"
	"slices"
	"strings"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/planning"
)

// wakeRefusal is a refusal as the wire lists it. A GPU held outside the
// platform has no shortfall to add: how much it lacks is unknown.
func wakeRefusal(r planning.WakeRefusal) dto.WakeRefusal {
	out := dto.WakeRefusal{Instances: InstanceUUIDs(r.Instances), Node: nodeDisplayName(r.Node), GPUIndexes: []int{}, Occupants: []string{}}
	var shortfallBytes int64
	var others []uint
	for _, s := range r.Verdict.Shortfalls {
		out.GPUIndexes = append(out.GPUIndexes, s.GPUIndex)
		out.Occupants = appendMissing(out.Occupants, s.Occupants...)
		others = appendMissing(others, s.OtherTenantOccupants...)
		if s.HeldOutside {
			out.HeldOutside = true
			continue
		}
		shortfallBytes += s.NeedBytes - s.FreeBytes
	}
	out.ShortfallGiB = fmt.Sprintf("%.1f", float64(shortfallBytes)/(1<<30))
	out.OtherTenants = len(others)
	return out
}

// appendMissing appends the values not yet in values.
func appendMissing[T comparable](values []T, more ...T) []T {
	for _, v := range more {
		if !slices.Contains(values, v) {
			values = append(values, v)
		}
	}
	return values
}

// wakeRefused is a wake the GPUs cannot take, KindConflict: the message and
// params describe the first refusal, "refused" lists every one. A GPU a
// process outside the platform holds is its own code: freeing it is not a
// matter of stopping a deployment. held_by says what keeps the memory, so the
// message names only who can free it: awake occupants, other sleepers, or
// nobody (sleep.HeldBy). can_yield says whether yielding is offered: awake
// occupants are on a short card (sleep.CanYield), never for a card held
// outside the platform, which no yield frees. Whether they can sleep is
// decided when yielding (WAKE_YIELD_BLOCKED); the console's offer follows it.
//
// Cards are shared by every tenant, but the answer names only the deployments
// of the waking deployment's tenant (ADR 0099 decision 7): those of other
// tenants, awake or asleep on the cards, are counted in other_tenants (on
// the answer and on each shortfall), sent only when there are any, and still
// decide held_by and can_yield, since they keep the memory all the same.
func wakeRefused(refusals []planning.WakeRefusal) error {
	first := wakeRefusal(refusals[0])
	shortfalls := make([]map[string]any, 0, len(refusals[0].Verdict.Shortfalls))
	sleepers := []string{}
	var otherOccupants, otherSleepers []uint
	for _, s := range refusals[0].Verdict.Shortfalls {
		shortfall := map[string]any{
			"gpu_index": s.GPUIndex, "need_bytes": s.NeedBytes, "free_bytes": s.FreeBytes, "occupants": s.Occupants, "sleepers": s.Sleepers, "held_outside": s.HeldOutside,
		}
		if n := len(appendMissing(append([]uint{}, s.OtherTenantOccupants...), s.OtherTenantSleepers...)); n > 0 {
			shortfall["other_tenants"] = n
		}
		shortfalls = append(shortfalls, shortfall)
		otherOccupants = appendMissing(otherOccupants, s.OtherTenantOccupants...)
		if !s.HeldOutside {
			sleepers = appendMissing(sleepers, s.Sleepers...)
			otherSleepers = appendMissing(otherSleepers, s.OtherTenantSleepers...)
		}
	}
	others := len(appendMissing(append([]uint{}, otherOccupants...), otherSleepers...))
	heldBy := planning.WakeHeldBy(len(first.Occupants)+len(otherOccupants), len(sleepers)+len(otherSleepers))
	all := make([]dto.WakeRefusal, 0, len(refusals))
	for _, r := range refusals {
		all = append(all, wakeRefusal(r))
	}
	params := map[string]any{
		"node": first.Node, "gpu_indexes": first.GPUIndexes, "shortfall_gib": first.ShortfallGiB,
		"occupants": first.Occupants, "sleepers": sleepers, "held_by": heldBy, "can_yield": !first.HeldOutside && planning.WakeCanYield(heldBy), "shortfalls": shortfalls, "refused": all,
	}
	if others > 0 {
		params["other_tenants"] = others
	}
	if first.HeldOutside {
		return conflict(productError(messages.ErrorWakeGPUHeldOutside,
			fmt.Sprintf("GPU %v on node %s is held by a process outside the platform; the sleeping instance stays asleep until it is gone", first.GPUIndexes, first.Node), params))
	}
	short := fmt.Sprintf("GPU %v on node %s cannot take the sleeping instance back: %s GiB short", first.GPUIndexes, first.Node, first.ShortfallGiB)
	switch heldBy {
	case planning.WakeHeldByOccupants:
		if len(first.Occupants) > 0 {
			short += fmt.Sprintf("; stop or sleep %s first", strings.Join(first.Occupants, ", "))
		}
	case planning.WakeHeldBySleepers:
		if len(sleepers) > 0 {
			short += fmt.Sprintf("; the sleeping deployments %s keep part of its memory, stopping them frees it", strings.Join(sleepers, ", "))
		}
	}
	switch {
	case others == 1:
		short += "; a deployment of another tenant holds part of its memory"
	case others > 1:
		short += fmt.Sprintf("; %d deployments of other tenants hold part of its memory", others)
	}
	return conflict(productError(messages.ErrorWakeInsufficientGPUMemory, short, params))
}
