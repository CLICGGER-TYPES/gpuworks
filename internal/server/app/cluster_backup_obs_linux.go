//go:build linux && dqlite

package app

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"gpuworks.ai/gpuworks/internal/server/cluster"
	"gpuworks.ai/gpuworks/internal/server/cluster/identity"
	"gpuworks.ai/gpuworks/internal/server/enrollment"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/obsreplica"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/sqliteutil"
)

var sqliteFileMagic = []byte("SQLite format 3\x00")

// clusterBackupExcludedList returns the manifest's Excluded notes for a v2
// backup depending on whether observability databases were explicitly excluded.
func clusterBackupExcludedList(excludeObs bool) []string {
	out := []string{
		"batch-files: the partial results of running batches and unfinished uploads",
		"agent-upgrades: rebuilt from the executable",
		"the other members' keys: they join the restored cluster again",
	}
	if excludeObs {
		out = append(out, "logs.db, metrics.db, stats.db, ux.db: excluded by --exclude-observability")
	}
	return out
}

type clusterBackupObsPlan struct {
	entries []clusterBackupEntry
	missing []ClusterBackupMissingObservability
}

// clusterBackupPrepareObservability collects compacted online SQLite snapshots
// of metrics.db, logs.db, ux.db, and stats.db from this member and every
// reachable cluster peer into scratch within options.ObservabilityMaxBytes,
// ordered by obsreplica.PriorityOrder (stats -> ux -> metrics -> logs).
//
// In accordance with ADR 0148 / ADR 0155, peer failures, low disk headroom,
// snapshot errors, or byte-cap omissions never fail the core cluster backup;
// they are recorded in plan.missing. Only cancellation of the parent ctx fails.
func clusterBackupPrepareObservability(
	ctx context.Context,
	dataDir, scratch string,
	st *store.Store,
	bundle *enrollmentBundle,
	clusterID, memberKey, memberAddress string,
	members []cluster.Member,
	opts ClusterBackupOptions,
	fetchDeadline time.Time,
) (clusterBackupObsPlan, error) {
	var plan clusterBackupObsPlan
	if opts.ExcludeObservability {
		return plan, nil
	}
	maxBytes := opts.ObservabilityMaxBytes
	if maxBytes <= 0 {
		maxBytes = DefaultClusterBackupObservabilityMaxBytes
	}

	selfID, remotePeers, err := clusterBackupRemotePeers(ctx, st, clusterID, memberKey, members)
	if err != nil {
		return plan, err
	}
	if selfID == 0 {
		for _, m := range members {
			if m.Address == memberAddress && m.ID != 0 {
				selfID = m.ID
				break
			}
		}
		if selfID == 0 && len(members) == 1 {
			selfID = members[0].ID
		}
	}

	peerByID := make(map[uint64]store.ClusterTransportMember, len(remotePeers))
	for _, peer := range remotePeers {
		peerByID[peer.ID] = peer
	}

	activeSet := make(map[uint64]bool, len(members)+1)
	memberIDs := make([]uint64, 0, len(members)+1)
	for _, m := range members {
		if m.ID != 0 && !activeSet[m.ID] {
			activeSet[m.ID] = true
			memberIDs = append(memberIDs, m.ID)
		}
	}
	if selfID != 0 && !activeSet[selfID] {
		activeSet[selfID] = true
		memberIDs = append(memberIDs, selfID)
	}
	slices.Sort(memberIDs)

	// Any departed origin already sitting in local obs-replicas/ is archived
	// too so repeated backup -> restore cycles preserve prior restored history.
	departedOrigins, _ := obsreplica.ListOrigins(dataDir)
	var extraOrigins []uint64
	for _, id := range departedOrigins {
		if !activeSet[id] {
			extraOrigins = append(extraOrigins, id)
		}
	}

	fetchCtx := ctx
	var cancelFetch context.CancelFunc = func() {}
	if !fetchDeadline.IsZero() {
		fetchCtx, cancelFetch = context.WithDeadline(ctx, fetchDeadline)
	}
	defer cancelFetch()

	obsScratch := filepath.Join(scratch, "observability")
	if err := os.MkdirAll(obsScratch, 0o700); err != nil {
		return plan, err
	}

	var usedBytes int64
	unreachablePeers := make(map[uint64]bool)

	recordMissing := func(memberID uint64, storeName, code string) {
		plan.missing = append(plan.missing, ClusterBackupMissingObservability{
			MemberID: memberID,
			Store:    storeName,
			Code:     code,
		})
	}
	addArchived := func(memberID uint64, filename, path string, size int64) {
		usedBytes += size
		plan.entries = append(plan.entries, clusterBackupEntry{
			name: clusterBackupObservabilityName(memberID, filename),
			path: path,
		})
	}

	// Collect in strict cluster-wide store priority: stats -> ux -> metrics -> logs.
	for _, storeName := range obsreplica.PriorityOrder {
		filename, _ := obsreplica.ValidStore(storeName)
		for _, memberID := range memberIDs {
			if err := ctx.Err(); err != nil {
				return plan, err
			}
			remaining := maxBytes - usedBytes
			destPath := filepath.Join(obsScratch, fmt.Sprintf("member-%d", memberID), filename)

			if memberID == selfID {
				srcPath := filepath.Join(dataDir, filename)
				size, code, present := snapshotLocalObsDB(fetchCtx, srcPath, obsScratch, destPath, remaining)
				if !present {
					continue
				}
				if code != "" {
					recordMissing(memberID, storeName, code)
					continue
				}
				addArchived(memberID, filename, destPath, size)
				continue
			}

			peer, hasPeer := peerByID[memberID]
			if !hasPeer || bundle == nil || unreachablePeers[memberID] || fetchCtx.Err() != nil {
				if fbSize, fbCode, fbPresent := fallbackReplica(ctx, fetchCtx, dataDir, obsScratch, bundle, peerByID, unreachablePeers, memberID, storeName, destPath, remaining); fbPresent {
					if fbCode != "" {
						recordMissing(memberID, storeName, fbCode)
					} else {
						addArchived(memberID, filename, destPath, fbSize)
					}
					continue
				}
				recordMissing(memberID, storeName, messages.ErrorClusterBackupObservabilityPeerUnavailable)
				continue
			}

			if remaining <= 0 {
				recordMissing(memberID, storeName, messages.ErrorClusterBackupObservabilityOverCap)
				continue
			}

			size, code, present, unreachable := fetchPeerObsSnapshot(fetchCtx, bundle, peer, 0, storeName, destPath, remaining)
			if err := ctx.Err(); err != nil {
				return plan, err
			}
			if unreachable {
				unreachablePeers[memberID] = true
				if fbSize, fbCode, fbPresent := fallbackReplica(ctx, fetchCtx, dataDir, obsScratch, bundle, peerByID, unreachablePeers, memberID, storeName, destPath, remaining); fbPresent {
					if fbCode != "" {
						recordMissing(memberID, storeName, fbCode)
					} else {
						addArchived(memberID, filename, destPath, fbSize)
					}
					continue
				}
				recordMissing(memberID, storeName, messages.ErrorClusterBackupObservabilityPeerUnavailable)
				continue
			}
			if !present {
				continue
			}
			if code != "" {
				recordMissing(memberID, storeName, code)
				continue
			}
			addArchived(memberID, filename, destPath, size)
		}

		// Archive departed local shadow origins (metrics, logs, ux only).
		if _, isRep := obsreplica.ValidReplicaStore(storeName); !isRep {
			continue
		}
		for _, originID := range extraOrigins {
			if err := ctx.Err(); err != nil {
				return plan, err
			}
			repPath, err := obsreplica.StorePath(dataDir, originID, storeName)
			if err != nil {
				continue
			}
			remaining := maxBytes - usedBytes
			destPath := filepath.Join(obsScratch, fmt.Sprintf("member-%d", originID), filename)
			size, code, present := snapshotLocalObsDB(fetchCtx, repPath, obsScratch, destPath, remaining)
			if !present {
				continue
			}
			if code != "" {
				recordMissing(originID, storeName, code)
				continue
			}
			addArchived(originID, filename, destPath, size)
		}
	}

	sort.Slice(plan.entries, func(i, j int) bool { return plan.entries[i].name < plan.entries[j].name })
	sort.Slice(plan.missing, func(i, j int) bool {
		if plan.missing[i].MemberID != plan.missing[j].MemberID {
			return plan.missing[i].MemberID < plan.missing[j].MemberID
		}
		if plan.missing[i].Store != plan.missing[j].Store {
			return plan.missing[i].Store < plan.missing[j].Store
		}
		return plan.missing[i].Code < plan.missing[j].Code
	})
	plan.missing = slices.Compact(plan.missing)
	return plan, nil
}

