package imagetransfer

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/imagecatalog/archive"
	"gpuworks.ai/gpuworks/internal/server/netplan"
	"gpuworks.ai/gpuworks/internal/server/prepobs"
)

func TestImageRowActiveOnlyCountsTransfersThatStillReport(t *testing.T) {
	svc := New(nil, nil, nil)
	_, stallAfter := svc.stallTimings()
	now := time.Now()
	cases := []struct {
		name string
		row  ImageNode
		want bool
	}{
		{"present", ImageNode{State: ImageStatePresent, UpdatedAt: now.Add(-time.Hour)}, true},
		{"syncing that just reported", ImageNode{State: ImageStateSyncing, UpdatedAt: now}, true},
		{"syncing that went quiet", ImageNode{State: ImageStateSyncing, UpdatedAt: now.Add(-2 * stallAfter)}, false},
		{"pulling that just reported", ImageNode{State: ImageStatePulling, UpdatedAt: now}, true},
		{"pulling that went quiet", ImageNode{State: ImageStatePulling, UpdatedAt: now.Add(-2 * stallAfter)}, false},
		{"failed", ImageNode{State: ImageStateFailed, UpdatedAt: now}, false},
		{"absent", ImageNode{State: ImageStateAbsent, UpdatedAt: now}, false},
	}
	for _, tc := range cases {
		row := tc.row
		if got := svc.imageRowActive(&row); got != tc.want {
			t.Errorf("%s: imageRowActive = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestImageSyncProgressLimiterKeepsTimedAndTerminalUpdates(t *testing.T) {
	var limiter imageSyncProgressLimiter
	if !limiter.allow(0, false) {
		t.Fatal("first progress was suppressed")
	}
	if limiter.allow(100*time.Millisecond, false) {
		t.Fatal("small burst progress was not suppressed")
	}
	if limiter.allow(200*time.Millisecond, false) {
		t.Fatal("large byte delta bypassed the time throttle")
	}
	if !limiter.allow(1100*time.Millisecond, false) {
		t.Fatal("one-second progress threshold was suppressed")
	}
	if !limiter.allow(1250*time.Millisecond, true) {
		t.Fatal("forced terminal progress was suppressed")
	}
}

type fakeTransport struct {
	mu      sync.Mutex
	online  map[string]bool
	caps    map[string]map[string]bool
	stopped bool
	callFn  func(ctx context.Context, uuid, method string, params any) (json.RawMessage, error)
}

func (f *fakeTransport) Online(uuid string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.online[uuid]
}
func (f *fakeTransport) HasCap(uuid, cap string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.caps[uuid][cap]
}
func (f *fakeTransport) CallNode(ctx context.Context, uuid, method string, params any) (json.RawMessage, error) {
	if f.callFn != nil {
		return f.callFn(ctx, uuid, method, params)
	}
	return json.RawMessage(`{}`), nil
}
func (f *fakeTransport) CallNodeForTransfer(ctx context.Context, uuid, method string, params any, _ bool) (json.RawMessage, error) {
	return f.CallNode(ctx, uuid, method, params)
}
func (f *fakeTransport) CallNodeLongWithTail(ctx context.Context, uuid, method string, params any, _ time.Duration, _ func(error)) (json.RawMessage, error) {
	return f.CallNode(ctx, uuid, method, params)
}
func (f *fakeTransport) OpenStream(context.Context, string, proto.StreamHeader) (net.Conn, error) {
	return nil, errors.New("not implemented")
}
func (f *fakeTransport) AwaitReconnecting(context.Context, string) error { return nil }
func (f *fakeTransport) BeginSessionWork() (context.Context, func(), bool) {
	f.mu.Lock()
	stopped := f.stopped
	f.mu.Unlock()
	if stopped {
		return nil, nil, false
	}
	return context.Background(), func() {}, true
}
func (f *fakeTransport) TrackSessionWork(fn func()) { go fn() }
func (f *fakeTransport) BeginObservedPeerTransfer(ctx context.Context, _ prepobs.PeerTransferSpec) (context.Context, func(error, bool)) {
	return ctx, func(error, bool) {}
}
func (f *fakeTransport) ArchiveRelayFor(string, string, string, string, func()) ArchiveRelay {
	return nil
}
func (f *fakeTransport) CancelPeerTransfer(string) {}
func (f *fakeTransport) NodeNotConnectedErr(uuid string) error {
	return errors.New("node not connected: " + uuid)
}

type fakeStore struct {
	mu         sync.Mutex
	images     map[uint]Image
	nodes      map[string]Node
	rows       map[[2]uint]*ImageNode
	candidates []proto.ImagePullCandidate
}

func (s *fakeStore) GetImage(id uint) (Image, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	img, ok := s.images[id]
	if !ok {
		return Image{}, ErrNotFound
	}
	return img, nil
}
func (s *fakeStore) NodeByUUID(uuid string) (Node, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	n, ok := s.nodes[uuid]
	if !ok {
		return Node{}, ErrNotFound
	}
	return n, nil
}
func (s *fakeStore) NodeByID(id uint) (Node, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, n := range s.nodes {
		if n.ID == id {
			return n, nil
		}
	}
	return Node{}, ErrNotFound
}
func (s *fakeStore) ImageNode(imageID, nodeID uint) (*ImageNode, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, ok := s.rows[[2]uint{imageID, nodeID}]
	if !ok {
		return nil, ErrNotFound
	}
	cp := *r
	return &cp, nil
}
func (s *fakeStore) ImageNodesForImage(imageID uint) ([]ImageNode, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []ImageNode
	for k, r := range s.rows {
		if k[0] == imageID {
			out = append(out, *r)
		}
	}
	return out, nil
}
func (s *fakeStore) SyncingImageNodes() ([]ImageNode, error)               { return nil, nil }
func (s *fakeStore) DirectImageTransfersForNode(uint) ([]ImageNode, error) { return nil, nil }
func (s *fakeStore) TryStartImageTransfer(_ context.Context, _ *ImageNode, next *ImageNode) (*ImageNode, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cp := *next
	cp.UpdatedAt = time.Now()
	s.rows[[2]uint{next.ImageID, next.NodeID}] = &cp
	ret := cp
	return &ret, true, nil
}
func (s *fakeStore) FinishImagePullIfUnchanged(_ context.Context, expected *ImageNode, msg string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if r, ok := s.rows[[2]uint{expected.ImageID, expected.NodeID}]; ok {
		r.State = ImageStateFailed
		r.Message = msg
	}
	return nil
}
func (s *fakeStore) FailImageTransferIfActive(imageID, nodeID uint, transferID, msg string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if r, ok := s.rows[[2]uint{imageID, nodeID}]; ok && r.TransferID == transferID {
		r.State = ImageStateFailed
		r.TransferID = ""
		r.LastTransferID = transferID
		r.Message = msg
	}
	return nil
}
func (s *fakeStore) FailImageSyncIfActiveCode(uint, uint, string, string, string) error { return nil }
func (s *fakeStore) FailImageNodeIfUnchanged(uint, uint, string, time.Time, string) (bool, error) {
	return false, nil
}
func (s *fakeStore) CancelImageNodeTransferIfActive(uint, uint, string, string, string) (bool, error) {
	return true, nil
}
func (s *fakeStore) MarkImageSyncWaiting(uint, uint, string, string, string) (bool, error) {
	return true, nil
}
func (s *fakeStore) RestartImageSyncIfActive(uint, uint, string, string, uint, int64, int64) (bool, error) {
	return true, nil
}
func (s *fakeStore) KeepImageSourceAccount(uint, uint, string, string, string) error { return nil }
func (s *fakeStore) RecordImageTransferBytes(uint, uint, string, int64) (bool, error) {
	return true, nil
}
func (s *fakeStore) UpdateImageSyncProgressIfActive(uint, uint, string, int64, int64, int64) (bool, error) {
	return true, nil
}
func (s *fakeStore) ApplyImageNodeStatus(uint, uint, proto.ImageNodeStatus) error { return nil }
func (s *fakeStore) UpsertImageNode(row *ImageNode) (*ImageNode, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cp := *row
	s.rows[[2]uint{row.ImageID, row.NodeID}] = &cp
	return &cp, nil
}
func (s *fakeStore) MarkImageNodeAbsent(imageID, nodeID uint, msg string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if r, ok := s.rows[[2]uint{imageID, nodeID}]; ok {
		r.State = ImageStateAbsent
		r.Message = msg
	}
	return nil
}
func (s *fakeStore) MarkModelSyncWaiting(string, string, string, string) error   { return nil }
func (s *fakeStore) KeepModelSourceAccount(string, string, string, string) error { return nil }
func (s *fakeStore) PullCandidates(string, uint, []string) ([]proto.ImagePullCandidate, error) {
	return s.candidates, nil
}
func (s *fakeStore) StoragePath(Node, Node) (netplan.StoragePath, error) {
	return netplan.StoragePath{SourceIP: "10.0.0.1", TargetIP: "10.0.0.2"}, nil
}
func (s *fakeStore) PeerRelayAllowed(uint, uint) bool { return false }
func (s *fakeStore) ControlPlaneNetwork() (proto.NetworkConfig, error) {
	return proto.NetworkConfig{}, nil
}

func TestServicePullAndRemoveOverNarrowInterfaces(t *testing.T) {
	st := &fakeStore{
		images: map[uint]Image{1: {ID: 1, ImageRef: "example/vllm:v1"}},
		nodes:  map[string]Node{"n1": {ID: 10, UUID: "n1", DisplayName: "node-1"}},
		rows:   map[[2]uint]*ImageNode{},
		candidates: []proto.ImagePullCandidate{
			{Ref: "mirror.local/example/vllm:v1"},
			{Ref: "example/vllm:v1"},
		},
	}
	var gotPull proto.ImagePullParams
	var removedRef string
	tr := &fakeTransport{
		online: map[string]bool{"n1": true},
		caps:   map[string]map[string]bool{"n1": {proto.CapImagePullCandidates: true}},
		callFn: func(_ context.Context, uuid, method string, params any) (json.RawMessage, error) {
			switch method {
			case proto.RPCImagePull:
				gotPull = params.(proto.ImagePullParams)
			case proto.RPCImageRemove:
				removedRef = params.(proto.ImageRemoveParams).ImageRef
			}
			return json.RawMessage(`{}`), nil
		},
	}
	svc := New(st, tr, nil)
	row, err := svc.PullImage(context.Background(), 1, "n1", archive.FetchRequest{})
	if err != nil {
		t.Fatalf("PullImage: %v", err)
	}
	if row.State != ImageStatePulling || len(gotPull.Candidates) != 2 || gotPull.EffectiveRef != "mirror.local/example/vllm:v1" {
		t.Fatalf("pull row=%+v params=%+v", row, gotPull)
	}

	removed, err := svc.RemoveImageFromNode(context.Background(), 1, "n1")
	if err != nil {
		t.Fatalf("RemoveImageFromNode: %v", err)
	}
	if removedRef != "example/vllm:v1" || removed.State != ImageStateAbsent {
		t.Fatalf("removedRef=%q row=%+v", removedRef, removed)
	}

	tr.stopped = true
	if _, err := svc.PullImage(context.Background(), 1, "n1", archive.FetchRequest{}); !errors.Is(err, ErrSessionsStopped) {
		t.Fatalf("stopped PullImage err = %v, want ErrSessionsStopped", err)
	}
}

func TestWatchImagePullCandidatesAdvancesAndAuditsFailures(t *testing.T) {
	st := &fakeStore{
		images: map[uint]Image{1: {ID: 1, ImageRef: "example/watch:v1"}},
		nodes:  map[string]Node{"n1": {ID: 10, UUID: "n1", DisplayName: "node-1"}},
		rows: map[[2]uint]*ImageNode{
			{1, 10}: {
				ImageID:        1,
				NodeID:         10,
				State:          ImageStateFailed,
				Source:         "mirror-a",
				Message:        "first source failed",
				LastTransferID: "watch-attempt",
			},
		},
	}
	secondPull := make(chan proto.ImagePullParams, 1)
	tr := &fakeTransport{
		online: map[string]bool{"n1": true},
		callFn: func(_ context.Context, _ string, method string, params any) (json.RawMessage, error) {
			if method == proto.RPCImagePull {
				p := params.(proto.ImagePullParams)
				secondPull <- p
				// Simulate asynchronous second failure immediately.
				st.mu.Lock()
				r := st.rows[[2]uint{1, 10}]
				r.State = ImageStateFailed
				r.TransferID = ""
				r.LastTransferID = p.TransferID
				r.Message = "second source failed"
				st.mu.Unlock()
			}
			return json.RawMessage(`{}`), nil
		},
	}
	svc := New(st, tr, nil)
	done := make(chan struct{})
	go func() {
		svc.watchImagePullCandidates(
			context.Background(),
			1, 10, "n1", "example/watch:v1", "watch-attempt",
			[]imagePullCandidate{
				{ImagePullCandidate: proto.ImagePullCandidate{Ref: "mirror-a/example/watch:v1"}, Source: "mirror-a"},
				{ImagePullCandidate: proto.ImagePullCandidate{Ref: "mirror-b/example/watch:v1"}, Source: "mirror-b"},
			},
			0,
		)
		close(done)
	}()
	select {
	case params := <-secondPull:
		if params.EffectiveRef != "mirror-b/example/watch:v1" || params.CanonicalRef != "example/watch:v1" {
			t.Fatalf("fallback params = %+v", params)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("watcher did not issue fallback pull")
	}
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("watcher did not finish after exhausting candidates")
	}
	row, _ := st.ImageNode(1, 10)
	if !strings.Contains(row.Message, "first source failed") || !strings.Contains(row.Message, "second source failed") {
		t.Fatalf("audit message = %q", row.Message)
	}
}
