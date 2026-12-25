package replicated

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/auditlog/auditlogtest"
	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/testenv/memdb"
)

// The tests use the data retention key with an int value: any settings row
// does, and this one is accepted by the store's row primitives.
const key = string(store.SettingDataRetention)

var intCodec = Codec[int]{
	Decode: func(raw string) (int, error) {
		var v int
		if err := json.Unmarshal([]byte(raw), &v); err != nil {
			return 0, err
		}
		return v, nil
	},
	Encode: func(v int) (string, error) { return strconv.Itoa(v), nil },
}

// member is one process over the shared database: the real store, with
// reads that fail, writes that fail or a read held open on demand.
type member struct {
	*store.Store
	mu       sync.Mutex
	readErr  error
	seedErrs []error
	// readHeld, when set, is closed once a read has started; the read then
	// waits for release.
	readHeld, release chan struct{}
}

func (m *member) LookupSettingRow(k string) (string, bool, error) {
	m.mu.Lock()
	err, held, release := m.readErr, m.readHeld, m.release
	m.readHeld = nil
	m.mu.Unlock()
	if err != nil {
		return "", false, err
	}
	raw, found, err := m.Store.LookupSettingRow(k)
	if held != nil {
		close(held)
		<-release
	}
	return raw, found, err
}

func (m *member) SeedSettingRow(ctx context.Context, k, value string) (bool, error) {
	m.mu.Lock()
	if len(m.seedErrs) > 0 {
		err := m.seedErrs[0]
		m.seedErrs = m.seedErrs[1:]
		m.mu.Unlock()
		return false, err
	}
	m.mu.Unlock()
	return m.Store.SeedSettingRow(ctx, k, value)
}

func (m *member) failReads(err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.readErr = err
}

// cluster opens n members over one in-memory database.
func cluster(t *testing.T, n int) []*member {
	t.Helper()
	dsn := memdb.DSN(t, "")
	out := make([]*member, n)
	for i := range out {
		st, err := store.Open(dsn, bus.New())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = st.Close() })
		out[i] = &member{Store: st}
	}
	return out
}

type logLines struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (l *logLines) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.Write(p)
}

func (l *logLines) count(level string) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return strings.Count(l.buf.String(), "level="+level)
}

func newGroup() (*Group, *logLines) {
	lines := &logLines{}
	return NewGroup(slog.New(slog.NewTextHandler(lines, nil))), lines
}

func mustSetting(t *testing.T, g *Group, rows Rows, spec Spec[int]) *Setting[int] {
	t.Helper()
	s, err := New(g, rows, spec)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("%s: not in 10 s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// A save through one member is in effect there at once and on another
// member after that member's next follow; OnChange applies each value once,
// in order. Before a row exists every member acts on its fallback, and no
// read writes it.
func TestASaveThroughOneMemberIsFollowedByTheOthers(t *testing.T) {
	ms := cluster(t, 2)
	ga, _ := newGroup()
	gb, _ := newGroup()
	gb.SetFollowEvery(10 * time.Millisecond)
	a := mustSetting(t, ga, ms[0], Spec[int]{Key: key, Codec: intCodec, Fallback: 7})
	b := mustSetting(t, gb, ms[1], Spec[int]{Key: key, Codec: intCodec, Fallback: 9})
	var mu sync.Mutex
	var applied []int
	b.OnChange(func(v int) { mu.Lock(); applied = append(applied, v); mu.Unlock() })
	if a.Get() != 7 || b.Get() != 9 {
		t.Fatalf("before any row: %d, %d", a.Get(), b.Get())
	}
	if _, found, _ := ms[0].LookupSettingRow(key); found {
		t.Fatal("a read wrote the fallback")
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); gb.Follow(ctx) }()
	defer func() { cancel(); <-done }()

	if err := a.Save(context.Background(), 42); err != nil {
		t.Fatal(err)
	}
	if a.Get() != 42 {
		t.Fatalf("the saving member keeps %d", a.Get())
	}
	waitFor(t, "member B follows", func() bool { return b.Get() == 42 })
	if err := a.Save(context.Background(), 43); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "member B follows again", func() bool { return b.Get() == 43 })
	time.Sleep(50 * time.Millisecond) // several follows of an unchanged row
	mu.Lock()
	defer mu.Unlock()
	if len(applied) != 2 || applied[0] != 42 || applied[1] != 43 {
		t.Fatalf("applied %v, want [42 43]", applied)
	}
}