func snapshotLocalObsDB(ctx context.Context, srcPath, scratchDir, destPath string, remaining int64) (size int64, code string, present bool) {
	info, err := os.Stat(srcPath)
	if errors.Is(err, os.ErrNotExist) {
		return 0, "", false
	}
	if err != nil || !info.Mode().IsRegular() {
		return 0, messages.ErrorClusterBackupObservabilitySnapshotFailed, true
	}
	if remaining <= 0 {
		return 0, messages.ErrorClusterBackupObservabilityOverCap, true
	}
	var opts sqliteutil.SnapshotOptions
	if clusterObsSnapshotOptions != nil {
		opts = clusterObsSnapshotOptions()
	}
	opts.MaxBytes = remaining
	snapPath, snapSize, cleanup, err := sqliteutil.SnapshotFile(ctx, srcPath, scratchDir, opts)
	if err != nil {
		switch {
		case errors.Is(err, os.ErrNotExist):
			return 0, "", false
		case errors.Is(err, sqliteutil.ErrInsufficientHeadroom):
			return 0, messages.ErrorClusterBackupObservabilityLowDisk, true
		case errors.Is(err, sqliteutil.ErrSnapshotTooLarge):
			return 0, messages.ErrorClusterBackupObservabilityOverCap, true
		default:
			return 0, messages.ErrorClusterBackupObservabilitySnapshotFailed, true
		}
	}
	defer func() { _ = cleanup() }()
	if err := os.MkdirAll(filepath.Dir(destPath), 0o700); err != nil {
		return 0, messages.ErrorClusterBackupObservabilitySnapshotFailed, true
	}
	if err := os.Rename(snapPath, destPath); err != nil {
		return 0, messages.ErrorClusterBackupObservabilitySnapshotFailed, true
	}
	return snapSize, "", true
}

