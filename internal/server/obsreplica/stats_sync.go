package obsreplica

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"

	"gpuworks.ai/gpuworks/internal/server/statsdb"
)

var sqliteHeaderMagic = []byte("SQLite format 3\x00")

// SyncStatsOnce fetches compacted stats.db snapshots from reachable peers and
// deterministically merges them into local stats.db via statsdb.MergeFrom
// (ADR 0155 decision 1).
func (r *Replicator) SyncStatsOnce(ctx context.Context) error {
	if r == nil || r.cfg.Stats == nil || r.cfg.SelfID == nil || r.cfg.Members == nil || r.cfg.Send == nil {
		return nil
	}
	selfID := r.cfg.SelfID()
	if selfID == 0 {
		return nil
	}
	members, err := r.cfg.Members(ctx)
	if err != nil {
		return err
	}
	peers := RingTargets(members, selfID)
	if len(peers) == 0 {
		return nil
	}
	timeout := max(r.cfg.PerCallTimeout, statsSnapshotTimeout)
	var errs []error
	mergedAny := false
	for _, peerID := range peers {
		if err := ctx.Err(); err != nil {
			return err
		}
		callCtx, cancel := context.WithTimeout(ctx, timeout)
		status, body, err := r.cfg.Send(callCtx, peerID, http.MethodGet, StatsSyncPath, nil, "")
		cancel()
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if status == http.StatusNotFound {
			continue
		}
		if status != http.StatusOK {
			errs = append(errs, fmt.Errorf("peer %d stats sync returned HTTP %d", peerID, status))
			continue
		}
		if err := mergePeerStatsSnapshot(ctx, r.cfg.DataDir, r.cfg.Stats, body); err != nil {
			errs = append(errs, fmt.Errorf("merge peer %d stats: %w", peerID, err))
			continue
		}
		mergedAny = true
	}
	if mergedAny {
		r.mu.Lock()
		r.lastStatsAt = r.cfg.Now().UTC()
		r.mu.Unlock()
	}
	return errors.Join(errs...)
}

func mergePeerStatsSnapshot(ctx context.Context, dataDir string, dst *statsdb.Store, compressed []byte) error {
	raw, err := DecompressZstd(bytes.NewReader(compressed), MaxStatsSnapshotBytes)
	if err != nil {
		return err
	}
	if len(raw) < len(sqliteHeaderMagic) || !bytes.Equal(raw[:len(sqliteHeaderMagic)], sqliteHeaderMagic) {
		return errors.New("peer stats snapshot is not a valid SQLite file")
	}
	// Stage the decompressed snapshot under DataDir (falling back to os.TempDir
	// only when DataDir is unset) so large stats.db files do not fill /tmp.
	tmpDir := dataDir
	tmp, err := os.CreateTemp(tmpDir, ".stats-sync-*.db")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	defer func() {
		for _, suffix := range []string{"", "-wal", "-shm"} {
			_ = os.Remove(tmpPath + suffix)
		}
	}()
	if _, err := tmp.Write(raw); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	src, err := statsdb.Open(tmpPath)
	if err != nil {
		return err
	}
	defer func() { _ = src.Close() }()
	return dst.MergeFrom(ctx, src)
}