// A read that fails keeps the value in effect (never the fallback), is
// logged once however many fail, is returned, and the next good read
// applies what was saved meanwhile.
func TestAFailedReadKeepsTheValueInEffect(t *testing.T) {
	ms := cluster(t, 2)
	ga, _ := newGroup()
	gb, lines := newGroup()
	a := mustSetting(t, ga, ms[0], Spec[int]{Key: key, Codec: intCodec, Fallback: 1})
	b := mustSetting(t, gb, ms[1], Spec[int]{Key: key, Codec: intCodec, Fallback: 1})
	if err := a.Save(context.Background(), 5); err != nil {
		t.Fatal(err)
	}
	if err := gb.Refresh(); err != nil || b.Get() != 5 {
		t.Fatalf("after a read: %d, %v", b.Get(), err)
	}
	down := errors.New("leader unavailable")
	ms[1].failReads(down)
	if err := a.Save(context.Background(), 6); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		if err := gb.Refresh(); !errors.Is(err, down) {
			t.Fatalf("a failed read returned %v", err)
		}
	}
	if b.Get() != 5 || !errors.Is(b.ReadErr(), down) {
		t.Fatalf("over failed reads: %d, %v", b.Get(), b.ReadErr())
	}
	if n := lines.count("WARN"); n != 1 {
		t.Fatalf("%d warnings over three failed reads", n)
	}
	ms[1].failReads(nil)
	if err := gb.Refresh(); err != nil || b.Get() != 6 || b.ReadErr() != nil {
		t.Fatalf("after the database answers: %d, %v, %v", b.Get(), err, b.ReadErr())
	}
}

// A stored value that does not decode keeps the value in effect and is
// logged once per value.
func TestAValueThatDoesNotDecodeKeepsTheValueInEffect(t *testing.T) {
	ms := cluster(t, 1)
	g, lines := newGroup()
	s := mustSetting(t, g, ms[0], Spec[int]{Key: key, Codec: intCodec, Fallback: 3})
	if err := s.Save(context.Background(), 4); err != nil {
		t.Fatal(err)
	}
	if err := ms[0].SetSetting(store.SettingKey(key), `"four"`); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := g.Refresh(); err != nil {
			t.Fatal(err)
		}
	}
	if s.Get() != 4 || lines.count("WARN") != 1 {
		t.Fatalf("in effect %d, %d warnings", s.Get(), lines.count("WARN"))
	}
}

