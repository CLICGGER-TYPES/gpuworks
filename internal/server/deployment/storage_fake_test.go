package deployment

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
)

var (
	_ StorageDeleteStore = (*store.Store)(nil)
	_ StoragePeersStore  = (*store.Store)(nil)
)

// storageFake is storage 5, a shared one every node applies to, with the
// nodes newest first as the store lists them. It is what the storage use
// cases read, write, call and sync through. calls is every step in order; a
// step named in errs fails with it, and one handed another context than the
// request's, or a call without its time limit, says so.
type storageFake struct {
	row      store.Storage
	refs     store.StorageModelReferences
	nodes    []store.Node
	writable []uint // the nodes ready to write, oldest first
	offline  map[string]bool
	replies  map[string]string // what a node answers, `{"peers":[]}` when not named
	errs     map[string]error
	gone     bool
	calls    []string
	params   []proto.StoragePeersParams
}

func newStorageFake() *storageFake {
	return &storageFake{
		row:      store.Storage{ID: 5, Name: "team", Type: proto.StorageNFS},
		nodes:    []store.Node{{ID: 3, UUID: "node-3"}, {ID: 2, UUID: "node-2"}, {ID: 1, UUID: "node-1"}},
		writable: []uint{1, 2},
		offline:  map[string]bool{},
		replies:  map[string]string{},
		errs:     map[string]error{},
	}
}

func (f *storageFake) step(name string) error {
	f.calls = append(f.calls, name)
	return f.errs[name]
}

func (f *storageFake) stepIn(ctx context.Context, name string) error {
	err := f.step(name)
	if ctx.Value(lifecycleRequestKey{}) == nil {
		f.calls[len(f.calls)-1] += " outside the request"
	}
	return err
}

func (f *storageFake) wantCalls(t *testing.T, want ...string) {
	t.Helper()
	if !slices.Equal(f.calls, want) {
		t.Fatalf("steps = %q, want %q", f.calls, want)
	}
}

func (f *storageFake) online(uuid string) bool { return !f.offline[uuid] }

func (f *storageFake) peers() *StoragePeers { return NewStoragePeers(f, f.online, f.call) }

func (f *storageFake) StorageByID(id uint) (*store.Storage, error) {
	if err := f.step("storage"); err != nil {
		return nil, err
	}
	if f.gone || id != f.row.ID {
		return nil, store.ErrNotFound
	}
	row := f.row
	return &row, nil
}

func (f *storageFake) StorageModelReferences(storageID uint, excludedStates []string) (store.StorageModelReferences, error) {
	if err := f.step("references"); err != nil {
		return store.StorageModelReferences{}, err
	}
	if storageID != f.row.ID || !slices.Equal(excludedStates, StorageStatesWithoutCopy) {
		return store.StorageModelReferences{}, fmt.Errorf("references of storage %d without %v", storageID, excludedStates)
	}
	refs := f.refs
	refs.ModelIDs = slices.Clone(refs.ModelIDs)
	refs.DirectUsers.DeploymentIDs = slices.Clone(refs.DirectUsers.DeploymentIDs)
	return refs, nil
}

// StorageInUse names every deployment after its id; an even one is tenant
// 2's, an odd one tenant 1's.
func (f *storageFake) StorageInUse(users store.StorageUserIDs) error {
	if err := f.step(fmt.Sprintf("in use %v %v", users.DeploymentIDs, users.InstanceUUIDs)); err != nil {
		return err
	}
	return storageFakeInUse(users.DeploymentIDs...)
}

func storageFakeInUse(ids ...uint) *store.InUseError {
	group := store.ReferrerGroup{Kind: "deployment", Count: len(ids), Listed: true}
	for _, id := range ids {
		tenant := store.TenantID(1)
		if id%2 == 0 {
			tenant = 2
		}
		group.Items = append(group.Items, store.Referrer{ID: id, Name: fmt.Sprintf("d%d", id), Tenant: tenant})
	}
	return &store.InUseError{Code: messages.ErrorStorageInUse, Fallback: "storage is used", Referrers: []store.ReferrerGroup{group}, Err: store.ErrStorageInUse}
}

func (f *storageFake) NodesForStorage(row *store.Storage) ([]store.Node, error) {
	if err := f.step("nodes"); err != nil {
		return nil, err
	}
	if row.ID != f.row.ID {
		return nil, nil
	}
	return slices.Clone(f.nodes), nil
}

func (f *storageFake) ReadyStorageNodes(storageID uint, writable bool) ([]uint, error) {
	if err := f.step("writers"); err != nil {
		return nil, err
	}
	if storageID != f.row.ID || !writable {
		return nil, fmt.Errorf("ready nodes of storage %d, writable %v", storageID, writable)
	}
	return slices.Clone(f.writable), nil
}

func (f *storageFake) NodeByID(id uint) (*store.Node, error) {
	if err := f.step(fmt.Sprintf("node %d", id)); err != nil {
		return nil, err
	}
	for _, node := range f.nodes {
		if node.ID == id {
			return &node, nil
		}
	}
	return nil, store.ErrNotFound
}

func (f *storageFake) DeleteStorage(id uint, modelIDs ...uint) error {
	if err := f.step(fmt.Sprintf("delete %d %v", id, modelIDs)); err != nil {
		return err
	}
	f.gone = true
	return nil
}

func (f *storageFake) EnsureControlPlaneIdentity() (store.ControlPlaneIdentity, error) {
	if err := f.step("identity"); err != nil {
		return store.ControlPlaneIdentity{}, err
	}
	return store.ControlPlaneIdentity{ID: "cp-1", Name: "first"}, nil
}

func (f *storageFake) call(ctx context.Context, uuid, method string, params any) (json.RawMessage, error) {
	name := "call " + uuid
	if method != proto.RPCStoragePeers {
		name += " " + method
	}
	if deadline, ok := ctx.Deadline(); !ok || time.Until(deadline) > 15*time.Second {
		name += " without a time limit"
	}
	if p, ok := params.(proto.StoragePeersParams); ok {
		f.params = append(f.params, p)
	}
	if err := f.stepIn(ctx, name); err != nil {
		return nil, err
	}
	if reply, ok := f.replies[uuid]; ok {
		return json.RawMessage(reply), nil
	}
	return json.RawMessage(`{"peers":[]}`), nil
}

func (f *storageFake) SyncNodeContext(ctx context.Context, uuid string) error {
	return f.stepIn(ctx, "sync "+uuid)
}
