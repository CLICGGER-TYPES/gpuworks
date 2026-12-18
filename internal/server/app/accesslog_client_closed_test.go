package app

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// A request whose client went away is logged as client_closed, with 499
// when nothing was answered: it is neither a refusal nor an unknown
// outcome, and the API answers it nothing (ADR 0147 decision 3 B). A context
// canceled because the server ended the body's read itself is not that.
func TestAccessLogRecordsAClientThatWentAway(t *testing.T) {
	for _, tc := range []struct {
		name     string
		cancel   bool
		answer   bool
		ended    bool
		want     []string
		unwanted []string
	}{
		{"left before an answer", true, false, false, []string{"status=499", "outcome=client_closed"}, nil},
		{"left after the answer began", true, true, false, []string{"status=202", "outcome=client_closed"}, []string{"status=499"}},
		{"stayed", false, true, false, []string{"status=202"}, []string{"client_closed", "status=499"}},
		// net/http cancels the context when the server's own read deadline
		// ends a body's read (a refused upload's bounded drain); the client
		// stayed and read the answer.
		{"the server ended the read", true, true, true, []string{"status=202"}, []string{"client_closed", "status=499"}},
	} {
		var logs strings.Builder
		ctx, cancel := context.WithCancel(context.Background())
		h := accessLogHandler(slog.New(slog.NewTextHandler(&logs, nil)), http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if tc.answer {
				w.WriteHeader(http.StatusAccepted)
			}
			if tc.ended {
				w.(interface{ NoteServerEndedRead() }).NoteServerEndedRead()
			}
			if tc.cancel {
				cancel()
			}
		}))
		h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/api/v1/benchmarks", nil).WithContext(ctx))
		cancel()
		out := logs.String()
		for _, want := range tc.want {
			if !strings.Contains(out, want) {
				t.Errorf("%s: log %q lacks %s", tc.name, out, want)
			}
		}
		for _, unwanted := range tc.unwanted {
			if strings.Contains(out, unwanted) {
				t.Errorf("%s: log %q has %s", tc.name, out, unwanted)
			}
		}
	}
}
