//go:build linux && dqlite

package materials

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"time"

	"gpuworks.ai/gpuworks/internal/server/enrollment"
	"gpuworks.ai/gpuworks/internal/server/materials/materialmodel"
)

func SenderMembers(ctx context.Context, st materialmodel.Repo, bundle *Bundle) (uint64, string, materialmodel.ClusterIdentity, materialmodel.ClusterMembershipGrant, error) {
	var expected materialmodel.ClusterIdentity
	var empty materialmodel.ClusterMembershipGrant
	if st == nil || bundle == nil || !bundle.HasCertificate() || bundle.Trust == nil {
		return 0, "", expected, empty, errors.New("material replication requires a local member identity")
	}
	route, ok := st.ClusterSessionRoute()
	if !ok {
		return 0, "", expected, empty, errors.New("material replication requires the local live member")
	}
	leaf := bundle.Leaf()
	if leaf == nil {
		return 0, "", expected, empty, errors.New("material replication requires a parsed local certificate")
	}
	localKey, err := bundle.Trust.VerifyMember(leaf, time.Now().UTC())
	if err != nil {
		return 0, "", expected, empty, err
	}
	expected = materialmodel.ClusterIdentity{ClusterID: bundle.ClusterID, CAFingerprint: bundle.CAFingerprint, Protocol: bundle.Protocol}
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
func RegisterOwnOrigin(ctx context.Context, bundle *Bundle, localKey string) error {
	if bundle == nil || bundle.DataDir == "" || bundle.PublicURL == "" || localKey == "" {
		return errors.New("material source has no local HTTPS identity")
	}
	client, err := enrollment.NewClient(bundle.PublicURL+"/api/v1/cluster/enrollment/certificate", bundle.ClusterID, bundle.CAFingerprint, bundle.Protocol)
	if err != nil {
		return err
	}
	defer client.Close()
	certificate, err := os.ReadFile(filepath.Join(bundle.DataDir, EnrollmentDirectory, "server.pem"))
	if err != nil {
		return err
	}
	key, err := os.ReadFile(filepath.Join(bundle.DataDir, EnrollmentDirectory, "server.key"))
	if err != nil {
		return err
	}
	return client.RegisterClusterEnrollmentOrigin(ctx, certificate, key, bundle.PublicURL, localKey)
}
