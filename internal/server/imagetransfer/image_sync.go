package imagetransfer

import (
	"context"
	"errors"
	"strings"
	"sync"
	"time"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/auth"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/netplan"
)

const (
	imageArchiveMaxBytes      int64 = 500 << 30
	imageSyncProgressInterval       = time.Second
)

// imageSyncProgressLimiter bounds progress writes to once per second. Callers
// force the final observation before a terminal update.
type imageSyncProgressLimiter struct {
	mu          sync.Mutex
	seen        bool
	lastElapsed time.Duration
}

func (l *imageSyncProgressLimiter) allow(elapsed time.Duration, force bool) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if !force && l.seen && elapsed-l.lastElapsed < imageSyncProgressInterval {
		return false
	}
	l.seen = true
	l.lastElapsed = elapsed
	return true
}

// SyncImage starts a direct source-to-target image transfer. A source is
// mandatory; a relay preserves the selected source and target nodes.
func (s *Service) SyncImage(ctx context.Context, imageID uint, targetNodeUUID string) (*ImageNode, error) {
	return nil, errors.New("source node is required for direct image sync")
}

// SyncImageFrom starts the same relay while honoring the source node selected
// for this deployment.
func (s *Service) SyncImageFrom(ctx context.Context, imageID uint, targetNodeUUID, sourceNodeUUID string) (*ImageNode, error) {
	return s.SyncImageFromRate(ctx, imageID, targetNodeUUID, sourceNodeUUID, 0)
}

func (s *Service) SyncImageFromRate(ctx context.Context, imageID uint, targetNodeUUID, sourceNodeUUID string, rateLimitKiB int64) (*ImageNode, error) {
	return s.syncImageDirect(ctx, imageID, targetNodeUUID, sourceNodeUUID, rateLimitKiB, false)
}

// SyncImageDirectFrom is SyncImageFromRate without the relay: the source
// connects to the target or the copy fails. A launch copies this way, because
// its replica pulls the image when the copy fails, and a relay through the
// management server would keep it waiting on the slowest path there is.
func (s *Service) SyncImageDirectFrom(ctx context.Context, imageID uint, targetNodeUUID, sourceNodeUUID string, rateLimitKiB int64) (*ImageNode, error) {
	return s.startImageSync(ctx, imageID, targetNodeUUID, sourceNodeUUID, rateLimitKiB, false, false)
}

func (s *Service) syncImageDirect(ctx context.Context, imageID uint, targetNodeUUID, requestedSourceNodeUUID string, rateLimitKiB int64, force bool) (*ImageNode, error) {
	return s.startImageSync(ctx, imageID, targetNodeUUID, requestedSourceNodeUUID, rateLimitKiB, force, true)
}

