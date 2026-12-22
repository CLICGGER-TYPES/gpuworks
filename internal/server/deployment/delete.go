package deployment

import (
	"context"
	"log/slog"

	"gpuworks.ai/gpuworks/internal/server/deploy"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// DeleteReader reads a deployment and its instances in the caller's tenant;
// *store.TenantStore is one.
type DeleteReader interface {
	Deployment(id uint) (*store.Deployment, error)
	InstancesForDeployment(depID uint) ([]store.Instance, error)
}

// DeleteStore names the nodes a deployment's instances run on and writes its
// deletion, on the request's context so the write reaches its ledger (ADR
// 0147 decision 3 B); *store.Store is one. It does not check the tenant: a
// deployment reaches it only after the DeleteReader found it.
type DeleteStore interface {
	NodeByID(id uint) (*store.Node, error)
	SetDeploymentStateContext(ctx context.Context, id uint, state store.DeploymentState) error
	DeleteDeploymentContext(ctx context.Context, id uint) error
}

// DesiredStateSync replays a node's desired state to it and returns once it
// is sent. One that is a ManagedDirReleaser too also releases the managed
// directories of a deployment deleted by force.
type DesiredStateSync interface {
	SyncNodeContext(ctx context.Context, uuid string) error
}

// ManagedDirReleaser is the hub's release of a deleted deployment's managed
// directories, marked on the request's write ledger before each update is
// sent (ADR 0147 decision 3 B). It answers how many updates it sent.
type ManagedDirReleaser interface {
	ReleaseDeploymentDirsContext(ctx context.Context, deploymentID uint) int
}

// Deleter is the use cases of deleting a deployment: Delete, which the
// controller carries out, and ForceDelete, which removes the record at once.
type Deleter struct {
	read  DeleteReader
	store DeleteStore
	sync  DesiredStateSync
	log   *slog.Logger
}

// NewDeleter is the delete use cases over a tenant's reads, the store's
// writes and the sync that reaches the nodes. Only ForceDelete uses sync,
// and log, which may be nil.
func NewDeleter(read DeleteReader, st DeleteStore, sync DesiredStateSync, log *slog.Logger) *Deleter {
	return &Deleter{read: read, store: st, sync: sync, log: log}
}

// Delete asks for a deployment to be deleted: the controller tears its
// instances down and then removes the record. One already being deleted is
// left as it is, with nothing written. Any failure to read the deployment is
// KindNotFound.
func (d *Deleter) Delete(ctx context.Context, id uint) error {
	dep, err := d.read.Deployment(id)
	if err != nil {
		return notFound(err)
	}
	if dep.State == store.DeployDeleting {
		return nil
	}
	if err := d.store.SetDeploymentStateContext(ctx, id, store.DeployDeleting); err != nil {
		return missingOrInternal(err)
	}
	return nil
}

// ForceDelete removes a deployment's record at once, even when a node it
// runs on is unreachable. Any failure to read the deployment is
// KindNotFound; a failed removal is the server's own, whatever it was, and
// then no node is told anything.
//
// It must still give the nodes a chance to tear the containers down on the
// way out: sending nothing left a container running with its GPU allocated
// and no deployment left to explain it (measured at 37.4 GiB), and nothing
// would ever reap it.
//
// A node is told by re-syncing its desired state, which is the existing
// mechanism for this: agent-side SetDesiredFull walks the instances it had
// and tears down every one that is no longer in the desired set. That has to
// happen after the row is gone, or the re-sync would still be describing the
// deployment as live. It is best effort - that is what force means - so an
// unreachable node is logged and the delete stands.
func (d *Deleter) ForceDelete(ctx context.Context, id uint) error {
	dep, err := d.read.Deployment(id)
	if err != nil {
		return notFound(err)
	}
	// Read before the delete, which removes the instances too.
	nodes := d.nodesRunning(id)
	if err := d.store.DeleteDeploymentContext(ctx, id); err != nil {
		return internal(err)
	}
	for uuid := range nodes {
		if err := d.sync.SyncNodeContext(ctx, uuid); err != nil && d.log != nil {
			d.log.Warn("force delete: could not re-sync node to reap the container",
				"deployment", id, "node", uuid, "err", err)
		}
	}
	// Its managed directories go the way an ordinary delete's do (ADR 0077).
	if releaser, ok := d.sync.(ManagedDirReleaser); ok && deploy.SnapshotDeclaresManagedDirs(dep.CatalogSelectionSnapshot) {
		releaser.ReleaseDeploymentDirsContext(ctx, id)
	}
	return nil
}

// nodesRunning is the UUIDs of the nodes the deployment's instances are on,
// each once. What cannot be read is left out: a force delete goes on without
// it.
func (d *Deleter) nodesRunning(id uint) map[string]bool {
	uuids := map[string]bool{}
	insts, err := d.read.InstancesForDeployment(id)
	if err != nil {
		return uuids
	}
	for _, inst := range insts {
		if node, err := d.store.NodeByID(inst.NodeID); err == nil && node.UUID != "" {
			uuids[node.UUID] = true
		}
	}
	return uuids
}
