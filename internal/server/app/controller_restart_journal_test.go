//go:build linux && dqlite

package app

import (
	"context"
	"io"
	"log/slog"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/cluster"
	"gpuworks.ai/gpuworks/internal/server/store"
)

const (
	journalStarted   = `level=INFO msg="starting controller on local database leader"`
	journalRestarted = `level=INFO msg="restarting controller on local database leader"`
	journalStopped   = `level=INFO msg="stopping controller after local scheduling role lost"`
	// journalEndedWithGeneration is a term ended by its supervisor's end.
	journalEndedWithGeneration = `level=INFO msg="stopping controller with its business generation"`
	// What the acceptance readers look for: the bare text, anywhere in a line.
	readerStart = "starting controller on local database leader"
)

func superviseForJournal(t *testing.T, held bool, observe func(context.Context) (bool, error), onRole func(bool) error) *syncedLog {
	t.Helper()
	journal := &syncedLog{}
	log := slog.New(slog.NewTextHandler(journal, &slog.HandlerOptions{Level: slog.LevelInfo}))
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		superviseControllerFrom(ctx, held, observe, func(ctx context.Context) { <-ctx.Done() }, log, time.Millisecond, time.Second, onRole, nil, nil)
	}()
	t.Cleanup(func() { cancel(); <-done })
	return journal
}

// A supervisor that replaces one which ended with the role journals a
// restart, once. A reader that looks for the start text still finds exactly
// one line, and a later loss and regain are journaled as stop and start.
func TestControllerReplacingAHeldRoleJournalsOneRestart(t *testing.T) {
	var mu sync.Mutex
	leader := true
	observe := func(context.Context) (bool, error) {
		mu.Lock()
		defer mu.Unlock()
		return leader, nil
	}
	setLeader := func(v bool) { mu.Lock(); leader = v; mu.Unlock() }
	journal := superviseForJournal(t, true, observe, nil)
	awaitLog(t, journal, journalRestarted, 1)
	time.Sleep(20 * time.Millisecond)
	if journal.count(journalRestarted) != 1 || journal.count(journalStarted) != 0 || journal.count(journalStopped) != 0 || journal.count(readerStart) != 1 {
		t.Fatalf("held role was not journaled as one restart:\n%s", journal.String())
	}
	setLeader(false)
	awaitLog(t, journal, journalStopped, 1)
	setLeader(true)
	awaitLog(t, journal, journalStarted, 1)
	if journal.count(journalRestarted) != 1 || journal.count(readerStart) != 2 {
		t.Fatalf("regained role was journaled as a restart:\n%s", journal.String())
	}
}

// A role the earlier supervisor held and this one never sees is journaled and
// recorded as lost once, so the journal does not end on a start that no
// longer holds; a later start is an ordinary start.
func TestControllerReplacingAHeldRoleJournalsItsLoss(t *testing.T) {
	var mu sync.Mutex
	leader := false
	observe := func(context.Context) (bool, error) {
		mu.Lock()
		defer mu.Unlock()
		return leader, nil
	}
	var lost, gained atomic.Int64
	onRole := func(v bool) error {
		if v {
			gained.Add(1)
		} else {
			lost.Add(1)
		}
		return nil
	}
	journal := superviseForJournal(t, true, observe, onRole)
	awaitLog(t, journal, journalStopped, 1)
	time.Sleep(20 * time.Millisecond)
	if journal.count(journalStopped) != 1 || lost.Load() != 1 || gained.Load() != 0 || journal.count(readerStart) != 0 {
		t.Fatalf("lost held role: stops=%d recorded=%d gained=%d\n%s", journal.count(journalStopped), lost.Load(), gained.Load(), journal.String())
	}
	mu.Lock()
	leader = true
	mu.Unlock()
	awaitLog(t, journal, journalStarted, 1)
	if journal.count(journalRestarted) != 0 {
		t.Fatalf("start after a journaled loss was a restart:\n%s", journal.String())
	}
}

// A first supervisor, and one that replaces a follower's, journal nothing new.
func TestControllerWithoutAHeldRoleJournalsAsBefore(t *testing.T) {
	a := &App{}
	if a.inferenceRoleHeld() {
		t.Fatal("a new process holds a role")
	}
	a.noteInferenceRole(true)
	if !a.inferenceRoleHeld() {
		t.Fatal("recorded leadership is not held")
	}
	a.noteInferenceRole(false)
	if a.inferenceRoleHeld() {
		t.Fatal("recorded loss is still held")
	}
	journal := superviseForJournal(t, false, func(context.Context) (bool, error) { return false, nil }, nil)
	time.Sleep(20 * time.Millisecond)
	if journal.count(readerStart) != 0 || journal.count(journalStopped) != 0 {
		t.Fatalf("follower journaled a role:\n%s", journal.String())
	}
}