// fallbackReplica tries local obs-replicas/<memberID>/ first and, if absent,
// asks surviving reachable peers for their live shadow replica of memberID
// (ADR 0155 decision 3).
func fallbackReplica(
	parentCtx, fetchCtx context.Context,
	dataDir, obsScratch string,
	bundle *enrollmentBundle,
	peerByID map[uint64]store.ClusterTransportMember,
	unreachablePeers map[uint64]bool,
	memberID uint64,
	storeName, destPath string,
	remaining int64,
) (size int64, code string, present bool) {
	if sz, c, ok := fallbackLocalReplica(parentCtx, dataDir, obsScratch, memberID, storeName, destPath, remaining); ok {
		return sz, c, true
	}
	if bundle == nil || fetchCtx.Err() != nil {
		return 0, "", false
	}
	if _, isRep := obsreplica.ValidReplicaStore(storeName); !isRep {
		return 0, "", false
	}
	peerIDs := make([]uint64, 0, len(peerByID))
	for pid := range peerByID {
		if pid != memberID && !unreachablePeers[pid] {
			peerIDs = append(peerIDs, pid)
		}
	}
	slices.Sort(peerIDs)
	var lastErrCode string
	for _, pid := range peerIDs {
		if remaining <= 0 {
			return 0, messages.ErrorClusterBackupObservabilityOverCap, true
		}
		sz, c, ok, unreachable := fetchPeerObsSnapshot(fetchCtx, bundle, peerByID[pid], memberID, storeName, destPath, remaining)
		if unreachable {
			unreachablePeers[pid] = true
			continue
		}
		if ok && c == "" {
			return sz, "", true
		}
		if ok && c != "" && lastErrCode == "" {
			lastErrCode = c
		}
	}
	if lastErrCode != "" {
		return 0, lastErrCode, true
	}
	return 0, "", false
}

