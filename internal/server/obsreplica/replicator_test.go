package obsreplica

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/logstore"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/rollup"
	"gpuworks.ai/gpuworks/internal/server/statsdb"
	"gpuworks.ai/gpuworks/internal/server/tsdb"
	"gpuworks.ai/gpuworks/internal/server/uxrecord"
	"gpuworks.ai/gpuworks/internal/server/uxstore"
)

func TestRingTargetsAndPredecessor(t *testing.T) {
	// n <= 1: zero replication.
	if got := RingTargets(nil, 1); got != nil {
		t.Fatalf("RingTargets(nil, 1) = %v, want nil", got)
	}
	if got := RingTargets([]uint64{1}, 1); got != nil {
		t.Fatalf("RingTargets([1], 1) = %v, want nil", got)
	}
	if got := PrimaryBuddy([]uint64{1}, 1); got != 0 {
		t.Fatalf("PrimaryBuddy([1], 1) = %d, want 0", got)
	}

	// n = 3 (unsorted + duplicate + zero): ring 1->2, 2->3, 3->1.
	members := []uint64{3, 0, 1, 2, 2}
	wantTargets := map[uint64][]uint64{
		1: {2, 3},
		2: {3, 1},
		3: {1, 2},
	}
	wantPred := map[uint64]uint64{
		1: 3,
		2: 1,
		3: 2,
	}
	for id, want := range wantTargets {
		if got := RingTargets(members, id); !slices.Equal(got, want) {
			t.Fatalf("RingTargets(%v, %d) = %v, want %v", members, id, got, want)
		}
		if got := PrimaryBuddy(members, id); got != want[0] {
			t.Fatalf("PrimaryBuddy(%v, %d) = %d, want %d", members, id, got, want[0])
		}
		if got := Predecessor(members, id); got != wantPred[id] {
			t.Fatalf("Predecessor(%v, %d) = %d, want %d", members, id, got, wantPred[id])
		}
	}

	// n = 2: 10->20, 20->10.
	if got := RingTargets([]uint64{20, 10}, 10); !slices.Equal(got, []uint64{20}) {
		t.Fatalf("n=2 targets for 10 = %v, want [20]", got)
	}
	if got := RingTargets([]uint64{20, 10}, 20); !slices.Equal(got, []uint64{10}) {
		t.Fatalf("n=2 targets for 20 = %v, want [10]", got)
	}
}

