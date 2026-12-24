package marketplace

import (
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

type discoveryLab struct {
	url                                    string
	tr                                     *outbound.SafeTransport
	docs                                   map[string][]byte
	calls, lookups, redirects, discoveries atomic.Int32
	fault                                  atomic.Value
}

func newDiscoveryLab(t *testing.T) *discoveryLab {
	t.Helper()
	d := &discoveryLab{docs: map[string][]byte{}}
	trust := fixtureTrust(t)
	encode := func(doc repositoryTrust) []byte {
		raw, err := json.Marshal(doc)
		check(t, err)
		return raw
	}
	for _, stream := range []string{"keys", "revocations", "index"} {
		d.docs["/api/v1/catalog/"+stream+".json"] = fixture(t, stream+".json")
	}
	trustDoc := encode(trust)
	changed := trust
	changed.Root, changed.Official = trust.Official, trust.Root
	changedDoc := encode(changed)
	other := trust
	other.Hub = "other"
	otherDoc := encode(other)
	community := trust
	community.Official = publicRoot{}
	communityDoc := encode(community)
	redirect := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		d.redirects.Add(1)
		w.WriteHeader(503)
	}))
	t.Cleanup(redirect.Close)
	d.fault.Store("")
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		d.calls.Add(1)
		if r.Method != "GET" || r.URL.RawQuery != "" || r.Header.Get("Authorization") != "" || r.Header.Get("Cookie") != "" {
			t.Errorf("unexpected request to %s", r.URL)
		}
		fault := d.fault.Load().(string)
		if fault == "redirect" {
			http.Redirect(w, r, redirect.URL, 302)
			return
		}
		if fault == "down" {
			w.WriteHeader(503)
			return
		}
		raw := d.docs[r.URL.Path]
		if r.URL.Path == "/api/v1/catalog/trust.json" {
			d.discoveries.Add(1)
			raw = trustDoc
			switch fault {
			case "changed":
				raw = changedDoc
			case "other":
				raw = otherDoc
			case "missing official":
				raw = communityDoc
			case "oversize":
				raw = append(make([]byte, 8193), trustDoc...)
			case "extra":
				raw = append(append([]byte{}, trustDoc[:len(trustDoc)-1]...), []byte(`,"endpoint":"https://example.invalid"}`)...)
			}
		}
		if fault == "bad index" && r.URL.Path == "/api/v1/catalog/index.json" {
			raw = []byte("{}")
		}
		if raw == nil {
			t.Errorf("unexpected request %v", r.URL)
			w.WriteHeader(404)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(raw)
	}))
	t.Cleanup(server.Close)
	d.url = server.URL
	d.tr = outbound.TransportWithRoute(func() (outbound.Route, error) {
		d.lookups.Add(1)
		return outbound.Route{Direct: true}, nil
	}, func() []string { return []string{"127.0.0.1"} })
	pool := x509.NewCertPool()
	pool.AddCert(server.Certificate())
	d.tr.TLSClientConfig = &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}
	t.Cleanup(d.tr.CloseIdleConnections)
	return d
}

