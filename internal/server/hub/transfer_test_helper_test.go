package hub

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"time"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/imagecatalog"
	"gpuworks.ai/gpuworks/internal/server/imagetransfer"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/netplan"
	"gpuworks.ai/gpuworks/internal/server/network"
	"gpuworks.ai/gpuworks/internal/server/planning"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// Test timing knobs forwarded to imagetransfer.Service instances built for hub
// integration tests.
var (
	imageDirectStallCheck    = 30 * time.Second
	imageDirectStallAfter    = 15 * time.Minute
	imageTakeoverGrace       = time.Minute
	imageTransferConfirmWait = 2 * time.Minute
	modelSourceAccountTail   = 5 * time.Second
)

var testTransferServices sync.Map // map[*Hub]*imagetransfer.Service

func (h *Hub) transferSvc() *imagetransfer.Service {
	if existing, ok := testTransferServices.Load(h); ok {
		svc := existing.(*imagetransfer.Service)
		svc.SetStallTimings(imageDirectStallCheck, imageDirectStallAfter)
		svc.SetTakeoverGrace(imageTakeoverGrace)
		svc.SetConfirmWait(imageTransferConfirmWait)
		svc.SetModelSourceAccountTail(modelSourceAccountTail)
		return svc
	}
	svc := imagetransfer.New(hubTestTransferStore{h: h}, hubTestTransferTransport{Hub: h}, h.log, imagetransfer.Config{
		Now:                    func() time.Time { return h.now() },
		StallCheck:             imageDirectStallCheck,
		StallAfter:             imageDirectStallAfter,
		TakeoverGrace:          imageTakeoverGrace,
		ConfirmWait:            imageTransferConfirmWait,
		ModelSourceAccountTail: modelSourceAccountTail,
	})
	actual, loaded := testTransferServices.LoadOrStore(h, svc)
	if !loaded {
		h.SetTransferHooks(TransferHooks{
			OnNodeConnected: svc.ResumeDirectImageTransfers,
			OnStartSessions: svc.RestoreImageTransferWatches,
		})
	}
	res := actual.(*imagetransfer.Service)
	res.SetStallTimings(imageDirectStallCheck, imageDirectStallAfter)
	res.SetTakeoverGrace(imageTakeoverGrace)
	res.SetConfirmWait(imageTransferConfirmWait)
	res.SetModelSourceAccountTail(modelSourceAccountTail)
	return res
}

func (h *Hub) SetOutboundAllowPrivateHosts(hosts []string) {
	h.transferSvc().SetOutboundAllowPrivateHosts(hosts)
}

func (h *Hub) SetOutboundPrivateHostsReader(read func() []string) {
	h.transferSvc().SetOutboundPrivateHostsReader(read)
}

func (h *Hub) PullImage(ctx context.Context, imageID uint, targetNodeUUID string, fetch imagecatalog.FetchRequest) (*store.ImageNode, error) {
	row, err := h.transferSvc().PullImage(ctx, imageID, targetNodeUUID, fetch)
	return mapTransferErrRow(row, err)
}

func (h *Hub) PullImageForRequest(ctx context.Context, imageID uint, targetNodeUUID string, fetch imagecatalog.FetchRequest) (*store.ImageNode, error) {
	row, err := h.transferSvc().PullImageForRequest(ctx, imageID, targetNodeUUID, fetch)
	return mapTransferErrRow(row, err)
}

func (h *Hub) SyncImage(ctx context.Context, imageID uint, targetNodeUUID string) (*store.ImageNode, error) {
	row, err := h.transferSvc().SyncImage(ctx, imageID, targetNodeUUID)
	return mapTransferErrRow(row, err)
}

func (h *Hub) SyncImageFrom(ctx context.Context, imageID uint, targetNodeUUID, sourceNodeUUID string) (*store.ImageNode, error) {
	row, err := h.transferSvc().SyncImageFrom(ctx, imageID, targetNodeUUID, sourceNodeUUID)
	return mapTransferErrRow(row, err)
}

func (h *Hub) SyncImageFromRate(ctx context.Context, imageID uint, targetNodeUUID, sourceNodeUUID string, rateLimitKiB int64) (*store.ImageNode, error) {
	row, err := h.transferSvc().SyncImageFromRate(ctx, imageID, targetNodeUUID, sourceNodeUUID, rateLimitKiB)
	return mapTransferErrRow(row, err)
}

