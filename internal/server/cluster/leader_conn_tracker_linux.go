//go:build linux && dqlite

package cluster

import (
	"context"
	"crypto/tls"
	"database/sql"
	"database/sql/driver"
	"errors"
	"net"
	"sync"
	"sync/atomic"
	"time"
)

// identityEpochState returns the current IdentityEpoch and currently known
// leader address (empty when unknown).
func (l *nodeLeadership) identityEpochState() (uint64, string) {
	if l == nil {
		return 0, ""
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.identityEpoch, l.leaderAddr
}

type dialedConnSlotKey struct{}

// dialedConnSlot captures every trackedLeaderConn dialed during one
// connector.Connect attempt so transactionSQLConn can bind to the single
// winning wire that remains open after go-dqlite closes probe/loser sockets.
type dialedConnSlot struct {
	mu    sync.Mutex
	conns []*trackedLeaderConn
}

func (s *dialedConnSlot) record(conn *trackedLeaderConn) {
	if s == nil || conn == nil {
		return
	}
	s.mu.Lock()
	s.conns = append(s.conns, conn)
	s.mu.Unlock()
}

func (s *dialedConnSlot) winner() *trackedLeaderConn {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var open *trackedLeaderConn
	for _, conn := range s.conns {
		if !conn.isClosed() {
			if open != nil {
				// Unexpected multiple open wires; fall back to epoch-based check.
				return nil
			}
			open = conn
		}
	}
	return open
}

// leaderConnTracker tracks open SQL transport connections by dialed member
// address and closes stale connections pointing at a previous leader whenever
// nodeLeadership advances IdentityEpoch (ADR 0147 decision 10.3). Same-leader
// observation jitter never advances IdentityEpoch and closes nothing.
type leaderConnTracker struct {
	leadership *nodeLeadership

	mu    sync.Mutex
	conns map[*trackedLeaderConn]struct{}
}

func newLeaderConnTracker(leadership *nodeLeadership) *leaderConnTracker {
	t := &leaderConnTracker{
		leadership: leadership,
		conns:      make(map[*trackedLeaderConn]struct{}),
	}
	if leadership != nil {
		leadership.addIdentityObserver(func(_ uint64, leaderAddr string, identityEpoch uint64) {
			t.closeStale(leaderAddr, identityEpoch)
		})
	}
	return t
}

func (t *leaderConnTracker) dialFunc(base func(context.Context, string) (net.Conn, error)) func(context.Context, string) (net.Conn, error) {
	return func(ctx context.Context, address string) (net.Conn, error) {
		var dialEpoch uint64
		if t.leadership != nil {
			dialEpoch, _ = t.leadership.identityEpochState()
		}
		raw, err := base(ctx, address)
		if err != nil {
			return nil, wrapClosedOpError("dial", err)
		}
		if t.leadership != nil {
			if curEpoch, curAddr := t.leadership.identityEpochState(); curEpoch != dialEpoch && (curAddr == "" || curAddr != address) {
				_ = closeTransportConn(raw)
				return nil, &net.OpError{Op: "dial", Net: "tcp", Err: net.ErrClosed}
			}
		}
		conn := &trackedLeaderConn{
			Conn:    raw,
			tracker: t,
			address: address,
			epoch:   dialEpoch,
		}
		t.mu.Lock()
		t.conns[conn] = struct{}{}
		t.mu.Unlock()
		// Re-check after registration in case an identity observer ran between
		// the pre-check and locking t.mu.
		if t.leadership != nil {
			if curEpoch, curAddr := t.leadership.identityEpochState(); curEpoch != dialEpoch && (curAddr == "" || curAddr != address) {
				_ = conn.Close()
				return nil, &net.OpError{Op: "dial", Net: "tcp", Err: net.ErrClosed}
			}
		}
		if slot, _ := ctx.Value(dialedConnSlotKey{}).(*dialedConnSlot); slot != nil {
			slot.record(conn)
		}
		return conn, nil
	}
}

func (t *leaderConnTracker) unregister(conn *trackedLeaderConn) {
	t.mu.Lock()
	delete(t.conns, conn)
	t.mu.Unlock()
}

func (t *leaderConnTracker) closeStale(newLeaderAddr string, newEpoch uint64) {
	t.mu.Lock()
	var stale []*trackedLeaderConn
	for conn := range t.conns {
		if (newLeaderAddr != "" && conn.address != newLeaderAddr) || (newLeaderAddr == "" && conn.epoch < newEpoch) {
			stale = append(stale, conn)
			delete(t.conns, conn)
		}
	}
	t.mu.Unlock()
	for _, conn := range stale {
		_ = conn.Close()
	}
}

func (t *leaderConnTracker) count() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return len(t.conns)
}

