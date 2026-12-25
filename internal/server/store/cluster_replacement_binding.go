package store

import (
	"context"
	"errors"
	"time"

	"gorm.io/gorm"

	"gpuworks.ai/gpuworks/internal/server/auth"
	"gpuworks.ai/gpuworks/internal/server/cluster"
	"gpuworks.ai/gpuworks/internal/server/messages"
)

const (
	replacementReasonTargetBound     = "target_bound"
	replacementReasonTargetNotMember = "target_not_member"
	replacementReasonTargetIsJoiner  = "target_is_joiner"
	replacementReasonSameMember      = "same_member"
	replacementReasonSameAddress     = "same_address"
)

// ClusterLiveMember is the live Raft member summary used for replacement
// binding checks without requiring callers outside store to import cluster.
type ClusterLiveMember struct {
	ID      uint64
	Address string
	Role    string
}

func toClusterMembers(in []ClusterLiveMember) []cluster.Member {
	out := make([]cluster.Member, len(in))
	for i, m := range in {
		out[i] = cluster.Member{ID: m.ID, Address: m.Address, Role: m.Role}
	}
	return out
}

// IssueClusterInvitationWithReplacement creates a cluster invitation, optionally
// binding it to replace an existing live member identified by replacesKey
// (ADR 0137 decision 22). Binding rules are validated inside the same
// transaction that creates the invitation.
func (s *Store) IssueClusterInvitationWithReplacement(ctx context.Context, clusterID string, issuedBy uint, validFor time.Duration, origin, replacesKey string, liveMembers []ClusterLiveMember) (ClusterInvitation, string, error) {
	if replacesKey == "" {
		return s.IssueClusterInvitationWithOrigin(ctx, clusterID, issuedBy, validFor, origin)
	}
	if !validClusterDigest(replacesKey, 32) {
		return ClusterInvitation{}, "", replacementBindingRefused(replacementReasonTargetNotMember, replacesKey)
	}
	if validFor <= 0 || validFor > MaxClusterInvitationTTL {
		return ClusterInvitation{}, "", errors.New("cluster invitation lifetime must be positive and at most one hour")
	}
	if origin != "" {
		var err error
		origin, err = normalizeClusterEnrollmentOrigin(origin)
		if err != nil {
			return ClusterInvitation{}, "", err
		}
	}
	token := auth.NewToken(32)
	if token == "" {
		return ClusterInvitation{}, "", errors.New("generate cluster invitation")
	}
	var invitation ClusterInvitation
	err := s.clusterWriteTransaction(ctx, func(tx *gorm.DB) error {
		if err := requireClusterIdentity(tx, clusterID); err != nil {
			return err
		}
		var administrator User
		admins := s.InTenant(DefaultTenantID)
		err := admins.users(admins.mark(tx)).Where("id = ? AND role = ?", issuedBy, "admin").First(&administrator).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return ErrClusterAdministratorRequired
		}
		if err != nil {
			return err
		}
		now := tx.NowFunc().UTC()
		if err := validateReplacementBindingTx(tx, clusterID, replacesKey, "", "", "", toClusterMembers(liveMembers), now); err != nil {
			return err
		}
		invitation = ClusterInvitation{
			TokenHash:                  HashToken(token),
			ClusterID:                  clusterID,
			IssuedBy:                   issuedBy,
			AuthorizedEnrollmentOrigin: origin,
			ReplacesKeyFingerprint:     replacesKey,
			CreatedAt:                  now,
			ExpiresAt:                  now.Add(validFor),
		}
		return tx.Create(&invitation).Error
	})
	if err != nil {
		return ClusterInvitation{}, "", err
	}
	return invitation, token, nil
}

// ErrClusterLiveMembersUnavailable is returned when claiming a replacement-bound
// invitation could not read live Raft membership; the invitation token is not
// consumed and callers should retry.
var ErrClusterLiveMembersUnavailable = errors.New("live cluster membership is temporarily unavailable")

