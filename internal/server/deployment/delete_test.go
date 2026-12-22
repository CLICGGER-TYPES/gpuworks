package deployment

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"slices"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/deploy"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// An accepted delete is written once: asked for again while the controller
// carries it out, it is accepted and writes nothing. It reaches no node.
func TestDeleteTwiceIsWrittenOnce(t *testing.T) {
	f := newLifecycleFake(store.DeployActive)
	deleter := NewDeleter(f, f, lifecycleReleaser{f}, nil)
	if err := deleter.Delete(lifecycleRequest(t), 7); err != nil {
		t.Fatal(err)
	}
	f.wantCalls(t, "read", "state deleting")
	f.calls = nil
	if err := deleter.Delete(lifecycleRequest(t), 7); err != nil {
		t.Fatal(err)
	}
	f.wantCalls(t, "read")
	if f.dep.State != store.DeployDeleting || f.gone {
		t.Fatalf("state = %s, gone %v", f.dep.State, f.gone)
	}
}

func TestDeleteRefusals(t *testing.T) {
	for _, tc := range []struct {
		name  string
		id    uint
		edit  func(*lifecycleFake)
		want  lifecycleRefusal
		calls []string
	}{
		{"missing", 99, nil, lifecycleRefusal{KindNotFound, "", store.ErrNotFound}, []string{"read"}},
		{"another tenant's", 7, func(f *lifecycleFake) { f.foreign = true }, lifecycleRefusal{KindNotFound, "", store.ErrNotFound}, []string{"read"}},
		{"unreadable", 7, func(f *lifecycleFake) { f.readErr = errLifecycleDisk }, lifecycleRefusal{KindNotFound, "", errLifecycleDisk}, []string{"read"}},
		{"deleted before the write", 7, func(f *lifecycleFake) { f.writeErr = store.ErrNotFound }, lifecycleRefusal{KindNotFound, "", store.ErrNotFound}, []string{"read", "state deleting"}},
		{"failed write", 7, func(f *lifecycleFake) { f.writeErr = errLifecycleDisk }, lifecycleRefusal{KindInternal, "", errLifecycleDisk}, []string{"read", "state deleting"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newLifecycleFake(store.DeployActive)
			if tc.edit != nil {
				tc.edit(f)
			}
			tc.want.check(t, NewDeleter(f, f, lifecycleReleaser{f}, nil).Delete(lifecycleRequest(t), tc.id))
			f.wantCalls(t, tc.calls...)
		})
	}
}

// lifecycleDirsSnapshot is a catalog selection that declares one managed
// directory.
func lifecycleDirsSnapshot(t *testing.T) string {
	t.Helper()
	snapshot, err := deploy.CatalogSelection{Dirs: []deploy.ManagedDir{{Name: "state", MountPath: "/state", LimitBytes: 1 << 20}}}.Encode()
	if err != nil {
		t.Fatal(err)
	}
	return string(snapshot)
}

// A force delete reads which nodes to tell while the instances are still
// there, removes the record, and only then syncs each node once and releases
// the directories, all on the request's context. What it cannot read or
// reach never stops it.
func TestForceDeleteOrder(t *testing.T) {
	onNodes := func(ids ...uint) func(*lifecycleFake) {
		return func(f *lifecycleFake) {
			f.insts = nil
			for _, id := range ids {
				f.insts = append(f.insts, store.Instance{DeploymentID: 7, NodeID: id})
			}
		}
	}
	for _, tc := range []struct {
		name  string
		edit  func(*lifecycleFake)
		dirs  bool // the snapshot declares managed directories
		plain bool // the sync cannot release them
		calls []string
	}{
		{name: "one node", calls: []string{"read", "instances", "node 1", "delete", "sync node-1"}},
		{name: "already being deleted", edit: func(f *lifecycleFake) { f.dep.State = store.DeployDeleting }, calls: []string{"read", "instances", "node 1", "delete", "sync node-1"}},
		{name: "no instance", edit: onNodes(), calls: []string{"read", "instances", "delete"}},
		{name: "two instances on one node", edit: onNodes(1, 1), calls: []string{"read", "instances", "node 1", "node 1", "delete", "sync node-1"}},
		{name: "two nodes", edit: onNodes(1, 2), calls: []string{"read", "instances", "node 1", "node 2", "delete", "sync node-1", "sync node-2"}},
		{name: "unreadable instances", edit: func(f *lifecycleFake) { f.instancesErr = errLifecycleDisk }, dirs: true, calls: []string{"read", "instances", "delete", "release 7"}},
		{name: "one node unreadable", edit: func(f *lifecycleFake) {
			onNodes(1, 2)(f)
			f.nodeErrs = map[uint]error{1: errLifecycleDisk}
		}, calls: []string{"read", "instances", "node 1", "node 2", "delete", "sync node-2"}},
		{name: "one node gone", edit: onNodes(9, 2), calls: []string{"read", "instances", "node 9", "node 2", "delete", "sync node-2"}},
		{name: "node without a UUID", edit: onNodes(3), calls: []string{"read", "instances", "node 3", "delete"}},
		{name: "unreachable node, no log", edit: func(f *lifecycleFake) { f.syncErrs = map[string]error{"node-1": errLifecycleDisk} }, dirs: true,
			calls: []string{"read", "instances", "node 1", "delete", "sync node-1", "release 7"}},
		{name: "directories", dirs: true, calls: []string{"read", "instances", "node 1", "delete", "sync node-1", "release 7"}},
		{name: "directories the sync cannot release", dirs: true, plain: true, calls: []string{"read", "instances", "node 1", "delete", "sync node-1"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newLifecycleFake(store.DeployActive)
			if tc.dirs {
				f.dep.CatalogSelectionSnapshot = lifecycleDirsSnapshot(t)
			}
			if tc.edit != nil {
				tc.edit(f)
			}
			var sync DesiredStateSync = lifecycleReleaser{f}
			if tc.plain {
				sync = f
			}
			if err := NewDeleter(f, f, sync, nil).ForceDelete(lifecycleRequest(t), 7); err != nil {
				t.Fatal(err)
			}
			if !f.gone {
				t.Fatal("the record is still there")
			}
			// The nodes are synced in no particular order.
			if at := slices.Index(f.calls, "delete") + 1; at > 0 {
				end := at
				for end < len(f.calls) && f.calls[end] != "release 7" {
					end++
				}
				slices.Sort(f.calls[at:end])
			}
			f.wantCalls(t, tc.calls...)
		})
	}
}

