package hub

import (
	"log/slog"
	"strings"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/testenv/memdb"
)

// A node-side transfer only moves while the agent reports. When those reports
// stop — agent restarted, network gone, runtime hung — the row has to become
// retryable instead of staying "in progress" with a frozen progress bar.
func TestWatchDirectImageTransferAbandonsASilentTransfer(t *testing.T) {
	st, err := store.Open(memdb.DSN(t, "hub_direct_watch_test"), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	image, err := st.UpsertImage(&store.Image{ImageRef: "quay.io/team/runner:cann8.5", Engine: "vllm", Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	node, _, err := st.CreateNodePending("gpu3")
	if err != nil {
		t.Fatal(err)
	}
	row, err := st.UpsertImageNode(&store.ImageNode{
		ImageVersionID: image.ID, ImageID: image.ID, NodeID: node.ID,
		State: store.ImageStateSyncing, Source: "url", Message: "downloading image archive",
	})
	if err != nil {
		t.Fatal(err)
	}
	// The transfer stopped reporting ten minutes ago; nothing else touched it
	// since, which is what silence looks like in the store.
	if err := st.DB().Model(&store.ImageNode{}).Where("id = ?", row.ID).
		Update("updated_at", time.Now().Add(-time.Hour)).Error; err != nil {
		t.Fatal(err)
	}

	previousCheck, previousAfter := imageDirectStallCheck, imageDirectStallAfter
	imageDirectStallCheck, imageDirectStallAfter = 5*time.Millisecond, time.Second
	t.Cleanup(func() {
		imageDirectStallCheck, imageDirectStallAfter = previousCheck, previousAfter
	})

	h := New(st, slog.Default())
	t.Cleanup(h.StopSessions)
	h.watchDirectImageTransfer(image.ID, node.ID)

	deadline := time.Now().Add(5 * time.Second)
	for {
		current, err := st.ImageNode(image.ID, node.ID)
		if err != nil {
			t.Fatal(err)
		}
		if current.State == store.ImageStateFailed {
			if !strings.Contains(current.Message, "stopped reporting progress") {
				t.Fatalf("failure message = %q", current.Message)
			}
			if current.TransferID != "" || current.RateBPS != 0 {
				t.Fatalf("an abandoned row keeps stale transfer bookkeeping: %+v", current)
			}
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("the row stayed %q after the watchdog ran", current.State)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// A transfer that keeps reporting is left alone: the watchdog must never fail
// a download that is simply slow.
func TestWatchDirectImageTransferLeavesAReportingTransferAlone(t *testing.T) {
	st, err := store.Open(memdb.DSN(t, "hub_direct_watch_live_test"), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	image, err := st.UpsertImage(&store.Image{ImageRef: "quay.io/team/runner:live", Engine: "vllm", Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	node, _, err := st.CreateNodePending("gpu3-live")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.UpsertImageNode(&store.ImageNode{
		ImageVersionID: image.ID, ImageID: image.ID, NodeID: node.ID,
		State: store.ImageStateSyncing, Source: "url", Message: "downloading image archive",
	}); err != nil {
		t.Fatal(err)
	}

	previousCheck, previousAfter := imageDirectStallCheck, imageDirectStallAfter
	imageDirectStallCheck, imageDirectStallAfter = 5*time.Millisecond, time.Minute
	t.Cleanup(func() {
		imageDirectStallCheck, imageDirectStallAfter = previousCheck, previousAfter
	})

	h := New(st, slog.Default())
	t.Cleanup(h.StopSessions)
	h.watchDirectImageTransfer(image.ID, node.ID)
	time.Sleep(100 * time.Millisecond)

	current, err := st.ImageNode(image.ID, node.ID)
	if err != nil {
		t.Fatal(err)
	}
	if current.State != store.ImageStateSyncing {
		t.Fatalf("a reporting transfer was failed: %+v", current)
	}
}

// A registry pull prints one line per state change, so a large layer can be
// silent for many minutes while it downloads perfectly well. The watchdog must
// not call that dead; a retry is still allowed, because a pull that has been
// quiet that long is not something to keep other work waiting for.
func TestWatchDirectImageTransferLeavesAQuietRegistryPull(t *testing.T) {
	st, err := store.Open(memdb.DSN(t, "hub_direct_watch_pull_test"), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	image, err := st.UpsertImage(&store.Image{ImageRef: "quay.io/team/runner:quiet", Engine: "vllm", Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	node, _, err := st.CreateNodePending("gpu3-quiet")
	if err != nil {
		t.Fatal(err)
	}
	row, err := st.UpsertImageNode(&store.ImageNode{
		ImageVersionID: image.ID, ImageID: image.ID, NodeID: node.ID,
		State: store.ImageStatePulling, Source: "quay", Message: "5.5GB: Downloading",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.DB().Model(&store.ImageNode{}).Where("id = ?", row.ID).
		Update("updated_at", time.Now().Add(-time.Hour)).Error; err != nil {
		t.Fatal(err)
	}

	previousCheck, previousAfter := imageDirectStallCheck, imageDirectStallAfter
	imageDirectStallCheck, imageDirectStallAfter = 5*time.Millisecond, time.Second
	t.Cleanup(func() {
		imageDirectStallCheck, imageDirectStallAfter = previousCheck, previousAfter
	})

	h := New(st, slog.Default())
	t.Cleanup(h.StopSessions)
	h.watchDirectImageTransfer(image.ID, node.ID)
	time.Sleep(100 * time.Millisecond)

	current, err := st.ImageNode(image.ID, node.ID)
	if err != nil {
		t.Fatal(err)
	}
	if current.State != store.ImageStatePulling {
		t.Fatalf("a quiet registry pull was called dead: %+v", current)
	}
}

// frozenDownloadRow is a node download of a known size, part of the way in.
func frozenDownloadRow(t *testing.T, name string, transferred int64) (*store.Store, *store.ImageNode) {
	t.Helper()
	st, err := store.Open(memdb.DSN(t, name), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	image, err := st.UpsertImage(&store.Image{ImageRef: "quay.io/team/runner:" + name, Engine: "vllm", Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	node, _, err := st.CreateNodePending(name)
	if err != nil {
		t.Fatal(err)
	}
	row, err := st.UpsertImageNode(&store.ImageNode{
		ImageVersionID: image.ID, ImageID: image.ID, NodeID: node.ID,
		State: store.ImageStateSyncing, Source: "url", TransferID: "t-" + name,
		SizeBytes: 1000, TransferredBytes: transferred, Message: "downloading image archive",
	})
	if err != nil {
		t.Fatal(err)
	}
	return st, row
}

// keepTouching refreshes updated_at the way the node's inventory does for a
// row in flight, optionally moving the byte count as a live download would.
// It writes well inside the stall window the tests set, so the row never looks
// silent by updated_at, and well apart, so the watcher's compare-and-fail can
// land between two writes as it does between two inventories.
func keepTouching(t *testing.T, st *store.Store, rowID uint, advance bool) {
	t.Helper()
	stop, stopped := make(chan struct{}), make(chan struct{})
	t.Cleanup(func() { close(stop); <-stopped })
	go func() {
		defer close(stopped)
		for i := int64(1); ; i++ {
			select {
			case <-stop:
				return
			case <-time.After(150 * time.Millisecond):
			}
			updates := map[string]any{"updated_at": time.Now()}
			if advance {
				updates["transferred_bytes"] = 400 + i%500
			}
			_ = st.DB().Model(&store.ImageNode{}).Where("id = ? AND state = ?", rowID, store.ImageStateSyncing).Updates(updates).Error
		}
	}()
}

func shrinkStallWatch(t *testing.T, after time.Duration) {
	t.Helper()
	previousCheck, previousAfter := imageDirectStallCheck, imageDirectStallAfter
	imageDirectStallCheck, imageDirectStallAfter = 5*time.Millisecond, after
	t.Cleanup(func() { imageDirectStallCheck, imageDirectStallAfter = previousCheck, previousAfter })
}

// The agent gave up while the server was down, so its failure never arrived.
// The node's inventory keeps refreshing the row, yet no byte moves: the
// download is over and the row has to become retryable.
func TestWatchDirectImageTransferAbandonsADownloadWhoseBytesStoppedMoving(t *testing.T) {
	st, row := frozenDownloadRow(t, "hub_watch_frozen_download", 400)
	keepTouching(t, st, row.ID, false)
	shrinkStallWatch(t, 500*time.Millisecond)
	h := New(st, slog.Default())
	t.Cleanup(h.StopSessions)
	h.watchDirectImageTransfer(row.ImageID, row.NodeID)

	deadline := time.Now().Add(15 * time.Second)
	for {
		current, err := st.ImageNode(row.ImageID, row.NodeID)
		if err != nil {
			t.Fatal(err)
		}
		if current.State == store.ImageStateFailed {
			if !strings.Contains(current.Message, "stopped reporting progress") {
				t.Fatalf("failure message = %q", current.Message)
			}
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("the row stayed %q although no byte moved", current.State)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// A download that moves, and an archive that is being loaded (every byte is
// there and nothing is reported until the load ends), are both alive.
func TestWatchDirectImageTransferLeavesAMovingDownloadAndALoadAlone(t *testing.T) {
	for name, tc := range map[string]struct {
		transferred int64
		advance     bool
	}{
		"moving":  {transferred: 400, advance: true},
		"loading": {transferred: 1000},
	} {
		t.Run(name, func(t *testing.T) {
			st, row := frozenDownloadRow(t, "hub_watch_alive_"+name, tc.transferred)
			keepTouching(t, st, row.ID, tc.advance)
			shrinkStallWatch(t, 500*time.Millisecond)
			h := New(st, slog.Default())
			t.Cleanup(h.StopSessions)
			h.watchDirectImageTransfer(row.ImageID, row.NodeID)
			time.Sleep(1500 * time.Millisecond)
			current, err := st.ImageNode(row.ImageID, row.NodeID)
			if err != nil {
				t.Fatal(err)
			}
			if current.State != store.ImageStateSyncing {
				t.Fatalf("a live transfer was failed: %+v", current)
			}
		})
	}
}

// The server was restarted while a node was downloading, and the agent's
// failure was lost with it. No request starts a watcher for that row any more,
// so the server's start has to: otherwise it stays in progress for good.
func TestStartSessionsWatchesTheTransfersARestartLeftInFlight(t *testing.T) {
	st, row := frozenDownloadRow(t, "hub_watch_restored", 400)
	keepTouching(t, st, row.ID, false)
	shrinkStallWatch(t, 500*time.Millisecond)
	h := New(st, slog.Default())
	_ = h.transferSvc()
	t.Cleanup(h.StopSessions)
	h.StartSessions()

	deadline := time.Now().Add(15 * time.Second)
	for {
		current, err := st.ImageNode(row.ImageID, row.NodeID)
		if err != nil {
			t.Fatal(err)
		}
		if current.State == store.ImageStateFailed {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("the row stayed %q after the server started", current.State)
		}
		time.Sleep(10 * time.Millisecond)
	}
}
