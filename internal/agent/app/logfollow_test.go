package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/agent/runtime"
	"gpuworks.ai/gpuworks/internal/proto"
)

// stampedLogDriver keeps a container log the way docker's json-file driver
// does and answers `docker logs` as the CLI does: --timestamps writes each
// line's time (RFC 3339, nine fractional digits) and a space in front of it,
// --since keeps the lines whose time is not before it, --tail keeps the last
// lines of what is left. A follow writes what the log holds, then either
// ends (the next endNext readers: a reader of a log holding a record cut
// short ends at the next write) or writes what is appended until its context
// ends. Status answers running unless stopped.
type stampedLogDriver struct {
	imagePullTestDriver
	name string

	mu       sync.Mutex
	entries  []stampedEntry
	opens    []stampedOpen
	appended chan struct{}
	endNext  int // the next endNext readers end after writing what the log holds
	stopped  bool
	removed  bool // Status answers that the container does not exist
	openErr  error
	active   int           // follow readers whose writer goroutine still runs
	cut      chan struct{} // closed by endOpenReaders
}

type stampedEntry struct {
	at   time.Time
	text string
}

type stampedOpen struct {
	stamped bool
	follow  bool
	tail    int
	since   time.Time
}

func newStampedLogDriver() *stampedLogDriver {
	return &stampedLogDriver{name: "docker", appended: make(chan struct{}), cut: make(chan struct{})}
}

func (d *stampedLogDriver) Name() string { return d.name }

func (d *stampedLogDriver) Status(context.Context, string) (runtime.Status, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return runtime.Status{Exists: !d.removed, Running: !d.stopped && !d.removed}, nil
}

func (d *stampedLogDriver) add(at time.Time, texts ...string) {
	d.mu.Lock()
	for _, text := range texts {
		d.entries = append(d.entries, stampedEntry{at, text})
	}
	close(d.appended)
	d.appended = make(chan struct{})
	d.mu.Unlock()
}

func (d *stampedLogDriver) Logs(ctx context.Context, id string, follow bool, tail int) (io.ReadCloser, error) {
	return d.read(ctx, false, follow, tail, time.Time{})
}

func (d *stampedLogDriver) StampedLogs(ctx context.Context, id string, follow bool, tail int, since time.Time) (io.ReadCloser, error) {
	return d.read(ctx, true, follow, tail, since)
}

func (d *stampedLogDriver) read(ctx context.Context, stamped, follow bool, tail int, since time.Time) (io.ReadCloser, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.opens = append(d.opens, stampedOpen{stamped, follow, tail, since})
	if d.openErr != nil {
		return nil, d.openErr
	}
	format := func(e stampedEntry) string {
		if stamped {
			return e.at.UTC().Format("2006-01-02T15:04:05.000000000Z07:00") + " " + e.text + "\n"
		}
		return e.text + "\n"
	}
	var held []stampedEntry
	for _, e := range d.entries {
		if !e.at.Before(since) {
			held = append(held, e)
		}
	}
	if tail > 0 && len(held) > tail {
		held = held[len(held)-tail:]
	}
	var b strings.Builder
	for _, e := range held {
		b.WriteString(format(e))
	}
	ends := !follow || d.endNext > 0
	if d.endNext > 0 {
		d.endNext--
	}
	if ends {
		return io.NopCloser(strings.NewReader(b.String())), nil
	}
	pr, pw := io.Pipe()
	next, wait, cut := len(d.entries), d.appended, d.cut
	d.active++
	go func() {
		defer func() {
			d.mu.Lock()
			d.active--
			d.mu.Unlock()
		}()
		if _, err := io.WriteString(pw, b.String()); err != nil {
			return
		}
		for {
			select {
			case <-ctx.Done():
				pw.Close()
				return
			case <-cut:
				pw.Close()
				return
			case <-wait:
			}
			d.mu.Lock()
			fresh := append([]stampedEntry(nil), d.entries[next:]...)
			next, wait = len(d.entries), d.appended
			d.mu.Unlock()
			for _, e := range fresh {
				if _, err := io.WriteString(pw, format(e)); err != nil {
					return
				}
			}
		}
	}()
	return pr, nil
}

// endOpenReaders ends the follow readers open now, as a container restart
// ends `docker logs -f`.
func (d *stampedLogDriver) endOpenReaders() {
	d.mu.Lock()
	close(d.cut)
	d.cut = make(chan struct{})
	d.mu.Unlock()
}

