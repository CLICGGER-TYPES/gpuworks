//go:build linux && dqlite

package app

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"log/slog"
	"os"
	"sync"
	"time"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/messages"
)

const (
	materialReplicaReasonDigestMismatch  = "digest_mismatch"
	materialReplicaReasonSizeMismatch    = "size_mismatch"
	materialReplicaReasonNotRegular      = "not_regular"
	materialReplicaReasonMissing         = "missing"
	materialReplicaReasonIndexMismatch   = "index_mismatch"
	materialReplicaReasonPointerInvalid  = "pointer_invalid"
	materialReplicaReasonManifestInvalid = "manifest_invalid"
)

type materialReplicaRepair struct {
	Digest        string
	Reason        string
	ExpectedBytes int64
	ObservedBytes int64
	RepairedAt    time.Time
}

type ownCanonicalReplicaIssue struct {
	Digest        string
	Class         string
	Path          string
	Reason        string
	ExpectedBytes int64
}

type ownCanonicalReplicaState struct {
	issue ownCanonicalReplicaIssue
	since time.Time
}

// materialReplicaHealth keeps canonical replica integrity state for this member
// process: any currently active corruption of this source member's own
// canonical replicas, and the latest atomic repair of a corrupted canonical
// replica performed by replication since process start.
type materialReplicaHealth struct {
	mu            sync.Mutex
	ownCorrupt    *ownCanonicalReplicaState
	lastRepaired  *materialReplicaRepair
	repairedCount uint64
}

