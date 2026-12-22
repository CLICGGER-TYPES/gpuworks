package imagetransfer

import (
	"context"
	"time"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/imagecatalog/archive"
	"gpuworks.ai/gpuworks/internal/server/messages"
)

// watchDirectImageTransfer abandons a node-side transfer that stopped
// reporting, so the row becomes retryable instead of frozen.
func (s *Service) watchDirectImageTransfer(imageID, nodeID uint) {
	ctx, done, ok := s.transport.BeginSessionWork()
	if !ok {
		return
	}
	defer done()
	checkEvery, silentAfter := s.stallTimings()
	initial, err := s.store.ImageNode(imageID, nodeID)
	if err != nil || initial.State != ImageStateSyncing {
		return
	}
	key, transferID := [2]uint{imageID, nodeID}, initial.TransferID
	s.watchMu.Lock()
	if _, exists := s.watches[key][transferID]; exists {
		s.watchMu.Unlock()
		return
	}
	if s.watches == nil {
		s.watches = make(map[[2]uint]map[string]struct{})
	}
	if s.watches[key] == nil {
		s.watches[key] = make(map[string]struct{})
	}
	s.watches[key][transferID] = struct{}{}
	s.watchMu.Unlock()
	s.log.Info("watching image transfer progress", "image_id", imageID, "node_id", nodeID, "transfer", transferID)
	s.transport.TrackSessionWork(func() {
		defer func() {
			s.watchMu.Lock()
			delete(s.watches[key], transferID)
			if len(s.watches[key]) == 0 {
				delete(s.watches, key)
			}
			s.watchMu.Unlock()
		}()
		ticker := time.NewTicker(checkEvery)
		defer ticker.Stop()
		lastBytes, lastMoved := initial.TransferredBytes, s.now()
		var orphan imageOrphanWatch
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
			row, err := s.store.ImageNode(imageID, nodeID)
			if err != nil {
				return
			}
			if row.State != ImageStateSyncing || row.TransferID != transferID {
				return // finished, or something else already moved it on
			}
			if orphan.check(ctx, s, row) {
				continue
			}
			if row.TransferredBytes != lastBytes {
				lastBytes, lastMoved = row.TransferredBytes, s.now()
			}
			downloadFrozen := row.Source == archive.FetchSourceURL && row.SizeBytes > 0 &&
				row.TransferredBytes < row.SizeBytes && s.now().Sub(lastMoved) >= silentAfter
			if !downloadFrozen && ((row.TransferErrorCode == messages.ErrorPeerRelayBusy && s.ownsImageSync(transferID)) || time.Since(row.UpdatedAt) < silentAfter) {
				continue
			}
			s.abandonDirectImageTransfer(ctx, imageID, nodeID, row)
		}
	})
}

// imageRowActive reports whether a row still describes work that is plausibly
// in progress.
func (s *Service) imageRowActive(row *ImageNode) bool {
	_, silentAfter := s.stallTimings()
	switch row.State {
	case ImageStatePresent:
		return true
	case ImageStatePulling, ImageStateSyncing:
		return time.Since(row.UpdatedAt) < silentAfter
	default:
		return false
	}
}

func (s *Service) abandonDirectImageTransfer(ctx context.Context, imageID, nodeID uint, row *ImageNode) {
	// Existence by tag cannot confirm the identity selected for a namespace copy.
	if image, err := s.store.GetImage(imageID); err == nil && row.Source != proto.RuntimeImageCopySource {
		if node, nodeErr := s.store.NodeByID(nodeID); nodeErr == nil && s.transport.Online(node.UUID) {
			askCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
			defer cancel()
			if exists, existsErr := s.ImageExists(askCtx, image.ImageRef, node.UUID); existsErr == nil && exists {
				_ = s.store.ApplyImageNodeStatus(imageID, nodeID, proto.ImageNodeStatus{
					ImageRef: image.ImageRef, State: ImageStatePresent, TransferID: row.TransferID,
					SizeBytes: row.SizeBytes, TransferredBytes: row.SizeBytes,
					Message: "the image was found on the node after this transfer stopped reporting",
				})
				return
			}
		}
	}
	if ctx.Err() != nil {
		return
	}
	message := "this transfer stopped reporting progress, so it was cancelled (agent restart, lost connection, or a runtime that never returned). Retry it."
	if row.Source == proto.ArchiveSourceLocal {
		message = proto.ArchiveLoadStalled
	}
	changed, err := s.store.FailImageNodeIfUnchanged(imageID, nodeID, row.TransferID, row.UpdatedAt, message)
	if err != nil || !changed {
		return
	}
	s.log.Warn("image transfer stopped reporting progress; cancelling attempt", "image_id", imageID, "node_id", nodeID, "source_node_id", row.SourceNodeID, "transfer", row.TransferID, "transferred_bytes", row.TransferredBytes, "last_progress", row.UpdatedAt)
	image, imageErr := s.store.GetImage(imageID)
	node, nodeErr := s.store.NodeByID(nodeID)
	if imageErr == nil && nodeErr == nil {
		s.stopImageTransfer(ctx, image, node, row)
	}
}

// RestoreImageTransferWatches gives every transfer in flight its watcher back
// when sessions start.
func (s *Service) RestoreImageTransferWatches() {
	if s.store == nil {
		return
	}
	_, done, ok := s.transport.BeginSessionWork()
	if !ok {
		return
	}
	s.transport.TrackSessionWork(func() {
		defer done()
		rows, err := s.store.SyncingImageNodes()
		if err != nil {
			s.log.Warn("image transfers in flight could not be listed; they are not watched", "err", err)
			return
		}
		for _, row := range rows {
			s.watchDirectImageTransfer(row.ImageID, row.NodeID)
		}
	})
}

// WatchImageTransfer restores monitoring for a persisted transfer after a
// server restart. Repeated reconciles share one watcher for the same attempt.
func (s *Service) WatchImageTransfer(imageID, nodeID uint) {
	ctx, done, ok := s.transport.BeginSessionWork()
	if !ok {
		return
	}
	defer done()
	row, err := s.store.ImageNode(imageID, nodeID)
	if err == nil && row.State == ImageStateSyncing && row.TransferErrorCode == messages.ErrorPeerRelayBusy && !s.ownsImageSync(row.TransferID) {
		source, e := s.store.NodeByID(row.SourceNodeID)
		target, te := s.store.NodeByID(nodeID)
		if e == nil && te == nil {
			_, _ = s.syncImageDirect(ctx, imageID, target.UUID, source.UUID, row.RateLimitKiB, false)
		}
	}
	s.watchDirectImageTransfer(imageID, nodeID)
}

func (s *Service) ownsImageSync(id string) bool {
	s.syncMu.Lock()
	defer s.syncMu.Unlock()
	return s.syncOwners[id] != nil
}
