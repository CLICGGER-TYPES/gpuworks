package app

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"gpuworks.ai/gpuworks/internal/agent/logline"
	"gpuworks.ai/gpuworks/internal/proto"
)

const (
	// logDrainQuiet is how long a draining follower waits for another line
	// before deciding the container's output is all shipped. `tail -F` without
	// inotify polls once a second, so anything shorter can cut it off.
	logDrainQuiet = time.Second
	// logDrainMax bounds a drain whose container keeps writing.
	logDrainMax = 3 * time.Second
	// finalLogLines is how much of a never-followed container's output a
	// removal ships: enough for a usage text or a Python traceback.
	finalLogLines = 200
	// shipperTail is how many lines a follower without a position replays.
	shipperTail = 50
	// brokenFollowWait is how long the shipper waits before following an
	// instance whose follow ended as proto.ErrorLogFollowBroken again.
	brokenFollowWait = 30 * time.Second
)

// instanceLogs is the per-instance state the log shipper and container
// removals share.
type instanceLogs struct {
	mu   sync.Mutex
	byID map[string]*instanceLog
	// quiet and max override logDrainQuiet and logDrainMax in tests;
	// readerWait overrides logFollow's wait between readers, brokenWait
	// brokenFollowWait, quickEnd logFollow's quick-end time.
	quiet, max, readerWait, brokenWait, quickEnd time.Duration
	// report tells the server how an instance's shipped log follow ended,
	// for the instance's timeline; false when it could not be sent (no
	// connection). Set once by the composition root, before any follower
	// runs.
	report func(proto.InstanceLogFollow) bool
}

// reportEnd is report, false when none is set.
func (l *instanceLogs) reportEnd(r proto.InstanceLogFollow) bool {
	return l.report != nil && l.report(r)
}

type instanceLog struct {
	run *logFollower // nil while no follower runs
	// streamed: a follower opened this container's log stream, so its output
	// has been shipped from then on and a removal must not ship it again.
	streamed bool
	// removing: a drain holds the instance until its container is removed.
	// A follower started meanwhile would ship the tail a second time.
	removing bool
	// follow is how far the instance's followers got and how they ended,
	// carried from one follower to the next: a follower started after a
	// container restart, or a removal's drain, reads on from there.
	follow logFollowState
	// waitUntil holds off the next follower after one ended as
	// proto.ErrorLogFollowBroken (brokenFollowWait); zero once a follower
	// ended otherwise.
	waitUntil time.Time
}

// logFollower is one follower goroutine's handle.
type logFollower struct {
	ctx    context.Context
	cancel context.CancelFunc
	// drain asks the follower to ship what is left and stop; it closes the
	// channel it receives once done.
	drain chan chan struct{}
	// opened is set once the follower has a log stream.
	opened atomic.Bool
	// release runs when the follower goroutine exits.
	release func()
	// state is the follower's own copy of its instance's follow state while
	// it runs, written back by release; broken is set when its follow ended
	// as proto.ErrorLogFollowBroken. Only the follower goroutine touches them.
	state  logFollowState
	broken bool
}

func (l *instanceLogs) drainQuiet() time.Duration {
	if l.quiet > 0 {
		return l.quiet
	}
	return logDrainQuiet
}

func (l *instanceLogs) drainMax() time.Duration {
	if l.max > 0 {
		return l.max
	}
	return logDrainMax
}

func (l *instanceLogs) brokenFollowWait() time.Duration {
	if l.brokenWait > 0 {
		return l.brokenWait
	}
	return brokenFollowWait
}

// wantsFollower reports whether uuid needs a follower started.
func (l *instanceLogs) wantsFollower(uuid string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	rec := l.byID[uuid]
	return rec == nil || (rec.run == nil && !rec.removing && !time.Now().Before(rec.waitUntil))
}

// start registers a follower for uuid, or returns nil when one was started or
// a removal began since wantsFollower.
func (l *instanceLogs) start(ctx context.Context, uuid string) *logFollower {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.byID == nil {
		l.byID = map[string]*instanceLog{}
	}
	rec := l.byID[uuid]
	if rec == nil {
		rec = &instanceLog{}
		l.byID[uuid] = rec
	}
	if rec.run != nil || rec.removing || time.Now().Before(rec.waitUntil) {
		return nil
	}
	fctx, cancel := context.WithCancel(ctx)
	f := &logFollower{ctx: fctx, cancel: cancel, drain: make(chan chan struct{}), state: rec.follow}
	f.release = func() {
		l.mu.Lock()
		defer l.mu.Unlock()
		if rec.run == f {
			rec.run = nil
			rec.follow = f.state
			rec.waitUntil = time.Time{}
			if f.broken {
				rec.waitUntil = time.Now().Add(l.brokenFollowWait())
			}
		}
	}
	rec.run = f
	return f
}

