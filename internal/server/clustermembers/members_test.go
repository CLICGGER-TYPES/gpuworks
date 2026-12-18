package clustermembers

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/cluster"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/rpccontext"
)

// fakeCluster is the database and the admissions as the routes see them.
// Its membership change keeps the order the server's MembershipChange
// keeps (leave the database, then revoke; the replacement votes before the
// old member leaves) and fails where it is told to.
type fakeCluster struct {
	self       uint64
	members    []cluster.Member
	leader     uint64
	silent     map[string]bool
	admissions []Admission
	membersErr error
	removeErr  error // the database's removal
	revokeErr  error
	refuse     error // the removal rules' refusal
	calls      []string
	// undelivered are the members whose transport does not confirm a
	// revocation; deliverErr means none could be asked.
	undelivered []uint64
	deliverErr  error
	delivered   int
	// marked is, at each call of the membership change, how many sends
	// the request's write ledger held.
	marked []int64
}

func key(n int) string { return strings.Repeat(string(rune('a'+n)), 64) }

func (f *fakeCluster) Self() uint64 { return f.self }

func (f *fakeCluster) Members(context.Context) ([]cluster.Member, error) {
	if f.membersErr != nil {
		return nil, f.membersErr
	}
	return slices.Clone(f.members), nil
}

func (f *fakeCluster) Leader(context.Context) (cluster.Member, error) {
	for _, m := range f.members {
		if m.ID == f.leader {
			return m, nil
		}
	}
	return cluster.Member{}, errors.New("database has no leader")
}

func (f *fakeCluster) Answers(ctx context.Context, address string) error {
	if _, ok := ctx.Deadline(); !ok {
		return errors.New("an answer is asked for without a bound")
	}
	if f.silent[address] {
		return context.DeadlineExceeded
	}
	return nil
}

func (f *fakeCluster) list(context.Context) ([]Admission, error) {
	return slices.Clone(f.admissions), nil
}

func (f *fakeCluster) has(id uint64) bool {
	return slices.ContainsFunc(f.members, func(m cluster.Member) bool { return m.ID == id })
}

func (f *fakeCluster) Remove(ctx context.Context, id uint64, key string, _ bool) error {
	f.marked = append(f.marked, rpccontext.LedgerFrom(ctx).Marks(rpccontext.CallSend))
	return f.remove(id, key)
}

func (f *fakeCluster) remove(id uint64, key string) error {
	if f.has(id) {
		if f.refuse != nil {
			return f.refuse
		}
		f.calls = append(f.calls, "remove")
		if f.removeErr != nil {
			return f.removeErr
		}
		f.members = slices.DeleteFunc(f.members, func(m cluster.Member) bool { return m.ID == id })
	}
	if key == "" {
		return nil
	}
	f.calls = append(f.calls, "revoke")
	if f.revokeErr != nil {
		return f.revokeErr
	}
	for i := range f.admissions {
		if f.admissions[i].KeyFingerprint == key && f.admissions[i].RevokedAt == nil {
			now := time.Now()
			f.admissions[i].RevokedAt = &now
		}
	}
	return nil
}

func (f *fakeCluster) Replace(ctx context.Context, oldID, newID uint64, oldKey string, _ bool) error {
	f.marked = append(f.marked, rpccontext.LedgerFrom(ctx).Marks(rpccontext.CallSend))
	if f.has(oldID) {
		if f.refuse != nil {
			return f.refuse
		}
		for i := range f.members {
			if f.members[i].ID == newID && f.members[i].Role != "voter" {
				f.calls = append(f.calls, "promote")
				f.members[i].Role = "voter"
			}
		}
	}
	return f.remove(oldID, oldKey)
}

