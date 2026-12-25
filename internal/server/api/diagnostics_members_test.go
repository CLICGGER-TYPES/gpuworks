package api

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/debuglog"
	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/diagnostics"
	"gpuworks.ai/gpuworks/internal/server/memberdata"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/testenv/memdb"
)

// memberBundlePeers stands in for the member route: each other member is a
// manager of its own, asked through its AnswerBundles within the route's
// bound and streamed from its OpenBundle; a member in down answers nothing.
type memberBundlePeers struct {
	self     uint64
	members  []diagnostics.ClusterMember
	managers map[uint64]*diagnostics.Manager
	down     map[uint64]bool
}

func (p *memberBundlePeers) Members(context.Context) ([]memberdata.Member, error) {
	out := make([]memberdata.Member, len(p.members))
	for i, m := range p.members {
		out[i] = memberdata.Member{ID: m.ID, Name: diagnostics.MemberName(m), Self: m.ID == p.self}
	}
	return out, nil
}

func (p *memberBundlePeers) AskBundles(_ context.Context, member memberdata.Member, question []byte) ([]byte, error) {
	if p.down[member.ID] {
		return nil, errors.New("connection refused")
	}
	return p.managers[member.ID].AnswerBundles(question, 64<<10)
}

func (p *memberBundlePeers) OpenBundle(_ context.Context, member memberdata.Member, id string) (io.ReadCloser, int64, error) {
	if p.down[member.ID] {
		return nil, 0, errors.New("connection refused")
	}
	f, b, err := p.managers[member.ID].OpenBundle(id)
	if err != nil {
		return nil, 0, err
	}
	return f, b.SizeBytes, nil
}

// writeKeptBundle leaves a ready collection in m's directory as a finished
// collection does: its manifest and its archive.
func writeKeptBundle(t *testing.T, m *diagnostics.Manager, id, created string, archive []byte) {
	t.Helper()
	if err := os.MkdirAll(m.BundleDir(), 0o700); err != nil {
		t.Fatal(err)
	}
	manifest := `{"id":"` + id + `","requested_by":"admin","created_at":"` + created + `","from":"` + created + `","to":"` + created +
		`","deployment_ids":[],"instance_uuids":[],"node_uuids":[],"doctor":false,"server_version":"","state":"ready","size_bytes":` +
		strconv.Itoa(len(archive)) + `,"items":[{"path":"server/gpuworks-server.log","status":"pass","bytes":1}]}`
	if err := os.WriteFile(filepath.Join(m.BundleDir(), id+".json"), []byte(manifest), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(m.BundleDir(), id+".tar.gz"), archive, 0o600); err != nil {
		t.Fatal(err)
	}
}

