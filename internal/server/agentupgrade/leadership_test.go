package agentupgrade

import (
	"context"
	"reflect"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/store"
)

// inFlightTrio leaves a batch's three nodes as a leader would mid-batch: n1
// transferring, n2 waiting for its registration and n3 draining.
func inFlightTrio(t *testing.T, f *fixture) uint {
	t.Helper()
	r := f.create(t, "trio", []string{"n1", "n2", "n3"}, 0)
	deadline := f.now.Add(time.Hour)
	for uuid, values := range map[string]map[string]any{
		"n1": {"phase": "transferring", "baseline_session_id": "old-n1", "started_at": f.now, "deadline_at": deadline},
		"n2": {"phase": "waiting_registration", "baseline_session_id": "old-n2", "started_at": f.now, "deadline_at": deadline},
		"n3": {"phase": "draining", "started_at": f.now},
	} {
		if _, err := f.st.UpdateAgentUpgradeItem(f.item(t, r.Record.ID, uuid).ID, []string{"queued"}, values); err != nil {
			t.Fatal(err)
		}
	}
	return r.Record.ID
}

// New only builds a Service: a member assembling its business generation —
// a follower beside a leader that is mid-batch — rewrites no upgrade, even
// with another target and other artifacts than the batch fixed. Recovery is
// the leader's, when its Run starts.
func TestNewRewritesNoUpgrade(t *testing.T) {
	f := newFixture(t, 3, true)
	run := inFlightTrio(t, f)
	before, err := f.st.AgentUpgradeItems(run)
	if err != nil {
		t.Fatal(err)
	}
	cfg := f.cfg
	cfg.TargetVersion = "another-target"
	cfg.ReadBinary = func(string) ([]byte, error) { return []byte("another-agent-binary"), nil }
	follower, err := New(f.st.AgentUpgradeRepo(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	after, err := f.st.AgentUpgradeItems(run)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(before, after) {
		t.Fatalf("New rewrote upgrades:\nbefore %+v\nafter  %+v", before, after)
	}
	if r, err := f.st.AgentUpgradeRun(run); err != nil || r.InterruptedReason != "" {
		t.Fatalf("run = %+v, %v; New must not interrupt a batch", r, err)
	}
	// The same Service, once it starts as leader, recovers.
	if err := follower.beginLeadership(context.Background()); err != nil {
		t.Fatal(err)
	}
	phases := map[string]string{}
	items, _ := f.st.AgentUpgradeItems(run)
	for _, i := range items {
		phases[i.NodeUUID] = i.Phase
	}
	if phases["n1"] != "observing_recovery" || phases["n2"] != "observing_recovery" || phases["n3"] != "queued" {
		t.Fatalf("phases after leadership began = %v", phases)
	}
	if r, err := f.st.AgentUpgradeRun(run); err != nil || r.InterruptedReason != "target_changed" {
		t.Fatalf("run = %+v, %v; want it interrupted for its changed target", r, err)
	}
}

// Run recovers once, as it starts, and before its first pass: an upgrade
// dispatched after that is not recovered again by later passes of the same
// Run. A Run that starts again (the Service led once more) recovers again.
func TestRunRecoversOnceWhenItStartsAsLeader(t *testing.T) {
	f := newFixture(t, 3, true)
	run := inFlightTrio(t, f)
	n1 := f.item(t, run, "n1").ID
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); f.s.Run(ctx) }()
	waitPhase(t, f, run, "n1", "observing_recovery")
	// A dispatch of this Run's: later passes leave it to its deadline.
	if ok, err := f.st.UpdateAgentUpgradeItem(n1, []string{"observing_recovery"}, map[string]any{"phase": "transferring"}); err != nil || !ok {
		t.Fatalf("set n1 transferring = %v, %v", ok, err)
	}
	time.Sleep(50 * time.Millisecond)
	if i := f.item(t, run, "n1"); i.Phase != "transferring" {
		t.Fatalf("n1 = %s; a later pass of the same Run recovered it again", i.Phase)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not return after its context ended")
	}
	ctx, cancel = context.WithCancel(context.Background())
	defer cancel()
	go f.s.Run(ctx)
	waitPhase(t, f, run, "n1", "observing_recovery")
}

