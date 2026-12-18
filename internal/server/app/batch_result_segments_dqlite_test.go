//go:build linux && dqlite

package app

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/batch"
	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/materialsync"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// ADR 0120 decisions 1.4 & 1.6: running batches' replicated partial-result
// segments enter the wanted set as batch-file material (batch-files/seg-<sha>)
// so holders serve them and cleanup keeps them; finishing the batch clears its
// segments so they leave the wanted set and are swept, and a row with an
// invalid digest is reported as a row fault without closing the member.
func TestBatchResultSegmentsInWantedSetAndSweep(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	st, err := store.Open(filepath.Join(root, "gpuworks.db"), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	now := time.Now().UTC().Truncate(time.Second)
	segA := store.BatchResultSegment{SHA256: strings.Repeat("a", 64), Bytes: 120}
	segB := store.BatchResultSegment{SHA256: strings.Repeat("b", 64), Bytes: 240}
	b := &store.Batch{
		ID: "batch_000000000000000000000010", Endpoint: "/v1/chat/completions",
		InputFileID: "file-000000000000000000000010", CompletionWindow: "24h",
		Status: store.BatchInProgress, Total: 4, CreatedAt: now, ExpiresAt: now.Add(24 * time.Hour),
	}
	if err := st.InTenant(store.DefaultTenantID).CreateBatch(b, nil); err != nil {
		t.Fatal(err)
	}
	if err := st.AppendBatchResultSegment(ctx, b.ID, segA, 0); err != nil {
		t.Fatal(err)
	}
	if err := st.AppendBatchResultSegment(ctx, b.ID, segB, 1); err != nil {
		t.Fatal(err)
	}
	// A corrupt segment row produces a MaterialRowFault, not an error.
	bad := &store.Batch{
		ID: "batch_000000000000000000000011", Endpoint: "/v1/chat/completions",
		InputFileID: "file-000000000000000000000010", CompletionWindow: "24h",
		Status: store.BatchInProgress, Total: 1,
		CreatedAt: now, ExpiresAt: now.Add(24 * time.Hour),
	}
	if err := st.InTenant(store.DefaultTenantID).CreateBatch(bad, nil); err != nil {
		t.Fatal(err)
	}
	if err := st.DB().Create(&store.BatchResultSegment{BatchID: bad.ID, Seq: 0, SHA256: "not-a-digest", Bytes: 10}).Error; err != nil {
		t.Fatal(err)
	}

	derive := func() materialWanted {
		t.Helper()
		var w materialWanted
		if err := st.WithMaterialReadTx(ctx, func(tx *store.MaterialReadTx) error {
			var err error
			w, err = materialWantedAt(ctx, tx)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		return w
	}

	w := derive()
	wantItems := []materialsync.Item{
		{Class: MaterialBatchFile, Key: segA.SHA256, Path: "batch-files/" + batch.SegmentFileName(segA.SHA256), Bytes: segA.Bytes},
		{Class: MaterialBatchFile, Key: segB.SHA256, Path: "batch-files/" + batch.SegmentFileName(segB.SHA256), Bytes: segB.Bytes},
	}
	if !slices.Equal(w.Items, wantItems) {
		t.Fatalf("wanted items = %+v, want %+v", w.Items, wantItems)
	}
	if len(w.Faults) != 1 || w.Faults[0].Class != MaterialBatchFile {
		t.Fatalf("faults = %+v, want 1 batch-file fault for invalid segment row", w.Faults)
	}

	// Materialize segA and an unreferenced segment segC on disk, plus an
	// ordinary batch file (which must never be swept by materialSweep).
	batchDir := filepath.Join(root, batchFileDirectory)
	if err := os.MkdirAll(batchDir, 0o750); err != nil {
		t.Fatal(err)
	}
	oldTime := time.Now().Add(-time.Hour)
	writeOld := func(name string) string {
		p := filepath.Join(batchDir, name)
		if err := os.WriteFile(p, []byte("bytes"), 0o600); err != nil {
			t.Fatal(err)
		}
		_ = os.Chtimes(p, oldTime, oldTime)
		return p
	}
	segAPath := writeOld(batch.SegmentFileName(segA.SHA256))
	segCPath := writeOld(batch.SegmentFileName(strings.Repeat("c", 64)))
	filePath := writeOld("file-000000000000000000000010")

	a := &App{cfg: Config{DataDir: root}, store: st}
	a.completeMaterialsLogged(ctx, nil, completionSelf)
	a.completeMaterialsLogged(ctx, nil, completionSelf)

	// Unreferenced segC is swept; referenced segA and committed file-* stay.
	if _, err := os.Lstat(segCPath); !os.IsNotExist(err) {
		t.Fatalf("unreferenced segment file %s was not swept: %v", segCPath, err)
	}
	for _, keep := range []string{segAPath, filePath} {
		if _, err := os.Lstat(keep); err != nil {
			t.Fatalf("%s was unexpectedly removed: %v", keep, err)
		}
	}

	// Finish the batch: segA leaves the wanted set and is swept after two
	// derivations.
	if err := st.FinishBatch(b.ID, store.BatchFinish{
		Status: store.BatchCompleted, At: now.Add(time.Minute), Completed: 4,
	}); err != nil {
		t.Fatal(err)
	}
	if after := derive(); len(after.Items) != 0 {
		t.Fatalf("wanted items after finish = %+v, want empty", after.Items)
	}
	a.completeMaterialsLogged(context.Background(), nil, completionSelf)
	a.completeMaterialsLogged(context.Background(), nil, completionSelf)
	if _, err := os.Lstat(segAPath); !os.IsNotExist(err) {
		t.Fatalf("segment %s survived two derivations after batch finished: %v", segAPath, err)
	}
}
