package deployment

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"testing"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/deploy"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
)

var _ NodeDeleteStore = (*store.Store)(nil)

const (
	nodeInUseText        = "deployments use this node; stop or delete them first, or delete the node together with its stopped deployments"
	nodeSSHRequiredText  = "normal deletion requires saved SSH credentials to uninstall the agent; node retained. Configure SSH and retry, or uninstall the agent manually and use force=true to remove only its management record"
	nodeUnconfirmedText  = "agent uninstall over SSH was not confirmed; node and SSH credentials retained. Fix SSH and retry, or uninstall the agent manually and use force=true to remove only its management record: "
	nodeCleanupFaultText = "agent uninstalled, but node record cleanup failed: "
)

// nodeDeleteFake is node 4 with a saved credential and what is on it: the
// store the deletion reads and writes, the agent's uninstall and the sync
// that releases managed directories. calls is every step in order; a step
// named in errs fails with it, and one handed another context than the
// request's says so.
type nodeDeleteFake struct {
	node     store.Node
	refs     []store.DeploymentReference
	insts    []store.Instance
	files    []store.ModelFile
	busy     bool // reserved by a launch
	reserved bool
	gone     bool
	errs     map[string]error
	calls    []string
}

func newNodeDeleteFake() *nodeDeleteFake {
	return &nodeDeleteFake{
		node: store.Node{ID: 4, UUID: "node-4", HasSSHCredential: true},
		errs: map[string]error{},
	}
}

func (f *nodeDeleteFake) step(name string) error {
	f.calls = append(f.calls, name)
	return f.errs[name]
}

func (f *nodeDeleteFake) stepIn(ctx context.Context, name string) error {
	err := f.step(name)
	if ctx.Value(lifecycleRequestKey{}) == nil {
		f.calls[len(f.calls)-1] += " outside the request"
	}
	if !f.reserved {
		f.calls[len(f.calls)-1] += " without the reservation"
	}
	return err
}

func (f *nodeDeleteFake) wantCalls(t *testing.T, want ...string) {
	t.Helper()
	if !slices.Equal(f.calls, want) {
		t.Fatalf("steps = %q, want %q", f.calls, want)
	}
	if f.reserved {
		t.Fatal("the node's cache is still reserved")
	}
}

func (f *nodeDeleteFake) mine(nodeID uint) error {
	if nodeID != f.node.ID {
		return fmt.Errorf("asked about node %d", nodeID)
	}
	return nil
}

// NodeByUUID answers a failed read with a node beside the error, as the
// store does when only the node's credential could not be read.
func (f *nodeDeleteFake) NodeByUUID(uuid string) (*store.Node, error) {
	node := f.node
	if err := f.step("node"); err != nil {
		return &node, err
	}
	if f.gone || uuid != f.node.UUID {
		return nil, store.ErrNotFound
	}
	return &node, nil
}

func (f *nodeDeleteFake) NodeDeploymentReferences(nodeIDs ...uint) ([]store.DeploymentReference, error) {
	if err := f.step("references"); err != nil {
		return nil, err
	}
	if !slices.Equal(nodeIDs, []uint{f.node.ID}) {
		return nil, fmt.Errorf("asked about nodes %v", nodeIDs)
	}
	return slices.Clone(f.refs), nil
}

func (f *nodeDeleteFake) InstancesForNode(nodeID uint) ([]store.Instance, error) {
	if err := errors.Join(f.step("instances"), f.mine(nodeID)); err != nil {
		return nil, err
	}
	return slices.Clone(f.insts), nil
}

func (f *nodeDeleteFake) TryEvictNodeCache(nodeID uint) (func(), bool) {
	_ = f.step(fmt.Sprintf("reserve %d", nodeID))
	if f.busy || f.reserved {
		return nil, false
	}
	f.reserved = true
	return func() {
		_ = f.step("unreserve")
		f.reserved = false
	}, true
}

func (f *nodeDeleteFake) CheckNodeModelRemovalPending(nodeID uint) error {
	if err := errors.Join(f.step("files"), f.mine(nodeID)); err != nil {
		return err
	}
	for _, file := range f.files {
		if file.State == proto.MFDeleting {
			return store.ErrCacheDeletionPending
		}
	}
	return nil
}

