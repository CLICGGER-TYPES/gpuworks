package app

import (
	"context"
	"io"
	"log/slog"
	"sync/atomic"
	"testing"
	"time"
)

func newFollowTestNode(t *testing.T, driver *stampedLogDriver) (*NodeRuntime, *instanceLinesSink) {
	t.Helper()
	n := newNodeRuntime(slog.New(slog.NewTextHandler(io.Discard, nil)), driver, t.TempDir()+"/models", "", metricsOnlyProber{}, nil)
	n.logs.instanceLogs.quiet = 50 * time.Millisecond
	n.logs.instanceLogs.max = time.Second
	n.logs.instanceLogs.readerWait = time.Millisecond
	shipped := &instanceLinesSink{}
	shipped.bind(n)
	return n, shipped
}

// runShipper runs the shipper loop over one instance until the test ends or
// gone is called: the instance's container is being removed, so it is no
// longer among the running ones.
func runShipper(t *testing.T, n *NodeRuntime, uuid string) (gone func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	var removed atomic.Bool
	go n.logWork().runLogShipper(ctx, 10*time.Millisecond, logShipperDeps{
		running: func() []string {
			if removed.Load() {
				return nil
			}
			return []string{uuid}
		},
		follow: func(uuid string, f *logFollower) {
			go n.logWork().followOne(f.ctx, uuid, f)
		},
	})
	return func() { removed.Store(true) }
}

func waitOpens(t *testing.T, d *stampedLogDriver, want int) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if len(d.openLog()) >= want {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("%d readers opened, want %d", len(d.openLog()), want)
}

func followerRunning(n *NodeRuntime, uuid string) bool {
	n.logs.instanceLogs.mu.Lock()
	defer n.logs.instanceLogs.mu.Unlock()
	rec := n.logs.instanceLogs.byID[uuid]
	return rec != nil && rec.run != nil
}

func waitNoFollower(t *testing.T, n *NodeRuntime, d *stampedLogDriver, uuid string) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if !followerRunning(n, uuid) && d.activeReaders() == 0 {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("follower running %v, %d readers still open", followerRunning(n, uuid), d.activeReaders())
}

// A follow that ends as broken (the runtime's log reader keeps ending) holds
// off the next follower for brokenFollowWait instead of starting one every
// tick; the next one reads on from where the last got to, so nothing is
// shipped twice.
func TestShipperWaitsAfterABrokenFollowAndReadsOnFromItsPosition(t *testing.T) {
	d := newStampedLogDriver()
	t0 := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)
	d.add(t0, "line", "line")
	d.setEndNext(logReaderQuickEnds)
	n, shipped := newFollowTestNode(t, d)
	n.logs.instanceLogs.brokenWait = time.Second
	runShipper(t, n, "inst-broken")

	waitOpens(t, d, logReaderQuickEnds)
	shipped.waitFor(t, "line", "line")
	waitNoFollower(t, n, d, "inst-broken")
	d.add(t0.Add(time.Millisecond), "line")
	time.Sleep(300 * time.Millisecond) // thirty ticks, within the wait
	if got := len(d.openLog()); got != logReaderQuickEnds {
		t.Fatalf("%d readers during the wait, want %d", got, logReaderQuickEnds)
	}
	waitOpens(t, d, logReaderQuickEnds+1)
	shipped.waitFor(t, "line", "line", "line")
	if next := d.openLog()[logReaderQuickEnds]; next.tail != 0 || !next.since.Equal(t0) {
		t.Fatalf("the next follower opened %+v, want from the last position", next)
	}
}

// A container that exits while the shipper waits after a broken follow has
// what it wrote since the follow's position shipped by the removal, once,
// and leaves no follower or reader behind.
func TestContainerExitingDuringTheBrokenWaitShipsItsLastLines(t *testing.T) {
	d := newStampedLogDriver()
	t0 := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)
	d.add(t0, "serving", "serving")
	d.setEndNext(logReaderQuickEnds)
	n, shipped := newFollowTestNode(t, d)
	n.logs.instanceLogs.brokenWait = time.Hour
	gone := runShipper(t, n, "inst-exit")

	shipped.waitFor(t, "serving", "serving")
	waitNoFollower(t, n, d, "inst-exit")
	d.add(t0, "serving")
	d.add(t0.Add(time.Second), "Traceback", "OSError: out of memory")
	d.setStopped(true)

	gone()
	n.logWork().drainInstanceLogs(t.Context(), "inst-exit", true)()

	shipped.waitFor(t, "serving", "serving", "serving", "Traceback", "OSError: out of memory")
	waitNoFollower(t, n, d, "inst-exit")
	n.logs.instanceLogs.mu.Lock()
	_, kept := n.logs.instanceLogs.byID["inst-exit"]
	n.logs.instanceLogs.mu.Unlock()
	if kept {
		t.Fatal("the instance's log record outlived its removal")
	}
}

