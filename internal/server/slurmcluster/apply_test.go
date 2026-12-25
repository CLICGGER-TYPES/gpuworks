package slurmcluster

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/provider"
	"gpuworks.ai/gpuworks/internal/server/slurmcluster/slurmmodel"
)

var _ ManagerNodes = (*provider.Service)(nil)

// managerFake is the fake's entry, made from a cloud account's cluster, and
// that cluster's manager node. A command reports result; during runs while
// it does.
type managerFake struct {
	*entryFake
	target provider.SlurmApplyTarget
	result provider.SlurmApplyResult
	reqs   []provider.SlurmApplyRequest
	during func(ctx context.Context, req provider.SlurmApplyRequest) error
}

var unreachedController = provider.SlurmReach{Hosts: []provider.SlurmReachHost{{Role: provider.SlurmReachController, Name: "ctl", Status: provider.SlurmReachFailed, Reason: "timeout"}}}

func newManagerFake() *managerFake {
	f := &managerFake{entryFake: newEntryFake(),
		target: provider.SlurmApplyTarget{ProviderID: fakeProviderID, ClusterID: "ehpc-1", Region: "cn-shenzhen", ExpectGPU: []string{"gpu000", "gpu001"}},
		result: provider.SlurmApplyResult{ManagerInstance: "i-mgr", Done: "ok"}}
	account := fakeProviderID
	f.entry.ProviderID, f.entry.ProviderClusterID = &account, "ehpc-1"
	return f
}

func (f *managerFake) SlurmApplyTarget(_ context.Context, providerID uint, clusterID string, listingAge time.Duration) (provider.SlurmApplyTarget, error) {
	if err := f.call(fmt.Sprintf("target %d %s %v", providerID, clusterID, listingAge)); err != nil {
		return provider.SlurmApplyTarget{}, err
	}
	return f.target, nil
}

func (f *managerFake) RunSlurmSetup(ctx context.Context, target provider.SlurmApplyTarget, req provider.SlurmApplyRequest) (provider.SlurmApplyResult, error) {
	f.reqs = append(f.reqs, req)
	if err := f.call("run on " + target.ClusterID); err != nil {
		return provider.SlurmApplyResult{}, err
	}
	if f.during != nil {
		if err := f.during(ctx, req); err != nil {
			return provider.SlurmApplyResult{}, err
		}
	}
	return f.result, nil
}

// The calls of a command, in order.
var commandCalls = []string{"by uuid", "target 3 ehpc-1 0s", "run on ehpc-1"}

// command is an apply, a check or a removal step under test.
type command struct {
	name, mode, next string
	run              func(m *Memory, ctx context.Context, f *managerFake, nodes ManagerNodes, uuid string) (Run, error)
}

func applying(name, mode string, checkOnly bool) command {
	return command{name: name, mode: mode, run: func(m *Memory, ctx context.Context, f *managerFake, nodes ManagerNodes, uuid string) (Run, error) {
		return m.Apply(ctx, f, nodes, uuid, checkOnly)
	}}
}

func removing(step, mode, next string) command {
	return command{name: step, mode: mode, next: next, run: func(m *Memory, ctx context.Context, f *managerFake, nodes ManagerNodes, uuid string) (Run, error) {
		return m.Remove(ctx, f, nodes, uuid, step)
	}}
}

var commands = []command{
	applying("apply", provider.SlurmModeSetup, false),
	applying("check", provider.SlurmModeCheck, true),
	removing(StepUninstallAgents, provider.SlurmModeUninstallAgents, StepRemoveCheck),
	removing(StepRemoveCheck, provider.SlurmModeRemoveCheck, ""),
}

func (c command) applies() bool { return c.name == "apply" || c.name == "check" }

func codesLeft(m *Memory) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.once)
}

