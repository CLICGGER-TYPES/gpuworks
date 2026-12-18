package benchexec

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/memberdata"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/pkg/bench/loadgen"
)

type recordingDetailHolder struct {
	mu    sync.Mutex
	calls []detailKeepCall
	onRun func(digest, path string, size int64) error
}

type detailKeepCall struct {
	digest string
	path   string
	size   int64
}

func (h *recordingDetailHolder) Hold(context.Context, string, string, int64) error { return nil }
func (h *recordingDetailHolder) Fetch(context.Context, string, int64, string) error {
	return memberdata.ErrNotHeld
}
func (h *recordingDetailHolder) FetchPackage(context.Context, string) error {
	return memberdata.ErrNotHeld
}
func (h *recordingDetailHolder) Keep(_ context.Context, digest, path string, size int64) error {
	h.mu.Lock()
	h.calls = append(h.calls, detailKeepCall{digest: digest, path: path, size: size})
	fn := h.onRun
	h.mu.Unlock()
	if fn != nil {
		return fn(digest, path, size)
	}
	return nil
}

// GWKS-1173, ADR 0148 decision 4: DetailWriter.CloseKept keeps the published
// detail through memberdata.Materials before returning its plain filename
// (ADR 0118 decision 12), and fails without returning a name when Keep fails.
func TestDetailWriterCloseKeptCallsMaterialsKeep(t *testing.T) {
	t.Run("success preserves plain published filename", func(t *testing.T) {
		root := t.TempDir()
		holder := &recordingDetailHolder{}
		materials := memberdata.NewMaterials(holder)

		d, err := NewDetailWriter(root, 11, 1, true, 1)
		if err != nil {
			t.Fatal(err)
		}
		d.Add(loadgen.Result{Text: "kept"})
		name, err := d.CloseKept(t.Context(), materials)
		if err != nil {
			t.Fatalf("CloseKept: %v", err)
		}
		if !IsPublishedDetailName(name) || strings.HasPrefix(name, memberdata.RefScheme) || filepath.Base(name) != name {
			t.Fatalf("published detail reference = %q, want plain published filename", name)
		}
		digest, ok := PublishedDetailDigest(name)
		if !ok {
			t.Fatalf("missing digest in %q", name)
		}
		info, err := os.Stat(filepath.Join(root, name))
		if err != nil {
			t.Fatal(err)
		}
		if len(holder.calls) != 1 || holder.calls[0].digest != digest || holder.calls[0].path != filepath.Join(root, name) || holder.calls[0].size != info.Size() {
			t.Fatalf("Keep calls = %+v, want digest=%s path=%s size=%d", holder.calls, digest, filepath.Join(root, name), info.Size())
		}
	})

	t.Run("failure returns no reference", func(t *testing.T) {
		root := t.TempDir()
		wantErr := errors.New("canonical copy write failed")
		holder := &recordingDetailHolder{onRun: func(string, string, int64) error { return wantErr }}
		materials := memberdata.NewMaterials(holder)

		d, err := NewDetailWriter(root, 12, 1, true, 1)
		if err != nil {
			t.Fatal(err)
		}
		d.Add(loadgen.Result{Text: "not kept"})
		name, err := d.CloseKept(t.Context(), materials)
		if !errors.Is(err, wantErr) || name != "" {
			t.Fatalf("CloseKept = (%q, %v), want empty name and %v", name, err, wantErr)
		}
		if len(holder.calls) != 1 {
			t.Fatalf("Keep calls = %d, want 1", len(holder.calls))
		}
	})

	t.Run("symlink is refused before calling Keep", func(t *testing.T) {
		root := t.TempDir()
		target := filepath.Join(t.TempDir(), "real.jsonl.gz")
		body := []byte("real detail bytes")
		if err := os.WriteFile(target, body, 0o600); err != nil {
			t.Fatal(err)
		}
		digest, err := fileSHA256(target)
		if err != nil {
			t.Fatal(err)
		}
		link := filepath.Join(root, "run-13-point-1-"+digest+".jsonl.gz")
		if err := os.Symlink(target, link); err != nil {
			t.Fatal(err)
		}
		holder := &recordingDetailHolder{}
		materials := memberdata.NewMaterials(holder)
		if err := KeepPublishedDetail(t.Context(), materials, link); err == nil {
			t.Fatal("KeepPublishedDetail accepted a symlink")
		}
		if len(holder.calls) != 0 {
			t.Fatalf("Keep called %d times for symlink, want 0", len(holder.calls))
		}
	})
}

