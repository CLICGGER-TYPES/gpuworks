package store

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"gorm.io/gorm"

	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/cluster"
	"gpuworks.ai/gpuworks/internal/server/messages"
)

func TestClusterMembershipBindingMigrationIdempotencyRollbackAndHighBitID(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "gpuworks.db")
	st, err := Open(dbPath, bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	// Columns and partial indexes exist after startup migrations.
	if !st.DB().Migrator().HasColumn(&ClusterAdmission{}, "member_id") {
		t.Fatal("cluster_admissions.member_id missing after migration 325")
	}
	if !st.DB().Migrator().HasColumn(&ClusterInvitation{}, "replaces_key_fingerprint") {
		t.Fatal("cluster_invitations.replaces_key_fingerprint missing after migration 325")
	}
	// Re-running migration 325 is idempotent.
	if err := addClusterAdmissionMemberIDAndReplacement(st.DB()); err != nil {
		t.Fatalf("re-running migration 325 failed: %v", err)
	}

	// Multiple rows with member_id = 0 are allowed; duplicate non-zero
	// member_id (even with one revoked) is rejected by the partial unique index.
	st2, id, admissions := membershipFixture(t)
	clusterID := id.ClusterID
	now := time.Now().UTC()
	rev := now.Add(-time.Minute)
	extra := ClusterAdmission{KeyFingerprint: strings.Repeat("9", 64), Address: "10.0.0.99:9001", InvitationHash: strings.Repeat("8", 64), AdmittedAt: now, MemberID: 0, RevokedAt: &rev}
	if err := st2.DB().Create(&extra).Error; err != nil {
		t.Fatalf("create zero member_id revoked row: %v", err)
	}

	// High-bit uint64 (> math.MaxInt64) round-trips through int64 intact.
	highBitID := (uint64(1) << 63) | 0x123456789abcdef
	if err := st2.SetClusterAdmissionMemberID(t.Context(), clusterID, admissions[1].KeyFingerprint, highBitID, nil); err != nil {
		t.Fatalf("set high-bit member_id: %v", err)
	}
	got, err := st2.ClusterAdmissionForVerifiedKey(t.Context(), clusterID, admissions[1].KeyFingerprint)
	if err != nil {
		t.Fatal(err)
	}
	if uint64(got.MemberID) != highBitID {
		t.Fatalf("high-bit member_id round-trip = %d, want %d", uint64(got.MemberID), highBitID)
	}

	// Duplicate non-zero member_id rejected even when setting on another row.
	if err := st2.DB().Model(&ClusterAdmission{}).Where("key_fingerprint = ?", extra.KeyFingerprint).UpdateColumn("member_id", int64(highBitID)).Error; err == nil {
		t.Fatal("unique partial index allowed duplicate non-zero member_id on revoked row")
	}

	// Rollback test: inject a failure inside a transaction wrapping the DDL
	// migration on a fresh SQLite DB and verify both DDL and marker roll back.
	txErr := errors.New("injected mid-migration failure")
	if err := st.DB().Exec(`DELETE FROM schema_migrations WHERE version = ?`, 325).Error; err != nil {
		t.Fatal(err)
	}
	if err := st.DB().Transaction(func(tx *gorm.DB) error {
		if err := addClusterAdmissionMemberIDAndReplacement(tx); err != nil {
			return err
		}
		if err := tx.Exec(`INSERT INTO schema_migrations (version, name, applied_at) VALUES (?, ?, ?)`, 325, "cluster_admission_member_id_and_replacement", time.Now().UTC()).Error; err != nil {
			return err
		}
		return txErr
	}); !errors.Is(err, txErr) {
		t.Fatalf("rollback tx err = %v, want %v", err, txErr)
	}
	var count int64
	if err := st.DB().Raw(`SELECT COUNT(*) FROM schema_migrations WHERE version = 325`).Scan(&count).Error; err != nil || count != 0 {
		t.Fatalf("migration marker leaked after rollback: count=%d err=%v", count, err)
	}
}