func (f *nodeDeleteFake) GetNodeSSHCredential(uuid string) (*store.NodeSSHCredential, store.NodeSSHSecrets, error) {
	if err := f.step("credential " + uuid); err != nil {
		return nil, store.NodeSSHSecrets{}, err
	}
	return &store.NodeSSHCredential{NodeID: f.node.ID, Host: "compute"}, store.NodeSSHSecrets{PrivateKeyPEM: "pem"}, nil
}

// DeleteNodeAndDeployments decides again, as the store's transaction does.
func (f *nodeDeleteFake) DeleteNodeAndDeployments(uuid string, withIdleDeployments bool, by store.Deleter) ([]store.DeploymentReference, error) {
	name := "delete " + uuid
	if withIdleDeployments {
		name += " with idle"
	}
	if !f.reserved {
		name += " without the reservation"
	}
	if err := f.step(name); err != nil {
		return nil, err
	}
	if f.gone {
		return nil, store.ErrNotFound
	}
	if len(f.refs) > 0 && (!withIdleDeployments || !by.MayDeleteWith(f.refs)) {
		return nil, store.NodeInUse(f.refs, by)
	}
	f.gone = true
	return slices.Clone(f.refs), nil
}

func (f *nodeDeleteFake) uninstall(ctx context.Context, node *store.Node, credential *store.NodeSSHCredential, secrets store.NodeSSHSecrets) error {
	return f.stepIn(ctx, fmt.Sprintf("uninstall %s at %s with %s", node.UUID, credential.Host, secrets.PrivateKeyPEM))
}

func (f *nodeDeleteFake) SyncNodeContext(ctx context.Context, uuid string) error {
	return f.stepIn(ctx, "sync "+uuid)
}

// nodeDirReleaser is a nodeDeleteFake whose sync also releases managed
// directories, as the hub's does.
type nodeDirReleaser struct{ *nodeDeleteFake }

func (r nodeDirReleaser) ReleaseDeploymentDirsContext(ctx context.Context, deploymentID uint) int {
	_ = r.stepIn(ctx, fmt.Sprintf("release %d", deploymentID))
	return 1
}

func (f *nodeDeleteFake) deleteNode(t *testing.T, how NodeDeletion) error {
	t.Helper()
	return NewNodeDeleter(f, f.uninstall, nodeDirReleaser{f}).Delete(lifecycleRequest(t), "node-4", how)
}

// The steps of a deletion that uninstalls the agent, each in its place.
var (
	nodePreviewSteps   = []string{"node", "references", "instances"}
	nodeUninstallSteps = []string{"reserve 4", "files", "credential node-4", "uninstall node-4 at compute with pem"}
)

// wantNodeRefusal checks the whole of a refusal: its kind, code, text and
// params.
func wantNodeRefusal(t *testing.T, err error, kind Kind, code, text string, params map[string]any) {
	t.Helper()
	var product *messages.ProductError
	if KindOf(err) != kind || !errors.As(err, &product) {
		t.Fatalf("err = %v (kind %d), want kind %d of %s", err, KindOf(err), kind, code)
	}
	same := maps.EqualFunc(product.Params(), params, func(a, b any) bool { return fmt.Sprint(a) == fmt.Sprint(b) })
	if product.Code() != code || err.Error() != text || !same {
		t.Fatalf("refused with %s %q %v, want %s %q %v", product.Code(), err, product.Params(), code, text, params)
	}
}

func idleReference(id uint, tenant store.TenantID) store.DeploymentReference {
	return store.DeploymentReference{ID: id, Name: fmt.Sprintf("d%d", id), State: store.DeployStopped, TenantID: tenant}
}

