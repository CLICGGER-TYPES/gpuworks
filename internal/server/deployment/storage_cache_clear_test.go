package deployment

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/modelcache"
	"gpuworks.ai/gpuworks/internal/server/store"
)

var _ StorageCacheStore = (*store.Store)(nil)

// storageCacheFake is the storageFake's storage as an nfs_cache one, with
// what its nodes cached: files by id, of which entries and pending name the
// ones each node lists. A step named in errs fails; replies overrides what a
// node answers, a confirmation when it is not named. A deletion begun gets
// the id del-<file>, unless the file has one from an earlier attempt.
type storageCacheFake struct {
	*storageFake
	files    map[uint]store.ModelFile
	entries  map[uint][]modelcache.Entry
	pending  map[uint][]uint
	busy     map[uint]bool // reserved by a launch
	reserved map[uint]bool
	spent    int // disk invalidations, numbered in the steps
}

func newStorageCacheFake() *storageCacheFake {
	f := &storageCacheFake{
		storageFake: newStorageFake(),
		files:       map[uint]store.ModelFile{},
		entries:     map[uint][]modelcache.Entry{},
		pending:     map[uint][]uint{},
		busy:        map[uint]bool{},
		reserved:    map[uint]bool{},
	}
	f.row.Type = proto.StorageNFSCache
	f.nodes = []store.Node{{ID: 2, UUID: "node-2", Name: "second"}, {ID: 1, UUID: "node-1", Name: "first"}}
	return f
}

// evictable puts files of 10 bytes that may go on a node.
func (f *storageCacheFake) evictable(nodeID uint, ids ...uint) {
	for _, id := range ids {
		f.files[id] = store.ModelFile{ID: id, NodeID: nodeID, StorageID: f.row.ID, Path: fmt.Sprintf("/cache/m%d", id), State: proto.MFPresent, SizeBytes: 10}
		f.entries[nodeID] = append(f.entries[nodeID], modelcache.Entry{ID: id, SizeBytes: 10, Backed: true})
	}
}

func (f *storageCacheFake) clearer() *StorageCacheClearer {
	return NewStorageCacheClearer(f, f.online, f.call)
}

func (f *storageCacheFake) mine(storageID uint) error {
	if storageID != f.row.ID {
		return fmt.Errorf("asked about storage %d", storageID)
	}
	return nil
}

func (f *storageCacheFake) NodeCacheEntries(storageID, nodeID uint) ([]modelcache.Entry, error) {
	if err := errors.Join(f.step(fmt.Sprintf("entries %d", nodeID)), f.mine(storageID)); err != nil {
		return nil, err
	}
	return slices.Clone(f.entries[nodeID]), nil
}

func (f *storageCacheFake) PendingCacheDeletions(storageID, nodeID uint) ([]store.ModelFile, error) {
	if err := errors.Join(f.step(fmt.Sprintf("pending %d", nodeID)), f.mine(storageID)); err != nil {
		return nil, err
	}
	var out []store.ModelFile
	for _, id := range f.pending[nodeID] {
		out = append(out, f.files[id])
	}
	return out, nil
}

func (f *storageCacheFake) TryEvictNodeCache(nodeID uint) (func(), bool) {
	_ = f.step(fmt.Sprintf("reserve %d", nodeID))
	if f.busy[nodeID] || f.reserved[nodeID] {
		return nil, false
	}
	f.reserved[nodeID] = true
	return func() {
		_ = f.step(fmt.Sprintf("release %d", nodeID))
		delete(f.reserved, nodeID)
	}, true
}

func (f *storageCacheFake) ModelFileByID(id uint) (*store.ModelFile, error) {
	if err := f.step(fmt.Sprintf("file %d", id)); err != nil {
		return nil, err
	}
	file, ok := f.files[id]
	if !ok {
		return nil, store.ErrNotFound
	}
	return &file, nil
}

func (f *storageCacheFake) InvalidateCacheDisk(storageID, nodeID uint) error {
	f.spent++
	return errors.Join(f.step(fmt.Sprintf("disk %d #%d", nodeID, f.spent)), f.mine(storageID))
}

func (f *storageCacheFake) BeginCacheDeletion(row *store.ModelFile) (*store.ModelFile, error) {
	if err := f.step(fmt.Sprintf("begin %d", row.ID)); err != nil {
		return nil, err
	}
	file := *row
	if file.State != proto.MFDeleting {
		file.State, file.TransferID = proto.MFDeleting, fmt.Sprintf("del-%d", row.ID)
	}
	f.files[row.ID] = file
	return &file, nil
}

