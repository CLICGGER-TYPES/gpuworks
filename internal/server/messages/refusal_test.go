package messages

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/proto"
)

// The wire shape of ADR 0147 decision 2: 503, the JSON body with retry,
// Retry-After in whole seconds rounded up only when retryable, the refusal
// header only with a reason, and params left out when empty.
func TestWriteRefusalWireShape(t *testing.T) {
	for _, tc := range []struct {
		name       string
		refusal    *Refusal
		preset     map[string]string
		body       string
		retryAfter string
		reason     string
	}{
		{
			name:       "retryable with a reason, no params",
			refusal:    Retryable(ErrorClusterMemberNotReady, 2*time.Second, nil, "member business service is not ready").Because("no_business_generation"),
			body:       `{"code":"CLUSTER_MEMBER_NOT_READY","error":"member business service is not ready","retry":true}`,
			retryAfter: "2",
			reason:     "no_business_generation",
		},
		{
			name:       "a fraction of a second rounds up",
			refusal:    Retryable("NODE_RECONNECTING", 1500*time.Millisecond, map[string]any{"node_id": 7}, "node 7 is reconnecting"),
			body:       `{"code":"NODE_RECONNECTING","error":"node 7 is reconnecting","params":{"node_id":7},"retry":true}`,
			retryAfter: "2",
		},
		{
			name:       "under a second is one second",
			refusal:    Retryable("NODE_RECONNECTING", time.Millisecond, map[string]any{}, "x"),
			body:       `{"code":"NODE_RECONNECTING","error":"x","retry":true}`,
			retryAfter: "1",
		},
		{
			name:    "persistent drops what a handler set",
			refusal: Persistent(ErrorClusterMemberNotReady, map[string]any{"member": "m1"}, "member business service is not ready").Because("member_revoked"),
			preset:  map[string]string{"Retry-After": "9"},
			body:    `{"code":"CLUSTER_MEMBER_NOT_READY","error":"member business service is not ready","params":{"member":"m1"},"retry":false}`,
			reason:  "member_revoked",
		},
		{
			name:    "a zero wait is persistent; no reason, no header",
			refusal: Retryable("AI_ENDPOINT_NOT_CONFIGURED", 0, nil, "not configured"),
			preset:  map[string]string{"X-Gpuworks-Refusal": "stale"},
			body:    `{"code":"AI_ENDPOINT_NOT_CONFIGURED","error":"not configured","retry":false}`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			for k, v := range tc.preset {
				rec.Header().Set(k, v)
			}
			WriteRefusal(rec, tc.refusal)
			if rec.Code != http.StatusServiceUnavailable {
				t.Fatalf("status = %d, want 503", rec.Code)
			}
			if got := rec.Body.String(); got != tc.body+"\n" {
				t.Fatalf("body = %q, want %q", got, tc.body+"\n")
			}
			want := map[string]string{
				"Content-Type": "application/json", "Cache-Control": "no-store", "X-Content-Type-Options": "nosniff",
				"Retry-After": tc.retryAfter, "X-Gpuworks-Refusal": tc.reason,
			}
			for name, value := range want {
				if got := rec.Header().Values(name); value == "" && len(got) != 0 || value != "" && (len(got) != 1 || got[0] != value) {
					t.Errorf("%s = %q, want %q", name, got, value)
				}
			}
		})
	}
}

