// Package obsreplica manages per-origin shadow SQLite observability databases
// stored under <dataDir>/obs-replicas/<origin-member-id>/{metrics,logs,ux}.db
// (ADR 0155). Keeping each origin's history isolated preserves log row IDs,
// request cursors, and exact aggregate sums without double-counting live
// members.
package obsreplica

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
)

// DirName is the top-level directory under a member's data directory that
// holds per-origin observability shadow databases (registered in memberdata).
const DirName = "obs-replicas"

// RestoredMarkerFile marks an origin directory populated by an offline cluster
// restore from a previous cluster generation whose members were revoked and
// rejoin from empty data directories.
const RestoredMarkerFile = ".restored"

// Store names used on the wire, in backup manifests, and inside obs-replicas/.
const (
	StoreMetrics = "metrics"
	StoreLogs    = "logs"
	StoreUX      = "ux"
	StoreStats   = "stats"
)

// PriorityOrder is the canonical backup collection order within the
// ObservabilityMaxBytes budget (ADR 0155 decision 3).
var PriorityOrder = []string{StoreStats, StoreUX, StoreMetrics, StoreLogs}

// ReplicaStores are the per-origin stores stored under obs-replicas/<origin>/.
var ReplicaStores = []string{StoreMetrics, StoreLogs, StoreUX}

// ValidStore maps a canonical observability store name (metrics, logs, ux,
// stats) to its SQLite filename.
func ValidStore(name string) (string, bool) {
	switch name {
	case StoreMetrics:
		return "metrics.db", true
	case StoreLogs:
		return "logs.db", true
	case StoreUX:
		return "ux.db", true
	case StoreStats:
		return "stats.db", true
	default:
		return "", false
	}
}

// ValidReplicaStore maps a shadow replica store name (metrics, logs, ux) to
// its SQLite filename under obs-replicas/<origin>/.
func ValidReplicaStore(name string) (string, bool) {
	switch name {
	case StoreMetrics:
		return "metrics.db", true
	case StoreLogs:
		return "logs.db", true
	case StoreUX:
		return "ux.db", true
	default:
		return "", false
	}
}

// StoreNameForFilename returns the canonical store name for a SQLite filename.
func StoreNameForFilename(filename string) (string, bool) {
	switch filename {
	case "metrics.db":
		return StoreMetrics, true
	case "logs.db":
		return StoreLogs, true
	case "ux.db":
		return StoreUX, true
	case "stats.db":
		return StoreStats, true
	default:
		return "", false
	}
}

// ParseOriginID parses a canonical positive base-10 member ID directory name.
func ParseOriginID(name string) (uint64, bool) {
	if name == "" {
		return 0, false
	}
	id, err := strconv.ParseUint(name, 10, 64)
	if err != nil || id == 0 || strconv.FormatUint(id, 10) != name {
		return 0, false
	}
	return id, true
}

// RootDir returns <dataDir>/obs-replicas.
func RootDir(dataDir string) string {
	return filepath.Join(dataDir, DirName)
}

// OriginDir returns <dataDir>/obs-replicas/<originID>.
func OriginDir(dataDir string, originID uint64) string {
	return filepath.Join(dataDir, DirName, strconv.FormatUint(originID, 10))
}

// StorePath returns <dataDir>/obs-replicas/<originID>/<store>.db after
// validating both originID and storeName.
func StorePath(dataDir string, originID uint64, storeName string) (string, error) {
	if originID == 0 {
		return "", errors.New("origin member ID must be positive")
	}
	filename, ok := ValidReplicaStore(storeName)
	if !ok {
		return "", fmt.Errorf("unknown observability replica store %q", storeName)
	}
	return filepath.Join(OriginDir(dataDir, originID), filename), nil
}

// ListOrigins returns the sorted positive origin member IDs present under
// <dataDir>/obs-replicas/. A missing directory returns nil, nil.
func ListOrigins(dataDir string) ([]uint64, error) {
	entries, err := os.ReadDir(RootDir(dataDir))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var ids []uint64
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		if id, ok := ParseOriginID(entry.Name()); ok {
			ids = append(ids, id)
		}
	}
	slices.Sort(ids)
	return ids, nil
}

type restoredMarker struct {
	RestoredGeneration uint64 `json:"restored_generation"`
	ArchivedMemberID   uint64 `json:"archived_member_id"`
}

// MarkRestored records that originDir holds a pre-restore snapshot archived
// from a previous cluster generation.
func MarkRestored(originDir string, generation, archivedMemberID uint64) error {
	raw, err := json.Marshal(restoredMarker{
		RestoredGeneration: generation,
		ArchivedMemberID:   archivedMemberID,
	})
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(originDir, RestoredMarkerFile), raw, 0o600)
}

// IsRestoredOrigin reports whether originID's shadow directory was placed by a
// cluster restore.
func IsRestoredOrigin(dataDir string, originID uint64) bool {
	info, err := os.Stat(filepath.Join(OriginDir(dataDir, originID), RestoredMarkerFile))
	return err == nil && info.Mode().IsRegular()
}
