package store

import (
	"errors"
	"maps"
	"slices"

	"gorm.io/gorm"

	"gpuworks.ai/gpuworks/internal/proto"
)

// Decision-critical timeline event codes read back by subsequent control-plane
// decisions (across leader changes and restarts). Every code here is written
// in the same store transaction as the state change it describes (or, for PD
// verification where the event itself is the persisted conclusion, through an
// error-returning transactional store writer) rather than through the
// fire-and-forget AddDeploymentEventCode / AddInstanceEventCode helpers.
//
// Packages that cannot import store (automation, pdverify) keep matching
// constants pinned to this list by app/scheduling_catalogue_test.go.
const (
	// EventAutoSleep: the automation or residency arbiter ordered sleep.
	EventAutoSleep = "AUTO_SLEEP"
	// EventAutoWake: the automation or residency arbiter ordered wake.
	EventAutoWake = "AUTO_WAKE"
	// EventYieldedForWake: an operator's yielding wake put a co-tenant to sleep.
	EventYieldedForWake = "YIELDED_FOR_WAKE"
	// EventNodeReplaced: the controller moved a replica or rank off a lost node.
	EventNodeReplaced = "NODE_REPLACED"
	// EventNodeReplaceReverted: the controller returned a moved rank to its
	// original node after that node came back before the unit ran elsewhere.
	EventNodeReplaceReverted = "NODE_REPLACE_REVERTED"
	// EventPDHandoffVerified: PD KV handoff verification succeeded.
	EventPDHandoffVerified = "PD_HANDOFF_VERIFIED"
	// EventPDHandoffNotRDMA: PD KV handoff succeeded without RDMA traffic.
	EventPDHandoffNotRDMA = "PD_HANDOFF_NOT_RDMA"
	// EventPDHandoffFailed: PD KV handoff verification failed.
	EventPDHandoffFailed = "PD_HANDOFF_FAILED"
)

var (
	wakeOrderEventCodes = []string{
		EventWakeOrdered,
		EventAutoWake,
	}
	residencyOrderEventCodes = []string{
		EventAutoSleep,
		EventAutoWake,
		EventYieldedForWake,
		EventSleepOrdered,
		EventWakeOrdered,
	}
	nodeFailoverEventCodes = []string{
		EventNodeReplaced,
		EventNodeReplaceReverted,
	}
	pdVerifyEventCodes = []string{
		EventPDHandoffVerified,
		EventPDHandoffNotRDMA,
		EventPDHandoffFailed,
	}
	decisionEventCodes = []string{
		EventWakeOrdered,
		EventAutoWake,
		EventSleepOrdered,
		EventAutoSleep,
		EventYieldedForWake,
		EventNodeReplaced,
		EventNodeReplaceReverted,
		EventPDHandoffVerified,
		EventPDHandoffNotRDMA,
		EventPDHandoffFailed,
	}
)

// WakeOrderEventCodes are the events that record a wake order; read back by
// LatestWakeOrderAt to bound the sleep guard on an in-flight wake.
func WakeOrderEventCodes() []string { return append([]string(nil), wakeOrderEventCodes...) }

// ResidencyOrderEventCodes are the events that put a deployment to sleep or
// wake it; read back on startup / failover to reconstruct preempted deployments.
func ResidencyOrderEventCodes() []string { return append([]string(nil), residencyOrderEventCodes...) }

// NodeFailoverEventCodes are the events that move a unit off a lost node or
// return it; read back on startup / failover by the controller's failover
// restoration.
func NodeFailoverEventCodes() []string { return append([]string(nil), nodeFailoverEventCodes...) }

// PDVerifyEventCodes are the PD handoff verification conclusion events; read
// back by pdverify to decide whether a prefill instance still needs probing.
func PDVerifyEventCodes() []string { return append([]string(nil), pdVerifyEventCodes...) }

// DecisionEventCodes is the complete list of timeline event codes read back by
// control-plane decisions.
func DecisionEventCodes() []string { return append([]string(nil), decisionEventCodes...) }

// IsDecisionEventCode reports whether code is in DecisionEventCodes.
func IsDecisionEventCode(code string) bool { return slices.Contains(decisionEventCodes, code) }

// EventRecord is a timeline entry written in the same transaction as the
// action it records (a sleep order, a node replacement or its revert).
// Kind is optional for deployment events: when empty, SchedulingEventKind
// decides it, falling back to EventKindAutomation.
type EventRecord struct {
	Kind   string
	Code   string
	Params map[string]any
}

type preparedEvent struct {
	kind   string
	code   string
	params map[string]any
	cards  []EventCard
	ev     InstanceEvent
}

func (s *Store) prepareDeploymentEvents(events []EventRecord) []preparedEvent {
	if len(events) == 0 {
		return nil
	}
	out := make([]preparedEvent, 0, len(events))
	for _, rec := range events {
		if rec.Code == "" {
			continue
		}
		params := maps.Clone(rec.Params)
		if params == nil {
			params = map[string]any{}
		}
		params, cards := s.schedulingPlacement(rec.Code, "", params)
		kind := rec.Kind
		if kind == "" {
			var ok bool
			kind, ok = SchedulingEventKind(rec.Code)
			if !ok {
				kind = EventKindAutomation
			}
		}
		out = append(out, preparedEvent{kind: kind, code: rec.Code, params: params, cards: cards})
	}
	return out
}

