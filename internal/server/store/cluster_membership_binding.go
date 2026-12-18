package store

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"time"

	"gorm.io/gorm"

	"gpuworks.ai/gpuworks/internal/server/cluster"
	"gpuworks.ai/gpuworks/internal/server/messages"
)

// ClusterMembershipGrant separates the members authorized to hold or answer
// for cluster operations from the complete Raft configuration that forms the
// material-majority denominator (ADR 0137 decisions 19 & 21).
type ClusterMembershipGrant struct {
	authorized []ClusterTransportMember
	counted    []cluster.Member
}

// NewClusterMembershipGrant constructs a ClusterMembershipGrant from an
// authorized bound member list and the complete live Raft configuration.
func NewClusterMembershipGrant(authorized []ClusterTransportMember, counted []cluster.Member) ClusterMembershipGrant {
	return ClusterMembershipGrant{
		authorized: slices.Clone(authorized),
		counted:    slices.Clone(counted),
	}
}

// Authorized returns the bound active members whose keys are authorized.
func (g ClusterMembershipGrant) Authorized() []ClusterTransportMember {
	return slices.Clone(g.authorized)
}

// Counted returns the entire live Raft configuration observed at grant time,
// including unbound members and revoked-admission members still in Raft.
func (g ClusterMembershipGrant) Counted() []cluster.Member {
	return slices.Clone(g.counted)
}

// Equal reports whether two grants observed the same authorized members and
// the same live Raft configuration (including roles).
func (g ClusterMembershipGrant) Equal(other ClusterMembershipGrant) bool {
	return slices.Equal(g.authorized, other.authorized) && slices.Equal(g.counted, other.counted)
}

// MaterialCountingGate applies the Decision 21 counting gate before a member
// decides whether peer replication or verification is needed.
//   - singleMember=true, err=nil when Counted() has fewer than 2 members
//     (single-member cluster: preserve single-member behavior).
//   - err=*MaterialPeersUnboundError when Counted() has >= 2 members yet
//     Authorized() has < 2 (no peers are bound — never treat as single-member).
//   - singleMember=false, err=nil when peers exist and at least one peer is bound.
func (g ClusterMembershipGrant) MaterialCountingGate() (singleMember bool, err error) {
	if len(g.counted) < 2 {
		return true, nil
	}
	if len(g.authorized) < 2 {
		return false, &MaterialPeersUnboundError{
			Configured: len(g.counted),
			Bound:      len(g.authorized),
		}
	}
	return false, nil
}

// MaterialPeersUnboundError is returned by the material counting gates when
// Counted() has other members beside self, yet Authorized() has only self
// (so none of the peers are bound — ADR 0137 decision 21).
type MaterialPeersUnboundError struct {
	Configured int
	Bound      int
}

func (e *MaterialPeersUnboundError) Error() string {
	return fmt.Sprintf("material peers unbound: %d configured members, only %d bound", e.Configured, e.Bound)
}

// ProductError returns the structured product error MATERIAL_PEERS_UNBOUND.
func (e *MaterialPeersUnboundError) ProductError() *messages.ProductError {
	return messages.NewProductError(messages.ErrorMaterialPeersUnbound, e.Error(), map[string]any{
		"configured": e.Configured,
		"bound":      e.Bound,
	})
}

// MaterialMajority returns the authorized peers to ask and the number of
// peer confirmations required for a material majority (ADR 0137 decision 21).
//
// The denominator always comes from grant.Counted() (the full Raft
// configuration). Only members in grant.Authorized() are returned as peers
// eligible to hold or answer:
//   - When V >= 3 (voters in Counted()), only voters count: a voter self needs
//     V/2 other voters; a non-voter self needs V/2+1 voters (self does not
//     count).
//   - When V < 3, all members in Counted() count (N/2, never 0).
func MaterialMajority(grant ClusterMembershipGrant, self uint64) (peers []ClusterTransportMember, required int) {
	counted := grant.counted
	voters := 0
	selfIsVoter := false
	for _, m := range counted {
		if m.Role == "voter" {
			voters++
			if m.ID == self {
				selfIsVoter = true
			}
		}
	}
	if voters >= 3 {
		peers = make([]ClusterTransportMember, 0, len(grant.authorized))
		for _, m := range grant.authorized {
			if m.ID != self && m.Role == "voter" {
				peers = append(peers, m)
			}
		}
		if selfIsVoter {
			required = voters / 2
		} else {
			required = voters/2 + 1
		}
		return peers, required
	}
	peers = make([]ClusterTransportMember, 0, len(grant.authorized))
	for _, m := range grant.authorized {
		if m.ID != self {
			peers = append(peers, m)
		}
	}
	required = len(counted) / 2
	if required < 1 {
		required = 1
	}
	return peers, required
}

