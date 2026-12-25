package clustermembers

import (
	"context"
	"errors"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/cluster"
	"gpuworks.ai/gpuworks/internal/server/messages"
)

type fakeClusterWithReplacement struct {
	*fakeCluster
	demoted   []uint64
	promoted  []uint64
	transfers []uint64
}

func (f *fakeClusterWithReplacement) DemoteUnresponsiveVoter(_ context.Context, id uint64) error {
	f.demoted = append(f.demoted, id)
	for i := range f.members {
		if f.members[i].ID == id {
			f.members[i].Role = "spare"
		}
	}
	return nil
}

func (f *fakeClusterWithReplacement) PromoteSpareToVoter(_ context.Context, id uint64) error {
	f.promoted = append(f.promoted, id)
	for i := range f.members {
		if f.members[i].ID == id {
			f.members[i].Role = "voter"
		}
	}
	return nil
}

func (f *fakeClusterWithReplacement) TransferLeadershipAway(_ context.Context, id, exclude uint64) (cluster.Member, bool, error) {
	for _, m := range f.members {
		if m.ID != id && m.ID != exclude && m.Role == "voter" && !f.silent[m.Address] {
			f.transfers = append(f.transfers, m.ID)
			f.leader = m.ID
			return m, true, nil
		}
	}
	return cluster.Member{}, false, nil
}

