package tsdb

import (
	"context"
	"path/filepath"
	"testing"
)

func TestIncrementalSyncCursorIdempotencyAndVacuum(t *testing.T) {
	ctx := context.Background()
	srcPath := filepath.Join(t.TempDir(), "src-metrics.db")
	dstPath := filepath.Join(t.TempDir(), "dst-metrics.db")

	src, err := OpenSQLite(srcPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = src.Close() }()

	dst, err := OpenSQLiteReplica(dstPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = dst.Close() }()

	// Verify incremental auto_vacuum is active on newly created replica DB.
	var autoVacuum int
	if err := dst.(*sqliteStore).db.QueryRow(`PRAGMA auto_vacuum`).Scan(&autoVacuum); err != nil {
		t.Fatal(err)
	}
	if autoVacuum != 2 {
		t.Fatalf("replica auto_vacuum = %d, want 2 (INCREMENTAL)", autoVacuum)
	}

	samples := []Sample{
		{Metric: "gpu_util", Labels: map[string]string{"node": "n1", "gpu": "0"}, Value: 10, TimeMS: 1000},
		{Metric: "gpu_util", Labels: map[string]string{"node": "n1", "gpu": "0"}, Value: 20, TimeMS: 2000},
		{Metric: "gpu_util", Labels: map[string]string{"node": "n1", "gpu": "1"}, Value: 30, TimeMS: 3000},
		{Metric: "gpu_temp", Labels: map[string]string{"node": "n2", "gpu": "0"}, Value: 65, TimeMS: 4000},
	}
	if err := src.WriteBatch(samples); err != nil {
		t.Fatal(err)
	}

	// Paginated export with limit=2.
	b1, err := ExportAfter(ctx, src, 0, 2)
	if err != nil {
		t.Fatal(err)
	}
	if len(b1.Samples) != 2 || !b1.HasMore || b1.LastRowID != 2 {
		t.Fatalf("batch1 = len=%d hasMore=%v lastRowID=%d", len(b1.Samples), b1.HasMore, b1.LastRowID)
	}
	if err := ApplySyncBatch(ctx, dst, b1); err != nil {
		t.Fatal(err)
	}
	// Replay b1 idempotently.
	if err := ApplySyncBatch(ctx, dst, b1); err != nil {
		t.Fatal(err)
	}
	cur, err := SyncCursor(dst)
	if err != nil || cur != b1.LastRowID {
		t.Fatalf("SyncCursor after b1 = %d, %v; want %d", cur, err, b1.LastRowID)
	}

	// Resume from receiver's derived cursor.
	b2, err := ExportAfter(ctx, src, cur, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(b2.Samples) != 2 || b2.HasMore {
		t.Fatalf("batch2 = len=%d hasMore=%v", len(b2.Samples), b2.HasMore)
	}
	if err := ApplySyncBatch(ctx, dst, b2); err != nil {
		t.Fatal(err)
	}

	wm, err := WatermarkMS(dst)
	if err != nil || wm != 4000 {
		t.Fatalf("WatermarkMS = %d, %v; want 4000", wm, err)
	}
	series, err := dst.QueryRange("gpu_util", map[string]string{"node": "n1"}, 0, 5000, 1000)
	if err != nil || len(series) != 2 {
		t.Fatalf("dst QueryRange = %+v, %v; want 2 series", series, err)
	}

	// Empty export when caught up.
	cur, _ = SyncCursor(dst)
	b3, err := ExportAfter(ctx, src, cur, 10)
	if err != nil || len(b3.Samples) != 0 || b3.HasMore {
		t.Fatalf("caught-up export = %+v, %v", b3, err)
	}

	// Retain + IncrementalVacuum works cleanly.
	if err := dst.Retain(ctx, 2500); err != nil {
		t.Fatal(err)
	}
	if err := IncrementalVacuum(ctx, dst, 0); err != nil {
		t.Fatal(err)
	}
	earliest, latest, ok, err := EarliestAndLatestMS(dst)
	if err != nil || !ok || earliest != 3000 || latest != 4000 {
		t.Fatalf("EarliestAndLatestMS = (%d, %d, %v, %v), want (3000, 4000, true, nil)", earliest, latest, ok, err)
	}
}
