package cluster

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"testing"
	"time"
)

// waitEnds waits for a wait's context to end, reporting how long it took,
// or fails after bound.
func waitEnds(t *testing.T, ctx context.Context, bound time.Duration) time.Duration {
	t.Helper()
	began := time.Now()
	select {
	case <-ctx.Done():
		return time.Since(began)
	case <-time.After(bound):
		t.Fatalf("the wait did not end within %s", bound)
		return 0
	}
}

func stillWaiting(t *testing.T, ctx context.Context, for_ time.Duration, what string) {
	t.Helper()
	select {
	case <-ctx.Done():
		t.Fatalf("%s was cut: %v", what, context.Cause(ctx))
	case <-time.After(for_):
	}
}

// Nothing is cut without a deadline or before the stop begins.
func TestStopDeadlineCutsNothingBeforeTheStop(t *testing.T) {
	var none *StopDeadline
	ctx, release, cut := none.boundLeaderWait(t.Context(), true)
	release()
	if ctx != t.Context() || cut() || none.Begun() {
		t.Fatal("a nil deadline bounds a wait")
	}
	none.Begin(time.Now(), time.Now())

	d := &StopDeadline{grace: 50 * time.Millisecond}
	waiting, release, cut := d.boundLeaderWait(context.Background(), true)
	defer release()
	stillWaiting(t, waiting, 300*time.Millisecond, "a wait before the stop")
	if cut() || d.Begun() {
		t.Fatal("a wait before the stop is reported cut")
	}
}

// A wait for a leader that began before the stop ends at the deadline when
// it has by then waited the grace, with the stop as its cause; the first
// deadline is the one kept.
func TestStopDeadlineCutsAWaitThatBeganBeforeTheStopAtTheDeadline(t *testing.T) {
	d := &StopDeadline{grace: 50 * time.Millisecond}
	waiting, release, cut := d.boundLeaderWait(context.Background(), true)
	defer release()
	time.Sleep(100 * time.Millisecond) // past the grace already
	deadline := time.Now().Add(300 * time.Millisecond)
	d.Begin(deadline, deadline.Add(time.Hour))
	d.Begin(deadline.Add(time.Hour), deadline.Add(2*time.Hour)) // a second stop keeps the first deadline
	waitEnds(t, waiting, 3*time.Second)
	if time.Now().Before(deadline) {
		t.Fatal("the wait was cut before the deadline")
	}
	if !cut() || !errors.Is(context.Cause(waiting), errStopCut) {
		t.Fatalf("cut with %v, want the stop", context.Cause(waiting))
	}
}

// A leader search that begins after the deadline is not cut at once: it gets
// the grace, in which a leader being elected can still be found. Once one
// has been cut (no leader for the grace past the deadline), a later search
// still asks for the retry, not the whole grace, and is then cut.
func TestStopDeadlineGivesASearchAfterTheDeadlineTheGraceThenTheRetry(t *testing.T) {
	grace, retry := 400*time.Millisecond, 150*time.Millisecond
	d := &StopDeadline{grace: grace, retry: retry}
	d.Begin(time.Now().Add(-time.Second), time.Now().Add(time.Hour))

	first, releaseFirst, cutFirst := d.boundLeaderWait(context.Background(), true)
	defer releaseFirst()
	stillWaiting(t, first, grace/2, "a search begun after the deadline, within its grace")
	if took := waitEnds(t, first, 3*time.Second); took < grace/4 {
		t.Fatalf("the search ended %s after its grace's middle", took)
	}
	if !cutFirst() || !d.leaderless.Load() {
		t.Fatal("a search past its grace was not reported cut, or did not record that there is no leader")
	}

	later, releaseLater, cutLater := d.boundLeaderWait(context.Background(), true)
	defer releaseLater()
	stillWaiting(t, later, retry/3, "a search after one was cut, within its retry")
	if took := waitEnds(t, later, time.Second); took > retry+2*stopPoll || !cutLater() {
		t.Fatalf("a search after one was cut took %s more (cut %t), want its retry", took, cutLater())
	}
}

