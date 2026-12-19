package cluster

import (
	"context"
	"database/sql"
	"errors"
	"sync"
	"sync/atomic"
	"time"
)

// ErrStopNotSent is the error of a database call a stopping member gave up
// while it was still waiting for a leader: in the native pool's leader search
// or in its writer admission queue. The call never reached a leader, so it
// made nothing (ADR 0112, decision 9). It is joined with the client's own
// error.
var ErrStopNotSent = errors.New("not sent: the member is stopping and found no database leader before its stop deadline")

// errStopCut is the cause a wait for a leader is cut with.
var errStopCut = errors.New("stop deadline")

// closedStopBegun is returned by StopDeadline.begunSignal once Begin has run.
var closedStopBegun = func() chan struct{} {
	ch := make(chan struct{})
	close(ch)
	return ch
}()

// StopDeadline bounds the waits for a database leader of a stopping member,
// and only those: a statement already on a connection to a leader is never
// cut, so with a majority every write the stop makes is made however late
// it comes. Before Begin nothing is cut. After it, a wait for a leader ends
// once it is past the deadline and has also waited leaderSearchGrace, the
// longest a follower waits before it campaigns: a wait that spans a leader
// election (a stopping leader hands its leadership over) still finds the new
// leader. Only a leader search cut that way shows the cluster has no leader
// for this stop; after it, a leader search still asks for the leader for the
// shortest election timer before it gives up, and finding one clears the
// mark. A wait in the writer admission queue is cut only while that mark is
// set, with the same timing: without it, the writer ahead is on a leader
// (slow storage, say) or in a leader search the stop bounds, and a queue
// wait cut then would drop a write the cluster could make.
//
// The stop also has an end, after the deadline. A leader search still
// waiting at the end is given up there, whatever grace or retry it would
// still have, and records that there is no leader, so the queue waits behind
// it end too and every wait that begins later is given up at once. A search
// that begins after the end while no search has been given up asks for
// StopEndProbe at most (a stop with a majority may still open a connection
// then). The grace and the retry are whole election timers, seconds on a
// slow tier, and a stop's drain makes its writes one after another: without
// the end, a stop without a majority waits a timer per write and runs out of
// the member's bound for the whole drain. The zero value is ready to use.
type StopDeadline struct {
	mu       sync.Mutex
	deadline time.Time
	// end is when every wait for a leader is given up, the queue's
	// included; never before deadline.
	end     time.Time
	begun   bool
	begunCh chan struct{}
	// grace is the leader search a wait gets after the deadline; zero is
	// leaderSearchGrace. retry is the search a leader search still gets once
	// the stop found no leader; zero is leaderRetry.
	grace, retry time.Duration
	// leaderless is set when a leader search was cut: no leader was found
	// for an election window past the deadline. A queue wait never sets it.
	// It is cleared only through foundLeader.
	leaderless atomic.Bool
	// cluster, when non-nil on a local-only pool's StopDeadline, points to the
	// shared cluster-leader StopDeadline of the same Database. When a
	// cluster-wide search has already concluded there is no leader anywhere,
	// the local-only pool knows it cannot lead either and skips a redundant
	// probe; the reverse does not propagate so a follower stopping with a
	// majority never poisons cluster-wide pools.
	cluster *StopDeadline
}

func (d *StopDeadline) isLeaderless() bool {
	if d.leaderless.Load() {
		return true
	}
	return d.cluster != nil && d.cluster.leaderless.Load()
}

// foundLeader records that a leader search got an answer, which shows there
// is a leader whatever an earlier search concluded, and clears the mark;
// once the end has passed the mark is never cleared. A search left behind
// at a cut can answer much later, after a later search set the mark again,
// and after the end each clear would let one more search ask for
// StopEndProbe: a stop gets at most one such search per pool.
func (d *StopDeadline) foundLeader() {
	if d == nil {
		return
	}
	d.mu.Lock()
	pastEnd := d.begun && !time.Now().Before(d.end)
	cluster := d.cluster
	d.mu.Unlock()
	if pastEnd {
		return
	}
	d.leaderless.Store(false)
	if cluster != nil {
		cluster.foundLeader()
	}
}

// leaderRetry is how long a leader search still asks once the stop has
// found no leader: the shortest a follower waits before it campaigns, enough
// for one attempt to reach a leader that is there.
func leaderRetry() time.Duration {
	shortest, _ := ProcessStorageTier().ElectionTimer()
	return shortest
}

// leaderSearchGrace is how long a wait for a leader must have lasted before
// a stop gives it up: the longest a follower of this process's tier waits
// before it campaigns.
func leaderSearchGrace() time.Duration {
	_, longest := ProcessStorageTier().ElectionTimer()
	return longest
}

