package imagetransfer

import (
	"context"

	"gpuworks.ai/gpuworks/internal/server/imagecatalog/archive"
)

// PullImageForRequest is PullImage for an operator's request: a target whose
// agent is reconnecting is waited for first.
func (s *Service) PullImageForRequest(ctx context.Context, imageID uint, targetNodeUUID string, fetch archive.FetchRequest) (*ImageNode, error) {
	if err := s.transport.AwaitReconnecting(ctx, targetNodeUUID); err != nil {
		return nil, err
	}
	return s.PullImage(ctx, imageID, targetNodeUUID, fetch)
}

// SyncImageFromRateForRequest is SyncImageFromRate for an operator's request:
// a target whose agent is reconnecting is waited for first.
func (s *Service) SyncImageFromRateForRequest(ctx context.Context, imageID uint, targetNodeUUID, sourceNodeUUID string, rateLimitKiB int64) (*ImageNode, error) {
	if err := s.transport.AwaitReconnecting(ctx, targetNodeUUID); err != nil {
		return nil, err
	}
	return s.SyncImageFromRate(ctx, imageID, targetNodeUUID, sourceNodeUUID, rateLimitKiB)
}

// RetryImageSyncForRequest is RetryImageSync for an operator's request: a
// target whose agent is reconnecting is waited for first.
func (s *Service) RetryImageSyncForRequest(ctx context.Context, imageID uint, targetNodeUUID string) (*ImageNode, error) {
	if err := s.transport.AwaitReconnecting(ctx, targetNodeUUID); err != nil {
		return nil, err
	}
	return s.RetryImageSync(ctx, imageID, targetNodeUUID)
}
