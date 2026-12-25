package store

import "gpuworks.ai/gpuworks/internal/proto"

// BenchmarkVerdict is the server's durable, objective interpretation of a
// terminal benchmark. Suggestions intentionally remain a UI concern.
type BenchmarkVerdict struct {
	Kind                  string                      `json:"kind"`
	BestPointSeq          int                         `json:"best_point_seq,omitempty"`
	SaturationConcurrency int                         `json:"saturation_concurrency,omitempty"`
	HeadroomPct           float64                     `json:"headroom_pct,omitempty"`
	SLAMaxConcurrency     int                         `json:"sla_max_concurrency,omitempty"`
	Violated              []BenchmarkVerdictViolation `json:"violated,omitempty"`
}

type BenchmarkVerdictViolation struct {
	Metric string  `json:"metric"`
	Limit  float64 `json:"limit"`
	Actual float64 `json:"actual"`
	Reason string  `json:"reason,omitempty"`
}

// BenchmarkVerdictFunc derives a durable verdict from a finished run and its
// recorded points inside ApplyBenchmarkStatus's transaction.
type BenchmarkVerdictFunc func(run *BenchmarkRun, points []BenchmarkPoint, st proto.BenchmarkStatus) (BenchmarkVerdict, bool)

// SetBenchmarkVerdictFunc registers the domain rule used to derive a terminal
// benchmark's verdict when ApplyBenchmarkStatus persists a done or failed run.
func (s *Store) SetBenchmarkVerdictFunc(fn BenchmarkVerdictFunc) {
	if s == nil || s.storeState == nil {
		return
	}
	if fn == nil {
		s.benchmarkVerdict.Store(nil)
		return
	}
	s.benchmarkVerdict.Store(&fn)
}

func (s *Store) computeBenchmarkVerdict(run *BenchmarkRun, points []BenchmarkPoint, st proto.BenchmarkStatus) (BenchmarkVerdict, bool) {
	if s == nil || s.storeState == nil {
		return BenchmarkVerdict{}, false
	}
	fn := s.benchmarkVerdict.Load()
	if fn == nil || *fn == nil {
		return BenchmarkVerdict{}, false
	}
	return (*fn)(run, points, st)
}
