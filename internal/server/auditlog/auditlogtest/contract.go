package auditlogtest

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/auditlog"
)

// Harness is one empty storage under test.
type Harness struct {
	Storage auditlog.Storage
	// Break makes every later call of op meet a failing database, until
	// repair is called.
	Break func(op Op) (repair func())
	// BreakAppendAfter lets the database store n more events and makes it
	// fail on the next one, also in the middle of an append, until repair is
	// called.
	BreakAppendAfter func(n int) (repair func())
	// BlockAppend makes every later append wait for the database until
	// release is called.
	BlockAppend func() (release func())
}

// Run holds an implementation to the contract of auditlog.Storage. open
// returns a new, empty storage; each case opens its own.
func Run(t *testing.T, open func(testing.TB) Harness) {
	t.Helper()
	for _, c := range contract {
		t.Run(c.name, func(t *testing.T) { c.check(t, open(t)) })
	}
}

// contract is a table, and its cases take a testing.TB, so that the package's
// own test can show each case failing on a storage that breaks the rule.
var contract = []struct {
	name  string
	check func(t testing.TB, h Harness)
}{
	{"an event comes back as it was stored", checkRoundTrip},
	{"text is cleaned before it is stored", checkCleaning},
	{"a batch is stored whole or not at all", checkBatch},
	{"a batch that fails halfway leaves nothing", checkPartialBatch},
	{"a query reads only its tenant", checkScope},
	{"each filter narrows a query", checkFilters},
	{"a query no storage may answer is refused", checkRefusedQueries},
	{"pages neither lose nor repeat an event", checkPaging},
	{"a cursor holds for one order", checkCursors},
	{"prune removes every expired event and no other", checkPrune},
	{"prune leaves an expired event behind a kept one only in a chain", checkPruneOrder},
	{"prune keeps a future event nothing expired follows", checkPruneFuture},
	{"prune refuses bounds that reach into the present", checkPruneBounds},
	{"a failure is an error and changes nothing", checkFailures},
	{"an ended context is an error and changes nothing", checkEndedContext},
	{"an append that waits ends with its context", checkBlockedAppend},
}

func checkRoundTrip(t testing.TB, h Harness) {
	t.Helper()
	at := time.Now().UnixMilli()
	before, after := 180, 30
	full := auditlog.Event{
		At: at, TenantID: 1, ActorKind: auditlog.ActorSession, ActorUserID: 7, ActorName: "kim", OnBehalfOf: "assistant",
		Action: auditlog.ActionRetentionSet, ObjectKind: "setting", ObjectID: "audit_retention_days", ObjectName: "days",
		Result: auditlog.ResultOK, RetentionDaysBefore: &before, RetentionDaysAfter: &after,
		RequestID: "r1", ClientAddr: "192.0.2.1", PeerAddr: "192.0.2.2", CredentialRef: "s:0123456789ab",
	}
	refused := auditlog.Event{
		At: at + 1, TenantID: 1, ActorKind: auditlog.ActorSystem, ActorName: "seed",
		Action: "users.create", Result: auditlog.ResultRefused, Code: "ACTION_NOT_ALLOWED",
	}
	mustAppend(t, h, full, refused)
	got := readAll(t, h, auditlog.Query{Scope: auditlog.Tenant(1), Order: auditlog.OldestFirst})
	if want := []auditlog.Event{full, refused}; !reflect.DeepEqual(got, want) {
		t.Fatalf("stored events came back changed:\n got %s\nwant %s", show(got), show(want))
	}
}

func checkCleaning(t testing.TB, h Harness) {
	t.Helper()
	e := event("1", time.Now().UnixMilli())
	e.ObjectName = "a\nb\xffc"
	mustAppend(t, h, e)
	got := readAll(t, h, auditlog.Query{Scope: auditlog.Tenant(1)})
	if len(got) != 1 || got[0].ObjectName != "a\uFFFDb\uFFFDc" {
		t.Fatalf("stored %s, want one event with the name cleaned", show(got))
	}
	if e.ObjectName != "a\nb\xffc" {
		t.Fatalf("append changed the caller's event: %q", e.ObjectName)
	}
}

