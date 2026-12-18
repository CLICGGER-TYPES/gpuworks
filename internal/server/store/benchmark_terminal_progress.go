package store

import (
	"encoding/json"

	"gorm.io/gorm"

	"gpuworks.ai/gpuworks/internal/proto"
)

// A server-side terminal transition owns the row before it reads the latest
// progress. Keep both writes in that transaction and in the caller's scope.
func closeBenchmarkProgress(tx *gorm.DB, tenant TenantID, id uint, state, message, code string) error {
	row := tenantBenchmarkRuns(markTenant(tx, tenant), tenant).Where("id = ?", id).Session(&gorm.Session{})
	var run BenchmarkRun
	if err := row.Select("progress").Take(&run).Error; err != nil {
		return err
	}
	var progress proto.BenchmarkStatus
	if run.Progress != "" {
		if err := json.Unmarshal([]byte(run.Progress), &progress); err != nil {
			return err
		}
	}
	progress.ID, progress.State, progress.Message = id, state, message
	progress.Code, progress.Params = code, nil
	progress.StopReason = benchmarkTerminationReason(state)
	return row.UpdateColumn("progress", string(mustJSON(progress))).Error
}

func benchmarkTerminationReason(state string) string {
	if state == "canceled" {
		return proto.BenchmarkStopCanceled
	}
	return proto.BenchmarkStopFatal
}