// Begin sets the deadline and the end once; a later call changes nothing.
// An end before the deadline, the zero time included, is the deadline: a
// caller that wants no end of its own passes one far ahead.
func (d *StopDeadline) Begin(deadline, end time.Time) {
	if d == nil {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if !d.begun {
		d.begun, d.deadline, d.end = true, deadline, later(deadline, end)
		if d.begunCh != nil {
			close(d.begunCh)
		}
	}
}

// Begun reports whether the stop has begun.
func (d *StopDeadline) Begun() bool {
	if d == nil {
		return false
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.begun
}

// begunSignal returns a channel closed once Begin has been called on d, or
// nil when d is nil.
func (d *StopDeadline) begunSignal() <-chan struct{} {
	if d == nil {
		return nil
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.begun {
		return closedStopBegun
	}
	if d.begunCh == nil {
		d.begunCh = make(chan struct{})
	}
	return d.begunCh
}

// cutAt is when a wait for a leader that began at start is given up, and
// whether the stop has begun at all. It is polled, so a wait that began
// before the stop is cut too.
func (d *StopDeadline) cutAt(start time.Time, search bool) (time.Time, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if !d.begun {
		return time.Time{}, false
	}
	// The mark is read once: Connect clears it without the lock, and a queue
	// wait must not be timed as a search because it changed in between.
	leaderless := d.isLeaderless()
	if !search && !leaderless {
		// A queue wait is cut only once a leader search has shown there is
		// no leader: until then the writer ahead is on a leader, slow or
		// not, or in a leader search the stop bounds, so the queue ends
		// with it. A search the end cuts shows it too, and the queue then
		// ends.
		return time.Time{}, false
	}
	retry := d.retry
	if retry <= 0 {
		retry = leaderRetry()
	}
	if leaderless {
		return earlier(d.end, later(d.deadline, start.Add(retry))), true
	}
	grace := d.grace
	if grace <= 0 {
		grace = leaderSearchGrace()
	}
	at := earlier(d.end, later(d.deadline, start.Add(grace)))
	if !start.Before(d.end) {
		// Past the end with no search having found no leader, the stop may
		// still have a majority: the search asks briefly before it is given
		// up, and a pool that opens a connection then still reaches a leader
		// that is there.
		at = start.Add(min(retry, StopEndProbe))
	}
	return at, true
}

func earlier(a, b time.Time) time.Time {
	if a.Before(b) {
		return a
	}
	return b
}

func later(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}

// StopEndProbe is the longest a leader search that begins after the stop's
// end asks, while no search has found the cluster without a leader: long
// enough for one attempt to reach a leader that is there, short enough to
// fit the drain's reserve after the end.
const StopEndProbe = 500 * time.Millisecond

// StopCutLateness is how long after its cut a wait for a leader may still
// take to return: the poll that notices the cut. A leader search returns at
// its cut whatever the database client is doing (transactionSQLConnector.
// Connect leaves the client's call to finish on its own).
const StopCutLateness = stopPoll

// stopPoll is how often a wait for a leader checks whether the stop has
// reached it.
const stopPoll = 50 * time.Millisecond

// boundLeaderWait is ctx for one wait for a leader, ended when the stop
// gives the wait up; release ends it once the wait is over. cut reports
// whether the stop ended it. search is a leader search, whose cut records
// that the cluster had no leader; a queue wait's cut records nothing.
func (d *StopDeadline) boundLeaderWait(ctx context.Context, search bool) (bounded context.Context, release func(), cut func() bool) {
	if d == nil {
		return ctx, func() {}, func() bool { return false }
	}
	start := time.Now()
	bounded, cancel := context.WithCancelCause(ctx)
	done := make(chan struct{})
	check := func() bool {
		at, begun := d.cutAt(start, search)
		if begun && !time.Now().Before(at) {
			if search {
				d.leaderless.Store(true)
			}
			cancel(errStopCut)
			return true
		}
		return false
	}
	if !check() {
		go func() {
			ticker := time.NewTicker(stopPoll)
			defer ticker.Stop()
			for {
				select {
				case <-done:
					return
				case <-bounded.Done():
					return
				case <-ticker.C:
					if check() {
						return
					}
				}
			}
		}()
	}
	var once sync.Once
	return bounded, func() { once.Do(func() { close(done); cancel(nil) }) }, func() bool {
		return errors.Is(context.Cause(bounded), errStopCut)
	}
}

// BoundConnectsForStop begins the stop for a native pool's waits for a
// leader (StopDeadline): its leader searches and its writer admission
// queue, the ones already waiting included, whatever context their caller
// gave, from deadline on and none past end. A pool that is not native has no
// such wait and is left as it is.
func BoundConnectsForStop(pool *sql.DB, deadline, end time.Time) {
	if pool == nil {
		return
	}
	if owner, ok := pool.Driver().(interface{ stopDeadline() *StopDeadline }); ok {
		owner.stopDeadline().Begin(deadline, end)
	}
}
