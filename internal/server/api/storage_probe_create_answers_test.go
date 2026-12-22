package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"gorm.io/gorm"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// storageDefining is the server with the storage "target" and three nodes,
// storage-reader the oldest, then second and third, that a storage is probed
// on and created for. steps is what the nodes were asked, in order.
type storageDefining struct {
	*storageDeleteFixture
	second, third *store.Node
	offline       map[string]bool
	steps         []string
	probed        []proto.StorageProbeParams
	answer        func() (json.RawMessage, error) // nil: mounted and writable
}

func newStorageDefining(t *testing.T, configure ...func(*Deps)) *storageDefining {
	t.Helper()
	f := &storageDefining{offline: map[string]bool{}}
	f.storageDeleteFixture = newStorageDeleteFixture(t, append([]func(*Deps){func(d *Deps) {
		d.Online = func(uuid string) bool { return !f.offline[uuid] }
		d.CallNode = f.call
		// Only a requested replay is expected: the create does not wait for
		// a node.
		d.NodeSync = nodeSyncCallbacks{request: func(uuid string) { f.steps = append(f.steps, "sync "+uuid) }}
	}}, configure...)...)
	add := func(uuid, labels string) *store.Node {
		node, err := f.st.RegisterNode(uuid, store.HashToken(uuid), "host-"+uuid)
		if err != nil {
			t.Fatal(err)
		}
		if err := f.st.DB().Model(&store.Node{}).Where("id = ?", node.ID).Update("Labels", labels).Error; err != nil {
			t.Fatal(err)
		}
		return node
	}
	f.second, f.third = add("second", `{"pool":"a"}`), add("third", `{"pool":"b"}`)
	return f
}

func (f *storageDefining) call(ctx context.Context, uuid, method string, params any) (json.RawMessage, error) {
	f.steps = append(f.steps, "probe "+uuid)
	probe, ok := params.(proto.StorageProbeParams)
	if method != proto.RPCStorageProbe || !ok {
		f.t.Errorf("node %s was asked %s %v", uuid, method, params)
	}
	f.probed = append(f.probed, probe)
	if deadline, ok := ctx.Deadline(); !ok || time.Until(deadline) > 90*time.Second || time.Until(deadline) < 60*time.Second {
		f.t.Errorf("a probe may last until %v", deadline)
	}
	if f.answer != nil {
		return f.answer()
	}
	return json.Marshal(proto.StorageProbeResult{OK: true, Readable: true, Writable: true, TotalBytes: 100, AvailableBytes: 40})
}

func (f *storageDefining) post(path, body string) (int, string) {
	f.t.Helper()
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+f.token)
	rec := httptest.NewRecorder()
	f.router.ServeHTTP(rec, req)
	return rec.Code, strings.TrimSpace(rec.Body.String())
}

func (f *storageDefining) wantPost(path, body string, status int, want string) {
	f.t.Helper()
	if code, got := f.post(path, body); code != status || got != want {
		f.t.Fatalf("POST %s %s = %d %s\nwant %d %s", path, body, code, got, status, want)
	}
}

func (f *storageDefining) wantSteps(want ...string) {
	f.t.Helper()
	if !slices.Equal(f.steps, want) {
		f.t.Fatalf("nodes were asked %q, want %q", f.steps, want)
	}
}

func (f *storageDefining) names() []string {
	f.t.Helper()
	rows, err := f.st.ListStorages()
	if err != nil {
		f.t.Fatal(err)
	}
	names := make([]string, 0, len(rows))
	for _, row := range rows {
		names = append(names, row.Name)
	}
	return names
}

// withoutCheckedAt is a probe result, the one under params.probe of a
// refusal included, with its time taken out once it was seen to be between
// from and now.
func withoutCheckedAt(t *testing.T, body string, from time.Time) string {
	t.Helper()
	var wire map[string]any
	if err := json.Unmarshal([]byte(body), &wire); err != nil {
		t.Fatalf("%v in %s", err, body)
	}
	probe := wire
	if params, ok := wire["params"].(map[string]any); ok {
		probe, _ = params["probe"].(map[string]any)
	}
	stamp, _ := probe["checked_at"].(string)
	at, err := time.Parse(time.RFC3339Nano, stamp)
	if err != nil || !strings.HasSuffix(stamp, "Z") || at.Before(from) || at.After(time.Now()) {
		t.Fatalf("checked at %q, %v", stamp, err)
	}
	delete(probe, "checked_at")
	out, err := json.Marshal(wire)
	if err != nil {
		t.Fatal(err)
	}
	return string(out)
}

