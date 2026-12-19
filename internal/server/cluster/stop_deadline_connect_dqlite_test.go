//go:build linux && dqlite

package cluster

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// leaderlessConnector connects as go-dqlite v3's connector does when no
// leader can be found (internal/protocol Connector.Connect with its default
// retry strategy): it makes an attempt even with an ended context, sleeps
// the binary-exponential backoff of attempt n (100 ms × 2^n, capped at 1 s:
// 200 ms after the first) without watching its context, and only then, from
// the second attempt on, gives up if the context has ended.
type leaderlessConnector struct{ attempts chan struct{} }

var errLeaderless = errors.New("no available dqlite leader server found")

func (c leaderlessConnector) Connect(ctx context.Context) (driver.Conn, error) {
	for attempt := uint(1); ; attempt++ {
		if attempt > 1 && ctx.Err() != nil {
			return nil, errLeaderless
		}
		select {
		case c.attempts <- struct{}{}:
		default:
		}
		backoff := 100 * time.Millisecond << attempt
		if backoff <= 0 || backoff > time.Second {
			backoff = time.Second
		}
		time.Sleep(backoff)
	}
}

func (leaderlessConnector) Driver() driver.Driver { return nil }

// stopGrace is the leader search the tests give a wait past the deadline.
const stopGrace = 200 * time.Millisecond

// A read already waiting in the native pool's leader search, with a context
// that never ends (one begun before the stop), returns once the stop reaches
// the deadline, with ErrStopNotSent joined to the client's own error. Before
// that nothing cuts it.
func TestBoundConnectsForStopEndsALeaderSearchAlreadyWaiting(t *testing.T) {
	for _, writer := range []bool{false, true} {
		connector := leaderlessConnector{attempts: make(chan struct{}, 1)}
		pool := openTransactionSQL(connector, writer)
		pool.Driver().(*transactionSQLConnector).stop.grace = stopGrace
		done := make(chan error, 1)
		go func() {
			rows, err := pool.QueryContext(context.Background(), "SELECT 1")
			if err == nil {
				_ = rows.Close()
			}
			done <- err
		}()
		select {
		case <-connector.attempts:
		case <-time.After(5 * time.Second):
			t.Fatal("the read did not reach the leader search")
		}
		select {
		case err := <-done:
			t.Fatalf("a leader search without a leader returned before the stop: %v", err)
		case <-time.After(1500 * time.Millisecond):
		}
		deadline := time.Now().Add(300 * time.Millisecond)
		BoundConnectsForStop(pool, deadline, deadline.Add(time.Hour))
		select {
		case err := <-done:
			if !errors.Is(err, ErrStopNotSent) {
				t.Fatalf("the cut search returned %v, want ErrStopNotSent", err)
			}
			if time.Now().Before(deadline) {
				t.Fatal("the search was cut before the deadline")
			}
			// The client is asleep in its backoff (up to 1 s) and does not
			// look at its context; the search returns at the cut anyway.
			if late := time.Since(deadline); late > 400*time.Millisecond {
				t.Fatalf("the cut search returned %s after the deadline, want at the cut", late)
			}
		case <-time.After(time.Until(deadline) + 3*time.Second):
			t.Fatal("the leader search waiting when the stop began did not end at the deadline")
		}
		_ = pool.Close()
	}
}

