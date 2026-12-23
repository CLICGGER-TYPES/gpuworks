package store

import "gorm.io/gorm"

// YieldSleep is a sleep order on the instances of one occupant, with the
// timeline entry written in the same transaction. A yielding wake requires
// all of its occupants to give way.
type YieldSleep struct {
	TenantID     TenantID
	DeploymentID uint
	Instances    []string
	Level        int
	Mode         string
	Held         bool
	Event        EventRecord
}

// OrderYieldSleeps writes the sleep orders and timeline entries of one
// yielding wake atomically. On refusal it returns the index of the occupant
// that could not sleep.
func (s *Store) OrderYieldSleeps(orders []YieldSleep) (int, error) {
	prepared := make([][]preparedEvent, len(orders))
	for i, order := range orders {
		prepared[i] = s.prepareDeploymentEvents([]EventRecord{order.Event})
	}
	tenants := make([]TenantID, len(orders))
	index := 0
	err := s.db.Transaction(func(tx *gorm.DB) error {
		for i, order := range orders {
			index = i
			var err error
			if tenants[i], err = orderInstancesSleep(tx, order.DeploymentID, order.Instances, order.Level, order.Mode, order.Held, true); err != nil {
				return err
			}
			if err := writePreparedEvents(tx, order.TenantID, order.DeploymentID, prepared[i]); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return index, err
	}
	for i, order := range orders {
		s.publishInstancesSleep(tenants[i], order.DeploymentID, order.Instances)
		s.observePreparedEvents(prepared[i])
	}
	return 0, nil
}
