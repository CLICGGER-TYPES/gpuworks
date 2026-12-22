package planning

import (
	"time"

	"gpuworks.ai/gpuworks/internal/server/store"
)

// UnitInstanceView is the store-free projection of an instance needed to match
// placement units (MatchUnits / KeptAttempts) and count their retry budget
// (AttemptsExhausted) from callers such as proxy. It carries every field those
// rules read of an instance, the failure ones included.
type UnitInstanceView struct {
	ID           uint
	UUID         string
	NodeID       uint
	State        string
	Headless     bool
	Role         string
	NNodes       int
	NodeRank     int
	DistGroup    string
	DistAttempt  int
	GPUIndexes   string
	ScheduleExpl string
	// DesiredStateJSON, Message and RuntimeFailure say why a failed attempt
	// failed, which decides whether the retry budget counts it.
	DesiredStateJSON string
	Message          string
	RuntimeFailure   string
	FailedAt         *time.Time
	CreatedAt        time.Time
	UpdatedAt        time.Time
}

func unitInstancesToStore(in []UnitInstanceView) []store.Instance {
	out := make([]store.Instance, len(in))
	for i, v := range in {
		out[i] = store.Instance{
			ID:               v.ID,
			UUID:             v.UUID,
			NodeID:           v.NodeID,
			State:            v.State,
			Headless:         v.Headless,
			Role:             v.Role,
			NNodes:           v.NNodes,
			NodeRank:         v.NodeRank,
			DistGroup:        v.DistGroup,
			DistAttempt:      v.DistAttempt,
			GPUIndexes:       v.GPUIndexes,
			ScheduleExpl:     v.ScheduleExpl,
			DesiredStateJSON: v.DesiredStateJSON,
			Message:          v.Message,
			RuntimeFailure:   v.RuntimeFailure,
			FailedAt:         v.FailedAt,
			CreatedAt:        v.CreatedAt,
			UpdatedAt:        v.UpdatedAt,
		}
	}
	return out
}

// ExcessInstanceUUIDs returns the UUIDs of running instances no unit of the
// placement claims (MatchUnits.Excess).
func ExcessInstanceUUIDs(units []Unit, insts []UnitInstanceView, nodeUUIDs map[uint]string) map[string]bool {
	out := map[string]bool{}
	for _, inst := range MatchUnits(units, unitInstancesToStore(insts), nodeUUIDs, "").Excess {
		out[inst.UUID] = true
	}
	return out
}

// RoleAttemptsExhausted reports whether every unit of role has no active
// instance filling it and has exhausted UnitAttempts retries.
func RoleAttemptsExhausted(units []Unit, role string, insts []UnitInstanceView, nodeUUIDs map[uint]string) bool {
	rows := unitInstancesToStore(insts)
	match, _ := MatchUnits(units, rows, nodeUUIDs, "").KeptAttempts(rows)
	count := 0
	for _, slot := range match.Slots {
		if slot.Unit.Role != role {
			continue
		}
		count++
		if slot.Inst != nil || !AttemptsExhausted(match.Failed[slot.Key], UnitAttempts) {
			return false
		}
	}
	return count > 0
}
