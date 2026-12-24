package auditlogtest

import (
	"context"
	"errors"
	"fmt"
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
	left := unanchored(stored(t, h))
	if removed := 9 - len(left); total != removed {
		t.Errorf("prune reported %d events removed, %d are gone", total, removed)
	}
	// The future event lies between expired ones, so either answer is right.
	left = slices.DeleteFunc(left, func(id string) bool { return id == "future" })
	if want := []string{"at the cutoff", "present", "at the margin"}; !slices.Equal(left, want) {
		t.Fatalf("left after prune: %v, want %v", left, want)
	}
}

// pruneAll prunes until nothing more is reported and returns how many events
// that removed.
func pruneAll(ctx context.Context, h Harness, before, now int64, max int) (int, error) {
	total := 0
	for range 10 {
		pruned, err := h.Storage.Prune(ctx, before, now, max)
		if err != nil {
			return total, fmt.Errorf("prune: %w", err)
		}
		total += pruned.Events
		if !pruned.More {
			return total, nil
		}
	}
	return total, errors.New("prune still reports more after ten calls for a few expired events")
}

// checkPruneIdleTenant has a tenant that did nothing for longer than the
// retention: its newest event goes like every other.
func checkPruneIdleTenant(t testing.TB, h Harness) {
	t.Helper()
	now := time.Now().UnixMilli()
	before := now - 1000
	events := []auditlog.Event{
		event("idle 1", before-3), event("busy", before-2), event("idle 2", before-1), event("present", now),
	}
	events[0].TenantID, events[2].TenantID = 2, 2
	mustAppend(t, h, events...)
	total, err := pruneAll(t.Context(), h, before, now, 2)
	if err != nil {
		t.Fatal(err)
	}
	if left := unanchored(stored(t, h)); total != 3 || !slices.Equal(left, []string{"present"}) {
		t.Fatalf("prune reported %d events removed and left %v, want 3 and only the present one", total, left)
	}
}

// checkPruneEverything has no event that is not expired. Only a chain has a
// reason to keep one, the newest of all.
func checkPruneEverything(t testing.TB, h Harness) {
	t.Helper()
	now := time.Now().UnixMilli()
	before := now - 1000
	events := []auditlog.Event{event("1", before-4), event("2", before-3), event("3", before-2), event("newest", before-1)}
	events[1].TenantID, events[3].TenantID = 2, 2
	mustAppend(t, h, events...)
	total, err := pruneAll(t.Context(), h, before, now, 2)
	if err != nil {
		t.Fatal(err)
	}
	left := unanchored(stored(t, h))
	if total != len(events)-len(left) {
		t.Errorf("prune reported %d events removed, %d are gone", total, len(events)-len(left))
	}
	if len(left) != 0 && !(h.Storage.Capabilities().Chain && slices.Equal(left, []string{"newest"})) {
		t.Fatalf("left after prune: %v, want nothing, or in a chain at most the newest event", left)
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
	want := []string{"at the cutoff", "present"}
	if h.Storage.Capabilities().Chain {
		want = []string{"expired", "at the cutoff", "present"}
	}
	for _, step := range []struct {
		before int64
		want   []string
	}{{before, want}, {before + 1, []string{"present"}}} {
		if _, err := pruneAll(t.Context(), h, step.before, now, 10); err != nil {
			t.Fatal(err)
		}
		if left := unanchored(stored(t, h)); !slices.Equal(left, step.want) {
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
	left := unanchored(stored(t, h))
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
	wantStored(t, h, "1", "2")
}
