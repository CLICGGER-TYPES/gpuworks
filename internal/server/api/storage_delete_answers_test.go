package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"gorm.io/gorm"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/nodelabel"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/version"
)

const (
	storageNoRPC      = `{"code":"NODE_RPC_UNAVAILABLE","error":"node RPC is not configured"}`
	storageNoWriter   = `{"code":"STORAGE_NOT_WRITABLE","error":"no online node can write to this storage"}`
	storageUnreadable = `{"code":"INTERNAL_ERROR","error":"injected read failure"}`
)

// storageNodeSteps records, in order, what a request asked of the nodes.
type storageNodeSteps struct {
	steps  []string
	online func(uuid string) bool
	fail   error // what every call answers, nil for reply
	reply  string
}

func (s *storageNodeSteps) configure(d *Deps) {
	d.Online = func(uuid string) bool { return s.online == nil || s.online(uuid) }
	d.CallNode = func(_ context.Context, uuid, method string, _ any) (json.RawMessage, error) {
		s.steps = append(s.steps, method+" "+uuid)
		if s.fail != nil {
			return nil, s.fail
		}
		if s.reply != "" {
			return json.RawMessage(s.reply), nil
		}
		return json.RawMessage(`{"peers":[]}`), nil
	}
	d.NodeSync = nodeSyncCallbacks{full: func(uuid string) error {
		s.steps = append(s.steps, "sync "+uuid)
		return nil
	}}
}

func (s *storageNodeSteps) want(t *testing.T, want ...string) {
	t.Helper()
	if !slices.Equal(s.steps, want) {
		t.Fatalf("nodes were asked %q, want %q", s.steps, want)
	}
}

func (f *storageDeleteFixture) wantAnswer(method, path string, status int, body string) {
	f.t.Helper()
	if got := strings.TrimSpace(string(f.request(method, path, status))); got != body {
		f.t.Fatalf("%s %s answered %s, want %s", method, path, got, body)
	}
}

func (f *storageDeleteFixture) targetPath() string {
	return fmt.Sprintf("/api/v1/storages/%d", f.target.ID)
}

// breakReads fails every read of table until the returned function is called.
func (f *storageDeleteFixture) breakReads(table string) (heal func()) {
	f.t.Helper()
	name := "test:storage_answers_" + table
	dbs := []*gorm.DB{f.st.DB()}
	if f.st.ReadDB() != f.st.DB() {
		dbs = append(dbs, f.st.ReadDB())
	}
	for _, db := range dbs {
		if err := db.Callback().Query().Before("gorm:query").Register(name, func(tx *gorm.DB) {
			if tx.Statement.Table == table {
				_ = tx.AddError(errors.New("injected read failure"))
			}
		}); err != nil {
			f.t.Fatal(err)
		}
	}
	return func() {
		f.t.Helper()
		for _, db := range dbs {
			if err := db.Callback().Query().Remove(name); err != nil {
				f.t.Fatal(err)
			}
		}
	}
}

// addNode registers another node the storage applies to, ready on it, and
// writable when writable is set.
func (f *storageDeleteFixture) addNode(uuid string, writable bool) {
	f.t.Helper()
	node, err := f.st.RegisterNode(uuid, store.HashToken(uuid), uuid)
	if err != nil {
		f.t.Fatal(err)
	}
	statuses := slices.Clone(f.statuses)
	for i := range statuses {
		statuses[i].Writable = writable
	}
	if err := f.st.ApplyStorageStatus(node.ID, proto.StorageStatusReport{Storages: statuses}); err != nil {
		f.t.Fatal(err)
	}
}

