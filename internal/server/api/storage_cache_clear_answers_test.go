package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"gorm.io/gorm"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// cacheClearing is an nfs_cache storage with files cached on nodes, and the
// DELETE /storages/{id}/cache that clears them. asked is every deletion a
// node was asked for, in order; answer is what a node says to one, nil for
// nodes that confirm.
type cacheClearing struct {
	*storageDeleteFixture
	cache   *store.Storage
	offline map[string]bool
	asked   []string
	answer  func(uuid string, ask map[string]string) (json.RawMessage, error)
}

func newCacheClearing(t *testing.T, configure ...func(*Deps)) *cacheClearing {
	t.Helper()
	f := &cacheClearing{offline: map[string]bool{}}
	f.storageDeleteFixture = newStorageDeleteFixture(t, append([]func(*Deps){func(d *Deps) {
		d.Online = func(uuid string) bool { return !f.offline[uuid] }
		d.CallNode = f.call
	}}, configure...)...)
	cache, err := f.st.CreateStorage(&store.Storage{Name: "cache", Type: proto.StorageNFSCache, Enabled: true, AllNodes: true,
		Export: "nfs.test:/cache"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	f.cache = cache
	return f
}

func (f *cacheClearing) clearPath() string {
	return fmt.Sprintf("/api/v1/storages/%d/cache", f.cache.ID)
}

func confirmEviction(ask map[string]string) (json.RawMessage, error) {
	return json.Marshal(map[string]any{"removed": true, "path": ask["path"], "eviction_id": ask["eviction_id"]})
}

func (f *cacheClearing) call(ctx context.Context, uuid, method string, params any) (json.RawMessage, error) {
	ask, ok := params.(map[string]string)
	if method != proto.RPCCacheEvict || !ok || len(ask) != 2 || ask["eviction_id"] == "" {
		f.t.Errorf("node %s was asked %s %v", uuid, method, params)
	}
	f.asked = append(f.asked, uuid+" "+strings.TrimPrefix(ask["path"], f.cache.CachePath+"/"))
	if deadline, ok := ctx.Deadline(); !ok || time.Until(deadline) > 30*time.Second {
		f.t.Errorf("a deletion may last until %v", deadline)
	}
	node, err := f.st.NodeByUUID(uuid)
	if err != nil {
		f.t.Error(err)
		return nil, err
	}
	// The node is reserved while it deletes, and it alone.
	if release, ok := f.st.TryPinNodeCaches([]uint{node.ID}); ok {
		release()
		f.t.Errorf("a launch could use the cache of %s during a deletion", uuid)
	}
	if release, ok := f.st.TryPinNodeCaches([]uint{f.node.ID}); !ok {
		f.t.Errorf("a deletion on %s reserved another node", uuid)
	} else {
		release()
	}
	if f.answer != nil {
		return f.answer(uuid, ask)
	}
	return confirmEviction(ask)
}

// cacheNode registers a node the storage is ready on, displayed as
// host-<uuid>.
func (f *cacheClearing) cacheNode(uuid string) *store.Node {
	f.t.Helper()
	node, err := f.st.RegisterNode(uuid, store.HashToken(uuid), "host-"+uuid)
	if err != nil {
		f.t.Fatal(err)
	}
	if err := f.st.ApplyStorageStatus(node.ID, proto.StorageStatusReport{Storages: []proto.StorageStatus{
		{ID: f.cache.ID, State: proto.StorageStateReady, CachePath: f.cache.CachePath}}}); err != nil {
		f.t.Fatal(err)
	}
	return node
}

// cached is a model file on node; row gives its state and sizes. The storage
// holds the model too when backed is set, so the cache may lose it.
func (f *cacheClearing) cached(node *store.Node, name string, backed bool, row store.ModelFile) *store.ModelFile {
	f.t.Helper()
	model := f.model(node.UUID + "-" + name)
	if backed {
		if err := f.st.DB().Create(&store.ModelFile{ModelID: model.ID, StorageID: f.cache.ID, Path: model.Name, State: proto.MFPresent}).Error; err != nil {
			f.t.Fatal(err)
		}
	}
	row.ModelID, row.StorageID, row.NodeID, row.Path = model.ID, f.cache.ID, node.ID, f.cache.CachePath+"/"+name
	if err := f.st.DB().Create(&row).Error; err != nil {
		f.t.Fatal(err)
	}
	return &row
}

func (f *cacheClearing) wantAsked(want ...string) {
	f.t.Helper()
	if !slices.Equal(f.asked, want) {
		f.t.Fatalf("nodes were asked for %q, want %q", f.asked, want)
	}
}

func (f *cacheClearing) wantGone(row *store.ModelFile) {
	f.t.Helper()
	if got, err := f.st.ModelFileByID(row.ID); !errors.Is(err, store.ErrNotFound) {
		f.t.Errorf("%s is still recorded: %+v, %v", row.Path, got, err)
	}
}

func (f *cacheClearing) wantState(row *store.ModelFile, state string) {
	f.t.Helper()
	got, err := f.st.ModelFileByID(row.ID)
	if err != nil || got.State != state {
		f.t.Errorf("%s = %+v, %v, want it %s", row.Path, got, err, state)
	}
}

// wantReleased says no node is left reserved.
func (f *cacheClearing) wantReleased(nodes ...*store.Node) {
	f.t.Helper()
	for _, node := range nodes {
		release, ok := f.st.TryPinNodeCaches([]uint{node.ID})
		if !ok {
			f.t.Errorf("%s is still reserved after the clear", node.UUID)
			continue
		}
		release()
	}
}

func clearFailure(uuid, message string) string {
	return fmt.Sprintf(`{"message":%q,"node_name":%q,"node_uuid":%q}`, message, "host-"+uuid, uuid)
}

// Each refusal's whole body, in the order they are checked: the storage, its
// type, its nodes, the way to call them, the node named. None asks a node or
// changes a record.
func TestStorageCacheClearRefusalAnswers(t *testing.T) {
	const (
		notCached = `{"code":"STORAGE_TYPE_INVALID","error":"only an nfs_cache storage has node caches"}`
		outside   = `{"code":"FIELD_INVALID","error":"node is unknown or outside storage scope"}`
		// Not registered as a refusal before work on this route, so it is
		// answered as an outcome nobody knows.
		noRPC = `{"code":"CLUSTER_WRITE_OUTCOME_UNKNOWN","error":"the request may have taken effect before the cluster refused it (NODE_RPC_UNAVAILABLE); read the result back before doing it again","params":{"refused_code":"NODE_RPC_UNAVAILABLE"}}`
	)
	for _, tc := range []struct {
		name   string
		noRPC  bool
		broken string // the table that cannot be read
		path   func(*cacheClearing) string
		status int
		body   string
	}{
		{name: "missing", noRPC: true, path: func(*cacheClearing) string { return "/api/v1/storages/9999/cache" }, status: http.StatusNotFound, body: lifecycleMissing},
		{name: "storage unreadable", noRPC: true, broken: "storages", status: http.StatusInternalServerError, body: storageUnreadable},
		{name: "no node caches", noRPC: true, broken: "nodes", path: func(f *cacheClearing) string { return f.targetPath() + "/cache" }, status: http.StatusBadRequest, body: notCached},
		{name: "nodes unreadable", noRPC: true, broken: "nodes", status: http.StatusInternalServerError, body: storageUnreadable},
		{name: "no node RPC", noRPC: true, path: func(f *cacheClearing) string { return f.clearPath() + "?node_uuid=nobody" }, status: http.StatusInternalServerError, body: noRPC},
		{name: "unknown node", path: func(f *cacheClearing) string { return f.clearPath() + "?node_uuid=nobody" }, status: http.StatusBadRequest, body: outside},
		{name: "node outside the storage", path: func(f *cacheClearing) string {
			if err := f.st.DB().Model(&store.Storage{}).Where("id = ?", f.cache.ID).Update("all_nodes", false).Error; err != nil {
				f.t.Fatal(err)
			}
			return f.clearPath() + "?node_uuid=first"
		}, status: http.StatusBadRequest, body: outside},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newCacheClearing(t, func(d *Deps) {
				if tc.noRPC {
					d.CallNode = nil
				}
			})
			file := f.cached(f.cacheNode("first"), "a", true, store.ModelFile{State: proto.MFPresent, SizeBytes: 50})
			path := f.clearPath()
			if tc.path != nil {
				path = tc.path(f)
			}
			heal := func() {}
			if tc.broken != "" {
				heal = f.breakReads(tc.broken)
			}
			f.wantAnswer(http.MethodDelete, path, tc.status, tc.body)
			heal()
			f.wantAsked()
			f.wantState(file, proto.MFPresent)
			if ops, err := f.st.CacheOperations(f.cache.ID); err != nil || len(ops) != 0 {
				t.Errorf("a refused clear recorded %+v, %v", ops, err)
			}
		})
	}
}

