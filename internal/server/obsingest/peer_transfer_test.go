package obsingest

import (
	"context"
	"log/slog"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/hub"
	"gpuworks.ai/gpuworks/internal/server/logstore"
	"gpuworks.ai/gpuworks/internal/server/prepobs"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/server/tsdb"
	"gpuworks.ai/gpuworks/internal/testenv/memdb"
)

// Exercise real Hub producers with the same nonblocking ingestion callbacks as
// app.New. Full/stalled persistence queues must never hold a transfer open.
func TestPeerTransferProducersDoNotBlockOnFullProductionIngestQueues(t *testing.T) {
	st, err := store.Open(memdb.DSN(t, ""), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	o := &Pipeline{now: time.Now, metricsQueue: make(chan []tsdb.Sample, 1), logQueue: make(chan []logstore.Entry, 1)}
	o.metricsQueue <- nil
	o.logQueue <- nil
	h := hub.New(st, slog.Default())
	h.SetSinks(o.IngestMetrics, o.IngestLogs)
	done := make(chan struct{})
	go func() {
		_, finish := h.BeginObservedPeerTransfer(context.Background(), prepobs.PeerTransferSpec{TransferID: "probe-full", Kind: "model", Operation: "probe", SourceNodeUUID: "offline-source", TargetNodeUUID: "offline-target", ResourceKey: "probe"})
		finish(h.NodeNotConnectedErr("offline-target"), false)
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		h.RunPeerTransferMetrics(ctx)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("full ingest queue blocked producer")
	}
	if o.logDropped.Load() != 2 || o.metricsDropped.Load() != 15 {
		t.Fatalf("drops: logs=%d metrics=%d", o.logDropped.Load(), o.metricsDropped.Load())
	}
	if view := h.PeerTransferSnapshot(); view.Totals.ProbeFailed != 1 || view.Totals.Failed != 0 || len(view.Active) != 0 {
		t.Fatalf("probe/resource accounting: %+v", view)
	}
}