func (s *Service) startImageSync(ctx context.Context, imageID uint, targetNodeUUID, requestedSourceNodeUUID string, rateLimitKiB int64, force, relay bool) (*ImageNode, error) {
	epoch, done, ok := s.transport.BeginSessionWork()
	if !ok {
		return nil, ErrSessionsStopped
	}
	defer done()
	requestedSourceNodeUUID = strings.TrimSpace(requestedSourceNodeUUID)
	if requestedSourceNodeUUID == "" {
		return nil, errors.New("source node is required for direct image sync")
	}
	if rateLimitKiB < 0 {
		return nil, errors.New("image sync rate limit must be non-negative")
	}
	image, err := s.store.GetImage(imageID)
	if err != nil {
		return nil, err
	}
	target, err := s.store.NodeByUUID(targetNodeUUID)
	if err != nil {
		return nil, err
	}
	if !s.transport.Online(target.UUID) {
		return nil, errors.New("target node is offline")
	}
	// orphan is a copy whose driver is gone, which this start takes over.
	var orphan *ImageNode
	if existing, err := s.store.ImageNode(image.ID, target.ID); err == nil {
		if existing.State == ImageStatePresent && !force {
			return existing, nil
		}
		if existing.State == ImageStateSyncing && existing.Source == "peer" && !s.ownsImageSync(existing.TransferID) {
			// Nothing here drives this copy, so its driver is gone: settle
			// what it left on the nodes, then start it again below.
			if repaired := s.repairOrphanImageSync(ctx, image, target, existing); repaired != nil {
				return repaired, nil
			}
			orphan = existing
		} else if existing.State == ImageStateSyncing && !force && !(existing.TransferErrorCode == messages.ErrorPeerRelayBusy && !s.ownsImageSync(existing.TransferID)) {
			s.watchDirectImageTransfer(image.ID, target.ID)
			sourceNode, sourceErr := s.store.NodeByID(existing.SourceNodeID)
			if sourceErr != nil || sourceNode.UUID != requestedSourceNodeUUID {
				return nil, errors.New("target is already syncing this image from a different source node")
			}
			return existing, nil
		}
		if existing.State == ImageStateSyncing && force && s.ownsImageSync(existing.TransferID) {
			s.watchDirectImageTransfer(image.ID, target.ID)
			return existing, nil
		}
	}
	var source *ImageNode
	rows, err := s.store.ImageNodesForImage(image.ID)
	if err != nil {
		return nil, err
	}
	for i := range rows {
		if rows[i].NodeID == target.ID || rows[i].State != ImageStatePresent {
			continue
		}
		node, nodeErr := s.store.NodeByID(rows[i].NodeID)
		if nodeErr == nil && s.transport.Online(node.UUID) && node.UUID == requestedSourceNodeUUID {
			source = &rows[i]
			break
		}
	}
	if source == nil {
		if orphan != nil {
			if code := s.interruptedImageSyncCode(orphan); code != "" {
				_ = s.store.FailImageSyncIfActiveCode(image.ID, target.ID, orphan.TransferID, imageTakeoverFailed, code)
			} else {
				_ = s.store.FailImageSyncIfActiveCode(image.ID, target.ID, orphan.TransferID, "selected source node no longer has this image", messages.ErrorPeerSourceUnavailable)
			}
		}
		return nil, errors.New("selected source node is offline or no longer has this image")
	}
	sourceNode, err := s.store.NodeByID(source.NodeID)
	if err != nil {
		return nil, err
	}
	if sourceNode.ID == target.ID {
		return nil, errors.New("source and target nodes must be different")
	}
	if !s.transport.Online(sourceNode.UUID) {
		return nil, errors.New("selected source node is offline")
	}
	transferID := auth.NewUUID()
	sizeBytes := source.SizeBytes
	copyCtx, cancel := context.WithCancel(epoch)
	s.syncMu.Lock()
	if s.syncOwners == nil {
		s.syncOwners = make(map[string]context.CancelFunc)
	}
	s.syncOwners[transferID] = cancel
	s.syncMu.Unlock()
	release := func() {
		s.syncMu.Lock()
		delete(s.syncOwners, transferID)
		s.syncMu.Unlock()
		cancel()
	}
	var targetRow *ImageNode
	for {
		if err := ctx.Err(); err != nil {
			release()
			return nil, err
		}
		current, err := s.store.ImageNode(image.ID, target.ID)
		if err != nil && !errors.Is(err, ErrNotFound) {
			release()
			return nil, err
		}
		if errors.Is(err, ErrNotFound) {
			current = nil
		}
		if current != nil && s.reuseImageSync(current, force) {
			release()
			return current, nil
		}
		var started bool
		targetRow, started, err = s.store.TryStartImageTransfer(ctx, current, &ImageNode{
			ImageID: image.ID, NodeID: target.ID, State: ImageStateSyncing, SizeBytes: sizeBytes,
			TransferID: transferID, SourceNodeID: source.NodeID, Source: "peer", RateLimitKiB: rateLimitKiB,
			Message: "starting direct peer sync",
		})
		if err != nil {
			release()
			return nil, err
		}
		if started {
			break
		}
	}
	current, err := s.store.ImageNode(image.ID, target.ID)
	if err != nil || current.TransferID != transferID || current.State != ImageStateSyncing {
		release()
		return current, err
	}
	s.watchDirectImageTransfer(image.ID, target.ID)
	confirmationWait := s.getConfirmWait()
	orphanID := ""
	if orphan != nil {
		orphanID = orphan.TransferID
	}
	s.transport.TrackSessionWork(func() {
		s.runDirectImageSync(copyCtx, image, target, sourceNode, target.ID, transferID, orphanID, sizeBytes, rateLimitKiB, confirmationWait, relay)
	})
	return targetRow, nil
}

