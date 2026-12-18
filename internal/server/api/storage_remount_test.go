package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/storageremount"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/testenv/memdb"
)

// remountFixture is an NFS storage whose options changed to vers=4.1, and
// nodes that reported it mounted:
//   - outdated, unknown: can be remounted (warn; skip with UNKNOWN);
//   - current: already has the options; failed: not mounted;
//   - offline; old (no remount capability); busy (an instance reads it).
//
// elsewhere is a node the storage does not apply to.
type remountFixture struct {
	st      *store.Store
	storage *store.Storage
	nodes   map[string]*store.Node
}

func newRemountFixture(t *testing.T) *remountFixture {
	t.Helper()
	st, err := store.Open(memdb.DSN(t, ""), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	f := &remountFixture{st: st, nodes: map[string]*store.Node{}}
	for _, name := range []string{"outdated", "unknown", "current", "failed", "offline", "old", "busy", "elsewhere"} {
		n, err := st.RegisterNode(name, store.HashToken(name), name)
		if err != nil {
			t.Fatal(err)
		}
		if name != "offline" {
			if err := st.SetNodeState(n.UUID, store.NodeStateOnline); err != nil {
				t.Fatal(err)
			}
		}
		f.nodes[name] = n
	}
	var targets []store.StorageNode
	for name, n := range f.nodes {
		if name != "elsewhere" {
			targets = append(targets, store.StorageNode{NodeID: n.ID})
		}
	}
	f.storage, err = st.CreateStorage(&store.Storage{Name: "share", Type: proto.StorageNFS, Enabled: true,
		Path: "/mnt/share", Export: "nas.example:/share", MountOptions: "vers=4.1"}, targets)
	if err != nil {
		t.Fatal(err)
	}
	report := func(name, state, options string) {
		t.Helper()
		if err := st.ApplyStorageStatus(f.nodes[name].ID, proto.StorageStatusReport{Storages: []proto.StorageStatus{
			{ID: f.storage.ID, State: state, Path: "/mnt/share", Writable: true, MountOptions: options},
		}}); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{"outdated", "offline", "old", "busy"} {
		report(name, proto.StorageStateReady, "rw,noatime")
	}
	report("unknown", proto.StorageStateReady, "")
	report("current", proto.StorageStateReady, "rw,vers=4.1,noatime")
	report("failed", proto.StorageStateFailed, "")

	model, err := st.UpsertModel(&store.Model{Name: "m", Source: "local", SourceID: "m", Revision: "local"})
	if err != nil {
		t.Fatal(err)
	}
	file, err := st.UpsertModelFile(&store.ModelFile{ModelID: model.ID, StorageID: f.storage.ID, State: proto.MFPresent, Path: "m"})
	if err != nil {
		t.Fatal(err)
	}
	dep, err := createDeployment(st, &store.Deployment{Name: "reader", ServedName: "reader", ModelID: model.ID, State: store.DeployActive})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.CreateInstances(context.Background(), []*store.Instance{{UUID: "reader-1", DeploymentID: dep.ID, NodeID: f.nodes["busy"].ID, State: proto.InstRunning}},
		[][]store.InstanceModelFile{{{ModelID: model.ID, ModelFileID: file.ID, HostPath: "/mnt/share/m"}}}); err != nil {
		t.Fatal(err)
	}
	return f
}

func (f *remountFixture) caps(uuid string) []string {
	if uuid == f.nodes["old"].UUID {
		return nil
	}
	return []string{proto.CapStorageRemount}
}

func (f *remountFixture) do(t *testing.T, d Deps, method, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	signer, token := roleTestToken(t, f.st, "admin")
	d.Store, d.AuthSigner = f.st, signer
	if d.NodeCaps == nil {
		d.NodeCaps = f.caps
	}
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	Router(d).ServeHTTP(rec, req)
	return rec
}

// The storage's detail says per node whether a remount can run now and, when
// not, why; the list says nothing of it (ADR 0116 decision 4).
func TestStorageNodeRowsSayWhetherARemountCanRun(t *testing.T) {
	f := newRemountFixture(t)
	rec := f.do(t, Deps{}, http.MethodGet, fmt.Sprintf("/api/v1/storages/%d?all_nodes=1", f.storage.ID), "")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET = %d %s", rec.Code, rec.Body)
	}
	var body struct {
		Nodes struct {
			All []map[string]json.RawMessage `json:"all"`
		} `json:"nodes"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, row := range body.Nodes.All {
		var name string
		_ = json.Unmarshal(row["node_name"], &name)
		got[name] = string(row["can_remount"]) + " " + string(row["remount_blocked"])
	}
	blocked := func(code, message string) string {
		return `false {"code":"` + code + `","message":"` + message + `"}`
	}
	want := map[string]string{
		"outdated": "true ",
		"unknown":  "true ",
		"current":  blocked(messages.ErrorStorageRemountNotNeeded, "the node's mount needs no remount"),
		"failed":   blocked(messages.ErrorStorageRemountNotNeeded, "the node's mount needs no remount"),
		"offline":  blocked(messages.ErrorStorageRemountNodeOffline, "the node is offline"),
		"old":      blocked(messages.ErrorStorageRemountAgentTooOld, "the node's agent cannot remount a storage; upgrade it"),
		"busy": `false {"code":"` + proto.ErrorStorageRemountInUse +
			`","params":{"instances":1},"message":"1 running instance(s) read the storage on this node"}`,
	}
	if len(got) != len(want) {
		t.Fatalf("rows = %v", got)
	}
	for name, w := range want {
		if got[name] != w {
			t.Errorf("%s: %s\n want %s", name, got[name], w)
		}
	}

	list := f.do(t, Deps{}, http.MethodGet, "/api/v1/storages", "")
	if list.Code != http.StatusOK || strings.Contains(list.Body.String(), "remount") {
		t.Fatalf("the list = %d, mentions a remount: %s", list.Code, list.Body)
	}
}

// A remount request is refused as a whole only for its own shape or a
// storage that is not there; each node then gets its own result, and only
// the nodes that may be remounted now get the RPC (ADR 0116 decision 5).
func TestRemountStorageAnswersEveryRequestedNode(t *testing.T) {
	f := newRemountFixture(t)
	path := fmt.Sprintf("/api/v1/storages/%d/remount", f.storage.ID)
	for name, tc := range map[string]struct {
		body, detail string
	}{
		"empty":     {`{"node_uuids":[]}`, "the list is empty"},
		"missing":   {`{}`, "the list is empty"},
		"duplicate": {`{"node_uuids":["a","a"]}`, "node a is listed twice"},
		"too many":  {`{"node_uuids":[` + strings.Repeat(`"x",`, storageremount.MaxNodes) + `"x"]}`, "more than 256 nodes"},
	} {
		rec := f.do(t, Deps{}, http.MethodPost, path, tc.body)
		want := `{"code":"FIELD_INVALID","error":"node_uuids: ` + tc.detail + `","params":{"detail":"` + tc.detail + `","field":"node_uuids"}}`
		if rec.Code != http.StatusBadRequest || strings.TrimSpace(rec.Body.String()) != want {
			t.Errorf("%s: %d %s\n want 400 %s", name, rec.Code, rec.Body, want)
		}
	}
	if rec := f.do(t, Deps{}, http.MethodPost, "/api/v1/storages/9999/remount", `{"node_uuids":["a"]}`); rec.Code != http.StatusNotFound ||
		!strings.Contains(rec.Body.String(), `"code":"NOT_FOUND"`) {
		t.Fatalf("missing storage: %d %s", rec.Code, rec.Body)
	}
	if rec := f.do(t, Deps{}, http.MethodPost, path, `{"node_uuids":["a"],"force":true}`); rec.Code != http.StatusBadRequest ||
		!strings.Contains(rec.Body.String(), "REQUEST_FIELD_UNKNOWN") {
		t.Fatalf("undeclared key: %d %s", rec.Code, rec.Body)
	}

	var mu sync.Mutex
	var called []string
	d := Deps{CallNode: func(_ context.Context, node, method string, params any) (json.RawMessage, error) {
		mu.Lock()
		called = append(called, node)
		mu.Unlock()
		if method != proto.RPCStorageRemount || params != (proto.StorageRemountParams{StorageID: f.storage.ID}) {
			t.Errorf("call %s %#v", method, params)
		}
		switch node {
		case f.nodes["outdated"].UUID:
			return json.RawMessage(`{"mount_options":"rw,vers=4.1,noatime"}`), nil
		default: // unknown: the agent finds something using the mount point
			return nil, &proto.RPCError{Code: proto.ErrorStorageRemountProbeFailed, Message: "a trial mount with the new options failed: no",
				Params: map[string]any{"reason": "unreachable", "detail": "no"}}
		}
	}}
	order := []string{"outdated", "unknown", "current", "offline", "old", "busy", "elsewhere"}
	var uuids []string
	for _, name := range order {
		uuids = append(uuids, f.nodes[name].UUID)
	}
	uuids = append(uuids, "no-such-node")
	reqBody, _ := json.Marshal(map[string]any{"node_uuids": uuids})
	rec := f.do(t, d, http.MethodPost, path, string(reqBody))
	if rec.Code != http.StatusOK {
		t.Fatalf("remount = %d %s", rec.Code, rec.Body)
	}
	var resp struct {
		Results []json.RawMessage `json:"results"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	result := func(name, rest string) string { return `{"node_uuid":"` + f.nodes[name].UUID + `",` + rest + `}` }
	refused := func(name, code, message string) string {
		return result(name, `"remounted":false,"error":{"code":"`+code+`","message":"`+message+`"}`)
	}
	want := []string{
		result("outdated", `"remounted":true,"mount_options":"rw,vers=4.1,noatime"`),
		result("unknown", `"remounted":false,"error":{"code":"STORAGE_REMOUNT_PROBE_FAILED","params":{"detail":"no","reason":"unreachable"},"message":"a trial mount with the new options failed: no"}`),
		refused("current", messages.ErrorStorageRemountNotNeeded, "the node's mount needs no remount"),
		refused("offline", messages.ErrorStorageRemountNodeOffline, "the node is offline"),
		refused("old", messages.ErrorStorageRemountAgentTooOld, "the node's agent cannot remount a storage; upgrade it"),
		result("busy", `"remounted":false,"error":{"code":"STORAGE_REMOUNT_IN_USE","params":{"instances":1},"message":"1 running instance(s) read the storage on this node"}`),
		refused("elsewhere", messages.ErrorStorageRemountNotApplicable, "the storage does not apply to node elsewhere"),
		`{"node_uuid":"no-such-node","remounted":false,"error":{"code":"NOT_FOUND","message":"no node no-such-node"}}`,
	}
	if len(resp.Results) != len(want) {
		t.Fatalf("results = %s", rec.Body)
	}
	for i, w := range want {
		if string(resp.Results[i]) != w {
			t.Errorf("result %d = %s\n want %s", i, resp.Results[i], w)
		}
	}
	slices.Sort(called)
	if wantCalled := []string{f.nodes["outdated"].UUID, f.nodes["unknown"].UUID}; !slices.Equal(called, func() []string { slices.Sort(wantCalled); return wantCalled }()) {
		t.Fatalf("RPCs went to %v, want only the nodes that may be remounted", called)
	}
}

// A node that may be remounted on a server that cannot call nodes fails the
// request with 503, a refusal before work: the service only read which nodes
// apply before it found it could not call them, and called none (ADR 0147
// decision 2); how each failed call is coded is storageremount's test.
func TestRemountStorageWithoutNodeRPCIsUnavailable(t *testing.T) {
	f := newRemountFixture(t)
	watch := watchLedgers(t)
	rec := f.do(t, Deps{}, http.MethodPost, fmt.Sprintf("/api/v1/storages/%d/remount", f.storage.ID),
		`{"node_uuids":["`+f.nodes["outdated"].UUID+`"]}`)
	if rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), `"code":"`+ErrorNodeRPCUnavailable+`"`) {
		t.Fatalf("no node RPC: %d %s", rec.Code, rec.Body)
	}
	expectRefusalBeforeWork(t, watch, "POST /api/v1/storages/{id}/remount", ErrorNodeRPCUnavailable)
}
