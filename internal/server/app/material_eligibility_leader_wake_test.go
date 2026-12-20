//go:build linux && dqlite

package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/url"
	"os"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	dqlitedriver "github.com/canonical/go-dqlite/v3/driver"
	"gorm.io/gorm"

	"gpuworks.ai/gpuworks/internal/server/cluster"
	"gpuworks.ai/gpuworks/internal/server/store"
)

type testLeaderWatch struct {
	mu    sync.Mutex
	state cluster.NodeLeader
	ch    chan struct{}
}

func newTestLeaderWatch(initial cluster.NodeLeader) *testLeaderWatch {
	return &testLeaderWatch{state: initial, ch: make(chan struct{})}
}

func (w *testLeaderWatch) watch() (cluster.NodeLeader, <-chan struct{}) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.state, w.ch
}

func (w *testLeaderWatch) set(next cluster.NodeLeader) {
	w.mu.Lock()
	w.state = next
	old := w.ch
	w.ch = make(chan struct{})
	w.mu.Unlock()
	close(old)
}

// GWKS-966: a failed or interrupted material proof must retry promptly once a
// new database leader is observed rather than sleeping the full stretched
// retry interval (e.g. 6.8 s on slow-storage@170ms).
func TestMaterialEligibilityRetriesPromptlyOnLeaderChange(t *testing.T) {
	const longInterval = 5 * time.Second

	t.Run("wakes retry wait when new leader is elected", func(t *testing.T) {
		watch := newTestLeaderWatch(cluster.NodeLeader{Known: false, Epoch: 1, IdentityEpoch: 1})
		firstFailed := make(chan struct{}, 1)
		secondStarted := make(chan time.Time, 1)
		var calls atomic.Int32
		e := newMaterialEligibility(nil, func(ctx context.Context) (bool, error) {
			switch calls.Add(1) {
			case 1:
				firstFailed <- struct{}{}
				return false, dqlitedriver.ErrNoAvailableLeader
			case 2:
				secondStarted <- time.Now()
				return true, nil
			default:
				<-ctx.Done()
				return false, ctx.Err()
			}
		}, longInterval)
		e.setLeaderWatch(watch.watch)

		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan struct{})
		go func() { defer close(done); e.Run(ctx) }()
		defer func() { cancel(); <-done }()

		select {
		case <-firstFailed:
		case <-time.After(2 * time.Second):
			t.Fatal("initial proof did not run")
		}
		// Give Run a moment to enter waitRetry, then announce the new leader.
		time.Sleep(30 * time.Millisecond)
		electedAt := time.Now()
		watch.set(cluster.NodeLeader{Known: true, Epoch: 2, IdentityEpoch: 2})

		select {
		case started := <-secondStarted:
			if gap := started.Sub(electedAt); gap > time.Second {
				t.Fatalf("retry after leader election took %s, want immediate retry well below %s", gap, longInterval)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("proof worker did not wake promptly after leader election")
		}
	})

	t.Run("retries immediately when leader changed while proof was in flight", func(t *testing.T) {
		watch := newTestLeaderWatch(cluster.NodeLeader{Known: true, Epoch: 1, IdentityEpoch: 1})
		entered := make(chan struct{}, 1)
		release := make(chan struct{})
		secondStarted := make(chan time.Time, 1)
		var calls atomic.Int32
		e := newMaterialEligibility(nil, func(ctx context.Context) (bool, error) {
			switch calls.Add(1) {
			case 1:
				entered <- struct{}{}
				<-release
				return false, io.EOF
			case 2:
				secondStarted <- time.Now()
				return true, nil
			default:
				<-ctx.Done()
				return false, ctx.Err()
			}
		}, longInterval)
		e.setLeaderWatch(watch.watch)

		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan struct{})
		go func() { defer close(done); e.Run(ctx) }()
		defer func() { cancel(); <-done }()

		select {
		case <-entered:
		case <-time.After(2 * time.Second):
			t.Fatal("first proof did not start")
		}
		// New leader is observed while the first proof is still in flight.
		watch.set(cluster.NodeLeader{Known: true, Epoch: 2, IdentityEpoch: 2})
		finishedAt := time.Now()
		close(release)

		select {
		case started := <-secondStarted:
			if gap := started.Sub(finishedAt); gap > time.Second {
				t.Fatalf("retry after in-flight leader change took %s, want immediate retry well below %s", gap, longInterval)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("proof worker slept retry interval despite leader change during in-flight proof")
		}
	})

	t.Run("leader loss without a new leader does not wake early", func(t *testing.T) {
		const interval = 250 * time.Millisecond
		watch := newTestLeaderWatch(cluster.NodeLeader{Known: true, Epoch: 1, IdentityEpoch: 1})
		firstFailed := make(chan time.Time, 1)
		secondStarted := make(chan time.Time, 1)
		var calls atomic.Int32
		e := newMaterialEligibility(nil, func(ctx context.Context) (bool, error) {
			switch calls.Add(1) {
			case 1:
				firstFailed <- time.Now()
				return false, dqlitedriver.ErrNoAvailableLeader
			case 2:
				secondStarted <- time.Now()
				<-ctx.Done()
				return false, ctx.Err()
			default:
				<-ctx.Done()
				return false, ctx.Err()
			}
		}, interval)
		e.setLeaderWatch(watch.watch)

		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan struct{})
		go func() { defer close(done); e.Run(ctx) }()
		defer func() { cancel(); <-done }()

		failedAt := <-firstFailed
		time.Sleep(20 * time.Millisecond)
		// Leader lost (Known: false) must not trigger a tight retry spin.
		watch.set(cluster.NodeLeader{Known: false, Epoch: 2, IdentityEpoch: 1})

		select {
		case started := <-secondStarted:
			if gap := started.Sub(failedAt); gap < interval*2/3 {
				t.Fatalf("leaderless transition woke retry early: gap=%s interval=%s", gap, interval)
			}
		case <-time.After(3 * interval):
			t.Fatal("retry never fired on ticker")
		}
	})

	t.Run("member refusal does not wake early on leader change", func(t *testing.T) {
		const interval = 250 * time.Millisecond
		watch := newTestLeaderWatch(cluster.NodeLeader{Known: true, Epoch: 1, IdentityEpoch: 1})
		firstFailed := make(chan time.Time, 1)
		secondStarted := make(chan time.Time, 1)
		var calls atomic.Int32
		e := newMaterialEligibility(nil, func(ctx context.Context) (bool, error) {
			switch calls.Add(1) {
			case 1:
				firstFailed <- time.Now()
				return false, store.ErrClusterAdmissionRejected
			case 2:
				secondStarted <- time.Now()
				<-ctx.Done()
				return false, ctx.Err()
			default:
				<-ctx.Done()
				return false, ctx.Err()
			}
		}, interval)
		e.setLeaderWatch(watch.watch)

		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan struct{})
		go func() { defer close(done); e.Run(ctx) }()
		defer func() { cancel(); <-done }()

		failedAt := <-firstFailed
		time.Sleep(20 * time.Millisecond)
		watch.set(cluster.NodeLeader{Known: true, Epoch: 2, IdentityEpoch: 2})

		select {
		case started := <-secondStarted:
			if gap := started.Sub(failedAt); gap < interval*2/3 {
				t.Fatalf("member refusal woke early on leader change: gap=%s interval=%s", gap, interval)
			}
		case <-time.After(3 * interval):
			t.Fatal("member refusal retry never fired on ticker")
		}
	})
}

