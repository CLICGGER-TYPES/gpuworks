package clustermembers

import (
	"context"
	"errors"
	"strconv"

	"gpuworks.ai/gpuworks/internal/server/messages"
)

// ErrAdmissionRejected reports that the calling member's admission is missing
// or revoked.
var ErrAdmissionRejected = errors.New("cluster admission rejected")

// Leave implements POST /_cluster/members/leave (ADR 0137 decision 20): a
// non-voting member authenticated by its own certificate asks the database
// leader to remove it from Raft and revoke its admission.
func (s *Service) Leave(ctx context.Context, callerKey string, ownID uint64) error {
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
	caller, ok := st.admissionByKey(callerKey)
	if !ok || caller.RevokedAt != nil {
		return ErrAdmissionRejected
	}
	member, inConfig := st.memberByID(ownID)
	if ownID == 0 || caller.MemberID != ownID || !inConfig {
		return messages.NewProductError(
			messages.ErrorClusterMemberOwnIDMismatch,
			"own_id does not match the caller's recorded member_id in live membership",
			map[string]any{
				"own_id":          strconv.FormatUint(ownID, 10),
				"bound_member_id": strconv.FormatUint(caller.MemberID, 10),
			},
		)
	}
	if member.Role == "voter" {
		return messages.NewProductError(
			messages.ErrorClusterMemberLeaveStillVoting,
			"member is still a voting member and must give up its voting role before leaving",
			map[string]any{"member_id": strconv.FormatUint(ownID, 10)},
		)
	}
	if ownID == s.node.Self() {
		return removesSelf()
	}
	if err := s.remove(ctx, ownID, callerKey, false); err != nil {
		return s.mapRemovalError(ctx, err, without(st.members, ownID))
	}
	return nil
}