// A wait in the writer admission queue is never cut, however long, while no
// leader search has found the cluster without a leader: the writer ahead may
// be slow on a leader that is there. Cut or not, it never records that there
// is no leader. Once a search has, a queue wait gets the retry and is cut.
func TestStopDeadlineCutsAQueueWaitOnlyOnceASearchFoundNoLeader(t *testing.T) {
	grace, retry := 100*time.Millisecond, 100*time.Millisecond
	d := &StopDeadline{grace: grace, retry: retry}
	d.Begin(time.Now().Add(-time.Second), time.Now().Add(time.Hour))

	queued, releaseQueued, cutQueued := d.boundLeaderWait(context.Background(), false)
	stillWaiting(t, queued, grace+4*stopPoll, "a queue wait with no search having failed")
	releaseQueued()
	if cutQueued() || d.leaderless.Load() {
		t.Fatal("a queue wait was cut, or concluded there is no leader")
	}

	search, releaseSearch, _ := d.boundLeaderWait(context.Background(), true)
	waitEnds(t, search, 3*time.Second)
	releaseSearch()
	queued, releaseQueued, cutQueued = d.boundLeaderWait(context.Background(), false)
	defer releaseQueued()
	if took := waitEnds(t, queued, time.Second); took > retry+2*stopPoll || !cutQueued() {
		t.Fatalf("a queue wait after a failed search took %s (cut %t), want its retry", took, cutQueued())
	}
}

// A wait that ended before it was cut is not reported cut, and the caller's
// own cancellation stays the caller's.
func TestStopDeadlineKeepsTheCallersEnds(t *testing.T) {
	d := &StopDeadline{grace: 50 * time.Millisecond}
	d.Begin(time.Now().Add(200*time.Millisecond), time.Now().Add(time.Hour))

	returned, release, cut := d.boundLeaderWait(context.Background(), true)
	release()
	time.Sleep(400 * time.Millisecond)
	if cut() || errors.Is(context.Cause(returned), errStopCut) {
		t.Fatal("the stop reached a wait that had ended")
	}

	parent, cancel := context.WithCancel(context.Background())
	waiting, release, cut := d.boundLeaderWait(parent, true)
	defer release()
	cancel()
	waitEnds(t, waiting, time.Second)
	if cut() || !errors.Is(waiting.Err(), context.Canceled) {
		t.Fatalf("a cancelled wait reported %v (cut %t)", context.Cause(waiting), cut())
	}
}

// The grace is the longest a follower of this process's tier waits before it
// campaigns, the retry the shortest: a wait shorter than the grace may still
// meet a new leader, and the retry still reaches one that is there.
func TestStopDeadlineGraceAndRetryAreTheElectionTimers(t *testing.T) {
	shortest, longest := ProcessStorageTier().ElectionTimer()
	if got := leaderSearchGrace(); got != longest || got <= 0 {
		t.Fatalf("grace %s, want the longest election timer %s", got, longest)
	}
	if got := leaderRetry(); got != shortest || got <= 0 {
		t.Fatalf("retry %s, want the shortest election timer %s", got, shortest)
	}
}

// A pool that is not native has no wait for a leader and is left as it is.
func TestBoundConnectsForStopLeavesAnotherPoolAlone(t *testing.T) {
	BoundConnectsForStop(nil, time.Now(), time.Now())
	pool := sql.OpenDB(noConnector{})
	defer pool.Close()
	BoundConnectsForStop(pool, time.Now(), time.Now())
}

// noConnector is a pool that is not native: it never connects.
type noConnector struct{}

func (noConnector) Connect(context.Context) (driver.Conn, error) {
	return nil, errors.New("no database")
}
func (noConnector) Driver() driver.Driver { return nil }

