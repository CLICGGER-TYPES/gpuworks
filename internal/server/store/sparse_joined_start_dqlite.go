//go:build linux && dqlite

package store

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"gpuworks.ai/gpuworks/internal/server/cluster"
	"gpuworks.ai/gpuworks/internal/server/cluster/identity"
)

// ErrSparseNonSpareDirectory reports that a joined member's Raft directory
// holds only identity files while live quorum-backed membership lists the
// member as a voter or stand-by. Starting Raft on an identity-only directory
// for a voting member would lose persisted Raft state and risk double voting.
var ErrSparseNonSpareDirectory = errors.New("persisted raft directory has only identity files while live membership assigns a non-spare role; explicit recovery is required")

// SparseMembershipProof carries a live, quorum-backed membership observation
// obtained from an independently authenticated Raft leader before starting
// the local database process on an identity-only directory.
type SparseMembershipProof struct {
	ClusterID          string
	CAFingerprint      string
	Protocol           uint
	Term               uint64
	Index              uint64
	ConfigurationIndex uint64
	LeaderID           uint64
	Members            []ClusterTransportMember
}

// ValidateSparseMembershipProof checks that proof is a consistent, quorum-backed
// leader observation proving that localID/localAddress/localKeyFingerprint is
// currently an admitted live spare beside a voting leader. It returns live peer
// database addresses ordered with voters first.
func ValidateSparseMembershipProof(proof SparseMembershipProof, localID uint64, localAddress, localKeyFingerprint string) ([]string, error) {
	if !validClusterDigest(proof.ClusterID, 16) || !validClusterDigest(proof.CAFingerprint, 32) || proof.Protocol != ClusterProtocolVersion {
		return nil, ErrClusterIdentityConflict
	}
	canonicalLocal, err := identity.NormalizeMemberAddress(localAddress)
	if err != nil || canonicalLocal != localAddress || localID == 0 || !validClusterDigest(localKeyFingerprint, 32) {
		return nil, ErrClusterIdentityConflict
	}
	if proof.LeaderID == 0 || proof.Term == 0 || proof.Index == 0 || proof.ConfigurationIndex == 0 || proof.ConfigurationIndex > proof.Index {
		return nil, ErrClusterIdentityConflict
	}
	if proof.LeaderID == localID {
		return nil, fmt.Errorf("%w: live membership lists member %d as leader", ErrSparseNonSpareDirectory, localID)
	}
	if len(proof.Members) < 2 || len(proof.Members) > 512 {
		return nil, ErrClusterIdentityConflict
	}
	seenIDs := make(map[uint64]bool, len(proof.Members))
	seenAddrs := make(map[string]bool, len(proof.Members))
	seenKeys := make(map[string]bool, len(proof.Members))
	leaderFound := false
	var selfMatches []ClusterTransportMember
	var voterSeeds, otherSeeds []string
	for _, member := range proof.Members {
		canonical, err := identity.NormalizeMemberAddress(member.Address)
		if err != nil || canonical != member.Address || member.ID == 0 || !validClusterDigest(member.KeyFingerprint, 32) {
			return nil, ErrClusterIdentityConflict
		}
		switch member.Role {
		case "voter", "stand-by", "spare":
		default:
			return nil, ErrClusterIdentityConflict
		}
		if seenIDs[member.ID] || seenAddrs[member.Address] || seenKeys[member.KeyFingerprint] {
			return nil, ErrClusterIdentityConflict
		}
		seenIDs[member.ID], seenAddrs[member.Address], seenKeys[member.KeyFingerprint] = true, true, true
		if member.ID == proof.LeaderID {
			if member.Role != "voter" {
				return nil, ErrClusterIdentityConflict
			}
			leaderFound = true
		}
		if member.ID == localID || member.Address == localAddress || member.KeyFingerprint == localKeyFingerprint {
			selfMatches = append(selfMatches, member)
			continue
		}
		if member.Role == "voter" {
			voterSeeds = append(voterSeeds, member.Address)
		} else {
			otherSeeds = append(otherSeeds, member.Address)
		}
	}
	if !leaderFound {
		return nil, ErrClusterIdentityConflict
	}
	if len(selfMatches) == 0 {
		return nil, ErrClusterAdmissionRejected
	}
	if len(selfMatches) != 1 {
		return nil, ErrClusterIdentityConflict
	}
	self := selfMatches[0]
	if self.ID != localID || self.Address != localAddress || self.KeyFingerprint != localKeyFingerprint {
		return nil, ErrClusterIdentityConflict
	}
	if self.Role != "spare" {
		return nil, fmt.Errorf("%w: live membership lists member %d as %s", ErrSparseNonSpareDirectory, localID, self.Role)
	}
	return append(voterSeeds, otherSeeds...), nil
}

