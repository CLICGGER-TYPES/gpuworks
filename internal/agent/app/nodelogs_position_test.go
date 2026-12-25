package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// The tests of the node-log follower's position: the file it keeps it in,
// and when a position is kept or dropped. The follower's streams, restarts
// and waits are in nodelogs_follow_test.go, with the journalctl the tests
// run.

// The follower keeps its position in a file of its own in the agent's state
// directory, so an agent that restarts goes on from where it was instead of
// shipping the last 10 alerts again: from the cursor a stream ended with,
// or, for a stream that was cut with the agent (journalctl is killed and
// prints no cursor), from the time of the cut.
func TestNodeLogFollowGoesOnFromItsPositionAfterAnAgentRestart(t *testing.T) {
	journal, calls := revertingJournalctl(t)
	appendJournal(t, journal, 1, 4)
	positionFile := filepath.Join(t.TempDir(), nodeLogPositionFile)
	start := func(rounds int, during func(round int)) []string {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		round := 0
		f, shipped, _ := followerFor(t, journald{}, func(context.Context, time.Duration) {
			round++
			if during != nil {
				during(round)
			}
			if round == rounds {
				cancel()
			}
		})
		f.positionFile = positionFile
		f.run(ctx)
		return shipped()
	}

	if got := strings.Join(start(1, nil), "\n"); got != alerts(1, 4) {
		t.Fatalf("the first agent shipped:\n%s", got)
	}
	// The agent restarts; two alerts arrived meanwhile.
	appendJournal(t, journal, 5, 6)
	if got := strings.Join(start(1, nil), "\n"); got != alerts(5, 6) {
		t.Fatalf("after a restart the agent shipped:\n%s\nwant only what is new:\n%s", got, alerts(5, 6))
	}
	argv := journalctlCalls(t, calls)
	if len(argv) != 2 || argv[1] != "-f -p warning --merge --show-cursor --after-cursor s=4 -u docker" {
		t.Fatalf("journalctl ran %q, want the second from the first's cursor", argv)
	}
	info, err := os.Stat(positionFile)
	if err != nil || info.Size() > nodeLogPositionMax || info.Mode().Perm() != 0o600 {
		t.Fatalf("position file: %v, %+v", err, info)
	}
	if left, _ := filepath.Glob(positionFile + "*"); len(left) != 1 {
		t.Fatalf("files left beside the position: %v", left)
	}
}