// threeAndASpare is members 1-3 voting and 4 a spare, each admitted with
// key(n) at its address; member 1 serves the requests and leads.
func threeAndASpare() *fakeCluster {
	f := &fakeCluster{self: 1, leader: 1, silent: map[string]bool{}}
	for n, role := range []string{"voter", "voter", "voter", "spare"} {
		address := "10.0.0." + string(rune('1'+n)) + ":9001"
		f.members = append(f.members, cluster.Member{ID: uint64(n + 1), Address: address, Role: role})
		f.admissions = append(f.admissions, Admission{KeyFingerprint: key(n + 1), Address: address})
	}
	return f
}

func (f *fakeCluster) deliver(ctx context.Context) ([]uint64, error) {
	if deadline, ok := ctx.Deadline(); !ok || time.Until(deadline) > DeliveryBound {
		return nil, errors.New("a delivery is asked for without its bound")
	}
	f.delivered++
	return slices.Clone(f.undelivered), f.deliverErr
}

func (f *fakeCluster) service() *Service { return New("cluster", f, f.list, f, f.deliver) }

func codeOf(t *testing.T, err error) (string, map[string]any) {
	t.Helper()
	var product *messages.ProductError
	if !errors.As(err, &product) {
		t.Fatalf("error %v carries no product code", err)
	}
	return product.Code(), product.Params()
}

