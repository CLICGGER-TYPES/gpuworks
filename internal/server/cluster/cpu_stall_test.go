package cluster

import (
	"bytes"
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/cluster/storagetier"
	"gpuworks.ai/gpuworks/internal/server/messages"
)

func TestCPUStallMonitorSustainedThrottlingHandsOverToCleanPeer(t *testing.T) {
	// Simulate slow-storage@160ms (election timeout 2.4 s) with member 1
	// (leader) and member 2 (follower) both capped at 5 % CPU (~475 ms
	// throttled per 500 ms tick) while member 3 is healthy.
	const electionTimeout = 2400 * time.Millisecond

	clock := &handoverClock{at: time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)}
	logs := &handoverLogs{}
	logger := func() *slog.Logger { return slog.New(slog.NewTextHandler(logs, nil)) }

	stalls1 := newStorageStalls(clock.now, logger)
	stalls1.startGrace = 0
	stalls2 := newStorageStalls(clock.now, logger)
	stalls2.startGrace = 0
	stalls3 := newStorageStalls(clock.now, logger)
	stalls3.startGrace = 0

	fake := &handoverNode{leader: 1}
	node := fake.node(1)
	node.Leads = func() bool { return true }
	h := newStallHandover(t.Context(), node, func(_ context.Context, id uint64) (PeerStalls, error) {
		switch id {
		case 2:
			return stalls2.peerStatus(), nil
		case 3:
			return stalls3.peerStatus(), nil
		default:
			return PeerStalls{}, ErrStallsQuestionUnknown
		}
	}, &leadershipHandovers{}, clock.now, logger)
	t.Cleanup(h.stop)
	unwatch := stalls1.watchLeaderStalls(h.stalled)
	t.Cleanup(unwatch)

	var throttled1, throttled2 time.Duration
	mon1 := &cpuStallMonitor{
		interval:        cpuStallTickInterval,
		pauseFloor:      cpuPauseFloor,
		starveFloor:     cpuStarveFloor,
		triggerCooldown: cpuStallTriggerCooldown,
		now:             clock.now,
		electionTimeout: func() time.Duration { return electionTimeout },
		sample:          func() cpuStallSample { return cpuStallSample{throttled: throttled1, hasThrottled: throttled1 > 0} },
		onStall: func(stall, timeout time.Duration, notify bool) bool {
			return stalls1.observeProcessStall(stall, timeout, true, notify)
		},
	}
	mon2 := &cpuStallMonitor{
		interval:        cpuStallTickInterval,
		pauseFloor:      cpuPauseFloor,
		starveFloor:     cpuStarveFloor,
		triggerCooldown: cpuStallTriggerCooldown,
		now:             clock.now,
		electionTimeout: func() time.Duration { return electionTimeout },
		sample:          func() cpuStallSample { return cpuStallSample{throttled: throttled2, hasThrottled: throttled2 > 0} },
		onStall: func(stall, timeout time.Duration, notify bool) bool {
			return stalls2.observeProcessStall(stall, timeout, false, notify)
		},
	}

	// Prime initial healthy samples (cpu.max not applied yet).
	mon1.tick()
	mon2.tick()

	// Apply 5 % CPU cap (~475 ms throttled per 500 ms tick) for 6 ticks (3.0 s).
	// Tick 1..5 accumulate 475..2375 ms (<= 2400 ms); tick 6 reaches 2850 ms > 2400 ms.
	for i := 1; i <= 6; i++ {
		clock.advance(500 * time.Millisecond)
		throttled1 += 475 * time.Millisecond
		throttled2 += 475 * time.Millisecond
		mon2.tick() // follower marks itself stalled too
		mon1.tick()
		if i < 6 {
			h.runs.Wait()
			if got := fake.handedTo(); len(got) != 0 {
				t.Fatalf("tick %d handed over early: %v", i, got)
			}
		}
	}
	h.runs.Wait()

	// Leader must skip stalled member 2 and hand over to clean member 3.
	if got := fake.handedTo(); !equalIDs(got, []uint64{3}) {
		t.Fatalf("handed over to %v, want [3]\n%s", got, logs)
	}
	logText := logs.String()
	for _, want := range []string{
		"code=" + messages.ErrorClusterLeadershipHandedOverAfterStall,
		"leader=3",
		`members="2=stalled,3=clean"`,
		"process_stall_ms=2850",
		"election_timeout_ms=2400",
	} {
		if !strings.Contains(logText, want) {
			t.Fatalf("log lacks %q:\n%s", want, logText)
		}
	}
	// CPU starvation must NOT trigger storage-tier warnings.
	if r := stalls1.report(); r.Firing || r.OverMinutes != 0 {
		t.Fatalf("CPU starvation polluted storage stall window: %+v", r)
	}
	if w := stalls1.warning(storagetier.SlowStorage, storagetier.SlowStorage); w != nil {
		t.Fatalf("CPU starvation raised storage stall warning: %+v", w)
	}
}

