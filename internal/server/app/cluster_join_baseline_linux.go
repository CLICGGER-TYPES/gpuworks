//go:build linux && dqlite

package app

import (
	"context"
	"errors"
	"fmt"
	"gpuworks.ai/gpuworks/internal/server/materials"
	"log/slog"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/memberdata"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
)

const (
	joinBaselineMinWindowBeforeRaft = 60 * time.Second
	joinBaselineStallTimeout        = 5 * time.Minute
	joinBaselineProgressInterval    = 10 * time.Second
)

// BaselineClassRemaining is the typed per-class count carried in
// CLUSTER_JOIN_BASELINE_STALLED params (ADR 0137 decision 19).
type BaselineClassRemaining struct {
	Class string `json:"class"`
	Count int    `json:"count"`
	Bytes int64  `json:"bytes"`
}

// BaselineNoVerdictHolder describes one holder's refusal on a stalled item.
type BaselineNoVerdictHolder struct {
	MemberID string         `json:"member_id"`
	Code     string         `json:"code"`
	Params   map[string]any `json:"params,omitempty"`
}

// BaselineNoVerdictItem describes one baseline item whose fetch produced
// *memberdata.NoVerdictError.
type BaselineNoVerdictItem struct {
	Class   string                    `json:"class"`
	Key     string                    `json:"key"`
	Holders []BaselineNoVerdictHolder `json:"holders"`
}

// importClusterJoinBaseline fetches the paginated baseline from an answering
// cluster member, checks free space, imports trust-root entries first and
// data-tier entries second, and enforces the 60-second minimum remaining read
// window before StartAuthorizedDatabase (ADR 0137 decision 19).
func importClusterJoinBaseline(ctx context.Context, dataDir string, hold *clusterJoinHold, localID uint64, log *slog.Logger) error {
	if hold == nil || dataDir == "" {
		return nil
	}
	if log == nil {
		log = slog.Default()
	}
	root, err := filepath.EvalSymlinks(dataDir)
	if err != nil {
		return err
	}
	snapshot, err := hold.liveSnapshot(ctx)
	if err != nil {
		return err
	}
	// Collect all unrevoked holders at read point (ADR 0137 decision 19 precondition).
	members := make([]store.ClusterTransportMember, 0, len(snapshot.Members))
	for _, m := range snapshot.Members {
		members = append(members, store.ClusterTransportMember{
			ID:               m.ID,
			Address:          m.Address,
			Role:             m.Role,
			KeyFingerprint:   m.KeyFingerprint,
			EnrollmentOrigin: m.EnrollmentOrigin,
		})
	}
	bundle, err := joinBaselineEnrollmentBundle(root, hold)
	if err != nil {
		return err
	}
	items, totalBytes, windowDeadline, err := fetchAllBaselinePages(ctx, hold, members)
	if err != nil {
		return err
	}
	// Pre-check available disk space against total baseline bytes.
	if totalBytes > 0 {
		var stfs unix.Statfs_t
		if err := unix.Statfs(root, &stfs); err == nil {
			freeBytes := int64(stfs.Bavail) * int64(stfs.Bsize)
			if freeBytes < totalBytes {
				return messages.NewProductError(
					messages.ErrorClusterJoinBaselineNoSpace,
					fmt.Sprintf("not enough free disk space for baseline import: need %d bytes, %d bytes available", totalBytes, freeBytes),
					map[string]any{"need_bytes": totalBytes, "free_bytes": freeBytes},
				)
			}
		}
	}

	replicasRoot := filepath.Join(root, "material-replicas")
	if err := os.MkdirAll(replicasRoot, 0o700); err != nil {
		return err
	}
	receiver, err := materials.NewPreJoinReceiver(replicasRoot)
	if err != nil {
		return err
	}

	pending := items
	fetchedCount := 0
	skippedCount := 0
	var fetchedBytes int64
	lastProgress := time.Now()
	lastLog := time.Now()
	stallBudget := joinBaselineStallTimeout

	for len(pending) > 0 {
		if err := ctx.Err(); err != nil {
			return err
		}
		var nextPending []dto.ClusterBaselineItem
		var noVerdicts []BaselineNoVerdictItem
		progressed := false

		for i, item := range pending {
			if err := ctx.Err(); err != nil {
				return err
			}
			if alreadyPresentBaselineItem(ctx, root, replicasRoot, item) {
				fetchedCount++
				fetchedBytes += item.Size
				progressed = true
				lastProgress = time.Now()
				continue
			}
			holderRefusals, fetchErr := fetchOneBaselineItem(ctx, root, bundle, receiver, localID, members, item)
			if fetchErr == nil {
				fetchedCount++
				fetchedBytes += item.Size
				progressed = true
				lastProgress = time.Now()
			} else if errors.Is(fetchErr, syscall.ENOSPC) {
				freeBytes := availableDirBytes(root)
				return messages.WrapProductError(
					messages.ErrorClusterJoinBaselineNoSpace,
					fmt.Sprintf("disk full during baseline import: need %d bytes, %d bytes available", item.Size, freeBytes),
					map[string]any{"need_bytes": item.Size, "free_bytes": freeBytes},
					fetchErr,
				)
			} else {
				var forbidden *memberdata.ReadForbiddenError
				if errors.As(fetchErr, &forbidden) {
					remaining := remainingBaselineSlice(nextPending, pending[i:])
					if !windowDeadline.IsZero() && time.Now().After(windowDeadline) {
						return messages.WrapProductError(
							messages.ErrorClusterJoinAdmissionExpired,
							"join admission read window expired during baseline import",
							map[string]any{
								"window_seconds":  max(int64(0), int64(time.Until(windowDeadline)/time.Second)),
								"fetched":         fetchedCount,
								"remaining":       len(remaining),
								"remaining_bytes": sumBaselineBytes(remaining),
							},
							fetchErr,
						)
					}
					return messages.WrapProductError(messages.ErrorMaterialReadForbidden, "material read forbidden during baseline import", nil, fetchErr)
				}
				var notHeld *memberdata.NotHeldError
				if errors.As(fetchErr, &notHeld) || errors.Is(fetchErr, materials.ErrNotHeld) {
					// Data-tier items not held by any reachable unrevoked member
					// are cluster-wide degradation gaps and do not block join;
					// trust-root items cannot be skipped (ADR 0137 decision 19).
					if !isBaselineTrustRoot(item.Class) {
						skippedCount++
						progressed = true
						lastProgress = time.Now()
						continue
					}
				}
				// NoVerdictError or trust-root retry: keep in pending.
				nextPending = append(nextPending, item)
				var nv *memberdata.NoVerdictError
				if errors.As(fetchErr, &nv) {
					noVerdicts = append(noVerdicts, BaselineNoVerdictItem{
						Class:   item.Class,
						Key:     item.Key,
						Holders: holderRefusals,
					})
				}
			}

			if time.Since(lastLog) >= joinBaselineProgressInterval {
				lastLog = time.Now()
				remSlice := remainingBaselineSlice(nextPending, pending[i+1:])
				remWin := int64(0)
				if !windowDeadline.IsZero() {
					remWin = max(int64(0), int64(time.Until(windowDeadline)/time.Second))
				}
				log.InfoContext(ctx, "cluster join baseline import progress",
					"fetched", fetchedCount, "skipped", skippedCount, "fetched_bytes", fetchedBytes,
					"remaining", len(remSlice), "remaining_bytes", sumBaselineBytes(remSlice),
					"window_remaining_seconds", remWin)
			}
		}

		pending = nextPending
		if len(pending) == 0 {
			break
		}
		if !progressed && time.Since(lastProgress) >= stallBudget {
			return baselineStalledError(fetchedCount, pending, noVerdicts)
		}
		if !windowDeadline.IsZero() && time.Now().After(windowDeadline) {
			return messages.NewProductError(
				messages.ErrorClusterJoinAdmissionExpired,
				"join admission read window expired during baseline import",
				map[string]any{
					"window_seconds":  max(int64(0), int64(time.Until(windowDeadline)/time.Second)),
					"fetched":         fetchedCount,
					"remaining":       len(pending),
					"remaining_bytes": sumBaselineBytes(pending),
				},
			)
		}
		timer := time.NewTimer(500 * time.Millisecond)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}

	// Enforce minimum 60-second remaining read window before starting Raft
	// (ADR 0137 decision 19).
	if !windowDeadline.IsZero() && time.Until(windowDeadline) < joinBaselineMinWindowBeforeRaft {
		return messages.NewProductError(
			messages.ErrorClusterJoinAdmissionExpired,
			"less than 60 seconds remain in the join admission read window before starting the database member",
			map[string]any{
				"window_seconds":  max(int64(0), int64(time.Until(windowDeadline)/time.Second)),
				"fetched":         fetchedCount,
				"remaining":       0,
				"remaining_bytes": int64(0),
			},
		)
	}
	return nil
}

