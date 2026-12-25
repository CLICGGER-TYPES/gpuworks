package api

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// A cluster operation that failed for a reason nothing classifies may have
// run, as its own text says, so it is a 500 and never a 503 an entry or a
// client would send again; a refusal in the error answers as a refusal
// (ADR 0147 decision 2), which inside an enrollment handler is an unknown
// outcome (decision 3 B). The classified branches keep their answers.
func TestClusterOperationErrorAnswersOnlyARefusalAs503(t *testing.T) {
	cases := []struct {
		name       string
		err        error
		status     int
		body       string
		retryAfter string
		refusal    string
		// handler answers inside an enrollment route's handler, its
		// ledger open; otherwise the scope has no ledger yet.
		handler bool
	}{
		{
			name:   "unclassified failure may have run",
			err:    errors.New("database is locked"),
			status: http.StatusInternalServerError,
			body:   `{"code":"CLUSTER_UNAVAILABLE","error":"cluster operation failed; query the existing admission before retrying"}` + "\n",
		},
		{
			name:       "a refusal answers as one",
			err:        fmt.Errorf("create invitation: %w", storeLeaderChanging()),
			status:     http.StatusServiceUnavailable,
			body:       `{"code":"CLUSTER_LEADER_CHANGING","error":"the cluster database is changing its leader; nothing was written, try again","retry":true}` + "\n",
			retryAfter: "1",
		},
		{
			name:    "a refusal inside an enrollment handler may follow a commit",
			err:     fmt.Errorf("create invitation: %w", storeLeaderChanging()),
			handler: true,
			status:  http.StatusInternalServerError,
			body:    `{"code":"CLUSTER_WRITE_OUTCOME_UNKNOWN","error":"the request may have taken effect before the cluster refused it (CLUSTER_LEADER_CHANGING); read the result back before doing it again","params":{"refused_code":"CLUSTER_LEADER_CHANGING"}}` + "\n",
		},
		{
			name:   "administrator required is unchanged",
			err:    store.ErrClusterAdministratorRequired,
			status: http.StatusForbidden,
			body:   `{"code":"ADMINISTRATOR_REQUIRED","error":"administrator role required"}` + "\n",
		},
		{
			name:   "rejected admission is unchanged",
			err:    fmt.Errorf("join: %w", store.ErrClusterAdmissionRejected),
			status: http.StatusForbidden,
			body:   `{"code":"CLUSTER_ADMISSION_REJECTED","error":"cluster invitation or member admission rejected"}` + "\n",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			var h http.Handler = http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { clusterOperationError(w, tc.err) })
			if tc.handler {
				h = openLedger(http.MethodPost, "/api/v1/cluster/enrollment/certificate", h)
			}
			answerScope(h).ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/cluster/enrollment/certificate", nil))
			if rec.Code != tc.status {
				t.Fatalf("status %d, want %d (body %s)", rec.Code, tc.status, rec.Body.String())
			}
			if got := rec.Body.String(); got != tc.body {
				t.Fatalf("body %q, want %q", got, tc.body)
			}
			if got := rec.Header().Get("Retry-After"); got != tc.retryAfter {
				t.Fatalf("Retry-After %q, want %q", got, tc.retryAfter)
			}
			if got := rec.Header().Get(proto.RefusalHeader); got != tc.refusal {
				t.Fatalf("%s %q, want %q", proto.RefusalHeader, got, tc.refusal)
			}
		})
	}
}