func checkBatch(t testing.TB, h Harness) {
	t.Helper()
	at := time.Now().UnixMilli()
	batch := func(n int) []auditlog.Event {
		events := make([]auditlog.Event, n)
		for i := range events {
			events[i] = event(fmt.Sprint(i), at)
		}
		return events
	}
	unknownResult := batch(3)
	unknownResult[2].Result = "maybe"
	noTenant := batch(3)
	noTenant[2].TenantID = 0
	anchor := batch(3)
	anchor[2].Action = auditlog.ActionTrim
	for name, events := range map[string][]auditlog.Event{
		"no event":                 nil,
		"one event too many":       batch(auditlog.MaxBatch + 1),
		"an unknown result":        unknownResult,
		"an event without tenant":  noTenant,
		"an anchor of the storage": anchor,
	} {
		if err := h.Storage.Append(t.Context(), events); !errors.Is(err, auditlog.ErrInvalidEvent) {
			t.Errorf("append of a batch with %s = %v, want ErrInvalidEvent", name, err)
		}
	}
	wantIDs(t, h, auditlog.Query{Scope: auditlog.AllTenants()})
	mustAppend(t, h, batch(auditlog.MaxBatch)...)
	if got := readAll(t, h, auditlog.Query{Scope: auditlog.AllTenants()}); len(got) != auditlog.MaxBatch {
		t.Fatalf("a full batch stored %d events, want %d", len(got), auditlog.MaxBatch)
	}
}

// checkPartialBatch meets a failure after some events of a valid batch are
// stored, as a connection lost between two statements leaves it.
func checkPartialBatch(t testing.TB, h Harness) {
	t.Helper()
	at := time.Now().UnixMilli()
	mustAppend(t, h, event("before", at))
	events := make([]auditlog.Event, auditlog.MaxBatch)
	for i := range events {
		events[i] = event(fmt.Sprint(i), at)
		events[i].TenantID = uint(i%2 + 1)
	}
	for _, n := range []int{1, 120, auditlog.MaxBatch - 1} {
		repair := h.BreakAppendAfter(n)
		err := h.Storage.Append(t.Context(), events)
		repair()
		if err == nil {
			t.Errorf("an append that failed after %d of its events returned no error", n)
		}
		wantIDs(t, h, auditlog.Query{Scope: auditlog.AllTenants()}, "before")
	}
}

func checkScope(t testing.TB, h Harness) {
	t.Helper()
	at := time.Now().UnixMilli()
	mine, theirs := event("mine", at), event("theirs", at+1)
	theirs.TenantID = 2
	mustAppend(t, h, mine, theirs)
	wantIDs(t, h, auditlog.Query{Scope: auditlog.Tenant(1)}, "mine")
	wantIDs(t, h, auditlog.Query{Scope: auditlog.Tenant(2)}, "theirs")
	wantIDs(t, h, auditlog.Query{Scope: auditlog.Tenant(3)})
	wantIDs(t, h, auditlog.Query{Scope: auditlog.AllTenants()}, "theirs", "mine")
	// checkFilters and checkPaging do the same for the other filters.
	wantIDs(t, h, auditlog.Query{Scope: auditlog.Tenant(1), ObjectKind: "deployment", ObjectID: "theirs"})
}

// checkFilters gives every event a twin of tenant 2 that differs in nothing
// else, so a query that forgets the tenant beside any of its filters shows an
// event twice, and one of all tenants must.
func checkFilters(t testing.TB, h Harness) {
	t.Helper()
	at := time.Now().UnixMilli()
	first, second, third := event("a", at), event("b", at+1000), event("c", at+2000)
	first.ActorUserID, first.ClientAddr, first.CredentialRef = 8, "192.0.2.8", "s:8"
	second.Action = "deployments.create"
	second.Result, second.Code = auditlog.ResultRefused, "ACTION_NOT_ALLOWED"
	third.ObjectKind = "node"
	third.Result, third.Code = auditlog.ResultFailed, "INTERNAL_ERROR"
	twins := []auditlog.Event{first, second, third}
	for i := range twins {
		twins[i].TenantID = 2
	}
	mustAppend(t, h, first, second, third)
	mustAppend(t, h, twins...)
	for _, c := range []struct {
		name string
		q    auditlog.Query
		want []string
	}{
		{"actor", auditlog.Query{ActorUserID: 8}, []string{"a"}},
		{"action", auditlog.Query{Action: "deployments.create"}, []string{"b"}},
		{"object kind", auditlog.Query{ObjectKind: "deployment"}, []string{"b", "a"}},
		{"object", auditlog.Query{ObjectKind: "deployment", ObjectID: "a"}, []string{"a"}},
		{"object of another kind", auditlog.Query{ObjectKind: "node", ObjectID: "a"}, nil},
		{"result ok", auditlog.Query{Result: auditlog.ResultOK}, []string{"a"}},
		{"result refused", auditlog.Query{Result: auditlog.ResultRefused}, []string{"b"}},
		{"result failed", auditlog.Query{Result: auditlog.ResultFailed}, []string{"c"}},
		{"address", auditlog.Query{ClientAddr: "192.0.2.8"}, []string{"a"}},
		{"credential", auditlog.Query{CredentialRef: "s:8"}, []string{"a"}},
		{"from, inclusive", auditlog.Query{From: at + 1000}, []string{"c", "b"}},
		{"to, exclusive", auditlog.Query{To: at + 1000}, []string{"a"}},
		{"range", auditlog.Query{From: at + 1, To: at + 2000}, []string{"b"}},
		{"two filters", auditlog.Query{ObjectKind: "deployment", Result: auditlog.ResultOK}, []string{"a"}},
	} {
		c.q.Scope = auditlog.Tenant(1)
		if got := ids(readAll(t, h, c.q)); !slices.Equal(got, c.want) {
			t.Errorf("filter by %s = %v, want %v", c.name, got, c.want)
		}
		if c.q.Action != "" || c.q.ObjectKind != "" {
			continue // refused across tenants, see checkRefusedQueries
		}
		var both []string
		for _, id := range c.want {
			both = append(both, id, id)
		}
		c.q.Scope = auditlog.AllTenants()
		if got := ids(readAll(t, h, c.q)); !slices.Equal(got, both) {
			t.Errorf("filter by %s across tenants = %v, want %v", c.name, got, both)
		}
	}
}

