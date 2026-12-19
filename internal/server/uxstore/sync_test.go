package uxstore

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/uxrecord"
)

func TestIncrementalSyncActiveBucketRefreshIdempotencyAndDrop(t *testing.T) {
	ctx := context.Background()
	day1 := time.Date(2026, 12, 18, 10, 1, 0, 0, time.UTC)
	day2 := time.Date(2026, 12, 19, 10, 1, 0, 0, time.UTC)

	src, err := Open(filepath.Join(t.TempDir(), "src-ux.db"), Options{Now: func() time.Time { return day2 }})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = src.Close() }()
	if err := src.RaiseTenancy(2); err != nil {
		t.Fatal(err)
	}

	dst, err := OpenReplica(filepath.Join(t.TempDir(), "dst-ux.db"), Options{Now: func() time.Time { return day2 }})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = dst.Close() }()

	var autoVacuum int
	if err := dst.writer.QueryRow(`PRAGMA auto_vacuum`).Scan(&autoVacuum); err != nil {
		t.Fatal(err)
	}
	if autoVacuum != 2 {
		t.Fatalf("replica auto_vacuum = %d, want 2 (INCREMENTAL)", autoVacuum)
	}

	// Write day1 + 2 requests in day2's active 5-minute bucket.
	src.Observe(uxrecord.Request{ID: "r1", DeploymentID: 5, ReceivedMS: day1.UnixMilli(), Status: 200, EndMS: 120, Usage: true, PromptTokens: 10, CompletionTokens: 20, Weight: 1})
	src.Observe(uxrecord.Request{ID: "r2", DeploymentID: 5, ReceivedMS: day2.UnixMilli(), Status: 200, EndMS: 100, Usage: true, PromptTokens: 15, CompletionTokens: 25, Weight: 1})
	src.Observe(uxrecord.Request{ID: "r3", DeploymentID: 5, ReceivedMS: day2.UnixMilli() + 1000, Status: 200, EndMS: 150, Usage: true, PromptTokens: 20, CompletionTokens: 30, Weight: 1})
	if err := src.Sync(); err != nil {
		t.Fatal(err)
	}

	// First sync.
	cur, err := dst.SyncCursors(ctx)
	if err != nil {
		t.Fatal(err)
	}
	b1, err := src.ExportAfter(ctx, cur, 100)
	if err != nil {
		t.Fatal(err)
	}
	if err := dst.ApplySyncBatch(ctx, b1); err != nil {
		t.Fatal(err)
	}
	// Replay b1 idempotently — counts must NOT double!
	if err := dst.ApplySyncBatch(ctx, b1); err != nil {
		t.Fatal(err)
	}
	cov, err := dst.Coverage(ctx, 5, 0, day2.UnixMilli()+60_000)
	if err != nil || cov.Total != 3 {
		t.Fatalf("dst Coverage after replay = %+v, %v; want Total=3", cov, err)
	}
	tenancy, err := dst.Tenancy()
	if err != nil || tenancy != 2 {
		t.Fatalf("dst Tenancy = %d, %v; want 2", tenancy, err)
	}

	// Idle export produces 0 days.
	cur, _ = dst.SyncCursors(ctx)
	idle, err := src.ExportAfter(ctx, cur, 100)
	if err != nil || len(idle.Days) != 0 {
		t.Fatalf("idle ExportAfter = %+v, %v; want 0 days", idle, err)
	}

	// Add 2 more requests into the SAME active 5-minute bucket on day2.
	src.Observe(uxrecord.Request{ID: "r4", DeploymentID: 5, ReceivedMS: day2.UnixMilli() + 2000, Status: 200, EndMS: 110, Usage: true, PromptTokens: 10, CompletionTokens: 10, Weight: 1})
	src.Observe(uxrecord.Request{ID: "r5", DeploymentID: 5, ReceivedMS: day2.UnixMilli() + 3000, Status: 200, EndMS: 130, Usage: true, PromptTokens: 10, CompletionTokens: 10, Weight: 1})
	if err := src.Sync(); err != nil {
		t.Fatal(err)
	}

	b2, err := src.ExportAfter(ctx, cur, 100)
	if err != nil {
		t.Fatal(err)
	}
	if err := dst.ApplySyncBatch(ctx, b2); err != nil {
		t.Fatal(err)
	}
	cov, err = dst.Coverage(ctx, 5, 0, day2.UnixMilli()+60_000)
	if err != nil || cov.Total != 5 {
		t.Fatalf("dst Coverage after active bucket refresh = %+v, %v; want Total=5", cov, err)
	}
	page, _, err := dst.RequestPage(ctx, RequestQuery{DeploymentID: 5, Limit: 10})
	if err != nil || len(page) != 5 {
		t.Fatalf("dst RequestPage = %d rows, %v; want 5", len(page), err)
	}

	// DropOldestDay drops day1 cleanly.
	droppedDay, empty, err := dst.DropOldestDay()
	if err != nil || droppedDay != "20261218" || empty {
		t.Fatalf("DropOldestDay = droppedDay=%q empty=%v err=%v", droppedDay, empty, err)
	}
	if err := dst.IncrementalVacuum(0); err != nil {
		t.Fatal(err)
	}
	cov, err = dst.Coverage(ctx, 5, 0, day2.UnixMilli()+60_000)
	if err != nil || cov.Total != 4 {
		t.Fatalf("dst Coverage after DropOldestDay = %+v, %v; want Total=4 (day2 only)", cov, err)
	}
}

