//go:build linux && dqlite

package app

import (
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"gpuworks.ai/gpuworks/internal/server/cluster/identity"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
)

func serveHolderReplicaGET(t *testing.T, f *copySweepFixture, caller *x509.Certificate, digest string) *httptest.ResponseRecorder {
	t.Helper()
	router := chi.NewRouter()
	registerEnrollmentMaterialReceiver(router, f.bundle, f.st, f.receiver, newMaterialRequestTracker())
	req := httptest.NewRequest(http.MethodGet, materialReplicaPath+"/"+digest, nil)
	req.TLS = &tls.ConnectionState{
		HandshakeComplete: true,
		PeerCertificates:  []*x509.Certificate{caller},
		VerifiedChains:    [][]*x509.Certificate{{caller}},
	}
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)
	return w
}

func countReplicaIndexRows(t *testing.T, st *store.Store, digest string) int64 {
	t.Helper()
	var n int64
	if err := st.DB().Model(&store.MaterialReplica{}).Where("digest = ?", digest).Count(&n).Error; err != nil {
		t.Fatal(err)
	}
	return n
}

func assertForbiddenNoSecretBytes(t *testing.T, w *httptest.ResponseRecorder, secretBody string, label string) {
	t.Helper()
	if w.Code != http.StatusForbidden {
		t.Fatalf("%s: HTTP status = %d, want 403 (body=%q)", label, w.Code, w.Body.String())
	}
	if got := w.Header().Get(materialManifestRefusalHeader); got != messages.ErrorMaterialReadForbidden {
		t.Fatalf("%s: refusal header = %q, want %q", label, got, messages.ErrorMaterialReadForbidden)
	}
	if secretBody != "" && bytesContains(w.Body.Bytes(), []byte(secretBody)) {
		t.Fatalf("%s: response leaked secret bytes", label)
	}
}

func bytesContains(haystack, needle []byte) bool {
	if len(needle) == 0 {
		return false
	}
	for i := 0; i+len(needle) <= len(haystack); i++ {
		if string(haystack[i:i+len(needle)]) == string(needle) {
			return true
		}
	}
	return false
}