// The stop's end ends every leader search still waiting, whatever grace or
// retry it would still have, and so the queue waits behind it. After that,
// with the cluster found without a leader, a wait that begins is given up
// at once: a stop's drain that makes its writes one after another waits no
// longer in all than until the end.
func TestStopDeadlineEndsEveryWaitAtTheEnd(t *testing.T) {
	grace, retry := 10*time.Second, 5*time.Second
	d := &StopDeadline{grace: grace, retry: retry}
	now := time.Now()
	end := now.Add(400 * time.Millisecond)
	d.Begin(now.Add(-time.Second), end)

	first, releaseFirst, cutFirst := d.boundLeaderWait(context.Background(), true)
	defer releaseFirst()
	queued, releaseQueued, cutQueued := d.boundLeaderWait(context.Background(), false)
	defer releaseQueued()
	waitEnds(t, first, 3*time.Second)
	if time.Now().Before(end) || time.Since(end) > 2*stopPoll+100*time.Millisecond {
		t.Fatalf("the search was cut %s after the end, want at the end", time.Since(end))
	}
	if !cutFirst() || !d.leaderless.Load() {
		t.Fatal("a search cut at the end was not reported cut, or did not record that there is no leader")
	}
	waitEnds(t, queued, time.Second)
	if !cutQueued() {
		t.Fatal("the queue wait behind the search outlived the end")
	}
	for i := range 4 {
		began := time.Now()
		next, release, cut := d.boundLeaderWait(context.Background(), i%2 == 0)
		waitEnds(t, next, time.Second)
		release()
		if took := time.Since(began); took > 2*stopPoll || !cut() {
			t.Fatalf("a wait begun after the end took %s (cut %t), want given up at once", took, cut())
		}
	}
}

// A search that begins after the end while no search has been given up (the
// stop may still have a majority) asks for the shorter of the retry and
// StopEndProbe, never the grace, and its cut then records that there is no
// leader, so the next one is given up at once.
func TestStopDeadlineProbesOnceAfterTheEndUntilASearchFoundNoLeader(t *testing.T) {
	for _, retry := range []time.Duration{300 * time.Millisecond, time.Hour} {
		probe := min(retry, StopEndProbe)
		d := &StopDeadline{grace: time.Hour, retry: retry}
		d.Begin(time.Now().Add(-time.Second), time.Now().Add(-time.Millisecond))
		search, release, cut := d.boundLeaderWait(context.Background(), true)
		stillWaiting(t, search, probe/3, "a search after the end, within its probe")
		if took := waitEnds(t, search, 3*time.Second); took > probe+2*stopPoll || !cut() {
			t.Fatalf("retry %s: the search took %s more (cut %t), want its probe %s", retry, took, cut(), probe)
		}
		release()
		if !d.leaderless.Load() {
			t.Fatalf("retry %s: a search cut after the end did not record that there is no leader", retry)
		}
		next, releaseNext, cutNext := d.boundLeaderWait(context.Background(), true)
		if took := waitEnds(t, next, time.Second); took > 2*stopPoll || !cutNext() {
			t.Fatalf("retry %s: the next search took %s (cut %t), want given up at once", retry, took, cutNext())
		}
		releaseNext()
	}
}

// An end earlier than the deadline is the deadline: nothing is cut before
// the deadline.
func TestStopDeadlineEndIsNeverBeforeTheDeadline(t *testing.T) {
	d := &StopDeadline{grace: time.Millisecond}
	deadline := time.Now().Add(300 * time.Millisecond)
	d.Begin(deadline, deadline.Add(-time.Hour))
	waiting, release, cut := d.boundLeaderWait(context.Background(), true)
	defer release()
	waitEnds(t, waiting, 3*time.Second)
	if time.Now().Before(deadline) || !cut() {
		t.Fatalf("cut %t before the deadline", cut())
	}
}

// Before a search has found no leader, the end does not cut a queue wait on
// its own: the writer ahead may be on a leader, and a search it makes is cut
// by the end, which then ends the queue too.
func TestStopDeadlineEndLeavesAQueueWaitBehindAWriterOnALeader(t *testing.T) {
	d := &StopDeadline{grace: time.Hour, retry: time.Hour}
	d.Begin(time.Now().Add(-time.Second), time.Now().Add(-time.Millisecond))
	queued, release, cut := d.boundLeaderWait(context.Background(), false)
	defer release()
	stillWaiting(t, queued, 4*stopPoll, "a queue wait past the end with no search having failed")
	if cut() || d.leaderless.Load() {
		t.Fatal("a queue wait was cut, or concluded there is no leader")
	}
}