// fallbackLocalReplica snapshots this member's local live replica of an
// offline active peer (metrics, logs, ux only). It refuses .restored
// prior-generation snapshots so an offline live peer is never silently
// replaced by history from before a previous cluster restore, and uses a fresh
// local snapshot context derived from parentCtx rather than an expired remote
// fetch context.
func fallbackLocalReplica(parentCtx context.Context, dataDir, obsScratch string, memberID uint64, storeName, destPath string, remaining int64) (size int64, code string, present bool) {
	if parentCtx.Err() != nil {
		return 0, "", false
	}
	if _, isRep := obsreplica.ValidReplicaStore(storeName); !isRep {
		return 0, "", false
	}
	if obsreplica.IsRestoredOrigin(dataDir, memberID) {
		return 0, "", false
	}
	repPath, err := obsreplica.StorePath(dataDir, memberID, storeName)
	if err != nil {
		return 0, "", false
	}
	localCtx, cancel := context.WithTimeout(parentCtx, clusterObsSnapshotTimeout)
	defer cancel()
	return snapshotLocalObsDB(localCtx, repPath, obsScratch, destPath, remaining)
}

// memberObsSnapshotClient builds a pinned mTLS HTTP client for peer
// POST /_cluster/observability/snapshot calls. Unlike memberMaterialClient,
// it sets ResponseHeaderTimeout to 0 and imposes no 15s idle socket read
// deadline so online VACUUM INTO on large SQLite databases is bounded solely
// by the caller's request context.
func memberObsSnapshotClient(bundle *enrollmentBundle, origin, expectedKey string) (*http.Client, error) {
	if bundle == nil || !bundle.hasCertificate() || bundle.trust == nil || expectedKey == "" {
		return nil, errors.New("observability snapshot peer requires local member identity and target key")
	}
	u, err := url.Parse(origin)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || u.RawPath != "" || (u.Path != "" && u.Path != "/") {
		return nil, errors.New("observability snapshot peer requires an exact HTTPS origin")
	}
	config, err := identity.EnrollmentTLSConfig(bundle.info.ClusterID, bundle.info.CAFingerprint, u.Hostname())
	if err != nil {
		return nil, err
	}
	config.GetClientCertificate = bundle.getClientCertificate
	verifyOrigin := config.VerifyConnection
	config.VerifyConnection = func(state tls.ConnectionState) error {
		if err := verifyOrigin(state); err != nil {
			return err
		}
		if len(state.PeerCertificates) == 0 {
			return errors.New("observability snapshot peer did not present a member certificate")
		}
		key, err := bundle.trust.VerifyMember(state.PeerCertificates[0], time.Now().UTC())
		if err != nil {
			return err
		}
		if key != expectedKey {
			return errors.New("observability snapshot peer certificate differs from current membership")
		}
		return nil
	}
	dialer := &net.Dialer{Timeout: 5 * time.Second, KeepAlive: 30 * time.Second}
	return &http.Client{
		Timeout: 0,
		Transport: &http.Transport{
			TLSClientConfig:       config,
			DialContext:           dialer.DialContext,
			TLSHandshakeTimeout:   5 * time.Second,
			ResponseHeaderTimeout: 0,
			DisableCompression:    true,
		},
	}, nil
}