// A read that began before this member's own save does not put the older
// value back when it returns; the next read sees the save.
func TestAReadStartedBeforeASaveDoesNotUndoIt(t *testing.T) {
	ms := cluster(t, 1)
	g, _ := newGroup()
	s := mustSetting(t, g, ms[0], Spec[int]{Key: key, Codec: intCodec, Fallback: 1})
	if err := s.Save(context.Background(), 2); err != nil {
		t.Fatal(err)
	}
	held, release := make(chan struct{}), make(chan struct{})
	ms[0].mu.Lock()
	ms[0].readHeld, ms[0].release = held, release
	ms[0].mu.Unlock()
	done := make(chan error, 1)
	go func() { done <- s.Refresh() }()
	<-held
	if err := s.Save(context.Background(), 3); err != nil {
		t.Fatal(err)
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if s.Get() != 3 {
		t.Fatalf("the older read put %d back", s.Get())
	}
	if err := s.Refresh(); err != nil || s.Get() != 3 {
		t.Fatalf("after the next read: %d, %v", s.Get(), err)
	}
}

// Replace compares against the value stored (the fallback while there is no
// row) in its transaction: the second of two saves from one read is refused
// and changes nothing.
func TestReplaceComparesAgainstTheStoredValue(t *testing.T) {
	ms := cluster(t, 2)
	ga, _ := newGroup()
	gb, _ := newGroup()
	a := mustSetting(t, ga, ms[0], Spec[int]{Key: key, Codec: intCodec, Fallback: 1})
	b := mustSetting(t, gb, ms[1], Spec[int]{Key: key, Codec: intCodec, Fallback: 1})
	read := b.Get()
	if err := a.Replace(context.Background(), 10, func(current int) bool { return current == read }); err != nil {
		t.Fatal(err)
	}
	if err := b.Replace(context.Background(), 20, func(current int) bool { return current == read }); !errors.Is(err, ErrChanged) {
		t.Fatalf("second save from the same read = %v", err)
	}
	if b.Get() != 1 {
		t.Fatalf("a refused save put %d in effect", b.Get())
	}
	if err := gb.Refresh(); err != nil || b.Get() != 10 {
		t.Fatalf("after a read: %d, %v", b.Get(), err)
	}
}

// Seed writes the fallback only where the row is absent, only for settings
// that seed; the first member's wins, a failed write is retried, and the
// seed ends with its term.
func TestSeedWritesTheFallbackOnlyWhereTheRowIsAbsent(t *testing.T) {
	ms := cluster(t, 2)
	ms[0].seedErrs = []error{errors.New("leader moved")}
	ga, lines := newGroup()
	a := mustSetting(t, ga, ms[0], Spec[int]{Key: key, Codec: intCodec, Fallback: 11, Seed: true})
	other := mustSetting(t, ga, ms[0], Spec[int]{Key: string(store.SettingTelemetryExport), Codec: intCodec, Fallback: 99})
	if !ga.Seeds() {
		t.Fatal("a group with a seeded setting does not seed")
	}
	start := time.Now()
	ga.Seed(context.Background(), ms[0])
	if raw, found, _ := ms[0].LookupSettingRow(key); !found || raw != "11" || a.Get() != 11 || lines.count("WARN") != 1 {
		t.Fatalf("after a failed try and a retry: %q %v, in effect %d, %d warnings", raw, found, a.Get(), lines.count("WARN"))
	}
	if time.Since(start) < 2*time.Second {
		t.Fatal("the retry did not wait")
	}
	if _, found, _ := ms[0].LookupSettingRow(string(store.SettingTelemetryExport)); found || other.Get() != 99 {
		t.Fatal("a setting that does not seed was written")
	}

	gb, _ := newGroup()
	b := mustSetting(t, gb, ms[1], Spec[int]{Key: key, Codec: intCodec, Fallback: 22, Seed: true})
	gb.Seed(context.Background(), ms[1])
	if raw, _, _ := ms[1].LookupSettingRow(key); raw != "11" || b.Get() != 11 {
		t.Fatalf("a second seed replaced the row: %q, in effect %d", raw, b.Get())
	}

	ms[1].seedErrs = []error{errors.New("a"), errors.New("b")}
	if err := ms[1].DeleteSetting(store.SettingKey(key)); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	start = time.Now()
	gb.Seed(ctx, ms[1])
	if time.Since(start) > time.Second {
		t.Fatal("the seed outlived its term")
	}
	if g, _ := newGroup(); g.Seeds() {
		t.Fatal("an empty group seeds")
	}
}

// recordingRows is Rows that records every call by method and key.
type recordingRows struct {
	Rows
	mu    sync.Mutex
	calls []string
}

func (r *recordingRows) record(call string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls = append(r.calls, call)
}

func (r *recordingRows) recorded() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.calls...)
}

func (r *recordingRows) LookupSettingRow(k string) (string, bool, error) {
	r.record("lookup " + k)
	return r.Rows.LookupSettingRow(k)
}

func (r *recordingRows) SaveSettingRow(ctx context.Context, k, value string) error {
	r.record("save " + k)
	return r.Rows.SaveSettingRow(ctx, k, value)
}

