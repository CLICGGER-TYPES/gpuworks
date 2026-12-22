package deployment

import (
	"bytes"
	"encoding/json"
	"errors"
	"log/slog"
	"reflect"
	"slices"
	"testing"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// storageFakeNodes are f's nodes with those ids, in that order.
func storageFakeNodes(t *testing.T, f *storageFake, ids ...uint) []*store.Node {
	t.Helper()
	var out []*store.Node
	for _, id := range ids {
		i := slices.IndexFunc(f.nodes, func(n store.Node) bool { return n.ID == id })
		if i < 0 {
			t.Fatalf("the fake has no node %d", id)
		}
		out = append(out, &f.nodes[i])
	}
	return out
}

// storageDeleteReads is every read of a delete of a shared storage.
var storageDeleteReads = []string{"storage", "references", "nodes", "writers"}

// A delete reads everything first, removes the storage with the models that
// have no copy elsewhere, and only then withdraws the heartbeat and syncs
// each connected node, all on the request's context.
func TestStorageDeleteOrder(t *testing.T) {
	const removed = "delete 5 []"
	synced := []string{"sync node-3", "sync node-2", "sync node-1"}
	for _, tc := range []struct {
		name  string
		edit  func(*storageFake)
		reads []string
		then  []string
	}{
		{name: "shared", then: append([]string{removed, "identity", "call node-1"}, synced...)},
		{name: "local", edit: func(f *storageFake) { f.row.Type = proto.StorageLocal },
			reads: []string{"storage", "references", "nodes"}, then: append([]string{removed}, synced...)},
		{name: "models without another copy", edit: func(f *storageFake) {
			f.refs = store.StorageModelReferences{ModelIDs: []uint{11, 12, 13}, OtherModelIDs: []uint{12}, ModelUsers: []store.Deployment{{ID: 7, ModelID: 12}}}
		}, then: append([]string{"delete 5 [11 13]", "identity", "call node-1"}, synced...)},
		{name: "no writer", edit: func(f *storageFake) { f.writable = nil }, then: append([]string{removed}, synced...)},
		{name: "writer outside the storage's nodes", edit: func(f *storageFake) { f.writable = []uint{9, 2} },
			then: append([]string{removed, "identity", "call node-2"}, synced...)},
		{name: "one node offline", edit: func(f *storageFake) { f.offline["node-1"] = true },
			then: []string{removed, "identity", "call node-2", "sync node-3", "sync node-2"}},
		{name: "every node offline", edit: func(f *storageFake) {
			f.offline = map[string]bool{"node-1": true, "node-2": true, "node-3": true}
		}, then: []string{removed}},
		{name: "first writer fails", edit: func(f *storageFake) { f.errs["call node-1"] = errLifecycleDisk },
			then: append([]string{removed, "identity", "call node-1", "call node-2"}, synced...)},
		{name: "bad reply", edit: func(f *storageFake) { f.replies["node-1"] = "" },
			then: append([]string{removed, "identity", "call node-1"}, synced...)},
		{name: "no identity", edit: func(f *storageFake) { f.errs["identity"] = errLifecycleDisk },
			then: append([]string{removed, "identity"}, synced...)},
		{name: "one node not synced", edit: func(f *storageFake) { f.errs["sync node-3"] = errLifecycleDisk },
			then: append([]string{removed, "identity", "call node-1"}, synced...)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newStorageFake()
			if tc.edit != nil {
				tc.edit(f)
			}
			if err := NewStorageDeleter(f, f.peers(), f, nil).Delete(lifecycleRequest(t), 1, 5); err != nil {
				t.Fatal(err)
			}
			reads := tc.reads
			if reads == nil {
				reads = storageDeleteReads
			}
			f.wantCalls(t, append(slices.Clone(reads), tc.then...)...)
			for _, params := range f.params {
				if !params.Remove {
					t.Fatalf("the heartbeat was refreshed, not withdrawn: %+v", params)
				}
			}
		})
	}
}

// A server that knows no sessions takes every node as connected; without a
// sync it still withdraws the heartbeat.
func TestStorageDeleteWithoutSessions(t *testing.T) {
	f := newStorageFake()
	if err := NewStorageDeleter(f, NewStoragePeers(f, nil, f.call), nil, nil).Delete(lifecycleRequest(t), 1, 5); err != nil {
		t.Fatal(err)
	}
	f.wantCalls(t, append(slices.Clone(storageDeleteReads), "delete 5 []", "identity", "call node-1")...)

	f = newStorageFake()
	if err := NewStorageDeleter(f, NewStoragePeers(f, nil, nil), f, nil).Delete(lifecycleRequest(t), 1, 5); err != nil {
		t.Fatal(err)
	}
	f.wantCalls(t, append(slices.Clone(storageDeleteReads), "delete 5 []", "sync node-3", "sync node-2", "sync node-1")...)
}

// What fails after the delete is one line that names each cause; a clean
// delete logs nothing.
func TestStorageDeleteLogsWhatTheNodesMissed(t *testing.T) {
	f := newStorageFake()
	var logged bytes.Buffer
	log := slog.New(slog.NewJSONHandler(&logged, nil))
	if err := NewStorageDeleter(f, f.peers(), f, log).Delete(lifecycleRequest(t), 1, 5); err != nil || logged.Len() != 0 {
		t.Fatalf("clean delete = %v, logged %q", err, logged.String())
	}
	f = newStorageFake()
	f.writable = []uint{1}
	f.errs["call node-1"], f.errs["sync node-2"] = errors.New("agent gone"), errors.New("sync lost")
	if err := NewStorageDeleter(f, f.peers(), f, log).Delete(lifecycleRequest(t), 1, 5); err != nil {
		t.Fatal(err)
	}
	var line map[string]any
	if err := json.Unmarshal(logged.Bytes(), &line); err != nil {
		t.Fatalf("%v: want one line, got %q", err, logged.String())
	}
	delete(line, "time")
	want := map[string]any{"level": "WARN", "msg": "storage node cleanup failed", "storage_id": float64(5),
		"error": "remove storage heartbeat through node node-1: agent gone\nsync storage state to node node-2: sync lost"}
	if !reflect.DeepEqual(line, want) {
		t.Fatalf("logged %v, want %v", line, want)
	}
}

