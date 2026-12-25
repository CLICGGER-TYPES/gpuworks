package clustermembers

import (
	"context"
	"errors"
	"strconv"
	"time"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/cluster"
	"gpuworks.ai/gpuworks/internal/server/messages"
)

// ReplacementOps are optional step-1 / leader-transfer operations exposed by
// MembershipChange for one-shot replacement (ADR 0137 decision 22).
type ReplacementOps interface {
	DemoteUnresponsiveVoter(ctx context.Context, id uint64) error
	PromoteSpareToVoter(ctx context.Context, id uint64) error
	TransferLeadershipAway(ctx context.Context, id, exclude uint64) (cluster.Member, bool, error)
}

// Replacement stages returned by POST /_cluster/replacement.
const (
	ReplacementStageReadyToJoin = "ready_to_join"
	ReplacementStageCompleted   = "completed"
)

// IsAdmissionInUse reports whether key's admission is still "in use" (ADR 0137
// decision 19): unrevoked AND (bound to a live database member OR within its
// read window). Returns a non-nil error if membership or binding cannot be
// determined so callers treat the admission conservatively as in use.
func (s *Service) IsAdmissionInUse(ctx context.Context, key string, now time.Time) (bool, error) {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	st, err := s.read(ctx)
	if err != nil {
		return true, err
	}
	if st.bindingErr != nil || len(st.binding.Unbound) > 0 {
		return true, errors.New("membership binding is unresolved")
	}
	admission, ok := st.admissionByKey(key)
	if !ok || admission.RevokedAt != nil {
		return false, nil
	}
	for _, b := range st.binding.Bound {
		if b.KeyFingerprint == key {
			return true, nil
		}
	}
	if admission.ReadWindowEndsAt != nil && !now.After(*admission.ReadWindowEndsAt) {
		return true, nil
	}
	return false, nil
}