// markStreamed records that f opened its instance's log stream.
func (l *instanceLogs) markStreamed(uuid string, f *logFollower) {
	f.opened.Store(true)
	l.mu.Lock()
	defer l.mu.Unlock()
	if rec := l.byID[uuid]; rec != nil && rec.run == f {
		rec.streamed = true
	}
}

// forgetStopped stops the followers of instances no longer running and drops
// their state; removals in progress keep theirs until they finish.
func (l *instanceLogs) forgetStopped(running map[string]bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for uuid, rec := range l.byID {
		if running[uuid] || rec.removing {
			continue
		}
		if rec.run != nil {
			rec.run.cancel()
		}
		delete(l.byID, uuid)
	}
}

// shipLogs follows each running instance's logs and pushes batches for
// persistence + search. One follower per instance, started as they appear.
func (nl *nodeLogs) shipLogs(ctx context.Context) {
	nl.runLogShipper(ctx, 5*time.Second, logShipperDeps{
		running: func() []string {
			var out []string
			for _, s := range nl.deps.engine().RunningSpecs() {
				out = append(out, s.UUID)
			}
			return out
		},
		containerExists: nl.instanceContainerExists,
		follow: func(uuid string, f *logFollower) {
			go nl.followOne(f.ctx, uuid, f)
		},
	})
}

// logShipperDeps isolates the engine touchpoints of the shipper loop so
// the restart behavior can be exercised without an engine.
type logShipperDeps struct {
	running func() []string
	// containerExists gates follower startup on the runtime actually having
	// the container: pulling instances sit in the desired set long before
	// one exists, and a follower would hammer `logs` against a missing id
	// every reconcile tick. Nil skips the gate (tests, drivers without
	// Status).
	containerExists func(ctx context.Context, uuid string) bool
	follow          func(uuid string, f *logFollower)
}

// runLogShipper holds one follower per running instance. A follower that exits
// while its instance is still running — a container restart closes the old
// stream, and the restarted container keeps producing logs under the same
// instance UUID — is released here so the next tick starts a fresh one. Before
// the release hook, a stream end silently marked the UUID as followed forever
// and the instance shipped no further logs.
func (nl *nodeLogs) runLogShipper(ctx context.Context, tick time.Duration, deps logShipperDeps) {
	t := time.NewTicker(tick)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			running := map[string]bool{}
			for _, uuid := range deps.running() {
				running[uuid] = true
				if !nl.instanceLogs.wantsFollower(uuid) {
					continue
				}
				if deps.containerExists != nil && !deps.containerExists(ctx, uuid) {
					continue
				}
				if f := nl.instanceLogs.start(ctx, uuid); f != nil {
					deps.follow(uuid, f)
				}
			}
			nl.instanceLogs.forgetStopped(running)
		}
	}
}

// drainInstanceLogs is the engine's LogDrain: called after a container has
// stopped and before it is removed, it makes sure the output removal is about
// to delete has reached the server.
//
// A follower that has the stream ships what is left and stops. Without one,
// the container had no follower yet - the shipper ticks every few seconds, and
// an engine that cannot even load its libraries exits well within that - so
// its last lines are read and shipped here, but only when it exited on its
// own: a container stopped by the removal while nobody followed it (asleep,
// or just adopted after an agent restart) has nothing to report that a
// follower did not already ship. A container a follower streamed but none
// reads now (waiting after a broken follow, or between a follower's end and
// the next tick) has what it wrote since the followers' position read and
// shipped, however it stopped. A runtime that does not stamp its lines has
// no position: after a broken follow its last lines are shipped again, and
// after a follow that reached the container's end, nothing.
func (nl *nodeLogs) drainInstanceLogs(ctx context.Context, uuid string, exited bool) func() {
	l := &nl.instanceLogs
	l.mu.Lock()
	if l.byID == nil {
		l.byID = map[string]*instanceLog{}
	}
	rec := l.byID[uuid]
	if rec == nil {
		rec = &instanceLog{}
		l.byID[uuid] = rec
	}
	rec.removing = true
	f, streamed, pos, broken := rec.run, rec.streamed, rec.follow.pos, !rec.waitUntil.IsZero()
	l.mu.Unlock()

	switch {
	case f != nil && f.opened.Load():
		l.finish(ctx, f)
	default:
		if f != nil {
			f.cancel()
		}
		switch {
		case streamed && pos.same > 0:
			nl.shipFinalLogs(ctx, uuid, pos)
		case streamed && broken:
			// A runtime that does not stamp its lines has no position: its
			// last lines go again, repeated rather than lost.
			nl.shipFinalLogs(ctx, uuid, logPosition{})
		case exited && !streamed:
			nl.shipFinalLogs(ctx, uuid, logPosition{})
		}
	}
	return func() {
		l.mu.Lock()
		defer l.mu.Unlock()
		if l.byID[uuid] == rec {
			delete(l.byID, uuid)
		}
	}
}

