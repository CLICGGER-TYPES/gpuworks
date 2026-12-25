package store

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"testing"
	"time"

	"gorm.io/gorm"

	"gpuworks.ai/gpuworks/internal/server/auditlog"
	"gpuworks.ai/gpuworks/internal/server/auditlog/auditlogtest"
	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/testenv/memdb"
)

// testAudit is an administrator in a login session.
func testAudit() Audit {
	return Audit{Tenant: DefaultTenantID, ActorKind: AuditActorSession, ActorUserID: 1, ActorName: "admin", Action: "tests.write", RequestID: "r1"}
}

// auditStoreOn is a store that keeps its audit events in storage.
func auditStoreOn(t *testing.T, storage auditlog.Storage) *Store {
	t.Helper()
	s, err := OpenWith(memdb.DSN(t, "elsewhere"), bus.New(), OpenOptions{Audit: true, AuditStorage: storage})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

// auditStoreKind is a store with where its events are found.
type auditStoreKind struct {
	name   string
	s      *Store
	events func() []auditlog.Event
}

// everyAuditStore is a store on the main database, and one on a storage that
// takes the events after the commit.
func everyAuditStore(t *testing.T) []auditStoreKind {
	t.Helper()
	main, memory := newAuditStore(t), &auditlogtest.Memory{}
	return []auditStoreKind{
		{"main database", main, func() []auditlog.Event {
			var events []auditlog.Event
			for _, row := range storedAudit(t, main) {
				events = append(events, row.event())
			}
			return events
		}},
		{"another storage", auditStoreOn(t, memory), memory.Events},
	}
}

func classNames(t *testing.T, s *Store) map[string]string {
	t.Helper()
	rows, err := s.PriorityClasses()
	if err != nil {
		t.Fatal(err)
	}
	names := map[string]string{}
	for _, r := range rows {
		names[r.Name] = r.DisplayName
	}
	return names
}

// setClassText is a write of one statement that a test can repeat.
func setClassText(tx *gorm.DB, text string) error {
	return tx.Model(&PriorityClass{}).Where("name = ?", "high").Update("display_name", text).Error
}

// Each write of a priority class leaves one event that names it, and a write
// that finds nothing to change leaves none, wherever the events are kept.
func TestPriorityClassWritesRecordTheirEvents(t *testing.T) {
	for _, k := range everyAuditStore(t) {
		t.Run(k.name, func(t *testing.T) {
			text, value := "Gold", 31
			for i, w := range []struct {
				write   func(a Audit) error
				changed string // the class the event names; "" for no change
			}{
				{func(a Audit) error { return k.s.CreatePriorityClass(a, &PriorityClass{Name: " gold ", Value: 30}) }, "gold"},
				{func(a Audit) error {
					_, err := k.s.UpdatePriorityClass(a, "gold", PriorityClassUpdate{DisplayName: &text, Value: &value})
					return err
				}, "gold"},
				{func(a Audit) error {
					_, err := k.s.UpdatePriorityClass(a, "gold", PriorityClassUpdate{DisplayName: &text})
					return err
				}, ""},
				{func(a Audit) error { return k.s.SetDefaultPriorityClass(a, "gold") }, "gold"},
				{func(a Audit) error { return k.s.SetDefaultPriorityClass(a, "gold") }, ""},
				{func(a Audit) error { return k.s.SetDefaultPriorityClass(a, "normal") }, "normal"},
				{func(a Audit) error { return k.s.DeletePriorityClass(a, "gold") }, "gold"},
			} {
				a, had := testAudit(), k.events()
				a.RequestID, a.Mark = fmt.Sprint("r", i), &AuditMark{}
				if err := w.write(a); err != nil {
					t.Fatalf("write %d: %v", i, err)
				}
				left := k.events()[len(had):]
				if w.changed == "" {
					if len(left) != 0 || !a.Mark.Unchanged() || a.Mark.Recorded() {
						t.Errorf("write %d changed nothing, but left %+v (mark %+v)", i, left, a.Mark)
					}
					continue
				}
				if len(left) != 1 || !a.Mark.Recorded() {
					t.Fatalf("write %d left %+v (recorded %v), want one event", i, left, a.Mark.Recorded())
				}
				got := left[0]
				if age := time.Since(time.UnixMilli(got.At)); age < 0 || age > time.Minute {
					t.Errorf("write %d is dated %v ago", i, age)
				}
				got.At = 0
				if want := (auditlog.Event{TenantID: 1, ActorKind: "session", ActorUserID: 1, ActorName: "admin", Action: "tests.write",
					ObjectKind: "priority_class", ObjectID: w.changed, ObjectName: w.changed, Result: "ok", RequestID: a.RequestID}); got != want {
					t.Errorf("write %d left %+v, want %+v", i, got, want)
				}
			}
		})
	}
}

// A refused write leaves nothing behind.
func TestARefusedWriteRecordsNothing(t *testing.T) {
	for _, k := range everyAuditStore(t) {
		a := testAudit()
		a.Mark = &AuditMark{}
		if err := k.s.DeletePriorityClass(a, "high"); !errors.Is(err, ErrPriorityClassBuiltin) {
			t.Errorf("%s: delete = %v", k.name, err)
		}
		if got := k.events(); len(got) != 0 || a.Mark.Recorded() || a.Mark.Unchanged() {
			t.Errorf("%s: events %+v, mark %+v", k.name, got, a.Mark)
		}
	}
}

// A write that fails after it recorded its event, or whose commit fails,
// leaves neither the write nor the event, and runs no step that waits for the
// commit.
func TestAFailedWriteLeavesNoEventAndNoStep(t *testing.T) {
	off := auditStoreKind{"audit off", newTestStore(t), func() []auditlog.Event { return nil }}
	defer off.s.Close()
	for _, k := range append(everyAuditStore(t), off) {
		t.Run(k.name, func(t *testing.T) {
			steps := 0
			write := func(a Audit, after error) error {
				return k.s.auditedTx(t.Context(), a, txOn(k.s.db), func(tx *gorm.DB, rec *auditTx) error {
					rec.afterCommit(func() { steps++ })
					return errors.Join(setClassText(tx, "changed"), rec.ok(PriorityClassAuditObject("high")), after)
				})
			}
			wantNothing := func(when string, err, want error, a Audit) {
				t.Helper()
				if !errors.Is(err, want) {
					t.Fatalf("%s: %v, want %v", when, err, want)
				}
				if text := classNames(t, k.s)["high"]; text != "" || len(k.events()) != 0 || steps != 0 || a.Mark.Recorded() {
					t.Errorf("%s left the text %q, the events %+v, %d steps, recorded %v", when, text, k.events(), steps, a.Mark.Recorded())
				}
			}
			a := testAudit()
			a.Mark = &AuditMark{}
			late := errors.New("injected after the event")
			wantNothing("a late failure", write(a, late), late, a)
			failure, repair := failCommits(t, k.s, false)
			err := write(a, nil)
			repair()
			wantNothing("a failed commit", err, failure, a)

			if err := write(a, nil); err != nil || steps != 1 {
				t.Errorf("a write that commits: %v, ran its step %d times", err, steps)
			}
		})
	}
}

// A main database that cannot take the event does not take the write.
func TestAFailedAuditInsertFailsTheWrite(t *testing.T) {
	s := newAuditStore(t)
	if err := s.DB().Exec("CREATE TRIGGER no_audit BEFORE INSERT ON audit_events BEGIN SELECT RAISE(ABORT, 'injected'); END").Error; err != nil {
		t.Fatal(err)
	}
	generation := s.PriorityClassGeneration()
	if err := s.CreatePriorityClass(testAudit(), &PriorityClass{Name: "gold", Value: 30}); err == nil {
		t.Error("the write succeeded without its event")
	}
	if _, there := classNames(t, s)["gold"]; there || s.PriorityClassGeneration() != generation {
		t.Errorf("the class is there: %v; the generation went from %d to %d", there, generation, s.PriorityClassGeneration())
	}
	if c, _ := s.AuditCounters(); c.Dropped[AuditDropFailed] != 0 {
		t.Errorf("a write that failed counts as a lost event: %v", c.Dropped)
	}
}

// Another storage that fails, or does not answer, costs the event and at most
// auditAppendLimit; the write stands.
func TestAnotherStorageCannotUndoTheWrite(t *testing.T) {
	memory := &auditlogtest.Memory{}
	s := auditStoreOn(t, memory)
	create := func(name string) time.Duration {
		t.Helper()
		a, began := testAudit(), time.Now()
		a.Mark = &AuditMark{}
		if err := s.CreatePriorityClass(a, &PriorityClass{Name: name, Value: 1}); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if _, there := classNames(t, s)[name]; !there || !a.Mark.Recorded() {
			t.Errorf("%s: written %v, reported %v", name, there, a.Mark.Recorded())
		}
		return time.Since(began)
	}
	memory.Fail(auditlogtest.OpAppend, errors.New("injected"))
	create("failing")
	memory.Fail(auditlogtest.OpAppend, nil)

	release := memory.Block(auditlogtest.OpAppend)
	if took := create("blocked"); took < auditAppendLimit || took > auditAppendLimit+3*time.Second {
		t.Errorf("a storage that does not answer held the write for %v, want %v", took, auditAppendLimit)
	}
	release()
	if got := memory.Events(); len(got) != 0 {
		t.Errorf("events were stored later: %+v", got)
	}
	c, on := s.AuditCounters()
	if want := map[string]uint64{AuditDropFailed: 1, AuditDropTimeout: 1, AuditDropInvalid: 0,
		AuditDropRateLimited: 0, AuditDropBufferFull: 0, AuditDropShutdown: 0}; !on || !maps.Equal(c.Dropped, want) {
		t.Errorf("dropped = %v, want %v", c.Dropped, want)
	}
	create("repaired")
	if got := memory.Events(); len(got) != 1 || got[0].ObjectID != "repaired" {
		t.Errorf("events after the repair = %+v", got)
	}
}

// A batch the storage cuts off part way counts what was not stored.
func TestALostTailOfALargeWriteIsCounted(t *testing.T) {
	memory := &auditlogtest.Memory{}
	s := auditStoreOn(t, memory)
	memory.FailAppendAfter(auditlog.MaxBatch, errors.New("injected"))
	if err := s.auditedTx(t.Context(), testAudit(), txOn(s.db), func(_ *gorm.DB, rec *auditTx) error {
		return rec.ok(manyClasses(auditlog.MaxBatch + 50)...)
	}); err != nil {
		t.Fatal(err)
	}
	if c, _ := s.AuditCounters(); len(memory.Events()) != auditlog.MaxBatch || c.Dropped[AuditDropFailed] != 50 {
		t.Errorf("%d events stored, dropped %v", len(memory.Events()), c.Dropped)
	}
}

func manyClasses(n int) []AuditObject {
	objs := make([]AuditObject, n)
	for i := range objs {
		objs[i] = PriorityClassAuditObject(fmt.Sprint("c", i))
	}
	return objs
}

// While another storage is slow to take the event, the change is already in
// effect: published, in a new generation, and readable.
func TestAWriteIsInEffectBeforeASlowAppend(t *testing.T) {
	memory := &auditlogtest.Memory{}
	s := auditStoreOn(t, memory)
	release := memory.Block(auditlogtest.OpAppend)
	defer release()
	sub := s.Bus.Subscribe(16, priorityClassEvent)
	defer sub.Close()
	generation := s.PriorityClassGeneration()
	done := make(chan error, 1)
	go func() {
		done <- s.CreatePriorityClass(testAudit(), &PriorityClass{Name: "gold", Value: 30})
	}()
	select {
	case <-sub.C():
	case err := <-done:
		t.Fatalf("the write returned before its event was taken: %v", err)
	case <-time.After(auditAppendLimit):
		t.Fatal("the change was not published while the append waits")
	}
	if s.PriorityClassGeneration() == generation {
		t.Error("the generation is still the old one")
	}
	if _, there := classNames(t, s)["gold"]; !there {
		t.Error("the class cannot be read")
	}
	select {
	case err := <-done:
		t.Fatalf("the write returned before its event was taken: %v", err)
	default:
	}
	release()
	if err := <-done; err != nil || len(memory.Events()) != 1 {
		t.Errorf("the write = %v, events %+v", err, memory.Events())
	}
}

// The mark says what the request's committed writes reported, and one write
// never answers for another.
func TestAuditMark(t *testing.T) {
	var none *AuditMark
	none.raise(auditMarkRecorded)
	if none.Recorded() || none.Unchanged() {
		t.Error("no mark reports something")
	}
	for _, k := range everyAuditStore(t) {
		t.Run(k.name, func(t *testing.T) {
			a := testAudit()
			a.Mark = &AuditMark{}
			write := func(fn func(rec *auditTx) error) error {
				return k.s.auditedTx(t.Context(), a, txOn(k.s.db), func(_ *gorm.DB, rec *auditTx) error { return fn(rec) })
			}
			is := func(when string, recorded, unchanged bool) {
				t.Helper()
				if a.Mark.Recorded() != recorded || a.Mark.Unchanged() != unchanged {
					t.Errorf("%s: recorded %v, unchanged %v", when, a.Mark.Recorded(), a.Mark.Unchanged())
				}
			}
			failure := errors.New("injected")
			if err := write(func(*auditTx) error { return nil }); err != nil {
				t.Fatal(err)
			}
			is("a write that forgot its event", false, false)
			if err := write(func(rec *auditTx) error { rec.unchanged(); return failure }); !errors.Is(err, failure) {
				t.Fatal(err)
			}
			is("a rolled back write without a change", false, false)
			if err := write(func(rec *auditTx) error { rec.unchanged(); return rec.ok() }); err != nil {
				t.Fatal(err)
			}
			is("a write without a change", false, true)
			// Of two transactions in one request, only the one that commits
			// has events.
			if err := write(func(rec *auditTx) error { return errors.Join(rec.ok(PriorityClassAuditObject("lost")), failure) }); !errors.Is(err, failure) {
				t.Fatal(err)
			}
			is("a rolled back write", false, true)
			if err := write(func(rec *auditTx) error {
				return errors.Join(rec.ok(PriorityClassAuditObject("kept")), rec.refused("NOT_ALLOWED", PriorityClassAuditObject("other")))
			}); err != nil {
				t.Fatal(err)
			}
			is("a write with events", true, false)
			if err := write(func(rec *auditTx) error { rec.unchanged(); return nil }); err != nil {
				t.Fatal(err)
			}
			is("another write without a change", true, false)
			got := k.events()
			if len(got) != 2 || got[0].ObjectID != "kept" || got[0].Result != AuditResultOK || got[1].ObjectID != "other" || got[1].Result != AuditResultRefused || got[1].Code != "NOT_ALLOWED" {
				t.Errorf("events = %+v", got)
			}
		})
	}
}

// 200 objects of one write read the head of the chain once.
func TestAWriteOfManyObjectsReadsTheHeadOnce(t *testing.T) {
	s := newAuditStore(t)
	counts := countStatements(t, s)
	if err := s.auditedTx(t.Context(), testAudit(), txOn(s.db), func(_ *gorm.DB, rec *auditTx) error {
		// Two calls: they are stored together.
		objs := manyClasses(200)
		return errors.Join(rec.ok(objs[:150]...), rec.ok(objs[150:]...))
	}); err != nil {
		t.Fatal(err)
	}
	if want := map[string]int{"query": 1, "create": 4}; !maps.Equal(counts, want) {
		t.Errorf("statements = %v, want %v", counts, want)
	}
	wantOneChain(t, s, 200)
}

// Without audit events the converted writes run the statements they always
// ran, whatever the Audit says; with them, one read and one insert more.
func TestAuditAddsNoStatementWhenOff(t *testing.T) {
	off := newTestStore(t)
	defer off.Close()
	on := newAuditStore(t)
	text := "Gold"
	for name, s := range map[string]*Store{"off": off, "on": on} {
		counts := countStatements(t, s)
		for _, w := range []struct {
			name  string
			write func(a Audit) error
			want  map[string]int
		}{
			{"create", func(a Audit) error { return s.CreatePriorityClass(a, &PriorityClass{Name: "gold", Value: 30}) }, map[string]int{"query": 1, "create": 1}},
			{"update", func(a Audit) error {
				_, err := s.UpdatePriorityClass(a, "gold", PriorityClassUpdate{DisplayName: &text})
				return err
			}, map[string]int{"query": 1, "update": 1}},
			{"default", func(a Audit) error { return s.SetDefaultPriorityClass(a, "high") }, map[string]int{"query": 1, "update": 2}},
			{"delete", func(a Audit) error { return s.DeletePriorityClass(a, "gold") }, map[string]int{"query": 4, "update": 2, "delete": 1}},
		} {
			a := Audit{Mark: &AuditMark{}} // names nobody, which only a store without audit accepts
			if s == on {
				a = testAudit()
				w.want["query"]++
				w.want["create"]++
			}
			clear(counts)
			if err := w.write(a); err != nil {
				t.Fatalf("%s, audit %s: %v", w.name, name, err)
			}
			if !maps.Equal(counts, w.want) {
				t.Errorf("%s, audit %s ran %v, want %v", w.name, name, counts, w.want)
			}
			if a.Mark.Recorded() || a.Mark.Unchanged() {
				t.Errorf("%s, audit %s: the mark is raised", w.name, name)
			}
		}
	}
	if err := off.AppendAudit(t.Context(), Audit{}, AuditObject{}, "", ""); err != nil {
		t.Errorf("AppendAudit with audit off = %v", err)
	}
	if c, there := off.AuditCounters(); there || c.Dropped != nil {
		t.Errorf("a store without audit counts %v", c)
	}
}

// The store inside a scheduling decision records nothing of its own: its pool
// must not write the chain.
func TestASchedulingTransactionCannotRecord(t *testing.T) {
	off := newTestStore(t)
	defer off.Close()
	for _, c := range []struct {
		s    *Store
		want error
	}{{off, nil}, {newAuditStore(t), errAuditBound}, {auditStoreOn(t, &auditlogtest.Memory{}), errAuditBound}} {
		a := testAudit()
		a.Mark = &AuditMark{}
		if err := c.s.WithSchedulingTx(t.Context(), func(tx *SchedulingTx) error {
			inner := tx.store
			if err := inner.AppendAudit(t.Context(), a, AuditObject{}, AuditResultOK, ""); !errors.Is(err, c.want) {
				t.Errorf("AppendAudit = %v, want %v", err, c.want)
			}
			return inner.auditedTx(t.Context(), a, txOn(inner.db), func(_ *gorm.DB, rec *auditTx) error {
				return rec.ok(PriorityClassAuditObject("high"))
			})
		}); !errors.Is(err, c.want) {
			t.Errorf("recording = %v, want %v", err, c.want)
		}
		if a.Mark.Recorded() {
			t.Error("the mark says recorded")
		}
	}
}

// An action outside the database is recorded after it, also for a client that
// has gone. A failure is counted; the mark says that the handler reported.
func TestAppendAudit(t *testing.T) {
	gone, leave := context.WithCancel(t.Context())
	leave()
	node := &Node{UUID: "n-1", Hostname: "host-a"}
	for _, k := range everyAuditStore(t) {
		a := testAudit()
		a.Mark = &AuditMark{}
		if err := errors.Join(
			k.s.AppendAudit(gone, a, NodeAuditObject(node), AuditResultOK, ""),
			k.s.AppendAudit(gone, a, AuditObject{}, AuditResultFailed, "NODE_OFFLINE"),
		); err != nil {
			t.Fatalf("%s: %v", k.name, err)
		}
		if got := k.events(); len(got) != 2 || got[0].ObjectID != "n-1" || got[0].ObjectName != "host-a" || got[1].Code != "NODE_OFFLINE" || got[1].ObjectKind != "" || !a.Mark.Recorded() {
			t.Errorf("%s: events %+v, recorded %v", k.name, got, a.Mark.Recorded())
		}
		a.Mark = &AuditMark{}
		if err := k.s.AppendAudit(t.Context(), a, NodeAuditObject(node), AuditResultRefused, ""); !errors.Is(err, auditlog.ErrInvalidEvent) || a.Mark.Recorded() {
			t.Errorf("%s: a refusal without a code = %v, recorded %v", k.name, err, a.Mark.Recorded())
		}
		if c, _ := k.s.AuditCounters(); c.Dropped[AuditDropInvalid] != 1 {
			t.Errorf("%s: dropped %v", k.name, c.Dropped)
		}
	}
	memory := &auditlogtest.Memory{}
	s, a, injected := auditStoreOn(t, memory), testAudit(), errors.New("injected")
	a.Mark = &AuditMark{}
	panicking := auditStoreOn(t, panickingStorage{memory})
	if err := errors.Join(panicking.CreatePriorityClass(testAudit(), &PriorityClass{Name: "written", Value: 1}),
		panicking.AppendAudit(t.Context(), testAudit(), NodeAuditObject(node), AuditResultOK, "")); err == nil {
		t.Error("an append that panicked reported no error")
	}
	if _, there := classNames(t, panicking)["written"]; !there {
		t.Error("a storage that panicked undid the write")
	}
	wantDrops(t, panicking.audit.counters, map[string]uint64{AuditDropFailed: 2})
	memory.Fail(auditlogtest.OpAppend, injected)
	if err := s.AppendAudit(t.Context(), a, NodeAuditObject(node), AuditResultOK, ""); !errors.Is(err, injected) || !a.Mark.Recorded() {
		t.Errorf("a failed append = %v, recorded %v", err, a.Mark.Recorded())
	}
	if c, _ := s.AuditCounters(); c.Dropped[AuditDropFailed] != 1 {
		t.Errorf("dropped %v", c.Dropped)
	}
}