// A node that cannot be reached is logged by name and the others are still
// told; a server without a sync removes a record that ran nowhere.
func TestForceDeleteLogsAnUnreachableNode(t *testing.T) {
	f := newLifecycleFake(store.DeployActive)
	f.insts = append(f.insts, store.Instance{DeploymentID: 7, NodeID: 2})
	f.syncErrs = map[string]error{"node-1": errLifecycleDisk}
	var logged bytes.Buffer
	if err := NewDeleter(f, f, f, slog.New(slog.NewJSONHandler(&logged, nil))).ForceDelete(lifecycleRequest(t), 7); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(f.calls, "sync node-1") || !slices.Contains(f.calls, "sync node-2") {
		t.Fatalf("steps = %q, want both nodes synced", f.calls)
	}
	var line map[string]any
	if err := json.Unmarshal(logged.Bytes(), &line); err != nil {
		t.Fatalf("%v: want one line, got %q", err, logged.String())
	}
	delete(line, "time")
	want := map[string]any{"level": "WARN", "msg": "force delete: could not re-sync node to reap the container", "deployment": float64(7), "node": "node-1", "err": errLifecycleDisk.Error()}
	if len(line) != len(want) {
		t.Fatalf("logged %v, want %v", line, want)
	}
	for key, value := range want {
		if line[key] != value {
			t.Fatalf("logged %v, want %v", line, want)
		}
	}

	f = newLifecycleFake(store.DeployActive)
	f.insts = nil
	f.dep.CatalogSelectionSnapshot = lifecycleDirsSnapshot(t)
	if err := NewDeleter(f, f, nil, nil).ForceDelete(lifecycleRequest(t), 7); err != nil || !f.gone {
		t.Fatalf("without a sync: gone %v, %v", f.gone, err)
	}
}

// A force delete that did not remove the record tells no node anything: the
// deployment is still live. A record gone by then is the server's own
// failure too, unlike in an ordinary delete.
func TestForceDeleteRefusals(t *testing.T) {
	tried := []string{"read", "instances", "node 1", "delete"}
	for _, tc := range []struct {
		name  string
		id    uint
		edit  func(*lifecycleFake)
		want  lifecycleRefusal
		calls []string
	}{
		{"missing", 99, nil, lifecycleRefusal{KindNotFound, "", store.ErrNotFound}, []string{"read"}},
		{"another tenant's", 7, func(f *lifecycleFake) { f.foreign = true }, lifecycleRefusal{KindNotFound, "", store.ErrNotFound}, []string{"read"}},
		{"unreadable", 7, func(f *lifecycleFake) { f.readErr = errLifecycleDisk }, lifecycleRefusal{KindNotFound, "", errLifecycleDisk}, []string{"read"}},
		{"failed delete", 7, func(f *lifecycleFake) { f.writeErr = errLifecycleDisk }, lifecycleRefusal{KindInternal, "", errLifecycleDisk}, tried},
		{"deleted before the write", 7, func(f *lifecycleFake) { f.writeErr = store.ErrNotFound }, lifecycleRefusal{KindInternal, "", store.ErrNotFound}, tried},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newLifecycleFake(store.DeployActive)
			f.dep.CatalogSelectionSnapshot = lifecycleDirsSnapshot(t)
			if tc.edit != nil {
				tc.edit(f)
			}
			tc.want.check(t, NewDeleter(f, f, lifecycleReleaser{f}, nil).ForceDelete(lifecycleRequest(t), tc.id))
			f.wantCalls(t, tc.calls...)
		})
	}
}
