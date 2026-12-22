package store

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"time"

	"gpuworks.ai/gpuworks/internal/server/cluster"
	"gpuworks.ai/gpuworks/internal/server/materials/materialmodel"
)

type ClusterTransportMember = materialmodel.ClusterTransportMember

type clusterMembershipGrant func(context.Context, ClusterIdentity, string) (uint64, ClusterMembershipGrant, error)

const ClusterMembershipGrantTimeout = materialmodel.ClusterMembershipGrantTimeout

// GrantClusterMembership observes the live configuration before and after a
// majority-confirmed authorization grant. Matching observations are not an
// atomic configuration freeze or a readiness guarantee for pending members.
func (s *Store) GrantClusterMembership(ctx context.Context, expected ClusterIdentity, requesterKey string) (uint64, ClusterMembershipGrant, error) {
	if err := ctx.Err(); err != nil {
		return 0, ClusterMembershipGrant{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, ClusterMembershipGrantTimeout)
	defer cancel()
	if s.grantClusterMembership == nil {
		return 0, ClusterMembershipGrant{}, errors.New("live native cluster membership is unavailable")
	}
	revision, grant, err := s.grantClusterMembership(ctx, expected, requesterKey)
	s.rememberConfirmedMembership(grant, err)
	return revision, grant, err
}

// GrantClusterMembershipKeys increments every named admission in one replicated
// transaction, between one pair of live membership observations. Callers use it
// to bracket a multi-source proof without a commit per source.
func (s *Store) GrantClusterMembershipKeys(ctx context.Context, expected ClusterIdentity, keys []string) (uint64, ClusterMembershipGrant, error) {
	if err := ctx.Err(); err != nil {
		return 0, ClusterMembershipGrant{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, ClusterMembershipGrantTimeout)
	defer cancel()
	if s.grantClusterMembershipKeys == nil {
		return 0, ClusterMembershipGrant{}, errors.New("live native cluster membership is unavailable")
	}
	revision, grant, err := s.grantClusterMembershipKeys(ctx, expected, keys)
	s.rememberConfirmedMembership(grant, err)
	return revision, grant, err
}

// confirmedClusterMembership is the grant of the latest successful
// membership grant, kept in memory only.
type confirmedClusterMembership struct {
	grant ClusterMembershipGrant
	at    time.Time
}

func (s *Store) rememberConfirmedMembership(grant ClusterMembershipGrant, err error) {
	authorized := grant.Authorized()
	if err != nil || len(authorized) == 0 {
		return
	}
	s.confirmedMembership.Store(&confirmedClusterMembership{
		grant: NewClusterMembershipGrant(authorized, grant.Counted()),
		at:    elapsedClock(),
	})
}

// ForgetConfirmedClusterMembership drops the list of the latest successful
// grant, so the next caller takes a fresh one. It runs when this member's own
// admission closes and when this member commits a revocation.
func (s *Store) ForgetConfirmedClusterMembership() {
	s.confirmedMembership.Store(nil)
}

// ConfirmedClusterMembership returns the authorized member list the latest
// successful grant of this process confirmed, when no older than maxAge.
func (s *Store) ConfirmedClusterMembership(maxAge time.Duration) ([]ClusterTransportMember, bool) {
	grant, ok := s.ConfirmedClusterMembershipGrant(maxAge)
	if !ok {
		return nil, false
	}
	return grant.Authorized(), true
}

// ConfirmedClusterMembershipGrant returns the full latest confirmed grant
// (Authorized and Counted), when no older than maxAge.
func (s *Store) ConfirmedClusterMembershipGrant(maxAge time.Duration) (ClusterMembershipGrant, bool) {
	confirmed := s.confirmedMembership.Load()
	if confirmed == nil || maxAge <= 0 || time.Since(confirmed.at) > maxAge {
		return ClusterMembershipGrant{}, false
	}
	return NewClusterMembershipGrant(confirmed.grant.Authorized(), confirmed.grant.Counted()), true
}

func normalizeLiveClusterMembers(input []cluster.Member) ([]cluster.Member, error) {
	if len(input) == 0 || len(input) > 512 {
		return nil, errors.New("live cluster membership is empty or exceeds capacity")
	}
	members := slices.Clone(input)
	ids := make(map[uint64]bool, len(input))
	addresses := make(map[string]bool, len(input))
	for i := range members {
		member := &members[i]
		if member.ID == 0 || ids[member.ID] {
			return nil, errors.New("live cluster member has invalid or duplicate identity")
		}
		switch member.Role {
		case "voter", "stand-by", "spare":
		default:
			return nil, errors.New("live cluster member has invalid role")
		}
		address, err := normalizeClusterMemberAddress(member.Address)
		if err != nil {
			return nil, err
		}
		if addresses[address] {
			return nil, errors.New("live cluster member has duplicate address")
		}
		member.Address = address
		ids[member.ID] = true
		addresses[address] = true
	}
	slices.SortFunc(members, func(a, b cluster.Member) int { return cmp.Compare(a.ID, b.ID) })
	return members, nil
}

// BindClusterMembers is the one definition of which members of the database
// are members of the cluster, for a caller that holds the database's member
// list and the admission rows itself. See bindLiveClusterAdmissions.
func BindClusterMembers(live []cluster.Member, admissions []ClusterAdmission) ([]ClusterTransportMember, error) {
	members, err := normalizeLiveClusterMembers(live)
	if err != nil {
		return nil, err
	}
	return bindLiveClusterAdmissions(members, admissions)
}

// bindLiveClusterAdmissions binds each live database member to its admission
// under ADR 0137 decision 19 (ID-first, unique-address-fallback). Individual
// unbound or revoked-admission members are omitted from the returned bound
// slice (while remaining in ClusterMembershipGrant.Counted()); an invalid
// admission row fails the whole binding.
func bindLiveClusterAdmissions(live []cluster.Member, admissions []ClusterAdmission) ([]ClusterTransportMember, error) {
	res, err := bindLiveClusterAdmissionsDetailed(live, admissions)
	if err != nil {
		return nil, err
	}
	return res.Bound, nil
}
