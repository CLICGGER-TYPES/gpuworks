//go:build linux && dqlite

package cluster

import (
	"context"
	"database/sql/driver"
	"errors"
	"net"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/canonical/go-dqlite/v3/client"
	dqlitedriver "github.com/canonical/go-dqlite/v3/driver"

	"gpuworks.ai/gpuworks/internal/server/cluster/identity"
	"gpuworks.ai/gpuworks/internal/server/cluster/storagetier"
)

// A leaderConnTracker closes open SQL connections to the previous leader as
// soon as IdentityEpoch advances (unblocking in-flight reads/writes waiting on
// a paused old leader), leaves connections to the new leader intact, and
// closes nothing on same-leader observation jitter (ADR 0147 decision 10.3,
// GWKS-927).
func TestLeaderConnTrackerClosesOnlyOldLeaderOnIdentityChange(t *testing.T) {
	start := time.Unix(3000, 0)
	l := newNodeLeadership(start)
	l.foundOtherIdentity(start.Add(10*time.Millisecond), 1, "127.0.0.1:9001")
	tracker := newLeaderConnTracker(l)

	var peers []net.Conn
	t.Cleanup(func() {
		for _, p := range peers {
			_ = p.Close()
		}
	})
	dial := tracker.dialFunc(func(_ context.Context, _ string) (net.Conn, error) {
		clientEnd, serverEnd := net.Pipe()
		peers = append(peers, serverEnd)
		return clientEnd, nil
	})

	oldConn, err := dial(t.Context(), "127.0.0.1:9001")
	if err != nil {
		t.Fatalf("dial old leader: %v", err)
	}
	defer oldConn.Close()
	newConn, err := dial(t.Context(), "127.0.0.1:9002")
	if err != nil {
		t.Fatalf("dial new leader: %v", err)
	}
	defer newConn.Close()

	// Simulate an in-flight protocol.recv blocked waiting for old leader 1.
	readDone := make(chan error, 1)
	go func() {
		var buf [8]byte
		_, rerr := oldConn.Read(buf[:])
		readDone <- rerr
	}()

	// Same-leader observation jitter (1 -> lost -> 1) must close NOTHING.
	l.lost(start.Add(100*time.Millisecond), false)
	l.foundOtherIdentity(start.Add(150*time.Millisecond), 1, "127.0.0.1:9001")
	select {
	case rerr := <-readDone:
		t.Fatalf("same-leader jitter closed connection: %v", rerr)
	case <-time.After(50 * time.Millisecond):
	}
	if tracker.count() != 2 {
		t.Fatalf("tracked connections after jitter = %d, want 2", tracker.count())
	}

	// Genuine leader change (1 -> 2) immediately closes old leader 1's conn
	// while keeping new leader 2's conn open.
	l.foundOtherIdentity(start.Add(200*time.Millisecond), 2, "127.0.0.1:9002")
	select {
	case rerr := <-readDone:
		if rerr == nil {
			t.Fatal("old leader Read returned nil after stale close")
		}
	case <-time.After(time.Second):
		t.Fatal("old leader Read stayed blocked after genuine leader change")
	}
	if tracker.count() != 1 {
		t.Fatalf("tracked connections after change to leader 2 = %d, want 1", tracker.count())
	}
	// Verify newConn is still usable (not closed).
	if err := newConn.SetDeadline(time.Now().Add(time.Millisecond)); err != nil {
		t.Fatalf("new leader connection was unexpectedly closed: %v", err)
	}
}

