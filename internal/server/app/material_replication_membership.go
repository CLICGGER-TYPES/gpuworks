//go:build linux && dqlite

package app

import (
	"context"
	"errors"
	"fmt"

	"gpuworks.ai/gpuworks/internal/server/store"
)

// materialMembershipChanged is a pass, a probe or a restart check that found
// the live member list different at its end from the list it started from.
// A member that joined, left or restarted meanwhile is the next pass's work,
// which starts from the new list, as the change of the list between passes
// is (ADR 0095 decision 16). Only this member's own absence from the list
// closes it.
type materialMembershipChanged struct {
	during     string
	selfAbsent bool
}

func (e *materialMembershipChanged) Error() string {
	if e.selfAbsent {
		return "material membership changed during " + e.during + " and no longer holds this member"
	}
	return "material membership changed during " + e.during
}

// materialMembershipChangedDuring is the failure of a step that observed
// current at its end instead of the list it started from.
func materialMembershipChangedDuring(during string, sourceID uint64, publicURL string, current []store.ClusterTransportMember) error {
	return &materialMembershipChanged{during: during, selfAbsent: localMaterialMemberAbsent(sourceID, publicURL, current)}
}

// A peer restart changes the live member list. That must not close this
// member's business while it is still admitted. Close only when this process
// itself has disappeared from the list.
func localMaterialMemberAbsent(sourceID uint64, publicURL string, members []store.ClusterTransportMember) bool {
	for _, member := range members {
		if member.ID == sourceID && member.EnrollmentOrigin == publicURL {
			return false
		}
	}
	return true
}

// materialPeerStillCurrent checks, after a transfer to member, that the live
// list still holds it as it was when the transfer started. A peer that left
// or moved meanwhile is the next pass's work (decision 16).
func materialPeerStillCurrent(ctx context.Context, st *store.Store, expected store.ClusterIdentity, localKey string, sourceID uint64, publicURL string, member store.ClusterTransportMember) error {
	_, currentGrant, err := st.GrantClusterMembership(ctx, expected, localKey)
	if err != nil {
		return err
	}
	current := currentGrant.Authorized()
	for _, candidate := range current {
		if candidate.ID == member.ID && candidate.KeyFingerprint == member.KeyFingerprint && candidate.EnrollmentOrigin == member.EnrollmentOrigin {
			return nil
		}
	}
	return materialMembershipChangedDuring("manifest transfer", sourceID, publicURL, current)
}

// materialPublicationFailure is a publication's refusal as the pass sees it:
// a membership that changed since the peers were verified is the next pass's
// work (decision 16). The store refused it in the same grant that found this
// member live and admitted, so it is never this member's absence.
func materialPublicationFailure(err error) error {
	if errors.Is(err, store.ErrMaterialManifestMembershipChanged) {
		return &materialMembershipChanged{during: "publication"}
	}
	return err
}

// materialMemberWithoutOrigin is a live member whose admission has no HTTPS
// origin yet: an invitation need not carry one, and the member registers its
// own once it has joined. Until then nothing can be sent to it or read from
// it. Like an unreachable member it is skipped and named as silent, and the
// pass after its registration delivers to it; it never closes this member
// (ADR 0095 decision 16).
type materialMemberWithoutOrigin struct {
	member uint64
}

func (e *materialMemberWithoutOrigin) Error() string {
	return fmt.Sprintf("material member %d has no HTTPS origin yet", e.member)
}
