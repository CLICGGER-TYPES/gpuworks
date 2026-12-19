package store

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"gorm.io/gorm"

	"gpuworks.ai/gpuworks/internal/server/rpccontext"
	benchmeta "gpuworks.ai/gpuworks/pkg/bench"
)

// The tenant handle on benchmark runs and their points (ADR 0099 decisions
// 1 and 6): the evaluation API creates, lists, reads, cancels and deletes
// runs in the caller's tenant, so a run of another tenant reads as missing
// by its id, and its points with it. What drives every tenant's runs (the
// admission loop, the server executor, agent reports and the detail sink)
// finds a run by id across tenants and writes its points through the run's
// tenant (benchmark.go, benchmark_queue.go, benchmark_term.go).

// tenantBenchmarkRuns is db limited to the benchmark runs of tenant.
func tenantBenchmarkRuns(db *gorm.DB, tenant TenantID) *gorm.DB {
	return db.Model(&BenchmarkRun{}).Where("tenant_id = ?", tenant)
}

func (t *TenantStore) benchmarkRuns(db *gorm.DB) *gorm.DB { return tenantBenchmarkRuns(db, t.id) }

// pointsOf is db on the points of run runID, which the caller read: in the
// handle's tenant, or across tenants in a platform flow that then marks db
// with the run's tenant. The dynamic check reads the run again and refuses
// one of another tenant (ADR 0099 decision 2).
func pointsOf(db *gorm.DB, runID uint) *gorm.DB {
	return db.Model(&BenchmarkPoint{}).Where("run_id = ?", runID)
}

// CreateBenchmarkRun creates a run of the tenant, created by account
// createdBy (an account of the tenant; 0 when no account asked), deciding in
// the same write transaction whether it may start (ADR 0124 decision 4):
// the open runs of every tenant are read and the queue rule applied there,
// because load origins, deployments' nodes and the server's executor are
// shared, and the store's writer is taken when the transaction begins, so
// two creates arriving together cannot both see no conflict. Admitted, the
// run is pending with AdmittedAt equal to CreatedAt; held back, policy
// decides: refuse returns *BenchmarkConflictError, which names only the
// tenant's runs (ADR 0099 decision 6), queue creates it queued, start
// creates it pending with the override recorded.
//
// A write that finds the writer busy is retried whole, up to
// benchmarkCreateAttempts times, rather than returned to the user: the
// transaction changed nothing, and each attempt reads the open runs and
// decides again from the run as the caller passed it.
//
// A run whose State the caller already set is a recorded run (a fixture, a
// restored row): it is inserted as it is, neither admitted nor queued.
func (t *TenantStore) CreateBenchmarkRun(run *BenchmarkRun, policy BenchmarkConflictPolicy) (*BenchmarkRun, error) {
	return t.CreateBenchmarkRunContext(context.Background(), run, policy)
}