// reuseImageSync preserves peer recovery while respecting another acquisition
// source's live attempt. Force is never permission to steal a fresh local load
// or registry pull observed after source validation.
func (s *Service) reuseImageSync(row *ImageNode, force bool) bool {
	if row.Source != "peer" {
		return s.imageRowActive(row) && !(force && row.State == ImageStatePresent)
	}
	if row.State == ImageStatePresent {
		return !force
	}
	if row.State != ImageStateSyncing && row.State != ImageStatePulling {
		return false
	}
	return s.ownsImageSync(row.TransferID)
}

// RetryImageSync resets a failed transfer and starts it again. Docker save is
// not seekable, so retries always restart from byte zero.
func (s *Service) RetryImageSync(ctx context.Context, imageID uint, targetNodeUUID string) (*ImageNode, error) {
	_, done, ok := s.transport.BeginSessionWork()
	if !ok {
		return nil, ErrSessionsStopped
	}
	defer done()
	image, err := s.store.GetImage(imageID)
	if err != nil {
		return nil, err
	}
	target, err := s.store.NodeByUUID(targetNodeUUID)
	if err != nil {
		return nil, err
	}
	row, err := s.store.ImageNode(image.ID, target.ID)
	if err != nil {
		return nil, err
	}
	if row.SourceNodeID == 0 {
		return nil, errors.New("failed image sync has no source node to retry")
	}
	source, err := s.store.NodeByID(row.SourceNodeID)
	if err != nil {
		return nil, err
	}
	return s.syncImageDirect(ctx, imageID, targetNodeUUID, source.UUID, row.LastRateLimitKiB, true)
}

func (s *Service) imageCopyRequest(image Image, source, target Node, path netplan.StoragePath, transferID string, sizeBytes, rateLimitKiB int64, relay bool) proto.ImageSyncCopyRequest {
	return proto.ImageSyncCopyRequest{
		TransferID: transferID, ImageRef: image.ImageRef, SourceNodeUUID: source.UUID, TargetNodeUUID: target.UUID,
		SourceIP: path.SourceIP, TargetIP: path.TargetIP, ExpectedBytes: sizeBytes, RateLimitKBs: int(rateLimitKiB),
		AllowRelay: relay && s.store.PeerRelayAllowed(source.ID, target.ID),
	}
}

