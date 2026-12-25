//go:build linux && dqlite

package app

import (
	"context"
	"errors"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/store"
)

// GWKS-453 review: two checks inside a pass returned errors nothing
// classified, so a list that changed while the pass ran closed the source.
// A spare promoted between verification and publication made the
// publication's verified peer differ from the live list (its role), and a
// peer removed during its transfer failed the transfer's own recheck. Both
// are the next pass's work (ADR 0095 decision 16). Three real voters.
//
//	GPUWORKS_DQLITE_BIN=<gpuworks-dqlite> GPUWORKS_TEST_STRICT=1 CGO_ENABLED=0 \
//	  go test -tags dqlite,nosqlite3 -count=1 -run '^TestAListChangeInsideAPassIsTheNextPassesWork$' ./internal/server/app
func TestAListChangeInsideAPassIsTheNextPassesWork(t *testing.T) {
	f := newCandidateGrantFixture(t)
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()
	source := f.stores[0]
	sourceID, origin := f.databases[0].ID, f.bundles[0].info.PublicURL
	_, grant, err := source.GrantClusterMembership(ctx, f.expected(), f.keys[0])
	if err != nil {
		t.Fatal(err)
	}
	members := grant.Authorized()
	var peer store.ClusterTransportMember
	for _, member := range members {
		if member.ID == f.databases[1].ID {
			peer = member
		}
	}
	if peer.ID == 0 || peer.Role != "voter" {
		t.Fatalf("peer %+v in %+v", peer, members)
	}
	before, beforeErr := source.MaterialManifestBySource(ctx, int64(sourceID))

	promoted := peer
	promoted.Role = "spare" // verified as a spare, a voter by publication time
	removed := peer
	removed.ID = 1<<40 + 7 // verified, then gone from the list
	for name, verified := range map[string]store.ClusterTransportMember{"a peer whose role changed": promoted, "a peer that left": removed} {
		err := source.PublishMaterialManifest(ctx, f.expected(), sourceID, f.keys[0], f.pointers[0].Digest, f.pointers[0].Bytes, []store.ClusterTransportMember{verified})
		if !errors.Is(err, store.ErrMaterialManifestMembershipChanged) {
			t.Fatalf("publication with %s: %v", name, err)
		}
		if got := materialPassOutcomeOf(materialPublicationFailure(err)); got != passPendingMembershipChanged {
			t.Errorf("publication with %s: outcome %q, want %q", name, got, passPendingMembershipChanged)
		}
	}
	after, afterErr := source.MaterialManifestBySource(ctx, int64(sourceID))
	if after != before || (afterErr == nil) != (beforeErr == nil) {
		t.Fatalf("pointer changed by a refused publication: before %+v (%v), after %+v (%v)", before, beforeErr, after, afterErr)
	}

	if err := materialPeerStillCurrent(ctx, source, f.expected(), f.keys[0], sourceID, origin, peer); err != nil {
		t.Fatalf("a peer still in the list: %v", err)
	}
	moved := peer
	moved.EnrollmentOrigin = "https://moved.invalid"
	for name, transferred := range map[string]store.ClusterTransportMember{"a peer that left": removed, "a peer that moved": moved} {
		err := materialPeerStillCurrent(ctx, source, f.expected(), f.keys[0], sourceID, origin, transferred)
		if got := materialPassOutcomeOf(explainMemberReachability(ctx, err, transferred.Address)); got != passPendingMembershipChanged {
			t.Errorf("transfer to %s: outcome %q (%v), want %q", name, got, err, passPendingMembershipChanged)
		}
	}
	// The same list, seen by a source that is no longer in it, closes.
	if got := materialPassOutcomeOf(materialPeerStillCurrent(ctx, source, f.expected(), f.keys[0], sourceID, "https://elsewhere.invalid", removed)); got != passMemberAbsent {
		t.Errorf("transfer by a source gone from the list: outcome %q, want %q", got, passMemberAbsent)
	}
}
