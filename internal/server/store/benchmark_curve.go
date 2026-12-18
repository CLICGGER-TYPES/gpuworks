package store

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"gorm.io/gorm"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/pkg/bench/metrics"
)

const (
	BenchmarkCurveMaxSamples      = 300
	BenchmarkWarningTokenizerLoad = proto.BenchmarkWarningTokenizerLoad
)

// BenchmarkCurveSample is the persisted, executor-independent shape of one
// process sample. T is Unix milliseconds.
type BenchmarkCurveSample struct {
	T           int64   `json:"t"`
	OutputTput  float64 `json:"output_tput"`
	TotalTput   float64 `json:"total_tput"`
	RequestTput float64 `json:"request_tput"`
	TTFTP50     float64 `json:"ttft_p50"`
	TPOTP50     float64 `json:"tpot_p50"`
	LatencyP99  float64 `json:"latency_p99"`
}

func curveSample(at time.Time, sample metrics.ProcessSample) BenchmarkCurveSample {
	return BenchmarkCurveSample{
		T: at.UTC().UnixMilli(), OutputTput: sample.OutputTput,
		TotalTput: sample.TotalTput, RequestTput: sample.RequestTput,
		TTFTP50: sample.TTFTP50, TPOTP50: sample.TPOTP50, LatencyP99: sample.LatencyP99,
	}
}

// appendBoundedCurve preserves the full time span while keeping recent samples
// dense. Whenever the bound is crossed, every other historical sample plus the
// newest sample is retained; later incremental writes fill the freed capacity.
func appendBoundedCurve(samples []BenchmarkCurveSample, sample BenchmarkCurveSample) []BenchmarkCurveSample {
	samples = append(samples, sample)
	if len(samples) <= BenchmarkCurveMaxSamples {
		return samples
	}
	compacted := make([]BenchmarkCurveSample, 0, BenchmarkCurveMaxSamples/2+1)
	for i := 0; i < len(samples)-1; i += 2 {
		compacted = append(compacted, samples[i])
	}
	last := samples[len(samples)-1]
	if compacted[len(compacted)-1].T != last.T || compacted[len(compacted)-1] != last {
		compacted = append(compacted, last)
	}
	return compacted
}

// AppendCurveSample appends one process sample to point seq's curve under
// the term's context: the curve writer's form for the server executor
// (BenchmarkExecutionWrites).
func (w BenchmarkExecutionWrites) AppendCurveSample(runID uint, seq int, at time.Time, sample metrics.ProcessSample) error {
	return w.s.AppendBenchmarkCurveSample(runID, seq, at, sample)
}

// AppendBenchmarkCurveSample incrementally persists the same progress samples
// used for live reporting. A point row may be created before its aggregate is
// complete; UpsertBenchmarkPoint preserves the curve when final results arrive.
// The run is any tenant's (an agent's report, or the server executor's) and
// its point is written through the run's tenant (ADR 0099 decision 6).
func (s *Store) AppendBenchmarkCurveSample(runID uint, seq int, at time.Time, sample metrics.ProcessSample) error {
	if runID == 0 || seq <= 0 {
		return nil
	}
	return s.db.Transaction(func(tx *gorm.DB) error {
		// Samples can follow a terminal status, but cannot outlive their run.
		// The no-op parent write serializes this transaction with deletion
		// without changing terminal state, timestamps, or final point facts.
		parent := acrossTenants(tx).db.Model(&BenchmarkRun{}).Where("id = ?", runID).
			UpdateColumn("state", gorm.Expr("state"))
		if parent.Error != nil || parent.RowsAffected == 0 {
			return parent.Error
		}
		tenant, found, err := benchmarkRunTenant(tx, runID)
		if err != nil || !found {
			return err
		}
		var point BenchmarkPoint
		err = pointsOf(markTenant(tx, tenant), runID).Where("seq = ?", seq).First(&point).Error
		if err == gorm.ErrRecordNotFound {
			point = BenchmarkPoint{RunID: runID, Seq: seq, State: "running"}
		} else if err != nil {
			return err
		}
		var samples []BenchmarkCurveSample
		if point.Curve != "" {
			if err := json.Unmarshal([]byte(point.Curve), &samples); err != nil {
				return err
			}
		}
		samples = appendBoundedCurve(samples, curveSample(at, sample))
		raw, err := json.Marshal(samples)
		if err != nil {
			return err
		}
		point.Curve = string(raw)
		if point.ID == 0 {
			return markTenant(tx, tenant).Create(&point).Error
		}
		return pointsOf(markTenant(tx, tenant), runID).Where("id = ?", point.ID).Update("curve", point.Curve).Error
	})
}

// AddBenchmarkWarning records warning on run id of any tenant: the server
// executor's, the detail sink's, or one the API adds to a run it has just
// created in the caller's tenant.
func (s *Store) AddBenchmarkWarning(id uint, warning string) error {
	return s.AddBenchmarkWarningContext(context.Background(), id, warning)
}

// AddBenchmarkWarningContext is AddBenchmarkWarning on ctx: a request's
// write reaches its write ledger (ADR 0147 decision 3 B).
func (s *Store) AddBenchmarkWarningContext(ctx context.Context, id uint, warning string) error {
	if warning == "" {
		return nil
	}
	if _, err := s.GetBenchmarkRun(id); err != nil {
		return err
	}
	if err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		return mergeBenchmarkWarnings(tx, id, []string{warning})
	}); err != nil {
		return err
	}
	if s.Bus != nil {
		s.Bus.PublishChange("benchmark", fmt.Sprint(id), "warning")
	}
	return nil
}

// mergeBenchmarkWarnings appends the warnings run id does not hold yet, in
// transaction tx: it reads and writes the column there, so concurrent merges
// keep each other's codes. The run is any tenant's; its writers find it by
// id (ADR 0099 decision 6).
func mergeBenchmarkWarnings(tx *gorm.DB, id uint, add []string) error {
	if len(add) == 0 {
		return nil
	}
	var current struct{ Warnings string }
	if err := acrossTenants(tx).db.Model(&BenchmarkRun{}).Select("warnings").Where("id = ?", id).Take(&current).Error; err != nil {
		return err
	}
	var warnings []string
	if current.Warnings != "" {
		_ = json.Unmarshal([]byte(current.Warnings), &warnings)
	}
	seen := make(map[string]bool, len(warnings)+len(add))
	for _, warning := range warnings {
		seen[warning] = true
	}
	changed := false
	for _, warning := range add {
		if warning != "" && !seen[warning] {
			warnings = append(warnings, warning)
			seen[warning] = true
			changed = true
		}
	}
	if !changed {
		return nil
	}
	return acrossTenants(tx).db.Model(&BenchmarkRun{}).Where("id = ?", id).Update("warnings", string(mustJSON(warnings))).Error
}