// A term that ends because its supervisor's context ends (the business
// generation is withdrawn, or the process stops) is journaled as stopped, so
// the journal does not end on a start that no longer holds. The line is not
// the loss line: the role may still be this member's, and the next
// generation's supervisor decides.
//
//	GPUWORKS_DQLITE_BIN=<helper> go test -tags=dqlite,nosqlite3 ./internal/server/app -count=1 -run '^TestControllerEndedWithItsGenerationIsJournaledAsStopped$'
func TestControllerEndedWithItsGenerationIsJournaledAsStopped(t *testing.T) {
	// The generation is withdrawn while its term runs.
	journal, ended := superviseUntilWithdrawn(t, false)
	if !ended {
		t.Fatal("the supervisor returned before its term ended")
	}
	assertEndedWithGeneration(t, journal)
	// The generation is withdrawn while the term's start commits, so the
	// term starts on an ended context and returns at once: the term's end
	// and the supervisor's are ready together. A supervisor that took the
	// term's end for an unexpected exit would journal nothing, about half
	// the time (holdStartUntil makes both ready).
	for range 100 {
		journal, _ := superviseUntilWithdrawn(t, true)
		assertEndedWithGeneration(t, journal)
	}
	// A supervisor that ends with no term running journals nothing.
	quiet := &syncedLog{}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		superviseControllerFrom(ctx, false, func(context.Context) (bool, error) { return false, nil }, func(ctx context.Context) { <-ctx.Done() },
			slog.New(slog.NewTextHandler(quiet, &slog.HandlerOptions{Level: slog.LevelInfo})), time.Millisecond, time.Second, nil, nil, nil)
	}()
	time.Sleep(20 * time.Millisecond)
	cancel()
	<-done
	if quiet.count("stopping controller") != 0 {
		t.Fatalf("a follower journaled a stop:\n%s", quiet.String())
	}
}

// superviseUntilWithdrawn runs a leading member's supervisor until its
// generation is withdrawn: after the term started, or, duringStart, while
// the term's start commits. It reports whether the term had ended when the
// supervisor returned.
func superviseUntilWithdrawn(t *testing.T, duringStart bool) (*syncedLog, bool) {
	t.Helper()
	journal := &syncedLog{}
	var ended atomic.Bool
	sink := io.Writer(journal)
	if duringStart {
		// The start is journaled after the term was launched; holding that
		// line until the term returned makes both ends ready when the
		// supervisor next waits.
		sink = holdStartUntil(journal, &ended)
	}
	log := slog.New(slog.NewTextHandler(sink, &slog.HandlerOptions{Level: slog.LevelInfo}))
	ctx, withdraw := context.WithCancel(t.Context())
	defer withdraw()
	var onRole func(bool) error
	if duringStart {
		onRole = func(leader bool) error {
			if leader {
				withdraw()
			}
			return nil
		}
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		superviseControllerFrom(ctx, false, func(context.Context) (bool, error) { return true, nil }, func(ctx context.Context) {
			<-ctx.Done()
			ended.Store(true)
		}, log, time.Millisecond, time.Second, onRole, nil, nil)
	}()
	if !duringStart {
		awaitLog(t, journal, journalStarted, 1)
		withdraw()
	}
	<-done
	return journal, ended.Load()
}

// assertEndedWithGeneration requires journal to record one start, its end
// with the generation after it, and no loss.
func assertEndedWithGeneration(t *testing.T, journal *syncedLog) {
	t.Helper()
	text := journal.String()
	if journal.count(journalStarted) != 1 || journal.count(journalEndedWithGeneration) != 1 || journal.count(journalStopped) != 0 {
		t.Fatalf("a term ended with its generation journaled %d starts, %d generation stops and %d losses, want 1, 1 and 0:\n%s",
			journal.count(journalStarted), journal.count(journalEndedWithGeneration), journal.count(journalStopped), text)
	}
	if strings.LastIndex(text, journalEndedWithGeneration) < strings.LastIndex(text, journalStarted) {
		t.Fatalf("the journal ends on a start:\n%s", text)
	}
}

// holdStartUntil writes to journal, holding the start line until ended is
// set and the term's goroutine has had a moment to return. A term that never
// ends lets the line through after ten seconds, so the assertions report it
// rather than the test hanging.
func holdStartUntil(journal *syncedLog, ended *atomic.Bool) io.Writer {
	return writerFunc(func(p []byte) (int, error) {
		if strings.Contains(string(p), "starting controller") {
			for deadline := time.Now().Add(10 * time.Second); !ended.Load() && time.Now().Before(deadline); {
				time.Sleep(50 * time.Microsecond)
			}
			time.Sleep(time.Millisecond)
		}
		return journal.Write(p)
	})
}

type writerFunc func([]byte) (int, error)

func (f writerFunc) Write(p []byte) (int, error) { return f(p) }

