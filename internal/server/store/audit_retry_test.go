package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"gorm.io/gorm"
)

// failingCommitPool answers every commit with failure; the commit takes effect
// only when kept.
type failingCommitPool struct {
	*sql.DB
	failure error
	kept    bool
}

func (p *failingCommitPool) BeginTx(ctx context.Context, opts *sql.TxOptions) (gorm.ConnPool, error) {
	tx, err := p.DB.BeginTx(ctx, opts)
	if err != nil {
		return nil, err
	}
	return &failingCommitTx{Tx: tx, pool: p}, nil
}

type failingCommitTx struct {
	*sql.Tx
	pool *failingCommitPool
}

func (tx *failingCommitTx) Commit() error {
	end := tx.Tx.Rollback
	if tx.pool.kept {
		end = tx.Tx.Commit
	}
	return errors.Join(end(), tx.pool.failure)
}

// failCommits makes the commits of s fail until the returned function runs.
func failCommits(t *testing.T, s *Store, kept bool) (failure error, repair func()) {
	t.Helper()
	pool, err := s.db.DB()
	if err != nil {
		t.Fatal(err)
	}
	previous, failure := s.db.Statement.ConnPool, errors.New("injected commit failure")
	s.db.Statement.ConnPool = &failingCommitPool{DB: pool, failure: failure, kept: kept}
	return failure, func() { s.db.Statement.ConnPool = previous }
}

// A commit whose outcome is unknown claims nothing. Made again by the same
// request, the write leaves one event, whether or not the first commit took
// effect.
func TestARetriedWriteLeavesOneEvent(t *testing.T) {
	for _, kept := range []bool{false, true} {
		t.Run(fmt.Sprintf("kept=%v", kept), func(t *testing.T) {
			for _, k := range everyAuditStore(t) {
				a := testAudit().RetriedSince(time.Now())
				a.Mark = &AuditMark{}
				steps := 0
				write := func(a Audit) error {
					return k.s.auditedTx(t.Context(), a, txOn(k.s.db), func(tx *gorm.DB, rec *auditTx) error {
						rec.afterCommit(func() { steps++ })
						return errors.Join(setClassText(tx, "again"), rec.ok(PriorityClassAuditObject("high"), PriorityClassAuditObject("low")))
					})
				}
				failure, repair := failCommits(t, k.s, kept)
				err := write(a)
				repair()
				if !errors.Is(err, failure) || a.Mark.Recorded() || steps != 0 {
					t.Fatalf(k.name+": the unknown commit = %v, recorded %v, %d steps", err, a.Mark.Recorded(), steps)
				}
				if first := len(k.events()); first != 0 && (!kept || k.name != "main database") {
					t.Fatalf(k.name+": the unknown commit left %d events", first)
				}
				if err := write(a); err != nil || !a.Mark.Recorded() || steps != 1 {
					t.Fatalf(k.name+": the retry = %v, recorded %v, %d steps", err, a.Mark.Recorded(), steps)
				}
				if got := k.events(); len(got) != 2 || got[0].ObjectID != "high" || got[1].ObjectID != "low" {
					t.Fatalf(k.name+": events = %+v, want one for each object", got)
				}
				// Another request, and another action, are other events.
				b := a
				b.RequestID = "r2"
				c := a
				c.Action = "tests.other"
				if err := errors.Join(write(b), write(c)); err != nil || len(k.events()) != 6 {
					t.Errorf(k.name+": two more writes = %v, %d events, want 6", err, len(k.events()))
				}
			}
		})
	}
}

// Only what the same request stored since it began is left out, and only when
// the write says that it may be a retry.
func TestAnEventIsLeftOutOnlyForARetry(t *testing.T) {
	s := newAuditStore(t)
	began, a := time.Now(), testAudit()
	want := 0
	for name, c := range map[string]struct {
		a      Audit
		stored bool
	}{
		"no retry":                      {a, true},
		"a request that began later":    {a.RetriedSince(began.Add(time.Hour)), true},
		"the retry":                     {a.RetriedSince(began), false},
		"a retry without a request id":  {Audit{ActorKind: AuditActorSession, Action: a.Action}.RetriedSince(began), true},
		"a retry by another request id": {Audit{ActorKind: AuditActorSession, Action: a.Action, RequestID: "r9"}.RetriedSince(began), true},
	} {
		if want == 0 { // what the retry finds
			if err := s.SetDefaultPriorityClass(a, "high"); err != nil {
				t.Fatal(err)
			}
			want++
		}
		if err := s.auditedTx(t.Context(), c.a, txOn(s.db), func(_ *gorm.DB, rec *auditTx) error { return rec.ok(PriorityClassAuditObject("high")) }); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if c.stored {
			want++
		}
		if got := len(wantOneChain(t, s, want)); got != want {
			t.Errorf("%s: %d events, want %d", name, got, want)
		}
	}
	// An event without an object is found as well.
	obj := AuditObject{}
	for range 2 {
		if err := s.auditedTx(t.Context(), a.RetriedSince(began), txOn(s.db), func(_ *gorm.DB, rec *auditTx) error { return rec.ok(obj) }); err != nil {
			t.Fatal(err)
		}
	}
	wantOneChain(t, s, want+1)
}

// The look for an earlier attempt reads one object's events since the request
// began, not the tenant's.
func TestTheRetryLookupUsesTheObjectIndex(t *testing.T) {
	s := newAuditStore(t)
	appendAudit(t, s, auditEventsAcross(20, 2)...)
	for name, obj := range map[string]AuditObject{"an object": PriorityClassAuditObject("high"), "no object": {}} {
		sent := auditStatements(t, s.DB(), func() {
			if err := s.auditedTx(t.Context(), testAudit().RetriedSince(time.Now()), txOn(s.db), func(_ *gorm.DB, rec *auditTx) error { return rec.ok(obj) }); err != nil {
				t.Fatal(err)
			}
		})
		if len(sent) != 2 { // the lookup and the head
			t.Fatalf("%s: %d reads, want 2", name, len(sent))
		}
		plan, want := queryPlan(t, s.DB(), sent[0].sql, sent[0].vars), " USING INDEX idx_audit_events_tenant_object_at (tenant_id=? AND object_kind=? AND object_id=? AND at>?)"
		if !strings.Contains(plan, want) {
			t.Errorf("%s: plan %s, want%s", name, plan, want)
		}
	}
}
