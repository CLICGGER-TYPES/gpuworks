//go:build linux && dqlite

package app

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// GWKS-1076: a seed restored from a backup is the only member of its
// configuration until someone joins it. Its restart check asked for peers
// that do not exist and its answer closed it on every pass. Alone, there is
// nothing to compare: the check says so, which closes nothing, and the
// member replicates in full. With two or more members the check still needs
// the source and its peers.
//
//	go test -tags dqlite,linux -count=1 -run TestMaterialRestartAloneHasNothingToCompare ./internal/server/app
func TestMaterialRestartAloneHasNothingToCompare(t *testing.T) {
	root := t.TempDir()
	st, err := store.Open(filepath.Join(root, "restart.db"), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	bundle := &enrollmentBundle{info: EnrollmentInfo{PublicURL: "https://member-a.example"}}
	self := store.ClusterTransportMember{ID: 11, KeyFingerprint: "key-a", EnrollmentOrigin: bundle.info.PublicURL}
	peer := store.ClusterTransportMember{ID: 12, KeyFingerprint: "key-b", EnrollmentOrigin: "https://member-b.example"}
	granted := 0
	grant := func(context.Context) (uint64, store.ClusterMembershipGrant, error) {
		granted++
		return 0, store.ClusterMembershipGrant{}, errors.New("the grant is not part of this test")
	}
	check := func(members ...store.ClusterTransportMember) error {
		_, err := checkMaterialReplicationRestartWithGrant(t.Context(), root, st, bundle, self.ID, self.KeyFingerprint, store.ClusterIdentity{}, testGrantFromMembers(members), new(materialScanStability), grant)
		return err
	}

	err = check(self)
	if !errors.Is(err, errMaterialRestartAlone) || materialReplicationFailureInvalidates(err) || materialPassOutcomeOf(err) != passPendingUnpublished {
		t.Fatalf("a lone member's restart check: %v (outcome %s), want nothing to compare, which closes nothing", err, materialPassOutcomeOf(err))
	}
	if granted != 0 {
		t.Fatalf("a lone member's restart check wrote %d grants", granted)
	}

	for name, members := range map[string][]store.ClusterTransportMember{
		"no member":              nil,
		"another member alone":   {peer},
		"two members, no source": {peer, {ID: 13, KeyFingerprint: "key-c", EnrollmentOrigin: "https://member-c.example"}},
		"the source moved":       {{ID: self.ID, KeyFingerprint: self.KeyFingerprint, EnrollmentOrigin: "https://elsewhere.example"}},
	} {
		err := check(members...)
		if err == nil || errors.Is(err, errMaterialRestartAlone) || !materialReplicationFailureInvalidates(err) {
			t.Errorf("%s: %v, want the check to still need the current source and peers", name, err)
		}
	}
	// Two members including the source reach the grant, as before.
	if err := check(self, peer); err == nil || errors.Is(err, errMaterialRestartAlone) || granted != 1 {
		t.Fatalf("two members: %v after %d grants, want the full check", err, granted)
	}
}
