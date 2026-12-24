package marketplace

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/deployment"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/outbound"
)

type changingCatalog struct {
	p           *Previews
	ref         dto.CommunityRelease
	stage       atomic.Int32
	reads       atomic.Int32
	conditional atomic.Int32
	requests    atomic.Int32
	combined    atomic.Bool
	duplicate   atomic.Bool
	badETag     atomic.Bool
	rotated     atomic.Bool
	revoke      atomic.Bool
	clock       atomic.Int64
}

func newChangingCatalog(t *testing.T, previous bool) *changingCatalog {
	t.Helper()
	a := newAuthority(t)
	v := vectors(t)[1]
	lab := &changingCatalog{ref: dto.CommunityRelease{Hub: "flitai", PlanID: v.Plan, ReleaseID: v.Release}}
	var env envelope
	check(t, json.Unmarshal(fixture(t, "index.json"), &env))
	raw, err := decode64(env.Payload)
	check(t, err)
	var latest planIndex
	check(t, strictJSON(raw, &latest))
	old := latest
	old.Plans = []Plan{}
	if previous {
		for _, p := range latest.Plans {
			if p.PlanID == v.Plan {
				p.ReleaseID = "old-version"
				old.Plans = []Plan{p}
			}
		}
		if len(old.Plans) != 1 {
			t.Fatal("missing test plan")
		}
	}
	latest.Revision++
	sign := func(index planIndex) []byte { return signForTest(t, indexPurpose, "index-lab", a.index, index) }
	docs := map[string][]byte{
		"/api/v1/catalog/keys.json":        a.certificate(t, a.keys),
		"/api/v1/catalog/revocations.json": a.revocations(t, 1, []Revocation{}),
	}
	indices := [][]byte{sign(old), sign(latest), []byte("bad signature")}
	withdrawal := a.revocations(t, 2, []Revocation{{PlanID: v.Plan, ReleaseID: v.Release, Reason: "withdrawn", RevokedAt: testNow}})
	a.keys.Revision++
	for i := range a.keys.Keys {
		if a.keys.Keys[i].Purpose == revocationPurpose {
			a.keys.Keys[i].Status = "revoked"
		}
	}
	rotated := a.certificate(t, a.keys)
	manifest := fixture(t, "signed/"+v.Detail)
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		lab.requests.Add(1)
		if r.Method != "GET" || r.Header.Get("Authorization") != "" || r.Header.Get("Cookie") != "" {
			t.Errorf("unexpected transport %s %s", r.Method, r.RequestURI)
		}
		rev := docs["/api/v1/catalog/revocations.json"]
		if lab.revoke.Load() {
			rev = withdrawal
		}
		index := indices[lab.stage.Load()]
		pair := r.Header.Get("X-Catalog-Check")
		if pair != "" && (r.RequestURI != "/api/v1/catalog/keys.json" || r.Header.Get("Cache-Control") != "no-cache") {
			t.Error("unexpected aggregate check")
		}
		data := docs[r.RequestURI]
		switch r.RequestURI {
		case "/api/v1/catalog/keys.json":
			if lab.rotated.Load() {
				data = rotated
			}
		case "/api/v1/catalog/revocations.json":
			data = rev
		case "/api/v1/catalog/index.json":
			lab.reads.Add(1)
			data = index
		case "/api/v1/releases/old-version/manifest.json", "/api/v1/releases/unknown-version/manifest.json":
			w.WriteHeader(http.StatusConflict)
			return
		case "/api/v1/releases/" + v.Release + "/manifest.json":
			if lab.stage.Load() != 1 {
				t.Error("unexpected detail before publication")
			}
			_, _ = w.Write(manifest)
			return
		case "/api/v1/plans/" + v.Plan + "/display?release_id=" + v.Release:
			_ = json.NewEncoder(w).Encode(dto.CommunityDisplay{PlanID: v.Plan, ReleaseID: v.Release, PublisherID: "fixture-tensor-notes", PublisherName: "tensor notes"})
			return
		}
		if data == nil {
			t.Errorf("unexpected request %s", r.RequestURI)
			http.NotFound(w, r)
			return
		}
		etag := `"` + digest(data) + `"`
		w.Header().Set("ETag", etag)
		if r.Header.Get("If-None-Match") == etag {
			if lab.combined.Load() && pair == `"`+digest(rev)+`", "`+digest(index)+`"` {
				w.Header().Set("X-Catalog-Checked", pair)
				if lab.duplicate.Load() {
					w.Header().Add("X-Catalog-Checked", "invalid")
				}
				if lab.badETag.Load() {
					w.Header().Set("ETag", `"other"`)
				}
			}
			lab.conditional.Add(1)
			w.WriteHeader(304)
			return
		}
		_, _ = w.Write(data)
	}))
	t.Cleanup(server.Close)
	tr := outbound.TransportWithRoute(func() (outbound.Route, error) { return outbound.Route{Direct: true}, nil }, func() []string { return []string{"127.0.0.1"} })
	pool := x509.NewCertPool()
	pool.AddCert(server.Certificate())
	tr.TLSClientConfig = &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}
	t.Cleanup(tr.CloseIdleConnections)
	a.hub.Endpoint = server.URL
	db := testDB(t, ":memory:")
	s, err := New(db, []Hub{a.hub}, func() bool { return true }, tr)
	check(t, err)
	s.now = func() time.Time { return testNow.Add(time.Duration(lab.clock.Load())) }
	lab.p = NewPreviews(s, db, deployment.CommunityInventory{Store: db})
	return lab
}