func (f *storageCacheFake) CompleteCacheDeletion(row *store.ModelFile) error {
	if err := f.step(fmt.Sprintf("complete %d %s", row.ID, row.TransferID)); err != nil {
		return err
	}
	delete(f.files, row.ID)
	return nil
}

func (f *storageCacheFake) call(ctx context.Context, uuid, method string, params any) (json.RawMessage, error) {
	ask, _ := params.(map[string]string)
	name := fmt.Sprintf("call %s %s %s", uuid, ask["path"], ask["eviction_id"])
	if method != proto.RPCCacheEvict || len(ask) != 2 {
		name += fmt.Sprintf(" by %s %v", method, params)
	}
	left := time.Duration(0)
	if deadline, ok := ctx.Deadline(); ok {
		left = time.Until(deadline)
	}
	if left <= 15*time.Second || left > 30*time.Second {
		name += " without its time limit"
	}
	if len(f.reserved) != 1 {
		name += " without the one reservation"
	}
	if err := f.stepIn(ctx, name); err != nil {
		return nil, err
	}
	if reply, ok := f.replies[uuid]; ok {
		return json.RawMessage(reply), nil
	}
	return json.Marshal(map[string]any{"removed": true, "path": ask["path"], "eviction_id": ask["eviction_id"]})
}

func (f *storageCacheFake) clear(t *testing.T, onlyNode string) StorageCacheCleared {
	t.Helper()
	cleared, err := f.clearer().Clear(lifecycleRequest(t), 5, onlyNode)
	if err != nil {
		t.Fatal(err)
	}
	if len(f.reserved) != 0 {
		t.Fatalf("nodes %v are still reserved", f.reserved)
	}
	return cleared
}

func wantCleared(t *testing.T, got StorageCacheCleared, removed int, freed int64, failures ...StorageCacheFailure) {
	t.Helper()
	if got.Removed != removed || got.FreedBytes != freed || !slices.Equal(got.Failures, failures) {
		t.Fatalf("cleared %+v, want %d files of %d bytes and failures %+v", got, removed, freed, failures)
	}
}

// Node after node is reserved, read, cleared and released: what may go
// first, then what an earlier deletion left unconfirmed, under its old id.
func TestStorageCacheClearOrder(t *testing.T) {
	f := newStorageCacheFake()
	f.evictable(2, 21)
	f.evictable(1, 11)
	f.files[10] = store.ModelFile{ID: 10, Path: "/cache/m10", State: proto.MFDeleting, TransferID: "earlier", SizeBytes: 3, Downloaded: 7}
	f.pending[1] = []uint{10}
	f.entries[1] = append(f.entries[1],
		modelcache.Entry{ID: 12, Backed: true, Referenced: true},
		modelcache.Entry{ID: 10, Backed: true, Transferring: true},
		modelcache.Entry{ID: 14})
	cleared := f.clear(t, "")
	wantCleared(t, cleared, 3, 27)
	if cleared.FailedNodes() != 0 {
		t.Fatalf("%d nodes failed", cleared.FailedNodes())
	}
	f.wantCalls(t, "storage", "nodes",
		"reserve 2", "entries 2", "pending 2",
		"file 21", "disk 2 #1", "begin 21", "call node-2 /cache/m21 del-21", "disk 2 #2", "complete 21 del-21",
		"release 2",
		"reserve 1", "entries 1", "pending 1",
		"file 11", "disk 1 #3", "begin 11", "call node-1 /cache/m11 del-11", "disk 1 #4", "complete 11 del-11",
		"file 10", "disk 1 #5", "begin 10", "call node-1 /cache/m10 earlier", "disk 1 #6", "complete 10 earlier",
		"release 1")
}

// One node named is the only one read; a server that knows no sessions takes
// every node as connected.
func TestStorageCacheClearOfOneNode(t *testing.T) {
	f := newStorageCacheFake()
	f.offline["node-2"] = true
	wantCleared(t, f.clear(t, "node-1"), 0, 0)
	f.wantCalls(t, "storage", "nodes", "reserve 1", "entries 1", "pending 1", "release 1")

	f = newStorageCacheFake()
	f.offline["node-2"] = true
	if _, err := NewStorageCacheClearer(f, nil, f.call).Clear(lifecycleRequest(t), 5, "node-2"); err != nil {
		t.Fatal(err)
	}
	f.wantCalls(t, "storage", "nodes", "reserve 2", "entries 2", "pending 2", "release 2")

	f = newStorageCacheFake()
	f.nodes = nil
	wantCleared(t, f.clear(t, ""), 0, 0)
	f.wantCalls(t, "storage", "nodes")
}

