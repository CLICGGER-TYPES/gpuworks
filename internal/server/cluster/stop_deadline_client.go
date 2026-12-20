package cluster

import (
	"context"
	"errors"
	"fmt"
)

// notSent marks err as a wait for a leader the stop gave up.
func notSent(err error) error {
	return fmt.Errorf("%w: %w", ErrStopNotSent, err)
}

// errSearchAbandoned is what a leader search the stop gave up while the
// client was still searching returns; the client's call finishes on its own.
var errSearchAbandoned = errors.New("leader search given up while the database client was still searching")

// errSearchNotBegun is why a leader search the stop had already given up
// before it began made no attempt.
var errSearchNotBegun = errors.New("no leader search made: the stop already found no database leader")

// boundLeaderClientCall runs fn (a go-dqlite client.FindLeader + RPC call such
// as Database.Leader or Database.Members) bounded by d once a requested member
// stop begins (ADR 0112 decision 9, GWKS-905).
//
// Like transactionSQLConnector.Connect, go-dqlite's client.FindLeader sleeps
// its backoff between attempts without watching ctx.Done() and on the
// unpatched client lets an in-flight attempt run to its own timeout. Bounding
// it here guarantees that leader observation, term supervision, and membership
// lookups cannot stall business generation shutdown past its stop bound when a
// member stops as majority is lost.
//
// fn must close any client it opens before returning (e.g. defer c.Close()) so
// an abandoned call releases its connection cleanly with no race.
func boundLeaderClientCall[T any](ctx context.Context, d *StopDeadline, sem chan struct{}, fn func(context.Context) (T, error)) (T, error) {
	var zero T
	if d == nil {
		return fn(ctx)
	}
	search, done, cut := d.boundLeaderWait(ctx, true)
	if cut() {
		done()
		return zero, notSent(errSearchNotBegun)
	}
	if err := ctx.Err(); err != nil && d.Begun() {
		done()
		return zero, err
	}
	if sem != nil {
		select {
		case sem <- struct{}{}:
		default:
			select {
			case sem <- struct{}{}:
			case <-search.Done():
				done()
				if cut() {
					return zero, notSent(errSearchAbandoned)
				}
				return zero, ctx.Err()
			}
		}
	}
	type answer struct {
		val T
		err error
	}
	answered := make(chan answer, 1)
	go func() {
		if sem != nil {
			defer func() { <-sem }()
		}
		val, err := fn(search)
		answered <- answer{val: val, err: err}
	}()
	abandon := func() {
		done()
		go func() {
			if late := <-answered; late.err == nil {
				d.foundLeader()
			}
		}()
	}
	var got answer
	select {
	case got = <-answered:
	case <-search.Done():
		if cut() {
			abandon()
			return zero, notSent(errSearchAbandoned)
		}
		// Caller's context ended: outside a stop wait for fn as before; once
		// the member is stopping, abandon a client call that outlives the
		// canceled caller so shutdown drains on time without setting
		// leaderless.
		select {
		case got = <-answered:
		default:
			select {
			case got = <-answered:
			case <-d.begunSignal():
				abandon()
				return zero, ctx.Err()
			}
		}
	}
	done()
	if got.err != nil && cut() {
		return zero, notSent(got.err)
	}
	if got.err == nil {
		d.foundLeader()
	}
	return got.val, got.err
}
