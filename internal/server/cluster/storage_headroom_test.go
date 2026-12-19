package cluster

import (
	"bytes"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/messages"
)

func TestHeadroomThresholds(t *testing.T) {
	const MiB = int64(1 << 20)
	// Empty / small snapshot floors S at 64 MiB -> low = 144 MiB, critical = 72 MiB.
	for _, snap := range []int64{0, 10 * MiB, 64 * MiB} {
		low, crit := HeadroomThresholds(snap)
		if low != 144*MiB || crit != 72*MiB {
			t.Fatalf("HeadroomThresholds(%d) = (%d, %d), want (%d, %d)", snap, low, crit, 144*MiB, 72*MiB)
		}
	}
	// Larger snapshot S = 200 MiB -> low = 16 + 400 = 416 MiB, critical = 8 + 200 = 208 MiB.
	low, crit := HeadroomThresholds(200 * MiB)
	if low != 416*MiB || crit != 208*MiB {
		t.Fatalf("HeadroomThresholds(200MiB) = (%d, %d), want (%d, %d)", low, crit, 416*MiB, 208*MiB)
	}
}

func TestLatestSnapshotBytes(t *testing.T) {
	if got := LatestSnapshotBytes(""); got != 0 {
		t.Fatalf("empty dir = %d, want 0", got)
	}
	if got := LatestSnapshotBytes(filepath.Join(t.TempDir(), "missing")); got != 0 {
		t.Fatalf("missing dir = %d, want 0", got)
	}
	dir := t.TempDir()
	write := func(name string, size int) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), make([]byte, size), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	// Empty dir -> 0.
	if got := LatestSnapshotBytes(dir); got != 0 {
		t.Fatalf("no snapshots = %d, want 0", got)
	}
	write("snapshot-1-10-1000", 111)
	write("snapshot-1-10-1000.meta", 9999) // .meta ignored
	write("snapshot-1-20-1000", 222)
	write("snapshot-2-5-1000", 333)  // higher term wins
	write("snapshot-2-5-2000", 444)  // higher timestamp in same term/index wins
	write("snapshot-bad-name", 5555) // malformed ignored
	write("0000000000000001-0000000000000010", 6666)
	// Symlinks must be ignored even if they have a newer tuple.
	if err := os.Symlink(filepath.Join(dir, "snapshot-2-5-2000"), filepath.Join(dir, "snapshot-9-9-9999")); err != nil {
		t.Fatal(err)
	}
	if got := LatestSnapshotBytes(dir); got != 444 {
		t.Fatalf("LatestSnapshotBytes = %d, want 444", got)
	}
}