// A Run that ends — leadership lost — leaves nothing of its own behind: the
// gateway preferences its drains took end, and the requeue counts it kept
// start from nothing next time.
func TestRunDiscardsItsDrainPreferencesAndRequeueCountsWhenItExits(t *testing.T) {
	f := newFixture(t, 1, true)
	f.servesOn(t, "n1", "inst-1", 7)
	r := f.create(t, "one", []string{"n1"}, 0)
	item := f.item(t, r.Record.ID, "n1")
	if _, err := f.st.UpdateAgentUpgradeItem(item.ID, []string{"queued"}, map[string]any{"phase": "transferring", "baseline_session_id": "old-n1", "started_at": f.now, "deadline_at": f.now.Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	f.s.holds.take(item.ID, f.gw, drainSet{f.deploymentID(7): {"inst-1"}})
	f.s.holds.noteRequeue(item.ID)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); f.s.Run(ctx) }()
	waitPhase(t, f, r.Record.ID, "n1", "observing_recovery")
	cancel()
	<-done
	if got := f.gw.avoiding(); got != 0 {
		t.Fatalf("%d instance(s) still avoided after Run ended", got)
	}
	if got := f.s.holds.requeues(item.ID); got != 0 {
		t.Fatalf("requeue count = %d after Run ended; want none kept", got)
	}
}

// RunBeside runs Run with another loop under one context — the controller,
// under the same leader supervision — and returns only once both have.
func TestRunBesideReturnsOnlyOnceBothLoopsHave(t *testing.T) {
	f := newFixture(t, 1, true)
	r := f.create(t, "one", []string{"n1"}, 0)
	if _, err := f.st.UpdateAgentUpgradeItem(f.item(t, r.Record.ID, "n1").ID, []string{"queued"}, map[string]any{"phase": "transferring", "baseline_session_id": "old-n1", "started_at": f.now, "deadline_at": f.now.Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	otherRan, otherDone := make(chan struct{}), make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		f.s.RunBeside(ctx, func(ctx context.Context) {
			close(otherRan)
			<-ctx.Done()
			time.Sleep(20 * time.Millisecond)
			close(otherDone)
		})
	}()
	<-otherRan
	waitPhase(t, f, r.Record.ID, "n1", "observing_recovery")
	cancel()
	<-done
	select {
	case <-otherDone:
	default:
		t.Fatal("RunBeside returned before the other loop did")
	}
	if !f.s.running.CompareAndSwap(false, true) {
		t.Fatal("RunBeside returned while Run was still running")
	}
	f.s.running.Store(false)
}

func waitPhase(t *testing.T, f *fixture, run uint, uuid, phase string) store.AgentUpgradeItem {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		i := f.item(t, run, uuid)
		if i.Phase == phase {
			return i
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s = %s; want %s", uuid, i.Phase, phase)
		}
		time.Sleep(time.Millisecond)
	}
}

// When either loop ends while the context lives — the controller exiting
// on its own, or Run, already running elsewhere in the process, returning at
// once — RunBeside ends the other and returns, so the supervisor that runs
// it sees the exit and starts the pair again instead of leaving one loop
// running alone.
func TestRunBesideEndsBothWhenEitherExitsOnItsOwn(t *testing.T) {
	t.Run("the other loop exits", func(t *testing.T) {
		f := newFixture(t, 1, true)
		returned := make(chan struct{})
		go func() {
			defer close(returned)
			f.s.RunBeside(context.Background(), func(context.Context) {})
		}()
		select {
		case <-returned:
		case <-time.After(5 * time.Second):
			t.Fatal("RunBeside kept Run going after the other loop exited")
		}
		if !f.s.running.CompareAndSwap(false, true) {
			t.Fatal("Run was still running after RunBeside returned")
		}
		f.s.running.Store(false)
	})
	t.Run("Run exits", func(t *testing.T) {
		f := newFixture(t, 1, true)
		// Run is already running: a second Run returns at once.
		f.s.running.Store(true)
		defer f.s.running.Store(false)
		otherEnded := make(chan struct{})
		returned := make(chan struct{})
		go func() {
			defer close(returned)
			f.s.RunBeside(context.Background(), func(ctx context.Context) {
				<-ctx.Done()
				close(otherEnded)
			})
		}()
		select {
		case <-returned:
		case <-time.After(5 * time.Second):
			t.Fatal("RunBeside kept the other loop going after Run exited")
		}
		select {
		case <-otherEnded:
		default:
			t.Fatal("RunBeside returned before the other loop ended")
		}
	})
}

// endLeadership drops everything the Run kept in memory, the old-version
// watch and cached per-node upgrade errors included.
func TestEndLeadershipDropsTheOldVersionWatch(t *testing.T) {
	f := newFixture(t, 1, true)
	f.s.oldVersion = map[uint]oldVersionSession{7: {session: "s", at: f.now}}
	f.s.setUpgradeError("n1", "stale error from previous term")
	f.s.endLeadership()
	if len(f.s.oldVersion) != 0 {
		t.Fatalf("oldVersion = %v after the leadership ended; want nothing kept", f.s.oldVersion)
	}
	if errs := f.s.UpgradeErrors(); len(errs) != 0 {
		t.Fatalf("UpgradeErrors() = %v after leadership ended; want empty", errs)
	}
}
