package app

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/benchexec"
)

// GWKS-719: the sink commits the published name alone, not a path in its own
// data directory, and finds it, and a reference an older member wrote with
// its own data directory, by name in this member's directory (ADR 0118
// decisions 12 and 13).
//
//	go test -run '^TestDetailSinkReferencesThePublishedName$' ./internal/server/app/
func TestDetailSinkReferencesThePublishedName(t *testing.T) {
	f := newDetailFixture(t, 20)
	root := t.TempDir()
	chunks := f.agentChunks(t, 400)
	f.send(f.sink(t, root), chunks...)
	point := f.point(t)
	if filepath.Base(point.DetailPath) != point.DetailPath || !benchexec.IsPublishedDetailName(point.DetailPath) {
		t.Fatalf("detail reference %q, want the published name alone", point.DetailPath)
	}
	if records, truncated := readDetail(t, filepath.Join(root, point.DetailPath)); records != 400 || truncated {
		t.Fatalf("records=%d truncated=%v", records, truncated)
	}

	// Another member, with its own data directory, already has the point's
	// detail once replication brings the name there.
	other := t.TempDir()
	body, err := os.ReadFile(filepath.Join(root, point.DetailPath))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(other, point.DetailPath), body, 0o600); err != nil {
		t.Fatal(err)
	}
	if !f.sink(t, other).pointHasDetail(f.run.ID, 1) {
		t.Fatal("another member does not take the published name as the point's detail")
	}

	// An older member's fixed name, with that member's data directory, is the
	// point's detail on this member when the whole stream is here under the
	// name.
	fixed := fmt.Sprintf("run-%d-point-1.jsonl.gz", f.run.ID)
	if err := os.WriteFile(filepath.Join(other, fixed), body, 0o600); err != nil {
		t.Fatal(err)
	}
	f.setDetail(t, filepath.Join(t.TempDir(), "older-member", "benchmark-artifacts", fixed))
	if !f.sink(t, other).pointHasDetail(f.run.ID, 1) {
		t.Fatal("a whole stream under an older member's fixed name is not taken as the point's detail")
	}
	// Under that name here only a fragment: no detail.
	if err := os.WriteFile(filepath.Join(other, fixed), body[:len(body)/2], 0o600); err != nil {
		t.Fatal(err)
	}
	if f.sink(t, other).pointHasDetail(f.run.ID, 1) {
		t.Fatal("a fragment under an older member's fixed name is taken as the point's detail")
	}
}

func (f detailFixture) setDetail(t *testing.T, reference string) {
	t.Helper()
	if err := f.store.SetBenchmarkPointDetail(f.run.TenantID, f.run.ID, 1, reference); err != nil {
		t.Fatal(err)
	}
}
