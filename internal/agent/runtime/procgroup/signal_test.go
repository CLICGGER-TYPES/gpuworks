package procgroup

import (
	"context"
	"errors"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// signalWorld is a fake of what a signaller touches: the refusals kill(2)
// gives, the processes' owners, and the signals sent as another uid.
type signalWorld struct {
	mu        sync.Mutex
	killErr   error // what the agent's own kill(2) answers
	uids      []int
	sawMember bool
	ownersErr error
	asErr     map[int]error // killAs answer per uid
	self      int

	kills  []syscall.Signal
	asUIDs []int
	asSigs []syscall.Signal
}

func (w *signalWorld) signaller() signaller {
	return signaller{
		kill: func(target int, sig syscall.Signal) error {
			w.mu.Lock()
			defer w.mu.Unlock()
			w.kills = append(w.kills, sig)
			return w.killErr
		},
		owners: func(int) ([]int, bool, error) { return w.uids, w.sawMember, w.ownersErr },
		killAs: func(uid, target int, sig syscall.Signal) error {
			w.mu.Lock()
			defer w.mu.Unlock()
			w.asUIDs = append(w.asUIDs, uid)
			w.asSigs = append(w.asSigs, sig)
			return w.asErr[uid]
		},
		euid: func() int { return w.self },
	}
}

// The reported failure: root without CAP_KILL is refused by kill(2) for a
// workload of the unprivileged run user, and the signal is delivered as that
// user instead.
func TestSendRetriesAsTheOwnerWhenTheAgentIsRefused(t *testing.T) {
	w := &signalWorld{killErr: syscall.EPERM, uids: []int{1000}, sawMember: true, self: 0}
	if err := w.signaller().send(-4242, syscall.SIGTERM); err != nil {
		t.Fatalf("send: %v", err)
	}
	if len(w.asUIDs) != 1 || w.asUIDs[0] != 1000 || w.asSigs[0] != syscall.SIGTERM {
		t.Fatalf("signals sent as another uid = %v %v, want SIGTERM as 1000", w.asUIDs, w.asSigs)
	}
}

func TestSendDoesNotEscalateWhenTheAgentIsNotRefused(t *testing.T) {
	w := &signalWorld{uids: []int{1000}, sawMember: true}
	if err := w.signaller().send(-4242, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	if len(w.asUIDs) != 0 {
		t.Fatalf("escalated without a refusal: %v", w.asUIDs)
	}
}

// A group that is already gone is a stopped group, whether the agent or its
// owner's identity was the one to find out.
func TestSendTreatsAGoneTargetAsSuccess(t *testing.T) {
	gone := &signalWorld{killErr: syscall.ESRCH}
	if err := gone.signaller().send(-4242, syscall.SIGTERM); err != nil {
		t.Fatalf("already gone: %v", err)
	}
	raced := &signalWorld{killErr: syscall.EPERM, uids: []int{1000}, sawMember: true, asErr: map[int]error{1000: syscall.ESRCH}}
	if err := raced.signaller().send(-4242, syscall.SIGTERM); err != nil {
		t.Fatalf("gone while signalled as its owner: %v", err)
	}
	vanished := &signalWorld{killErr: syscall.EPERM}
	if err := vanished.signaller().send(-4242, syscall.SIGTERM); !errors.Is(err, syscall.EPERM) {
		t.Fatalf("a refusal for a group with no visible member must stay a refusal, got %v", err)
	}
}

func TestSendLeavesExitedMembersAloneEvenThoughKillRefuses(t *testing.T) {
	w := &signalWorld{killErr: syscall.EPERM, sawMember: true, uids: nil}
	if err := w.signaller().send(-4242, syscall.SIGTERM); err != nil {
		t.Fatalf("a group of only exited processes needs no signal: %v", err)
	}
	if len(w.asUIDs) != 0 {
		t.Fatalf("signalled exited processes: %v", w.asUIDs)
	}
}

// A refusal for a target the agent itself owns has nobody to escalate to; it
// is returned after one attempt, not retried.
func TestSendDoesNotLoopOnARefusalForItsOwnUID(t *testing.T) {
	w := &signalWorld{killErr: syscall.EPERM, uids: []int{1000}, sawMember: true, self: 1000}
	err := w.signaller().send(-4242, syscall.SIGTERM)
	if !errors.Is(err, syscall.EPERM) {
		t.Fatalf("err = %v, want EPERM", err)
	}
	if len(w.kills) != 1 || len(w.asUIDs) != 0 {
		t.Fatalf("kills=%d as-uid=%v, want one plain attempt and no escalation", len(w.kills), w.asUIDs)
	}
}

func TestSendSignalsAsEveryForeignOwnerAndNeverAsItself(t *testing.T) {
	w := &signalWorld{killErr: syscall.EPERM, uids: []int{0, 1000, 2000}, sawMember: true, self: 0}
	if err := w.signaller().send(-4242, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	if len(w.asUIDs) != 2 || w.asUIDs[0] != 1000 || w.asUIDs[1] != 2000 {
		t.Fatalf("signalled as %v, want [1000 2000]", w.asUIDs)
	}
}

func TestSendNamesTheFailureOfTheOwnerSignal(t *testing.T) {
	w := &signalWorld{killErr: syscall.EPERM, uids: []int{1000}, sawMember: true, asErr: map[int]error{1000: errors.New("switch to uid 1000: operation not permitted")}}
	err := w.signaller().send(-4242, syscall.SIGTERM)
	if err == nil {
		t.Fatal("a failed owner signal reported success")
	}
	for _, want := range []string{"operation not permitted", "owner uid 1000", "switch to uid 1000"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q lacks %q", err, want)
		}
	}
	if !errors.Is(err, syscall.EPERM) {
		t.Errorf("error %q does not wrap the original refusal", err)
	}
}

func TestSendKeepsTheRefusalWhenTheOwnerCannotBeRead(t *testing.T) {
	w := &signalWorld{killErr: syscall.EPERM, ownersErr: errors.New("procfs is unreadable")}
	err := w.signaller().send(-4242, syscall.SIGTERM)
	if !errors.Is(err, syscall.EPERM) || !strings.Contains(err.Error(), "procfs is unreadable") {
		t.Fatalf("err = %v", err)
	}
	if len(w.asUIDs) != 0 {
		t.Fatalf("signalled as %v without knowing the owner", w.asUIDs)
	}
}

func TestSendDoesNotMaskOtherKillErrors(t *testing.T) {
	w := &signalWorld{killErr: syscall.EINVAL, uids: []int{1000}, sawMember: true}
	if err := w.signaller().send(-4242, syscall.SIGTERM); !errors.Is(err, syscall.EINVAL) || len(w.asUIDs) != 0 {
		t.Fatalf("err=%v as-uid=%v", err, w.asUIDs)
	}
}

// The drain, end to end over the fake: SIGTERM is refused, delivered as the
// owner, the group disappears; the escalation is unchanged when it does not.
func TestDrainDeliversBothSignalsAsTheOwner(t *testing.T) {
	w := &signalWorld{killErr: syscall.EPERM, uids: []int{1000}, sawMember: true}
	gone := false
	sig := w.signaller()
	send := func(s syscall.Signal) error {
		err := sig.send(-4242, s)
		if err == nil && s == syscall.SIGKILL {
			gone = true
		}
		return err
	}
	err := drain(context.Background(), drainTarget{
		send:    send,
		what:    "process group of x",
		present: func() bool { return !gone },
		working: func() bool { return true },
	}, 60*time.Millisecond, time.Second)
	if err != nil {
		t.Fatalf("drain: %v", err)
	}
	if len(w.asSigs) != 2 || w.asSigs[0] != syscall.SIGTERM || w.asSigs[1] != syscall.SIGKILL {
		t.Fatalf("signals sent as the owner = %v, want SIGTERM then SIGKILL", w.asSigs)
	}
}

func TestDrainReportsAnOwnerSignalThatFailed(t *testing.T) {
	w := &signalWorld{killErr: syscall.EPERM, uids: []int{1000}, sawMember: true, asErr: map[int]error{1000: errors.New("switch to uid 1000: operation not permitted")}}
	err := drain(context.Background(), drainTarget{
		send:    func(s syscall.Signal) error { return w.signaller().send(-4242, s) },
		what:    "process group of gpuworks-x",
		present: func() bool { return true },
		working: func() bool { return true },
	}, time.Second, time.Second)
	if err == nil || !strings.Contains(err.Error(), "stop process group of gpuworks-x") || !strings.Contains(err.Error(), "owner uid 1000") {
		t.Fatalf("err = %v", err)
	}
	if errors.Is(err, ErrNotDrained) {
		t.Fatal("a refused signal is not a stop that left processes running")
	}
}