func TestTheMemberListTellsEachMembersRoleAnswerAndAdmission(t *testing.T) {
	f := threeAndASpare()
	f.silent["10.0.0.3:9001"] = true
	revokedAt := time.Now()
	f.admissions[3].RevokedAt = &revokedAt
	f.members = append(f.members, cluster.Member{ID: 5, Address: "10.0.0.5:9001", Role: "spare"})
	got, err := f.service().Members(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if got.ClusterID != "cluster" || got.Leader != "1" || got.Voters != 3 || got.AnsweringVoters != 2 || len(got.Members) != 5 {
		t.Fatalf("list = %+v", got)
	}
	want := []dto.ClusterMember{
		{ID: "1", Address: "10.0.0.1:9001", Role: "voter", Answers: true, KeyFingerprint: key(1), Admission: AdmissionActive},
		{ID: "2", Address: "10.0.0.2:9001", Role: "voter", Answers: true, KeyFingerprint: key(2), Admission: AdmissionActive},
		{ID: "3", Address: "10.0.0.3:9001", Role: "voter", Answers: false, KeyFingerprint: key(3), Admission: AdmissionActive},
		{ID: "4", Address: "10.0.0.4:9001", Role: "spare", Answers: true, KeyFingerprint: key(4), Admission: AdmissionRevoked},
		{ID: "5", Address: "10.0.0.5:9001", Role: "spare", Answers: true, KeyFingerprint: "", Admission: AdmissionNone},
	}
	if !slices.Equal(got.Members, want) {
		t.Fatalf("members = %+v\nwant %+v", got.Members, want)
	}

	f.membersErr = errors.New("database has no leader")
	if _, err := f.service().Members(t.Context()); err == nil {
		t.Fatal("an unreadable membership listed")
	} else if code, _ := codeOf(t, err); code != messages.ErrorClusterMembershipUnavailable {
		t.Fatalf("unreadable membership: %s", code)
	}
}

// A removal leaves the database before its admission is revoked, reports
// the steps it took, and a second identical request finds both taken.
func TestARemovalReportsItsStepsAndRunsAgainWithoutAny(t *testing.T) {
	f := threeAndASpare()
	svc := f.service()
	got, err := svc.Remove(t.Context(), dto.ClusterMemberRemoveRequest{KeyFingerprint: key(4)})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(got.Steps, []string{StepLeftMembership, StepAdmissionRevoked}) || !slices.Equal(f.calls, []string{"remove", "revoke"}) || len(got.Members.Members) != 3 {
		t.Fatalf("removal: steps %v, calls %v, members %+v", got.Steps, f.calls, got.Members.Members)
	}
	if got.RevocationUndelivered == nil || len(got.RevocationUndelivered) != 0 || f.delivered != 1 {
		t.Fatalf("removal delivered: %#v after %d confirmations", got.RevocationUndelivered, f.delivered)
	}
	f.calls = nil
	again, err := svc.Remove(t.Context(), dto.ClusterMemberRemoveRequest{KeyFingerprint: key(4)})
	if err != nil || again.Steps == nil || len(again.Steps) != 0 || len(f.calls) != 0 || f.delivered != 2 {
		t.Fatalf("second removal: %v, steps %#v, calls %v, confirmations %d", err, again.Steps, f.calls, f.delivered)
	}
}

// GWKS-1009: a removal answers only after the running members confirmed
// that their transport refuses the removed key, or names those that did
// not; it never counts a member as confirmed without its answer, and a
// refused removal asks nobody.
func TestARemovalNamesTheMembersThatDidNotConfirmItsRevocation(t *testing.T) {
	f := threeAndASpare()
	f.undelivered = []uint64{3, 2, 3}
	got, err := f.service().Remove(t.Context(), dto.ClusterMemberRemoveRequest{KeyFingerprint: key(4)})
	if err != nil || !slices.Equal(got.RevocationUndelivered, []string{"2", "3"}) {
		t.Fatalf("partly delivered removal: %v, undelivered %v", err, got.RevocationUndelivered)
	}
	// Nobody could be asked: every member is named.
	f.undelivered, f.deliverErr = nil, errors.New("this member's certificate cannot be read")
	got, err = f.service().Remove(t.Context(), dto.ClusterMemberRemoveRequest{KeyFingerprint: key(4)})
	if err != nil || !slices.Equal(got.RevocationUndelivered, []string{"1", "2", "3"}) {
		t.Fatalf("unconfirmed removal: %v, undelivered %v", err, got.RevocationUndelivered)
	}
	// Without a way to ask, likewise.
	got, err = New("cluster", f, f.list, f, nil).Remove(t.Context(), dto.ClusterMemberRemoveRequest{KeyFingerprint: key(4)})
	if err != nil || !slices.Equal(got.RevocationUndelivered, []string{"1", "2", "3"}) {
		t.Fatalf("removal without a delivery: %v, undelivered %v", err, got.RevocationUndelivered)
	}
	// A refused removal revokes nothing and asks nobody.
	refused := threeAndASpare()
	refused.refuse = ErrRemovalLeavesTooFewMembers
	if _, err := refused.service().Remove(t.Context(), dto.ClusterMemberRemoveRequest{KeyFingerprint: key(3)}); err == nil || refused.delivered != 0 {
		t.Fatalf("refused removal: %v after %d confirmations", err, refused.delivered)
	}
}

// A removal cut off between the two steps answers that the revocation is
// pending, and the same request then revokes only.
func TestARemovalThatLeftButDidNotRevokeIsPendingAndFinishesOnTheNextRun(t *testing.T) {
	f := threeAndASpare()
	f.revokeErr = errors.New("revocation write failed")
	_, err := f.service().Remove(t.Context(), dto.ClusterMemberRemoveRequest{KeyFingerprint: key(4)})
	if code, params := codeOf(t, err); code != messages.ErrorClusterMemberRevocationPending || params["key_fingerprint"] != key(4) {
		t.Fatalf("interrupted removal: %s %v", code, params)
	}
	f.revokeErr, f.calls = nil, nil
	got, err := f.service().Remove(t.Context(), dto.ClusterMemberRemoveRequest{KeyFingerprint: key(4)})
	if err != nil || !slices.Equal(got.Steps, []string{StepAdmissionRevoked}) || !slices.Equal(f.calls, []string{"revoke"}) {
		t.Fatalf("rerun: %v, steps %v, calls %v", err, got.Steps, f.calls)
	}
}

func TestRemovalRefusalsCarryTheirCodes(t *testing.T) {
	for _, tc := range []struct {
		name   string
		key    string
		setup  func(*fakeCluster)
		code   string
		params map[string]any
	}{
		{name: "unknown key", key: key(9), code: messages.ErrorClusterMemberNotFound, params: map[string]any{"key_fingerprint": key(9)}},
		{name: "the serving member", key: key(1), code: messages.ErrorClusterMemberRemovalSelf},
		{name: "quorum", key: key(2), setup: func(f *fakeCluster) {
			f.silent["10.0.0.3:9001"] = true
			f.refuse = ErrRemovalBreaksQuorum
		}, code: messages.ErrorClusterMemberRemovalBreaksQuorum, params: map[string]any{"voters": 2, "answering_voters": 1}},
		{name: "too few", key: key(4), setup: func(f *fakeCluster) {
			f.refuse = ErrRemovalLeavesTooFewMembers
		}, code: messages.ErrorClusterMemberRemovalTooFewMembers, params: map[string]any{"members_after": 3}},
		{name: "database refuses", key: key(4), setup: func(f *fakeCluster) {
			f.removeErr = errors.New("a configuration change is already in progress")
		}, code: messages.ErrorClusterMembershipUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := threeAndASpare()
			if tc.setup != nil {
				tc.setup(f)
			}
			_, err := f.service().Remove(t.Context(), dto.ClusterMemberRemoveRequest{KeyFingerprint: tc.key})
			code, params := codeOf(t, err)
			if code != tc.code || len(params) != len(tc.params) {
				t.Fatalf("code %s params %v, want %s %v", code, params, tc.code, tc.params)
			}
			for k, v := range tc.params {
				if params[k] != v {
					t.Fatalf("param %s = %v, want %v", k, params[k], v)
				}
			}
			if slices.Contains(f.calls, "revoke") {
				t.Fatalf("a refused removal revoked: %v", f.calls)
			}
		})
	}
}