// A stream that follows for long ends only when it is cut: with the agent,
// or with journalctl itself. It prints no cursor then, so the position kept
// for the next agent is the time up to which lines were shipped.
func TestNodeLogFollowKeepsTheTimeOfAStreamThatWasCut(t *testing.T) {
	positionFile := filepath.Join(t.TempDir(), nodeLogPositionFile)
	source := &endingSource{open: func(int) (string, time.Duration, error) {
		return "dockerd[1]: level=warning msg=\"alert 1\"\n", time.Hour, nil
	}}
	f, shipped, _ := followerFor(t, source, func(context.Context, time.Duration) {})
	f.positionFile = positionFile
	before := time.Now()
	stop := runInBackground(t, f)
	waitUntil(t, "the alert to be shipped", func() bool { return len(shipped()) > 0 })
	stop()

	next := &nodeLogFollower{positionFile: positionFile, log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	next.loadPosition()
	if next.pos.Cursor != "" || next.pos.Since.Before(before) || next.pos.Since.After(time.Now()) {
		t.Fatalf("position after a cut stream = %+v, want the time of the cut", next.pos)
	}
}

// A position file that is damaged, too large or not the follower's own
// starts the follow as a first one. A cursor in it that journalctl refuses
// (exit 1, nothing shown) is not tried for good: after three such starts one
// start without it is answered, and the follow goes on from there.
func TestNodeLogFollowSurvivesABadPositionFile(t *testing.T) {
	for name, content := range map[string]string{
		"not JSON":  "\x00\x01 garbage",
		"too large": `{"cursor":"` + strings.Repeat("s", nodeLogPositionMax) + `"}`,
		"empty":     "",
	} {
		positionFile := filepath.Join(t.TempDir(), nodeLogPositionFile)
		if err := os.WriteFile(positionFile, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		f := &nodeLogFollower{positionFile: positionFile, log: slog.New(slog.NewTextHandler(io.Discard, nil))}
		f.loadPosition()
		if f.pos != (NodeLogPosition{}) {
			t.Errorf("%s: position %+v, want a first stream's", name, f.pos)
		}
	}

	journal, calls := revertingJournalctl(t)
	appendJournal(t, journal, 1, 3)
	positionFile := filepath.Join(t.TempDir(), nodeLogPositionFile)
	learned := time.Now().Add(-time.Hour).Truncate(time.Microsecond)
	saved := &nodeLogFollower{positionFile: positionFile, log: slog.New(slog.NewTextHandler(io.Discard, nil)), pos: NodeLogPosition{Cursor: "garbage", at: learned}}
	saved.savePosition()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	round := 0
	f, shipped, _ := followerFor(t, journald{}, func(context.Context, time.Duration) {
		if round++; round == nodeLogQuickEnds+2 {
			cancel()
		}
	})
	f.positionFile = positionFile
	f.run(ctx)
	argv := journalctlCalls(t, calls)
	if len(argv) != nodeLogQuickEnds+2 {
		t.Fatalf("journalctl ran %d times: %q", len(argv), argv)
	}
	for i, call := range argv {
		switch {
		case i < nodeLogQuickEnds && !strings.Contains(call, "--after-cursor garbage"):
			t.Fatalf("start %d: %q, want the saved cursor", i, call)
		case i == nodeLogQuickEnds && call != "-f -p warning --merge --show-cursor -u docker":
			t.Fatalf("start %d: %q, want one without a position", i, call)
		case i > nodeLogQuickEnds && !strings.Contains(call, "--after-cursor s=3"):
			t.Fatalf("start %d: %q, want the cursor that start ended with", i, call)
		}
	}
	if got := strings.Join(shipped(), "\n"); got != alerts(1, 3) {
		t.Fatalf("shipped:\n%s\nwant the alerts, once", got)
	}
}

// A journalctl that follows is killed with its agent and prints no cursor.
// Killed hard, the agent runs none of its own end-of-stream steps either:
// what the next agent finds is what the follower saved while the stream
// went on, the time up to which it had shipped. It starts there and ships
// what came after, not the alerts already shipped.
func TestNodeLogFollowSavesItsPositionWhileAStreamGoesOn(t *testing.T) {
	t.Setenv("JOURNAL_FOLLOWS", "1")
	journal, calls := revertingJournalctl(t)
	appendJournal(t, journal, 1, 3)
	positionFile := filepath.Join(t.TempDir(), nodeLogPositionFile)

	// The first agent: its follower's stream goes on, and the agent is
	// killed, which here is a follower whose position file is put back as
	// the kill found it (nothing it does after is kept).
	first, shipped, _ := followerFor(t, journald{}, func(context.Context, time.Duration) {})
	first.positionFile = positionFile
	first.saveEvery = time.Millisecond
	stopFirst := runInBackground(t, first)
	var got []string
	waitUntil(t, "the first three alerts", func() bool { got = append(got, shipped()...); return len(got) >= 3 })
	var killed []byte
	waitUntil(t, "a position saved while the stream went on", func() bool {
		killed, _ = os.ReadFile(positionFile)
		return len(killed) > 0
	})
	time.Sleep(5 * time.Millisecond) // the alerts after the kill are later than the saved time
	appendJournal(t, journal, 4, 5)
	stopFirst()
	if err := os.WriteFile(positionFile, killed, 0o600); err != nil { // undo the graceful end's save
		t.Fatal(err)
	}

	next, shippedNext, _ := followerFor(t, journald{}, func(context.Context, time.Duration) {})
	next.positionFile = positionFile
	stopNext := runInBackground(t, next)
	var after []string
	waitUntil(t, "the alerts that came after the kill", func() bool { after = append(after, shippedNext()...); return len(after) >= 2 })
	stopNext()
	if strings.Join(after, "\n") != alerts(4, 5) {
		t.Fatalf("the next agent shipped:\n%s\nwant what came after the saved time:\n%s", strings.Join(after, "\n"), alerts(4, 5))
	}
	if argv := journalctlCalls(t, calls); len(argv) != 2 || !strings.Contains(argv[1], "--since @") {
		t.Fatalf("journalctl ran %q, want the second from the saved time", argv)
	}
}

// The position file is the follower's own: it is written by creating a new
// file beside it and renaming that over it, and read only when it is a
// regular file. A symbolic link planted at its name, or at a temporary
// name, is neither written through nor read through.
func TestNodeLogPositionFileDoesNotFollowSymlinks(t *testing.T) {
	quiet := slog.New(slog.NewTextHandler(io.Discard, nil))
	for _, planted := range []string{nodeLogPositionFile, nodeLogPositionFile + ".tmp"} {
		dir := t.TempDir()
		victim := filepath.Join(t.TempDir(), "victim")
		if err := os.WriteFile(victim, []byte(`{"cursor":"s=planted"}`), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(victim, filepath.Join(dir, planted)); err != nil {
			t.Fatal(err)
		}
		positionFile := filepath.Join(dir, nodeLogPositionFile)

		reader := &nodeLogFollower{positionFile: positionFile, log: quiet}
		reader.loadPosition()
		if reader.pos != (NodeLogPosition{}) {
			t.Fatalf("link at %s: a position was read through a symbolic link: %+v", planted, reader.pos)
		}

		writer := &nodeLogFollower{positionFile: positionFile, log: quiet, pos: NodeLogPosition{Cursor: "s=7", at: time.Now()}}
		writer.savePosition()
		if got, _ := os.ReadFile(victim); string(got) != `{"cursor":"s=planted"}` {
			t.Fatalf("link at %s: saving wrote through the link: %q", planted, got)
		}
		info, err := os.Lstat(positionFile)
		if err != nil || !info.Mode().IsRegular() {
			t.Fatalf("link at %s: the position file after a save: %v %v", planted, info, err)
		}
		reader = &nodeLogFollower{positionFile: positionFile, log: quiet}
		reader.loadPosition()
		if reader.pos.Cursor != "s=7" {
			t.Fatalf("link at %s: position read back = %+v", planted, reader.pos)
		}
	}
}

// A cursor that cannot be a journal cursor (a control character, a length no
// cursor has) is taken neither from the position file nor from a stream's
// closing line, so the follower never holds a position its journalctl
// cannot even be started with.
func TestNodeLogFollowTakesNoCursorThatCannotBeOne(t *testing.T) {
	quiet := slog.New(slog.NewTextHandler(io.Discard, nil))
	bad := map[string]string{
		"a NUL":            "s=1\x00i=2",
		"a tab":            "s=1\ti=2",
		"an escape":        "s=1\x1b[0m",
		"longer than any":  "s=" + strings.Repeat("a", nodeLogCursorMax),
		"a leading hyphen": "--user",
		"not ASCII":        "s=\u00e9",
	}
	for name, cursor := range bad {
		positionFile := filepath.Join(t.TempDir(), nodeLogPositionFile)
		data, err := json.Marshal(savedNodeLogPosition{Cursor: cursor, SinceUS: 1})
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(positionFile, data, 0o600); err != nil {
			t.Fatal(err)
		}
		f := &nodeLogFollower{positionFile: positionFile, log: quiet}
		f.loadPosition()
		if f.pos != (NodeLogPosition{}) {
			t.Errorf("a saved cursor with %s was loaded: %+v", name, f.pos)
		}

		// The same cursor as a stream's closing line: the stream carried
		// entries, so the next starts at its end, by time.
		end := time.Unix(2000, 0)
		got := NodeLogPosition{Cursor: "s=1", at: time.Unix(1000, 0)}.next(nodeLogStreamEnd{lines: 2, cursor: cursor, spoke: true}, end)
		if got != (NodeLogPosition{Since: end}) {
			t.Errorf("a closing cursor with %s was taken: %+v", name, got)
		}
	}
}

// failingSource is a node-log source whose streams cannot be started, as
// when the process cannot be forked.
type failingSource struct {
	err  error
	from []NodeLogPosition
}

func (s *failingSource) Stream(_ context.Context, _ []string, from NodeLogPosition) (io.ReadCloser, error) {
	s.from = append(s.from, from)
	return nil, s.err
}

func savedPosition(t *testing.T, positionFile string) NodeLogPosition {
	t.Helper()
	f := &nodeLogFollower{positionFile: positionFile, log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	f.loadPosition()
	return f.pos
}

// A stream that cannot be started says nothing about the position: the
// process could not be forked, or the agent is stopping. The position is
// kept, in memory and in its file, and the next start uses it again.
func TestNodeLogFollowKeepsItsPositionWhenAStreamCannotStart(t *testing.T) {
	quiet := slog.New(slog.NewTextHandler(io.Discard, nil))
	learned := time.Now().Add(-time.Hour).Truncate(time.Microsecond)
	want := NodeLogPosition{Cursor: "s=41", at: learned}

	t.Run("the process cannot be forked", func(t *testing.T) {
		positionFile := filepath.Join(t.TempDir(), nodeLogPositionFile)
		(&nodeLogFollower{positionFile: positionFile, log: quiet, pos: want}).savePosition()
		source := &failingSource{err: errors.New("fork/exec /usr/bin/journalctl: resource temporarily unavailable")}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		round := 0
		f, _, _ := followerFor(t, source, func(context.Context, time.Duration) {
			if round++; round == 4 {
				cancel()
			}
		})
		f.positionFile = positionFile
		f.run(ctx)
		if len(source.from) != 4 {
			t.Fatalf("%d starts, want 4", len(source.from))
		}
		for i, from := range source.from {
			if from.Cursor != want.Cursor {
				t.Fatalf("start %d from %+v, want the saved cursor every time", i, from)
			}
		}
		if got := savedPosition(t, positionFile); got.Cursor != want.Cursor || !got.at.Equal(learned) {
			t.Fatalf("position file after failed starts = %+v, want %+v", got, want)
		}
	})

	t.Run("the agent is stopping", func(t *testing.T) {
		revertingJournalctl(t)
		positionFile := filepath.Join(t.TempDir(), nodeLogPositionFile)
		(&nodeLogFollower{positionFile: positionFile, log: quiet, pos: want}).savePosition()
		before, err := os.ReadFile(positionFile)
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(t.Context())
		cancel() // the agent's own context is over before the stream starts
		f, _, _ := followerFor(t, journald{}, func(context.Context, time.Duration) { t.Error("the follower waited to try again") })
		f.positionFile = positionFile
		f.run(ctx)
		if after, _ := os.ReadFile(positionFile); !bytes.Equal(after, before) {
			t.Fatalf("position file after a start under a cancelled context = %s, want it untouched: %s", after, before)
		}
	})
}

// A journalctl that cannot read the journal for a while (it fails with a
// message that is not about the position) does not cost the position either:
// once it reads again, the follower ships everything since, not the last 10.
func TestNodeLogFollowKeepsItsPositionWhileTheJournalIsUnreadable(t *testing.T) {
	for _, form := range []string{"cursor", "time"} {
		t.Run("a position by "+form, func(t *testing.T) {
			t.Setenv("JOURNAL_UNREADABLE", "1")
			journal, calls := revertingJournalctl(t)
			appendJournal(t, journal, 1, 2)
			positionFile := filepath.Join(t.TempDir(), nodeLogPositionFile)
			pos := NodeLogPosition{Cursor: "s=2", at: time.Now()}
			if form == "time" {
				pos = NodeLogPosition{Since: time.Now()}
			}
			(&nodeLogFollower{positionFile: positionFile, log: slog.New(slog.NewTextHandler(io.Discard, nil)), pos: pos}).savePosition()
			time.Sleep(5 * time.Millisecond)
			appendJournal(t, journal, 3, 5) // arrive while the journal cannot be read
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			round := 0
			f, shipped, _ := followerFor(t, journald{}, func(context.Context, time.Duration) {
				switch round++; round {
				case nodeLogQuickEnds + 2: // well past three quick failures
					os.Unsetenv("JOURNAL_UNREADABLE")
				case nodeLogQuickEnds + 3:
					cancel()
				}
			})
			f.positionFile = positionFile
			f.run(ctx)
			if got := strings.Join(shipped(), "\n"); got != alerts(3, 5) {
				t.Fatalf("after the journal read again the follower shipped:\n%s\nwant everything since its position, once:\n%s\njournalctl ran %q", got, alerts(3, 5), journalctlCalls(t, calls))
			}
		})
	}
}

// A state directory that cannot be written is said once, not at every save,
// and said again only after a save has worked in between.
func TestNodeLogPositionSaveFailureIsLoggedOnce(t *testing.T) {
	var records bytes.Buffer
	missing := filepath.Join(t.TempDir(), "gone", nodeLogPositionFile)
	f := &nodeLogFollower{positionFile: missing, log: slog.New(slog.NewTextHandler(&records, nil)), pos: NodeLogPosition{Cursor: "s=1"}}
	for i := 0; i < 5; i++ {
		f.savePosition()
	}
	if n := strings.Count(records.String(), "node log position not saved"); n != 1 {
		t.Fatalf("%d records for five failed saves, want 1:\n%s", n, records.String())
	}
	if err := os.MkdirAll(filepath.Dir(missing), 0o755); err != nil {
		t.Fatal(err)
	}
	f.savePosition()
	if err := os.RemoveAll(filepath.Dir(missing)); err != nil {
		t.Fatal(err)
	}
	f.savePosition()
	if n := strings.Count(records.String(), "node log position not saved"); n != 2 {
		t.Fatalf("%d records, want a second one after a save had worked:\n%s", n, records.String())
	}
}

// A journalctl that refuses the time the follower names, in systemd 255's
// words ("Failed to parse timestamp") or in none this agent knows, and has
// never taken a time from this follower: after three quick starts one start
// without the position is answered, and the position is dropped then, not
// before. Node logs keep coming, at the price of the last 10 alerts again.
func TestNodeLogFollowDropsATimeAnUntriedJournalctlRefuses(t *testing.T) {
	for _, wording := range []string{"1", "quiet"} {
		t.Setenv("JOURNAL_REFUSES_SINCE", wording)
		journal, calls := revertingJournalctl(t)
		appendJournal(t, journal, 1, 2)
		positionFile := filepath.Join(t.TempDir(), nodeLogPositionFile)
		(&nodeLogFollower{positionFile: positionFile, log: slog.New(slog.NewTextHandler(io.Discard, nil)), pos: NodeLogPosition{Since: time.Now().Add(-time.Hour)}}).savePosition()
		ctx, cancel := context.WithCancel(t.Context())
		round := 0
		f, shipped, _ := followerFor(t, journald{}, func(context.Context, time.Duration) {
			if round++; round == nodeLogQuickEnds+1 {
				cancel()
			}
		})
		f.positionFile = positionFile
		f.run(ctx)
		cancel()
		argv := journalctlCalls(t, calls)
		if len(argv) != nodeLogQuickEnds+1 {
			t.Fatalf("wording %s: journalctl ran %d times: %q", wording, len(argv), argv)
		}
		for i, call := range argv {
			if byTime := strings.Contains(call, "--since @"); byTime != (i < nodeLogQuickEnds) {
				t.Fatalf("wording %s, start %d: %q; want the saved time for %d starts, then one without a position", wording, i, call, nodeLogQuickEnds)
			}
		}
		if got := strings.Join(shipped(), "\n"); got != alerts(1, 2) {
			t.Fatalf("wording %s: shipped:\n%s", wording, got)
		}
		if got := savedPosition(t, positionFile); got.Cursor != "s=2" {
			t.Fatalf("wording %s: position file = %+v, want the answered start's cursor", wording, got)
		}
	}

	// A follower whose journalctl has answered a start by time keeps its
	// time through the same silence.
	tried := &nodeLogFollower{log: slog.New(slog.NewTextHandler(io.Discard, nil)), pos: NodeLogPosition{Since: time.Now()}, timeTaken: true}
	for i := 0; i < 2*nodeLogQuickEnds; i++ {
		tried.afterStream(tried.pos, nodeLogStreamEnd{}, streamOutcome{quick: true}, time.Now())
	}
	if tried.pos.Since.IsZero() {
		t.Fatal("a time this journalctl had taken before was dropped on silence")
	}
}
