package marketplace

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/chipmatch"
	"gpuworks.ai/gpuworks/internal/server/outbound"
)

func TestPresetNetworking(t *testing.T) {
	ctx := t.Context()
	db := testDB(t, ":memory:")
	var enabled, redirect, denyPrivate, disableBetween, blockIndex atomic.Bool
	var hits, conditional, routes atomic.Int32
	v := vectors(t)[1]
	files := map[string][]byte{
		"/api/v1/catalog/keys.json":                        fixture(t, "keys.json"),
		"/api/v1/catalog/revocations.json":                 fixture(t, "revocations.json"),
		"/api/v1/catalog/index.json":                       fixture(t, "index.json"),
		"/api/v1/releases/" + v.Release + "/manifest.json": fixture(t, "signed/"+v.Detail),
	}
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		raw, ok := files[r.URL.Path]
		if !ok || r.Method != "GET" || r.URL.RawQuery != "" || r.Header.Get("Authorization") != "" || r.Header.Get("Cookie") != "" || r.ContentLength > 0 {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			http.Error(w, "bad request", 400)
			return
		}
		if redirect.Load() {
			http.Redirect(w, r, "/not-allowed", http.StatusFound)
			return
		}
		if blockIndex.Load() && strings.HasSuffix(r.URL.Path, "/index.json") {
			http.Error(w, "unavailable", 503)
			return
		}
		if disableBetween.Load() {
			enabled.Store(false)
		}
		etag := `"` + digest(raw) + `"`
		w.Header().Set("ETag", etag)
		if r.Header.Get("If-None-Match") == etag {
			conditional.Add(1)
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(raw)
	}))
	defer server.Close()
	tr := outbound.TransportWithRoute(func() (outbound.Route, error) {
		routes.Add(1)
		return outbound.Route{Direct: true}, nil
	}, func() []string {
		if denyPrivate.Load() {
			return nil
		}
		return []string{"127.0.0.1"}
	})
	roots := x509.NewCertPool()
	roots.AddCert(server.Certificate())
	tr.TLSClientConfig = &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}
	defer tr.CloseIdleConnections()
	h := testHub(t)
	for _, bad := range []string{"http://example.org", "https://a:b@example.org", "https://example.org/?id=abc", "https://example.org/../path", "https://example.org/#frag"} {
		h.Endpoint = bad
		if _, err := New(db, []Hub{h}, enabled.Load, tr); !errors.Is(err, ErrHub) {
			t.Fatalf("accepted %s", bad)
		}
	}
	h.Endpoint = server.URL
	s, err := New(db, []Hub{h}, enabled.Load, tr)
	check(t, err)
	s.now = func() time.Time { return testNow }
	delete(h.Roots, "root-lab") // caller cannot change the live trust policy
	assertDisabled := func() {
		t.Helper()
		before := routes.Load()
		if !errors.Is(s.Refresh(ctx, "flitai"), ErrOffline) {
			t.Fatal("disabled refresh")
		}
		if _, err := s.FetchDetail(ctx, "flitai", v.Plan, v.Release); !errors.Is(err, ErrOffline) {
			t.Fatal("disabled fetch", err)
		}
		if _, err := s.Browse(ctx, "flitai", "", nil); !errors.Is(err, ErrOffline) {
			t.Fatal("discovery enabled")
		}
		if routes.Load() != before {
			t.Fatal("initiated outbound request")
		}
	}
	assertDisabled()
	enabled.Store(true)
	if !errors.Is(s.Refresh(ctx, server.URL), ErrHub) || routes.Load() != 0 {
		t.Fatal("URL treated as alias")
	}
	denyPrivate.Store(true)
	if s.Refresh(ctx, h.ID) == nil || hits.Load() != 0 {
		t.Fatal("bypassed address policy")
	}
	denyPrivate.Store(false)
	redirect.Store(true)
	if !errors.Is(s.Refresh(ctx, h.ID), ErrUnavailable) || hits.Load() != 1 {
		t.Fatal("followed redirect")
	}
	redirect.Store(false)
	disableBetween.Store(true)
	if !errors.Is(s.Refresh(ctx, h.ID), ErrOffline) || hits.Load() != 2 {
		t.Fatal("policy change ignored")
	}
	disableBetween.Store(false)
	enabled.Store(true)
	blockIndex.Store(true)
	if !errors.Is(s.Refresh(ctx, h.ID), ErrUnavailable) {
		t.Fatal("did not surface index failure")
	}
	rows, err := db.CommunityStreams(ctx, h.ID)
	if err != nil || len(rows) != 2 || rows[1].Stream != "revocations" {
		t.Fatal("lost revocations on index failure", err)
	}
	blockIndex.Store(false)
	check(t, s.Refresh(ctx, h.ID))
	if conditional.Load() != 2 {
		t.Fatal("missing cached ETags")
	}
	check(t, s.Refresh(ctx, h.ID))
	if conditional.Load() != 5 {
		t.Fatal("not all streams use conditional requests")
	}
	before := hits.Load()
	gpu := chipmatch.ReportedGPU("NVIDIA H20", "nvidia", "", "9.0")
	_, err = s.Browse(ctx, h.ID, "", &gpu)
	check(t, err)
	_, err = s.Impact(ctx, h.ID, db.InTenant(1), 7)
	check(t, err)
	if _, err = s.FetchDetail(ctx, h.ID, v.Plan, "../escape"); !errors.Is(err, ErrMismatch) || hits.Load() != before {
		t.Fatal("local read or invalid lookup leaked")
	}
	d, err := s.FetchDetail(ctx, h.ID, v.Plan, v.Release)
	check(t, err)
	if hits.Load() != before+1 || !bytes.Equal(d.Signed, fixture(t, "signed/"+v.Detail)) || len(d.Risks) != 3 {
		t.Fatal("wrong detail or artifact downloaded early")
	}
	denyPrivate.Store(true)
	if s.Refresh(ctx, h.ID) == nil || hits.Load() != before+1 {
		t.Fatal("private host revocation ignored")
	}
	denyPrivate.Store(false)
	enabled.Store(false)
	assertDisabled()
	_, err = s.VerifyOffline(ctx, "", fixture(t, "signed/"+v.Artifact))
	check(t, err)
	if hits.Load() != before+1 {
		t.Fatal("offline validation made a request")
	}
	enabled.Store(true)
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if s.Refresh(cancelled, h.ID) == nil {
		t.Fatal("ignored cancellation")
	}
	s.now = func() time.Time { return testNow.Add(32 * 24 * time.Hour) }
	if !errors.Is(s.Refresh(ctx, h.ID), ErrExpired) {
		t.Fatal("304 extended expired keys")
	}
}
