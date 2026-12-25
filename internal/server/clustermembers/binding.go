package clustermembers

import (
	"context"
	"errors"
	"slices"
	"strconv"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/cluster"
	"gpuworks.ai/gpuworks/internal/server/cluster/identity"
	"gpuworks.ai/gpuworks/internal/server/messages"
)

// state is one read of the membership and the admissions, plus the ID-first
// binding derived from them.
type state struct {
	members    []cluster.Member
	admissions []Admission
	binding    cluster.BindingResult
	bindingErr error
}

func toBindingInputs(admissions []Admission) []cluster.AdmissionBindingInput {
	out := make([]cluster.AdmissionBindingInput, 0, len(admissions))
	for _, a := range admissions {
		out = append(out, cluster.AdmissionBindingInput{
			KeyFingerprint: a.KeyFingerprint,
			Address:        a.Address,
			MemberID:       a.MemberID,
			RevokedAt:      a.RevokedAt,
		})
	}
	return out
}

func (s *Service) read(ctx context.Context) (state, error) {
	if s == nil || s.node == nil || s.admissions == nil || s.change == nil {
		return state{}, unavailable(errors.New("this member has no database node for membership changes"))
	}
	members, err := s.node.Members(ctx)
	if err != nil {
		return state{}, unavailable(err)
	}
	admissions, err := s.admissions(ctx)
	if err != nil {
		return state{}, unavailable(err)
	}
	binding, bindingErr := cluster.BindMembers(members, toBindingInputs(admissions))
	return state{members: members, admissions: admissions, binding: binding, bindingErr: bindingErr}, nil
}

// target is where the member admitted with one key is now.
type target struct {
	admission Admission
	member    cluster.Member
	// in reports that member is bound to this admission (ID-first, or unique
	// address fallback for unwritten rows; for revoked unwritten rows, only
	// when no active admission holds the address).
	in bool
}

func (t target) revoked() bool { return t.admission.RevokedAt != nil }

func memberAddress(member cluster.Member) string {
	if address, err := identity.NormalizeMemberAddress(member.Address); err == nil {
		return address
	}
	return member.Address
}

func (st state) memberByID(id uint64) (cluster.Member, bool) {
	for _, m := range st.members {
		if m.ID == id {
			return m, true
		}
	}
	return cluster.Member{}, false
}

func (st state) activeBoundForMember(id uint64) (cluster.BoundMember, bool) {
	for _, b := range st.binding.Bound {
		if b.ID == id {
			return b, true
		}
	}
	return cluster.BoundMember{}, false
}

func (st state) revokedBoundForMember(id uint64) (cluster.RevokedMember, bool) {
	for _, r := range st.binding.Revoked {
		if r.Member.ID == id {
			return r, true
		}
	}
	return cluster.RevokedMember{}, false
}

func (st state) locate(key string) (target, bool) {
	i := slices.IndexFunc(st.admissions, func(a Admission) bool { return a.KeyFingerprint == key })
	if i < 0 {
		return target{}, false
	}
	t := target{admission: st.admissions[i]}
	if st.bindingErr == nil {
		for _, b := range st.binding.Bound {
			if b.KeyFingerprint == key {
				if m, ok := st.memberByID(b.ID); ok {
					t.member, t.in = m, true
					return t, true
				}
			}
		}
		for _, r := range st.binding.Revoked {
			if r.KeyFingerprint == key {
				t.member, t.in = r.Member, true
				return t, true
			}
		}
		// Legacy fallback for a revoked row with MemberID == 0 still occupying
		// its address when no active admission holds that address and no other
		// admission claimed that Raft member by ID.
		if t.revoked() && t.admission.MemberID == 0 {
			hasActiveAtAddr := slices.ContainsFunc(st.admissions, func(a Admission) bool {
				return a.RevokedAt == nil && a.Address == t.admission.Address
			})
			if !hasActiveAtAddr {
				for _, m := range st.members {
					if memberAddress(m) == t.admission.Address {
						if _, activeBound := st.activeBoundForMember(m.ID); !activeBound {
							if _, revBound := st.revokedBoundForMember(m.ID); !revBound {
								t.member, t.in = m, true
								return t, true
							}
						}
					}
				}
			}
		}
		return t, true
	}
	// Fallback when admission rows are malformed (bindingErr != nil): only
	// match by exact ID if set, never misattribute across IDs.
	if t.admission.MemberID != 0 {
		if m, ok := st.memberByID(t.admission.MemberID); ok {
			comparable, equal := cluster.CompareAddresses(t.admission.Address, m.Address)
			if !comparable || equal {
				t.member, t.in = m, true
			}
		}
	}
	return t, true
}

