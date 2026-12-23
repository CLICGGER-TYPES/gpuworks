package app

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"time"

	"gpuworks.ai/gpuworks/internal/agent/runtime"
	"gpuworks.ai/gpuworks/internal/logtext"
	"gpuworks.ai/gpuworks/internal/proto"
)

const (
	// logReaderQuickEnd: a runtime log reader that ends sooner than this
	// after it opened, while its container runs, counts toward
	// proto.ErrorLogFollowBroken. A container restart ends a reader once; a
	// docker json-file log holding a record cut short (a full disk while it
	// was written) ends every reader at the next write.
	logReaderQuickEnd = time.Minute
	// logReaderQuickEnds in a row end the follow as broken.
	logReaderQuickEnds = 3
	// logReaderWaitMax bounds the wait before opening the next reader.
	logReaderWaitMax = 4 * time.Second
	// maxStampLen bounds the runtime's time in front of a stamped line
	// (RFC 3339 with nanoseconds and a zone offset is 35 bytes).
	maxStampLen = 40
	// dockerRecord is the longest line docker's log drivers store as one
	// record. A longer line is several, all with the time of the first, and
	// `docker logs --timestamps` writes that time in front of each: inside
	// the line, and inside a secret that lies across two records.
	dockerRecord = 16 * 1024
	// fullStampLen is the length of docker's time with the blank after it.
	// It always has nine fractional digits, so the same time within a line is
	// a record's and not something the container printed.
	fullStampLen = len("2006-01-02T15:04:05.000000000Z ")
)

// logPosition is how far a follow has delivered a container's log, by the
// runtime's time of each line: the latest time of a delivered line and how
// many delivered lines carry it. The zero position has delivered no stamped
// line.
type logPosition struct {
	at   time.Time
	same int
}

func (p *logPosition) delivered(at time.Time) {
	switch {
	case at.IsZero():
	case at.After(p.at):
		p.at, p.same = at, 1
	case at.Equal(p.at):
		p.same++
	}
}

// replaySkip drops the lines of a reopened log the follow already delivered:
// those stamped before the position, and the first pos.same stamped at it.
// Lines are told apart by their time and their count within one time, never
// by their text: a container writes the same text many times in a row.
//
// A line the runtime did not stamp is kept (it may repeat; it is never
// lost). A line stamped after the position ends the skipping, so a log that
// no longer holds the position (a new container under the same name) is
// delivered from its first line newer than it. The one line this can drop is
// one written out of time order (docker stamps stdout and stderr lines as
// they are read, then writes them in turn) right where a reader ended.
type replaySkip struct {
	pos  logPosition
	seen int
	done bool
}

func (r *replaySkip) keep(at time.Time) bool {
	if r.done || at.IsZero() {
		return true
	}
	switch {
	case at.Before(r.pos.at):
		return false
	case at.Equal(r.pos.at):
		r.seen++
		r.done = r.seen >= r.pos.same
		return false
	default:
		r.done = true
		return true
	}
}

// logScanner yields a container log's display lines (logtext) and, for a
// stamped stream (runtime.StampedLogReader), the runtime's time of the line
// each came from; a line broken at logtext.MaxLine keeps its line's time.
type logScanner struct {
	*bufio.Scanner
	inner   bufio.SplitFunc
	stamped bool
	atStart bool
	at      time.Time
	stamp   []byte // the time as it stands in front of the line, with its blank
	length  int    // how much of the line was yielded or discarded so far
	// holdBack, when set, is asked at a break inside a line how many of the
	// last bytes belong to the next piece (instanceMask.holdBack).
	holdBack func(piece []byte) int
}

func newLogScanner(r io.Reader, stamped bool) *logScanner {
	s := &logScanner{Scanner: bufio.NewScanner(r), inner: logtext.SplitLines(logtext.MaxLine), stamped: stamped, atStart: true}
	s.Buffer(make([]byte, 64*1024), logtext.MaxLine)
	s.Split(s.split)
	return s
}

// At is the runtime's time of the line Scan returned last, zero when the
// stream is not stamped or the runtime wrote that line without a time (its
// own error text).
func (s *logScanner) At() time.Time { return s.at }