func TestReplicatorIncrementalCatchUpCursorResumeAndStats(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	nowMS := now.UnixMilli()

	// Member 2 (sender) stores.
	m2Dir := t.TempDir()
	m2Metrics, err := tsdb.OpenSQLite(filepath.Join(m2Dir, "metrics.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = m2Metrics.Close() }()
	m2Logs, err := logstore.OpenSQLite(filepath.Join(m2Dir, "logs.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = m2Logs.Close() }()
	m2UX, err := uxstore.Open(filepath.Join(m2Dir, "ux.db"), uxstore.Options{Now: func() time.Time { return now }})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = m2UX.Close() }()
	m2Stats, err := statsdb.Open(filepath.Join(m2Dir, "stats.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = m2Stats.Close() }()

	// Member 3 (buddy receiver) stores.
	m3Dir := t.TempDir()
	m3Pool := NewPool(m3Dir)
	defer func() { _ = m3Pool.Close() }()
	m3Stats, err := statsdb.Open(filepath.Join(m3Dir, "stats.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = m3Stats.Close() }()

	h1 := now.Truncate(time.Hour).Add(-time.Hour).UnixMilli()
	day := rollup.DayOf(time.UnixMilli(h1), time.UTC)
	if err := m3Stats.AddGPUTime(ctx, map[rollup.GPUTimeKey]rollup.GPUTime{
		{HourMS: h1, DeploymentID: 77, GPUModel: "H100"}: {GPUSeconds: 600, WholeGPUSeconds: 600, InstanceSeconds: 1200, MaxInstances: 2},
	}, nil); err != nil {
		t.Fatal(err)
	}
	if err := m3Stats.RollupDay(ctx, day, time.UTC); err != nil {
		t.Fatal(err)
	}

	// Wire member 3 receiver over httptest.
	m3Guard := NewGuard(GuardConfig{
		Pool:             m3Pool,
		ReserveFreeBytes: 1 << 20,
		MaxReplicaBytes:  256 << 20,
	})
	m3Receiver := NewReceiver(func() uint64 { return 3 }, m3Dir, m3Pool, m3Guard, nil)

	var postCount int
	var mu sync.Mutex
	sendFn := func(callCtx context.Context, peerID uint64, method, path string, body []byte, contentEncoding string) (int, []byte, error) {
		if peerID != 3 {
			if method == http.MethodGet && path == StatsSyncPath {
				return http.StatusNotFound, nil, nil
			}
			return 0, nil, errors.New("unreachable peer")
		}
		if method == http.MethodPost {
			mu.Lock()
			postCount++
			mu.Unlock()
		}
		req := httptest.NewRequest(method, "https://peer-3"+path, bytes.NewReader(body)).WithContext(callCtx)
		if contentEncoding != "" {
			req.Header.Set("Content-Encoding", contentEncoding)
		}
		rec := httptest.NewRecorder()
		m3Receiver.ServeHTTP(rec, req)
		resp := rec.Result()
		defer func() { _ = resp.Body.Close() }()
		out, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, out, nil
	}

	// Seed member 2 data.
	if err := m2Metrics.WriteBatch([]tsdb.Sample{
		{Metric: "gpu_util", Labels: map[string]string{"node": "n2", "gpu": "0"}, Value: 88, TimeMS: nowMS},
	}); err != nil {
		t.Fatal(err)
	}
	if err := m2Logs.Append([]logstore.Entry{
		{Instance: "inst-2", Node: "n2", Level: logstore.LevelError, Source: logstore.SourceInstance, TimeMS: nowMS, Line: "m2-err-1"},
	}); err != nil {
		t.Fatal(err)
	}
	m2UX.Observe(uxrecord.Request{ID: "req-m2-1", DeploymentID: 42, ReceivedMS: nowMS, Status: 200, EndMS: 90, Usage: true, PromptTokens: 10, CompletionTokens: 20, Weight: 1})
	if err := m2UX.Sync(); err != nil {
		t.Fatal(err)
	}

	newRep := func() *Replicator {
		return NewReplicator(ReplicatorConfig{
			SelfID:  func() uint64 { return 2 },
			Members: func(context.Context) ([]uint64, error) { return []uint64{1, 2, 3}, nil },
			Metrics: m2Metrics,
			Logs:    m2Logs,
			UX:      m2UX,
			Stats:   m2Stats,
			Send:    sendFn,
		})
	}

	rep := newRep()
	if err := rep.SyncOnce(ctx); err != nil {
		t.Fatalf("SyncOnce #1: %v", err)
	}
	if st := rep.Status(); st.PrimaryBuddy != 3 || st.ActiveTarget != 3 {
		t.Fatalf("replicator status = %+v, want primary=3 active=3", st)
	}

	// Live replica MUST NOT have .restored marker!
	if IsRestoredOrigin(m3Dir, 2) {
		t.Fatalf("live replica origin 2 unexpectedly has .restored marker")
	}

	// Verify all 3 stores replicated cleanly into m3 obs-replicas/2/.
	inv := m3Pool.Inventory()
	if len(inv) != 3 {
		t.Fatalf("m3 Inventory = %+v, want 3 stores", inv)
	}

	// Restart replicator (empty in-memory cursor cache) -> must resume from
	// receiver's derived cursor and issue 0 POSTs when idle!
	mu.Lock()
	postsBeforeRestart := postCount
	mu.Unlock()

	repRestarted := newRep()
	if err := repRestarted.SyncOnce(ctx); err != nil {
		t.Fatalf("SyncOnce after restart: %v", err)
	}
	mu.Lock()
	postsAfterRestart := postCount
	mu.Unlock()
	if postsAfterRestart != postsBeforeRestart {
		t.Fatalf("restarted replicator sent %d redundant POSTs, want 0", postsAfterRestart-postsBeforeRestart)
	}

	// Tier 2 stats.db catch-up merges member 3's stats into member 2's stats.db.
	if err := repRestarted.SyncStatsOnce(ctx); err != nil {
		t.Fatalf("SyncStatsOnce: %v", err)
	}
	hourly, daily, err := m2Stats.RowCount(ctx, statsdb.KindGPUTime)
	if err != nil || hourly != 1 || daily != 1 {
		t.Fatalf("m2 stats RowCount after SyncStatsOnce = (%d, %d, %v), want (1, 1, nil)", hourly, daily, err)
	}
}

func TestReplicatorFailoverOn507AndOutage(t *testing.T) {
	ctx := context.Background()
	curTime := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)

	m2Metrics, err := tsdb.OpenSQLite(filepath.Join(t.TempDir(), "metrics.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = m2Metrics.Close() }()
	if err := m2Metrics.WriteBatch([]tsdb.Sample{
		{Metric: "gpu_util", Labels: map[string]string{"node": "n2"}, Value: 50, TimeMS: curTime.UnixMilli()},
	}); err != nil {
		t.Fatal(err)
	}

	peer1Pool := NewPool(t.TempDir())
	defer func() { _ = peer1Pool.Close() }()
	peer1Recv := NewReceiver(func() uint64 { return 1 }, peer1Pool.DataDir(), peer1Pool, nil, nil)

	peer3Pool := NewPool(t.TempDir())
	defer func() { _ = peer3Pool.Close() }()
	peer3Recv := NewReceiver(func() uint64 { return 3 }, peer3Pool.DataDir(), peer3Pool, nil, nil)

	peer3Mode := "507" // "507", "down", "ok"
	sendFn := func(callCtx context.Context, peerID uint64, method, path string, body []byte, ce string) (int, []byte, error) {
		if peerID == 3 {
			switch peer3Mode {
			case "507":
				raw, _ := json.Marshal(SyncErrorResponse{Code: messages.ErrorObservabilityReplicaStorageLow, Message: "low"})
				return http.StatusInsufficientStorage, raw, nil
			case "down":
				return 0, nil, errors.New("connection refused")
			}
		}
		var recv *Receiver
		if peerID == 1 {
			recv = peer1Recv
		} else {
			recv = peer3Recv
		}
		req := httptest.NewRequest(method, "https://peer"+path, bytes.NewReader(body)).WithContext(callCtx)
		if ce != "" {
			req.Header.Set("Content-Encoding", ce)
		}
		rec := httptest.NewRecorder()
		recv.ServeHTTP(rec, req)
		resp := rec.Result()
		defer func() { _ = resp.Body.Close() }()
		out, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, out, nil
	}

	rep := NewReplicator(ReplicatorConfig{
		SelfID:                  func() uint64 { return 2 },
		Members:                 func(context.Context) ([]uint64, error) { return []uint64{1, 2, 3}, nil },
		Metrics:                 m2Metrics,
		Send:                    sendFn,
		FailoverOutageThreshold: 2 * time.Minute,
		StorageLowCooldown:      time.Minute,
		Now:                     func() time.Time { return curTime },
	})

	// 1. Primary buddy (3) returns 507 -> immediate failover to peer 1 in same tick!
	if err := rep.SyncOnce(ctx); err != nil {
		t.Fatalf("SyncOnce on 507 failover: %v", err)
	}
	if st := rep.Status(); st.ActiveTarget != 1 {
		t.Fatalf("ActiveTarget after 507 = %d, want 1", st.ActiveTarget)
	}
	if cur, err := peer1Pool.MetricsCursor(2); err != nil || cur != 1 {
		t.Fatalf("peer 1 MetricsCursor(2) = %d, %v; want 1", cur, err)
	}

	// 2. Cooldown expires & peer 3 recovers to ok -> switches back to primary buddy 3!
	curTime = curTime.Add(2 * time.Minute)
	peer3Mode = "ok"
	if err := rep.SyncOnce(ctx); err != nil {
		t.Fatalf("SyncOnce after peer 3 recovery: %v", err)
	}
	if st := rep.Status(); st.ActiveTarget != 3 {
		t.Fatalf("ActiveTarget after recovery = %d, want 3", st.ActiveTarget)
	}

	// 3. Peer 3 goes down: stays on 3 while outage < 2m, fails over to 1 once outage >= 2m.
	if err := m2Metrics.WriteBatch([]tsdb.Sample{
		{Metric: "gpu_util", Labels: map[string]string{"node": "n2"}, Value: 75, TimeMS: curTime.UnixMilli() + 1000},
	}); err != nil {
		t.Fatal(err)
	}
	peer3Mode = "down"
	if err := rep.SyncOnce(ctx); err == nil {
		t.Fatalf("expected error while peer 3 down < 2m")
	}
	if st := rep.Status(); st.ActiveTarget != 3 {
		t.Fatalf("ActiveTarget prematurely failed over before 2m: %d", st.ActiveTarget)
	}
	curTime = curTime.Add(2*time.Minute + time.Second)
	if err := rep.SyncOnce(ctx); err != nil {
		t.Fatalf("SyncOnce after 2m outage failover: %v", err)
	}
	if st := rep.Status(); st.ActiveTarget != 1 {
		t.Fatalf("ActiveTarget after 2m outage = %d, want 1", st.ActiveTarget)
	}
	if cur, err := peer1Pool.MetricsCursor(2); err != nil || cur != 2 {
		t.Fatalf("peer 1 MetricsCursor(2) after failover = %d, %v; want 2", cur, err)
	}
}

func TestGuardHeadroomLowCriticalEvictionAndRecovery(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	pool := NewPool(dataDir)
	defer func() { _ = pool.Close() }()

	day1 := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC).UnixMilli()
	day2 := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC).UnixMilli()

	// Populate shadow logs, metrics, and ux for origin 2.
	if err := pool.ApplyLogsBatch(ctx, 2, logstore.SyncBatch{
		Days: []logstore.SyncDayBatch{
			{Day: "20261218", Entries: []logstore.Entry{{ID: 1, Instance: "i", Node: "n", Level: "info", Source: "instance", TimeMS: day1, Line: "old-log"}}},
			{Day: "20261219", Entries: []logstore.Entry{{ID: 1, Instance: "i", Node: "n", Level: "info", Source: "instance", TimeMS: day2, Line: "new-log"}}},
		},
	}); err != nil {
		t.Fatal(err)
	}
	if err := pool.ApplyMetricsBatch(ctx, 2, tsdb.SyncBatch{
		Series: []tsdb.SyncSeries{{Metric: "gpu_util", LabelsJSON: `{"node":"n"}`}},
		Samples: []tsdb.SyncSample{
			{RowID: 1, SeriesIdx: 0, TimeMS: day1, Value: 10},
			{RowID: 2, SeriesIdx: 0, TimeMS: day2, Value: 20},
		},
	}); err != nil {
		t.Fatal(err)
	}
	if err := pool.ApplyUXBatch(ctx, 2, uxstore.SyncBatch{
		Days: []uxstore.SyncDayBatch{{
			Day:  "20261219",
			Reqs: []uxstore.SyncReqRow{{Seq: 1, Req: uxrecord.Request{ID: "r1", DeploymentID: 1, ReceivedMS: day2, Status: 200, EndMS: 50, Weight: 1}}},
			Cnt:  []uxstore.SyncCntRow{{BucketMS: day2 - day2%(5*60*1000), DeploymentID: 1, Total: 1}},
		}},
	}); err != nil {
		t.Fatal(err)
	}

	const MiB = int64(1 << 20)
	var hrMu sync.Mutex
	curHR := HeadroomState{Level: HeadroomOK, AvailableBytes: 1024 * MiB, HasAvailable: true, RequiredBytes: 144 * MiB}
	guard := NewGuard(GuardConfig{
		Pool:             pool,
		ReserveFreeBytes: 256 * MiB,
		MaxReplicaBytes:  128 * MiB,
		Headroom: func() HeadroomState {
			hrMu.Lock()
			defer hrMu.Unlock()
			return curHR
		},
	})
	defer guard.Stop()
	recv := NewReceiver(func() uint64 { return 3 }, dataDir, pool, guard, nil)

	// 1. At ok: AdmitWrite succeeds.
	if err := guard.AdmitWrite(ctx, 1024); err != nil {
		t.Fatalf("AdmitWrite at ok: %v", err)
	}

	// 2. Transition to low: incoming sync paused (507 OBSERVABILITY_REPLICA_STORAGE_LOW)
	// and oldest logs are evicted asynchronously without blocking OnHeadroomLevel.
	hrMu.Lock()
	curHR = HeadroomState{Level: HeadroomLow, AvailableBytes: 100 * MiB, HasAvailable: true, RequiredBytes: 144 * MiB}
	hrMu.Unlock()
	guard.OnHeadroomLevel(ctx, curHR)
	if !guard.Snapshot().Paused {
		t.Fatalf("guard should be paused at low headroom")
	}
	if err := guard.WaitIdle(ctx); err != nil {
		t.Fatal(err)
	}

	rec := httptest.NewRecorder()
	recv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "https://peer/_member/obs-sync/2/metrics", nil))
	if rec.Code != http.StatusInsufficientStorage {
		t.Fatalf("GET obs-sync at low headroom = %d, want 507", rec.Code)
	}
	var errResp SyncErrorResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &errResp); err != nil || errResp.Code != messages.ErrorObservabilityReplicaStorageLow {
		t.Fatalf("507 body = %s, want code %s", rec.Body.String(), messages.ErrorObservabilityReplicaStorageLow)
	}

	// 3. Transition to critical: EmergencyShed clears obs-replicas/ on the async worker.
	hrMu.Lock()
	curHR = HeadroomState{Level: HeadroomCritical, AvailableBytes: 40 * MiB, HasAvailable: true, RequiredBytes: 144 * MiB}
	hrMu.Unlock()
	guard.OnHeadroomLevel(ctx, curHR)
	if err := guard.WaitIdle(ctx); err != nil {
		t.Fatal(err)
	}
	if usage := pool.DiskUsageBytes(); usage != 0 {
		t.Fatalf("obs-replicas disk usage after critical EmergencyShed = %d, want 0", usage)
	}
	if origins, _ := ListOrigins(dataDir); len(origins) != 0 {
		t.Fatalf("origins after EmergencyShed = %v, want empty", origins)
	}

	// 4. Recovery back to ok: incoming live sync resumes cleanly and recreates shadow DB!
	hrMu.Lock()
	curHR = HeadroomState{Level: HeadroomOK, AvailableBytes: 1024 * MiB, HasAvailable: true, RequiredBytes: 144 * MiB}
	hrMu.Unlock()
	guard.OnHeadroomLevel(ctx, curHR)
	if guard.Snapshot().Paused {
		t.Fatalf("guard still paused after recovery to ok")
	}

	raw, _ := json.Marshal(tsdb.SyncBatch{
		Series:  []tsdb.SyncSeries{{Metric: "gpu_util", LabelsJSON: `{"node":"n"}`}},
		Samples: []tsdb.SyncSample{{RowID: 5, SeriesIdx: 0, TimeMS: day2 + 1000, Value: 99}},
	})
	zbody, err := CompressZstd(raw)
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "https://peer/_member/obs-sync/2/metrics", bytes.NewReader(zbody))
	req.Header.Set("Content-Encoding", ContentEncodingZstd)
	rec = httptest.NewRecorder()
	recv.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST obs-sync after recovery = %d %s, want 200", rec.Code, rec.Body.String())
	}
	if cur, err := pool.MetricsCursor(2); err != nil || cur != 5 {
		t.Fatalf("MetricsCursor(2) after recovery = %d, %v; want 5", cur, err)
	}
}

func TestReceiverRefusesSelfAndRestoredOrigin(t *testing.T) {
	dataDir := t.TempDir()
	pool := NewPool(dataDir)
	defer func() { _ = pool.Close() }()

	if err := os.MkdirAll(OriginDir(dataDir, 2), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := MarkRestored(OriginDir(dataDir, 2), 1, 2); err != nil {
		t.Fatal(err)
	}
	recv := NewReceiver(func() uint64 { return 3 }, dataDir, pool, nil, nil)

	// Self origin -> 400.
	rec := httptest.NewRecorder()
	recv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "https://peer/_member/obs-sync/3/metrics", nil))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("self origin status = %d, want 400", rec.Code)
	}

	// Restored origin -> 409 Conflict with constant product error code.
	rec = httptest.NewRecorder()
	recv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "https://peer/_member/obs-sync/2/metrics", nil))
	if rec.Code != http.StatusConflict {
		t.Fatalf("restored origin status = %d, want 409", rec.Code)
	}
	var conflictErr SyncErrorResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &conflictErr); err != nil || conflictErr.Code != messages.ErrorObservabilityReplicaRestoredConflict {
		t.Fatalf("409 body = %s, want code %s", rec.Body.String(), messages.ErrorObservabilityReplicaRestoredConflict)
	}

	// SQL injection day name in logs and ux POST -> HTTP 400 Bad Request.
	for _, tc := range []struct {
		store string
		raw   []byte
	}{
		{StoreLogs, []byte(`{"days":[{"day":"20261219; DROP TABLE sqlite_master;--","entries":[{"ID":1,"TimeMS":1000,"Line":"x"}]}]}`)},
		{StoreUX, []byte(`{"days":[{"day":"20261219; DROP TABLE sqlite_master;--"}]}`)},
	} {
		zbody, err := CompressZstd(tc.raw)
		if err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequest(http.MethodPost, "https://peer/_member/obs-sync/4/"+tc.store, bytes.NewReader(zbody))
		req.Header.Set("Content-Encoding", ContentEncodingZstd)
		rec := httptest.NewRecorder()
		recv.ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("POST invalid day (%s) = %d %s, want 400", tc.store, rec.Code, rec.Body.String())
		}
	}
}