func (st state) latestRevokedUnwrittenAt(address string) (Admission, bool) {
	var latest *Admission
	for i := range st.admissions {
		a := &st.admissions[i]
		if a.RevokedAt == nil || a.MemberID != 0 || a.Address != address {
			continue
		}
		if latest == nil || a.RevokedAt.After(*latest.RevokedAt) {
			latest = a
		}
	}
	if latest != nil {
		return *latest, true
	}
	return Admission{}, false
}

func (st state) admissionByKey(key string) (Admission, bool) {
	for _, a := range st.admissions {
		if a.KeyFingerprint == key {
			return a, true
		}
	}
	return Admission{}, false
}

// activeReplacementTarget returns a.ReplacesKeyFingerprint only when the
// binding is still active (target has not been revoked yet).
func (st state) activeReplacementTarget(a Admission) string {
	if a.ReplacesKeyFingerprint == "" || a.RevokedAt != nil {
		return ""
	}
	if target, ok := st.admissionByKey(a.ReplacesKeyFingerprint); ok && target.RevokedAt != nil {
		return ""
	}
	return a.ReplacesKeyFingerprint
}

func (s *Service) removeByMemberID(ctx context.Context, req dto.ClusterMemberRemoveRequest) (dto.ClusterMembershipChangeResponse, error) {
	id, err := strconv.ParseUint(req.MemberID, 10, 64)
	if err != nil || id == 0 {
		return dto.ClusterMembershipChangeResponse{}, notFoundByID(req.MemberID)
	}
	before, err := s.read(ctx)
	if err != nil {
		return dto.ClusterMembershipChangeResponse{}, err
	}
	var rowInvalid *cluster.AdmissionRowInvalidError
	if errors.As(before.bindingErr, &rowInvalid) {
		return dto.ClusterMembershipChangeResponse{}, messages.NewProductError(
			messages.ErrorClusterMemberRemoveByIDRefused,
			"admission rows are invalid; repair admission rows before removing by member_id",
			map[string]any{"reason": messages.RemoveByIDAdmissionRowsInvalid, "member_id": req.MemberID},
		)
	}
	if before.bindingErr != nil {
		return dto.ClusterMembershipChangeResponse{}, unavailable(before.bindingErr)
	}
	if _, ok := before.memberByID(id); !ok {
		return dto.ClusterMembershipChangeResponse{}, notFoundByID(req.MemberID)
	}
	if id == s.node.Self() {
		return dto.ClusterMembershipChangeResponse{}, removesSelf()
	}
	if bound, ok := before.activeBoundForMember(id); ok {
		return dto.ClusterMembershipChangeResponse{}, messages.NewProductError(
			messages.ErrorClusterMemberRemoveByIDRefused,
			"member is bound to an active admission; remove it by key_fingerprint instead",
			map[string]any{"reason": messages.RemoveByIDUseKey, "member_id": req.MemberID, "key_fingerprint": bound.KeyFingerprint},
		)
	}
	changed := s.remove(ctx, id, "", req.Force)
	after, err := s.read(ctx)
	if err != nil {
		return dto.ClusterMembershipChangeResponse{}, errors.Join(changed, err)
	}
	if changed != nil {
		return dto.ClusterMembershipChangeResponse{}, s.mapRemovalError(ctx, changed, without(before.members, id))
	}
	steps := []string{}
	if _, stillIn := after.memberByID(id); !stillIn {
		steps = append(steps, StepLeftMembership)
	}
	return dto.ClusterMembershipChangeResponse{
		Steps:                 steps,
		RevocationUndelivered: []string{},
		Members:               s.view(ctx, after),
	}, nil
}

func (s *Service) mapRemovalError(ctx context.Context, changed error, remaining []cluster.Member) error {
	switch {
	case errors.Is(changed, ErrRemovalBreaksQuorum):
		voters, answering := s.voters(ctx, remaining)
		return messages.WrapProductError(messages.ErrorClusterMemberRemovalBreaksQuorum, changed.Error(),
			map[string]any{"voters": voters, "answering_voters": answering}, changed)
	case errors.Is(changed, ErrRemovalLeavesTooFewMembers):
		return messages.WrapProductError(messages.ErrorClusterMemberRemovalTooFewMembers, changed.Error(),
			map[string]any{"members_after": len(remaining)}, changed)
	default:
		return unavailable(changed)
	}
}