// A refusal is a product error, and what it wraps stays reachable; Because
// and Wrapping leave the refusal they were called on as it was.
func TestRefusalIsAProductErrorAndKeepsItsCause(t *testing.T) {
	cause := errors.New("driver: bad connection")
	base := Retryable(ErrorClusterMemberNotReady, 2*time.Second, map[string]any{"k": "v"}, "not ready")
	refusal := base.Because("generation_changed").Wrapping(cause)
	err := fmt.Errorf("list nodes: %w", refusal)

	var product *ProductError
	if !errors.As(err, &product) || product.Code() != ErrorClusterMemberNotReady || product.Params()["k"] != "v" {
		t.Fatalf("errors.As *ProductError = %v", product)
	}
	if !errors.Is(err, cause) {
		t.Fatal("the wrapped cause is not reachable with errors.Is")
	}
	var got *Refusal
	if !errors.As(err, &got) || got.Reason != "generation_changed" || got.RetryAfter != 2*time.Second || got.Error() != "not ready" {
		t.Fatalf("errors.As *Refusal = %+v", got)
	}
	if base.Reason != "" || errors.Is(base, cause) {
		t.Fatal("Because or Wrapping changed the refusal they were called on")
	}
	if code, params := HTTPErrorCode(http.StatusConflict, err); code != ErrorClusterMemberNotReady || params["k"] != "v" {
		t.Fatalf("HTTPErrorCode = %q %v", code, params)
	}
}

// Cause is what the innermost product error was made from, whatever wraps
// it, and nothing when no product error wraps a cause.
func TestCauseIsWhatTheInnermostProductErrorWasMadeFrom(t *testing.T) {
	dial := errors.New("dial tcp 192.0.2.7:9001: connect: connection refused")
	inner := fmt.Errorf("query: %w", dial)
	refusal := Retryable(ErrorClusterLeaderChanging, time.Second, nil, "the cluster database is changing its leader").Wrapping(inner)
	unknown := WrapProductError(ErrorClusterWriteOutcomeUnknown, "may have run", map[string]any{"refused_code": refusal.Code()}, refusal)
	for _, err := range []error{refusal, fmt.Errorf("list nodes: %w", refusal), unknown, fmt.Errorf("delete: %w", unknown)} {
		if got := Cause(err); got != inner {
			t.Errorf("Cause(%v) = %v, want %v", err, got, inner)
		}
	}
	for _, err := range []error{nil, dial, Persistent(ErrorClusterMemberNotReady, nil, "not ready"), NewProductError("SOME_CODE", "text", nil)} {
		if got := Cause(err); got != nil {
			t.Errorf("Cause(%v) = %v, want nil", err, got)
		}
	}
}

// WriteOutcomeUnknown answers 500 CLUSTER_WRITE_OUTCOME_UNKNOWN with
// refused_code when given, no retry field, and strips any Retry-After or
// refusal header set earlier (ADR 0147 decisions 1 and 2).
func TestWriteOutcomeUnknownIs500WithoutRefusalHeaders(t *testing.T) {
	rec := httptest.NewRecorder()
	rec.Header().Set("Retry-After", "2")
	rec.Header().Set(proto.RefusalHeader, "generation_changed")
	WriteOutcomeUnknown(rec, ErrorClusterMemberNotReady)

	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500", rec.Code)
	}
	want := `{"code":"CLUSTER_WRITE_OUTCOME_UNKNOWN","error":"the request may have taken effect before the cluster refused it (CLUSTER_MEMBER_NOT_READY); read the result back before doing it again","params":{"refused_code":"CLUSTER_MEMBER_NOT_READY"}}` + "\n"
	if rec.Body.String() != want {
		t.Fatalf("body = %s, want %s", rec.Body.String(), want)
	}
	if got := rec.Header().Get("Retry-After"); got != "" {
		t.Fatalf("Retry-After = %q, want absent", got)
	}
	if got := rec.Header().Get(proto.RefusalHeader); got != "" {
		t.Fatalf("%s = %q, want absent", proto.RefusalHeader, got)
	}
	if rec.Header().Get("Content-Type") != "application/json" || rec.Header().Get("Cache-Control") != "no-store" || rec.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Fatalf("unexpected headers: %v", rec.Header())
	}

	bare := httptest.NewRecorder()
	WriteOutcomeUnknown(bare, "")
	wantBare := `{"code":"CLUSTER_WRITE_OUTCOME_UNKNOWN","error":"the request may have taken effect before the cluster refused it; read the result back before doing it again"}` + "\n"
	if bare.Code != http.StatusInternalServerError || bare.Body.String() != wantBare {
		t.Fatalf("bare: %d %s, want 500 %s", bare.Code, bare.Body.String(), wantBare)
	}
}
