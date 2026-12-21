package store

import (
	"context"
	"errors"
	"time"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/imagetransfer/transfermodel"
)

// ImageTransferRepo adapts *Store's image/node ledger and model-sync write
// methods to transfermodel value projections without leaking GORM entities.
type ImageTransferRepo struct {
	st *Store
}

// ImageTransferRepo returns the store-backed persistence view for transfer
// orchestration.
func (s *Store) ImageTransferRepo() *ImageTransferRepo {
	return &ImageTransferRepo{st: s}
}

func (r *ImageTransferRepo) GetImage(id uint) (transfermodel.Image, error) {
	img, err := r.st.GetImage(id)
	if err != nil {
		return transfermodel.Image{}, mapTransferStoreErr(err)
	}
	return transfermodel.Image{ID: img.ID, ImageRef: img.ImageRef}, nil
}

func (r *ImageTransferRepo) NodeByUUID(uuid string) (transfermodel.Node, error) {
	n, err := r.st.NodeByUUID(uuid)
	if err != nil {
		return transfermodel.Node{}, mapTransferStoreErr(err)
	}
	return transfermodel.Node{ID: n.ID, UUID: n.UUID, DisplayName: n.DisplayName()}, nil
}

func (r *ImageTransferRepo) NodeByID(id uint) (transfermodel.Node, error) {
	n, err := r.st.NodeByID(id)
	if err != nil {
		return transfermodel.Node{}, mapTransferStoreErr(err)
	}
	return transfermodel.Node{ID: n.ID, UUID: n.UUID, DisplayName: n.DisplayName()}, nil
}

func (r *ImageTransferRepo) ImageNode(imageID, nodeID uint) (*transfermodel.ImageNode, error) {
	row, err := r.st.ImageNode(imageID, nodeID)
	if err != nil {
		return nil, mapTransferStoreErr(err)
	}
	return imageNodeToTransfer(row), nil
}

func (r *ImageTransferRepo) ImageNodesForImage(imageID uint) ([]transfermodel.ImageNode, error) {
	rows, err := r.st.ImageNodesForImage(imageID)
	if err != nil {
		return nil, mapTransferStoreErr(err)
	}
	return imageNodesToTransfer(rows), nil
}

func (r *ImageTransferRepo) SyncingImageNodes() ([]transfermodel.ImageNode, error) {
	rows, err := r.st.SyncingImageNodes()
	if err != nil {
		return nil, mapTransferStoreErr(err)
	}
	return imageNodesToTransfer(rows), nil
}

func (r *ImageTransferRepo) DirectImageTransfersForNode(nodeID uint) ([]transfermodel.ImageNode, error) {
	rows, err := r.st.DirectImageTransfersForNode(nodeID)
	if err != nil {
		return nil, mapTransferStoreErr(err)
	}
	return imageNodesToTransfer(rows), nil
}

func (r *ImageTransferRepo) TryStartImageTransfer(ctx context.Context, expected, next *transfermodel.ImageNode) (*transfermodel.ImageNode, bool, error) {
	row, started, err := r.st.TryStartImageTransfer(ctx, ImageNodeFromTransfer(expected), ImageNodeFromTransfer(next))
	return imageNodeToTransfer(row), started, mapTransferStoreErr(err)
}

func (r *ImageTransferRepo) FinishImagePullIfUnchanged(ctx context.Context, expected *transfermodel.ImageNode, message string) error {
	return mapTransferStoreErr(r.st.FinishImagePullIfUnchanged(ctx, ImageNodeFromTransfer(expected), message))
}

func (r *ImageTransferRepo) FailImageTransferIfActive(imageID, nodeID uint, transferID, message string) error {
	return mapTransferStoreErr(r.st.FailImageTransferIfActive(imageID, nodeID, transferID, message))
}

func (r *ImageTransferRepo) FailImageSyncIfActiveCode(imageID, nodeID uint, transferID, message, code string) error {
	return mapTransferStoreErr(r.st.FailImageSyncIfActiveCode(imageID, nodeID, transferID, message, code))
}

func (r *ImageTransferRepo) FailImageNodeIfUnchanged(imageID, nodeID uint, transferID string, updatedAt time.Time, message string) (bool, error) {
	changed, err := r.st.FailImageNodeIfUnchanged(imageID, nodeID, transferID, updatedAt, message)
	return changed, mapTransferStoreErr(err)
}

func (r *ImageTransferRepo) CancelImageNodeTransferIfActive(imageID, nodeID uint, transferID, message, code string) (bool, error) {
	changed, err := r.st.CancelImageNodeTransferIfActive(imageID, nodeID, transferID, message, code)
	return changed, mapTransferStoreErr(err)
}

func (r *ImageTransferRepo) MarkImageSyncWaiting(imageID, nodeID uint, transferID, message, code string) (bool, error) {
	changed, err := r.st.MarkImageSyncWaiting(imageID, nodeID, transferID, message, code)
	return changed, mapTransferStoreErr(err)
}

func (r *ImageTransferRepo) RestartImageSyncIfActive(imageID, nodeID uint, oldTransferID, newTransferID string, sourceNodeID uint, sizeBytes, rateLimitKiB int64) (bool, error) {
	changed, err := r.st.RestartImageSyncIfActive(imageID, nodeID, oldTransferID, newTransferID, sourceNodeID, sizeBytes, rateLimitKiB)
	return changed, mapTransferStoreErr(err)
}