// A write queued behind the writer admission, once a leader search has found
// no leader (the writer ahead may be the one still searching), is given up
// by the stop as a search is, with ErrStopNotSent; it never took the writer.
func TestBoundConnectsForStopEndsAWriteQueuedForTheWriter(t *testing.T) {
	pool := openTransactionSQL(leaderlessConnector{attempts: make(chan struct{}, 1)}, true)
	defer pool.Close()
	owner := pool.Driver().(*transactionSQLConnector)
	owner.stop.grace, owner.stop.retry = stopGrace, stopGrace
	owner.writer <- struct{}{} // the writer ahead holds the admission
	done := make(chan error, 1)
	go func() {
		tx, err := BeginWriterTransaction(context.Background(), pool, nil)
		if err == nil {
			_ = tx.Rollback()
		}
		done <- err
	}()
	select {
	case err := <-done:
		t.Fatalf("a queued write returned before the stop: %v", err)
	case <-time.After(500 * time.Millisecond):
	}
	deadline := time.Now().Add(200 * time.Millisecond)
	BoundConnectsForStop(pool, deadline, deadline.Add(time.Hour))
	// The writer ahead is the one searching; its search finds no leader.
	if _, err := owner.Connect(context.Background()); !errors.Is(err, ErrStopNotSent) {
		t.Fatalf("the leader search of the writer ahead returned %v, want ErrStopNotSent", err)
	}
	select {
	case err := <-done:
		if !errors.Is(err, ErrStopNotSent) {
			t.Fatalf("the queued write returned %v, want ErrStopNotSent", err)
		}
		if time.Now().Before(deadline) {
			t.Fatal("the queued write was cut before the deadline")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("the queued write did not end once no leader was found")
	}
	if len(owner.writer) != 1 {
		t.Fatal("the cut write took or released the writer it never held")
	}
}

// answeringConnector answers every leader search at once, as go-dqlite does
// with a leader, and counts the searches that reached it.
type answeringConnector struct{ searches *atomic.Int64 }

var errAnswered = errors.New("a leader answered")

func (c answeringConnector) Connect(ctx context.Context) (driver.Conn, error) {
	if ctx.Err() != nil {
		return nil, errLeaderless
	}
	c.searches.Add(1)
	return nil, errAnswered
}

func (answeringConnector) Driver() driver.Driver { return nil }

// With a leader, past the deadline, a write queued behind a writer that is
// only slow (it holds the admission past the grace, as one commit on slow
// storage does) is not cut: it takes the writer when the slow one is done.
// Nothing then concludes there is no leader: every later write takes the
// free writer, and a leader search reaches the leader.
func TestBoundConnectsForStopKeepsAWriteQueuedBehindASlowWriterWithALeader(t *testing.T) {
	searches := &atomic.Int64{}
	pool := openTransactionSQL(answeringConnector{searches: searches}, true)
	defer pool.Close()
	owner := pool.Driver().(*transactionSQLConnector)
	owner.stop.grace, owner.stop.retry = stopGrace, stopGrace
	BoundConnectsForStop(pool, time.Now().Add(-time.Minute), time.Now().Add(time.Hour))
	owner.writer <- struct{}{} // a slow writer on the leader
	go func() { time.Sleep(stopGrace + 300*time.Millisecond); <-owner.writer }()
	release, err := owner.acquireWriter(context.Background())
	if err != nil {
		t.Fatalf("a write queued behind a slow writer with a leader was cut: %v", err)
	}
	release()
	if owner.stop.leaderless.Load() {
		t.Fatal("a queue wait concluded there is no leader")
	}
	cut := 0
	for range 200 {
		release, err := owner.acquireWriter(context.Background())
		if err != nil {
			cut++
			continue
		}
		release()
	}
	if cut != 0 {
		t.Fatalf("%d of 200 writes with a free writer were cut", cut)
	}
	if _, err := owner.Connect(context.Background()); !errors.Is(err, errAnswered) || searches.Load() != 1 {
		t.Fatalf("a leader search with a leader returned %v after %d searches, want the leader's answer", err, searches.Load())
	}
}

// After a leader search found no leader, a later search still asks: when a
// leader answers, the search returns its answer, not ErrStopNotSent, and the
// stop no longer takes the cluster for leaderless.
func TestBoundConnectsForStopStillAsksForALeaderAfterOneSearchFoundNone(t *testing.T) {
	searches := &atomic.Int64{}
	pool := openTransactionSQL(answeringConnector{searches: searches}, true)
	defer pool.Close()
	owner := pool.Driver().(*transactionSQLConnector)
	owner.stop.grace, owner.stop.retry = stopGrace, stopGrace
	BoundConnectsForStop(pool, time.Now().Add(-time.Minute), time.Now().Add(time.Hour))
	owner.stop.leaderless.Store(true) // an earlier search found no leader
	_, err := owner.Connect(context.Background())
	if errors.Is(err, ErrStopNotSent) || !errors.Is(err, errAnswered) || searches.Load() != 1 {
		t.Fatalf("a search after one found no leader returned %v after %d searches, want it to ask and get the leader's answer", err, searches.Load())
	}
}

// Reads that wait for a connection of a full pool, with a context that never
// ends (a store call made without one, as a leadership term's worker makes
// it), end with the stop too: once the searches that hold the pool's
// connections are given up at the end, database/sql opens connections for
// the waiting reads, and those searches are given up at once with the
// cluster found without a leader. No grace or retry is left to them: the
// end bounds the waits for a connection as well as the searches.
func TestBoundConnectsForStopEndsReadsWaitingForAConnectionOfAFullPool(t *testing.T) {
	const open, waiting = 2, 3
	connector := leaderlessConnector{attempts: make(chan struct{}, open+waiting)}
	pool := openTransactionSQL(connector, true)
	defer pool.Close()
	pool.SetMaxOpenConns(open)
	stop := &pool.Driver().(*transactionSQLConnector).stop
	stop.grace, stop.retry = time.Hour, time.Hour
	done := make(chan error, open+waiting)
	read := func() {
		rows, err := pool.QueryContext(context.Background(), "SELECT 1")
		if err == nil {
			_ = rows.Close()
		}
		done <- err
	}
	for range open {
		go read()
	}
	for range open {
		select {
		case <-connector.attempts:
		case <-time.After(5 * time.Second):
			t.Fatal("the reads did not reach the leader search")
		}
	}
	for range waiting {
		go read()
	}
	select {
	case err := <-done:
		t.Fatalf("a read returned before the stop: %v", err)
	case <-time.After(time.Second):
	}
	end := time.Now().Add(300 * time.Millisecond)
	BoundConnectsForStop(pool, end.Add(-time.Hour), end)
	for i := range open + waiting {
		select {
		case err := <-done:
			if !errors.Is(err, ErrStopNotSent) {
				t.Fatalf("read %d returned %v, want ErrStopNotSent", i, err)
			}
		case <-time.After(time.Until(end) + time.Second):
			t.Fatalf("%d of %d reads, %d of them waiting for a connection, did not end by the stop's end", open+waiting-i, open+waiting, waiting)
		}
	}
	if time.Now().Before(end) {
		t.Fatal("the reads ended before the stop's end")
	}
	if stats := pool.Stats(); stats.WaitCount == 0 {
		t.Fatalf("no read waited for a connection (%+v): the test did not fill the pool", stats)
	}
}

// A leader search the stop has already given up when it begins (the cluster
// found without a leader, its end past) is not handed to the client at all:
// the client would make an attempt and sleep its first backoff, 200 ms,
// before it looked at the context, and a stop's drain makes such calls one
// after another. It fails with ErrStopNotSent and makes no attempt.
func TestBoundConnectsForStopMakesNoAttemptForASearchAlreadyGivenUp(t *testing.T) {
	connector := leaderlessConnector{attempts: make(chan struct{}, 8)}
	pool := openTransactionSQL(connector, true)
	defer pool.Close()
	owner := pool.Driver().(*transactionSQLConnector)
	BoundConnectsForStop(pool, time.Now().Add(-time.Minute), time.Now().Add(-time.Second))
	owner.stop.leaderless.Store(true)
	for range 5 {
		began := time.Now()
		_, err := owner.Connect(context.Background())
		if !errors.Is(err, ErrStopNotSent) {
			t.Fatalf("a search given up before it began returned %v, want ErrStopNotSent", err)
		}
		if took := time.Since(began); took > 100*time.Millisecond {
			t.Fatalf("a search given up before it began took %s", took)
		}
	}
	if len(connector.attempts) != 0 {
		t.Fatalf("%d attempts were made for searches given up before they began", len(connector.attempts))
	}
}

// A search the stop gives up while the client's call has not returned
// returns at the cut. The client's call finishes on its own; a connection it
// still returns is closed, and clears the mark that the cluster has no
// leader.
func TestBoundConnectsForStopLeavesASlowAttemptBehindAndClosesItsConnection(t *testing.T) {
	answer := make(chan struct{})
	closed := make(chan struct{})
	owner := &transactionSQLConnector{Connector: slowAttempt{answer: answer, closed: closed}}
	owner.stop.retry = 100 * time.Millisecond
	owner.stop.Begin(time.Now().Add(-time.Minute), time.Now().Add(time.Hour))
	owner.stop.leaderless.Store(true)
	began := time.Now()
	_, err := owner.Connect(context.Background())
	if !errors.Is(err, ErrStopNotSent) {
		t.Fatalf("a search given up while the client waited returned %v, want ErrStopNotSent", err)
	}
	if took := time.Since(began); took > 100*time.Millisecond+400*time.Millisecond {
		t.Fatalf("the search took %s, want its retry", took)
	}
	if !owner.stop.leaderless.Load() {
		t.Fatal("the mark was cleared before any answer")
	}
	close(answer) // the member answers late, with a connection
	select {
	case <-closed:
	case <-time.After(5 * time.Second):
		t.Fatal("the connection the client returned after the cut was not closed")
	}
	for deadline := time.Now().Add(5 * time.Second); owner.stop.leaderless.Load(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("a connection returned after the cut did not clear the mark")
		}
	}
}