// Each refusal's whole body. What still uses the storage is answered before
// that it is the default, and a refusal reaches no node and removes nothing.
func TestStorageDeleteRefusalAnswers(t *testing.T) {
	makeDefault := func(f *storageDeleteFixture) {
		isDefault := true
		if _, err := f.st.UpdateStorage(f.target.ID, store.StoragePatch{IsDefault: &isDefault}); err != nil {
			f.t.Fatal(err)
		}
	}
	pin := func(f *storageDeleteFixture, tenant store.TenantID, owner uint, name string) uint {
		dep, err := createDeploymentWithRequirements(f.st, &store.Deployment{Name: name, ServedName: name, TenantID: tenant, OwnerAccountID: owner},
			nodelabel.Requirements{nodelabel.KeyStorage: {fmt.Sprint(f.target.ID)}})
		if err != nil {
			f.t.Fatal(err)
		}
		return dep.ID
	}
	const inUse = `{"code":"STORAGE_IN_USE","error":"storage is used by %d deployment(s) and 0 instance(s)","params":{"deployment_count":%[1]d,"deployments":[{"id":%d,"name":"pinned"}],"instance_count":0,"instances":[]}}`
	for _, tc := range []struct {
		name string
		edit func(*storageDeleteFixture) string
	}{
		{"default", func(f *storageDeleteFixture) string {
			makeDefault(f)
			return `{"code":"STORAGE_IS_DEFAULT","error":"the default storage cannot be deleted until another storage is set as the default"}`
		}},
		{"default and in use", func(f *storageDeleteFixture) string {
			makeDefault(f)
			return fmt.Sprintf(inUse, 1, pin(f, 0, 0, "pinned"))
		}},
		{"in use by another tenant too", func(f *storageDeleteFixture) string {
			if err := f.st.DB().Create(&store.Tenant{ID: 2, Slug: "second", Name: "Second"}).Error; err != nil {
				f.t.Fatal(err)
			}
			carol, _, err := f.st.InTenant(2).CreateExternalUser("carol", "acme", "corp:9")
			if err != nil {
				f.t.Fatal(err)
			}
			own := pin(f, 0, 0, "pinned")
			pin(f, 2, carol.ID, "hidden")
			return fmt.Sprintf(inUse, 2, own)
		}},
		{"cache deletion unconfirmed", func(f *storageDeleteFixture) string {
			if err := f.st.DB().Model(f.target).Update("type", proto.StorageNFSCache).Error; err != nil {
				f.t.Fatal(err)
			}
			if _, err := f.st.UpsertModelFile(&store.ModelFile{ModelID: f.model("cached", f.target).ID, StorageID: f.target.ID,
				NodeID: f.node.ID, Path: "/cache/cached", State: proto.MFDeleting, TransferID: "unconfirmed"}); err != nil {
				f.t.Fatal(err)
			}
			return `{"code":"CACHE_DELETION_PENDING","error":"cache deletion is awaiting confirmation; retry cache cleanup before reusing this model file"}`
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			nodes := &storageNodeSteps{}
			f := newStorageDeleteFixture(t, nodes.configure)
			f.wantAnswer(http.MethodDelete, f.targetPath(), http.StatusConflict, tc.edit(f))
			nodes.want(t)
			f.expectStorage(f.target, http.StatusOK)
		})
	}
	t.Run("missing", func(t *testing.T) {
		nodes := &storageNodeSteps{}
		f := newStorageDeleteFixture(t, nodes.configure)
		f.wantAnswer(http.MethodDelete, "/api/v1/storages/9999", http.StatusNotFound, lifecycleMissing)
		nodes.want(t)
	})
}

// Every read a delete makes comes before its write: one that fails is a
// server failure, and nothing is removed or asked of a node.
func TestStorageDeleteReadFailureAnswers(t *testing.T) {
	for _, table := range []string{"storages", "model_files", "nodes", "storage_node_states"} {
		t.Run(table, func(t *testing.T) {
			nodes := &storageNodeSteps{}
			f := newStorageDeleteFixture(t, nodes.configure)
			m := f.model("only", f.target)
			heal := f.breakReads(table)
			f.wantAnswer(http.MethodDelete, f.targetPath(), http.StatusInternalServerError, storageUnreadable)
			heal()
			nodes.want(t)
			f.expectStorage(f.target, http.StatusOK)
			f.expectModel(m, true)
			f.expectFileStorages(m, f.target.ID)
		})
	}
}

