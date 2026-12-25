package opsstats

import (
	"strconv"
	"time"

	"gpuworks.ai/gpuworks/internal/proto"
)

// sampleAuditLosses writes this process's counters of the audit record into
// the member's own metrics.db, zeros included, so that a rate has a start. A
// build that keeps no audit events writes nothing.
func (s *Service) sampleAuditLosses(at time.Time) {
	if s.obs == nil {
		return
	}
	counters, on := s.store.AuditCounters()
	if !on {
		return
	}
	s.tokens.mu.Lock()
	memberID := s.tokens.member
	s.tokens.mu.Unlock()
	member := ""
	if id := memberID(); id > 0 {
		member = strconv.FormatInt(id, 10)
	}
	var samples []proto.MetricSample
	add := func(metric string, value uint64, reason string) {
		labels := map[string]string{"node": "server"}
		if reason != "" {
			labels["reason"] = reason
		}
		if member != "" {
			labels["member"] = member
		}
		samples = append(samples, proto.MetricSample{Metric: metric, Labels: labels, Value: float64(value), TimeMS: at.UnixMilli()})
	}
	for reason, n := range counters.Dropped {
		add(MetricAuditDroppedTotal, n, reason)
	}
	add(MetricAuditUnreportedTotal, counters.Unreported, "")
	s.obs.IngestMetrics("server", samples)
}