// An offline node is a failure only when something is cached on it or that
// cannot be read. It is not reserved, and the next node is still cleared.
func TestStorageCacheClearOfflineNode(t *testing.T) {
	failed := func(message string) []StorageCacheFailure {
		return []StorageCacheFailure{{NodeUUID: "node-2", NodeName: "second", Message: message}}
	}
	both := []string{"entries 2", "pending 2"}
	for _, tc := range []struct {
		name  string
		edit  func(*storageCacheFake)
		want  []StorageCacheFailure
		reads []string
	}{
		{"nothing cached", func(*storageCacheFake) {}, nil, both},
		{"cached", func(f *storageCacheFake) { f.evictable(2, 21) }, failed("node is offline"), both},
		{"in use", func(f *storageCacheFake) { f.entries[2] = []modelcache.Entry{{ID: 21, Referenced: true}} }, failed("node is offline"), both},
		{"deletion pending", func(f *storageCacheFake) { f.pending[2] = []uint{21} }, failed("node is offline"), both},
		{"entries unreadable", func(f *storageCacheFake) { f.errs["entries 2"] = errLifecycleDisk }, failed("disk I/O error"), both[:1]},
		{"deletions unreadable", func(f *storageCacheFake) { f.errs["pending 2"] = errLifecycleDisk }, failed("disk I/O error"), both},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newStorageCacheFake()
			f.offline["node-2"] = true
			tc.edit(f)
			wantCleared(t, f.clear(t, ""), 0, 0, tc.want...)
			f.wantCalls(t, slices.Concat([]string{"storage", "nodes"}, tc.reads, []string{"reserve 1", "entries 1", "pending 1", "release 1"})...)
		})
	}
}

// A node that cannot be reserved or read is one failure, and is released.
func TestStorageCacheClearNodeFailures(t *testing.T) {
	for _, tc := range []struct {
		name    string
		edit    func(*storageCacheFake)
		message string
		steps   []string
	}{
		{"launching", func(f *storageCacheFake) { f.busy[2] = true }, "cache is being prepared for a launch; retry later", []string{"reserve 2"}},
		{"entries unreadable", func(f *storageCacheFake) { f.errs["entries 2"] = errLifecycleDisk }, "disk I/O error", []string{"reserve 2", "entries 2", "release 2"}},
		{"deletions unreadable", func(f *storageCacheFake) { f.errs["pending 2"] = errLifecycleDisk }, "disk I/O error", []string{"reserve 2", "entries 2", "pending 2", "release 2"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newStorageCacheFake()
			f.evictable(2, 21)
			tc.edit(f)
			wantCleared(t, f.clear(t, ""), 0, 0, StorageCacheFailure{NodeUUID: "node-2", NodeName: "second", Message: tc.message})
			f.wantCalls(t, slices.Concat([]string{"storage", "nodes"}, tc.steps, []string{"reserve 1", "entries 1", "pending 1", "release 1"})...)
		})
	}
}

// A file stops at the step that fails, its record stays, and the node's next
// file is still deleted under the same reservation.
func TestStorageCacheClearFileFailures(t *testing.T) {
	steps := []string{"file 21", "disk 2 #1", "begin 21", "call node-2 /cache/m21 del-21", "disk 2 #2", "complete 21 del-21"}
	for i, step := range steps {
		t.Run(step, func(t *testing.T) {
			f := newStorageCacheFake()
			f.evictable(2, 21, 22)
			f.errs[step] = errLifecycleDisk
			message := "disk I/O error"
			if i == len(steps)-1 {
				message = "cache index deletion failed"
			}
			cleared := f.clear(t, "node-2")
			wantCleared(t, cleared, 1, 10, StorageCacheFailure{NodeUUID: "node-2", NodeName: "second", Message: message})
			if _, kept := f.files[21]; !kept {
				t.Error("a file that was not deleted lost its record")
			}
			before := 0
			if i > 0 {
				before = 1
			}
			if i > 3 {
				before = 2
			}
			f.wantCalls(t, slices.Concat([]string{"storage", "nodes", "reserve 2", "entries 2", "pending 2"}, steps[:i+1], []string{
				"file 22", fmt.Sprintf("disk 2 #%d", before+1), "begin 22", "call node-2 /cache/m22 del-22",
				fmt.Sprintf("disk 2 #%d", before+2), "complete 22 del-22", "release 2"})...)
		})
	}
}