// A runtime that does not stamp its lines has no position: after a broken
// follow, the removal ships the container's last lines again rather than
// lose what it wrote during the wait.
func TestContainerExitingDuringTheBrokenWaitWithoutStampsRepeatsRatherThanLoses(t *testing.T) {
	sd := newStampedLogDriver()
	d := &unstampedLogDriver{stampedLogDriver: sd}
	sd.add(time.Now(), "serving")
	sd.setEndNext(logReaderQuickEnds)
	n := newNodeRuntime(slog.New(slog.NewTextHandler(io.Discard, nil)), d, t.TempDir()+"/models", "", metricsOnlyProber{}, nil)
	n.logs.instanceLogs.readerWait = time.Millisecond
	n.logs.instanceLogs.brokenWait = time.Hour
	shipped := &instanceLinesSink{}
	shipped.bind(n)
	gone := runShipper(t, n, "inst-plain")

	// Every reader replays the tail: three readers, the line three times.
	shipped.waitFor(t, "serving", "serving", "serving")
	waitNoFollower(t, n, sd, "inst-plain")
	sd.add(time.Now(), "fatal")
	sd.setStopped(true)

	gone()
	n.logWork().drainInstanceLogs(t.Context(), "inst-plain", true)()

	shipped.waitFor(t, "serving", "serving", "serving", "serving", "fatal")
}

// A removal that finds the follower waiting between two readers wakes it:
// the next reader opens at once from the position and ships the last lines
// before the drain gives up on a quiet stream.
func TestDrainWakesAFollowerWaitingBetweenReaders(t *testing.T) {
	d := newStampedLogDriver()
	t0 := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)
	d.add(t0, "serving")
	d.setEndNext(1)
	n, shipped := newFollowTestNode(t, d)
	n.logs.instanceLogs.readerWait = time.Hour
	gone := runShipper(t, n, "inst-wait")

	shipped.waitFor(t, "serving")
	waitOpens(t, d, 1)
	time.Sleep(20 * time.Millisecond) // the first reader has ended; the follower waits
	d.add(t0.Add(time.Second), "shutting down")
	d.setStopped(true)

	gone()
	start := time.Now()
	n.logWork().drainInstanceLogs(t.Context(), "inst-wait", false)()
	if took := time.Since(start); took > 2*time.Second {
		t.Fatalf("drain took %v", took)
	}
	shipped.waitFor(t, "serving", "shutting down")
	if opens := d.openLog(); len(opens) != 2 || !opens[1].since.Equal(t0) {
		t.Fatalf("readers %+v, want a second from the position", opens)
	}
	waitNoFollower(t, n, d, "inst-wait")
}

// The instance's follow state goes with its record: once the instance stops
// running, a follower for the same instance starts from the tail again.
func TestStoppedInstanceLeavesNoFollowState(t *testing.T) {
	d := newStampedLogDriver()
	d.add(time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC), "a")
	d.setEndNext(logReaderQuickEnds)
	n, shipped := newFollowTestNode(t, d)
	n.logs.instanceLogs.brokenWait = time.Hour
	gone := runShipper(t, n, "inst-gone")
	shipped.waitFor(t, "a")
	waitNoFollower(t, n, d, "inst-gone")
	gone()
	// The next tick forgets the instance that stopped running.
	deadline := time.Now().Add(3 * time.Second)
	for {
		n.logs.instanceLogs.mu.Lock()
		left := len(n.logs.instanceLogs.byID)
		n.logs.instanceLogs.mu.Unlock()
		if left == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d records left after the instance stopped", left)
		}
		time.Sleep(5 * time.Millisecond)
	}
	f := n.logs.instanceLogs.start(t.Context(), "inst-gone")
	if f == nil || f.state != (logFollowState{}) {
		t.Fatalf("a new follower started with %+v, want no position and no wait", f)
	}
	f.cancel()
}
