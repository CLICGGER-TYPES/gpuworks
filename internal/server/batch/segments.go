package batch

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"sync"
	"sync/atomic"
	"time"
)

// HeldResultsLagging is the reason code an unfinished batch carries while
// dispatch is paused because sealed partial-result segments awaiting a
// majority hold exceeded MaxLagSegments or MaxLagBytes (ADR 0120 decision
// 1.5). The executor clears it once replication catches up to half.
const HeldResultsLagging = "results_replication_lagging"

// segmentHoldRetry spaces retries when a sealed segment fails to reach a
// majority of the control-plane members or fails to commit.
const segmentHoldRetry = 5 * time.Second

type pendingSegment struct {
	index int
	seg   ResultSegment
	path  string
}

// segmenter seals partial-result slices on a control-plane cluster and
// replicates them to a majority of the members in the background (ADR 0120
// decisions 1.4 and 1.5). Nil on a single server.
type segmenter struct {
	run       *run
	cancelRun context.CancelFunc
	segCtx    context.Context
	cancelSeg context.CancelFunc

	sealMu sync.Mutex

	holdMu  sync.Mutex
	heldLag bool

	mu           sync.Mutex
	sealedOffset int64
	nextIndex    int
	lastSealedAt time.Time
	queue        []pendingSegment
	pendingBytes int64
	lagging      bool
	unpaused     chan struct{}
	draining     bool

	notify   chan struct{}
	done     chan struct{}
	wg       sync.WaitGroup
	conflict atomic.Bool
}

func newSegmenter(ctx context.Context, r *run, cancelRun context.CancelFunc) *segmenter {
	if !r.svc.cfg.Materials.Replicated() {
		return nil
	}
	segCtx, cancelSeg := context.WithCancel(ctx)
	closed := make(chan struct{})
	close(closed)
	return &segmenter{
		run:          r,
		cancelRun:    cancelRun,
		segCtx:       segCtx,
		cancelSeg:    cancelSeg,
		sealedOffset: ReplicatedBytes(r.b.ResultSegments),
		nextIndex:    len(r.b.ResultSegments),
		lastSealedAt: r.svc.cfg.Clock.Now(),
		unpaused:     closed,
		notify:       make(chan struct{}, 1),
		done:         make(chan struct{}),
	}
}

func (s *segmenter) start() {
	if s == nil {
		return
	}
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		defer close(s.done)
		s.replicateLoop()
	}()
}

// hasAny reports whether any segment was committed before this run or sealed
// during it.
func (s *segmenter) hasAny() bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.nextIndex > 0
}

func (s *segmenter) conflicted() bool {
	return s != nil && s.conflict.Load()
}

// maybeSealOnAppend seals a segment when at least SegmentBytes have been
// appended since the last segment (ADR 0120 decision 1.4).
func (s *segmenter) maybeSealOnAppend() {
	if s == nil || s.segCtx.Err() != nil {
		return
	}
	s.mu.Lock()
	sealed := s.sealedOffset
	s.mu.Unlock()
	if s.run.p.offsetNow()-sealed < s.run.svc.cfg.SegmentBytes {
		return
	}
	s.seal(false)
}

// sealIfUnsealed seals whatever bytes were appended since the last segment.
func (s *segmenter) sealIfUnsealed() {
	if s == nil || s.segCtx.Err() != nil {
		return
	}
	s.seal(true)
}

// sealLoop seals a segment whenever SegmentEvery has elapsed since the last
// segment and new results were appended (ADR 0120 decision 1.4).
func (s *segmenter) sealLoop(ctx context.Context, stop <-chan struct{}) {
	if s == nil {
		return
	}
	for {
		wait := s.nextTimerWait()
		select {
		case <-stop:
			return
		case <-ctx.Done():
			return
		case <-s.run.svc.cfg.Clock.After(wait):
			if s.timeElapsed() {
				if !s.seal(true) {
					s.mu.Lock()
					s.lastSealedAt = s.run.svc.cfg.Clock.Now()
					s.mu.Unlock()
				}
			}
		}
	}
}

func (s *segmenter) nextTimerWait() time.Duration {
	every := s.run.svc.cfg.SegmentEvery
	s.mu.Lock()
	rem := s.lastSealedAt.Add(every).Sub(s.run.svc.cfg.Clock.Now())
	s.mu.Unlock()
	if rem <= 0 {
		return every
	}
	return rem
}

