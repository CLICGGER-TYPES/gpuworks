//go:build linux && dqlite && hamatrix

package cli

import (
	"net/http"
	"testing"
)

// GWKS-945 / ADR 0147 decision 2: C12 accepts 500 CLUSTER_WRITE_OUTCOME_UNKNOWN
// (without Retry-After or X-Gpuworks-Refusal) when a drain cuts an in-flight
// droplet creation after POST /v2/droplets, and still rejects 424
// FAILED_DEPENDENCY with raw "context canceled" or any uncoded 500.
func TestC12OutcomeUnknownAnswerClassification(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status *handoverStatusError
		want   bool
	}{
		{
			name: "500 CLUSTER_WRITE_OUTCOME_UNKNOWN without refusal headers",
			status: &handoverStatusError{
				code: http.StatusInternalServerError,
				body: []byte(`{"code":"CLUSTER_WRITE_OUTCOME_UNKNOWN","error":"the request may already have taken effect","params":{"refused_code":"CLUSTER_MEMBER_NOT_READY"}}`),
			},
			want: true,
		},
		{
			name: "424 FAILED_DEPENDENCY with raw context canceled is rejected",
			status: &handoverStatusError{
				code: http.StatusFailedDependency,
				body: []byte(`{"code":"FAILED_DEPENDENCY","error":"digitalocean: POST /v2/droplets: context canceled"}`),
			},
			want: false,
		},
		{
			name: "500 CLUSTER_WRITE_OUTCOME_UNKNOWN carrying Retry-After is rejected",
			status: &handoverStatusError{
				code:       http.StatusInternalServerError,
				refused:    true,
				retryAfter: "2",
				body:       []byte(`{"code":"CLUSTER_WRITE_OUTCOME_UNKNOWN","error":"unknown"}`),
			},
			want: false,
		},
		{
			name: "500 CLUSTER_WRITE_OUTCOME_UNKNOWN with refusal header alone is rejected",
			status: &handoverStatusError{
				code:    http.StatusInternalServerError,
				refusal: "generation_changed",
				body:    []byte(`{"code":"CLUSTER_WRITE_OUTCOME_UNKNOWN","error":"unknown"}`),
			},
			want: false,
		},
		{
			name: "500 CLUSTER_WRITE_OUTCOME_UNKNOWN with Retry-After alone is rejected",
			status: &handoverStatusError{
				code:       http.StatusInternalServerError,
				retryAfter: "2",
				body:       []byte(`{"code":"CLUSTER_WRITE_OUTCOME_UNKNOWN","error":"unknown"}`),
			},
			want: false,
		},
		{
			name: "500 with another code is rejected",
			status: &handoverStatusError{
				code: http.StatusInternalServerError,
				body: []byte(`{"code":"INTERNAL_ERROR","error":"boom"}`),
			},
			want: false,
		},
		{
			name: "503 is not an outcome-unknown answer",
			status: &handoverStatusError{
				code: http.StatusServiceUnavailable,
				body: []byte(`{"code":"CLUSTER_WRITE_OUTCOME_UNKNOWN"}`),
			},
			want: false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := isOutcomeUnknownAnswer(tc.status); got != tc.want {
				t.Fatalf("isOutcomeUnknownAnswer = %v, want %v", got, tc.want)
			}
		})
	}
}
