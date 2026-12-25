//go:build linux && dqlite

package app

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/cluster/identity"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// GWKS-1092. The first member's transport policy is rewritten whenever an
// admission or a revocation changes the allowed keys. It is a derived trust
// root (ADR 0148 decision 3): the scan leaves it out, and a publication made
// before that, which still lists it, is compared only on what the current
// registry counts as material. A rewritten policy is therefore no negative
// finding, while a changed transport key still is.
//
//	go test -tags dqlite,linux,tenantguard -count=1 -run TestTransportPolicyRewriteIsNoFindingAgainstAnOlderPublication ./internal/server/app
func TestTransportPolicyRewriteIsNoFindingAgainstAnOlderPublication(t *testing.T) {
	root, st, policyPath, policy := inventoryIdentityStagingFixture(t)
	const memberID = 7
	key := strings.Repeat("b", 64)
	expected := store.ClusterIdentity{ClusterID: strings.Repeat("a", 32)}
	inventory, err := InspectRequiredMaterials(t.Context(), root, st)
	if err != nil {
		t.Fatal(err)
	}
	local, err := persistLocalMaterialInventory(t.Context(), root, st, memberID, inventory)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := buildMaterialManifest(root, inventory, local, expected, memberID, key)
	if err != nil {
		t.Fatal(err)
	}
	var manifest materialManifest
	if err := json.Unmarshal(raw, &manifest); err != nil {
		t.Fatal(err)
	}
	// The publication an earlier version made also listed the policy.
	policyBytes, err := os.ReadFile(policyPath)
	if err != nil {
		t.Fatal(err)
	}
	policyDigest := materialTestDigest(policyBytes)
	older := manifest
	older.Files = append(slices.Clone(manifest.Files), materialManifestFile{Class: MaterialMemberIdentity, Path: "gpuworks.db.dqlite/.transport/policy.json", SHA256: policyDigest, Bytes: int64(len(policyBytes))})
	slices.SortFunc(older.Files, func(a, b materialManifestFile) int {
		if a.Class != b.Class {
			return strings.Compare(string(a.Class), string(b.Class))
		}
		return strings.Compare(a.Path, b.Path)
	})
	olderRaw, err := json.Marshal(older)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := parseMaterialManifest(olderRaw, expected, memberID, key); err != nil {
		t.Fatalf("the older publication is not a valid manifest: %v", err)
	}
	replicas := filepath.Join(root, "material-replicas")

	// An admission rewrites the policy between passes.
	policy.Revision++
	policy.SourceRevision++
	policy.AllowedKeys = append(policy.AllowedKeys, strings.Repeat("c", 64))
	slices.Sort(policy.AllowedKeys)
	if err := identity.PublishTransportPolicy(policyPath, policy.Revision-1, policy); err != nil {
		t.Fatal(err)
	}
	rescanned, err := InspectRequiredMaterials(t.Context(), root, st)
	if err != nil {
		t.Fatal(err)
	}
	for _, file := range rescanned.Files {
		if file.Path == policyPath {
			t.Fatal("the rewritten policy entered the scan")
		}
	}
	if err := judgeOwnMaterialAgainstPublication(root, rescanned, older, olderRaw, replicas, expected, memberID, key, nil); err != nil {
		t.Fatalf("a rewritten transport policy judged against an older publication: %v, want no finding", err)
	}

	// A changed transport key is still a difference from the publication.
	if err := os.WriteFile(filepath.Join(filepath.Dir(policyPath), "member.key"), []byte("another key"), 0600); err != nil {
		t.Fatal(err)
	}
	changed, err := InspectRequiredMaterials(t.Context(), root, st)
	if err != nil {
		t.Fatal(err)
	}
	if err := judgeOwnMaterialAgainstPublication(root, changed, older, olderRaw, replicas, expected, memberID, key, nil); err == nil {
		t.Fatal("a changed transport key was no finding")
	}
}
