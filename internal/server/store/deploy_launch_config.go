package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"gorm.io/gorm"
)

// ErrDeploymentLaunchConfigChanged reports that a deployment's launch
// configuration columns changed between reading and the atomic leader write.
var ErrDeploymentLaunchConfigChanged = errors.New("deployment launch configuration changed concurrently")

// DeploymentLaunchConfigUpdate is one deployment's normalized launch
// configuration columns paired with the values read before normalization so a
// concurrent edit is not overwritten.
type DeploymentLaunchConfigUpdate struct {
	ID                      uint
	QuickParamsJSON         string
	ExtraArgs               string
	SnapshotJSON            string
	ExpectedQuickParamsJSON string
	ExpectedExtraArgs       string
	ExpectedSnapshotJSON    string
}

// UpdateDeploymentLaunchConfigsOnLeader rewrites every listed deployment's
// launch configuration columns in one atomic transaction confined to the
// database leader's local connection. When requiredPhase is non-empty, the
// transaction verifies maintenance_phase.phase equals requiredPhase before
// writing so a concurrent maintenance transition rolls the rewrite back.
func (s *Store) UpdateDeploymentLaunchConfigsOnLeader(ctx context.Context, updates []DeploymentLaunchConfigUpdate, requiredPhase string) error {
	if len(updates) == 0 {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := s.rejectKnownRemoteSchedulingLeader(ctx); err != nil {
		return err
	}
	tenants := make(map[uint]TenantID, len(updates))
	err := s.schedulingWriteTransaction(ctx, func(tx *gorm.DB) error {
		if requiredPhase != "" {
			var phase string
			if err := tx.Raw(`SELECT phase FROM maintenance_phase WHERE id = 1`).Row().Scan(&phase); err != nil {
				if errors.Is(err, sql.ErrNoRows) {
					return ErrMaintenancePhaseUnavailable
				}
				return err
			}
			if phase != requiredPhase {
				return fmt.Errorf("%w: expected phase %s, got %s", ErrMaintenancePhaseChanged, requiredPhase, phase)
			}
		}
		for _, u := range updates {
			tenant, result := updateReturningTenant[Deployment](acrossTenants(tx).db.Model(&Deployment{}).
				Where("id = ? AND COALESCE(quick_params, '') = ? AND COALESCE(extra_args, '') = ? AND COALESCE(template_snapshot, '') = ?",
					u.ID, u.ExpectedQuickParamsJSON, u.ExpectedExtraArgs, u.ExpectedSnapshotJSON),
				map[string]any{
					"quick_params": u.QuickParamsJSON,
					"extra_args":   u.ExtraArgs,
					// The snapshot's physical column keeps its historical name.
					"template_snapshot": u.SnapshotJSON,
				})
			if result.Error != nil {
				return result.Error
			}
			if result.RowsAffected == 0 {
				return fmt.Errorf("%w: deployment %d", ErrDeploymentLaunchConfigChanged, u.ID)
			}
			tenants[u.ID] = tenant
		}
		return nil
	})
	if err == nil {
		for _, u := range updates {
			s.publishDeployment(tenants[u.ID], u.ID, "launch_config")
		}
	}
	return err
}