// GWKS-1107. Normal legacy peer-private replicas (peer TLS private key, CA
// private key, master key) left by an earlier version are purged by the first
// startup sweep before holder routes open, leaving replica and index count 0
// after the first sweep and after a simulated restart, and returning 403
// MATERIAL_READ_FORBIDDEN with 0 secret bytes on read attempts.
func TestMaterialStartupSweepPurgesLegacyPeerPrivateReplicasBeforeServing(t *testing.T) {
	f := newCopySweepFixture(t)
	ctx := t.Context()

	peerKeyPEM, err := identity.NewMemberKey()
	if err != nil {
		t.Fatal(err)
	}
	caKeyBody := "-----BEGIN PRIVATE KEY-----\nCA-KEY-SYNTHETIC\n-----END PRIVATE KEY-----\n"
	if err := os.WriteFile(filepath.Join(f.data, enrollmentDirectory, "ca.key"), []byte(caKeyBody), 0o600); err != nil {
		t.Fatal(err)
	}
	masterBody := "holder gate master.key"

	legacyPeerKey := f.put(t, string(peerKeyPEM))
	legacyCAKey := f.put(t, caKeyBody)
	legacyMaster := f.put(t, masterBody)
	// Also seed a legacy index row attributed to peer member 2.
	if err := f.st.DB().Create(&store.MaterialReplica{
		Digest: legacyPeerKey, MemberID: 2, Path: "/peer2/material-replicas/" + legacyPeerKey[:2] + "/" + legacyPeerKey, RecordedAt: time.Now().UTC(),
	}).Error; err != nil {
		t.Fatal(err)
	}
	// Legitimate business data.
	bizBody := "legitimate offline image bytes"
	bizDigest := f.put(t, bizBody)
	if err := f.st.DB().Create(&store.Image{
		ImageRef: "upgrade:biz", OfflineBlobPath: bizDigest + ".tar", OfflineBlobSHA256: bizDigest, OfflineBlobBytes: int64(len(bizBody)),
	}).Error; err != nil {
		t.Fatal(err)
	}

	// Before startup sweep: holder routes refuse with 503 (not open yet).
	before := serveHolderReplicaGET(t, f, f.seed, legacyPeerKey)
	if before.Code != http.StatusServiceUnavailable {
		t.Fatalf("before startup sweep: status = %d, want 503", before.Code)
	}

	runOpening := func(label string) {
		t.Helper()
		var comp materialCompletion
		opening := materialHolderOpening{
			Store: f.st.MaterialRepo(), Completion: &comp, DataDir: f.data,
			Holders: f.receiver.Holders(), ClusterID: f.bundle.info.ClusterID, Self: 1,
		}
		if err := opening.Open(ctx); err != nil {
			t.Fatalf("%s: opening.open: %v", label, err)
		}
		f.receiver.Holders().ObserveMembers([]store.ClusterTransportMember{{ID: 1, KeyFingerprint: f.seedKey}})
		for name, digest := range map[string]string{"peer key": legacyPeerKey, "ca key": legacyCAKey, "master key": legacyMaster} {
			if copied, indexed := f.has(digest); copied || indexed {
				t.Fatalf("%s: legacy %s stayed: copied=%v indexed=%v", label, name, copied, indexed)
			}
			if n := countReplicaIndexRows(t, f.st, digest); n != 0 {
				t.Fatalf("%s: legacy %s index rows across all members = %d, want 0", label, name, n)
			}
		}
		if copied, indexed := f.has(bizDigest); !copied || !indexed {
			t.Fatalf("%s: legitimate business data missing: copied=%v indexed=%v", label, copied, indexed)
		}
		assertForbiddenNoSecretBytes(t, serveHolderReplicaGET(t, f, f.seed, legacyPeerKey), string(peerKeyPEM), label+" peer key")
		assertForbiddenNoSecretBytes(t, serveHolderReplicaGET(t, f, f.seed, legacyCAKey), caKeyBody, label+" ca key")
		assertForbiddenNoSecretBytes(t, serveHolderReplicaGET(t, f, f.seed, legacyMaster), masterBody, label+" master key")
		if got := serveHolderReplicaGET(t, f, f.seed, bizDigest); got.Code != http.StatusOK || got.Body.String() != bizBody {
			t.Fatalf("%s: legitimate business data GET = %d %q, want 200 %q", label, got.Code, got.Body.String(), bizBody)
		}
	}

	runOpening("after first sweep")

	// Simulate process restart with fresh holders state.
	restarted, err := newMaterialReceiver(f.receiver.Root(), 1)
	if err != nil {
		t.Fatal(err)
	}
	f.receiver = restarted
	runOpening("after restart")
}