// slowAttempt is the client's call when the stop cuts it after the leader
// was found and while the database was being opened on it: the call does
// not return at the cut, and still returns a connection. (Cut while it is
// still looking for the leader, go-dqlite returns an error, not a
// connection, once it looks at its context.)
type slowAttempt struct {
	answer, closed chan struct{}
	entered        chan struct{}
}

func (a slowAttempt) Connect(context.Context) (driver.Conn, error) {
	if a.entered != nil {
		select {
		case a.entered <- struct{}{}:
		default:
		}
	}
	<-a.answer
	return closingConn{closed: a.closed}, nil
}

func (slowAttempt) Driver() driver.Driver { return nil }

type closingConn struct{ closed chan struct{} }

func (closingConn) Prepare(string) (driver.Stmt, error) { return nil, errors.New("not native") }
func (c closingConn) Close() error                      { close(c.closed); return nil }
func (closingConn) Begin() (driver.Tx, error)           { return nil, errors.New("not native") }

// A connection the client returns after the end, for a search cut before it,
// is closed but leaves the mark set: after the end the mark is never
// cleared, so the stop makes no second probe for it.
func TestBoundConnectsForStopKeepsTheMarkForAConnectionReturnedAfterTheEnd(t *testing.T) {
	answer := make(chan struct{})
	closed := make(chan struct{})
	owner := &transactionSQLConnector{Connector: slowAttempt{answer: answer, closed: closed}}
	owner.stop.retry = 100 * time.Millisecond
	end := time.Now().Add(400 * time.Millisecond)
	owner.stop.Begin(time.Now().Add(-time.Minute), end)
	owner.stop.leaderless.Store(true)
	if _, err := owner.Connect(context.Background()); !errors.Is(err, ErrStopNotSent) {
		t.Fatalf("a search given up while the client waited returned %v, want ErrStopNotSent", err)
	}
	time.Sleep(time.Until(end) + stopPoll)
	close(answer) // the member answers after the end, with a connection
	select {
	case <-closed:
	case <-time.After(5 * time.Second):
		t.Fatal("the connection the client returned after the end was not closed")
	}
	if !owner.stop.leaderless.Load() {
		t.Fatal("a connection returned after the end cleared the mark")
	}
}

