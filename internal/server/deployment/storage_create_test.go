package deployment

import (
	"fmt"
	"reflect"
	"slices"
	"testing"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
)

func (f *storageAddFake) creator() *StorageCreator { return NewStorageCreator(f, f.prober(), f) }

// storageToAdd is a request for a storage of type kind named team, on /srv/a.
func storageToAdd(kind string, edit func(*dto.StorageRequest)) dto.StorageRequest {
	name, dir, export := "team", "/srv/a", "h:/x"
	req := dto.StorageRequest{Name: &name, Type: &kind, Path: &dir}
	if kind == proto.StorageNFS || kind == proto.StorageNFSCache {
		req.Export = &export
	}
	if edit != nil {
		edit(&req)
	}
	return req
}

// A shared storage is probed, saved with the capacity the probe read, and
// then synced to each connected node it applies to, in that order; a local
// one is saved without a probe.
func TestStorageCreateOrder(t *testing.T) {
	f := newStorageAddFake()
	f.offline["node-2"] = true
	created, err := f.creator().Create(lifecycleRequest(t), storageToAdd(proto.StorageNFS, nil))
	if err != nil {
		t.Fatal(err)
	}
	want := store.Storage{ID: 5, Name: "team", Type: proto.StorageNFS, Enabled: true, AllNodes: true, Path: "/srv/a", Export: "h:/x", TotalBytes: 100, AvailableBytes: 40}
	if *created != want || len(f.saved) != 1 || f.saved[0] != want {
		t.Fatalf("created %+v, saved %+v, want %+v", *created, f.saved, want)
	}
	f.wantCalls(t, "denied", "fleet", "probe node-1", "save", "nodes", "sync node-3", "sync node-1")

	f = newStorageAddFake()
	if created, err = f.creator().Create(lifecycleRequest(t), storageToAdd(proto.StorageLocal, nil)); err != nil {
		t.Fatal(err)
	}
	if want := (store.Storage{ID: 5, Name: "team", Type: proto.StorageLocal, Enabled: true, AllNodes: true, Path: "/srv/a"}); *created != want {
		t.Fatalf("created %+v, want %+v", *created, want)
	}
	f.wantCalls(t, "denied", "save", "nodes", "sync node-3", "sync node-2", "sync node-1")
}

// Every field of the request is trimmed and saved, and what it leaves out
// has its default: enabled, on every node, a shared storage mounted under its
// name.
func TestStorageCreateDefinition(t *testing.T) {
	ptr := func(s string) *string { return &s }
	yes, no, limit := true, false, int64(7)
	f := newStorageAddFake()
	created, err := f.creator().Create(lifecycleRequest(t), dto.StorageRequest{Name: ptr(" team "), Type: ptr(" nfs_cache "), Enabled: &no, IsDefault: &yes, AllNodes: &no,
		Path: ptr(" /srv/a "), Export: ptr(" h:/x "), MountOptions: ptr(" vers=4.1 "), CachePath: ptr(" /srv/c "), CacheMaxBytes: &limit,
		Targets: &[]dto.StorageTarget{{NodeUUID: "node-3", Existing: true}, {LabelKey: "pool", LabelValue: "a"}}})
	if err != nil {
		t.Fatal(err)
	}
	want := store.Storage{ID: 5, Name: "team", Type: proto.StorageNFSCache, IsDefault: true, Path: "/srv/a", Export: "h:/x", MountOptions: "vers=4.1",
		CachePath: "/srv/c", CacheMaxBytes: 7, TotalBytes: 100, AvailableBytes: 40}
	if *created != want {
		t.Fatalf("created %+v, want %+v", *created, want)
	}
	if targets := []store.StorageNode{{NodeID: 3, Existing: true}, {LabelKey: "pool", LabelValue: "a"}}; !reflect.DeepEqual(f.savedTargets, targets) {
		t.Fatalf("saved targets %+v, want %+v", f.savedTargets, targets)
	}
	f.wantCalls(t, "node node-3", "denied", "fleet", "probe node-2", "save", "nodes", "sync node-3", "sync node-2", "sync node-1")

	f = newStorageAddFake()
	if created, err = f.creator().Create(lifecycleRequest(t), storageToAdd(proto.StorageSharedDir, func(req *dto.StorageRequest) { req.Path = nil })); err != nil {
		t.Fatal(err)
	}
	if created.Path != "/mnt/gpuworks/team" || f.probed[0].Path != "/mnt/gpuworks/team" {
		t.Fatalf("saved %q, probed %q", created.Path, f.probed[0].Path)
	}
}