func (d *stampedLogDriver) setStopped(stopped bool) {
	d.mu.Lock()
	d.stopped = stopped
	d.mu.Unlock()
}

func (d *stampedLogDriver) setOpenErr(err error) {
	d.mu.Lock()
	d.openErr = err
	d.mu.Unlock()
}

func (d *stampedLogDriver) setRemoved() {
	d.mu.Lock()
	d.removed = true
	d.mu.Unlock()
}

func (d *stampedLogDriver) setEndNext(n int) {
	d.mu.Lock()
	d.endNext = n
	d.mu.Unlock()
}

func (d *stampedLogDriver) activeReaders() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.active
}

func (d *stampedLogDriver) openLog() []stampedOpen {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]stampedOpen(nil), d.opens...)
}

// collect gathers what a follow delivers.
type collected struct {
	mu    sync.Mutex
	lines []string
}

func (c *collected) deliver(line containerLine) error {
	c.mu.Lock()
	c.lines = append(c.lines, line.masked)
	c.mu.Unlock()
	return nil
}

func (c *collected) get() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]string(nil), c.lines...)
}

func waitLines(t *testing.T, c *collected, want []string) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if fmt.Sprint(c.get()) == fmt.Sprint(want) {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("delivered\n%q\nwant\n%q", c.get(), want)
}

// When a reader ends and the next one opens from where the follow got to,
// every line is delivered once. Lines with the same text are told apart by
// their time and their count within one time, never by their text: two
// "same" lines at the boundary's time were delivered before the reader
// ended, a third at that very time and a fourth a moment later were written
// after, and the next reader, which opens at the boundary's time and so
// holds all four, delivers the last two only.
func TestFollowAcrossReadersDeliversEachLineOnceAtTheBoundary(t *testing.T) {
	d := newStampedLogDriver()
	t0 := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)
	t1 := t0.Add(time.Millisecond)
	d.add(t0, "start")
	d.add(t1, "same", "same")
	d.endNext = 1 // the first reader ends after these
	c := &collected{}
	fl := &logFollow{driver: d, container: "c", tail: 200, state: &logFollowState{}, wait: 50 * time.Millisecond, deliver: c.deliver}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- fl.run(ctx) }()
	waitLines(t, c, []string{"start", "same", "same"})
	d.add(t1, "same")
	d.add(t1.Add(time.Millisecond), "same")
	want := []string{"start", "same", "same", "same", "same"}
	waitLines(t, c, want)
	d.add(t1.Add(2*time.Millisecond), "after")
	waitLines(t, c, append(want, "after"))
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("run = %v", err)
	}
	opens := d.openLog()
	if len(opens) != 2 {
		t.Fatalf("opens %+v", opens)
	}
	first, second := opens[0], opens[1]
	if !first.stamped || first.tail != 200 || !first.since.IsZero() {
		t.Fatalf("first reader %+v: the last 200 lines, stamped", first)
	}
	if !second.stamped || second.tail != 0 || !second.since.Equal(t1) {
		t.Fatalf("second reader %+v: from the boundary's time, no tail", second)
	}
}

// A runtime that does not stamp its lines cannot say where the follow got
// to: the next reader replays the tail, so lines repeat rather than go
// missing.
func TestFollowWithoutStampsRepeatsRatherThanLoses(t *testing.T) {
	d := &unstampedLogDriver{stampedLogDriver: newStampedLogDriver()}
	t0 := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)
	d.add(t0, "a", "a")
	d.endNext = 1
	c := &collected{}
	fl := &logFollow{driver: d, container: "c", tail: 50, state: &logFollowState{}, wait: time.Millisecond, deliver: c.deliver}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go func() { _ = fl.run(ctx) }()
	waitLines(t, c, []string{"a", "a", "a", "a"})
	d.add(t0.Add(time.Second), "b")
	waitLines(t, c, []string{"a", "a", "a", "a", "b"})
}

// unstampedLogDriver hides StampedLogs (a runtime that does not stamp lines).
type unstampedLogDriver struct{ *stampedLogDriver }

func (d *unstampedLogDriver) StampedLogs() {}