// A member whose admission was revoked while it stayed in the database is
// still found by its key and removed; a later member at the same address,
// admitted with another key, is not it.
func TestARevokedMemberIsFoundByItsKeyAndNotByItsAddress(t *testing.T) {
	f := threeAndASpare()
	revokedAt := time.Now()
	f.admissions[3].RevokedAt = &revokedAt
	got, err := f.service().Remove(t.Context(), dto.ClusterMemberRemoveRequest{KeyFingerprint: key(4)})
	if err != nil || !slices.Equal(got.Steps, []string{StepLeftMembership}) || f.has(4) {
		t.Fatalf("revoked member still in the database: %v, steps %v", err, got.Steps)
	}

	// A new member joins at the old address with its own key.
	f.members = append(f.members, cluster.Member{ID: 6, Address: "10.0.0.4:9001", Role: "spare"})
	f.admissions = append(f.admissions, Admission{KeyFingerprint: key(6), Address: "10.0.0.4:9001"})
	f.calls = nil
	got, err = f.service().Remove(t.Context(), dto.ClusterMemberRemoveRequest{KeyFingerprint: key(4)})
	if err != nil || len(got.Steps) != 0 || len(f.calls) != 0 || !f.has(6) {
		t.Fatalf("a stale removal touched the member now at the address: %v, steps %v, calls %v", err, got.Steps, f.calls)
	}
}

func TestAReplacementPromotesTheJoinedMemberBeforeTheOldOneLeaves(t *testing.T) {
	f := threeAndASpare()
	got, err := f.service().Replace(t.Context(), dto.ClusterMemberReplaceRequest{KeyFingerprint: key(3), ReplacementKeyFingerprint: key(4)})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(got.Steps, []string{StepReplacementPromoted, StepLeftMembership, StepAdmissionRevoked}) || !slices.Equal(f.calls, []string{"promote", "remove", "revoke"}) {
		t.Fatalf("replacement: steps %v, calls %v", got.Steps, f.calls)
	}
	if got.Members.Voters != 3 || len(got.Members.Members) != 3 {
		t.Fatalf("after the replacement: %+v", got.Members)
	}
	f.calls = nil
	again, err := f.service().Replace(t.Context(), dto.ClusterMemberReplaceRequest{KeyFingerprint: key(3), ReplacementKeyFingerprint: key(4)})
	if err != nil || len(again.Steps) != 0 || len(f.calls) != 0 {
		t.Fatalf("second replacement: %v, steps %v, calls %v", err, again.Steps, f.calls)
	}
}

