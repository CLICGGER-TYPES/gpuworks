package clustermembers

import (
	"context"
	"errors"
	"strconv"

	"gpuworks.ai/gpuworks/internal/server/cluster"
	"gpuworks.ai/gpuworks/internal/server/messages"
)

// ClearAddress implements POST /_cluster/members/clear-address (ADR 0137
// decision 19): when a stale Raft member bound to a revoked admission (or
// unbound to any active admission) still occupies callerKey's admitted address,
// the database leader removes that Raft member without revoking any admission.
func (s *Service) ClearAddress(ctx context.Context, callerKey string, memberID uint64) error {
	if s == nil || s.node == nil || s.admissions == nil || s.change == nil {
		return unavailable(errors.New("this member has no database node for membership changes"))
	}
	if err := s.requireLeader(ctx); err != nil {
		return err
	}
	st, err := s.read(ctx)
	if err != nil {
		return err
	}
	var rowInvalid *cluster.AdmissionRowInvalidError
	if errors.As(st.bindingErr, &rowInvalid) {
		return clearAddressRefused(messages.RemoveByIDAdmissionRowsInvalid, memberID, 0)
	}
	if st.bindingErr != nil {
		return unavailable(st.bindingErr)
	}
	caller, ok := st.admissionByKey(callerKey)
	if !ok || caller.RevokedAt != nil {
		return clearAddressRefused(messages.AddressClearNotAddressHolder, memberID, 0)
	}
	var occupant cluster.Member
	found := false
	for _, m := range st.members {
		if comparable, equal := cluster.CompareAddresses(m.Address, caller.Address); comparable && equal {
			occupant = m
			found = true
			break
		}
	}
	if !found {
		return clearAddressRefused(messages.AddressClearNoMemberAtAddress, memberID, 0)
	}
	if occupant.ID != memberID {
		return clearAddressRefused(messages.AddressClearMemberIDMismatch, memberID, occupant.ID)
	}
	if _, activeBound := st.activeBoundForMember(occupant.ID); activeBound || (caller.MemberID != 0 && caller.MemberID == occupant.ID) {
		return clearAddressRefused(messages.AddressClearMemberIsBound, memberID, 0)
	}
	if occupant.ID == s.node.Self() {
		return removesSelf()
	}
	if err := s.remove(ctx, occupant.ID, "", false); err != nil {
		return s.mapRemovalError(ctx, err, without(st.members, occupant.ID))
	}
	return nil
}

func (s *Service) requireLeader(ctx context.Context) error {
	leader, err := s.node.Leader(ctx)
	if err != nil || leader.ID == 0 {
		return unavailable(err)
	}
	if leader.ID != s.node.Self() {
		return messages.NewProductError(
			messages.ErrorClusterNotLeader,
			"this member is not the database leader; send the request to the leader",
			map[string]any{"leader_address": leader.Address},
		)
	}
	return nil
}

func clearAddressRefused(reason string, memberID, expectedID uint64) error {
	params := map[string]any{
		"reason":    reason,
		"member_id": strconv.FormatUint(memberID, 10),
	}
	if expectedID != 0 {
		params["expected_member_id"] = strconv.FormatUint(expectedID, 10)
	}
	return messages.NewProductError(
		messages.ErrorClusterAddressClearRefused,
		"cannot clear cluster member address: "+reason,
		params,
	)
}
