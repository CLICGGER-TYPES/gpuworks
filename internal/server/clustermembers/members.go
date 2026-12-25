// Package clustermembers lists the control-plane cluster's members and
// removes or replaces one of them, for the management routes on a member's
// enrollment listener (docs/adr/0137 decision 6). It names a member by its
// key, finds where that member is in the database membership, and asks the
// server's one membership change to take the steps; it never changes the
// membership, a role or an admission itself. Every call reads the
// membership and the admissions first, so a call that finds its steps
// already taken answers with none, and a client that lost an answer sends
// the same request again.
package clustermembers

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"strconv"
	"sync"
	"time"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/cluster"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/rpccontext"
)

// The steps a removal or a replacement reports, in the order they are
// taken.
const (
	StepReplacementPromoted = "replacement_promoted"
	StepLeftMembership      = "left_membership"
	StepAdmissionRevoked    = "admission_revoked"
)

// The admission a member's address holds.
const (
	AdmissionActive  = "active"
	AdmissionRevoked = "revoked"
	AdmissionNone    = "none"
)

// The reasons of messages.ErrorClusterMemberReplacementRefused.
const (
	ReasonReplacementNotJoined = "replacement_not_joined"
	ReasonNotAVoter            = "not_a_voter"
	ReasonSameMember           = "same_member"
	ReasonTargetBound          = "target_bound"
	ReasonTargetNotMember      = "target_not_member"
	ReasonTargetIsJoiner       = "target_is_joiner"
	ReasonSameAddress          = "same_address"
)

// ErrRemovalBreaksQuorum means the voters that would remain and answer now
// could not commit a write, or would be a single voter. The call does not
// change membership.
var ErrRemovalBreaksQuorum = errors.New("removing this member would leave fewer than two voters that answer, or voters without a majority that answers")

// ErrRemovalLeavesTooFewMembers means fewer than three members would remain.
// A cluster of two cannot lose either member, and the database process keeps
// a single voter in a cluster under three. The call does not change membership.
var ErrRemovalLeavesTooFewMembers = errors.New("removing this member would leave fewer than three members")

// answerBound is how long a member's database node has to answer before
// it counts as not answering.
const answerBound = 2 * time.Second

// Admission is what this package reads of an admission row: the key it
// admits, the address it was admitted at, its recorded Raft MemberID, read
// window, optional one-shot replacement target, and when it was revoked.
type Admission struct {
	KeyFingerprint         string
	Address                string
	MemberID               uint64
	AdmittedAt             time.Time
	ReadWindowEndsAt       *time.Time
	ReplacesKeyFingerprint string
	RevokedAt              *time.Time
}

// Node is this member's database node (cluster.MembershipNode is one).
type Node interface {
	Self() uint64
	Members(context.Context) ([]cluster.Member, error)
	Leader(context.Context) (cluster.Member, error)
	Answers(context.Context, string) error
}

// Change is the server's one membership change (MembershipChange): it
// alone changes the membership, a role or an admission, in a fixed order.
type Change interface {
	Remove(ctx context.Context, id uint64, key string, force bool) error
	Replace(ctx context.Context, oldID, newID uint64, oldKey string, force bool) error
}

// Delivery asks every member of the database membership whether its
// transport applies the admissions as they are committed now, revocations
// included, and returns the ids of the members that did not confirm before
// ctx ended. An error means no member could be asked.
type Delivery func(ctx context.Context) (undelivered []uint64, err error)

// DeliveryBound is how long a removal waits for the running members to
// confirm its revocation. Each member refreshes its transport policy from
// the committed admissions once a second.
const DeliveryBound = 10 * time.Second

// ConfirmRetry is how often a member that has not applied the committed
// admissions yet is asked again.
const ConfirmRetry = 500 * time.Millisecond

// ConfirmEach asks each of ids, in parallel, which committed admissions
// revision its transport applies, until it answers revision or a later
// one or ctx ends, and returns the ids that did not confirm. Errors and
// older revisions are asked again; a member is never counted as confirmed
// without its answer.
func ConfirmEach(ctx context.Context, revision uint64, ids []uint64, ask func(ctx context.Context, id uint64) (uint64, error)) []uint64 {
	confirmed := make([]bool, len(ids))
	var wg sync.WaitGroup
	for i, id := range ids {
		wg.Add(1)
		go func() {
			defer wg.Done()
			confirmed[i] = confirmUntil(ctx, revision, func(ctx context.Context) (uint64, error) { return ask(ctx, id) })
		}()
	}
	wg.Wait()
	var undelivered []uint64
	for i, id := range ids {
		if !confirmed[i] {
			undelivered = append(undelivered, id)
		}
	}
	return undelivered
}