func TestReplacementRefusals(t *testing.T) {
	for _, tc := range []struct {
		name, old, successor string
		setup                func(*fakeCluster)
		code, reason         string
	}{
		{name: "same member", old: key(2), successor: key(2), code: messages.ErrorClusterMemberReplacementRefused, reason: ReasonSameMember},
		{name: "unknown successor", old: key(2), successor: key(9), code: messages.ErrorClusterMemberNotFound},
		{name: "successor has not joined", old: key(2), successor: key(5), setup: func(f *fakeCluster) {
			f.admissions = append(f.admissions, Admission{KeyFingerprint: key(5), Address: "10.0.0.5:9001"})
		}, code: messages.ErrorClusterMemberReplacementRefused, reason: ReasonReplacementNotJoined},
		{name: "neither member votes", old: key(4), successor: key(5), setup: func(f *fakeCluster) {
			f.members = append(f.members, cluster.Member{ID: 5, Address: "10.0.0.5:9001", Role: "spare"})
			f.admissions = append(f.admissions, Admission{KeyFingerprint: key(5), Address: "10.0.0.5:9001"})
		}, code: messages.ErrorClusterMemberReplacementRefused, reason: ReasonNotAVoter},
		{name: "the serving member", old: key(1), successor: key(4), code: messages.ErrorClusterMemberRemovalSelf},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := threeAndASpare()
			if tc.setup != nil {
				tc.setup(f)
			}
			_, err := f.service().Replace(t.Context(), dto.ClusterMemberReplaceRequest{KeyFingerprint: tc.old, ReplacementKeyFingerprint: tc.successor})
			code, params := codeOf(t, err)
			if code != tc.code || (tc.reason != "" && params["reason"] != tc.reason) || len(f.calls) != 0 {
				t.Fatalf("code %s params %v calls %v, want %s %s", code, params, f.calls, tc.code, tc.reason)
			}
		})
	}
}

// A voter that stopped answering is replaced by the leader itself once a
// spare joins: the spare is promoted and the old voter demoted. The
// replacement then only removes the old member and revokes it.
func TestAReplacementOfAMemberTheLeaderAlreadyDemotedOnlyRemovesIt(t *testing.T) {
	f := threeAndASpare()
	f.members[2].Role, f.members[3].Role = "spare", "voter"
	f.silent["10.0.0.3:9001"] = true
	got, err := f.service().Replace(t.Context(), dto.ClusterMemberReplaceRequest{KeyFingerprint: key(3), ReplacementKeyFingerprint: key(4)})
	if err != nil || !slices.Equal(got.Steps, []string{StepLeftMembership, StepAdmissionRevoked}) || !slices.Equal(f.calls, []string{"remove", "revoke"}) {
		t.Fatalf("replacement of a demoted member: %v, steps %v, calls %v", err, got.Steps, f.calls)
	}
}

