package app

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
)

// A request that arrives once the server stops, an agent's connect among
// them, is refused with a 503 that says when to come back and why, on a
// single server as on a cluster member; one admitted before is served. The
// refusal is the coded CLUSTER_MEMBER_NOT_READY with the refusal code
// stopping (ADR 0147 decision 2).
func TestStoppingServerRefusalSaysWhenToComeBack(t *testing.T) {
	ctx, stop := context.WithCancel(context.Background())
	served := 0
	handler, wait := trackRunRequests(ctx, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		served++
		w.WriteHeader(http.StatusOK)
	}))
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, agentConnectPathForStop, nil))
	if rec.Code != http.StatusOK || served != 1 {
		t.Fatalf("before the stop: %d, served %d", rec.Code, served)
	}
	stop()
	wait()
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, agentConnectPathForStop, nil))
	if rec.Code != http.StatusServiceUnavailable || served != 1 {
		t.Fatalf("after the stop: %d, served %d", rec.Code, served)
	}
	for header, want := range map[string]string{
		"Retry-After": "2", businessRefusalHeader: refusalStopping, "Cache-Control": "no-store",
		"Content-Type": "application/json", "X-Content-Type-Options": "nosniff", "Connection": "close",
	} {
		if got := rec.Header().Get(header); got != want {
			t.Errorf("%s %q, want %q", header, got, want)
		}
	}
	if got := rec.Body.String(); got != `{"code":"CLUSTER_MEMBER_NOT_READY","error":"server is stopping","retry":true}`+"\n" {
		t.Errorf("body %q", got)
	}
}

// agentConnectPathForStop is the agent's ctrl connect; the constant of that
// name belongs to the clustered build.
const agentConnectPathForStop = "/api/v1/agent/connect?lane=ctrl"