func TestGuardAdmitWriteRefusesZeroAvailableBytes(t *testing.T) {
	ctx := context.Background()
	pool := NewPool(t.TempDir())
	defer func() { _ = pool.Close() }()

	guard := NewGuard(GuardConfig{
		Pool:             pool,
		ReserveFreeBytes: 256 << 20,
		Headroom: func() HeadroomState {
			return HeadroomState{
				Level:          HeadroomOK,
				AvailableBytes: 0,
				HasAvailable:   true,
				RequiredBytes:  144 << 20,
			}
		},
	})
	defer guard.Stop()

	if err := guard.AdmitWrite(ctx, 1024); !errors.Is(err, ErrReplicaStorageLow) {
		t.Fatalf("AdmitWrite with 0 available bytes = %v, want ErrReplicaStorageLow", err)
	}
}

func TestEvictedDayFloorPreventsResyncThrash(t *testing.T) {
	ctx := context.Background()
	day1 := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	day2 := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)

	srcDir := t.TempDir()
	srcLogs, err := logstore.OpenSQLite(filepath.Join(srcDir, "logs.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = srcLogs.Close() }()
	srcUX, err := uxstore.Open(filepath.Join(srcDir, "ux.db"), uxstore.Options{Now: func() time.Time { return day2 }})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = srcUX.Close() }()

	if err := srcLogs.Append([]logstore.Entry{
		{Instance: "i", Node: "n", Level: logstore.LevelInfo, Source: logstore.SourceInstance, TimeMS: day1.UnixMilli(), Line: "day1-log"},
		{Instance: "i", Node: "n", Level: logstore.LevelInfo, Source: logstore.SourceInstance, TimeMS: day2.UnixMilli(), Line: "day2-log-1"},
	}); err != nil {
		t.Fatal(err)
	}
	srcUX.Observe(uxrecord.Request{ID: "r1", DeploymentID: 1, ReceivedMS: day1.UnixMilli(), Status: 200, EndMS: 50, Weight: 1})
	srcUX.Observe(uxrecord.Request{ID: "r2", DeploymentID: 1, ReceivedMS: day2.UnixMilli(), Status: 200, EndMS: 50, Weight: 1})
	if err := srcUX.Sync(); err != nil {
		t.Fatal(err)
	}

	dstDir := t.TempDir()
	dstPool := NewPool(dstDir)
	defer func() { _ = dstPool.Close() }()
	recv := NewReceiver(func() uint64 { return 3 }, dstDir, dstPool, nil, nil)

	sendFn := func(callCtx context.Context, peerID uint64, method, path string, body []byte, ce string) (int, []byte, error) {
		req := httptest.NewRequest(method, "https://peer"+path, bytes.NewReader(body)).WithContext(callCtx)
		if ce != "" {
			req.Header.Set("Content-Encoding", ce)
		}
		rec := httptest.NewRecorder()
		recv.ServeHTTP(rec, req)
		resp := rec.Result()
		defer func() { _ = resp.Body.Close() }()
		out, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, out, nil
	}

	newRep := func() *Replicator {
		return NewReplicator(ReplicatorConfig{
			SelfID:  func() uint64 { return 2 },
			Members: func(context.Context) ([]uint64, error) { return []uint64{2, 3}, nil },
			DataDir: srcDir,
			Logs:    srcLogs,
			UX:      srcUX,
			Send:    sendFn,
		})
	}

	// Initial sync copies day1 + day2.
	if err := newRep().SyncOnce(ctx); err != nil {
		t.Fatal(err)
	}

	// Evict oldest day (day1) from logs and ux on receiver!
	if progressed, err := dstPool.evictOneStep(ctx, StoreLogs); err != nil || !progressed {
		t.Fatalf("evictOneStep(logs) = %v, %v", progressed, err)
	}
	if progressed, err := dstPool.evictOneStep(ctx, StoreUX); err != nil || !progressed {
		t.Fatalf("evictOneStep(ux) = %v, %v", progressed, err)
	}

	// Write new day2 live data on sender and run sync (fresh replicator probes cursor + floor).
	if err := srcLogs.Append([]logstore.Entry{
		{Instance: "i", Node: "n", Level: logstore.LevelInfo, Source: logstore.SourceInstance, TimeMS: day2.UnixMilli() + 1000, Line: "day2-log-2"},
	}); err != nil {
		t.Fatal(err)
	}
	srcUX.Observe(uxrecord.Request{ID: "r3", DeploymentID: 1, ReceivedMS: day2.UnixMilli() + 1000, Status: 200, EndMS: 50, Weight: 1})
	if err := srcUX.Sync(); err != nil {
		t.Fatal(err)
	}

	if err := newRep().SyncOnce(ctx); err != nil {
		t.Fatal(err)
	}

	// day1 must NOT be re-pushed, and day2 live data MUST be present!
	_, err = dstPool.WithLogs(2, func(st logstore.Store) error {
		res, qErr := st.Search(logstore.Filter{Limit: 10})
		if qErr != nil {
			return qErr
		}
		if len(res.Entries) != 2 {
			t.Fatalf("dst logs after eviction+sync = %+v, want ONLY 2 day2 entries (no day1 re-push)", res.Entries)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	_, err = dstPool.WithRequests(2, func(st *uxstore.Store) error {
		cov, qErr := st.Coverage(ctx, 1, 0, day2.UnixMilli()+60_000)
		if qErr != nil {
			return qErr
		}
		if cov.Total != 2 {
			t.Fatalf("dst ux coverage after eviction+sync = %+v, want Total=2 (day2 only, no day1 re-push)", cov)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestPoolConcurrentEmergencyShedAndReadsWrites(t *testing.T) {
	ctx := context.Background()
	pool := NewPool(t.TempDir())
	defer func() { _ = pool.Close() }()

	nowMS := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC).UnixMilli()
	var wg sync.WaitGroup
	for worker := range 4 {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for i := range 20 {
				ts := nowMS + int64(w*100+i)
				_ = pool.ApplyMetricsBatch(ctx, 2, tsdb.SyncBatch{
					Series:  []tsdb.SyncSeries{{Metric: "m", LabelsJSON: `{"n":"1"}`}},
					Samples: []tsdb.SyncSample{{RowID: int64(w*100 + i + 1), SeriesIdx: 0, TimeMS: ts, Value: 1}},
				})
				_, _ = pool.WithMetrics(2, func(st tsdb.Store) error {
					_, err := st.QueryRange("m", nil, 0, ts+1000, 1000)
					return err
				})
				_ = pool.ApplyLogsBatch(ctx, 2, logstore.SyncBatch{
					Days: []logstore.SyncDayBatch{{Day: "20261219", Entries: []logstore.Entry{{ID: int64(w*100 + i + 1), TimeMS: ts, Line: "x"}}}},
				})
				_, _ = pool.WithLogs(2, func(st logstore.Store) error {
					_, err := st.Search(logstore.Filter{Limit: 1})
					return err
				})
			}
		}(worker)
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		for range 10 {
			_, _, _ = pool.EmergencyShed(ctx)
		}
	}()
	wg.Wait()
}

func TestPoolConcurrentEvictedFloorAndEmergencyShed(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	pool := NewPool(dataDir)
	defer func() { _ = pool.Close() }()

	if err := os.MkdirAll(OriginDir(dataDir, 2), 0o700); err != nil {
		t.Fatal(err)
	}

	// 1. Concurrent floor updates across logs, ux, and metrics must not clobber one another.
	var wg sync.WaitGroup
	wg.Add(3)
	go func() {
		defer wg.Done()
		for range 20 {
			pool.recordEvictedFloor(2, func(f *EvictedFloor) { f.LogsDay = "20261218" })
		}
	}()
	go func() {
		defer wg.Done()
		for range 20 {
			pool.recordEvictedFloor(2, func(f *EvictedFloor) { f.UXDay = "20261217" })
		}
	}()
	go func() {
		defer wg.Done()
		for range 20 {
			pool.recordEvictedFloor(2, func(f *EvictedFloor) { f.MetricsMinTS = 123456 })
		}
	}()
	wg.Wait()

	got := pool.EvictedFloor(2)
	if got.LogsDay != "20261218" || got.UXDay != "20261217" || got.MetricsMinTS != 123456 {
		t.Fatalf("EvictedFloor after concurrent updates = %+v, want all three fields preserved", got)
	}

	// 2. Concurrent recordEvictedFloor + EmergencyShed must never race or recreate a shed dir.
	wg.Add(2)
	go func() {
		defer wg.Done()
		for range 30 {
			pool.recordEvictedFloor(2, func(f *EvictedFloor) { f.LogsDay = "20261219" })
		}
	}()
	go func() {
		defer wg.Done()
		_, _, _ = pool.EmergencyShed(ctx)
	}()
	wg.Wait()

	// Final EmergencyShed + subsequent recordEvictedFloor must leave origin dir absent.
	_, _, _ = pool.EmergencyShed(ctx)
	pool.recordEvictedFloor(2, func(f *EvictedFloor) { f.LogsDay = "20261220" })
	if _, err := os.Stat(OriginDir(dataDir, 2)); !os.IsNotExist(err) {
		t.Fatalf("recordEvictedFloor recreated shed origin dir: stat err=%v", err)
	}
}
