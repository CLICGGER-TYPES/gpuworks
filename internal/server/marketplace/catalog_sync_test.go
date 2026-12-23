package marketplace

import (
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/deployment"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/outbound"
)

func writeCatalogTrust(t *testing.T, dir string, hub Hub) {
	t.Helper()
	root := func(id string, key []byte) publicRoot { return publicRoot{id, b64.EncodeToString(key)} }
	raw, err := json.Marshal(map[string]any{"hub_id": hub.ID, "root": root("root", hub.Roots["root"]), "official": root("official-lab", hub.Official["official-lab"])})
	check(t, err)
	check(t, os.WriteFile(filepath.Join(dir, "trust.json"), raw, 0600))
}

func TestNullableDisplayFieldsOnly(t *testing.T) {
	for _, raw := range []string{
		`{"gpu_count":null}`, `{"min_vram_gb":null}`,
		`{"publisher_name":null}`, `{"gpu_count":null,"gpu_count":1}`,
		`{"nested":{"gpu_count":null}}`, `null`,
	} {
		var out map[string]any
		if strictJSON([]byte(raw), &out) == nil {
			t.Fatalf("strict decoder accepted %s", raw)
		}
		err := decodeDocument([]byte(raw), &out, "gpu_count", "min_vram_gb")
		wantOK := raw == `{"gpu_count":null}` || raw == `{"min_vram_gb":null}`
		if (err == nil) != wantOK {
			t.Fatalf("unexpected display result for %s: %v", raw, err)
		}
	}
}

func TestCommunityCatalogBootstrapAfterSync(t *testing.T) {
	ctx := t.Context()
	db := testDB(t, ":memory:")
	a := newAuthority(t)
	s := a.service(t, db)
	dir := t.TempDir()
	writeCatalogTrust(t, dir, a.hub)
	before := a.keys
	check(t, os.WriteFile(filepath.Join(dir, "keys.json"), a.certificate(t, before), 0600))
	revPath := filepath.Join(dir, "revocations.json")
	check(t, os.WriteFile(revPath, a.revocations(t, 1, []Revocation{}), 0600))
	cfg := OfflineConfig{Directory: dir, Now: s.now}
	_, err := OpenOffline(ctx, db, nil, cfg)
	check(t, err)
	latest := a.keys
	latest.Revision = 2
	check(t, s.ImportKeys(ctx, "flitai", a.certificate(t, latest)))
	v := vectors(t)[0]
	check(t, s.ImportRevocations(ctx, "flitai", a.revocations(t, 2, []Revocation{{v.Plan, v.Release, "withdrawn", testNow}})))
	p, err := OpenOffline(ctx, db, nil, cfg)
	check(t, err)
	x, err := p.catalog.snapshot(ctx, "flitai")
	check(t, err)
	if x.keys.Revision != 2 || x.row("revocations").Revision != 2 || len(x.revoked) != 1 {
		t.Fatal("replayed bootstrap rolled back verified state")
	}
	for _, bad := range [][]byte{a.revocations(t, 2, []Revocation{}), a.revocations(t, 1, []Revocation{{"P2", "other", "withdrawn", testNow}}), []byte("corrupt")} {
		check(t, os.WriteFile(revPath, bad, 0600))
		if _, err := OpenOffline(ctx, db, nil, cfg); err == nil {
			t.Fatal("ignored conflicting withdrawal list")
		}
	}
}

