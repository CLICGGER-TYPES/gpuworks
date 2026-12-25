//go:build linux && dqlite

package app

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
)

// GWKS-863: the pinned GET that reads a replica back keeps the receiver's own
// account of a refusal, as the HEAD probe does. A receiver that could not
// commit its grant in time answers a labelled 503 without reading any byte;
// the sender must take that as an unavailable peer, never as a replica that
// differs (which closes the sender's business on material_pass).
//
//	GPUWORKS_DQLITE_BIN=<helper> GPUWORKS_TEST_STRICT=1 go test -tags dqlite,nosqlite3 -count=1 \
//	  -run TestReadBackRefusalWithoutAVerdictIsAnUnavailablePeer ./internal/server/app
func TestReadBackRefusalWithoutAVerdictIsAnUnavailablePeer(t *testing.T) {
	for _, tc := range []struct {
		name        string
		serve       func(http.ResponseWriter, *http.Request) bool
		wantErr     bool
		unavailable bool
		invalidates bool
	}{
		{"current bytes", func(http.ResponseWriter, *http.Request) bool { return false }, false, false, false},
		{"labelled 503", func(w http.ResponseWriter, r *http.Request) bool {
			w.Header().Set(materialRefusalHeader, materialRefusalAuthorization)
			http.Error(w, "material authorization unavailable", http.StatusServiceUnavailable)
			return true
		}, true, true, false},
		{"unlabelled 503", func(w http.ResponseWriter, r *http.Request) bool {
			http.Error(w, "not serving", http.StatusServiceUnavailable)
			return true
		}, true, false, true},
		{"403 with label", func(w http.ResponseWriter, r *http.Request) bool {
			w.Header().Set(materialRefusalHeader, materialRefusalAuthorization)
			http.Error(w, "forbidden", http.StatusForbidden)
			return true
		}, true, false, true},
		{"404 missing bytes", func(w http.ResponseWriter, r *http.Request) bool {
			http.Error(w, "material unavailable", http.StatusNotFound)
			return true
		}, true, false, false},
		{"200 naming another member", func(w http.ResponseWriter, r *http.Request) bool {
			w.Header().Set("X-Gpuworks-Material-Member", "8")
			w.WriteHeader(http.StatusOK)
			return true
		}, true, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newCandidateRemoteSetFixture(t, 7)
			item := f.put([]byte("replica the receiver already holds"))
			// A read-back reads a file the holder serves: here an entry of
			// the sender's published manifest. A copy nothing names is
			// refused by the holder decision (ADR 0148 decision 1).
			f.source(11, []materialBatchItem{item})
			peer := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet || !tc.serve(w, r) {
					f.handler.ServeHTTP(w, r)
				}
			}))
			peer.TLS = f.server.TLS.Clone()
			peer.StartTLS()
			defer peer.Close()
			err := verifyRemoteMaterialReplica(t.Context(), f.client, peer.URL, item.Digest, item.Bytes, 7)
			if (err != nil) != tc.wantErr {
				t.Fatalf("read back: err=%v, want error=%v", err, tc.wantErr)
			}
			if !tc.wantErr {
				return
			}
			wrapped := fmt.Errorf("replicate manifest to member 7: %w", err)
			if got := peerUnreachable(wrapped); got != tc.unavailable {
				t.Fatalf("unavailable=%v, want %v: %v", got, tc.unavailable, err)
			}
			if got := materialReplicationFailureInvalidates(wrapped); got != tc.invalidates {
				t.Fatalf("invalidates=%v, want %v (outcome %q): %v", got, tc.invalidates, materialPassOutcomeOf(wrapped), err)
			}
		})
	}
}