// On a cluster member, each business generation builds a fresh App that borrows
// the closed member's runtime. Leadership held when generation 1 is withdrawn
// must carry across to generation 2 so runLeaderController journals a restart
// if this member still leads, or journals and records the loss once (advancing
// the shared store's scheduling epoch via NoteSchedulingLeadership(false)) if
// leadership moved away during the gap (GWKS-787).
func TestControllerHeldRoleCarriesAcrossMemberBusinessGenerations(t *testing.T) {
	newSharedMember := func(t *testing.T) (*store.Store, *memberRuntime, *atomic.Bool, *syncedLog, *slog.Logger) {
		t.Helper()
		st, err := store.Open(filepath.Join(t.TempDir(), "member.db"), bus.New())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = st.Close() })
		var leads atomic.Bool
		leads.Store(true)
		st.SetLocalSchedulingLeader(func(context.Context) (bool, error) {
			return leads.Load(), nil
		})
		st.SetDatabaseNodeLeader(func() cluster.NodeLeader {
			return cluster.NodeLeader{Known: true}
		})
		closed := &memberRuntime{inferenceRole: new(inferenceRoleObservation)}
		journal := &syncedLog{}
		log := slog.New(slog.NewTextHandler(journal, &slog.HandlerOptions{Level: slog.LevelInfo}))
		return st, closed, &leads, journal, log
	}
	newGenApp := func(st *store.Store, closed *memberRuntime, log *slog.Logger) *App {
		return &App{
			store: st,
			log:   log,
			ha:    closed.generationRuntime(nil, nil, false, nil, nil, nil),
		}
	}

	t.Run("still leader in next generation journals restart", func(t *testing.T) {
		st, closed, _, journal, log := newSharedMember(t)
		gen1 := newGenApp(st, closed, log)
		ctx1, withdraw1 := context.WithCancel(t.Context())
		done1 := make(chan struct{})
		go func() {
			defer close(done1)
			gen1.runLeaderController(ctx1, nil, func(ctx context.Context) { <-ctx.Done() })
		}()
		awaitLog(t, journal, journalStarted, 1)
		if !gen1.inferenceRoleHeld() {
			t.Fatal("gen1 did not record held leadership")
		}
		withdraw1()
		<-done1
		awaitLog(t, journal, journalEndedWithGeneration, 1)

		// Fresh App for business generation 2 must inherit held=true.
		gen2 := newGenApp(st, closed, log)
		if !gen2.inferenceRoleHeld() {
			t.Fatal("gen2 lost held leadership across business generation boundary")
		}
		ctx2, withdraw2 := context.WithCancel(t.Context())
		done2 := make(chan struct{})
		go func() {
			defer close(done2)
			gen2.runLeaderController(ctx2, nil, func(ctx context.Context) { <-ctx.Done() })
		}()
		t.Cleanup(func() { withdraw2(); <-done2 })
		awaitLog(t, journal, journalRestarted, 1)
		if journal.count(journalStarted) != 1 || journal.count(journalStopped) != 0 {
			t.Fatalf("unexpected journal across still-leader generation replacement:\n%s", journal.String())
		}
	})

	t.Run("role lost during gap journals loss and fences store epoch", func(t *testing.T) {
		st, closed, leads, journal, log := newSharedMember(t)
		gen1 := newGenApp(st, closed, log)
		ctx1, withdraw1 := context.WithCancel(t.Context())
		done1 := make(chan struct{})
		go func() {
			defer close(done1)
			gen1.runLeaderController(ctx1, nil, func(ctx context.Context) { <-ctx.Done() })
		}()
		awaitLog(t, journal, journalStarted, 1)
		epoch1, err := st.SchedulingGeneration(t.Context())
		if err != nil || epoch1 == 0 {
			t.Fatalf("gen1 scheduling generation = %d, err = %v", epoch1, err)
		}
		withdraw1()
		<-done1
		awaitLog(t, journal, journalEndedWithGeneration, 1)

		// Lose leadership during the gap before generation 2 starts.
		leads.Store(false)
		gen2 := newGenApp(st, closed, log)
		if !gen2.inferenceRoleHeld() {
			t.Fatal("gen2 did not see previously held leadership")
		}
		ctx2, withdraw2 := context.WithCancel(t.Context())
		done2 := make(chan struct{})
		go func() {
			defer close(done2)
			gen2.runLeaderController(ctx2, nil, func(ctx context.Context) { <-ctx.Done() })
		}()
		t.Cleanup(func() { withdraw2(); <-done2 })
		awaitLog(t, journal, journalStopped, 1)
		if gen2.inferenceRoleHeld() {
			t.Fatal("gen2 still reports role held after recording loss")
		}
		if !gen2.inferenceDatabaseRoleChanged(t.Context()) {
			t.Fatal("gen2 did not observe role change from held leader to follower")
		}
		// Regaining leadership now is an ordinary start and advances the epoch
		// because NoteSchedulingLeadership(false) cleared the old owner token.
		leads.Store(true)
		awaitLog(t, journal, journalStarted, 2)
		if journal.count(journalRestarted) != 0 {
			t.Fatalf("regained role after gap loss was journaled as a restart:\n%s", journal.String())
		}
		epoch2, err := st.SchedulingGeneration(t.Context())
		if err != nil || epoch2 <= epoch1 {
			t.Fatalf("scheduling generation after gap loss and regain = %d, want > %d (err=%v)", epoch2, epoch1, err)
		}
	})
}