func (r *recordingRows) SeedSettingRow(ctx context.Context, k, value string) (bool, error) {
	r.record("seed " + k)
	return r.Rows.SeedSettingRow(ctx, k, value)
}

func (r *recordingRows) ReplaceSettingRow(ctx context.Context, k, value string, unchanged func(raw string, found bool) bool) error {
	r.record("replace " + k)
	return r.Rows.ReplaceSettingRow(ctx, k, value, unchanged)
}

// Seed writes and reads back through the rows it is given, not through the
// rows the setting was built with, so a leader can seed through rows bound
// to its term.
func TestSeedGoesThroughTheRowsItIsGiven(t *testing.T) {
	open := func(name string) *store.Store {
		st, err := store.Open(memdb.DSN(t, name), bus.New())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = st.Close() })
		return st
	}
	// Two databases, so a write through the wrong rows shows.
	built := &recordingRows{Rows: open("built")}
	given := &recordingRows{Rows: open("given")}
	g, _ := newGroup()
	a := mustSetting(t, g, built, Spec[int]{Key: key, Codec: intCodec, Fallback: 11, Seed: true})
	before := built.recorded()

	g.Seed(context.Background(), given)

	if got, want := given.recorded(), []string{"seed " + key, "lookup " + key}; !slices.Equal(got, want) {
		t.Fatalf("calls through the given rows = %q, want %q", got, want)
	}
	if got := built.recorded(); !slices.Equal(got, before) {
		t.Fatalf("the seed went through the rows the setting was built with: %q after %q", got, before)
	}
	if raw, found, _ := given.Rows.LookupSettingRow(key); !found || raw != "11" {
		t.Fatalf("the given rows hold %q %v, want the fallback", raw, found)
	}
	if _, found, _ := built.Rows.LookupSettingRow(key); found {
		t.Fatal("the seed wrote through the rows the setting was built with")
	}
	if v, found := a.Stored(); !found || v != 11 {
		t.Fatalf("in effect after the seed: %d, row found %v", v, found)
	}
}

// A save through a write of the caller's puts its value in effect when the row
// has committed: before an audit storage that does not answer is given up on,
// and not at all when the write fails.
func TestASaveThroughAWriteIsInEffectWithItsCommit(t *testing.T) {
	memory := &auditlogtest.Memory{}
	st, err := store.OpenWith(memdb.DSN(t, ""), bus.New(), store.OpenOptions{Audit: true, AuditStorage: memory})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	g, _ := newGroup()
	s := mustSetting(t, g, st, Spec[int]{Key: key, Codec: intCodec, Fallback: 1})
	applied := make(chan int, 4)
	s.OnChange(func(v int) { applied <- v })
	write := st.SettingRowWriter(store.SystemAudit(store.AuditSourceSeed, "tests.write"))

	release := memory.Block(auditlogtest.OpAppend)
	done := make(chan error, 1)
	go func() { done <- s.SaveThrough(context.Background(), 5, write) }()
	select {
	case v := <-applied:
		if v != 5 || s.Get() != 5 {
			t.Errorf("applied %d, in effect %d, want 5", v, s.Get())
		}
	case err := <-done:
		t.Fatalf("the save returned (%v) before its value was applied", err)
	}
	select {
	case err := <-done:
		t.Fatalf("the save returned (%v) while its event was still being stored", err)
	default:
	}
	release()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if events := memory.Events(); len(events) != 1 || events[0].ObjectID != key {
		t.Errorf("events = %+v, want one of %s", events, key)
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := s.SaveThrough(ctx, 6, write); !errors.Is(err, context.Canceled) {
		t.Fatalf("a save that cannot commit = %v", err)
	}
	if s.Get() != 5 || len(applied) != 0 || len(memory.Events()) != 1 {
		t.Errorf("a failed save left %d in effect, %d applied, events %+v", s.Get(), len(applied), memory.Events())
	}
}
