package auditlogtest

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/auditlog"
)

// The cases of this file meet a storage whose state is not the one a caller
// last saw: other callers, changes between two pages, a database that waits.

// checkCursorScope gives a query of tenant 1 the cursors of other scopes. In a
// storage that keeps each tenant apart, a cursor may name the place it reads.
func checkCursorScope(t testing.TB, h Harness) {
	t.Helper()
	at := time.Now().UnixMilli()
	var events []auditlog.Event
	for i := range 6 {
		e := event(fmt.Sprint(i), at+int64(i))
		e.TenantID = uint(i%2 + 1)
		events = append(events, e)
	}
	mustAppend(t, h, events...)
	for name, scope := range map[string]auditlog.Scope{"tenant 2": auditlog.Tenant(2), "all tenants": auditlog.AllTenants()} {
		for _, order := range []auditlog.Order{auditlog.NewestFirst, auditlog.OldestFirst} {
			q := auditlog.Query{Scope: scope, Order: order, Limit: 1}
			first, err := h.Storage.Query(t.Context(), q)
			if err != nil || first.Next == "" {
				t.Fatalf("first page of %s = %+v, %v; want a cursor", name, first, err)
			}
			q.Scope, q.After = auditlog.Tenant(1), first.Next
			for n := 0; ; n++ {
				page, err := h.Storage.Query(t.Context(), q)
				if err != nil && !errors.Is(err, auditlog.ErrCursorInvalid) {
					t.Errorf("a cursor of %s in a query of tenant 1 = %v, want ErrCursorInvalid or its events", name, err)
				}
				for _, e := range page.Events {
					if e.TenantID != 1 {
						t.Errorf("a cursor of %s shows tenant 1 an event of tenant %d", name, e.TenantID)
					}
				}
				if page.Next == "" {
					break
				}
				if n == len(events) {
					t.Fatalf("a query with a cursor of %s does not end", name)
				}
				q.After = page.Next
			}
		}
	}
}

// checkChangesBetweenPages appends newer events between the pages of a list,
// and prunes the events already read, the cursor's own among them, between the
// pages of an export. What was there all the time appears once.
func checkChangesBetweenPages(t testing.TB, h Harness) {
	t.Helper()
	now := time.Now().UnixMilli()
	before := now - 1000
	tenanted := func(n int, at int64) auditlog.Event {
		e := event(fmt.Sprint(n), at)
		e.TenantID = uint(2 - n%2)
		return e
	}
	var events []auditlog.Event
	for n := 1; n <= 4; n++ {
		events = append(events, tenanted(n, before-10+int64(n)))
	}
	for n := 5; n <= 8; n++ {
		events = append(events, tenanted(n, now-10+int64(n)))
	}
	mustAppend(t, h, events...)

	// readAcross reads the first page of each scope, lets change happen, and
	// reads on. throughout are the events that are there all the time.
	readAcross := func(order auditlog.Order, change func(), throughout []auditlog.Event) {
		t.Helper()
		scopes := []auditlog.Scope{auditlog.Tenant(1), auditlog.Tenant(2), auditlog.AllTenants()}
		firsts := make([]auditlog.Page, len(scopes))
		for i, scope := range scopes {
			var err error
			firsts[i], err = h.Storage.Query(t.Context(), auditlog.Query{Scope: scope, Order: order, Limit: 2})
			if err != nil || firsts[i].Next == "" {
				t.Fatalf("first page = %+v, %v; want a cursor", firsts[i], err)
			}
		}
		change()
		for i, scope := range scopes {
			rest := readAll(t, h, auditlog.Query{Scope: scope, Order: order, Limit: 2, After: firsts[i].Next})
			var want []string
			for _, e := range throughout {
				if tenant, one := scope.TenantID(); !one || e.TenantID == tenant {
					want = append(want, e.ObjectID)
				}
			}
			if order == auditlog.NewestFirst {
				slices.Reverse(want)
			}
			got := ids(slices.Concat(firsts[i].Events, rest))
			got = slices.DeleteFunc(got, func(id string) bool { return !slices.Contains(want, id) })
			if !slices.Equal(got, want) {
				t.Errorf("order %d, scope %+v: of the events that were there all the time the pages show %v, want %v", order, scope, got, want)
			}
		}
	}
	newer := []auditlog.Event{tenanted(9, now), tenanted(10, now+1)}
	readAcross(auditlog.NewestFirst, func() { mustAppend(t, h, newer...) }, events)
	readAcross(auditlog.OldestFirst, func() {
		if _, err := pruneAll(t.Context(), h, before, now, 100); err != nil {
			t.Fatal(err)
		}
	}, append(events[4:], newer...))
}