func (s *segmenter) timeElapsed() bool {
	every := s.run.svc.cfg.SegmentEvery
	s.mu.Lock()
	elapsed := !s.run.svc.cfg.Clock.Now().Before(s.lastSealedAt.Add(every))
	s.mu.Unlock()
	return elapsed
}

// seal writes [sealedOffset, end) from the partial file into a staged
// immutable segment file and enqueues it for majority replication. It reports
// whether a new segment was sealed.
func (s *segmenter) seal(force bool) bool {
	sealed, enteredLag := s.sealLocked(force)
	if enteredLag {
		s.syncLagHold()
	}
	return sealed
}

func (s *segmenter) sealLocked(force bool) (sealed, enteredLag bool) {
	s.sealMu.Lock()
	defer s.sealMu.Unlock()
	if s.segCtx.Err() != nil {
		return false, false
	}
	s.mu.Lock()
	start := s.sealedOffset
	s.mu.Unlock()

	cur := s.run.p.offsetNow()
	if cur <= start || (!force && cur-start < s.run.svc.cfg.SegmentBytes) {
		return false, false
	}
	end, err := s.run.p.flushToOffset()
	if err != nil {
		s.run.log("flush partial file for segment", "err", err)
		return false, false
	}
	if end <= start {
		return false, false
	}
	seg, tmpPath, err := s.stageSlice(start, end)
	if err != nil {
		s.run.log("stage result segment", "start", start, "end", end, "err", err)
		return false, false
	}
	cfg := s.run.svc.cfg
	s.mu.Lock()
	idx := s.nextIndex
	s.nextIndex++
	s.sealedOffset = end
	s.lastSealedAt = cfg.Clock.Now()
	s.queue = append(s.queue, pendingSegment{index: idx, seg: seg, path: tmpPath})
	s.pendingBytes += seg.Bytes
	if !s.lagging && (len(s.queue) > cfg.MaxLagSegments || s.pendingBytes > cfg.MaxLagBytes) {
		s.lagging = true
		s.unpaused = make(chan struct{})
		enteredLag = true
	}
	s.mu.Unlock()

	select {
	case s.notify <- struct{}{}:
	default:
	}
	return true, enteredLag
}

// syncLagHold serializes repo.Hold transitions for results_replication_lagging
// so concurrent seal and replicateLoop transitions cannot overwrite each other.
// Lock order is strictly holdMu -> mu (releasing mu before DB I/O).
func (s *segmenter) syncLagHold() {
	s.holdMu.Lock()
	defer s.holdMu.Unlock()
	if s.segCtx.Err() != nil {
		return
	}
	s.mu.Lock()
	lagging := s.lagging
	lagSegs := len(s.queue)
	lagBytes := s.pendingBytes
	s.mu.Unlock()
	if lagging == s.heldLag {
		return
	}
	if lagging {
		s.run.log("results replication lagging; pausing dispatch", "lag_segments", lagSegs, "lag_bytes", lagBytes)
		msg := fmt.Sprintf("results replication is behind (%d segments, %d bytes); pausing dispatch until a majority of control-plane members catches up", lagSegs, lagBytes)
		if err := s.run.svc.repo.Hold(s.run.b.ID, HeldResultsLagging, msg); err != nil {
			s.run.log("record lagging hold", "err", err)
			return
		}
		s.heldLag = true
		return
	}
	s.run.log("results replication caught up; resuming dispatch")
	if err := s.run.svc.repo.Hold(s.run.b.ID, "", ""); err != nil {
		s.run.log("clear lagging hold", "err", err)
		return
	}
	s.heldLag = false
}

func (s *segmenter) stageSlice(start, end int64) (ResultSegment, string, error) {
	partialPath := s.run.svc.partialPath(s.run.b.ID)
	rf, err := os.Open(partialPath)
	if err != nil {
		return ResultSegment{}, "", err
	}
	defer rf.Close()
	tmp, err := os.CreateTemp(s.run.svc.cfg.Dir, "seg-*.tmp")
	if err != nil {
		return ResultSegment{}, "", err
	}
	tmpPath := tmp.Name()
	size := end - start
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(tmp, h), io.NewSectionReader(rf, start, size))
	cerr := tmp.Close()
	if err != nil {
		_ = os.Remove(tmpPath)
		return ResultSegment{}, "", err
	}
	if cerr != nil {
		_ = os.Remove(tmpPath)
		return ResultSegment{}, "", cerr
	}
	if n != size {
		_ = os.Remove(tmpPath)
		return ResultSegment{}, "", fmt.Errorf("short slice of partial file: %d of %d bytes", n, size)
	}
	return ResultSegment{SHA256: hex.EncodeToString(h.Sum(nil)), Bytes: size}, tmpPath, nil
}