// A refused delete stops at the step that refuses it: it removes nothing
// and reaches no node.
func TestStorageDeleteRefusals(t *testing.T) {
	tried := append(slices.Clone(storageDeleteReads), "delete 5 []")
	fails := func(step string, err error) func(*storageFake) {
		return func(f *storageFake) { f.errs[step] = err }
	}
	for _, tc := range []struct {
		name  string
		id    uint
		edit  func(*storageFake)
		want  lifecycleRefusal
		calls []string
	}{
		{"missing", 99, nil, lifecycleRefusal{KindNotFound, "", store.ErrNotFound}, tried[:1]},
		{"unreadable", 5, fails("storage", errLifecycleDisk), lifecycleRefusal{KindInternal, "", errLifecycleDisk}, tried[:1]},
		{"references unreadable", 5, fails("references", errLifecycleDisk), lifecycleRefusal{KindInternal, "", errLifecycleDisk}, tried[:2]},
		{"users unreadable", 5, func(f *storageFake) {
			f.refs.DirectUsers.InstanceUUIDs = []string{"one"}
			f.errs["in use [] [one]"] = errLifecycleDisk
		}, lifecycleRefusal{KindInternal, "", errLifecycleDisk}, []string{"storage", "references", "in use [] [one]"}},
		{"nodes unreadable", 5, fails("nodes", errLifecycleDisk), lifecycleRefusal{KindInternal, "", errLifecycleDisk}, tried[:3]},
		{"writers unreadable", 5, fails("writers", errLifecycleDisk), lifecycleRefusal{KindInternal, "", errLifecycleDisk}, tried[:4]},
		{"deleted before the writers are read", 5, fails("writers", store.ErrNotFound), lifecycleRefusal{KindNotFound, "", store.ErrNotFound}, tried[:4]},
		{"deleted before the write", 5, fails("delete 5 []", store.ErrNotFound), lifecycleRefusal{KindNotFound, "", store.ErrNotFound}, tried},
		{"default", 5, fails("delete 5 []", store.ErrStorageIsDefault), lifecycleRefusal{KindConflict, messages.ErrorStorageIsDefault, nil}, tried},
		{"cache deletion unconfirmed", 5, fails("delete 5 []", store.ErrCacheDeletionPending), lifecycleRefusal{KindConflict, messages.ErrorCacheDeletionPending, store.ErrCacheDeletionPending}, tried},
		{"failed write", 5, fails("delete 5 []", errLifecycleDisk), lifecycleRefusal{KindInternal, "", errLifecycleDisk}, tried},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newStorageFake()
			if tc.edit != nil {
				tc.edit(f)
			}
			tc.want.check(t, NewStorageDeleter(f, f.peers(), f, nil).Delete(lifecycleRequest(t), 1, tc.id))
			f.wantCalls(t, tc.calls...)
			if f.gone {
				t.Fatal("a refused delete removed the storage")
			}
		})
	}
}

// The deployments that block a delete are the storage's own users and those
// of the models that would go, each once; a model with a copy elsewhere does
// not count its users. The refusal, before the write or from it, names only
// the ones of the caller's tenant.
func TestStorageDeleteInUse(t *testing.T) {
	for _, tc := range []struct {
		name  string
		edit  func(*storageFake)
		calls []string
	}{
		{"before the write", func(f *storageFake) {
			f.refs = store.StorageModelReferences{ModelIDs: []uint{11, 12}, OtherModelIDs: []uint{12},
				ModelUsers:  []store.Deployment{{ID: 7, ModelID: 11}, {ID: 6, ModelID: 11}, {ID: 9, ModelID: 12}},
				DirectUsers: store.StorageUserIDs{DeploymentIDs: []uint{7}}}
		}, []string{"storage", "references", "in use [6 7] []"}},
		{"from the write", func(f *storageFake) { f.errs["delete 5 []"] = storageFakeInUse(6, 7) },
			append(slices.Clone(storageDeleteReads), "delete 5 []")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newStorageFake()
			tc.edit(f)
			err := NewStorageDeleter(f, f.peers(), f, nil).Delete(lifecycleRequest(t), 1, 5)
			var product *messages.ProductError
			if KindOf(err) != KindConflict || !errors.Is(err, store.ErrStorageInUse) || !errors.As(err, &product) {
				t.Fatalf("err = %v (kind %d), want a conflict", err, KindOf(err))
			}
			want := map[string]any{"deployments": []map[string]any{{"id": uint(7), "name": "d7"}}, "deployment_count": 2}
			if product.Code() != messages.ErrorStorageInUse || product.Error() != "storage is used" || !reflect.DeepEqual(product.Params(), want) {
				t.Fatalf("refused with %s %q %v, want %v", product.Code(), product.Error(), product.Params(), want)
			}
			f.wantCalls(t, tc.calls...)
			if f.gone {
				t.Fatal("a storage in use was removed")
			}
		})
	}
}