func (s *Service) runDirectImageSync(ctx context.Context, image Image, target, source Node, nodeID uint, transferID, orphanID string, sizeBytes, rateLimitKiB int64, confirmationWait time.Duration, relay bool) {
	defer func() {
		s.syncMu.Lock()
		cancel := s.syncOwners[transferID]
		delete(s.syncOwners, transferID)
		s.syncMu.Unlock()
		if cancel != nil {
			cancel()
		}
	}()
	var result proto.ImageSyncCopyResult
	for {
		path, err := s.store.StoragePath(source, target)
		if err != nil {
			_ = s.store.FailImageSyncIfActiveCode(image.ID, nodeID, transferID, err.Error(), messages.PeerTransferFailureCode(err))
			return
		}
		result, err = s.copyImagePath(ctx, s.imageCopyRequest(image, source, target, path, transferID, sizeBytes, rateLimitKiB, relay), func() {
			_, _ = s.store.MarkImageSyncWaiting(image.ID, nodeID, transferID, messages.PeerRelayBusy().Error(), messages.ErrorPeerRelayBusy)
		})
		if !errors.Is(err, messages.ErrPeerRelayBusy) {
			if err != nil && ctx.Err() != nil {
				return
			}
			if err != nil {
				s.failOwnedImageSync(image.ID, nodeID, transferID, err.Error(), messages.PeerTransferFailureCode(err))
				s.keepImageSourceAccount(image.ID, nodeID, transferID, err)
				return
			}
			break
		}
		timer := time.NewTimer(2 * time.Second)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
		freshSource, e := s.store.NodeByID(source.ID)
		if e != nil {
			_ = s.store.FailImageSyncIfActiveCode(image.ID, nodeID, transferID, "selected source is unavailable", messages.ErrorPeerSourceUnavailable)
			return
		}
		freshTarget, e := s.store.NodeByID(target.ID)
		sourceRow, rowErr := s.store.ImageNode(image.ID, source.ID)
		if rowErr != nil || sourceRow.State != ImageStatePresent || !s.transport.Online(freshSource.UUID) {
			_ = s.store.FailImageSyncIfActiveCode(image.ID, nodeID, transferID, "selected source is no longer available", messages.ErrorPeerSourceUnavailable)
			return
		}
		if e != nil || !s.transport.Online(freshTarget.UUID) {
			offline := messages.PeerTargetOffline()
			_ = s.store.FailImageSyncIfActiveCode(image.ID, nodeID, transferID, offline.Error(), offline.Code())
			return
		}
		source, target = freshSource, freshTarget
		nextID := auth.NewUUID()
		s.syncMu.Lock()
		cancel := s.syncOwners[transferID]
		if cancel == nil || ctx.Err() != nil {
			s.syncMu.Unlock()
			return
		}
		changed, e := s.store.RestartImageSyncIfActive(image.ID, nodeID, transferID, nextID, source.ID, sizeBytes, rateLimitKiB)
		if changed {
			delete(s.syncOwners, transferID)
			s.syncOwners[nextID] = cancel
			transferID = nextID
		}
		s.syncMu.Unlock()
		if e != nil || !changed {
			return
		}
		s.watchDirectImageTransfer(image.ID, nodeID)
	}
	if result.InProgress && orphanID != "" && result.TransferID == orphanID {
		adopted, ok := s.adoptImageReceiver(ctx, image.ID, nodeID, transferID, orphanID, source.ID, sizeBytes, rateLimitKiB)
		if !ok {
			return
		}
		transferID = adopted
		s.awaitAdoptedImageReceiver(ctx, image, target, transferID, confirmationWait)
		return
	}
	s.finishDirectImageSync(ctx, image.ID, nodeID, transferID, result, confirmationWait)
}

func (s *Service) adoptImageReceiver(ctx context.Context, imageID, nodeID uint, transferID, receiverID string, sourceID uint, sizeBytes, rateLimitKiB int64) (string, bool) {
	s.syncMu.Lock()
	cancel := s.syncOwners[transferID]
	if cancel == nil || ctx.Err() != nil {
		s.syncMu.Unlock()
		return transferID, false
	}
	changed, err := s.store.RestartImageSyncIfActive(imageID, nodeID, transferID, receiverID, sourceID, sizeBytes, rateLimitKiB)
	if changed {
		delete(s.syncOwners, transferID)
		s.syncOwners[receiverID] = cancel
	}
	s.syncMu.Unlock()
	if err != nil || !changed {
		return transferID, false
	}
	s.log.Info("adopted the target's running receiver of this image copy", "image_id", imageID, "node_id", nodeID, "transfer", receiverID, "replaced", transferID)
	s.watchDirectImageTransfer(imageID, nodeID)
	return receiverID, true
}

