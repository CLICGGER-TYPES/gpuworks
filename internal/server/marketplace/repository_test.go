package marketplace

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/outbound"
	"gpuworks.ai/gpuworks/internal/server/store/marketstate"
)

func fixtureTrust(t *testing.T) repositoryTrust {
	t.Helper()
	var root repositoryTrust
	check(t, json.Unmarshal(fixture(t, "trust.json"), &root))
	return root
}

func TestRepositoryIsolation(t *testing.T) {
	ctx := t.Context()
	db := testDB(t, ":memory:")
	dir := t.TempDir()
	var publicCalls, privateCalls, proxyReads atomic.Int32
	var fail atomic.Bool
	public := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		publicCalls.Add(1)
		w.WriteHeader(503)
	}))
	defer public.Close()
	docs := map[string][]byte{}
	for _, stream := range []string{"keys", "revocations", "index"} {
		docs["/api/v1/catalog/"+stream+".json"] = fixture(t, stream+".json")
	}
	mirror := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		privateCalls.Add(1)
		if fail.Load() {
			http.Redirect(w, r, public.URL, 302)
			return
		}
		if r.Method != "GET" || docs[r.URL.Path] == nil {
			t.Errorf("unexpected private request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(404)
			return
		}
		_, _ = w.Write(docs[r.URL.Path])
	}))
	defer mirror.Close()
	tr := outbound.TransportWithRoute(func() (outbound.Route, error) { proxyReads.Add(1); return outbound.Route{Direct: true}, nil }, func() []string { return []string{"127.0.0.1"} })
	roots := x509.NewCertPool()
	roots.AddCert(public.Certificate())
	roots.AddCert(mirror.Certificate())
	tr.TLSClientConfig = &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}
	defer tr.CloseIdleConnections()
	t0 := fixtureTrust(t)
	raw, err := json.Marshal(map[string]any{"hub_id": t0.Hub, "root": t0.Root, "official": t0.Official, "endpoint": public.URL})
	check(t, err)
	check(t, os.WriteFile(filepath.Join(dir, "flitai.json"), raw, 0600))
	opts := OfflineConfig{Directory: dir, Now: func() time.Time { return testNow }}
	repo, err := OpenRepository(ctx, db, nil, opts, tr)
	check(t, err)
	v := repo.Settings()
	if v.Mode != "flitai" || v.Endpoint != public.URL || !repo.OnlineEnabled() || publicCalls.Load() != 0 {
		t.Fatalf("unexpected defaults: %+v", v)
	}
	prev := repo.current.Load().preview.catalog
	if _, err = repo.ListPlans(ctx, "", ""); err == nil || publicCalls.Load() != 1 {
		t.Fatal("default FlitAI selection did not reach the configured Hub")
	}
	before := proxyReads.Load()
	update := dto.TemplateRepositoryUpdate{Mode: "private", Revision: v.Revision, HubID: "flitai", Enabled: true, Endpoint: mirror.URL}
	for _, url := range []string{public.URL, "http://10.0.0.1", "https://8.8.8.8", "https://[::ffff:1.1.1.1]", "https://user:pass@10.0.0.1", "https://10.0.0.1/repo.git"} {
		bad := update
		bad.Endpoint = url
		if _, err := repo.apply(ctx, bad, nil); err == nil {
			t.Fatalf("accepted %s", url)
		}
	}
	v, err = repo.apply(ctx, update, nil)
	check(t, err)
	if _, err = repo.apply(ctx, update, nil); !errors.Is(err, marketstate.ErrConflict) {
		t.Fatalf("stale settings: %v", err)
	}
	if _, err = prev.client.Get(public.URL); err == nil {
		t.Fatal("retired generation could send")
	}
	plans, err := repo.ListPlans(ctx, "", "")
	check(t, err)
	if len(plans.Items) != 4 || privateCalls.Load() != 3 {
		t.Fatalf("mirror sync failed: %d plans, %d calls", len(plans.Items), privateCalls.Load())
	}
	fail.Store(true)
	repo, err = OpenRepository(ctx, db, nil, opts, tr)
	check(t, err)
	page, err := repo.CatalogPage(ctx, dto.CommunityCatalogQuery{Limit: 10}, dto.CommunityCatalogAccess{})
	check(t, err)
	if !page.SyncFailed || len(page.Items) != 4 || repo.Settings().Mode != "private" || privateCalls.Load() != 4 {
		t.Fatal("failed private refresh did not keep the signed catalog")
	}
	if publicCalls.Load() != 1 || proxyReads.Load() != before {
		t.Fatal("private mode reached a proxy or public fallback")
	}
	newTrust := t0
	newTrust.Hub = "company"
	trust, err := json.Marshal(newTrust)
	check(t, err)
	v, err = repo.apply(ctx, dto.TemplateRepositoryUpdate{Mode: "private", HubID: "company", Trust: string(trust), Revision: v.Revision, Enabled: true, Endpoint: mirror.URL}, nil)
	check(t, err)
	if _, err = repo.ListPlans(ctx, "flitai", ""); err == nil || len(v.TrustedHubs) != 2 {
		t.Fatal("inactive catalog became selectable or trust history lost")
	}
	newTrust.Root, newTrust.Official = newTrust.Official, newTrust.Root
	trust, err = json.Marshal(newTrust)
	check(t, err)
	if _, err = repo.apply(ctx, dto.TemplateRepositoryUpdate{Mode: "private", Revision: v.Revision, HubID: "company", Endpoint: mirror.URL, Trust: string(trust)}, nil); !errors.Is(err, ErrUntrusted) {
		t.Fatal("replaced pinned keys")
	}
	v, err = repo.apply(ctx, dto.TemplateRepositoryUpdate{Mode: "offline", Revision: v.Revision}, nil)
	check(t, err)
	if repo.OnlineEnabled() || repo.LocalCatalog() || v.Endpoint != "" || repo.current.Load().preview.catalog.client != nil {
		t.Fatal("offline mode retained a client")
	}
	// A legacy public opt-in cannot override a saved offline selection.
	raw, err = json.Marshal(t0)
	check(t, err)
	check(t, os.WriteFile(filepath.Join(dir, "trust.json"), raw, 0600))
	check(t, os.WriteFile(filepath.Join(dir, "online.json"), []byte(`{"enabled":true,"hub_id":"flitai","endpoint":"`+public.URL+`"}`), 0600))
	repo, err = OpenRepository(ctx, db, nil, opts, tr)
	check(t, err)
	if repo.OnlineEnabled() || repo.Settings().Mode != "offline" || publicCalls.Load() != 1 {
		t.Fatal("restart re-enabled public traffic")
	}
	opts.ReadOnly = true
	follower, err := OpenRepository(ctx, db, nil, opts, tr)
	check(t, err)
	if _, err = follower.apply(ctx, update, nil); !errors.Is(err, ErrOffline) {
		t.Fatal("follower accepted a change")
	}
}

