package deployment

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
)

var (
	_ StorageProbeStore  = (*store.Store)(nil)
	_ StorageCreateStore = (*store.Store)(nil)
)

// storageAddFake is what a storage is probed and created through: the nodes
// of storageFake, their agents, the denied directories, the save and the
// requested syncs, each a step that errs can fail. reply is what a probed
// node answers.
type storageAddFake struct {
	*storageFake
	reconnecting bool
	reply        string
	probed       []proto.StorageProbeParams
	saved        []store.Storage
	savedTargets []store.StorageNode
}

func newStorageAddFake() *storageAddFake {
	f := &storageAddFake{storageFake: newStorageFake(),
		reply: `{"ok":true,"readable":true,"writable":true,"total_bytes":100,"available_bytes":40}`}
	f.nodes[1].Labels, f.nodes[0].Labels = `{"pool":"a"}`, `{"pool":"b"}`
	return f
}

var storageAddClock = time.Date(2026, 5, 4, 12, 0, 0, 0, time.FixedZone("east", 9*3600))

func (f *storageAddFake) prober() *StorageProber {
	agents := StorageAgents{Online: f.online, Call: f.call, Reconnecting: func(uuid string) bool {
		_ = f.step("reconnecting " + uuid)
		return f.reconnecting
	}}
	return NewStorageProber(f, agents, func() []string {
		_ = f.step("denied")
		return []string{"/etc"}
	}, func() time.Time { return storageAddClock })
}

func (f *storageAddFake) NodeByUUID(uuid string) (*store.Node, error) {
	if err := f.step("node " + uuid); err != nil {
		return nil, err
	}
	for _, node := range f.nodes {
		if node.UUID == uuid {
			return &node, nil
		}
	}
	return nil, store.ErrNotFound
}

func (f *storageAddFake) FleetNodes() ([]store.Node, error) {
	if err := f.step("fleet"); err != nil {
		return nil, err
	}
	return slices.Clone(f.nodes), nil
}

// CreateStorage saves the row as storage 5, the one the fake's nodes are of.
func (f *storageAddFake) CreateStorage(row *store.Storage, targets []store.StorageNode) (*store.Storage, error) {
	if err := f.step("save"); err != nil {
		return nil, err
	}
	saved := *row
	saved.ID = f.row.ID
	f.saved, f.savedTargets = append(f.saved, saved), slices.Clone(targets)
	return &saved, nil
}

func (f *storageAddFake) RequestSync(uuid string) { _ = f.step("sync " + uuid) }

func (f *storageAddFake) call(ctx context.Context, uuid, method string, params any) (json.RawMessage, error) {
	name := "probe " + uuid
	probe, ok := params.(proto.StorageProbeParams)
	if method != proto.RPCStorageProbe || !ok {
		name += " by " + method
	}
	if deadline, ok := ctx.Deadline(); !ok || time.Until(deadline) > 90*time.Second || time.Until(deadline) < 60*time.Second {
		name += " without its time limit"
	}
	f.probed = append(f.probed, probe)
	if err := f.stepIn(ctx, name); err != nil {
		return nil, err
	}
	return json.RawMessage(f.reply), nil
}

// A probe checks the definition, picks its node and passes on what it found,
// a mount that failed included, stamped with the server's clock in UTC.
func TestStorageProbe(t *testing.T) {
	f := newStorageAddFake()
	f.nodes[1].Name = "second"
	f.reply = `{"ok":false,"reason":"mount_failed","message":"no such export","output":"exit 32","version":"4.1","options":"rw","readable":true,"writable":true,"total_bytes":9,"available_bytes":3}`
	got, err := f.prober().Probe(lifecycleRequest(t), dto.StorageProbeRequest{NodeUUID: " node-2 ", Name: " team ", Type: " nfs ", Path: " ", Export: " h:/x ", MountOptions: " vers=4.1 "})
	if err != nil || got.CheckedAt == nil || got.CheckedAt.Location() != time.UTC || !got.CheckedAt.Equal(storageAddClock) {
		t.Fatalf("probe = %+v, %v", got, err)
	}
	got.CheckedAt = nil
	want := dto.StorageProbeResult{NodeUUID: "node-2", NodeName: "second", Target: "h:/x", Reason: "mount_failed", Message: "no such export", Output: "exit 32",
		Version: "4.1", Options: "rw", Readable: true, Writable: true, TotalBytes: 9, AvailableBytes: 3}
	if got != want {
		t.Fatalf("probe = %+v, want %+v", got, want)
	}
	f.wantCalls(t, "denied", "node node-2", "probe node-2")
	if params := (proto.StorageProbeParams{Type: "nfs", Path: "/mnt/gpuworks/team", Export: "h:/x", MountOptions: "vers=4.1"}); f.probed[0] != params {
		t.Fatalf("probed %+v, want %+v", f.probed[0], params)
	}
}