func confirmUntil(ctx context.Context, revision uint64, ask func(context.Context) (uint64, error)) bool {
	for {
		if applied, err := ask(ctx); err == nil && applied >= revision {
			return true
		}
		timer := time.NewTimer(ConfirmRetry)
		select {
		case <-ctx.Done():
			timer.Stop()
			return false
		case <-timer.C:
		}
	}
}

// Service answers the management routes.
type Service struct {
	clusterID     string
	node          Node
	admissions    func(context.Context) ([]Admission, error)
	change        Change
	deliver       Delivery
	replacementMu sync.Mutex
}

// New binds the routes to this member's node, the cluster's admissions,
// the membership change and the confirmation that the running members
// refuse a revoked key.
func New(clusterID string, node Node, admissions func(context.Context) ([]Admission, error), change Change, deliver Delivery) *Service {
	return &Service{clusterID: clusterID, node: node, admissions: admissions, change: change, deliver: deliver}
}

// Answers reports whether member's database node answers now, within the
// bound; the removal rules and the member list use the same observation.
func Answers(ctx context.Context, node Node, member cluster.Member) bool {
	ctx, cancel := context.WithTimeout(ctx, answerBound)
	defer cancel()
	return node.Answers(ctx, member.Address) == nil
}

// Members is GET /api/v1/cluster/members.
func (s *Service) Members(ctx context.Context) (dto.ClusterMembersResponse, error) {
	st, err := s.read(ctx)
	if err != nil {
		return dto.ClusterMembersResponse{}, err
	}
	return s.view(ctx, st), nil
}

func (s *Service) view(ctx context.Context, st state) dto.ClusterMembersResponse {
	members := slices.Clone(st.members)
	slices.SortFunc(members, func(a, b cluster.Member) int { return cmp.Compare(a.ID, b.ID) })
	answers := make([]bool, len(members))
	var wg sync.WaitGroup
	for i, member := range members {
		wg.Add(1)
		go func() {
			defer wg.Done()
			answers[i] = Answers(ctx, s.node, member)
		}()
	}
	wg.Wait()
	out := dto.ClusterMembersResponse{
		ClusterID:                   s.clusterID,
		Members:                     make([]dto.ClusterMember, 0, len(members)),
		AdmissionsOutsideMembership: []dto.ClusterAdmissionOutsideMembership{},
	}
	if leader, err := s.node.Leader(ctx); err == nil && leader.ID != 0 {
		out.Leader = strconv.FormatUint(leader.ID, 10)
	}
	boundKeys := make(map[string]bool, len(st.binding.Bound))
	for i, member := range members {
		keyFP, held, replaces := "", AdmissionNone, ""
		if b, ok := st.activeBoundForMember(member.ID); ok {
			keyFP, held = b.KeyFingerprint, AdmissionActive
			boundKeys[keyFP] = true
			if a, ok := st.admissionByKey(keyFP); ok {
				replaces = st.activeReplacementTarget(a)
			}
		} else if r, ok := st.revokedBoundForMember(member.ID); ok {
			keyFP, held = r.KeyFingerprint, AdmissionRevoked
		} else if !slices.ContainsFunc(st.admissions, func(a Admission) bool {
			return a.RevokedAt == nil && a.Address == memberAddress(member)
		}) {
			if rev, ok := st.latestRevokedUnwrittenAt(memberAddress(member)); ok {
				keyFP, held = rev.KeyFingerprint, AdmissionRevoked
			}
		}
		out.Members = append(out.Members, dto.ClusterMember{
			ID:                     strconv.FormatUint(member.ID, 10),
			Address:                member.Address,
			Role:                   member.Role,
			Answers:                answers[i],
			KeyFingerprint:         keyFP,
			Admission:              held,
			ReplacesKeyFingerprint: replaces,
		})
		if member.Role == "voter" {
			out.Voters++
			if answers[i] {
				out.AnsweringVoters++
			}
		}
	}
	outside := make([]Admission, 0)
	for _, a := range st.admissions {
		if a.RevokedAt != nil || boundKeys[a.KeyFingerprint] {
			continue
		}
		outside = append(outside, a)
	}
	slices.SortFunc(outside, func(a, b Admission) int {
		if c := a.AdmittedAt.Compare(b.AdmittedAt); c != 0 {
			return c
		}
		return cmp.Compare(a.KeyFingerprint, b.KeyFingerprint)
	})
	for _, a := range outside {
		out.AdmissionsOutsideMembership = append(out.AdmissionsOutsideMembership, dto.ClusterAdmissionOutsideMembership{
			KeyFingerprint:         a.KeyFingerprint,
			Address:                a.Address,
			ReplacesKeyFingerprint: st.activeReplacementTarget(a),
			ReadWindowEndsAt:       a.ReadWindowEndsAt,
		})
	}
	return out
}