// CreateBenchmarkRunContext is CreateBenchmarkRun on ctx: a request's write
// reaches its write ledger (ADR 0147 decision 3 B).
func (t *TenantStore) CreateBenchmarkRunContext(ctx context.Context, run *BenchmarkRun, policy BenchmarkConflictPolicy) (*BenchmarkRun, error) {
	if !policy.Valid() {
		return nil, fmt.Errorf("unknown benchmark conflict policy %q", policy)
	}
	if run.DetailCapMB <= 0 {
		run.DetailCapMB = benchmeta.DefaultDetailCapMB
	}
	if run.DetailCapMB > benchmeta.MaxDetailCapMB {
		run.DetailCapMB = benchmeta.MaxDetailCapMB
	}
	run.TenantID = t.id
	recorded := run.State != ""
	given := *run
	// Share one pre-work admission window across all busy-writer retry
	// attempts so retries never multiply AdmissionWaitBudget (GWKS-904).
	ctx, _, deadline, hasWait := rpccontext.BeginAdmissionWait(ctx)
	var err error
	for attempt := 1; attempt <= benchmarkCreateAttempts; attempt++ {
		// What a transaction that did not commit decided, and the id its
		// insert took, belong to it.
		*run = given
		err = t.s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
			if err := requirePriorityClass(tx, run.PriorityClass); err != nil {
				return err
			}
			if !recorded {
				// A disabled tenant starts no new run (ADR 0100 decision
				// 5); the ones queued before end at their admission
				// (benchexec), and the ones running keep running.
				if err := tenantRefusalTx(tx, t.id); err != nil {
					return err
				}
				if err := admitNewBenchmarkRun(tx, run, policy); err != nil {
					return err
				}
			}
			return t.mark(tx).Create(run).Error
		})
		if err == nil || !t.s.writerBusy(err) {
			break
		}
		if hasWait && !elapsedClock().Before(deadline) {
			break
		}
	}
	if err != nil {
		*run = given
		return nil, err
	}
	if t.s.Bus != nil {
		t.s.Bus.PublishChange("benchmark", fmt.Sprint(run.ID), "created")
	}
	return run, nil
}

// GetBenchmarkRun reads one of the tenant's runs, ErrNotFound when there is
// none or it is another tenant's.
func (t *TenantStore) GetBenchmarkRun(id uint) (*BenchmarkRun, error) {
	return t.GetBenchmarkRunContext(context.Background(), id)
}

// GetBenchmarkRunContext is GetBenchmarkRun on ctx using the read pool so
// pure reads do not queue behind the replicated writer.
func (t *TenantStore) GetBenchmarkRunContext(ctx context.Context, id uint) (*BenchmarkRun, error) {
	var r BenchmarkRun
	err := t.benchmarkRuns(t.reader().WithContext(ctx)).Where("id = ?", id).First(&r).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, ErrNotFound
	}
	return &r, err
}

// BenchmarkRunFilter narrows a page of runs: a run matches when its state is
// one of States, an empty list matching every state. Only what an index of
// (tenant_id, …) answers is a filter here: counting the matches of any other
// column would read the tenant's whole history on every poll of the list.
type BenchmarkRunFilter struct {
	States []string
}

// BenchmarkRunPage reads limit of the tenant's runs matching filter, newest
// first, after skipping offset of them, and counts every match.
//
// Every statement is an equality walk of idx_benchmark_runs_tenant or
// idx_benchmark_runs_tenant_state in id order, cut by LIMIT, so the rows a
// page reads do not depend on how long the history is. Several states are
// never one "state IN (…)" query: with no planner statistics (the store
// gathers none) SQLite answers that by walking the tenant's index and
// testing every row's state, which reads the whole history when the states
// are rare. Instead each state's newest offset+limit ids are read off the
// state index, merged, and only the page's rows are fetched by id.
//
// The count is the one cost that grows with the history: it reads no table
// row, but it does read one index entry per matching run.
func (t *TenantStore) BenchmarkRunPage(filter BenchmarkRunFilter, offset, limit int) ([]BenchmarkRun, int64, error) {
	states := slices.Compact(slices.Sorted(slices.Values(filter.States)))
	out := []BenchmarkRun{}
	if len(states) == 0 {
		var total int64
		if err := t.benchmarkRuns(t.reader()).Count(&total).Error; err != nil {
			return nil, 0, err
		}
		if limit <= 0 || int64(offset) >= total {
			return out, total, nil
		}
		return out, total, t.benchmarkRuns(t.reader()).Order("id desc").Offset(offset).Limit(limit).Find(&out).Error
	}
	var total int64
	for _, state := range states {
		var n int64
		if err := t.benchmarkRuns(t.reader()).Where("state = ?", state).Count(&n).Error; err != nil {
			return nil, 0, err
		}
		total += n
	}
	if limit <= 0 || int64(offset) >= total {
		return out, total, nil
	}
	// The page lies within the newest offset+limit matches, and so within
	// the newest offset+limit of each state.
	var ids []uint
	for _, state := range states {
		var newest []uint
		if err := t.benchmarkRuns(t.reader()).Where("state = ?", state).Order("id desc").Limit(offset+limit).Pluck("id", &newest).Error; err != nil {
			return nil, 0, err
		}
		ids = append(ids, newest...)
	}
	slices.SortFunc(ids, func(a, b uint) int { return cmp.Compare(b, a) })
	if offset >= len(ids) {
		// Runs left these states between the count and the walk.
		return out, total, nil
	}
	ids = ids[offset:min(offset+limit, len(ids))]
	if err := t.benchmarkRuns(t.reader()).Where("id IN ?", ids).Find(&out).Error; err != nil {
		return nil, 0, err
	}
	// A run may have changed state since its id was read; it stays on the
	// page it was found for, in id order.
	slices.SortFunc(out, func(a, b BenchmarkRun) int { return cmp.Compare(b.ID, a.ID) })
	return out, total, nil
}

