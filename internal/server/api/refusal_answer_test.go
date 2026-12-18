package api

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/messages"
)

// beforeHandler is a response writer the router placed, for a request
// answered before its route's handler began: a scope without a ledger.
func beforeHandler(w http.ResponseWriter) http.ResponseWriter {
	return &requestScope{ResponseWriter: w}
}

// A refusal answers 503 in its own shape whatever status the handler passed:
// a handler keeps writing writeErr(w, 409, err) and the cluster state decides
// the answer (ADR 0147 decision 2).
func TestWriteErrAnswersARefusalWhateverTheHandlersStatus(t *testing.T) {
	for _, tc := range []struct {
		name       string
		status     int
		err        error
		body       string
		retryAfter string
		reason     string
	}{
		{
			name:   "retryable, passed as a conflict",
			status: http.StatusConflict,
			err: fmt.Errorf("restart instance: %w", messages.Retryable(messages.ErrorClusterMemberNotReady, 2*time.Second, nil,
				"member business service is not ready").Because("generation_changed")),
			body:       `{"code":"CLUSTER_MEMBER_NOT_READY","error":"member business service is not ready","retry":true}`,
			retryAfter: "2",
			reason:     "generation_changed",
		},
		{
			name:   "persistent, passed as a bad request",
			status: http.StatusBadRequest,
			err: messages.Persistent(messages.ErrorClusterMemberNotReady, map[string]any{"member": "m2"},
				"member business service is not ready").Wrapping(errors.New("driver: bad connection")),
			body: `{"code":"CLUSTER_MEMBER_NOT_READY","error":"member business service is not ready","params":{"member":"m2"},"retry":false}`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			// Answered before a route's ledger opened, as the
			// member's and the middleware's refusals are.
			writeErr(beforeHandler(rec), tc.status, tc.err)
			if rec.Code != http.StatusServiceUnavailable || rec.Body.String() != tc.body+"\n" {
				t.Fatalf("status=%d body=%q, want 503 %q", rec.Code, rec.Body.String(), tc.body)
			}
			for name, want := range map[string]string{
				"Content-Type": "application/json", "Cache-Control": "no-store", "X-Content-Type-Options": "nosniff",
				"Retry-After": tc.retryAfter, "X-Gpuworks-Refusal": tc.reason, usageErrorHeader: messages.ErrorClusterMemberNotReady,
			} {
				if got := rec.Header().Get(name); got != want {
					t.Errorf("%s = %q, want %q", name, got, want)
				}
			}
		})
	}
}

// A write that may have committed is 500 whatever the handler passed, with
// no Retry-After and no refusal header, so neither the entry nor a client
// sends it again (ADR 0147 decision 1).
func TestWriteErrAnswersAnUnknownWriteOutcomeWith500(t *testing.T) {
	rec := httptest.NewRecorder()
	rec.Header().Set("Retry-After", "2")
	rec.Header().Set("X-Gpuworks-Refusal", "stopping")
	unknown := messages.WrapProductError(messages.ErrorClusterWriteOutcomeUnknown,
		"the write may have taken effect; read it back before doing it again", nil, errors.New("driver: bad connection"))
	writeErr(rec, http.StatusServiceUnavailable, fmt.Errorf("save setting: %w", unknown))
	want := `{"code":"CLUSTER_WRITE_OUTCOME_UNKNOWN","error":"save setting: the write may have taken effect; read it back before doing it again"}`
	if rec.Code != http.StatusInternalServerError || rec.Body.String() != want+"\n" {
		t.Fatalf("status=%d body=%q, want 500 %q", rec.Code, rec.Body.String(), want)
	}
	if got := rec.Header().Values("Retry-After"); len(got) != 0 {
		t.Fatalf("Retry-After = %q, want none", got)
	}
	if got := rec.Header().Values("X-Gpuworks-Refusal"); len(got) != 0 {
		t.Fatalf("X-Gpuworks-Refusal = %q, want none", got)
	}
}

// Only a refusal is a 503: a handler's 503 that is not one, coded or not,
// says nothing about whether the request ran, so it is answered 500, a
// coded one with its code and a plain one as any plain 500, and a
// Retry-After or refusal header the handler set for it goes too (ADR 0147
// decision 2).
func TestWriteErrAnswersA503ThatIsNotARefusalWith500(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		body string
	}{
		{"coded", productError(ErrorNodeRPCUnavailable, "node RPC is not configured", nil),
			`{"code":"NODE_RPC_UNAVAILABLE","error":"node RPC is not configured"}`},
		{"plain", errors.New("node not connected: n1"),
			`{"code":"INTERNAL_ERROR","error":"node not connected: n1"}`},
	} {
		rec := httptest.NewRecorder()
		rec.Header().Set("Retry-After", "2")
		rec.Header().Set(proto.RefusalHeader, "stopping")
		answerScope(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			writeErr(w, http.StatusServiceUnavailable, tc.err)
		})).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
		if rec.Code != http.StatusInternalServerError || rec.Body.String() != tc.body+"\n" {
			t.Errorf("%s: %d %q, want 500 %q", tc.name, rec.Code, rec.Body.String(), tc.body)
		}
		if rec.Header().Get("Retry-After") != "" || rec.Header().Get(proto.RefusalHeader) != "" {
			t.Errorf("%s: Retry-After %q, refusal %q, want neither", tc.name, rec.Header().Get("Retry-After"), rec.Header().Get(proto.RefusalHeader))
		}
	}
}