// GWKS-1107. A revoked member's legacy peer-private replica whose digest is
// also referenced by a business-data row (e.g. a batch file or image row) is
// purged before serving: its replica file and all its material_replicas index
// rows (both local and revoked member's) are removed, legitimate business data
// stays intact, and read attempts return 403 MATERIAL_READ_FORBIDDEN with 0
// secret bytes.
func TestMaterialStartupSweepPurgesRevokedMemberSecretSharedWithBusinessDataRow(t *testing.T) {
	f := newCopySweepFixture(t)
	ctx := t.Context()

	// Member 2 (f.invitedKey) published a v1/v2 manifest listing its private key
	// and the cluster CA private key before being revoked.
	revokedKeyBody := "revoked member 2 private tls key bytes"
	revokedKeyDigest := f.put(t, revokedKeyBody)
	caKeyBody := "shared cluster ca private key bytes"
	if err := os.WriteFile(filepath.Join(f.data, enrollmentDirectory, "ca.key"), []byte(caKeyBody), 0o600); err != nil {
		t.Fatal(err)
	}
	caKeyDigest := f.put(t, caKeyBody)

	// Build and store member 2's legacy v1 manifest on disk + in DB, then revoke member 2.
	revokedManifest := materialManifest{
		Version:        1,
		ClusterID:      f.bundle.info.ClusterID,
		SourceMemberID: 2,
		SourceKey:      f.invitedKey,
		Classes:        requiredMaterialClasses,
		Files: []materialManifestFile{
			{Class: MaterialMemberIdentity, Path: enrollmentDirectory + "/ca.key", SHA256: caKeyDigest, Bytes: int64(len(caKeyBody))},
			{Class: MaterialMemberIdentity, Path: enrollmentDirectory + "/server.key", SHA256: revokedKeyDigest, Bytes: int64(len(revokedKeyBody))},
		},
	}
	revokedManifestRaw, err := json.Marshal(revokedManifest)
	if err != nil {
		t.Fatal(err)
	}
	revokedManifestDigest := f.put(t, string(revokedManifestRaw))
	now := time.Now().UTC()
	if err := f.st.DB().Create(&store.MaterialManifestRecord{
		SourceMemberID: 2, ClusterID: f.bundle.info.ClusterID, SourceKey: f.invitedKey,
		Digest: revokedManifestDigest, Bytes: int64(len(revokedManifestRaw)), RecordedAt: now,
	}).Error; err != nil {
		t.Fatal(err)
	}
	// Also record member 2's own index rows in material_replicas.
	for _, digest := range []string{revokedKeyDigest, caKeyDigest} {
		if err := f.st.DB().Create(&store.MaterialReplica{
			Digest: digest, MemberID: 2, Path: "/member2/material-replicas/" + digest[:2] + "/" + digest, RecordedAt: now,
		}).Error; err != nil {
			t.Fatal(err)
		}
	}
	// Revoke member 2!
	if err := f.st.DB().Model(&store.ClusterAdmission{}).Where("key_fingerprint = ?", f.invitedKey).Update("revoked_at", now).Error; err != nil {
		t.Fatal(err)
	}

	// Business-data rows reference the EXACT SAME digests as the revoked member's secrets!
	if err := f.st.InTenant(store.DefaultTenantID).CreateBatchFile(&store.BatchFile{
		ID: "file-000000000000000000110701", Purpose: store.BatchFilePurposeInput,
		Filename: "shared-secret.jsonl", Bytes: int64(len(revokedKeyBody)), Lines: 1, SHA256: revokedKeyDigest,
	}); err != nil {
		t.Fatal(err)
	}
	if err := f.st.DB().Create(&store.Image{
		ImageRef: "shared:ca-key", OfflineBlobPath: caKeyDigest + ".tar", OfflineBlobSHA256: caKeyDigest, OfflineBlobBytes: int64(len(caKeyBody)),
	}).Error; err != nil {
		t.Fatal(err)
	}
	// Plus a legitimate business-data row that MUST remain intact!
	legitBody := "legitimate business blob payload"
	legitDigest := f.put(t, legitBody)
	if err := f.st.DB().Create(&store.Image{
		ImageRef: "legit:image", OfflineBlobPath: legitDigest + ".tar", OfflineBlobSHA256: legitDigest, OfflineBlobBytes: int64(len(legitBody)),
	}).Error; err != nil {
		t.Fatal(err)
	}

	var comp materialCompletion
	opening := materialHolderOpening{
		Store: f.st.MaterialRepo(), Completion: &comp, DataDir: f.data,
		Holders: f.receiver.Holders(), ClusterID: f.bundle.info.ClusterID, Self: 1,
	}
	if err := opening.Open(ctx); err != nil {
		t.Fatalf("first startup sweep: %v", err)
	}
	f.receiver.Holders().ObserveMembers([]store.ClusterTransportMember{{ID: 1, KeyFingerprint: f.seedKey}})

	// After first sweep: revoked member's secret replicas, manifest, and index rows are ALL gone.
	for name, digest := range map[string]string{
		"revoked member server.key": revokedKeyDigest,
		"shared ca.key":             caKeyDigest,
		"revoked member manifest":   revokedManifestDigest,
	} {
		if copied, indexed := f.has(digest); copied || indexed {
			t.Fatalf("after first sweep: %s stayed: copied=%v indexed=%v", name, copied, indexed)
		}
		if n := countReplicaIndexRows(t, f.st, digest); n != 0 {
			t.Fatalf("after first sweep: %s index count = %d, want 0", name, n)
		}
	}
	// Business-data rows and legitimate business blob remain intact.
	if copied, indexed := f.has(legitDigest); !copied || !indexed {
		t.Fatalf("after first sweep: legitimate business blob missing: copied=%v indexed=%v", copied, indexed)
	}
	if _, err := f.st.InTenant(store.DefaultTenantID).GetBatchFile("file-000000000000000000110701"); err != nil {
		t.Fatalf("after first sweep: business batch file row lost: %v", err)
	}
	// Read attempts on both revoked secrets return 403 MATERIAL_READ_FORBIDDEN with 0 secret bytes.
	assertForbiddenNoSecretBytes(t, serveHolderReplicaGET(t, f, f.seed, revokedKeyDigest), revokedKeyBody, "first sweep revoked server.key")
	assertForbiddenNoSecretBytes(t, serveHolderReplicaGET(t, f, f.seed, caKeyDigest), caKeyBody, "first sweep shared ca.key")
	if got := serveHolderReplicaGET(t, f, f.seed, legitDigest); got.Code != http.StatusOK || got.Body.String() != legitBody {
		t.Fatalf("first sweep legitimate blob GET = %d %q, want 200 %q", got.Code, got.Body.String(), legitBody)
	}

	// Simulate restart: replica and index counts stay 0, business data stays intact,
	// and ca.key (identified locally even without manifest) still returns 403 MATERIAL_READ_FORBIDDEN.
	restarted, err := newMaterialReceiver(f.receiver.Root(), 1)
	if err != nil {
		t.Fatal(err)
	}
	f.receiver = restarted
	var comp2 materialCompletion
	opening2 := materialHolderOpening{
		Store: f.st.MaterialRepo(), Completion: &comp2, DataDir: f.data,
		Holders: f.receiver.Holders(), ClusterID: f.bundle.info.ClusterID, Self: 1,
	}
	if err := opening2.Open(ctx); err != nil {
		t.Fatalf("restart startup sweep: %v", err)
	}
	f.receiver.Holders().ObserveMembers([]store.ClusterTransportMember{{ID: 1, KeyFingerprint: f.seedKey}})
	for _, digest := range []string{revokedKeyDigest, caKeyDigest, revokedManifestDigest} {
		if copied, indexed := f.has(digest); copied || indexed {
			t.Fatalf("after restart: %s reappeared: copied=%v indexed=%v", digest, copied, indexed)
		}
		if n := countReplicaIndexRows(t, f.st, digest); n != 0 {
			t.Fatalf("after restart: %s index count = %d, want 0", digest, n)
		}
	}
	if copied, indexed := f.has(legitDigest); !copied || !indexed {
		t.Fatalf("after restart: legitimate business blob missing: copied=%v indexed=%v", copied, indexed)
	}
	assertForbiddenNoSecretBytes(t, serveHolderReplicaGET(t, f, f.seed, caKeyDigest), caKeyBody, "restart shared ca.key")
	// Even if a request arrives for revokedKeyDigest after restart, 0 secret bytes are returned.
	afterRestart := serveHolderReplicaGET(t, f, f.seed, revokedKeyDigest)
	if afterRestart.Code == http.StatusOK || bytesContains(afterRestart.Body.Bytes(), []byte(revokedKeyBody)) {
		t.Fatalf("after restart: revoked server.key returned %d %q, want non-200 with 0 secret bytes", afterRestart.Code, afterRestart.Body.String())
	}
}

