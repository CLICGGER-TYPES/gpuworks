package store

import (
	"fmt"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// The cancellation path marks the run terminal before asking the executor to
// stop. Its final partial point can arrive afterward. Live process curves may
// already have created a running placeholder; replace only that placeholder's
// result, preserving its curve and identity. Terminal results are immutable.
// The run is any tenant's, found by id; its point is written through tenant,
// the run's (ADR 0099 decision 6). Without withDetail the result carries no
// detail reference and the placeholder keeps its own (ADR 0118 decision 16).
func (s *Store) preserveCanceledBenchmarkPoint(tenant TenantID, runID uint, raw []byte, withDetail bool) error {
	point, ok := decodeBenchmarkPoint(raw)
	if !ok || point.Seq <= 0 || point.State != "canceled" {
		return nil
	}
	point.ID, point.RunID = 0, runID
	kept := []string{"id", "run_id", "seq", "created_at", "curve"}
	if !withDetail {
		point.DetailPath = ""
		kept = append(kept, "detail_path")
	}
	changed := false
	if err := s.db.Transaction(func(tx *gorm.DB) error {
		// Acquire the writer lock only while the canceled parent still exists.
		// A concurrent delete then either wins first or also deletes this point.
		// UpdateColumn leaves the terminal run's timestamps and facts intact.
		parent := acrossTenants(tx).db.Model(&BenchmarkRun{}).Where("id = ? AND state = ?", runID, "canceled").
			UpdateColumn("state", "canceled")
		if parent.Error != nil || parent.RowsAffected == 0 {
			return parent.Error
		}
		result := markTenant(tx, tenant).Clauses(clause.OnConflict{DoNothing: true}).Create(&point)
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected == 0 {
			result = pointsOf(markTenant(tx, tenant), runID).
				Where("seq = ? AND state = ?", point.Seq, "running").
				Select("*").Omit(kept...).Updates(&point)
			if result.Error != nil {
				return result.Error
			}
		}
		changed = result.RowsAffected > 0
		return nil
	}); err != nil {
		return err
	}
	if changed {
		s.publishOwned(tenant, "benchmark", fmt.Sprint(runID), "point")
	}
	return nil
}