func checkRefusedQueries(t testing.TB, h Harness) {
	t.Helper()
	mustAppend(t, h, event("1", time.Now().UnixMilli()))
	all, one := auditlog.AllTenants(), auditlog.Tenant(1)
	for _, c := range []struct {
		name string
		q    auditlog.Query
		want error
	}{
		{"without a scope", auditlog.Query{}, auditlog.ErrScopeRequired},
		{"of tenant 0", auditlog.Query{Scope: auditlog.Tenant(0)}, auditlog.ErrScopeRequired},
		{"by action across tenants", auditlog.Query{Scope: all, Action: "deployments.delete"}, auditlog.ErrFilterNeedsTenant},
		{"by object kind across tenants", auditlog.Query{Scope: all, ObjectKind: "deployment"}, auditlog.ErrFilterNeedsTenant},
		{"by object id across tenants", auditlog.Query{Scope: all, ObjectID: "1"}, auditlog.ErrFilterNeedsTenant},
		{"by object id without its kind", auditlog.Query{Scope: one, ObjectID: "1"}, auditlog.ErrInvalidQuery},
		{"by an unknown result", auditlog.Query{Scope: one, Result: "maybe"}, auditlog.ErrInvalidQuery},
		{"of a reversed range", auditlog.Query{Scope: one, From: 2, To: 1}, auditlog.ErrInvalidQuery},
		{"in an unknown order", auditlog.Query{Scope: one, Order: 9}, auditlog.ErrInvalidQuery},
		{"with too large a page", auditlog.Query{Scope: one, Limit: auditlog.MaxLimit + 1}, auditlog.ErrInvalidQuery},
	} {
		if page, err := h.Storage.Query(t.Context(), c.q); !errors.Is(err, c.want) || len(page.Events) != 0 {
			t.Errorf("query %s = %d events, %v; want %v", c.name, len(page.Events), err, c.want)
		}
	}
}

