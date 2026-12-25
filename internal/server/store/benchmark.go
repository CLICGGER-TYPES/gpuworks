package store

import (
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"gorm.io/gorm"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/messages"
)

const BenchmarkErrorServerRestarted = "BENCHMARK_SERVER_RESTARTED"

// BenchmarkErrorDatasetLoadFailed is dataset.LoadErrorCode as the run's
// failure code (proto.BenchmarkStatus.Code); declared here with the other run
// failure codes the console translates, and held equal to its producer's
// constant by TestBenchmarkErrorCodesMatchTheirProducers.
const BenchmarkErrorDatasetLoadFailed = "BENCHMARK_DATASET_LOAD_FAILED"

// Failure codes the queue writes on a run it ends (ADR 0124). Both are
// stored like the codes an executor reports: in the run's progress document,
// with their parameters.
const (
	// BenchmarkErrorQueueExpired ends a queued run that waited longer than
	// the site allows; params {waited_s}.
	BenchmarkErrorQueueExpired = "BENCHMARK_QUEUE_EXPIRED"
	// BenchmarkErrorTargetGone fails a queued run whose target was deleted
	// while it waited; params {what, id}, what one of deployment, instance
	// or node.
	BenchmarkErrorTargetGone = "BENCHMARK_TARGET_GONE"
	// BenchmarkErrorCredentialExpired fails a queued run whose stored
	// gateway credential the gateway would refuse at admission (ADR 0124,
	// 2026-12-04 amendment); params {reason}, one of benchexec's
	// Credential* reasons.
	BenchmarkErrorCredentialExpired = "BENCHMARK_CREDENTIAL_EXPIRED"
	// BenchmarkErrorTokenizerUnavailable fails a server-origin run whose
	// managed tokenizer could not be fetched from any member within two
	// full sync intervals (ADR 0148 decision 5); params {tokenizer_ref}.
	BenchmarkErrorTokenizerUnavailable = messages.ErrorBenchmarkTokenizerUnavailable
)

// ErrBenchmarkActive: the evaluation has not finished (BENCHMARK_ACTIVE).
var ErrBenchmarkActive error = messages.NewProductError(messages.ErrorBenchmarkActive, "benchmark is active; cancel it before deleting", nil)

func mustJSON(v any) []byte { b, _ := json.Marshal(v); return b }

// GetBenchmarkRun reads run id of any tenant, for the flows that drive
// every tenant's runs: the admission loop and the server executor, agent
// reports and the detail sink (ADR 0099 decision 6). The evaluation API
// reads through the tenant handle (TenantStore.GetBenchmarkRun).
func (s *Store) GetBenchmarkRun(id uint) (*BenchmarkRun, error) {
	var r BenchmarkRun
	err := acrossTenants(s.db).db.Model(&BenchmarkRun{}).Where("id = ?", id).First(&r).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, ErrNotFound
	}
	return &r, err
}

// GetBenchmarkPoint reads point seq of run runID of any tenant, for the
// detail sink, which an agent's report names the run to.
func (s *Store) GetBenchmarkPoint(runID uint, seq int) (*BenchmarkPoint, error) {
	var point BenchmarkPoint
	err := acrossTenants(s.db).db.Model(&BenchmarkPoint{}).Where("run_id = ? AND seq = ?", runID, seq).First(&point).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, ErrNotFound
	}
	return &point, err
}

// benchmarkRunTenant is the tenant of run id, which a platform flow reads
// before it writes the run's points through that tenant (ADR 0099 decision
// 6); false when there is no such run.
func benchmarkRunTenant(db *gorm.DB, id uint) (TenantID, bool, error) {
	var tenants []TenantID
	if err := acrossTenants(db).db.Model(&BenchmarkRun{}).Where("id = ?", id).Pluck("tenant_id", &tenants).Error; err != nil || len(tenants) == 0 {
		return 0, false, err
	}
	return tenants[0], true, nil
}