// The signer of an old provisioned withdrawal list can be revoked, dropped or
// expired by the time the server restarts.
func TestCommunityCatalogBootstrapAfterSignerRotation(t *testing.T) {
	for _, retired := range []string{"revoked", "dropped", "expired"} {
		t.Run(retired, func(t *testing.T) {
			ctx := t.Context()
			db := testDB(t, ":memory:")
			a := newAuthority(t)
			s := a.service(t, db)
			dir := t.TempDir()
			writeCatalogTrust(t, dir, a.hub)
			revPath := filepath.Join(dir, "revocations.json")
			check(t, os.WriteFile(filepath.Join(dir, "keys.json"), a.certificate(t, a.keys), 0600))
			check(t, os.WriteFile(revPath, a.revocations(t, 1, []Revocation{}), 0600))
			now := testNow
			cfg := OfflineConfig{Directory: dir, Now: func() time.Time { return now }}
			_, err := OpenOffline(ctx, db, nil, cfg)
			check(t, err)

			pub, priv := keyPair(t)
			next := a.keys
			next.Revision = 2
			next.Keys = nil
			for _, k := range a.keys.Keys {
				if k.Purpose == revocationPurpose {
					added := k
					added.ID, added.Public = "revocations-next", b64.EncodeToString(pub)
					next.Keys = append(next.Keys, added)
					switch retired {
					case "revoked":
						k.Status = "revoked"
					case "dropped":
						continue
					case "expired":
						k.ExpiresAt = testNow.Add(time.Second)
					}
				}
				next.Keys = append(next.Keys, k)
			}
			now = testNow.Add(time.Minute)
			s.now = cfg.Now
			check(t, s.ImportKeys(ctx, "flitai", a.certificate(t, next)))
			v := vectors(t)[0]
			withdrawn := revocationList{head{"flitai", 2, testNow.Add(time.Hour)}, []Revocation{{v.Plan, v.Release, "withdrawn", testNow}}}
			check(t, s.ImportRevocations(ctx, "flitai", signForTest(t, revocationPurpose, "revocations-next", priv, withdrawn)))

			p, err := OpenOffline(ctx, db, nil, cfg)
			check(t, err)
			x, err := p.catalog.snapshot(ctx, "flitai")
			check(t, err)
			if x.row("revocations").Revision != 2 || len(x.revoked) != 1 {
				t.Fatal("an old list replaced the current one")
			}
			for _, bad := range [][]byte{a.revocations(t, 3, []Revocation{}), a.revocations(t, 1, []Revocation{{"P2", "other", "withdrawn", testNow}})} {
				check(t, os.WriteFile(revPath, bad, 0600))
				if _, err = OpenOffline(ctx, db, nil, cfg); err == nil {
					t.Fatal("ignored a list that says more than the stored one")
				}
			}
		})
	}
}