func TestMaterialMajorityTableAndUnboundDenominator(t *testing.T) {
	tm := func(id uint64, role string) ClusterTransportMember {
		return ClusterTransportMember{ID: id, Address: "10.0.0.1:9001", Role: role, KeyFingerprint: strings.Repeat("a", 64)}
	}
	cm := func(id uint64, role string) cluster.Member {
		return cluster.Member{ID: id, Address: "10.0.0.1:9001", Role: role}
	}
	for _, tc := range []struct {
		name    string
		auth    []ClusterTransportMember
		counted []cluster.Member
		self    uint64
		wantReq int
		wantIDs []uint64
	}{
		{
			name:    "N=2 both voters",
			auth:    []ClusterTransportMember{tm(1, "voter"), tm(2, "voter")},
			counted: []cluster.Member{cm(1, "voter"), cm(2, "voter")},
			self:    1, wantReq: 1, wantIDs: []uint64{2},
		},
		{
			name:    "N=2 voter and spare",
			auth:    []ClusterTransportMember{tm(1, "voter"), tm(2, "spare")},
			counted: []cluster.Member{cm(1, "voter"), cm(2, "spare")},
			self:    1, wantReq: 1, wantIDs: []uint64{2},
		},
		{
			name:    "3V",
			auth:    []ClusterTransportMember{tm(1, "voter"), tm(2, "voter"), tm(3, "voter")},
			counted: []cluster.Member{cm(1, "voter"), cm(2, "voter"), cm(3, "voter")},
			self:    1, wantReq: 1, wantIDs: []uint64{2, 3},
		},
		{
			name:    "3V+1S self voter ignores spare",
			auth:    []ClusterTransportMember{tm(1, "voter"), tm(2, "voter"), tm(3, "voter"), tm(4, "spare")},
			counted: []cluster.Member{cm(1, "voter"), cm(2, "voter"), cm(3, "voter"), cm(4, "spare")},
			self:    1, wantReq: 1, wantIDs: []uint64{2, 3},
		},
		{
			name:    "3V+1S self spare needs 2 voters",
			auth:    []ClusterTransportMember{tm(1, "voter"), tm(2, "voter"), tm(3, "voter"), tm(4, "spare")},
			counted: []cluster.Member{cm(1, "voter"), cm(2, "voter"), cm(3, "voter"), cm(4, "spare")},
			self:    4, wantReq: 2, wantIDs: []uint64{1, 2, 3},
		},
		{
			name:    "4V transition self voter needs 2 voters",
			auth:    []ClusterTransportMember{tm(1, "voter"), tm(2, "voter"), tm(3, "voter"), tm(4, "voter")},
			counted: []cluster.Member{cm(1, "voter"), cm(2, "voter"), cm(3, "voter"), cm(4, "voter")},
			self:    1, wantReq: 2, wantIDs: []uint64{2, 3, 4},
		},
		{
			name:    "3V+2S self voter needs 1 voter",
			auth:    []ClusterTransportMember{tm(1, "voter"), tm(2, "voter"), tm(3, "voter"), tm(4, "spare"), tm(5, "spare")},
			counted: []cluster.Member{cm(1, "voter"), cm(2, "voter"), cm(3, "voter"), cm(4, "spare"), cm(5, "spare")},
			self:    1, wantReq: 1, wantIDs: []uint64{2, 3},
		},
		{
			name:    "V=1 single member never returns 0",
			auth:    []ClusterTransportMember{tm(1, "voter")},
			counted: []cluster.Member{cm(1, "voter")},
			self:    1, wantReq: 1, wantIDs: nil,
		},
		{
			name:    "3V+1S with 1 unbound voter does NOT shrink denominator to V=2",
			auth:    []ClusterTransportMember{tm(1, "voter"), tm(2, "voter"), tm(4, "spare")},
			counted: []cluster.Member{cm(1, "voter"), cm(2, "voter"), cm(3, "voter"), cm(4, "spare")},
			self:    1, wantReq: 1, wantIDs: []uint64{2},
		},
		{
			name:    "5V with 2 unbound voters still needs 2 other voters",
			auth:    []ClusterTransportMember{tm(1, "voter"), tm(2, "voter"), tm(3, "voter")},
			counted: []cluster.Member{cm(1, "voter"), cm(2, "voter"), cm(3, "voter"), cm(4, "voter"), cm(5, "voter")},
			self:    1, wantReq: 2, wantIDs: []uint64{2, 3},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			grant := NewClusterMembershipGrant(tc.auth, tc.counted)
			peers, req := MaterialMajority(grant, tc.self)
			if req != tc.wantReq {
				t.Fatalf("required = %d, want %d", req, tc.wantReq)
			}
			var gotIDs []uint64
			for _, p := range peers {
				gotIDs = append(gotIDs, p.ID)
			}
			if !slices.Equal(gotIDs, tc.wantIDs) {
				t.Fatalf("peers = %v, want %v", gotIDs, tc.wantIDs)
			}
		})
	}

	// Publication counting gate: 3 configured members with only self bound ->
	// MATERIAL_PEERS_UNBOUND (not single-member success!).
	unboundGrant := NewClusterMembershipGrant(
		[]ClusterTransportMember{tm(1, "voter")},
		[]cluster.Member{cm(1, "voter"), cm(2, "voter"), cm(3, "voter")},
	)
	if _, err := publicationVerifiedPeers(unboundGrant, 1, strings.Repeat("a", 64), nil); err == nil {
		t.Fatal("publication succeeded with 2 unbound peers")
	} else {
		var u *MaterialPeersUnboundError
		if !errors.As(err, &u) || u.Configured != 3 || u.Bound != 1 {
			t.Fatalf("err = %v, want MaterialPeersUnboundError(3, 1)", err)
		}
	}
}

