package store

import (
	"errors"
	"maps"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/cluster"
)

// GWKS-453 review: a publication checked for too few members before it
// checked that its source was still one of them. A source dropped from the
// list with one other live member left was refused as a changed membership,
// which the pass takes for the next pass's work, instead of as its own
// absence, which closes it. The source's absence now comes first, whatever
// is left of the list.
func TestAPublicationBySourceGoneFromTheListIsRefusedAsItsAbsence(t *testing.T) {
	const source, other, third = 1, 2, 3
	member := func(id uint64, key, role string) ClusterTransportMember {
		return ClusterTransportMember{ID: id, KeyFingerprint: key, Role: role, EnrollmentOrigin: "https://member.invalid"}
	}
	self, peer, voter := member(source, "source-key", "voter"), member(other, "other-key", "voter"), member(third, "third-key", "voter")
	promoted := peer
	promoted.Role = "spare"
	absent := "material manifest source is not a live admitted member"
	for _, tc := range []struct {
		name     string
		members  []ClusterTransportMember
		verified []ClusterTransportMember
		want     error  // a typed refusal
		text     string // an untyped one
		seen     []uint64
	}{
		{"the source gone, one other member left", []ClusterTransportMember{peer}, nil, nil, absent, nil},
		{"the source gone, one other member left, which it verified", []ClusterTransportMember{peer}, []ClusterTransportMember{peer}, nil, absent, nil},
		{"the source gone, two others left", []ClusterTransportMember{peer, voter}, []ClusterTransportMember{peer}, nil, absent, nil},
		{"the source's ID under another key", []ClusterTransportMember{member(source, "new-key", "voter"), peer}, []ClusterTransportMember{peer}, nil, absent, nil},
		{"the source alone is its own majority", []ClusterTransportMember{self}, nil, nil, "", nil},
		{"a verified peer whose role changed", []ClusterTransportMember{self, peer, voter}, []ClusterTransportMember{promoted}, ErrMaterialManifestMembershipChanged, "", nil},
		{"a verified peer listed twice", []ClusterTransportMember{self, peer, voter}, []ClusterTransportMember{peer, peer}, nil, "material manifest lists a verified peer twice", nil},
		{"too few verified peers", []ClusterTransportMember{self, peer, voter, member(4, "fourth-key", "voter")}, []ClusterTransportMember{peer}, ErrMaterialManifestNoMajority, "", nil},
		{"a verified majority", []ClusterTransportMember{self, peer, voter}, []ClusterTransportMember{peer}, nil, "", []uint64{other}},
	} {
		counted := make([]cluster.Member, 0, len(tc.members))
		for _, m := range tc.members {
			counted = append(counted, cluster.Member{ID: m.ID, Address: m.Address, Role: m.Role})
		}
		seen, err := publicationVerifiedPeers(NewClusterMembershipGrant(tc.members, counted), source, "source-key", tc.verified)
		switch {
		case tc.want != nil:
			if !errors.Is(err, tc.want) {
				t.Errorf("%s: %v, want %v", tc.name, err, tc.want)
			}
		case tc.text != "":
			if err == nil || err.Error() != tc.text || errors.Is(err, ErrMaterialManifestMembershipChanged) || errors.Is(err, ErrMaterialManifestNoMajority) {
				t.Errorf("%s: %v, want %q", tc.name, err, tc.text)
			}
		default:
			want := map[uint64]bool{}
			for _, id := range tc.seen {
				want[id] = true
			}
			if err != nil || !maps.Equal(seen, want) {
				t.Errorf("%s: seen %v, %v; want %v", tc.name, seen, err, want)
			}
		}
	}
}