// A storage no node can write is saved, disabled and not the default.
func TestStorageCreateReadOnly(t *testing.T) {
	yes := true
	f := newStorageAddFake()
	f.reply = `{"ok":true,"readable":true,"total_bytes":9,"available_bytes":3}`
	created, err := f.creator().Create(lifecycleRequest(t), storageToAdd(proto.StorageNFS, func(req *dto.StorageRequest) { req.Enabled, req.IsDefault = &yes, &yes }))
	if err != nil || created.Enabled || created.IsDefault || created.TotalBytes != 9 || created.AvailableBytes != 3 {
		t.Fatalf("created %+v, %v", created, err)
	}
}

// The node a create probes: the oldest online one the storage would apply
// to, or the one named, in scope or not. A mount already there counts only
// on the node probed.
func TestStorageCreateProbeNode(t *testing.T) {
	no := false
	some := func(targets ...dto.StorageTarget) func(*dto.StorageRequest) {
		return func(req *dto.StorageRequest) { req.AllNodes, req.Targets = &no, &targets }
	}
	for _, tc := range []struct {
		name     string
		edit     func(*dto.StorageRequest)
		node     string
		existing bool
	}{
		{"every node", nil, "node-1", false},
		{"every node, with overrides", func(req *dto.StorageRequest) {
			req.Targets = &[]dto.StorageTarget{{NodeUUID: "node-2", Existing: true}}
		}, "node-1", false},
		{"oldest target", some(dto.StorageTarget{NodeUUID: "node-3"}, dto.StorageTarget{NodeUUID: "node-2", Existing: true}), "node-2", true},
		{"label", some(dto.StorageTarget{LabelKey: "pool"}), "node-2", false},
		{"label value", some(dto.StorageTarget{LabelKey: "pool", LabelValue: "b"}), "node-3", false},
		{"override only", some(dto.StorageTarget{NodeUUID: "node-1", OverrideOnly: true, Existing: true}, dto.StorageTarget{NodeUUID: "node-3"}), "node-1", true},
		{"named", func(req *dto.StorageRequest) {
			some(dto.StorageTarget{NodeUUID: "node-3", Existing: true})(req)
			req.ProbeNode = " node-1 "
		}, "node-1", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newStorageAddFake()
			if _, err := f.creator().Create(lifecycleRequest(t), storageToAdd(proto.StorageNFS, tc.edit)); err != nil {
				t.Fatal(err)
			}
			want := proto.StorageProbeParams{Type: proto.StorageNFS, Path: "/srv/a", Export: "h:/x", Existing: tc.existing}
			if !slices.Contains(f.calls, "probe "+tc.node) || len(f.probed) != 1 || f.probed[0] != want {
				t.Fatalf("steps %q, probed %+v, want %+v on %s", f.calls, f.probed, want, tc.node)
			}
		})
	}
	f := newStorageAddFake()
	f.offline["node-3"] = true
	_, err := f.creator().Create(lifecycleRequest(t), storageToAdd(proto.StorageNFS, some(dto.StorageTarget{NodeUUID: "node-3"})))
	storageRefused{KindConflict, messages.ErrorStorageProbeFailed, "no online node to probe on", nil}.check(t, err)
	f.wantCalls(t, "node node-3", "denied", "fleet")
}

// Without a sync, or when the nodes cannot be read, the create stands.
func TestStorageCreateWithoutASync(t *testing.T) {
	f := newStorageAddFake()
	if _, err := NewStorageCreator(f, f.prober(), nil).Create(lifecycleRequest(t), storageToAdd(proto.StorageLocal, nil)); err != nil {
		t.Fatal(err)
	}
	f.wantCalls(t, "denied", "save", "nodes")
	f = newStorageAddFake()
	f.errs["nodes"] = errLifecycleDisk
	if created, err := f.creator().Create(lifecycleRequest(t), storageToAdd(proto.StorageLocal, nil)); err != nil || created == nil {
		t.Fatalf("created %+v, %v", created, err)
	}
	f.wantCalls(t, "denied", "save", "nodes")
}

// wantNotCreated says a create was refused as want after exactly calls, and
// that it saved nothing.
func (f *storageAddFake) wantNotCreated(t *testing.T, c *StorageCreator, req dto.StorageRequest, want storageRefused, calls ...string) {
	t.Helper()
	created, err := c.Create(lifecycleRequest(t), req)
	want.check(t, err)
	if created != nil || len(f.saved) != 0 {
		t.Fatalf("a refused create answered %+v and saved %+v", created, f.saved)
	}
	f.wantCalls(t, calls...)
}

