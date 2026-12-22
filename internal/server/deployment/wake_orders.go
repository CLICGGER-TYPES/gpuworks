package deployment

import (
	"context"
	"errors"
	"slices"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/planning"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// WakeWanted is a wake an operator orders.
type WakeWanted struct {
	// Role is the one role of a PD deployment to wake, empty for the whole
	// deployment.
	Role string
	// Partial wakes the sleepers that fit and lists the rest with their
	// shortfall instead of refusing them all. A replica wakes whole or not
	// at all and does not read it.
	Partial bool
	WakeWait
}

// Woken is a wake order written.
type Woken struct {
	// Instances are the ones woken; Refused those a partial wake leaves
	// asleep.
	Instances []string
	Refused   []dto.WakeRefusal
	// Waited is the outcome of a wake that waits or yields, nil of any other.
	Waited *WakeWaited
}

// LockForWake takes the order lock for a wake: one that yields puts other
// deployments to sleep, so it takes the lock as a sleep does (LockForTerm).
func (o *SleepOrders) LockForWake(ctx context.Context, how WakeWait) (*OrderTurn, error) {
	if how.Yield {
		return o.LockForTerm(ctx)
	}
	return o.Lock(), nil
}

// Wake wakes the sleeping deployment, or one of its roles, once its GPUs can
// take the instances back, as actor's order. A card an awake co-tenant has
// since claimed refuses the wake with the shortfall, rather than letting the
// engine find out by running out of memory. Any wake withdraws a
// deployment-wide sleep order.
//
// It is KindInvalid for a role that cannot take the order, and KindConflict
// when nothing fits, a yield is refused or the tenant is disabled.
func (s *SleepTarget) Wake(want WakeWanted, actor string) (Woken, error) {
	insts, err := s.t.d.Read.InstancesForDeployment(s.dep.ID)
	if err != nil {
		return Woken{}, internal(err)
	}
	named := planning.Sleepers(insts)
	if want.Role != "" {
		if named, err = s.roleTargets(want.Role, false); err != nil {
			return Woken{}, err
		}
	}
	match, err := s.t.d.Match(s.dep, insts)
	if err != nil {
		return Woken{}, internal(err)
	}
	whole := want.Role == ""
	if want.waits() {
		return s.t.wakeAndWait(s.dep, match, named, whole, want.WakeWait, actor)
	}
	woken, refused, err := planning.OrderWake(s.t.d.Store, s.dep, match, named, want.Partial, whole, WakeOrdered(actor))
	if err != nil {
		return Woken{}, wakeFailed(err, internal)
	}
	if len(woken) == 0 && len(refused) > 0 {
		return Woken{}, wakeRefused(refused)
	}
	out := Woken{Instances: InstanceUUIDs(woken)}
	for _, refusal := range refused {
		out.Refused = append(out.Refused, wakeRefusal(refusal))
	}
	return out, nil
}

// WakeReplica wakes the replica of dep that members are the instances of,
// the same admission as for the deployment, for this replica alone. The
// caller found that the replica may take the order
// (planning.InstanceSleepRefusal). It is refused as Wake is, and KindConflict
// too when a member is gone from a wake that does not wait.
func (t *OrderTurn) WakeReplica(dep *store.Deployment, members []store.Instance, how WakeWait, actor string) (Woken, error) {
	insts, err := t.d.Read.InstancesForDeployment(dep.ID)
	if err != nil {
		return Woken{}, internal(err)
	}
	match, err := t.d.Match(dep, insts)
	if err != nil {
		return Woken{}, internal(err)
	}
	if how.waits() {
		return t.wakeAndWait(dep, match, members, false, how, actor)
	}
	_, refused, err := planning.OrderWake(t.d.Store, dep, match, members, false, false, WakeOrdered(actor))
	if err != nil {
		return Woken{}, wakeFailed(err, replicaOrderFailed)
	}
	if len(refused) > 0 {
		return Woken{}, wakeRefused(refused)
	}
	return Woken{Instances: InstanceUUIDs(members)}, nil
}

// EndWakeWaiting withdraws every wake of the deployment that waits for room
// and returns the instances that waited, never nil. Their sleep is unchanged
// and nothing is recorded.
func (t *OrderTurn) EndWakeWaiting(dep *store.Deployment) ([]string, error) {
	insts, err := t.d.Read.InstancesForDeployment(dep.ID)
	if err != nil {
		return nil, internal(err)
	}
	waiting := []string{}
	for _, in := range insts {
		if in.WakeWaitingSince != nil {
			waiting = append(waiting, in.UUID)
		}
	}
	if err := t.d.Store.EndWakeWaiting(dep.ID, waiting); err != nil {
		return nil, internal(err)
	}
	slices.Sort(waiting)
	return waiting, nil
}

// WakeOrdered is the entry an operator's wake order is written with
// (planning.OrderWake): WAKE_ORDERED naming the instances it started waking
// and actor, nobody when empty, in the same transaction as the order. An
// order that woke none (all of them wait for room) leaves no entry here,
// since the wait has its own.
func WakeOrdered(actor string) store.WakeRecord {
	return store.WakeRecord{Code: store.EventWakeOrdered, Params: orderedBy(actor, map[string]any{})}
}

// wakeFailed is a wake the store did not write: the tenant is disabled, or
// what failed makes of it.
func wakeFailed(err error, failed func(error) error) error {
	if errors.Is(err, store.ErrTenantDisabled) {
		return conflict(messages.TenantDisabled())
	}
	return failed(err)
}

// replicaOrderFailed is an order that could not be written to a replica's
// instances. A member removed since the replica was read is the replicas
// changing under the request, not a server failure.
func replicaOrderFailed(err error) error {
	if errors.Is(err, store.ErrNotFound) {
		return conflict(productError(messages.ErrorReplicasChanged, "the replica changed since the request was read; read it again", nil))
	}
	return internal(err)
}