// A search the caller ends itself, with no stop begun, still waits for the
// client and returns the client's own result, not ErrStopNotSent.
func TestBoundConnectsForStopLeavesTheCallersOwnEndToTheClient(t *testing.T) {
	answer := make(chan struct{})
	closed := make(chan struct{})
	owner := &transactionSQLConnector{Connector: slowAttempt{answer: answer, closed: closed}}
	ctx, cancel := context.WithCancel(context.Background())
	returned := make(chan error, 1)
	go func() {
		conn, err := owner.Connect(ctx)
		if conn != nil {
			_ = conn.Close()
		}
		returned <- err
	}()
	cancel()
	select {
	case err := <-returned:
		t.Fatalf("Connect returned %v before the client did", err)
	case <-time.After(4 * stopPoll):
	}
	close(answer)
	select {
	case err := <-returned:
		if errors.Is(err, ErrStopNotSent) {
			t.Fatalf("the caller's own end was reported as the stop's: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Connect did not return after the client did")
	}
}

// A stop completes while a client call it left behind is still blocked: the
// call holds no slot of the pool, so the reads after it get a connection
// slot, are given up at once after the end without reaching the client, and
// the pool has nothing open or in use. One abandoned call per search: only
// the search that was running at the cut ever reached the client, and the
// searches after the end made no call, so the total is the number of cuts
// that found a search with the client.
func TestBoundConnectsForStopCompletesWhileAnAbandonedCallIsStillBlocked(t *testing.T) {
	client := &blockedClient{release: make(chan struct{})}
	defer close(client.release)
	pool := openTransactionSQL(client, true)
	defer pool.Close()
	pool.SetMaxOpenConns(1) // the local scheduling pool's size
	stop := &pool.Driver().(*transactionSQLConnector).stop
	stop.grace, stop.retry = time.Hour, time.Hour
	end := time.Now().Add(300 * time.Millisecond)
	BoundConnectsForStop(pool, end.Add(-time.Hour), end)
	const reads = 5
	for i := range reads {
		began := time.Now()
		rows, err := pool.QueryContext(context.Background(), "SELECT 1")
		if err == nil {
			_ = rows.Close()
		}
		if !errors.Is(err, ErrStopNotSent) {
			t.Fatalf("read %d returned %v, want ErrStopNotSent", i, err)
		}
		if took := time.Since(began); i > 0 && took > 2*stopPoll {
			t.Fatalf("read %d after the end took %s, want given up at once", i, took)
		}
	}
	if time.Since(end) > time.Second {
		t.Fatalf("the reads ended %s after the end", time.Since(end))
	}
	if calls := client.calls.Load(); calls != 1 {
		t.Fatalf("%d searches reached the client, want only the one running at the cut", calls)
	}
	if client.returned.Load() {
		t.Fatal("the abandoned call returned: the test proves nothing about a blocked one")
	}
	if stats := pool.Stats(); stats.InUse != 0 || stats.OpenConnections != 0 {
		t.Fatalf("the pool holds connections for the abandoned call: %+v", stats)
	}
}

// blockedClient is a client call that neither watches its context nor
// returns until released, as an attempt of the unpatched client waiting on a
// member that does not answer.
type blockedClient struct {
	release  chan struct{}
	calls    atomic.Int32
	returned atomic.Bool
}

func (c *blockedClient) Connect(context.Context) (driver.Conn, error) {
	c.calls.Add(1)
	<-c.release
	c.returned.Store(true)
	return nil, errors.New("no leader")
}

func (*blockedClient) Driver() driver.Driver { return nil }

// When a stop has begun (or begins while waiting), a caller-canceled leader
// search must abandon a blocked database client call immediately rather than
// stalling shutdown on the client's backoff or attempt timeout, must free its
// pool slot and close any late connection, and must not falsely mark the
// cluster leaderless (GWKS-776).
func TestBoundConnectsForStopAbandonsCallerCanceledSearchDuringStop(t *testing.T) {
	t.Run("stop_already_begun", func(t *testing.T) {
		answer := make(chan struct{})
		closed := make(chan struct{})
		entered := make(chan struct{}, 1)
		var releaseOnce sync.Once
		releaseAnswer := func() { releaseOnce.Do(func() { close(answer) }) }
		t.Cleanup(releaseAnswer)

		owner := &transactionSQLConnector{Connector: slowAttempt{answer: answer, closed: closed, entered: entered}}
		owner.stop.grace, owner.stop.retry = time.Hour, time.Hour
		owner.stop.Begin(time.Now().Add(time.Hour), time.Now().Add(time.Hour))

		ctx, cancel := context.WithCancel(context.Background())
		returned := make(chan error, 1)
		go func() {
			conn, err := owner.Connect(ctx)
			if conn != nil {
				_ = conn.Close()
			}
			returned <- err
		}()
		select {
		case <-entered:
		case <-time.After(2 * time.Second):
			t.Fatal("slowAttempt.Connect did not start")
		}
		began := time.Now()
		cancel()
		select {
		case err := <-returned:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("Connect = %v, want context.Canceled", err)
			}
			if errors.Is(err, ErrStopNotSent) {
				t.Fatalf("caller-canceled Connect reported ErrStopNotSent: %v", err)
			}
			if took := time.Since(began); took > 2*stopPoll {
				t.Fatalf("Connect took %s after cancel during stop, want immediate abandonment", took)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("Connect stayed blocked on client after caller cancel during stop")
		}
		if owner.stop.leaderless.Load() {
			t.Fatal("caller-canceled search during stop falsely marked leaderless")
		}
		releaseAnswer()
		select {
		case <-closed:
		case <-time.After(2 * time.Second):
			t.Fatal("late connection from abandoned caller-canceled Connect was not closed")
		}
	})

	t.Run("stop_begins_after_caller_cancel", func(t *testing.T) {
		answer := make(chan struct{})
		closed := make(chan struct{})
		entered := make(chan struct{}, 1)
		var releaseOnce sync.Once
		releaseAnswer := func() { releaseOnce.Do(func() { close(answer) }) }
		t.Cleanup(releaseAnswer)

		owner := &transactionSQLConnector{Connector: slowAttempt{answer: answer, closed: closed, entered: entered}}
		owner.stop.grace, owner.stop.retry = time.Hour, time.Hour

		ctx, cancel := context.WithCancel(context.Background())
		returned := make(chan error, 1)
		go func() {
			conn, err := owner.Connect(ctx)
			if conn != nil {
				_ = conn.Close()
			}
			returned <- err
		}()
		select {
		case <-entered:
		case <-time.After(2 * time.Second):
			t.Fatal("slowAttempt.Connect did not start")
		}
		cancel()
		// Before stop begins, Connect waits for the client as before.
		select {
		case err := <-returned:
			t.Fatalf("Connect returned %v before stop began", err)
		case <-time.After(3 * stopPoll):
		}

		began := time.Now()
		owner.stop.Begin(time.Now().Add(time.Hour), time.Now().Add(time.Hour))
		select {
		case err := <-returned:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("Connect = %v, want context.Canceled", err)
			}
			if took := time.Since(began); took > 2*stopPoll {
				t.Fatalf("Connect took %s after Begin, want immediate abandonment", took)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("Connect stayed blocked on client after stop began")
		}
		if owner.stop.leaderless.Load() {
			t.Fatal("caller-canceled search abandoned on stop begin falsely marked leaderless")
		}
		releaseAnswer()
		select {
		case <-closed:
		case <-time.After(2 * time.Second):
			t.Fatal("late connection was not closed")
		}
	})

	t.Run("already_canceled_during_stop", func(t *testing.T) {
		client := &blockedClient{release: make(chan struct{})}
		defer close(client.release)
		owner := &transactionSQLConnector{Connector: client}
		owner.stop.grace, owner.stop.retry = time.Hour, time.Hour
		owner.stop.Begin(time.Now().Add(time.Hour), time.Now().Add(time.Hour))

		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		conn, err := owner.Connect(ctx)
		if conn != nil {
			_ = conn.Close()
		}
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Connect = %v, want context.Canceled", err)
		}
		if calls := client.calls.Load(); calls != 0 {
			t.Fatalf("already-canceled Connect during stop made %d client calls, want 0", calls)
		}
	})
}