func (h *Hub) SyncImageDirectFrom(ctx context.Context, imageID uint, targetNodeUUID, sourceNodeUUID string, rateLimitKiB int64) (*store.ImageNode, error) {
	row, err := h.transferSvc().SyncImageDirectFrom(ctx, imageID, targetNodeUUID, sourceNodeUUID, rateLimitKiB)
	return mapTransferErrRow(row, err)
}

func (h *Hub) SyncImageFromRateForRequest(ctx context.Context, imageID uint, targetNodeUUID, sourceNodeUUID string, rateLimitKiB int64) (*store.ImageNode, error) {
	row, err := h.transferSvc().SyncImageFromRateForRequest(ctx, imageID, targetNodeUUID, sourceNodeUUID, rateLimitKiB)
	return mapTransferErrRow(row, err)
}

func (h *Hub) RetryImageSync(ctx context.Context, imageID uint, targetNodeUUID string) (*store.ImageNode, error) {
	row, err := h.transferSvc().RetryImageSync(ctx, imageID, targetNodeUUID)
	return mapTransferErrRow(row, err)
}

func (h *Hub) RetryImageSyncForRequest(ctx context.Context, imageID uint, targetNodeUUID string) (*store.ImageNode, error) {
	row, err := h.transferSvc().RetryImageSyncForRequest(ctx, imageID, targetNodeUUID)
	return mapTransferErrRow(row, err)
}

func (h *Hub) CancelImageTransfer(ctx context.Context, imageID uint, targetNodeUUID string) (*store.ImageNode, error) {
	row, err := h.transferSvc().CancelImageTransfer(ctx, imageID, targetNodeUUID)
	return mapTransferErrRow(row, err)
}

func (h *Hub) RemoveImageFromNode(ctx context.Context, imageID uint, targetNodeUUID string) (*store.ImageNode, error) {
	row, err := h.transferSvc().RemoveImageFromNode(ctx, imageID, targetNodeUUID)
	return mapTransferErrRow(row, err)
}

func (h *Hub) InspectImage(ctx context.Context, imageID uint, targetNodeUUID string) (proto.ImageInspectResult, error) {
	return h.transferSvc().InspectImage(ctx, imageID, targetNodeUUID)
}

func (h *Hub) ImageExists(ctx context.Context, ref, nodeUUID string) (bool, error) {
	return h.transferSvc().ImageExists(ctx, ref, nodeUUID)
}

func (h *Hub) CopyImageArchiveURL(ctx context.Context, archiveURL, targetNodeUUID, imageRef, transferID string, progress func(int64)) (int64, error) {
	return h.transferSvc().CopyImageArchiveURL(ctx, archiveURL, targetNodeUUID, imageRef, transferID, progress)
}

func (h *Hub) CopyImagePath(ctx context.Context, req proto.ImageSyncCopyRequest) (proto.ImageSyncCopyResult, error) {
	return h.transferSvc().CopyImagePath(ctx, req)
}

func (h *Hub) ProbeImagePath(ctx context.Context, imageID uint, targetUUID, sourceUUID string) error {
	return h.transferSvc().ProbeImagePath(ctx, imageID, targetUUID, sourceUUID)
}

func (h *Hub) ProbeImagePathResult(ctx context.Context, imageID uint, targetUUID, sourceUUID string) (proto.ImageSyncCopyResult, error) {
	return h.transferSvc().ProbeImagePathResult(ctx, imageID, targetUUID, sourceUUID)
}

func (h *Hub) WatchImageTransfer(imageID, nodeID uint) {
	h.transferSvc().WatchImageTransfer(imageID, nodeID)
}

func (h *Hub) watchDirectImageTransfer(imageID, nodeID uint) {
	h.transferSvc().WatchImageTransfer(imageID, nodeID)
}

func (h *Hub) resumeDirectImageTransfers(nodeUUID string) {
	h.transferSvc().ResumeDirectImageTransfers(nodeUUID)
}

func (h *Hub) ownsImageSync(id string) bool {
	return h.transferSvc().OwnsImageSync(id)
}

func (h *Hub) CopyModelPath(ctx context.Context, req proto.ModelSyncCopyRequest) (proto.ModelSyncCopyResult, error) {
	return h.transferSvc().CopyModelPath(ctx, req)
}

