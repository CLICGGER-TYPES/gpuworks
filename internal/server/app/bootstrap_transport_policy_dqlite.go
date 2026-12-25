//go:build linux && dqlite

package app

import (
	"context"
	"log/slog"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"gpuworks.ai/gpuworks/internal/server/cluster/identity"
	"gpuworks.ai/gpuworks/internal/server/enrollment"
	"gpuworks.ai/gpuworks/internal/server/store"
)

const (
	bootstrapPolicyInitialDelay    = 500 * time.Millisecond
	bootstrapPolicyRefreshInterval = time.Second
	bootstrapPolicyRoundTimeout    = 3 * time.Second
)

type joinedTransportPolicyOwner interface {
	TransportPolicySnapshot() (identity.TransportPolicy, error)
	ApplyTransportPolicySnapshot(identity.TransportPolicy) (identity.TransportPolicy, error)
}

func clusterPeerOriginsPath(dataDir string) string {
	return filepath.Join(dataDir, "cluster-peer-origins.json")
}

// newPeerOriginsPersister returns a store transport-admissions observer that
// keeps cluster-peer-origins.json up to date with active members' HTTPS
// enrollment origins. Unchanged snapshots skip all disk I/O.
func newPeerOriginsPersister(dataDir string, log *slog.Logger) func(store.ClusterIdentity, []store.ClusterAdmission) {
	if dataDir == "" {
		return nil
	}
	if log == nil {
		log = slog.Default()
	}
	path := clusterPeerOriginsPath(dataDir)
	var (
		mu       sync.Mutex
		last     enrollment.PeerOriginsFile
		haveLast bool
	)
	return func(expected store.ClusterIdentity, admissions []store.ClusterAdmission) {
		peers := make([]enrollment.PeerOrigin, 0, len(admissions))
		for _, admission := range admissions {
			if admission.RevokedAt != nil {
				continue
			}
			if !enrollment.CanonicalEnrollmentOrigin(admission.EnrollmentOrigin) {
				continue
			}
			peers = append(peers, enrollment.PeerOrigin{
				KeyFingerprint:   admission.KeyFingerprint,
				EnrollmentOrigin: admission.EnrollmentOrigin,
			})
		}
		normalized, err := enrollment.NormalizePeerOrigins(enrollment.PeerOriginsFile{
			ClusterID:     expected.ClusterID,
			CAFingerprint: expected.CAFingerprint,
			Peers:         peers,
		})
		if err != nil {
			log.Debug("skipping invalid peer origins snapshot", "err", err)
			return
		}
		mu.Lock()
		defer mu.Unlock()
		if haveLast && last.Equal(normalized) {
			return
		}
		if err := enrollment.SavePeerOrigins(path, normalized); err != nil {
			log.Debug("failed to persist cluster peer origins", "err", err)
			return
		}
		last = normalized
		haveLast = true
	}
}

// collectBootstrapPeerOrigins gathers candidate HTTPS peer origins excluding
// selfOrigin: persisted active peer origins first, then joinURL and
// cluster.yaml guesses for backward compatibility with older installations.
func collectBootstrapPeerOrigins(cfg Config, creds closedMemberCredentials, selfOrigin string, log *slog.Logger) []string {
	var origins []string
	seen := make(map[string]struct{})
	add := func(origin string) {
		if origin == "" || origin == selfOrigin || !enrollment.CanonicalEnrollmentOrigin(origin) {
			return
		}
		if _, exists := seen[origin]; exists {
			return
		}
		seen[origin] = struct{}{}
		origins = append(origins, origin)
	}
	if cfg.DataDir != "" {
		persisted, ok, err := enrollment.LoadPeerOrigins(clusterPeerOriginsPath(cfg.DataDir))
		if err != nil {
			if log != nil {
				log.Debug("ignoring unreadable persisted peer origins", "err", err)
			}
		} else if ok && persisted.ClusterID == creds.clusterID && persisted.CAFingerprint == creds.pin {
			for _, peer := range persisted.Peers {
				add(peer.EnrollmentOrigin)
			}
		}
	}
	if report, err := readClusterStatus(cfg); err == nil {
		for _, origin := range discoveryPeerOrigins(report, selfOrigin) {
			add(origin)
		}
	}
	return origins
}

