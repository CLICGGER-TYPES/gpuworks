//go:build linux && dqlite

package app

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/memberdata"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// GWKS-1105. A writer keeps a data-tier file through memberdata.Materials:
// its bytes enter this member's canonical copies and replica index before
// the call returns, without waiting for any other member, and another
// member that lacks them fetches them from this one at once, before any
// completion or derivation names them (ADR 0148 decisions 1 and 4). A file
// whose length is not the one given is not kept, and nothing is indexed. A
// package is fetched by its package digest; one no member's wanted set
// names is refused by the members that do not serve it.
//
//	go test -tags dqlite,linux -count=1 -run TestNativeAKeptFileIsFetchedByAnotherMemberAtOnce ./internal/server/app
func TestNativeAKeptFileIsFetchedByAnotherMemberAtOnce(t *testing.T) {
	b := newBatchFileFixture(t)
	ctx := b.ctx
	var members materialSyncMembers
	writer := b.memberApp(&members, 0)
	writer.enrollment = &enrollmentServer{materialReceiver: b.receivers[0]}
	materials := memberdata.NewMaterials(clusterMaterialHolder{S: (writer).matSvc(), Bundle: b.bundles[0].materialBundle()})

	logo := []byte("\x89PNG a kept logo")
	digest := tokenizerDigestOf(logo)
	path := filepath.Join(b.bundles[0].dataDir, "model-logos", digest+".png")
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, logo, 0o640); err != nil {
		t.Fatal(err)
	}
	if _, err := materials.Keep(ctx, memberdata.ClassModelLogo, memberdata.Content{Path: path, SHA256: digest, Size: int64(len(logo)) + 1}); err == nil {
		t.Fatal("a file of another length was kept")
	}
	if holders, err := b.stores[0].MaterialHoldersWithPrefix(ctx, digest); err != nil || len(holders) != 0 {
		t.Fatalf("a refused keep indexed the file: %v %v", holders, err)
	}
	ref, err := materials.Keep(ctx, memberdata.ClassModelLogo, memberdata.Content{Path: path, SHA256: digest, Size: int64(len(logo))})
	if err != nil || ref.SHA256 != digest {
		t.Fatalf("keep: %+v %v", ref, err)
	}
	if raw, err := os.ReadFile(b.canonical(0, digest)); err != nil || !bytes.Equal(raw, logo) {
		t.Fatalf("no canonical copy after keep: %v", err)
	}
	holders, err := b.stores[2].MaterialHoldersWithPrefix(ctx, digest)
	if err != nil || !slices.ContainsFunc(holders, func(h store.MaterialHolder) bool { return h.MemberID == b.member(0) }) {
		t.Fatalf("the writer is not indexed as a holder: %v %v", holders, err)
	}
	// Member 2 fetches it from the writer, which serves what it kept to any
	// admitted member for its grace.
	target := filepath.Join(t.TempDir(), "logo.png")
	if err := fetchMaterialToPath(ctx, b.bundles[2].dataDir, b.stores[2], b.bundles[2], digest, int64(len(logo)), target); err != nil {
		t.Fatalf("member 2 fetches the kept logo: %v", err)
	}
	if raw, err := os.ReadFile(target); err != nil || !bytes.Equal(raw, logo) {
		t.Fatalf("fetched %d bytes, %v", len(raw), err)
	}

	// A package no member's wanted set names is refused by both others: a
	// fetch nothing served, never this member's own failure.
	err = materials.FetchPackage(ctx, memberdata.Ref{Class: memberdata.ClassCatalogPackage, SHA256: tokenizerDigestOf([]byte("no package"))})
	var forbidden *memberdata.ReadForbiddenError
	if !errors.As(err, &forbidden) || forbidden.Refused != 2 || memberdata.FetchTried(err) != 2 {
		t.Fatalf("a package no member serves: %T %v, want refused by the 2 others", err, err)
	}
}