func (s *logScanner) split(data []byte, atEOF bool) (int, []byte, error) {
	skip := 0
	if s.stamped && s.atStart && len(data) > 0 {
		s.stamp, s.length = s.stamp[:0], 0
		head := data[:min(len(data), maxStampLen+1)]
		if i := bytes.IndexByte(head, ' '); i >= 0 {
			if at, err := time.Parse(time.RFC3339Nano, string(data[:i])); err == nil {
				s.at, s.atStart = at, false
				skip = i + 1
				s.stamp = append(s.stamp, data[:skip]...)
			}
		} else if !atEOF && len(data) <= maxStampLen && bytes.IndexByte(data, '\n') < 0 {
			return 0, nil, nil // the time may not have arrived whole
		}
		if skip == 0 {
			s.at, s.atStart = time.Time{}, false
		}
	}
	// The line goes in the same call as its time: bufio.Scanner reads more
	// input after a call that returns no token rather than splitting what it
	// holds again, which would hold a followed line back until the next one.
	rest := data[skip:]
	advance, token, err := s.inner(rest, atEOF)
	// No line end consumed and more to come: the line was broken at MaxLine.
	if s.holdBack != nil && advance > 0 && advance == len(token) && !(atEOF && advance == len(rest)) {
		advance -= s.holdBack(token)
		token = token[:advance]
	}
	s.length += advance
	if s.length > dockerRecord && len(s.stamp) == fullStampLen && bytes.Contains(token, s.stamp) {
		token = bytes.ReplaceAll(token, s.stamp, nil)
	}
	if advance > 0 && (rest[advance-1] == '\n' || atEOF && advance == len(rest)) {
		s.atStart = true
	}
	return skip + advance, token, err
}

// logFollowState is what a follow of a container's log keeps between the
// runtime log readers it opens: where it got to, and how many readers in a
// row ended soon after they opened.
type logFollowState struct {
	pos       logPosition
	quickEnds int
	// brokenReported: the server was told of the run of quick ends that is
	// under way (the log shipper's report); cleared with the run.
	brokenReported bool
}

// endQuickEnds ends a run of quick ends: a reader lasted, or the container
// stopped.
func (s *logFollowState) endQuickEnds() { s.quickEnds, s.brokenReported = 0, false }

// logFollow follows a container's log across runtime log readers: the one
// follow implementation behind the live view (StreamLogs) and the log
// shipper (followOne). Each keeps its own state; the live view per stream,
// the shipper in the instance's record.
//
// A reader that ends by itself is followed by another while the container
// runs, from where the follow got to (a runtime that stamps its lines) or
// from the last tail lines again (one that does not, so lines may repeat but
// are not lost). The follow ends with a reason (*proto.LogtailEnd) when the
// container is not running, when logReaderQuickEnds readers in a row ended
// within logReaderQuickEnd while it runs, or, unless waitForLog, when no
// reader opens.
type logFollow struct {
	driver    runtime.Driver
	container string
	// mask masks the instance's secrets in the lines delivered.
	mask *instanceMask
	// tail is how many lines the first reader replays.
	tail int
	// waitForLog keeps trying to open a reader while the runtime has no log
	// yet (a container still being created) instead of ending.
	waitForLog bool
	state      *logFollowState
	// wait before the next reader; 0 is the default backoff (1 s, doubling
	// with each quick end in a row, at most logReaderWaitMax).
	wait time.Duration
	// quickEnd overrides logReaderQuickEnd in tests.
	quickEnd time.Duration
	// wake, once closed, cuts the wait before the next reader short: a
	// removal is draining the container, whose last lines the next reader
	// must get before the drain gives up on a quiet stream.
	wake <-chan struct{}
	// deliver takes one line; an error ends the follow with it.
	deliver func(line containerLine) error
	// opened runs after each reader opens; ended after a reader ended by
	// itself. Either may be nil.
	opened, ended func()
}

// run follows until ctx ends (its error), delivery fails (that error) or the
// follow ends with a reason.
func (f *logFollow) run(ctx context.Context) error {
	stamped, _ := f.driver.(runtime.StampedLogReader)
	for {
		rc, err := f.open(ctx, stamped)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if !f.waitForLog {
				return &proto.LogtailEnd{Code: proto.ErrorLogFollowUnavailable, Runtime: f.driver.Name()}
			}
			if !sleepCtx(ctx, time.Second) {
				return ctx.Err()
			}
			continue
		}
		if f.opened != nil {
			f.opened()
		}
		start := time.Now()
		err = f.read(ctx, rc, stamped != nil)
		if err != nil || ctx.Err() != nil {
			return firstErr(err, ctx.Err())
		}
		if f.ended != nil {
			f.ended()
		}
		if st, err := f.driver.Status(ctx, f.container); err == nil && (!st.Exists || !st.Running) {
			f.state.endQuickEnds()
			if st.Exists {
				if err := f.readRest(ctx, stamped); err != nil {
					return err
				}
			}
			return &proto.LogtailEnd{Code: proto.ErrorLogFollowContainerStopped}
		}
		// A reader that lasted is not a quick end, and ends the run of them:
		// a follow lives as long as its instance, and ends spread over days
		// say nothing about the log.
		if time.Since(start) >= f.quickEndAfter() {
			f.state.endQuickEnds()
		} else {
			f.state.quickEnds++
		}
		if f.state.quickEnds >= logReaderQuickEnds {
			return &proto.LogtailEnd{Code: proto.ErrorLogFollowBroken, Runtime: f.driver.Name(), Restarts: f.state.quickEnds}
		}
		if !f.sleep(ctx, f.backoff()) {
			return ctx.Err()
		}
	}
}

