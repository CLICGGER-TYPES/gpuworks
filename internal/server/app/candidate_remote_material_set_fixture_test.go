//go:build linux && dqlite

package app

import (
	"bytes"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/cluster/identity"
	"gpuworks.ai/gpuworks/internal/server/store"
)

type candidateRemoteSetFixture struct {
	t                    *testing.T
	root                 string
	store                *store.Store
	memberID             uint64
	clusterID, senderKey string
	client               *http.Client
	server               *httptest.Server
	mu                   sync.Mutex
	// requests records each batch read by its items, a GET of one file as
	// that file with Bytes 0 and a HEAD probe as that file with Bytes -1.
	requests    [][]materialBatchItem
	beforeServe func(http.ResponseWriter, *http.Request) bool
	handler     http.Handler
	receiver    *materialReceiver
}

func newCandidateRemoteSetFixture(t *testing.T, memberID uint64) *candidateRemoteSetFixture {
	t.Helper()
	now := time.Now().UTC()
	clusterID := strings.Repeat("b", 32)
	ca, caKey, err := identity.NewAuthority(clusterID, now)
	if err != nil {
		t.Fatal(err)
	}
	pin, err := identity.CertificateFingerprint(ca)
	if err != nil {
		t.Fatal(err)
	}
	authority, err := identity.LoadAuthority(ca, caKey, clusterID, pin, now)
	if err != nil {
		t.Fatal(err)
	}
	trust, err := identity.NewTrust(ca, clusterID, pin, now)
	if err != nil {
		t.Fatal(err)
	}
	issue := func(address string) (tls.Certificate, string) {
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
		cert, err := authority.IssueMember(csr, fingerprint, address, now, time.Hour)
		if err != nil {
			t.Fatal(err)
		}
		pair, err := tls.X509KeyPair(append(cert, ca...), key)
		if err != nil {
			t.Fatal(err)
		}
		return pair, fingerprint
	}
	serverPair, serverKey := issue("127.0.0.1:9910")
	senderPair, senderKey := issue("127.0.0.1:9911")
	serverTLS, err := enrollmentClientTLS(&tls.Config{MinVersion: tls.VersionTLS13, Certificates: []tls.Certificate{serverPair}}, ca)
	if err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(filepath.Join(t.TempDir(), "material.db"), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if _, err := st.InitializeClusterIdentity(t.Context(), store.ClusterIdentity{ClusterID: clusterID, CAFingerprint: pin, Protocol: store.ClusterProtocolVersion}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.InitializeClusterSeedAdmission(t.Context(), clusterID, serverKey, "127.0.0.1:9910"); err != nil {
		t.Fatal(err)
	}
	admin := store.User{TenantID: store.DefaultTenantID, Username: "admin", Role: "admin"}
	if err := st.DB().Create(&admin).Error; err != nil {
		t.Fatal(err)
	}
	_, token, err := st.IssueClusterInvitation(t.Context(), clusterID, admin.ID, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.ClaimClusterInvitation(t.Context(), clusterID, token, senderKey, "127.0.0.1:9911"); err != nil {
		t.Fatal(err)
	}
	// The receiver keeps its copies where a member's does, under the data
	// directory's material-replicas, so a digest cache over that directory
	// finds them by the same keys.
	root := filepath.Join(t.TempDir(), materialCopiesDirectory)
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatal(err)
	}
	f := &candidateRemoteSetFixture{store: st, t: t, root: root, memberID: memberID, clusterID: clusterID, senderKey: senderKey}
	receiver, err := newMaterialReceiver(f.root, memberID)
	if err != nil {
		t.Fatal(err)
	}
	f.receiver = receiver
	// The member's first derivation and cleanup have run, and the sender is
	// a database member: the holder routes serve what is published (ADR
	// 0148 decision 1).
	openMaterialHoldersForTest(receiver, materialWanted{}, store.ClusterTransportMember{ID: 11, KeyFingerprint: senderKey})
	bundle := &enrollmentBundle{info: EnrollmentInfo{ClusterID: clusterID, CAFingerprint: pin, Protocol: store.ClusterProtocolVersion}, tls: serverTLS, trust: trust}
	handler := enrollmentMaterialHandlerWithReceiver(bundle, st, http.NotFoundHandler(), nil, receiver)
	f.handler = handler
	f.server = httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var items []materialBatchItem
		if r.Method == http.MethodPost && r.URL.Path == materialBatchPath {
			raw, err := io.ReadAll(r.Body)
			if err != nil {
				http.Error(w, "request read failed", http.StatusBadRequest)
				return
			}
			_ = r.Body.Close()
			var request materialBatchRequest
			if err := json.Unmarshal(raw, &request); err != nil {
				http.Error(w, "request invalid", http.StatusBadRequest)
				return
			}
			items = request.Files
			r.Body = io.NopCloser(bytes.NewReader(raw))
		} else if r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, materialReplicaPath+"/") {
			items = []materialBatchItem{{Digest: strings.TrimPrefix(r.URL.Path, materialReplicaPath+"/")}}
		} else if r.Method == http.MethodHead && strings.HasPrefix(r.URL.Path, materialReplicaPath+"/") {
			items = []materialBatchItem{{Digest: strings.TrimPrefix(r.URL.Path, materialReplicaPath+"/"), Bytes: -1}}
		} else {
			http.Error(w, "unexpected method or route", http.StatusBadRequest)
			return
		}
		f.mu.Lock()
		f.requests = append(f.requests, slices.Clone(items))
		before := f.beforeServe
		f.mu.Unlock()
		if before != nil && before(w, r) {
			return
		}
		handler.ServeHTTP(w, r)
	}))
	f.server.TLS = serverTLS
	f.server.StartTLS()
	t.Cleanup(f.server.Close)
	sender := *bundle
	sender.tls = &tls.Config{Certificates: []tls.Certificate{senderPair}}
	f.client, err = memberMaterialClient(&sender, f.server.URL, serverKey)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(f.client.CloseIdleConnections)
	return f
}