func (h *Hub) copyModelPath(ctx context.Context, req proto.ModelSyncCopyRequest, relay archiveRelay) (proto.ModelSyncCopyResult, error) {
	var wrapped imagetransfer.ArchiveRelay
	if relay != nil {
		observed := h.observeArchiveRelay(req.TransferID, relay, func() {
			if file, err := h.store.ResolveModelFileKey(req.Key); err == nil {
				_, _ = h.store.MarkModelSyncWaiting(store.FileRef{ModelID: file.ModelID, StorageID: file.StorageID, NodeID: file.NodeID}, req.TransferID, "Peer relay is busy; waiting to retry the same source.", messages.ErrorPeerRelayBusy)
			}
		})
		wrapped = imagetransfer.ArchiveRelay(observed)
	}
	return h.transferSvc().CopyModelPathWithRelay(ctx, req, wrapped)
}

func (h *Hub) keepModelSourceAccount(req proto.ModelSyncCopyRequest, err error, message string) {
	h.transferSvc().KeepModelSourceAccount(req, err, message)
}

func (h *Hub) ProbeModelPath(ctx context.Context, req proto.ModelSyncCopyRequest) error {
	return h.transferSvc().ProbeModelPath(ctx, req)
}

func (h *Hub) StopModelSync(ctx context.Context, nodeUUID, key, transferID string) error {
	return h.transferSvc().StopModelSync(ctx, nodeUUID, key, transferID)
}

func mapTransferErrRow(row *imagetransfer.ImageNode, err error) (*store.ImageNode, error) {
	if errors.Is(err, imagetransfer.ErrSessionsStopped) {
		err = errSessionsStopped
	}
	if errors.Is(err, imagetransfer.ErrNotFound) {
		err = store.ErrNotFound
	}
	return testToStoreImageNode(row), err
}

type hubTestTransferTransport struct{ *Hub }

func (t hubTestTransferTransport) AwaitReconnecting(ctx context.Context, nodeUUID string) error {
	err := t.Hub.AwaitReconnecting(ctx, nodeUUID)
	if errors.Is(err, ErrSessionsStopped) {
		return imagetransfer.ErrSessionsStopped
	}
	return err
}

func (t hubTestTransferTransport) ArchiveRelayFor(sourceUUID, targetUUID, kind, transferID string, onBusy func()) imagetransfer.ArchiveRelay {
	relay := t.Hub.ObservedArchiveRelayFor(sourceUUID, targetUUID, kind, transferID, onBusy)
	if relay == nil {
		return nil
	}
	return imagetransfer.ArchiveRelay(relay)
}

type hubTestTransferStore struct{ h *Hub }

func (s hubTestTransferStore) GetImage(id uint) (imagetransfer.Image, error) {
	img, err := s.h.store.GetImage(id)
	if err != nil {
		return imagetransfer.Image{}, testMapStoreErr(err)
	}
	return imagetransfer.Image{ID: img.ID, ImageRef: img.ImageRef}, nil
}

func (s hubTestTransferStore) NodeByUUID(uuid string) (imagetransfer.Node, error) {
	n, err := s.h.store.NodeByUUID(uuid)
	if err != nil {
		return imagetransfer.Node{}, testMapStoreErr(err)
	}
	return imagetransfer.Node{ID: n.ID, UUID: n.UUID, DisplayName: n.DisplayName()}, nil
}

func (s hubTestTransferStore) NodeByID(id uint) (imagetransfer.Node, error) {
	n, err := s.h.store.NodeByID(id)
	if err != nil {
		return imagetransfer.Node{}, testMapStoreErr(err)
	}
	return imagetransfer.Node{ID: n.ID, UUID: n.UUID, DisplayName: n.DisplayName()}, nil
}

func (s hubTestTransferStore) ImageNode(imageID, nodeID uint) (*imagetransfer.ImageNode, error) {
	row, err := s.h.store.ImageNode(imageID, nodeID)
	if err != nil {
		return nil, testMapStoreErr(err)
	}
	return testFromStoreImageNode(row), nil
}

func (s hubTestTransferStore) ImageNodesForImage(imageID uint) ([]imagetransfer.ImageNode, error) {
	rows, err := s.h.store.ImageNodesForImage(imageID)
	return testFromStoreImageNodes(rows), testMapStoreErr(err)
}