// finish asks f to ship what is left, waits for it, and stops it.
func (l *instanceLogs) finish(ctx context.Context, f *logFollower) {
	defer f.cancel()
	done := make(chan struct{})
	select {
	case f.drain <- done:
	case <-f.ctx.Done():
		return
	case <-ctx.Done():
		return
	case <-time.After(time.Second):
		// The follower is between its stream ending and its exit.
		return
	}
	select {
	case <-done:
	case <-ctx.Done():
	case <-time.After(l.drainMax() + time.Second):
	}
}

// shipFinalLogs ships the last lines of a container no follower is reading:
// what it wrote after pos (at most finalLogLines), or its last finalLogLines
// lines from a zero pos.
func (nl *nodeLogs) shipFinalLogs(ctx context.Context, uuid string, pos logPosition) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	eng := nl.deps.engine()
	lines, err := readLogFrom(ctx, eng.Driver(), eng.ContainerNameFor(uuid), newInstanceMask(eng, uuid), pos, finalLogLines)
	if err != nil {
		nl.deps.log().Warn("read exited container's logs before removal", "instance", uuid, "err", err)
		return
	}
	batch := make([]proto.LogLine, 0, 64)
	for _, line := range lines {
		if ll, ok := nl.instanceLogLine(uuid, line); ok {
			batch = append(batch, ll)
		}
		if len(batch) == 64 {
			nl.deps.emit(proto.TLogs, proto.LogBatch{Lines: batch})
			batch = make([]proto.LogLine, 0, 64)
		}
	}
	if len(batch) > 0 {
		nl.deps.emit(proto.TLogs, proto.LogBatch{Lines: batch})
	}
}

// instanceLogLine stamps one line of container output for shipping. Access-log
// noise (the platform's own scraper traffic) is dropped rather than shipped:
// on a live deployment it was 52% of all stored rows while carrying no
// diagnostic signal. Application endpoints never match the filter. Noise and
// level are read from the line as it was printed; what ships is masked.
func (nl *nodeLogs) instanceLogLine(uuid string, line containerLine) (proto.LogLine, bool) {
	if logline.IsNoise(line.raw) {
		if dropped := nl.noiseDropped.Add(1); dropped%10000 == 1 {
			nl.deps.log().Info("dropping scraper access-log noise", "instance", uuid, "dropped", dropped)
		}
		return proto.LogLine{}, false
	}
	return proto.LogLine{Instance: uuid, TimeMS: time.Now().UnixMilli(), Line: line.masked, Level: logline.Level(line.raw), Source: "instance"}, true
}

// instanceContainerExists reports whether the instance's container exists
// yet. Optimistic on any doubt (no engine, probe error): a flaky probe must
// not stop log shipping, and followOne's own retry still covers a container
// that disappears right after the check.
func (nl *nodeLogs) instanceContainerExists(ctx context.Context, uuid string) bool {
	eng := nl.deps.engine()
	driver := eng.Driver()
	if driver == nil {
		return true
	}
	st, err := driver.Status(ctx, eng.ContainerNameFor(uuid))
	if err != nil {
		return true
	}
	return st.Exists
}