func writePreparedEvents(tx *gorm.DB, tenant TenantID, depID uint, prepared []preparedEvent) error {
	for i := range prepared {
		prepared[i].ev = InstanceEvent{DeploymentID: depID}
		if err := addEventTo(tx, tenant, &prepared[i].ev, prepared[i].kind, prepared[i].code, prepared[i].params); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) observePreparedEvents(prepared []preparedEvent) {
	for i := range prepared {
		if prepared[i].ev.ID == 0 {
			continue
		}
		if prepared[i].ev.Kind == EventKindSchedule {
			s.scheduleEvents.Add(1)
		}
		s.observe(prepared[i].ev, prepared[i].cards)
	}
}

// WriteSleepOrder writes a sleep order and its timeline entry (SLEEP_ORDERED,
// AUTO_SLEEP or YIELDED_FOR_WAKE) in one transaction: deployment-wide when
// uuids is nil (always held, as OrderDeploymentSleep does), or on the named
// instances otherwise (as OrderInstancesSleepHeld does). A failure to write
// either rolls both back and is returned. An empty rec.Code writes the order
// alone.
func (s *Store) WriteSleepOrder(dep *Deployment, uuids []string, level int, mode string, held bool, rec EventRecord) error {
	prepared := s.prepareDeploymentEvents([]EventRecord{rec})
	var tenant TenantID
	err := s.db.Transaction(func(tx *gorm.DB) error {
		var err error
		if uuids == nil {
			tenant, err = orderDeploymentSleep(tx, dep.ID, level, mode)
		} else {
			tenant, err = orderInstancesSleep(tx, dep.ID, uuids, level, mode, held, false)
		}
		if err != nil {
			return err
		}
		return writePreparedEvents(tx, dep.TenantID, dep.ID, prepared)
	})
	if err != nil {
		return err
	}
	if uuids == nil {
		s.publishDeployment(tenant, dep.ID, "sleep")
	} else {
		s.publishInstancesSleep(tenant, dep.ID, uuids)
	}
	s.observePreparedEvents(prepared)
	return nil
}

// RetireInstancesWithEvents marks the named instances of dep removing and
// writes their deployment timeline entries (such as NODE_REPLACED) in one
// transaction. A failure to update any instance or write any entry rolls the
// whole transaction back and is returned.
func (s *Store) RetireInstancesWithEvents(dep *Deployment, uuids []string, message string, events []EventRecord) error {
	if len(uuids) == 0 {
		return nil
	}
	prepared := s.prepareDeploymentEvents(events)
	var rows []Instance
	err := s.db.Transaction(func(tx *gorm.DB) error {
		if err := acrossTenants(tx).db.Where("deployment_id = ? AND uuid IN ?", dep.ID, uuids).Find(&rows).Error; err != nil {
			return err
		}
		if len(rows) != len(uuids) {
			return ErrNotFound
		}
		if err := acrossTenants(tx).db.Model(&Instance{}).Where("deployment_id = ? AND uuid IN ?", dep.ID, uuids).
			Updates(map[string]any{"state": proto.InstRemoving, "message": message, "runtime_failure": ""}).Error; err != nil {
			return err
		}
		return writePreparedEvents(tx, dep.TenantID, dep.ID, prepared)
	})
	if err != nil {
		return err
	}
	s.announceTransition(rows, proto.InstRemoving, message)
	s.observePreparedEvents(prepared)
	return nil
}

// RecordPDVerification writes a PD handoff verification conclusion
// (PDVerifyEventCodes) on the prefill instance's timeline in a transaction and
// returns any write error. Unlike AddInstanceEventCode it propagates errors so
// a failed write is surfaced rather than silently dropped.
func (s *Store) RecordPDVerification(prefillUUID, kind, code string, params map[string]any) error {
	var ev InstanceEvent
	err := s.db.Transaction(func(tx *gorm.DB) error {
		var inst Instance
		if err := acrossTenants(tx).db.Where("uuid = ?", prefillUUID).First(&inst).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return ErrNotFound
			}
			return err
		}
		ev = instanceEventOf(tx, &inst)
		return addEventTo(tx, inst.TenantID, &ev, kind, code, params)
	})
	if err != nil {
		return err
	}
	s.observe(ev, nil)
	return nil
}

// HasInstanceEvent reports whether the instance's timeline carries an event
// with any of codes.
func (s *Store) HasInstanceEvent(uuid string, codes []string) (bool, error) {
	if uuid == "" || len(codes) == 0 {
		return false, nil
	}
	var id uint
	res := acrossTenants(s.reader()).db.Model(&InstanceEvent{}).Select("id").
		Where("instance_uuid = ? AND code IN ?", uuid, codes).Limit(1).Find(&id)
	return res.RowsAffected > 0, res.Error
}
