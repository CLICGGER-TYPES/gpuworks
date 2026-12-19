package traceexport

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/tracecontext"
	"gpuworks.ai/gpuworks/internal/server/uxrecord"
)

func TestCloseWithinBoundsHangingCollector(t *testing.T) {
	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case entered <- struct{}{}:
		default:
		}
		select {
		case <-r.Context().Done():
		case <-release:
		}
	}))
	defer func() {
		close(release)
		srv.Close()
	}()

	exp := New(Options{
		Client:     srv.Client(),
		FlushEvery: 10 * time.Millisecond,
		CloseWait:  DefaultCloseWait,
	})
	if err := exp.Configure(Config{Enabled: true, Endpoint: srv.URL, SampleRatio: 1}); err != nil {
		t.Fatal(err)
	}
	exp.Observe(uxrecord.Request{
		Trace: tracecontext.Span{
			Trace: tracecontext.TraceID{1},
			ID:    tracecontext.SpanID{1},
			Flags: tracecontext.FlagSampled,
		},
	})
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("exporter did not post to collector")
	}

	start := time.Now()
	exp.CloseWithin(150 * time.Millisecond)
	if took := time.Since(start); took > time.Second {
		t.Fatalf("CloseWithin(150ms) took %s, want < 1s (must not wait DefaultCloseWait=%s)", took, DefaultCloseWait)
	}
}