// followOne ships one instance's container output until its context ends,
// its follow ends with a reason (logFollow: the container stopped, or the
// runtime's log reader is broken), or a drain has shipped the rest. f is nil
// in tests that drive the follower without a shipper; with f, the follow
// reads on from where the instance's last follower got to.
func (nl *nodeLogs) followOne(ctx context.Context, uuid string, f *logFollower) {
	var drainReq chan chan struct{}
	state := &logFollowState{}
	if f != nil {
		defer f.release()
		drainReq = f.drain
		state = &f.state
	}
	eng := nl.deps.engine()
	driver := eng.Driver()
	lineCh := make(chan containerLine, 256)
	endCh := make(chan error, 1)
	wake := make(chan struct{})
	// The follow writes state until it returns; release (deferred above,
	// so it runs after this) reads it.
	fctx, stop := context.WithCancel(ctx)
	defer func() {
		stop()
		for range lineCh {
		}
	}()
	follow := &logFollow{
		driver: driver, container: eng.ContainerNameFor(uuid), mask: newInstanceMask(eng, uuid), tail: shipperTail,
		// Desired state is visible before a slow image pull/create has
		// produced the runtime log file. Keep trying so startup failures are
		// still shipped after the file appears.
		waitForLog: true,
		state:      state, wait: nl.instanceLogs.readerWait, wake: wake, quickEnd: nl.instanceLogs.quickEnd,
		deliver: func(line containerLine) error {
			select {
			case lineCh <- line:
				return nil
			case <-fctx.Done():
				return fctx.Err()
			}
		},
		opened: func() {
			if f != nil {
				nl.instanceLogs.markStreamed(uuid, f)
			}
		},
		// A reader that ends while the instance is still running is a
		// container restart (or runtime hiccup); count it so the gap is
		// visible.
		ended: func() {
			restarts := nl.followerRestarts.Add(1)
			nl.deps.log().Warn("instance log stream ended; re-following", "instance", uuid, "restarts", restarts)
		},
	}
	go func() {
		endCh <- follow.run(fctx)
		close(lineCh)
	}()

	batch := make([]proto.LogLine, 0, 64)
	flush := time.NewTicker(2 * time.Second)
	defer flush.Stop()

	send := func() {
		if len(batch) == 0 {
			return
		}
		nl.deps.emit(proto.TLogs, proto.LogBatch{Lines: batch})
		// Hand over ownership: the connection may marshal the batch
		// asynchronously, so the next lines must append into a fresh slice
		// instead of reusing the handed-off backing array.
		batch = make([]proto.LogLine, 0, 64)
	}
	// While draining, the follower stops once the stream has been quiet for
	// a while or the drain has run its course.
	var drained chan struct{}
	var quiet *time.Timer
	var quietC, deadlineC <-chan time.Time
	finishDrain := func() {
		send()
		close(drained)
	}
	for {
		select {
		case <-ctx.Done():
			send()
			return
		case drained = <-drainReq:
			drainReq = nil
			close(wake)
			quiet = time.NewTimer(nl.instanceLogs.drainQuiet())
			defer quiet.Stop()
			quietC = quiet.C
			deadlineC = time.After(nl.instanceLogs.drainMax())
		case <-quietC:
			finishDrain()
			return
		case <-deadlineC:
			finishDrain()
			return
		case line, ok := <-lineCh:
			if !ok {
				// A broken runtime log reader would end every follower at
				// once again: the next one waits (brokenFollowWait).
				var end *proto.LogtailEnd
				if errors.As(<-endCh, &end) && end.Code == proto.ErrorLogFollowBroken {
					nl.deps.log().Warn("instance log follow ended: the runtime's log reader keeps ending", "instance", uuid, "code", end.Code,
						"runtime", end.Runtime, "restarts", end.Restarts, "next_follow_in", nl.instanceLogs.brokenFollowWait())
					if f != nil {
						f.broken = true
					}
					// The instance's timeline says so once per break: every
					// retry of the same break ends here again.
					if !state.brokenReported {
						state.brokenReported = nl.instanceLogs.reportEnd(proto.InstanceLogFollow{UUID: uuid, End: *end})
					}
				}
				if drained != nil {
					finishDrain()
					return
				}
				send()
				return
			}
			if quiet != nil {
				quiet.Reset(nl.instanceLogs.drainQuiet())
			}
			// Real lines are never dropped — a slow consumer backpressures
			// instead, which the runtime pipe propagates to `logs -f`.
			ll, ok := nl.instanceLogLine(uuid, line)
			if !ok {
				continue
			}
			batch = append(batch, ll)
			if len(batch) >= 64 {
				send()
			}
		case <-flush.C:
			send()
		}
	}
}

// logFollowReporter is instanceLogs.report over the node's connection: bound
// returns the connection's send, nil while there is none. A report that
// cannot be sent now is tried again at the follow's next end.
func logFollowReporter(log *slog.Logger, bound func() func(string, any) error) func(proto.InstanceLogFollow) bool {
	return func(report proto.InstanceLogFollow) bool {
		send := bound()
		if send == nil {
			return false
		}
		if err := send(proto.TInstanceLogFollow, report); err != nil {
			log.Warn("instance log follow report not sent", "instance", report.UUID, "err", err)
			return false
		}
		return true
	}
}
