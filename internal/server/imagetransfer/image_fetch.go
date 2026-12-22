package imagetransfer

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/auth"
	"gpuworks.ai/gpuworks/internal/server/messages"
)

// beginImageFetch keeps the acquisition policy here while the store atomically
// claims the observed row. Force only bypasses a finished, present image.
func (s *Service) beginImageFetch(ctx context.Context, next *ImageNode, force bool) (*ImageNode, bool, error) {
	for {
		if err := ctx.Err(); err != nil {
			return nil, false, err
		}
		current, err := s.store.ImageNode(next.ImageID, next.NodeID)
		if err != nil && !errors.Is(err, ErrNotFound) {
			return nil, false, err
		}
		if errors.Is(err, ErrNotFound) {
			current = nil
		}
		if current != nil && s.imageRowActive(current) && !(force && current.State == ImageStatePresent) {
			return current, false, nil
		}
		row, started, err := s.store.TryStartImageTransfer(ctx, current, next)
		if err != nil || started {
			return row, started, err
		}
	}
}

// ownImagePullFallback lets an explicit cancel stop a legacy agent's candidate
// watcher as well as the node operation.
func (s *Service) ownImagePullFallback(epoch context.Context, transferID string) (context.Context, func()) {
	pullCtx, cancel := context.WithCancel(epoch)
	s.syncMu.Lock()
	if s.syncOwners == nil {
		s.syncOwners = make(map[string]context.CancelFunc)
	}
	s.syncOwners[transferID] = cancel
	s.syncMu.Unlock()
	return pullCtx, func() {
		cancel()
		s.syncMu.Lock()
		delete(s.syncOwners, transferID)
		s.syncMu.Unlock()
	}
}

func imagePullAttemptCurrent(row *ImageNode, transferID string) bool {
	return row.TransferID == transferID || (row.TransferID == "" && row.State == ImageStateFailed && row.LastTransferID == transferID)
}

// ImageExists checks whether the target node's container runtime holds ref.
func (s *Service) ImageExists(ctx context.Context, ref, nodeUUID string) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	raw, err := s.transport.CallNode(ctx, nodeUUID, proto.RPCImageExists, proto.ImageExistsParams{ImageRef: ref})
	if err != nil {
		return false, err
	}
	var result struct {
		Exists *bool `json:"exists"`
	}
	if err := json.Unmarshal(raw, &result); err != nil {
		return false, err
	}
	if result.Exists == nil {
		return false, fmt.Errorf("image.exists response missing exists")
	}
	return *result.Exists, nil
}

// RemoveImageFromNode deletes one image from one node and marks the ledger row
// absent once the runtime confirms deletion.
func (s *Service) RemoveImageFromNode(ctx context.Context, imageID uint, targetNodeUUID string) (*ImageNode, error) {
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
	if _, err := s.transport.CallNode(ctx, target.UUID, proto.RPCImageRemove, proto.ImageRemoveParams{ImageRef: image.ImageRef}); err != nil {
		return nil, err
	}
	if err := s.store.MarkImageNodeAbsent(image.ID, target.ID, "image deleted from this node"); err != nil {
		return nil, err
	}
	return s.store.ImageNode(image.ID, target.ID)
}

func (s *Service) copyRuntimeImage(ctx context.Context, image Image, node Node, p proto.RuntimeImageSelection) (*ImageNode, error) {
	if image.ImageRef != p.Ref {
		return nil, errors.New("runtime selection no longer matches the catalog version")
	}
	id := auth.NewUUID()
	row, started, err := s.beginImageFetch(ctx, &ImageNode{
		ImageVersionID: image.ID, ImageID: image.ID, NodeID: node.ID,
		State: ImageStateSyncing, TransferID: id, Source: proto.RuntimeImageCopySource,
	}, true)
	if err != nil {
		return nil, err
	}
	if !started {
		return nil, messages.NewProductError(proto.ErrorLocalImageBusy, "another transfer is active", nil)
	}
	_, err = s.transport.CallNode(ctx, node.UUID, proto.RPCImageRuntimeCopy, proto.RuntimeImageCopyRequest{RuntimeImageSelection: p, TransferID: id})
	if err != nil {
		code := proto.ErrorLocalImageUnavailable
		var rpc *proto.RPCError
		if errors.Is(err, proto.ErrRPCUnknownMethod) {
			code = messages.ErrorAgentUpgradeRequired
		} else if errors.As(err, &rpc) && rpc.Code == proto.ErrorLocalImageBusy {
			code = rpc.Code
		}
		_ = s.store.FailImageTransferIfActive(image.ID, node.ID, id, code)
		return nil, messages.NewProductError(code, "the node could not start the image copy", nil)
	}
	s.watchDirectImageTransfer(image.ID, node.ID)
	return row, nil
}
