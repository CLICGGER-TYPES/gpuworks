//go:build linux && dqlite

package app

import (
	"context"
	"fmt"
	"os"
	"path/filepath"

	"gpuworks.ai/gpuworks/internal/server/obsreplica"
	"gpuworks.ai/gpuworks/internal/server/statsdb"
)

// restoreClusterObservability places archived observability databases from a
// v2 cluster backup into the staged data directory (ADR 0155 decision 3):
//   - The restoring member's own archived metrics.db, logs.db, and ux.db move
//     directly to <data>/{metrics,logs,ux}.db.
//   - Every other archived member's metrics.db, logs.db, and ux.db move to
//     <data>/obs-replicas/<originID>/{metrics,logs,ux}.db with a restored
//     marker so obsfan reads them transparently without double-counting.
//   - All archived stats.db files across members are deterministically
//     MAX-merged into <data>/stats.db via statsdb.MergeInto.
func restoreClusterObservability(ctx context.Context, manifest ClusterBackupManifest, unpacked, data string, generation uint64) error {
	var selfArchivedID uint64
	for _, m := range manifest.Members {
		if m.Address == manifest.MemberAddress && m.ID != 0 {
			selfArchivedID = m.ID
			break
		}
	}
	if selfArchivedID == 0 && len(manifest.Members) == 1 {
		selfArchivedID = manifest.Members[0].ID
	}

	var statsPaths []string
	markedOrigins := make(map[uint64]bool)

	for _, f := range manifest.Files {
		memberID, storeName, ok := parseClusterBackupObservabilityName(f.Name)
		if !ok {
			continue
		}
		src := filepath.Join(unpacked, filepath.FromSlash(f.Name))
		if storeName == obsreplica.StoreStats {
			statsPaths = append(statsPaths, src)
			continue
		}
		filename, valid := obsreplica.ValidReplicaStore(storeName)
		if !valid {
			continue
		}
		if memberID == selfArchivedID {
			if err := os.Rename(src, filepath.Join(data, filename)); err != nil {
				return fmt.Errorf("restore own %s: %w", filename, err)
			}
			continue
		}
		originDir := obsreplica.OriginDir(data, memberID)
		if err := os.MkdirAll(originDir, 0o700); err != nil {
			return fmt.Errorf("create obs-replicas dir for member %d: %w", memberID, err)
		}
		if err := os.Rename(src, filepath.Join(originDir, filename)); err != nil {
			return fmt.Errorf("restore member %d %s: %w", memberID, filename, err)
		}
		if !markedOrigins[memberID] {
			if err := obsreplica.MarkRestored(originDir, generation, memberID); err != nil {
				return fmt.Errorf("mark restored obs-replicas for member %d: %w", memberID, err)
			}
			markedOrigins[memberID] = true
		}
	}

	if len(statsPaths) > 0 {
		if err := statsdb.MergeInto(ctx, filepath.Join(data, "stats.db"), statsPaths); err != nil {
			return fmt.Errorf("merge restored stats.db: %w", err)
		}
	}
	return nil
}