func TestAdvanceReplacementStep1AndStep2AndSerialization(t *testing.T) {
	ctx := t.Context()
	now := time.Now().UTC()
	futureWin := now.Add(15 * time.Minute)
	pastWin := now.Add(-15 * time.Minute)

	fc := &fakeClusterWithReplacement{
		fakeCluster: &fakeCluster{
			self:   1,
			leader: 1,
			silent: map[string]bool{"10.0.0.3:9001": true},
			members: []cluster.Member{
				{ID: 1, Address: "10.0.0.1:9001", Role: "voter"},
				{ID: 2, Address: "10.0.0.2:9001", Role: "voter"},
				{ID: 3, Address: "10.0.0.3:9001", Role: "voter"},
			},
			admissions: []Admission{
				{KeyFingerprint: key(1), Address: "10.0.0.1:9001", MemberID: 1, AdmittedAt: now.Add(-time.Hour)},
				{KeyFingerprint: key(2), Address: "10.0.0.2:9001", MemberID: 2, AdmittedAt: now.Add(-time.Hour)},
				{KeyFingerprint: key(3), Address: "10.0.0.3:9001", MemberID: 3, AdmittedAt: now.Add(-time.Hour)},
				{KeyFingerprint: key(4), Address: "10.0.0.4:9001", MemberID: 4, AdmittedAt: now.Add(-time.Minute), ReadWindowEndsAt: &futureWin, ReplacesKeyFingerprint: key(3)},
			},
		},
	}

	svc := New("cluster-1", fc, fc.list, fc, fc.deliver)

	// Wrong own_id -> CLUSTER_MEMBER_OWN_ID_MISMATCH.
	_, err := svc.AdvanceReplacement(ctx, key(4), 999, now)
	if code, _ := codeOf(t, err); code != messages.ErrorClusterMemberOwnIDMismatch {
		t.Fatalf("wrong own_id code=%q, want %q (err=%v)", code, messages.ErrorClusterMemberOwnIDMismatch, err)
	}

	// Non-leader -> CLUSTER_NOT_LEADER with leader_address.
	nonLeaderFC := *fc.fakeCluster
	nonLeaderFC.self = 2
	nonLeaderSvc := New("cluster-1", &nonLeaderFC, nonLeaderFC.list, &fakeClusterWithReplacement{fakeCluster: &nonLeaderFC}, nonLeaderFC.deliver)
	_, err = nonLeaderSvc.AdvanceReplacement(ctx, key(4), 4, now)
	if code, params := codeOf(t, err); code != messages.ErrorClusterNotLeader || params["leader_address"] != "10.0.0.1:9001" {
		t.Fatalf("non-leader code=%q params=%v", code, params)
	}

	// Step 1: Joiner 4 not in Raft yet -> demotes unresponsive voter 3 to spare.
	resp, err := svc.AdvanceReplacement(ctx, key(4), 4, now)
	if err != nil {
		t.Fatalf("Step 1 failed: %v", err)
	}
	if resp.Stage != ReplacementStageReadyToJoin || resp.Completed || resp.TargetMemberID != "3" {
		t.Fatalf("Step 1 unexpected resp=%+v", resp)
	}
	if len(fc.demoted) != 1 || fc.demoted[0] != 3 {
		t.Fatalf("expected member 3 demoted in Step 1, got %v", fc.demoted)
	}

	// Step 1 on expired read window -> 403 MATERIAL_READ_FORBIDDEN.
	fc.admissions[3].ReadWindowEndsAt = &pastWin
	_, err = svc.AdvanceReplacement(ctx, key(4), 4, now)
	if code, _ := codeOf(t, err); code != messages.ErrorMaterialReadForbidden {
		t.Fatalf("expired Step 1 code=%q, want %q (err=%v)", code, messages.ErrorMaterialReadForbidden, err)
	}
	fc.admissions[3].ReadWindowEndsAt = &futureWin

	// Now joiner 4 enters Raft as spare, and a second replacement (joiner 5 -> member 2) has an earlier admitted_at!
	fc.members = append(fc.members,
		cluster.Member{ID: 4, Address: "10.0.0.4:9001", Role: "spare"},
		cluster.Member{ID: 5, Address: "10.0.0.5:9001", Role: "spare"},
	)
	fc.admissions = append(fc.admissions, Admission{
		KeyFingerprint:         key(5),
		Address:                "10.0.0.5:9001",
		MemberID:               5,
		AdmittedAt:             now.Add(-2 * time.Minute),
		ReadWindowEndsAt:       &futureWin,
		ReplacesKeyFingerprint: key(2),
	})

	// Joiner 4 must wait behind earlier joiner 5 -> 409 CLUSTER_REPLACEMENT_IN_PROGRESS naming key(2).
	_, err = svc.AdvanceReplacement(ctx, key(4), 4, now)
	if code, params := codeOf(t, err); code != messages.ErrorClusterReplacementInProgress || params["replaces_key_fingerprint"] != key(2) {
		t.Fatalf("serialization code=%q params=%v (err=%v)", code, params, err)
	}

	// Remove joiner 5 so joiner 4 is now first in line.
	fc.members = fc.members[:4]
	fc.admissions = fc.admissions[:4]

	// Step 2: Replaces member 3 with joiner 4 (promotes J and removes & revokes L).
	resp, err = svc.AdvanceReplacement(ctx, key(4), 4, now)
	if err != nil {
		t.Fatalf("Step 2 failed: %v", err)
	}
	if !resp.Completed || resp.Stage != ReplacementStageCompleted || resp.TargetMemberID != "3" {
		t.Fatalf("Step 2 unexpected resp=%+v", resp)
	}

	// Idempotent replay after completion succeeds cleanly.
	replay, err := svc.AdvanceReplacement(ctx, key(4), 4, now)
	if err != nil || !replay.Completed {
		t.Fatalf("idempotent replay resp=%+v err=%v", replay, err)
	}
}

