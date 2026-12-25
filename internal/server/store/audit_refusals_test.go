package store

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"gpuworks.ai/gpuworks/internal/server/auditlog"
	"gpuworks.ai/gpuworks/internal/server/auditlog/auditlogtest"
	"gpuworks.ai/gpuworks/internal/server/messages"
)

// countedStorage counts the appends it is asked for.
type countedStorage struct {
	auditlogtest.Memory
	appends atomic.Int64
}

func (c *countedStorage) Append(ctx context.Context, events []auditlog.Event) error {
	c.appends.Add(1)
	return c.Memory.Append(ctx, events)
}

// panickingStorage breaks where a storage should return an error.
type panickingStorage struct{ auditlog.Storage }

func (panickingStorage) Append(context.Context, []auditlog.Event) error { panic("no connection") }

// dropsOf is a store's losses without the reasons that lost nothing.
func dropsOf(c *auditCounters) map[string]uint64 {
	lost := map[string]uint64{}
	for i, reason := range auditDropReasons {
		if n := c.dropped[i].Load(); n != 0 {
			lost[reason] = n
		}
	}
	return lost
}

func wantDrops(t *testing.T, c *auditCounters, want map[string]uint64) {
	t.Helper()
	if got := dropsOf(c); !maps.Equal(got, want) {
		t.Errorf("dropped %v, want %v", got, want)
	}
}

func refusalEvent(t testing.TB, code string) auditlog.Event {
	t.Helper()
	e, err := testAudit().event(time.Now(), AuditObject{}, AuditResultRefused, code)
	if err != nil {
		t.Fatal(err)
	}
	return e
}

// recordRefusals records n refusals of as many accounts.
func recordRefusals(s *Store, n int) {
	for i := range n {
		a := testAudit()
		a.ActorUserID = uint(i + 1)
		s.RecordRefusal(a, PriorityClassAuditObject("high"), AuditResultRefused, "NOT_ALLOWED", RefusalByActor(a))
	}
}

// eventually waits for the flusher.
func eventually(t *testing.T, what string, holds func() bool) {
	t.Helper()
	for deadline := time.Now().Add(20 * time.Second); !holds(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("%s did not happen", what)
		}
	}
}

// The refusals of one second are stored together, each with the time it
// happened at.
func TestRefusalsAreAppendedInOneBatch(t *testing.T) {
	for _, k := range everyAuditStore(t) {
		t.Run(k.name, func(t *testing.T) {
			counts := countStatements(t, k.s)
			before := time.Now().UnixMilli()
			recordRefusals(k.s, 4)
			a := testAudit()
			a.Mark = &AuditMark{}
			k.s.RecordRefusal(a, AuditObject{}, AuditResultFailed, "INTERNAL_ERROR", RefusalByActor(a))
			after := time.Now().UnixMilli()
			if !a.Mark.NotOK() || a.Mark.Recorded() || a.Mark.Unchanged() {
				t.Errorf("the mark says not ok %v, recorded %v, unchanged %v", a.Mark.NotOK(), a.Mark.Recorded(), a.Mark.Unchanged())
			}
			eventually(t, "the batch", func() bool { return len(k.events()) > 0 })
			got := k.events()
			if len(got) != 5 {
				t.Fatalf("%d events, want 5 at once", len(got))
			}
			for i, e := range got {
				if e.At < before || e.At > after {
					t.Errorf("event %d is dated %d, want between %d and %d", i, e.At, before, after)
				}
			}
			if e := got[0]; e.Result != AuditResultRefused || e.Code != "NOT_ALLOWED" || e.ObjectID != "high" || e.ActorUserID != 1 {
				t.Errorf("the first event = %+v", e)
			}
			if e := got[4]; e.Result != AuditResultFailed || e.Code != "INTERNAL_ERROR" || e.ObjectKind != "" {
				t.Errorf("the last event = %+v", e)
			}
			if k.name == "main database" {
				wantOneChain(t, k.s, 5)
				if counts["create"] != 1 {
					t.Errorf("%d inserts, want one for the batch", counts["create"])
				}
			}
			wantDrops(t, k.s.audit.counters, map[string]uint64{})
		})
	}
}

// One batch holds what the storage takes at most; the rest follows a second
// later.
func TestMoreRefusalsThanABatchFollowASecondLater(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		storage, r := &countedStorage{}, newAuditRefusals(&auditCounters{})
		e := refusalEvent(t, "NOT_ALLOWED")
		r.waiting = make([]auditlog.Event, auditlog.MaxBatch+9)
		for i := range r.waiting {
			r.waiting[i] = e
		}
		r.add(storage, e, actorOf(1, 1), time.Now())
		for i, want := range []int{0, auditlog.MaxBatch, auditlog.MaxBatch + 10, auditlog.MaxBatch + 10} {
			synctest.Wait()
			if got := len(storage.Events()); got != want {
				t.Errorf("%d events after %d seconds, want %d", got, i, want)
			}
			time.Sleep(refusalFlushEvery)
		}
		if n := storage.appends.Load(); n != 2 {
			t.Errorf("%d appends, want 2", n)
		}
		r.close()
	})
}

