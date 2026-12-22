package benchexec

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/store"
)

// runFiles is an artifact directory with the detail of points 1 and 2 of
// run 7, its staging, and the detail and staging of run 8; the fake's points
// name them, and one more whose reference is no name of its own.
func runFiles(t *testing.T, f *runsFake) string {
	t.Helper()
	dir := t.TempDir()
	for _, path := range []string{
		filepath.Join(dir, "run-7-point-1.jsonl.gz"),
		filepath.Join(dir, "run-7-point-2.jsonl.gz"),
		filepath.Join(dir, "run-8-point-1.jsonl.gz"),
		DetailStagingPath(dir, 7, 3),
		DetailStagingPath(dir, 8, 2),
	} {
		if err := os.WriteFile(path, []byte("detail"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	f.points = []store.BenchmarkPoint{
		{RunID: 7, Seq: 1, DetailPath: "run-7-point-1.jsonl.gz"},
		{RunID: 7, Seq: 2, DetailPath: "/elsewhere/benchmark-artifacts/run-7-point-2.jsonl.gz"},
		{RunID: 7, Seq: 3},
		{RunID: 7, Seq: 4, DetailPath: "run-8-point-1.jsonl.gz"},
	}
	return dir
}

// The points are read while they are still there, the run is deleted, this
// member's files of it go, whichever member wrote the reference, and the
// node that ran the load is told last. A node that cannot be reached does
// not fail it, and the server's own run tells nobody.
func TestDeleteOrder(t *testing.T) {
	for _, tc := range []struct {
		name, state, origin string
		syncErr             error
		calls               []string
	}{
		{"server", "done", "server", nil, []string{"read", "points", "delete"}},
		{"node", "canceled", "node-1", nil, []string{"read", "points", "delete", "sync node-1"}},
		{"unreachable node", "failed", "node-1", errDisk, []string{"read", "points", "delete", "sync node-1"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newRunsFake(tc.state, tc.origin)
			f.syncErr = tc.syncErr
			dir := runFiles(t, f)
			kept := filepath.Base(DetailStagingPath(dir, 8, 2))
			f.onSync = func() {
				if _, err := os.Stat(filepath.Join(dir, "run-7-point-1.jsonl.gz")); !os.IsNotExist(err) {
					t.Errorf("the node is told while the detail is still there (%v)", err)
				}
			}
			if err := NewDeleter(f, dir, f).Delete(runRequest(t), 7); err != nil {
				t.Fatal(err)
			}
			f.wantCalls(t, tc.calls...)
			if left := names(t, dir); left != kept+" run-8-point-1.jsonl.gz" {
				t.Fatalf("left %q, want the files of run 8 alone", left)
			}
		})
	}
}

// A file that cannot be removed does not keep the others; without an
// artifact directory or a sync the run alone goes.
func TestDeleteIgnoresWhatItCannotRemove(t *testing.T) {
	f := newRunsFake("done", "node-1")
	dir := runFiles(t, f)
	stuck := filepath.Join(dir, "run-7-point-1.jsonl.gz")
	// A directory with a file in it cannot be removed.
	if err := errors.Join(os.Remove(stuck), os.Mkdir(stuck, 0o700), os.WriteFile(filepath.Join(stuck, "file"), nil, 0o600)); err != nil {
		t.Fatal(err)
	}
	if err := NewDeleter(f, dir, f).Delete(runRequest(t), 7); err != nil {
		t.Fatal(err)
	}
	f.wantCalls(t, "read", "points", "delete", "sync node-1")
	if _, err := os.Stat(filepath.Join(dir, "run-7-point-2.jsonl.gz")); !os.IsNotExist(err) {
		t.Fatalf("the other detail is still there: %v", err)
	}

	f = newRunsFake("done", "node-1")
	dir = runFiles(t, f)
	before := names(t, dir)
	t.Chdir(dir) // an empty directory is not the working one
	if err := NewDeleter(f, "", nil).Delete(runRequest(t), 7); err != nil {
		t.Fatal(err)
	}
	f.wantCalls(t, "read", "points", "delete")
	if after := names(t, dir); after != before {
		t.Fatalf("left %q, want %q", after, before)
	}
}

// A delete that is refused or fails removes no file and tells no node. Only
// a run missing at the first read is not found: one gone by the delete is
// the server's own failure.
func TestDeleteRefusals(t *testing.T) {
	tried := []string{"read", "points", "delete"}
	for _, tc := range []struct {
		name  string
		id    uint
		edit  func(*runsFake)
		kind  Kind
		cause error
		calls []string
	}{
		{"missing", 99, func(*runsFake) {}, KindNotFound, store.ErrNotFound, []string{"read"}},
		{"unreadable", 7, func(f *runsFake) { f.readErr = errDisk }, KindInternal, errDisk, []string{"read"}},
		{"unreadable points", 7, func(f *runsFake) { f.pointsErr = errDisk }, KindInternal, errDisk, []string{"read", "points"}},
		{"queued", 7, func(f *runsFake) { f.run.State = "queued" }, KindConflict, store.ErrBenchmarkActive, tried},
		{"running", 7, func(f *runsFake) { f.run.State = "running" }, KindConflict, store.ErrBenchmarkActive, tried},
		{"failed delete", 7, func(f *runsFake) { f.writeErr = errDisk }, KindInternal, errDisk, tried},
		{"deleted meanwhile", 7, func(f *runsFake) { f.writeErr = store.ErrNotFound }, KindInternal, store.ErrNotFound, tried},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newRunsFake("done", "node-1")
			dir := runFiles(t, f)
			before := names(t, dir)
			tc.edit(f)
			wantKind(t, NewDeleter(f, dir, f).Delete(runRequest(t), tc.id), tc.kind, tc.cause)
			f.wantCalls(t, tc.calls...)
			if after := names(t, dir); f.gone || after != before {
				t.Fatalf("a refused delete left %q (gone %v), want %q", after, f.gone, before)
			}
		})
	}
}