func TestApplySyncBatchRejectsInvalidDay(t *testing.T) {
	ctx := context.Background()
	dst, err := OpenReplica(filepath.Join(t.TempDir(), "dst-ux.db"), Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = dst.Close() }()

	for _, badDay := range []string{
		"",
		"2026121",
		"2026-12-19",
		"20261399",
		"20261219; DROP TABLE sqlite_master; --",
		"20261219_evil",
	} {
		err := dst.ApplySyncBatch(ctx, SyncBatch{
			Days: []SyncDayBatch{{Day: badDay}},
		})
		if !errors.Is(err, ErrInvalidSyncBatch) {
			t.Fatalf("ApplySyncBatch(day=%q) = %v, want ErrInvalidSyncBatch", badDay, err)
		}
	}
}

func TestExportAfterResyncsLateFinishingRequestInOlderBucket(t *testing.T) {
	ctx := context.Background()
	tOld := time.Date(2026, 12, 19, 10, 1, 0, 0, time.UTC)
	tNew := time.Date(2026, 12, 19, 10, 21, 0, 0, time.UTC) // >10m later (2 buckets ahead)

	src, err := Open(filepath.Join(t.TempDir(), "src-ux.db"), Options{Now: func() time.Time { return tNew }})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = src.Close() }()
	dst, err := OpenReplica(filepath.Join(t.TempDir(), "dst-ux.db"), Options{Now: func() time.Time { return tNew }})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = dst.Close() }()

	// Initial traffic in 10:00 and 10:20 buckets.
	src.Observe(uxrecord.Request{ID: "r-old-1", DeploymentID: 9, ReceivedMS: tOld.UnixMilli(), Status: 200, EndMS: 50, Weight: 1})
	src.Observe(uxrecord.Request{ID: "r-new-1", DeploymentID: 9, ReceivedMS: tNew.UnixMilli(), Status: 200, EndMS: 50, Weight: 1})
	if err := src.Sync(); err != nil {
		t.Fatal(err)
	}

	cur, err := dst.SyncCursors(ctx)
	if err != nil {
		t.Fatal(err)
	}
	b1, err := src.ExportAfter(ctx, cur, 100)
	if err != nil {
		t.Fatal(err)
	}
	if err := dst.ApplySyncBatch(ctx, b1); err != nil {
		t.Fatal(err)
	}

	// Late-finishing request arrives >10m old (in the 10:00 bucket, strictly before cur.BucketMS - 5m).
	src.Observe(uxrecord.Request{ID: "r-old-late", DeploymentID: 9, ReceivedMS: tOld.UnixMilli() + 5000, Status: 200, EndMS: 700_000, Weight: 1})
	if err := src.Sync(); err != nil {
		t.Fatal(err)
	}

	cur, err = dst.SyncCursors(ctx)
	if err != nil {
		t.Fatal(err)
	}
	b2, err := src.ExportAfter(ctx, cur, 100)
	if err != nil {
		t.Fatal(err)
	}
	if err := dst.ApplySyncBatch(ctx, b2); err != nil {
		t.Fatal(err)
	}

	cov, err := dst.Coverage(ctx, 9, tOld.UnixMilli()-60_000, tNew.UnixMilli()+60_000)
	if err != nil || cov.Total != 3 {
		t.Fatalf("dst Coverage after late-finishing older bucket = %+v, %v; want Total=3", cov, err)
	}
	// Subsequent idle export must be empty again.
	cur, _ = dst.SyncCursors(ctx)
	bIdle, err := src.ExportAfter(ctx, cur, 100)
	if err != nil || len(bIdle.Days) != 0 {
		t.Fatalf("idle ExportAfter = %+v, %v; want 0 days", bIdle, err)
	}
}
