package store

import (
	"strings"
	"testing"
	"time"
)

// GWKS-1107. A member that removes canonical copies forgets its own index
// rows of them, and only those: a row of the same digest that names the
// bytes outside material-replicas/, another member's row and another
// digest's row stay (ADR 0148 decision 1).
//
//	go test -count=1 -run TestForgetLocalMaterialCopiesDeletesOnlyThisMembersCopyRows ./internal/server/store
func TestForgetLocalMaterialCopiesDeletesOnlyThisMembersCopyRows(t *testing.T) {
	s := newTestStore(t)
	ctx := t.Context()
	secret, consumer, kept := strings.Repeat("a", 64), strings.Repeat("b", 64), strings.Repeat("c", 64)
	copyOf := func(root, digest string) string { return root + "/material-replicas/" + digest[:2] + "/" + digest }
	now := time.Now().UTC()
	rows := []MaterialReplica{
		{Digest: secret, MemberID: 7, Path: copyOf("/data", secret), RecordedAt: now},
		{Digest: secret, MemberID: 8, Path: copyOf("/other", secret), RecordedAt: now},
		{Digest: consumer, MemberID: 7, Path: "/data/images/" + consumer + ".tar", RecordedAt: now},
		{Digest: kept, MemberID: 7, Path: copyOf("/data", kept), RecordedAt: now},
	}
	if err := s.db.Create(&rows).Error; err != nil {
		t.Fatal(err)
	}
	if err := s.ForgetLocalMaterialCopies(ctx, 7, []string{secret, consumer, secret, strings.Repeat("d", 64)}); err != nil {
		t.Fatal(err)
	}
	var left []MaterialReplica
	if err := s.db.Order("digest, member_id").Find(&left).Error; err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, row := range left {
		got = append(got, row.Digest[:1]+":"+string(rune('0'+row.MemberID)))
	}
	if strings.Join(got, " ") != "a:8 b:7 c:7" {
		t.Fatalf("rows left %v, want another member's copy row, the consumer row and the kept copy row", got)
	}
	for _, bad := range [][]string{{"short"}, {strings.Repeat("A", 64)}} {
		if err := s.ForgetLocalMaterialCopies(ctx, 7, bad); err == nil {
			t.Fatalf("%v: forgotten, want refused", bad)
		}
	}
	if err := s.ForgetLocalMaterialCopies(ctx, 0, []string{kept}); err == nil {
		t.Fatal("member 0: forgotten, want refused")
	}
}

func TestForgetSecretMaterialReplicasPurgesAllMembersAndLegacyPaths(t *testing.T) {
	ctx := t.Context()
	s := newTestStore(t)
	secret := strings.Repeat("a", 64)
	legacyDigest := strings.Repeat("b", 64)
	business := strings.Repeat("c", 64)
	now := time.Now().UTC()
	rows := []MaterialReplica{
		{Digest: secret, MemberID: 1, Path: "/m1/material-replicas/aa/" + secret, RecordedAt: now},
		{Digest: secret, MemberID: 2, Path: "/m2/material-replicas/aa/" + secret, RecordedAt: now},
		{Digest: legacyDigest, MemberID: 2, Path: "/m2/cluster-enrollment/server.key", RecordedAt: now},
		{Digest: business, MemberID: 1, Path: "/m1/material-replicas/cc/" + business, RecordedAt: now},
		{Digest: business, MemberID: 2, Path: "/m2/material-replicas/cc/" + business, RecordedAt: now},
	}
	if err := s.db.Create(&rows).Error; err != nil {
		t.Fatal(err)
	}
	nonCanonical, err := s.LegacyNonCanonicalMaterialReplicas(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(nonCanonical) != 1 || nonCanonical[0].Digest != legacyDigest || nonCanonical[0].MemberID != 2 {
		t.Fatalf("legacy non-canonical rows = %+v, want only member 2's server.key row", nonCanonical)
	}
	present, err := s.AnyMaterialReplicasForDigests(ctx, []string{secret})
	if err != nil || !present {
		t.Fatalf("AnyMaterialReplicasForDigests(secret) = %v, %v; want true", present, err)
	}
	if err := s.ForgetSecretMaterialReplicas(ctx, []string{secret}, nonCanonical); err != nil {
		t.Fatal(err)
	}
	present, err = s.AnyMaterialReplicasForDigests(ctx, []string{secret, legacyDigest})
	if err != nil || present {
		t.Fatalf("AnyMaterialReplicasForDigests after forget = %v, %v; want false", present, err)
	}
	var left []MaterialReplica
	if err := s.db.Order("digest, member_id").Find(&left).Error; err != nil {
		t.Fatal(err)
	}
	if len(left) != 2 || left[0].Digest != business || left[1].Digest != business {
		t.Fatalf("rows left after forgetting secrets = %+v, want only business rows", left)
	}
}
