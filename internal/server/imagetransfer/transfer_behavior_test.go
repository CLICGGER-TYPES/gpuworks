package imagetransfer

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/netplan"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/testenv/memdb"
)

type realStoreAdapter struct{ st *store.Store }

func (s realStoreAdapter) GetImage(id uint) (Image, error) {
	img, err := s.st.GetImage(id)
	if err != nil {
		return Image{}, mapErr(err)
	}
	return Image{ID: img.ID, ImageRef: img.ImageRef}, nil
}
func (s realStoreAdapter) NodeByUUID(uuid string) (Node, error) {
	n, err := s.st.NodeByUUID(uuid)
	if err != nil {
		return Node{}, mapErr(err)
	}
	return Node{ID: n.ID, UUID: n.UUID, DisplayName: n.DisplayName()}, nil
}
func (s realStoreAdapter) NodeByID(id uint) (Node, error) {
	n, err := s.st.NodeByID(id)
	if err != nil {
		return Node{}, mapErr(err)
	}
	return Node{ID: n.ID, UUID: n.UUID, DisplayName: n.DisplayName()}, nil
}
func (s realStoreAdapter) ImageNode(imageID, nodeID uint) (*ImageNode, error) {
	r, err := s.st.ImageNode(imageID, nodeID)
	if err != nil {
		return nil, mapErr(err)
	}
	return fromStoreRow(r), nil
}
func (s realStoreAdapter) ImageNodesForImage(imageID uint) ([]ImageNode, error) {
	rows, err := s.st.ImageNodesForImage(imageID)
	out := make([]ImageNode, len(rows))
	for i := range rows {
		out[i] = *fromStoreRow(&rows[i])
	}
	return out, mapErr(err)
}
func (s realStoreAdapter) SyncingImageNodes() ([]ImageNode, error) {
	rows, err := s.st.SyncingImageNodes()
	out := make([]ImageNode, len(rows))
	for i := range rows {
		out[i] = *fromStoreRow(&rows[i])
	}
	return out, mapErr(err)
}
func (s realStoreAdapter) DirectImageTransfersForNode(nodeID uint) ([]ImageNode, error) {
	rows, err := s.st.DirectImageTransfersForNode(nodeID)
	out := make([]ImageNode, len(rows))
	for i := range rows {
		out[i] = *fromStoreRow(&rows[i])
	}
	return out, mapErr(err)
}
func (s realStoreAdapter) TryStartImageTransfer(ctx context.Context, expected, next *ImageNode) (*ImageNode, bool, error) {
	r, ok, err := s.st.TryStartImageTransfer(ctx, toStoreRow(expected), toStoreRow(next))
	return fromStoreRow(r), ok, mapErr(err)
}
func (s realStoreAdapter) FinishImagePullIfUnchanged(ctx context.Context, expected *ImageNode, msg string) error {
	return mapErr(s.st.FinishImagePullIfUnchanged(ctx, toStoreRow(expected), msg))
}
func (s realStoreAdapter) FailImageTransferIfActive(imageID, nodeID uint, transferID, msg string) error {
	return mapErr(s.st.FailImageTransferIfActive(imageID, nodeID, transferID, msg))
}
func (s realStoreAdapter) FailImageSyncIfActiveCode(imageID, nodeID uint, transferID, msg, code string) error {
	return mapErr(s.st.FailImageSyncIfActiveCode(imageID, nodeID, transferID, msg, code))
}
func (s realStoreAdapter) FailImageNodeIfUnchanged(imageID, nodeID uint, transferID string, updatedAt time.Time, msg string) (bool, error) {
	ok, err := s.st.FailImageNodeIfUnchanged(imageID, nodeID, transferID, updatedAt, msg)
	return ok, mapErr(err)
}
func (s realStoreAdapter) CancelImageNodeTransferIfActive(imageID, nodeID uint, transferID, msg, code string) (bool, error) {
	ok, err := s.st.CancelImageNodeTransferIfActive(imageID, nodeID, transferID, msg, code)
	return ok, mapErr(err)
}
func (s realStoreAdapter) MarkImageSyncWaiting(imageID, nodeID uint, transferID, msg, code string) (bool, error) {
	ok, err := s.st.MarkImageSyncWaiting(imageID, nodeID, transferID, msg, code)
	return ok, mapErr(err)
}
func (s realStoreAdapter) RestartImageSyncIfActive(imageID, nodeID uint, oldID, newID string, srcID uint, sizeBytes, rateLimitKiB int64) (bool, error) {
	ok, err := s.st.RestartImageSyncIfActive(imageID, nodeID, oldID, newID, srcID, sizeBytes, rateLimitKiB)
	return ok, mapErr(err)
}
func (s realStoreAdapter) KeepImageSourceAccount(imageID, nodeID uint, transferID, msg, code string) error {
	return mapErr(s.st.KeepImageSourceAccount(imageID, nodeID, transferID, msg, code))
}
func (s realStoreAdapter) RecordImageTransferBytes(imageID, nodeID uint, transferID string, bytes int64) (bool, error) {
	ok, err := s.st.RecordImageTransferBytes(imageID, nodeID, transferID, bytes)
	return ok, mapErr(err)
}
func (s realStoreAdapter) UpdateImageSyncProgressIfActive(imageID, nodeID uint, transferID string, sizeBytes, transferredBytes, rateBPS int64) (bool, error) {
	ok, err := s.st.UpdateImageSyncProgressIfActive(imageID, nodeID, transferID, sizeBytes, transferredBytes, rateBPS)
	return ok, mapErr(err)
}
func (s realStoreAdapter) ApplyImageNodeStatus(imageID, nodeID uint, status proto.ImageNodeStatus) error {
	return mapErr(s.st.ApplyImageNodeStatus(imageID, nodeID, status))
}
func (s realStoreAdapter) UpsertImageNode(row *ImageNode) (*ImageNode, error) {
	r, err := s.st.UpsertImageNode(toStoreRow(row))
	return fromStoreRow(r), mapErr(err)
}
func (s realStoreAdapter) MarkImageNodeAbsent(imageID, nodeID uint, msg string) error {
	return mapErr(s.st.MarkImageNodeAbsent(imageID, nodeID, msg))
}
func (s realStoreAdapter) MarkModelSyncWaiting(string, string, string, string) error   { return nil }
func (s realStoreAdapter) KeepModelSourceAccount(string, string, string, string) error { return nil }
func (s realStoreAdapter) PullCandidates(string, uint, []string) ([]proto.ImagePullCandidate, error) {
	return nil, nil
}
func (s realStoreAdapter) StoragePath(Node, Node) (netplan.StoragePath, error) {
	return netplan.StoragePath{SourceIP: "10.0.0.1", TargetIP: "10.0.0.2"}, nil
}
func (s realStoreAdapter) PeerRelayAllowed(uint, uint) bool { return true }
func (s realStoreAdapter) ControlPlaneNetwork() (proto.NetworkConfig, error) {
	return proto.NetworkConfig{}, nil
}