// SetBenchmarkPointDetail references a published detail file from point seq
// and, once committed, publishes a change of the run so an open console
// reads it. A point that does not exist is ErrNotFound. The detail sink
// writes it for a run of any tenant and names the run's own, which the
// change is announced with.
func (s *Store) SetBenchmarkPointDetail(tenant TenantID, runID uint, seq int, path string) error {
	result := acrossTenants(s.db).db.Model(&BenchmarkPoint{}).Where("run_id = ? AND seq = ?", runID, seq).Update("detail_path", path)
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected == 0 {
		return ErrNotFound
	}
	s.publishOwned(tenant, "benchmark", fmt.Sprint(runID), "detail")
	return nil
}

// commitsBenchmarkDetail reports whether the point results of run's executor
// carry its detail reference. Only the server's own executor's do; an agent
// run's detail is referenced by the detail sink once it has published it, so
// an agent's point result leaves the column as it is stored: point results
// replace the whole row, and a replayed one may arrive after the sink's commit
// (ADR 0118 decision 16).
func commitsBenchmarkDetail(run *BenchmarkRun) bool {
	return run.LoadOrigin == "server"
}

// benchmarkStatusNodeMismatch refuses a status report from a node that does
// not run the evaluation (BENCHMARK_STATUS_NODE_MISMATCH).
func benchmarkStatusNodeMismatch(runID uint) error {
	return messages.NewProductError(messages.ErrorBenchmarkStatusNodeMismatch, "benchmark status node mismatch", map[string]any{"run": runID})
}

// ApplyBenchmarkStatus records an executor's status report of a run of any
// tenant: an agent's, or the server executor's (ADR 0099 decision 6). The
// run is found by id across tenants and its points are written through its
// tenant.
func (s *Store) ApplyBenchmarkStatus(nodeID uint, st proto.BenchmarkStatus) error {
	run, err := s.GetBenchmarkRun(st.ID)
	if err != nil {
		return err
	}
	if run.LoadOrigin == "server" {
		// Only the leader's own executor (node 0) runs a server-started run,
		// so an agent's report naming one is refused: its point would
		// otherwise replace the detail reference the writer committed (ADR
		// 0118 decision 16).
		if nodeID != 0 {
			return benchmarkStatusNodeMismatch(run.ID)
		}
	} else {
		n, err := s.NodeByID(nodeID)
		if err != nil || n.UUID != run.LoadOrigin {
			return benchmarkStatusNodeMismatch(run.ID)
		}
	}
	if run.State == "queued" {
		// No executor has seen a queued run: a status naming it is a stale
		// report and moves nothing.
		return nil
	}
	if terminalBenchmarkState(run.State) {
		if run.State == "canceled" && len(st.Warmup) > 0 {
			// Enrich cancellation with completed warmup attempts without reopening the
			// run or replacing the user's cancellation diagnostic and measured points.
			var retained proto.BenchmarkStatus
			if json.Unmarshal([]byte(run.Progress), &retained) == nil {
				retained.Warmup = retainBenchmarkWarmup(retained.Warmup, st.Warmup)
				if err := acrossTenants(s.db).db.Model(&BenchmarkRun{}).Where("id = ? AND state = ? AND progress = ?", run.ID, "canceled", run.Progress).Update("progress", string(mustJSON(retained))).Error; err != nil {
					return err
				}
			}
		}
		// Cancellation is persisted before the executor is stopped. Accept only
		// its final canceled point evidence without reopening the run or
		// overwriting an already retained point.
		if run.State == "canceled" && (st.State == "running" || st.State == "canceled") && len(st.Point) > 0 {
			return s.preserveCanceledBenchmarkPoint(run.TenantID, run.ID, st.Point, commitsBenchmarkDetail(run))
		}
		return nil
	}
	if !validBenchmarkTransition(run.State, st.State) {
		return fmt.Errorf("invalid benchmark state transition %q -> %q", run.State, st.State)
	}
	if len(st.DetailChunk) > 0 || st.DetailFinal {
		// A detail chunk is validated like every status and then left to the
		// detail sink: it is not progress, so it neither replaces the progress
		// document nor replicates its bytes through the database (ADR 0118).
		return nil
	}
	if run.Progress != "" {
		// Measured progress omits the unchanged warmup payload on the control lane.
		// Keep the earlier diagnostic in the existing progress document.
		var previous proto.BenchmarkStatus
		if json.Unmarshal([]byte(run.Progress), &previous) == nil {
			st.Warmup = retainBenchmarkWarmup(previous.Warmup, st.Warmup)
		}
	}
	now := time.Now().UTC()
	updates := map[string]any{"state": st.State, "progress": string(mustJSON(st)), "error": st.Message, "updated_at": now}
	if st.State == "running" && run.StartedAt == nil {
		updates["started_at"] = now
	}
	if st.State == "done" || st.State == "failed" || st.State == "canceled" {
		updates["ended_at"] = now
	}
	// Claim the transition before changing point evidence. Both writes share
	// one transaction, so a canceled/done/failed run cannot be overwritten by
	// a report that read an earlier active state, even when it carries a point.
	allowed := []string{"", "pending", "running"}
	if st.State == "pending" {
		allowed = []string{"", "pending"}
	}
	applied := false
	if err := s.db.Transaction(func(tx *gorm.DB) error {
		result := acrossTenants(tx).db.Model(&BenchmarkRun{}).
			Where("id = ? AND state IN ?", st.ID, allowed).Updates(updates)
		if result.Error != nil || result.RowsAffected == 0 {
			return result.Error
		}
		applied = true
		// Warnings merge with what the run holds in this transaction, so one
		// another writer added meanwhile (the detail sink) is kept.
		if err := mergeBenchmarkWarnings(tx, st.ID, st.Warnings); err != nil {
			return err
		}
		if len(st.Point) > 0 {
			if p, ok := decodeBenchmarkPoint(st.Point); ok {
				p.RunID = st.ID
				if !commitsBenchmarkDetail(run) {
					p.DetailPath = ""
				}
				if err := upsertBenchmarkPointResult(markTenant(tx, run.TenantID), &p, commitsBenchmarkDetail(run)); err != nil {
					return err
				}
			}
		}
		if st.State == "done" || st.State == "failed" {
			var points []BenchmarkPoint
			if err := pointsOf(markTenant(tx, run.TenantID), st.ID).Order("seq asc").Find(&points).Error; err != nil {
				return err
			}
			if verdict, ok := s.computeBenchmarkVerdict(run, points, st); ok {
				return acrossTenants(tx).db.Model(&BenchmarkRun{}).Where("id = ?", st.ID).
					Update("verdict", string(mustJSON(verdict))).Error
			}
		}
		return nil
	}); err != nil {
		return err
	}
	if !applied {
		// Cancellation may have won after the initial read. Only its final
		// partial point is still admissible; ordinary late results are ignored.
		current, err := s.GetBenchmarkRun(st.ID)
		if err != nil {
			return err
		}
		if current.State == "canceled" && (st.State == "running" || st.State == "canceled") && len(st.Point) > 0 {
			return s.preserveCanceledBenchmarkPoint(current.TenantID, st.ID, st.Point, commitsBenchmarkDetail(current))
		}
		return nil
	}
	s.publishOwned(run.TenantID, "benchmark", fmt.Sprint(st.ID), "status")
	return nil
}