// A clear goes node after node, the newest first, and on each deletes what
// may go and then what an earlier deletion left unconfirmed, under its old
// id. A file the storage no longer holds or that is still copied stays. The
// bytes freed are the larger of a file's size and what was downloaded.
func TestStorageCacheClearDeletesNodeAfterNode(t *testing.T) {
	f := newCacheClearing(t)
	first, second := f.cacheNode("first"), f.cacheNode("second")
	pending := f.cached(first, "pending", true, store.ModelFile{State: proto.MFDeleting, TransferID: "earlier", SizeBytes: 7})
	a := f.cached(first, "a", true, store.ModelFile{State: proto.MFPresent, SizeBytes: 50})
	alone := f.cached(first, "alone", false, store.ModelFile{State: proto.MFPresent, SizeBytes: 1000})
	copied := f.cached(first, "copied", true, store.ModelFile{State: proto.MFSyncing, TransferID: "copy", SizeBytes: 1000})
	b := f.cached(second, "b", true, store.ModelFile{State: proto.MFPresent, SizeBytes: 20, Downloaded: 30})
	ids := map[string]string{}
	f.answer = func(_ string, ask map[string]string) (json.RawMessage, error) {
		ids[strings.TrimPrefix(ask["path"], f.cache.CachePath+"/")] = ask["eviction_id"]
		return confirmEviction(ask)
	}
	f.wantAnswer(http.MethodDelete, f.clearPath(), http.StatusOK, `{"failed":[],"freed_bytes":87,"removed":3}`)
	f.wantAsked("second b", "first a", "first pending")
	if ids["pending"] != "earlier" || ids["a"] == ids["b"] {
		t.Errorf("deletions ran under %v", ids)
	}
	for _, row := range []*store.ModelFile{pending, a, b} {
		f.wantGone(row)
	}
	f.wantState(alone, proto.MFPresent)
	f.wantState(copied, proto.MFSyncing)
	f.wantReleased(first, second)
}