// AdvanceReplacement implements POST /_cluster/replacement (ADR 0137 decision
// 22). Called by the joiner J authenticated with its own member certificate:
//   - Step 1 (J not yet in Raft): verifies read window, demotes unresponsive
//     voter L to spare so J's health never gates majority, returns ready_to_join.
//   - Step 2 (J already in Raft): serializes multiple active replacements by
//     admitted_at, steps L down if L is leader (returning CLUSTER_NOT_LEADER
//     with the new leader's address), otherwise executes Replace(L, J) to
//     promote J, remove L, and revoke L.
func (s *Service) AdvanceReplacement(ctx context.Context, callerKey string, ownID uint64, now time.Time) (dto.ClusterReplacementResponse, error) {
	if s == nil || s.node == nil || s.admissions == nil || s.change == nil {
		return dto.ClusterReplacementResponse{}, unavailable(errors.New("this member has no database node for membership changes"))
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	s.replacementMu.Lock()
	defer s.replacementMu.Unlock()

	if err := s.requireLeader(ctx); err != nil {
		return dto.ClusterReplacementResponse{}, err
	}
	st, err := s.read(ctx)
	if err != nil {
		return dto.ClusterReplacementResponse{}, err
	}
	if st.bindingErr != nil {
		return dto.ClusterReplacementResponse{}, unavailable(st.bindingErr)
	}
	caller, ok := st.admissionByKey(callerKey)
	if !ok || caller.RevokedAt != nil {
		return dto.ClusterReplacementResponse{}, messages.NewProductError(
			messages.ErrorMaterialReadForbidden,
			"caller admission is missing or revoked",
			nil,
		)
	}
	if caller.ReplacesKeyFingerprint == "" {
		return dto.ClusterReplacementResponse{}, replacementRefused(ReasonTargetNotMember, callerKey)
	}
	if ownID == 0 || caller.MemberID != ownID {
		return dto.ClusterReplacementResponse{}, messages.NewProductError(
			messages.ErrorClusterMemberOwnIDMismatch,
			"own_id does not match caller admission member_id",
			map[string]any{
				"own_id":          strconv.FormatUint(ownID, 10),
				"bound_member_id": strconv.FormatUint(caller.MemberID, 10),
			},
		)
	}
	targetKey := caller.ReplacesKeyFingerprint
	target, targetFound := st.locate(targetKey)
	if targetFound && !target.in && target.revoked() {
		// Idempotent replay after completion.
		return dto.ClusterReplacementResponse{
			Stage:                  ReplacementStageCompleted,
			ReplacesKeyFingerprint: targetKey,
			Completed:              true,
		}, nil
	}

	jMember, jInRaft := st.memberByID(ownID)
	ops, _ := s.change.(ReplacementOps)

	// Step 1: before J starts Raft.
	if !jInRaft {
		if caller.ReadWindowEndsAt != nil && now.After(*caller.ReadWindowEndsAt) {
			return dto.ClusterReplacementResponse{}, messages.NewProductError(
				messages.ErrorMaterialReadForbidden,
				"joiner admission read window expired before replacement step 1",
				nil,
			)
		}
		if !targetFound || (!target.in && !target.revoked()) {
			return dto.ClusterReplacementResponse{}, replacementRefused(ReasonTargetNotMember, targetKey)
		}
		if target.in && target.member.Role == "voter" && !Answers(ctx, s.node, target.member) {
			if ops == nil {
				return dto.ClusterReplacementResponse{}, unavailable(errors.New("membership change does not support demoting an unresponsive voter"))
			}
			if err := ops.DemoteUnresponsiveVoter(ctx, target.member.ID); err != nil {
				return dto.ClusterReplacementResponse{}, s.mapRemovalError(ctx, err, without(st.members, target.member.ID))
			}
		}
		resp := dto.ClusterReplacementResponse{
			Stage:                  ReplacementStageReadyToJoin,
			ReplacesKeyFingerprint: targetKey,
			Completed:              false,
		}
		if target.in {
			resp.TargetMemberID = strconv.FormatUint(target.member.ID, 10)
		}
		return resp, nil
	}

	// Step 2: J is in Raft and trust roots are ready.
	// Serialize concurrent active replacements by joiner admitted_at (earliest first).
	for _, other := range st.admissions {
		if other.KeyFingerprint == callerKey || other.RevokedAt != nil || other.ReplacesKeyFingerprint == "" {
			continue
		}
		otherTarget, ok := st.locate(other.ReplacesKeyFingerprint)
		if !ok || otherTarget.revoked() {
			continue
		}
		otherLoc, ok := st.locate(other.KeyFingerprint)
		if !ok || !otherLoc.in {
			continue
		}
		if other.AdmittedAt.Before(caller.AdmittedAt) || (other.AdmittedAt.Equal(caller.AdmittedAt) && other.KeyFingerprint < caller.KeyFingerprint) {
			return dto.ClusterReplacementResponse{}, messages.NewProductError(
				messages.ErrorClusterReplacementInProgress,
				"another replacement is already in progress",
				map[string]any{"replaces_key_fingerprint": other.ReplacesKeyFingerprint},
			)
		}
	}

	if !targetFound {
		return dto.ClusterReplacementResponse{}, replacementRefused(ReasonTargetNotMember, targetKey)
	}
	// If L is the current leader, transfer leadership to another answering
	// voter (not J) and return CLUSTER_NOT_LEADER so J retries on the new leader.
	if target.in {
		if leader, err := s.node.Leader(ctx); err == nil && leader.ID == target.member.ID {
			if ops == nil {
				return dto.ClusterReplacementResponse{}, unavailable(errors.New("membership change does not support leader transfer"))
			}
			newLeader, transferred, err := ops.TransferLeadershipAway(ctx, target.member.ID, ownID)
			if err != nil {
				return dto.ClusterReplacementResponse{}, s.mapRemovalError(ctx, err, without(st.members, target.member.ID))
			}
			if transferred {
				return dto.ClusterReplacementResponse{}, messages.NewProductError(
					messages.ErrorClusterNotLeader,
					"target member handed leadership over; retry replacement on the new leader",
					map[string]any{"leader_address": newLeader.Address},
				)
			}
		}
	}

	var changed error
	switch {
	case !target.in && !target.revoked():
		// L already left Raft; only revocation remains.
		changed = s.remove(ctx, 0, targetKey, false)
	case target.in && target.member.Role != "voter" && jMember.Role == "voter":
		// L was already demoted and J is already a voter; only removal + revocation remain.
		changed = s.remove(ctx, target.member.ID, targetKey, false)
	case target.in && target.member.Role != "voter":
		// L was already demoted in Step 1 while J is still spare: promote J to
		// voter first (ADR 0137 decision 22), then remove and revoke L.
		if ops == nil {
			return dto.ClusterReplacementResponse{}, unavailable(errors.New("membership change does not support promoting a spare to voter"))
		}
		if err := ops.PromoteSpareToVoter(ctx, ownID); err != nil {
			return dto.ClusterReplacementResponse{}, s.mapRemovalError(ctx, err, without(st.members, target.member.ID))
		}
		changed = s.remove(ctx, target.member.ID, targetKey, false)
	default:
		changed = s.replace(ctx, target.member.ID, ownID, targetKey, false)
	}
	if changed != nil {
		return dto.ClusterReplacementResponse{}, s.mapRemovalError(ctx, changed, without(st.members, target.memberID()))
	}
	resp := dto.ClusterReplacementResponse{
		Stage:                  ReplacementStageCompleted,
		ReplacesKeyFingerprint: targetKey,
		Completed:              true,
	}
	if target.in {
		resp.TargetMemberID = strconv.FormatUint(target.member.ID, 10)
	}
	return resp, nil
}