type trackedLeaderConn struct {
	net.Conn
	tracker   *leaderConnTracker
	address   string
	epoch     uint64
	closed    atomic.Bool
	closeOnce sync.Once
	closeErr  error
}

func (c *trackedLeaderConn) isClosed() bool {
	return c != nil && c.closed.Load()
}

// Read and Write normalize bare net.ErrClosed into *net.OpError so go-dqlite's
// driverError uniformly translates stale-closed wires to driver.ErrBadConn and
// store/database/sql retry and loss classification treat them consistently.
func (c *trackedLeaderConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	return n, wrapClosedOpError("read", err)
}

func (c *trackedLeaderConn) Write(p []byte) (int, error) {
	n, err := c.Conn.Write(p)
	return n, wrapClosedOpError("write", err)
}

func (c *trackedLeaderConn) Close() error {
	c.closeOnce.Do(func() {
		c.closed.Store(true)
		if c.tracker != nil {
			c.tracker.unregister(c)
		}
		c.closeErr = closeTransportConn(c.Conn)
	})
	return c.closeErr
}

// closeTransportConn closes the underlying socket before (*tls.Conn).Close so
// closeNotify fails immediately rather than blocking up to 5 s on a paused
// peer while roleTracker.mu is held, while swallowing the resulting duplicate
// net.ErrClosed so pool shutdown remains idempotent.
func closeTransportConn(conn net.Conn) error {
	if tc, ok := conn.(*tls.Conn); ok {
		netErr := tc.NetConn().Close()
		_ = conn.Close()
		if errors.Is(netErr, net.ErrClosed) {
			return nil
		}
		return netErr
	}
	err := conn.Close()
	if errors.Is(err, net.ErrClosed) {
		return nil
	}
	return err
}

func wrapClosedOpError(op string, err error) error {
	if err == nil {
		return nil
	}
	var opErr *net.OpError
	if errors.As(err, &opErr) {
		return err
	}
	if errors.Is(err, net.ErrClosed) {
		return &net.OpError{Op: op, Net: "tcp", Err: err}
	}
	return err
}

// openTransactionSQLWithLeadership is openTransactionSQLWithStop wired to
// nodeLeadership so Connect restarts stalled leader searches on NodeLeader
// Epoch edges and refreshes the underlying go-dqlite connector (clearing its
// cached LeaderTracker) on genuine IdentityEpoch changes (ADR 0147 decisions
// 10.2 and 10.3).
func openTransactionSQLWithLeadership(connector driver.Connector, freshConnector func() (driver.Connector, error), admission bool, stop *StopDeadline, leadership *nodeLeadership) *sql.DB {
	var initEpoch uint64
	if leadership != nil {
		initEpoch, _ = leadership.identityEpochState()
	}
	owner := &transactionSQLConnector{
		Connector:              connector,
		freshConnector:         freshConnector,
		connectorIdentityEpoch: initEpoch,
		sharedStop:             stop,
		leadership:             leadership,
	}
	if admission {
		owner.writer = make(chan struct{}, 1)
	}
	return sql.OpenDB(owner)
}

func (c *transactionSQLConnector) currentConnector() (driver.Connector, uint64) {
	c.connMu.Lock()
	defer c.connMu.Unlock()
	if c.leadership == nil {
		return c.Connector, 0
	}
	idEpoch, _ := c.leadership.identityEpochState()
	if c.freshConnector != nil && c.connectorIdentityEpoch != idEpoch {
		if fresh, err := c.freshConnector(); err == nil && fresh != nil {
			c.Connector = fresh
			c.connectorIdentityEpoch = idEpoch
		}
	}
	return c.Connector, idEpoch
}

