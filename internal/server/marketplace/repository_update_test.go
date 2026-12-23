package marketplace

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/outbound"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// pendingRepository is a new installation whose public market is a server
// that holds every request until it is released.
func pendingRepository(t *testing.T) (r *Repository, requests *atomic.Int32, release func()) {
	t.Helper()
	requests = new(atomic.Int32)
	gate := make(chan struct{})
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		requests.Add(1)
		select {
		case <-gate:
		case <-req.Context().Done():
		}
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	t.Cleanup(server.Close)
	tr := outbound.TransportWithRoute(func() (outbound.Route, error) { return outbound.Route{Direct: true}, nil }, func() []string { return []string{"127.0.0.1"} })
	tr.TLSClientConfig = server.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
	t.Cleanup(tr.CloseIdleConnections)
	opts := OfflineConfig{Directory: t.TempDir(), Now: func() time.Time { return testNow }}
	r, err := OpenRepository(t.Context(), testDB(t, ":memory:"), nil, opts, tr)
	check(t, err)
	cfg := r.current.Load().config
	cfg.PublicEndpoint, cfg.Endpoint = server.URL, server.URL
	view, err := r.build(cfg, nil)
	check(t, err)
	if !view.pending {
		t.Fatal("expected a repository that has not contacted its market")
	}
	r.current.Store(view)
	return r, requests, func() { close(gate) }
}

func waitFor(t *testing.T, what string, done func() bool) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); !done(); time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for " + what)
		}
	}
}

func (r *Repository) discoveryWaiters() int {
	r.discovery.mu.Lock()
	defer r.discovery.mu.Unlock()
	if r.discovery.flight == nil {
		return 0
	}
	return r.discovery.flight.waiters
}

func TestFirstMarketReadsShareOneDiscovery(t *testing.T) {
	r, requests, release := pendingRepository(t)
	const readers = 4
	results := make(chan error, readers)
	for range readers {
		go func() { _, err := r.ListPlans(t.Context(), "", ""); results <- err }()
	}
	waitFor(t, "the readers", func() bool { return r.discoveryWaiters() == readers && requests.Load() > 0 })
	// One of them can leave without waiting for the network.
	ctx, cancel := context.WithCancel(t.Context())
	left := make(chan error, 1)
	go func() { _, err := r.ListPlans(ctx, "", ""); left <- err }()
	waitFor(t, "the extra reader", func() bool { return r.discoveryWaiters() == readers+1 })
	cancel()
	if err := <-left; err == nil {
		t.Fatal("a cancelled reader got a catalog")
	}
	release()
	for range readers {
		if err := <-results; err == nil {
			t.Fatal("an unavailable market answered")
		}
	}
	if requests.Load() != 1 {
		t.Fatalf("%d readers made %d requests", readers, requests.Load())
	}
	// A failure is not remembered.
	if _, err := r.ListPlans(t.Context(), "", ""); err == nil || requests.Load() != 2 {
		t.Fatal("the next read did not try again", err)
	}
}

func TestSourceCanChangeDuringDiscovery(t *testing.T) {
	r, requests, _ := pendingRepository(t)
	result := make(chan error, 1)
	go func() { _, err := r.ListPlans(t.Context(), "", ""); result <- err }()
	waitFor(t, "the first request", func() bool { return requests.Load() == 1 })
	// The market never answers, so this can only finish without waiting.
	v, err := r.SetRepository(t.Context(), dto.TemplateRepositoryUpdate{Revision: r.Settings().Revision, Mode: offline}, nil)
	check(t, err)
	if v.Enabled || v.Mode != offline || r.OnlineEnabled() {
		t.Fatalf("unexpected settings %+v", v)
	}
	if err = <-result; err == nil {
		t.Fatal("a reader used the replaced source")
	}
	waitFor(t, "the abandoned discovery", func() bool { r.discovery.mu.Lock(); defer r.discovery.mu.Unlock(); return r.discovery.flight == nil })
	if r.Settings().Mode != offline {
		t.Fatal("the abandoned discovery restored the public source")
	}
}

