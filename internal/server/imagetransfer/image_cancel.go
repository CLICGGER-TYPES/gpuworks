package imagetransfer

import (
	"context"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/messages"
)

// CancelImageTransfer stops a node-side image transfer and fails the ledger
// row so the operator can retry it.
func (s *Service) CancelImageTransfer(ctx context.Context, imageID uint, targetNodeUUID string) (*ImageNode, error) {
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
	return s.cancelImageTransferRow(ctx, image, target, row, "the transfer was cancelled")
}

func (s *Service) cancelImageTransferRow(ctx context.Context, image Image, target Node, row *ImageNode, message string) (*ImageNode, error) {
	if row.State != ImageStatePulling && row.State != ImageStateSyncing {
		return row, nil // nothing is running; there is nothing to stop
	}
	s.syncMu.Lock()
	current, err := s.store.ImageNode(image.ID, target.ID)
	if err != nil {
		s.syncMu.Unlock()
		return nil, err
	}
	if current.TransferID != row.TransferID {
		s.syncMu.Unlock()
		return current, nil
	}
	if cancel := s.syncOwners[row.TransferID]; cancel != nil {
		cancel()
		delete(s.syncOwners, row.TransferID)
	}
	code := ""
	if row.Source == "peer" {
		code = messages.ErrorPeerTransferCanceled
	}
	_, failErr := s.store.CancelImageNodeTransferIfActive(image.ID, target.ID, row.TransferID, message, code)
	s.syncMu.Unlock()
	if failErr != nil {
		return nil, failErr
	}
	s.transport.CancelPeerTransfer(row.TransferID)
	s.stopImageTransfer(ctx, image, target, row)
	return s.store.ImageNode(image.ID, target.ID)
}

// stopImageTransfer addresses both ends of a peer copy by attempt id.
func (s *Service) stopImageTransfer(ctx context.Context, image Image, target Node, row *ImageNode) {
	if s.transport.Online(target.UUID) {
		method := proto.RPCImageCancel
		params := any(proto.ImageCancelParams{CanonicalRef: image.ImageRef, TransferID: row.TransferID})
		if row.Source == "peer" {
			method = proto.RPCImageSyncStop
			params = proto.ImageSyncStopParams{TransferID: row.TransferID}
		}
		_, callErr := s.transport.CallNode(ctx, target.UUID, method, params)
		if callErr != nil {
			s.log.Warn("image cancellation RPC failed",
				"image", image.ImageRef, "node", target.UUID, "err", callErr)
		}
	}
	if row.Source == "peer" && row.SourceNodeID != 0 && row.TransferID != "" {
		if source, err := s.store.NodeByID(row.SourceNodeID); err == nil && s.transport.Online(source.UUID) {
			if _, err := s.transport.CallNode(ctx, source.UUID, proto.RPCImageSyncStop, proto.ImageSyncStopParams{TransferID: row.TransferID}); err != nil {
				s.log.Warn("image source cancellation failed", "image", image.ImageRef, "node", source.UUID, "transfer", row.TransferID, "err", err)
			}
		}
	}
}