// benchmarkPointWire is the protocol DTO for status.benchmark. It must stay
// separate from the GORM entity because agents use stable snake_case JSON.
type benchmarkPointWire = proto.BenchmarkPointResult

func decodeBenchmarkPoint(raw []byte) (BenchmarkPoint, bool) {
	var w benchmarkPointWire
	var legacy BenchmarkPoint
	if err := json.Unmarshal(raw, &w); err != nil {
		return BenchmarkPoint{}, false
	}
	if err := json.Unmarshal(raw, &legacy); err != nil {
		return BenchmarkPoint{}, false
	}
	if w.Seq == 0 {
		w.Seq = legacy.Seq
	}
	if w.ID == 0 {
		w.ID = legacy.ID
	}
	if w.Concurrency == 0 {
		w.Concurrency = legacy.Concurrency
	}
	if w.TargetISL == 0 {
		w.TargetISL = legacy.TargetISL
	}
	if w.TargetOSL == 0 {
		w.TargetOSL = legacy.TargetOSL
	}
	if w.RequestRate == 0 {
		w.RequestRate = legacy.RequestRate
	}
	if w.Repeat == 0 {
		w.Repeat = legacy.Repeat
	}
	if w.State == "" {
		w.State = legacy.State
	}
	if w.ActualISL == 0 {
		w.ActualISL = legacy.ActualISL
	}
	if w.ActualOSL == 0 {
		w.ActualOSL = legacy.ActualOSL
	}
	if w.InputTokens == 0 {
		w.InputTokens = legacy.InputTokens
	}
	if w.OutputTokens == 0 {
		w.OutputTokens = legacy.OutputTokens
	}
	if w.Success == 0 {
		w.Success = legacy.Success
	}
	if w.Errors == 0 {
		w.Errors = legacy.Errors
	}
	if w.OutputTput == 0 {
		w.OutputTput = legacy.OutputTput
	}
	if w.TotalTput == 0 {
		w.TotalTput = legacy.TotalTput
	}
	if w.MaxOutputTput == 0 {
		w.MaxOutputTput = legacy.MaxOutputTput
	}
	if w.MaxTotalTput == 0 {
		w.MaxTotalTput = legacy.MaxTotalTput
	}
	if w.RequestTput == 0 {
		w.RequestTput = legacy.RequestTput
	}
	if w.AvgTTFT == 0 {
		w.AvgTTFT = legacy.AvgTTFT
	}
	if w.P50TTFT == 0 {
		w.P50TTFT = legacy.P50TTFT
	}
	if w.P99TTFT == 0 {
		w.P99TTFT = legacy.P99TTFT
	}
	if w.AvgTPOT == 0 {
		w.AvgTPOT = legacy.AvgTPOT
	}
	if w.P50TPOT == 0 {
		w.P50TPOT = legacy.P50TPOT
	}
	if w.P99TPOT == 0 {
		w.P99TPOT = legacy.P99TPOT
	}
	if w.AvgLatency == 0 {
		w.AvgLatency = legacy.AvgLatency
	}
	if w.P50Latency == 0 {
		w.P50Latency = legacy.P50Latency
	}
	if w.P99Latency == 0 {
		w.P99Latency = legacy.P99Latency
	}
	if w.DetailPath == "" {
		w.DetailPath = legacy.DetailPath
	}
	if w.StartedAt == nil {
		w.StartedAt = legacy.StartedAt
	}
	if w.EndedAt == nil {
		w.EndedAt = legacy.EndedAt
	}
	if len(w.LongTail) == 0 && legacy.LongTail != "" {
		w.LongTail = json.RawMessage(legacy.LongTail)
	}
	if w.Seq <= 0 {
		return BenchmarkPoint{}, false
	}
	p := BenchmarkPoint{ID: w.ID, Seq: w.Seq, Concurrency: w.Concurrency, TargetISL: w.TargetISL, TargetOSL: w.TargetOSL, RequestRate: w.RequestRate, Repeat: w.Repeat, State: w.State, ActualISL: w.ActualISL, ActualOSL: w.ActualOSL, InputTokens: w.InputTokens, OutputTokens: w.OutputTokens, Success: w.Success, Errors: w.Errors, OutputTput: w.OutputTput, TotalTput: w.TotalTput, MaxOutputTput: w.MaxOutputTput, MaxTotalTput: w.MaxTotalTput, RequestTput: w.RequestTput, AvgTTFT: w.AvgTTFT, P50TTFT: w.P50TTFT, P99TTFT: w.P99TTFT, AvgTPOT: w.AvgTPOT, P50TPOT: w.P50TPOT, P99TPOT: w.P99TPOT, AvgLatency: w.AvgLatency, P50Latency: w.P50Latency, P99Latency: w.P99Latency, DetailPath: w.DetailPath, StartedAt: w.StartedAt, EndedAt: w.EndedAt}
	if len(w.LongTail) > 0 {
		p.LongTail = string(w.LongTail)
	}
	return p, true
}
func terminalBenchmarkState(s string) bool { return s == "done" || s == "failed" || s == "canceled" }

func validBenchmarkTransition(from, to string) bool {
	if to == "" {
		return false
	}
	if from == "queued" {
		// Admission, cancellation, the wait limit and a vanished target
		// (ADR 0124); executor reports never move a queued run, see
		// ApplyBenchmarkStatus.
		return to == "pending" || to == "failed" || to == "canceled"
	}
	if from == "" || from == "pending" {
		return to == "pending" || to == "running" || terminalBenchmarkState(to)
	}
	if from == "running" {
		return to == "running" || terminalBenchmarkState(to)
	}
	return false
}
