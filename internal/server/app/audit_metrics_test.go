package app

import (
	"context"
	"fmt"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/opsstats"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/testenv/memdb"
)

// The running statistics loop samples the counters of the audit record, only
// when the store keeps audit events.
func TestAuditCountersBecomeMetrics(t *testing.T) {
	for _, on := range []bool{true, false} {
		st, err := store.OpenWith(memdb.DSN(t, fmt.Sprint(on)), bus.New(), store.OpenOptions{Audit: on})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = st.Close() })
		now := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
		ops, obs := newTestOpsStatsOn(t, &now, st)
		st.AuditUnreported(t.Context(), "PUT /tests", "r1")
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan struct{})
		go func() { defer close(done); ops.Run(ctx) }()
		read := func(metric string) (values []float64) {
			drained, stop := context.WithCancel(t.Context())
			stop()
			obs.RunMetrics(drained)
			series, err := obs.TSDB().QueryRange(metric, map[string]string{"node": "server"}, now.Add(-time.Hour).UnixMilli(), now.Add(time.Hour).UnixMilli(), 1000)
			if err != nil {
				t.Fatal(err)
			}
			for _, s := range series {
				values = append(values, s.Points[len(s.Points)-1].Value)
			}
			return values
		}
		var got []float64
		for deadline := time.Now().Add(20 * time.Second); on && len(got) == 0 && time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
			got = read(opsstats.MetricAuditUnreportedTotal)
		}
		cancel()
		<-done
		dropped := read(opsstats.MetricAuditDroppedTotal)
		if on && (len(got) != 1 || got[0] != 1 || len(dropped) != 3) {
			t.Errorf("unreported = %v, dropped = %v, want [1] and three reasons", got, dropped)
		}
		if got = read(opsstats.MetricAuditUnreportedTotal); !on && len(got)+len(dropped) != 0 {
			t.Errorf("a store without audit events left samples: %v, %v", got, dropped)
		}
	}
}