// Once the storage is gone, this installation's heartbeat is withdrawn
// through a connected node that can write the storage, and then every
// connected node the storage applied to is synced, the newest first.
func TestStorageDeleteTellsConnectedNodesInOrder(t *testing.T) {
	nodes := &storageNodeSteps{online: func(uuid string) bool { return uuid != "storage-reader" }}
	var logs bytes.Buffer
	var asked []proto.StoragePeersParams
	var f *storageDeleteFixture
	gone := func() {
		if _, err := f.st.StorageByID(f.target.ID); !errors.Is(err, store.ErrNotFound) {
			t.Errorf("a node was asked before the storage was gone: %v", err)
		}
	}
	f = newStorageDeleteFixture(t, nodes.configure, func(d *Deps) {
		d.Log = slog.New(slog.NewTextHandler(&logs, nil))
		call, sync := d.CallNode, d.NodeSync.(nodeSyncCallbacks).full
		d.CallNode = func(ctx context.Context, uuid, method string, params any) (json.RawMessage, error) {
			gone()
			if deadline, ok := ctx.Deadline(); !ok || time.Until(deadline) > 15*time.Second {
				t.Errorf("a heartbeat call may last until %v", deadline)
			}
			asked = append(asked, params.(proto.StoragePeersParams))
			return call(ctx, uuid, method, params)
		}
		d.NodeSync = nodeSyncCallbacks{full: func(uuid string) error { gone(); return sync(uuid) }}
	})
	f.addNode("reads-only", false)
	f.addNode("second-writer", true)
	f.addNode("third-writer", true)
	identity := controlPlaneIdentityOf(t, f.st)
	f.wantAnswer(http.MethodDelete, f.targetPath(), http.StatusNoContent, "")
	nodes.want(t, proto.RPCStoragePeers+" second-writer", "sync third-writer", "sync second-writer", "sync reads-only")
	want := proto.StoragePeersParams{StorageID: f.target.ID, ControlPlaneID: identity.ID, ControlPlaneName: identity.Name,
		Version: version.Version, FreshSeconds: 300, Remove: true}
	if len(asked) != 1 || asked[0] != want {
		t.Fatalf("heartbeat calls = %+v, want %+v", asked, want)
	}
	if logs.Len() != 0 {
		t.Fatalf("a clean delete logged %s", logs.String())
	}
}

// A local storage has no heartbeat to withdraw, and neither has a shared one
// no connected node can write: only the sync reaches the nodes. Without node
// RPC the heartbeat stays, which is logged, and the delete stands.
func TestStorageDeleteWithoutAHeartbeatCall(t *testing.T) {
	for _, tc := range []struct {
		name  string
		edit  func(*storageDeleteFixture)
		deps  func(*Deps)
		steps []string
		log   string
	}{
		{name: "local", edit: func(f *storageDeleteFixture) {
			if err := f.st.DB().Model(f.target).Update("type", proto.StorageLocal).Error; err != nil {
				f.t.Fatal(err)
			}
		}, steps: []string{"sync storage-reader"}},
		{name: "no connected node", deps: func(d *Deps) { d.Online = func(string) bool { return false } }},
		{name: "no node RPC", deps: func(d *Deps) { d.CallNode = nil }, steps: []string{"sync storage-reader"}, log: "node RPC is not configured"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			nodes := &storageNodeSteps{}
			var logs bytes.Buffer
			f := newStorageDeleteFixture(t, nodes.configure, func(d *Deps) {
				d.Log = slog.New(slog.NewTextHandler(&logs, nil))
				if tc.deps != nil {
					tc.deps(d)
				}
			})
			if tc.edit != nil {
				tc.edit(f)
			}
			f.wantAnswer(http.MethodDelete, f.targetPath(), http.StatusNoContent, "")
			nodes.want(t, tc.steps...)
			if tc.log == "" && logs.Len() != 0 || !strings.Contains(logs.String(), tc.log) {
				t.Fatalf("logged %q, want %q", logs.String(), tc.log)
			}
			f.expectStorage(f.target, http.StatusNotFound)
		})
	}
}