// CountActiveBenchmarkRuns counts the tenant's runs admitted and not yet
// finished; queued runs are counted apart (CountQueuedBenchmarkRuns).
func (t *TenantStore) CountActiveBenchmarkRuns() (int64, error) {
	var n int64
	return n, t.benchmarkRuns(t.reader()).Where("state IN ?", activeBenchmarkStates).Count(&n).Error
}

// CountQueuedBenchmarkRuns counts the tenant's queued runs.
func (t *TenantStore) CountQueuedBenchmarkRuns() (int64, error) {
	var n int64
	return n, t.benchmarkRuns(t.reader()).Where("state = ?", "queued").Count(&n).Error
}

// BenchmarkQueueView reads the queue as it stands now, as the tenant sees
// it: the queue is the whole installation's, but a blocker that is another
// tenant's run is not named (ADR 0099 decision 6).
func (t *TenantStore) BenchmarkQueueView() (BenchmarkQueueView, error) {
	return t.BenchmarkQueueViewContext(context.Background())
}

// BenchmarkQueueViewContext is BenchmarkQueueView bounded by ctx.
func (t *TenantStore) BenchmarkQueueViewContext(ctx context.Context) (BenchmarkQueueView, error) {
	view, err := t.s.benchmarkQueueViewContext(ctx)
	if err != nil {
		return BenchmarkQueueView{}, err
	}
	view.viewer = t.id
	return view, nil
}

// ListBenchmarkPoints lists the points of one of the tenant's runs in
// sequence order; a run of another tenant has none.
func (t *TenantStore) ListBenchmarkPoints(runID uint) ([]BenchmarkPoint, error) {
	return t.ListBenchmarkPointsContext(context.Background(), runID)
}

// ListBenchmarkPointsContext is ListBenchmarkPoints bounded by ctx on the read pool.
func (t *TenantStore) ListBenchmarkPointsContext(ctx context.Context, runID uint) ([]BenchmarkPoint, error) {
	if _, err := t.GetBenchmarkRunContext(ctx, runID); err != nil {
		if errors.Is(err, ErrNotFound) {
			return nil, nil
		}
		return nil, err
	}
	var out []BenchmarkPoint
	return out, pointsOf(t.reader().WithContext(ctx), runID).Order("seq asc").Find(&out).Error
}

// GetBenchmarkPoint reads point seq of one of the tenant's runs,
// ErrNotFound when there is none or the run is another tenant's.
func (t *TenantStore) GetBenchmarkPoint(runID uint, seq int) (*BenchmarkPoint, error) {
	return t.GetBenchmarkPointContext(context.Background(), runID, seq)
}

