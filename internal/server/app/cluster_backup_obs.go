package app

import (
	"fmt"
	"strconv"
	"strings"

	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/obsreplica"
)

// DefaultClusterBackupObservabilityMaxBytes is the default total byte budget
// for observability databases archived in a v2 cluster backup (4 GiB, ADR 0155).
const DefaultClusterBackupObservabilityMaxBytes int64 = 4 << 30

// clusterBackupMinFormat is the oldest archive format InspectClusterBackup and
// RestoreClusterMember still read.
const clusterBackupMinFormat = 1

const clusterBackupObservabilityPrefix = "observability/"

// ClusterBackupMissingObservability names one member's observability database
// omitted from a v2 cluster backup archive without failing the core backup
// (ADR 0155 decision 3).
type ClusterBackupMissingObservability struct {
	MemberID uint64 `json:"member_id,string"`
	Store    string `json:"store"`
	Code     string `json:"code"`
}

// clusterBackupObservabilityName returns the canonical archive entry name for
// one member's observability database: observability/member-<id>/<filename>.
func clusterBackupObservabilityName(memberID uint64, filename string) string {
	return fmt.Sprintf("%smember-%d/%s", clusterBackupObservabilityPrefix, memberID, filename)
}

// parseClusterBackupObservabilityName parses "observability/member-<id>/<store>.db"
// into a positive member ID and canonical store name (metrics, logs, ux, stats).
func parseClusterBackupObservabilityName(name string) (memberID uint64, storeName string, ok bool) {
	rest, hasPrefix := strings.CutPrefix(name, clusterBackupObservabilityPrefix)
	if !hasPrefix {
		return 0, "", false
	}
	dir, file, hasSlash := strings.Cut(rest, "/")
	if !hasSlash || strings.Contains(file, "/") {
		return 0, "", false
	}
	rawID, hasMemberPrefix := strings.CutPrefix(dir, "member-")
	if !hasMemberPrefix || rawID == "" {
		return 0, "", false
	}
	id, err := strconv.ParseUint(rawID, 10, 64)
	if err != nil || id == 0 || strconv.FormatUint(id, 10) != rawID {
		return 0, "", false
	}
	store, valid := obsreplica.StoreNameForFilename(file)
	if !valid {
		return 0, "", false
	}
	return id, store, true
}

func validClusterBackupObservabilityMissingCode(code string) bool {
	switch code {
	case messages.ErrorClusterBackupObservabilityPeerUnavailable,
		messages.ErrorClusterBackupObservabilityOverCap,
		messages.ErrorClusterBackupObservabilityLowDisk,
		messages.ErrorClusterBackupObservabilitySnapshotFailed:
		return true
	default:
		return false
	}
}

func validateClusterBackupObservability(manifest ClusterBackupManifest) error {
	fail := func(reason string) error { return fmt.Errorf("%w: manifest: %s", ErrClusterBackupInvalid, reason) }
	if manifest.Format < 2 {
		for _, f := range manifest.Files {
			if strings.HasPrefix(f.Name, clusterBackupObservabilityPrefix) {
				return fail(fmt.Sprintf("format %d archive cannot hold %q", manifest.Format, f.Name))
			}
		}
		if len(manifest.MissingObservability) > 0 {
			return fail(fmt.Sprintf("format %d archive cannot carry missing_observability", manifest.Format))
		}
		return nil
	}
	seen := make(map[ClusterBackupMissingObservability]bool, len(manifest.MissingObservability))
	for _, missing := range manifest.MissingObservability {
		if _, ok := obsreplica.ValidStore(missing.Store); !ok || missing.MemberID == 0 || !validClusterBackupObservabilityMissingCode(missing.Code) {
			return fail("a missing observability entry is invalid")
		}
		if seen[missing] {
			return fail("duplicate missing observability entry")
		}
		seen[missing] = true
	}
	return nil
}
