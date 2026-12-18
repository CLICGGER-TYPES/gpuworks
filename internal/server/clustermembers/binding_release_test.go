package clustermembers

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/cluster"
	"gpuworks.ai/gpuworks/internal/server/messages"
)

func TestRemoveByMemberIDClearAddressLeaveAndRelease(t *testing.T) {
	t.Run("remove by member_id rules", func(t *testing.T) {
		revAt := time.Now().UTC()
		f := &fakeCluster{
			self:   1,
			leader: 1,
			members: []cluster.Member{
				{ID: 1, Address: "10.0.0.1:9001", Role: "voter"},
				{ID: 2, Address: "10.0.0.2:9001", Role: "voter"},
				{ID: 3, Address: "10.0.0.3:9001", Role: "voter"},
				{ID: 4, Address: "10.0.0.4:9001", Role: "spare"},
				{ID: 5, Address: "10.0.0.5:9001", Role: "spare"},
			},
			admissions: []Admission{
				{KeyFingerprint: key(1), Address: "10.0.0.1:9001", MemberID: 1},
				{KeyFingerprint: key(2), Address: "node2.example:9001", MemberID: 2}, // incomparable, still active bound!
				{KeyFingerprint: key(3), Address: "10.0.0.3:9001", MemberID: 3},
				{KeyFingerprint: key(4), Address: "10.0.0.4:9001", MemberID: 4, RevokedAt: &revAt},
				// Member 5 has no admission (no_admission_records_id).
			},
		}
		svc := New("cluster-1", f, f.list, f, f.deliver)

		// Active ID-bound member (even with incomparable address) refused with use_key.
		if _, err := svc.Remove(t.Context(), dto.ClusterMemberRemoveRequest{MemberID: "2"}); err == nil {
			t.Fatal("expected use_key refusal for active ID-bound member")
		} else {
			var pe *messages.ProductError
			if !errors.As(err, &pe) || pe.Code() != messages.ErrorClusterMemberRemoveByIDRefused || pe.Params()["reason"] != messages.RemoveByIDUseKey {
				t.Fatalf("got err = %v", err)
			}
		}

		// Unbound member 5 removed without revoking any admission.
		got, err := svc.Remove(t.Context(), dto.ClusterMemberRemoveRequest{MemberID: "5"})
		if err != nil || !slices.Equal(got.Steps, []string{StepLeftMembership}) || !slices.Equal(f.calls, []string{"remove"}) {
			t.Fatalf("remove unbound member 5: got=%+v calls=%v err=%v", got, f.calls, err)
		}

		// Revoked-admission member 4 removed without revoking again.
		f.calls = nil
		got, err = svc.Remove(t.Context(), dto.ClusterMemberRemoveRequest{MemberID: "4"})
		if err != nil || !slices.Equal(got.Steps, []string{StepLeftMembership}) || !slices.Equal(f.calls, []string{"remove"}) {
			t.Fatalf("remove revoked member 4: got=%+v calls=%v err=%v", got, f.calls, err)
		}

		// Invalid admission row refuses with admission_rows_invalid.
		f.admissions[0].Address = "BAD_ADDR"
		if _, err := svc.Remove(t.Context(), dto.ClusterMemberRemoveRequest{MemberID: "3"}); err == nil {
			t.Fatal("expected admission_rows_invalid")
		} else {
			var pe *messages.ProductError
			if !errors.As(err, &pe) || pe.Code() != messages.ErrorClusterMemberRemoveByIDRefused || pe.Params()["reason"] != messages.RemoveByIDAdmissionRowsInvalid {
				t.Fatalf("got err = %v", err)
			}
		}
	})

	t.Run("clear-address rules", func(t *testing.T) {
		revAt := time.Now().UTC()
		f := &fakeCluster{
			self:   1,
			leader: 2,
			members: []cluster.Member{
				{ID: 1, Address: "10.0.0.1:9001", Role: "voter"},
				{ID: 2, Address: "10.0.0.2:9001", Role: "voter"},
				{ID: 3, Address: "10.0.0.3:9001", Role: "voter"},
				{ID: 40, Address: "10.0.0.4:9001", Role: "spare"},
			},
			admissions: []Admission{
				{KeyFingerprint: key(1), Address: "10.0.0.1:9001", MemberID: 1},
				{KeyFingerprint: key(2), Address: "10.0.0.2:9001", MemberID: 2},
				{KeyFingerprint: key(3), Address: "10.0.0.3:9001", MemberID: 3},
				{KeyFingerprint: key(4), Address: "10.0.0.4:9001", MemberID: 40, RevokedAt: &revAt},
				{KeyFingerprint: key(5), Address: "10.0.0.4:9001", MemberID: 41},
			},
		}
		svc := New("cluster-1", f, f.list, f, f.deliver)

		// Non-leader -> CLUSTER_NOT_LEADER.
		if err := svc.ClearAddress(t.Context(), key(5), 40); err == nil {
			t.Fatal("expected CLUSTER_NOT_LEADER")
		} else {
			var pe *messages.ProductError
			if !errors.As(err, &pe) || pe.Code() != messages.ErrorClusterNotLeader || pe.Params()["leader_address"] != "10.0.0.2:9001" {
				t.Fatalf("got err = %v", err)
			}
		}

		f.leader = 1
		// Wrong caller (revoked) -> not_address_holder.
		if err := svc.ClearAddress(t.Context(), key(4), 40); err == nil {
			t.Fatal("expected not_address_holder")
		} else {
			var pe *messages.ProductError
			if !errors.As(err, &pe) || pe.Code() != messages.ErrorClusterAddressClearRefused || pe.Params()["reason"] != messages.AddressClearNotAddressHolder {
				t.Fatalf("got err = %v", err)
			}
		}
		// Wrong member ID -> member_id_mismatch.
		if err := svc.ClearAddress(t.Context(), key(5), 99); err == nil {
			t.Fatal("expected member_id_mismatch")
		} else {
			var pe *messages.ProductError
			if !errors.As(err, &pe) || pe.Params()["reason"] != messages.AddressClearMemberIDMismatch {
				t.Fatalf("got err = %v", err)
			}
		}
		// Active bound member -> member_is_bound.
		if err := svc.ClearAddress(t.Context(), key(2), 2); err == nil {
			t.Fatal("expected member_is_bound")
		} else {
			var pe *messages.ProductError
			if !errors.As(err, &pe) || pe.Params()["reason"] != messages.AddressClearMemberIsBound {
				t.Fatalf("got err = %v", err)
			}
		}
		// Valid caller clears revoked occupant 40 without revoking any admission!
		if err := svc.ClearAddress(t.Context(), key(5), 40); err != nil {
			t.Fatalf("clear address failed: %v", err)
		}
		if !slices.Equal(f.calls, []string{"remove"}) || f.has(40) {
			t.Fatalf("unexpected calls=%v has(40)=%v", f.calls, f.has(40))
		}
		// Now no member at address -> no_member_at_address.
		if err := svc.ClearAddress(t.Context(), key(5), 40); err == nil {
			t.Fatal("expected no_member_at_address")
		} else {
			var pe *messages.ProductError
			if !errors.As(err, &pe) || pe.Params()["reason"] != messages.AddressClearNoMemberAtAddress {
				t.Fatalf("got err = %v", err)
			}
		}
	})

	t.Run("leave rules", func(t *testing.T) {
		f := &fakeCluster{
			self:   1,
			leader: 1,
			members: []cluster.Member{
				{ID: 1, Address: "10.0.0.1:9001", Role: "voter"},
				{ID: 2, Address: "10.0.0.2:9001", Role: "voter"},
				{ID: 3, Address: "10.0.0.3:9001", Role: "voter"},
				{ID: 4, Address: "10.0.0.4:9001", Role: "spare"},
			},
			admissions: []Admission{
				{KeyFingerprint: key(1), Address: "10.0.0.1:9001", MemberID: 1},
				{KeyFingerprint: key(2), Address: "10.0.0.2:9001", MemberID: 2},
				{KeyFingerprint: key(3), Address: "10.0.0.3:9001", MemberID: 3},
				{KeyFingerprint: key(4), Address: "10.0.0.4:9001", MemberID: 4},
			},
		}
		svc := New("cluster-1", f, f.list, f, f.deliver)

		// Wrong own_id -> CLUSTER_MEMBER_OWN_ID_MISMATCH.
		if err := svc.Leave(t.Context(), key(4), 99); err == nil {
			t.Fatal("expected own_id mismatch")
		} else {
			var pe *messages.ProductError
			if !errors.As(err, &pe) || pe.Code() != messages.ErrorClusterMemberOwnIDMismatch {
				t.Fatalf("got err = %v", err)
			}
		}
		// Voter cannot leave -> CLUSTER_MEMBER_LEAVE_STILL_VOTING.
		if err := svc.Leave(t.Context(), key(3), 3); err == nil {
			t.Fatal("expected still voting")
		} else {
			var pe *messages.ProductError
			if !errors.As(err, &pe) || pe.Code() != messages.ErrorClusterMemberLeaveStillVoting {
				t.Fatalf("got err = %v", err)
			}
		}
		// Spare leaves and is revoked.
		if err := svc.Leave(t.Context(), key(4), 4); err != nil {
			t.Fatalf("spare leave: %v", err)
		}
		if f.has(4) || f.admissions[3].RevokedAt == nil {
			t.Fatalf("spare 4 still present or not revoked")
		}
	})

	t.Run("release expired admission 4 steps", func(t *testing.T) {
		now := time.Now().UTC()
		past := now.Add(-time.Minute)
		future := now.Add(time.Hour)
		f := &fakeCluster{
			self:   1,
			leader: 1,
			members: []cluster.Member{
				{ID: 1, Address: "10.0.0.1:9001", Role: "voter"},
				{ID: 2, Address: "10.0.0.2:9001", Role: "voter"},
				{ID: 3, Address: "10.0.0.3:9001", Role: "voter"},
			},
			admissions: []Admission{
				{KeyFingerprint: key(1), Address: "10.0.0.1:9001", MemberID: 1},
				{KeyFingerprint: key(2), Address: "10.0.0.2:9001", MemberID: 2},
				{KeyFingerprint: key(3), Address: "10.0.0.3:9001", MemberID: 3},
				{KeyFingerprint: key(4), Address: "10.0.0.4:9001", MemberID: 44, ReadWindowEndsAt: &past},
				{KeyFingerprint: key(5), Address: "10.0.0.5:9001", MemberID: 55, ReadWindowEndsAt: &future},
			},
		}
		// Inject a member that races into Raft between Step 2 (revoke) and Step 4!
		deliverHook := func(ctx context.Context) ([]uint64, error) {
			f.members = append(f.members, cluster.Member{ID: 44, Address: "10.0.0.4:9001", Role: "spare"})
			return nil, nil
		}
		svc := New("cluster-1", f, f.list, f, deliverHook)

		// In-window admission is untouched.
		res, err := svc.ReleaseExpiredAdmission(t.Context(), key(5), now)
		if err != nil || !res.InWindow || f.admissions[4].RevokedAt != nil {
			t.Fatalf("in-window release: res=%+v err=%v", res, err)
		}
		// Expired non-member is revoked and its raced Raft entry 44 is removed at Step 4.
		res, err = svc.ReleaseExpiredAdmission(t.Context(), key(4), now)
		if err != nil || !res.Revoked || res.RemovedMember != 44 || f.has(44) {
			t.Fatalf("expired release with race: res=%+v err=%v has44=%v", res, err, f.has(44))
		}
	})
}

func TestBackfillerWritesOwnMemberIDOnce(t *testing.T) {
	k1 := key(1)
	admissions := []cluster.AdmissionBindingInput{{KeyFingerprint: k1, Address: "10.0.0.1:9001", MemberID: 0}}
	live := []cluster.Member{{ID: 7, Address: "10.0.0.1:9001", Role: "voter"}}
	writes := 0
	bf := NewBackfiller("cluster-1", 7, k1, "10.0.0.1:9001",
		func(context.Context) ([]cluster.Member, error) { return live, nil },
		func(context.Context) ([]cluster.AdmissionBindingInput, error) { return admissions, nil },
		func(_ context.Context, _, k string, id uint64, _ []cluster.Member) error {
			writes++
			if k != k1 || id != 7 {
				t.Fatalf("unexpected write: %s %d", k, id)
			}
			admissions[0].MemberID = id
			return nil
		},
		nil,
	)
	bf.RunOnce(t.Context())
	bf.RunOnce(t.Context())
	if writes != 1 || admissions[0].MemberID != 7 {
		t.Fatalf("backfill writes=%d member_id=%d, want 1 and 7", writes, admissions[0].MemberID)
	}
}
