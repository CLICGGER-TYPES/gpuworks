//go:build linux && dqlite

package app

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"time"

	"gpuworks.ai/gpuworks/internal/server/enrollment"
	"gpuworks.ai/gpuworks/internal/server/store"
)

func materialSenderMembers(ctx context.Context, st *store.Store, bundle *enrollmentBundle) (uint64, string, store.ClusterIdentity, store.ClusterMembershipGrant, error) {
	var expected store.ClusterIdentity
	var empty store.ClusterMembershipGrant
	if st == nil || bundle == nil || !bundle.hasCertificate() || bundle.trust == nil {
		return 0, "", expected, empty, errors.New("material replication requires a local member identity")
	}
	route, ok := st.ClusterSessionRoute()
	if !ok {
		return 0, "", expected, empty, errors.New("material replication requires the local live member")
	}
	leaf := bundle.leaf()
	if leaf == nil {
		return 0, "", expected, empty, errors.New("material replication requires a parsed local certificate")
	}
	localKey, err := bundle.trust.VerifyMember(leaf, time.Now().UTC())
	if err != nil {
		return 0, "", expected, empty, err
	}
	expected = store.ClusterIdentity{ClusterID: bundle.info.ClusterID, CAFingerprint: bundle.info.CAFingerprint, Protocol: bundle.info.Protocol}
	_, grant, err := st.GrantClusterMembership(ctx, expected, localKey)
	if err != nil {
		return 0, "", expected, empty, err
	}
	self := false
	for _, member := range grant.Authorized() {
		if member.ID == route.ID {
			self = member.KeyFingerprint == localKey
			break
		}
	}
	if !self {
		return 0, "", expected, empty, errors.New("local material sender differs from live membership")
	}
	return route.ID, localKey, expected, grant, nil
}

// A source must publish its own HTTPS origin through the authenticated member
// route before another member can use it for a pinned fresh-byte read.
func registerOwnMaterialOrigin(ctx context.Context, bundle *enrollmentBundle, localKey string) error {
	if bundle == nil || bundle.dataDir == "" || bundle.info.PublicURL == "" || localKey == "" {
		return errors.New("material source has no local HTTPS identity")
	}
	client, err := enrollment.NewClient(bundle.info.PublicURL+"/api/v1/cluster/enrollment/certificate", bundle.info.ClusterID, bundle.info.CAFingerprint, bundle.info.Protocol)
	if err != nil {
		return err
	}
	defer client.Close()
	certificate, err := os.ReadFile(filepath.Join(bundle.dataDir, enrollmentDirectory, "server.pem"))
	if err != nil {
		return err
	}
	key, err := os.ReadFile(filepath.Join(bundle.dataDir, enrollmentDirectory, "server.key"))
	if err != nil {
		return err
	}
	return client.RegisterClusterEnrollmentOrigin(ctx, certificate, key, bundle.info.PublicURL, localKey)
}