func TestRepositoryFlitAIDefault(t *testing.T) {
	ctx := t.Context()
	db := testDB(t, ":memory:")
	opts := OfflineConfig{Directory: t.TempDir(), Now: func() time.Time { return testNow }}
	d := newDiscoveryLab(t)
	repo, err := OpenRepository(ctx, db, nil, opts, d.tr)
	check(t, err)
	v := repo.Settings()
	if !v.Enabled || v.Mode != flitai || v.Endpoint != "https://flitai.io/marketplace" || v.FlitAIEndpoint != v.Endpoint || len(v.TrustedHubs) != 0 {
		t.Fatalf("unexpected default: %+v", v)
	}
	link, err := repo.ResolveLink([]byte(`{"link":"https://flitai.io/import/P2/R20"}`))
	check(t, err)
	if link.Hub != flitai || d.lookups.Load() != 0 {
		t.Fatal("link parsing must stay local")
	}
	if _, err = repo.ResolveLink([]byte(`{"link":"https://another.example/import/P2/R20"}`)); err == nil {
		t.Fatal("accepted another site")
	}
	if _, err = repo.apply(ctx, dto.TemplateRepositoryUpdate{Mode: flitai, Endpoint: d.url, Revision: v.Revision, Enabled: true}, nil); err == nil {
		t.Fatal("replaced official endpoint")
	}
	// Substitute the local TLS origin for the unlaunched site. The real
	// repository still has to discover and commit the publisher on first read.
	cfg := repo.current.Load().config
	cfg.PublicEndpoint = d.url + "/marketplace"
	cfg.Endpoint = cfg.PublicEndpoint
	view, err := repo.build(cfg, nil)
	check(t, err)
	repo.current.Store(view)
	for _, fault := range []string{"down", "other", "bad index", "redirect"} {
		d.fault.Store(fault)
		if _, err = repo.ListPlans(ctx, "", ""); err == nil {
			t.Fatalf("accepted %s", fault)
		}
		if raw, err := db.TemplateRepository(ctx); err != nil || raw != "" {
			t.Fatal("failed discovery persisted settings")
		}
	}
	if d.redirects.Load() != 0 {
		t.Fatal("followed a redirect")
	}
	d.fault.Store("")
	discoveries := d.discoveries.Load()
	page, err := repo.CatalogPage(ctx, dto.CommunityCatalogQuery{Limit: 10}, dto.CommunityCatalogAccess{})
	check(t, err)
	if page.SyncFailed || len(page.Items) != 4 || d.discoveries.Load() != discoveries+1 {
		t.Fatalf("could not browse: %+v", page)
	}
	repo, err = OpenRepository(ctx, db, nil, opts, d.tr)
	check(t, err)
	if _, err = repo.ListPlans(ctx, "", ""); err != nil || d.discoveries.Load() != discoveries+1 {
		t.Fatal("did not retain pin on restart", err)
	}
}

