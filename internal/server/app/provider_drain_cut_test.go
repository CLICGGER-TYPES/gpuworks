//go:build linux && dqlite

package app

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/api"
	"gpuworks.ai/gpuworks/internal/server/auth"
	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/provider"
	_ "gpuworks.ai/gpuworks/internal/server/provider/digitalocean"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/testenv/fakedigitalocean"
)

// GWKS-945: an in-flight POST /api/v1/providers/{id}/instances on the old
// leader during a voluntary lead step and member drain must never answer
// 424 FAILED_DEPENDENCY with raw "context canceled". Either it finishes inside
// the drain window (201 Created), or if cut by the generation drain after
// POST /v2/droplets is sent it answers 500 CLUSTER_WRITE_OUTCOME_UNKNOWN with
// no Retry-After/refusal header (ADR 0147 decisions 2 and 3 B); if cut before
// entering the handler it answers retryable 503 CLUSTER_MEMBER_NOT_READY with
// X-Gpuworks-Refusal: generation_changed and Retry-After.
func TestProviderCreateInstanceAcrossGenerationDrain(t *testing.T) {
	setup := func(t *testing.T, holdPost func(r *http.Request)) (http.Handler, string, uint, *fakedigitalocean.Server) {
		t.Helper()
		st, err := store.Open(filepath.Join(t.TempDir(), "provider-drain.db"), bus.New())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = st.Close() })
		box, err := auth.NewSecretbox("provider-drain-test-secret")
		if err != nil {
			t.Fatal(err)
		}
		signer, token := memberAdminSession(t, st, "provider-drain-jwt-secret")

		fakeDO, err := fakedigitalocean.Start(fakedigitalocean.Options{Token: "drain-do-token", Settle: 5 * time.Second})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = fakeDO.Close() })

		target, err := url.Parse(fakeDO.URL)
		if err != nil {
			t.Fatal(err)
		}
		proxy := httputil.NewSingleHostReverseProxy(target)
		gate := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if holdPost != nil && r.Method == http.MethodPost && r.URL.Path == "/v2/droplets" {
				holdPost(r)
				if r.Context().Err() != nil {
					return
				}
			}
			proxy.ServeHTTP(w, r)
		}))
		t.Cleanup(gate.Close)

		provSvc := provider.NewService(st, box)
		p, err := provSvc.Add(t.Context(), "digitalocean", "do-drain", provider.Credentials{APIKey: "drain-do-token", Endpoint: gate.URL})
		if err != nil {
			t.Fatal(err)
		}

		router := api.Router(api.Deps{
			Store:      st,
			AuthSigner: signer,
			Providers:  provSvc,
		})
		return router, token, p.ID, fakeDO
	}

	makeReq := func(providerID uint, token, name string) *http.Request {
		body := fmt.Sprintf(`{"name":%q,"region":"tor1","extra":{"size":"gpu-4000adax1-20gb"}}`, name)
		req := httptest.NewRequest(http.MethodPost, fmt.Sprintf("/api/v1/providers/%d/instances", providerID), strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		return req
	}

	t.Run("cut after POST /v2/droplets answers 500 CLUSTER_WRITE_OUTCOME_UNKNOWN never 424 context canceled", func(t *testing.T) {
		entered := make(chan struct{})
		release := make(chan struct{})
		router, token, provID, _ := setup(t, func(r *http.Request) {
			close(entered)
			select {
			case <-release:
			case <-r.Context().Done():
			}
		})
		t.Cleanup(func() { close(release) })
		refusals := newBusinessRefusals()
		q := newGenerationRequests(refusals)
		rec := httptest.NewRecorder()
		done := make(chan struct{})
		go func() {
			defer close(done)
			q.Serve(rec, makeReq(provID, token, "drain-cut-rent"), router)
		}()
		select {
		case <-entered:
		case <-time.After(5 * time.Second):
			t.Fatal("POST /v2/droplets did not reach fake provider")
		}
		q.Drain(20 * time.Millisecond)
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatal("cut request did not finish")
		}
		if rec.Code == http.StatusFailedDependency || strings.Contains(rec.Body.String(), "context canceled") {
			t.Fatalf("got raw 424/context canceled: status=%d body=%s", rec.Code, rec.Body.String())
		}
		assertDrainOutcomeUnknown(t, "provider create cut after POST /v2/droplets", rec, refusals)
	})

	t.Run("finishes inside drain window answers 201 Created", func(t *testing.T) {
		entered := make(chan struct{})
		release := make(chan struct{})
		router, token, provID, fakeDO := setup(t, func(r *http.Request) {
			close(entered)
			select {
			case <-release:
			case <-r.Context().Done():
			}
		})
		q := newGenerationRequests(newBusinessRefusals())
		rec := httptest.NewRecorder()
		done := make(chan struct{})
		go func() {
			defer close(done)
			q.Serve(rec, makeReq(provID, token, "drain-finish-rent"), router)
		}()
		select {
		case <-entered:
		case <-time.After(5 * time.Second):
			t.Fatal("POST /v2/droplets did not reach fake provider")
		}
		q.Drain(5 * time.Second)
		close(release)
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatal("admitted request did not finish")
		}
		if rec.Code != http.StatusCreated {
			t.Fatalf("status=%d, want 201; body=%s", rec.Code, rec.Body.String())
		}
		if got := fakeDO.Created("drain-finish-rent"); got != 1 {
			t.Fatalf("created droplets = %d, want 1", got)
		}
	})

	t.Run("refused after drain started answers retryable 503 generation_changed", func(t *testing.T) {
		router, token, provID, fakeDO := setup(t, nil)
		refusals := newBusinessRefusals()
		q := newGenerationRequests(refusals)
		q.Drain(time.Hour)
		rec := httptest.NewRecorder()
		q.Serve(rec, makeReq(provID, token, "drain-refused-rent"), router)
		if rec.Code != http.StatusServiceUnavailable || rec.Header().Get(businessRefusalHeader) != refusalGenerationChanged || rec.Header().Get("Retry-After") == "" {
			t.Fatalf("status=%d refusal=%q retry-after=%q body=%s",
				rec.Code, rec.Header().Get(businessRefusalHeader), rec.Header().Get("Retry-After"), rec.Body.String())
		}
		var payload struct {
			Code  string `json:"code"`
			Retry bool   `json:"retry"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
			t.Fatal(err)
		}
		if payload.Code != messages.ErrorClusterMemberNotReady || !payload.Retry {
			t.Fatalf("unexpected refusal payload: %+v", payload)
		}
		if got := fakeDO.Created("drain-refused-rent"); got != 0 {
			t.Fatalf("refused rent created %d droplets, want 0", got)
		}
	})
}