// Only a new NFS mount tests the export; anything else tests the path.
func TestStorageProbeTarget(t *testing.T) {
	for _, tc := range []struct {
		kind     string
		existing bool
		want     string
	}{
		{proto.StorageNFS, false, "h:/x"},
		{proto.StorageNFSCache, false, "h:/x"},
		{proto.StorageNFS, true, "/srv/a"},
		{proto.StorageNFSCache, true, "/srv/a"},
		{proto.StorageSharedDir, false, "/srv/a"},
		{proto.StorageLocal, false, "/srv/a"},
	} {
		f := newStorageAddFake()
		got, err := f.prober().Probe(lifecycleRequest(t), dto.StorageProbeRequest{Type: tc.kind, Path: "/srv/a", Export: "h:/x", Existing: tc.existing})
		if err != nil || got.Target != tc.want || f.probed[0].Existing != tc.existing {
			t.Errorf("%s, existing %v: %+v, %v, asked %+v, want target %s", tc.kind, tc.existing, got, err, f.probed, tc.want)
		}
	}
}

// Without a named node the oldest one online is asked; a server that knows no
// sessions takes every node as connected.
func TestStorageProbePicksTheOldestNodeOnline(t *testing.T) {
	req := dto.StorageProbeRequest{Type: proto.StorageLocal, Path: "/srv/a"}
	f := newStorageAddFake()
	f.offline["node-1"] = true
	if _, err := f.prober().Probe(lifecycleRequest(t), req); err != nil {
		t.Fatal(err)
	}
	f.wantCalls(t, "denied", "fleet", "probe node-2")

	f = newStorageAddFake()
	p := NewStorageProber(f, StorageAgents{Call: f.call}, func() []string { return nil }, time.Now)
	for _, node := range []string{"", "node-3"} {
		req.NodeUUID = node
		if _, err := p.Probe(lifecycleRequest(t), req); err != nil {
			t.Fatal(err)
		}
	}
	f.wantCalls(t, "fleet", "probe node-1", "node node-3", "probe node-3")
}

// A definition that could not be saved reaches no node, and does not read
// one either.
func TestStorageProbeRefusesADefinition(t *testing.T) {
	for _, tc := range []struct {
		name  string
		req   dto.StorageProbeRequest
		want  storageRefused
		calls []string
	}{
		{"row", dto.StorageProbeRequest{Name: "named", Type: proto.StorageLocal, NodeUUID: "nobody"},
			storageRefused{KindInvalid, messages.ErrorStoragePathRequired, "a local storage needs its directory", nil}, nil},
		{"options", dto.StorageProbeRequest{Type: proto.StorageNFS, Path: "/etc/x", Export: "h:/x", MountOptions: longMountOptions(256), NodeUUID: "nobody"},
			storageRefused{KindInvalid, messages.ErrorStorageOptionsInvalid,
				"mount options must be a comma separated list of allowed options: mount options are not allowed: mount options are 256 characters long, at most 255 are allowed",
				map[string]any{"detail": "mount options are not allowed: mount options are 256 characters long, at most 255 are allowed"}}, nil},
		{"denied path", dto.StorageProbeRequest{Type: proto.StorageLocal, Path: "/etc/x", NodeUUID: "nobody"},
			storageRefused{KindInvalid, messages.ErrorStoragePathDenied, "operating-system directories cannot be used as storage", map[string]any{"path": "/etc/x"}}, []string{"denied"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newStorageAddFake()
			p := f.prober()
			p.agents.Call = nil
			got, err := p.Probe(lifecycleRequest(t), tc.req)
			tc.want.check(t, err)
			if got != (dto.StorageProbeResult{}) {
				t.Fatalf("a refused probe answered %+v", got)
			}
			f.wantCalls(t, tc.calls...)
		})
	}
}