func TestUpgradedInstallationKeepsMarketOffUntilEnabled(t *testing.T) {
	ctx := t.Context()
	db := testDB(t, ":memory:")
	d := newDiscoveryLab(t)
	opts := OfflineConfig{Directory: t.TempDir(), Now: func() time.Time { return testNow }}
	_, _, _, err := db.EnsureAdmin("admin", "gpuworks-test-password-2026")
	check(t, err)
	open := func() *Repository {
		r, err := OpenRepository(ctx, db, nil, opts, d.tr)
		check(t, err)
		return r
	}
	if r := open(); !r.OnlineEnabled() {
		t.Fatal("a new installation lost its default after creating the administrator")
	}
	check(t, db.DB().Model(&store.User{}).Where("username = ?", "admin").Update("created_at", time.Now().Add(-24*time.Hour)).Error)
	r := open()
	v := r.Settings()
	if v.Enabled || v.Mode != flitai || v.Endpoint != flitaiEndpoint {
		t.Fatalf("unexpected settings after an upgrade: %+v", v)
	}
	if _, err = r.ListPlans(ctx, "", ""); err == nil || d.calls.Load() != 0 {
		t.Fatal("a reader reached the market before it was turned on", err)
	}
	// Substitute the local origin for the public site, then turn it on the
	// way an administrator does.
	cfg := r.current.Load().config
	cfg.PublicEndpoint, cfg.Endpoint = d.url, d.url
	view, err := r.build(cfg, nil)
	check(t, err)
	r.current.Store(view)
	v, err = r.SetRepository(ctx, dto.TemplateRepositoryUpdate{Revision: r.Settings().Revision, Mode: flitai, Enabled: true}, nil)
	check(t, err)
	if !v.Enabled {
		t.Fatal("could not turn the market on")
	}
	if r = open(); !r.OnlineEnabled() {
		t.Fatal("the choice was lost on restart")
	}
	page, err := r.ListPlans(ctx, "", "")
	check(t, err)
	if len(page.Items) != 4 {
		t.Fatal("missing catalog")
	}
}

func fixtureBundle(t *testing.T) []byte {
	t.Helper()
	var b bytes.Buffer
	z := zip.NewWriter(&b)
	add := func(name string, raw []byte) {
		w, err := z.Create(name)
		check(t, err)
		_, err = w.Write(raw)
		check(t, err)
	}
	for _, name := range []string{"keys.json", "revocations.json", "index.json"} {
		add(name, fixture(t, name))
	}
	var set struct {
		Vectors []struct {
			Artifact, Detail, Format string
			Release                  string `json:"release_id"`
		}
	}
	check(t, json.Unmarshal(fixture(t, "signed/vectors.json"), &set))
	for _, v := range set.Vectors {
		add("releases/"+v.Release+"/manifest.json", fixture(t, "signed/"+v.Detail))
		add("releases/"+v.Release+"/template."+v.Format, fixture(t, "signed/"+v.Artifact))
	}
	check(t, z.Close())
	return b.Bytes()
}

func TestOfflineModeWithUnusableInstalledBundle(t *testing.T) {
	ctx := t.Context()
	db := testDB(t, ":memory:")
	now := testNow
	opts := OfflineConfig{Directory: t.TempDir(), Now: func() time.Time { return now }}
	r, err := OpenRepository(ctx, db, nil, opts, outbound.Transport(nil))
	check(t, err)
	trust, err := json.Marshal(fixtureTrust(t))
	check(t, err)
	v, err := r.apply(ctx, dto.TemplateRepositoryUpdate{Revision: r.Settings().Revision, Mode: offline, HubID: flitai, Trust: string(trust)}, fixtureBundle(t))
	check(t, err)
	if !r.LocalCatalog() || v.OfflineHub != flitai {
		t.Fatalf("bundle not installed: %+v", v)
	}
	online := dto.TemplateRepositoryUpdate{Revision: v.Revision, Mode: private, HubID: flitai, Enabled: true, Endpoint: "https://repo.internal"}
	v, err = r.apply(ctx, online, nil)
	check(t, err)
	now = now.Add(366 * 24 * time.Hour)
	// The uploaded copy itself is still refused for being expired.
	in := dto.TemplateRepositoryUpdate{Revision: v.Revision, Mode: offline, HubID: v.OfflineHub}
	if _, err = r.apply(ctx, in, fixtureBundle(t)); !errors.Is(err, ErrExpired) || !r.OnlineEnabled() {
		t.Fatal("accepted an expired upload", err)
	}
	// A cancelled request is not an unusable bundle.
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err = r.apply(cancelled, in, nil); err == nil || r.Settings().Revision != v.Revision {
		t.Fatal("a cancelled request changed the source")
	}
	v, err = r.apply(ctx, in, nil)
	check(t, err)
	if v.Mode != offline || v.Enabled || r.OnlineEnabled() || r.LocalCatalog() || !v.OfflineUnavailable || v.OfflineHub != "" || v.OfflineCount != 0 {
		t.Fatalf("server did not go offline: %+v", v)
	}
	if r, err = OpenRepository(ctx, db, nil, opts, outbound.Transport(nil)); err != nil || r.OnlineEnabled() || r.Settings().Mode != offline {
		t.Fatal("restart did not stay offline", err)
	}
}