// checkPaging reads the same eight events through every filter that has pages
// of its own in some storage, each event with a twin of tenant 2 beside it.
func checkPaging(t testing.TB, h Harness) {
	t.Helper()
	const credential = "s:8"
	at := time.Now().UnixMilli()
	// Three instants, the middle one longer than a page, appended out of
	// the order of their time.
	var events []auditlog.Event
	for i, offset := range []int64{1, 2, 0, 1, 1, 0, 1, 1} {
		e := event(fmt.Sprint(i), at+offset)
		e.Result, e.Code = auditlog.ResultRefused, "ACTION_NOT_ALLOWED"
		e.ClientAddr, e.CredentialRef = "192.0.2.8", credential
		twin := e
		twin.TenantID = 2
		events = append(events, e, twin)
	}
	mustAppend(t, h, events[:10]...)
	mustAppend(t, h, events[10:]...)

	one, all := auditlog.Tenant(1), auditlog.AllTenants()
	for _, c := range []struct {
		name string
		q    auditlog.Query
	}{
		{"one tenant", auditlog.Query{Scope: one}},
		{"one tenant by actor", auditlog.Query{Scope: one, ActorUserID: 1}},
		{"one tenant by action", auditlog.Query{Scope: one, Action: "deployments.delete"}},
		{"one tenant by object kind", auditlog.Query{Scope: one, ObjectKind: "deployment"}},
		{"one tenant by result", auditlog.Query{Scope: one, Result: auditlog.ResultRefused}},
		{"one tenant by address", auditlog.Query{Scope: one, ClientAddr: "192.0.2.8"}},
		{"one tenant by credential", auditlog.Query{Scope: one, CredentialRef: credential}},
		{"all tenants", auditlog.Query{Scope: all}},
		{"all tenants by actor", auditlog.Query{Scope: all, ActorUserID: 1}},
		{"all tenants by result", auditlog.Query{Scope: all, Result: auditlog.ResultRefused}},
		{"all tenants by address", auditlog.Query{Scope: all, ClientAddr: "192.0.2.8"}},
		{"all tenants by credential", auditlog.Query{Scope: all, CredentialRef: credential}},
	} {
		want, count := []string{"0", "1", "2", "3", "4", "5", "6", "7"}, 4
		if c.q.Scope.All() {
			want, count = append(want, want...), 8
			slices.Sort(want)
		}
		c.q.Limit = 2
		newest := pages(t, h, c.q, count)
		c.q.Order = auditlog.OldestFirst
		oldest := pages(t, h, c.q, count)
		if !slices.IsSortedFunc(oldest, func(a, b auditlog.Event) int { return int(a.At - b.At) }) {
			t.Fatalf("%s: oldest first is not ordered by time: %s", c.name, show(oldest))
		}
		seen := ids(oldest)
		slices.Sort(seen)
		if !slices.Equal(seen, want) {
			t.Fatalf("%s: the pages hold the events %v, want %v", c.name, seen, want)
		}
		slices.Reverse(oldest)
		if !reflect.DeepEqual(newest, oldest) {
			t.Fatalf("%s: newest first = %v, want the reverse of oldest first, %v", c.name, ids(newest), ids(oldest))
		}
	}
}

func checkCursors(t testing.TB, h Harness) {
	t.Helper()
	at := time.Now().UnixMilli()
	mustAppend(t, h, event("1", at), event("2", at+1), event("3", at+2))
	for order, other := range map[auditlog.Order]auditlog.Order{
		auditlog.NewestFirst: auditlog.OldestFirst,
		auditlog.OldestFirst: auditlog.NewestFirst,
	} {
		q := auditlog.Query{Scope: auditlog.Tenant(1), Order: order, Limit: 1}
		first, err := h.Storage.Query(t.Context(), q)
		if err != nil || first.Next == "" {
			t.Fatalf("first page = %+v, %v; want a cursor", first, err)
		}
		q.After = first.Next
		if second, err := h.Storage.Query(t.Context(), q); err != nil || !slices.Equal(ids(second.Events), []string{"2"}) {
			t.Fatalf("second page = %v, %v; want event 2", ids(second.Events), err)
		}
		q.Order = other
		if page, err := h.Storage.Query(t.Context(), q); !errors.Is(err, auditlog.ErrCursorInvalid) {
			t.Errorf("a cursor used in the other order = %v, %v; want ErrCursorInvalid", ids(page.Events), err)
		}
		q.After = "no cursor"
		if page, err := h.Storage.Query(t.Context(), q); !errors.Is(err, auditlog.ErrCursorInvalid) {
			t.Errorf("a cursor no storage made = %v, %v; want ErrCursorInvalid", ids(page.Events), err)
		}
	}
}

func checkFailures(t testing.TB, h Harness) {
	t.Helper()
	now := time.Now().UnixMilli()
	all := auditlog.Query{Scope: auditlog.Tenant(1)}
	mustAppend(t, h, event("1", now-1000), event("2", now))

	repair := h.Break(OpAppend)
	err := h.Storage.Append(t.Context(), []auditlog.Event{event("3", now), event("4", now)})
	repair()
	if err == nil {
		t.Error("a failed append returned no error")
	}
	wantIDs(t, h, all, "2", "1")

	repair = h.Break(OpQuery)
	page, err := h.Storage.Query(t.Context(), all)
	repair()
	if err == nil {
		t.Errorf("a failed query returned a page of %d events and no error", len(page.Events))
	}

	repair = h.Break(OpPrune)
	pruned, err := h.Storage.Prune(t.Context(), now, now, 10)
	repair()
	if err == nil || pruned != (auditlog.Pruned{}) {
		t.Errorf("a failed prune = %+v, %v; want nothing removed and an error", pruned, err)
	}
	wantIDs(t, h, all, "2", "1")
}