func TestCommunityCatalogOnDemandTLS(t *testing.T) {
	ctx := t.Context()
	db := testDB(t, ":memory:")
	dir := t.TempDir()
	now := testNow
	cfg := OfflineConfig{Directory: dir, Now: func() time.Time { return now }}
	var trust map[string]json.RawMessage
	check(t, json.Unmarshal(fixture(t, "trust.json"), &trust))
	delete(trust, "test_only")
	raw, err := json.Marshal(trust)
	check(t, err)
	check(t, os.WriteFile(filepath.Join(dir, "trust.json"), raw, 0600))
	v := vectors(t)[1]
	docs := map[string][]byte{}
	for _, name := range []string{"keys", "revocations", "index"} {
		docs["/api/v1/catalog/"+name+".json"] = fixture(t, name+".json")
	}
	manifest := "/api/v1/releases/" + v.Release + "/manifest.json"
	display := "/api/v1/plans/" + v.Plan + "/display?release_id=" + v.Release
	signed := fixture(t, "signed/"+v.Detail)
	var calls, conditional, displayStatus atomic.Int32
	var fail, replace, inject, unknownResources atomic.Bool
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/plans/"+v.Plan+"/files" {
			w.WriteHeader(http.StatusNotFound) // this Hub does not serve the model document
			return
		}
		calls.Add(1)
		if r.Method != "GET" || r.Header.Get("Authorization") != "" || r.Header.Get("Cookie") != "" || r.ContentLength > 0 {
			t.Error("unexpected credentials, write or body")
		}
		if fail.Load() {
			w.WriteHeader(503)
			return
		}
		switch r.RequestURI {
		case "/api/v1/releases/old/manifest.json":
			w.WriteHeader(http.StatusConflict)
		case manifest:
			_, _ = w.Write(signed)
		case display:
			if code := int(displayStatus.Load()); code != 0 {
				w.WriteHeader(code)
				return
			}
			count := 123
			value := dto.CommunityDisplay{
				PlanID: v.Plan, ReleaseID: v.Release, PublisherID: "fixture-tensor-notes",
				PublisherName: "tensor notes", GPUCount: &count, MinVRAMGB: &count,
			}
			if unknownResources.Load() {
				value.GPUCount, value.MinVRAMGB = nil, nil
			}
			if inject.Load() {
				_ = json.NewEncoder(w).Encode(struct {
					dto.CommunityDisplay
					Image    string `json:"image"`
					Official string `json:"official"`
					Open     bool   `json:"acquisition_open"`
				}{value, "unsigned", "unverified", true})
				return
			}
			if replace.Load() {
				value.ReleaseID = "other"
			}
			_ = json.NewEncoder(w).Encode(value)
		default:
			data, ok := docs[r.RequestURI]
			if !ok {
				t.Errorf("leaked a filter or read an extra resource: %s", r.RequestURI)
				w.WriteHeader(400)
				return
			}
			if r.Header.Get("If-None-Match") == `"`+digest(data)+`"` {
				conditional.Add(1)
				w.Header().Set("ETag", `"`+digest(data)+`"`)
				w.WriteHeader(304)
				return
			}
			_, _ = w.Write(data)
		}
	}))
	defer server.Close()
	tr := outbound.TransportWithRoute(func() (outbound.Route, error) { return outbound.Route{Direct: true}, nil }, func() []string { return []string{"127.0.0.1"} })
	roots := x509.NewCertPool()
	roots.AddCert(server.Certificate())
	tr.TLSClientConfig = &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}
	defer tr.CloseIdleConnections()
	start := func() (*Previews, error) {
		return OpenConfigured(ctx, db, deployment.CommunityInventory{Store: db}, cfg, tr)
	}
	enable := func(endpoint string) {
		data, e := json.Marshal(map[string]any{"enabled": true, "hub_id": "flitai", "endpoint": endpoint})
		check(t, e)
		check(t, os.WriteFile(filepath.Join(dir, "online.json"), data, 0600))
	}
	p, err := start()
	check(t, err)
	if p.OnlineEnabled() {
		t.Fatal("online by default")
	}
	enable("http://untrusted.local")
	if p, err = start(); !errors.Is(err, ErrHub) || p == nil || p.OnlineEnabled() {
		t.Fatal("invalid online opt-in displaced offline access")
	}
	for _, origin := range []string{`""`, `null`, `"http://market.example"`, `"https://market.example/path"`, `"https://market.example#"`, `"https://market.example:65536"`} {
		data := fmt.Sprintf(`{"enabled":true,"hub_id":"flitai","endpoint":%q,"market_origin":%s}`, server.URL, origin)
		check(t, os.WriteFile(filepath.Join(dir, "online.json"), []byte(data), 0600))
		if p, err = start(); !errors.Is(err, ErrHub) || p == nil || p.OnlineEnabled() {
			t.Fatalf("invalid market origin %s enabled an endpoint", origin)
		}
	}
	enable(server.URL)
	cfg.ReadOnly = true
	p, err = start()
	check(t, err)
	if p.OnlineEnabled() {
		t.Fatal("enabled writes on replicated generation")
	}
	cfg.ReadOnly = false
	p, err = start()
	check(t, err)
	if !p.OnlineEnabled() || calls.Load() != 0 {
		t.Fatal("unexpected startup traffic or policy")
	}
	q := dto.CommunityCatalogQuery{Limit: 1, Q: "Qwen", Source: "community", GPU: "H20"}
	fail.Store(true)
	_, err = p.CatalogPage(ctx, q, dto.CommunityCatalogAccess{})
	checkCatalogError(t, err, messages.ErrorCommunityUnavailable)
	fail.Store(false)
	calls.Store(0)
	var wg sync.WaitGroup
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			page, e := p.CatalogPage(ctx, q, dto.CommunityCatalogAccess{})
			if e != nil || page.Total != 2 {
				t.Errorf("concurrent first load failed: %v total %d", e, page.Total)
			}
		}()
	}
	wg.Wait()
	page, err := p.CatalogPage(ctx, q, dto.CommunityCatalogAccess{})
	check(t, err)
	next := q
	next.Cursor, next.IndexRevision = *page.NextCursor, page.IndexRevision
	second, err := p.CatalogPage(ctx, next, dto.CommunityCatalogAccess{})
	check(t, err)
	if calls.Load() != 3 || second.Items[0].ReleaseID != v.Release {
		t.Fatalf("%d requests for two pages", calls.Load())
	}
	ref := second.Items[0].CommunityRelease
	invalid := ref
	invalid.PlanID = "unknown"
	_, err = p.PlanDetail(ctx, invalid, dto.CommunityCatalogAccess{})
	checkCatalogError(t, err, messages.ErrorCommunityNotFound)
	invalid = ref
	invalid.ReleaseID = page.Items[0].ReleaseID
	_, err = p.PlanDetail(ctx, invalid, dto.CommunityCatalogAccess{})
	checkCatalogError(t, err, messages.ErrorCommunityChanged)
	if calls.Load() != 3 {
		t.Fatal("unverified selection triggered network reads")
	}
	response, err := p.PlanDetail(ctx, ref, dto.CommunityCatalogAccess{})
	check(t, err)
	detail, ok := response.(dto.CommunityPlanDetail)
	if !ok || detail.ResolutionSource != dto.CommunityResolutionCatalog {
		t.Fatalf("missing authenticated catalog row: %T", response)
	}
	if calls.Load() != 5 || detail.Display == nil || detail.Display.PublisherName != "tensor notes" ||
		detail.Checks.CardCount.State != "unknown" || detail.Checks.Image.State != "unknown" ||
		detail.Checks.Weights.State != "unknown" ||
		detail.Checks.DeploymentPermission.Code != messages.ErrorCommunityDeploy || len(detail.Files) == 0 {
		t.Fatalf("incorrect claims or reads: %d %+v", calls.Load(), detail.Checks)
	}
	unknownResources.Store(true)
	response, err = p.PlanDetail(ctx, ref, dto.CommunityCatalogAccess{})
	check(t, err)
	detail = response.(dto.CommunityPlanDetail)
	if detail.Display == nil || detail.Display.GPUCount != nil || detail.Display.MinVRAMGB != nil ||
		detail.Checks.CardCount.State != "unknown" || detail.Checks.VRAM.State != "unknown" {
		t.Fatal("null display hints must stay unknown")
	}
	replace.Store(true)
	_, err = p.PlanDetail(ctx, ref, dto.CommunityCatalogAccess{})
	checkCatalogError(t, err, messages.ErrorCommunityUntrusted)
	replace.Store(false)
	inject.Store(true)
	_, err = p.PlanDetail(ctx, ref, dto.CommunityCatalogAccess{Deploy: true})
	checkCatalogError(t, err, messages.ErrorCommunityUntrusted)
	inject.Store(false)
	unknownResources.Store(false)
	displayStatus.Store(503)
	response, err = p.PlanDetail(ctx, ref, dto.CommunityCatalogAccess{Nodes: true, Deploy: true, Images: true, Models: true})
	check(t, err)
	detail = response.(dto.CommunityPlanDetail)
	if detail.Display != nil || detail.Checks.Image.Code != messages.ErrorCommunityImage || detail.Checks.DeploymentPermission.State != "match" {
		t.Fatalf("optional display: %+v", detail.Checks)
	}
	for _, tc := range []struct {
		status int32
		code   string
	}{{409, messages.ErrorCommunityChanged}, {410, messages.ErrorCommunityDelisted}, {404, messages.ErrorCommunityNotFound}} {
		displayStatus.Store(tc.status)
		_, err = p.PlanDetail(ctx, ref, dto.CommunityCatalogAccess{})
		checkCatalogError(t, err, tc.code)
		count := conditional.Load()
		_, err = p.CatalogPage(ctx, q, dto.CommunityCatalogAccess{})
		check(t, err)
		if conditional.Load() != count+3 {
			t.Fatal("stale release did not revalidate catalog")
		}
	}
	displayStatus.Store(0)
	t.Run("preview", func(t *testing.T) {
		before := conditional.Load()
		testOnlinePreview(t, p, detail)
		if conditional.Load() < before+3 {
			t.Error("preview reused the browse TTL")
		}
		displayStatus.Store(410)
		_, _, err := p.PreviewOnline(ctx, 3, 1, ref, dto.CommunityCatalogAccess{Manage: true})
		checkCatalogError(t, err, messages.ErrorCommunityDelisted)
		displayStatus.Store(0)
	})
	now = now.Add(6 * time.Minute)
	fail.Store(true)
	_, _, err = p.PreviewOnline(ctx, 3, 1, ref, dto.CommunityCatalogAccess{Manage: true})
	checkCatalogError(t, err, messages.ErrorCommunityUnavailable)
	cached, err := p.CatalogPage(ctx, q, dto.CommunityCatalogAccess{})
	check(t, err)
	if !cached.SyncFailed || cached.Expired || !cached.LastVerifiedAt.Equal(testNow) {
		t.Fatal("network failure refreshed the cache")
	}
	fail.Store(false)
	fresh, err := p.CatalogPage(ctx, q, dto.CommunityCatalogAccess{})
	check(t, err)
	if fresh.SyncFailed || !fresh.LastVerifiedAt.Equal(now) {
		t.Fatal("retry did not verify cache")
	}
	now = now.Add(40 * 24 * time.Hour)
	stale, err := p.CatalogPage(ctx, q, dto.CommunityCatalogAccess{})
	check(t, err)
	if !stale.Expired || stale.Total != 2 {
		t.Fatal("lost read-only expired listing")
	}
	if preview, _, e := p.PreviewOnline(ctx, 3, 1, ref, dto.CommunityCatalogAccess{Manage: true}); e == nil || preview.PreviewToken != "" {
		t.Fatal("expired listing issued preview")
	}
	if copies, e := db.CommunityCopies(ctx); e != nil || len(copies) != 0 {
		t.Fatal("catalog created local copies")
	}
}
