package loadgen

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/pkg/bench/metrics"
)

// An engine that is stopped or put to sleep ends its in-flight answers as
// complete HTTP 200 responses with finish_reason "abort". They are failures,
// and what arrived before the cut stays on the result.
func TestAnAnswerTheEngineCutShortIsAFailure(t *testing.T) {
	const usage = `{"prompt_tokens":7,"completion_tokens":2}`
	for _, tc := range []struct {
		name, reason string
		stream, fail bool
	}{
		{"stream aborted", "abort", true, true},
		{"stream at its budget", "length", true, false},
		{"stream stopped", "stop", true, false},
		{"reply aborted", "abort", false, true},
		{"reply at its budget", "length", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				if tc.stream {
					w.Header().Set("Content-Type", "text/event-stream")
					io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"par\"}}]}\n\n")
					fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"content\":\"t\"},\"finish_reason\":%q}]}\n\n", tc.reason)
					fmt.Fprintf(w, "data: {\"choices\":[],\"usage\":%s}\n\ndata: [DONE]\n\n", usage)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				fmt.Fprintf(w, `{"choices":[{"message":{"content":"part"},"finish_reason":%q}],"usage":%s}`, tc.reason, usage)
			}))
			defer server.Close()
			got, err := (Client{BaseURL: server.URL}).Do(context.Background(), Request{Model: "m", Stream: tc.stream, MaxTokens: 512})
			wantStage := ""
			if tc.fail {
				wantStage = "aborted"
			}
			if (err != nil) != tc.fail || (got.Metrics.Error != nil) != tc.fail || got.Metrics.ErrorStage != wantStage || got.Metrics.Canceled {
				t.Fatalf("err=%v metrics error=%v stage=%q canceled=%v, want failure %v at stage %q", err, got.Metrics.Error, got.Metrics.ErrorStage, got.Metrics.Canceled, tc.fail, wantStage)
			}
			if got.Text != "part" || got.Metrics.FinishReason != tc.reason || got.Metrics.OutputTokens != 2 || got.Metrics.InputTokens != 7 || got.Metrics.HTTPStatus != http.StatusOK {
				t.Fatalf("result = %q %+v, want the partial answer and its usage kept", got.Text, got.Metrics)
			}
			window := metrics.New(time.Minute)
			window.Add(got.Metrics)
			if sum := window.Snapshot(got.Metrics.FinishedAt); (sum.Errors == 1) != tc.fail || (sum.Success == 1) == tc.fail {
				t.Fatalf("summary = success %d, errors %d", sum.Success, sum.Errors)
			}
		})
	}
}