// Each command sends its mode with a one-time URL of the entry, bounded by
// its own time, and drops the code when it ends, spent or not. Only a setup
// and its check carry the compute nodes and the server's address.
func TestCommandsRunOnTheManagerNode(t *testing.T) {
	const once = "https://gw.example:8800/slurm/setup.sh?once="
	for _, cmd := range commands {
		for _, fetches := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s fetching %v", cmd.name, fetches), func(t *testing.T) {
				f := newManagerFake()
				f.entry.ServerURL += "//"
				m, _ := atClock(t)
				f.during = func(ctx context.Context, req provider.SlurmApplyRequest) error {
					deadline, ok := ctx.Deadline()
					if left := time.Until(deadline); !ok || left <= provider.SlurmApplyTimeout || left > commandTimeout {
						t.Errorf("the command has %v (%v)", left, ok)
					}
					code, ok := strings.CutPrefix(req.SetupURL, once)
					if !ok || codesLeft(m) != 1 {
						t.Fatalf("setup URL %q, %d codes", req.SetupURL, codesLeft(m))
					}
					if fetches {
						if id, ok := m.TakeSetupCode(code); !ok || id != fakeEntryID {
							t.Errorf("the code serves entry %d, %v", id, ok)
						}
					}
					return nil
				}
				run, err := cmd.run(m, context.Background(), f, f, fakeEntryUUID)
				if err != nil {
					t.Fatal(err)
				}
				f.wantCalls(t, commandCalls...)
				if want := (Run{Entry: f.entry, Result: f.result, NextStep: cmd.next}); !reflect.DeepEqual(run, want) {
					t.Fatalf("run = %+v, want %+v", run, want)
				}
				want := provider.SlurmApplyRequest{Mode: cmd.mode, SetupURL: f.reqs[0].SetupURL}
				if cmd.applies() {
					want.ExpectGPU, want.ServerURL = f.target.ExpectGPU, f.entry.ServerURL
				}
				if !reflect.DeepEqual(f.reqs, []provider.SlurmApplyRequest{want}) {
					t.Fatalf("requests = %+v, want %+v", f.reqs, want)
				}
				if n := codesLeft(m); n != 0 {
					t.Fatalf("%d codes outlived the command", n)
				}
			})
		}
	}
}

// What a run that finished teaches the entry: a setup that it ran and what
// it found of the server's address, a check the latter alone, a removal
// neither.
func TestWhatACommandTeachesTheEntry(t *testing.T) {
	for _, cmd := range commands {
		f := newManagerFake()
		m, _ := atClock(t)
		waiting := func() string { return m.Waiting(f.entry, nil).Reason }
		run := func(reach provider.SlurmReach) {
			t.Helper()
			f.result.Reach = reach
			if _, err := cmd.run(m, context.Background(), f, f, fakeEntryUUID); err != nil {
				t.Fatal(err)
			}
		}
		found, cleared := WaitingNotApplied, WaitingNotApplied
		if cmd.applies() {
			found = WaitingServerUnreachable
		}
		if cmd.name == "apply" {
			cleared = WaitingJoining
		}
		run(unreachedController)
		if got := waiting(); got != found {
			t.Fatalf("%s that found the server unreachable: waiting %q, want %q", cmd.name, got, found)
		}
		run(provider.SlurmReach{})
		if got := waiting(); got != cleared {
			t.Fatalf("%s that found nothing wrong: waiting %q, want %q", cmd.name, got, cleared)
		}
	}
}

// wantUntaught checks that a command that did not finish left what was seen
// before it, and no code.
func wantUntaught(t *testing.T, m *Memory, f *managerFake) {
	t.Helper()
	if got := m.Waiting(f.entry, nil); got.Reason != WaitingServerUnreachable || !reflect.DeepEqual(got.Hosts, unreachedController.Hosts) || codesLeft(m) != 0 {
		t.Fatalf("waiting = %+v with %d codes", got, codesLeft(m))
	}
}