// The agent is uninstalled between the reads and the removal, under the
// reservation; the directories of the deployments that went are released
// before it ends.
func TestNodeDeleteOrder(t *testing.T) {
	snapshot, err := deploy.CatalogSelection{Dirs: []deploy.ManagedDir{{Name: "state", MountPath: "/state", LimitBytes: 1 << 20}}}.Encode()
	if err != nil {
		t.Fatal(err)
	}
	f := newNodeDeleteFake()
	stateful := idleReference(9, 1)
	stateful.CatalogSelectionSnapshot = string(snapshot)
	f.refs = []store.DeploymentReference{idleReference(8, 1), stateful}
	f.insts = []store.Instance{{State: proto.InstRemoving}, {State: proto.InstPendingRemoval}}
	f.files = []store.ModelFile{{State: proto.MFPresent}}
	how := NodeDeletion{WithIdle: true, By: store.Deleter{Tenant: 1}}
	if err := f.deleteNode(t, how); err != nil {
		t.Fatal(err)
	}
	f.wantCalls(t, slices.Concat(nodePreviewSteps, nodeUninstallSteps, []string{"delete node-4 with idle", "release 9", "unreserve"})...)

	// A sync that releases nothing, and none at all, are both fine.
	for _, sync := range []DesiredStateSync{newLifecycleFake(store.DeployStopped), nil} {
		f.gone, f.calls = false, nil
		if err := NewNodeDeleter(f, f.uninstall, sync).Delete(lifecycleRequest(t), "node-4", how); err != nil {
			t.Fatal(err)
		}
		f.wantCalls(t, slices.Concat(nodePreviewSteps, nodeUninstallSteps, []string{"delete node-4 with idle", "unreserve"})...)
	}
}

// With nothing to uninstall, what keeps the node is the removal's own to
// decide, and no credential is needed.
func TestNodeDeleteWithoutAnUninstall(t *testing.T) {
	for _, tc := range []struct {
		name  string
		edit  func(*nodeDeleteFake)
		force bool
	}{
		{"forced", func(*nodeDeleteFake) {}, true},
		{"Kubernetes node", func(f *nodeDeleteFake) { f.node.KubeClusterID = 2 }, false},
		{"Slurm node", func(f *nodeDeleteFake) { f.node.SlurmClusterID = 2 }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			how := NodeDeletion{Force: tc.force, By: store.Deleter{Tenant: 1}}
			steps := []string{"node", "reserve 4", "delete node-4", "unreserve"}
			f := newNodeDeleteFake()
			tc.edit(f)
			f.node.HasSSHCredential = false
			if err := f.deleteNode(t, how); err != nil {
				t.Fatal(err)
			}
			f.wantCalls(t, steps...)

			f = newNodeDeleteFake()
			tc.edit(f)
			f.refs = []store.DeploymentReference{idleReference(9, 1)}
			err := f.deleteNode(t, how)
			wantNodeRefusal(t, err, KindConflict, messages.ErrorNodeInUse, nodeInUseText, store.NodeInUse(f.refs, how.By).Params(1))
			f.wantCalls(t, steps...)

			f = newNodeDeleteFake()
			tc.edit(f)
			f.errs["delete node-4"] = errLifecycleDisk
			lifecycleRefusal{KindConflict, "", errLifecycleDisk}.check(t, f.deleteNode(t, how))
			f.wantCalls(t, steps...)

			f = newNodeDeleteFake()
			tc.edit(f)
			f.errs["delete node-4"] = store.ErrNotFound
			lifecycleRefusal{KindNotFound, "", store.ErrNotFound}.check(t, f.deleteNode(t, how))
			f.wantCalls(t, steps...)
		})
	}
}

