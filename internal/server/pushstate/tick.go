package pushstate

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"sync"
	"time"

	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store/pstate"
	"gpuworks.ai/gpuworks/pkg/extapi"
)

// op is a change other than a push that the writer tick commits: build
// checks it against the state of the tick and adds its rows to the batch,
// or refuses it and adds nothing; after applies it in memory once the batch
// committed (err nil) or reports the failure, and is not called for a
// refused op. Both run under the lock.
type op struct {
	build func(b *pstate.Batch) error
	// clear are the tables a clearing op removes (ClearTable, Withdraw, a
	// module's Uninstall). buildLocked puts them in
	// the batch before any op of the tick builds, so an override of that
	// table built in the same tick sees it and is refused rather than
	// inserted after the clear.
	clear   []pstate.OwnerKind
	after   func(res pstate.Result, err error)
	done    chan error
	refused error
	// kind is the kind of the table the op changes, when it changes one:
	// the parameter of its refusal.
	kind string
}

// enqueue queues o for the next tick and waits for its commit. A ctx done
// before a tick took o withdraws it; once a tick took it, enqueue waits for
// that tick's answer, so the caller never reports a change as refused that
// then commits.
func (s *State) enqueue(ctx context.Context, o *op) error {
	o.done = make(chan error, 1)
	s.mu.Lock()
	s.ops = append(s.ops, o)
	s.mu.Unlock()
	s.poke()
	select {
	case err := <-o.done:
		return err
	case <-ctx.Done():
	}
	s.mu.Lock()
	if i := slices.Index(s.ops, o); i >= 0 {
		s.ops = slices.Delete(s.ops, i, i+1)
		s.mu.Unlock()
		return ctx.Err()
	}
	s.mu.Unlock()
	return <-o.done
}

// Run runs one leadership term of pushed state's writer: it reads pushed
// state from the store again (resume), calls resumed, then runs the writer
// tick, the step timer and the capacity selection until ctx is done, and
// persists extclock's high-water mark. Every change of one tick, from every
// owner, commits in one writer transaction, and ticks are at least
// TickInterval apart. The caller starts the plugins once resumed was called,
// so none pushes onto the state an earlier term on another member left
// behind. Run may run again, for the member's next term.
func (s *State) Run(ctx context.Context, resumed func()) error {
	s.readBack.Store(false)
	defer s.readBack.Store(false)
	if !s.resume(ctx) {
		s.refuseQueued(context.Canceled)
		return nil
	}
	if resumed != nil {
		resumed()
	}
	var wg sync.WaitGroup
	if s.cfg.Bus != nil {
		// Subscribe before reading the fleet again, so no change between
		// the two is missed.
		sub := s.cfg.Bus.Subscribe(64, s.cfg.FleetTopic)
		defer sub.Close()
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-ctx.Done():
					return
				case <-sub.C():
					s.fleetDirty.Store(true)
					s.sel.Request()
				}
			}
		}()
	}
	s.fleetDirty.Store(true)
	s.sel.Request()
	wg.Add(1)
	go func() {
		defer wg.Done()
		s.sel.Run(ctx)
	}()
	s.tickLoop(ctx)
	wg.Wait()
	return nil
}

// failedCommitRetry is how long after a failed commit the writer tries
// again what it records itself.
const failedCommitRetry = time.Second

// Waits between two reads of pushed state that failed as a term begins.
const (
	resumeFirstWait = time.Second
	resumeMaxWait   = 30 * time.Second
)