func TestRepositoryByAddress(t *testing.T) {
	ctx := t.Context()
	db := testDB(t, ":memory:")
	opts := OfflineConfig{Directory: t.TempDir(), Now: func() time.Time { return testNow }}
	check(t, os.WriteFile(filepath.Join(opts.Directory, "private-only"), nil, 0600))
	d := newDiscoveryLab(t)
	start := func() *Repository {
		repo, err := OpenRepository(ctx, db, nil, opts, d.tr)
		check(t, err)
		return repo
	}
	repo := start()
	update := dto.TemplateRepositoryUpdate{Mode: private, Enabled: true, Endpoint: d.url + "/marketplace/", Revision: repo.Settings().Revision}
	// An address cannot introduce itself as FlitAI. A mirror is accepted once
	// the operator has provided FlitAI's keys.
	if _, err := repo.apply(ctx, update, nil); !errors.Is(err, ErrUntrusted) || len(repo.Settings().TrustedHubs) != 0 {
		t.Fatal("a private address pinned the FlitAI identity", err)
	}
	trust := fixtureTrust(t)
	preset, err := json.Marshal(map[string]any{"hub_id": trust.Hub, "root": trust.Root, "official": trust.Official, "endpoint": "https://flitai.io"})
	check(t, err)
	check(t, os.WriteFile(filepath.Join(opts.Directory, "flitai.json"), preset, 0600))
	repo = start()
	update.Revision = repo.Settings().Revision
	for _, fault := range []string{"down", "redirect", "oversize", "extra", "changed", "other", "missing official", "bad index"} {
		d.fault.Store(fault)
		if _, err := repo.apply(ctx, update, nil); err == nil {
			t.Fatalf("accepted %s", fault)
		}
		rows, err := db.CommunityStreams(ctx, flitai)
		check(t, err)
		if len(rows) != 0 || repo.Settings().Revision != update.Revision || repo.OnlineEnabled() {
			t.Fatalf("partial save on %s", fault)
		}
	}
	d.fault.Store("")
	v, err := repo.SetRepository(ctx, update, nil)
	check(t, err)
	if !v.Enabled || v.Mode != private || v.HubID != flitai || v.Endpoint != update.Endpoint || len(v.TrustedHubs) != 1 || !v.PrivateOnly {
		t.Fatalf("unexpected selection: %+v", v)
	}
	rows, err := db.CommunityStreams(ctx, flitai)
	check(t, err)
	if len(rows) != 3 {
		t.Fatal("discovery did not commit the three signed documents")
	}
	if _, err = os.Stat(filepath.Join(opts.Directory, "trust.json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("unexpected local trust file")
	}
	discoveries := d.discoveries.Load()
	repo = start()
	page, err := repo.ListPlans(ctx, "", "")
	check(t, err)
	if len(page.Items) != 4 || discoveries != d.discoveries.Load() {
		t.Fatal("lost the pinned catalog on restart")
	}
	v, err = repo.apply(ctx, dto.TemplateRepositoryUpdate{Mode: offline, Revision: v.Revision}, nil)
	check(t, err)
	repo = start()
	update.Endpoint, update.Revision = d.url, v.Revision
	for _, fault := range []string{"other", "changed", "missing official"} {
		d.fault.Store(fault)
		before := d.calls.Load()
		if _, err = repo.apply(ctx, update, nil); !errors.Is(err, ErrUntrusted) || d.calls.Load() != before+1 {
			t.Fatalf("identity not rejected at discovery: %s %v", fault, err)
		}
	}
	d.fault.Store("")
	_, err = repo.apply(ctx, update, nil)
	check(t, err)
	d.fault.Store("redirect")
	p, err := repo.CatalogPage(ctx, dto.CommunityCatalogQuery{Limit: 10}, dto.CommunityCatalogAccess{})
	check(t, err)
	if !p.SyncFailed || len(p.Items) != 4 || d.lookups.Load() != 0 || d.redirects.Load() != 0 {
		t.Fatal("private request left its origin or lost verified cache")
	}
}

func TestRepositoryDiscoveryRequiresTrustedHTTPS(t *testing.T) {
	ctx := t.Context()
	db := testDB(t, ":memory:")
	d := newDiscoveryLab(t)
	opts := OfflineConfig{Directory: t.TempDir()}
	check(t, os.WriteFile(filepath.Join(opts.Directory, "private-only"), nil, 0600))
	d.tr.TLSClientConfig.RootCAs = x509.NewCertPool()
	repo, err := OpenRepository(ctx, db, nil, opts, d.tr)
	check(t, err)
	v := repo.Settings()
	if v.Enabled || v.Mode != offline || v.Endpoint != "" {
		t.Fatal("private-only installation selected public defaults")
	}
	in := dto.TemplateRepositoryUpdate{Mode: private, Enabled: true, Endpoint: d.url, Revision: v.Revision}
	if _, err = repo.apply(ctx, in, nil); !errors.Is(err, ErrUnavailable) {
		t.Fatal("did not refuse an untrusted TLS certificate", err)
	}
	for _, invalid := range []string{flitaiEndpoint, "https://FLITAI.IO:443/", "https://8.8.8.8/marketplace", d.url + "/marketplace/..", d.url + "/marketplace?url=other"} {
		in.Endpoint = invalid
		if _, err = repo.apply(ctx, in, nil); !errors.Is(err, ErrHub) {
			t.Fatal("invalid private repository reached discovery", invalid, err)
		}
	}
	if d.calls.Load() != 0 || d.lookups.Load() != 0 || repo.Settings().Revision != v.Revision {
		t.Fatal("failed discovery made an HTTP request, consulted the proxy or changed configuration")
	}
}

func TestRepositoryLegacyDormant(t *testing.T) {
	ctx := context.Background()
	db := testDB(t, ":memory:")
	raw := `{"mode":"private","hub_id":"","enabled":true,"endpoint":"https://repo.internal","version":1}`
	check(t, db.SaveTemplateRepository(ctx, marketstate.RepositoryChange{Next: raw}))
	repo, err := OpenRepository(ctx, db, nil, OfflineConfig{Directory: t.TempDir()}, outbound.Transport(nil))
	check(t, err)
	if v := repo.Settings(); v.Enabled || v.Mode != private || v.HubID != "" || v.Endpoint != "https://repo.internal" {
		t.Fatal("legacy setting changed source", v)
	}
}
