package benchexec

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"sync"
	"time"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/auth"
	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/memberdata"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// CancelTimeout bounds how long a cancellation waits for a server execution
// to stop before it is reported as unconfirmed.
const CancelTimeout = 10 * time.Second

// Wake timing of the admission loop (ADR 0124 decision 4).
const (
	// coalesce merges the changes that wake the loop into one round.
	coalesce = 500 * time.Millisecond
	// expiryTick runs a round without any change, only for the wait limit.
	expiryTick = 30 * time.Second
)

// NodeSync pushes a node its desired state, which lists the runs it executes.
type NodeSync interface {
	SyncNode(uuid string) error
}

// Deps is what the executor needs from the server.
type Deps struct {
	Store *store.Store
	Bus   *bus.Bus
	// NodeSync tells a load origin node its admitted runs; nil skips it.
	NodeSync NodeSync
	// Secretbox decrypts a run's stored endpoint key.
	Secretbox *auth.Secretbox
	// ArtifactDir is where server executions write per-request detail.
	ArtifactDir string
	// Tokenizers resolves the tokenizer file a server execution opens
	// (benchrun.Run.TokenizerFile). Its zero value opens references as
	// written.
	Tokenizers TokenizerFiles
	// Materials keeps published server-origin detail files in this member's
	// canonical material copies and replica index before a point row commits
	// their name (ADR 0148 decision 4). Nil on a single server.
	Materials *memberdata.Materials
	// MetricsIngest, when set, receives process samples for the TSDB.
	MetricsIngest func(node string, samples []proto.MetricSample)
	// Transport is the guarded outbound transport external load goes through.
	Transport func() http.RoundTripper
	// LoopbackURL is the address this server reaches its own gateway on.
	LoopbackURL func() string
	// GatewayCredential asks the gateway's own authentication about a
	// credential stored for it (ADR 0124, 2026-12-04 amendment): nil when it
	// would be accepted, a *CredentialRefused when it would be refused, any
	// other error when it cannot be checked now. Nil checks nothing.
	GatewayCredential func(bearer string) error
	// Overlap is how long a previous leader's term may still claim a run
	// after this term began: leaderFreshness plus the term drain limit.
	Overlap func() time.Duration
	Log     *slog.Logger
}

// Executor admits queued runs and executes server-origin runs, one leader
// term at a time. It holds no state of its own beyond a pointer to the term
// in progress, so a cancellation can find the term's executions.
type Executor struct {
	d Deps

	mu      sync.Mutex
	current *term
}

// New builds the executor; RunTerm starts its work.
func New(d Deps) *Executor {
	if d.Log == nil {
		d.Log = slog.Default()
	}
	if d.Transport == nil {
		d.Transport = func() http.RoundTripper { return http.DefaultTransport }
	}
	if d.Overlap == nil {
		d.Overlap = func() time.Duration { return 0 }
	}
	if d.Store != nil {
		d.Store.SetBenchmarkVerdictFunc(ComputeVerdict)
	}
	return &Executor{d: d}
}

// errCanceledByUser is the cause of an execution a cancellation stopped; an
// execution whose term ended has the term's cause instead.
var errCanceledByUser = errors.New("benchmark canceled")

// term is the executor's state for one leader term: the executions it
// started. It is created when the term begins and dropped when it returns.
type term struct {
	ctx    context.Context
	writes store.BenchmarkExecutionWrites
	wg     sync.WaitGroup

	mu         sync.Mutex
	executions map[uint]*execution
}

type execution struct {
	cancel context.CancelCauseFunc
	done   chan struct{}
}