func TestHeadroomTrackerHysteresisAndEdgeLogging(t *testing.T) {
	const MiB = int64(1 << 20)
	avail := 500 * MiB
	total := 1000 * MiB
	var statErr error
	now := time.Date(2026, 12, 19, 0, 0, 0, 0, time.UTC)

	var logs bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logs, nil))
	tr := NewHeadroomTracker(HeadroomTrackerConfig{
		DataDir:  "/var/lib/gpuworks/data",
		MemberID: func() uint64 { return 2 },
		StatFS: func(string) (int64, int64, error) {
			return total, avail, statErr
		},
		SnapshotSize: func() int64 { return 0 },
		Now:          func() time.Time { return now },
		Log:          func() *slog.Logger { return logger },
	})

	// 1. Initial ok sample: quiet (no warning log).
	_, cur, changed, err := tr.Sample()
	if err != nil || cur.Level != HeadroomOK || !changed {
		t.Fatalf("initial sample = %+v changed=%v err=%v", cur, changed, err)
	}
	if logs.Len() != 0 {
		t.Fatalf("healthy initial sample logged: %s", logs.String())
	}

	// 2. Drop to low (100 MiB < 144 MiB) -> immediately low, logs once.
	avail = 100 * MiB
	_, cur, changed, err = tr.Sample()
	if err != nil || cur.Level != HeadroomLow || !changed {
		t.Fatalf("low sample = %+v changed=%v err=%v", cur, changed, err)
	}
	if !strings.Contains(logs.String(), "code="+messages.ErrorMemberStorageLow) {
		t.Fatalf("missing low code log: %s", logs.String())
	}
	// Repeated low sample does not log again.
	beforeLen := logs.Len()
	_, cur, changed, err = tr.Sample()
	if err != nil || cur.Level != HeadroomLow || changed || logs.Len() != beforeLen {
		t.Fatalf("repeated low sample changed=%v logsDelta=%d", changed, logs.Len()-beforeLen)
	}

	// 3. Recovery hysteresis low -> ok requires 2 consecutive samples >= 144 MiB.
	avail = 144 * MiB
	_, cur, changed, _ = tr.Sample()
	if cur.Level != HeadroomLow || changed {
		t.Fatalf("single recovery sample should stay low: %+v changed=%v", cur, changed)
	}
	// Flap back below threshold resets streak.
	avail = 143 * MiB
	_, cur, _, _ = tr.Sample()
	if cur.Level != HeadroomLow {
		t.Fatalf("flapped sample = %s, want low", cur.Level)
	}
	avail = 200 * MiB
	_, cur, _, _ = tr.Sample()
	if cur.Level != HeadroomLow {
		t.Fatalf("first sample after flap = %s, want low", cur.Level)
	}
	_, cur, changed, _ = tr.Sample()
	if cur.Level != HeadroomOK || !changed {
		t.Fatalf("second consecutive ok sample = %s changed=%v, want ok", cur.Level, changed)
	}

	// 4. Drop directly to critical (50 MiB < 72 MiB) -> immediately critical.
	logs.Reset()
	avail = 50 * MiB
	_, cur, changed, _ = tr.Sample()
	if cur.Level != HeadroomCritical || !changed {
		t.Fatalf("critical sample = %+v changed=%v", cur, changed)
	}
	if !strings.Contains(logs.String(), "code="+messages.ErrorMemberStorageCritical) {
		t.Fatalf("missing critical code log: %s", logs.String())
	}

	// 5. statfs failure & zero total preserve critical state without error panic.
	statErr = errors.New("statfs failed")
	_, cur, changed, err = tr.Sample()
	if err == nil || cur.Level != HeadroomCritical || changed {
		t.Fatalf("statfs error = %+v changed=%v err=%v", cur, changed, err)
	}
	statErr = nil
	total = 0
	_, cur, changed, err = tr.Sample()
	if err == nil || cur.Level != HeadroomCritical || changed {
		t.Fatalf("zero total = %+v changed=%v err=%v", cur, changed, err)
	}
	total = 1000 * MiB

	// 6. critical -> low (1st sample) -> ok (2nd sample) moves to low, 3rd ok moves to ok.
	avail = 100 * MiB // above critical (72), below low (144)
	_, cur, _, _ = tr.Sample()
	if cur.Level != HeadroomCritical {
		t.Fatalf("1st sample above critical = %s, want critical", cur.Level)
	}
	avail = 200 * MiB // above low (144): now 2 samples >= critical, 1 sample >= low -> low
	_, cur, changed, _ = tr.Sample()
	if cur.Level != HeadroomLow || !changed {
		t.Fatalf("2nd sample above critical (1st above low) = %s changed=%v, want low", cur.Level, changed)
	}
	avail = 200 * MiB // 2nd consecutive sample >= low -> ok
	_, cur, changed, _ = tr.Sample()
	if cur.Level != HeadroomOK || !changed {
		t.Fatalf("2nd sample above low = %s changed=%v, want ok", cur.Level, changed)
	}
}

func TestEvaluateHeadroomCheck(t *testing.T) {
	if got := EvaluateHeadroomCheck(1, StorageHeadroom{}); got.ID != CheckIDMemberStorageHeadroom || got.Status != proto.CheckSkip || got.Code != messages.CheckMemberStorageHeadroomUnknown {
		t.Fatalf("unsampled check = %+v", got)
	}
	const MiB = int64(1 << 20)
	for _, tc := range []struct {
		level      HeadroomLevel
		wantStatus string
		wantCode   string
	}{
		{HeadroomOK, proto.CheckPass, messages.CheckMemberStorageHeadroomOK},
		{HeadroomLow, proto.CheckWarn, messages.ErrorMemberStorageLow},
		{HeadroomCritical, proto.CheckFail, messages.ErrorMemberStorageCritical},
	} {
		got := EvaluateHeadroomCheck(3, StorageHeadroom{
			AvailableBytes: 50 * MiB,
			TotalBytes:     200 * MiB,
			RequiredBytes:  144 * MiB,
			CriticalBytes:  72 * MiB,
			Level:          tc.level,
		})
		if got.ID != CheckIDMemberStorageHeadroom || got.Status != tc.wantStatus || got.Code != tc.wantCode {
			t.Fatalf("level %s check = %+v, want status=%s code=%s", tc.level, got, tc.wantStatus, tc.wantCode)
		}
	}
}