func (c *transactionSQLConnector) connectWithLeadershipEdge(ctx context.Context) (driver.Conn, error) {
	callerCtx := poolConnCallerContext(ctx)
	started, deadline, hasWait := activeAdmissionWait(callerCtx)
	if hasWait && callerCtx.Err() == nil && !time.Now().Before(deadline) {
		return nil, databaseBusyError("connect", time.Since(started), context.DeadlineExceeded)
	}
	waitCtx := callerCtx
	if hasWait {
		var cancelWait context.CancelFunc
		waitCtx, cancelWait = context.WithDeadline(callerCtx, deadline)
		defer cancelWait()
	}
	stop := c.stopDeadline()
	search, done, cut := stop.boundLeaderWait(waitCtx, true)
	if cut() {
		done()
		return nil, notSent(errSearchNotBegun)
	}
	if err := callerCtx.Err(); err != nil && stop.Begun() {
		done()
		return nil, err
	}
	sem := c.connectSem()

	type answer struct {
		conn driver.Conn
		err  error
		wire *trackedLeaderConn
	}
	var got answer
	var connIdentityEpoch uint64

attemptLoop:
	for {
		select {
		case sem <- struct{}{}:
		default:
			select {
			case sem <- struct{}{}:
			case <-search.Done():
				done()
				if cut() {
					return nil, notSent(errSearchAbandoned)
				}
				if hasWait && callerCtx.Err() == nil && (waitCtx.Err() != nil || !time.Now().Before(deadline)) {
					return nil, databaseBusyError("connect", time.Since(started), context.DeadlineExceeded)
				}
				return nil, callerCtx.Err()
			}
		}

		seenState, edgeCh := c.leadership.stateAndWatch()
		seenEpoch := seenState.Epoch
		connector, attemptIdentityEpoch := c.currentConnector()
		connIdentityEpoch = attemptIdentityEpoch
		slot := &dialedConnSlot{}
		attemptCtx, cancelAttempt := context.WithCancel(context.WithValue(search, dialedConnSlotKey{}, slot))
		answered := make(chan answer, 1)
		go func() {
			defer func() { <-sem }()
			conn, err := connector.Connect(attemptCtx)
			var wire *trackedLeaderConn
			if err == nil {
				wire = slot.winner()
			}
			answered <- answer{conn: conn, err: err, wire: wire}
		}()
		abandonAttempt := func() {
			cancelAttempt()
			go func() {
				if late := <-answered; late.conn != nil {
					_ = late.conn.Close()
					stop.foundLeader()
				}
			}()
		}

		for {
			select {
			case got = <-answered:
				cancelAttempt()
				if got.err != nil && search.Err() == nil && c.leadership != nil {
					if st := c.leadership.state(); st.Epoch != seenEpoch && st.Known {
						continue attemptLoop
					}
				}
				break attemptLoop
			case <-edgeCh:
				if c.leadership == nil {
					edgeCh = nil
					continue
				}
				var st NodeLeader
				st, edgeCh = c.leadership.stateAndWatch()
				if st.Known && st.Epoch != seenEpoch && search.Err() == nil {
					// A leader edge arrived while this search was sleeping in
					// driver backoff or dialing a stale leader (ADR 0147
					// decision 10.2). Abandon this attempt and start a fresh
					// search immediately.
					abandonAttempt()
					continue attemptLoop
				}
				seenEpoch = st.Epoch
			case <-search.Done():
				cancelAttempt()
				if cut() {
					done()
					abandonAttempt()
					return nil, notSent(errSearchAbandoned)
				}
				if hasWait && callerCtx.Err() == nil && (waitCtx.Err() != nil || !time.Now().Before(deadline)) {
					done()
					abandonAttempt()
					return nil, databaseBusyError("connect", time.Since(started), context.DeadlineExceeded)
				}
				// The caller's own end: outside a stop, wait for the client as
				// it always has; once the member is stopping, abandon a client
				// call that outlives the canceled caller so shutdown drains on
				// time without setting leaderless.
				select {
				case got = <-answered:
				default:
					select {
					case got = <-answered:
					case <-stop.begunSignal():
						done()
						abandonAttempt()
						return nil, callerCtx.Err()
					}
				}
				break attemptLoop
			}
		}
	}

	conn, err := got.conn, got.err
	ended := search.Err() != nil
	done()
	if err != nil && cut() {
		return nil, notSent(err)
	}
	if err != nil && hasWait && callerCtx.Err() == nil && (waitCtx.Err() != nil || !time.Now().Before(deadline)) {
		return nil, databaseBusyError("connect", time.Since(started), context.DeadlineExceeded)
	}
	if err == nil || !ended {
		// The search ended on an answer (a connection, or an error of the
		// leader's own), not on its context: there is a leader, whatever an
		// earlier search concluded. A connection proves it even when the
		// stop cut the search in the moment it returned.
		stop.foundLeader()
	}
	return wrapTransactionSQLConnWithLeadership(conn, err, c.leadership, connIdentityEpoch, got.wire)
}
