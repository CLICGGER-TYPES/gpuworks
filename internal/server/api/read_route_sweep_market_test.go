package api

import (
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/deployment"
	"gpuworks.ai/gpuworks/internal/server/marketplace"
	"gpuworks.ai/gpuworks/internal/server/outbound"
)

const sweepRelease = "rel-a500002decd207daf473b300a661a990"

// Run the real catalog refresh against the signed P2 fixture. Prime the index
// before counting sends so that every route resolves the indexed release,
// regardless of the order in which the sweep visits them.
func wireSweepMarket(t *testing.T, d *Deps, clock *atomic.Int64) {
	t.Helper()
	files := map[string][]byte{
		"/api/v1/catalog/keys.json":                           communityFixture(t, "keys.json"),
		"/api/v1/catalog/revocations.json":                    communityFixture(t, "revocations.json"),
		"/api/v1/catalog/index.json":                          communityFixture(t, "index.json"),
		"/api/v1/releases/" + sweepRelease + "/manifest.json": communityFixture(t, "signed/P2-R20.detail.json"),
	}
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, ok := files[r.URL.Path]
		if r.Method != http.MethodGet || !ok {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(raw)
	}))
	t.Cleanup(server.Close)
	tr := outbound.TransportWithRoute(func() (outbound.Route, error) {
		return outbound.Route{Direct: true}, nil
	}, func() []string { return []string{"127.0.0.1"} })
	roots := x509.NewCertPool()
	roots.AddCert(server.Certificate())
	tr.TLSClientConfig = &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}
	t.Cleanup(tr.CloseIdleConnections)

	dir := t.TempDir()
	var trust map[string]json.RawMessage
	if err := json.Unmarshal(communityFixture(t, "trust.json"), &trust); err != nil || string(trust["test_only"]) != "true" {
		t.Fatal("expected test-only marketplace keys")
	}
	delete(trust, "test_only")
	raw, err := json.Marshal(trust)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "trust.json"), raw, 0600); err != nil {
		t.Fatal(err)
	}
	online := fmt.Sprintf(`{"enabled":true,"hub_id":"flitai","endpoint":%q,"market_origin":"https://market.example"}`, server.URL)
	if err := os.WriteFile(filepath.Join(dir, "online.json"), []byte(online), 0600); err != nil {
		t.Fatal(err)
	}
	now := func() time.Time {
		return time.Date(2026, 12, 18, 1, 0, 0, 0, time.UTC).Add(time.Duration(clock.Load()) * time.Second)
	}
	p, err := marketplace.OpenConfigured(t.Context(), d.Store, deployment.CommunityInventory{Store: d.Store}, marketplace.OfflineConfig{Directory: dir, Now: now}, tr)
	if err != nil || !p.OnlineEnabled() {
		t.Fatalf("open sweep marketplace: %v", err)
	}
	if _, err := p.ListPlans(t.Context(), "flitai", ""); err != nil {
		t.Fatal(err)
	}
	d.Outside.Marketplace = p
}

func (r *sweepRig) seedMarketRequests() {
	r.requests["GET /api/v1/community/plans"] = sweepRequest{query: "hub=flitai"}
	r.requests["GET /api/v1/community/plans/{plan_id}"] = sweepRequest{path: "/api/v1/community/plans/P2", query: "hub=flitai&release_id=" + sweepRelease}
	r.requests["POST /api/v1/community/imports/preview"] = sweepRequest{body: fmt.Sprintf(`{"hub":"flitai","plan_id":"P2","release_id":%q}`, sweepRelease)}
	r.requests["POST /api/v1/community/imports/resolve-link"] = sweepRequest{body: `{"link":"https://market.example/import/P2/R20"}`}
}