func (f *candidateRemoteSetFixture) put(body []byte) materialBatchItem {
	f.t.Helper()
	digest := materialTestDigest(body)
	if err := os.MkdirAll(filepath.Join(f.root, digest[:2]), 0700); err != nil {
		f.t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(f.root, digest[:2], digest), body, 0600); err != nil {
		f.t.Fatal(err)
	}
	return materialBatchItem{Digest: digest, Bytes: int64(len(body))}
}

func (f *candidateRemoteSetFixture) source(sourceID uint64, files []materialBatchItem) (store.MaterialManifestRecord, materialManifest) {
	f.t.Helper()
	raw, manifest := agentOverrideManifestForTest(f.t, f.clusterID, sourceID, f.senderKey, files)
	put := f.put(raw)
	// The manifest is the source's current publication, which the holder
	// routes serve with its entries.
	pointer := store.MaterialManifestRecord{SourceMemberID: int64(sourceID), ClusterID: f.clusterID, SourceKey: f.senderKey, Digest: put.Digest, Bytes: put.Bytes, RecordedAt: time.Now().UTC()}
	if err := f.store.DB().Save(&pointer).Error; err != nil {
		f.t.Fatal(err)
	}
	pointer.RecordedAt = time.Time{}
	return pointer, manifest
}

// publish makes files entries of the sender's current publication, the
// agent overrides its published manifest lists: the holder routes serve them
// as they serve every published manifest's non-secret trust-root entries
// (ADR 0148 decision 1). A later call replaces the publication.
func (f *candidateRemoteSetFixture) publish(files []materialBatchItem) {
	f.t.Helper()
	f.source(11, files)
}

