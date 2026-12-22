//go:build linux && dqlite

package app

import (
	"bytes"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"gpuworks.ai/gpuworks/internal/server/memberdata"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// holderRoute is one of the four routes that read a member's bytes.
type holderRoute struct {
	name string
	// request asks for digest, whose length is size, as caller.
	request func(leaf *x509.Certificate, digest string, size int64) *http.Request
}

var holderRoutes = []holderRoute{
	{"GET copy", func(leaf *x509.Certificate, digest string, _ int64) *http.Request {
		return holderRouteRequest(leaf, http.MethodGet, materialReplicaPath+"/"+digest, nil)
	}},
	{"HEAD copy", func(leaf *x509.Certificate, digest string, _ int64) *http.Request {
		return holderRouteRequest(leaf, http.MethodHead, materialReplicaPath+"/"+digest, nil)
	}},
	{"batch", func(leaf *x509.Certificate, digest string, size int64) *http.Request {
		raw, _ := json.Marshal(materialBatchRequest{Files: []materialBatchItem{{Digest: digest, Bytes: size}}})
		r := holderRouteRequest(leaf, http.MethodPost, materialBatchPath, raw)
		r.Header.Set("Content-Type", "application/json")
		return r
	}},
	{"package", func(leaf *x509.Certificate, digest string, _ int64) *http.Request {
		return holderRouteRequest(leaf, http.MethodGet, materialPackagePath+"/"+digest, nil)
	}},
}

func holderRouteRequest(leaf *x509.Certificate, method, target string, body []byte) *http.Request {
	r := httptest.NewRequest(method, target, bytes.NewReader(body))
	r.TLS = &tls.ConnectionState{HandshakeComplete: true, PeerCertificates: []*x509.Certificate{leaf}, VerifiedChains: [][]*x509.Certificate{{leaf}}}
	return r
}

// routes answers the fixture member's material routes.
func (f *holderGateFixture) routes() http.Handler {
	router := chi.NewRouter()
	registerEnrollmentMaterialReceiver(router, f.bundle, f.st, f.receiver, newMaterialRequestTracker())
	return router
}

// ask sends route's request for digest as caller and answers the response.
func ask(handler http.Handler, route holderRoute, leaf *x509.Certificate, digest string, size int64) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, route.request(leaf, digest, size))
	return w
}

// forbidden answers whether w is the 403 MATERIAL_READ_FORBIDDEN.
func forbidden(w *httptest.ResponseRecorder) bool {
	return w.Code == http.StatusForbidden && w.Header().Get(materialManifestRefusalHeader) == messages.ErrorMaterialReadForbidden
}

// secretMaterialFiles answers one file below every registered path of the
// master key and the member identity, by path relative to the data
// directory: the seed's layout and the joiner's.
func secretMaterialFiles(t *testing.T) []string {
	t.Helper()
	var files []string
	for _, class := range []memberdata.Class{memberdata.ClassMasterSecret, memberdata.ClassMemberIdentity} {
		for _, p := range memberdata.ClassPaths(class) {
			name := p.Name
			if strings.HasSuffix(name, "/") {
				name += "server.key"
			}
			if strings.ContainsAny(name, "*?[") {
				t.Fatalf("registered secret path %q is a pattern; give the test a concrete file for it", p.Name)
			}
			files = append(files, name)
		}
	}
	if len(files) < 7 {
		t.Fatalf("only %d registered secret paths: %v", len(files), files)
	}
	return files
}

