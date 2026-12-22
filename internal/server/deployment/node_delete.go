package deployment

import (
	"context"
	"errors"
	"fmt"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/deploy"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// NodeDeleteStore reads a node, what keeps it and its saved SSH credential,
// reserves its cache, and removes it with the idle deployments that may go
// with it in one transaction; *store.Store is one.
type NodeDeleteStore interface {
	NodeByUUID(uuid string) (*store.Node, error)
	NodeDeploymentReferences(nodeIDs ...uint) ([]store.DeploymentReference, error)
	InstancesForNode(nodeID uint) ([]store.Instance, error)
	TryEvictNodeCache(nodeID uint) (release func(), ok bool)
	ModelFilesForNode(nodeID uint) ([]store.ModelFile, error)
	GetNodeSSHCredential(uuid string) (*store.NodeSSHCredential, store.NodeSSHSecrets, error)
	DeleteNodeAndDeployments(uuid string, withIdleDeployments bool, by store.Deleter) ([]store.DeploymentReference, error)
}

// AgentUninstall uninstalls a node's agent over SSH with the node's saved
// credential, and returns nil only once that is confirmed.
type AgentUninstall func(ctx context.Context, node *store.Node, credential *store.NodeSSHCredential, secrets store.NodeSSHSecrets) error

// NodeDeleter is the use case of deleting a node: its agent, where the
// server can uninstall it, and then the platform's records of it.
type NodeDeleter struct {
	store     NodeDeleteStore
	uninstall AgentUninstall
	sync      DesiredStateSync
}

// NewNodeDeleter is the node deletion over the store, the agent's uninstall
// (nil when the server has none) and the sync that reaches the nodes, which
// may be nil: only one that is a ManagedDirReleaser is used.
func NewNodeDeleter(st NodeDeleteStore, uninstall AgentUninstall, sync DesiredStateSync) *NodeDeleter {
	return &NodeDeleter{store: st, uninstall: uninstall, sync: sync}
}

// NodeDeletion is how a node is deleted.
type NodeDeletion struct {
	// Force removes the records only, without uninstalling the agent.
	Force bool
	// WithIdle deletes the stopped, empty deployments that use the node
	// together with it.
	WithIdle bool
	// By is who asks: whose deployments a refusal names, and whether
	// another tenant's idle ones may go too.
	By store.Deleter
}

// Delete uninstalls the agent of node uuid, unless how says not to, and
// removes the node's records. What the server keeps of the node in memory
// (its card checks, its session) is forgotten by the deletion's subscriber
// (app/node_forget.go, ADR 0138 decision 6); its entry's list memory notices
// the missing row on the next report.
//
// It is KindNotFound for a node that does not exist and KindConflict for
// everything else: a deployment or an instance that keeps the node, a cache
// that is busy or has a deletion its agent has not confirmed, no saved SSH
// credential, an uninstall that was not confirmed, and any read or write that
// failed. Nothing is uninstalled or removed then, except that a refusal or a
// failure of the removal itself comes after the uninstall: the records stay,
// and the error says that the agent is gone, so that the caller retries with
// Force.
func (d *NodeDeleter) Delete(ctx context.Context, uuid string, how NodeDeletion) error {
	node, err := d.store.NodeByUUID(uuid)
	if err != nil {
		return missingOrConflict(err)
	}
	// A Kubernetes node's agent belongs to its cluster's DaemonSet, and a Slurm
	// node's to the cluster's health check; nothing here can uninstall either.
	// The node comes back while the DaemonSet still selects it or the health
	// check still runs (the cluster is where it is removed).
	uninstall := !how.Force && node.KubeClusterID == 0 && node.SlurmClusterID == 0
	// Before an uninstall, what keeps the node is read first: an agent
	// uninstalled for a node that is then kept leaves a node with no agent,
	// and a deployment that names it would point at a node that no longer
	// exists (GWKS-558). This read is a preview; the deletion's transaction
	// decides again and is what counts (ADR 0138 decision 4). With nothing to
	// uninstall, the transaction alone decides. Another tenant's idle
	// deployment goes with the node only when a platform administrator asks
	// (ADR 0099 decision 7).
	if uninstall {
		if err := d.previewAllows(node, how); err != nil {
			return err
		}
	}
	// Keep the agent available to finish an unresolved deletion. Hold the
	// reservation across SSH uninstall so no new eviction or launch can start
	// after the preflight check but before the node record is removed.
	release, reserved := d.store.TryEvictNodeCache(node.ID)
	if !reserved {
		return conflict(productError(messages.ErrorNodeDeleteCacheBusy, "node cache is busy; retry node deletion later", nil))
	}
	defer release()
	if uninstall {
		if err := d.uninstallAgent(ctx, node); err != nil {
			return err
		}
	}
	deleted, err := d.store.DeleteNodeAndDeployments(uuid, how.WithIdle, how.By)
	if err != nil {
		return keptNode(err, how.By, uninstall)
	}
	ReleaseManagedDirs(ctx, d.sync, deleted)
	return nil
}

// previewAllows reads what would keep node before its agent is uninstalled:
// the deployments that use it, on the read pool (stopped, empty ones may go
// with it when how says so), and the instances on it that are not only
// leaving. The deletion's transaction decides again; this only spares an
// uninstall that would be refused.
func (d *NodeDeleter) previewAllows(node *store.Node, how NodeDeletion) error {
	refs, err := d.store.NodeDeploymentReferences(node.ID)
	if err != nil {
		return missingOrConflict(err)
	}
	if refused := store.NodeInUse(refs, how.By); len(refs) > 0 && (!how.WithIdle || !deletableWithDeployments(refused)) {
		return nodeInUse(refused, how.By, false)
	}
	instances, err := d.store.InstancesForNode(node.ID)
	if err != nil {
		return missingOrConflict(err)
	}
	// A row only waiting to be removed (a replica moved away while the node
	// was offline) does not keep the node: it goes with it. Any other row
	// belongs to a deployment listed above, or to none left.
	running := 0
	for _, inst := range instances {
		if inst.State != proto.InstRemoving && inst.State != proto.InstPendingRemoval {
			running++
		}
	}
	if running != 0 {
		return nodeInUse(store.NodeHasInstances(running), how.By, false)
	}
	return nil
}

// uninstallAgent uninstalls the agent of a node whose cache is reserved, so
// no new cache deletion starts after the check for one. The agent must stay
// to finish a deletion it has not confirmed yet.
func (d *NodeDeleter) uninstallAgent(ctx context.Context, node *store.Node) error {
	files, err := d.store.ModelFilesForNode(node.ID)
	if err != nil {
		return missingOrConflict(err)
	}
	for _, file := range files {
		if file.State == proto.MFDeleting {
			return conflict(store.ErrCacheDeletionPending)
		}
	}
	if !node.HasSSHCredential {
		return conflict(productError(messages.ErrorNodeDeleteSSHRequired,
			"normal deletion requires saved SSH credentials to uninstall the agent; node retained. Configure SSH and retry, or uninstall the agent manually and use force=true to remove only its management record", nil))
	}
	if err := d.uninstallOverSSH(ctx, node); err != nil {
		// Only its text is passed on: what kind of error it was says
		// nothing about the node's own record.
		return conflict(productError(messages.ErrorNodeUninstallUnconfirmed,
			"agent uninstall over SSH was not confirmed; node and SSH credentials retained. Fix SSH and retry, or uninstall the agent manually and use force=true to remove only its management record: "+err.Error(), map[string]any{"detail": err.Error()}))
	}
	return nil
}

func (d *NodeDeleter) uninstallOverSSH(ctx context.Context, node *store.Node) error {
	if d.uninstall == nil {
		return errors.New("SSH agent uninstaller is not configured")
	}
	credential, secrets, err := d.store.GetNodeSSHCredential(node.UUID)
	if err != nil {
		return fmt.Errorf("read node SSH credentials: %w", err)
	}
	return d.uninstall(ctx, node, credential, secrets)
}

// keptNode is a removal the store refused or failed, the node still there. A
// deployment that named the node, or an instance placed on it, while its
// agent was being uninstalled is one: the answer says the agent is gone.
func keptNode(err error, by store.Deleter, uninstalled bool) error {
	var refused *store.InUseError
	if errors.As(err, &refused) {
		return nodeInUse(refused, by, uninstalled)
	}
	if uninstalled {
		err = wrapProductError(messages.ErrorNodeDeleteCleanupFailed,
			"agent uninstalled, but node record cleanup failed: "+err.Error(), map[string]any{"detail": err.Error()}, err)
	}
	return missingOrConflict(err)
}

// nodeInUse is a refused node deletion: NODE_IN_USE naming the deployments
// that keep the node, those by may see, and whether they can all go with it,
// or NODE_DELETE_HAS_INSTANCES. One that comes after the agent was
// uninstalled carries agent_uninstalled: true.
func nodeInUse(refused *store.InUseError, by store.Deleter, uninstalled bool) error {
	params := refused.Params(by.Tenant)
	if uninstalled {
		params["agent_uninstalled"] = true
	}
	return conflict(wrapProductError(refused.Code, refused.Error(), params, refused))
}

// deletableWithDeployments reports whether the deployments a refusal names
// can all go together with what it refused to delete.
func deletableWithDeployments(refused *store.InUseError) bool {
	g, ok := refused.Group("deployment")
	return ok && g.DeletableWith
}

// missingOrConflict is a failed read or write of a node: there is none with
// this UUID, or the node stays as it is.
func missingOrConflict(err error) error {
	if errors.Is(err, store.ErrNotFound) {
		return notFound(err)
	}
	return conflict(err)
}

// ReleaseManagedDirs releases the managed directories of deployments deleted
// together with what they referenced (a node, a model), the way a force
// delete's go: they ran nothing, so only those directories are left (ADR
// 0077). A sync that is no ManagedDirReleaser, nil included, releases none.
func ReleaseManagedDirs(ctx context.Context, sync DesiredStateSync, deleted []store.DeploymentReference) {
	releaser, ok := sync.(ManagedDirReleaser)
	if !ok {
		return
	}
	for _, dep := range deleted {
		if deploy.SnapshotDeclaresManagedDirs(dep.CatalogSelectionSnapshot) {
			releaser.ReleaseDeploymentDirsContext(ctx, dep.ID)
		}
	}
}