// Remove is POST /api/v1/cluster/members/remove: removes either by
// key_fingerprint (leaves membership then revokes) or by member_id (only for
// unbound or revoked-admission Raft members, never revoking any admission —
// ADR 0137 decision 19).
func (s *Service) Remove(ctx context.Context, req dto.ClusterMemberRemoveRequest) (dto.ClusterMembershipChangeResponse, error) {
	if req.MemberID != "" && req.KeyFingerprint == "" {
		return s.removeByMemberID(ctx, req)
	}
	before, err := s.read(ctx)
	if err != nil {
		return dto.ClusterMembershipChangeResponse{}, err
	}
	t, ok := before.locate(req.KeyFingerprint)
	if !ok {
		return dto.ClusterMembershipChangeResponse{}, notFound(req.KeyFingerprint)
	}
	if t.in && t.member.ID == s.node.Self() {
		return dto.ClusterMembershipChangeResponse{}, removesSelf()
	}
	var changed error
	if t.in || !t.revoked() {
		changed = s.remove(ctx, t.memberID(), req.KeyFingerprint, req.Force)
	}
	return s.finish(ctx, before, changed, req.KeyFingerprint, "", without(before.members, t.memberID()))
}

// Replace is POST /api/v1/cluster/members/replace: the replacement, a
// member that has joined, votes before the member admitted with key leaves
// the membership; its admission is revoked last. When the old member has
// stopped answering, the leader may have promoted the replacement in its
// place and demoted it already; the replacement then only removes it. A
// replacement of a member that does not vote by one that does not vote
// either is refused: remove the member instead.
func (s *Service) Replace(ctx context.Context, req dto.ClusterMemberReplaceRequest) (dto.ClusterMembershipChangeResponse, error) {
	if req.KeyFingerprint == req.ReplacementKeyFingerprint {
		return dto.ClusterMembershipChangeResponse{}, replacementRefused(ReasonSameMember, req.ReplacementKeyFingerprint)
	}
	before, err := s.read(ctx)
	if err != nil {
		return dto.ClusterMembershipChangeResponse{}, err
	}
	old, ok := before.locate(req.KeyFingerprint)
	if !ok {
		return dto.ClusterMembershipChangeResponse{}, notFound(req.KeyFingerprint)
	}
	successor, ok := before.locate(req.ReplacementKeyFingerprint)
	if !ok {
		return dto.ClusterMembershipChangeResponse{}, notFound(req.ReplacementKeyFingerprint)
	}
	if !successor.in || successor.revoked() {
		return dto.ClusterMembershipChangeResponse{}, replacementRefused(ReasonReplacementNotJoined, req.ReplacementKeyFingerprint)
	}
	if old.in && old.member.ID == s.node.Self() {
		return dto.ClusterMembershipChangeResponse{}, removesSelf()
	}
	var changed error
	switch {
	case old.in && old.member.Role != "voter" && successor.member.Role == "voter":
		// The leader already promoted the replacement in place of a
		// voter that stopped answering, and demoted that voter: only the
		// removal is left.
		changed = s.remove(ctx, old.memberID(), req.KeyFingerprint, req.Force)
	case old.in && old.member.Role != "voter":
		return dto.ClusterMembershipChangeResponse{}, replacementRefused(ReasonNotAVoter, req.ReplacementKeyFingerprint)
	case old.in || !old.revoked():
		changed = s.replace(ctx, old.memberID(), successor.member.ID, req.KeyFingerprint, req.Force)
	}
	after := without(before.members, old.memberID())
	for i := range after {
		if after[i].ID == successor.member.ID {
			after[i].Role = "voter"
		}
	}
	return s.finish(ctx, before, changed, req.KeyFingerprint, req.ReplacementKeyFingerprint, after)
}

// remove and replace send the membership change, marked first on the
// request's write ledger as a call (it goes to the database membership,
// not through a COMMIT) and counted like every other send: from here the
// change may have taken effect, so a failure after it is not a refusal that
// says nothing ran (ADR 0147 decision 3 B). The reads before it send
// nothing.
func (s *Service) remove(ctx context.Context, id uint64, key string, force bool) error {
	rpccontext.Sending(ctx, rpccontext.CallSend)
	return s.change.Remove(ctx, id, key, force)
}

func (s *Service) replace(ctx context.Context, oldID, newID uint64, key string, force bool) error {
	rpccontext.Sending(ctx, rpccontext.CallSend)
	return s.change.Replace(ctx, oldID, newID, key, force)
}

func (t target) memberID() uint64 {
	if !t.in {
		return 0
	}
	return t.member.ID
}

func without(members []cluster.Member, id uint64) []cluster.Member {
	return slices.DeleteFunc(slices.Clone(members), func(m cluster.Member) bool { return m.ID == id })
}