// A Connect stuck inside go-dqlite's retry backoff wakes immediately when a
// leadership edge (NodeLeader.Epoch) arrives with a known leader, refreshes
// its connector on IdentityEpoch advance, and completes without waiting out
// the driver's backoff sleep (ADR 0147 decision 10.2, GWKS-927).
func TestTransactionSQLConnectorRestartsLeaderSearchOnLeadershipEdge(t *testing.T) {
	start := time.Unix(3000, 0)
	l := newNodeLeadership(start)
	l.foundOtherIdentity(start.Add(10*time.Millisecond), 1, "127.0.0.1:9001")
	l.lost(start.Add(50*time.Millisecond), false)

	slowEntered := make(chan struct{}, 1)
	slowRelease := make(chan struct{})
	var releaseOnce sync.Once
	releaseSlow := func() { releaseOnce.Do(func() { close(slowRelease) }) }
	t.Cleanup(releaseSlow)

	slowConnector := connectorFunc(func(_ context.Context) (driver.Conn, error) {
		select {
		case slowEntered <- struct{}{}:
		default:
		}
		// Ignore ctx, like go-dqlite's Rican7/retry time.Sleep(1s) backoff.
		<-slowRelease
		return nil, errors.New("stale backoff ended")
	})

	errFreshLeaderReached := errors.New("fresh connector reached new leader")
	var freshOpens atomic.Int32
	freshFactory := func() (driver.Connector, error) {
		freshOpens.Add(1)
		return connectorFunc(func(context.Context) (driver.Conn, error) {
			return nil, errFreshLeaderReached
		}), nil
	}

	pool := openTransactionSQLWithLeadership(slowConnector, freshFactory, false, nil, l)
	defer pool.Close()
	owner := pool.Driver().(*transactionSQLConnector)

	done := make(chan error, 1)
	go func() {
		_, err := owner.Connect(t.Context())
		done <- err
	}()

	select {
	case <-slowEntered:
	case <-time.After(2 * time.Second):
		t.Fatal("initial slow Connect did not enter")
	}

	// New leader 2 is elected while Connect is sleeping in slow backoff.
	began := time.Now()
	l.foundOtherIdentity(start.Add(100*time.Millisecond), 2, "127.0.0.1:9002")

	select {
	case err := <-done:
		if !errors.Is(err, errFreshLeaderReached) {
			t.Fatalf("Connect = %v, want %v", err, errFreshLeaderReached)
		}
		if took := time.Since(began); took > 500*time.Millisecond {
			t.Fatalf("Connect took %s after leader edge, want immediate restart", took)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Connect stayed stuck in slow backoff after leader edge")
	}
	if freshOpens.Load() != 1 {
		t.Fatalf("freshConnector calls = %d, want 1", freshOpens.Load())
	}
}

type connectorFunc func(context.Context) (driver.Conn, error)

func (f connectorFunc) Connect(ctx context.Context) (driver.Conn, error) { return f(ctx) }
func (f connectorFunc) Driver() driver.Driver                            { return nil }

// When the leader's gpuworks-dqlite helper process is SIGSTOPped and the
// surviving 2/3 majority elects a new leader, an in-flight SQL read on a
// surviving follower (already sent on a pooled connection to the paused old
// leader) must unblock on the leader change and succeed on the new leader
// while the old leader is STILL paused — never waiting until SIGCONT
// (GWKS-927).
func TestPausedLeaderHelperUnblocksInFlightQueriesOnNewLeader(t *testing.T) {
	requireDatabaseHelper(t)
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()

	trust, policy, fixtures := authorizedDatabaseFixtures(t, 3)
	dbs := make([]*Database, 3)
	for i := range fixtures {
		fixtures[i].config.StorageTier = storagetier.Standard
		if i > 0 {
			fixtures[i].config.Seeds = []string{fixtures[0].config.Address}
		}
		if err := identity.PublishTransportPolicy(fixtures[i].policyPath, 0, policy); err != nil {
			t.Fatal(err)
		}
		dbs[i] = openAuthorizedFixture(t, ctx, trust, fixtures[i])
	}
	conversionWait(t, ctx, "all 3 members are voters", func() bool {
		members, err := dbs[0].Members(ctx)
		if err != nil || len(members) != 3 {
			return false
		}
		for _, m := range members {
			if m.Role != "voter" {
				return false
			}
		}
		return true
	})

	// Identify the current leader and a surviving follower.
	var leaderIdx, followerIdx int
	conversionWait(t, ctx, "stable initial leader", func() bool {
		l, err := dbs[0].Leader(ctx)
		if err != nil || l.ID == 0 {
			return false
		}
		leaderIdx, followerIdx = -1, -1
		for i, db := range dbs {
			if db.ID == l.ID {
				leaderIdx = i
			} else if followerIdx < 0 {
				followerIdx = i
			}
		}
		return leaderIdx >= 0 && followerIdx >= 0
	})
	leaderDB := dbs[leaderIdx]
	followerDB := dbs[followerIdx]
	leaderPID := leaderDB.helperProcessPID()
	if leaderPID <= 0 {
		t.Fatalf("leader helperProcessPID = %d, want > 0", leaderPID)
	}

	// Warm the follower's Read pool so it holds an open idle connection to the
	// current leader, and verify its nodeLeadership knows the initial leader.
	var one int
	if err := followerDB.Read.QueryRowContext(ctx, "SELECT 1").Scan(&one); err != nil || one != 1 {
		t.Fatalf("warm follower read: val=%d err=%v", one, err)
	}
	conversionWait(t, ctx, "follower observes initial leader", func() bool {
		st := followerDB.NodeLeader()
		return st.Known && st.LeaderID == leaderDB.ID
	})

	// Pause the leader's database helper process with SIGSTOP. Always SIGCONT
	// in cleanup so the helper can shut down cleanly.
	paused := true
	resumeLeader := func() {
		if paused {
			paused = false
			_ = syscall.Kill(leaderPID, syscall.SIGCONT)
		}
	}
	t.Cleanup(resumeLeader)
	if err := syscall.Kill(leaderPID, syscall.SIGSTOP); err != nil {
		t.Fatalf("SIGSTOP leader helper pid=%d: %v", leaderPID, err)
	}

	// Immediately issue a query on the follower's Read pool: it picks the warm
	// connection pointing at the SIGSTOPped old leader and blocks in recv until
	// the surviving 2/3 majority elects a new leader and IdentityEpoch closes
	// the stale connection.
	queryStarted := time.Now()
	queryDone := make(chan error, 1)
	go func() {
		// Retry once on ErrBadConn / transient leader-change just like
		// store.replicatedWriterPool does for reads.
		var val int
		var err error
		for range 5 {
			err = followerDB.Read.QueryRowContext(ctx, "SELECT 1").Scan(&val)
			if err == nil && val == 1 {
				queryDone <- nil
				return
			}
			time.Sleep(20 * time.Millisecond)
		}
		queryDone <- err
	}()

	// Wait for the query to finish WHILE the old leader is STILL SIGSTOPped!
	select {
	case err := <-queryDone:
		took := time.Since(queryStarted)
		if err != nil {
			t.Fatalf("follower read failed while old leader paused (%s): %v", took, err)
		}
		if !paused {
			t.Fatal("test bug: leader was resumed before query completed")
		}
		if took > 5*time.Second {
			t.Fatalf("follower read took %s while old leader paused, want < 5s (W)", took)
		}
		t.Logf("follower read unblocked and succeeded on new leader in %s while old leader remained SIGSTOPped", took.Round(time.Millisecond))
	case <-time.After(10 * time.Second):
		t.Fatal("follower read stayed hung waiting on SIGSTOPped old leader even after new leader election")
	}

	// Confirm the follower now sees a different leader with IdentityEpoch > 0.
	if st := followerDB.NodeLeader(); !st.Known || st.LeaderID == leaderDB.ID || st.IdentityEpoch == 0 {
		t.Fatalf("follower NodeLeader after election = %+v, want new leader != %d with IdentityEpoch > 0", st, leaderDB.ID)
	}
	resumeLeader()
}

// A connection dialed to the new leader BEFORE IdentityEpoch advances must
// stay valid (not falsely invalidated) and commit an already-begun transaction
// cleanly once IdentityEpoch advances to that leader (GWKS-927 review #2).
func TestNewLeaderConnectionOpenedBeforeIdentityEpochAdvanceStaysValidAndCommits(t *testing.T) {
	requireDatabaseHelper(t)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()

	db := contentionDatabase(t)
	if _, err := db.SQL.ExecContext(ctx, "CREATE TABLE IF NOT EXISTS early_new_leader (id INTEGER PRIMARY KEY AUTOINCREMENT, v TEXT)"); err != nil {
		t.Fatalf("create table: %v", err)
	}

	// Leadership initially believes old leader 999 leads, while the pool dials
	// the real helper (simulating a connection that already reached the new
	// leader before nodeLeadership observed the change).
	start := time.Unix(5000, 0)
	l := newNodeLeadership(start)
	l.foundOtherIdentity(start.Add(10*time.Millisecond), 999, "127.0.0.1:1")
	tracker := newLeaderConnTracker(l)

	var dialCount atomic.Int32
	trackedDial := tracker.dialFunc(func(dctx context.Context, addr string) (net.Conn, error) {
		dialCount.Add(1)
		return dialMember(dctx, nil, addr)
	})
	seeds := client.NewInmemNodeStore()
	if err := seeds.Set(ctx, []client.NodeInfo{{ID: db.ID, Address: db.Address}}); err != nil {
		t.Fatal(err)
	}
	drv, err := dqlitedriver.New(seeds, dqlitedriver.WithDialFunc(trackedDial))
	if err != nil {
		t.Fatal(err)
	}
	openConn := func() (driver.Connector, error) { return drv.OpenConnector("contention.db") }
	connector, err := openConn()
	if err != nil {
		t.Fatal(err)
	}
	pool := openTransactionSQLWithLeadership(connector, openConn, true, nil, l)
	pool.SetMaxOpenConns(1)
	defer pool.Close()

	// Begin a write transaction before IdentityEpoch advances.
	tx, err := BeginWriterTransaction(ctx, pool, nil)
	if err != nil {
		t.Fatalf("BeginWriterTransaction: %v", err)
	}
	if _, err := tx.ExecContext(ctx, "INSERT INTO early_new_leader(v) VALUES ('before-epoch')"); err != nil {
		_ = tx.Rollback()
		t.Fatalf("insert before epoch advance: %v", err)
	}
	dialsBefore := dialCount.Load()

	// Now IdentityEpoch advances to db.ID / db.Address (the connection's actual peer).
	l.foundOtherIdentity(start.Add(50*time.Millisecond), db.ID, db.Address)
	if st := l.state(); st.IdentityEpoch != 1 || st.LeaderAddress != db.Address {
		t.Fatalf("state after advance = %+v, want IdentityEpoch=1 LeaderAddress=%s", st, db.Address)
	}

	// The open transaction must commit cleanly (not fail with ErrBadConn).
	if err := tx.Commit(); err != nil {
		t.Fatalf("Commit after IdentityEpoch advanced to same peer failed: %v", err)
	}
	// The pooled connection must still be valid and reused without redialing.
	var count int
	if err := pool.QueryRowContext(ctx, "SELECT COUNT(*) FROM early_new_leader").Scan(&count); err != nil || count != 1 {
		t.Fatalf("count = %d err = %v, want 1", count, err)
	}
	if got := dialCount.Load(); got != dialsBefore {
		t.Fatalf("connection already pointing at new leader was discarded and redialed: dials %d -> %d", dialsBefore, got)
	}
}

// trackedLeaderConn wraps bare net.ErrClosed in *net.OpError on Read, Write,
// and stale-dial errors so go-dqlite's driverError maps it to driver.ErrBadConn
// and store/database/sql loss and retry paths classify it uniformly (GWKS-927 review #3).
func TestTrackedLeaderConnWrapsNetErrClosedInOpError(t *testing.T) {
	c1, c2 := net.Pipe()
	defer c2.Close()
	// Simulate crypto/tls returning bare net.ErrClosed on Read/Write after close.
	tc := &trackedLeaderConn{Conn: bareClosedConn{Conn: c1}, address: "127.0.0.1:9001"}
	_ = tc.Close()

	var buf [4]byte
	_, rerr := tc.Read(buf[:])
	var rop *net.OpError
	if !errors.As(rerr, &rop) || rop.Op != "read" || !errors.Is(rerr, net.ErrClosed) {
		t.Fatalf("Read on closed trackedLeaderConn = %T(%v), want *net.OpError(read) wrapping net.ErrClosed", rerr, rerr)
	}
	_, werr := tc.Write(buf[:])
	var wop *net.OpError
	if !errors.As(werr, &wop) || wop.Op != "write" || !errors.Is(werr, net.ErrClosed) {
		t.Fatalf("Write on closed trackedLeaderConn = %T(%v), want *net.OpError(write) wrapping net.ErrClosed", werr, werr)
	}

	// Stale dial racing an IdentityEpoch advance also returns *net.OpError(dial).
	start := time.Unix(5000, 0)
	l := newNodeLeadership(start)
	l.foundOtherIdentity(start.Add(10*time.Millisecond), 1, "127.0.0.1:9001")
	tracker := newLeaderConnTracker(l)
	dial := tracker.dialFunc(func(context.Context, string) (net.Conn, error) {
		// Advance leadership to member 2 while dialing member 1.
		l.foundOtherIdentity(start.Add(20*time.Millisecond), 2, "127.0.0.1:9002")
		a, b := net.Pipe()
		_ = b.Close()
		return a, nil
	})
	_, derr := dial(t.Context(), "127.0.0.1:9001")
	var dop *net.OpError
	if !errors.As(derr, &dop) || dop.Op != "dial" || !errors.Is(derr, net.ErrClosed) {
		t.Fatalf("stale dial err = %T(%v), want *net.OpError(dial) wrapping net.ErrClosed", derr, derr)
	}
}

type bareClosedConn struct{ net.Conn }

func (bareClosedConn) Read([]byte) (int, error)  { return 0, net.ErrClosed }
func (bareClosedConn) Write([]byte) (int, error) { return 0, net.ErrClosed }
