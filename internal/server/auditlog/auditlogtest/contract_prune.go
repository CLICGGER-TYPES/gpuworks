package auditlogtest

import (
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/auditlog"
)

// checkPrune spreads the events over two tenants: a prune has no scope, and it
// removes the expired events of all of them.
func checkPrune(t testing.TB, h Harness) {
	t.Helper()
	now := time.Now().UnixMilli()
	before := now - 1000
	margin := auditlog.FutureMargin.Milliseconds()
	events := []auditlog.Event{
		event("expired 1", before-3),
		event("expired 2", before-1),
		event("future", now+1000*margin),
		event("expired 3", before-2),
		event("expired 4", before-4),
		event("expired 5", before-1),
		event("at the cutoff", before),
		event("at the margin", now+margin),
		event("present", now),
	}
	for i := range events {
		events[i].TenantID = uint(i%2 + 1)
	}
	mustAppend(t, h, events...)
	all := auditlog.Query{Scope: auditlog.AllTenants(), Order: auditlog.OldestFirst}
	expired := func() (n int) {
		for _, id := range ids(readAll(t, h, all)) {
			if strings.HasPrefix(id, "expired") {
				n++
			}
		}
		return n
	}
	const most = 2
	total, more, waiting := 0, true, expired()
	for calls := 0; more; calls++ {
		if calls == 10 {
			t.Fatal("prune still reports more after ten calls for five expired events")
		}
		pruned, err := h.Storage.Prune(t.Context(), before, now, most)
		if err != nil {
			t.Fatalf("prune: %v", err)
		}
		if calls == 0 && (pruned.Events == 0 || !pruned.More) {
			t.Fatalf("the first call of several = %+v, want some events and more", pruned)
		}
		// Only an event of the future comes on top of the limit.
		left := expired()
		if gone := waiting - left; gone > most {
			t.Errorf("one call removed %d expired events, at most %d were asked for", gone, most)
		}
		total, more, waiting = total+pruned.Events, pruned.More, left
	}
	left := unanchored(readAll(t, h, all))
	if removed := 9 - len(left); total != removed {
		t.Errorf("prune reported %d events removed, %d are gone", total, removed)
	}
	// The future event lies between expired ones, so either answer is right.
	left = slices.DeleteFunc(left, func(id string) bool { return id == "future" })
	if want := []string{"at the cutoff", "present", "at the margin"}; !slices.Equal(left, want) {
		t.Fatalf("left after prune: %v, want %v", left, want)
	}
}

// checkPruneOrder appends an expired event after one that is not, as a clock
// that went back leaves them. A chain can only be cut at its oldest end, so
// there the expired one waits; no other storage has that excuse, and a chain
// has it only until the older event expires too.
func checkPruneOrder(t testing.TB, h Harness) {
	t.Helper()
	now := time.Now().UnixMilli()
	before := now - 1000
	mustAppend(t, h, event("at the cutoff", before), event("expired", before-4), event("present", now))
	all := auditlog.Query{Scope: auditlog.AllTenants(), Order: auditlog.OldestFirst}
	want := []string{"at the cutoff", "present"}
	if h.Storage.Capabilities().Chain {
		want = []string{"expired", "at the cutoff", "present"}
	}
	for _, step := range []struct {
		before int64
		want   []string
	}{{before, want}, {before + 1, []string{"present"}}} {
		for more, calls := true, 0; more; calls++ {
			if calls == 10 {
				t.Fatal("prune still reports more after ten calls for two expired events")
			}
			pruned, err := h.Storage.Prune(t.Context(), step.before, now, 10)
			if err != nil {
				t.Fatalf("prune: %v", err)
			}
			more = pruned.More
		}
		if left := unanchored(readAll(t, h, all)); !slices.Equal(left, step.want) {
			t.Fatalf("left after a prune before %d: %v, want %v", step.before-before, left, step.want)
		}
	}
}

func checkPruneFuture(t testing.TB, h Harness) {
	t.Helper()
	now := time.Now().UnixMilli()
	before := now - 1000
	mustAppend(t, h,
		event("expired", before-1),
		event("future", now+1000*auditlog.FutureMargin.Milliseconds()),
		event("present", now),
	)
	for range 3 {
		if _, err := h.Storage.Prune(t.Context(), before, now, 100); err != nil {
			t.Fatalf("prune: %v", err)
		}
	}
	left := unanchored(readAll(t, h, auditlog.Query{Scope: auditlog.AllTenants(), Order: auditlog.OldestFirst}))
	if want := []string{"present", "future"}; !slices.Equal(left, want) {
		t.Fatalf("left after prune: %v, want %v", left, want)
	}
}

func checkPruneBounds(t testing.TB, h Harness) {
	t.Helper()
	now := time.Now().UnixMilli()
	mustAppend(t, h, event("1", now-1), event("2", now))
	for name, call := range map[string]struct {
		before int64
		max    int
	}{
		"a cutoff after the present": {now + 1, 10},
		"no events at most":          {now, 0},
	} {
		if pruned, err := h.Storage.Prune(t.Context(), call.before, now, call.max); !errors.Is(err, auditlog.ErrInvalidPrune) {
			t.Errorf("prune with %s = %+v, %v; want ErrInvalidPrune", name, pruned, err)
		}
	}
	wantIDs(t, h, auditlog.Query{Scope: auditlog.Tenant(1)}, "2", "1")
}