func (h *materialReplicaHealth) recordRepair(repair materialReplicaRepair) uint64 {
	if h == nil {
		return 1
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.repairedCount++
	copied := repair
	copied.RepairedAt = copied.RepairedAt.UTC()
	h.lastRepaired = &copied
	return h.repairedCount
}

func (h *materialReplicaHealth) recordOwnCorrupt(issue ownCanonicalReplicaIssue, now time.Time) bool {
	if h == nil {
		return false
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.ownCorrupt != nil && h.ownCorrupt.issue == issue {
		return false
	}
	since := now.UTC()
	if h.ownCorrupt != nil && !h.ownCorrupt.since.IsZero() {
		since = h.ownCorrupt.since
	}
	h.ownCorrupt = &ownCanonicalReplicaState{issue: issue, since: since}
	return true
}

func (h *materialReplicaHealth) clearOwnCorrupt() bool {
	if h == nil {
		return false
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.ownCorrupt == nil {
		return false
	}
	h.ownCorrupt = nil
	return true
}

func (h *materialReplicaHealth) snapshot() *dto.MemberMaterialReplicas {
	if h == nil {
		return nil
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.ownCorrupt == nil && h.lastRepaired == nil {
		return nil
	}
	out := &dto.MemberMaterialReplicas{}
	if h.ownCorrupt != nil {
		issue := h.ownCorrupt.issue
		out.OwnCorrupt = &dto.MemberMaterialOwnReplicaCorrupt{
			Code:          messages.ErrorClusterMaterialOwnReplicaCorrupt,
			Digest:        issue.Digest,
			Class:         issue.Class,
			Path:          issue.Path,
			Reason:        issue.Reason,
			ExpectedBytes: issue.ExpectedBytes,
			Since:         h.ownCorrupt.since,
		}
	}
	if h.lastRepaired != nil {
		r := *h.lastRepaired
		out.LastRepaired = &dto.MemberMaterialReplicaRepaired{
			Code:          messages.ErrorClusterMaterialReplicaRepaired,
			Digest:        r.Digest,
			Reason:        r.Reason,
			ExpectedBytes: r.ExpectedBytes,
			ObservedBytes: r.ObservedBytes,
			Count:         h.repairedCount,
			RepairedAt:    r.RepairedAt,
		}
	}
	return out
}

// inspectCanonicalMaterialFile verifies an existing canonical replica under
// root without following symlinks. A regular file matching digest and size
// returns corrupt=false, absent=false; a symlink or other non-regular non-dir
// entry, wrong length, or mismatched SHA-256 returns corrupt=true with a
// structured reason so the caller can atomically replace it with verified
// incoming bytes.
func inspectCanonicalMaterialFile(root *os.Root, rel, digest string, size int64) (corrupt, absent bool, reason string, observedBytes int64, err error) {
	info, err := root.Lstat(rel)
	if errors.Is(err, os.ErrNotExist) {
		return false, true, "", 0, nil
	}
	if err != nil {
		return false, false, "", 0, err
	}
	if info.IsDir() {
		return false, false, "", 0, errors.New("published material path is a directory")
	}
	if !info.Mode().IsRegular() {
		return true, false, materialReplicaReasonNotRegular, 0, nil
	}
	if info.Size() != size {
		return true, false, materialReplicaReasonSizeMismatch, info.Size(), nil
	}
	file, err := root.Open(rel)
	if errors.Is(err, os.ErrNotExist) {
		return false, true, "", 0, nil
	}
	if err != nil {
		return false, false, "", 0, err
	}
	defer file.Close()
	opened, err := file.Stat()
	if err != nil {
		return false, false, "", 0, err
	}
	if !opened.Mode().IsRegular() || !os.SameFile(info, opened) {
		return true, false, materialReplicaReasonNotRegular, 0, nil
	}
	hash := sha256.New()
	count, err := io.Copy(hash, io.LimitReader(file, size+1))
	if err != nil {
		return false, false, "", 0, err
	}
	if count != size {
		return true, false, materialReplicaReasonSizeMismatch, count, nil
	}
	if hex.EncodeToString(hash.Sum(nil)) != digest {
		return true, false, materialReplicaReasonDigestMismatch, count, nil
	}
	return false, false, "", count, nil
}

// classifyCanonicalCopyFailure inspects path with Lstat (without following
// symlinks) to give a stable lower_snake reason for a failed canonical copy
// verification.
func classifyCanonicalCopyFailure(path, digest string, size int64) string {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return materialReplicaReasonMissing
	}
	if err != nil || !info.Mode().IsRegular() {
		return materialReplicaReasonNotRegular
	}
	if info.Size() != size {
		return materialReplicaReasonSizeMismatch
	}
	return materialReplicaReasonDigestMismatch
}

type ownCanonicalReplicaObserverKey struct{}

func withOwnCanonicalReplicaObserver(ctx context.Context, fn func(*ownCanonicalReplicaIssue)) context.Context {
	if fn == nil {
		return ctx
	}
	return context.WithValue(ctx, ownCanonicalReplicaObserverKey{}, fn)
}

func observeOwnCanonicalReplica(ctx context.Context, issue *ownCanonicalReplicaIssue) {
	if fn, ok := ctx.Value(ownCanonicalReplicaObserverKey{}).(func(*ownCanonicalReplicaIssue)); ok && fn != nil {
		fn(issue)
	}
}

// currentMaterialReplicas returns the canonical replica integrity state this
// App shares with the closed member that lent its material service.
func (a *App) currentMaterialReplicas() *materialReplicaHealth {
	if a == nil {
		return nil
	}
	if a.lentMaterial.replicas != nil {
		return a.lentMaterial.replicas
	}
	return &a.materialReplicas
}

// materialReplicasAnswer returns this member's canonical replica integrity
// findings for authenticated /api/v1/healthz; nil when none have occurred.
func (a *App) materialReplicasAnswer() *dto.MemberMaterialReplicas {
	return a.currentMaterialReplicas().snapshot()
}

// observeOwnCanonicalReplica records a runtime verdict about this source
// member's own canonical replicas and logs a coded warning when corrupted.
func (a *App) observeOwnCanonicalReplica(issue *ownCanonicalReplicaIssue) {
	health := a.currentMaterialReplicas()
	if health == nil {
		return
	}
	if issue == nil {
		if health.clearOwnCorrupt() && a.log != nil {
			a.log.Info("source member own canonical material replicas verified again")
		}
		return
	}
	if health.recordOwnCorrupt(*issue, time.Now().UTC()) && a.log != nil {
		a.log.Warn("source member own canonical material replica failed runtime verification",
			"code", messages.ErrorClusterMaterialOwnReplicaCorrupt,
			"digest", issue.Digest,
			"class", issue.Class,
			"path", issue.Path,
			"reason", issue.Reason,
			"expected_bytes", issue.ExpectedBytes,
		)
	}
}

func recordAndLogMaterialRepair(ctx context.Context, repairs *materialReplicaHealth, log *slog.Logger, repair materialReplicaRepair) {
	count := uint64(1)
	if repairs != nil {
		count = repairs.recordRepair(repair)
	}
	if log != nil {
		log.WarnContext(ctx, "repaired corrupted canonical material replica",
			"code", messages.ErrorClusterMaterialReplicaRepaired,
			"digest", repair.Digest,
			"reason", repair.Reason,
			"expected_bytes", repair.ExpectedBytes,
			"observed_bytes", repair.ObservedBytes,
			"count", count,
		)
	}
}

// publishCanonicalMaterial links tempRel to finalRel under root; if finalRel
// already exists and is corrupted (wrong length, wrong digest, or non-regular
// such as a symlink), it atomically replaces it via root.Rename without
// following symlinks.
func publishCanonicalMaterial(root *os.Root, tempRel, digest string, count int64) (renamed bool, repaired *materialReplicaRepair, stage string, err error) {
	finalRel := digest[:2] + "/" + digest
	if err := root.Link(tempRel, finalRel); err != nil {
		if !errors.Is(err, os.ErrExist) {
			return false, nil, "publish", err
		}
		corrupt, absent, reason, observedBytes, inspectErr := inspectCanonicalMaterialFile(root, finalRel, digest, count)
		if inspectErr != nil {
			return false, nil, "existing_file", inspectErr
		}
		if absent || corrupt {
			if err := root.Rename(tempRel, finalRel); err != nil {
				return false, nil, "repair_replace", err
			}
			if corrupt {
				repaired = &materialReplicaRepair{
					Digest:        digest,
					Reason:        reason,
					ExpectedBytes: count,
					ObservedBytes: observedBytes,
					RepairedAt:    time.Now().UTC(),
				}
			}
			return true, repaired, "repair_replace", nil
		}
	}
	return false, nil, "publish", nil
}
