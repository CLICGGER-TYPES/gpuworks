package store

import (
	"errors"
	"strings"
	"testing"
	"time"
)

// GWKS-1107. The holder routes read a caller's admission and the validity of
// the invitation it claimed in one read: the seed has no join window, an
// invited key has its invitation's lifetime (capped at the longest an
// invitation may have), and a revoked, unknown or invitation-less key is
// refused (ADR 0148 decision 1).
//
//	go test -count=1 -run TestClusterMaterialReaderCarriesTheClaimedInvitationsLifetime ./internal/server/store
func TestClusterMaterialReaderCarriesTheClaimedInvitationsLifetime(t *testing.T) {
	st, identity, admin := admissionFixture(t)
	ctx := t.Context()
	seed := strings.Repeat("c", 64)
	if _, err := st.InitializeClusterSeedAdmission(ctx, identity.ClusterID, seed, "127.0.0.1:9001"); err != nil {
		t.Fatal(err)
	}
	reader, err := st.ClusterMaterialReaderForVerifiedKey(ctx, identity.ClusterID, seed)
	if err != nil || reader.Admission.KeyFingerprint != seed || reader.JoinWindow != 0 {
		t.Fatalf("seed: %+v %v, want its admission and no join window", reader, err)
	}

	invited := strings.Repeat("d", 64)
	invitation, token, err := st.IssueClusterInvitation(ctx, identity.ClusterID, admin, 20*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	admitted, err := st.ClaimClusterInvitation(ctx, identity.ClusterID, token, invited, "127.0.0.2:9001")
	if err != nil {
		t.Fatal(err)
	}
	reader, err = st.ClusterMaterialReaderForVerifiedKey(ctx, identity.ClusterID, invited)
	if err != nil || reader.Admission.KeyFingerprint != invited || !reader.Admission.AdmittedAt.Equal(admitted.AdmittedAt) || reader.JoinWindow != invitation.ExpiresAt.Sub(invitation.CreatedAt) || reader.JoinWindow != 20*time.Minute {
		t.Fatalf("invited key: %+v %v, want its admission and a 20 minute join window", reader, err)
	}

	// A lifetime longer than an invitation may have is capped.
	if err := st.DB().Model(&ClusterInvitation{}).Where("token_hash = ?", invitation.TokenHash).Update("expires_at", invitation.CreatedAt.Add(5*time.Hour)).Error; err != nil {
		t.Fatal(err)
	}
	if reader, err = st.ClusterMaterialReaderForVerifiedKey(ctx, identity.ClusterID, invited); err != nil || reader.JoinWindow != MaxClusterInvitationTTL {
		t.Fatalf("an overlong invitation: %+v %v, want the cap %v", reader, err, MaxClusterInvitationTTL)
	}

	// An admission whose invitation is gone fails closed.
	if err := st.DB().Where("token_hash = ?", invitation.TokenHash).Delete(&ClusterInvitation{}).Error; err != nil {
		t.Fatal(err)
	}
	var refusal *ClusterAdmissionRefusal
	if _, err := st.ClusterMaterialReaderForVerifiedKey(ctx, identity.ClusterID, invited); !errors.As(err, &refusal) || refusal.Key != invited || !errors.Is(err, ErrClusterAdmissionRejected) {
		t.Fatalf("an admission without its invitation: %v, want a refusal naming the key", err)
	}

	// Revoked and unknown keys are refused; a malformed one too.
	if err := st.DB().Model(&ClusterAdmission{}).Where("key_fingerprint = ?", seed).Update("revoked_at", time.Now().UTC()).Error; err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{seed, strings.Repeat("e", 64), "short"} {
		if _, err := st.ClusterMaterialReaderForVerifiedKey(ctx, identity.ClusterID, key); !errors.Is(err, ErrClusterAdmissionRejected) {
			t.Fatalf("key %q: %v, want refused", key, err)
		}
	}
	if _, err := st.ClusterMaterialReaderForVerifiedKey(ctx, strings.Repeat("f", 32), invited); !errors.Is(err, ErrClusterIdentityConflict) {
		t.Fatalf("another cluster: %v, want the identity conflict", err)
	}
}

// A cluster that is not serving reads nothing on the holder routes, as the
// material grant those routes took before refused (ADR 0148 decision 1).
func TestClusterMaterialReaderRefusesWhileTheClusterIsNotServing(t *testing.T) {
	st, identity, _ := admissionFixture(t)
	seed := strings.Repeat("c", 64)
	if _, err := st.InitializeClusterSeedAdmission(t.Context(), identity.ClusterID, seed, "127.0.0.1:9001"); err != nil {
		t.Fatal(err)
	}
	if err := st.DB().Exec("UPDATE maintenance_phase SET phase='freezing',revision=revision+1").Error; err != nil {
		t.Fatal(err)
	}
	if _, err := st.ClusterMaterialReaderForVerifiedKey(t.Context(), identity.ClusterID, seed); !errors.Is(err, ErrMaintenanceNotServing) || errors.Is(err, ErrClusterAdmissionRejected) {
		t.Fatalf("freezing: %v, want not serving and no refusal", err)
	}
}

// GWKS-1107. The same statement answers the current publications of the
// sources whose admission is not revoked, one per source, so the holder
// routes serve a publication from the first request after its pointer is
// committed and stop serving a revoked source's from the first request
// after its revocation. Its plan finds the caller's admission and each
// source's admission by primary key and sorts nothing; the only scan is of
// the publications, one row per source (ADR 0148 decision 1).
//
//	go test -count=1 -run TestClusterMaterialReaderCarriesTheCurrentPublications ./internal/server/store
func TestClusterMaterialReaderCarriesTheCurrentPublications(t *testing.T) {
	st, identity, _ := admissionFixture(t)
	ctx := t.Context()
	seed := strings.Repeat("c", 64)
	if _, err := st.InitializeClusterSeedAdmission(ctx, identity.ClusterID, seed, "127.0.0.1:9001"); err != nil {
		t.Fatal(err)
	}
	reader, err := st.ClusterMaterialReaderForVerifiedKey(ctx, identity.ClusterID, seed)
	if err != nil || len(reader.Publications) != 0 {
		t.Fatalf("no publication yet: %+v %v", reader.Publications, err)
	}
	other := strings.Repeat("d", 64)
	if err := st.DB().Create(&ClusterAdmission{KeyFingerprint: other, InvitationHash: strings.Repeat("9", 64), Address: "127.0.0.2:9001", AdmittedAt: time.Now().UTC()}).Error; err != nil {
		t.Fatal(err)
	}
	publish := func(source int64, key, digest string) {
		t.Helper()
		if err := st.DB().Save(&MaterialManifestRecord{SourceMemberID: source, ClusterID: identity.ClusterID, SourceKey: key, Digest: digest, Bytes: 10, RecordedAt: time.Now().UTC()}).Error; err != nil {
			t.Fatal(err)
		}
	}
	publish(1, seed, strings.Repeat("1", 64))
	publish(2, other, strings.Repeat("2", 64))
	digests := func() map[int64]string {
		t.Helper()
		reader, err := st.ClusterMaterialReaderForVerifiedKey(ctx, identity.ClusterID, seed)
		if err != nil || reader.Admission.KeyFingerprint != seed {
			t.Fatalf("seed: %+v %v", reader, err)
		}
		got := map[int64]string{}
		for _, p := range reader.Publications {
			if p.ClusterID != identity.ClusterID || p.Bytes != 10 {
				t.Fatalf("publication %+v", p)
			}
			got[p.SourceMemberID] = p.Digest
		}
		return got
	}
	if got := digests(); len(got) != 2 || got[1] != strings.Repeat("1", 64) || got[2] != strings.Repeat("2", 64) {
		t.Fatalf("both sources published: %v", got)
	}
	// A new pointer is read at once.
	publish(2, other, strings.Repeat("3", 64))
	if got := digests(); len(got) != 2 || got[2] != strings.Repeat("3", 64) {
		t.Fatalf("a new publication: %v, want source 2's new pointer", got)
	}
	// A revoked source's publication is not.
	if _, err := st.RevokeClusterAdmission(ctx, identity.ClusterID, other); err != nil {
		t.Fatal(err)
	}
	if got := digests(); len(got) != 1 || got[1] != strings.Repeat("1", 64) {
		t.Fatalf("source 2 revoked: %v, want source 1's alone", got)
	}
	// Another cluster's pointer is not this cluster's publication.
	if err := st.DB().Exec("UPDATE material_manifest_records SET cluster_id = ? WHERE source_member_id = 1", strings.Repeat("f", 32)).Error; err != nil {
		t.Fatal(err)
	}
	if got := digests(); len(got) != 0 {
		t.Fatalf("another cluster's pointer: %v", got)
	}

	plan := queryPlan(t, st.DB(), clusterMaterialReaderQuery, []any{seed})
	t.Logf("plan: %s", plan)
	if strings.Contains(plan, "TEMP B-TREE") {
		t.Fatalf("the holder request's statement sorts: %s", plan)
	}
	for _, step := range strings.Split(plan, "; ") {
		if strings.HasPrefix(step, "SCAN ") && step != "SCAN m LEFT-JOIN" && step != "SCAN singleton" && step != "SCAN CONSTANT ROW" {
			t.Fatalf("the holder request's statement scans %q: %s", step, plan)
		}
	}
	if !strings.Contains(plan, "SEARCH a USING INDEX") && !strings.Contains(plan, "SEARCH a USING PRIMARY KEY") {
		t.Fatalf("the caller's admission is not found by its key: %s", plan)
	}
	if !strings.Contains(plan, "SEARCH s USING INDEX") && !strings.Contains(plan, "SEARCH s USING PRIMARY KEY") {
		t.Fatalf("a source's admission is not found by its key: %s", plan)
	}
}