func remainingBaselineSlice(nextPending, rest []dto.ClusterBaselineItem) []dto.ClusterBaselineItem {
	out := make([]dto.ClusterBaselineItem, 0, len(nextPending)+len(rest))
	out = append(out, nextPending...)
	out = append(out, rest...)
	return out
}

func isBaselineTrustRoot(class string) bool {
	return class == baselineManifestClass || class == string(memberdata.ClassSSHHostKeys) || class == string(memberdata.ClassAgentOverride)
}

func availableDirBytes(dir string) int64 {
	var stfs unix.Statfs_t
	if err := unix.Statfs(dir, &stfs); err != nil {
		return 0
	}
	return int64(stfs.Bavail) * int64(stfs.Bsize)
}

func sumBaselineBytes(items []dto.ClusterBaselineItem) int64 {
	var total int64
	for _, item := range items {
		if item.Size > 0 {
			total += item.Size
		}
	}
	return total
}

func baselineStalledError(fetched int, remaining []dto.ClusterBaselineItem, noVerdicts []BaselineNoVerdictItem) error {
	byClass := map[string]*BaselineClassRemaining{}
	for _, item := range remaining {
		entry := byClass[item.Class]
		if entry == nil {
			entry = &BaselineClassRemaining{Class: item.Class}
			byClass[item.Class] = entry
		}
		entry.Count++
		if item.Size > 0 {
			entry.Bytes += item.Size
		}
	}
	classes := make([]BaselineClassRemaining, 0, len(byClass))
	for _, entry := range byClass {
		classes = append(classes, *entry)
	}
	return messages.NewProductError(
		messages.ErrorClusterJoinBaselineStalled,
		fmt.Sprintf("baseline import stalled with %d items remaining", len(remaining)),
		map[string]any{
			"fetched":         fetched,
			"remaining":       len(remaining),
			"remaining_bytes": sumBaselineBytes(remaining),
			"classes":         classes,
			"no_verdict":      noVerdicts,
		},
	)
}