// A definition that breaks a rule reaches no node: the row, its options, its
// targets, its scope and the denied directories, in that order.
func TestStorageCreateRefusesADefinition(t *testing.T) {
	no, long := false, longMountOptions(256)
	for _, tc := range []struct {
		name  string
		edit  func(*dto.StorageRequest)
		want  storageRefused
		calls []string
	}{
		{"row", func(req *dto.StorageRequest) {
			req.Name, req.MountOptions, req.Targets = nil, &long, &[]dto.StorageTarget{{}}
		}, storageRefused{KindInvalid, messages.ErrorStorageNameInvalid, "storage name must be 1-63 lowercase letters, digits or hyphens", map[string]any{"name": ""}}, nil},
		{"options", func(req *dto.StorageRequest) {
			req.MountOptions, req.Targets = &long, &[]dto.StorageTarget{{}}
		}, storageRefused{KindInvalid, messages.ErrorStorageOptionsInvalid,
			"mount options must be a comma separated list of allowed options: mount options are not allowed: mount options are 256 characters long, at most 255 are allowed",
			map[string]any{"detail": "mount options are not allowed: mount options are 256 characters long, at most 255 are allowed"}}, nil},
		{"targets", func(req *dto.StorageRequest) {
			req.AllNodes, req.Targets = &no, &[]dto.StorageTarget{{NodeUUID: "nobody"}}
		}, storageRefused{KindInvalid, messages.ErrorStorageTargetsRequired, "unknown node nobody", map[string]any{"node": "nobody"}}, []string{"node nobody"}},
		{"no scope", func(req *dto.StorageRequest) { req.AllNodes = &no },
			storageRefused{KindInvalid, messages.ErrorStorageTargetsRequired, "choose the nodes or labels this storage applies to", nil}, nil},
		{"overrides are no scope", func(req *dto.StorageRequest) {
			req.AllNodes, req.Targets = &no, &[]dto.StorageTarget{{NodeUUID: "node-1", OverrideOnly: true, Path: "/etc/x"}}
		}, storageRefused{KindInvalid, messages.ErrorStorageTargetsRequired, "choose the nodes or labels this storage applies to", nil}, []string{"node node-1"}},
		{"denied path", func(req *dto.StorageRequest) {
			req.Targets = &[]dto.StorageTarget{{NodeUUID: "node-1", CachePath: "/etc/x"}}
		}, storageRefused{KindInvalid, messages.ErrorStoragePathDenied, "operating-system directories cannot be used as storage", map[string]any{"path": "/etc/x"}}, []string{"node node-1", "denied"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newStorageAddFake()
			f.wantNotCreated(t, f.creator(), storageToAdd(proto.StorageNFS, tc.edit), tc.want, tc.calls...)
		})
	}
}

// A shared storage that could not be probed is not saved.
func TestStorageCreateWithoutAProbe(t *testing.T) {
	for _, tc := range storageProbeRefusals {
		t.Run(tc.name, func(t *testing.T) {
			f := newStorageAddFake()
			if tc.edit != nil {
				tc.edit(f)
			}
			c := f.creator()
			if tc.noRPC {
				c.probe.agents.Call = nil
			}
			req := storageToAdd(proto.StorageNFS, func(req *dto.StorageRequest) { req.ProbeNode = tc.node })
			f.wantNotCreated(t, c, req, tc.want, append([]string{"denied"}, tc.steps...)...)
		})
	}
}

// Nor is one whose mount failed; the refusal carries what the node found.
func TestStorageCreateAfterAFailedProbe(t *testing.T) {
	f := newStorageAddFake()
	f.reply = `{"ok":false,"reason":"missing_client","message":"mount helper missing"}`
	at := storageAddClock.UTC()
	f.wantNotCreated(t, f.creator(), storageToAdd(proto.StorageNFS, nil), storageRefused{KindConflict, messages.ErrorStorageProbeFailed, "mount helper missing",
		map[string]any{"probe": dto.StorageProbeResult{NodeUUID: "node-1", NodeName: "node-1", Target: "h:/x", CheckedAt: &at, Reason: "missing_client", Message: "mount helper missing"}}},
		"denied", "fleet", "probe node-1")
}

// What the store refuses is answered after the probe, and no node is synced.
func TestStorageCreateSaveRefusals(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		kind Kind
		code string
	}{
		{"name taken", fmt.Errorf("%w: team", store.ErrStorageNameTaken), KindConflict, messages.ErrorStorageNameTaken},
		{"export taken", fmt.Errorf("%w: h:/x is storage %q", store.ErrStorageExportTaken, "other"), KindConflict, messages.ErrorStorageExportTaken},
		{"no directory", store.ErrStoragePathRequired, KindInvalid, messages.ErrorStoragePathRequired},
		{"failed write", errLifecycleDisk, KindInternal, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newStorageAddFake()
			f.errs["save"] = tc.err
			f.wantNotCreated(t, f.creator(), storageToAdd(proto.StorageNFS, nil), storageRefused{tc.kind, tc.code, tc.err.Error(), nil},
				"denied", "fleet", "probe node-1", "save")
		})
	}
}