// GWKS-1009: a member counts as confirmed only once it answers with the
// revision read after the revocation, or a later one; errors and older
// revisions are asked again until the bound ends, and the members are
// asked side by side.
func TestARevocationIsConfirmedOnlyByARevisionThatIncludesIt(t *testing.T) {
	answers := map[uint64][]struct {
		revision uint64
		err      error
	}{
		1: {{0, errors.New("connection refused")}, {6, nil}, {0, errors.New("runtime transport has not applied the current authorization snapshot")}, {7, nil}},
		2: {{8, nil}},
		3: {{6, nil}},
	}
	var mu sync.Mutex
	asked := map[uint64]int{}
	ask := func(_ context.Context, id uint64) (uint64, error) {
		mu.Lock()
		defer mu.Unlock()
		list := answers[id]
		answer := list[min(asked[id], len(list)-1)]
		asked[id]++
		return answer.revision, answer.err
	}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	begun := time.Now()
	undelivered := ConfirmEach(ctx, 7, []uint64{1, 2, 3}, ask)
	if !slices.Equal(undelivered, []uint64{3}) || asked[1] != 4 || asked[2] != 1 {
		t.Fatalf("undelivered %v after %v answers", undelivered, asked)
	}
	// The member that never confirms holds the answer only until the
	// bound, and the others were not waited for one after the other.
	if waited := time.Since(begun); waited > 3*time.Second+time.Second {
		t.Fatalf("an unconfirmed member held the answer for %s", waited)
	}
	if len(ConfirmEach(ctx, 7, nil, ask)) != 0 {
		t.Fatal("no members, yet some are undelivered")
	}
}

// The membership change is marked on the request's write ledger right
// before it is sent, once per change, so a failure after it is not answered
// as a refusal that says nothing ran; the reads before it, a request refused
// before it and a request that finds its steps taken send nothing and mark
// nothing (ADR 0147 decision 3 B).
func TestTheMembershipChangeIsMarkedBeforeItIsSent(t *testing.T) {
	for _, tc := range []struct {
		name    string
		setup   func(*fakeCluster)
		replace bool
		key     string
		calls   int
		marks   int64
	}{
		{name: "a removal", key: key(4), calls: 1, marks: 1},
		{name: "a replacement", replace: true, key: key(3), calls: 1, marks: 1},
		{name: "a removal whose change fails", setup: func(f *fakeCluster) { f.removeErr = errors.New("leadership lost") }, key: key(4), calls: 1, marks: 1},
		{name: "a removal whose read fails", setup: func(f *fakeCluster) { f.membersErr = errors.New("connection refused") }, key: key(4)},
		{name: "a removal of an unknown key", key: key(9)},
		{name: "a removal of the serving member", key: key(1)},
		{name: "a removal already done", setup: func(f *fakeCluster) {
			f.members = f.members[:3]
			now := time.Now()
			f.admissions[3].RevokedAt = &now
		}, key: key(4)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := threeAndASpare()
			if tc.setup != nil {
				tc.setup(f)
			}
			var observed atomic.Int64
			stop := rpccontext.ObserveLedgers(rpccontext.LedgerObserver{Sent: func(_ context.Context, s rpccontext.Send) {
				if s == rpccontext.CallSend {
					observed.Add(1)
				}
			}})
			defer stop()
			ctx, ledger, end := rpccontext.OpenLedger(t.Context())
			defer end()
			if tc.replace {
				_, _ = f.service().Replace(ctx, dto.ClusterMemberReplaceRequest{KeyFingerprint: tc.key, ReplacementKeyFingerprint: key(4)})
			} else {
				_, _ = f.service().Remove(ctx, dto.ClusterMemberRemoveRequest{KeyFingerprint: tc.key})
			}
			if len(f.marked) != tc.calls {
				t.Fatalf("the change was called %d times, want %d", len(f.marked), tc.calls)
			}
			for i, before := range f.marked {
				if before != int64(i+1) {
					t.Fatalf("change %d sent with %d marks on the ledger: it is marked before it is sent", i+1, before)
				}
			}
			if got := ledger.Marks(rpccontext.CallSend); got != tc.marks {
				t.Fatalf("the ledger holds %d call marks, want %d: a membership change is a call to the database membership, not a COMMIT", got, tc.marks)
			}
			if got := observed.Load(); got != tc.marks {
				t.Fatalf("a counting observer saw %d calls sent, want %d", got, tc.marks)
			}
		})
	}
}