func checkEndedContext(t testing.TB, h Harness) {
	t.Helper()
	now := time.Now().UnixMilli()
	mustAppend(t, h, event("1", now-1000), event("2", now))
	ended, cancel := context.WithCancel(t.Context())
	cancel()
	if err := h.Storage.Append(ended, []auditlog.Event{event("3", now)}); err == nil {
		t.Error("append on an ended context returned no error")
	}
	if _, err := h.Storage.Query(ended, auditlog.Query{Scope: auditlog.Tenant(1)}); err == nil {
		t.Error("query on an ended context returned no error")
	}
	if _, err := h.Storage.Prune(ended, now, now, 10); err == nil {
		t.Error("prune on an ended context returned no error")
	}
	wantIDs(t, h, auditlog.Query{Scope: auditlog.Tenant(1)}, "2", "1")
}

// checkBlockedAppend is the wait an unreachable database causes: a caller that
// gives an append two seconds must get its answer then.
func checkBlockedAppend(t testing.TB, h Harness) {
	t.Helper()
	now := time.Now().UnixMilli()
	mustAppend(t, h, event("1", now))
	release := h.BlockAppend()
	short, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- h.Storage.Append(short, []auditlog.Event{event("2", now)}) }()
	var err error
	select {
	case err = <-done:
		release()
		if err == nil {
			t.Error("an append that could not reach the database returned no error")
		}
	case <-time.After(2 * time.Second):
		t.Error("an append still waits for the database two seconds after its context ended")
		release()
		<-done
	}
	wantIDs(t, h, auditlog.Query{Scope: auditlog.Tenant(1)}, "1")
	// The database is only slow, not broken: the next append goes through.
	mustAppend(t, h, event("3", now+1))
	wantIDs(t, h, auditlog.Query{Scope: auditlog.Tenant(1)}, "3", "1")
}

// event is a valid event of tenant 1 that the suite recognizes by its object.
func event(id string, at int64) auditlog.Event {
	return auditlog.Event{
		At: at, TenantID: 1, ActorKind: auditlog.ActorSession, ActorUserID: 1, ActorName: "kim",
		Action: "deployments.delete", ObjectKind: "deployment", ObjectID: id, Result: auditlog.ResultOK,
	}
}

func mustAppend(t testing.TB, h Harness, events ...auditlog.Event) {
	t.Helper()
	if err := h.Storage.Append(t.Context(), events); err != nil {
		t.Fatalf("append %d events: %v", len(events), err)
	}
}

// readAll follows the pages of q to the last.
func readAll(t testing.TB, h Harness, q auditlog.Query) []auditlog.Event {
	t.Helper()
	return pages(t, h, q, 0)
}

// pages is readAll that also requires the number of pages, unless it is 0.
func pages(t testing.TB, h Harness, q auditlog.Query, want int) []auditlog.Event {
	t.Helper()
	var events []auditlog.Event
	for n := 1; ; n++ {
		page, err := h.Storage.Query(t.Context(), q)
		if err != nil {
			t.Fatalf("query page %d: %v", n, err)
		}
		if q.Limit > 0 && len(page.Events) > q.Limit {
			t.Fatalf("page %d holds %d events, the limit is %d", n, len(page.Events), q.Limit)
		}
		events = append(events, page.Events...)
		if page.Next == "" {
			if want > 0 && n != want {
				t.Fatalf("the query ended after %d pages, want %d", n, want)
			}
			return events
		}
		if n == 100 {
			t.Fatal("the query does not end after 100 pages")
		}
		q.After = page.Next
	}
}

func wantIDs(t testing.TB, h Harness, q auditlog.Query, want ...string) {
	t.Helper()
	if got := ids(readAll(t, h, q)); !slices.Equal(got, want) {
		t.Fatalf("stored events = %v, want %v", got, want)
	}
}

func ids(events []auditlog.Event) []string {
	var out []string
	for _, e := range events {
		out = append(out, e.ObjectID)
	}
	return out
}

// unanchored is ids without the anchors a storage with a chain leaves.
func unanchored(events []auditlog.Event) []string {
	return ids(slices.DeleteFunc(events, func(e auditlog.Event) bool { return e.Action == auditlog.ActionTrim }))
}

func show(events []auditlog.Event) string { return fmt.Sprintf("%+v", events) }