// ClaimClusterInvitationWithReplacement atomically claims an invitation and,
// when the invitation carries a ReplacesKeyFingerprint binding, re-validates
// all Decision 22 binding rules (including same_address and same_member) inside
// the same transaction so any refusal rolls back without consuming the token.
func (s *Store) ClaimClusterInvitationWithReplacement(ctx context.Context, clusterID, token, keyFingerprint, address, origin string, liveMembers []ClusterLiveMember, liveErr error) (ClusterAdmission, error) {
	if !validClusterDigest(token, 32) || !validClusterDigest(keyFingerprint, 32) {
		return ClusterAdmission{}, ErrClusterInvitationRejected
	}
	if origin != "" {
		var err error
		origin, err = normalizeClusterEnrollmentOrigin(origin)
		if err != nil {
			return ClusterAdmission{}, err
		}
	}
	address, err := normalizeClusterMemberAddress(address)
	if err != nil {
		return ClusterAdmission{}, err
	}
	var admission ClusterAdmission
	err = s.membershipWriteTransaction(ctx, func(tx *gorm.DB) error {
		if err := requireClusterIdentity(tx, clusterID); err != nil {
			return err
		}
		var invitation ClusterInvitation
		err := tx.Where("token_hash = ? AND cluster_id = ?", HashToken(token), clusterID).First(&invitation).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return ErrClusterInvitationRejected
		}
		if err != nil {
			return err
		}
		now := tx.NowFunc().UTC()
		if invitation.ConsumedAt != nil || !invitation.ExpiresAt.After(now) || invitation.AuthorizedEnrollmentOrigin != origin {
			return ErrClusterInvitationRejected
		}
		if invitation.ReplacesKeyFingerprint != "" {
			if liveErr != nil {
				return ErrClusterLiveMembersUnavailable
			}
			if err := validateReplacementBindingTx(tx, clusterID, invitation.ReplacesKeyFingerprint, invitation.TokenHash, keyFingerprint, address, toClusterMembers(liveMembers), now); err != nil {
				return err
			}
		}
		claimed := tx.Model(&ClusterInvitation{}).Where("token_hash = ? AND consumed_at IS NULL", invitation.TokenHash).Update("consumed_at", now)
		if claimed.Error != nil {
			return claimed.Error
		}
		if claimed.RowsAffected != 1 {
			return ErrClusterInvitationRejected
		}
		var conflicts int64
		if err := tx.Model(&ClusterAdmission{}).Where("key_fingerprint = ? OR (address = ? AND revoked_at IS NULL)", keyFingerprint, address).Count(&conflicts).Error; err != nil {
			return err
		}
		if conflicts != 0 {
			return ErrClusterAdmissionRejected
		}
		admission = ClusterAdmission{KeyFingerprint: keyFingerprint, InvitationHash: invitation.TokenHash, Address: address, AdmittedAt: now}
		if err := tx.Create(&admission).Error; err != nil {
			return err
		}
		return advanceClusterAuthorization(tx)
	})
	if err != nil {
		return ClusterAdmission{}, err
	}
	return admission, nil
}