func runBootstrapTransportPolicyRefresh(ctx context.Context, cfg Config, owner joinedTransportPolicyOwner, log *slog.Logger) {
	if log == nil {
		log = slog.Default()
	}
	initial := time.NewTimer(bootstrapPolicyInitialDelay)
	select {
	case <-ctx.Done():
		initial.Stop()
		return
	case <-initial.C:
	}
	for ctx.Err() == nil {
		_ = bootstrapTransportPolicyOnce(ctx, cfg, owner, log, nil)
		timer := time.NewTimer(bootstrapPolicyRefreshInterval)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}

func bootstrapTransportPolicyOnce(
	ctx context.Context,
	cfg Config,
	owner joinedTransportPolicyOwner,
	log *slog.Logger,
	fetch func(context.Context, string) (enrollment.TransportPolicySnapshot, error),
) error {
	if owner == nil || cfg.DataDir == "" {
		return nil
	}
	current, err := owner.TransportPolicySnapshot()
	if err != nil {
		return err
	}
	creds, err := readClosedMemberCredentials(cfg)
	if err != nil {
		return err
	}
	if current.ClusterID != creds.clusterID || current.CAFingerprint != creds.pin {
		return nil
	}
	var selfOrigin string
	if info, ok, err := readStatusEnrollment(cfg.DataDir); err == nil && ok {
		selfOrigin = info.PublicURL
		if selfOrigin == "" && info.ListenAddress != "" {
			selfOrigin = "https://" + info.ListenAddress
		}
	}
	origins := collectBootstrapPeerOrigins(cfg, creds, selfOrigin, log)
	if len(origins) == 0 {
		return nil
	}
	snap, from, err := enrollment.BootstrapTransportPolicy(ctx, enrollment.BootstrapTransportPolicyConfig{
		ClusterID:             creds.clusterID,
		CAFingerprint:         creds.pin,
		Protocol:              creds.protocol,
		CertificatePEM:        creds.cert,
		KeyPEM:                creds.key,
		Origins:               origins,
		RejectedPeers:         current.RevokedKeys,
		CurrentSourceRevision: current.SourceRevision,
		Timeout:               bootstrapPolicyRoundTimeout,
		Fetch:                 fetch,
	})
	if err != nil {
		if ctx.Err() == nil && log != nil {
			log.Debug("bootstrap transport policy poll deferred", "origins", len(origins), "err", err)
		}
		return err
	}
	if snap.SourceRevision <= current.SourceRevision &&
		slices.Equal(snap.AllowedKeys, current.AllowedKeys) &&
		slices.Equal(snap.RevokedKeys, current.RevokedKeys) {
		return nil
	}
	applied, err := owner.ApplyTransportPolicySnapshot(identity.TransportPolicy{
		ClusterID:      snap.ClusterID,
		CAFingerprint:  snap.CAFingerprint,
		SourceRevision: snap.SourceRevision,
		AllowedKeys:    snap.AllowedKeys,
		RevokedKeys:    snap.RevokedKeys,
	})
	if err != nil {
		if log != nil {
			log.Debug("bootstrap transport policy apply rejected", "origin", from, "err", err)
		}
		return err
	}
	if log != nil {
		log.Info("bootstrap transport policy refreshed from peer",
			"origin", from,
			"source_revision", applied.SourceRevision,
			"local_revision", applied.Revision,
			"allowed_keys", len(applied.AllowedKeys),
			"revoked_keys", len(applied.RevokedKeys))
	}
	return nil
}