// GWKS-966: transient database errors caused by a killed leader helper or
// failover (SQLITE_INTERRUPT, lost TCP connection, exact checkpoint busy,
// peer-request EOF) must be treated as unanswered / undecided rather than
// closing business admission as material_check_rejected or latching a negative
// proof verdict, while arbitrary non-checkpoint SQLITE_BUSY and bare non-peer
// EOF/UnexpectedEOF keep their closing / finding contracts.
func TestFailoverDatabaseErrorsStayUndecidedInReplicationAndProof(t *testing.T) {
	reset := &net.OpError{Op: "read", Net: "tcp", Err: os.NewSyscallError("read", syscall.ECONNRESET)}
	brokenPipe := &net.OpError{Op: "write", Net: "tcp", Err: os.NewSyscallError("write", syscall.EPIPE)}
	interrupted := dqlitedriver.Error{Code: 9, Message: "interrupted"}
	busy := dqlitedriver.Error{Code: dqlitedriver.ErrBusy, Message: "database is locked"}
	peerEOF := fmt.Errorf("probe material member 2: %w", &url.Error{Op: "Post", URL: "https://member/_cluster", Err: io.EOF})
	peerUnexpectedEOF := fmt.Errorf("probe material member 2: %w", &url.Error{Op: "Post", URL: "https://member/_cluster", Err: io.ErrUnexpectedEOF})

	t.Run("replication pass treats failover database errors as non-closing", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			err  error
			want materialPassOutcome
		}{
			{"sqlite_interrupt", fmt.Errorf("grant membership: %w", interrupted), passPendingUndecided},
			{"tcp_reset", fmt.Errorf("read manifest: %w", reset), passPendingUndecided},
			{"broken_pipe", fmt.Errorf("read manifest: %w", brokenPipe), passPendingUndecided},
			{"checkpoint_busy", fmt.Errorf("grant membership: %w", checkpointBusyFixture()), passPendingCheckpoint},
			{"peer_request_eof", peerEOF, passPendingUnreachable},
			{"peer_request_unexpected_eof", peerUnexpectedEOF, passPendingUnreachable},
		} {
			if got := materialPassOutcomeOf(tc.err); got != tc.want {
				t.Errorf("%s: materialPassOutcomeOf = %q, want %q", tc.name, got, tc.want)
			}
			if materialReplicationFailureInvalidates(tc.err) {
				t.Errorf("%s: failover database error invalidated eligibility", tc.name)
			}
			joined := errors.Join(tc.err, errMaterialTransferDigestMismatch)
			if got := materialPassOutcomeOf(joined); got != passVerdict || !materialReplicationFailureInvalidates(joined) {
				t.Errorf("%s joined with verdict: outcome=%q invalidates=%v, want closing verdict", tc.name, got, materialReplicationFailureInvalidates(joined))
			}
		}

		// Arbitrary SQLITE_BUSY, bare non-peer EOF/UnexpectedEOF, file I/O
		// errors, corrupt DB, missing rows, refusals, and cancellation still close.
		for _, tc := range []struct {
			name string
			err  error
		}{
			{"arbitrary_sqlite_busy", fmt.Errorf("grant membership: %w", busy)},
			{"bare_eof", fmt.Errorf("read maintenance phase: %w", io.EOF)},
			{"bare_unexpected_eof", fmt.Errorf("read manifest: %w", io.ErrUnexpectedEOF)},
			{"file_timed_out", &fs.PathError{Op: "read", Path: "master.key", Err: syscall.ETIMEDOUT}},
			{"file_reset", &fs.PathError{Op: "read", Path: "master.key", Err: syscall.ECONNRESET}},
			{"db_corrupt", dqlitedriver.Error{Code: 11, Message: "database disk image is malformed"}},
			{"db_failure", dqlitedriver.Error{Code: 3, Message: "permission denied"}},
			{"admission_rejected", store.ErrClusterAdmissionRejected},
			{"record_not_found", gorm.ErrRecordNotFound},
			{"canceled", context.Canceled},
		} {
			if !materialReplicationFailureInvalidates(tc.err) {
				t.Errorf("%s: closing error was treated as non-closing (%q)", tc.name, materialPassOutcomeOf(tc.err))
			}
		}
	})

	t.Run("candidate proof treats failover database errors as unanswered", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			err  error
		}{
			{"unexpected_eof", fmt.Errorf("read manifest: %w", io.ErrUnexpectedEOF)},
			{"tcp_reset", fmt.Errorf("read manifest: %w", reset)},
			{"sqlite_interrupt", fmt.Errorf("grant membership: %w", interrupted)},
			{"sqlite_busy", fmt.Errorf("grant membership: %w", busy)},
			{"checkpoint_busy", fmt.Errorf("grant membership: %w", checkpointBusyFixture())},
		} {
			ready, err := materialReadinessFailure(t.Context(), tc.err)
			if ready || !store.ProofUnanswered.Unanswered(err) {
				t.Errorf("%s: materialReadinessFailure = (%t, %v), want unanswered", tc.name, ready, err)
			}
		}

		// Bare EOF and definitive findings still return (false, nil).
		for _, tc := range []struct {
			name string
			err  error
		}{
			{"bare_eof", fmt.Errorf("read manifest: %w", io.EOF)},
			{"file_unexpected_eof", &fs.PathError{Op: "read", Path: "master.key", Err: io.ErrUnexpectedEOF}},
			{"db_corrupt", dqlitedriver.Error{Code: 11, Message: "database disk image is malformed"}},
			{"db_failure", dqlitedriver.Error{Code: 3, Message: "constraint"}},
			{"record_not_found", gorm.ErrRecordNotFound},
		} {
			ready, err := materialReadinessFailure(t.Context(), tc.err)
			if ready || err != nil {
				t.Errorf("%s: materialReadinessFailure = (%t, %v), want (false, nil)", tc.name, ready, err)
			}
		}
	})
}