// UnboundClusterMember describes one Raft member that could not be bound to
// any admission row under ADR 0137 decision 19.
type UnboundClusterMember struct {
	Member           cluster.Member
	Reason           string
	AdmissionKey     string
	AdmissionAddress string
}

// AddressDiffersMember describes an ID-bound active member whose admission
// address and Raft address cannot be compared (one hostname, one IP literal).
type AddressDiffersMember struct {
	MemberID         uint64
	AdmissionAddress string
	MemberAddress    string
	KeyFingerprint   string
}

// RevokedClusterMember describes a Raft member bound to a revoked admission.
type RevokedClusterMember struct {
	Member         cluster.Member
	KeyFingerprint string
	Address        string
}

// ClusterAdmissionRowInvalidError reports a malformed active admission row,
// which fails the entire binding rather than skipping a single member.
type ClusterAdmissionRowInvalidError struct {
	KeyFingerprint string
	Field          string
	Err            error
}

func (e *ClusterAdmissionRowInvalidError) Error() string {
	return fmt.Sprintf("invalid cluster admission row %s (%s): %v", e.KeyFingerprint, e.Field, e.Err)
}

func (e *ClusterAdmissionRowInvalidError) Unwrap() error { return e.Err }

// ClusterBindingResult is the full outcome of binding live Raft members to
// cluster admission rows (ADR 0137 decision 19).
type ClusterBindingResult struct {
	Bound          []ClusterTransportMember
	Revoked        []RevokedClusterMember
	Unbound        []UnboundClusterMember
	AddressDiffers []AddressDiffersMember
}

// CompareClusterAddresses compares two member host:port addresses under ADR
// 0137 decision 19: both IP literals or both hostnames are comparable after
// canonical normalization; one hostname and one IP literal are incomparable.
func CompareClusterAddresses(a, b string) (comparable, equal bool) {
	return cluster.CompareAddresses(a, b)
}

// BindClusterMembersDetailed binds live Raft members to admission rows using
// ADR 0137 decision 19's ID-first, unique-address-fallback rules.
func BindClusterMembersDetailed(live []cluster.Member, admissions []ClusterAdmission) (ClusterBindingResult, error) {
	members, err := normalizeLiveClusterMembers(live)
	if err != nil {
		return ClusterBindingResult{}, err
	}
	return bindLiveClusterAdmissionsDetailed(members, admissions)
}

