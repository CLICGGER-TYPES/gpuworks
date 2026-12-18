package app

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/benchexec"
	"gpuworks.ai/gpuworks/internal/server/memberdata"
)

type recordingAgentDetailHolder struct {
	mu    sync.Mutex
	calls []struct {
		digest string
		path   string
		size   int64
	}
	onKeep func(digest, path string, size int64) error
}

func (h *recordingAgentDetailHolder) Hold(context.Context, string, string, int64) error { return nil }
func (h *recordingAgentDetailHolder) Fetch(context.Context, string, int64, string) error {
	return memberdata.ErrNotHeld
}
func (h *recordingAgentDetailHolder) FetchPackage(context.Context, string) error {
	return memberdata.ErrNotHeld
}
func (h *recordingAgentDetailHolder) Keep(_ context.Context, digest, path string, size int64) error {
	h.mu.Lock()
	h.calls = append(h.calls, struct {
		digest string
		path   string
		size   int64
	}{digest: digest, path: path, size: size})
	fn := h.onKeep
	h.mu.Unlock()
	if fn != nil {
		return fn(digest, path, size)
	}
	return nil
}

// GWKS-1173, ADR 0148 decision 4: agentBenchmarkDetailSink registers a
// published detail file through memberdata.Materials.Keep before committing
// SetBenchmarkPointDetail. If Keep fails, no DB reference is committed and the
// staging file stays so a retry (such as RunEnded) can keep and commit it.
func TestAgentDetailSinkKeepsBeforeCommitAndAbortsOnFailure(t *testing.T) {
	f := newDetailFixture(t, 20)
	root := t.TempDir()
	var failKeep bool
	holder := &recordingAgentDetailHolder{}
	holder.onKeep = func(digest, path string, size int64) error {
		if point := f.point(t); point.DetailPath != "" {
			t.Errorf("DetailPath %q committed before Keep returned", point.DetailPath)
		}
		info, err := os.Stat(path)
		if err != nil {
			t.Errorf("published file %q missing during Keep: %v", path, err)
		} else if info.Size() != size {
			t.Errorf("Keep size=%d != file size=%d", size, info.Size())
		}
		if failKeep {
			return errors.New("canonical copy write failed")
		}
		return nil
	}
	materials := memberdata.NewMaterials(holder)
	sink := newAgentBenchmarkDetailSink(root, f.store, materials, slog.New(slog.DiscardHandler))

	// First attempt: Keep fails -> DB reference stays empty, staging stays.
	failKeep = true
	f.send(sink, f.agentChunks(t, 40)...)
	if point := f.point(t); point.DetailPath != "" {
		t.Fatalf("failing Keep committed DetailPath=%q", point.DetailPath)
	}
	if len(dotFiles(t, root)) != 1 {
		t.Fatalf("staging file removed after failed Keep: %v", dotFiles(t, root))
	}

	// Retry on RunEnded with Keep succeeding -> plain filename committed after Keep.
	failKeep = false
	f.end(t, sink)
	point := f.point(t)
	if !benchexec.IsPublishedDetailName(point.DetailPath) || strings.HasPrefix(point.DetailPath, memberdata.RefScheme) || filepath.Base(point.DetailPath) != point.DetailPath {
		t.Fatalf("committed DetailPath = %q, want plain published filename", point.DetailPath)
	}
	digest, ok := benchexec.PublishedDetailDigest(point.DetailPath)
	if !ok {
		t.Fatalf("missing digest in %q", point.DetailPath)
	}
	if len(holder.calls) != 2 || holder.calls[1].digest != digest {
		t.Fatalf("Keep calls = %+v, want 2 calls with digest %s", holder.calls, digest)
	}
	if len(dotFiles(t, root)) != 0 {
		t.Fatalf("staging file left after successful publish: %v", dotFiles(t, root))
	}
}