func fetchPeerObsSnapshot(
	ctx context.Context,
	bundle *enrollmentBundle,
	peer store.ClusterTransportMember,
	originID uint64,
	storeName, destPath string,
	remaining int64,
) (size int64, code string, present bool, unreachable bool) {
	client, err := memberObsSnapshotClient(bundle, peer.EnrollmentOrigin, peer.KeyFingerprint)
	if err != nil {
		return 0, messages.ErrorClusterBackupObservabilityPeerUnavailable, true, true
	}
	defer client.CloseIdleConnections()

	payload, err := json.Marshal(enrollment.ClusterObservabilitySnapshotRequest{
		Store:    storeName,
		OriginID: originID,
		MaxBytes: remaining,
	})
	if err != nil {
		return 0, messages.ErrorClusterBackupObservabilitySnapshotFailed, true, false
	}
	endpoint := strings.TrimRight(peer.EnrollmentOrigin, "/") + enrollment.ClusterObservabilitySnapshotPath
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return 0, messages.ErrorClusterBackupObservabilityPeerUnavailable, true, true
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return 0, messages.ErrorClusterBackupObservabilityPeerUnavailable, true, true
	}
	defer func() { _ = resp.Body.Close() }()

	switch resp.StatusCode {
	case http.StatusOK:
		if originID > 0 {
			// Guard against an older peer that ignores unknown origin_id and
			// returns its own primary database instead of a shadow replica.
			if resp.Header.Get(enrollment.ClusterObservabilityOriginHeader) != fmt.Sprintf("%d", originID) {
				return 0, "", false, false
			}
		}
	case http.StatusNotFound:
		return 0, "", false, false
	case http.StatusRequestEntityTooLarge:
		return 0, messages.ErrorClusterBackupObservabilityOverCap, true, false
	case http.StatusInsufficientStorage:
		return 0, messages.ErrorClusterBackupObservabilityLowDisk, true, false
	case http.StatusTooManyRequests, http.StatusServiceUnavailable:
		return 0, messages.ErrorClusterBackupObservabilitySnapshotFailed, true, false
	default:
		return 0, messages.ErrorClusterBackupObservabilitySnapshotFailed, true, false
	}

	if resp.ContentLength > remaining {
		return 0, messages.ErrorClusterBackupObservabilityOverCap, true, false
	}
	if err := os.MkdirAll(filepath.Dir(destPath), 0o700); err != nil {
		return 0, messages.ErrorClusterBackupObservabilitySnapshotFailed, true, false
	}
	tmp, err := os.CreateTemp(filepath.Dir(destPath), ".obs-fetch-")
	if err != nil {
		return 0, messages.ErrorClusterBackupObservabilitySnapshotFailed, true, false
	}
	tmpPath := tmp.Name()
	success := false
	defer func() {
		if !success {
			_ = tmp.Close()
			_ = os.Remove(tmpPath)
		}
	}()
	if err := tmp.Chmod(0o600); err != nil {
		return 0, messages.ErrorClusterBackupObservabilitySnapshotFailed, true, false
	}

	written, copyErr := io.Copy(tmp, io.LimitReader(resp.Body, remaining+1))
	if copyErr != nil {
		return 0, messages.ErrorClusterBackupObservabilitySnapshotFailed, true, false
	}
	if written > remaining {
		return 0, messages.ErrorClusterBackupObservabilityOverCap, true, false
	}
	if resp.ContentLength >= 0 && written != resp.ContentLength {
		return 0, messages.ErrorClusterBackupObservabilitySnapshotFailed, true, false
	}
	if written < int64(len(sqliteFileMagic)) {
		return 0, messages.ErrorClusterBackupObservabilitySnapshotFailed, true, false
	}
	if _, err := tmp.Seek(0, io.SeekStart); err != nil {
		return 0, messages.ErrorClusterBackupObservabilitySnapshotFailed, true, false
	}
	var magic [16]byte
	if _, err := io.ReadFull(tmp, magic[:]); err != nil || !bytes.Equal(magic[:], sqliteFileMagic) {
		return 0, messages.ErrorClusterBackupObservabilitySnapshotFailed, true, false
	}
	if err := tmp.Close(); err != nil {
		return 0, messages.ErrorClusterBackupObservabilitySnapshotFailed, true, false
	}
	if err := os.Rename(tmpPath, destPath); err != nil {
		return 0, messages.ErrorClusterBackupObservabilitySnapshotFailed, true, false
	}
	success = true
	return written, "", true, false
}
