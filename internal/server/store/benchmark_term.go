package store

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"time"

	"gorm.io/gorm"

	"gpuworks.ai/gpuworks/internal/proto"
)

// BenchmarkExecutionWrites are the reads and writes of server-side benchmark
// execution, all under one context: the leader term's (ADR 0124 decision 6).
// The server executes every tenant's server-origin runs, so it finds them
// across tenants (ADR 0099 decision 6).
// Once the term ends its context is canceled, so an executor abandoned past
// the term's drain limit can neither claim a run nor write anything.
type BenchmarkExecutionWrites struct {
	s *Store
}

// BenchmarkExecutionWrites binds the execution writes to ctx.
func (s *Store) BenchmarkExecutionWrites(ctx context.Context) BenchmarkExecutionWrites {
	state := s.storeState
	if state == nil {
		state = &storeState{}
	}
	return BenchmarkExecutionWrites{s: &Store{db: s.db.WithContext(ctx), Bus: s.Bus, storeState: state}}
}

// PendingServerRuns lists the server-origin runs of every tenant admitted
// and not yet claimed, oldest first, over the state index.
func (w BenchmarkExecutionWrites) PendingServerRuns() ([]BenchmarkRun, error) {
	var rows []BenchmarkRun
	if err := acrossTenants(w.s.db).db.Model(&BenchmarkRun{}).Where("state = ? AND load_origin = ?", "pending", "server").Find(&rows).Error; err != nil {
		return nil, err
	}
	slices.SortFunc(rows, func(a, b BenchmarkRun) int { return cmp.Compare(a.ID, b.ID) })
	return rows, nil
}

// Claim takes a pending run for execution: pending becomes running, with its
// start time, only if it is still pending. False means another executor, a
// cancellation or the end of the term got there first; nothing may be sent.
func (w BenchmarkExecutionWrites) Claim(id uint) (bool, error) {
	now := time.Now().UTC()
	tenant, result := updateReturningTenant[BenchmarkRun](acrossTenants(w.s.db).db.Model(&BenchmarkRun{}).Where("id = ? AND state = ?", id, "pending"),
		map[string]any{"state": "running", "started_at": now, "updated_at": now})
	if result.Error != nil || result.RowsAffected == 0 {
		return false, result.Error
	}
	w.s.publishOwned(tenant, "benchmark", fmt.Sprint(id), "status")
	return true, nil
}

// Admit writes one admission round (AdmitBenchmarkRuns) under the term's
// context.
func (w BenchmarkExecutionWrites) Admit(round BenchmarkAdmissionRound) (BenchmarkAdmissionOutcome, error) {
	return w.s.AdmitBenchmarkRuns(round)
}

// ApplyStatus records a status report of a server-origin run.
func (w BenchmarkExecutionWrites) ApplyStatus(st proto.BenchmarkStatus) error {
	return w.s.ApplyBenchmarkStatus(0, st)
}

// AddWarning records a warning code on the run.
func (w BenchmarkExecutionWrites) AddWarning(id uint, code string) error {
	return w.s.AddBenchmarkWarning(id, code)
}

// FailInterrupted fails, with BENCHMARK_SERVER_RESTARTED, the server-origin
// runs a previous term left running, except those this term is executing.
// With unadmittedPending it also fails the pending server-origin runs that
// were never admitted: rows an older server wrote, whose executor started as
// the row was created and may have sent load before its first status (ADR
// 0124 decision 6). A pending run with an admission time has sent nothing
// and is left for this term to execute.
func (w BenchmarkExecutionWrites) FailInterrupted(executing []uint, unadmittedPending bool) ([]uint, error) {
	cond, args := "load_origin = ? AND state = ?", []any{"server", "running"}
	if unadmittedPending {
		cond, args = "load_origin = ? AND (state = ? OR (state = ? AND admitted_at IS NULL))", []any{"server", "running", "pending"}
	}
	type interruptedRun struct {
		ID       uint
		TenantID TenantID
	}
	var runs []interruptedRun
	if err := acrossTenants(w.s.db).db.Model(&BenchmarkRun{}).Where(cond, args...).Select("id", "tenant_id").Find(&runs).Error; err != nil {
		return nil, err
	}
	runs = slices.DeleteFunc(runs, func(run interruptedRun) bool { return slices.Contains(executing, run.ID) })
	if len(runs) == 0 {
		return nil, nil
	}
	now := time.Now().UTC()
	var failed []uint
	var announce []interruptedRun
	if err := w.s.db.Transaction(func(tx *gorm.DB) error {
		failed, announce = failed[:0], announce[:0]
		for _, run := range runs {
			id := run.ID
			// The selection is repeated as the update's condition, so a run
			// that finished or was claimed in between is left alone.
			result := tenantBenchmarkRuns(markTenant(tx, run.TenantID), run.TenantID).Where("id = ?", id).Where(cond, args...).Updates(map[string]any{
				"state": "failed", "error": BenchmarkErrorServerRestarted,
				"verdict": string(mustJSON(BenchmarkVerdict{Kind: "failed"})), "ended_at": now, "updated_at": now,
			})
			if result.Error != nil {
				return result.Error
			}
			if result.RowsAffected > 0 {
				if err := closeBenchmarkProgress(tx, run.TenantID, id, "failed", "", BenchmarkErrorServerRestarted); err != nil {
					return err
				}
				failed, announce = append(failed, id), append(announce, run)
			}
		}
		return nil
	}); err != nil {
		return nil, err
	}
	for _, run := range announce {
		w.s.publishOwned(run.TenantID, "benchmark", fmt.Sprint(run.ID), "status")
	}
	return failed, nil
}