// Only a confirmation of this very deletion counts; a path is compared as
// the node cleans it.
func TestStorageCacheClearConfirmation(t *testing.T) {
	for _, tc := range []struct {
		name, reply string
		confirmed   bool
	}{
		{"confirmed", `{"removed":true,"path":"/cache/m21","eviction_id":"del-21"}`, true},
		{"nothing", ``, false},
		{"not removed", `{"removed":false,"path":"/cache/m21","eviction_id":"del-21"}`, false},
		{"another path", `{"removed":true,"path":"/cache/m22","eviction_id":"del-21"}`, false},
		{"another deletion", `{"removed":true,"path":"/cache/m21","eviction_id":"del-22"}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newStorageCacheFake()
			f.evictable(2, 21)
			file := f.files[21]
			file.Path = "/cache//m21"
			f.files[21] = file
			f.replies["node-2"] = tc.reply
			cleared := f.clear(t, "node-2")
			if tc.confirmed {
				wantCleared(t, cleared, 1, 10)
				return
			}
			wantCleared(t, cleared, 0, 0, StorageCacheFailure{NodeUUID: "node-2", NodeName: "second", Message: "node did not confirm cache removal"})
			if f.calls[len(f.calls)-2] != "call node-2 /cache//m21 del-21" {
				t.Fatalf("steps after an unconfirmed deletion: %q", f.calls)
			}
		})
	}
}

// Failures are listed per file and counted per node.
func TestStorageCacheClearCountsFailedNodes(t *testing.T) {
	f := newStorageCacheFake()
	f.evictable(2, 21, 22)
	f.busy[1] = true
	f.replies["node-2"] = `{}`
	cleared := f.clear(t, "")
	if len(cleared.Failures) != 3 || cleared.FailedNodes() != 2 {
		t.Fatalf("%d failures on %d nodes, want 3 on 2: %+v", len(cleared.Failures), cleared.FailedNodes(), cleared.Failures)
	}
}

// A refused clear stops at the check that refuses it: it reserves no node,
// writes nothing and asks no node.
func TestStorageCacheClearRefusals(t *testing.T) {
	read := []string{"storage", "nodes"}
	for _, tc := range []struct {
		name  string
		id    uint
		node  string
		edit  func(*storageCacheFake)
		want  lifecycleRefusal
		calls []string
	}{
		{"missing", 99, "", nil, lifecycleRefusal{KindNotFound, "", store.ErrNotFound}, read[:1]},
		{"unreadable", 5, "", func(f *storageCacheFake) { f.errs["storage"] = errLifecycleDisk }, lifecycleRefusal{KindInternal, "", errLifecycleDisk}, read[:1]},
		{"no node caches", 5, "", func(f *storageCacheFake) { f.row.Type = proto.StorageNFS }, lifecycleRefusal{KindInvalid, messages.ErrorStorageTypeInvalid, nil}, read[:1]},
		{"nodes unreadable", 5, "", func(f *storageCacheFake) { f.errs["nodes"] = errLifecycleDisk }, lifecycleRefusal{KindInternal, "", errLifecycleDisk}, read},
		{"unknown node", 5, "node-9", nil, lifecycleRefusal{KindInvalid, messages.ErrorFieldInvalid, nil}, read},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newStorageCacheFake()
			f.evictable(2, 21)
			if tc.edit != nil {
				tc.edit(f)
			}
			_, err := f.clearer().Clear(lifecycleRequest(t), tc.id, tc.node)
			tc.want.check(t, err)
			f.wantCalls(t, tc.calls...)
		})
	}

	// Refused before the node named is looked for.
	f := newStorageCacheFake()
	_, err := NewStorageCacheClearer(f, f.online, nil).Clear(lifecycleRequest(t), 5, "node-9")
	lifecycleRefusal{KindInternal, messages.ErrorNodeRPCUnavailable, nil}.check(t, err)
	var refusal *messages.Refusal
	if !errors.As(err, &refusal) || refusal.RetryAfter != 0 || refusal.Error() != "node RPC is not configured" {
		t.Fatalf("err = %v, want a refusal nothing ends by itself", err)
	}
	f.wantCalls(t, read...)
}