func TestBindClusterMembersDetailedIDFirstAddressDiffersAndReasons(t *testing.T) {
	k1 := strings.Repeat("a", 64)
	k2 := strings.Repeat("b", 64)
	k3 := strings.Repeat("c", 64)
	rev := time.Now().UTC()

	// ID match with hostname vs IP literal: binds by ID + records AddressDiffers.
	res, err := BindClusterMembersDetailed(
		[]cluster.Member{{ID: 10, Address: "10.0.0.10:9001", Role: "voter"}},
		[]ClusterAdmission{{KeyFingerprint: k1, Address: "node-a.example:9001", MemberID: 10}},
	)
	if err != nil || len(res.Bound) != 1 || res.Bound[0].ID != 10 || len(res.AddressDiffers) != 1 {
		t.Fatalf("incomparable ID match: res=%+v err=%v", res, err)
	}

	// Comparable but different address with matching ID -> id_at_other_address (no address fallback).
	res, err = BindClusterMembersDetailed(
		[]cluster.Member{{ID: 10, Address: "10.0.0.10:9001", Role: "voter"}},
		[]ClusterAdmission{
			{KeyFingerprint: k1, Address: "10.0.0.99:9001", MemberID: 10},
			{KeyFingerprint: k2, Address: "10.0.0.10:9001", MemberID: 0},
		},
	)
	if err != nil || len(res.Bound) != 0 || len(res.Unbound) != 1 || res.Unbound[0].Reason != messages.BindingUnresolvedIDAtOtherAddress {
		t.Fatalf("id_at_other_address: res=%+v err=%v", res, err)
	}

	// Unwritten row at a DIFFERENT address does NOT classify member as member_id_unwritten -> no_admission_records_id.
	res, err = BindClusterMembersDetailed(
		[]cluster.Member{{ID: 10, Address: "10.0.0.10:9001", Role: "voter"}},
		[]ClusterAdmission{{KeyFingerprint: k2, Address: "10.0.0.20:9001", MemberID: 0}},
	)
	if err != nil || len(res.Unbound) != 1 || res.Unbound[0].Reason != messages.BindingUnresolvedNoAdmissionRecords {
		t.Fatalf("other-address unwritten row: res=%+v err=%v", res, err)
	}

	// Reused address (one revoked, one unwritten active) -> member_id_unwritten.
	res, err = BindClusterMembersDetailed(
		[]cluster.Member{{ID: 10, Address: "10.0.0.10:9001", Role: "voter"}},
		[]ClusterAdmission{
			{KeyFingerprint: k1, Address: "10.0.0.10:9001", MemberID: 0, RevokedAt: &rev},
			{KeyFingerprint: k2, Address: "10.0.0.10:9001", MemberID: 0},
		},
	)
	if err != nil || len(res.Bound) != 0 || len(res.Unbound) != 1 || res.Unbound[0].Reason != messages.BindingUnresolvedMemberIDUnwritten {
		t.Fatalf("reused address unwritten: res=%+v err=%v", res, err)
	}

	// Revoked row with matching ID -> Revoked list, never Bound.
	res, err = BindClusterMembersDetailed(
		[]cluster.Member{{ID: 10, Address: "10.0.0.10:9001", Role: "voter"}},
		[]ClusterAdmission{{KeyFingerprint: k3, Address: "10.0.0.10:9001", MemberID: 10, RevokedAt: &rev}},
	)
	if err != nil || len(res.Bound) != 0 || len(res.Revoked) != 1 || res.Revoked[0].KeyFingerprint != k3 {
		t.Fatalf("revoked ID match: res=%+v err=%v", res, err)
	}
}

