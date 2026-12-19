package obsreplica

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/logstore"
	"gpuworks.ai/gpuworks/internal/server/tsdb"
	"gpuworks.ai/gpuworks/internal/server/uxrecord"
	"gpuworks.ai/gpuworks/internal/server/uxstore"
)

func TestPoolReadRetainAndGarbageCollect(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	originDir := OriginDir(dataDir, 2)
	if err := os.MkdirAll(originDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := MarkRestored(originDir, 99, 2); err != nil {
		t.Fatal(err)
	}

	oldTime := time.Now().UTC().Add(-10 * 24 * time.Hour)
	oldMS := oldTime.UnixMilli()

	// Seed metrics.db
	mStore, err := tsdb.OpenSQLite(filepath.Join(originDir, "metrics.db"))
	if err != nil {
		t.Fatal(err)
	}
	if err := mStore.WriteBatch([]tsdb.Sample{{
		Metric: "gpuworks_gpu_utilization",
		Labels: map[string]string{"node": "n2", "gpu": "0"},
		Value:  42,
		TimeMS: oldMS,
	}}); err != nil {
		t.Fatal(err)
	}
	_ = mStore.Close()

	// Seed logs.db
	lStore, err := logstore.OpenSQLite(filepath.Join(originDir, "logs.db"))
	if err != nil {
		t.Fatal(err)
	}
	if err := lStore.Append([]logstore.Entry{{
		Instance: "inst-2",
		Node:     "n2",
		Level:    logstore.LevelInfo,
		Source:   logstore.SourceInstance,
		TimeMS:   oldMS,
		Line:     "hello from member 2",
	}}); err != nil {
		t.Fatal(err)
	}
	_ = lStore.Close()

	// Seed ux.db
	uStore, err := uxstore.Open(filepath.Join(originDir, "ux.db"), uxstore.Options{Now: func() time.Time { return oldTime }})
	if err != nil {
		t.Fatal(err)
	}
	uStore.Observe(uxrecord.Request{
		ID:           "req-2",
		DeploymentID: 19,
		ReceivedMS:   oldMS,
		Status:       200,
		EndMS:        100,
		Weight:       1,
	})
	if err := uStore.Sync(); err != nil {
		t.Fatal(err)
	}
	_ = uStore.Close()

	pool := NewPool(dataDir)
	defer func() { _ = pool.Close() }()

	if origins := pool.OriginsFor(StoreMetrics); len(origins) != 1 || origins[0].ID != 2 || !origins[0].Restored {
		t.Fatalf("OriginsFor(metrics) = %+v", origins)
	}
	uxFiles, err := pool.UXFiles()
	if err != nil || len(uxFiles) != 1 || uxFiles[0].Name != "obs-replicas/2/ux.db" {
		t.Fatalf("UXFiles() = %+v, %v", uxFiles, err)
	}
	ids, err := uxFiles[0].NamedIDs(ctx)
	if err != nil || ids.Deployment != 19 {
		t.Fatalf("replica NamedIDs = %+v, %v", ids, err)
	}

	// Verify reads before retention.
	var sampleCount int
	found, err := pool.WithMetrics(2, func(st tsdb.Store) error {
		series, err := st.QueryRange("gpuworks_gpu_utilization", nil, oldMS-1000, oldMS+1000, 1000)
		if err != nil {
			return err
		}
		sampleCount = len(series)
		return nil
	})
	if err != nil || !found || sampleCount != 1 {
		t.Fatalf("WithMetrics = found=%v count=%d err=%v", found, sampleCount, err)
	}

	// Retain with cutoffs newer than oldTime -> all 3 DBs become empty and origin dir is GC'd.
	now := time.Now().UTC()
	if err := pool.Retain(ctx, RetentionPolicy{
		MetricsCutoffMS: now.Add(-24 * time.Hour).UnixMilli(),
		LogsCutoffMS:    now.Add(-24 * time.Hour).UnixMilli(),
		RequestMaxAge:   24 * time.Hour,
		RequestMaxBytes: 1 << 30,
	}); err != nil {
		t.Fatal(err)
	}

	if _, err := os.Stat(originDir); !os.IsNotExist(err) {
		t.Fatalf("expired origin dir %s still exists: %v", originDir, err)
	}
	if origins := pool.OriginsFor(StoreMetrics); len(origins) != 0 {
		t.Fatalf("OriginsFor after retain = %+v, want empty", origins)
	}
}

func TestPoolConcurrentAccessAndCloseDoesNotLeakOrRace(t *testing.T) {
	dataDir := t.TempDir()
	originDir := OriginDir(dataDir, 7)
	if err := os.MkdirAll(originDir, 0o700); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()

	m, err := tsdb.OpenSQLite(filepath.Join(originDir, "metrics.db"))
	if err != nil {
		t.Fatal(err)
	}
	_ = m.Close()
	l, err := logstore.OpenSQLite(filepath.Join(originDir, "logs.db"))
	if err != nil {
		t.Fatal(err)
	}
	_ = l.Close()
	u, err := uxstore.Open(filepath.Join(originDir, "ux.db"), uxstore.Options{Now: func() time.Time { return now }})
	if err != nil {
		t.Fatal(err)
	}
	_ = u.Close()

	// Exercise repeated races between lazy open/reads and Close().
	for range 10 {
		pool := NewPool(dataDir)
		var wg sync.WaitGroup
		start := make(chan struct{})
		for range 4 {
			wg.Add(3)
			go func() {
				defer wg.Done()
				<-start
				_, _ = pool.WithMetrics(7, func(st tsdb.Store) error {
					_, err := st.QueryRange("m", nil, 0, 1000, 1000)
					return err
				})
			}()
			go func() {
				defer wg.Done()
				<-start
				_, _ = pool.WithLogs(7, func(st logstore.Store) error {
					_, err := st.Search(logstore.Filter{Limit: 1})
					return err
				})
			}()
			go func() {
				defer wg.Done()
				<-start
				_, _ = pool.WithRequests(7, func(st *uxstore.Store) error {
					_, _, err := st.EarliestDayMS()
					return err
				})
			}()
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			_ = pool.Close()
		}()
		close(start)
		wg.Wait()

		// After Close, every With* returns found=false, err=nil without reopening.
		if found, err := pool.WithMetrics(7, func(tsdb.Store) error { return nil }); found || err != nil {
			t.Fatalf("WithMetrics after Close = found=%v err=%v", found, err)
		}
		if found, err := pool.WithLogs(7, func(logstore.Store) error { return nil }); found || err != nil {
			t.Fatalf("WithLogs after Close = found=%v err=%v", found, err)
		}
		if found, err := pool.WithRequests(7, func(*uxstore.Store) error { return nil }); found || err != nil {
			t.Fatalf("WithRequests after Close = found=%v err=%v", found, err)
		}
	}
}
