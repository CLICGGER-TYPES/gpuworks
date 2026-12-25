package store

import (
	"context"

	"gorm.io/gorm"
)

// SetDeploymentStateContext is SetDeploymentState on ctx: a request's write
// reaches its write ledger (ADR 0147 decision 3 B).
func (s *Store) SetDeploymentStateContext(ctx context.Context, id uint, state DeploymentState) error {
	updates := map[string]any{"desired_state": string(state)}
	if state != DeployActive {
		updates["restart_requested_at"] = nil
	}
	query := acrossTenants(s.db.WithContext(ctx)).db.Model(&Deployment{}).Where("id = ?", id)
	if state != DeployDeleting {
		query = query.Where("desired_state <> ?", string(DeployDeleting))
	}
	tenant, result := updateReturningTenant[Deployment](query, updates)
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected == 0 {
		if _, err := s.GetDeployment(id); err != nil {
			return err
		}
		return ErrStateChanged
	}
	s.publishDeployment(tenant, id, "state:"+string(state))
	return nil
}

// DeleteDeploymentContext is DeleteDeployment on ctx: a request's write
// reaches its write ledger (ADR 0147 decision 3 B).
func (s *Store) DeleteDeploymentContext(ctx context.Context, id uint) error {
	var gone deletedDeployment
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var err error
		gone, err = deleteDeploymentTx(tx, id)
		return err
	})
	if err == nil {
		s.publishDeletedDeployment(id, gone)
	}
	return err
}