func (s *Service) failOwnedImageSync(imageID, nodeID uint, transferID, message, code string) {
	s.syncMu.Lock()
	defer s.syncMu.Unlock()
	if s.syncOwners[transferID] == nil {
		return
	}
	_ = s.store.FailImageSyncIfActiveCode(imageID, nodeID, transferID, message, code)
}

func (s *Service) keepImageSourceAccount(imageID, nodeID uint, transferID string, err error) {
	if code := messages.PeerSourceRefusalCode(err); code != "" {
		_ = s.store.KeepImageSourceAccount(imageID, nodeID, transferID, err.Error(), code)
	}
}

func (s *Service) finishDirectImageSync(ctx context.Context, imageID, nodeID uint, transferID string, result proto.ImageSyncCopyResult, confirmationWait time.Duration) {
	if result.InProgress {
		if result.TransferID != transferID {
			_ = s.store.FailImageSyncIfActiveCode(imageID, nodeID, transferID, "target node already has an active transfer for this image; retry after it finishes", messages.ErrorPeerTargetBusy)
		}
		return
	}
	s.log.Info("peer image archive transferred", "transfer_id", transferID, "transport", result.Transport)
	if result.Bytes > imageArchiveMaxBytes {
		_ = s.store.FailImageSyncIfActiveCode(imageID, nodeID, transferID, "image archive exceeded 500 GiB transfer limit", messages.ErrorPeerArchiveTooLarge)
		return
	}
	_, _ = s.store.RecordImageTransferBytes(imageID, nodeID, transferID, result.Bytes)
	s.awaitImageConfirmation(ctx, imageID, nodeID, transferID, "image archive transferred, but target did not confirm completion", confirmationWait)
}

// trackImageTransfer runs one server-relayed transfer in the background and
// owns the whole ledger state machine around it.
func (s *Service) trackImageTransfer(ctx context.Context, imageID, nodeID uint, transferID string, sizeBytes int64, copyFn func(context.Context, func(int64)) (int64, error)) {
	epoch, done, ok := s.transport.BeginSessionWork()
	if !ok {
		return
	}
	defer done()
	if ctx == nil {
		ctx = context.Background()
	}
	copyCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	stopEpoch := context.AfterFunc(epoch, cancel)
	confirmationWait := s.getConfirmWait()
	s.transport.TrackSessionWork(func() {
		defer cancel()
		defer stopEpoch()
		started := s.now()
		var progressLimiter imageSyncProgressLimiter
		persistProgress := func(done int64, force bool) {
			elapsed := s.now().Sub(started)
			if !progressLimiter.allow(elapsed, force) {
				return
			}
			seconds := elapsed.Seconds()
			var rate int64
			if seconds > 0 && !force {
				rate = int64(float64(done) / seconds)
			}
			_, _ = s.store.UpdateImageSyncProgressIfActive(imageID, nodeID, transferID, sizeBytes, done, rate)
		}
		bytes, copyErr := copyFn(copyCtx, func(done int64) {
			persistProgress(done, sizeBytes > 0 && done >= sizeBytes)
		})
		if copyErr != nil {
			persistProgress(bytes, true)
			_ = s.store.FailImageSyncIfActiveCode(imageID, nodeID, transferID, copyErr.Error(), messages.PeerTransferFailureCode(copyErr))
			s.keepImageSourceAccount(imageID, nodeID, transferID, copyErr)
			return
		}
		_, _ = s.store.RecordImageTransferBytes(imageID, nodeID, transferID, bytes)
		s.awaitImageConfirmation(copyCtx, imageID, nodeID, transferID, "image archive transferred, but target docker load did not confirm completion", confirmationWait)
	})
}

func (s *Service) awaitImageConfirmation(ctx context.Context, imageID, nodeID uint, transferID, message string, wait time.Duration) {
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return
	case <-timer.C:
		_ = s.store.FailImageSyncIfActiveCode(imageID, nodeID, transferID, message, messages.ErrorPeerTargetUnconfirmed)
	}
}