// sleep waits d unless wake closes first; false when ctx ended.
func (f *logFollow) sleep(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
	case <-f.wake:
	}
	return true
}

func (f *logFollow) backoff() time.Duration {
	if f.wait > 0 {
		return f.wait
	}
	return min(time.Second<<max(f.state.quickEnds-1, 0), logReaderWaitMax)
}

func (f *logFollow) quickEndAfter() time.Duration {
	if f.quickEnd > 0 {
		return f.quickEnd
	}
	return logReaderQuickEnd
}

// open opens the next reader: the last tail lines first, then, on a runtime
// that stamps its lines, from the position on.
func (f *logFollow) open(ctx context.Context, stamped runtime.StampedLogReader) (io.ReadCloser, error) {
	f.mask.renew(ctx)
	switch {
	case stamped == nil:
		return f.driver.Logs(ctx, f.container, true, f.tail)
	case f.state.pos.same == 0:
		return stamped.StampedLogs(ctx, f.container, true, f.tail, time.Time{})
	default:
		return stamped.StampedLogs(ctx, f.container, true, 0, f.state.pos.at)
	}
}

// readRest delivers what a stopped container wrote after the position once
// more without following: a reader that ended early (a broken log) and the
// container stopping before the next one opened would otherwise lose its
// last lines. A reader that reached the container's end leaves nothing to
// deliver. Without stamps there is no position to read from, and nothing is
// read. A container removed since its status was read has no log left, and
// the stop is the follow's end; a log the runtime cannot open ends the follow
// as unavailable, as the first reader would.
func (f *logFollow) readRest(ctx context.Context, stamped runtime.StampedLogReader) error {
	if stamped == nil || f.state.pos.same == 0 {
		return nil
	}
	rc, err := stamped.StampedLogs(ctx, f.container, false, 0, f.state.pos.at)
	switch {
	case errors.Is(err, runtime.ErrContainerNotFound):
		return nil
	case err != nil:
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return &proto.LogtailEnd{Code: proto.ErrorLogFollowUnavailable, Runtime: f.driver.Name()}
	}
	return firstErr(f.read(ctx, rc, true), ctx.Err())
}

// read delivers one reader's lines until it ends, skipping what the follow
// delivered before. The reader is closed when ctx ends, which ends the scan.
func (f *logFollow) read(ctx context.Context, rc io.ReadCloser, stamped bool) error {
	done := make(chan struct{})
	defer close(done)
	go func() {
		select {
		case <-ctx.Done():
		case <-done:
		}
		_ = rc.Close()
	}()
	var skip *replaySkip
	if stamped && f.state.pos.same > 0 {
		skip = &replaySkip{pos: f.state.pos}
	}
	sc := newLogScanner(rc, stamped)
	sc.holdBack = f.mask.holdBack
	for sc.Scan() {
		at := sc.At()
		if skip != nil && !skip.keep(at) {
			continue
		}
		if err := f.deliver(f.mask.line(sc.Text())); err != nil {
			return err
		}
		f.state.pos.delivered(at)
	}
	// A reader that failed (the runtime's CLI exiting non-zero) ended like
	// one that reached its end: the container's state says which it was.
	return nil
}

// readLogFrom reads what a container's log holds after pos without following
// (its last max lines), for a container no follower is reading. A runtime
// that does not stamp its lines, or a zero pos, gives the last max lines.
func readLogFrom(ctx context.Context, driver runtime.Driver, container string, mask *instanceMask, pos logPosition, max int) ([]containerLine, error) {
	mask.renew(ctx)
	stamped, ok := driver.(runtime.StampedLogReader)
	var rc io.ReadCloser
	var err error
	switch {
	case !ok:
		rc, err = driver.Logs(ctx, container, false, max)
	case pos.same == 0:
		rc, err = stamped.StampedLogs(ctx, container, false, max, time.Time{})
	default:
		rc, err = stamped.StampedLogs(ctx, container, false, 0, pos.at)
	}
	if err != nil {
		return nil, err
	}
	defer rc.Close()
	var skip *replaySkip
	if ok && pos.same > 0 {
		skip = &replaySkip{pos: pos}
	}
	sc := newLogScanner(rc, ok)
	sc.holdBack = mask.holdBack
	// Drivers honor the tail; the window guards against one that does not
	// and bounds a read from a position.
	var lines []containerLine
	for sc.Scan() {
		if skip != nil && !skip.keep(sc.At()) {
			continue
		}
		lines = append(lines, mask.line(sc.Text()))
		if len(lines) > 2*max {
			lines = append(lines[:0], lines[len(lines)-max:]...)
		}
	}
	if len(lines) > max {
		lines = lines[len(lines)-max:]
	}
	return lines, nil
}

func sleepCtx(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

func firstErr(errs ...error) error {
	for _, err := range errs {
		if err != nil {
			return err
		}
	}
	return nil
}