// ADR 0120 decision 3 on the wire: the list names the member that keeps
// each collection and the members that did not answer; another member's
// collection reads and downloads through this one, byte for byte; one on a
// member that does not answer is 503 DIAGNOSTICS_BUNDLE_MEMBER_UNAVAILABLE
// with the member's name.
func TestDiagnosticsBundlesAcrossClusterMembers(t *testing.T) {
	st, err := store.Open(memdb.DSN(t, ""), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	signer, _ := roleTestToken(t, st, "member")
	_, admin := roleTestToken(t, st, "admin")
	peers := &memberBundlePeers{
		self:     1,
		members:  []diagnostics.ClusterMember{{ID: 1, Address: "member-a:9001"}, {ID: 2, Address: "member-b:9001"}, {ID: 3, Address: "member-c:9001"}},
		managers: map[uint64]*diagnostics.Manager{}, down: map[uint64]bool{},
	}
	for _, id := range []uint64{1, 2, 3} {
		peers.managers[id] = diagnostics.NewManager(t.TempDir(), debuglog.New(slog.NewTextHandler(io.Discard, nil)), offlineNodes{}, testScope{st}, slog.New(slog.DiscardHandler))
	}
	local := peers.managers[1]
	local.SetBundlePeers(peers)
	writeKeptBundle(t, local, "bundle-a", "2026-12-01T10:00:00Z", []byte("a"))
	writeKeptBundle(t, peers.managers[2], "bundle-b", "2026-12-01T10:01:00Z", []byte("b"))
	writeKeptBundle(t, peers.managers[3], "bundle-c", "2026-12-01T10:02:00Z", []byte("c"))
	router := Router(Deps{Store: st, AuthSigner: signer, Diagnostics: local})
	call := func(path string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.Header.Set("Authorization", "Bearer "+admin)
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		return rec
	}
	bundle := func(id, created, member string) string {
		return `{"id":"` + id + `","requested_by":"admin","created_at":"` + created + `","from":"` + created + `","to":"` + created +
			`","deployment_ids":[],"instance_uuids":[],"node_uuids":[],"doctor":false,"state":"ready","size_bytes":1,` +
			`"items":[{"id":"server_log","path":"server/gpuworks-server.log","status":"pass","bytes":1}],"member":"` + member + `"}`
	}
	limits := `"limits":{"default_window_seconds":3600,"max_window_seconds":604800,"max_nodes":64,"max_instances":64,"keep_days":7},"suggested_scope":{"window_seconds":86400,"deployment_ids":[],"failed_deployment_ids":[],"node_uuids":[]}`
	if rec := call("/api/v1/diagnostics/bundles"); rec.Code != http.StatusOK || strings.TrimSpace(rec.Body.String()) != `{"bundles":[`+
		bundle("bundle-c", "2026-12-01T10:02:00Z", "member-c:9001")+","+bundle("bundle-b", "2026-12-01T10:01:00Z", "member-b:9001")+","+
		bundle("bundle-a", "2026-12-01T10:00:00Z", "member-a:9001")+`],`+limits+`}` {
		t.Fatalf("list = %d %s", rec.Code, rec.Body.String())
	}
	if rec := call("/api/v1/diagnostics/bundles/bundle-b"); rec.Code != http.StatusOK || strings.TrimSpace(rec.Body.String()) != bundle("bundle-b", "2026-12-01T10:01:00Z", "member-b:9001") {
		t.Fatalf("another member's collection = %d %s", rec.Code, rec.Body.String())
	}
	if rec := call("/api/v1/diagnostics/bundles/bundle-b/download"); rec.Code != http.StatusOK || rec.Body.String() != "b" ||
		rec.Header().Get("Content-Length") != "1" || rec.Header().Get("Content-Type") != "application/gzip" ||
		rec.Header().Get("Content-Disposition") != `attachment; filename="gpuworks-diagnostics-bundle-b.tar.gz"` {
		t.Fatalf("another member's download = %d %v %q", rec.Code, rec.Header(), rec.Body.String())
	}
	if rec := call("/api/v1/diagnostics/bundles/bundle-a/download"); rec.Code != http.StatusOK || rec.Body.String() != "a" {
		t.Fatalf("own download = %d %q", rec.Code, rec.Body.String())
	}

	peers.down[3] = true
	if rec := call("/api/v1/diagnostics/bundles"); rec.Code != http.StatusOK || strings.TrimSpace(rec.Body.String()) != `{"bundles":[`+
		bundle("bundle-b", "2026-12-01T10:01:00Z", "member-b:9001")+","+bundle("bundle-a", "2026-12-01T10:00:00Z", "member-a:9001")+
		`],`+limits+`,"partial":true,"unavailable_members":["member-c:9001"]}` {
		t.Fatalf("list with a member down = %d %s", rec.Code, rec.Body.String())
	}
	// A refusal before work on both routes, registered for each, in the
	// refusal's one shape with retry (ADR 0147 decisions 2 and 3 A): the
	// handler's ledger opened and nothing was sent inside it.
	unavailable := `{"code":"DIAGNOSTICS_BUNDLE_MEMBER_UNAVAILABLE","error":"the collection is kept on a control-plane member that did not answer","params":{"bundle":"bundle-c","member":"member-c:9001"},"retry":false}`
	watch := watchLedgers(t)
	for _, path := range []string{"/api/v1/diagnostics/bundles/bundle-c", "/api/v1/diagnostics/bundles/bundle-c/download"} {
		watch.reset()
		if rec := call(path); rec.Code != http.StatusServiceUnavailable || strings.TrimSpace(rec.Body.String()) != unavailable {
			t.Fatalf("%s with its member down = %d %s", path, rec.Code, rec.Body.String())
		}
		if opened, _, _, inside, _ := watch.seen(); opened != 1 || len(inside) != 0 {
			t.Fatalf("%s: ledgers opened %d, sent %v before the refusal", path, opened, inside)
		}
	}
	for _, route := range []string{"GET /api/v1/diagnostics/bundles/{id}", "GET /api/v1/diagnostics/bundles/{id}/download"} {
		if !refusalsBeforeWork[route]["DIAGNOSTICS_BUNDLE_MEMBER_UNAVAILABLE"] {
			t.Errorf("(%s, DIAGNOSTICS_BUNDLE_MEMBER_UNAVAILABLE) is not registered", route)
		}
	}
	peers.down[3] = false
	if rec := call("/api/v1/diagnostics/bundles/nope/download"); rec.Code != http.StatusNotFound ||
		strings.TrimSpace(rec.Body.String()) != `{"code":"DIAGNOSTICS_BUNDLE_NOT_FOUND","error":"no such diagnostics collection ready to download","params":{"bundle":"nope"}}` {
		t.Fatalf("missing download = %d %s", rec.Code, rec.Body.String())
	}
}
