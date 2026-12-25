package store

import (
	"errors"
	"strings"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/messages"
)

func TestClusterReplacementBindingValidationAndRollback(t *testing.T) {
	st := newTestStore(t)
	ctx := t.Context()

	admin := User{Username: "admin-replace", PasswordHash: "x", Role: "admin", TenantID: DefaultTenantID}
	if err := st.db.WithContext(ctx).Create(&admin).Error; err != nil {
		t.Fatalf("create admin: %v", err)
	}

	seedKey := strings.Repeat("a", 64)
	member2Key := strings.Repeat("b", 64)
	member3Key := strings.Repeat("c", 64)
	joinerKey := strings.Repeat("d", 64)
	otherKey := strings.Repeat("f", 64)

	clusterID := strings.Repeat("2", 32)
	if _, err := st.InitializeClusterIdentity(ctx, ClusterIdentity{
		ClusterID:     clusterID,
		CAFingerprint: strings.Repeat("1", 64),
		Protocol:      1,
	}); err != nil {
		t.Fatalf("InitializeClusterIdentity: %v", err)
	}
	if _, err := st.InitializeClusterSeedAdmission(ctx, clusterID, seedKey, "10.0.0.1:9001"); err != nil {
		t.Fatalf("InitializeClusterSeedAdmission: %v", err)
	}
	if err := st.SetClusterAdmissionMemberID(ctx, clusterID, seedKey, 1, nil); err != nil {
		t.Fatalf("SetClusterAdmissionMemberID seed: %v", err)
	}

	admitMember := func(key, addr string, id uint64) {
		t.Helper()
		_, tok, err := st.IssueClusterInvitationWithOrigin(ctx, clusterID, admin.ID, 10*time.Minute, "")
		if err != nil {
			t.Fatalf("issue %s: %v", key, err)
		}
		if _, err := st.ClaimClusterInvitation(ctx, clusterID, tok, key, addr); err != nil {
			t.Fatalf("claim %s: %v", key, err)
		}
		if err := st.SetClusterAdmissionMemberID(ctx, clusterID, key, id, nil); err != nil {
			t.Fatalf("set member id %s: %v", key, err)
		}
	}
	admitMember(member2Key, "10.0.0.2:9001", 2)
	admitMember(member3Key, "10.0.0.3:9001", 3)

	live := []ClusterLiveMember{
		{ID: 1, Address: "10.0.0.1:9001", Role: "voter"},
		{ID: 2, Address: "10.0.0.2:9001", Role: "voter"},
		{ID: 3, Address: "10.0.0.3:9001", Role: "voter"},
	}

	assertBindingReason := func(t *testing.T, err error, wantReason string) {
		t.Helper()
		var pe *messages.ProductError
		if !errors.As(err, &pe) || pe.Code() != messages.ErrorClusterMemberReplacementRefused {
			t.Fatalf("expected %s(%s), got %v", messages.ErrorClusterMemberReplacementRefused, wantReason, err)
		}
		if pe.Params()["reason"] != wantReason {
			t.Fatalf("reason=%v, want %q", pe.Params()["reason"], wantReason)
		}
	}

	// 1. target_not_member: unknown key not in live membership.
	_, _, err := st.IssueClusterInvitationWithReplacement(ctx, clusterID, admin.ID, 10*time.Minute, "", otherKey, live)
	assertBindingReason(t, err, replacementReasonTargetNotMember)

	// 2. Issue valid replacement invitation targeting member3Key.
	inv, tok, err := st.IssueClusterInvitationWithReplacement(ctx, clusterID, admin.ID, 10*time.Minute, "", member3Key, live)
	if err != nil {
		t.Fatalf("IssueClusterInvitationWithReplacement: %v", err)
	}
	if inv.ReplacesKeyFingerprint != member3Key {
		t.Fatalf("ReplacesKeyFingerprint=%q, want %q", inv.ReplacesKeyFingerprint, member3Key)
	}

	// 3. target_bound: issuing a second replacement for member3Key while the first is active fails.
	_, _, err = st.IssueClusterInvitationWithReplacement(ctx, clusterID, admin.ID, 10*time.Minute, "", member3Key, live)
	assertBindingReason(t, err, replacementReasonTargetBound)

	// 4a. liveErr != nil: returns ErrClusterLiveMembersUnavailable without consuming tok.
	if _, err = st.ClaimClusterInvitationWithReplacement(ctx, clusterID, tok, joinerKey, "10.0.0.4:9001", "", nil, errors.New("raft unavailable")); !errors.Is(err, ErrClusterLiveMembersUnavailable) {
		t.Fatalf("liveErr != nil: got %v, want ErrClusterLiveMembersUnavailable", err)
	}

	// 4. same_address on claim: claiming at member3's address is refused AND rolls back so tok stays unconsumed!
	_, err = st.ClaimClusterInvitationWithReplacement(ctx, clusterID, tok, joinerKey, "10.0.0.3:9001", "", live, nil)
	assertBindingReason(t, err, replacementReasonSameAddress)

	// 5. same_member on claim: claiming with target's own key is refused AND rolls back.
	_, err = st.ClaimClusterInvitationWithReplacement(ctx, clusterID, tok, member3Key, "10.0.0.4:9001", "", live, nil)
	assertBindingReason(t, err, replacementReasonSameMember)

	// 6. Claiming with a new address and new key succeeds (proving rollback kept tok unconsumed!).
	adm, err := st.ClaimClusterInvitationWithReplacement(ctx, clusterID, tok, joinerKey, "10.0.0.4:9001", "", live, nil)
	if err != nil {
		t.Fatalf("ClaimClusterInvitationWithReplacement after rollback: %v", err)
	}
	replaces, err := st.ClusterAdmissionReplacesKey(ctx, clusterID, joinerKey)
	if err != nil || replaces != member3Key {
		t.Fatalf("ClusterAdmissionReplacesKey=%q err=%v, want %q", replaces, err, member3Key)
	}

	// 7. target_bound still holds while joinerKey is in its read window.
	_, _, err = st.IssueClusterInvitationWithReplacement(ctx, clusterID, admin.ID, 10*time.Minute, "", member3Key, live)
	assertBindingReason(t, err, replacementReasonTargetBound)

	// 8. target_is_joiner: once joinerKey enters membership, cannot issue a replacement targeting joinerKey while its replacement is active!
	if err := st.SetClusterAdmissionMemberID(ctx, clusterID, joinerKey, 4, toClusterMembers(live)); err != nil {
		t.Fatalf("set joiner member id: %v", err)
	}
	liveWithJoiner := append(append([]ClusterLiveMember(nil), live...), ClusterLiveMember{ID: 4, Address: "10.0.0.4:9001", Role: "spare"})
	_, _, err = st.IssueClusterInvitationWithReplacement(ctx, clusterID, admin.ID, 10*time.Minute, "", joinerKey, liveWithJoiner)
	assertBindingReason(t, err, replacementReasonTargetIsJoiner)

	// 9. Expired non-member admission no longer holds target_bound!
	past := time.Now().UTC().Add(-2 * time.Hour)
	if err := st.db.WithContext(ctx).Model(&ClusterAdmission{}).Where("key_fingerprint = ?", adm.KeyFingerprint).Update("admitted_at", past).Error; err != nil {
		t.Fatalf("backdate joiner admission: %v", err)
	}
	inv2, _, err := st.IssueClusterInvitationWithReplacement(ctx, clusterID, admin.ID, time.Second, "", member3Key, live)
	if err != nil {
		t.Fatalf("expected expired non-member admission not to hold binding: %v", err)
	}

	// 10. Expired unconsumed invitation does NOT hold target_bound!
	if err := st.db.WithContext(ctx).Model(&ClusterInvitation{}).Where("token_hash = ?", inv2.TokenHash).Update("expires_at", past).Error; err != nil {
		t.Fatalf("backdate invitation: %v", err)
	}
	_, _, err = st.IssueClusterInvitationWithReplacement(ctx, clusterID, admin.ID, 10*time.Minute, "", member3Key, live)
	if err != nil {
		t.Fatalf("expected expired unconsumed invitation not to hold binding: %v", err)
	}
}