const storageOptionsPrefix = "mount options must be a comma separated list of allowed options: "

func optionsInvalid(detail string) string {
	return fmt.Sprintf(`{"code":"STORAGE_OPTIONS_INVALID","error":%q,"params":{"detail":%q}}`, storageOptionsPrefix+detail, detail)
}

// Each refused definition of a probe with its whole body, in the order they
// are checked. No node is asked, and it does not matter that none could be.
func TestStorageProbeDefinitionRefusalAnswers(t *testing.T) {
	f := newStorageDefining(t, func(d *Deps) { d.CallNode = nil })
	for _, tc := range []struct{ name, body, want string }{
		{"type before path", `{"type":" tape ","path":"relative"}`,
			`{"code":"STORAGE_TYPE_INVALID","error":"type must be local, nfs, nfs_cache or shared_dir","params":{"type":"tape"}}`},
		{"export before options", `{"type":"nfs","export":"host:path","mount_options":"suid","path":"relative"}`,
			`{"code":"STORAGE_EXPORT_INVALID","error":"export must be host:/path","params":{"export":"host:path"}}`},
		{"options before path", `{"type":"nfs","export":"h:/x","mount_options":"suid","path":"relative"}`,
			optionsInvalid(`mount options are not allowed: mount option "suid" is not allowed`)},
		{"relative path", `{"type":"local","path":"relative"}`,
			`{"code":"STORAGE_PATH_INVALID","error":"paths must be absolute","params":{"path":"relative"}}`},
		{"dot segments", `{"type":"local","path":"/etc/../x"}`,
			`{"code":"STORAGE_PATH_INVALID","error":"storage paths cannot contain . or .. path components","params":{"path":"/etc/../x"}}`},
		{"the root", `{"type":"local","path":"/"}`,
			`{"code":"STORAGE_PATH_INVALID","error":"the filesystem root cannot be used as storage","params":{"path":"/"}}`},
		{"shared directory without a path or a name", `{"type":"shared_dir"}`,
			`{"code":"STORAGE_PATH_REQUIRED","error":"a shared directory needs its path"}`},
		{"local without a path", `{"type":"local","name":"named"}`,
			`{"code":"STORAGE_PATH_REQUIRED","error":"a local storage needs its directory"}`},
		{"long options before a denied path", `{"type":"nfs","export":"h:/x","path":"/etc/x","mount_options":"` + longOptions(256) + `"}`,
			optionsInvalid("mount options are not allowed: mount options are 256 characters long, at most 255 are allowed")},
		{"denied path", `{"type":"nfs","export":"h:/x","path":"/etc/x"}`,
			`{"code":"STORAGE_PATH_DENIED","error":"operating-system directories cannot be used as storage","params":{"path":"/etc/x"}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f.t = t
			f.wantPost("/api/v1/storages/probe", tc.body, http.StatusBadRequest, tc.want)
			f.wantSteps()
		})
	}
}

// storageProbeFailures is why a sound definition could not be probed, with
// the whole body both routes answer: 409 whatever failed, a read of the
// server's own store included. The node named is node.
var storageProbeFailures = []struct {
	name  string
	noRPC bool
	node  string
	edit  func(*storageDefining)
	want  string
	steps []string
}{
	{name: "no node RPC before the node is looked up", noRPC: true, node: "nobody",
		want: storageNoRPC},
	{name: "unknown node", node: "nobody",
		want: `{"code":"CONFLICT","error":"not found"}`},
	{name: "named node unreadable", node: "second", edit: func(f *storageDefining) { f.breakReads("nodes") },
		want: `{"code":"CONFLICT","error":"injected read failure"}`},
	{name: "named node offline", node: " second ", edit: func(f *storageDefining) { f.offline["second"] = true },
		want: `{"code":"STORAGE_PROBE_FAILED","error":"the probe node is offline","params":{"node":"second"}}`},
	{name: "nodes unreadable", edit: func(f *storageDefining) { f.breakReads("nodes") },
		want: `{"code":"CONFLICT","error":"injected read failure"}`},
	{name: "every node offline", edit: func(f *storageDefining) {
		f.offline = map[string]bool{"storage-reader": true, "second": true, "third": true}
	}, want: `{"code":"STORAGE_PROBE_FAILED","error":"no online node to probe on"}`},
	{name: "call failed", node: "second", edit: func(f *storageDefining) {
		f.answer = func() (json.RawMessage, error) { return nil, errors.New("agent gone") }
	}, want: `{"code":"STORAGE_PROBE_FAILED","error":"probe on host-second failed: agent gone","params":{"node":"second"}}`,
		steps: []string{"probe second"}},
	{name: "answer unreadable", node: "second", edit: func(f *storageDefining) {
		f.answer = func() (json.RawMessage, error) { return json.RawMessage(""), nil }
	}, want: `{"code":"CONFLICT","error":"unexpected end of JSON input"}`,
		steps: []string{"probe second"}},
}

func TestStorageProbeAndCreateWithoutAProbeAnswers(t *testing.T) {
	for _, route := range []struct{ name, path, node string }{
		{"probe", "/api/v1/storages/probe", "node_uuid"},
		{"create", "/api/v1/storages", "probe_node"},
	} {
		for _, tc := range storageProbeFailures {
			t.Run(route.name+" "+tc.name, func(t *testing.T) {
				f := newStorageDefining(t, func(d *Deps) {
					if tc.noRPC {
						d.CallNode = nil
					}
				})
				before := f.names()
				if tc.edit != nil {
					tc.edit(f)
				}
				f.wantPost(route.path, fmt.Sprintf(`{"name":"fresh","type":"nfs","export":"nfs.test:/fresh",%q:%q}`, route.node, tc.node), http.StatusConflict, tc.want)
				f.wantSteps(tc.steps...)
				if after := f.names(); !slices.Equal(after, before) {
					t.Fatalf("storages = %q, were %q", after, before)
				}
			})
		}
	}
}

// A probe answers what the node found, with the node, what was tested and
// when, trims what it was sent, and passes a failed mount on as 200.
func TestStorageProbeAnswer(t *testing.T) {
	f := newStorageDefining(t)
	from := time.Now()
	code, body := f.post("/api/v1/storages/probe",
		`{"type":" nfs ","name":" fresh ","path":" ","export":" nfs.test:/fresh ","mount_options":" vers=4.1 ","node_uuid":" second "}`)
	if got, want := withoutCheckedAt(t, body, from), `{"available_bytes":40,"node_name":"host-second","node_uuid":"second","ok":true,"readable":true,"target":"nfs.test:/fresh","total_bytes":100,"writable":true}`; code != http.StatusOK || got != want {
		t.Fatalf("probe = %d %s\nwant 200 %s", code, got, want)
	}
	want := proto.StorageProbeParams{Type: "nfs", Path: "/mnt/gpuworks/fresh", Export: "nfs.test:/fresh", MountOptions: "vers=4.1"}
	if len(f.probed) != 1 || f.probed[0] != want {
		t.Fatalf("probed %+v, want %+v", f.probed, want)
	}

	f.answer = func() (json.RawMessage, error) {
		return json.Marshal(proto.StorageProbeResult{Reason: "mount_failed", Message: "no such export", Output: "exit 32", Version: "4.1", Options: "rw"})
	}
	from = time.Now()
	code, body = f.post("/api/v1/storages/probe", `{"type":"shared_dir","path":"/srv/shared"}`)
	if got, want := withoutCheckedAt(t, body, from), `{"message":"no such export","node_name":"storage-reader","node_uuid":"storage-reader","ok":false,"options":"rw","output":"exit 32","readable":false,"reason":"mount_failed","target":"/srv/shared","version":"4.1","writable":false}`; code != http.StatusOK || got != want {
		t.Fatalf("failed probe = %d %s\nwant 200 %s", code, got, want)
	}
	// Without a named node, the oldest one online.
	f.offline["storage-reader"] = true
	if code, body := f.post("/api/v1/storages/probe", `{"type":"shared_dir","path":"/srv/shared"}`); code != http.StatusOK {
		t.Fatalf("probe = %d %s", code, body)
	}
	f.wantSteps("probe second", "probe storage-reader", "probe second")
}

// Each refused definition of a create with its whole body, in the order they
// are checked: the storage, its targets, its scope, and last what the server
// denies. None asks a node or saves a row.
func TestStorageCreateDefinitionRefusalAnswers(t *testing.T) {
	const (
		negative = `{"code":"STORAGE_CACHE_LIMIT_NEGATIVE","error":"cache_max_bytes must be non-negative"}`
		noScope  = `{"code":"STORAGE_TARGETS_REQUIRED","error":"choose the nodes or labels this storage applies to"}`
		noTarget = `{"code":"STORAGE_TARGETS_REQUIRED","error":"a target needs a node or a label"}`
	)
	local := func(rest string) string { return `{"name":"fresh","type":"local","path":"/srv/fresh"` + rest + `}` }
	target := func(target string) string { return local(`,"targets":[` + target + `]`) }
	f := newStorageDefining(t)
	before := f.names()
	for _, tc := range []struct{ name, body, want string }{
		{"no name", `{}`,
			`{"code":"STORAGE_NAME_INVALID","error":"storage name must be 1-63 lowercase letters, digits or hyphens","params":{"name":""}}`},
		{"name before type", `{"name":" Bad Name ","type":"tape"}`,
			`{"code":"STORAGE_NAME_INVALID","error":"storage name must be 1-63 lowercase letters, digits or hyphens","params":{"name":"Bad Name"}}`},
		{"type", `{"name":"fresh","type":"tape","cache_max_bytes":-1}`,
			`{"code":"STORAGE_TYPE_INVALID","error":"type must be local, nfs, nfs_cache or shared_dir","params":{"type":"tape"}}`},
		{"cache path", local(`,"cache_path":"relative","cache_max_bytes":-1`),
			`{"code":"STORAGE_PATH_INVALID","error":"paths must be absolute","params":{"path":"relative"}}`},
		{"path before cache limit", `{"name":"fresh","type":"local","cache_max_bytes":-1}`,
			`{"code":"STORAGE_PATH_REQUIRED","error":"a local storage needs its directory"}`},
		{"cache limit before targets", local(`,"cache_max_bytes":-1,"targets":[{}]`), negative},
		{"long options before targets", `{"name":"fresh","type":"nfs","export":"h:/x","mount_options":"` + longOptions(256) + `","targets":[{}]}`,
			optionsInvalid("mount options are not allowed: mount options are 256 characters long, at most 255 are allowed")},
		{"target cache limit", target(`{"node_uuid":"nobody","label_key":"pool","cache_max_bytes":-1}`), negative},
		{"node and label", target(`{"node_uuid":"nobody","label_value":"a"}`),
			`{"code":"STORAGE_TARGETS_REQUIRED","error":"a target must name either a node or a label"}`},
		{"override of a label", target(`{"label_key":"pool","path":"relative"}`),
			`{"code":"STORAGE_TARGETS_REQUIRED","error":"node overrides require a node"}`},
		{"existing mount of a label", target(`{"label_key":"pool","existing":true}`),
			`{"code":"STORAGE_TARGETS_REQUIRED","error":"node overrides require a node"}`},
		{"unknown node before its path", target(`{"node_uuid":" nobody ","path":"relative"}`),
			`{"code":"STORAGE_TARGETS_REQUIRED","error":"unknown node nobody","params":{"node":"nobody"}}`},
		{"node twice", target(`{"node_uuid":"second"},{"node_uuid":"second","path":"relative"}`),
			`{"code":"STORAGE_TARGETS_REQUIRED","error":"a node may appear only once in targets","params":{"node":"second"}}`},
		{"empty target", target(`{}`), noTarget},
		{"label value alone", target(`{"label_value":"a"}`), noTarget},
		{"target path", target(`{"node_uuid":"second","cache_path":"relative"}`),
			`{"code":"STORAGE_PATH_INVALID","error":"paths must be absolute","params":{"path":"relative"}}`},
		{"no scope", local(`,"all_nodes":false`), noScope},
		{"scope before denied path", `{"name":"fresh","type":"local","path":"/etc/x","all_nodes":false,"targets":[{"node_uuid":"second","override_only":true}]}`, noScope},
		{"denied path", `{"name":"fresh","type":"nfs","export":"h:/x","path":"/etc/x"}`,
			`{"code":"STORAGE_PATH_DENIED","error":"operating-system directories cannot be used as storage","params":{"path":"/etc/x"}}`},
		{"denied cache path of a target", target(`{"node_uuid":"second","path":"/srv/a","cache_path":"/etc/x"}`),
			`{"code":"STORAGE_PATH_DENIED","error":"operating-system directories cannot be used as storage","params":{"path":"/etc/x"}}`},
		{"dot segments of a target", target(`{"node_uuid":"second","path":"/srv/../a"}`),
			`{"code":"STORAGE_PATH_INVALID","error":"storage paths cannot contain . or .. path components","params":{"path":"/srv/../a"}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f.t = t
			f.wantPost("/api/v1/storages", tc.body, http.StatusBadRequest, tc.want)
			f.wantSteps()
			if after := f.names(); !slices.Equal(after, before) {
				t.Fatalf("storages = %q, were %q", after, before)
			}
		})
	}
}