// resume reads pushed state from the store as a term begins (GWKS-1005): the
// state this member loaded when its business started, or kept from its last
// term, misses what the leaders since then committed, the overrides made and
// withdrawn, the newer tables, the down records. A read that fails is tried
// again until it succeeds or ctx ends (false). The down records and version
// markers the read decided are written by the term's first tick.
func (s *State) resume(ctx context.Context) bool {
	for wait := resumeFirstWait; ; wait = min(2*wait, resumeMaxWait) {
		l, err := s.read(ctx)
		if err == nil {
			s.mu.Lock()
			holds, features := s.installLocked(l)
			s.mu.Unlock()
			s.readBack.Store(true)
			s.effects(holds, false, features)
			s.poke()
			return true
		}
		s.log.Error("pushed state not read as the term begins; plugins wait for it", "err", err, "retry_in", wait)
		select {
		case <-ctx.Done():
			return false
		case <-time.After(wait):
		}
	}
}

// refuseQueued answers every push and operation waiting for a tick with
// err's refusal, committing nothing.
func (s *State) refuseQueued(err error) {
	s.mu.Lock()
	pending, ops := s.pending, s.ops
	s.pending, s.ops = map[ownerKind]*pendingPush{}, nil
	s.mu.Unlock()
	for _, pp := range pending {
		pp.done <- notSaved(pp.part.kind)
	}
	for _, o := range ops {
		o.done <- err
	}
}

func (s *State) tickLoop(ctx context.Context) {
	var last time.Time
	hwm := time.NewTicker(hwmPersistEvery)
	defer hwm.Stop()
	for {
		s.mu.Lock()
		wait := timerWait(s.next, s.clock.nowMS())
		s.mu.Unlock()
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			s.shutdown()
			return
		case <-s.wake:
			if d := s.cfg.TickInterval - time.Since(last); !last.IsZero() && d > 0 {
				select {
				case <-ctx.Done():
					timer.Stop()
					s.shutdown()
					return
				case <-time.After(d):
				}
			}
			last = time.Now()
			s.commit(ctx)
		case <-timer.C:
			s.mu.Lock()
			holds, features := s.recombineLocked()
			s.mu.Unlock()
			s.effects(holds, false, features)
		case <-hwm.C:
			s.mu.Lock()
			s.hwmDirty = true
			s.mu.Unlock()
			s.commit(ctx)
		}
		timer.Stop()
	}
}

// timerWait is how long the step timer sleeps before the step due at next
// (extclock milliseconds; math.MaxInt64 when none is due), capped at
// maxTimerWait. The difference is clamped in milliseconds before it becomes
// a Duration: next-now for "no step" is ~9.2e18 ms, and converting that to
// nanoseconds overflows, which once made an idle server spin on a zero
// timer.
func timerWait(next, now int64) time.Duration {
	ms := next - now
	if ms <= 0 {
		return 0
	}
	if ms >= maxTimerWait.Milliseconds() {
		return maxTimerWait
	}
	return time.Duration(ms) * time.Millisecond
}

// shutdown commits what is pending, the high-water mark included, and
// refuses whatever could not be committed.
func (s *State) shutdown() {
	s.mu.Lock()
	s.hwmDirty = true
	s.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), s.cfg.FinalWrite)
	defer cancel()
	s.commit(ctx)
	s.refuseQueued(context.Canceled)
}

// termEnded is the refusal of a push whose commit the scheduling
// generation's fence refused: this member's leadership term has ended, and
// the leader's term holds pushed state now (pstate.ErrTermEnded).
func termEnded(kind string) pushResult {
	w := wireError(messages.ErrorPluginStateTermEnded, extapi.ReasonUnavailable, map[string]any{"kind": kind},
		"the %s push was not saved: this server's leadership term ended", kind)
	w.RetryAfterMS = 1000
	return pushResult{err: w}
}

// opRefusal is what an operation's caller is answered when its commit
// failed with err: the coded PLUGIN_STATE_TERM_ENDED when the term had
// ended, err as it is otherwise.
func opRefusal(o *op, err error) error {
	if !errors.Is(err, pstate.ErrTermEnded) {
		return err
	}
	params := map[string]any{}
	if o.kind != "" {
		params["kind"] = o.kind
	}
	return messages.WrapProductError(messages.ErrorPluginStateTermEnded,
		"the change was not saved: this server's leadership term ended; send it again", params, err)
}

