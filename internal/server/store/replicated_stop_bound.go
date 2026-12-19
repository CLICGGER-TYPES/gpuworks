package store

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"gorm.io/gorm"

	"gpuworks.ai/gpuworks/internal/server/cluster"
)

// ErrStopWriteNotSent is the error of a write a stopping member gave up
// while it waited for a database leader (cluster.ErrStopNotSent): it never
// reached a leader, so it was not made. The next start recovers what it
// would have recorded from the state the cluster holds (ADR 0112, decision
// 9). It is joined with the database client's own error.
var ErrStopWriteNotSent = errors.New("not sent: the member is stopping and found no database leader for the write")

// ErrStopWriteOutcomeUnknown is the error of a write of a stopping member
// whose commit lost its connection or its leader on the round trip: the
// leader may have appended it, and it may still commit, now or when a later
// leader takes office. A caller must neither take it as made nor make it
// again: a write that adds (usage, counters) would then count twice (ADR
// 0112, decision 9). It is joined with the database client's own error.
var ErrStopWriteOutcomeUnknown = errors.New("outcome unknown: the member is stopping and the write's commit lost the database leader; it may still commit")

// stopCallClass is what a call a stopping member gave up was for. ADR 0112
// decision 9 names the writes a stop without a majority gives up; the class
// lets the per-call lines and the stop's summary tell the metering writer's
// final token write, which every member makes as it stops, from the rest.
// It is carried by the call's context (withStopCallClass), set by the Store
// method that makes the call, never parsed from a statement.
type stopCallClass uint8

const (
	// stopCallOther is every call no Store method classes otherwise: the
	// leadership term's writes, and the reads and writes of the workers.
	stopCallOther stopCallClass = iota
	// stopCallFinalUsage is the metering writer's final token write
	// (FlushTokenUsage with TokenFlush.Final), which marks the writer done.
	stopCallFinalUsage
	stopCallClasses
)

func (c stopCallClass) String() string {
	if c == stopCallFinalUsage {
		return "final_usage"
	}
	return "other"
}

type stopCallClassKey struct{}

// withStopCallClass classes the calls made with ctx, for a stop that gives
// them up.
func withStopCallClass(ctx context.Context, class stopCallClass) context.Context {
	return context.WithValue(ctx, stopCallClassKey{}, class)
}

func stopCallClassOf(ctx context.Context) stopCallClass {
	if ctx == nil {
		return stopCallOther
	}
	if class, ok := ctx.Value(stopCallClassKey{}).(stopCallClass); ok && class < stopCallClasses {
		return class
	}
	return stopCallOther
}

// stopOutcomes is what a stopping member's pools record about the calls the
// stop gave up, by class, for the one summary the Store logs when it closes.
type stopOutcomes struct {
	begun   atomic.Bool
	byClass [stopCallClasses]stopCounts
}

type stopCounts struct {
	notSentWrite atomic.Uint64
	notSentRead  atomic.Uint64
	unknown      atomic.Uint64
}

// classify returns err as a stopping member's caller should see it, and logs
// it. write is a call that writes; committing is a call whose failure may
// come after the leader appended the write (a COMMIT, or a write outside a
// transaction, which commits on its own); class is what the call was for.
// Outside a stop, and for any error that is the database's own answer, err
// is returned as it is.
func (g *writerGuard) classify(err error, write, committing bool, class stopCallClass, statement string) error {
	if g == nil || err == nil || !g.stopped.begun.Load() {
		return err
	}
	if class >= stopCallClasses {
		class = stopCallOther
	}
	counts := &g.stopped.byClass[class]
	log := g.logger()
	switch {
	case errors.Is(err, cluster.ErrStopNotSent):
		if !write {
			counts.notSentRead.Add(1)
			log.Debug("a read of the stopping member was not sent: no database leader before its stop deadline", "class", class.String(), "statement", statement, "err", err)
			return err
		}
		counts.notSentWrite.Add(1)
		log.Warn("a write of the stopping member was not sent: no database leader before its stop deadline", "class", class.String(), "statement", statement, "err", err)
		return fmt.Errorf("%w: %w", ErrStopWriteNotSent, err)
	case write && committing && lostOnTheWay(err):
		counts.unknown.Add(1)
		log.Warn("the outcome of a write of the stopping member is unknown: its commit lost the database leader and may still commit", "class", class.String(), "statement", statement, "err", err)
		return fmt.Errorf("%w: %w", ErrStopWriteOutcomeUnknown, err)
	}
	return err
}