func TestMarketCheckRejectsMismatchedTagAndRetiredSigner(t *testing.T) {
	lab := newChangingCatalog(t, false)
	lab.combined.Store(true)
	ctx, s := t.Context(), lab.p.catalog
	check(t, s.Refresh(ctx, "flitai"))
	lab.badETag.Store(true)
	lab.clock.Store(int64(6 * time.Minute))
	if err := s.Refresh(ctx, "flitai"); !errors.Is(err, ErrMismatch) {
		t.Fatal("joint 304 with a different key ETag", err)
	}
	lab.badETag.Store(false)
	lab.stage.Store(1)
	lab.rotated.Store(true)
	if err := s.Refresh(ctx, "flitai"); !errors.Is(err, ErrUntrusted) {
		t.Fatal("accepted new index with a retired withdrawal signer", err)
	}
	x, err := s.snapshot(ctx, "flitai")
	check(t, err)
	if x.keys.Revision != 2 || x.row("index").Revision != 1 || !x.row("index").VerifiedAt.Equal(testNow) {
		t.Fatal("lost rotation or advanced the index on a failed check")
	}
}

func TestMarketConditionalCatalog(t *testing.T) {
	lab := newChangingCatalog(t, false)
	lab.combined.Store(true)
	ctx, s := t.Context(), lab.p.catalog
	refresh := func(after time.Duration, requests int32) {
		t.Helper()
		before := lab.requests.Load()
		lab.clock.Store(int64(after))
		check(t, lab.p.refreshCatalog(ctx, "flitai", refreshNow))
		if delta := lab.requests.Load() - before; delta != requests {
			t.Fatalf("after %s got %d requests, want %d", after, delta, requests)
		}
		got, err := lab.p.CatalogPage(ctx, dto.CommunityCatalogQuery{Limit: 5}, dto.CommunityCatalogAccess{})
		check(t, err)
		if got.LastVerifiedAt == nil || !got.LastVerifiedAt.Equal(s.now()) || got.SyncFailed || lab.requests.Load() != before+requests {
			t.Fatalf("incorrect verification time or extra traffic: %+v", got)
		}
	}
	refresh(0, 3)
	for i := 1; i <= 10; i++ {
		refresh(time.Duration(i)*time.Minute, 1)
		rows, err := s.db.CommunityStreams(ctx, "flitai")
		check(t, err)
		for _, r := range rows {
			if !r.VerifiedAt.Equal(testNow.Add(time.Duration(i/5*5) * time.Minute)) {
				t.Fatalf("unexpected checkpoint in minute %d: %s %v", i, r.Stream, r.VerifiedAt)
			}
		}
	}
	lab.duplicate.Store(true)
	refresh(11*time.Minute, 3)
	lab.duplicate.Store(false)
	lab.combined.Store(false)
	refresh(12*time.Minute, 3) // Older Hub without the optional header.
	lab.combined.Store(true)
	lab.stage.Store(1)
	refresh(13*time.Minute, 3)
	x, err := s.snapshot(ctx, "flitai")
	check(t, err)
	_, err = x.selected(s.now(), lab.ref)
	check(t, err)
	lab.revoke.Store(true)
	lab.stage.Store(2)
	lab.clock.Store(int64(14 * time.Minute))
	if s.Refresh(ctx, "flitai") == nil {
		t.Fatal("accepted invalid index")
	}
	x, err = s.snapshot(ctx, "flitai")
	check(t, err)
	if _, err = x.selected(s.now(), lab.ref); !errors.Is(err, ErrRevoked) || x.row("index").Revision != 2 ||
		!x.row("index").VerifiedAt.Equal(testNow.Add(13*time.Minute)) {
		t.Fatalf("failed index displaced withdrawal or advanced verification: %v", err)
	}
	lab.stage.Store(1)
	refresh(15*time.Minute, 1)
	lab.clock.Store(int64(time.Hour))
	if err = s.Refresh(ctx, "flitai"); !errors.Is(err, ErrExpired) {
		t.Fatal("joint 304 extended expired revocations", err)
	}
}