// storageProbeRefusals is why no node could test a sound definition, for a
// probe and for a create alike. steps is what was read and asked.
var storageProbeRefusals = []struct {
	name  string
	node  string
	noRPC bool
	edit  func(*storageAddFake)
	want  storageRefused
	steps []string
}{
	{name: "no node RPC", node: "nobody", noRPC: true,
		want: storageRefused{KindConflict, messages.ErrorNodeRPCUnavailable, "node RPC is not configured", nil}},
	{name: "unknown node", node: "nobody",
		want: storageRefused{KindConflict, "", store.ErrNotFound.Error(), nil}, steps: []string{"node nobody"}},
	{name: "node unreadable", node: "node-2", edit: func(f *storageAddFake) { f.errs["node node-2"] = errLifecycleDisk },
		want: storageRefused{KindConflict, "", errLifecycleDisk.Error(), nil}, steps: []string{"node node-2"}},
	{name: "node offline", node: "node-2", edit: func(f *storageAddFake) { f.offline["node-2"] = true },
		want:  storageRefused{KindConflict, messages.ErrorStorageProbeFailed, "the probe node is offline", map[string]any{"node": "node-2"}},
		steps: []string{"node node-2", "reconnecting node-2"}},
	{name: "node reconnecting", node: "node-2", edit: func(f *storageAddFake) { f.offline["node-2"], f.reconnecting = true, true },
		want:  storageRefused{KindConflict, messages.ErrorNodeSessionReconnecting, "node node-2 is reconnecting its agent session; try again", map[string]any{"node": "node-2"}},
		steps: []string{"node node-2", "reconnecting node-2"}},
	{name: "nodes unreadable", edit: func(f *storageAddFake) { f.errs["fleet"] = errLifecycleDisk },
		want: storageRefused{KindConflict, "", errLifecycleDisk.Error(), nil}, steps: []string{"fleet"}},
	// Whether one is reconnecting is asked only of a node named.
	{name: "none online", edit: func(f *storageAddFake) {
		f.offline, f.reconnecting = map[string]bool{"node-1": true, "node-2": true, "node-3": true}, true
	}, want: storageRefused{KindConflict, messages.ErrorStorageProbeFailed, "no online node to probe on", nil}, steps: []string{"fleet"}},
	{name: "call failed", node: "node-2", edit: func(f *storageAddFake) { f.errs["probe node-2"] = errLifecycleDisk },
		want:  storageRefused{KindConflict, messages.ErrorStorageProbeFailed, "probe on node-2 failed: disk I/O error", map[string]any{"node": "node-2"}},
		steps: []string{"node node-2", "probe node-2"}},
	{name: "answer unreadable", node: "node-2", edit: func(f *storageAddFake) { f.reply = "" },
		want: storageRefused{KindConflict, "", "unexpected end of JSON input", nil}, steps: []string{"node node-2", "probe node-2"}},
}

func TestStorageProbeRefusals(t *testing.T) {
	for _, tc := range storageProbeRefusals {
		t.Run(tc.name, func(t *testing.T) {
			f := newStorageAddFake()
			if tc.edit != nil {
				tc.edit(f)
			}
			p := f.prober()
			if tc.noRPC {
				p.agents.Call = nil
			}
			got, err := p.Probe(lifecycleRequest(t), dto.StorageProbeRequest{NodeUUID: tc.node, Type: proto.StorageNFS, Path: "/srv/a", Export: "h:/x"})
			tc.want.check(t, err)
			if got != (dto.StorageProbeResult{}) {
				t.Fatalf("a refused probe answered %+v", got)
			}
			f.wantCalls(t, append([]string{"denied"}, tc.steps...)...)
			var refusal *messages.Refusal
			if errors.As(err, &refusal) != (tc.want.code == messages.ErrorNodeSessionReconnecting) {
				t.Fatalf("err = %v, a refusal before work: %v", err, refusal != nil)
			}
			if tc.name == "call failed" && !errors.Is(err, errLifecycleDisk) {
				t.Fatalf("err = %v lost its cause", err)
			}
		})
	}
}