// isLagging reports whether dispatch is currently paused due to replication
// lag.
func (s *segmenter) isLagging() bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lagging
}

// waitNotLagging blocks dispatch while replication lag exceeds the limit,
// returning false if ctx ends first (ADR 0120 decision 1.5).
func (s *segmenter) waitNotLagging(ctx context.Context) bool {
	if s == nil {
		return ctx.Err() == nil
	}
	for {
		s.mu.Lock()
		if !s.lagging {
			s.mu.Unlock()
			return ctx.Err() == nil
		}
		ch := s.unpaused
		s.mu.Unlock()
		select {
		case <-ch:
		case <-ctx.Done():
			return false
		}
	}
}

func (s *segmenter) replicateLoop() {
	svc := s.run.svc
	cfg := svc.cfg
	for {
		s.mu.Lock()
		if len(s.queue) == 0 {
			draining := s.draining
			s.mu.Unlock()
			if draining {
				return
			}
			select {
			case <-s.segCtx.Done():
				return
			case <-s.notify:
				continue
			}
		}
		item := s.queue[0]
		s.mu.Unlock()

		if !s.replicateOne(item) {
			return
		}
		_ = os.Remove(item.path)

		var leftLag bool
		s.mu.Lock()
		s.queue = s.queue[1:]
		s.pendingBytes -= item.seg.Bytes
		if s.lagging && len(s.queue) <= cfg.MaxLagSegments/2 && s.pendingBytes <= cfg.MaxLagBytes/2 {
			s.lagging = false
			close(s.unpaused)
			leftLag = true
		}
		s.mu.Unlock()

		if leftLag {
			s.syncLagHold()
		}
	}
}

// replicateOne copies item to a majority of the members and appends it to the
// batch's segment list, retrying transient failures until it succeeds, the
// context ends, or another leader's segment conflicts with it.
func (s *segmenter) replicateOne(item pendingSegment) bool {
	svc := s.run.svc
	held := false
	for {
		if !held {
			err := svc.holdOnMajority(s.segCtx, item.seg.SHA256, item.path, item.seg.Bytes)
			if err != nil {
				if s.segCtx.Err() != nil {
					return false
				}
				s.run.log("a result segment did not reach a majority of the control-plane members; trying again",
					"segment", item.index, "bytes", item.seg.Bytes, "err", err)
				if !s.sleepRetry() {
					return false
				}
				continue
			}
			held = true
		}
		err := svc.repo.AppendResultSegment(s.segCtx, s.run.b.ID, item.seg, item.index)
		if err == nil {
			return true
		}
		if errors.Is(err, ErrSegmentConflict) || errors.Is(err, ErrTerminal) {
			s.run.log("stopping execution after segment conflict or terminal batch", "segment", item.index, "err", err)
			s.conflict.Store(true)
			s.cancelRun()
			return false
		}
		if s.segCtx.Err() != nil {
			return false
		}
		s.run.log("append result segment failed; trying again", "segment", item.index, "err", err)
		if !s.sleepRetry() {
			return false
		}
	}
}

func (s *segmenter) sleepRetry() bool {
	select {
	case <-s.segCtx.Done():
		return false
	case <-s.run.svc.cfg.Clock.After(segmentHoldRetry):
		return true
	}
}

// drain waits for every queued segment to be replicated and committed, or
// until ctx ends. It reports whether draining completed cleanly.
func (s *segmenter) drain(ctx context.Context) bool {
	if s == nil {
		return true
	}
	s.mu.Lock()
	s.draining = true
	s.mu.Unlock()
	select {
	case s.notify <- struct{}{}:
	default:
	}
	select {
	case <-s.done:
		s.wg.Wait()
		s.cleanupStaged()
		return ctx.Err() == nil && !s.conflicted()
	case <-ctx.Done():
		s.stop()
		return false
	}
}

// stop stops background replication immediately and removes any staged
// segment files left in the queue.
func (s *segmenter) stop() {
	if s == nil {
		return
	}
	s.cancelSeg()
	s.wg.Wait()
	s.cleanupStaged()
}

func (s *segmenter) cleanupStaged() {
	s.mu.Lock()
	left := s.queue
	s.queue = nil
	s.pendingBytes = 0
	s.mu.Unlock()
	for _, item := range left {
		_ = os.Remove(item.path)
	}
}
