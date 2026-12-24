//go:build linux && dqlite

package app

import (
	"cmp"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/cluster/identity"
	"gpuworks.ai/gpuworks/internal/server/materials/materialmodel"
	"gpuworks.ai/gpuworks/internal/server/materialsync"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// holderGateFixture is a cluster of one seed, one invited key, one key with
// a certificate but no admission and one admitted for another address, each
// with its leaf certificate, and a published manifest of the seed in the
// receiver's canonical copies.
type holderGateFixture struct {
	st                             *store.Store
	bundle                         *enrollmentBundle
	receiver                       *materialReceiver
	seed, invited, unknown, moved  *x509.Certificate
	seedKey, invitedKey            string
	invitedAt                      time.Time
	manifest, override, master, id string
	data                           string
	expected                       store.ClusterIdentity
	files                          []MaterialFile
}

// republish builds the seed's next manifest, which lists a new file of
// class besides the files of the last, and answers its bytes, digest and
// the new file's digest. Neither its bytes nor its pointer are stored.
func (f *holderGateFixture) republish(t *testing.T, class MaterialClass, name string) (raw []byte, digest, file string) {
	t.Helper()
	body := []byte("holder gate " + name)
	full := filepath.Join(f.data, name)
	if err := os.MkdirAll(filepath.Dir(full), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(full, body, 0o600); err != nil {
		t.Fatal(err)
	}
	f.files = append(f.files, MaterialFile{Class: class, Path: full, SHA256: materialTestDigest(body), Bytes: int64(len(body))})
	// A manifest lists its files as the inventory orders them: by class,
	// then by path.
	slices.SortFunc(f.files, func(a, b MaterialFile) int {
		return cmp.Or(strings.Compare(string(a.Class), string(b.Class)), strings.Compare(a.Path, b.Path))
	})
	local, err := persistLocalMaterialInventory(t.Context(), f.data, f.st, 1, MaterialInventory{Files: f.files})
	if err != nil {
		t.Fatal(err)
	}
	raw, err = buildMaterialManifest(f.data, MaterialInventory{Classes: manifestMaterialClasses, Files: f.files}, local, f.expected, 1, f.seedKey)
	if err != nil {
		t.Fatal(err)
	}
	return raw, materialTestDigest(raw), materialTestDigest(body)
}

// point commits digest as the seed's published manifest.
func (f *holderGateFixture) point(t *testing.T, digest string, raw []byte) {
	t.Helper()
	if err := f.st.DB().Model(&store.MaterialManifestRecord{}).Where("source_member_id = ?", 1).Updates(map[string]any{"digest": digest, "bytes": int64(len(raw))}).Error; err != nil {
		t.Fatal(err)
	}
}

// keep stores raw as this member's copy of the manifest digest.
func (f *holderGateFixture) keep(t *testing.T, digest string, raw []byte) {
	t.Helper()
	if _, err := persistLocalMaterialBytes(t.Context(), f.data, f.st, 1, digest, raw); err != nil {
		t.Fatal(err)
	}
}

func newHolderGateFixture(t *testing.T) *holderGateFixture {
	t.Helper()
	root := t.TempDir()
	st, err := store.Open(filepath.Join(root, "gpuworks.db"), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	now := time.Now().UTC()
	clusterID := strings.Repeat("a", 32)
	ca, caKey, err := identity.NewAuthority(clusterID, now)
	if err != nil {
		t.Fatal(err)
	}
	pin, err := identity.CertificateFingerprint(ca)
	if err != nil {
		t.Fatal(err)
	}
	issuer, err := identity.LoadAuthority(ca, caKey, clusterID, pin, now)
	if err != nil {
		t.Fatal(err)
	}
	trust, err := identity.NewTrust(ca, clusterID, pin, now)
	if err != nil {
		t.Fatal(err)
	}
	expected := store.ClusterIdentity{ClusterID: clusterID, CAFingerprint: pin, Protocol: store.ClusterProtocolVersion}
	if _, err := st.InitializeClusterIdentity(t.Context(), expected); err != nil {
		t.Fatal(err)
	}
	member := func(host string) (*x509.Certificate, string) {
		t.Helper()
		key, err := identity.NewMemberKey()
		if err != nil {
			t.Fatal(err)
		}
		csr, err := identity.NewMemberCSR(key)
		if err != nil {
			t.Fatal(err)
		}
		fingerprint, err := identity.CSRKeyFingerprint(csr)
		if err != nil {
			t.Fatal(err)
		}
		cert, err := issuer.IssueMember(csr, fingerprint, net.JoinHostPort(host, "9001"), now, time.Hour)
		if err != nil {
			t.Fatal(err)
		}
		pair, err := tls.X509KeyPair(append(cert, ca...), key)
		if err != nil {
			t.Fatal(err)
		}
		leaf, err := x509.ParseCertificate(pair.Certificate[0])
		if err != nil {
			t.Fatal(err)
		}
		return leaf, fingerprint
	}
	f := &holderGateFixture{st: st}
	f.seed, f.seedKey = member("127.0.0.1")
	f.invited, f.invitedKey = member("127.0.0.2")
	f.unknown, _ = member("127.0.0.3")
	var movedKey string
	f.moved, movedKey = member("127.0.0.4")
	if _, err := st.InitializeClusterSeedAdmission(t.Context(), clusterID, f.seedKey, "127.0.0.1:9001"); err != nil {
		t.Fatal(err)
	}
	admin := store.User{TenantID: store.DefaultTenantID, Username: "holder-gate-admin", Role: "admin"}
	if err := st.DB().Create(&admin).Error; err != nil {
		t.Fatal(err)
	}
	for _, claim := range []struct{ key, address string }{{f.invitedKey, "127.0.0.2:9001"}, {movedKey, "127.0.0.5:9001"}} {
		_, token, err := st.IssueClusterInvitation(t.Context(), clusterID, admin.ID, 30*time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		admission, err := st.ClaimClusterInvitation(t.Context(), clusterID, token, claim.key, claim.address)
		if err != nil {
			t.Fatal(err)
		}
		if claim.key == f.invitedKey {
			f.invitedAt = admission.AdmittedAt
		}
	}
	f.bundle = &enrollmentBundle{info: EnrollmentInfo{ClusterID: clusterID, CAFingerprint: pin, Protocol: store.ClusterProtocolVersion}, trust: trust}

	// The seed's published manifest lists an agent override, its master
	// key and its identity certificate.
	data := t.TempDir()
	if err := os.Mkdir(filepath.Join(data, "material-replicas"), 0o700); err != nil {
		t.Fatal(err)
	}
	f.receiver, err = newMaterialReceiver(filepath.Join(data, "material-replicas"), 1)
	if err != nil {
		t.Fatal(err)
	}
	var files []MaterialFile
	for _, file := range []struct {
		class MaterialClass
		path  string
	}{{MaterialAgentOverride, "dl/override-agent"}, {MaterialMasterSecret, "master.key"}, {MaterialMemberIdentity, enrollmentDirectory + "/server.pem"}} {
		body := []byte("holder gate " + file.path)
		full := filepath.Join(data, file.path)
		if err := os.MkdirAll(filepath.Dir(full), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, body, 0o600); err != nil {
			t.Fatal(err)
		}
		files = append(files, MaterialFile{Class: file.class, Path: full, SHA256: materialTestDigest(body), Bytes: int64(len(body))})
	}
	f.override, f.master, f.id = files[0].SHA256, files[1].SHA256, files[2].SHA256
	f.data, f.expected, f.files = data, expected, files
	local, err := persistLocalMaterialInventory(t.Context(), data, st, 1, MaterialInventory{Files: files})
	if err != nil {
		t.Fatal(err)
	}
	raw, err := buildMaterialManifest(data, MaterialInventory{Classes: manifestMaterialClasses, Files: files}, local, expected, 1, f.seedKey)
	if err != nil {
		t.Fatal(err)
	}
	f.manifest = materialTestDigest(raw)
	if _, err := persistLocalMaterialBytes(t.Context(), data, st, 1, f.manifest, raw); err != nil {
		t.Fatal(err)
	}
	if err := st.DB().Create(&store.MaterialManifestRecord{SourceMemberID: 1, ClusterID: clusterID, SourceKey: f.seedKey, Digest: f.manifest, Bytes: int64(len(raw)), RecordedAt: now}).Error; err != nil {
		t.Fatal(err)
	}
	return f
}

func holderRequest(leaf *x509.Certificate) *http.Request {
	r := httptest.NewRequest(http.MethodGet, materialReplicaPath+"/"+strings.Repeat("a", 64), nil)
	r.TLS = &tls.ConnectionState{HandshakeComplete: true, PeerCertificates: []*x509.Certificate{leaf}, VerifiedChains: [][]*x509.Certificate{{leaf}}}
	return r
}

// failingMaterialReaders answers every read with err.
type failingMaterialReaders struct{ err error }

func (f failingMaterialReaders) ClusterMaterialReaderForVerifiedKey(context.Context, string, string) (materialmodel.ClusterMaterialReader, error) {
	return materialmodel.ClusterMaterialReader{}, f.err
}

func (f failingMaterialReaders) ClusterMaterialManifests(context.Context, string) ([]materialmodel.MaterialManifestRecord, error) {
	return nil, f.err
}

func (f failingMaterialReaders) AdmittedMaterialManifests(context.Context, string) ([]materialmodel.MaterialManifestRecord, error) {
	return nil, f.err
}

// GWKS-1107. The holder routes admit a caller by its certificate and its
// admission, not by a material grant: nothing is served before the first
// derivation and cleanup; a database member and a joiner within its
// invitation's lifetime are admitted; a joiner past it, an unknown key and a
// key whose admission names another address are refused alike; an
// unanswered admission read is no verdict; and a fifth request of one key
// under way is told to wait (ADR 0148 decision 1).
//
//	go test -tags dqlite,linux -count=1 -run TestMaterialHoldersAdmitByAdmissionAndMembership ./internal/server/app
func TestMaterialHoldersAdmitByAdmissionAndMembership(t *testing.T) {
	f := newHolderGateFixture(t)
	h := f.receiver.Holders()
	now := time.Now().UTC()
	if _, _, refusal := h.Admit(holderRequest(f.seed), f.bundle.materialBundle(), f.st.MaterialRepo(), now); refusal != errMaterialReadNotReady {
		t.Fatalf("before the first cleanup: %v, want not ready", refusal)
	}
	h.RememberWanted(materialWanted{})
	h.Open()
	h.ObserveMembers([]store.ClusterTransportMember{{ID: 1, KeyFingerprint: f.seedKey}})

	var releases []func()
	for range materialHolderInFlight {
		_, release, refusal := h.Admit(holderRequest(f.seed), f.bundle.materialBundle(), f.st.MaterialRepo(), now)
		if refusal != nil {
			t.Fatalf("a member: %v", refusal)
		}
		releases = append(releases, release)
	}
	if _, _, refusal := h.Admit(holderRequest(f.seed), f.bundle.materialBundle(), f.st.MaterialRepo(), now); refusal != errMaterialReadBusy {
		t.Fatalf("a fifth request under way: %v, want busy", refusal)
	}
	// Another key has its own count.
	_, release, refusal := h.Admit(holderRequest(f.invited), f.bundle.materialBundle(), f.st.MaterialRepo(), now)
	if refusal != nil {
		t.Fatalf("a joiner within its invitation's lifetime: %v", refusal)
	}
	release()
	releases[0]()
	if _, release, refusal := h.Admit(holderRequest(f.seed), f.bundle.materialBundle(), f.st.MaterialRepo(), now); refusal != nil {
		t.Fatalf("after one request ended: %v", refusal)
	} else {
		release()
	}
	for _, release := range releases[1:] {
		release()
	}

	late := f.invitedAt.Add(30*time.Minute + time.Second)
	if _, _, refusal := h.Admit(holderRequest(f.invited), f.bundle.materialBundle(), f.st.MaterialRepo(), late); refusal != errMaterialReadForbidden {
		t.Fatalf("a joiner past its invitation's lifetime: %v, want forbidden", refusal)
	}
	h.ObserveMembers([]store.ClusterTransportMember{{ID: 1, KeyFingerprint: f.seedKey}, {ID: 2, KeyFingerprint: f.invitedKey}})
	if _, release, refusal := h.Admit(holderRequest(f.invited), f.bundle.materialBundle(), f.st.MaterialRepo(), late); refusal != nil {
		t.Fatalf("the same key once a database member: %v", refusal)
	} else {
		release()
	}
	for name, leaf := range map[string]*x509.Certificate{"unknown key": f.unknown, "another address": f.moved} {
		if _, _, refusal := h.Admit(holderRequest(leaf), f.bundle.materialBundle(), f.st.MaterialRepo(), now); refusal != errMaterialReadForbidden {
			t.Fatalf("%s: %v, want forbidden", name, refusal)
		}
	}
	if err := f.st.DB().Model(&store.ClusterAdmission{}).Where("key_fingerprint = ?", f.invitedKey).Update("revoked_at", now).Error; err != nil {
		t.Fatal(err)
	}
	if _, _, refusal := h.Admit(holderRequest(f.invited), f.bundle.materialBundle(), f.st.MaterialRepo(), now); refusal != errMaterialReadForbidden {
		t.Fatalf("a revoked key that is still listed as a member: %v, want forbidden", refusal)
	}
	if _, _, refusal := h.Admit(holderRequest(f.seed), f.bundle.materialBundle(), failingMaterialReaders{errors.New("database stalled")}, now); refusal != errMaterialReadNoAnswer {
		t.Fatalf("an unanswered admission read: %v, want no answer", refusal)
	}
}

// GWKS-1107. A holder serves a digest of its last derived wanted set, a
// published manifest of a member that is not revoked and that manifest's
// agent override, and nothing else: the master key and the identity the
// manifest lists, even when a wanted set names them, a digest of no class
// and a revoked member's manifest are forbidden alike. The publications are
// the ones the request's own admission statement read, so a revocation
// takes effect at the next request, with no cleanup (ADR 0148 decision 1).
//
//	go test -tags dqlite,linux -count=1 -run TestMaterialHoldersServeOnlyWantedAndPublishedTrustRoots ./internal/server/app
func TestMaterialHoldersServeOnlyWantedAndPublishedTrustRoots(t *testing.T) {
	f := newHolderGateFixture(t)
	h := f.receiver.Holders()
	logo := strings.Repeat("c", 64)
	h.RememberWanted(materialWanted{Items: []materialsync.Item{{Class: MaterialModelLogo, Key: logo, Path: "model-logos/" + logo + ".png"}}})
	clusterID := f.bundle.info.ClusterID
	// serves classifies digests as a request of the joiner does: against
	// the publications its admission statement reads.
	serves := func(digests ...string) *materialReadRefusal {
		t.Helper()
		reader, err := f.st.ClusterMaterialReaderForVerifiedKey(t.Context(), clusterID, f.invitedKey)
		if err != nil {
			t.Fatal(err)
		}
		return h.Servable(f.invitedKey, h.PublishedOf(clusterID, f.receiver.Root(), store.ManifestRecordsToModel(reader.Publications)), digests)
	}
	// No cleanup has run: the publications are served all the same.
	for _, digests := range [][]string{{logo}, {f.manifest}, {f.override}, {logo, f.manifest, f.override}} {
		if refusal := serves(digests...); refusal != nil {
			t.Fatalf("%v: %v, want served", digests, refusal)
		}
	}
	for name, digest := range map[string]string{"master key": f.master, "member identity": f.id, "no class": strings.Repeat("d", 64), "not a digest": "short"} {
		if refusal := serves(digest); refusal != errMaterialReadForbidden {
			t.Fatalf("%s: %v, want forbidden", name, refusal)
		}
		// One forbidden digest refuses the whole batch.
		if refusal := serves(logo, digest); refusal != errMaterialReadForbidden {
			t.Fatalf("a batch with the %s: %v, want forbidden", name, refusal)
		}
	}
	// The secrets are decided first: a wanted set or a copy this process
	// wrote that names one does not serve it.
	h.RememberWanted(materialWanted{Items: []materialsync.Item{{Class: MaterialModelLogo, Key: f.master, Path: "model-logos/" + f.master + ".png"}}})
	h.RecordHeld(f.id, time.Now())
	for name, digest := range map[string]string{"wanted master key": f.master, "held member identity": f.id} {
		if refusal := serves(digest); refusal != errMaterialReadForbidden {
			t.Fatalf("a %s: %v, want forbidden", name, refusal)
		}
	}
	// A revocation takes effect at the next request.
	if err := f.st.DB().Model(&store.ClusterAdmission{}).Where("key_fingerprint = ?", f.seedKey).Update("revoked_at", time.Now().UTC()).Error; err != nil {
		t.Fatal(err)
	}
	for _, digest := range []string{f.manifest, f.override} {
		if refusal := serves(digest); refusal != errMaterialReadForbidden {
			t.Fatalf("a revoked member's %s: %v, want forbidden", digest, refusal)
		}
	}
}

// A refusal answers with its status and, for a 403, the code; an undecided
// one carries the no-verdict header, and a busy one says when to retry.
func TestMaterialReadRefusalsAnswerWithTheirCodes(t *testing.T) {
	for _, tc := range []struct {
		refusal          *materialReadRefusal
		status           int
		code, refusalHdr string
		retryAfter       string
	}{
		{errMaterialReadForbidden, http.StatusForbidden, messages.ErrorMaterialReadForbidden, "", ""},
		{errMaterialReadBusy, http.StatusTooManyRequests, "", "", strconv.Itoa(int(materialHolderRetryAfter / time.Second))},
		{errMaterialReadNotReady, http.StatusServiceUnavailable, "", materialRefusalAuthorization, ""},
		{errMaterialReadNoAnswer, http.StatusServiceUnavailable, "", materialRefusalAuthorization, ""},
	} {
		w := httptest.NewRecorder()
		tc.refusal.Write(w)
		if w.Code != tc.status || w.Header().Get(materialManifestRefusalHeader) != tc.code || w.Header().Get(materialRefusalHeader) != tc.refusalHdr || w.Header().Get("Retry-After") != tc.retryAfter {
			t.Fatalf("%s: %d %v", tc.refusal.Reason(), w.Code, w.Header())
		}
	}
}
