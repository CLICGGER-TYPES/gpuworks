//go:build linux && dqlite

package materials

import (
	"crypto/sha256"
	"encoding/hex"

	"gpuworks.ai/gpuworks/internal/server/cluster"
	"gpuworks.ai/gpuworks/internal/server/materials/materialmodel"
)

func materialTestDigest(body []byte) string {
	sum := sha256.Sum256(body)
	return hex.EncodeToString(sum[:])
}

func testGrantFromMembers(members []materialmodel.ClusterTransportMember) materialmodel.ClusterMembershipGrant {
	counted := make([]cluster.Member, 0, len(members))
	for _, m := range members {
		role := m.Role
		if role == "" {
			role = "voter"
		}
		counted = append(counted, cluster.Member{ID: m.ID, Address: m.Address, Role: role})
	}
	return materialmodel.NewClusterMembershipGrant(members, counted)
}