func bindLiveClusterAdmissionsDetailed(live []cluster.Member, admissions []ClusterAdmission) (ClusterBindingResult, error) {
	inputs := make([]cluster.AdmissionBindingInput, 0, len(admissions))
	for _, a := range admissions {
		inputs = append(inputs, cluster.AdmissionBindingInput{
			KeyFingerprint:   a.KeyFingerprint,
			Address:          a.Address,
			EnrollmentOrigin: a.EnrollmentOrigin,
			MemberID:         uint64(a.MemberID),
			RevokedAt:        a.RevokedAt,
		})
	}
	raw, err := cluster.BindMembers(live, inputs)
	if err != nil {
		var rowErr *cluster.AdmissionRowInvalidError
		if errors.As(err, &rowErr) {
			return ClusterBindingResult{}, &ClusterAdmissionRowInvalidError{
				KeyFingerprint: rowErr.KeyFingerprint,
				Field:          rowErr.Field,
				Err:            rowErr.Err,
			}
		}
		return ClusterBindingResult{}, err
	}
	res := ClusterBindingResult{
		Bound:          make([]ClusterTransportMember, 0, len(raw.Bound)),
		Revoked:        make([]RevokedClusterMember, 0, len(raw.Revoked)),
		Unbound:        make([]UnboundClusterMember, 0, len(raw.Unbound)),
		AddressDiffers: make([]AddressDiffersMember, 0, len(raw.AddressDiffers)),
	}
	for _, b := range raw.Bound {
		res.Bound = append(res.Bound, ClusterTransportMember{
			ID:               b.ID,
			Address:          b.Address,
			Role:             b.Role,
			KeyFingerprint:   b.KeyFingerprint,
			EnrollmentOrigin: b.EnrollmentOrigin,
		})
	}
	for _, r := range raw.Revoked {
		res.Revoked = append(res.Revoked, RevokedClusterMember{
			Member:         r.Member,
			KeyFingerprint: r.KeyFingerprint,
			Address:        r.Address,
		})
	}
	for _, u := range raw.Unbound {
		res.Unbound = append(res.Unbound, UnboundClusterMember{
			Member:           u.Member,
			Reason:           u.Reason,
			AdmissionKey:     u.AdmissionKey,
			AdmissionAddress: u.AdmissionAddress,
		})
	}
	for _, d := range raw.AddressDiffers {
		res.AddressDiffers = append(res.AddressDiffers, AddressDiffersMember{
			MemberID:         d.MemberID,
			AdmissionAddress: d.AdmissionAddress,
			MemberAddress:    d.MemberAddress,
			KeyFingerprint:   d.KeyFingerprint,
		})
	}
	return res, nil
}

// SetClusterAdmissionMemberID records memberID on the unrevoked admission row
// for keyFingerprint using membershipWriteTransaction (independent of binding
// and writer guard — ADR 0137 decision 19).
//
// Rules:
//   - Revoked or missing admission -> ErrClusterAdmissionRejected.
//   - Existing MemberID == memberID -> idempotent nil.
//   - Existing MemberID != 0 && != memberID -> ProductError CLUSTER_ADMISSION_MEMBER_ID_CONFLICT.
//   - Existing MemberID == 0:
//   - If memberID is in configuredMembers -> ProductError CLUSTER_ADMISSION_MEMBER_ID_IN_USE (reason=configured).
//   - If another admission row already records memberID -> ProductError CLUSTER_ADMISSION_MEMBER_ID_IN_USE (reason=recorded).
//   - Otherwise writes member_id = int64(memberID).
func (s *Store) SetClusterAdmissionMemberID(ctx context.Context, clusterID, keyFingerprint string, memberID uint64, configuredMembers []cluster.Member) error {
	if !validClusterDigest(keyFingerprint, 32) || memberID == 0 {
		return ErrClusterAdmissionRejected
	}
	configured := false
	for _, m := range configuredMembers {
		if m.ID == memberID {
			configured = true
			break
		}
	}
	idStr := strconv.FormatUint(memberID, 10)
	return s.membershipWriteTransaction(ctx, func(tx *gorm.DB) error {
		if err := requireClusterIdentity(tx, clusterID); err != nil {
			return err
		}
		var admission ClusterAdmission
		err := tx.Where("key_fingerprint = ?", keyFingerprint).First(&admission).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return ErrClusterAdmissionRejected
		}
		if err != nil {
			return err
		}
		if admission.RevokedAt != nil {
			return ErrClusterAdmissionRejected
		}
		if uint64(admission.MemberID) == memberID {
			return nil
		}
		if admission.MemberID != 0 {
			return messages.NewProductError(messages.ErrorClusterAdmissionMemberIDConflict,
				"admission already records a different member ID",
				map[string]any{"member_id": idStr, "stored_member_id": strconv.FormatUint(uint64(admission.MemberID), 10)})
		}
		if configured {
			return messages.NewProductError(messages.ErrorClusterAdmissionMemberIDInUse,
				"member ID is already configured in the cluster database",
				map[string]any{"member_id": idStr, "reason": messages.MemberIDInUseConfigured})
		}
		var recorded int64
		if err := tx.Model(&ClusterAdmission{}).Where("member_id = ? AND key_fingerprint <> ?", int64(memberID), keyFingerprint).Count(&recorded).Error; err != nil {
			return err
		}
		if recorded != 0 {
			return messages.NewProductError(messages.ErrorClusterAdmissionMemberIDInUse,
				"member ID is already recorded on another admission",
				map[string]any{"member_id": idStr, "reason": messages.MemberIDInUseRecorded})
		}
		res := tx.Model(&ClusterAdmission{}).Where("key_fingerprint = ? AND revoked_at IS NULL AND member_id = 0", keyFingerprint).UpdateColumn("member_id", int64(memberID))
		if res.Error != nil {
			if errors.Is(res.Error, gorm.ErrDuplicatedKey) {
				return messages.NewProductError(messages.ErrorClusterAdmissionMemberIDInUse,
					"member ID is already recorded on another admission",
					map[string]any{"member_id": idStr, "reason": messages.MemberIDInUseRecorded})
			}
			return res.Error
		}
		return nil
	})
}