func TestCPUStallMonitorAllMembersStarvedKeepsLeadershipWithCooldown(t *testing.T) {
	const electionTimeout = 2400 * time.Millisecond

	clock := &handoverClock{at: time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)}
	logs := &handoverLogs{}
	logger := func() *slog.Logger { return slog.New(slog.NewTextHandler(logs, nil)) }

	stalls := newStorageStalls(clock.now, logger)
	stalls.startGrace = 0
	fake := &handoverNode{leader: 1}
	h := newStallHandover(t.Context(), fake.node(1), func(context.Context, uint64) (PeerStalls, error) {
		return PeerStalls{Stalled: true, Since: time.Second}, nil
	}, &leadershipHandovers{}, clock.now, logger)
	t.Cleanup(h.stop)
	unwatch := stalls.watchLeaderStalls(h.stalled)
	t.Cleanup(unwatch)

	var psi time.Duration
	mon := &cpuStallMonitor{
		interval:        cpuStallTickInterval,
		pauseFloor:      cpuPauseFloor,
		starveFloor:     cpuStarveFloor,
		triggerCooldown: 15 * time.Second,
		now:             clock.now,
		electionTimeout: func() time.Duration { return electionTimeout },
		sample:          func() cpuStallSample { return cpuStallSample{fullPSI: psi, hasFullPSI: true} },
		onStall: func(stall, timeout time.Duration, notify bool) bool {
			return stalls.observeProcessStall(stall, timeout, true, notify)
		},
	}
	mon.tick()

	// 12 ticks = 6 s of 90 % full CPU pressure: triggers at 3 s, and detects
	// again at 6 s, but cooldown suppresses a second handover attempt until 15 s.
	for i := 0; i < 12; i++ {
		clock.advance(500 * time.Millisecond)
		psi += 450 * time.Millisecond
		mon.tick()
		h.runs.Wait()
	}
	if got := fake.handedTo(); len(got) != 0 {
		t.Fatalf("all-starved cluster handed over: %v", got)
	}
	if count := strings.Count(logs.String(), "reason=no_clean_member"); count != 1 {
		t.Fatalf("kept log count = %d, want 1 during cooldown:\n%s", count, logs)
	}
	// pastElection must still have been refreshed on the second detection at 6 s.
	if since, ok := stalls.sincePastElection(); !ok || since != 0 {
		t.Fatalf("pastElection not refreshed during cooldown: since=%v ok=%v", since, ok)
	}
}

func TestCPUStallMonitorUnbrokenSchedulingPauseTriggersImmediately(t *testing.T) {
	const electionTimeout = 750 * time.Millisecond
	clock := &handoverClock{at: time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)}
	var got []time.Duration
	mon := &cpuStallMonitor{
		interval:        cpuStallTickInterval,
		pauseFloor:      cpuPauseFloor,
		starveFloor:     cpuStarveFloor,
		triggerCooldown: cpuStallTriggerCooldown,
		now:             clock.now,
		electionTimeout: func() time.Duration { return electionTimeout },
		sample:          func() cpuStallSample { return cpuStallSample{} },
		onStall: func(stall, _ time.Duration, _ bool) bool {
			got = append(got, stall)
			return true
		},
	}
	mon.tick()
	// A 1.2 s tick gap (700 ms late) is below cpuPauseFloor (1 s): no stall.
	clock.advance(1200 * time.Millisecond)
	mon.tick()
	if len(got) != 0 {
		t.Fatalf("700 ms late triggered pause: %v", got)
	}
	// A 3.0 s tick gap (2.5 s late > max(750ms, 1s)): triggers immediately.
	clock.advance(3 * time.Second)
	mon.tick()
	if len(got) != 1 || got[0] != 2500*time.Millisecond {
		t.Fatalf("got stalls %v, want [2.5s]", got)
	}
}