// A deletion refused before the uninstall stops at the check that refuses
// it, uninstalls and removes nothing and leaves nothing reserved.
func TestNodeDeleteRefusals(t *testing.T) {
	mine := store.Deleter{Tenant: 1}
	inUse := func(by store.Deleter, refs ...store.DeploymentReference) map[string]any {
		return store.NodeInUse(refs, by).Params(by.Tenant)
	}
	running := idleReference(9, 1)
	running.State, running.Instances = store.DeployActive, 1
	previewed := slices.Concat(nodePreviewSteps, []string{"reserve 4"})
	for _, tc := range []struct {
		name   string
		edit   func(*nodeDeleteFake)
		how    NodeDeletion
		code   string
		text   string
		params map[string]any
		calls  []string
	}{
		{"idle deployment", func(f *nodeDeleteFake) { f.refs = []store.DeploymentReference{idleReference(9, 1)} }, NodeDeletion{By: mine},
			messages.ErrorNodeInUse, nodeInUseText, inUse(mine, idleReference(9, 1)), nodePreviewSteps[:2]},
		{"running deployment", func(f *nodeDeleteFake) { f.refs = []store.DeploymentReference{running} }, NodeDeletion{WithIdle: true, By: mine},
			messages.ErrorNodeInUse, nodeInUseText, inUse(mine, running), nodePreviewSteps[:2]},
		{"another tenant's deployment", func(f *nodeDeleteFake) { f.refs = []store.DeploymentReference{idleReference(9, 2)} }, NodeDeletion{WithIdle: true, By: mine},
			messages.ErrorNodeInUse, nodeInUseText, inUse(mine, idleReference(9, 2)), nodePreviewSteps[:2]},
		{"instances", func(f *nodeDeleteFake) {
			f.insts = []store.Instance{{State: proto.InstRunning}, {State: proto.InstRemoving}, {State: proto.InstFailed}}
		}, NodeDeletion{By: mine},
			messages.ErrorNodeDeleteHasInstances, "stop deployments before deleting the node", map[string]any{"instance_count": 2}, nodePreviewSteps},
		{"launching", func(f *nodeDeleteFake) { f.busy = true }, NodeDeletion{By: mine},
			messages.ErrorNodeDeleteCacheBusy, "node cache is busy; retry node deletion later", nil, previewed},
		{"cache deletion pending", func(f *nodeDeleteFake) {
			f.node.HasSSHCredential = false
			f.files = []store.ModelFile{{State: proto.MFPresent}, {State: proto.MFDeleting}}
		}, NodeDeletion{By: mine},
			messages.ErrorCacheDeletionPending, store.ErrCacheDeletionPending.Error(), nil, slices.Concat(previewed, []string{"files", "unreserve"})},
		{"no credential", func(f *nodeDeleteFake) { f.node.HasSSHCredential = false }, NodeDeletion{By: mine},
			messages.ErrorNodeDeleteSSHRequired, nodeSSHRequiredText, nil, slices.Concat(previewed, []string{"files", "unreserve"})},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newNodeDeleteFake()
			tc.edit(f)
			err := f.deleteNode(t, tc.how)
			wantNodeRefusal(t, err, KindConflict, tc.code, tc.text, tc.params)
			f.wantCalls(t, tc.calls...)
		})
	}

	// A platform administrator's deletion takes another tenant's too.
	f := newNodeDeleteFake()
	f.refs = []store.DeploymentReference{idleReference(9, 2)}
	if err := f.deleteNode(t, NodeDeletion{WithIdle: true, By: store.Deleter{Tenant: 1, PlatformAdministrator: true}}); err != nil {
		t.Fatal(err)
	}

	f = newNodeDeleteFake()
	err := NewNodeDeleter(f, f.uninstall, nil).Delete(lifecycleRequest(t), "nobody", NodeDeletion{})
	lifecycleRefusal{KindNotFound, "", store.ErrNotFound}.check(t, err)
	f.wantCalls(t, "node")
}

// A read that fails stops the deletion before the uninstall and is passed on
// as it is.
func TestNodeDeleteReadFailures(t *testing.T) {
	for _, tc := range []struct {
		step  string
		calls []string
	}{
		{"node", nodePreviewSteps[:1]},
		{"references", nodePreviewSteps[:2]},
		{"instances", nodePreviewSteps},
		{"files", slices.Concat(nodePreviewSteps, []string{"reserve 4", "files", "unreserve"})},
	} {
		t.Run(tc.step, func(t *testing.T) {
			f := newNodeDeleteFake()
			f.errs[tc.step] = errLifecycleDisk
			lifecycleRefusal{KindConflict, "", errLifecycleDisk}.check(t, f.deleteNode(t, NodeDeletion{}))
			f.wantCalls(t, tc.calls...)
		})
	}
}

