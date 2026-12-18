//go:build linux && dqlite

package app

import (
	"context"
	"os"
	"path/filepath"
	"time"

	"gopkg.in/yaml.v3"

	"gpuworks.ai/gpuworks/internal/server/cluster"
	"gpuworks.ai/gpuworks/internal/server/clustermembers"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// runClusterAdmissionRelease is the leader-only worker that every 30 seconds
// releases expired non-member admissions, completes interrupted revocations,
// retries pending revocation delivery confirmations, and removes Raft members
// bound to revoked admissions (ADR 0137 decision 19). Built on a.termStore.
func (a *App) runClusterAdmissionRelease(ctx context.Context) {
	if a.termStore == nil || a.cfg.DataDir == "" {
		<-ctx.Done()
		return
	}
	bundle, err := readEnrollmentBundle(a.cfg.DataDir, false)
	if err != nil || bundle == nil {
		<-ctx.Done()
		return
	}
	svc := clusterMembershipService(a.termStore, bundle)
	if svc == nil {
		<-ctx.Done()
		return
	}
	worker := clustermembers.NewReleaseWorker(svc, clustermembers.DefaultReleaseInterval, a.log)
	worker.Run(ctx)
}

// buildMemberIDBackfiller constructs the per-member Backfiller (ADR 0137
// decision 19) for a joined or open cluster member. Returns nil when the store
// has no cluster membership node or no enrollment bundle is loaded.
func (a *App) buildMemberIDBackfiller() *clustermembers.Backfiller {
	if a == nil || a.store == nil || a.cfg.DataDir == "" {
		return nil
	}
	node, ok := a.store.ClusterMembershipNode()
	if !ok {
		return nil
	}
	bundle, err := readEnrollmentBundle(a.cfg.DataDir, false)
	if err != nil || bundle == nil || bundle.trust == nil || !bundle.hasCertificate() {
		return nil
	}
	localKey, err := bundle.trust.VerifyMember(bundle.leaf(), time.Now().UTC())
	if err != nil || localKey == "" {
		return nil
	}
	localID, localAddr := localRaftMemberIdentity(a.cfg.DataDir, a.store)
	if localID == 0 || localAddr == "" {
		return nil
	}
	clusterID := bundle.info.ClusterID
	return clustermembers.NewBackfiller(
		clusterID,
		localID,
		localKey,
		localAddr,
		node.Members,
		func(ctx context.Context) ([]cluster.AdmissionBindingInput, error) {
			rows, err := a.store.ClusterTransportAdmissions(ctx, clusterID)
			if err != nil {
				return nil, err
			}
			out := make([]cluster.AdmissionBindingInput, 0, len(rows))
			for _, row := range rows {
				out = append(out, cluster.AdmissionBindingInput{
					KeyFingerprint:   row.KeyFingerprint,
					Address:          row.Address,
					EnrollmentOrigin: row.EnrollmentOrigin,
					MemberID:         uint64(row.MemberID),
					RevokedAt:        row.RevokedAt,
				})
			}
			return out, nil
		},
		a.store.SetClusterAdmissionMemberID,
		a.log,
	)
}

func localRaftMemberIdentity(dataDir string, st interface {
	ClusterSessionRoute() (store.ClusterSessionRoute, bool)
}) (uint64, string) {
	var info struct {
		ID      uint64 `yaml:"ID"`
		Address string `yaml:"Address"`
	}
	if raw, err := os.ReadFile(filepath.Join(dataDir, "gpuworks.db.dqlite", "info.yaml")); err == nil {
		if yaml.Unmarshal(raw, &info) == nil && info.ID != 0 && info.Address != "" {
			return info.ID, info.Address
		}
	}
	if st != nil {
		if route, ok := st.ClusterSessionRoute(); ok && route.ID != 0 && route.Listen != "" {
			return route.ID, route.Listen
		}
	}
	return 0, ""
}
