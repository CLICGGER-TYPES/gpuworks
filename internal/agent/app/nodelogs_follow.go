package app

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

const (
	// nodeLogFollowWait is the wait before the next stream after one ended.
	nodeLogFollowWait = 30 * time.Second
	// nodeLogFollowWaitMax bounds that wait while streams keep ending
	// quickly: it doubles with each quick end in a row.
	nodeLogFollowWaitMax = 10 * time.Minute
	// nodeLogQuickEnd: a stream that ends (or cannot be opened) sooner than
	// this after it opened is a quick end, whatever its exit status.
	// journalctl -f that cannot watch the journal (no inotify instance left)
	// shows the recent entries and exits 0.
	nodeLogQuickEnd = time.Minute
	// nodeLogQuickEnds in a row are recorded with nodeLogFollowBrokenCode.
	nodeLogQuickEnds = 3
	// nodeLogFollowBrokenCode is the code of the agent's own log record of
	// a node-log follow that keeps ending right after it starts. Nothing
	// sends it to the server, so it is not one of proto's codes and has no
	// text in the console.
	nodeLogFollowBrokenCode = "NODE_LOG_FOLLOW_BROKEN"
	// nodeLogPositionFile, in the agent's state directory, holds where the
	// follower got to (nodeLogFollower.savePosition).
	nodeLogPositionFile = "node-log-position.json"
	// nodeLogPositionMax bounds that file.
	nodeLogPositionMax = 4096
	// nodeLogPositionEvery is how often, at most, a stream that goes on
	// saves the time up to which it has shipped.
	nodeLogPositionEvery = time.Minute
	// nodeLogCursorMax bounds a saved cursor: journald's are about 150
	// bytes of printable ASCII.
	nodeLogCursorMax = 512
)

// nodeLogStreamEnd is how one node-log stream ended: the entries it carried
// and the cursor the source closed it with ("" when it gave none: it was
// killed, or showed nothing).
type nodeLogStreamEnd struct {
	lines  int
	cursor string
	// spoke: the source wrote a line of any kind, its own closing lines
	// included.
	spoke bool
}

// next is where the stream after one that started at p and ended at `at`
// with end starts: after the cursor the source gave, when it can be one
// (plausibleCursor); else, when the stream carried entries, at its end; else
// (it showed nothing) where p was. No start repeats an entry an earlier
// stream carried.
func (p NodeLogPosition) next(end nodeLogStreamEnd, at time.Time) NodeLogPosition {
	switch {
	case end.cursor != "" && plausibleCursor(end.cursor):
		return NodeLogPosition{Cursor: end.cursor, at: at}
	case end.lines > 0:
		return NodeLogPosition{Since: at}
	default:
		return p
	}
}

// streamOutcome is how a stream ended beyond what it carried: quick (within
// the quick-end time of opening), and what the source wrote to its standard
// error.
type streamOutcome struct {
	quick  bool
	detail string
}

// nodeLogFollower keeps a node-log stream open for the agent's lifetime. A
// stream that ends (journal rotation, a journald restart) is followed by the
// next from where it ended, after a wait that grows while streams keep
// ending quickly and starts over once one stays open. Streams that keep
// ending quickly are recorded once, with their code, and once more when a
// stream stays open again. Only run's goroutine touches its state.
type nodeLogFollower struct {
	source NodeLogSource
	units  []string
	log    *slog.Logger
	// ship consumes one stream (NodeRuntime.followNodeLogs); it calls
	// lasting once the stream has stayed open for lastingAfter, and shipped
	// after each batch it hands on.
	ship func(ctx context.Context, rc io.ReadCloser, lastingAfter time.Duration, lasting, shipped func()) nodeLogStreamEnd
	// quickEnd and sleep replace nodeLogQuickEnd and the wait in tests.
	quickEnd time.Duration
	sleep    func(ctx context.Context, d time.Duration)
	// positionFile is the follower's own file for pos, so an agent that
	// restarts goes on from it; "" keeps the position in memory only.
	positionFile string
	savedAt      time.Time
	// saveEvery replaces nodeLogPositionEvery in tests; loaded says the
	// position was read (or given) already; saveFailed that the last save
	// failed and was logged.
	saveEvery  time.Duration
	loaded     bool
	saveFailed bool

	pos   NodeLogPosition
	quick int // quick ends in a row
	// What the follower knows about its position being one the source
	// takes (afterStream). cursorOurs: pos.Cursor came from a stream of this
	// process. timeTaken: a stream started by a time was answered. silent:
	// quick ends in a row, of streams that wrote nothing, from a position
	// neither says so of. testing: the current stream was started without a
	// position to find out whether held is the reason for them.
	cursorOurs, timeTaken bool
	silent                int
	testing               bool
	held                  NodeLogPosition
	recorded              bool // the quick ends are on record and no stream has lasted since
}

