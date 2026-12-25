//go:build linux && dqlite

package app

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"gorm.io/gorm"
	"gpuworks.ai/gpuworks/internal/server/api"
	"gpuworks.ai/gpuworks/internal/server/auth"
	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/store"
)

func TestStatusReadinessRejectsProofAboutToExpire(t *testing.T) {
	for _, tc := range []struct {
		name   string
		age    time.Duration
		status int
	}{
		{"fresh", 0, http.StatusOK},
		{"full grant timeout remains", materialEligibilityWindow - store.ClusterMembershipGrantTimeout, http.StatusOK},
		{"more than a grant timeout remains", materialEligibilityWindow - store.ClusterMembershipGrantTimeout - time.Nanosecond, http.StatusOK},
		{"less than a grant timeout remains", materialEligibilityWindow - store.ClusterMembershipGrantTimeout + time.Nanosecond, http.StatusServiceUnavailable},
		{"observed ready then login failure window", materialEligibilityWindow - 218*time.Millisecond, http.StatusServiceUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st, err := store.Open(filepath.Join(t.TempDir(), "business.db"), bus.New())
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = st.Close() })
			signer, err := auth.NewTokenSigner("status-headroom", time.Hour)
			if err != nil {
				t.Fatal(err)
			}
			base := time.Now()
			var age atomic.Int64
			var proofs atomic.Int32
			eligibility := newMaterialEligibility(func() time.Time { return base.Add(time.Duration(age.Load())) }, func(context.Context) (bool, error) { proofs.Add(1); return true, nil }, time.Second)
			var invalidations atomic.Int32
			eligibility.SetOnInvalidated(func(admissionCloseCause) { invalidations.Add(1) })
			if ready, err := eligibility.Reprove(t.Context()); !ready || err != nil {
				t.Fatalf("prove: %t %v", ready, err)
			}
			gate := newBusinessHandlerGate()
			gate.requireMaterialEligibility()
			gate.setMaterialEligibility(eligibility)
			var reads atomic.Int32
			if err := st.DB().Callback().Query().Before("gorm:query").Register("test:headroom-settings", func(tx *gorm.DB) {
				if tx.Statement.Table == "settings" {
					reads.Add(1)
				}
			}); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { st.DB().Callback().Query().Remove("test:headroom-settings") })
			gate.setBusinessHandler(memberServiceHandler(api.Router(api.Deps{Store: st, AuthSigner: signer}), &App{store: st, memberState: memberState{materialEligibility: eligibility}}, nil))
			// The proof's age when the probe arrives; answering takes no time
			// the proof could run out in (ADR 0109 decision 14).
			age.Store(int64(tc.age))
			rec := httptest.NewRecorder()
			gate.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/readyz", nil))
			if rec.Code != tc.status {
				t.Fatalf("readyz status=%d want=%d body=%s", rec.Code, tc.status, rec.Body.String())
			}
			// A member inside the margin is refused before the handler
			// behind; this gate fronts no member route, so that handler reads.
			if wantReads := map[bool]int32{true: 1, false: 0}[tc.status == http.StatusOK]; reads.Load() != wantReads {
				t.Fatalf("readiness reads=%d, want %d", reads.Load(), wantReads)
			}
			if !eligibility.Eligible() || invalidations.Load() != 0 {
				t.Fatal("readiness headroom changed ordinary business eligibility")
			}
			if tc.status == http.StatusOK && rec.Body.String() != "{\"status\":\"ready\"}\n" {
				t.Fatalf("unexpected ready body: %q", rec.Body.String())
			}
			// A conservative readiness rejection leaves ordinary admission open.
			business := httptest.NewRecorder()
			gate.ServeHTTP(business, httptest.NewRequest(http.MethodGet, "/api/v1/nodes", nil))
			if business.Code != http.StatusUnauthorized {
				t.Fatalf("ordinary business was withdrawn: status=%d", business.Code)
			}
			if proofs.Load() != 1 {
				t.Fatal("HTTP readiness started a material scan")
			}
			if ready, err := eligibility.Reprove(t.Context()); !ready || err != nil {
				t.Fatalf("refresh: %t %v", ready, err)
			}
			refreshed := httptest.NewRecorder()
			gate.ServeHTTP(refreshed, httptest.NewRequest(http.MethodGet, "/api/v1/readyz", nil))
			if refreshed.Code != http.StatusOK || proofs.Load() != 2 || reads.Load() == 0 || invalidations.Load() != 0 {
				t.Fatalf("complete reproof did not restore readiness without side effects: status=%d proofs=%d reads=%d invalidations=%d", refreshed.Code, proofs.Load(), reads.Load(), invalidations.Load())
			}

		})
	}
}