// GWKS-1107, table-driven over every registered path of the master key and
// the member identity (the seed's cluster-enrollment/, master.key and
// transport keys, the joiner's gpuworks.db.join/ files) and the four holder
// routes: the member's own pass puts none of them into its canonical copies,
// and a member asking for one is answered exactly as a caller that may not
// read at all, 403 MATERIAL_READ_FORBIDDEN (ADR 0148 decision 1).
//
//	go test -tags dqlite,linux -count=1 -run TestMaterialSecretsAreForbiddenOnEveryHolderRoute ./internal/server/app
func TestMaterialSecretsAreForbiddenOnEveryHolderRoute(t *testing.T) {
	f := newHolderGateFixture(t)
	data := filepath.Dir(f.receiver.Root())
	openMaterialHoldersForTest(f.receiver, materialWanted{}, store.ClusterTransportMember{ID: 1, KeyFingerprint: f.seedKey})
	handler := f.routes()
	for _, name := range secretMaterialFiles(t) {
		t.Run(name, func(t *testing.T) {
			class, ok := memberdata.Lookup(name)
			if !ok || !memberdata.Secret(class.Class) {
				t.Fatalf("%s is not registered as a secret: %+v", name, class)
			}
			body := []byte("secret bytes of " + name)
			full := filepath.Join(data, filepath.FromSlash(name))
			if err := os.MkdirAll(filepath.Dir(full), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(full, body, 0o600); err != nil {
				t.Fatal(err)
			}
			digest := materialTestDigest(body)
			if _, err := persistLocalMaterialInventory(t.Context(), data, f.st, 1, MaterialInventory{Files: []MaterialFile{{Class: class.Class, Path: full, SHA256: digest, Bytes: int64(len(body))}}}); err != nil {
				t.Fatal(err)
			}
			if _, err := os.Lstat(filepath.Join(f.receiver.Root(), digest[:2], digest)); !os.IsNotExist(err) {
				t.Fatalf("the pass copied %s into the canonical copies: %v", name, err)
			}
			for _, route := range holderRoutes {
				member, stranger := ask(handler, route, f.seed, digest, int64(len(body))), ask(handler, route, f.unknown, digest, int64(len(body)))
				if !forbidden(member) || !forbidden(stranger) || member.Body.String() != stranger.Body.String() {
					t.Fatalf("%s: a member got %d %q, a caller that may not read %d %q; want the same 403", route.name, member.Code, member.Body, stranger.Code, stranger.Body)
				}
			}
		})
	}
}

// GWKS-1107, upgrading from what earlier versions left: other members'
// private keys and master key in this member's canonical copies, each with
// this member's index row. Before the first cleanup the four routes answer
// 503 without a verdict and serve no byte; the first cleanup removes those
// copies and their rows and keeps the current manifest and its agent
// override, which the routes then serve, while the removed digests are 403.
// With the gate opened and no cleanup, such a copy is still 403 on all four
// routes (ADR 0148 decision 1).
//
//	go test -tags dqlite,linux -count=1 -run TestMaterialUpgradeRemovesSecretCopiesBeforeServing ./internal/server/app
func TestMaterialUpgradeRemovesSecretCopiesBeforeServing(t *testing.T) {
	f := &copySweepFixture{holderGateFixture: newHolderGateFixture(t)}
	f.data = filepath.Dir(f.receiver.Root())
	handler := f.routes()
	var secrets []string
	for _, name := range []string{"server.key", "ca.key", "master.key"} {
		secrets = append(secrets, f.put(t, "another member's "+name))
	}
	size := int64(len("another member's server.key"))
	for _, route := range holderRoutes {
		for _, digest := range append(secrets[:1:1], f.override) {
			w := ask(handler, route, f.seed, digest, size)
			if w.Code != http.StatusServiceUnavailable || w.Header().Get(materialRefusalHeader) != materialRefusalAuthorization || bytes.Contains(w.Body.Bytes(), []byte("another member's")) || bytes.Contains(w.Body.Bytes(), []byte("holder gate")) {
				t.Fatalf("%s before the first cleanup: %d %v %q, want 503 without a verdict", route.name, w.Code, w.Header(), w.Body)
			}
		}
	}

	// With the gate opened and no cleanup, the copies are still forbidden.
	openMaterialHoldersForTest(f.receiver, materialWanted{}, store.ClusterTransportMember{ID: 1, KeyFingerprint: f.seedKey})
	for _, route := range holderRoutes {
		for _, digest := range secrets {
			if w := ask(handler, route, f.seed, digest, size); !forbidden(w) {
				t.Fatalf("%s of a secret copy without cleanup: %d %q, want 403", route.name, w.Code, w.Body)
			}
		}
	}

	// The first cleanup, run as the member's pass runs it, on a member whose
	// gate is still closed.
	f.receiver.SetHolders(new(materialHolders))
	handler = f.routes()
	a := &App{cfg: Config{DataDir: f.data}, store: f.st}
	a.materials.Holders.Store(f.receiver.Holders())
	f.receiver.Holders().ObserveMembers([]store.ClusterTransportMember{{ID: 1, KeyFingerprint: f.seedKey}})
	a.completeMaterialsLogged(t.Context(), f.bundle, 1)
	for _, digest := range secrets {
		if copied, indexed := f.has(digest); copied || indexed {
			t.Fatalf("a secret copy stayed after the first cleanup: copy %v row %v", copied, indexed)
		}
		for _, route := range holderRoutes {
			if w := ask(handler, route, f.seed, digest, size); !forbidden(w) {
				t.Fatalf("%s of a removed secret copy: %d %q, want 403", route.name, w.Code, w.Body)
			}
		}
	}
	overrideSize := int64(len("holder gate dl/override-agent"))
	for _, digest := range []string{f.manifest, f.override} {
		if copied, indexed := f.has(digest); !copied || !indexed {
			t.Fatalf("%s was removed: copy %v row %v", digest, copied, indexed)
		}
	}
	for _, route := range holderRoutes[:3] {
		if w := ask(handler, route, f.seed, f.override, overrideSize); w.Code != http.StatusOK {
			t.Fatalf("%s of the current manifest's agent override: %d %q, want 200", route.name, w.Code, w.Body)
		}
	}
	if w := ask(handler, holderRoutes[0], f.seed, f.override, overrideSize); !bytes.Equal(w.Body.Bytes(), []byte("holder gate dl/override-agent")) {
		t.Fatalf("the agent override's bytes: %q", w.Body)
	}
}

// GWKS-1076, GWKS-1107. The holder routes open as soon as the replicated
// database answers, before the first completion: the first derivation and
// the cleanup of the canonical copies run without asking any member for
// bytes, remove the secrets an earlier version left, and open the routes.
// That first cleanup leaves the consumer files alone and is no derivation
// of theirs: an old offline image no row names is first seen by the next
// completion and still on disk after it (ADR 0148 decisions 1 and 4).
//
//	go test -tags dqlite,linux -count=1 -run TestMaterialHoldersOpenBeforeTheFirstCompletion ./internal/server/app
func TestMaterialHoldersOpenBeforeTheFirstCompletion(t *testing.T) {
	f := &copySweepFixture{holderGateFixture: newHolderGateFixture(t)}
	f.data = filepath.Dir(f.receiver.Root())
	secret := f.put(t, "another member's server.key")
	size := int64(len("another member's server.key"))
	dir, ok := memberdata.ClassDir(MaterialOfflineImage)
	if !ok {
		t.Fatal("offline images have no directory")
	}
	image := filepath.Join(f.data, filepath.FromSlash(dir), materialTestDigest([]byte("old image"))+".tar")
	if err := os.MkdirAll(filepath.Dir(image), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(image, []byte("old image"), 0o600); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-time.Hour)
	if err := os.Chtimes(image, old, old); err != nil {
		t.Fatal(err)
	}

	f.receiver.SetHolders(new(materialHolders))
	handler := f.routes()
	a := &App{cfg: Config{DataDir: f.data}, store: f.st}
	a.materials.Holders.Store(f.receiver.Holders())
	f.receiver.Holders().ObserveMembers([]store.ClusterTransportMember{{ID: 1, KeyFingerprint: f.seedKey}})
	overrideSize := int64(len("holder gate dl/override-agent"))
	if w := ask(handler, holderRoutes[0], f.seed, f.override, overrideSize); w.Code != http.StatusServiceUnavailable {
		t.Fatalf("before the first cleanup: %d, want 503", w.Code)
	}
	if err := a.openMaterialHolders(t.Context(), f.bundle, 1); err != nil {
		t.Fatal(err)
	}
	if copied, indexed := f.has(secret); copied || indexed {
		t.Fatalf("a secret copy stayed after the first cleanup: copy %v row %v", copied, indexed)
	}
	for _, route := range holderRoutes {
		if w := ask(handler, route, f.seed, secret, size); !forbidden(w) {
			t.Fatalf("%s of a removed secret copy: %d %q, want 403", route.name, w.Code, w.Body)
		}
	}
	if w := ask(handler, holderRoutes[0], f.seed, f.override, overrideSize); w.Code != http.StatusOK || w.Body.String() != "holder gate dl/override-agent" {
		t.Fatalf("the current manifest's agent override once open: %d %q", w.Code, w.Body)
	}
	if _, err := os.Stat(image); err != nil {
		t.Fatalf("the first cleanup removed a consumer file: %v", err)
	}
	// Opening again does nothing.
	if err := a.openMaterialHolders(t.Context(), f.bundle, 1); err != nil {
		t.Fatal(err)
	}
	a.completeMaterialsLogged(t.Context(), f.bundle, 1)
	if _, err := os.Stat(image); err != nil {
		t.Fatalf("the first completion after the routes opened removed an image it saw for the first time: %v", err)
	}
}

// A cleanup that fails leaves the holder routes closed, through the opening
// and through a completion's cleanup alike: a copy no member may read is
// still there, so nothing is served until a cleanup removes it (ADR 0148
// decision 1).
//
//	GPUWORKS_DQLITE_BIN=<helper> go test -tags dqlite,nosqlite3 -count=1 -run TestMaterialHoldersStayClosedWhileTheCleanupFails ./internal/server/app
func TestMaterialHoldersStayClosedWhileTheCleanupFails(t *testing.T) {
	f := &copySweepFixture{holderGateFixture: newHolderGateFixture(t)}
	f.data = filepath.Dir(f.receiver.Root())
	secret := f.put(t, "another member's server.key")
	f.receiver.SetHolders(new(materialHolders))
	handler := f.routes()
	a := &App{cfg: Config{DataDir: f.data}, store: f.st}
	a.materials.Holders.Store(f.receiver.Holders())
	f.receiver.Holders().ObserveMembers([]store.ClusterTransportMember{{ID: 1, KeyFingerprint: f.seedKey}})
	overrideSize := int64(len("holder gate dl/override-agent"))

	// The index rows of the copies to remove cannot be forgotten outside
	// the serving phase, so the cleanup fails.
	if err := f.st.DB().Exec("UPDATE maintenance_phase SET phase='freezing',revision=revision+1").Error; err != nil {
		t.Fatal(err)
	}
	if err := a.openMaterialHolders(t.Context(), f.bundle, 1); err == nil {
		t.Fatal("opening with a cleanup that failed answered no error")
	}
	a.completeMaterialsLogged(t.Context(), f.bundle, 1)
	if w := ask(handler, holderRoutes[0], f.seed, f.override, overrideSize); w.Code != http.StatusServiceUnavailable {
		t.Fatalf("after cleanups that failed: %d, want 503", w.Code)
	}
	if copied, indexed := f.has(secret); !copied || !indexed {
		t.Fatalf("a cleanup that failed removed the secret copy: copy %v row %v", copied, indexed)
	}

	if err := f.st.DB().Exec("UPDATE maintenance_phase SET phase='serving',revision=revision+1").Error; err != nil {
		t.Fatal(err)
	}
	if err := a.openMaterialHolders(t.Context(), f.bundle, 1); err != nil {
		t.Fatal(err)
	}
	if w := ask(handler, holderRoutes[0], f.seed, f.override, overrideSize); w.Code != http.StatusOK {
		t.Fatalf("once a cleanup succeeded: %d, want 200", w.Code)
	}
}