// A batch the storage does not take is dropped and counted after one attempt.
// The next one is stored.
func TestAFailedRefusalBatchIsDroppedOnceAndCounted(t *testing.T) {
	for name, c := range map[string]struct {
		breaks func(*countedStorage) (repair func())
		reason string
	}{
		"failing": {func(m *countedStorage) func() {
			m.Fail(auditlogtest.OpAppend, errors.New("injected"))
			return func() { m.Fail(auditlogtest.OpAppend, nil) }
		}, AuditDropFailed},
		"not answering": {func(m *countedStorage) func() { return m.Block(auditlogtest.OpAppend) }, AuditDropTimeout},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				storage, r := &countedStorage{}, newAuditRefusals(&auditCounters{})
				defer r.close()
				repair := c.breaks(storage)
				for i := range 3 {
					r.add(storage, refusalEvent(t, "LOST"), actorOf(1, uint(i+1)), time.Now())
				}
				time.Sleep(refusalFlushEvery + auditAppendLimit + time.Millisecond)
				synctest.Wait()
				wantDrops(t, r.counters, map[string]uint64{c.reason: 3})
				repair()
				time.Sleep(time.Minute)
				if n := storage.appends.Load(); n != 1 || len(storage.Events()) != 0 {
					t.Errorf("%d attempts, %d events, want one attempt and nothing later", n, len(storage.Events()))
				}
				r.add(storage, refusalEvent(t, "KEPT"), actorOf(1, 1), time.Now())
				time.Sleep(refusalFlushEvery + time.Millisecond)
				synctest.Wait()
				if got := storage.Events(); len(got) != 1 || got[0].Code != "KEPT" {
					t.Errorf("after the repair: %+v", got)
				}
			})
		})
	}
	// A storage that panics loses its batch, not the server.
	t.Run("panicking", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			r := newAuditRefusals(&auditCounters{})
			defer r.close()
			r.add(panickingStorage{}, refusalEvent(t, "LOST"), actorOf(1, 1), time.Now())
			time.Sleep(refusalFlushEvery + time.Millisecond)
			synctest.Wait()
			wantDrops(t, r.counters, map[string]uint64{AuditDropFailed: 1})
			storage := &countedStorage{}
			r.add(storage, refusalEvent(t, "KEPT"), actorOf(1, 1), time.Now())
			time.Sleep(refusalFlushEvery + time.Millisecond)
			synctest.Wait()
			if got := storage.Events(); len(got) != 1 || got[0].Code != "KEPT" {
				t.Errorf("after the panic: %+v", got)
			}
		})
	})
	// A commit whose outcome is unknown: no event may be there twice.
	for _, kept := range []bool{false, true} {
		t.Run(fmt.Sprintf("unknown commit, kept=%v", kept), func(t *testing.T) {
			s := newAuditStore(t)
			_, repair := failCommits(t, s, kept)
			recordRefusals(s, 2)
			eventually(t, "the drop", func() bool { return dropsOf(s.audit.counters)[AuditDropFailed] == 2 })
			repair()
			time.Sleep(refusalFlushEvery + 200*time.Millisecond)
			want := 0
			if kept {
				want = 2
			}
			wantOneChain(t, s, want)
			wantDrops(t, s.audit.counters, map[string]uint64{AuditDropFailed: 2})
		})
	}
}

// Neither a storage that does not answer nor a full buffer holds up the
// request, and what does not fit is counted and uses no budget.
func TestRecordRefusalNeverBlocks(t *testing.T) {
	memory := &auditlogtest.Memory{}
	s := auditStoreOn(t, memory)
	release := memory.Block(auditlogtest.OpAppend)
	defer release()
	recordRefusals(s, 1)
	r := s.audit.refusals
	eventually(t, "the blocked append", func() bool {
		r.mu.Lock()
		defer r.mu.Unlock()
		return len(r.waiting) == 0
	})
	r.mu.Lock()
	r.waiting = make([]auditlog.Event, maxWaitingRefusals)
	for i := range r.waiting {
		r.waiting[i] = refusalEvent(t, "NOT_ALLOWED")
	}
	r.mu.Unlock()
	a := testAudit()
	a.ActorUserID, a.Mark = 77, &AuditMark{}
	began := time.Now()
	for range 100 {
		s.RecordRefusal(a, AuditObject{}, AuditResultRefused, "NOT_ALLOWED", RefusalByActor(a))
	}
	if took := time.Since(began); took > auditAppendLimit/2 {
		t.Errorf("100 refusals took %v", took)
	}
	if !a.Mark.NotOK() {
		t.Error("the mark does not say that the refusal was dealt with")
	}
	wantDrops(t, s.audit.counters, map[string]uint64{AuditDropBufferFull: 100})
	r.mu.Lock()
	r.waiting = nil
	r.mu.Unlock()
	for range 21 {
		s.RecordRefusal(a, AuditObject{}, AuditResultRefused, "NOT_ALLOWED", RefusalByActor(a))
	}
	wantDrops(t, s.audit.counters, map[string]uint64{AuditDropBufferFull: 100, AuditDropRateLimited: 1})
}