func TestAdvanceReplacementTransfersLeadershipWhenTargetIsLeader(t *testing.T) {
	ctx := t.Context()
	now := time.Now().UTC()
	futureWin := now.Add(15 * time.Minute)

	fc := &fakeClusterWithReplacement{
		fakeCluster: &fakeCluster{
			self:   1,
			leader: 1,
			silent: map[string]bool{},
			members: []cluster.Member{
				{ID: 1, Address: "10.0.0.1:9001", Role: "voter"},
				{ID: 2, Address: "10.0.0.2:9001", Role: "voter"},
				{ID: 3, Address: "10.0.0.3:9001", Role: "voter"},
				{ID: 4, Address: "10.0.0.4:9001", Role: "spare"},
			},
			admissions: []Admission{
				{KeyFingerprint: key(1), Address: "10.0.0.1:9001", MemberID: 1, AdmittedAt: now.Add(-time.Hour)},
				{KeyFingerprint: key(2), Address: "10.0.0.2:9001", MemberID: 2, AdmittedAt: now.Add(-time.Hour)},
				{KeyFingerprint: key(3), Address: "10.0.0.3:9001", MemberID: 3, AdmittedAt: now.Add(-time.Hour)},
				{KeyFingerprint: key(4), Address: "10.0.0.4:9001", MemberID: 4, AdmittedAt: now.Add(-time.Minute), ReadWindowEndsAt: &futureWin, ReplacesKeyFingerprint: key(1)},
			},
		},
	}

	svc := New("cluster-1", fc, fc.list, fc, fc.deliver)

	// Target L (ID=1) IS leader -> transfers leadership to answering voter (not J=4!) and returns CLUSTER_NOT_LEADER.
	_, err := svc.AdvanceReplacement(ctx, key(4), 4, now)
	code, params := codeOf(t, err)
	if code != messages.ErrorClusterNotLeader {
		t.Fatalf("expected CLUSTER_NOT_LEADER, got %q (%v)", code, err)
	}
	if len(fc.transfers) != 1 || (fc.transfers[0] != 2 && fc.transfers[0] != 3) {
		t.Fatalf("expected leadership transferred to voter 2 or 3 (not J=4), got %v", fc.transfers)
	}
	if params["leader_address"] != "10.0.0.2:9001" && params["leader_address"] != "10.0.0.3:9001" {
		t.Fatalf("unexpected new leader_address=%v", params["leader_address"])
	}
}

func TestIsAdmissionInUse(t *testing.T) {
	ctx := t.Context()
	now := time.Now().UTC()
	futureWin := now.Add(15 * time.Minute)
	pastWin := now.Add(-15 * time.Minute)

	fc := &fakeCluster{
		self:   1,
		leader: 1,
		members: []cluster.Member{
			{ID: 1, Address: "10.0.0.1:9001", Role: "voter"},
		},
		admissions: []Admission{
			{KeyFingerprint: key(1), Address: "10.0.0.1:9001", MemberID: 1, AdmittedAt: now.Add(-2 * time.Hour)},
			{KeyFingerprint: key(2), Address: "10.0.0.2:9001", AdmittedAt: now.Add(-time.Minute), ReadWindowEndsAt: &futureWin},
			{KeyFingerprint: key(3), Address: "10.0.0.3:9001", AdmittedAt: now.Add(-2 * time.Hour), ReadWindowEndsAt: &pastWin},
		},
	}
	svc := New("cluster-1", fc, fc.list, fc, fc.deliver)

	inUse, err := svc.IsAdmissionInUse(ctx, key(1), now)
	if err != nil || !inUse {
		t.Fatalf("live member should be in use: inUse=%v err=%v", inUse, err)
	}
	inUse, err = svc.IsAdmissionInUse(ctx, key(2), now)
	if err != nil || !inUse {
		t.Fatalf("non-member inside read window should be in use: inUse=%v err=%v", inUse, err)
	}
	inUse, err = svc.IsAdmissionInUse(ctx, key(3), now)
	if err != nil || inUse {
		t.Fatalf("non-member past read window should NOT be in use: inUse=%v err=%v", inUse, err)
	}

	// Membership read error is treated conservatively as in-use.
	fc.membersErr = errors.New("leader lost")
	inUse, err = svc.IsAdmissionInUse(ctx, key(3), now)
	if !inUse || err == nil {
		t.Fatalf("membership error should conservatively report inUse=true with error: inUse=%v err=%v", inUse, err)
	}
}
