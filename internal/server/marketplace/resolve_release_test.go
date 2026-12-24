package marketplace

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/outbound"
	"gpuworks.ai/gpuworks/internal/server/store/marketstate"
)

const (
	keysPath  = "/api/v1/catalog/keys.json"
	revPath   = "/api/v1/catalog/revocations.json"
	indexPath = "/api/v1/catalog/index.json"
)

type releaseLab struct {
	p        *Previews
	a        authority
	v        vector
	ref      dto.CommunityRelease
	manifest string
	hook     atomic.Value // func(http.ResponseWriter, *http.Request) bool
	delivery atomic.Value // the same, for a test that lets the artifact be fetched
	mu       sync.Mutex
	paths    []string
}

// requests lists the reads that establish trust. A Hub may decline to serve
// the readable model document, so those reads are left out and checked by
// TestReleaseShowsAndRequiresLocalRisks.
func (l *releaseLab) requests() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.DeleteFunc(slices.Clone(l.paths), func(p string) bool { return strings.Contains(p, "/files?") })
}

// The index is always unavailable. Any grant, artifact, receipt or unexpected
// URL fails the test, even if the caller eventually receives an error.
func newReleaseLab(t *testing.T) *releaseLab {
	t.Helper()
	a := newAuthority(t)
	vs := vectors(t)
	v := vs[1]
	l := &releaseLab{a: a, v: v, ref: dto.CommunityRelease{Hub: a.hub.ID, PlanID: v.Plan, ReleaseID: v.Release},
		manifest: "/api/v1/releases/" + v.Release + "/manifest.json"}
	files := map[string][]byte{keysPath: a.certificate(t, a.keys), revPath: a.revocations(t, 1, []Revocation{})}
	for _, v := range vs {
		files["/api/v1/releases/"+v.Release+"/manifest.json"] = fixture(t, "signed/"+v.Detail)
	}
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		l.mu.Lock()
		l.paths = append(l.paths, r.RequestURI)
		l.mu.Unlock()
		if h := l.delivery.Load(); h != nil && h.(func(http.ResponseWriter, *http.Request) bool)(w, r) {
			return
		}
		if r.Method != "GET" || r.ContentLength != 0 || r.Header.Get("Authorization") != "" || r.Header.Get("Cookie") != "" ||
			r.Header.Get("X-Catalog-Check") != "" || r.Header.Get("X-Import-Nonce") != "" {
			t.Error("unexpected credentials, method, body or joint catalog check")
		}
		if strings.HasPrefix(r.URL.Path, "/api/v1/releases/") && (r.Header.Get("If-None-Match") != "" || r.Header.Get("Cache-Control") != "no-cache, no-store") {
			t.Error("manifest read allowed a stale response")
		}
		if h := l.hook.Load(); h != nil && h.(func(http.ResponseWriter, *http.Request) bool)(w, r) {
			return
		}
		switch r.RequestURI {
		case indexPath:
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		case "/api/v1/plans/" + v.Plan + "/display?release_id=" + v.Release:
			_ = json.NewEncoder(w).Encode(dto.CommunityDisplay{PlanID: v.Plan, ReleaseID: v.Release, PublisherID: "fixture-tensor-notes"})
			return
		}
		if strings.HasSuffix(r.URL.Path, "/files") {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		raw, ok := files[r.RequestURI]
		if !ok {
			t.Errorf("unexpected request %s", r.RequestURI)
			http.NotFound(w, r)
			return
		}
		etag := "\"" + digest(raw) + "\""
		w.Header().Set("ETag", etag)
		if r.Header.Get("If-None-Match") == etag {
			w.WriteHeader(304)
			return
		}
		_, _ = w.Write(raw)
	}))
	t.Cleanup(server.Close)
	tr := outbound.TransportWithRoute(func() (outbound.Route, error) { return outbound.Route{Direct: true}, nil }, func() []string { return []string{"127.0.0.1"} })
	roots := x509.NewCertPool()
	roots.AddCert(server.Certificate())
	tr.TLSClientConfig = &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}
	t.Cleanup(tr.CloseIdleConnections)
	a.hub.Endpoint = server.URL
	db := testDB(t, ":memory:")
	s, err := New(db, []Hub{a.hub}, func() bool { return true }, tr)
	check(t, err)
	s.now = func() time.Time { return testNow }
	l.p = NewPreviews(s, db, nil)
	return l
}

func (l *releaseLab) fetch(ctx context.Context) (Detail, error) {
	return l.p.catalog.FetchDetail(ctx, l.ref.Hub, l.ref.PlanID, l.ref.ReleaseID)
}

func (l *releaseLab) seed(t *testing.T, mutate func(*planIndex)) {
	t.Helper()
	ctx, s := t.Context(), l.p.catalog
	check(t, s.ImportKeys(ctx, l.ref.Hub, l.a.certificate(t, l.a.keys)))
	check(t, s.ImportRevocations(ctx, l.ref.Hub, l.a.revocations(t, 1, []Revocation{})))
	index, err := trustedFixtures(t).decodeIndex(fixture(t, "index.json"), testNow)
	check(t, err)
	mutate(&index)
	check(t, s.accept(ctx, l.ref.Hub, "index", signForTest(t, indexPurpose, "index-lab", l.a.index, index)))
}