func (f *nodeLogFollower) run(ctx context.Context) {
	quickEnd := f.quickEnd
	if quickEnd <= 0 {
		quickEnd = nodeLogQuickEnd
	}
	if !f.loaded {
		f.loadPosition()
	}
	for {
		opened := time.Now()
		rc, err := f.source.Stream(ctx, f.units, f.pos)
		if errors.Is(err, ErrNoNodeLogs) {
			f.log.Info("node logs are not followed: the node has no journalctl", "err", err)
			return
		}
		detail := ""
		if err != nil {
			// The stream could not be started: the process could not be
			// forked, or the agent is stopping. That says nothing about the
			// position, which is kept as it is, in memory and in its file.
			detail = err.Error()
			f.testing, f.pos = false, f.currentPosition()
		} else {
			started := f.pos
			end := f.ship(ctx, rc, quickEnd, f.lasted, f.shipped)
			_ = rc.Close()
			outcome := streamOutcome{quick: time.Since(opened) < quickEnd}
			if d, ok := rc.(interface{ EndDetail() string }); ok {
				outcome.detail = d.EndDetail()
			}
			detail = outcome.detail
			if ctx.Err() != nil {
				// Cut with the agent: where it got to is all there is to keep.
				if !f.testing {
					f.pos = started.next(end, time.Now())
					f.savePosition()
				}
				return
			}
			f.afterStream(started, end, outcome, time.Now())
		}
		if ctx.Err() != nil {
			return
		}
		wait := f.ended(time.Since(opened) < quickEnd, detail)
		if f.sleep != nil {
			f.sleep(ctx, wait)
		} else {
			select {
			case <-ctx.Done():
			case <-time.After(wait):
			}
		}
		if ctx.Err() != nil {
			return
		}
	}
}

// currentPosition is the position the follower holds: held while a stream
// started without one is testing it.
func (f *nodeLogFollower) currentPosition() NodeLogPosition {
	if f.testing {
		return f.held
	}
	return f.pos
}

// afterStream sets where the next stream starts after one that started at
// started and ended with end, and saves it.
//
// A position is given up only when the source is shown to be what refuses
// it. The follower does not read the source's words for a refusal (they are
// another program's text, and differ by version); it reads what the source
// does. nodeLogQuickEnds streams in a row that end quickly without a line,
// from a position the follower has no proof the source takes (a cursor read
// from the file, a time before any start by time was answered), may be a
// refusal of the position or a journal that cannot be read for a while,
// which is no reason to lose it. One stream is then started without a
// position to tell: if that one is answered, the position was the reason
// and is dropped; if it fails the same way, the position is kept.
//
// Giving a position up costs what it stood for: the stream that replaces it
// is a first one, which shows the last 10 entries, so entries between the
// position and those 10 are not shipped.
func (f *nodeLogFollower) afterStream(started NodeLogPosition, end nodeLogStreamEnd, outcome streamOutcome, now time.Time) {
	answered := end.spoke || !outcome.quick
	if f.testing {
		f.testing = false
		if !answered {
			// It failed without a position too: the position was not why.
			f.pos, f.silent = f.held, 0
			return
		}
		f.log.Warn("node log position dropped: the source answers without it and not with it; entries before the latest 10 may be missing", "detail", outcome.detail)
	}
	f.pos = started.next(end, now)
	if f.pos.Cursor != "" && f.pos != started {
		f.cursorOurs = true
	}
	switch {
	case answered:
		f.silent = 0
		if !started.Since.IsZero() {
			f.timeTaken = true
		}
	case started == (NodeLogPosition{}) || started.Cursor != "" && f.cursorOurs || !started.Since.IsZero() && f.timeTaken:
		// No position, or one the source is known to take.
	default:
		if f.silent++; f.silent >= nodeLogQuickEnds {
			// Start one stream without the position; the file keeps it.
			f.held, f.pos, f.testing, f.silent = f.pos, NodeLogPosition{}, true, 0
			return
		}
	}
	f.savePosition()
}

// lasted is called once a stream has stayed open for the quick-end time.
func (f *nodeLogFollower) lasted() {
	f.quick = 0
	if f.recorded {
		f.recorded = false
		f.log.Info("node log follow is back: the stream stays open", "code", nodeLogFollowBrokenCode)
	}
}