// finish reads the membership again and reports the steps taken between
// the two reads; a change that failed is reported by where it stopped.
// remaining is the membership the refusal rules judged, for a refusal's
// parameters.
func (s *Service) finish(ctx context.Context, before state, changed error, key, successorKey string, remaining []cluster.Member) (dto.ClusterMembershipChangeResponse, error) {
	after, err := s.read(ctx)
	if err != nil {
		return dto.ClusterMembershipChangeResponse{}, errors.Join(changed, err)
	}
	was, _ := before.locate(key)
	now, _ := after.locate(key)
	if changed != nil {
		switch {
		case !now.in && !now.revoked():
			return dto.ClusterMembershipChangeResponse{}, messages.WrapProductError(messages.ErrorClusterMemberRevocationPending,
				"the member left the database membership, but its admission is not revoked yet; it will complete automatically within about 30 seconds, or sending the same request again is safe",
				map[string]any{"key_fingerprint": key}, changed)
		case errors.Is(changed, ErrRemovalBreaksQuorum):
			voters, answering := s.voters(ctx, remaining)
			return dto.ClusterMembershipChangeResponse{}, messages.WrapProductError(messages.ErrorClusterMemberRemovalBreaksQuorum, changed.Error(),
				map[string]any{"voters": voters, "answering_voters": answering}, changed)
		case errors.Is(changed, ErrRemovalLeavesTooFewMembers):
			return dto.ClusterMembershipChangeResponse{}, messages.WrapProductError(messages.ErrorClusterMemberRemovalTooFewMembers, changed.Error(),
				map[string]any{"members_after": len(remaining)}, changed)
		default:
			return dto.ClusterMembershipChangeResponse{}, unavailable(changed)
		}
	}
	steps := []string{}
	if successorKey != "" {
		previous, _ := before.locate(successorKey)
		current, _ := after.locate(successorKey)
		if previous.member.Role != "voter" && current.in && current.member.Role == "voter" {
			steps = append(steps, StepReplacementPromoted)
		}
	}
	if was.in && !now.in {
		steps = append(steps, StepLeftMembership)
	}
	if !was.revoked() && now.revoked() {
		steps = append(steps, StepAdmissionRevoked)
	}
	undelivered := []string{}
	if now.revoked() {
		undelivered = s.undelivered(ctx, after.members)
	}
	return dto.ClusterMembershipChangeResponse{Steps: steps, RevocationUndelivered: undelivered, Members: s.view(ctx, after)}, nil
}

// undelivered asks the members whether their transport refuses the revoked
// key yet, within DeliveryBound, and names those that did not confirm. A
// member is never counted as confirmed without its answer: when nobody
// could be asked, every member is named.
func (s *Service) undelivered(ctx context.Context, members []cluster.Member) []string {
	var ids []uint64
	err := errors.New("no delivery confirmation")
	if s.deliver != nil {
		bounded, cancel := context.WithTimeout(ctx, DeliveryBound)
		ids, err = s.deliver(bounded)
		cancel()
	}
	if err != nil {
		ids = ids[:0]
		for _, member := range members {
			ids = append(ids, member.ID)
		}
	}
	slices.Sort(ids)
	out := make([]string, 0, len(ids))
	for _, id := range slices.Compact(ids) {
		out = append(out, strconv.FormatUint(id, 10))
	}
	return out
}

// voters counts the voters of members and those that answer now.
func (s *Service) voters(ctx context.Context, members []cluster.Member) (voters, answering int) {
	for _, member := range members {
		if member.Role != "voter" {
			continue
		}
		voters++
		if Answers(ctx, s.node, member) {
			answering++
		}
	}
	return voters, answering
}

func notFound(key string) error {
	return messages.NewProductError(messages.ErrorClusterMemberNotFound, "no member of this cluster was admitted with this key",
		map[string]any{"key_fingerprint": key})
}

func notFoundByID(memberID string) error {
	return messages.NewProductError(messages.ErrorClusterMemberNotFound, "no member of this cluster has this member id",
		map[string]any{"member_id": memberID})
}

func removesSelf() error {
	return messages.NewProductError(messages.ErrorClusterMemberRemovalSelf,
		"the member serving this request does not remove itself; send the request to another member", nil)
}

func replacementRefused(reason, successorKey string) error {
	return messages.NewProductError(messages.ErrorClusterMemberReplacementRefused, "the replacement cannot go ahead: "+reason,
		map[string]any{"reason": reason, "replacement_key_fingerprint": successorKey})
}

func unavailable(err error) error {
	return messages.WrapProductError(messages.ErrorClusterMembershipUnavailable,
		"the cluster membership could not be read or changed now; send the same request again", nil, err)
}