func checkEqualEvents(t testing.TB, h Harness) {
	t.Helper()
	e := event("1", time.Now().UnixMilli())
	mustAppend(t, h, e, e)
	wantStored(t, h, "1", "1")
	mustAppend(t, h, e)
	wantStored(t, h, "1", "1", "1")
}

// checkConcurrentUse appends from several goroutines, while another prunes and
// another reads.
func checkConcurrentUse(t testing.TB, h Harness) {
	t.Helper()
	const writers, appends, size = 8, 5, 3
	now := time.Now().UnixMilli()
	before := now - 1000
	mustAppend(t, h, event("expired 1", before-3), event("expired 2", before-2), event("expired 3", before-1))

	errs := make(chan error, writers*appends+2)
	start := make(chan struct{})
	var group sync.WaitGroup
	var want []string
	for w := range writers {
		var batches [][]auditlog.Event
		for a := range appends {
			var batch []auditlog.Event
			for i := range size {
				e := event(fmt.Sprintf("%d-%d-%d", w, a, i), now)
				e.TenantID = uint(i%2 + 1)
				batch = append(batch, e)
				want = append(want, e.ObjectID)
			}
			batches = append(batches, batch)
		}
		group.Go(func() {
			<-start
			for _, batch := range batches {
				if err := h.Storage.Append(t.Context(), batch); err != nil {
					errs <- fmt.Errorf("append: %w", err)
				}
			}
		})
	}
	group.Go(func() {
		<-start
		if _, err := pruneAll(t.Context(), h, before, now, 1); err != nil {
			errs <- err
		}
	})
	group.Go(func() {
		<-start
		for range 20 {
			if _, err := h.Storage.Query(t.Context(), auditlog.Query{Scope: auditlog.AllTenants()}); err != nil {
				errs <- fmt.Errorf("query: %w", err)
				return
			}
		}
	})
	close(start)
	group.Wait()
	close(errs)
	for err := range errs {
		t.Errorf("beside other operations, %v", err)
	}
	got := unanchored(stored(t, h))
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Fatalf("%d events are stored after the appends of %d: %v", len(got), len(want), got)
	}
}

// checkBlocked is the wait an unreachable database causes: a caller that gives
// an append two seconds must get its answer then, and a request that is gone,
// or a prune that is stopped, must not wait for ever.
func checkBlocked(op Op) func(testing.TB, Harness) {
	return func(t testing.TB, h Harness) {
		t.Helper()
		now := time.Now().UnixMilli()
		mustAppend(t, h, event("1", now-1000), event("2", now))
		call := func(ctx context.Context) (err error) {
			switch op {
			case OpAppend:
				err = h.Storage.Append(ctx, []auditlog.Event{event("3", now+1)})
			case OpQuery:
				_, err = h.Storage.Query(ctx, auditlog.Query{Scope: auditlog.Tenant(1)})
			case OpPrune:
				_, err = h.Storage.Prune(ctx, now, now, 10)
			}
			return err
		}
		release := h.Block(op)
		short, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
		defer cancel()
		done := make(chan error, 1)
		go func() { done <- call(short) }()
		select {
		case err := <-done:
			release()
			if err == nil {
				t.Error("a call that could not reach the database returned no error")
			}
		case <-time.After(2 * time.Second):
			t.Error("a call still waits for the database two seconds after its context ended")
			release()
			<-done
		}
		wantStored(t, h, "1", "2")
		// The database was only slow, not broken: the next call goes through.
		if err := call(t.Context()); err != nil {
			t.Fatalf("the next call: %v", err)
		}
		want := map[Op][]string{OpAppend: {"1", "2", "3"}, OpQuery: {"1", "2"}, OpPrune: {"2"}}[op]
		if got := unanchored(stored(t, h)); !slices.Equal(got, want) {
			t.Fatalf("stored events after the next call = %v, want %v", got, want)
		}
	}
}