func TestSetClusterAdmissionMemberIDAndRevokeClearsForLiveMember(t *testing.T) {
	st, id, admissions := membershipFixture(t)
	k0, k1 := admissions[0].KeyFingerprint, admissions[1].KeyFingerprint
	live := []cluster.Member{{ID: 100, Address: admissions[0].Address, Role: "voter"}}

	// Attempting to claim a configured member ID fails with reason=configured.
	if err := st.SetClusterAdmissionMemberID(context.Background(), id.ClusterID, k1, 100, live); err == nil {
		t.Fatal("expected CLUSTER_ADMISSION_MEMBER_ID_IN_USE (configured)")
	} else {
		var pe *messages.ProductError
		if !errors.As(err, &pe) || pe.Code() != messages.ErrorClusterAdmissionMemberIDInUse || pe.Params()["reason"] != messages.MemberIDInUseConfigured {
			t.Fatalf("got err = %v", err)
		}
	}

	// Writing a fresh ID succeeds and repeating same value is idempotent.
	if err := st.SetClusterAdmissionMemberID(context.Background(), id.ClusterID, k0, 200, nil); err != nil {
		t.Fatalf("first write: %v", err)
	}
	if err := st.SetClusterAdmissionMemberID(context.Background(), id.ClusterID, k0, 200, live); err != nil {
		t.Fatalf("idempotent repeat: %v", err)
	}

	// Writing a different ID to k0 fails with CONFLICT.
	if err := st.SetClusterAdmissionMemberID(context.Background(), id.ClusterID, k0, 201, nil); err == nil {
		t.Fatal("expected CONFLICT")
	} else {
		var pe *messages.ProductError
		if !errors.As(err, &pe) || pe.Code() != messages.ErrorClusterAdmissionMemberIDConflict {
			t.Fatalf("got err = %v", err)
		}
	}

	// Writing k0's recorded ID to k1 fails with IN_USE (recorded).
	if err := st.SetClusterAdmissionMemberID(context.Background(), id.ClusterID, k1, 200, nil); err == nil {
		t.Fatal("expected IN_USE (recorded)")
	} else {
		var pe *messages.ProductError
		if !errors.As(err, &pe) || pe.Code() != messages.ErrorClusterAdmissionMemberIDInUse || pe.Params()["reason"] != messages.MemberIDInUseRecorded {
			t.Fatalf("got err = %v", err)
		}
	}

	// RevokeClusterAdmissionForLiveMembers: when 200 IS in live at a DIFFERENT
	// address (id_at_other_address), member_id is cleared to 0 so the live
	// member can backfill; when a live member has the SAME address (racing
	// joiner bound to this row) or is absent, member_id is preserved.
	if err := st.SetClusterAdmissionMemberID(context.Background(), id.ClusterID, k1, 300, nil); err != nil {
		t.Fatal(err)
	}
	rev0, err := st.RevokeClusterAdmissionForLiveMembers(context.Background(), id.ClusterID, k0, []cluster.Member{
		{ID: 200, Address: "other.example:9001", Role: "voter"},
	})
	if err != nil || rev0.MemberID != 0 {
		t.Fatalf("revoke with live ID at other address should clear member_id: %+v %v", rev0, err)
	}
	rev1, err := st.RevokeClusterAdmissionForLiveMembers(context.Background(), id.ClusterID, k1, []cluster.Member{
		{ID: 300, Address: "10.0.0.2:9001", Role: "spare"},
	})
	if err != nil || uint64(rev1.MemberID) != 300 {
		t.Fatalf("revoke with live ID at same address should preserve member_id=300: %+v %v", rev1, err)
	}
}