// An answer clears the mark until the end and never after it: a search left
// behind at a cut can answer after a later search set the mark again, and
// after the end each clear would let one more search ask for its probe.
func TestStopDeadlineFoundLeaderClearsTheMarkOnlyBeforeTheEnd(t *testing.T) {
	var none *StopDeadline
	none.foundLeader()

	before := &StopDeadline{}
	before.leaderless.Store(true)
	before.foundLeader()
	if before.leaderless.Load() {
		t.Fatal("an answer before the stop began left the mark set")
	}

	within := &StopDeadline{}
	within.Begin(time.Now().Add(-time.Second), time.Now().Add(time.Hour))
	within.leaderless.Store(true)
	within.foundLeader()
	if within.leaderless.Load() {
		t.Fatal("an answer before the end left the mark set")
	}

	past := &StopDeadline{grace: time.Hour, retry: time.Hour}
	past.Begin(time.Now().Add(-time.Second), time.Now().Add(-time.Millisecond))
	past.leaderless.Store(true)
	past.foundLeader()
	if !past.leaderless.Load() {
		t.Fatal("an answer after the end cleared the mark")
	}
	search, release, cut := past.boundLeaderWait(context.Background(), true)
	defer release()
	if took := waitEnds(t, search, time.Second); took > 2*stopPoll || !cut() {
		t.Fatalf("after the end and an answer, a search took %s (cut %t), want given up at once", took, cut())
	}
}

// A local-only scheduling StopDeadline observes the cluster-wide StopDeadline's
// leaderless mark one-way: once cluster-wide pools found no leader anywhere,
// the local pool gives up immediately past the end with no extra probe, while
// a follower's local pool finding itself not leader never poisons cluster-wide
// pools. begunSignal closes as soon as Begin runs.
func TestStopDeadlineLocalPoolObservesClusterLeaderlessOneWay(t *testing.T) {
	clusterStop := &StopDeadline{grace: time.Hour, retry: time.Hour}
	localStop := &StopDeadline{grace: time.Hour, retry: time.Hour, cluster: clusterStop}

	sig := clusterStop.begunSignal()
	select {
	case <-sig:
		t.Fatal("begunSignal closed before Begin")
	default:
	}

	past := time.Now().Add(-time.Millisecond)
	clusterStop.Begin(past.Add(-time.Second), past)
	localStop.Begin(past.Add(-time.Second), past)

	select {
	case <-sig:
	default:
		t.Fatal("begunSignal did not close on Begin")
	}
	select {
	case <-clusterStop.begunSignal():
	default:
		t.Fatal("begunSignal after Begin was not closed")
	}

	// Local leaderless does not poison clusterStop.
	localStop.leaderless.Store(true)
	if clusterStop.isLeaderless() {
		t.Fatal("local leaderless poisoned clusterStop")
	}
	clusterSearch, releaseCluster, cutCluster := clusterStop.boundLeaderWait(context.Background(), true)
	stillWaiting(t, clusterSearch, StopEndProbe/3, "cluster search after only local marked leaderless")
	releaseCluster()
	if cutCluster() {
		t.Fatal("cluster search was cut immediately by local leaderless")
	}

	// Cluster leaderless propagates one-way to localStop.
	localStop.leaderless.Store(false)
	clusterStop.leaderless.Store(true)
	if !localStop.isLeaderless() {
		t.Fatal("localStop did not observe clusterStop leaderless")
	}
	localSearch, releaseLocal, cutLocal := localStop.boundLeaderWait(context.Background(), true)
	defer releaseLocal()
	if took := waitEnds(t, localSearch, time.Second); took > 2*stopPoll || !cutLocal() {
		t.Fatalf("local search after cluster leaderless took %s (cut %t), want given up at once", took, cutLocal())
	}
}