// A shared storage is probed on the oldest node online it applies to,
// whatever the order of its targets, or on the node named, in scope or not;
// a mount already there counts only when it is the probed node's.
func TestStorageCreateProbeNode(t *testing.T) {
	for _, tc := range []struct {
		name, rest string
		offline    string
		node       string // "" none
		existing   bool
	}{
		{name: "every node", node: "storage-reader"},
		{name: "oldest offline", offline: "storage-reader", node: "second"},
		{name: "every node, with an override", rest: `,"targets":[{"node_uuid":"third","existing":true}]`, node: "storage-reader"},
		{name: "every node, with its own override", rest: `,"targets":[{"node_uuid":"storage-reader","existing":true,"override_only":true}]`, node: "storage-reader", existing: true},
		{name: "one node", rest: `,"all_nodes":false,"targets":[{"node_uuid":"third"}]`, node: "third"},
		{name: "two nodes", rest: `,"all_nodes":false,"targets":[{"node_uuid":"third"},{"node_uuid":"second","existing":true}]`, node: "second", existing: true},
		{name: "a label", rest: `,"all_nodes":false,"targets":[{"label_key":"pool"}]`, node: "second"},
		{name: "a label's value", rest: `,"all_nodes":false,"targets":[{"label_key":"pool","label_value":"b"}]`, node: "third"},
		{name: "named outside the scope", rest: `,"all_nodes":false,"targets":[{"node_uuid":"third","existing":true}],"probe_node":" second "`, node: "second"},
		{name: "none online in scope", rest: `,"all_nodes":false,"targets":[{"node_uuid":"third"}]`, offline: "third"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newStorageDefining(t)
			f.offline[tc.offline] = true
			body := `{"name":"fresh","type":"nfs","export":"nfs.test:/fresh"` + tc.rest + `}`
			if tc.node == "" {
				f.wantPost("/api/v1/storages", body, http.StatusConflict, `{"code":"STORAGE_PROBE_FAILED","error":"no online node to probe on"}`)
				f.wantSteps()
				return
			}
			if code, out := f.post("/api/v1/storages", body); code != http.StatusCreated {
				t.Fatalf("create = %d %s", code, out)
			}
			want := proto.StorageProbeParams{Type: "nfs", Path: "/mnt/gpuworks/fresh", Export: "nfs.test:/fresh", Existing: tc.existing}
			if len(f.probed) != 1 || f.probed[0] != want || f.steps[0] != "probe "+tc.node {
				t.Fatalf("probed %+v, steps %q, want %+v on %s", f.probed, f.steps, want, tc.node)
			}
		})
	}
}