// Closing stores one more batch and takes no longer than one append may, also
// when an append is under way. The rest is counted.
func TestCloseFlushesAtMostOneBatch(t *testing.T) {
	fill := func(t *testing.T, r *auditRefusals, storage auditlog.Storage, n int) {
		r.mu.Lock()
		for range n - 1 {
			r.waiting = append(r.waiting, refusalEvent(t, "NOT_ALLOWED"))
		}
		r.mu.Unlock()
		r.add(storage, refusalEvent(t, "NOT_ALLOWED"), actorOf(1, 1), time.Now())
	}
	for name, c := range map[string]struct {
		blocked, underWay bool
		stored            int
		dropped           map[string]uint64
		took              time.Duration
	}{
		"a storage that answers": {false, false, auditlog.MaxBatch, map[string]uint64{AuditDropShutdown: 50}, 0},
		"one that does not":      {true, false, 0, map[string]uint64{AuditDropTimeout: auditlog.MaxBatch, AuditDropShutdown: 50}, auditAppendLimit},
		"an append is under way": {true, true, 0, map[string]uint64{AuditDropTimeout: 1 + auditlog.MaxBatch, AuditDropShutdown: 50}, auditAppendLimit},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				storage, r := &countedStorage{}, newAuditRefusals(&auditCounters{})
				if c.blocked {
					defer storage.Block(auditlogtest.OpAppend)()
				}
				if c.underWay {
					fill(t, r, storage, 1)
					time.Sleep(refusalFlushEvery + auditAppendLimit/2)
				}
				fill(t, r, storage, auditlog.MaxBatch+50)
				began := time.Now()
				r.close()
				if took := time.Since(began); took != c.took {
					t.Errorf("closing took %v, want %v", took, c.took)
				}
				if got := len(storage.Events()); got != c.stored {
					t.Errorf("%d events stored, want %d", got, c.stored)
				}
				wantDrops(t, r.counters, c.dropped)
				r.close() // again
				r.add(storage, refusalEvent(t, "LATE"), actorOf(1, 1), time.Now())
				c.dropped[AuditDropShutdown]++
				wantDrops(t, r.counters, c.dropped)
			})
		})
	}
	// The store gives its refusals this last chance while its pools are open.
	dsn := t.TempDir() + "/gpuworks.db"
	s := openAuditStore(t, dsn)
	recordRefusals(s, 3)
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	wantDrops(t, s.audit.counters, map[string]uint64{})
	wantOneChain(t, openAuditStore(t, dsn), 3)
}

// A store without audit events keeps nothing and runs nothing, and one with
// them starts the flusher with the first event.
func TestAuditOffStartsNoRefusalFlusher(t *testing.T) {
	off := newTestStore(t)
	defer off.Close()
	a := testAudit()
	a.Mark = &AuditMark{}
	for _, s := range []*Store{nil, {}, off} {
		s.RecordRefusal(a, AuditObject{}, AuditResultRefused, "NOT_ALLOWED", RefusalByActor(a))
	}
	off.AppendUnknownOutcome(t.Context(), a, AuditObject{}, ErrStopWriteOutcomeUnknown)
	if off.audit != nil || a.Mark.NotOK() || off.db.Migrator().HasTable("audit_events") {
		t.Error("a store without audit events kept a refusal")
	}
	on := newAuditStore(t)
	if on.audit.refusals.done != nil {
		t.Error("the flusher runs before the first event")
	}
	if on.audit.bound().refusals != nil {
		t.Error("a store inside another one's transaction has a buffer of its own")
	}
}

