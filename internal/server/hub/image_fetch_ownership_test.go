package hub

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"gorm.io/gorm"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/imagecatalog"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/testenv/memdb"
)

func TestLateImageStartFailureCannotFailRetry(t *testing.T) {
	firstRPC, release := make(chan string, 1), make(chan struct{})
	var calls atomic.Int32
	var once sync.Once
	resume := func() { once.Do(func() { close(release) }) }
	defer resume()
	h := newArchiveURLHub(t, memdb.DSN(t, ""), func(env proto.Envelope) string {
		var req struct {
			Params proto.ImageLoadPathParams `json:"params"`
		}
		if err := json.Unmarshal(env.D, &req); err != nil {
			return `{"error":"bad RPC"}`
		}
		if calls.Add(1) == 1 {
			firstRPC <- req.Params.TransferID
			<-release
			return `{"error":"late failure from first request"}`
		}
		return `{"result":{"state":"syncing"}}`
	})
	fetch := imagecatalog.FetchRequest{Source: "local", ArchivePath: "/data/image.tar"}
	type result struct {
		row *store.ImageNode
		err error
	}
	first, second := make(chan result, 1), make(chan result, 1)
	go func() {
		row, err := h.hub.PullImage(context.Background(), h.image.ID, h.node.UUID, fetch)
		first <- result{row, err}
	}()
	var firstID string
	select {
	case firstID = <-firstRPC:
	case <-time.After(5 * time.Second):
		t.Fatal("first RPC not reached")
	}
	if _, err := h.store.CancelImageNodeTransferIfActive(h.image.ID, h.node.ID, firstID, "cancelled", ""); err != nil {
		t.Fatal(err)
	}
	claimed := make(chan struct{}, 1)
	if err := h.store.DB().Callback().Update().After("gorm:update").Register("test:retry_claimed", func(tx *gorm.DB) {
		if fields, ok := tx.Statement.Dest.(map[string]any); ok && fields["state"] == store.ImageStateSyncing && fields["transfer_id"] != firstID && tx.RowsAffected == 1 {
			claimed <- struct{}{}
		}
	}); err != nil {
		t.Fatal(err)
	}
	go func() {
		row, err := h.hub.PullImage(context.Background(), h.image.ID, h.node.UUID, fetch)
		second <- result{row, err}
	}()
	select {
	case <-claimed:
	case <-time.After(5 * time.Second):
		t.Fatal("retry not claimed")
	}
	resume()
	select {
	case got := <-first:
		var failure *messages.ProductError
		if !errors.As(got.err, &failure) {
			t.Fatalf("expected a product error for the first request, got %v", got.err)
		}
		if failure.Code() != proto.ErrorArchiveLoad || failure.Params()["reason"] != proto.ArchiveLoadFailed {
			t.Fatalf("unexpected first failure: code=%s reason=%v", failure.Code(), failure.Params()["reason"])
		}
	case <-time.After(5 * time.Second):
		t.Fatal("first RPC did not return")
	}
	select {
	case got := <-second:
		if got.err != nil {
			t.Fatal(got.err)
		}
		current, err := h.store.ImageNode(h.image.ID, h.node.ID)
		if err != nil || current.State != store.ImageStateSyncing || current.TransferID != got.row.TransferID || current.TransferID == firstID {
			t.Fatalf("retry overwritten: current=%+v result=%+v err=%v", current, got.row, err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("retry RPC did not return")
	}
}

func TestImageFetchReadFailureDoesNotDispatch(t *testing.T) {
	var calls atomic.Int32
	h := newArchiveURLHub(t, memdb.DSN(t, ""), func(proto.Envelope) string { calls.Add(1); return `{"result":{}}` })
	if err := h.store.DB().Callback().Query().Before("gorm:query").Register("test:read_failure", func(tx *gorm.DB) {
		if tx.Statement.Schema != nil && tx.Statement.Schema.Name == "ImageNode" {
			tx.AddError(context.DeadlineExceeded)
		}
	}); err != nil {
		t.Fatal(err)
	}
	_, err := h.hub.PullImage(context.Background(), h.image.ID, h.node.UUID, imagecatalog.FetchRequest{Source: "local", ArchivePath: "/data/image.tar"})
	if err == nil || calls.Load() != 0 {
		t.Fatalf("read error became a start: %v calls=%d", err, calls.Load())
	}
}

func TestImageFetchRechecksHeartbeatBeforeTakingOver(t *testing.T) {
	var calls atomic.Int32
	h := newArchiveURLHub(t, memdb.DSN(t, ""), func(proto.Envelope) string {
		calls.Add(1)
		return `{"result":{}}`
	})
	if _, err := h.store.UpsertImageNode(&store.ImageNode{ImageID: h.image.ID, NodeID: h.node.ID, State: store.ImageStateSyncing, TransferID: "alive"}); err != nil {
		t.Fatal(err)
	}
	if err := h.store.DB().Model(&store.ImageNode{}).Where("node_id = ?", h.node.ID).Update("updated_at", time.Now().Add(-time.Hour)).Error; err != nil {
		t.Fatal(err)
	}
	ready, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	resume := func() { once.Do(func() { close(release) }) }
	defer resume()
	var paused atomic.Bool
	if err := h.store.DB().Callback().Query().After("gorm:query").Register("test:stale_observation", func(tx *gorm.DB) {
		if _, ok := tx.Statement.Dest.(*store.ImageNode); ok && paused.CompareAndSwap(false, true) {
			close(ready)
			<-release
		}
	}); err != nil {
		t.Fatal(err)
	}
	type result struct {
		row *store.ImageNode
		err error
	}
	done := make(chan result, 1)
	go func() {
		row, err := h.hub.PullImage(context.Background(), h.image.ID, h.node.UUID, imagecatalog.FetchRequest{Source: "local", ArchivePath: "/data/image.tar"})
		done <- result{row, err}
	}()
	select {
	case <-ready:
	case <-time.After(5 * time.Second):
		t.Fatal("request did not observe the stale row")
	}
	if err := h.store.ApplyImageNodeStatus(h.image.ID, h.node.ID, proto.ImageNodeStatus{State: store.ImageStateSyncing, TransferID: "alive"}); err != nil {
		t.Fatal(err)
	}
	resume()
	select {
	case got := <-done:
		if got.err != nil || got.row.TransferID != "alive" || calls.Load() != 0 {
			t.Fatalf("heartbeat lost to stale admission: %+v %v calls=%d", got.row, got.err, calls.Load())
		}
	case <-time.After(5 * time.Second):
		t.Fatal("request did not reconsider the fresh heartbeat")
	}
}