// A mount that failed refuses the create with the node's message and the
// whole probe, and saves nothing.
func TestStorageCreateFailedProbeAnswer(t *testing.T) {
	f := newStorageDefining(t)
	before := f.names()
	f.answer = func() (json.RawMessage, error) {
		return json.Marshal(proto.StorageProbeResult{Reason: "missing_client", Message: "mount helper missing", TotalBytes: 7})
	}
	from := time.Now()
	code, body := f.post("/api/v1/storages", `{"name":"fresh","type":"nfs","export":"nfs.test:/fresh"}`)
	want := `{"code":"STORAGE_PROBE_FAILED","error":"mount helper missing","params":{"probe":{"message":"mount helper missing","node_name":"storage-reader","node_uuid":"storage-reader","ok":false,"readable":false,"reason":"missing_client","target":"nfs.test:/fresh","total_bytes":7,"writable":false}}}`
	if got := withoutCheckedAt(t, body, from); code != http.StatusConflict || got != want {
		t.Fatalf("create = %d %s\nwant 409 %s", code, got, want)
	}
	f.wantSteps("probe storage-reader")
	if after := f.names(); !slices.Equal(after, before) {
		t.Fatalf("storages = %q, were %q", after, before)
	}
}

// What the save refuses is answered after the probe, and no node is synced.
func TestStorageCreateSaveRefusalAnswers(t *testing.T) {
	probed := []string{"probe storage-reader"}
	for _, tc := range []struct {
		name, body string
		broken     bool
		status     int
		want       string
		steps      []string
	}{
		{name: "name taken", body: `{"name":"target","type":"local","path":"/srv/fresh"}`, status: http.StatusConflict,
			want: `{"code":"STORAGE_NAME_TAKEN","error":"storage name is already used: target"}`},
		{name: "name taken, shared", body: `{"name":"target","type":"nfs","export":"nfs.test:/target"}`, status: http.StatusConflict,
			want: `{"code":"STORAGE_NAME_TAKEN","error":"storage name is already used: target"}`, steps: probed},
		{name: "export taken", body: `{"name":"fresh","type":"nfs","export":"NFS.test:/target/"}`, status: http.StatusConflict,
			want: `{"code":"STORAGE_EXPORT_ALREADY_REGISTERED","error":"storage export is already registered: nfs.test:/target is storage \"target\""}`, steps: probed},
		{name: "failed write", body: `{"name":"fresh","type":"nfs","export":"nfs.test:/fresh"}`, broken: true, status: http.StatusInternalServerError,
			want: `{"code":"INTERNAL_ERROR","error":"injected write failure"}`, steps: probed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newStorageDefining(t)
			before := f.names()
			if tc.broken {
				if err := f.st.DB().Callback().Create().Before("gorm:create").Register("test:storage_create", func(tx *gorm.DB) {
					if tx.Statement.Table == "storages" {
						_ = tx.AddError(errors.New("injected write failure"))
					}
				}); err != nil {
					t.Fatal(err)
				}
			}
			f.wantPost("/api/v1/storages", tc.body, tc.status, tc.want)
			f.wantSteps(tc.steps...)
			if after := f.names(); !slices.Equal(after, before) {
				t.Fatalf("storages = %q, were %q", after, before)
			}
		})
	}
}