// A refusal no storage may keep is a mistake of the code: counted, and still
// dealt with as far as the request goes.
func TestAnInvalidRefusalIsCounted(t *testing.T) {
	memory := &auditlogtest.Memory{}
	s := auditStoreOn(t, memory)
	a := testAudit()
	unnamed := a
	unnamed.Action = ""
	for i, record := range []func(a Audit){
		func(a Audit) { s.RecordRefusal(a, AuditObject{}, AuditResultOK, "", RefusalByActor(a)) },
		func(a Audit) { s.RecordRefusal(a, AuditObject{}, AuditResultRefused, "", RefusalByActor(a)) },
		func(a Audit) { s.RecordRefusal(a, AuditObject{}, AuditResultRefused, "NOT_ALLOWED", RefusalKey{}) },
		func(a Audit) {
			unnamed.Mark = a.Mark
			s.RecordRefusal(unnamed, AuditObject{}, AuditResultRefused, "NOT_ALLOWED", RefusalByActor(a))
		},
		func(a Audit) {
			if err := s.WithSchedulingTx(t.Context(), func(tx *SchedulingTx) error {
				tx.store.RecordRefusal(a, AuditObject{}, AuditResultRefused, "NOT_ALLOWED", RefusalByActor(a))
				return nil
			}); err != nil {
				t.Error(err)
			}
		},
	} {
		a.Mark = &AuditMark{}
		record(a)
		wantDrops(t, s.audit.counters, map[string]uint64{AuditDropInvalid: uint64(i + 1)})
		if !a.Mark.NotOK() {
			t.Errorf("case %d: the mark does not say that the refusal was dealt with", i)
		}
	}
	if s.audit.refusals.done != nil {
		t.Error("an invalid event started the flusher")
	}
}

// A write whose commit may have happened leaves its event at once, whatever
// the refusals of the caller used up; any other error leaves none.
func TestAnUnknownOutcomeIsNeverLimited(t *testing.T) {
	coded := messages.WrapProductError(messages.ErrorClusterWriteOutcomeUnknown, "unknown", nil, errors.New("lost"))
	for _, k := range everyAuditStore(t) {
		t.Run(k.name, func(t *testing.T) {
			a := testAudit()
			for range 500 {
				k.s.RecordRefusal(a, AuditObject{}, AuditResultRefused, "NOT_ALLOWED", RefusalByActor(a))
			}
			k.s.audit.refusals.close() // what they left is stored now
			had := len(k.events())
			if had != refusalOwnRate.burst {
				t.Fatalf("%d refusals stored, want %d", had, refusalOwnRate.burst)
			}
			for _, err := range []error{nil, errors.New("another"), ErrNotFound, messages.NewProductError("OTHER", "other", nil)} {
				k.s.AppendUnknownOutcome(t.Context(), a, PriorityClassAuditObject("high"), err)
			}
			if got := len(k.events()); got != had {
				t.Errorf("an outcome that is known left %d events", got-had)
			}
			for i, err := range []error{coded, fmt.Errorf("save: %w", coded), fmt.Errorf("save: %w", ErrStopWriteOutcomeUnknown)} {
				a.Mark = &AuditMark{}
				k.s.AppendUnknownOutcome(t.Context(), a, PriorityClassAuditObject("high"), err)
				got := k.events()
				if len(got) != had+i+1 || !a.Mark.NotOK() {
					t.Fatalf("%v left %d events, dealt with %v", err, len(got)-had-i, a.Mark.NotOK())
				}
				if e := got[len(got)-1]; e.Result != AuditResultFailed || e.Code != messages.ErrorClusterWriteOutcomeUnknown || e.ObjectID != "high" {
					t.Errorf("%v left %+v", err, e)
				}
			}
		})
	}
}

// The success of a public route is stored at once while it is within its
// limits. A storage that does not answer holds it up no longer than any other
// event, and a store without audit events ignores it.
func TestAppendPublicAuditStaysWithinItsLimits(t *testing.T) {
	a := Audit{Tenant: DefaultTenantID, ActorKind: AuditActorExtension, ActorName: "acme", Action: "acme.post", Mark: &AuditMark{}}
	storage := &countedStorage{}
	s := auditStoreOn(t, storage)
	for range 30 {
		s.AppendPublicAudit(t.Context(), a, "192.0.2.1")
	}
	got := storage.Events()
	if n := len(got); n < 20 || n > 25 || !a.Mark.Recorded() {
		t.Fatalf("%d events, recorded %v, want about 20", n, a.Mark.Recorded())
	}
	if e := got[0]; e.Result != AuditResultOK || e.ObjectKind != "" || e.TenantID != uint(DefaultTenantID) || e.ActorName != "acme" {
		t.Errorf("event = %+v", e)
	}
	wantDrops(t, s.audit.counters, map[string]uint64{AuditDropRateLimited: uint64(30 - len(got))})
	new(Store).AppendPublicAudit(t.Context(), a, "192.0.2.1")
}