// A node named in the query is the only one cleared or reported on.
func TestStorageCacheClearOfOneNode(t *testing.T) {
	f := newCacheClearing(t)
	first, second := f.cacheNode("first"), f.cacheNode("second")
	a := f.cached(first, "a", true, store.ModelFile{State: proto.MFPresent, SizeBytes: 50})
	b := f.cached(second, "b", true, store.ModelFile{State: proto.MFPresent, SizeBytes: 20})
	f.offline["second"] = true
	f.wantAnswer(http.MethodDelete, f.clearPath()+"?node_uuid=%20first%20", http.StatusOK, `{"failed":[],"freed_bytes":50,"removed":1}`)
	f.wantAsked("first a")
	f.wantGone(a)
	f.wantState(b, proto.MFPresent)
}

// What fails on one node or for one file stops neither the next file nor the
// next node: the answer lists each failure beside what was cleared, and its
// code, header and access log line count the nodes and name the first.
func TestStorageCacheClearPartialFailureAnswer(t *testing.T) {
	f := newCacheClearing(t)
	fine, silent, misread, busy, away := f.cacheNode("fine"), f.cacheNode("silent"), f.cacheNode("misread"), f.cacheNode("busy"), f.cacheNode("away")
	f.cacheNode("empty")
	cleared := f.cached(fine, "a", true, store.ModelFile{State: proto.MFPresent, SizeBytes: 50})
	var unconfirmed, untouched []*store.ModelFile
	for _, file := range []string{"a", "b"} {
		unconfirmed = append(unconfirmed, f.cached(silent, file, true, store.ModelFile{State: proto.MFPresent, SizeBytes: 50}))
	}
	unconfirmed = append(unconfirmed, f.cached(misread, "a", true, store.ModelFile{State: proto.MFPresent, SizeBytes: 50}))
	for _, node := range []*store.Node{busy, away} {
		untouched = append(untouched, f.cached(node, "a", true, store.ModelFile{State: proto.MFPresent, SizeBytes: 50}))
	}
	f.offline["away"], f.offline["empty"] = true, true
	launched, ok := f.st.TryPinNodeCaches([]uint{busy.ID})
	if !ok {
		t.Fatal("could not reserve the launch")
	}
	defer launched()
	f.answer = func(uuid string, ask map[string]string) (json.RawMessage, error) {
		switch uuid {
		case "silent":
			return nil, errors.New("unlink refused")
		case "misread":
			ask = maps.Clone(ask)
			ask["path"] += "-other"
		}
		return confirmEviction(ask)
	}
	want := `{"code":"STORAGE_CACHE_CLEAR_FAILED","error":"cache could not be cleared on 4 node(s); first host-away: node is offline","failed":[` +
		strings.Join([]string{
			clearFailure("away", "node is offline"),
			clearFailure("busy", "cache is being prepared for a launch; retry later"),
			clearFailure("misread", "node did not confirm cache removal"),
			clearFailure("silent", "unlink refused"),
			clearFailure("silent", "unlink refused"),
		}, ",") + `],"freed_bytes":50,"params":{"failed":4,"node":"host-away"},"removed":1}`

	req := httptest.NewRequest(http.MethodDelete, f.clearPath(), nil)
	req.Header.Set("Authorization", "Bearer "+f.token)
	rec := httptest.NewRecorder()
	noted := &productErrorRecorder{ResponseWriter: rec}
	f.router.ServeHTTP(noted, req)
	if got := strings.TrimSpace(rec.Body.String()); rec.Code != http.StatusConflict || got != want {
		t.Fatalf("clear = %d %s\nwant 409 %s", rec.Code, got, want)
	}
	if got := rec.Header().Get(usageErrorHeader); got != "STORAGE_CACHE_CLEAR_FAILED" {
		t.Errorf("usage error header = %q", got)
	}
	if noted.code != "STORAGE_CACHE_CLEAR_FAILED" || !maps.Equal(noted.params, map[string]any{"failed": 4, "node": "host-away"}) {
		t.Errorf("the access log noted %q %v", noted.code, noted.params)
	}
	f.wantAsked("misread a", "silent a", "silent b", "fine a")
	f.wantGone(cleared)
	for _, row := range unconfirmed {
		f.wantState(row, proto.MFDeleting)
	}
	for _, row := range untouched {
		f.wantState(row, proto.MFPresent)
	}
	f.wantReleased(fine, silent, misread, away)
}

