package store

import (
	"maps"

	"gorm.io/gorm"
)

// WakeRecord is the timeline entry a wake order is written with: the code
// saying who gave it (WAKE_ORDERED, an operator's; AUTO_WAKE, the
// automation's) and its params, to which OrderWake adds the instances woken.
type WakeRecord struct {
	Code   string
	Params map[string]any
}

// OrderWake writes a wake order and its timeline entry in one transaction:
// the deployment-wide wake when whole (every sleeper is named), the named
// instances' otherwise (OrderInstancesSleep with level 0). The entry is when
// the order was given: a sleep ordered before the wake lands holds the
// instance back for as long as that entry says it may still land
// (planning.WakesHeldBack), so the order is never written without it. A
// failure to write either rolls both back and is returned. An empty Code
// writes the order alone. A deployment of a disabled tenant is not woken
// (ErrTenantDisabled).
func (s *Store) OrderWake(dep *Deployment, uuids []string, whole bool, rec WakeRecord) error {
	var ev InstanceEvent
	var cards []EventCard
	var params map[string]any
	if rec.Code != "" {
		params = maps.Clone(rec.Params)
		if params == nil {
			params = map[string]any{}
		}
		params["instances"] = uuids
		params, cards = s.schedulingPlacement(rec.Code, "", params)
	}
	var tenant TenantID
	err := s.db.Transaction(func(tx *gorm.DB) error {
		// Waking takes cards again: new work, refused while the tenant is
		// disabled (ADR 0100 decision 5), an operator's and a schedule's
		// wake alike.
		if err := deploymentTenantRefusalTx(tx, dep.ID); err != nil {
			return err
		}
		var err error
		if whole {
			tenant, err = orderDeploymentSleep(tx, dep.ID, 0, "")
		} else {
			tenant, err = orderInstancesSleep(tx, dep.ID, uuids, 0, "", false, false)
		}
		if err != nil || rec.Code == "" {
			return err
		}
		kind, ok := SchedulingEventKind(rec.Code)
		if !ok {
			kind = EventKindAutomation
		}
		ev = InstanceEvent{DeploymentID: dep.ID}
		return addEventTo(tx, dep.TenantID, &ev, kind, rec.Code, params)
	})
	if err != nil {
		return err
	}
	if whole {
		s.publishDeployment(tenant, dep.ID, "sleep")
	} else {
		s.publishInstancesSleep(tenant, dep.ID, uuids)
	}
	if rec.Code != "" {
		if ev.Kind == EventKindSchedule {
			s.scheduleEvents.Add(1)
		}
		s.observe(ev, cards)
	}
	return nil
}
