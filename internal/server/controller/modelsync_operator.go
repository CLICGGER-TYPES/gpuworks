package controller

import (
	"context"
	"errors"
	"strings"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// The operator's entry points to a peer model sync: start or retry one
// (syncModelToNode) and cancel one (cancelModelSync). Both work on the run
// table that the controller's own copies use (modelsync.go).

func (c *Controller) syncModelToNode(ctx context.Context, st *store.Store, modelID uint, nodeUUID, sourceUUID string, rateLimitKiB int) (*store.ModelFile, error) {
	model, err := st.GetModel(modelID)
	if err != nil {
		return nil, err
	}
	node, err := st.NodeByUUID(nodeUUID)
	if err != nil {
		return nil, err
	}
	if !c.hub.Online(node.UUID) {
		return nil, errors.New("target node is offline")
	}
	mf, err := st.ModelFileByModelNode(model.ID, node.ID)
	if err == nil && proto.ModelFileStateReady(mf.State) {
		return mf, nil
	}
	if err == nil && mf.State == proto.MFSyncing {
		// A copy this term runs answers for itself. A row no copy of this
		// term drives was left by an ended term: a start or retry takes it
		// over rather than returning it (modelsync_takeover.go).
		if c.syncs.current(store.ModelFileKey(mf.ID)) == nil {
			_, _ = c.takeOverPeerCopy(context.WithoutCancel(ctx), mf, true)
			return st.ModelFileByID(mf.ID)
		}
		return mf, nil
	}
	if err == nil && (mf.State == proto.MFDownloading || (mf.State == proto.MFPending && mf.Acquisition == proto.ModelAcquireDownload)) {
		return nil, errors.New("public model download is active; wait for it to finish before starting peer sync")
	}
	// A retry keeps the source recorded on the failed task. Initial syncs still
	// require an explicit source and are rejected below when no such task exists.
	if strings.TrimSpace(sourceUUID) == "" && err == nil && mf.TransferSourceNodeID != 0 && (mf.State == proto.MFFailed || mf.State == proto.MFDownloadRequired) {
		source, sourceErr := st.NodeByID(mf.TransferSourceNodeID)
		if sourceErr != nil {
			return nil, errors.New("failed model sync has no usable source node")
		}
		sourceUUID = source.UUID
		if rateLimitKiB < 0 {
			rateLimitKiB = mf.LastRateLimit
		}
	}
	if strings.TrimSpace(sourceUUID) == "" {
		return nil, errors.New("source node is required for peer model sync")
	}
	path := relModelPath(model)
	// A sync the models page starts without a row lands in the default local
	// storage, which must take new files.
	ref := store.FileRef{ModelID: model.ID, StorageID: st.DefaultLocalStorageID(), NodeID: node.ID}
	if err == nil {
		path = peerSyncTargetPath(mf.Path, path)
		ref = refOf(mf)
	} else if !errors.Is(err, store.ErrNotFound) {
		return nil, err
	} else if storage, storageErr := st.StorageByID(ref.StorageID); storageErr == nil && !storage.Enabled {
		return nil, store.ErrStorageDisabled
	}
	mf, err = st.PrepareModelPeerSync(ref, path)
	if err != nil {
		return nil, err
	}
	ref = refOf(mf)
	source, sourceErr := st.NodeByUUID(sourceUUID)
	if sourceErr != nil {
		return nil, errors.New("selected source node does not exist")
	}
	if source.ID == node.ID {
		return nil, errors.New("source and target nodes must be different")
	}
	if err := st.SetModelSyncSource(ref, source.ID); err != nil {
		return nil, err
	}
	if rateLimitKiB >= 0 {
		if err := st.SetModelSyncRate(ref, rateLimitKiB); err != nil {
			return nil, err
		}
	}
	mf, _ = st.ModelFileAt(ref)
	c.trySyncModelFromPeer(context.WithoutCancel(ctx), node, model, mf)
	return st.ModelFileAt(ref)
}

// peerSyncTargetPath converts persisted agent status back into the relative
// desired-state contract. Agents report absolute resolved paths after a public
// download, but a different target node can have a different storage root. A
// peer receiver must therefore never inherit the source/previous node's
// absolute filesystem path.
// The rule is the receiver's own (proto.CleanModelSyncTargetPath).
func peerSyncTargetPath(existing, fallback string) string {
	if clean, err := proto.CleanModelSyncTargetPath(existing); err == nil {
		return clean
	}
	return fallback
}

// cancelModelSync stops both the local coordinator and the target listener.
func (c *Controller) cancelModelSync(ctx context.Context, st *store.Store, modelID uint, nodeUUID string) (*store.ModelFile, error) {
	node, err := st.NodeByUUID(nodeUUID)
	if err != nil {
		return nil, err
	}
	c.syncs.mu.Lock()
	mf, err := st.SyncingModelFile(modelID, node.ID)
	if err != nil {
		c.syncs.mu.Unlock()
		return nil, errors.New("model sync is not active")
	}
	key := store.ModelFileKey(mf.ID)
	run := c.syncs.byKey[key]
	if run != nil {
		run.canceled.Store(true)
		run.cancel()
	}
	message := "Peer sync canceled. Retry peer sync or choose public download."
	err = st.SetModelSyncDownloadRequiredCode(refOf(mf), mf.TransferID, message, messages.ErrorPeerTransferCanceled)
	c.syncs.mu.Unlock()
	if err != nil {
		return nil, err
	}
	if stopErr := c.hub.StopModelSync(ctx, node.UUID, key, mf.TransferID); stopErr != nil {
		message = "Peer sync cancellation requested; target stop was not confirmed: " + boundedModelSyncError(stopErr)
		if err := st.SetModelSyncDownloadRequiredCode(refOf(mf), mf.TransferID, message, messages.ErrorPeerTransferCanceled); err != nil {
			return nil, err
		}
	}
	return st.ModelFileByID(mf.ID)
}