// StartProvenSpareRaft verifies that proof proves this lease-only candidate is
// currently an admitted live spare beside a voting leader, revalidates the
// identity-only directory and enrollment material under the original runtime
// lease, and starts the local database process in place without releasing the
// runtime lock.
func (s *LegacyJoinedRaftSession) StartProvenSpareRaft(
	ctx context.Context,
	proof SparseMembershipProof,
	ca, certificate []byte,
	certificatePath string,
	key []byte,
) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if s == nil {
		return errors.New("sparse joined session is unavailable")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.db != nil || s.release == nil || s.id == 0 || s.owned {
		return errors.New("sparse joined session is unavailable or already started")
	}
	path, err := s.sparseDatabasePath()
	if err != nil {
		return err
	}
	if err := CheckRestoreCompleted(filepath.Dir(path)); err != nil {
		return err
	}
	if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		return errors.Join(errors.New("sparse joined candidate must not contain a SQLite database"), err)
	}
	if err := checkSparseJoinedFiles(s.raftDir); err != nil {
		return err
	}
	if info, err := os.Lstat(s.raftDir); err != nil {
		return err
	} else if owner, ok := info.Sys().(*syscall.Stat_t); !ok || owner.Uid != uint32(os.Geteuid()) {
		return errors.New("run sparse joined candidate as its persisted directory owner")
	}
	keyFingerprint, err := persistedLegacyJoinIdentity(path, s.address, proof.ClusterID, proof.CAFingerprint, key)
	if err != nil {
		return err
	}
	if err := requireLegacyJoinGuard(path+".maintenance", keyFingerprint); err != nil {
		return err
	}
	id, publishedSeeds, err := cluster.PublishedJoinSeeds(ctx, s.raftDir)
	if err != nil {
		return err
	}
	if id != s.id {
		return ErrClusterIdentityConflict
	}
	if _, err := os.Lstat(filepath.Join(s.raftDir, "join")); !errors.Is(err, os.ErrNotExist) {
		return errors.New("persisted Raft join marker requires explicit quorum-backed reconciliation")
	}
	liveSeeds, err := ValidateSparseMembershipProof(proof, s.id, s.address, keyFingerprint)
	if err != nil {
		return err
	}
	seeds := mergeUniqueSeeds(s.address, liveSeeds, publishedSeeds)
	trust, err := identity.NewTrust(ca, proof.ClusterID, proof.CAFingerprint, time.Now().UTC())
	if err != nil {
		return err
	}
	policyPath := filepath.Join(path+".join", "transport-policy.json")
	db, err := cluster.StartAuthorizedDatabase(ctx, cluster.DatabaseConfig{
		Dir: s.raftDir, Address: s.address, Seeds: seeds, Name: filepath.Base(path), TLSCertPath: certificatePath,
	}, policyPath, trust, certificate, key)
	if err != nil {
		return err
	}
	if db.ID != s.id || db.Address != s.address || db.TransportMemberKey() != keyFingerprint {
		return errors.Join(ErrClusterIdentityConflict, db.Close())
	}
	s.db = db
	s.live.Store(db)
	return nil
}

func (s *LegacyJoinedRaftSession) sparseDatabasePath() (string, error) {
	path, suffix := strings.CutSuffix(s.raftDir, ".dqlite")
	address, err := identity.NormalizeMemberAddress(s.address)
	if !suffix || !filepath.IsAbs(path) || filepath.Clean(path) != path || filepath.Base(path) == "." || path == string(filepath.Separator) || err != nil || address != s.address {
		return "", errors.Join(ErrClusterIdentityConflict, err)
	}
	return path, nil
}

func mergeUniqueSeeds(self string, groups ...[]string) []string {
	var out []string
	seen := map[string]bool{self: true}
	for _, group := range groups {
		for _, addr := range group {
			if addr == "" || seen[addr] {
				continue
			}
			seen[addr] = true
			out = append(out, addr)
		}
	}
	return out
}
