package app

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/proto"
)

// revertingJournalctl puts a journalctl first on PATH that behaves as the
// real one (checked against systemd 255) does when it cannot watch the
// journal (no inotify instance left): it writes "Insufficient watch
// descriptors available. Reverting to -n." to its standard error, shows up
// to 10 entries and exits 0. Which 10, and what closes the output
// (--show-cursor), as the real one:
//
//   - no position: the last 10; the cursor of the last entry shown;
//
//   - --after-cursor: the first 10 after the cursor, and the cursor of the
//     last of them; with nothing after it, "-- No entries --" and the cursor
//     it was given; exit 1 "Failed to seek to cursor" for a cursor that is
//     not one;
//
//   - --since: the last 10 at or after that time;
//
//   - no entry at all: "-- No entries --" and no cursor.
//
//   - --since takes the follower's "@<unix seconds>.<microseconds>".
//
// With JOURNAL_FOLLOWS=1 in its environment it is a journalctl that can
// watch the journal: it shows every entry from the position (not ten: -f
// with --since or --after-cursor shows them all, plain -f the last 10),
// writes nothing to its standard error, and stays until it is killed (a
// minute at most), so it prints no cursor.
//
// With JOURNAL_REFUSES_SINCE=1 it refuses --since as the real one refuses a
// time it cannot parse: "Failed to parse timestamp: <it>" on its standard
// error, nothing on its output, exit 1. With JOURNAL_REFUSES_SINCE=quiet it
// refuses the same way without the message, as a journalctl with other
// words for it. The follower reads neither. With JOURNAL_UNREADABLE=1 it fails as one
// that cannot read the journal: a message of another kind, exit 1.
//
// The journal is the returned file, one entry a line, "<unix microseconds>
// <text>"; an entry's cursor is "s=<its line number>". calls records each
// argv.
func revertingJournalctl(t *testing.T) (journal, calls string) {
	t.Helper()
	dir := t.TempDir()
	journal, calls = filepath.Join(dir, "journal"), filepath.Join(dir, "calls")
	script := `#!/bin/sh
echo "$@" >> '` + calls + `'
after=""; since=""
while [ $# -gt 0 ]; do
  case "$1" in
    --after-cursor) after="$2"; shift ;;
    --since) since="$2"; shift ;;
  esac
  shift
done
total=$(wc -l < '` + journal + `')
if [ "$JOURNAL_FOLLOWS" = 1 ]; then
  first=$(( total - 9 ))
  [ "$first" -lt 1 ] && first=1
  case "$after" in
    "") ;;
    s=[0-9]*) first=$(( ${after#s=} + 1 )) ;;
    *) echo "Failed to seek to cursor: Invalid argument" >&2; exit 1 ;;
  esac
  if [ -n "$since" ]; then
    s=${since#@}
    usec=$(( ${s%.*} * 1000000 + 1${s##*.} - 1000000 ))
    first=$(awk -v u="$usec" '$1 >= u { print NR; found = 1; exit } END { if (!found) print NR + 1 }' '` + journal + `')
  fi
  [ "$first" -le "$total" ] && sed -n "${first},${total}p" '` + journal + `' | cut -d' ' -f2-
  # Stays until it is killed, for at most a minute: one-second sleeps that
  # hold none of its descriptors, so nothing outlives the test by more than
  # a second, whatever way the test ends.
  i=0
  while [ "$i" -lt 60 ]; do sleep 1 </dev/null >/dev/null 2>&1; i=$(( i + 1 )); done
  exit 0
fi
if [ "$JOURNAL_UNREADABLE" = 1 ]; then
  echo "No journal files were opened due to insufficient permissions." >&2
  exit 1
fi
if [ -n "$JOURNAL_REFUSES_SINCE" ] && [ -n "$since" ]; then
  [ "$JOURNAL_REFUSES_SINCE" = 1 ] && echo "Failed to parse timestamp: $since" >&2
  exit 1
fi
echo "Insufficient watch descriptors available. Reverting to -n." >&2
if [ -n "$after" ]; then
  case "$after" in
    s=[0-9]*) first=$(( ${after#s=} + 1 )) ;;
    *) echo "Failed to seek to cursor: Invalid argument" >&2; exit 1 ;;
  esac
  last=$(( first + 9 ))
  [ "$last" -gt "$total" ] && last=$total
  if [ "$first" -gt "$total" ]; then
    echo "-- No entries --"
    echo "-- cursor: $after"
    exit 0
  fi
else
  first=1
  if [ -n "$since" ]; then
    s=${since#@}
    usec=$(( ${s%.*} * 1000000 + 1${s##*.} - 1000000 ))
    first=$(awk -v u="$usec" '$1 >= u { print NR; found = 1; exit } END { if (!found) print NR + 1 }' '` + journal + `')
  fi
  last=$total
  [ $(( last - first )) -ge 10 ] && first=$(( last - 9 ))
  if [ "$first" -gt "$total" ]; then
    echo "-- No entries --"
    exit 0
  fi
fi
sed -n "${first},${last}p" '` + journal + `' | cut -d' ' -f2-
echo "-- cursor: s=${last}"
`
	if err := os.WriteFile(filepath.Join(dir, "journalctl"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(journal, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	return journal, calls
}

// appendJournal adds alerts from..to to the journal, written now.
func appendJournal(t *testing.T, journal string, from, to int) {
	t.Helper()
	f, err := os.OpenFile(journal, os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	for i := from; i <= to; i++ {
		fmt.Fprintf(f, "%d dockerd[1]: level=warning msg=\"alert %d\"\n", time.Now().UnixMicro(), i)
	}
}

func alerts(from, to int) string {
	var want []string
	for i := from; i <= to; i++ {
		want = append(want, fmt.Sprintf("dockerd[1]: level=warning msg=\"alert %d\"", i))
	}
	return strings.Join(want, "\n")
}

// followerFor is a node runtime's node-log follower over source, with the
// lines it ships and its log records. wait is called in place of each wait
// between streams.
func followerFor(t *testing.T, source NodeLogSource, wait func(ctx context.Context, d time.Duration)) (f *nodeLogFollower, shipped func() []string, records *bytes.Buffer) {
	t.Helper()
	records = &bytes.Buffer{}
	n := newNodeRuntime(slog.New(slog.NewTextHandler(io.Discard, nil)), nil, t.TempDir(), "none", metricsOnlyProber{}, nil)
	lines := make(chan string, 4096)
	n.Bind(func(kind string, body any) error {
		if kind == proto.TLogs {
			for _, l := range body.(proto.LogBatch).Lines {
				lines <- l.Line
			}
		}
		return nil
	})
	f = &nodeLogFollower{source: source, units: []string{"docker"}, log: slog.New(slog.NewTextHandler(records, nil)), ship: n.logWork().followNodeLogs, sleep: wait}
	f.positionFile = filepath.Join(t.TempDir(), nodeLogPositionFile)
	return f, func() []string {
		var out []string
		for {
			select {
			case l := <-lines:
				out = append(out, l)
			default:
				return out
			}
		}
	}, records
}

// runInBackground runs f until stop is called or the test ends, whichever
// way it ends: a test that fails while its follower runs must not leave the
// follower's journalctl behind.
func runInBackground(t *testing.T, f *nodeLogFollower) (stop func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); f.run(ctx) }()
	stop = func() { cancel(); <-done }
	t.Cleanup(stop)
	return stop
}

// waitUntil polls cond for up to ten seconds.
func waitUntil(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// A journalctl that keeps ending right after it starts is started again from
// the cursor it ended with: the alerts it showed are shipped once, new ones
// as they come (ten a start, which is all it shows), and none of
// journalctl's own closing lines. A start with nothing new ends with the
// cursor it was given, and the next goes on from there.
func TestNodeLogFollowShipsEachAlertOnceAcrossRestarts(t *testing.T) {
	journal, calls := revertingJournalctl(t)
	appendJournal(t, journal, 1, 12)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	round := 0
	f, shipped, _ := followerFor(t, journald{}, func(context.Context, time.Duration) {
		round++
		switch round {
		case 1:
			appendJournal(t, journal, 13, 27) // fifteen: more than one start shows
		case 3: // nothing new before the fourth start
		case 4:
			appendJournal(t, journal, 28, 28)
		case 5:
			cancel()
		}
	})
	f.run(ctx)

	if got := strings.Join(shipped(), "\n"); got != alerts(3, 28) { // the first start shows the last 10 of 12
		t.Fatalf("shipped:\n%s\nwant each alert once:\n%s", got, alerts(3, 28))
	}
	argv := journalctlCalls(t, calls)
	wantArgv := []string{
		"-f -p warning --merge --show-cursor -u docker",
		"-f -p warning --merge --show-cursor --after-cursor s=12 -u docker",
		"-f -p warning --merge --show-cursor --after-cursor s=22 -u docker",
		"-f -p warning --merge --show-cursor --after-cursor s=27 -u docker",
		"-f -p warning --merge --show-cursor --after-cursor s=27 -u docker",
	}
	if strings.Join(argv, "\n") != strings.Join(wantArgv, "\n") {
		t.Fatalf("journalctl ran\n%s\nwant\n%s", strings.Join(argv, "\n"), strings.Join(wantArgv, "\n"))
	}
}

// endingSource is a node-log source whose streams end as the test says.
type endingSource struct {
	// open returns the nth stream (from 0): its lines, how long it stays
	// open, and an error in place of a stream.
	open func(n int) (lines string, stay time.Duration, err error)
	from []NodeLogPosition
}

func (s *endingSource) Stream(ctx context.Context, _ []string, from NodeLogPosition) (io.ReadCloser, error) {
	n := len(s.from)
	s.from = append(s.from, from)
	lines, stay, err := s.open(n)
	if err != nil {
		return nil, err
	}
	pr, pw := io.Pipe()
	go func() {
		_, _ = io.WriteString(pw, lines)
		select {
		case <-ctx.Done():
		case <-time.After(stay):
		}
		_ = pw.Close()
	}()
	return pr, nil
}

// Streams that keep ending quickly (or failing to open) wait longer each
// time up to the cap and are recorded once with their code; a stream that
// stays open is recorded as the follow being back and starts the wait over.
func TestNodeLogFollowBacksOffAndRecordsQuickEnds(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	const lastingStream = 8
	source := &endingSource{open: func(n int) (string, time.Duration, error) {
		switch {
		case n == 1:
			return "", 0, errors.New("journalctl: fork failed")
		case n == lastingStream:
			return "", 2400 * time.Millisecond, nil
		}
		return "", 0, nil
	}}
	var waits []time.Duration
	f, _, records := followerFor(t, source, func(_ context.Context, d time.Duration) {
		waits = append(waits, d)
		if len(waits) == lastingStream+3 {
			cancel()
		}
	})
	f.quickEnd = 2 * time.Second
	f.run(ctx)

	want := []time.Duration{
		30 * time.Second, time.Minute, 2 * time.Minute, 4 * time.Minute, 8 * time.Minute, 10 * time.Minute, 10 * time.Minute, 10 * time.Minute,
		30 * time.Second, // the stream that stayed open
		30 * time.Second, time.Minute,
	}
	if fmt.Sprint(waits) != fmt.Sprint(want) {
		t.Fatalf("waits between streams = %v, want %v", waits, want)
	}
	log := records.String()
	if n := strings.Count(log, "level=WARN"); n != 1 {
		t.Fatalf("%d warnings, want the quick ends recorded once:\n%s", n, log)
	}
	if !strings.Contains(log, "code="+nodeLogFollowBrokenCode) || !strings.Contains(log, "restarts=3") || !strings.Contains(log, "next_follow_in=2m0s") {
		t.Fatalf("the record lacks its code, count or next wait:\n%s", log)
	}
	if n := strings.Count(log, "node log follow is back"); n != 1 {
		t.Fatalf("%d recovery records, want 1:\n%s", n, log)
	}
}

// A stream's end is recorded with what journalctl wrote to its standard
// error, although it exits 0.
func TestNodeLogFollowRecordsWhyJournalctlEnded(t *testing.T) {
	journal, _ := revertingJournalctl(t)
	appendJournal(t, journal, 1, 2)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	round := 0
	f, _, records := followerFor(t, journald{}, func(context.Context, time.Duration) {
		if round++; round == 3 {
			cancel()
		}
		appendJournal(t, journal, 2+round, 2+round)
	})
	f.run(ctx)
	if log := records.String(); !strings.Contains(log, "Insufficient watch descriptors available. Reverting to -n.") || !strings.Contains(log, "code="+nodeLogFollowBrokenCode) {
		t.Fatalf("the record does not carry journalctl's standard error:\n%s", log)
	}
}

// A node without journalctl has no node logs: the follower stops, and does
// not look for journalctl again.
func TestNodeLogFollowStopsOnANodeWithoutJournalctl(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	if _, err := exec.LookPath("journalctl"); err == nil {
		t.Skip("journalctl is found without PATH")
	}
	f, _, records := followerFor(t, journald{}, func(context.Context, time.Duration) {
		t.Error("the follower waited to try again")
	})
	done := make(chan struct{})
	go func() { f.run(t.Context()); close(done) }()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("the follower did not stop")
	}
	if !strings.Contains(records.String(), "node logs are not followed") {
		t.Fatalf("the stop is not recorded:\n%s", records.String())
	}
}

// A stream that starts from a time names it to journalctl as seconds since
// the epoch with microseconds; one from a cursor names the cursor; the first
// names neither.
func TestJournalctlArgsNameThePosition(t *testing.T) {
	// A time in the hour a clock is set back for (01:30 happens twice in
	// Europe/Berlin on 2026-10-25): seconds since the epoch name it once.
	since := time.Unix(1792978200, 123456000)
	for _, c := range []struct {
		from NodeLogPosition
		want string
	}{
		{NodeLogPosition{}, "-f -p warning --merge --show-cursor -u docker"},
		{NodeLogPosition{Cursor: "s=1;i=2"}, "-f -p warning --merge --show-cursor --after-cursor s=1;i=2 -u docker"},
		{NodeLogPosition{Since: since}, "-f -p warning --merge --show-cursor --since @1792978200.123456 -u docker"},
	} {
		if got := strings.Join(journalctlArgs([]string{"docker"}, c.from), " "); got != c.want {
			t.Errorf("journalctlArgs(%+v) = %q, want %q", c.from, got, c.want)
		}
	}
}

// Where the next stream starts, by how the last one ended.
func TestNodeLogPositionAfterAStream(t *testing.T) {
	learned, end := time.Unix(1000, 0), time.Unix(2000, 0)
	cases := []struct {
		name string
		from NodeLogPosition
		end  nodeLogStreamEnd
		want NodeLogPosition
	}{
		{"a cursor is where the next starts", NodeLogPosition{}, nodeLogStreamEnd{lines: 10, cursor: "s=10"}, NodeLogPosition{Cursor: "s=10", at: end}},
		{"entries and no cursor (killed): from its end", NodeLogPosition{Cursor: "s=10", at: learned}, nodeLogStreamEnd{lines: 3}, NodeLogPosition{Since: end}},
		{"nothing after a cursor: the same cursor", NodeLogPosition{Cursor: "s=10", at: learned}, nodeLogStreamEnd{}, NodeLogPosition{Cursor: "s=10", at: learned}},
		{"nothing after a time: the same time", NodeLogPosition{Since: learned}, nodeLogStreamEnd{}, NodeLogPosition{Since: learned}},
		{"nothing at all: still the first stream", NodeLogPosition{}, nodeLogStreamEnd{}, NodeLogPosition{}},
	}
	for _, c := range cases {
		if got := c.from.next(c.end, end); got != c.want {
			t.Errorf("%s: next = %+v, want %+v", c.name, got, c.want)
		}
	}
}