// ended counts a stream's end and returns the wait before the next stream.
func (f *nodeLogFollower) ended(quick bool, detail string) time.Duration {
	if !quick {
		f.quick = 0
		return nodeLogFollowWait
	}
	f.quick++
	wait := nodeLogFollowWaitMax
	if shift := f.quick - 1; shift < 16 && nodeLogFollowWait<<shift < nodeLogFollowWaitMax {
		wait = nodeLogFollowWait << shift
	}
	if f.quick >= nodeLogQuickEnds && !f.recorded {
		f.recorded = true
		f.log.Warn("node log follow keeps ending right after it starts; node logs are not shipped meanwhile",
			"code", nodeLogFollowBrokenCode, "restarts", f.quick, "next_follow_in", wait, "detail", detail)
	}
	return wait
}

// shipped is called after each batch a stream hands on. A stream that goes
// on prints no cursor until it ends, and one cut with the agent prints none
// at all, so the time up to which lines were shipped is saved, at most every
// nodeLogPositionEvery: an agent that is killed starts its next stream
// there.
func (f *nodeLogFollower) shipped() {
	now := time.Now()
	f.pos = NodeLogPosition{Since: now}
	every := f.saveEvery
	if every <= 0 {
		every = nodeLogPositionEvery
	}
	if now.Sub(f.savedAt) >= every {
		f.savePosition()
	}
}

// savedNodeLogPosition is nodeLogPositionFile's content.
type savedNodeLogPosition struct {
	Cursor string `json:"cursor,omitempty"`
	// SinceUS is the position's time in Unix microseconds: Since, or for a
	// cursor the time it was learned at.
	SinceUS int64 `json:"since_us,omitempty"`
}

// savePosition writes pos to the follower's file: a new file created beside
// it (os.CreateTemp: exclusive, under a name nobody can plant) and renamed
// over it, so a reader never finds half a position and nothing is written
// through a link at the file's name. A failure is logged once until a save
// works again, and the follow goes on with the position in memory.
func (f *nodeLogFollower) savePosition() {
	if f.positionFile == "" {
		return
	}
	f.savedAt = time.Now()
	saved := savedNodeLogPosition{Cursor: f.pos.Cursor}
	switch {
	case f.pos.Cursor != "" && !f.pos.at.IsZero():
		saved.SinceUS = f.pos.at.UnixMicro()
	case !f.pos.Since.IsZero():
		saved.SinceUS = f.pos.Since.UnixMicro()
	}
	err := writeNodeLogPosition(f.positionFile, saved)
	switch {
	case err == nil:
		f.saveFailed = false
	case !f.saveFailed:
		f.saveFailed = true
		f.log.Warn("node log position not saved; an agent restart may ship the latest node alerts again", "path", filepath.Base(f.positionFile), "err", err)
	}
}

func writeNodeLogPosition(path string, saved savedNodeLogPosition) error {
	data, err := json.Marshal(saved)
	if err != nil {
		return err
	}
	if len(data) > nodeLogPositionMax {
		return errors.New("position larger than its file may be")
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".*")
	if err != nil {
		return err
	}
	_, werr := tmp.Write(data)
	if cerr := tmp.Close(); werr == nil {
		werr = cerr
	}
	if werr == nil {
		werr = os.Rename(tmp.Name(), path)
	}
	if werr != nil {
		_ = os.Remove(tmp.Name())
	}
	return werr
}

// loadPosition reads the position an earlier agent saved. A file that is
// missing, not a regular file (a link is not followed), too large or not a
// position, and a cursor that cannot be one, leave the follower at a first
// stream's start.
func (f *nodeLogFollower) loadPosition() {
	f.loaded = true
	if f.positionFile == "" {
		return
	}
	file, err := os.OpenFile(f.positionFile, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() > nodeLogPositionMax {
		return
	}
	data, err := io.ReadAll(io.LimitReader(file, nodeLogPositionMax+1))
	var saved savedNodeLogPosition
	if err != nil || len(data) > nodeLogPositionMax || json.Unmarshal(data, &saved) != nil || !plausibleCursor(saved.Cursor) {
		return
	}
	var at time.Time
	if saved.SinceUS > 0 {
		at = time.UnixMicro(saved.SinceUS)
	}
	if saved.Cursor != "" {
		f.pos = NodeLogPosition{Cursor: saved.Cursor, at: at}
	} else {
		f.pos = NodeLogPosition{Since: at}
	}
}

// plausibleCursor reports whether a saved cursor may be handed to
// journalctl: empty, or printable ASCII without spaces of at most
// nodeLogCursorMax bytes that does not begin like an option. A journald
// cursor is "s=...;i=...;b=...;m=...;t=...;x=...".
func plausibleCursor(cursor string) bool {
	if len(cursor) > nodeLogCursorMax || strings.HasPrefix(cursor, "-") {
		return false
	}
	for i := 0; i < len(cursor); i++ {
		if c := cursor[i]; c <= ' ' || c > '~' {
			return false
		}
	}
	return true
}