// ClusterAdmissionRecord combines an admission row with the read-window and
// replacement binding derived from its consumed invitation (ADR 0137 decisions
// 19 and 22).
type ClusterAdmissionRecord struct {
	ClusterAdmission
	ReadWindowEndsAt       *time.Time
	ReplacesKeyFingerprint string
}

// ClusterAdmissionsWithWindows returns all admission rows for clusterID with
// each row's derived read window end and replacement target fingerprint.
func (s *Store) ClusterAdmissionsWithWindows(ctx context.Context, clusterID string) ([]ClusterAdmissionRecord, error) {
	var out []ClusterAdmissionRecord
	err := s.membershipTransaction(ctx, func(tx *gorm.DB) error {
		if err := requireClusterIdentity(tx, clusterID); err != nil {
			return err
		}
		var admissions []ClusterAdmission
		if err := tx.Order("key_fingerprint").Find(&admissions).Error; err != nil {
			return err
		}
		var invitations []ClusterInvitation
		if err := tx.Where("cluster_id = ?", clusterID).Find(&invitations).Error; err != nil {
			return err
		}
		invByHash := make(map[string]ClusterInvitation, len(invitations))
		for _, inv := range invitations {
			invByHash[inv.TokenHash] = inv
		}
		out = make([]ClusterAdmissionRecord, 0, len(admissions))
		for _, a := range admissions {
			rec := ClusterAdmissionRecord{ClusterAdmission: a}
			if a.InvitationHash != "" {
				if inv, ok := invByHash[a.InvitationHash]; ok {
					ttl := inv.ExpiresAt.Sub(inv.CreatedAt)
					if ttl > MaxClusterInvitationTTL {
						ttl = MaxClusterInvitationTTL
					}
					if ttl > 0 {
						end := a.AdmittedAt.UTC().Add(ttl)
						rec.ReadWindowEndsAt = &end
					}
					rec.ReplacesKeyFingerprint = inv.ReplacesKeyFingerprint
				}
			}
			out = append(out, rec)
		}
		return nil
	})
	return out, err
}

// AdmissionReadWindowEnd returns the derived read-window deadline for a
// non-member admission, or (zero, false) when it has no invitation (seed).
func AdmissionReadWindowEnd(admission ClusterAdmission, inv *ClusterInvitation) (time.Time, bool) {
	if admission.InvitationHash == "" || inv == nil {
		return time.Time{}, false
	}
	ttl := inv.ExpiresAt.Sub(inv.CreatedAt)
	if ttl > MaxClusterInvitationTTL {
		ttl = MaxClusterInvitationTTL
	}
	if ttl <= 0 {
		return admission.AdmittedAt.UTC(), true
	}
	return admission.AdmittedAt.UTC().Add(ttl), true
}
