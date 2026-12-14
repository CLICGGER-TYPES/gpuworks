package store

import (
	"strconv"

	"gpuworks.ai/gpuworks/internal/server/bus"
)

// TenantStateTopic is the bus topic of tenant state changes (ADR 0100
// decision 8): a tenant disabled or enabled, published after the write's
// commit. A write that changed nothing publishes nothing. The key is the
// tenant's id, the reason its state after the write.
//
// Read events with TenantStateChangeOf. A subscriber that falls behind gets
// each tenant's latest event only, so an event is a hint: a subscriber
// re-reads the tenant.
const TenantStateTopic = "tenant_state"

// TenantState is a tenant's state on TenantStateTopic.
type TenantState string

const (
	TenantStateEnabled  TenantState = "enabled"
	TenantStateDisabled TenantState = "disabled"
)

// TenantStateChange is one event of TenantStateTopic.
type TenantStateChange struct {
	Tenant TenantID
	State  TenantState
}

// TenantStateChangeOf reads a TenantStateTopic event; ok is false for an
// event of another topic or one it cannot read.
func TenantStateChangeOf(ev bus.Event) (c TenantStateChange, ok bool) {
	if ev.Topic != TenantStateTopic {
		return TenantStateChange{}, false
	}
	t, err := strconv.ParseUint(ev.Key, 10, 32)
	if err != nil || t == 0 {
		return TenantStateChange{}, false
	}
	switch state := TenantState(ev.Reason); state {
	case TenantStateEnabled, TenantStateDisabled:
		return TenantStateChange{Tenant: TenantID(t), State: state}, true
	}
	return TenantStateChange{}, false
}

// publishTenantState announces a tenant's new state after its commit.
func (s *Store) publishTenantState(tenant TenantID, state TenantState) {
	if s.Bus == nil {
		return
	}
	s.Bus.Publish(bus.Event{Topic: TenantStateTopic, Key: strconv.FormatUint(uint64(tenant), 10), Reason: string(state)})
}