func TestMarketLinkCatchesUpInsideBrowseWindow(t *testing.T) {
	for _, previous := range []bool{false, true} {
		lab := newChangingCatalog(t, previous)
		ctx := t.Context()
		check(t, lab.p.syncIfDue(ctx, "flitai"))
		lab.clock.Store(int64(time.Second))
		lab.stage.Store(1)
		got, err := lab.p.PlanDetail(ctx, lab.ref, dto.CommunityCatalogAccess{})
		check(t, err)
		direct, ok := got.(dto.CommunityReleaseDetail)
		if !ok || direct.CommunityRelease != lab.ref || lab.reads.Load() != 1 || lab.conditional.Load() != 2 {
			t.Fatalf("stale link not recovered directly: %T, index requests %d", got, lab.reads.Load())
		}
		lab.clock.Store(int64(2 * time.Second))
		for _, release := range []string{"old-version", "unknown-version"} {
			ref := lab.ref
			ref.ReleaseID = release
			_, err = lab.p.PlanDetail(ctx, ref, dto.CommunityCatalogAccess{})
			checkCatalogError(t, err, messages.ErrorCommunityChanged)
		}
		if lab.reads.Load() != 1 {
			t.Fatal("a direct read refreshed the entire index")
		}
		if copies, err := lab.p.db.CommunityCopies(ctx); err != nil || len(copies) != 0 {
			t.Fatal("sync imported templates", err)
		}
	}
}

type pausedRefresh struct {
	http.RoundTripper
	once    sync.Once
	started chan struct{}
	resume  chan struct{}
}

func (p *pausedRefresh) RoundTrip(req *http.Request) (*http.Response, error) {
	p.once.Do(func() {
		close(p.started)
		select {
		case <-p.resume:
		case <-req.Context().Done():
		}
	})
	return p.RoundTripper.RoundTrip(req)
}

func TestCatalogRefreshIsolatesCallers(t *testing.T) {
	lab := newChangingCatalog(t, true)
	p := lab.p
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	check(t, p.catalog.Refresh(ctx, lab.ref.Hub))
	lab.stage.Store(1)
	client := p.catalog.client
	pause := &pausedRefresh{RoundTripper: client.Transport, started: make(chan struct{}), resume: make(chan struct{})}
	client.Transport = pause
	first, stop := context.WithCancel(ctx)
	defer stop()
	leader := make(chan error, 1)
	go func() { leader <- p.syncIfDue(first, lab.ref.Hub) }()
	select {
	case <-pause.started:
	case <-ctx.Done():
		t.Fatal("refresh did not start")
	}
	q := dto.CommunityCatalogQuery{Limit: 10}
	var page dto.CommunityCatalogPage
	waiter := make(chan error, 1)
	go func() {
		var err error
		page, err = p.CatalogPage(ctx, q, dto.CommunityCatalogAccess{})
		waiter <- err
	}()
	for {
		p.refresh.mu.Lock()
		state := p.refresh.hubs[lab.ref.Hub]
		joined := state != nil && state.waiters == 2
		p.refresh.mu.Unlock()
		if joined {
			break
		}
		if ctx.Err() != nil {
			t.Fatal("second browser did not join the refresh")
		}
		runtime.Gosched()
	}
	stop()
	if err := <-leader; !errors.Is(err, context.Canceled) {
		t.Fatalf("first browser did not exit independently: %v", err)
	}
	close(pause.resume)
	check(t, <-waiter)
	if page.SyncFailed || page.IndexRevision != 2 || page.Total <= 1 || lab.reads.Load() != 2 {
		t.Fatalf("second browser lost the shared result: %+v, index reads %d", page, lab.reads.Load())
	}
	check(t, p.syncIfDue(ctx, lab.ref.Hub))
	if lab.requests.Load() != 6 {
		t.Fatal("refresh repeated within the browsing window")
	}
}

func TestMarketSyncDelay(t *testing.T) {
	for failures, bounds := range [][2]int{{55, 65}, {110, 130}, {220, 260}, {440, 520}, {825, 900}} {
		for range 100 {
			delay := catalogDelay(time.Minute, failures)
			if delay < time.Duration(bounds[0])*time.Second || delay > time.Duration(bounds[1])*time.Second {
				t.Fatalf("%d failed checks: unexpected delay %s", failures, delay)
			}
		}
	}
}

func TestMarketSyncWithoutBrowser(t *testing.T) {
	lab := newChangingCatalog(t, false)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { defer close(done); lab.p.runCatalogSync(ctx, 25*time.Millisecond) }()
	defer func() { cancel(); <-done }()
	// Read the store directly. No browser, list or detail request drives the loop.
	waitFor := func(revision int64, reads int32) {
		t.Helper()
		for deadline := time.Now().Add(4 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
			rows, err := lab.p.db.CommunityStreams(ctx, "flitai")
			check(t, err)
			for _, r := range rows {
				if r.Stream == "index" && r.Revision == revision && lab.reads.Load() >= reads {
					return
				}
			}
		}
		t.Fatalf("no synced index %d after %d requests", revision, lab.reads.Load())
	}
	waitFor(1, 1)
	lab.stage.Store(2)
	waitFor(1, lab.reads.Load()+2)
	lab.stage.Store(1)
	waitFor(2, lab.reads.Load()+1)
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("sync ignored shutdown")
	}
	snap, err := lab.p.catalog.snapshot(t.Context(), "flitai")
	check(t, err)
	_, err = snap.selected(lab.p.catalog.now(), lab.ref)
	check(t, err)
	if lab.conditional.Load() < 2 {
		t.Fatal("missing conditional reads")
	}
}
