package auditlogtest

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/auditlog"
)

var errBroken = errors.New("the database is unreachable")

func memoryHarness(m *Memory, st auditlog.Storage) Harness {
	return Harness{Storage: st, Break: func(op Op) func() {
		m.Fail(op, errBroken)
		return func() { m.Fail(op, nil) }
	}, BreakAppendAfter: func(n int) func() {
		m.FailAppendAfter(n, errBroken)
		return func() { m.FailAppendAfter(0, nil) }
	}, Block: m.Block}
}

func TestMemoryKeepsTheContract(t *testing.T) {
	Run(t, func(testing.TB) Harness {
		m := &Memory{}
		return memoryHarness(m, m)
	})
}

// faulty is Memory with one operation replaced by a wrong one.
type faulty struct {
	*Memory
	append func(m *Memory, ctx context.Context, events []auditlog.Event) error
	query  func(m *Memory, ctx context.Context, q auditlog.Query) (auditlog.Page, error)
	prune  func(m *Memory, ctx context.Context, before, now int64, max int) (auditlog.Pruned, error)
}

func (f faulty) Append(ctx context.Context, events []auditlog.Event) error {
	if f.append != nil {
		return f.append(f.Memory, ctx, events)
	}
	return f.Memory.Append(ctx, events)
}

func (f faulty) Query(ctx context.Context, q auditlog.Query) (auditlog.Page, error) {
	if f.query != nil {
		return f.query(f.Memory, ctx, q)
	}
	return f.Memory.Query(ctx, q)
}

func (f faulty) Prune(ctx context.Context, before, now int64, max int) (auditlog.Pruned, error) {
	if f.prune != nil {
		return f.prune(f.Memory, ctx, before, now, max)
	}
	return f.Memory.Prune(ctx, before, now, max)
}

// fault is a storage that breaks one rule, and the case that must notice.
type fault struct {
	fault, breaks string
	st            faulty
}

// verdict records whether a contract case failed, in place of the test's own.
type verdict struct {
	testing.TB
	failed bool
	why    string // the first failure
}

func (v *verdict) fail(why string) {
	if !v.failed {
		v.failed, v.why = true, why
	}
}
func (v *verdict) Errorf(format string, args ...any) { v.fail(fmt.Sprintf(format, args...)) }
func (v *verdict) Error(args ...any)                 { v.fail(fmt.Sprint(args...)) }
func (v *verdict) Fatalf(format string, args ...any) { v.Errorf(format, args...); panic(v) }
func (v *verdict) Fatal(args ...any)                 { v.Error(args...); panic(v) }

// contractCaseFails runs one case and says whether it failed, and why.
func contractCaseFails(t *testing.T, name string, h Harness) (bool, string) {
	t.Helper()
	i := slices.IndexFunc(contract, func(c struct {
		name  string
		check func(t testing.TB, h Harness)
	}) bool {
		return c.name == name
	})
	if i < 0 {
		t.Fatalf("no contract case %q", name)
	}
	v := &verdict{TB: t}
	func() {
		defer func() {
			if r := recover(); r != nil && r != any(v) {
				panic(r)
			}
		}()
		contract[i].check(v, h)
	}()
	return v.failed, v.why
}