func validateReplacementBindingTx(tx *gorm.DB, clusterID, replacesKey, excludeTokenHash, joinerKey, joinerAddress string, liveMembers []cluster.Member, now time.Time) error {
	if joinerKey != "" && joinerKey == replacesKey {
		return replacementBindingRefused(replacementReasonSameMember, replacesKey)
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
	admByKey := make(map[string]ClusterAdmission, len(admissions))
	admByInv := make(map[string]ClusterAdmission, len(admissions))
	for _, a := range admissions {
		admByKey[a.KeyFingerprint] = a
		if a.InvitationHash != "" {
			admByInv[a.InvitationHash] = a
		}
	}
	targetAdm, ok := admByKey[replacesKey]
	if !ok || targetAdm.RevokedAt != nil {
		return replacementBindingRefused(replacementReasonTargetNotMember, replacesKey)
	}
	binding, err := BindClusterMembersDetailed(liveMembers, admissions)
	if err != nil {
		return replacementBindingRefused(replacementReasonTargetNotMember, replacesKey)
	}
	boundByKey := make(map[string]ClusterTransportMember, len(binding.Bound))
	boundKeys := make(map[string]bool, len(binding.Bound))
	for _, b := range binding.Bound {
		boundByKey[b.KeyFingerprint] = b
		boundKeys[b.KeyFingerprint] = true
	}
	boundTarget, targetBound := boundByKey[replacesKey]
	if !targetBound {
		return replacementBindingRefused(replacementReasonTargetNotMember, replacesKey)
	}
	if joinerAddress != "" {
		if comparable, equal := CompareClusterAddresses(joinerAddress, targetAdm.Address); comparable && equal {
			return replacementBindingRefused(replacementReasonSameAddress, replacesKey)
		}
		if comparable, equal := CompareClusterAddresses(joinerAddress, boundTarget.Address); comparable && equal {
			return replacementBindingRefused(replacementReasonSameAddress, replacesKey)
		}
	}
	admissionInUse := func(a ClusterAdmission) bool {
		if a.RevokedAt != nil {
			return false
		}
		if boundKeys[a.KeyFingerprint] {
			return true
		}
		if a.InvitationHash != "" {
			if inv, ok := invByHash[a.InvitationHash]; ok {
				if end, has := AdmissionReadWindowEnd(a, &inv); has && !now.After(end) {
					return true
				}
			}
		}
		return false
	}
	// Check if target is itself the joiner of another active replacement binding (no chaining).
	if targetAdm.InvitationHash != "" {
		if targetInv, ok := invByHash[targetAdm.InvitationHash]; ok && targetInv.ReplacesKeyFingerprint != "" {
			if prevTarget, ok := admByKey[targetInv.ReplacesKeyFingerprint]; ok && prevTarget.RevokedAt == nil {
				return replacementBindingRefused(replacementReasonTargetIsJoiner, replacesKey)
			}
		}
	}
	// Check if any other active binding already targets replacesKey.
	for _, inv := range invitations {
		if inv.ReplacesKeyFingerprint != replacesKey || inv.TokenHash == excludeTokenHash {
			continue
		}
		if inv.ConsumedAt == nil {
			if inv.ExpiresAt.After(now) {
				return replacementBindingRefused(replacementReasonTargetBound, replacesKey)
			}
			continue
		}
		if claimer, ok := admByInv[inv.TokenHash]; ok && admissionInUse(claimer) {
			return replacementBindingRefused(replacementReasonTargetBound, replacesKey)
		}
	}
	return nil
}

func replacementBindingRefused(reason, replacesKey string) error {
	return messages.NewProductError(
		messages.ErrorClusterMemberReplacementRefused,
		"replacement binding refused: "+reason,
		map[string]any{"reason": reason, "replaces_key_fingerprint": replacesKey},
	)
}

// ClusterAdmissionReplacesKey returns the ReplacesKeyFingerprint of the
// invitation that created keyFingerprint's admission, or "" if none.
func (s *Store) ClusterAdmissionReplacesKey(ctx context.Context, clusterID, keyFingerprint string) (string, error) {
	if !validClusterDigest(keyFingerprint, 32) {
		return "", nil
	}
	var replaces string
	err := s.membershipTransaction(ctx, func(tx *gorm.DB) error {
		var admissions []ClusterAdmission
		if err := tx.Where("key_fingerprint = ?", keyFingerprint).Limit(1).Find(&admissions).Error; err != nil {
			return err
		}
		if len(admissions) == 0 || admissions[0].InvitationHash == "" {
			return nil
		}
		var invitations []ClusterInvitation
		if err := tx.Where("token_hash = ? AND cluster_id = ?", admissions[0].InvitationHash, clusterID).Limit(1).Find(&invitations).Error; err != nil {
			return err
		}
		if len(invitations) > 0 {
			replaces = invitations[0].ReplacesKeyFingerprint
		}
		return nil
	})
	return replaces, err
}