// A cache that cannot be read is its node's failure, connected or not.
func TestStorageCacheClearUnreadableCacheAnswer(t *testing.T) {
	f := newCacheClearing(t)
	first, second := f.cacheNode("first"), f.cacheNode("second")
	file := f.cached(first, "a", true, store.ModelFile{State: proto.MFPresent, SizeBytes: 50})
	f.offline["second"], f.offline[f.node.UUID] = true, true
	heal := f.breakReads("model_files")
	f.wantAnswer(http.MethodDelete, f.clearPath(), http.StatusConflict,
		`{"code":"STORAGE_CACHE_CLEAR_FAILED","error":"cache could not be cleared on 3 node(s); first host-second: injected read failure","failed":[`+
			clearFailure("second", "injected read failure")+","+clearFailure("first", "injected read failure")+
			`,{"message":"injected read failure","node_name":"storage-reader","node_uuid":"storage-reader"}],"freed_bytes":0,"params":{"failed":3,"node":"host-second"},"removed":0}`)
	heal()
	f.wantAsked()
	f.wantState(file, proto.MFPresent)
	f.wantReleased(first, second)
}

// The disk reading is withdrawn before a node is asked and again once it
// confirmed, and the record goes last: a write that fails stops there, and
// only its own text or, for the record, a fixed one is told.
func TestStorageCacheClearWriteFailureAnswers(t *testing.T) {
	for _, tc := range []struct {
		name    string
		edit    func(f *cacheClearing, file *store.ModelFile, fail *bool)
		message string
		asked   []string
		state   string
	}{
		{"disk reading before the call", func(_ *cacheClearing, _ *store.ModelFile, fail *bool) { *fail = true },
			"injected write failure", nil, proto.MFPresent},
		{"disk reading after the call", func(f *cacheClearing, _ *store.ModelFile, fail *bool) {
			f.answer = func(_ string, ask map[string]string) (json.RawMessage, error) {
				*fail = true
				return confirmEviction(ask)
			}
		}, "injected write failure", []string{"first a"}, proto.MFDeleting},
		{"record", func(f *cacheClearing, file *store.ModelFile, _ *bool) { f.failDelete("model_files", file.ID) },
			"cache index deletion failed", []string{"first a"}, proto.MFDeleting},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newCacheClearing(t)
			first := f.cacheNode("first")
			file := f.cached(first, "a", true, store.ModelFile{State: proto.MFPresent, SizeBytes: 50})
			fail := false
			if err := f.st.DB().Callback().Create().Before("gorm:create").Register("test:cache_disk", func(tx *gorm.DB) {
				if fail && tx.Statement.Table == "storage_cache_operations" {
					_ = tx.AddError(errors.New("injected write failure"))
				}
			}); err != nil {
				t.Fatal(err)
			}
			tc.edit(f, file, &fail)
			f.wantAnswer(http.MethodDelete, f.clearPath(), http.StatusConflict,
				fmt.Sprintf(`{"code":"STORAGE_CACHE_CLEAR_FAILED","error":"cache could not be cleared on 1 node(s); first host-first: %s","failed":[%s],"freed_bytes":0,"params":{"failed":1,"node":"host-first"},"removed":0}`,
					tc.message, clearFailure("first", tc.message)))
			f.wantAsked(tc.asked...)
			f.wantState(file, tc.state)
			f.wantReleased(first)
		})
	}
}