// Every case of the suite fails on a storage that breaks its rule. Without
// this a case could pass on any storage.
func TestTheContractCatchesAFaultyStorage(t *testing.T) {
	eachEvent := func(change func(*auditlog.Event)) func(*Memory, context.Context, auditlog.Query) (auditlog.Page, error) {
		return func(m *Memory, ctx context.Context, q auditlog.Query) (auditlog.Page, error) {
			page, err := m.Query(ctx, q)
			for i := range page.Events {
				change(&page.Events[i])
			}
			return page, err
		}
	}
	eachAlone := func(m *Memory, ctx context.Context, events []auditlog.Event) error {
		for _, e := range events {
			if err := m.Append(ctx, []auditlog.Event{e}); err != nil {
				return err
			}
		}
		return nil
	}
	// leaks adds tenant 2's events to a query of tenant 1 that forgets picks.
	leaks := func(forgets func(auditlog.Query) bool) func(*Memory, context.Context, auditlog.Query) (auditlog.Page, error) {
		return func(m *Memory, ctx context.Context, q auditlog.Query) (auditlog.Page, error) {
			page, err := m.Query(ctx, q)
			if tenant, one := q.Scope.TenantID(); err != nil || !one || tenant != 1 || !forgets(q) {
				return page, err
			}
			q.Scope = auditlog.Tenant(2)
			theirs, err := m.Query(ctx, q)
			page.Events = append(page.Events, theirs.Events...)
			return page, err
		}
	}
	// laterPages changes the query of every page after the first.
	laterPages := func(change func(*auditlog.Query)) func(*Memory, context.Context, auditlog.Query) (auditlog.Page, error) {
		return func(m *Memory, ctx context.Context, q auditlog.Query) (auditlog.Page, error) {
			if q.After != "" {
				change(&q)
			}
			return m.Query(ctx, q)
		}
	}
	const paging = "pages neither lose nor repeat an event"
	covered := map[string]bool{}
	faults := []fault{
		{"it forgets the actor on later pages", paging, faulty{query: laterPages(func(q *auditlog.Query) { q.ActorUserID = 0 })}},
		{"it forgets the action on later pages", paging, faulty{query: laterPages(func(q *auditlog.Query) { q.Action = "" })}},
		{"it forgets the object kind on later pages", paging, faulty{query: laterPages(func(q *auditlog.Query) {
			if q.ObjectID == "" {
				q.ObjectKind = ""
			}
		})}},
		{"it forgets the object id on later pages", paging, faulty{query: laterPages(func(q *auditlog.Query) { q.ObjectID = "" })}},
		{"it forgets the result on later pages", paging, faulty{query: laterPages(func(q *auditlog.Query) { q.Result = "" })}},
		{"it forgets the address on later pages", paging, faulty{query: laterPages(func(q *auditlog.Query) { q.ClientAddr = "" })}},
		{"it forgets the credential on later pages", paging, faulty{query: laterPages(func(q *auditlog.Query) { q.CredentialRef = "" })}},
		{"it forgets the start of the range on later pages", paging, faulty{query: laterPages(func(q *auditlog.Query) { q.From = 0 })}},
		{"it forgets the end of the range on later pages", paging, faulty{query: laterPages(func(q *auditlog.Query) { q.To = 0 })}},
		{"it forgets the tenant on later pages", paging, faulty{query: laterPages(func(q *auditlog.Query) { q.Scope = auditlog.AllTenants() })}},
		{"it gives the largest page without a limit", "a page without a limit holds the default number of events", faulty{
			query: func(m *Memory, ctx context.Context, q auditlog.Query) (auditlog.Page, error) {
				if q.Limit == 0 {
					q.Limit = auditlog.MaxLimit
				}
				return m.Query(ctx, q)
			},
		}},
		{"it removes the expired events of tenant 1 only", "prune removes every expired event and no other", faulty{
			prune: func(m *Memory, ctx context.Context, before, now int64, max int) (auditlog.Pruned, error) {
				var others []memoryRow
				m.rows = slices.DeleteFunc(m.rows, func(r memoryRow) bool {
					if r.event.TenantID != 1 {
						others = append(others, r)
					}
					return r.event.TenantID != 1
				})
				pruned, err := m.Prune(ctx, before, now, max)
				m.rows = append(m.rows, others...)
				return pruned, err
			},
		}},
		{"it loses the code", "an event comes back as it was stored", faulty{
			query: eachEvent(func(e *auditlog.Event) { e.Code = "" }),
		}},
		{"it loses the retention days", "an event comes back as it was stored", faulty{
			query: eachEvent(func(e *auditlog.Event) { e.RetentionDaysBefore = nil }),
		}},
		{"it stores text as it comes", "text is cleaned before it is stored", faulty{
			query: eachEvent(func(e *auditlog.Event) { e.ObjectName = "a\nb\xffc" }),
		}},
		{"it stores the events before a bad one", "a batch is stored whole or not at all", faulty{
			append: eachAlone,
		}},
		{"it checks the batch and then stores event by event", "a batch that fails halfway leaves nothing", faulty{
			append: func(m *Memory, ctx context.Context, events []auditlog.Event) error {
				batch, err := auditlog.NormalizeBatch(events)
				if err != nil {
					return err
				}
				return eachAlone(m, ctx, batch)
			},
		}},
		{"it forgets the tenant beside the actor", "each filter narrows a query", faulty{
			query: leaks(func(q auditlog.Query) bool { return q.ActorUserID != 0 }),
		}},
		{"it forgets the tenant beside the action", "each filter narrows a query", faulty{
			query: leaks(func(q auditlog.Query) bool { return q.Action != "" }),
		}},
		{"it forgets the tenant beside the result", "each filter narrows a query", faulty{
			query: leaks(func(q auditlog.Query) bool { return q.Result != "" }),
		}},
		{"it forgets the tenant beside the address", "each filter narrows a query", faulty{
			query: leaks(func(q auditlog.Query) bool { return q.ClientAddr != "" }),
		}},
		{"it forgets the tenant beside the credential", "each filter narrows a query", faulty{
			query: leaks(func(q auditlog.Query) bool { return q.CredentialRef != "" }),
		}},
		{"it ignores the result across tenants", "each filter narrows a query", faulty{
			query: func(m *Memory, ctx context.Context, q auditlog.Query) (auditlog.Page, error) {
				if q.Scope.All() {
					q.Result = ""
				}
				return m.Query(ctx, q)
			},
		}},
		{"it forgets the tenant on the pages after the first", "pages neither lose nor repeat an event", faulty{
			query: leaks(func(q auditlog.Query) bool { return q.Result != "" && q.After != "" }),
		}},
		{"it reads every tenant", "a query reads only its tenant", faulty{
			query: func(m *Memory, ctx context.Context, q auditlog.Query) (auditlog.Page, error) {
				if q.Action == "" && q.ObjectKind == "" {
					q.Scope = auditlog.AllTenants()
				}
				return m.Query(ctx, q)
			},
		}},
		{"it ignores the credential", "each filter narrows a query", faulty{
			query: func(m *Memory, ctx context.Context, q auditlog.Query) (auditlog.Page, error) {
				q.CredentialRef = ""
				return m.Query(ctx, q)
			},
		}},
		{"it includes the end of the range", "each filter narrows a query", faulty{
			query: func(m *Memory, ctx context.Context, q auditlog.Query) (auditlog.Page, error) {
				if q.To != 0 {
					q.To++
				}
				return m.Query(ctx, q)
			},
		}},
		{"it reads a missing scope as all tenants", "a query no storage may answer is refused", faulty{
			query: func(m *Memory, ctx context.Context, q auditlog.Query) (auditlog.Page, error) {
				if q.Scope == (auditlog.Scope{}) {
					q.Scope = auditlog.AllTenants()
				}
				return m.Query(ctx, q)
			},
		}},
		{"it continues after the instant, not after the event", "pages neither lose nor repeat an event", faulty{
			query: func(m *Memory, ctx context.Context, q auditlog.Query) (auditlog.Page, error) {
				if after, err := readCursor(q.After, q.Order); err == nil && after != nil {
					if after.seq = 0; q.Order == auditlog.OldestFirst {
						after.seq = m.lastSeq
					}
					q.After = makeCursor(q.Order, *after)
				}
				return m.Query(ctx, q)
			},
		}},
		{"it starts over on a cursor it cannot use", "a cursor holds for one order", faulty{
			query: func(m *Memory, ctx context.Context, q auditlog.Query) (auditlog.Page, error) {
				page, err := m.Query(ctx, q)
				if errors.Is(err, auditlog.ErrCursorInvalid) {
					q.After = ""
					return m.Query(ctx, q)
				}
				return page, err
			},
		}},
		{"it removes the event at the cutoff", "prune removes every expired event and no other", faulty{
			prune: func(m *Memory, ctx context.Context, before, now int64, max int) (auditlog.Pruned, error) {
				return m.Prune(ctx, before+1, now, max)
			},
		}},
		{"it removes every expired event at once", "prune removes every expired event and no other", faulty{
			prune: func(m *Memory, ctx context.Context, before, now int64, max int) (auditlog.Pruned, error) {
				pruned, err := m.Prune(ctx, before, now, len(m.rows)+max)
				pruned.More = pruned.Events > 0
				return pruned, err
			},
		}},
		{"it says it is done after one step", "prune removes every expired event and no other", faulty{
			prune: func(m *Memory, ctx context.Context, before, now int64, max int) (auditlog.Pruned, error) {
				pruned, err := m.Prune(ctx, before, now, max)
				pruned.More = false
				return pruned, err
			},
		}},
		{"it stops at the first event that is not expired", "prune leaves an expired event behind a kept one only in a chain", faulty{
			prune: func(m *Memory, ctx context.Context, before, now int64, max int) (auditlog.Pruned, error) {
				if len(m.rows) > 0 && m.rows[0].event.At >= before {
					return auditlog.Pruned{}, nil
				}
				return m.Prune(ctx, before, now, max)
			},
		}},
		{"it removes every event of the future", "prune keeps a future event nothing expired follows", faulty{
			prune: func(m *Memory, ctx context.Context, before, now int64, max int) (auditlog.Pruned, error) {
				m.rows = slices.DeleteFunc(m.rows, func(r memoryRow) bool {
					return r.event.At > now+auditlog.FutureMargin.Milliseconds()
				})
				return m.Prune(ctx, before, now, max)
			},
		}},
		{"it takes any bounds", "prune refuses bounds that reach into the present", faulty{
			prune: func(m *Memory, ctx context.Context, before, now int64, max int) (auditlog.Pruned, error) {
				return m.Prune(ctx, min(before, now), now, max+1)
			},
		}},
		{"it answers a failed read with an empty page", "a failure is an error and changes nothing", faulty{
			query: func(m *Memory, ctx context.Context, q auditlog.Query) (auditlog.Page, error) {
				page, err := m.Query(ctx, q)
				if errors.Is(err, errBroken) {
					return auditlog.Page{}, nil
				}
				return page, err
			},
		}},
		{"it hides a failed append", "a failure is an error and changes nothing", faulty{
			append: func(m *Memory, ctx context.Context, events []auditlog.Event) error {
				if err := m.Append(ctx, events); !errors.Is(err, errBroken) {
					return err
				}
				return nil
			},
		}},
		{"it does not heed the context", "an ended context is an error and changes nothing", faulty{
			append: func(m *Memory, ctx context.Context, events []auditlog.Event) error {
				return m.Append(context.WithoutCancel(ctx), events)
			},
		}},
		{"it looks at the context only before it waits", "an append that waits ends with its context", faulty{
			append: func(m *Memory, ctx context.Context, events []auditlog.Event) error {
				if err := ctx.Err(); err != nil {
					return err
				}
				return m.Append(context.WithoutCancel(ctx), events)
			},
		}},
	}
	for _, c := range slices.Concat(faults, textFaults(), stateFaults(), pruneFaults()) {
		c.st.Memory = &Memory{}
		failed, why := contractCaseFails(t, c.breaks, memoryHarness(c.st.Memory, c.st))
		if !failed {
			t.Errorf("a storage passes %q although %s", c.breaks, c.fault)
		}
		t.Logf("%s: %.200s", c.fault, why)
		covered[c.breaks] = true
	}
	for _, c := range contract {
		if !covered[c.name] {
			t.Errorf("no faulty storage shows that %q can fail", c.name)
		}
	}
}

func TestMemoryHoldsABlockedAppend(t *testing.T) {
	m := &Memory{}
	e := event("1", time.Now().UnixMilli())
	release := m.Block(OpAppend)
	done := make(chan error, 1)
	go func() { done <- m.Append(t.Context(), []auditlog.Event{e}) }()

	short, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	if err := m.Append(short, []auditlog.Event{e}); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("a blocked append past its deadline = %v, want DeadlineExceeded", err)
	}
	select {
	case err := <-done:
		t.Fatalf("the append returned %v while appends are blocked", err)
	default:
	}
	if got := m.Events(); len(got) != 0 {
		t.Fatalf("a blocked append stored %d events", len(got))
	}
	release()
	release() // a deferred second release is harmless
	if err := <-done; err != nil {
		t.Fatalf("the append after release = %v", err)
	}
	if got := m.Events(); len(got) != 1 {
		t.Fatalf("stored %d events after release, want 1", len(got))
	}
}