// mirrorPublications makes the publications of source's sender current in
// f's database too, its key admitted there, as two holders of one cluster
// see the same rows: f's holder routes then serve the manifests and their
// entries copied to it (ADR 0148 decision 1).
func (f *candidateRemoteSetFixture) mirrorPublications(source *candidateRemoteSetFixture) {
	f.t.Helper()
	admission := store.ClusterAdmission{KeyFingerprint: source.senderKey, InvitationHash: strings.Repeat("e", 64), Address: "127.0.0.1:9912", AdmittedAt: time.Now().UTC()}
	if err := f.store.DB().Save(&admission).Error; err != nil {
		f.t.Fatal(err)
	}
	var pointers []store.MaterialManifestRecord
	if err := source.store.DB().Find(&pointers).Error; err != nil {
		f.t.Fatal(err)
	}
	for _, pointer := range pointers {
		if err := f.store.DB().Save(&pointer).Error; err != nil {
			f.t.Fatal(err)
		}
	}
}

func (f *candidateRemoteSetFixture) takeRequests() [][]materialBatchItem {
	f.mu.Lock()
	defer f.mu.Unlock()
	requests := f.requests
	f.requests = nil
	return requests
}

func assertCandidateRemoteSetReads(t *testing.T, requests [][]materialBatchItem, expected map[string]int) {
	t.Helper()
	actual := make(map[string]int)
	for _, request := range requests {
		for _, item := range request {
			actual[item.Digest]++
		}
	}
	if !maps.Equal(actual, expected) {
		t.Fatalf("actual reads %v, want %v (requests=%v)", actual, expected, requests)
	}
}

// agentOverrideManifestForTest answers a manifest of the source sourceID,
// whose key is sourceKey, listing files as its agent overrides, a
// non-secret trust-root class a manifest lists, named so that the manifest
// keeps the order given; and its bytes, which parse as that source's.
func agentOverrideManifestForTest(t *testing.T, clusterID string, sourceID uint64, sourceKey string, files []materialBatchItem) ([]byte, materialManifest) {
	t.Helper()
	manifest := materialManifest{Version: materialManifestVersion, ClusterID: clusterID, SourceMemberID: sourceID, SourceKey: sourceKey, Classes: slices.Clone(manifestMaterialClasses)}
	for i, file := range files {
		manifest.Files = append(manifest.Files, materialManifestFile{Class: MaterialAgentOverride, Path: fmt.Sprintf("dl/%03d-%s", i, file.Digest), SHA256: file.Digest, Bytes: file.Bytes})
	}
	slices.SortFunc(manifest.Files, func(a, b materialManifestFile) int {
		if a.Class != b.Class {
			return strings.Compare(string(a.Class), string(b.Class))
		}
		return strings.Compare(a.Path, b.Path)
	})
	raw, err := json.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := parseMaterialManifest(raw, store.ClusterIdentity{ClusterID: clusterID}, sourceID, sourceKey); err != nil {
		t.Fatal(err)
	}
	return raw, manifest
}

// pushMaterialManifestForTest pushes through client, to the member memberID
// at origin, the manifest of the sender sourceID whose key is senderKey
// listing files as its agent overrides, as a sender pushes its manifest
// before its files: the receiver then takes those files from that sender and
// serves them back for one sync interval (ADR 0148 decision 1). It answers
// the manifest's digest.
func pushMaterialManifestForTest(t *testing.T, client *http.Client, origin, clusterID string, sourceID uint64, senderKey string, files []materialBatchItem, memberID uint64) string {
	t.Helper()
	raw, _ := agentOverrideManifestForTest(t, clusterID, sourceID, senderKey, files)
	source := filepath.Join(t.TempDir(), "manifest")
	if err := os.WriteFile(source, raw, 0600); err != nil {
		t.Fatal(err)
	}
	digest := materialTestDigest(raw)
	if _, err := sendMaterialReplica(t.Context(), client, origin, source, digest, memberID); err != nil {
		t.Fatalf("push the sender's manifest: %v", err)
	}
	return digest
}

// openMaterialHoldersForTest opens receiver's holder routes as this
// member's first derivation and the cleanup after it do, wanted being the
// set it derived, and records members as the database members its
// replication loop last observed (ADR 0148 decision 1).
func openMaterialHoldersForTest(receiver *materialReceiver, wanted materialWanted, members ...store.ClusterTransportMember) {
	receiver.Holders().RememberWanted(wanted)
	receiver.Holders().Open()
	receiver.Holders().ObserveMembers(members)
}
