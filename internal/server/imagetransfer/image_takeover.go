package imagetransfer

import (
	"context"
	"time"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/messages"
)

// imageTakeoverFailed is the English fallback of PEER_TRANSFER_INTERRUPTED.
const imageTakeoverFailed = "the server that coordinated this copy stopped before it finished, and the source node is not available to copy it again; retry it"

// imageTakeoverRetriesFailed ends a copy whose driver is gone and whose
// source is connected, but whose takeover kept failing for the whole grace.
const imageTakeoverRetriesFailed = "the server that coordinated this copy stopped before it finished, and the copy could not be started again from its source; retry it"

// imageAdoptedStalled is the English fallback of PEER_TRANSFER_INTERRUPTED on
// an adopted attempt that stopped receiving.
const imageAdoptedStalled = "the server that coordinated this copy stopped before it finished; the target kept receiving for a while, then stopped without a verdict; retry it"

// ResumeDirectImageTransfers re-coordinates persisted syncing rows whenever a
// source or target reconnects.
func (s *Service) ResumeDirectImageTransfers(nodeUUID string) {
	ctx, done, ok := s.transport.BeginSessionWork()
	if !ok {
		return
	}
	defer done()
	node, err := s.store.NodeByUUID(nodeUUID)
	if err != nil {
		return
	}
	rows, err := s.store.DirectImageTransfersForNode(node.ID)
	if err != nil {
		return
	}
	for i := range rows {
		row := &rows[i]
		if s.ownsImageSync(row.TransferID) {
			continue
		}
		target, targetErr := s.store.NodeByID(row.NodeID)
		if targetErr != nil || !s.transport.Online(target.UUID) {
			continue
		}
		source, sourceErr := s.store.NodeByID(row.SourceNodeID)
		if sourceErr != nil || !s.transport.Online(source.UUID) {
			s.watchDirectImageTransfer(row.ImageID, row.NodeID)
			continue
		}
		if err := s.takeOverImageSync(ctx, row); err != nil {
			s.watchDirectImageTransfer(row.ImageID, row.NodeID)
		}
	}
}

func (s *Service) takeOverImageSync(ctx context.Context, row *ImageNode) error {
	target, err := s.store.NodeByID(row.NodeID)
	if err != nil {
		return err
	}
	source, err := s.store.NodeByID(row.SourceNodeID)
	if err != nil {
		return err
	}
	s.log.Info("taking over a peer image copy that no running copy drives", "image_id", row.ImageID, "node_id", row.NodeID, "source_node_id", row.SourceNodeID, "transfer", row.TransferID)
	_, err = s.syncImageDirect(ctx, row.ImageID, target.UUID, source.UUID, row.RateLimitKiB, true)
	if err != nil {
		s.log.Warn("peer image copy could not be taken over", "image_id", row.ImageID, "node_id", row.NodeID, "transfer", row.TransferID, "err", err)
	}
	return err
}

func (s *Service) repairOrphanImageSync(ctx context.Context, image Image, target Node, row *ImageNode) *ImageNode {
	askCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	exists, err := s.ImageExists(askCtx, image.ImageRef, target.UUID)
	if err != nil || !exists {
		return nil
	}
	_ = s.store.ApplyImageNodeStatus(image.ID, target.ID, proto.ImageNodeStatus{
		ImageRef: image.ImageRef, State: ImageStatePresent, TransferID: row.TransferID,
		SizeBytes: row.SizeBytes, TransferredBytes: row.SizeBytes,
		Message: "the image was found on the node after the server that copied it stopped",
	})
	if current, err := s.store.ImageNode(image.ID, target.ID); err == nil && current.State == ImageStatePresent {
		return current
	}
	return nil
}

func (s *Service) interruptedImageSyncCode(row *ImageNode) string {
	if source, err := s.store.NodeByID(row.SourceNodeID); err == nil && s.transport.Online(source.UUID) {
		return ""
	}
	return messages.ErrorPeerTransferInterrupted
}

type imageOrphanWatch struct{ since time.Time }

func (w *imageOrphanWatch) check(ctx context.Context, s *Service, row *ImageNode) bool {
	if row.Source != "peer" || s.ownsImageSync(row.TransferID) {
		w.since = time.Time{}
		return false
	}
	target, err := s.store.NodeByID(row.NodeID)
	if err != nil || !s.transport.Online(target.UUID) {
		w.since = time.Time{}
		return false
	}
	now := s.now()
	if w.since.IsZero() {
		w.since = now
	}
	if source, err := s.store.NodeByID(row.SourceNodeID); err == nil && s.transport.Online(source.UUID) {
		if s.takeOverImageSync(ctx, row) == nil {
			return true
		}
	}
	if now.Sub(w.since) < s.getTakeoverGrace() {
		return true
	}
	if code := s.interruptedImageSyncCode(row); code != "" {
		if err := s.store.FailImageSyncIfActiveCode(row.ImageID, row.NodeID, row.TransferID, imageTakeoverFailed, code); err == nil {
			s.log.Warn("peer image copy without a coordinator failed after its source stayed away", "image_id", row.ImageID, "node_id", row.NodeID, "source_node_id", row.SourceNodeID, "transfer", row.TransferID)
		}
		return true
	}
	if err := s.store.FailImageSyncIfActiveCode(row.ImageID, row.NodeID, row.TransferID, imageTakeoverRetriesFailed, messages.ErrorPeerTakeoverFailed); err == nil {
		s.log.Warn("peer image copy without a coordinator failed: it could not be taken over within the grace", "image_id", row.ImageID, "node_id", row.NodeID, "source_node_id", row.SourceNodeID, "transfer", row.TransferID)
	}
	return true
}

func (s *Service) awaitAdoptedImageReceiver(ctx context.Context, image Image, target Node, transferID string, wait time.Duration) {
	row, err := s.store.ImageNode(image.ID, target.ID)
	if err != nil {
		return
	}
	last := row.TransferredBytes
	timer := time.NewTimer(wait)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		}
		row, err = s.store.ImageNode(image.ID, target.ID)
		if err != nil || row.State != ImageStateSyncing || row.TransferID != transferID {
			return // reported, or moved on by a cancel or another attempt
		}
		if row.TransferredBytes != last {
			last = row.TransferredBytes
			timer.Reset(wait)
			continue
		}
		break
	}
	s.log.Warn("adopted image receiver stopped receiving without a verdict", "image_id", image.ID, "node_id", target.ID, "transfer", transferID, "transferred_bytes", last)
	s.syncMu.Lock()
	owned := s.syncOwners[transferID] != nil
	if owned {
		_ = s.store.FailImageSyncIfActiveCode(image.ID, target.ID, transferID, imageAdoptedStalled, messages.ErrorPeerTransferInterrupted)
	}
	s.syncMu.Unlock()
	if owned {
		s.stopImageTransfer(context.WithoutCancel(ctx), image, target, row)
	}
}