func (r *ImageTransferRepo) KeepImageSourceAccount(imageID, nodeID uint, transferID, message, code string) error {
	return mapTransferStoreErr(r.st.KeepImageSourceAccount(imageID, nodeID, transferID, message, code))
}

func (r *ImageTransferRepo) RecordImageTransferBytes(imageID, nodeID uint, transferID string, bytes int64) (bool, error) {
	changed, err := r.st.RecordImageTransferBytes(imageID, nodeID, transferID, bytes)
	return changed, mapTransferStoreErr(err)
}

func (r *ImageTransferRepo) UpdateImageSyncProgressIfActive(imageID, nodeID uint, transferID string, sizeBytes, transferredBytes, rateBPS int64) (bool, error) {
	changed, err := r.st.UpdateImageSyncProgressIfActive(imageID, nodeID, transferID, sizeBytes, transferredBytes, rateBPS)
	return changed, mapTransferStoreErr(err)
}

func (r *ImageTransferRepo) ApplyImageNodeStatus(imageID, nodeID uint, status proto.ImageNodeStatus) error {
	return mapTransferStoreErr(r.st.ApplyImageNodeStatus(imageID, nodeID, status))
}

func (r *ImageTransferRepo) UpsertImageNode(row *transfermodel.ImageNode) (*transfermodel.ImageNode, error) {
	out, err := r.st.UpsertImageNode(ImageNodeFromTransfer(row))
	return imageNodeToTransfer(out), mapTransferStoreErr(err)
}

func (r *ImageTransferRepo) MarkImageNodeAbsent(imageID, nodeID uint, message string) error {
	return mapTransferStoreErr(r.st.MarkImageNodeAbsent(imageID, nodeID, message))
}

func (r *ImageTransferRepo) MarkModelSyncWaiting(key, transferID, message, code string) error {
	file, err := r.st.ResolveModelFileKey(key)
	if err != nil {
		return mapTransferStoreErr(err)
	}
	_, err = r.st.MarkModelSyncWaiting(FileRef{ModelID: file.ModelID, StorageID: file.StorageID, NodeID: file.NodeID}, transferID, message, code)
	return mapTransferStoreErr(err)
}

func (r *ImageTransferRepo) KeepModelSourceAccount(key, transferID, message, code string) error {
	return mapTransferStoreErr(r.st.KeepModelSourceAccount(key, transferID, message, code))
}

func mapTransferStoreErr(err error) error {
	if errors.Is(err, ErrNotFound) {
		return transfermodel.ErrNotFound
	}
	return err
}

func imageNodeToTransfer(r *ImageNode) *transfermodel.ImageNode {
	if r == nil {
		return nil
	}
	return &transfermodel.ImageNode{
		RuntimeSizeBytes:  r.RuntimeSizeBytes,
		ID:                r.ID,
		ImageVersionID:    r.ImageVersionID,
		ImageID:           r.ImageID,
		NodeID:            r.NodeID,
		State:             r.State,
		SizeBytes:         r.SizeBytes,
		TransferredBytes:  r.TransferredBytes,
		RateBPS:           r.RateBPS,
		RateLimitKiB:      r.RateLimitKiB,
		LastRateLimitKiB:  r.LastRateLimitKiB,
		TransferID:        r.TransferID,
		LastTransferID:    r.LastTransferID,
		TransferErrorCode: r.TransferErrorCode,
		SourceNodeID:      r.SourceNodeID,
		Source:            r.Source,
		Message:           r.Message,
		ImageDigestID:     r.ImageDigestID,
		CreatedAt:         r.CreatedAt,
		UpdatedAt:         r.UpdatedAt,
	}
}

func imageNodesToTransfer(rows []ImageNode) []transfermodel.ImageNode {
	out := make([]transfermodel.ImageNode, len(rows))
	for i := range rows {
		out[i] = *imageNodeToTransfer(&rows[i])
	}
	return out
}

// ImageNodeFromTransfer converts a transfermodel ledger projection back into
// the store entity shape expected by API and controller callers.
func ImageNodeFromTransfer(r *transfermodel.ImageNode) *ImageNode {
	if r == nil {
		return nil
	}
	return &ImageNode{
		RuntimeSizeBytes:  r.RuntimeSizeBytes,
		ID:                r.ID,
		ImageVersionID:    r.ImageVersionID,
		ImageID:           r.ImageID,
		NodeID:            r.NodeID,
		State:             r.State,
		SizeBytes:         r.SizeBytes,
		TransferredBytes:  r.TransferredBytes,
		RateBPS:           r.RateBPS,
		RateLimitKiB:      r.RateLimitKiB,
		LastRateLimitKiB:  r.LastRateLimitKiB,
		TransferID:        r.TransferID,
		LastTransferID:    r.LastTransferID,
		TransferErrorCode: r.TransferErrorCode,
		SourceNodeID:      r.SourceNodeID,
		Source:            r.Source,
		Message:           r.Message,
		ImageDigestID:     r.ImageDigestID,
		CreatedAt:         r.CreatedAt,
		UpdatedAt:         r.UpdatedAt,
	}
}