// The whole answer of listing the control planes on a storage. Whatever
// stops it but the installation's identity is a conflict, a failed read of
// the nodes that can write the storage too.
func TestStorageControlPlanesAnswers(t *testing.T) {
	peers := proto.RPCStoragePeers + " storage-reader"
	for _, tc := range []struct {
		name   string
		nodes  storageNodeSteps
		deps   func(*Deps)
		local  bool
		broken string
		status int
		body   string
		steps  []string
	}{
		{name: "listed", nodes: storageNodeSteps{reply: `{"peers":[{"id":"cp-2","name":"second","version":"v1","last_seen_seconds":7,"fresh":true},{"id":"cp-3","name":"third","last_seen_seconds":900,"fresh":false}]}`},
			status: http.StatusOK, steps: []string{peers},
			body: `{"items":[{"id":"cp-2","name":"second","version":"v1","last_seen_seconds":7,"fresh":true},{"id":"cp-3","name":"third","last_seen_seconds":900,"fresh":false}],"total":2}`},
		{name: "none", status: http.StatusOK, steps: []string{peers}, body: `{"items":[],"total":0}`},
		{name: "local", local: true, status: http.StatusOK, body: `{"items":[],"total":0}`},
		{name: "no node RPC", deps: func(d *Deps) { d.CallNode = nil }, status: http.StatusConflict, body: storageNoRPC},
		{name: "no connected writer", nodes: storageNodeSteps{online: func(string) bool { return false }}, status: http.StatusConflict, body: storageNoWriter},
		{name: "no writer answers", nodes: storageNodeSteps{fail: errors.New("agent disconnected")}, status: http.StatusConflict, steps: []string{peers}, body: storageNoWriter},
		{name: "writers unreadable", broken: "storage_node_states", status: http.StatusConflict, body: `{"code":"CONFLICT","error":"injected read failure"}`},
		{name: "storage unreadable", broken: "storages", status: http.StatusInternalServerError, body: storageUnreadable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			nodes := tc.nodes
			f := newStorageDeleteFixture(t, nodes.configure, func(d *Deps) {
				if tc.deps != nil {
					tc.deps(d)
				}
			})
			if tc.local {
				if err := f.st.DB().Model(f.target).Update("type", proto.StorageLocal).Error; err != nil {
					t.Fatal(err)
				}
			}
			if tc.broken != "" {
				f.breakReads(tc.broken)
			}
			f.wantAnswer(http.MethodGet, f.targetPath()+"/control-planes", tc.status, tc.body)
			nodes.want(t, tc.steps...)
		})
	}
	f := newStorageDeleteFixture(t)
	f.wantAnswer(http.MethodGet, "/api/v1/storages/9999/control-planes", http.StatusNotFound, lifecycleMissing)
}

// Deleting a model's copy on a shared storage asks for the other control
// planes first; when they cannot be listed the copy stays and no file is
// removed.
func TestModelCopyDeleteNeedsTheControlPlanes(t *testing.T) {
	peers := proto.RPCStoragePeers + " storage-reader"
	for _, tc := range []struct {
		name  string
		nodes storageNodeSteps
		noRPC bool
		body  string
		steps []string
	}{
		{name: "no node RPC", noRPC: true, body: storageNoRPC},
		{name: "no connected writer", nodes: storageNodeSteps{online: func(string) bool { return false }}, body: storageNoWriter},
		{name: "no writer answers", nodes: storageNodeSteps{fail: errors.New("agent disconnected")}, body: storageNoWriter, steps: []string{peers}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			nodes := tc.nodes
			f := newStorageDeleteFixture(t, nodes.configure, func(d *Deps) {
				if tc.noRPC {
					d.CallNode = nil
				}
			})
			m := f.model("shared-copy", f.target)
			f.wantAnswer(http.MethodDelete, fmt.Sprintf("/api/v1/models/%d/storages/%d?force=1", m.ID, f.target.ID), http.StatusConflict, tc.body)
			nodes.want(t, tc.steps...)
			f.expectFileStorages(m, f.target.ID)
		})
	}
}
