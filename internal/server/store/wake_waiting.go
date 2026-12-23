package store

import (
	"time"

	"gorm.io/gorm"
)

// A wake that did not fit can wait for room (Instance.WakeWaitingSince): the
// automation wakes the instances once their GPUs can take them back, and gives
// up after the wait limit. Any sleep or wake order written for an instance
// ends its wait (writeSleepIntent).

// MarkWakeWaiting starts the wait of a deployment's sleeping instances whose
// wake did not fit. An instance already waiting keeps its start, so asking
// again does not extend the wait. A wake that waits is a wake all the same:
// the named instances' sleep is no longer held (Instance.SleepHeld), so a
// request for the deployment is held for the wake rather than refused; the
// deployment's other sleepers keep their holds.
func (s *Store) MarkWakeWaiting(depID uint, uuids []string, at time.Time) error {
	if len(uuids) == 0 {
		return nil
	}
	// Asking again changes neither column, and the notice then names no
	// tenant: there is nothing new to tell it.
	var tenant TenantID
	err := s.db.Transaction(func(tx *gorm.DB) error {
		waits, result := updateReturningTenant[Instance](acrossTenants(tx).db.Model(&Instance{}).
			Where("deployment_id = ? AND uuid IN ? AND wake_waiting_since IS NULL", depID, uuids),
			map[string]any{"wake_waiting_since": at.UTC()})
		if result.Error != nil {
			return result.Error
		}
		lifted, result := updateReturningTenant[Instance](acrossTenants(tx).db.Model(&Instance{}).
			Where("deployment_id = ? AND uuid IN ? AND sleep_held = ?", depID, uuids, true),
			map[string]any{"sleep_held": false})
		tenant = max(waits, lifted)
		return result.Error
	})
	if err != nil {
		return err
	}
	s.publishDeployment(tenant, depID, "wake-waiting")
	return nil
}

// EndWakeWaiting ends the wait of the named instances without changing their
// sleep intent: the wait gave up, or the operator withdrew it.
func (s *Store) EndWakeWaiting(depID uint, uuids []string) error {
	if len(uuids) == 0 {
		return nil
	}
	tenant, res := updateReturningTenant[Instance](acrossTenants(s.db).db.Model(&Instance{}).
		Where("deployment_id = ? AND uuid IN ? AND wake_waiting_since IS NOT NULL", depID, uuids),
		map[string]any{"wake_waiting_since": nil})
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected > 0 {
		s.publishDeployment(tenant, depID, "wake-waiting")
	}
	return nil
}

// InstancesWakeWaiting is every instance whose wake waits for room, oldest
// wait first. It reads the wake_waiting_since index, so it costs nothing when
// no wake waits.
func (s *Store) InstancesWakeWaiting() ([]Instance, error) {
	var out []Instance
	err := acrossTenants(s.db).db.Where("wake_waiting_since IS NOT NULL").Order("wake_waiting_since, id").Find(&out).Error
	return out, err
}
