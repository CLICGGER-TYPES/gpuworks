package opsstats

import (
	"reflect"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/opsstats/opsmodel"
)

// samplesOnly is an Observability of which only the ingest is used.
type samplesOnly struct {
	Observability
	got []proto.MetricSample
}

func (o *samplesOnly) IngestMetrics(_ string, samples []proto.MetricSample) {
	o.got = append(o.got, samples...)
}

// The counters of the audit record are sampled with zeros and by member, and
// not at all in a build that keeps no audit events.
func TestAuditLossesAreSampledOnlyWithAudit(t *testing.T) {
	at := time.UnixMilli(1000)
	st, obs, member := newFakeOpsStore(at), &samplesOnly{}, int64(0)
	s := &Service{store: st, obs: obs, tokens: &tokenWriter{member: func() int64 { return member }}}
	s.sampleAuditLosses(at)
	if len(obs.got) != 0 {
		t.Fatalf("a build without audit events wrote %+v", obs.got)
	}
	st.audit = &opsmodel.AuditCounters{Dropped: map[string]uint64{"append_failed": 0}, Unreported: 2}
	s.sampleAuditLosses(at)
	member = 3
	s.sampleAuditLosses(at)
	want := []proto.MetricSample{
		{Metric: "gpuworks_audit_dropped_total", Labels: map[string]string{"node": "server", "reason": "append_failed"}, TimeMS: 1000},
		{Metric: "gpuworks_audit_unreported_total", Labels: map[string]string{"node": "server"}, Value: 2, TimeMS: 1000},
		{Metric: "gpuworks_audit_dropped_total", Labels: map[string]string{"node": "server", "reason": "append_failed", "member": "3"}, TimeMS: 1000},
		{Metric: "gpuworks_audit_unreported_total", Labels: map[string]string{"node": "server", "member": "3"}, Value: 2, TimeMS: 1000},
	}
	if !reflect.DeepEqual(obs.got, want) {
		t.Errorf("samples = %+v\nwant %+v", obs.got, want)
	}
}