func TestClassifyPathAndDecideStorageHeadroom(t *testing.T) {
	cases := []struct {
		method, path, lane string
		wantClass          PathClass
		wantRefuse         bool
	}{
		{http.MethodGet, "/healthz", "", PathProbeLive, false},
		{http.MethodGet, "/api/v1/readyz", "", PathProbeReady, false},
		{http.MethodGet, "/api/v1/healthz", "", PathProbeMember, false},
		{http.MethodGet, "/api/v1/entry-proof", "", PathProbeEntry, false},
		{http.MethodGet, "/api/v1/cluster/upgrade-progress", "", PathPublicState, false},
		{http.MethodPost, "/_member/ask/storage_headroom", "", PathMemberOnly, false},
		{http.MethodGet, "/api/v1/agent/connect", "", PathAgentCtrl, false},
		{http.MethodGet, "/api/v1/agent/connect", "ctrl", PathAgentCtrl, false},
		{http.MethodGet, "/api/v1/agent/connect", "data", PathAgentData, false},
		{http.MethodPost, "/api/v1/kube/enroll", "", PathAgentEnroll, false},
		{http.MethodPost, "/api/v1/slurm/enroll", "", PathAgentEnroll, false},
		{http.MethodPost, "/api/v1/slurm/gpu-nodes", "", PathAgentEnroll, false},
		{http.MethodPost, "/v1/chat/completions", "", PathInference, false},
		{http.MethodPost, "/v1/embeddings", "", PathInference, false},
		{http.MethodGet, "/v1/models", "", PathInference, false},
		{http.MethodPost, "/api/v1/auth/login", "", PathAuth, false},
		{http.MethodPost, "/api/v1/auth/logout", "", PathAuth, false},
		{http.MethodPost, "/api/v1/auth/password", "", PathAuth, false},
		{http.MethodGet, "/api/v1/nodes", "", PathBusinessRead, false},
		{http.MethodHead, "/api/v1/nodes", "", PathBusinessRead, false},
		{http.MethodOptions, "/api/v1/nodes", "", PathBusinessRead, false},
		{http.MethodGet, "/install.sh", "", PathBusinessRead, false},
		{http.MethodGet, "/", "", PathBusinessRead, false},
		{http.MethodPost, "/api/v1/nodes", "", PathBusinessWrite, true},
		{http.MethodPost, "/api/v1/deployments", "", PathBusinessWrite, true},
		{http.MethodPut, "/api/v1/settings/foo", "", PathBusinessWrite, true},
		{http.MethodPatch, "/api/v1/branding", "", PathBusinessWrite, true},
		{http.MethodDelete, "/api/v1/deployments/1", "", PathBusinessWrite, true},
		{http.MethodPost, "/api/v1/batches", "", PathBusinessWrite, true},
		{http.MethodPost, "/api/v1/benchmarks", "", PathBusinessWrite, true},
	}
	for _, tc := range cases {
		gotClass := ClassifyPath(tc.method, tc.path, tc.lane)
		if gotClass != tc.wantClass {
			t.Errorf("%s %s (lane=%q): class=%s, want %s", tc.method, tc.path, tc.lane, gotClass, tc.wantClass)
		}
		refuse, reason := DecideStorageHeadroom(true, true, gotClass)
		if refuse != tc.wantRefuse {
			t.Errorf("%s %s: refuse=%v, want %v", tc.method, tc.path, refuse, tc.wantRefuse)
		}
		if refuse && reason != "storage_full" {
			t.Errorf("%s %s: reason=%q, want storage_full", tc.method, tc.path, reason)
		}
		// Never refused on follower or when storageFull is false.
		if r, _ := DecideStorageHeadroom(false, true, gotClass); r {
			t.Errorf("%s %s: refused on follower", tc.method, tc.path)
		}
		if r, _ := DecideStorageHeadroom(true, false, gotClass); r {
			t.Errorf("%s %s: refused when storageFull=false", tc.method, tc.path)
		}
	}
}