func notSaved(kind string) pushResult {
	w := wireError(messages.ErrorPluginStateNotSaved, extapi.ReasonUnavailable, map[string]any{"kind": kind},
		"the server could not save the %s push", kind)
	w.RetryAfterMS = 1000
	return pushResult{err: w}
}

// tickWork is what one tick took out of the queues.
type tickWork struct {
	pushes  []*pendingPush
	ops     []*op
	down    map[string]bool
	hwm     bool
	dropped []Override
}

// commit runs one writer tick: it takes every pending change, writes them
// in one transaction, then applies them in memory, recombines and answers
// the waiters. Nothing is applied when the write fails.
func (s *State) commit(ctx context.Context) {
	s.mu.Lock()
	b, w := s.buildLocked()
	s.mu.Unlock()
	if b.Empty() && len(w.ops) == 0 {
		return
	}
	res, err := s.cfg.Store.WritePushedState(ctx, b)
	if err != nil && !errors.Is(err, pstate.ErrTermEnded) && (len(w.down) > 0 || len(b.Markers) > 0) {
		// What the writer records itself (down records, markers) is
		// queued again below and has no caller to send it again: the
		// next tick comes after the retry wait, not with the next push.
		time.AfterFunc(failedCommitRetry, s.poke)
	}

	s.mu.Lock()
	results := s.applyLocked(b, w, res, err)
	s.partsDirty = s.partsDirty || err == nil
	holds, features := s.recombineLocked()
	s.mu.Unlock()
	// Effects first, so a waiter that returns sees everything its commit
	// caused.
	if err == nil {
		for _, o := range w.dropped {
			if f := s.cfg.Effects.OverrideSuperseded; f != nil {
				f(o)
			}
		}
	}
	s.effects(holds, false, features)
	for pp, r := range results {
		// Counted here, not by the waiter: a push is committed whether
		// or not its caller still waits for the ack.
		if f := s.cfg.Effects.Applied; f != nil && r.ack != nil && r.ack.AppliedAt != nil {
			f(pp.part.owner, pp.part.kind, EntriesOf(pp.part.table))
		}
		pp.done <- r
	}
	for _, o := range w.ops {
		if o.refused != nil {
			o.done <- o.refused
			continue
		}
		o.done <- opRefusal(o, err)
	}
}

func (s *State) buildLocked() (*pstate.Batch, *tickWork) {
	b := &pstate.Batch{}
	w := &tickWork{down: s.downDirty, hwm: s.hwmDirty}
	s.downDirty, s.hwmDirty = map[string]bool{}, false
	for _, o := range s.ops {
		b.Clear = append(b.Clear, o.clear...)
	}
	for _, o := range s.ops {
		o.refused = o.build(b)
	}
	w.ops, s.ops = s.ops, nil
	// An override an op of this tick already drops (withdrawn or replaced)
	// is not also superseded by a push of the same tick.
	claimed := map[int64]bool{}
	for _, id := range b.DropOverrides {
		claimed[id] = true
	}
	uninstalled := map[string]bool{}
	for _, id := range b.Uninstall {
		uninstalled[id] = true
	}
	cleared := map[ownerKind]bool{}
	for _, c := range b.Clear {
		cleared[ownerKind{c.Owner, c.Kind}] = true
	}
	for k, pp := range s.pending {
		delete(s.pending, k)
		if uninstalled[k.owner] {
			pp.done <- pushResult{err: notOwner(k.kind, "", "", "package %s was uninstalled", k.owner)}
			continue
		}
		old := s.parts[k]
		if cleared[k] {
			// The clear of this tick commits first: the push is a whole
			// table, and the cleared table's overrides go with the clear.
			old = nil
		}
		b.Tables = append(b.Tables, tableWrite(old, pp.part))
		w.pushes = append(w.pushes, pp)
		s.inflight[k] = pp.part.gen
		for _, o := range s.overrides {
			if !claimed[o.ID] && o.Owner == k.owner && o.Kind == k.kind && old != nil &&
				!reflect.DeepEqual(entryValue(old.table, o.Entry), entryValue(pp.part.table, o.Entry)) {
				b.DropOverrides = append(b.DropOverrides, o.ID)
				w.dropped = append(w.dropped, *o)
			}
		}
	}
	for owner := range w.down {
		// An owner uninstalled in this commit keeps no down record: the
		// batch writes its down rows after its uninstall.
		if uninstalled[owner] {
			continue
		}
		if since, down := s.down[owner]; down {
			b.Down = append(b.Down, pstate.Down{Owner: owner, SinceMS: since})
		} else {
			b.Up = append(b.Up, owner)
		}
	}
	if w.hwm && b.Clock == nil {
		b.Clock = &pstate.Clock{HWMMS: s.clock.nowMS()}
	}
	b.Markers, s.markers = s.markers, nil
	return b, w
}