// GetBenchmarkPointContext is GetBenchmarkPoint bounded by ctx on the read pool.
func (t *TenantStore) GetBenchmarkPointContext(ctx context.Context, runID uint, seq int) (*BenchmarkPoint, error) {
	if _, err := t.GetBenchmarkRunContext(ctx, runID); err != nil {
		return nil, err
	}
	var point BenchmarkPoint
	err := pointsOf(t.reader().WithContext(ctx), runID).Where("seq = ?", seq).First(&point).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, ErrNotFound
	}
	return &point, err
}

// UpsertBenchmarkPoint records point p of one of the tenant's runs, or
// replaces the one with its sequence number, keeping its curve when p has
// none; a run of another tenant is ErrNotFound.
func (t *TenantStore) UpsertBenchmarkPoint(p *BenchmarkPoint) error {
	if _, err := t.GetBenchmarkRun(p.RunID); err != nil {
		return err
	}
	return upsertBenchmarkPointResult(t.db(), p, true)
}

// upsertBenchmarkPointResult is UpsertBenchmarkPoint on db, marked with the
// tenant of p's run, which the caller read. Without withDetail a point it
// replaces keeps the detail reference it has (ADR 0118 decision 16).
func upsertBenchmarkPointResult(db *gorm.DB, p *BenchmarkPoint, withDetail bool) error {
	var existing BenchmarkPoint
	err := pointsOf(db, p.RunID).Where("seq = ?", p.Seq).First(&existing).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return db.Create(p).Error
	}
	if err != nil {
		return err
	}
	if p.Curve == "" {
		p.Curve = existing.Curve
	}
	p.ID = existing.ID
	p.CreatedAt = existing.CreatedAt
	// Every column but the key and the run, which stay the point's.
	kept := []string{"id", "run_id"}
	if !withDetail {
		kept = append(kept, "detail_path")
	}
	return pointsOf(db, p.RunID).Where("id = ?", p.ID).Select("*").Omit(kept...).Updates(p).Error
}

// CancelBenchmarkRun ends one of the tenant's runs that has not finished
// as canceled; a finished run is left as it is, and a run of another tenant
// is ErrNotFound.
func (t *TenantStore) CancelBenchmarkRun(id uint, reason string) error {
	run, err := t.GetBenchmarkRun(id)
	if err != nil {
		return err
	}
	if terminalBenchmarkState(run.State) {
		return nil
	}
	now := time.Now().UTC()
	updates := map[string]any{"state": "canceled", "error": reason, "ended_at": now, "updated_at": now}
	applied := false
	if err := t.s.db.Transaction(func(tx *gorm.DB) error {
		result := t.benchmarkRuns(t.mark(tx)).
			Where("id = ? AND state IN ?", id, []string{"", "queued", "pending", "running"}).Updates(updates)
		if result.Error != nil || result.RowsAffected == 0 {
			return result.Error
		}
		applied = true
		return closeBenchmarkProgress(tx, t.id, id, "canceled", reason, "")
	}); err != nil {
		return err
	}
	if applied && t.s.Bus != nil {
		t.s.Bus.PublishChange("benchmark", fmt.Sprint(id), "canceled")
	}
	return nil
}

// DeleteBenchmarkRun deletes one of the tenant's finished runs and its
// points; a run not finished is ErrBenchmarkActive, and a run of another
// tenant is ErrNotFound.
func (t *TenantStore) DeleteBenchmarkRun(id uint) error {
	run, err := t.GetBenchmarkRun(id)
	if err != nil {
		return err
	}
	if BenchmarkRunOpen(run.State) {
		return ErrBenchmarkActive
	}
	if err := t.s.db.Transaction(func(tx *gorm.DB) error {
		if err := pointsOf(t.mark(tx), id).Delete(&BenchmarkPoint{}).Error; err != nil {
			return err
		}
		return t.benchmarkRuns(t.mark(tx)).Where("id = ?", id).Delete(&BenchmarkRun{}).Error
	}); err != nil {
		return err
	}
	if t.s.Bus != nil {
		t.s.Bus.PublishChange("benchmark", fmt.Sprint(id), "deleted")
	}
	return nil
}
