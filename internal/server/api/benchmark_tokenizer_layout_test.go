package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"gpuworks.ai/gpuworks/internal/benchrun"
	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/pkg/bench/tokenizer"
)

func TestCreateBenchmarkAutoFindsModelVocabularyWithTokenizeOff(t *testing.T) {
	const nested = "tokenizer/tokenizer.json"
	files := []struct{ name, content string }{
		{"tokenizer.json", `{"model":{"vocab":{"root":1}}}`},
		{"tiktoken.model", "cm9vdA== 0\n"},
		{nested, `{"model":{"vocab":{"nested":1}}}`},
	}
	for _, origin := range []string{"server", "node"} {
		for i, file := range files {
			first := file.name
			t.Run(origin+"/"+first, func(t *testing.T) {
				f := newTokenizerFixture(t, fmt.Sprintf("bench_layout_%s_%d", origin, i))
				f.admission.handlers.d.Server = StaticServerSettings{Loopback: "http://127.0.0.1:1"}
				dir := t.TempDir()
				f.markPresent(t, dir)
				for _, candidate := range files[i:] {
					path := filepath.Join(dir, candidate.name)
					content := []byte(candidate.content)
					if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(path, content, 0600); err != nil {
						t.Fatal(err)
					}
					f.stat[path] = proto.FSStatResult{Path: path, Regular: true, SizeBytes: int64(len(content))}
					f.file[path] = content
				}
				dep, err := createDeployment(f.admission.store, &store.Deployment{Name: "layout", ServedName: "layout", State: "active", ModelID: f.model.ID, TokenizeDisabled: true})
				if err != nil {
					t.Fatal(err)
				}
				if _, err := f.admission.store.CreateInstance(&store.Instance{UUID: "layout-leader", DeploymentID: dep.ID, NodeID: f.node.ID, State: proto.InstRunning, APIPort: 31000}); err != nil {
					t.Fatal(err)
				}
				loadFrom := origin
				if origin == "node" {
					loadFrom = f.node.UUID
				}
				body := fmt.Sprintf(`{"name":"layout","target_kind":"instance","deployment_id":%d,"load_origin":%q,"tokenizer_source":"auto","dataset":{"kind":"random","input_tokens":8,"output_tokens":4},"mode":"grid","search":{"concurrency":[1],"isl":[8],"osl":[4],"requests_per_point_multiplier":1}}`, dep.ID, loadFrom)
				resp := f.admission.create(t, body)
				if resp.Code != http.StatusAccepted {
					t.Fatalf("create = %d: %s", resp.Code, resp.Body.String())
				}
				var run benchmarkDTO
				if err := json.Unmarshal(resp.Body.Bytes(), &run); err != nil {
					t.Fatal(err)
				}
				want := filepath.Join(dir, first)
				if origin == "node" && (run.TokenizerRef != want || len(f.fetched) != 0) {
					t.Fatalf("node ref = %q, fetched = %v, want local %q", run.TokenizerRef, f.fetched, want)
				}
				ctx := context.Background()
				ref := run.TokenizerRef
				if origin == "server" {
					if len(f.fetched) != 1 || f.fetched[0] != want {
						t.Fatalf("server fetched %v, want %q", f.fetched, want)
					}
					if name, artifact := benchrun.ArtifactTokenizerName(ref); !artifact || name == "" {
						t.Fatalf("server reference = %q, want a tokenizer artifact", ref)
					}
					artifacts, err := f.admission.handlers.benchmarkTokenizerFiles()
					if err != nil {
						t.Fatal(err)
					}
					ref, err = artifacts.Path(ctx, ref)
					if err != nil {
						t.Fatal(err)
					}
					stored, err := os.ReadFile(ref)
					if err != nil || string(stored) != file.content {
						t.Fatalf("stored tokenizer = %q, err = %v, want %q", stored, err, file.content)
					}
				}
				if _, err := tokenizer.LoadRef(ctx, ref); err != nil {
					t.Fatalf("load selected ref: %v", err)
				}
			})
		}
	}
}
