package deployment

import (
	"context"
	"slices"
	"time"

	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/planning"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// OrderLock is the server's lock that serializes sleep and wake orders,
// whoever gives them; *lifecycle.Orders is one. LockForTerm also waits until
// the current leadership term has reset the wake sightings, and fails when
// ctx ends before.
type OrderLock interface {
	Lock() (unlock func())
	LockForTerm(ctx context.Context) (unlock func(), err error)
}

// SleepOrderReader reads a deployment and its instances in the caller's
// tenant; *store.TenantStore is one.
type SleepOrderReader interface {
	Deployment(id uint) (*store.Deployment, error)
	InstancesForDeployment(depID uint) ([]store.Instance, error)
}

// SleepOrderStore judges sleep and wake orders, writes them and records
// them; *store.Store is one. It does not check the tenant: a deployment
// reaches it only after the SleepOrderReader found it, or as another
// deployment on the cards a wake needs.
type SleepOrderStore interface {
	planning.SleepOrderStore
	planning.YieldSleepStore
	planning.OrderWakeStore
	planning.YieldTargetsReader
	ReleaseSleepHolds(depID uint) ([]string, error)
	MarkWakeWaiting(depID uint, uuids []string, at time.Time) error
	EndWakeWaiting(depID uint, uuids []string) error
}

// SleepOrderDeps is what SleepOrders work with.
type SleepOrderDeps struct {
	Read  SleepOrderReader
	Store SleepOrderStore
	Lock  OrderLock
	// TermWait bounds how long an order waits for a newly elected leader's
	// term to begin and clear the wake sightings.
	TermWait time.Duration
	// Sightings are the server's wakes in flight (lifecycle.Orders.Sightings).
	Sightings planning.WakeSightings
	// HostMemory is a node's host memory as recently reported.
	HostMemory planning.HostMemory
	// Match is needed by the wakes alone: it reads the agent sessions, which
	// a sleep, a release and the end of a wait do without.
	Match UnitMatcher
}

// SleepOrders is the use case of an operator's sleep and wake orders, for a
// deployment, one role of a PD deployment or one replica: what may sleep,
// what fits when it wakes, what makes room for it, and what is recorded.
type SleepOrders struct {
	d SleepOrderDeps
}

// NewSleepOrders is the sleep and wake use cases over d.
func NewSleepOrders(d SleepOrderDeps) *SleepOrders { return &SleepOrders{d: d} }

// OrderTurn is the order lock taken. The orders given in it are written
// before the next one is judged; the caller releases it with Unlock once it
// has answered.
type OrderTurn struct {
	d      SleepOrderDeps
	unlock func()
}

// Unlock ends the turn.
func (t *OrderTurn) Unlock() { t.unlock() }

// Find is the deployment an order names, looked up without the lock. Any
// failure to read it is KindNotFound.
func (o *SleepOrders) Find(id uint) (*store.Deployment, error) {
	dep, err := o.d.Read.Deployment(id)
	if err != nil {
		return nil, notFound(err)
	}
	return dep, nil
}

// Lock takes the order lock for an order that reads no wake sightings: a
// wake that does not yield, a release or the end of a wait.
func (o *SleepOrders) Lock() *OrderTurn {
	return &OrderTurn{d: o.d, unlock: o.d.Lock.Lock()}
}

// sleepTermRetryAfter is when an order refused because the term has not begun
// is sent again.
const sleepTermRetryAfter = time.Second

// LockForTerm takes the order lock for a sleep, once the current leadership
// term has reset the wake sightings. A single-node server takes it at once;
// on a cluster member whose new term has not begun within TermWait it is the
// retryable refusal SLEEP_TERM_NOT_READY (a *messages.Refusal), and nothing
// was read or written.
func (o *SleepOrders) LockForTerm(ctx context.Context) (*OrderTurn, error) {
	waitCtx, cancel := context.WithTimeout(ctx, o.d.TermWait)
	defer cancel()
	unlock, err := o.d.Lock.LockForTerm(waitCtx)
	if err != nil {
		return nil, messages.Retryable(messages.ErrorSleepTermNotReady, sleepTermRetryAfter, nil,
			messages.SleepRefusalFallback(messages.ErrorSleepTermNotReady)).
			Because("controller_term_starting").Wrapping(err)
	}
	return &OrderTurn{d: o.d, unlock: unlock}, nil
}

// SleepTarget is a deployment that can sleep, in the turn that orders it.
type SleepTarget struct {
	t   *OrderTurn
	dep *store.Deployment
}

// Of finds the deployment a sleep or wake order names and refuses one that
// cannot sleep at all as KindInvalid. Any failure to read it is KindNotFound.
func (t *OrderTurn) Of(id uint) (*SleepTarget, error) {
	dep, err := t.d.Read.Deployment(id)
	if err != nil {
		return nil, notFound(err)
	}
	if code := planning.SleepEligibility(dep); code != "" {
		return nil, invalid(sleepRefusalError(&planning.SleepRefusal{Code: code, Params: map[string]any{"engine": dep.Engine}}))
	}
	return &SleepTarget{t: t, dep: dep}, nil
}

// SleepWanted is a sleep an operator orders.
type SleepWanted struct {
	Level int
	Mode  string
	// Role is the one role of a PD deployment to put to sleep, empty for the
	// whole deployment; the deployment as a whole is then not under the
	// order. An order for one replica has none.
	Role string
	// WakeOnRequest is whether a request wakes what the order puts to sleep,
	// nil for the deployment's default (planning.OperatorSleepWakesOnRequest).
	WakeOnRequest *bool
}

func (want SleepWanted) wakes(dep *store.Deployment) bool {
	if want.WakeOnRequest == nil {
		return planning.OperatorSleepWakesOnRequest(dep)
	}
	return *want.WakeOnRequest
}

// Slept is a sleep order written.
type Slept struct {
	planning.SleepOrdered
	// Named are the instances the order was for, nil when it was for the
	// whole deployment.
	Named         []string
	WakeOnRequest bool
}

// Sleep orders the deployment, or one of its roles, to sleep, as actor's
// order. The level and mode are stamped into each live instance's desired
// state, which the controller pushes to the agent. A sleep a request wakes
// names the awake replicas rather than putting the deployment as a whole
// under the order, which only a held sleep does.
//
// It is KindInvalid for a role that cannot take the order and an instance
// whose card cannot sleep, and KindConflict when planning.OrderSleep refuses.
// A refused sleep writes and records nothing.
func (s *SleepTarget) Sleep(want SleepWanted, actor string) (Slept, error) {
	wakes := want.wakes(s.dep)
	if want.Role == "" {
		insts, err := s.t.d.Read.InstancesForDeployment(s.dep.ID)
		if err != nil {
			return Slept{}, internal(err)
		}
		if err := s.t.supported(s.dep, insts); err != nil {
			return Slept{}, err
		}
		ordered, err := s.t.orderSleep(s.dep, planning.SleepOrder{
			Pref: planning.SleepPreference(want.Level), Mode: want.Mode, Held: !wakes,
			Record: func(o planning.SleepOrdered) store.EventRecord {
				return sleepOrderedRecord(want, "deployment", o.Instances, wakes, actor)
			},
		}, internal)
		if err != nil {
			return Slept{}, err
		}
		return Slept{SleepOrdered: ordered, WakeOnRequest: wakes}, nil
	}
	named, err := s.roleTargets(want.Role, true)
	if err != nil {
		return Slept{}, err
	}
	if err := s.t.supported(s.dep, named); err != nil {
		return Slept{}, err
	}
	uuids := InstanceUUIDs(named)
	ordered, err := s.t.orderSleep(s.dep, planning.SleepOrder{
		Pref: planning.SleepPreference(want.Level), Mode: want.Mode, Held: !wakes, Instances: uuids,
		Record: func(o planning.SleepOrdered) store.EventRecord {
			slept := uuids
			if len(o.HeldBack) > 0 {
				slept = o.Instances
			}
			return sleepOrderedRecord(want, "role", slept, wakes, actor)
		},
	}, internal)
	if err != nil {
		return Slept{}, err
	}
	return Slept{SleepOrdered: ordered, Named: uuids, WakeOnRequest: wakes}, nil
}

// SleepReplica orders the replica of dep that members are the instances of
// to sleep, as actor's order. A replica sleeps whole or not at all: its
// members are one engine. The caller found that the replica may take the
// order (planning.InstanceSleepRefusal). It is refused as Sleep is, and
// KindConflict too when a member is gone.
func (t *OrderTurn) SleepReplica(dep *store.Deployment, members []store.Instance, want SleepWanted, actor string) (Slept, error) {
	wakes := want.wakes(dep)
	if err := t.supported(dep, members); err != nil {
		return Slept{}, err
	}
	uuids := InstanceUUIDs(members)
	ordered, err := t.orderSleep(dep, planning.SleepOrder{
		Pref: planning.SleepPreference(want.Level), Mode: want.Mode, Held: !wakes, Instances: uuids, Whole: true,
		Record: func(planning.SleepOrdered) store.EventRecord {
			return sleepOrderedRecord(want, "replica", uuids, wakes, actor)
		},
	}, replicaOrderFailed)
	if err != nil {
		return Slept{}, err
	}
	return Slept{SleepOrdered: ordered, Named: uuids, WakeOnRequest: wakes}, nil
}

// ReleaseHold lets requests wake the deployment's held sleepers without
// waking them (store.ReleaseSleepHolds), as actor's order: an operator's or a
// schedule's sleep becomes one a request ends, as the platform's own yields
// are. It returns the instances released, never nil, and records the release
// only when there are any.
func (s *SleepTarget) ReleaseHold(actor string) ([]string, error) {
	released, err := s.t.d.Store.ReleaseSleepHolds(s.dep.ID)
	if err != nil {
		return nil, internal(err)
	}
	if len(released) == 0 {
		return []string{}, nil
	}
	s.t.d.Store.AddDeploymentEventCode(s.dep.TenantID, s.dep.ID, store.EventKindLifecycle, store.EventSleepHoldReleased,
		orderedBy(actor, map[string]any{"instances": released}))
	return released, nil
}

// supported refuses a sleep of insts when one of their cards cannot sleep
// (planning.UnsupportedSleepTarget). New sleeps ask it; a wake deliberately
// does not.
func (t *OrderTurn) supported(dep *store.Deployment, insts []store.Instance) error {
	refusal, err := planning.UnsupportedSleepTarget(dep.Engine, insts, t.d.Store)
	if err != nil {
		return internal(err)
	}
	if refusal != nil {
		return invalid(sleepRefusalError(refusal))
	}
	return nil
}

// orderSleep writes an operator's sleep order (planning.OrderSleep), which
// names its level explicitly: a refusal is KindConflict (the deployment's
// eligibility was judged before, as KindInvalid), a store failure what failed
// makes of it.
func (t *OrderTurn) orderSleep(dep *store.Deployment, order planning.SleepOrder, failed func(error) error) (planning.SleepOrdered, error) {
	order.Sightings = t.d.Sightings
	ordered, refusal, err := planning.OrderSleep(t.d.Store, dep, order, t.d.HostMemory)
	if err != nil {
		return planning.SleepOrdered{}, failed(err)
	}
	if refusal != nil {
		return planning.SleepOrdered{}, conflict(sleepRefusalError(refusal))
	}
	return ordered, nil
}

// roleTargets is a PD deployment's instances of a role that a sleep
// (sleeping) or wake order by role names, refused as planning.RoleSleepRefusal
// says.
func (s *SleepTarget) roleTargets(role string, sleeping bool) ([]store.Instance, error) {
	if refusal := planning.RoleSleepRefusal(s.dep, role, sleeping); refusal != nil {
		return nil, invalid(sleepRefusalError(refusal))
	}
	insts, err := s.t.d.Read.InstancesForDeployment(s.dep.ID)
	if err != nil {
		return nil, internal(err)
	}
	return planning.RoleInstances(insts, role), nil
}

// sleepOrderedRecord is the entry an operator's sleep order is written with
// (planning.OrderSleep), in the same transaction as the order. scope says what
// the order named: the whole deployment, one PD role or one replica; instances
// are the ones the order was stamped on when it named them; wakes whether a
// request wakes them (false: the sleep is held).
func sleepOrderedRecord(want SleepWanted, scope string, instances []string, wakes bool, actor string) store.EventRecord {
	params := map[string]any{"level": want.Level, "mode": want.Mode, "scope": scope, "wake_on_request": wakes}
	if want.Role != "" {
		params["role"] = want.Role
	}
	if len(instances) > 0 {
		params["instances"] = instances
	}
	return store.EventRecord{Kind: store.EventKindLifecycle, Code: store.EventSleepOrdered, Params: orderedBy(actor, params)}
}

// orderedBy is params with the user who gave the order, none when it is
// empty.
func orderedBy(actor string, params map[string]any) map[string]any {
	if actor != "" {
		params["actor"] = actor
	}
	return params
}

// InstanceUUIDs is the instances' UUIDs in sorted order, so responses list
// them deterministically.
func InstanceUUIDs(insts []store.Instance) []string {
	out := make([]string, 0, len(insts))
	for _, in := range insts {
		out = append(out, in.UUID)
	}
	slices.Sort(out)
	return out
}