// Cluster-wide pools (normal, read, readiness) share one StopDeadline and the
// local scheduling pool observes its leaderless mark one-way: once normal cuts
// past the stop end, read, readiness, and local all give up immediately with
// zero extra client probes; conversely, local cutting does not poison normal
// or read (GWKS-776).
func TestBoundConnectsForStopSharesLeaderlessAcrossClusterPoolsAndOneWayToLocal(t *testing.T) {
	t.Run("cluster_leaderless_cuts_read_readiness_and_local_at_once", func(t *testing.T) {
		normalClient := &blockedClient{release: make(chan struct{})}
		localClient := &blockedClient{release: make(chan struct{})}
		defer close(normalClient.release)
		defer close(localClient.release)

		clusterStop := &StopDeadline{grace: time.Hour, retry: time.Hour}
		localStop := &StopDeadline{grace: time.Hour, retry: time.Hour, cluster: clusterStop}
		normal := openTransactionSQLWithStop(normalClient, true, clusterStop)
		read := openTransactionSQLWithStop(normalClient, false, clusterStop)
		readiness := openTransactionSQLWithStop(normalClient, false, clusterStop)
		local := openTransactionSQLWithStop(localClient, false, localStop)
		defer func() {
			_ = normal.Close()
			_ = read.Close()
			_ = readiness.Close()
			_ = local.Close()
		}()

		end := time.Now().Add(150 * time.Millisecond)
		BoundConnectsForStop(normal, end.Add(-time.Hour), end)
		BoundConnectsForStop(read, end.Add(-time.Hour), end)
		BoundConnectsForStop(local, end.Add(-time.Hour), end)

		// First search on normal cuts at end and marks clusterStop leaderless.
		if _, err := normal.QueryContext(context.Background(), "SELECT 1"); !errors.Is(err, ErrStopNotSent) {
			t.Fatalf("normal query = %v, want ErrStopNotSent", err)
		}
		// read, readiness, and local must all fail immediately without reaching clients.
		for _, tc := range []struct {
			name string
			pool *sql.DB
		}{
			{"read", read},
			{"readiness", readiness},
			{"local", local},
		} {
			began := time.Now()
			_, err := tc.pool.QueryContext(context.Background(), "SELECT 1")
			if !errors.Is(err, ErrStopNotSent) {
				t.Fatalf("%s query = %v, want ErrStopNotSent", tc.name, err)
			}
			if took := time.Since(began); took > 2*stopPoll {
				t.Fatalf("%s query after cluster leaderless took %s, want immediate failure", tc.name, took)
			}
		}
		if got := normalClient.calls.Load(); got != 1 {
			t.Fatalf("normalClient calls = %d, want 1", got)
		}
		if got := localClient.calls.Load(); got != 0 {
			t.Fatalf("localClient calls = %d, want 0", got)
		}
	})

	t.Run("local_leaderless_does_not_poison_cluster_pools", func(t *testing.T) {
		normalClient := &blockedClient{release: make(chan struct{})}
		localClient := &blockedClient{release: make(chan struct{})}
		defer close(normalClient.release)
		defer close(localClient.release)

		clusterStop := &StopDeadline{grace: time.Hour, retry: time.Hour}
		localStop := &StopDeadline{grace: time.Hour, retry: time.Hour, cluster: clusterStop}
		normal := openTransactionSQLWithStop(normalClient, true, clusterStop)
		local := openTransactionSQLWithStop(localClient, false, localStop)
		defer func() {
			_ = normal.Close()
			_ = local.Close()
		}()

		past := time.Now().Add(-time.Millisecond)
		BoundConnectsForStop(normal, past.Add(-time.Hour), past)
		BoundConnectsForStop(local, past.Add(-time.Hour), past)

		if _, err := local.QueryContext(context.Background(), "SELECT 1"); !errors.Is(err, ErrStopNotSent) {
			t.Fatalf("local query = %v, want ErrStopNotSent", err)
		}
		// normal must still run its StopEndProbe rather than failing immediately.
		began := time.Now()
		if _, err := normal.QueryContext(context.Background(), "SELECT 1"); !errors.Is(err, ErrStopNotSent) {
			t.Fatalf("normal query = %v, want ErrStopNotSent", err)
		}
		if took := time.Since(began); took < StopEndProbe/2 {
			t.Fatalf("normal query after local-only leaderless took %s, want StopEndProbe (%s)", took, StopEndProbe)
		}
		if got := normalClient.calls.Load(); got != 1 {
			t.Fatalf("normalClient calls = %d, want 1", got)
		}
	})
}