// RunTerm does the executor's work for one leader term (ADR 0124 decision
// 6): fail what earlier terms left running, start the admitted server runs,
// admit, then keep admitting and executing as runs change, until ctx ends.
// It returns once every execution it started has returned.
func (e *Executor) RunTerm(ctx context.Context) {
	t := &term{ctx: ctx, writes: e.d.Store.BenchmarkExecutionWrites(ctx), executions: map[uint]*execution{}}
	// Subscribe first, so no change between the sweeps below and the loop
	// is missed.
	var events <-chan bus.Event
	if e.d.Bus != nil {
		sub := e.d.Bus.Subscribe(256, "benchmark", "instance")
		defer sub.Close()
		events = sub.C()
	}
	e.setTerm(t)
	defer func() {
		e.setTerm(nil)
		t.wg.Wait()
	}()

	if failed, err := t.writes.FailInterrupted(nil, true); err != nil {
		e.d.Log.Warn("benchmark term start: fail interrupted runs", "err", err)
	} else if len(failed) > 0 {
		e.d.Log.Info("benchmark term start: failed runs an earlier term left running", "runs", failed)
	}
	e.startPending(t)
	if e.admit(t) {
		e.startPending(t)
	}

	overlap := time.NewTimer(e.d.Overlap())
	defer overlap.Stop()
	expiry := time.NewTicker(expiryTick)
	defer expiry.Stop()
	wake := time.NewTimer(coalesce)
	wake.Stop()
	armed, starts := false, false
	for {
		select {
		case <-ctx.Done():
			return
		case ev := <-events:
			if ev.Topic == "benchmark" {
				e.stopIfCanceled(t, ev.Key)
				// A run created straight into pending, or admitted by
				// another loop, waits for a claim.
				starts = starts || ev.Reason == "created" || ev.Reason == "admitted"
			}
			if !armed {
				wake.Reset(coalesce)
				armed = true
			}
		case <-wake.C:
			armed = false
			if e.admit(t) || starts {
				e.startPending(t)
			}
			starts = false
		case <-expiry.C:
			// Also the backstop for a creation whose event was merged
			// into a later one.
			e.admit(t)
			e.startPending(t)
		case <-overlap.C:
			// A previous term may have claimed a run until its context
			// ended, at most one overlap after this term began; what it
			// left running is failed now, once.
			if failed, err := t.writes.FailInterrupted(t.executing(), false); err != nil {
				e.d.Log.Warn("benchmark overlap sweep", "err", err)
			} else if len(failed) > 0 {
				e.d.Log.Info("benchmark overlap sweep: failed runs a previous term claimed", "runs", failed)
			}
		}
	}
}

func (e *Executor) setTerm(t *term) {
	e.mu.Lock()
	e.current = t
	e.mu.Unlock()
}

func (e *Executor) currentTerm() *term {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.current
}

// startPending claims and starts every admitted server-origin run this term
// is not executing yet.
func (e *Executor) startPending(t *term) {
	runs, err := t.writes.PendingServerRuns()
	if err != nil {
		if t.ctx.Err() == nil {
			e.d.Log.Warn("list admitted server benchmark runs", "err", err)
		}
		return
	}
	for i := range runs {
		if t.ctx.Err() != nil {
			return
		}
		run := &runs[i]
		claimed, err := t.writes.Claim(run.ID)
		if err != nil || !claimed {
			continue
		}
		t.start(e, run)
	}
}

func (t *term) start(e *Executor, run *store.BenchmarkRun) {
	ctx, cancel := context.WithCancelCause(t.ctx)
	ex := &execution{cancel: cancel, done: make(chan struct{})}
	t.mu.Lock()
	t.executions[run.ID] = ex
	t.mu.Unlock()
	t.wg.Add(1)
	go func() {
		defer t.wg.Done()
		defer func() {
			cancel(nil)
			t.mu.Lock()
			delete(t.executions, run.ID)
			t.mu.Unlock()
			close(ex.done)
		}()
		e.execute(ctx, t.ctx, t.writes, run)
	}()
}

func (t *term) lookup(id uint) *execution {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.executions[id]
}

func (t *term) executing() []uint {
	t.mu.Lock()
	defer t.mu.Unlock()
	ids := make([]uint, 0, len(t.executions))
	for id := range t.executions {
		ids = append(ids, id)
	}
	return ids
}

// stopIfCanceled stops this term's execution of the run key names once the
// run was canceled by a write in this process: the bus is in-process. The
// cancel endpoint is a business request, which members forward to the leader
// (memberForward), so the cancels of the runs this term executes are written
// here.
func (e *Executor) stopIfCanceled(t *term, key string) {
	id, err := strconv.ParseUint(key, 10, 64)
	if err != nil {
		return
	}
	ex := t.lookup(uint(id))
	if ex == nil {
		return
	}
	run, err := e.d.Store.GetBenchmarkRun(uint(id))
	if err == nil && run.State == "canceled" {
		ex.cancel(errCanceledByUser)
	}
}

// Cancel stops this member's execution of run id, if its term runs one, and
// waits for it to return, at most CancelTimeout. The run is already written
// canceled. Without a term there is no execution here to stop.
func (e *Executor) Cancel(id uint) error {
	t := e.currentTerm()
	if t == nil {
		return nil
	}
	ex := t.lookup(id)
	if ex == nil {
		return nil
	}
	ex.cancel(errCanceledByUser)
	timer := time.NewTimer(CancelTimeout)
	defer timer.Stop()
	select {
	case <-ex.done:
		return nil
	case <-timer.C:
		return fmt.Errorf("server execution did not stop within %s", CancelTimeout)
	}
}