func mapErr(err error) error {
	if errors.Is(err, store.ErrNotFound) {
		return ErrNotFound
	}
	return err
}

func fromStoreRow(r *store.ImageNode) *ImageNode {
	if r == nil {
		return nil
	}
	return &ImageNode{
		RuntimeSizeBytes: r.RuntimeSizeBytes, ID: r.ID, ImageVersionID: r.ImageVersionID, ImageID: r.ImageID,
		NodeID: r.NodeID, State: r.State, SizeBytes: r.SizeBytes, TransferredBytes: r.TransferredBytes,
		RateBPS: r.RateBPS, RateLimitKiB: r.RateLimitKiB, LastRateLimitKiB: r.LastRateLimitKiB,
		TransferID: r.TransferID, LastTransferID: r.LastTransferID, TransferErrorCode: r.TransferErrorCode,
		SourceNodeID: r.SourceNodeID, Source: r.Source, Message: r.Message, ImageDigestID: r.ImageDigestID,
		CreatedAt: r.CreatedAt, UpdatedAt: r.UpdatedAt,
	}
}

func toStoreRow(r *ImageNode) *store.ImageNode {
	if r == nil {
		return nil
	}
	return &store.ImageNode{
		RuntimeSizeBytes: r.RuntimeSizeBytes, ID: r.ID, ImageVersionID: r.ImageVersionID, ImageID: r.ImageID,
		NodeID: r.NodeID, State: r.State, SizeBytes: r.SizeBytes, TransferredBytes: r.TransferredBytes,
		RateBPS: r.RateBPS, RateLimitKiB: r.RateLimitKiB, LastRateLimitKiB: r.LastRateLimitKiB,
		TransferID: r.TransferID, LastTransferID: r.LastTransferID, TransferErrorCode: r.TransferErrorCode,
		SourceNodeID: r.SourceNodeID, Source: r.Source, Message: r.Message, ImageDigestID: r.ImageDigestID,
		CreatedAt: r.CreatedAt, UpdatedAt: r.UpdatedAt,
	}
}