// An uninstall that did not run or was not confirmed removes nothing. Its
// error is told as text and is not the refusal's cause: a credential that is
// gone is not a missing node.
func TestNodeDeleteUninstallFailures(t *testing.T) {
	last := len(nodeUninstallSteps) - 1
	for _, tc := range []struct {
		name   string
		step   string
		err    error
		detail string
		steps  []string
	}{
		{"credential", nodeUninstallSteps[last-1], store.ErrNotFound, "read node SSH credentials: not found", nodeUninstallSteps[:last]},
		{"uninstall", nodeUninstallSteps[last], store.ErrNotFound, "not found", nodeUninstallSteps},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newNodeDeleteFake()
			f.errs[tc.step] = tc.err
			err := f.deleteNode(t, NodeDeletion{})
			wantNodeRefusal(t, err, KindConflict, messages.ErrorNodeUninstallUnconfirmed, nodeUnconfirmedText+tc.detail, map[string]any{"detail": tc.detail})
			if errors.Is(err, tc.err) {
				t.Error("the refusal is the uninstall's error")
			}
			f.wantCalls(t, slices.Concat(nodePreviewSteps, tc.steps, []string{"unreserve"})...)
		})
	}

	t.Run("no uninstaller", func(t *testing.T) {
		f := newNodeDeleteFake()
		err := NewNodeDeleter(f, nil, nil).Delete(lifecycleRequest(t), "node-4", NodeDeletion{})
		const detail = "SSH agent uninstaller is not configured"
		wantNodeRefusal(t, err, KindConflict, messages.ErrorNodeUninstallUnconfirmed, nodeUnconfirmedText+detail, map[string]any{"detail": detail})
		f.wantCalls(t, slices.Concat(nodePreviewSteps, []string{"reserve 4", "files", "unreserve"})...)
	})
}

// A removal refused or failed after the uninstall says that the agent is
// gone, keeps the kind of its cause and releases no directories.
func TestNodeDeleteFailuresAfterTheUninstall(t *testing.T) {
	by := store.Deleter{Tenant: 1}
	named := store.NodeInUse([]store.DeploymentReference{idleReference(9, 1)}, by)
	gone := func(refused *store.InUseError) map[string]any {
		params := refused.Params(1)
		params["agent_uninstalled"] = true
		return params
	}
	cleanup := func(err error) (string, map[string]any) {
		return nodeCleanupFaultText + err.Error(), map[string]any{"detail": err.Error()}
	}
	diskText, diskParams := cleanup(errLifecycleDisk)
	goneText, goneParams := cleanup(store.ErrNotFound)
	pendingText, pendingParams := cleanup(store.ErrCacheDeletionPending)
	for _, tc := range []struct {
		name   string
		err    error
		kind   Kind
		code   string
		text   string
		params map[string]any
	}{
		{"named meanwhile", named, KindConflict, messages.ErrorNodeInUse, nodeInUseText, gone(named)},
		{"instance placed meanwhile", store.NodeHasInstances(1), KindConflict, messages.ErrorNodeDeleteHasInstances,
			"stop deployments before deleting the node", gone(store.NodeHasInstances(1))},
		{"write failed", errLifecycleDisk, KindConflict, messages.ErrorNodeDeleteCleanupFailed, diskText, diskParams},
		{"node gone meanwhile", store.ErrNotFound, KindNotFound, messages.ErrorNodeDeleteCleanupFailed, goneText, goneParams},
		{"cache deletion meanwhile", store.ErrCacheDeletionPending, KindConflict, messages.ErrorNodeDeleteCleanupFailed, pendingText, pendingParams},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newNodeDeleteFake()
			f.errs["delete node-4"] = tc.err
			err := f.deleteNode(t, NodeDeletion{By: by})
			wantNodeRefusal(t, err, tc.kind, tc.code, tc.text, tc.params)
			if !errors.Is(err, tc.err) {
				t.Errorf("%v does not wrap its cause", err)
			}
			f.wantCalls(t, slices.Concat(nodePreviewSteps, nodeUninstallSteps, []string{"delete node-4", "unreserve"})...)
		})
	}
}