// Each call that fails ends the command there, with the Kind its error has
// to the caller and the error itself.
func TestCommandsStopAtTheCallThatFails(t *testing.T) {
	refused := &provider.SlurmApplyNotApplicableError{Reason: messages.SlurmApplyReasonNotSlurmCluster}
	for _, cmd := range commands {
		for _, tc := range []struct {
			call int
			err  error
			kind Kind
		}{
			{0, errDisk, KindInternal},
			{0, slurmmodel.ErrNotFound, KindNotFound},
			{1, errDisk, KindInternal},
			{1, refused, KindConflict},
			{2, errDisk, KindInternal},
			{2, context.DeadlineExceeded, KindInternal},
			{2, refused, KindConflict},
			{2, provider.ErrSlurmApplyManagerUnknown, KindUpstream},
			{2, &provider.SlurmApplyPermissionError{Permission: "ecs:RunCommand", Err: errDisk}, KindUpstream},
			{2, &provider.SlurmApplyFailedError{Step: messages.SlurmApplyStepRun, Output: "gone"}, KindUpstream},
		} {
			t.Run(fmt.Sprintf("%s/%s/%v", cmd.name, commandCalls[tc.call], tc.err), func(t *testing.T) {
				f := newManagerFake()
				m, _ := atClock(t)
				m.Reached(fakeEntryID, unreachedController)
				f.fail[commandCalls[tc.call]] = tc.err
				run, err := cmd.run(m, context.Background(), f, f, fakeEntryUUID)
				wantFailure(t, err, tc.kind, tc.err)
				if !reflect.DeepEqual(run, Run{}) {
					t.Fatalf("a failed command ran as %+v", run)
				}
				f.wantCalls(t, commandCalls[:tc.call+1]...)
				wantUntaught(t, m, f)
			})
		}
	}
}

// A command ends with its caller: canceling the request cancels it, and it
// leaves nothing behind.
func TestACanceledCommandLeavesNothing(t *testing.T) {
	for _, cmd := range commands {
		f := newManagerFake()
		m, _ := atClock(t)
		m.Reached(fakeEntryID, unreachedController)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		f.during = func(ctx context.Context, _ provider.SlurmApplyRequest) error {
			cancel()
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(10 * time.Second):
				return errors.New("the command outlived its caller")
			}
		}
		_, err := cmd.run(m, ctx, f, f, fakeEntryUUID)
		wantFailure(t, err, KindInternal, context.Canceled)
		wantUntaught(t, m, f)
	}
}

// What is refused before any cloud account is asked, in order: applying a
// revoked entry, an entry made by hand, a server without a provider service.
func TestCommandsThePlatformCannotRun(t *testing.T) {
	for _, cmd := range commands {
		for _, tc := range []struct {
			name                         string
			revoked, byHand, noProviders bool
			reason                       string
		}{
			{"revoked", true, true, true, messages.SlurmApplyReasonRevoked},
			{"by hand", false, true, true, messages.SlurmApplyReasonNoSource},
			{"no provider service", false, false, true, messages.SlurmApplyReasonNoProvider},
		} {
			t.Run(cmd.name+"/"+tc.name, func(t *testing.T) {
				f := newManagerFake()
				m, now := atClock(t)
				m.Reached(fakeEntryID, unreachedController)
				reason := tc.reason
				if tc.revoked {
					f.entry.RevokedAt = now
					if !cmd.applies() {
						// A removal does not mind the revocation.
						reason = messages.SlurmApplyReasonNoSource
					}
				}
				if tc.byHand {
					f.entry.ProviderID, f.entry.ProviderClusterID = nil, ""
				}
				var nodes ManagerNodes = f
				if tc.noProviders {
					nodes = nil
				}
				_, err := cmd.run(m, context.Background(), f, nodes, fakeEntryUUID)
				var refused *provider.SlurmApplyNotApplicableError
				if KindOf(err) != KindConflict || !errors.As(err, &refused) || refused.Reason != reason || err.Error() != refused.Error() {
					t.Fatalf("err = %v (kind %d), want a conflict for %s", err, KindOf(err), reason)
				}
				f.wantCalls(t, "by uuid")
				wantUntaught(t, m, f)
			})
		}
	}
}

func TestRemoveARevokedEntry(t *testing.T) {
	f := newManagerFake()
	m, now := atClock(t)
	f.entry.RevokedAt = now
	if _, err := m.Remove(context.Background(), f, f, fakeEntryUUID, StepRemoveCheck); err != nil {
		t.Fatal(err)
	}
	f.wantCalls(t, commandCalls...)
}

// A step that is none is refused before the entry is read.
func TestRemoveRefusesAnotherStep(t *testing.T) {
	for _, step := range []string{"", "reboot", " remove_check"} {
		f := newManagerFake()
		_, err := New().Remove(context.Background(), f, f, "missing", step)
		wantInvalid(t, err, "step", "must be uninstall_agents or remove_check")
		f.wantCalls(t)
	}
}
