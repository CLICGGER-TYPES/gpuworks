package api

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/benchrun"
	"gpuworks.ai/gpuworks/internal/server/benchexec"
)

type stubTokenizerNodeStreams struct {
	NodeStreams
	payload []byte
}

func (s stubTokenizerNodeStreams) OpenLargeFileRead(_ context.Context, _, _ string) (net.Conn, error) {
	server, client := net.Pipe()
	go func() {
		defer server.Close()
		_, _ = server.Write(s.payload)
	}()
	return client, nil
}

// GWKS-1173, ADR 0148 decision 4: tokenizer writers (HTTP import and node
// fetch) register the stored file through Tokenizers.Keep before returning an
// artifact:// reference. When Keep fails, the reference is never returned or
// committed.
func TestBenchmarkTokenizerImportAndNodeFetchRequireKeep(t *testing.T) {
	body := []byte(`{"model":{"vocab":{"hello":0}},"added_tokens":[]}`)
	sum := sha256.Sum256(body)
	wantDigest := hex.EncodeToString(sum[:])
	wantName := benchexec.TokenizerName(body, ".json")
	wantRef := benchrun.ArtifactTokenizerRef(wantName)

	t.Run("import endpoint", func(t *testing.T) {
		dir := t.TempDir()
		var keepErr error
		var calls int
		h := &apiHandlers{d: Deps{
			Benchmarks: BenchmarkHooks{
				ArtifactDir: dir,
				Tokenizers: benchexec.TokenizerFiles{
					Keep: func(_ context.Context, digest, path string, size int64) error {
						calls++
						if digest != wantDigest || size != int64(len(body)) || filepath.Base(path) != wantName {
							t.Fatalf("Keep args = (%q, %q, %d)", digest, path, size)
						}
						if _, err := os.Stat(path); err != nil {
							t.Fatalf("Keep path missing: %v", err)
						}
						return keepErr
					},
				},
			},
		}}

		// Keep failure aborts without returning a reference.
		keepErr = errors.New("canonical copy write failed")
		req := httptest.NewRequest(http.MethodPost, "/api/v1/benchmarks/tokenizers/import", strings.NewReader(string(body)))
		rec := httptest.NewRecorder()
		h.importBenchmarkTokenizer(rec, req)
		if rec.Code != http.StatusInternalServerError {
			t.Fatalf("failing Keep status = %d body=%s, want 500", rec.Code, rec.Body.String())
		}
		if strings.Contains(rec.Body.String(), wantRef) {
			t.Fatalf("failing Keep leaked tokenizer_ref in body: %s", rec.Body.String())
		}

		// Keep success returns the artifact:// reference.
		keepErr = nil
		req = httptest.NewRequest(http.MethodPost, "/api/v1/benchmarks/tokenizers/import", strings.NewReader(string(body)))
		rec = httptest.NewRecorder()
		h.importBenchmarkTokenizer(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("succeeding Keep status = %d body=%s", rec.Code, rec.Body.String())
		}
		var resp map[string]string
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil || resp["tokenizer_ref"] != wantRef || resp["name"] != wantName {
			t.Fatalf("import response = %+v err=%v, want ref %q", resp, err, wantRef)
		}
		if calls != 2 {
			t.Fatalf("Keep calls = %d, want 2", calls)
		}
	})

	t.Run("node fetch", func(t *testing.T) {
		dir := t.TempDir()
		var keepErr error
		h := &apiHandlers{d: Deps{
			NodeStreams: stubTokenizerNodeStreams{payload: body},
			Benchmarks: BenchmarkHooks{
				ArtifactDir: dir,
				Tokenizers: benchexec.TokenizerFiles{
					Keep: func(_ context.Context, digest, path string, size int64) error {
						if digest != wantDigest || size != int64(len(body)) || filepath.Base(path) != wantName {
							t.Fatalf("Keep args = (%q, %q, %d)", digest, path, size)
						}
						return keepErr
					},
				},
			},
		}}

		keepErr = errors.New("replica index unavailable")
		if ref, err := h.fetchBenchmarkTokenizer(t.Context(), "node-1", "/models/m/tokenizer.json"); err == nil || ref != "" {
			t.Fatalf("failing Keep fetch = (%q, %v), want empty ref and error", ref, err)
		}

		keepErr = nil
		ref, err := h.fetchBenchmarkTokenizer(t.Context(), "node-1", "/models/m/tokenizer.json")
		if err != nil || ref != wantRef {
			t.Fatalf("succeeding Keep fetch = (%q, %v), want %q", ref, err, wantRef)
		}
	})
}