func (s *State) applyLocked(b *pstate.Batch, w *tickWork, res pstate.Result, err error) map[*pendingPush]pushResult {
	results := make(map[*pendingPush]pushResult, len(w.pushes))
	for _, pp := range w.pushes {
		delete(s.inflight, ownerKind{pp.part.owner, pp.part.kind})
	}
	for _, o := range w.ops {
		if o.refused == nil {
			o.after(res, err)
		}
	}
	if err != nil {
		refuse := notSaved
		if errors.Is(err, pstate.ErrTermEnded) {
			refuse = termEnded
			s.log.Warn("pushed state not written: this server's leadership term ended", "code", messages.ErrorPluginStateTermEnded, "err", err, "pushes", len(w.pushes), "ops", len(w.ops))
		} else if errors.Is(err, pstate.ErrMemberStopping) {
			// What a stop without a majority is expected to do to its last
			// writes (ADR 0112 decision 9); the store logged which write.
			s.log.Warn("pushed state not written: this member is stopping and gave the write up", "code", messages.ErrorPluginStateNotSaved, "err", err, "pushes", len(w.pushes), "ops", len(w.ops))
		} else {
			s.log.Error("commit pushed state", "err", err, "pushes", len(w.pushes))
		}
		for owner := range w.down {
			s.downDirty[owner] = true
		}
		s.hwmDirty = s.hwmDirty || b.Clock != nil
		s.markers = append(s.markers, b.Markers...)
		for _, pp := range w.pushes {
			results[pp] = refuse(pp.part.kind)
		}
		return results
	}
	if b.Clock != nil {
		s.hwmSaved = b.Clock.HWMMS
	}
	stale := map[ownerKind]bool{}
	for _, k := range res.Stale {
		stale[ownerKind{k.Owner, k.Kind}] = true
	}
	for _, id := range b.DropOverrides {
		delete(s.overrides, id)
	}
	for _, o := range w.dropped {
		s.superseded[o.ID] = supersededOverride{o: o, atMS: s.clock.nowMS()}
	}
	appliedAt := extapi.NewTime(time.UnixMilli(s.clock.nowMS()))
	for _, pp := range w.pushes {
		p := pp.part
		k := ownerKind{p.owner, p.kind}
		if stale[k] {
			results[pp] = pushResult{err: wireError(messages.ErrorPluginStateStale, extapi.ReasonFailedPrecondition,
				map[string]any{"kind": p.kind, "generation": int64(p.gen), "held": int64(s.heldGen(k))}, "a newer %s push is stored", p.kind)}
			continue
		}
		s.parts[k] = p
		at := appliedAt
		results[pp] = pushResult{ack: &extapi.StateAck{Kind: p.kind, Generation: p.gen, Digest: p.digest, AppliedAt: &at}}
	}
	return results
}

func (s *State) heldGen(k ownerKind) uint64 {
	if p := s.parts[k]; p != nil {
		return p.gen
	}
	return 0
}