func (s hubTestTransferStore) SyncingImageNodes() ([]imagetransfer.ImageNode, error) {
	rows, err := s.h.store.SyncingImageNodes()
	return testFromStoreImageNodes(rows), testMapStoreErr(err)
}

func (s hubTestTransferStore) DirectImageTransfersForNode(nodeID uint) ([]imagetransfer.ImageNode, error) {
	rows, err := s.h.store.DirectImageTransfersForNode(nodeID)
	return testFromStoreImageNodes(rows), testMapStoreErr(err)
}

func (s hubTestTransferStore) TryStartImageTransfer(ctx context.Context, expected, next *imagetransfer.ImageNode) (*imagetransfer.ImageNode, bool, error) {
	row, started, err := s.h.store.TryStartImageTransfer(ctx, testToStoreImageNode(expected), testToStoreImageNode(next))
	return testFromStoreImageNode(row), started, testMapStoreErr(err)
}

func (s hubTestTransferStore) FinishImagePullIfUnchanged(ctx context.Context, expected *imagetransfer.ImageNode, message string) error {
	return testMapStoreErr(s.h.store.FinishImagePullIfUnchanged(ctx, testToStoreImageNode(expected), message))
}

func (s hubTestTransferStore) FailImageTransferIfActive(imageID, nodeID uint, transferID, message string) error {
	return testMapStoreErr(s.h.store.FailImageTransferIfActive(imageID, nodeID, transferID, message))
}

func (s hubTestTransferStore) FailImageSyncIfActiveCode(imageID, nodeID uint, transferID, message, code string) error {
	return testMapStoreErr(s.h.store.FailImageSyncIfActiveCode(imageID, nodeID, transferID, message, code))
}

func (s hubTestTransferStore) FailImageNodeIfUnchanged(imageID, nodeID uint, transferID string, updatedAt time.Time, message string) (bool, error) {
	ok, err := s.h.store.FailImageNodeIfUnchanged(imageID, nodeID, transferID, updatedAt, message)
	return ok, testMapStoreErr(err)
}

func (s hubTestTransferStore) CancelImageNodeTransferIfActive(imageID, nodeID uint, transferID, message, code string) (bool, error) {
	ok, err := s.h.store.CancelImageNodeTransferIfActive(imageID, nodeID, transferID, message, code)
	return ok, testMapStoreErr(err)
}

func (s hubTestTransferStore) MarkImageSyncWaiting(imageID, nodeID uint, transferID, message, code string) (bool, error) {
	ok, err := s.h.store.MarkImageSyncWaiting(imageID, nodeID, transferID, message, code)
	return ok, testMapStoreErr(err)
}

func (s hubTestTransferStore) RestartImageSyncIfActive(imageID, nodeID uint, oldTransferID, newTransferID string, sourceNodeID uint, sizeBytes, rateLimitKiB int64) (bool, error) {
	ok, err := s.h.store.RestartImageSyncIfActive(imageID, nodeID, oldTransferID, newTransferID, sourceNodeID, sizeBytes, rateLimitKiB)
	return ok, testMapStoreErr(err)
}

func (s hubTestTransferStore) KeepImageSourceAccount(imageID, nodeID uint, transferID, message, code string) error {
	return testMapStoreErr(s.h.store.KeepImageSourceAccount(imageID, nodeID, transferID, message, code))
}

func (s hubTestTransferStore) RecordImageTransferBytes(imageID, nodeID uint, transferID string, bytes int64) (bool, error) {
	ok, err := s.h.store.RecordImageTransferBytes(imageID, nodeID, transferID, bytes)
	return ok, testMapStoreErr(err)
}

func (s hubTestTransferStore) UpdateImageSyncProgressIfActive(imageID, nodeID uint, transferID string, sizeBytes, transferredBytes, rateBPS int64) (bool, error) {
	ok, err := s.h.store.UpdateImageSyncProgressIfActive(imageID, nodeID, transferID, sizeBytes, transferredBytes, rateBPS)
	return ok, testMapStoreErr(err)
}

func (s hubTestTransferStore) ApplyImageNodeStatus(imageID, nodeID uint, status proto.ImageNodeStatus) error {
	return testMapStoreErr(s.h.store.ApplyImageNodeStatus(imageID, nodeID, status))
}