// GWKS-1173, ADR 0148 decision 4: server-driven benchmark execution keeps each
// point's detail through Materials.Keep before committing Point.DetailPath,
// and leaves Point.DetailPath empty when Keep fails.
func TestServerExecutionKeepsDetailBeforeCommittingPointReference(t *testing.T) {
	runCase := func(t *testing.T, failKeep bool) {
		f := newTermFixture(t)
		srv, _, _ := newPartialEndpoint(t, 4)
		var runID uint
		holder := &recordingDetailHolder{}
		holder.onRun = func(digest, path string, size int64) error {
			// Verify no point row has committed DetailPath before Keep runs.
			points, err := f.st.InTenant(store.DefaultTenantID).ListBenchmarkPoints(runID)
			if err != nil {
				t.Errorf("list points during Keep: %v", err)
			}
			for _, p := range points {
				if p.DetailPath != "" {
					t.Errorf("DetailPath %q committed before Keep returned", p.DetailPath)
				}
			}
			if _, err := os.Stat(path); err != nil {
				t.Errorf("detail path %q missing during Keep: %v", path, err)
			}
			if failKeep {
				return errors.New("keep failed")
			}
			return nil
		}
		f.exec.d.Materials = memberdata.NewMaterials(holder)

		run, err := f.st.InTenant(store.DefaultTenantID).CreateBenchmarkRun(&store.BenchmarkRun{
			Name: "server-detail-keep", TargetKind: "external", BaseURL: srv.URL, Model: "m", LoadOrigin: "server",
			Dataset: `{"kind":"random","input_tokens":8,"output_tokens":4}`, Mode: "grid", TokenizerRef: f.tok,
			Search: `{"concurrency":[1],"isl":[8],"osl":[4],"requests_per_point_multiplier":2,"warmup_requests":0}`, KeepDetail: true,
		}, store.BenchmarkConflictStart)
		if err != nil {
			t.Fatal(err)
		}
		runID = run.ID

		end := f.startTerm()
		defer end()
		eventually(t, "benchmark run finished", func() bool {
			return f.state(t, run.ID).State == "done"
		})
		points, err := f.st.InTenant(store.DefaultTenantID).ListBenchmarkPoints(run.ID)
		if err != nil || len(points) != 1 {
			t.Fatalf("points = %+v err=%v", points, err)
		}
		if len(holder.calls) != 1 {
			t.Fatalf("Keep calls = %d, want 1", len(holder.calls))
		}
		if failKeep {
			if points[0].DetailPath != "" {
				t.Fatalf("failing Keep committed DetailPath=%q", points[0].DetailPath)
			}
			return
		}
		ref := points[0].DetailPath
		if !IsPublishedDetailName(ref) || strings.HasPrefix(ref, memberdata.RefScheme) || filepath.Base(ref) != ref {
			t.Fatalf("committed DetailPath = %q, want plain published filename", ref)
		}
		if got, ok := PublishedDetailDigest(ref); !ok || got != holder.calls[0].digest {
			t.Fatalf("committed digest %q != kept digest %q", got, holder.calls[0].digest)
		}
	}

	t.Run("keep succeeds before commit", func(t *testing.T) { runCase(t, false) })
	t.Run("keep failure aborts reference commit", func(t *testing.T) { runCase(t, true) })
}
