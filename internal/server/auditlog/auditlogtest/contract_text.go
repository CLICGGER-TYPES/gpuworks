package auditlogtest

import (
	"reflect"
	"strings"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/auditlog"
)

// wide is a character of four bytes in UTF-8.
const wide = "\U00020000"

// filled is a text of just limit bytes, as many of them as fit in characters
// of four bytes.
func filled(limit int) string {
	return strings.Repeat(wide, limit/len(wide)) + strings.Repeat("x", limit%len(wide))
}

func checkRoundTrip(t testing.TB, h Harness) {
	t.Helper()
	at := time.Now().UnixMilli()
	before, after, none := 180, 30, 0
	full := auditlog.Event{
		At: at, TenantID: 1, ActorKind: auditlog.ActorSession, ActorUserID: 7, ActorName: "kim", OnBehalfOf: "assistant",
		Action: auditlog.ActionRetentionSet, ObjectKind: "setting", ObjectID: "audit_retention_days", ObjectName: "days",
		Result: auditlog.ResultOK, RetentionDaysBefore: &before, RetentionDaysAfter: &after,
		RequestID: "r1", ClientAddr: "192.0.2.1", PeerAddr: "192.0.2.2", CredentialRef: "s:1",
	}
	refused := auditlog.Event{
		At: at + 1, TenantID: 1, ActorKind: auditlog.ActorSystem, ActorName: "seed",
		Action: "users.create", Result: auditlog.ResultRefused, Code: "ACTION_NOT_ALLOWED",
	}
	// Every text at its limit.
	longest := auditlog.Event{
		At: at + 2, TenantID: 1, ActorKind: auditlog.ActorSession, ActorUserID: 7,
		ActorName: filled(auditlog.MaxActorName), OnBehalfOf: filled(auditlog.MaxOnBehalfOf),
		Action:     "a." + strings.Repeat("b", auditlog.MaxAction-2),
		ObjectKind: strings.Repeat("k", auditlog.MaxObjectKind), ObjectID: filled(auditlog.MaxObjectID),
		ObjectName: filled(auditlog.MaxObjectName),
		Result:     auditlog.ResultFailed, Code: strings.Repeat("C", auditlog.MaxCode),
		RequestID: filled(auditlog.MaxRequestID), ClientAddr: filled(auditlog.MaxAddr), PeerAddr: filled(auditlog.MaxAddr),
		CredentialRef: filled(auditlog.MaxCredentialRef),
	}
	// A number of 0 days is a fact; nil is the absence of one.
	zero := full
	zero.At, zero.RetentionDaysBefore, zero.RetentionDaysAfter = at+3, &none, &none
	// Only what every event has.
	bare := auditlog.Event{
		At: at + 4, TenantID: 1, ActorKind: auditlog.ActorSystem, Action: "users.create", Result: auditlog.ResultOK,
	}
	events := []auditlog.Event{full, refused, longest, zero, bare}
	mustAppend(t, h, events...)
	got := readAll(t, h, auditlog.Query{Scope: auditlog.Tenant(1), Order: auditlog.OldestFirst})
	if len(got) != len(events) {
		t.Fatalf("%d events came back, want %d", len(got), len(events))
	}
	for i, want := range events {
		if !reflect.DeepEqual(got[i], want) {
			t.Errorf("event %d came back changed:\n got %s\nwant %s", i+1, contents(t, got[i:i+1]), contents(t, events[i:i+1]))
		}
	}
}

func checkCleaning(t testing.TB, h Harness) {
	t.Helper()
	at := time.Now().UnixMilli()
	e, long := event("1", at), event("2", at+1)
	e.ObjectName = "a\nb\xffc"
	// The limit lies inside a character, which goes as a whole.
	long.ObjectName = strings.Repeat(wide, 100)
	mustAppend(t, h, e, long)
	got := readAll(t, h, auditlog.Query{Scope: auditlog.Tenant(1), Order: auditlog.OldestFirst})
	if len(got) != 2 || got[0].ObjectName != "a\uFFFDb\uFFFDc" {
		t.Fatalf("stored %s, want two events, the first with its name cleaned", show(got))
	}
	if want := strings.Repeat(wide, auditlog.MaxObjectName/len(wide)); got[1].ObjectName != want {
		t.Errorf("a name of %d bytes was stored as %q, want the %d whole characters within the limit",
			len(long.ObjectName), got[1].ObjectName, auditlog.MaxObjectName/len(wide))
	}
	if e.ObjectName != "a\nb\xffc" {
		t.Fatalf("append changed the caller's event: %q", e.ObjectName)
	}
}

// checkExactFilters stores values that a database takes for equal under some
// collation, or as a pattern. The other filters hold only lower case names and
// numbers.
func checkExactFilters(t testing.TB, h Harness) {
	t.Helper()
	at := time.Now().UnixMilli()
	values := []string{"Ab", "ab", "Ab ", "\u00c4b", "A\u0308b", "A_", "A%"}
	var events []auditlog.Event
	for i, value := range values {
		e := event(value, at+int64(i))
		e.ClientAddr, e.CredentialRef = value, value
		events = append(events, e)
	}
	mustAppend(t, h, events...)
	one, all := auditlog.Tenant(1), auditlog.AllTenants()
	for i, value := range values {
		for name, q := range map[string]auditlog.Query{
			"object id":                 {Scope: one, ObjectKind: "deployment", ObjectID: value},
			"address":                   {Scope: one, ClientAddr: value},
			"credential":                {Scope: one, CredentialRef: value},
			"address across tenants":    {Scope: all, ClientAddr: value},
			"credential across tenants": {Scope: all, CredentialRef: value},
		} {
			if got := readAll(t, h, q); !reflect.DeepEqual(got, events[i:i+1]) {
				t.Errorf("filter by the %s %q = %q, want the one event that has it", name, value, ids(got))
			}
		}
	}
}
