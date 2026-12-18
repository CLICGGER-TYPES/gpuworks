package benchexec

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/benchrun"
	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/memberdata"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
)

func TestTokenizerPathForRunRetriesTwoIntervalsThenFailsWithCodedError(t *testing.T) {
	raw := []byte(`{"version":"1.0","model":{"type":"WordLevel","vocab":{"hello":0,"world":1},"unk_token":"hello"}}`)
	name := TokenizerName(raw, ".json")
	ref := benchrun.ArtifactTokenizerRef(name)

	// Case 1: unavailable across initial attempt + 2 full sync intervals -> persistent BENCHMARK_TOKENIZER_UNAVAILABLE.
	var attempts int
	var sleeps []time.Duration
	files := TokenizerFiles{
		Dir:           t.TempDir(),
		RetryInterval: 5 * time.Minute,
		Fetch: func(context.Context, string) ([]byte, error) {
			attempts++
			return nil, &memberdata.NotHeldError{Tried: 2}
		},
		Sleep: func(_ context.Context, d time.Duration) error {
			sleeps = append(sleeps, d)
			return nil
		},
	}
	_, err := files.PathForRun(t.Context(), ref)
	var product *messages.ProductError
	if !errors.As(err, &product) || product.Code() != messages.ErrorBenchmarkTokenizerUnavailable {
		t.Fatalf("PathForRun err = %v, want %s", err, messages.ErrorBenchmarkTokenizerUnavailable)
	}
	if product.Params()["tokenizer_ref"] != ref {
		t.Fatalf("params = %#v, want tokenizer_ref=%q", product.Params(), ref)
	}
	if attempts != 3 || len(sleeps) != 2 || sleeps[0] != 5*time.Minute || sleeps[1] != 5*time.Minute {
		t.Fatalf("attempts=%d sleeps=%v, want 3 attempts and 2 sleeps of 5m", attempts, sleeps)
	}

	// Case 2: arrives on the second interval retry -> succeeds!
	attempts = 0
	sleeps = nil
	files.Dir = t.TempDir()
	files.Fetch = func(context.Context, string) ([]byte, error) {
		attempts++
		if attempts < 3 {
			return nil, &memberdata.NotHeldError{Tried: 2}
		}
		return raw, nil
	}
	local, err := files.PathForRun(t.Context(), ref)
	if err != nil || local == "" || attempts != 3 || len(sleeps) != 2 {
		t.Fatalf("recovered PathForRun = %q, %v (attempts=%d sleeps=%v)", local, err, attempts, sleeps)
	}
}

func TestExecutorFailsWithBenchmarkTokenizerUnavailableBeforeSendingRequests(t *testing.T) {
	raw := []byte(`{"version":"1.0","model":{"type":"WordLevel","vocab":{"hello":0,"world":1},"unk_token":"hello"}}`)
	ref := benchrun.ArtifactTokenizerRef(TokenizerName(raw, ".json"))

	var targetHits atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		targetHits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer target.Close()

	var fetchCalls atomic.Int32
	exec := New(Deps{
		ArtifactDir: t.TempDir(),
		Tokenizers: TokenizerFiles{
			Dir:           t.TempDir(),
			RetryInterval: time.Minute,
			Fetch: func(context.Context, string) ([]byte, error) {
				fetchCalls.Add(1)
				return nil, &memberdata.NotHeldError{Tried: 2}
			},
			Sleep: func(context.Context, time.Duration) error { return nil },
		},
	})

	run := &store.BenchmarkRun{
		ID:           42,
		Name:         "missing-tokenizer",
		TargetKind:   "external",
		BaseURL:      target.URL,
		Model:        "demo",
		LoadOrigin:   "server",
		Mode:         "grid",
		TokenizerRef: ref,
		Dataset:      `{"kind":"random","input_tokens":8,"output_tokens":4}`,
		Search:       `{"concurrencies":[1],"requests_per_point":2}`,
	}
	var statuses []proto.BenchmarkStatus
	benchrun.Execute(t.Context(), benchrun.Run{
		ID: run.ID, Model: run.Model, Mode: run.Mode,
		Dataset:       json.RawMessage(run.Dataset),
		Search:        json.RawMessage(run.Search),
		TokenizerRef:  run.TokenizerRef,
		TokenizerFile: exec.tokenizerFile(),
	}, benchrun.Hooks{
		Report: func(st proto.BenchmarkStatus) { statuses = append(statuses, st) },
		Warn:   func(string) {},
	})

	if targetHits.Load() != 0 {
		t.Fatalf("target received %d requests, want 0 before tokenizer load failure", targetHits.Load())
	}
	if fetchCalls.Load() != 3 {
		t.Fatalf("fetchCalls = %d, want 3 (initial + 2 sync intervals)", fetchCalls.Load())
	}
	if len(statuses) == 0 {
		t.Fatal("expected terminal failed status")
	}
	last := statuses[len(statuses)-1]
	if last.State != "failed" || last.Code != messages.ErrorBenchmarkTokenizerUnavailable || last.Params["tokenizer_ref"] != ref {
		t.Fatalf("terminal status = %+v, want failed %s with tokenizer_ref=%q", last, messages.ErrorBenchmarkTokenizerUnavailable, ref)
	}
	if run.TokenizerRef != ref {
		t.Fatalf("run.TokenizerRef was rewritten to %q, want %q", run.TokenizerRef, ref)
	}
}

func TestTokenizerPathForRunReturnsNonFetchErrorOnRetryImmediately(t *testing.T) {
	raw := []byte(`{"version":"1.0","model":{"type":"WordLevel","vocab":{"hello":0,"world":1},"unk_token":"hello"}}`)
	name := TokenizerName(raw, ".json")
	ref := benchrun.ArtifactTokenizerRef(name)

	diskFull := errors.New("write tokenizer: no space left on device")
	var attempts int
	files := TokenizerFiles{
		Dir:           t.TempDir(),
		RetryInterval: time.Minute,
		Fetch: func(context.Context, string) ([]byte, error) {
			attempts++
			if attempts == 1 {
				return nil, &memberdata.NotHeldError{Tried: 2}
			}
			return nil, diskFull
		},
		Sleep: func(context.Context, time.Duration) error { return nil },
	}
	_, err := files.PathForRun(t.Context(), ref)
	if !errors.Is(err, diskFull) {
		t.Fatalf("PathForRun err = %v, want %v (must not misreport as BENCHMARK_TOKENIZER_UNAVAILABLE)", err, diskFull)
	}
	var product *messages.ProductError
	if errors.As(err, &product) && product.Code() == messages.ErrorBenchmarkTokenizerUnavailable {
		t.Fatalf("non-fetch error was misreported as %s", messages.ErrorBenchmarkTokenizerUnavailable)
	}
	if attempts != 2 {
		t.Fatalf("attempts = %d, want 2 (stopped immediately on non-fetch error)", attempts)
	}
}