// GWKS-1107. When no parseable manifest labels a legacy replica (missing or
// corrupted manifest), startup sweep still purges:
//  1. A PEM private key copy even when referenced by a business-data row.
//  2. Legacy replicas placed under peer-private paths/namespaces inside
//     material-replicas/ and legacy peer-private path rows in material_replicas.
func TestMaterialStartupSweepPurgesUnlabeledAndPeerPrivatePathReplicas(t *testing.T) {
	f := newCopySweepFixture(t)
	ctx := t.Context()

	// Unparseable manifest for revoked member 2.
	badManifest := "not-valid-json-manifest"
	badManifestDigest := f.put(t, badManifest)
	now := time.Now().UTC()
	if err := f.st.DB().Create(&store.MaterialManifestRecord{
		SourceMemberID: 2, ClusterID: f.bundle.info.ClusterID, SourceKey: f.invitedKey,
		Digest: badManifestDigest, Bytes: int64(len(badManifest)), RecordedAt: now,
	}).Error; err != nil {
		t.Fatal(err)
	}
	if err := f.st.DB().Model(&store.ClusterAdmission{}).Where("key_fingerprint = ?", f.invitedKey).Update("revoked_at", now).Error; err != nil {
		t.Fatal(err)
	}

	// Case A: PEM private key copy with no parseable manifest, referenced by a batch file row.
	pemKey, err := identity.NewMemberKey()
	if err != nil {
		t.Fatal(err)
	}
	pemKeyDigest := f.put(t, string(pemKey))
	if err := f.st.InTenant(store.DefaultTenantID).CreateBatchFile(&store.BatchFile{
		ID: "file-000000000000000000110702", Purpose: store.BatchFilePurposeInput,
		Filename: "unlabeled-pem.jsonl", Bytes: int64(len(pemKey)), Lines: 1, SHA256: pemKeyDigest,
	}); err != nil {
		t.Fatal(err)
	}

	// Case B: Legacy files placed directly under peer-private paths inside material-replicas/
	// and a legacy peer-private path index row (referenced by a business-data row too).
	peerPrivateFiles := []string{
		filepath.Join(f.receiver.Root(), "master.key"),
		filepath.Join(f.receiver.Root(), "cluster-enrollment", "server.key"),
		filepath.Join(f.receiver.Root(), "gpuworks.db.join", "member.key"),
	}
	for _, p := range peerPrivateFiles {
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("legacy peer-private bytes"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	legacyRowBody := "arbitrary peer secret bytes indexed by peer-private path"
	legacyRowDigest := f.put(t, legacyRowBody)
	if err := f.st.DB().Create(&store.MaterialReplica{
		Digest: legacyRowDigest, MemberID: 2, Path: "/revoked-member/cluster-enrollment/server.key", RecordedAt: now,
	}).Error; err != nil {
		t.Fatal(err)
	}
	if err := f.st.InTenant(store.DefaultTenantID).CreateBatchFile(&store.BatchFile{
		ID: "file-000000000000000000110703", Purpose: store.BatchFilePurposeInput,
		Filename: "legacy-path-row.jsonl", Bytes: int64(len(legacyRowBody)), Lines: 1, SHA256: legacyRowDigest,
	}); err != nil {
		t.Fatal(err)
	}

	// Legitimate business data stays intact.
	legitBody := "normal business payload"
	legitDigest := f.put(t, legitBody)
	if err := f.st.DB().Create(&store.Image{
		ImageRef: "unlabeled:legit", OfflineBlobPath: legitDigest + ".tar", OfflineBlobSHA256: legitDigest, OfflineBlobBytes: int64(len(legitBody)),
	}).Error; err != nil {
		t.Fatal(err)
	}

	var comp materialCompletion
	opening := materialHolderOpening{
		Store: f.st.MaterialRepo(), Completion: &comp, DataDir: f.data,
		Holders: f.receiver.Holders(), ClusterID: f.bundle.info.ClusterID, Self: 1,
	}
	if err := opening.Open(ctx); err != nil {
		t.Fatalf("startup sweep: %v", err)
	}
	f.receiver.Holders().ObserveMembers([]store.ClusterTransportMember{{ID: 1, KeyFingerprint: f.seedKey}})

	for name, digest := range map[string]string{
		"unlabeled PEM private key":    pemKeyDigest,
		"legacy peer-private row":      legacyRowDigest,
		"unparseable revoked manifest": badManifestDigest,
	} {
		if copied, indexed := f.has(digest); copied || indexed {
			t.Fatalf("%s stayed: copied=%v indexed=%v", name, copied, indexed)
		}
		if n := countReplicaIndexRows(t, f.st, digest); n != 0 {
			t.Fatalf("%s index count = %d, want 0", name, n)
		}
	}
	for _, p := range peerPrivateFiles {
		if _, err := os.Lstat(p); !os.IsNotExist(err) {
			t.Fatalf("peer-private replica file %s stayed: %v", p, err)
		}
	}
	assertForbiddenNoSecretBytes(t, serveHolderReplicaGET(t, f, f.seed, pemKeyDigest), string(pemKey), "unlabeled PEM private key")
	assertForbiddenNoSecretBytes(t, serveHolderReplicaGET(t, f, f.seed, legacyRowDigest), legacyRowBody, "legacy peer-private path digest")
	if copied, indexed := f.has(legitDigest); !copied || !indexed {
		t.Fatalf("legitimate business data missing: copied=%v indexed=%v", copied, indexed)
	}
	if got := serveHolderReplicaGET(t, f, f.seed, legitDigest); got.Code != http.StatusOK || got.Body.String() != legitBody {
		t.Fatalf("legitimate business data GET = %d %q, want 200 %q", got.Code, got.Body.String(), legitBody)
	}
}
