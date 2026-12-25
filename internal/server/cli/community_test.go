package cli

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

func TestCommunityCommandOriginal(t *testing.T) {
	for _, name := range []string{"P1-R12.gpuworks-catalog.tar.gz", "P2-R20.yaml"} {
		t.Run(name, func(t *testing.T) {
			data, err := os.ReadFile(filepath.Join("..", "marketplace", "testdata", "signed", name))
			if err != nil {
				t.Fatal(err)
			}
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Authorization") != "Bearer test-only" || r.Method != "GET" {
					t.Error("wrong management request")
				}
				switch r.URL.Path {
				case "/api/v1/community/copies":
					fmt.Fprintf(w, `{"items":[{"model_key":"qwen/8b","local_spec_name":"gwc-example","copy_id":"P","file_sha":"sha256:%x"}]}`, sha256.Sum256(data))
				case "/api/v1/inference-templates/export":
					q := r.URL.Query()
					if q.Get("model_id") != "qwen/8b" || q.Get("spec_source") != "community" || q.Get("spec_name") != "gwc-example" {
						t.Error("incorrect spec")
					}
					_, _ = w.Write(data)
				default:
					t.Errorf("unexpected route %s", r.URL.Path)
				}
			}))
			defer srv.Close()
			dir := t.TempDir()
			key, out := filepath.Join(dir, "token"), filepath.Join(dir, name)
			if err = os.WriteFile(key, []byte("test-only\n"), 0600); err != nil {
				t.Fatal(err)
			}
			args := []string{"export", "--server", srv.URL, "--token-file", key, "--copy-id", "P", "--out", out}
			if err = communityCommand(t.Context(), args, io.Discard); err != nil {
				t.Fatal(err)
			}
			if err = communityCommand(t.Context(), args, io.Discard); err == nil {
				t.Fatal("overwrote local output")
			}
			got, err := os.ReadFile(out)
			if err != nil || !bytes.Equal(got, data) {
				t.Fatal("changed original", err)
			}
			args[2] = "http://cluster.example"
			if err = communityCommand(t.Context(), args, io.Discard); err == nil {
				t.Fatal("plaintext remote accepted")
			}
		})
	}
}