// A created storage has the capacity the probe read and is the default when
// asked; one the probe could not write is saved disabled and not default.
// Then a replay is requested for each connected node it applies to, the
// newest first. A local storage is saved without a probe.
func TestStorageCreateSavesAndAsksTheNodesToSync(t *testing.T) {
	f := newStorageDefining(t)
	f.offline["second"] = true
	create := func(body string) dto.Storage {
		t.Helper()
		f.steps = nil
		code, out := f.post("/api/v1/storages", body)
		var created dto.Storage
		if err := json.Unmarshal([]byte(out), &created); err != nil || code != http.StatusCreated {
			t.Fatalf("create = %d %s", code, out)
		}
		return created
	}
	stored := func(created dto.Storage) store.Storage {
		t.Helper()
		row, err := f.st.StorageByID(created.ID)
		if err != nil {
			t.Fatal(err)
		}
		return *row
	}

	first := create(`{"name":" first ","type":" nfs ","export":" nfs.test:/first ","mount_options":" vers=4.1 ","is_default":true}`)
	f.wantSteps("probe storage-reader", "sync third", "sync storage-reader")
	if first.Nodes.Total != 3 || !first.Enabled || !first.IsDefault {
		t.Fatalf("answered %+v", first)
	}
	if row := stored(first); row.Name != "first" || row.Type != proto.StorageNFS || row.Export != "nfs.test:/first" || row.MountOptions != "vers=4.1" ||
		row.Path != "/mnt/gpuworks/first" || !row.Enabled || !row.IsDefault || !row.AllNodes || row.TotalBytes != 100 || row.AvailableBytes != 40 {
		t.Fatalf("saved %+v", row)
	}

	f.answer = func() (json.RawMessage, error) {
		return json.Marshal(proto.StorageProbeResult{OK: true, Readable: true, TotalBytes: 9, AvailableBytes: 3})
	}
	readOnly := create(`{"name":"read-only","type":"shared_dir","is_default":true,"all_nodes":false,"targets":[{"node_uuid":"third"},{"node_uuid":"second"}]}`)
	f.wantSteps("probe third", "sync third")
	if row := stored(readOnly); row.Enabled || row.IsDefault || row.AllNodes || row.Path != "/mnt/gpuworks/read-only" || row.TotalBytes != 9 || row.AvailableBytes != 3 {
		t.Fatalf("saved %+v", row)
	}
	if row := stored(first); !row.IsDefault {
		t.Fatal("a read-only storage took the default mark")
	}

	// The nodes that cannot be read are not asked, and the create stands.
	f.breakReads("nodes")
	local := create(`{"name":"scratch","type":"local","path":"/srv/scratch"}`)
	f.wantSteps()
	if row := stored(local); !row.Enabled || row.IsDefault || row.TotalBytes != 0 {
		t.Fatalf("saved %+v", row)
	}
}