func TestCPUStallMonitorIgnoresHealthyBusyAndTransientSpikes(t *testing.T) {
	// Even on standard tier (150 ms election timeout), cpuStarveFloor (2 s) and
	// reset-on-clean-tick prevent healthy load or brief bursts from triggering.
	clock := &handoverClock{at: time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)}
	var sample cpuStallSample
	var fired int
	mon := &cpuStallMonitor{
		interval:        cpuStallTickInterval,
		pauseFloor:      cpuPauseFloor,
		starveFloor:     cpuStarveFloor,
		triggerCooldown: cpuStallTriggerCooldown,
		now:             clock.now,
		electionTimeout: func() time.Duration { return 150 * time.Millisecond },
		sample:          func() cpuStallSample { return sample },
		onStall:         func(time.Duration, time.Duration, bool) bool { fired++; return true },
	}
	mon.tick()

	// 20 ticks of 0 throttling (100 % busy CPU without quota).
	for i := 0; i < 20; i++ {
		clock.advance(500 * time.Millisecond)
		mon.tick()
	}
	// Intermittent 20 % throttling (below 50 % threshold).
	sample.hasThrottled = true
	for i := 0; i < 20; i++ {
		clock.advance(500 * time.Millisecond)
		sample.throttled += 100 * time.Millisecond
		mon.tick()
	}
	// 3 ticks of heavy throttling (1.35 s < 2 s floor), then 1 clean tick
	// resets the accumulator, repeated 10 times.
	for round := 0; round < 10; round++ {
		for i := 0; i < 3; i++ {
			clock.advance(500 * time.Millisecond)
			sample.throttled += 450 * time.Millisecond
			mon.tick()
		}
		clock.advance(500 * time.Millisecond)
		mon.tick()
	}
	if fired != 0 {
		t.Fatalf("healthy/transient traffic fired %d stalls, want 0", fired)
	}
}

func TestObserveProcessStallRespectsStartupAndUpgradeGrace(t *testing.T) {
	clock := &handoverClock{at: time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)}
	s := newStorageStalls(clock.now, func() *slog.Logger { return slog.New(slog.NewTextHandler(&bytes.Buffer{}, nil)) })
	var handed int
	s.watchLeaderStalls(func(StallPastElection) { handed++ })

	// Before firstLeader: dropped.
	s.noteProcessStart()
	clock.advance(10 * time.Second)
	s.observeProcessStall(3*time.Second, 2400*time.Millisecond, true, true)
	if _, ok := s.sincePastElection(); ok || handed != 0 {
		t.Fatalf("pre-firstLeader stall counted: ok=%v handed=%d", ok, handed)
	}

	// Within 90 s of firstLeader: dropped.
	s.noteFirstLeader()
	clock.advance(stallsStartGrace - time.Second)
	s.observeProcessStall(3*time.Second, 2400*time.Millisecond, true, true)
	if _, ok := s.sincePastElection(); ok || handed != 0 {
		t.Fatalf("startup-grace stall counted: ok=%v handed=%d", ok, handed)
	}

	// During upgrade grace: dropped.
	clock.advance(2 * time.Second)
	s.awaitUpgrade()
	clock.advance(stallsUpgradeGrace - time.Second)
	s.observeProcessStall(3*time.Second, 2400*time.Millisecond, true, true)
	if _, ok := s.sincePastElection(); ok || handed != 0 {
		t.Fatalf("upgrade-grace stall counted: ok=%v handed=%d", ok, handed)
	}

	// Past both graces: counted and handed over.
	clock.advance(2 * time.Second)
	if dispatched := s.observeProcessStall(3*time.Second, 2400*time.Millisecond, true, true); !dispatched {
		t.Fatal("post-grace stall returned dispatched=false, want true")
	}
	if _, ok := s.sincePastElection(); !ok || handed != 1 {
		t.Fatalf("post-grace stall not counted: ok=%v handed=%d", ok, handed)
	}
}

