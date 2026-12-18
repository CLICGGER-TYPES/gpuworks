package controller

import (
	"context"

	"gpuworks.ai/gpuworks/internal/server/store"
)

// ModelTransfers are the model file transfers an operator asks for: a peer
// sync to a node, its probe and its cancel, a copy between storages, and the
// retry of a failed cache copy. They
// run on the controller's transfer machinery, the one the controller's own
// peer syncs use, so an operator's transfer and an automatic one share the
// run table and cannot both own a model file.
//
// An API caller attaches the member's own store and network view (WithAPI), so
// its reads and writes do not run on the controller's leadership term view and
// never fail with a term error during a leader handover.
type ModelTransfers struct {
	c        *Controller
	store    *store.Store
	networks Networks
}

// Transfers is the operator's view of the controller's model transfers.
func (c *Controller) Transfers() ModelTransfers { return ModelTransfers{c: c} }

// WithAPI binds the operator-facing transfer calls to the member's own store
// and network view rather than the controller's leadership term view.
func (t ModelTransfers) WithAPI(st *store.Store, networks Networks) ModelTransfers {
	t.store = st
	t.networks = networks
	return t
}

func (t ModelTransfers) st() *store.Store {
	if t.store != nil {
		return t.store
	}
	return t.c.store
}

func (t ModelTransfers) nets() Networks {
	if t.networks != nil {
		return t.networks
	}
	return t.c.networks
}

// Sync starts or retries a peer transfer of the model to the node. An empty
// sourceUUID lets the controller choose the source; rateLimitKiB is per
// target transfer, and -1 keeps the rate the row last recorded.
func (t ModelTransfers) Sync(ctx context.Context, modelID uint, nodeUUID, sourceUUID string, rateLimitKiB int) (*store.ModelFile, error) {
	return t.c.syncModelToNode(ctx, t.st(), modelID, nodeUUID, sourceUUID, rateLimitKiB)
}

// Probe asks the target node to accept the transfer a peer sync of the model
// from the source would start (same paths and addresses) without copying:
// the source must still hold the whole model.
func (t ModelTransfers) Probe(ctx context.Context, modelID uint, targetUUID, sourceUUID string) error {
	return t.c.probeModelSync(ctx, t.st(), t.nets(), modelID, targetUUID, sourceUUID)
}

// Cancel stops the model's peer transfer to the node: the coordinator here
// and the listener on the target.
func (t ModelTransfers) Cancel(ctx context.Context, modelID uint, nodeUUID string) (*store.ModelFile, error) {
	return t.c.cancelModelSync(ctx, t.st(), modelID, nodeUUID)
}

// Copy copies the model's files from one location to another (copyModelFile).
func (t ModelTransfers) Copy(ctx context.Context, modelID uint, src, dst store.FileRef, rateLimitKiB int) (*store.ModelFile, error) {
	return t.c.copyModelFile(ctx, t.st(), t.nets(), modelID, src, dst, rateLimitKiB)
}

// RetryCacheCopy restarts a failed same-node cache copy (Controller.RetryCacheCopy).
func (t ModelTransfers) RetryCacheCopy(ctx context.Context, ref store.FileRef) error {
	return t.c.retryCacheCopy(ctx, t.st(), t.nets(), ref)
}