func TestRelayedTransferRecordsTheFullSizeBeforeTheLastChunkIsHandedOver(t *testing.T) {
	st, err := store.Open(memdb.DSN(t, "relay_final_progress"), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	target, _, err := st.CreateNodePending("target")
	if err != nil {
		t.Fatal(err)
	}
	image, err := st.UpsertImage(&store.Image{ImageRef: "example/relay:v1", Engine: "vllm", Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	const size = int64(534016)
	if _, err := st.UpsertImageNode(&store.ImageNode{ImageID: image.ID, NodeID: target.ID, Source: "url-relay", State: store.ImageStateSyncing, TransferID: "relay-1", SizeBytes: size}); err != nil {
		t.Fatal(err)
	}
	svc := New(realStoreAdapter{st: st}, &fakeTransport{online: map[string]bool{target.UUID: true}}, nil)
	type observed struct {
		bytes int64
		err   error
	}
	seen := make(chan observed, 1)
	svc.trackImageTransfer(context.Background(), image.ID, target.ID, "relay-1", size, func(_ context.Context, progress func(int64)) (int64, error) {
		progress(3935)
		progress(size)
		row, err := st.ImageNode(image.ID, target.ID)
		if err != nil {
			seen <- observed{err: err}
		} else {
			seen <- observed{bytes: row.TransferredBytes}
		}
		return size, nil
	})
	select {
	case got := <-seen:
		if got.err != nil || got.bytes != size {
			t.Fatalf("transferred_bytes = %d err=%v when the last chunk was handed over, want %d", got.bytes, got.err, size)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the relayed copy never ran")
	}
}

func TestRelayedImageKeepsItsWholeCountWhenTheLoadReportComesFirst(t *testing.T) {
	st, err := store.Open(memdb.DSN(t, "image_relay_count"), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	target, _, err := st.CreateNodePending("target")
	if err != nil {
		t.Fatal(err)
	}
	image, err := st.UpsertImage(&store.Image{ImageRef: "example/relay:v2", Engine: "vllm", Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	const size, sampled = int64(8 << 20), int64(5 << 20)
	if _, err := st.UpsertImageNode(&store.ImageNode{ImageID: image.ID, NodeID: target.ID, State: store.ImageStateSyncing, Source: "url-relay", TransferID: "relay"}); err != nil {
		t.Fatal(err)
	}
	svc := New(realStoreAdapter{st: st}, &fakeTransport{online: map[string]bool{target.UUID: true}}, nil, Config{ConfirmWait: 50 * time.Millisecond})
	svc.trackImageTransfer(context.Background(), image.ID, target.ID, "relay", size, func(_ context.Context, progress func(int64)) (int64, error) {
		progress(sampled)
		if err := st.ApplyImageNodeStatus(image.ID, target.ID, proto.ImageNodeStatus{State: store.ImageStatePresent, TransferID: "relay", Message: "image archive loaded"}); err != nil {
			t.Error(err)
		}
		return size, nil
	})
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		row, err := st.ImageNode(image.ID, target.ID)
		if err == nil && row.State == store.ImageStatePresent && row.TransferredBytes == size {
			if row.SizeBytes != size || row.Source != "url-relay" {
				t.Fatalf("finished row = %+v", row)
			}
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	row, _ := st.ImageNode(image.ID, target.ID)
	t.Fatalf("timed out waiting for whole count: row=%+v", row)
}

func TestFinishedPeerCopyRecordsTheSendersCount(t *testing.T) {
	const size, sampled = int64(8 << 20), int64(5 << 20)
	for _, c := range []struct {
		name         string
		loadedFirst  bool
		result       proto.ImageSyncCopyResult
		wantState    string
		wantCount    int64
		wantLastID   string
		wantActiveID string
	}{
		{"copy returns while the row is syncing", false, proto.ImageSyncCopyResult{TransferID: "copy", Bytes: size}, store.ImageStateSyncing, size, "", "copy"},
		{"load report handled first", true, proto.ImageSyncCopyResult{TransferID: "copy", Bytes: size}, store.ImageStatePresent, size, "copy", ""},
		{"target already receiving this transfer", false, proto.ImageSyncCopyResult{TransferID: "copy", InProgress: true}, store.ImageStateSyncing, sampled, "", "copy"},
		{"archive over the limit", false, proto.ImageSyncCopyResult{TransferID: "copy", Bytes: imageArchiveMaxBytes + 1}, store.ImageStateFailed, sampled, "copy", ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			st, err := store.Open(memdb.DSN(t, "peer_count_"+strings.NewReplacer(" ", "_").Replace(c.name)), bus.New())
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = st.Close() })
			source, _, err := st.CreateNodePending("source")
			if err != nil {
				t.Fatal(err)
			}
			target, _, err := st.CreateNodePending("target")
			if err != nil {
				t.Fatal(err)
			}
			image, err := st.UpsertImage(&store.Image{ImageRef: "example/peer:v1", Engine: "vllm", Enabled: true})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := st.UpsertImageNode(&store.ImageNode{ImageID: image.ID, NodeID: target.ID, SourceNodeID: source.ID, Source: "peer", State: store.ImageStateSyncing, TransferID: "copy"}); err != nil {
				t.Fatal(err)
			}
			if err := st.ApplyImageNodeStatus(image.ID, target.ID, proto.ImageNodeStatus{State: store.ImageStateSyncing, TransferID: "copy", Source: "peer", SizeBytes: size, TransferredBytes: sampled}); err != nil {
				t.Fatal(err)
			}
			if c.loadedFirst {
				if err := st.ApplyImageNodeStatus(image.ID, target.ID, proto.ImageNodeStatus{State: store.ImageStatePresent, TransferID: "copy", Message: "image archive loaded"}); err != nil {
					t.Fatal(err)
				}
			}
			ctx, cancel := context.WithCancel(context.Background())
			cancel()
			svc := New(realStoreAdapter{st: st}, &fakeTransport{}, nil)
			svc.finishDirectImageSync(ctx, image.ID, target.ID, "copy", c.result, time.Minute)
			row, err := st.ImageNode(image.ID, target.ID)
			if err != nil {
				t.Fatal(err)
			}
			if row.State != c.wantState || row.TransferredBytes != c.wantCount || row.TransferID != c.wantActiveID || row.LastTransferID != c.wantLastID {
				t.Fatalf("row = state %s, %d transferred, transfer %q, last %q; want %s, %d, %q, %q", row.State, row.TransferredBytes, row.TransferID, row.LastTransferID, c.wantState, c.wantCount, c.wantActiveID, c.wantLastID)
			}
		})
	}
}

func TestPeerRelayBusyImageCleanupCannotDestroyWaitingOwnership(t *testing.T) {
	st, err := store.Open(memdb.DSN(t, "peer_relay_busy_wait"), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	image, err := st.UpsertImage(&store.Image{ImageRef: "example/wait:v1", Engine: "vllm", Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	target, _, err := st.CreateNodePending("target-wait")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.UpsertImageNode(&store.ImageNode{ImageID: image.ID, NodeID: target.ID, State: store.ImageStateSyncing, TransferID: "old", Source: "peer", SourceNodeID: 999, RateLimitKiB: 0}); err != nil {
		t.Fatal(err)
	}
	relay := func(context.Context, string, string, any) (json.RawMessage, error) {
		if changed, e := st.MarkImageSyncWaiting(image.ID, target.ID, "old", "waiting", messages.ErrorPeerRelayBusy); e != nil || !changed {
			t.Fatalf("mark=%v %v", changed, e)
		}
		return nil, messages.PeerRelayBusy()
	}
	call := func(_ context.Context, _ string, method string, _ any, _ bool) (json.RawMessage, error) {
		switch method {
		case proto.RPCImageSyncListen:
			return json.RawMessage(`{"endpoints":["127.0.0.1:1"],"fingerprint":"pin"}`), nil
		case proto.RPCImageSyncSend:
			return json.RawMessage(`{"direct_dial_error":"refused"}`), nil
		case proto.RPCImageSyncStop:
			return nil, st.ApplyImageNodeStatus(image.ID, target.ID, proto.ImageNodeStatus{TransferID: "old", State: store.ImageStateFailed, Message: "stopped"})
		}
		t.Fatalf("unexpected method %s", method)
		return nil, nil
	}
	_, err = coordinateImageCopy(context.Background(), proto.ImageSyncCopyRequest{TransferID: "old", SourceNodeUUID: "source", TargetNodeUUID: "target", ImageRef: image.ImageRef, AllowRelay: true}, "once", call, false, relay)
	if !errors.Is(err, messages.ErrPeerRelayBusy) {
		t.Fatalf("typed capacity lost: %v", err)
	}
	row, _ := st.ImageNode(image.ID, target.ID)
	if row.State != store.ImageStateSyncing || row.TransferID != "old" || row.TransferErrorCode != messages.ErrorPeerRelayBusy {
		t.Fatalf("cleanup overwrote wait: %+v", row)
	}
	changed, err := st.RestartImageSyncIfActive(image.ID, target.ID, "old", "new", 999, 10, 0)
	if err != nil || !changed {
		t.Fatalf("retry=%v %v", changed, err)
	}
	_ = st.ApplyImageNodeStatus(image.ID, target.ID, proto.ImageNodeStatus{TransferID: "old", State: store.ImageStateFailed})
	row, _ = st.ImageNode(image.ID, target.ID)
	if row.State != store.ImageStateSyncing || row.TransferID != "new" || row.TransferErrorCode != "" || row.RateLimitKiB != 0 {
		t.Fatalf("stale cleanup changed new task: %+v", row)
	}
	svc := New(realStoreAdapter{st: st}, &fakeTransport{}, nil)
	ctx, cancel := context.WithCancel(context.Background())
	svc.syncOwners["new"] = cancel
	canceled, err := svc.cancelImageTransferRow(context.Background(), Image{ID: image.ID, ImageRef: image.ImageRef}, Node{ID: target.ID, UUID: target.UUID}, fromStoreRow(row), "operator stop")
	if err != nil || ctx.Err() == nil || canceled.State != ImageStateFailed {
		t.Fatalf("owner cancel=%+v %v %v", canceled, err, ctx.Err())
	}
}

func TestAnImageCopyThatCannotBeTakenOverWithinTheGraceRecordsWhy(t *testing.T) {
	st, err := store.Open(memdb.DSN(t, "takeover_retries_fail"), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	source, _, err := st.CreateNodePending("source")
	if err != nil {
		t.Fatal(err)
	}
	target, _, err := st.CreateNodePending("target")
	if err != nil {
		t.Fatal(err)
	}
	image, err := st.UpsertImage(&store.Image{ImageRef: "example/takeover:v1", Engine: "vllm", Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.UpsertImageNode(&store.ImageNode{ImageID: image.ID, NodeID: source.ID, State: store.ImageStatePresent, SizeBytes: 100}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.UpsertImageNode(&store.ImageNode{ImageID: image.ID, NodeID: target.ID, SourceNodeID: source.ID, Source: "peer", State: store.ImageStateSyncing, TransferID: "gone-driver"}); err != nil {
		t.Fatal(err)
	}
	svc := New(realStoreAdapter{st: st}, &fakeTransport{online: map[string]bool{source.UUID: true, target.UUID: true}}, nil)
	row, err := svc.store.ImageNode(image.ID, target.ID)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	watch := &imageOrphanWatch{since: svc.now().Add(-svc.getTakeoverGrace() - time.Second)}
	if !watch.check(ctx, svc, row) {
		t.Fatal("the watcher did not handle a row whose target is connected here")
	}
	got, err := st.ImageNode(image.ID, target.ID)
	if err != nil || got.State != store.ImageStateFailed || got.TransferErrorCode != messages.ErrorPeerTakeoverFailed || got.LastTransferID != "gone-driver" {
		t.Fatalf("row = %+v err=%v, want failed %s", got, err, messages.ErrorPeerTakeoverFailed)
	}
}

func TestADirectImageCopyThatCannotFinishRecordsWhy(t *testing.T) {
	for _, c := range []struct {
		name   string
		result proto.ImageSyncCopyResult
		code   string
	}{
		{"target already receiving another transfer", proto.ImageSyncCopyResult{TransferID: "other", InProgress: true}, messages.ErrorPeerTargetBusy},
		{"archive over the limit", proto.ImageSyncCopyResult{TransferID: "copy", Bytes: imageArchiveMaxBytes + 1}, messages.ErrorPeerArchiveTooLarge},
		{"target never confirms its load", proto.ImageSyncCopyResult{TransferID: "copy", Bytes: 15}, messages.ErrorPeerTargetUnconfirmed},
	} {
		t.Run(c.name, func(t *testing.T) {
			st, err := store.Open(memdb.DSN(t, "ending_"+strings.NewReplacer(" ", "_").Replace(c.name)), bus.New())
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = st.Close() })
			source, _, err := st.CreateNodePending("source")
			if err != nil {
				t.Fatal(err)
			}
			target, _, err := st.CreateNodePending("target")
			if err != nil {
				t.Fatal(err)
			}
			image, err := st.UpsertImage(&store.Image{ImageRef: "example/end:v1", Engine: "vllm", Enabled: true})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := st.UpsertImageNode(&store.ImageNode{ImageID: image.ID, NodeID: target.ID, SourceNodeID: source.ID, Source: "peer", State: store.ImageStateSyncing, TransferID: "copy"}); err != nil {
				t.Fatal(err)
			}
			svc := New(realStoreAdapter{st: st}, &fakeTransport{}, nil)
			svc.finishDirectImageSync(context.Background(), image.ID, target.ID, "copy", c.result, time.Millisecond)
			row, err := st.ImageNode(image.ID, target.ID)
			if err != nil {
				t.Fatal(err)
			}
			if row.State != store.ImageStateFailed || row.TransferErrorCode != c.code || row.Message == "" {
				t.Fatalf("row = state %s code %q message %q, want failed %s with its fallback", row.State, row.TransferErrorCode, row.Message, c.code)
			}
		})
	}
}

func TestImageCopyRequestAsksForTheRelayOnlyWhenTheCopyMayUseIt(t *testing.T) {
	path := netplan.StoragePath{Network: netplan.ManagementName, SourceIP: "10.0.0.1", TargetIP: "10.0.0.2"}
	for _, tc := range []struct {
		name               string
		relay, pairAllowed bool
		want               bool
	}{
		{"direct only", false, true, false},
		{"relay allowed by both nodes", true, true, true},
		{"relay refused by pair", true, false, false},
	} {
		st := &fakeStore{}
		tr := &fakeTransport{}
		svc := New(relayPolicyStore{fakeStore: st, allow: tc.pairAllowed}, tr, nil)
		req := svc.imageCopyRequest(Image{ImageRef: "fixture/image:relay"}, Node{ID: 1, UUID: "src"}, Node{ID: 2, UUID: "dst"}, path, "transfer", 1024, 512, tc.relay)
		if req.AllowRelay != tc.want {
			t.Errorf("%s: AllowRelay = %v, want %v", tc.name, req.AllowRelay, tc.want)
		}
		if req.SourceIP != "10.0.0.1" || req.TargetIP != "10.0.0.2" || req.RateLimitKBs != 512 || req.ExpectedBytes != 1024 || req.ImageRef != "fixture/image:relay" {
			t.Errorf("%s: request = %+v", tc.name, req)
		}
	}
}

type relayPolicyStore struct {
	*fakeStore
	allow bool
}

func (s relayPolicyStore) PeerRelayAllowed(uint, uint) bool { return s.allow }

func TestAbandonedImageSnapshotCannotCancelNewPeerAttempt(t *testing.T) {
	st, err := store.Open(memdb.DSN(t, "stale_snapshot"), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	source, _, _ := st.CreateNodePending("source")
	target, _, _ := st.CreateNodePending("target")
	image, _ := st.UpsertImage(&store.Image{ImageRef: "example/snap:v1", Engine: "vllm", Enabled: true})
	old, err := st.UpsertImageNode(&store.ImageNode{ImageID: image.ID, NodeID: target.ID, SourceNodeID: source.ID, Source: "peer", State: store.ImageStateSyncing, TransferID: "old"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = st.UpsertImageNode(&store.ImageNode{ImageID: image.ID, NodeID: target.ID, SourceNodeID: source.ID, Source: "peer", State: store.ImageStateSyncing, TransferID: "new"}); err != nil {
		t.Fatal(err)
	}
	svc := New(realStoreAdapter{st: st}, &fakeTransport{}, nil)
	svc.abandonDirectImageTransfer(context.Background(), image.ID, target.ID, fromStoreRow(old))
	current, err := st.ImageNode(image.ID, target.ID)
	if err != nil || current.State != store.ImageStateSyncing || current.TransferID != "new" {
		t.Fatalf("old watchdog cancelled newer attempt: %+v err=%v", current, err)
	}
}

func TestOldImageWatchDoesNotCancelAdvancedProgressOrReusedTimestamp(t *testing.T) {
	for _, newer := range []bool{false, true} {
		name := "advanced_progress"
		if newer {
			name = "new_id_same_time"
		}
		t.Run(name, func(t *testing.T) {
			st, err := store.Open(memdb.DSN(t, name), bus.New())
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = st.Close() })
			source, _, _ := st.CreateNodePending("source")
			target, _, _ := st.CreateNodePending("target")
			image, _ := st.UpsertImage(&store.Image{ImageRef: "example/watch:v1", Engine: "vllm", Enabled: true})
			old, err := st.UpsertImageNode(&store.ImageNode{ImageID: image.ID, NodeID: target.ID, SourceNodeID: source.ID, Source: "peer", State: store.ImageStateSyncing, TransferID: "old"})
			if err != nil {
				t.Fatal(err)
			}
			id := "old"
			if newer {
				id = "new"
				if _, err := st.UpsertImageNode(&store.ImageNode{ImageID: image.ID, NodeID: target.ID, SourceNodeID: source.ID, Source: "peer", State: store.ImageStateSyncing, TransferID: id}); err != nil {
					t.Fatal(err)
				}
				if err := st.DB().Model(&store.ImageNode{}).Where("id = ?", old.ID).Update("updated_at", old.UpdatedAt).Error; err != nil {
					t.Fatal(err)
				}
			} else if _, err := st.UpdateImageSyncProgressIfActive(image.ID, target.ID, id, 100, 50, 1); err != nil {
				t.Fatal(err)
			}
			svc := New(realStoreAdapter{st: st}, &fakeTransport{}, nil)
			svc.abandonDirectImageTransfer(context.Background(), image.ID, target.ID, fromStoreRow(old))
			row, err := st.ImageNode(image.ID, target.ID)
			if err != nil || row.State != store.ImageStateSyncing || row.TransferID != id {
				t.Fatalf("stale observation cancelled live attempt: %+v %v", row, err)
			}
		})
	}
}

func TestOldImagePullWatcherCannotAdvanceReplacement(t *testing.T) {
	for _, state := range []string{store.ImageStatePulling, store.ImageStateFailed} {
		t.Run(state, func(t *testing.T) {
			st, err := store.Open(memdb.DSN(t, "old_watch_"+state), bus.New())
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = st.Close() })
			node, _, _ := st.CreateNodePending("node")
			image, _ := st.UpsertImage(&store.Image{ImageRef: "example/pull:v1", Engine: "vllm", Enabled: true})
			row := &store.ImageNode{ImageID: image.ID, NodeID: node.ID, State: state, TransferID: "new", Source: "local"}
			if state == store.ImageStateFailed {
				row.TransferID = ""
				row.LastTransferID = "new"
			}
			if _, err := st.UpsertImageNode(row); err != nil {
				t.Fatal(err)
			}
			calls := 0
			tr := &fakeTransport{
				online: map[string]bool{node.UUID: true},
				callFn: func(context.Context, string, string, any) (json.RawMessage, error) {
					calls++
					return json.RawMessage(`{}`), nil
				},
			}
			svc := New(realStoreAdapter{st: st}, tr, nil)
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			svc.watchImagePullCandidates(ctx, image.ID, node.ID, node.UUID, image.ImageRef, "old", []imagePullCandidate{
				{ImagePullCandidate: proto.ImagePullCandidate{Ref: "registry.example/first:1"}, Source: "first"},
				{ImagePullCandidate: proto.ImagePullCandidate{Ref: "registry.example/second:1"}, Source: "second"},
			}, 0)
			current, err := st.ImageNode(image.ID, node.ID)
			if err != nil || calls != 0 || current.Source != "local" || current.State != state {
				t.Fatalf("old watcher changed replacement: %+v calls=%d err=%v", current, calls, err)
			}
		})
	}
}

func TestCancelImagePullAlsoStopsItsCandidateWatcher(t *testing.T) {
	st, err := store.Open(memdb.DSN(t, "cancel_pull_watch"), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	node, _, _ := st.CreateNodePending("node")
	image, _ := st.UpsertImage(&store.Image{ImageRef: "example/pull:v2", Engine: "vllm", Enabled: true})
	if _, err := st.UpsertImageNode(&store.ImageNode{ImageID: image.ID, NodeID: node.ID, State: store.ImageStatePulling, TransferID: "attempt"}); err != nil {
		t.Fatal(err)
	}
	var methods []string
	tr := &fakeTransport{
		online: map[string]bool{node.UUID: true},
		callFn: func(_ context.Context, _, method string, _ any) (json.RawMessage, error) {
			methods = append(methods, method)
			return json.RawMessage(`{}`), nil
		},
	}
	svc := New(realStoreAdapter{st: st}, tr, nil)
	ctx, release := svc.ownImagePullFallback(context.Background(), "attempt")
	defer release()
	if _, err := svc.CancelImageTransfer(context.Background(), image.ID, node.UUID); err != nil {
		t.Fatal(err)
	}
	if ctx.Err() != context.Canceled {
		t.Fatal("cancel did not reach the candidate owner")
	}
	svc.watchImagePullCandidates(ctx, image.ID, node.ID, node.UUID, image.ImageRef, "attempt", []imagePullCandidate{
		{ImagePullCandidate: proto.ImagePullCandidate{Ref: "registry.example/first:1"}},
		{ImagePullCandidate: proto.ImagePullCandidate{Ref: "registry.example/second:1"}},
	}, 0)
	if len(methods) != 1 || methods[0] != proto.RPCImageCancel {
		t.Fatalf("cancelled watcher started another candidate: %v", methods)
	}
}