func TestCPUStallMonitorFollowerPromotionDoesNotArmLeaderCooldown(t *testing.T) {
	const electionTimeout = 2400 * time.Millisecond

	clock := &handoverClock{at: time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)}
	logs := &handoverLogs{}
	logger := func() *slog.Logger { return slog.New(slog.NewTextHandler(logs, nil)) }

	stalls := newStorageStalls(clock.now, logger)
	stalls.startGrace = 0
	fake := &handoverNode{leader: 2}
	leads := false
	node := fake.node(1)
	node.Leads = func() bool { return leads }
	h := newStallHandover(t.Context(), node, func(context.Context, uint64) (PeerStalls, error) {
		return PeerStalls{}, nil
	}, &leadershipHandovers{}, clock.now, logger)
	t.Cleanup(h.stop)
	unwatch := stalls.watchLeaderStalls(h.stalled)
	t.Cleanup(unwatch)

	var throttled time.Duration
	mon := &cpuStallMonitor{
		interval:        cpuStallTickInterval,
		pauseFloor:      cpuPauseFloor,
		starveFloor:     cpuStarveFloor,
		triggerCooldown: 15 * time.Second,
		now:             clock.now,
		electionTimeout: func() time.Duration { return electionTimeout },
		sample:          func() cpuStallSample { return cpuStallSample{throttled: throttled, hasThrottled: throttled > 0} },
		onStall: func(stall, timeout time.Duration, notify bool) bool {
			return stalls.observeProcessStall(stall, timeout, leads, notify)
		},
	}
	mon.tick()

	// Detect CPU starvation while still a follower (3 s): marks pastElection
	// but must NOT arm the 15 s leader trigger cooldown.
	for i := 0; i < 6; i++ {
		clock.advance(500 * time.Millisecond)
		throttled += 475 * time.Millisecond
		mon.tick()
	}
	h.runs.Wait()
	if got := fake.handedTo(); len(got) != 0 {
		t.Fatalf("follower handed over: %v", got)
	}
	if !mon.lastTrigger.IsZero() {
		t.Fatalf("follower detection armed leader cooldown: lastTrigger=%v", mon.lastTrigger)
	}

	// Promote to leader right after and keep starving for 3 s (< 15 s cooldown):
	// must hand over immediately without waiting out an extra 15 s cooldown.
	fake.mu.Lock()
	fake.leader = 1
	fake.mu.Unlock()
	leads = true
	for i := 0; i < 6; i++ {
		clock.advance(500 * time.Millisecond)
		throttled += 475 * time.Millisecond
		mon.tick()
	}
	h.runs.Wait()
	if got := fake.handedTo(); !equalIDs(got, []uint64{2}) {
		t.Fatalf("promoted leader did not hand over immediately: %v\n%s", got, logs)
	}
}

func TestCgroupCPUParsers(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("linux cgroup parser test")
	}
	v2, v1 := parseProcSelfCgroup("0::/system.slice/gpuworks.service\n")
	if v2 != "/system.slice/gpuworks.service" || v1 != "" {
		t.Fatalf("v2 parse = (%q, %q)", v2, v1)
	}
	v2, v1 = parseProcSelfCgroup("4:cpu,cpuacct:/system.slice/gpuworks.service\n0::/system.slice/gpuworks.service\n")
	if v2 != "/system.slice/gpuworks.service" || v1 != "/system.slice/gpuworks.service" {
		t.Fatalf("hybrid parse = (%q, %q)", v2, v1)
	}

	if d, ok := parseCgroupCPUStat("usage_usec 100\nnr_throttled 12\nthrottled_usec 950000\n", false); !ok || d != 950*time.Millisecond {
		t.Fatalf("v2 cpu.stat = %v %v, want 950ms true", d, ok)
	}
	if _, ok := parseCgroupCPUStat("usage_usec 100\nuser_usec 80\n", false); ok {
		t.Fatal("v2 cpu.stat without throttled_usec reported ok")
	}
	if d, ok := parseCgroupCPUStat("nr_periods 10\nnr_throttled 9\nthrottled_time 850000000\n", true); !ok || d != 850*time.Millisecond {
		t.Fatalf("v1 cpu.stat = %v %v, want 850ms true", d, ok)
	}
	if d, ok := parseCgroupCPUPressureFull("some avg10=12.00 avg60=5.00 avg300=1.00 total=123456\nfull avg10=90.00 avg60=10.00 avg300=2.00 total=4500000\n"); !ok || d != 4500*time.Millisecond {
		t.Fatalf("cpu.pressure = %v %v, want 4500ms true", d, ok)
	}

	root := t.TempDir()
	unitDir := filepath.Join(root, "system.slice", "gpuworks.service")
	if err := os.MkdirAll(unitDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(unitDir, "cpu.stat"), []byte("throttled_usec 1000\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(unitDir, "cpu.pressure"), []byte("full avg10=0.00 total=2000\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	statPath, pressurePath, isV1 := resolveCgroupCPUFiles("0::/system.slice/gpuworks.service\n", root)
	if statPath != filepath.Join(unitDir, "cpu.stat") || pressurePath != filepath.Join(unitDir, "cpu.pressure") || isV1 {
		t.Fatalf("resolveCgroupCPUFiles = (%q, %q, %v)", statPath, pressurePath, isV1)
	}
}
