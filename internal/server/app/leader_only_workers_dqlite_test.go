//go:build linux && dqlite

package app

import (
	"context"
	"io"
	"log/slog"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/auth"
	"gpuworks.ai/gpuworks/internal/server/automation"
	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/provision"
	"gpuworks.ai/gpuworks/internal/server/recovery"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// memberStores opens a Store on each of three members of one replicated
// database, the schema initialized through the leader.
func memberStores(t *testing.T, ctx context.Context) []*store.Store {
	t.Helper()
	databases := removalDatabases(t, ctx)
	leader, leaderStore := upgradeLeader(t, ctx, databases)
	t.Cleanup(func() { _ = leaderStore.Close() })
	if err := leaderStore.InitializeSchema(ctx); err != nil {
		t.Fatal(err)
	}
	stores := make([]*store.Store, len(databases))
	for i, db := range databases {
		if i == leader {
			stores[i] = leaderStore
			continue
		}
		st, err := store.OpenReplicated(ctx, db.SQL, db.Scheduling, bus.New(), store.ReplicatedBackend())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = st.Close() })
		stores[i] = st
	}
	return stores
}

// together runs f once per member, all released at the same moment.
func together(n int, f func(member int)) {
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := range n {
		wg.Go(func() {
			<-start
			f(i)
		})
	}
	close(start)
	wg.Wait()
}

// countedSleeps is a member's automation whose sleep orders are counted
// instead of carried out; reading schedules and claiming occurrences go to
// the member's own Store.
type countedSleeps struct {
	*automationAdapter
	orders *atomic.Int32
}

func (c countedSleeps) Sleep(_ uint, level int, _ bool, _ []string, _ map[string]any) (automation.SleepResult, error) {
	c.orders.Add(1)
	return automation.SleepResult{Level: level}, nil
}

// Before a leader change completes two members can both be running the
// automation (the old leader has not yet seen its loss). A schedule's
// occurrence is still carried out once: the claim in the replicated
// database comes before the order, so of three members evaluating the same
// occurrence at the same instant exactly one orders it. Run against the real
// database helper.
func TestAScheduleOccurrenceFiresOnceAcrossThreeMembers(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()
	stores := memberStores(t, ctx)
	dep, err := createDeployment(stores[0], &store.Deployment{Name: "scheduled", ServedName: "scheduled", State: store.DeployActive})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	// One occurrence a day, a minute ago (yesterday's just after midnight).
	occurrence := now.Add(-time.Minute).Truncate(time.Minute)
	sc := &store.LifecycleSchedule{DeploymentID: dep.ID, Action: store.ScheduleActionSleep, Weekdays: 127,
		Minute: occurrence.Hour()*60 + occurrence.Minute(), SleepLevel: 1, Timezone: "UTC", Enabled: true}
	if err := stores[0].CreateLifecycleSchedule(sc); err != nil {
		t.Fatal(err)
	}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	for round := range 5 {
		if err := stores[0].DB().Model(&store.LifecycleSchedule{}).Where("id = ?", sc.ID).
			Update("last_fired_at", occurrence.Add(-2*time.Hour)).Error; err != nil {
			t.Fatal(err)
		}
		var orders atomic.Int32
		evaluators := make([]*automation.Evaluator, len(stores))
		for i, st := range stores {
			adapter := &automationAdapter{store: st, log: log, now: time.Now}
			evaluators[i] = automation.New(adapter, countedSleeps{automationAdapter: adapter, orders: &orders}, log)
		}
		together(len(evaluators), func(member int) { evaluators[member].Tick() })
		if n := orders.Load(); n != 1 {
			t.Fatalf("round %d: the occurrence was ordered %d times across three members", round, n)
		}
		got, err := stores[1].InTenant(store.DefaultTenantID).LifecycleSchedule(dep.ID, sc.ID)
		if err != nil || got.LastFiredAt == nil || !got.LastFiredAt.Equal(occurrence) {
			t.Fatalf("round %d: claim mark = %+v, %v; want %v", round, got, err, occurrence)
		}
	}
}

// countedProbes is an SSH provisioner that counts the probes that reached
// the host and reports it unreachable.
type countedProbes struct{ probes *atomic.Int32 }

func (c countedProbes) Probe(context.Context, provision.SSHProbeRequest) provision.ProbeResult {
	c.probes.Add(1)
	return provision.ProbeResult{Reachable: false}
}

func (countedProbes) RestartAgent(context.Context, provision.SSHProbeRequest) error {
	panic("an unreachable host is not restarted")
}

func (countedProbes) InstallSSH(context.Context, provision.SSHInstallRequest) (provision.SSHInstallReport, error) {
	panic("an unreachable host is not reinstalled")
}

// An offline node is recovered over SSH by one member only: of three
// members whose recoverers reach the same node at the same instant (two
// leaders' terms overlapping across a change), one claims the round in the
// replicated database and probes; the others see their read is stale and
// leave the host alone. Run against the real database helper.
func TestAnOfflineNodeIsRecoveredByOneMember(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()
	stores := memberStores(t, ctx)
	box, err := auth.NewSecretbox("leader-only-recovery")
	if err != nil {
		t.Fatal(err)
	}
	for _, st := range stores {
		st.SetSecretbox(box)
	}
	node, _, err := stores[0].CreateNodePending("offline-node", "agent_dial")
	if err != nil {
		t.Fatal(err)
	}
	if err := stores[0].SetNodeState(node.UUID, store.NodeStateOnline); err != nil {
		t.Fatal(err)
	}
	if err := stores[0].SetNodeState(node.UUID, store.NodeStateOffline); err != nil {
		t.Fatal(err)
	}
	if _, err := stores[0].SetNodeSSHCredential(node.UUID, "gpu.example", 22, "ubuntu", store.NodeSSHSecrets{Password: "pw"}); err != nil {
		t.Fatal(err)
	}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	for round := range 3 {
		var probes atomic.Int32
		recoverers := make([]*recovery.Recoverer, len(stores))
		for i, st := range stores {
			recoverers[i] = recovery.New(st.RecoveryRepo(), nil, nil, countedProbes{&probes}, log, recovery.Config{Enabled: true})
		}
		outcomes := make([]recovery.Outcome, len(recoverers))
		together(len(recoverers), func(member int) {
			out, err := recoverers[member].Trigger(ctx, node.UUID)
			if err != nil {
				t.Errorf("round %d member %d: %v", round, member, err)
			}
			outcomes[member] = out
		})
		if n := probes.Load(); n != 1 {
			t.Fatalf("round %d: the node was probed %d times across three members: %+v", round, n, outcomes)
		}
		probed := 0
		for _, out := range outcomes {
			switch {
			case out.Action == "probe":
				probed++
			case out.SkippedCode == "":
				t.Fatalf("round %d: a member neither probed nor skipped: %+v", round, out)
			}
		}
		if probed != 1 {
			t.Fatalf("round %d: outcomes %+v", round, outcomes)
		}
	}
}
