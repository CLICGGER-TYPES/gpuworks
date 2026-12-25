//go:build linux && dqlite

package app

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/materialsync"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// GWKS-1107. A holder classifies each request by the pointers that
// request reads, never by a cached one: after a warm request, the seed's
// new manifest and its new override are served from the next request,
// and the superseded manifest with its override is served until the
// holder's next cleanup, so a joiner whose baseline pinned it still reads
// it. The master key and member identity of a manifest a request read are
// refused, on a read even when wanted and on a push, with no transit and
// no cleanup. A manifest whose copy gives no parse is read again only once
// the copy changes or a cleanup runs, and its entries are served from the
// first request after its bytes arrive. A revocation refuses the source's
// current and superseded manifests from the next request (ADR 0148
// decision 1).
//
//	go test -tags dqlite,linux -count=1 -run TestMaterialHoldersServeASupersededManifestUntilTheNextCleanup ./internal/server/app
func TestMaterialHoldersServeASupersededManifestUntilTheNextCleanup(t *testing.T) {
	f := newHolderGateFixture(t)
	h := f.receiver.Holders()
	h.RememberWanted(materialWanted{})
	clusterID := f.bundle.info.ClusterID
	serves := func(digests ...string) *materialReadRefusal {
		t.Helper()
		reader, err := f.st.ClusterMaterialReaderForVerifiedKey(t.Context(), clusterID, f.invitedKey)
		if err != nil {
			t.Fatal(err)
		}
		return h.Servable(f.invitedKey, h.PublishedOf(clusterID, f.receiver.Root(), store.ManifestRecordsToModel(reader.Publications)), digests)
	}
	want := func(what string, refusal, wanted *materialReadRefusal) {
		t.Helper()
		if refusal != wanted {
			t.Fatalf("%s: %v, want %v", what, refusal, wanted)
		}
	}
	cleanup := func() {
		t.Helper()
		if _, err := h.CopiesKept(t.Context(), f.st.MaterialRepo(), clusterID, f.receiver.Root()); err != nil {
			t.Fatal(err)
		}
	}

	// The same caller warms whatever a request could cache.
	want("M1 before the republication", serves(f.manifest, f.override), nil)
	raw2, m2, o2 := f.republish(t, MaterialAgentOverride, "dl/override-agent-2")
	f.keep(t, m2, raw2)
	f.point(t, m2, raw2)
	want("M2 and its override from the next request", serves(m2, o2), nil)
	want("the superseded M1 and its override before any cleanup", serves(f.manifest, f.override), nil)

	// The next cleanup ends M1; its override stays served as M2 lists it.
	cleanup()
	want("the superseded M1 after the cleanup", serves(f.manifest), errMaterialReadForbidden)
	want("M2 after the cleanup", serves(m2, o2, f.override), nil)

	// A new identity in M3, which this holder took by no push: refused
	// from the request that read M3's pointer, on a read even when wanted,
	// and on a push, with no cleanup.
	raw3, m3, id3 := f.republish(t, MaterialMemberIdentity, enrollmentDirectory+"/next.pem")
	f.keep(t, m3, raw3)
	f.point(t, m3, raw3)
	h.RememberWanted(materialWanted{Items: []materialsync.Item{{Class: MaterialModelLogo, Key: id3, Path: "model-logos/" + id3 + ".png"}}})
	want("M3's new identity, wanted", serves(id3), errMaterialReadForbidden)
	if h.AdmitPushedHold(id3, time.Now()) {
		t.Fatal("a hold of M3's identity was taken after a request read M3")
	}
	if h.AdmitPushedHold(f.master, time.Now()) {
		t.Fatal("a hold of the master key was taken after the cleanup read it")
	}
	h.RememberWanted(materialWanted{})

	// M4's copy is bad when the first request reads M4: its override is
	// not served, and the miss is not read again while the copy stays the
	// same size and time, even once its bytes are right. A cleanup reads it
	// again.
	raw4, m4, o4 := f.republish(t, MaterialAgentOverride, "dl/override-agent-4")
	f.point(t, m4, raw4)
	copy4 := filepath.Join(f.receiver.Root(), m4[:2], m4)
	if err := os.MkdirAll(filepath.Dir(copy4), 0o700); err != nil {
		t.Fatal(err)
	}
	bad := make([]byte, len(raw4))
	if err := os.WriteFile(copy4, bad, 0o600); err != nil {
		t.Fatal(err)
	}
	stamp := time.Now().Add(-time.Hour).Truncate(time.Second)
	if err := os.Chtimes(copy4, stamp, stamp); err != nil {
		t.Fatal(err)
	}
	want("M4 itself", serves(m4), nil)
	want("M4's override over a bad copy", serves(o4), errMaterialReadForbidden)
	if err := os.WriteFile(copy4, raw4, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(copy4, stamp, stamp); err != nil {
		t.Fatal(err)
	}
	want("M4's override, the copy's size and time unchanged", serves(o4), errMaterialReadForbidden)
	cleanup()
	want("M4's override after a cleanup", serves(o4), nil)

	// M5's bytes arrive after the first request that reads its pointer.
	raw5, m5, o5 := f.republish(t, MaterialAgentOverride, "dl/override-agent-5")
	f.point(t, m5, raw5)
	want("M5's override before its bytes", serves(o5), errMaterialReadForbidden)
	f.keep(t, m5, raw5)
	want("M5's override once its bytes arrived", serves(m5, o5), nil)
	want("the superseded M4 before any cleanup", serves(m4, o4), nil)

	// A revoked source: its current and superseded manifests are refused
	// from the next request.
	if err := f.st.DB().Model(&store.ClusterAdmission{}).Where("key_fingerprint = ?", f.seedKey).Update("revoked_at", time.Now().UTC()).Error; err != nil {
		t.Fatal(err)
	}
	for _, digest := range []string{m5, o5, m4, o4} {
		want("a revoked source's "+digest, serves(digest), errMaterialReadForbidden)
	}
}
