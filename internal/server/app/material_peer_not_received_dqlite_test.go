//go:build linux && dqlite

package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/materials"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
)

type capturedMaterialLogRecord struct {
	Level      string `json:"level"`
	Msg        string `json:"msg"`
	Member     uint64 `json:"member"`
	Digest     string `json:"digest"`
	Passes     int    `json:"passes"`
	StuckPeers int    `json:"stuck_peers"`
	PendingFor string `json:"pending_for"`
	WasPending string `json:"was_pending_for"`
	Code       string `json:"code"`
	Files      int    `json:"files"`
}

func parseCapturedMaterialLogs(t *testing.T, buf *bytes.Buffer) []capturedMaterialLogRecord {
	t.Helper()
	var records []capturedMaterialLogRecord
	for _, line := range strings.Split(strings.TrimSpace(buf.String()), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var rec capturedMaterialLogRecord
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			t.Fatalf("decode log line %q: %v", line, err)
		}
		records = append(records, rec)
	}
	return records
}

func newCapturedAllLevelJSONLogger(buf *bytes.Buffer) *slog.Logger {
	return slog.New(slog.NewJSONHandler(buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
}

// GWKS-1168 unit test: per-peer consecutive pushed-manifest refusal counting,
// throttling at materialPeerNotReceivedPasses, independent per-peer state,
// roster pruning, and clearing upon recovery.
func TestMaterialPeerNotReceivedCountsThrottlesAndClears(t *testing.T) {
	now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	var tracker materialPeerNotReceived
	tracker.SetNow(func() time.Time { return now })

	var logBuf bytes.Buffer
	log := newCapturedAllLevelJSONLogger(&logBuf)

	digest := strings.Repeat("a", 64)
	refusalErr := materials.NewReceiverStatusFull(http.StatusServiceUnavailable, "material manifest has not been received", messages.ErrorMaterialManifestNotReceived, false)

	// Passes 1..(N-1): counted per peer, not yet escalated to count() or Warn.
	for pass := 1; pass < materialPeerNotReceivedPasses; pass++ {
		tracker.ObserveRefusal(2, digest, refusalErr, log)
		if got := tracker.PeerPasses(2); got != pass {
			t.Fatalf("pass %d: peerPasses(2) = %d, want %d", pass, got, pass)
		}
		if got := tracker.Count(); got != 0 {
			t.Fatalf("pass %d: count() = %d, want 0 before threshold", pass, got)
		}
		now = now.Add(10 * time.Second)
	}
	for _, rec := range parseCapturedMaterialLogs(t, &logBuf) {
		if rec.Level == "WARN" {
			t.Fatalf("unexpected early WARN before threshold: %+v", rec)
		}
	}

	// Pass N: reaches materialPeerNotReceivedPasses -> count()==1 and emits one WARN
	// with member, digest, passes, stuck_peers, pending_for, and code.
	tracker.ObserveRefusal(2, digest, refusalErr, log)
	if got := tracker.Count(); got != 1 {
		t.Fatalf("at threshold: count() = %d, want 1", got)
	}
	if got := tracker.PeerPasses(2); got != materialPeerNotReceivedPasses {
		t.Fatalf("at threshold: peerPasses(2) = %d, want %d", got, materialPeerNotReceivedPasses)
	}

	// Additional passes within materialPendingReportEvery stay counted and throttled.
	for i := 0; i < 3; i++ {
		now = now.Add(30 * time.Second)
		tracker.ObserveRefusal(2, digest, refusalErr, log)
	}
	if got := tracker.Count(); got != 1 {
		t.Fatalf("throttled passes: count() = %d, want 1", got)
	}
	var warns []capturedMaterialLogRecord
	for _, rec := range parseCapturedMaterialLogs(t, &logBuf) {
		if rec.Level == "WARN" {
			warns = append(warns, rec)
		}
	}
	if len(warns) != 1 {
		t.Fatalf("warns = %d, want 1 (throttled): %+v", len(warns), warns)
	}
	if warns[0].Member != 2 || warns[0].Digest != digest || warns[0].Passes != materialPeerNotReceivedPasses ||
		warns[0].StuckPeers != 1 || warns[0].PendingFor != "20s" || warns[0].Code != messages.ErrorMaterialManifestNotReceived {
		t.Fatalf("unexpected first WARN fields: %+v", warns[0])
	}

	// Advancing past materialPendingReportEvery emits a second throttled WARN.
	now = now.Add(materialPendingReportEvery)
	tracker.ObserveRefusal(2, digest, refusalErr, log)
	warns = nil
	for _, rec := range parseCapturedMaterialLogs(t, &logBuf) {
		if rec.Level == "WARN" {
			warns = append(warns, rec)
		}
	}
	if len(warns) != 2 {
		t.Fatalf("warns after throttle window = %d, want 2: %+v", len(warns), warns)
	}

	// Independent tracking for peer 3.
	for range materialPeerNotReceivedPasses {
		tracker.ObserveRefusal(3, digest, refusalErr, log)
	}
	if got := tracker.Count(); got != 2 {
		t.Fatalf("two stuck peers: count() = %d, want 2", got)
	}

	// Peer 2 recovers -> cleared and logs Info; peer 3 remains counted.
	now = now.Add(15 * time.Second)
	tracker.ObserveConfirmed(2, digest, log)
	if got := tracker.PeerPasses(2); got != 0 {
		t.Fatalf("after recovery: peerPasses(2) = %d, want 0", got)
	}
	if got := tracker.Count(); got != 1 {
		t.Fatalf("after peer 2 recovery: count() = %d, want 1 (peer 3)", got)
	}
	var recovered []capturedMaterialLogRecord
	for _, rec := range parseCapturedMaterialLogs(t, &logBuf) {
		if rec.Level == "INFO" && rec.Member == 2 {
			recovered = append(recovered, rec)
		}
	}
	if len(recovered) != 1 || recovered[0].Digest != digest || recovered[0].WasPending == "" {
		t.Fatalf("expected one recovery INFO for peer 2, got %+v", recovered)
	}

	// A new refusal for peer 2 starts over from pass 1.
	tracker.ObserveRefusal(2, digest, refusalErr, log)
	if got := tracker.PeerPasses(2); got != 1 || tracker.Count() != 1 {
		t.Fatalf("after restart: peerPasses(2)=%d count()=%d, want 1 and 1", got, tracker.Count())
	}

	// Roster pruning drops members removed from the cluster.
	tracker.PruneMembers([]store.ClusterTransportMember{{ID: 2}})
	if got := tracker.PeerPasses(3); got != 0 || tracker.Count() != 0 {
		t.Fatalf("after prune: peerPasses(3)=%d count()=%d, want 0 and 0", got, tracker.Count())
	}
}

// GWKS-1168: successful probePublishedMaterialManifest and clean restart checks
// clear recovered peers; empty digest guards probe confirmation from clearing
// before a manifest digest has been installed.
func TestMaterialPeerNotReceivedClearedByProbeAndCleanRestart(t *testing.T) {
	var logBuf bytes.Buffer
	a := &App{log: newCapturedAllLevelJSONLogger(&logBuf)}
	digest := strings.Repeat("b", 64)
	refusalErr := materials.NewReceiverStatusFull(http.StatusServiceUnavailable, "material manifest has not been received", messages.ErrorMaterialManifestNotReceived, false)
	members := []store.ClusterTransportMember{{ID: 1}, {ID: 2}, {ID: 3}}
	for range materialPeerNotReceivedPasses {
		a.materials.PeerNotReceived.ObserveRefusal(2, digest, refusalErr, a.log)
	}
	if got := a.materials.PeerNotReceived.Count(); got != 1 {
		t.Fatalf("before probe: count() = %d, want 1", got)
	}

	// Empty installed digest must not clear stuck peers.
	a.observeMaterialProbeConfirmed(members, 1, "")
	if got := a.materials.PeerNotReceived.Count(); got != 1 {
		t.Fatalf("empty digest probe cleared count: got %d, want 1", got)
	}

	// Successful probe with non-empty digest clears peer 2 and logs recovery.
	a.observeMaterialProbeConfirmed(members, 1, digest)
	if got := a.materials.PeerNotReceived.Count(); got != 0 || a.materials.PeerNotReceived.PeerPasses(2) != 0 {
		t.Fatalf("after probe confirm: count=%d peerPasses(2)=%d, want 0 and 0", got, a.materials.PeerNotReceived.PeerPasses(2))
	}

	// Clean restart check clears peer 3 as well.
	for range materialPeerNotReceivedPasses {
		a.materials.PeerNotReceived.ObserveRefusal(3, digest, refusalErr, a.log)
	}
	if got := a.materials.PeerNotReceived.Count(); got != 1 {
		t.Fatalf("before clean restart: count() = %d, want 1", got)
	}
	a.observeMaterialPeersConfirmed(members, 1, digest)
	if got := a.materials.PeerNotReceived.Count(); got != 0 || a.materials.PeerNotReceived.PeerPasses(3) != 0 {
		t.Fatalf("after clean restart confirm: count=%d peerPasses(3)=%d, want 0 and 0", got, a.materials.PeerNotReceived.PeerPasses(3))
	}
}

// GWKS-1168 real-dqlite regression test: in a 3-member cluster, a peer that
// accepts every manifest push yet keeps answering MATERIAL_MANIFEST_NOT_RECEIVED
// on confirmation (or coded readback refusal) does not close its source; after
// materialPeerNotReceivedPasses consecutive passes it is counted with one
// throttled Warn carrying member, digest, and pending_for, and clears when the
// peer recovers.
//
//	GPUWORKS_DQLITE_BIN=<helper> go test -tags dqlite,nosqlite3 -count=1 -run TestNativeAPeerRefusingEveryPushedManifestCountsThrottlesAndRecovers ./internal/server/app
func TestNativeAPeerRefusingEveryPushedManifestCountsThrottlesAndRecovers(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 300*time.Second)
	defer cancel()
	f := publishedTransitFixture(t, ctx)

	// Subtest 1: Peer 1 accepts every manifest push and passes readback, then
	// drops the copy and answers MATERIAL_MANIFEST_NOT_RECEIVED on /verify.
	t.Run("confirm_not_received", func(t *testing.T) {
		override := filepath.Join(f.bundles[0].dataDir, "dl", "gwks-1168-confirm-override")
		if err := os.WriteFile(override, []byte("gwks-1168 confirm path override"), 0o600); err != nil {
			t.Fatal(err)
		}
		before, _ := f.pointerOf(t, ctx, 0)
		peer1ID := f.databases[1].ID

		var inject atomic.Bool
		inject.Store(true)
		f.mu.Lock()
		f.intercept = func(index int, w http.ResponseWriter, r *http.Request) bool {
			if !inject.Load() || index != 1 || r.Method != http.MethodPost || !strings.HasPrefix(r.URL.Path, materialManifestPath+"/") {
				return false
			}
			digest := path.Base(path.Dir(r.URL.Path))
			if digest == before || !validMaterialDigest(digest) {
				return false
			}
			// Simulate the peer losing the pushed manifest after accepting POST.
			_ = f.stores[1].ForgetLocalMaterialCopies(r.Context(), peer1ID, []string{digest})
			_ = os.Remove(filepath.Join(f.receivers[1].Root(), digest[:2], digest))
			refuseMaterialManifest(w, manifestNotCurrent, fmt.Errorf("%w: injected persistent NOT_RECEIVED after push", errMaterialNeverReceived))
			return true
		}
		f.mu.Unlock()
		t.Cleanup(func() {
			f.mu.Lock()
			f.intercept = nil
			f.mu.Unlock()
		})

		now := time.Date(2026, 12, 19, 13, 0, 0, 0, time.UTC)
		var tracker materialPeerNotReceived
		tracker.SetNow(func() time.Time { return now })
		var logBuf bytes.Buffer
		log := newCapturedAllLevelJSONLogger(&logBuf)
		passCtx := withMaterialPeerNotReceived(ctx, &tracker)

		for pass := 1; pass <= materialPeerNotReceivedPasses+2; pass++ {
			err := replicateRequiredMaterials(passCtx, f.bundles[0].dataDir, f.stores[0], f.bundles[0], "", true, log)
			var pending *materialMemberPending
			if err == nil || materialReplicationFailureInvalidates(err) || !errors.As(err, &pending) {
				t.Fatalf("pass %d: err=%v (outcome=%q closes=%t), want non-closing materialMemberPending",
					pass, err, materialPassOutcomeOf(err), materialReplicationFailureInvalidates(err))
			}
			wantCount := 0
			if pass >= materialPeerNotReceivedPasses {
				wantCount = 1
			}
			if got := tracker.Count(); got != wantCount {
				t.Fatalf("pass %d: tracker.count()=%d, want %d (peerPasses=%d)", pass, got, wantCount, tracker.PeerPasses(peer1ID))
			}
			now = now.Add(5 * time.Second)
		}

		after, _ := f.pointerOf(t, ctx, 0)
		var warns []capturedMaterialLogRecord
		for _, rec := range parseCapturedMaterialLogs(t, &logBuf) {
			if rec.Level == "WARN" {
				warns = append(warns, rec)
			}
		}
		if len(warns) != 1 {
			t.Fatalf("expected 1 throttled WARN across %d passes, got %d: %+v", materialPeerNotReceivedPasses+2, len(warns), warns)
		}
		if warns[0].Member != peer1ID || warns[0].Digest != after || warns[0].Passes != materialPeerNotReceivedPasses || warns[0].PendingFor == "" {
			t.Fatalf("unexpected WARN record: %+v (want member=%d digest=%s passes=%d)", warns[0], peer1ID, after, materialPeerNotReceivedPasses)
		}

		// Peer 1 recovers -> next pass succeeds and clears count to 0.
		inject.Store(false)
		if err := replicateRequiredMaterials(passCtx, f.bundles[0].dataDir, f.stores[0], f.bundles[0], "", true, log); err != nil {
			t.Fatalf("recovery pass failed: %v", err)
		}
		if got := tracker.Count(); got != 0 || tracker.PeerPasses(peer1ID) != 0 {
			t.Fatalf("after recovery: count=%d peerPasses=%d, want 0 and 0", got, tracker.PeerPasses(peer1ID))
		}
		if _, err := os.Lstat(filepath.Join(f.receivers[1].Root(), after[:2], after)); err != nil {
			t.Fatalf("member 1 still lacks manifest after recovery: %v", err)
		}
	})

	// Subtest 2: Peer 1 accepts every manifest push, then refuses GET readback
	// with coded 403 MATERIAL_READ_FORBIDDEN (and drops its copy). Because
	// member 2 still confirms, replicateRequiredMaterials returns nil, yet peer
	// 1 is still counted and emits one throttled Warn at the threshold, then
	// clears upon recovery.
	t.Run("readback_refused_while_majority_succeeds", func(t *testing.T) {
		override := filepath.Join(f.bundles[0].dataDir, "dl", "gwks-1168-readback-override")
		if err := os.WriteFile(override, []byte("gwks-1168 readback path override"), 0o600); err != nil {
			t.Fatal(err)
		}
		before, _ := f.pointerOf(t, ctx, 0)
		peer1ID := f.databases[1].ID

		var inject atomic.Bool
		inject.Store(true)
		f.mu.Lock()
		f.intercept = func(index int, w http.ResponseWriter, r *http.Request) bool {
			if !inject.Load() || index != 1 || r.Method != http.MethodGet || !strings.HasPrefix(r.URL.Path, materialReplicaPath+"/") {
				return false
			}
			digest := path.Base(r.URL.Path)
			if digest == before || !validMaterialDigest(digest) {
				return false
			}
			_ = f.stores[1].ForgetLocalMaterialCopies(r.Context(), peer1ID, []string{digest})
			_ = os.Remove(filepath.Join(f.receivers[1].Root(), digest[:2], digest))
			errMaterialReadForbidden.Write(w)
			return true
		}
		f.mu.Unlock()
		t.Cleanup(func() {
			f.mu.Lock()
			f.intercept = nil
			f.mu.Unlock()
		})

		now := time.Date(2026, 12, 19, 14, 0, 0, 0, time.UTC)
		var tracker materialPeerNotReceived
		tracker.SetNow(func() time.Time { return now })
		var logBuf bytes.Buffer
		log := newCapturedAllLevelJSONLogger(&logBuf)
		passCtx := withMaterialPeerNotReceived(ctx, &tracker)

		for pass := 1; pass <= materialPeerNotReceivedPasses+1; pass++ {
			if err := replicateRequiredMaterials(passCtx, f.bundles[0].dataDir, f.stores[0], f.bundles[0], "", true, log); err != nil {
				t.Fatalf("pass %d: unexpected error with healthy peer 2: %v", pass, err)
			}
			wantCount := 0
			if pass >= materialPeerNotReceivedPasses {
				wantCount = 1
			}
			if got := tracker.Count(); got != wantCount {
				t.Fatalf("pass %d: tracker.count()=%d, want %d (peerPasses=%d)", pass, got, wantCount, tracker.PeerPasses(peer1ID))
			}
			now = now.Add(5 * time.Second)
		}

		after, _ := f.pointerOf(t, ctx, 0)
		var warns []capturedMaterialLogRecord
		for _, rec := range parseCapturedMaterialLogs(t, &logBuf) {
			if rec.Level == "WARN" {
				warns = append(warns, rec)
			}
		}
		if len(warns) != 1 {
			t.Fatalf("expected 1 throttled WARN on readback refusals, got %d: %+v", len(warns), warns)
		}
		if warns[0].Member != peer1ID || warns[0].Digest != after || warns[0].Code != messages.ErrorMaterialReadForbidden {
			t.Fatalf("unexpected readback WARN record: %+v", warns[0])
		}

		// Recovery clears count and delivers the manifest to member 1.
		inject.Store(false)
		if err := replicateRequiredMaterials(passCtx, f.bundles[0].dataDir, f.stores[0], f.bundles[0], "", true, log); err != nil {
			t.Fatalf("recovery pass failed: %v", err)
		}
		if got := tracker.Count(); got != 0 || tracker.PeerPasses(peer1ID) != 0 {
			t.Fatalf("after readback recovery: count=%d peerPasses=%d, want 0 and 0", got, tracker.PeerPasses(peer1ID))
		}
		if _, err := os.Lstat(filepath.Join(f.receivers[1].Root(), after[:2], after)); err != nil {
			t.Fatalf("member 1 still lacks manifest after readback recovery: %v", err)
		}
	})
}
