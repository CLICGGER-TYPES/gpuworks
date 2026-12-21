package app

import (
	"context"
	"encoding/json"
	"errors"

	"gpuworks.ai/gpuworks/internal/proto"
)

// rpcModelDownloadStop cancels an active model download transfer.
func (m *nodeModels) rpcModelDownloadStop(ctx context.Context, raw json.RawMessage) (any, error) {
	return m.stopModelTransfer(ctx, raw, false)
}

// rpcModelCopyStop confirms worker exit without removing resumable bytes. The
// canceled intent stays fenced until the server supplies a new TransferID.
func (m *nodeModels) rpcModelCopyStop(ctx context.Context, raw json.RawMessage) (any, error) {
	return m.stopModelTransfer(ctx, raw, true)
}

func (m *nodeModels) stopModelTransfer(ctx context.Context, raw json.RawMessage, copyOnly bool) (any, error) {
	var request proto.ModelCopyStopParams
	if err := json.Unmarshal(raw, &request); err != nil {
		return nil, err
	}
	if request.Key == "" || request.TransferID == "" {
		return nil, errors.New("model task key and transfer ID are required")
	}
	m.dlMu.Lock()
	active := m.downloading[request.Key]
	if active != nil && ((copyOnly && !active.copy) || active.transferID != request.TransferID) {
		m.dlMu.Unlock()
		return nil, errors.New("another model transfer owns this task")
	}
	if copyOnly {
		if m.stoppedCopies == nil {
			m.stoppedCopies = map[string]string{}
		}
		m.stoppedCopies[request.Key] = request.TransferID
	} else {
		m.fenceDownloadLocked(request.Key, request.TransferID)
	}
	if active != nil {
		active.cancel()
	}
	m.dlMu.Unlock()
	m.deps.storage().dropTransfer(request.Key, request.TransferID)
	if active != nil {
		select {
		case <-active.done:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	m.deps.progress().discard(modelFileProgressKey(request.Key))
	return proto.ModelCopyStopResult{Stopped: true}, nil
}