// lostOnTheWay is a failure that says nothing about whether the leader took
// the statement: the connection or the leader went away (the client reports
// a lost leadership as a bad connection), or the caller's context ended
// while it waited for the answer.
func lostOnTheWay(err error) bool {
	var network net.Error
	return errors.Is(err, driver.ErrBadConn) || errors.Is(err, context.Canceled) ||
		errors.Is(err, context.DeadlineExceeded) || errors.Is(err, io.EOF) ||
		errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, net.ErrClosed) ||
		errors.As(err, &network)
}

// reportStop logs, once the Store closes after a stop, how many calls the
// stop gave up, so one line says what the stop did not record: the totals
// over every class, and the final token writes among them.
func (g *writerGuard) reportStop() {
	if g == nil || !g.stopped.begun.Load() {
		return
	}
	var writes, reads, unknown uint64
	for i := range g.stopped.byClass {
		counts := &g.stopped.byClass[i]
		writes += counts.notSentWrite.Load()
		reads += counts.notSentRead.Load()
		unknown += counts.unknown.Load()
	}
	if writes+reads+unknown == 0 {
		return
	}
	final := &g.stopped.byClass[stopCallFinalUsage]
	g.logger().Warn("the stopping member gave up database calls it could not complete without a database leader",
		"writes_not_sent", writes, "writes_outcome_unknown", unknown, "reads_not_sent", reads,
		"final_usage_writes_not_sent", final.notSentWrite.Load(), "final_usage_writes_outcome_unknown", final.unknown.Load())
}

// BoundForStop begins a requested stop for the Store's replicated pools:
// from the deadline on, a call that waits for a database leader (a leader
// search, or the writer admission queue) is given up, the ones already
// waiting included, and fails with ErrStopWriteNotSent for a write; no
// such wait lasts past end (cluster.StopDeadline). A call on a connection to
// a leader is never cut, so with a majority every write the stop makes is
// made. A member calls it when a requested stop begins, before it stops its
// work. A Store that is not replicated has no such wait and ignores it.
func (s *Store) BoundForStop(deadline, end time.Time) {
	if s == nil || s.storeState == nil || s.writerGuard == nil {
		return
	}
	s.writerGuard.stopped.begun.Store(true)
	pools, _ := rawPools(s.db, s.readDB, s.schedulingDB)
	for _, pool := range pools {
		cluster.BoundConnectsForStop(pool, deadline, end)
	}
}

// StopBegun reports whether BoundForStop has been called: the Store then
// serves no new Run of its member.
func (s *Store) StopBegun() bool {
	return s != nil && s.writerGuard != nil && s.writerGuard.stopped.begun.Load()
}

// stopClassifiedTx is a transaction of a replicated pool whose commit a
// stopping member classifies (writerGuard.classify). Its statements run on
// the connection it began on, which the stop never cuts.
type stopClassifiedTx struct {
	stopBoundTxPool
	guard *writerGuard
	write bool
	// class is the class of the context the transaction began with.
	class stopCallClass
	// releaseConn returns a bounded-acquisition *sql.Conn to its pool once
	// the transaction completes (Commit or Rollback).
	releaseConn func()
	releaseOnce sync.Once
}

// stopBoundTxPool is what a replicated pool's transaction is: a plain, a
// read-only or a checked one.
type stopBoundTxPool interface {
	gorm.ConnPool
	Commit() error
	Rollback() error
}

func (t *stopClassifiedTx) Commit() error {
	if t.releaseConn != nil {
		defer t.releaseOnce.Do(t.releaseConn)
	}
	return clusterAnswer(t.phase(phaseCommit), t.guard.classify(t.stopBoundTxPool.Commit(), t.write, true, t.class, "COMMIT"))
}

func (t *stopClassifiedTx) Rollback() error {
	if t.releaseConn != nil {
		defer t.releaseOnce.Do(t.releaseConn)
	}
	return t.stopBoundTxPool.Rollback()
}

// ExecContext and QueryContext are statements inside the transaction: its
// COMMIT was not sent, so a lost connection there committed nothing.
func (t *stopClassifiedTx) ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error) {
	result, err := t.stopBoundTxPool.ExecContext(ctx, query, args...)
	return result, clusterAnswer(t.phase(phaseStatement), err)
}

func (t *stopClassifiedTx) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	rows, err := t.stopBoundTxPool.QueryContext(ctx, query, args...)
	return rows, clusterAnswer(t.phase(phaseStatement), err)
}

// phase is the phase of a statement of the transaction: every statement of a
// read-only one is a read.
func (t *stopClassifiedTx) phase(write statementPhase) statementPhase {
	if !t.write {
		return phaseRead
	}
	return write
}

func (g *writerGuard) logger() *slog.Logger {
	if g != nil {
		if log := g.log.Load(); log != nil {
			return log
		}
	}
	return slog.Default()
}
