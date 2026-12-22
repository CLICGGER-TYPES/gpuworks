//go:build linux && dqlite

package app

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/materials/materialmodel"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// After the stop-all upgrade one member has not come back: its publication
// is still a manifest of the earlier version. A readiness proof leaves that
// source out as no answer, not a negative one, so the members that came
// back prove ready without it; and their first cleanup keeps the copies of
// the trust roots it lists, which they serve until its source publishes
// again (ADR 0148 decision 2). A manifest of a later version is not read as
// an earlier one.
//
//	GPUWORKS_DQLITE_BIN=<helper> go test -tags dqlite,nosqlite3 -count=1 -run TestNativeAnEarlierVersionPublicationOfAStoppedMemberIsNoAnswer ./internal/server/app
func TestNativeAnEarlierVersionPublicationOfAStoppedMemberIsNoAnswer(t *testing.T) {
	f := newCandidateGrantFixture(t)
	ctx, cancel := context.WithTimeout(t.Context(), 120*time.Second)
	defer cancel()
	expected := f.expected()
	master, override, logo := []byte("shared tiny master"), []byte("tiny agent override"), []byte("a logo an earlier manifest listed")
	earlier := materialManifest{Version: materialManifestVersion - 1, ClusterID: expected.ClusterID, SourceMemberID: f.databases[2].ID, SourceKey: f.keys[2], Classes: slices.Clone(requiredMaterialClasses), Files: []materialManifestFile{
		{Class: MaterialAgentOverride, Path: "dl/tiny-agent", SHA256: materialTestDigest(override), Bytes: int64(len(override))},
		{Class: MaterialMasterSecret, Path: "master.key", SHA256: materialTestDigest(master), Bytes: int64(len(master))},
		{Class: MaterialModelLogo, Path: "model-logos/" + materialTestDigest(logo) + ".png", SHA256: materialTestDigest(logo), Bytes: int64(len(logo))},
	}}
	raw, err := json.Marshal(earlier)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := parseMaterialManifest(raw, expected, earlier.SourceMemberID, earlier.SourceKey); !errors.Is(err, errMaterialManifestEarlierVersion) {
		t.Fatalf("the earlier manifest parses as %v, want an earlier version", err)
	}
	later := earlier
	later.Version = materialManifestVersion + 1
	laterRaw, err := json.Marshal(later)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := parseMaterialManifest(laterRaw, expected, later.SourceMemberID, later.SourceKey); !errors.Is(err, errMaterialManifestVersion) || errors.Is(err, errMaterialManifestEarlierVersion) {
		t.Fatalf("a later manifest parses as %v, want another version that is not an earlier one", err)
	}
	if _, err := earlierMaterialManifest(laterRaw, expected.ClusterID, later.SourceMemberID, later.SourceKey); err == nil {
		t.Fatal("a later manifest was read as an earlier one")
	}
	for i := range f.receivers {
		f.put(t, ctx, i, raw)
	}
	digest := materialTestDigest(raw)
	if err := f.stores[0].DB().WithContext(ctx).Model(&store.MaterialManifestRecord{}).Where("source_member_id = ?", int64(earlier.SourceMemberID)).
		Updates(map[string]any{"digest": digest, "bytes": int64(len(raw))}).Error; err != nil {
		t.Fatal(err)
	}
	// The member of the earlier version has not come back.
	f.down[2].Store(true)

	ready, metrics, err := f.prove(ctx)
	if !ready || err != nil {
		t.Fatalf("a proof beside an earlier-version publication of a stopped member: ready=%v err=%v stage=%q, want ready without it", ready, err, metrics.FailureStage)
	}

	// Member 1's cleanup keeps the earlier manifest's agent override and
	// refuses its master key; a data-class entry it listed is no longer a
	// trust root anyone keeps for it.
	listed := f.receivers[1].Holders().ManifestEntries(expected.ClusterID, f.receivers[1].Root(), materialmodel.MaterialManifestRecord{SourceMemberID: int64(earlier.SourceMemberID), SourceKey: f.keys[2], Digest: digest, Bytes: int64(len(raw))})
	if !slices.Contains(listed.Entries(), materialTestDigest(override)) || slices.Contains(listed.Entries(), materialTestDigest(logo)) || !slices.Contains(listed.Secrets(), materialTestDigest(master)) {
		t.Fatalf("an earlier-version publication lists entries %v and secrets %v, want only its agent override, with its master key refused", listed.Entries(), listed.Secrets())
	}
}