func (s hubTestTransferStore) UpsertImageNode(row *imagetransfer.ImageNode) (*imagetransfer.ImageNode, error) {
	out, err := s.h.store.UpsertImageNode(testToStoreImageNode(row))
	return testFromStoreImageNode(out), testMapStoreErr(err)
}

func (s hubTestTransferStore) MarkImageNodeAbsent(imageID, nodeID uint, message string) error {
	return testMapStoreErr(s.h.store.MarkImageNodeAbsent(imageID, nodeID, message))
}

func (s hubTestTransferStore) MarkModelSyncWaiting(key, transferID, message, code string) error {
	file, err := s.h.store.ResolveModelFileKey(key)
	if err != nil {
		return testMapStoreErr(err)
	}
	_, err = s.h.store.MarkModelSyncWaiting(store.FileRef{ModelID: file.ModelID, StorageID: file.StorageID, NodeID: file.NodeID}, transferID, message, code)
	return testMapStoreErr(err)
}

func (s hubTestTransferStore) KeepModelSourceAccount(key, transferID, message, code string) error {
	return testMapStoreErr(s.h.store.KeepModelSourceAccount(key, transferID, message, code))
}

func (s hubTestTransferStore) PullCandidates(imageRef string, nodeID uint, copies []string) ([]proto.ImagePullCandidate, error) {
	node, err := s.h.store.NodeByID(nodeID)
	if err != nil {
		return nil, testMapStoreErr(err)
	}
	if len(copies) == 0 {
		copies = s.h.store.ImageCopies(imageRef, nil)
	}
	return planning.PullCandidatesFor(s.h.store, s.h.nodeResolver(), node, imageRef, copies)
}

func (s hubTestTransferStore) StoragePath(source, target imagetransfer.Node) (netplan.StoragePath, error) {
	path, err := s.h.networks.StoragePath(source.ID, target.ID)
	if errors.Is(err, netplan.ErrNoStoragePath) {
		return path, messages.NoStoragePath(source.DisplayName, target.DisplayName)
	}
	return path, err
}

func (s hubTestTransferStore) PeerRelayAllowed(sourceID, targetID uint) bool {
	source, err := s.h.store.NodeByID(sourceID)
	if err != nil {
		return false
	}
	target, err := s.h.store.NodeByID(targetID)
	if err != nil {
		return false
	}
	return network.PeerRelayAllowed(source, target)
}

func (s hubTestTransferStore) ControlPlaneNetwork() (proto.NetworkConfig, error) {
	return planning.ControlPlaneNetwork(s.h.store)
}

func testMapStoreErr(err error) error {
	if errors.Is(err, store.ErrNotFound) {
		return imagetransfer.ErrNotFound
	}
	return err
}

func testFromStoreImageNode(r *store.ImageNode) *imagetransfer.ImageNode {
	if r == nil {
		return nil
	}
	return &imagetransfer.ImageNode{
		RuntimeSizeBytes: r.RuntimeSizeBytes, ID: r.ID, ImageVersionID: r.ImageVersionID, ImageID: r.ImageID,
		NodeID: r.NodeID, State: r.State, SizeBytes: r.SizeBytes, TransferredBytes: r.TransferredBytes,
		RateBPS: r.RateBPS, RateLimitKiB: r.RateLimitKiB, LastRateLimitKiB: r.LastRateLimitKiB,
		TransferID: r.TransferID, LastTransferID: r.LastTransferID, TransferErrorCode: r.TransferErrorCode,
		SourceNodeID: r.SourceNodeID, Source: r.Source, Message: r.Message, ImageDigestID: r.ImageDigestID,
		CreatedAt: r.CreatedAt, UpdatedAt: r.UpdatedAt,
	}
}

func testFromStoreImageNodes(rows []store.ImageNode) []imagetransfer.ImageNode {
	out := make([]imagetransfer.ImageNode, len(rows))
	for i := range rows {
		out[i] = *testFromStoreImageNode(&rows[i])
	}
	return out
}

func testToStoreImageNode(r *imagetransfer.ImageNode) *store.ImageNode {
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

var _ json.RawMessage

func mustJSON(t interface {
	Helper()
	Fatal(...any)
}, value any) json.RawMessage {
	t.Helper()
	b, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return b
}
