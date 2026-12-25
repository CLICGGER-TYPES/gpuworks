//go:build linux && dqlite

package app

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/enrollment"
)

// replacementLeader serves POST /_cluster/replacement with answer and returns
// what advanceJoinReplacement needs to call it as a member.
func replacementLeader(t *testing.T, answer http.HandlerFunc) (info ClusterJoinInfo, certPEM, keyPEM []byte) {
	t.Helper()
	f := newClosedFactsTLSFixture(t)
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != enrollment.ReplacementPath {
			http.NotFound(w, r)
			return
		}
		// The server notices a client that gave up only once the body is read.
		_, _ = io.Copy(io.Discard, r.Body)
		answer(w, r)
	}))
	srv.TLS = &tls.Config{MinVersion: tls.VersionTLS13, Certificates: []tls.Certificate{f.serverPair}}
	srv.StartTLS()
	t.Cleanup(srv.Close)
	key, err := x509.MarshalPKCS8PrivateKey(f.requesterPair.PrivateKey)
	if err != nil {
		t.Fatal(err)
	}
	info.ClusterID, info.CAFingerprint, info.Protocol = f.bundle.info.ClusterID, f.bundle.info.CAFingerprint, f.bundle.info.Protocol
	info.EnrollmentURL = srv.URL + "/api/v1/cluster/enrollment/certificate"
	return info, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: f.requesterPair.Certificate[0]}),
		pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: key})
}

// The leader being replaced answers only once another member has taken over,
// which can take longer than the client waits for the headers. The join asks
// again instead of failing.
func TestAdvanceJoinReplacementAsksAgainAfterASlowLeaderChange(t *testing.T) {
	t.Parallel()
	var calls atomic.Int32
	info, cert, key := replacementLeader(t, func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			<-r.Context().Done() // the client gives up first
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(dto.ClusterReplacementResponse{Stage: "completed", ReplacesKeyFingerprint: "k", Completed: true})
	})
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	resp, err := advanceJoinReplacement(ctx, info, cert, key, 4)
	if err != nil || !resp.Completed {
		t.Fatalf("replacement = %+v, %v; want completed on the second request", resp, err)
	}
	if got := calls.Load(); got != 2 {
		t.Fatalf("the leader was asked %d times, want 2", got)
	}
}

// Asking again ends with the join's own deadline.
func TestAdvanceJoinReplacementStopsAtTheJoinDeadline(t *testing.T) {
	t.Parallel()
	info, cert, key := replacementLeader(t, func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() })
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	if _, err := advanceJoinReplacement(ctx, info, cert, key, 4); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v, want the join's deadline", err)
	}
}