func TestDirectReleaseColdStart(t *testing.T) {
	ctx, l := t.Context(), newReleaseLab(t)
	s := l.p.catalog
	for i, v := range vectors(t) {
		d, err := s.FetchDetail(ctx, "flitai", v.Plan, v.Release)
		check(t, err)
		if d.ManifestSHA != v.ManifestSHA || d.FileSHA != v.FileSHA || d.PlanID != v.Plan || d.ReleaseID != v.Release ||
			!slices.Equal(d.Signed, fixture(t, "signed/"+v.Detail)) || len(d.Files) == 0 || d.Format == "tar.gz" && len(d.Files) < 3 {
			t.Fatalf("incorrect signed release %s", v.Name)
		}
		if calls := l.requests()[3*i:]; !slices.Equal(calls, []string{keysPath, revPath, "/api/v1/releases/" + v.Release + "/manifest.json"}) {
			t.Fatal(calls)
		}
		pin, err := s.db.CommunityReleaseBinding(ctx, "flitai", v.Plan, v.Release)
		check(t, err)
		if pin != "" {
			t.Fatal("read created a binding")
		}
	}
	x, err := s.snapshot(ctx, "flitai")
	check(t, err)
	if len(x.rows) != 2 || x.row("index").Revision != 0 {
		t.Fatal("read created a catalog")
	}
	if _, ok := s.checks.Load("flitai"); ok {
		t.Fatal("read advanced catalog verification")
	}
	copies, err := l.p.db.CommunityCopies(ctx)
	check(t, err)
	if len(copies) != 0 {
		t.Fatal("read created a copy")
	}
}

func TestDirectReleaseExpiredIndex(t *testing.T) {
	ctx, l := t.Context(), newReleaseLab(t)
	l.seed(t, func(i *planIndex) { i.ExpiresAt = testNow.Add(time.Minute) })
	now := testNow.Add(7 * time.Minute)
	s := l.p.catalog
	s.now = func() time.Time { return now }
	res, err := l.p.PlanDetail(ctx, l.ref, dto.CommunityCatalogAccess{Account: 42, Deploy: true, Nodes: true})
	check(t, err)
	d, ok := res.(dto.CommunityReleaseDetail)
	if !ok || d.ResolutionSource != "release" || d.CommunityRelease != l.ref || !d.LastVerifiedAt.Equal(now) || d.RiskCount != len(d.Risks) ||
		d.HighRiskCount == 0 || d.GPUMatch.State != "unknown" || d.Checks.DeploymentPermission.State != "match" || d.Display == nil {
		t.Fatalf("incorrect direct claims: %T %+v", res, d.CommunityReleaseSummary)
	}
	wire, err := json.Marshal(res)
	check(t, err)
	var fields map[string]json.RawMessage
	check(t, json.Unmarshal(wire, &fields))
	for _, key := range []string{"index_revision", "title_zh", "title_en", "engine", "quantization", "gpus", "recommended", "unsupported", "preview_token"} {
		if fields[key] != nil {
			t.Fatalf("invented %s", key)
		}
	}
	preview, _, err := l.p.PreviewOnline(ctx, 42, 1, l.ref, dto.CommunityCatalogAccess{Manage: true})
	check(t, err)
	if preview.PreviewToken == "" || preview.ResolutionSource != "release" || preview.LastVerifiedAt == nil || !preview.LastVerifiedAt.Equal(now) ||
		!preview.ExpiresAt.Equal(now.Add(5*time.Minute)) || preview.CanDeploy || slices.Contains(l.requests(), indexPath) {
		t.Fatalf("direct preview depended on expired index: %v", l.requests())
	}
	x, err := s.snapshot(ctx, l.ref.Hub)
	check(t, err)
	for _, r := range x.rows {
		if r.Revision != 1 || !r.VerifiedAt.Equal(testNow) {
			t.Fatalf("advanced %s on conditional reads", r.Stream)
		}
	}
}

func TestDirectReleaseStatusAndFreshness(t *testing.T) {
	ctx, l := t.Context(), newReleaseLab(t)
	_, err := l.fetch(ctx)
	check(t, err)
	for _, tc := range []struct {
		status int
		code   string
	}{
		{304, messages.ErrorCommunityUnavailable}, {404, messages.ErrorCommunityNotFound},
		{409, messages.ErrorCommunityChanged}, {410, messages.ErrorCommunityDelisted},
		{429, messages.ErrorTooManyRequests}, {503, messages.ErrorCommunityUnavailable},
		{302, messages.ErrorCommunityUnavailable}, {200, messages.ErrorCommunityUnavailable},
	} {
		l.hook.Store(func(w http.ResponseWriter, r *http.Request) bool {
			if r.URL.Path != l.manifest {
				return false
			}
			w.Header().Set("Location", "/do-not-follow")
			w.Header().Set("Age", "60")
			w.WriteHeader(tc.status)
			return true
		})
		before := len(l.requests())
		_, err := l.p.PlanDetail(ctx, l.ref, dto.CommunityCatalogAccess{Account: 5})
		checkCatalogError(t, err, tc.code)
		if calls := l.requests()[before:]; !slices.Equal(calls, []string{keysPath, revPath, l.manifest}) {
			t.Fatal("reused history or followed redirect", calls)
		}
	}
}

func TestDirectReleaseChecksExistingBinding(t *testing.T) {
	ctx, l := t.Context(), newReleaseLab(t)
	s := l.p.catalog
	b := marketstate.Binding{HubID: l.ref.Hub, ReleaseID: l.ref.ReleaseID, ManifestSHA: digest([]byte("another"))}
	check(t, s.db.AcceptCommunityMaterial(ctx, l.ref.Hub, nil, nil, []marketstate.Binding{b}))
	_, err := l.fetch(ctx)
	if !errors.Is(err, marketstate.ErrConflict) {
		t.Fatal("accepted conflict", err)
	}
	got, err := s.db.CommunityReleaseBinding(ctx, l.ref.Hub, l.ref.PlanID, l.ref.ReleaseID)
	check(t, err)
	if got != b.ManifestSHA {
		t.Fatal("rebound release")
	}
}