func TestRepositoryDeploymentLock(t *testing.T) {
	ctx := t.Context()
	db := testDB(t, ":memory:")
	dir := t.TempDir()
	opts := OfflineConfig{Directory: dir, Now: func() time.Time { return testNow }}
	tr := outbound.Transport(nil)
	root, err := json.Marshal(fixtureTrust(t))
	check(t, err)
	check(t, os.WriteFile(filepath.Join(dir, "trust.json"), root, 0600))
	check(t, os.WriteFile(filepath.Join(dir, "online.json"), []byte(`{"enabled":true,"hub_id":"flitai","endpoint":"https://hub.example.org"}`), 0600))
	repo, err := OpenRepository(ctx, db, nil, opts, tr)
	check(t, err)
	v, err := repo.apply(ctx, dto.TemplateRepositoryUpdate{Revision: repo.Settings().Revision, Mode: flitai, Enabled: true}, nil)
	check(t, err)
	if !v.Enabled {
		t.Fatal("setup did not persist the public opt-in")
	}
	check(t, os.WriteFile(filepath.Join(dir, "private-only"), nil, 0600))
	repo, err = OpenRepository(ctx, db, nil, opts, tr)
	check(t, err)
	v = repo.Settings()
	if !v.PrivateOnly || v.Mode != offline || v.Enabled || repo.current.Load().preview.catalog.client != nil {
		t.Fatal("deployment lock ignored prior public opt-in")
	}
	if _, err = repo.apply(ctx, dto.TemplateRepositoryUpdate{Revision: v.Revision, Mode: flitai, Enabled: true}, nil); !errors.Is(err, ErrOffline) {
		t.Fatal("API bypassed deployment lock")
	}
	if _, err = repo.apply(ctx, dto.TemplateRepositoryUpdate{Revision: v.Revision, Mode: private, Endpoint: "https://repo.local", HubID: flitai, Enabled: true}, nil); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"keys.json", "revocations.json"} {
		check(t, os.WriteFile(filepath.Join(dir, name), fixture(t, name), 0600))
	}
	repo, err = OpenRepository(ctx, db, nil, opts, tr)
	check(t, err)
	rows, err := db.CommunityStreams(ctx, flitai)
	check(t, err)
	if len(rows) != 2 || repo.Settings().Mode != private || !repo.OnlineEnabled() {
		t.Fatal("operator rotations or private selection lost on restart")
	}
}

func TestRepositoryArchivePaths(t *testing.T) {
	for _, name := range []string{"../index.json", "/index.json", "dir\\file", "keys.json", "./index.json"} {
		var b bytes.Buffer
		z := zip.NewWriter(&b)
		for _, path := range []string{"keys.json", "revocations.json", "index.json", name} {
			w, err := z.Create(path)
			check(t, err)
			_, err = w.Write([]byte("test"))
			check(t, err)
		}
		check(t, z.Close())
		if _, err := readBundle(context.Background(), b.Bytes()); !errors.Is(err, ErrArtifact) {
			t.Fatalf("unexpected entry accepted %q", name)
		}
	}
}