// Readers that keep ending right after they open, while the container
// runs, end the follow as broken, with the runtime and the count.
func TestFollowEndsBrokenWhenReadersKeepEnding(t *testing.T) {
	d := newStampedLogDriver()
	d.add(time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC), "x")
	d.endNext = 100
	c := &collected{}
	fl := &logFollow{driver: d, container: "c", tail: 200, state: &logFollowState{}, wait: time.Millisecond, deliver: c.deliver}
	err := fl.run(t.Context())
	var end *proto.LogtailEnd
	if !errors.As(err, &end) || *end != (proto.LogtailEnd{Code: proto.ErrorLogFollowBroken, Runtime: "docker", Restarts: logReaderQuickEnds}) {
		t.Fatalf("run = %v", err)
	}
	if got := c.get(); len(got) != 1 {
		t.Fatalf("delivered %q: the line once, however often the reader reopened", got)
	}
	if n := len(d.openLog()); n != logReaderQuickEnds {
		t.Fatalf("%d readers, want %d", n, logReaderQuickEnds)
	}
}

// A reader that lasted logReaderQuickEnd before it ended is not a quick end
// and ends the run of them: two quick ends, a long reader, two more quick
// ends do not make the follow broken; a third in a row does. A follow lives
// as long as its instance, so ends days apart must not add up.
func TestFollowCountsOnlyQuickEndsInARow(t *testing.T) {
	const quick = 300 * time.Millisecond
	d := newStampedLogDriver()
	d.add(time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC), "x")
	d.setEndNext(2)
	c := &collected{}
	fl := &logFollow{driver: d, container: "c", tail: 200, state: &logFollowState{}, wait: time.Millisecond, quickEnd: quick, deliver: c.deliver}
	done := make(chan error, 1)
	go func() { done <- fl.run(t.Context()) }()

	waitOpens(t, d, 3) // two quick ends; the third reader stays open
	time.Sleep(quick + 100*time.Millisecond)
	d.setEndNext(2)
	d.endOpenReaders()
	waitOpens(t, d, 6) // two more quick ends; the sixth reader stays open
	select {
	case err := <-done:
		t.Fatalf("the follow ended after a long reader and two quick ends: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
	d.endOpenReaders() // the sixth reader ends quickly: three in a row
	select {
	case err := <-done:
		var end *proto.LogtailEnd
		if !errors.As(err, &end) || end.Code != proto.ErrorLogFollowBroken || end.Restarts != logReaderQuickEnds {
			t.Fatalf("run = %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("three quick ends in a row did not end the follow")
	}
	if got := len(d.openLog()); got != 6 {
		t.Fatalf("%d readers, want 6", got)
	}
}

// A reader that ends because the container stopped ends the follow with
// that reason; one that cannot open ends it as unavailable, naming the
// runtime, unless the follow waits for the log to appear.
func TestFollowEndsWithTheContainersReason(t *testing.T) {
	d := newStampedLogDriver()
	d.add(time.Now(), "last words")
	d.endNext = 1
	d.stopped = true
	c := &collected{}
	err := (&logFollow{driver: d, container: "c", tail: 200, state: &logFollowState{}, deliver: c.deliver}).run(t.Context())
	var end *proto.LogtailEnd
	if !errors.As(err, &end) || end.Code != proto.ErrorLogFollowContainerStopped || fmt.Sprint(c.get()) != "[last words]" {
		t.Fatalf("run = %v, delivered %q", err, c.get())
	}

	// A reader that ended early, then the container stopped before the
	// next one opened: what it wrote after the position is still delivered.
	d = newStampedLogDriver()
	t0 := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)
	d.add(t0, "serving")
	d.setEndNext(1)
	c = &collected{}
	fl := &logFollow{driver: d, container: "c", tail: 200, state: &logFollowState{}, wait: time.Hour, deliver: c.deliver}
	fl.ended = func() {
		d.add(t0, "serving")
		d.add(t0.Add(time.Second), "Traceback")
		d.setStopped(true)
	}
	err = fl.run(t.Context())
	if !errors.As(err, &end) || end.Code != proto.ErrorLogFollowContainerStopped || fmt.Sprint(c.get()) != "[serving serving Traceback]" {
		t.Fatalf("run = %v, delivered %q", err, c.get())
	}
	if opens := d.openLog(); len(opens) != 2 || opens[1].follow || !opens[1].since.Equal(t0) {
		t.Fatalf("readers %+v, want a last one from the position, not following", opens)
	}

	d = newStampedLogDriver()
	d.name = "nerdctl"
	d.openErr = errors.New("no such container")
	err = (&logFollow{driver: d, container: "c", tail: 200, state: &logFollowState{}, deliver: c.deliver}).run(t.Context())
	if !errors.As(err, &end) || *end != (proto.LogtailEnd{Code: proto.ErrorLogFollowUnavailable, Runtime: "nerdctl"}) {
		t.Fatalf("run = %v", err)
	}
	before := len(d.openLog())
	ctx, cancel := context.WithTimeout(t.Context(), 1500*time.Millisecond)
	defer cancel()
	err = (&logFollow{driver: d, container: "c", tail: 200, waitForLog: true, state: &logFollowState{}, deliver: c.deliver}).run(ctx)
	if opens := len(d.openLog()) - before; !errors.Is(err, context.DeadlineExceeded) || opens < 2 {
		t.Fatalf("waiting for the log: %v after %d opens", err, opens)
	}
}

// A delivery that fails ends the follow with that error.
func TestFollowReturnsTheDeliveryError(t *testing.T) {
	d := newStampedLogDriver()
	d.add(time.Now(), "x")
	boom := errors.New("server gone")
	err := (&logFollow{driver: d, container: "c", tail: 200, state: &logFollowState{}, deliver: func(containerLine) error { return boom }}).run(t.Context())
	if !errors.Is(err, boom) {
		t.Fatalf("run = %v", err)
	}
}

// The scanner reads the runtime's time in front of each line and leaves the
// line as a terminal shows it: a progress-bar redraw collapses to its final
// frame and keeps its line's time, a line the runtime wrote without a time
// (its own error text) has none, and a time split across reads is still
// read whole.
func TestLogScannerReadsEachLinesTime(t *testing.T) {
	input := "2026-12-09T10:00:00.000000001Z loading 10%\rloading 100%\n" +
		"Error response from daemon: log file is damaged\n" +
		"2026-12-09T10:00:00.5Z \n" +
		"2026-12-09T10:00:01+08:00 with an offset\n"
	sc := newLogScanner(&oneByteReader{r: strings.NewReader(input)}, true)
	type line struct {
		text string
		at   string
	}
	var got []line
	for sc.Scan() {
		at := ""
		if !sc.At().IsZero() {
			at = sc.At().UTC().Format(time.RFC3339Nano)
		}
		got = append(got, line{sc.Text(), at})
	}
	want := []line{
		{"loading 100%", "2026-12-09T10:00:00.000000001Z"},
		{"Error response from daemon: log file is damaged", ""},
		{"", "2026-12-09T10:00:00.5Z"},
		{"with an offset", "2026-12-09T02:00:01Z"},
	}
	if fmt.Sprint(got) != fmt.Sprint(want) || sc.Err() != nil {
		t.Fatalf("lines %q, %v\nwant %q", got, sc.Err(), want)
	}
}

type oneByteReader struct{ r io.Reader }

func (o *oneByteReader) Read(p []byte) (int, error) { return o.r.Read(p[:min(len(p), 1)]) }

// The live view writes the reason its follow ended, and nothing when the
// server left.
func TestStreamLogsEndsWithTheFollowsReason(t *testing.T) {
	d := newStampedLogDriver()
	d.add(time.Now(), "only line")
	d.endNext = 1
	d.stopped = true
	n := newNodeRuntime(slog.New(slog.NewTextHandler(io.Discard, nil)), d, t.TempDir(), "", metricsOnlyProber{}, nil)
	var out strings.Builder
	err := n.StreamLogs(t.Context(), "inst-1", true, &out)
	var end *proto.LogtailEnd
	if !errors.As(err, &end) || end.Code != proto.ErrorLogFollowContainerStopped || out.String() != "only line\n" {
		t.Fatalf("StreamLogs = %v, wrote %q", err, out.String())
	}
	if opens := d.openLog(); len(opens) != 2 || opens[0].tail != 200 || opens[1].follow {
		t.Fatalf("opens %+v", opens)
	}
	ctx, cancel := context.WithCancel(t.Context())
	d2 := newStampedLogDriver()
	n2 := newNodeRuntime(slog.New(slog.NewTextHandler(io.Discard, nil)), d2, t.TempDir(), "", metricsOnlyProber{}, nil)
	done := make(chan error, 1)
	go func() { done <- n2.StreamLogs(ctx, "inst-1", true, io.Discard) }()
	for len(d2.openLog()) == 0 {
		time.Sleep(time.Millisecond)
	}
	cancel()
	if err := <-done; errors.As(err, &end) {
		t.Fatalf("a follow the server left has a reason: %v", err)
	}
}
