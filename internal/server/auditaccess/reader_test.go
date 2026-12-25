package auditaccess

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/auditlog"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// change is an event of tenant whose object id tells it apart, n milliseconds
// after testTime.
func change(tenant uint, id string, n int64) auditlog.Event {
	return auditlog.Event{
		At: testTime + n, TenantID: tenant, ActorKind: auditlog.ActorSession, ActorUserID: 1, ActorName: "kim",
		Action: "deployments.update", ObjectKind: "deployment", ObjectID: id, Result: auditlog.ResultOK,
	}
}

func at(n int64) time.Time { return time.UnixMilli(testTime + n) }

// some are the events most tests read: two tenants, and events that share an
// instant, in one tenant and across both.
func some() []auditlog.Event {
	events := []auditlog.Event{
		change(1, "a", 1), change(2, "b", 1), change(1, "c", 2), change(1, "d", 2), change(2, "e", 3), change(1, "f", 4),
	}
	events[2].ActorUserID, events[2].ActorName = 7, "admin"
	events[2].ClientAddr, events[2].PeerAddr, events[2].CredentialRef = "192.0.2.7", "198.51.100.9", "s:77"
	events[3].Action, events[3].ObjectKind = "models.delete", "model"
	events[4].ClientAddr = "192.0.2.7"
	events[5].Result, events[5].Code = auditlog.ResultRefused, "ACTION_NOT_ALLOWED"
	return events
}

func objects(events []dto.AuditEvent) string {
	var ids []string
	for _, e := range events {
		ids = append(ids, e.ObjectID)
	}
	return strings.Join(ids, " ")
}

func platformObjects(events []dto.PlatformAuditEvent) string {
	var ids []string
	for _, e := range events {
		ids = append(ids, fmt.Sprint(e.ObjectID, e.TenantID))
	}
	return strings.Join(ids, " ")
}

// A tenant reads its own events, newest first, whatever it filters by.
func TestATenantReadsItsOwnEvents(t *testing.T) {
	onEachStorage(t, func(t *testing.T, k kept) {
		k.add(some()...)
		r := readerOf(t, k.st, testMaster)
		for _, c := range []struct {
			name   string
			tenant uint
			f      TenantFilter
			want   string
		}{
			{"everything", 1, TenantFilter{}, "f d c a"},
			{"another tenant", 2, TenantFilter{}, "e b"},
			{"a tenant without events", 3, TenantFilter{}, ""},
			{"an actor", 1, TenantFilter{ActorUserID: 7}, "c"},
			{"an action", 1, TenantFilter{Action: "models.delete"}, "d"},
			{"a kind", 1, TenantFilter{ObjectKind: "deployment"}, "f c a"},
			{"an object", 1, TenantFilter{ObjectKind: "deployment", ObjectID: "a"}, "a"},
			{"an object of another tenant", 1, TenantFilter{ObjectKind: "deployment", ObjectID: "b"}, ""},
			{"successes", 1, TenantFilter{Result: auditlog.ResultOK}, "d c a"},
			{"refusals", 1, TenantFilter{Result: auditlog.ResultRefused}, "f"},
			{"from an instant", 1, TenantFilter{From: at(2)}, "f d c"},
			{"before an instant", 1, TenantFilter{To: at(2)}, "a"},
			{"between two", 1, TenantFilter{From: at(2), To: at(4)}, "d c"},
			{"an empty range", 1, TenantFilter{From: at(2), To: at(2)}, ""},
			{"from between two milliseconds", 1, TenantFilter{From: at(1).Add(1)}, "f d c"},
			{"before between two milliseconds", 1, TenantFilter{To: at(1).Add(1)}, "a"},
			{"from before 1970", 1, TenantFilter{From: time.Date(1900, 1, 1, 0, 0, 0, 0, time.UTC)}, "f d c a"},
			{"in another time zone", 1, TenantFilter{From: at(4).In(time.FixedZone("", 8*3600))}, "f"},
		} {
			events, next, err := r.Tenant(t.Context(), c.tenant, c.f, "", 0)
			if err != nil || objects(events) != c.want || next != "" {
				t.Errorf("%s = %q, next %q, %v; want %q on one page", c.name, objects(events), next, err, c.want)
			}
			if events == nil {
				t.Errorf("%s: an empty list is nil, which is no JSON array", c.name)
			}
		}
	})
}

// The platform reads all tenants or one, and also by address and credential.
func TestThePlatformReadsEveryTenant(t *testing.T) {
	onEachStorage(t, func(t *testing.T, k kept) {
		k.add(some()...)
		r := readerOf(t, k.st, testMaster)
		for _, c := range []struct {
			name string
			f    PlatformFilter
			want string
		}{
			{"everything", PlatformFilter{}, "f1 e2 d1 c1 b2 a1"},
			{"one tenant", PlatformFilter{TenantID: 2}, "e2 b2"},
			{"an address", PlatformFilter{ClientAddr: "192.0.2.7"}, "e2 c1"},
			{"an address in a tenant", PlatformFilter{TenantID: 2, ClientAddr: "192.0.2.7"}, "e2"},
			{"a credential", PlatformFilter{CredentialRef: "s:77"}, "c1"},
			{"an actor", PlatformFilter{TenantFilter: TenantFilter{ActorUserID: 7}}, "c1"},
			{"refusals", PlatformFilter{TenantFilter: TenantFilter{Result: auditlog.ResultRefused}}, "f1"},
			{"a range", PlatformFilter{TenantFilter: TenantFilter{From: at(1), To: at(3)}}, "d1 c1 b2 a1"},
			{"an action in a tenant", PlatformFilter{TenantID: 1, TenantFilter: TenantFilter{Action: "models.delete"}}, "d1"},
			{"an object in a tenant", PlatformFilter{TenantID: 1, TenantFilter: TenantFilter{ObjectKind: "model", ObjectID: "d"}}, "d1"},
		} {
			events, next, err := r.Platform(t.Context(), c.f, "", 0)
			if err != nil || platformObjects(events) != c.want || next != "" {
				t.Errorf("%s = %q, next %q, %v; want %q on one page", c.name, platformObjects(events), next, err, c.want)
			}
		}
	})
}

// The pages of a list neither lose nor repeat an event, also where a page ends
// between two events of one instant, and the last one has no cursor.
func TestAuditPagesFollowEachOther(t *testing.T) {
	onEachStorage(t, func(t *testing.T, k kept) {
		k.add(some()...)
		r := readerOf(t, k.st, testMaster)
		for limit := 1; limit <= 5; limit++ {
			var tenant, platform []string
			cursor, pages := "", 0
			for more := true; more; more = cursor != "" {
				events, next, err := r.Tenant(t.Context(), 1, TenantFilter{}, cursor, limit)
				if err != nil || len(events) == 0 || len(events) > limit {
					t.Fatalf("limit %d: a page of %d events, %v", limit, len(events), err)
				}
				tenant, cursor = append(tenant, objects(events)), next
				pages++
			}
			if got := strings.Join(tenant, " "); got != "f d c a" || pages != (4+limit-1)/limit {
				t.Errorf("limit %d: the tenant read %q on %d pages", limit, got, pages)
			}
			for more := true; more; more = cursor != "" {
				events, next, err := r.Platform(t.Context(), PlatformFilter{}, cursor, limit)
				if err != nil {
					t.Fatal(err)
				}
				platform, cursor = append(platform, platformObjects(events)), next
			}
			if got := strings.Join(platform, " "); got != "f1 e2 d1 c1 b2 a1" {
				t.Errorf("limit %d: the platform read %q", limit, got)
			}
		}
	})
}

// wantField requires a refusal of field that a client can show.
func wantField(t *testing.T, what string, err error, field string) {
	t.Helper()
	var product *messages.ProductError
	if !errors.As(err, &product) || product.Code() != messages.ErrorFieldInvalid || product.Params()["field"] != field {
		t.Errorf("%s: %v, want %s of %s", what, err, messages.ErrorFieldInvalid, field)
		return
	}
	if detail, _ := product.Params()["detail"].(string); detail == "" {
		t.Errorf("%s: the refusal has no detail, which its text shows", what)
	}
}

func TestAuditPageSizes(t *testing.T) {
	onEachStorage(t, func(t *testing.T, k kept) {
		var events []auditlog.Event
		for i := range auditlog.MaxLimit + 1 {
			events = append(events, change(1, fmt.Sprint(i), int64(i)))
		}
		k.add(events[:auditlog.MaxBatch]...)
		k.add(events[auditlog.MaxBatch:]...)
		r := readerOf(t, k.st, testMaster)
		for limit, want := range map[int]int{0: 50, 1: 1, 200: 200} {
			got, next, err := r.Tenant(t.Context(), 1, TenantFilter{}, "", limit)
			if err != nil || len(got) != want || next == "" {
				t.Errorf("limit %d: %d events, next %q, %v; want %d and a cursor", limit, len(got), next, err, want)
			}
		}
		for _, limit := range []int{201, -1} {
			_, _, err := r.Tenant(t.Context(), 1, TenantFilter{}, "", limit)
			wantField(t, fmt.Sprint("limit ", limit), err, "limit")
			_, _, err = r.Platform(t.Context(), PlatformFilter{}, "", limit)
			wantField(t, fmt.Sprint("platform limit ", limit), err, "limit")
		}
	})
}

func TestAuditFiltersThatCannotBeAsked(t *testing.T) {
	r := readerOn(t, answers{})
	for _, c := range []struct {
		name, field string
		f           TenantFilter
	}{
		{"from after to", "from", TenantFilter{From: at(2), To: at(1)}},
		{"from after to within a millisecond", "from", TenantFilter{From: at(1).Add(2), To: at(1).Add(1)}},
		{"to before 1970", "to", TenantFilter{To: time.Unix(-1, 0)}},
		{"to at the start of 1970", "to", TenantFilter{To: time.Unix(0, 0)}},
		{"an unknown result", "result", TenantFilter{Result: "success"}},
		{"an object id without its kind", "object_id", TenantFilter{ObjectID: "7"}},
	} {
		_, _, err := r.Tenant(t.Context(), 1, c.f, "", 0)
		wantField(t, c.name, err, c.field)
		_, _, err = r.Platform(t.Context(), PlatformFilter{TenantFilter: c.f}, "", 0)
		wantField(t, c.name+", platform", err, c.field)
	}
	for field, f := range map[string]TenantFilter{
		"action": {Action: "models.delete"}, "object_kind": {ObjectKind: "model", ObjectID: "7"},
	} {
		_, _, err := r.Platform(t.Context(), PlatformFilter{TenantFilter: f}, "", 0)
		wantField(t, field+" across all tenants", err, field)
		if !errors.Is(err, auditlog.ErrFilterNeedsTenant) {
			t.Errorf("%s across all tenants: %v does not wrap ErrFilterNeedsTenant", field, err)
		}
	}
	// Tenant 0 is nobody's: it must never read as all of them.
	if _, _, err := r.Tenant(t.Context(), 0, TenantFilter{}, "", 0); !errors.Is(err, auditlog.ErrScopeRequired) {
		t.Errorf("a read of tenant 0 = %v, want ErrScopeRequired", err)
	}
}

// A tenant's filter has no field for what only the platform may search by.
func TestATenantFilterCannotNameAnAddressOrATenant(t *testing.T) {
	var fields []string
	for f := range reflect.TypeFor[TenantFilter]().Fields() {
		fields = append(fields, f.Name)
	}
	if want := []string{"From", "To", "ActorUserID", "Action", "Result", "ObjectKind", "ObjectID"}; !slices.Equal(fields, want) {
		t.Errorf("TenantFilter has %v, want %v", fields, want)
	}
}

// A tenant sees who acted, from where and with which credential, also when it
// was the platform's administrator; only the platform sees the proxy and the
// tenant.
func TestOnlyThePlatformSeesTheProxy(t *testing.T) {
	onEachStorage(t, func(t *testing.T, k kept) {
		before, after := 180, 90
		full := auditlog.Event{
			At: testTime, TenantID: 1, ActorKind: auditlog.ActorSession, ActorUserID: 7, ActorName: "admin", OnBehalfOf: "mcp",
			Action: auditlog.ActionRetentionSet, ObjectKind: "setting", ObjectID: "audit_retention_days", ObjectName: "days",
			Result: auditlog.ResultOK, RetentionDaysBefore: &before, RetentionDaysAfter: &after,
			RequestID: "r-1", ClientAddr: "192.0.2.7", PeerAddr: "198.51.100.9", CredentialRef: "s:77",
		}
		k.add(full)
		r := readerOf(t, k.st, testMaster)
		when := at(0).UTC()
		want := dto.AuditEvent{
			At: &when, ActorKind: "session", ActorUserID: 7, ActorName: "admin", OnBehalfOf: "mcp",
			Action: "audit.retention_set", ObjectKind: "setting", ObjectID: "audit_retention_days", ObjectName: "days",
			Result: "ok", RetentionDaysBefore: &before, RetentionDaysAfter: &after,
			RequestID: "r-1", ClientAddr: "192.0.2.7", CredentialRef: "s:77",
		}
		own, _, err := r.Tenant(t.Context(), 1, TenantFilter{}, "", 0)
		if err != nil || len(own) != 1 || !reflect.DeepEqual(own[0], want) {
			t.Fatalf("the tenant reads %+v, %v; want %+v", own, err, want)
		}
		if wire, err := json.Marshal(own); err != nil || strings.Contains(string(wire), full.PeerAddr) {
			t.Errorf("the tenant's answer names the proxy: %s, %v", wire, err)
		}
		all, _, err := r.Platform(t.Context(), PlatformFilter{TenantID: 1}, "", 0)
		if wanted := (dto.PlatformAuditEvent{AuditEvent: want, TenantID: 1, PeerAddr: full.PeerAddr}); err != nil || len(all) != 1 || !reflect.DeepEqual(all[0], wanted) {
			t.Fatalf("the platform reads %+v, %v; want %+v", all, err, wanted)
		}
	})
}

// A row whose time was damaged has none, not one in 1970.
func TestAnEventWithoutATimeHasNone(t *testing.T) {
	damaged := change(1, "a", 0)
	damaged.At = 0
	events, _, err := readerOn(t, answers{page: auditlog.Page{Events: []auditlog.Event{damaged}}}).Tenant(t.Context(), 1, TenantFilter{}, "", 0)
	if err != nil || len(events) != 1 || events[0].At != nil {
		t.Errorf("read %+v, %v; want one event without a time", events, err)
	}
}

// wantUnavailable requires a failure that does not tell what failed.
func wantUnavailable(t *testing.T, what string, events int, next string, err error) {
	t.Helper()
	var product *messages.ProductError
	if !errors.As(err, &product) || product.Code() != messages.ErrorServiceUnavailable || events != 0 || next != "" {
		t.Errorf("%s = %d events, next %q, %v; want only %s", what, events, next, err, messages.ErrorServiceUnavailable)
		return
	}
	if product.Unwrap() == nil || strings.Contains(err.Error(), product.Unwrap().Error()) || len(product.Params()) != 0 {
		t.Errorf("%s: %q must keep its cause for the log and out of its text", what, err)
	}
}

// A storage that fails, or does not answer in time, is an error in both reads.
func TestAStorageThatFailsIsNoEmptyPage(t *testing.T) {
	onEachStorage(t, func(t *testing.T, k kept) {
		k.add(some()...)
		r := readerOf(t, k.st, testMaster)
		if r.limit != 5*time.Second {
			t.Errorf("a page may take %v, want 5s", r.limit)
		}
		r.limit = 50 * time.Millisecond
		release := k.block()
		began := time.Now()
		events, next, err := r.Tenant(t.Context(), 1, TenantFilter{}, "", 0)
		wantUnavailable(t, "a slow storage", len(events), next, err)
		if !errors.Is(err, context.DeadlineExceeded) || time.Since(began) > 3*time.Second {
			t.Errorf("a slow storage ended after %v with the cause %v", time.Since(began), errors.Unwrap(err))
		}
		all, next, err := r.Platform(t.Context(), PlatformFilter{}, "", 0)
		wantUnavailable(t, "a slow storage, platform", len(all), next, err)

		// The caller's context ends a read as well.
		r.limit = queryLimit
		ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
		defer cancel()
		events, next, err = r.Tenant(ctx, 1, TenantFilter{}, "", 0)
		wantUnavailable(t, "a caller that left", len(events), next, err)
		release()

		if events, _, err := r.Tenant(t.Context(), 1, TenantFilter{}, "", 0); err != nil || len(events) != 4 {
			t.Fatalf("after the storage came back: %d events, %v", len(events), err)
		}
		k.fail()
		events, next, err = r.Tenant(t.Context(), 1, TenantFilter{}, "", 0)
		wantUnavailable(t, "a broken storage", len(events), next, err)
		all, next, err = r.Platform(t.Context(), PlatformFilter{}, "", 0)
		wantUnavailable(t, "a broken storage, platform", len(all), next, err)
	})
}

// A storage that breaks its contract does not show one tenant the events of
// another, nor whose they are.
func TestAnEventOutsideTheScopeIsAnError(t *testing.T) {
	r := readerOn(t, answers{page: auditlog.Page{Events: []auditlog.Event{change(1, "a", 0), change(2, "b", 0)}}})
	events, next, err := r.Tenant(t.Context(), 1, TenantFilter{}, "", 0)
	wantUnavailable(t, "an event of tenant 2 for tenant 1", len(events), next, err)
	all, next, err := r.Platform(t.Context(), PlatformFilter{TenantID: 1}, "", 0)
	wantUnavailable(t, "an event of tenant 2 in the platform's list of tenant 1", len(all), next, err)
	if events, _, err := r.Platform(t.Context(), PlatformFilter{}, "", 0); err != nil || len(events) != 2 {
		t.Errorf("the platform read %+v of all tenants, %v", events, err)
	}
}

// Without audit events both reads say so, whatever they are asked.
func TestReadsWithoutAuditSaySo(t *testing.T) {
	r := readerOf(t, openStore(t, store.OpenOptions{}), testMaster)
	_, _, tenant := r.Tenant(t.Context(), 1, TenantFilter{}, "", 0)
	_, _, platform := r.Platform(t.Context(), PlatformFilter{}, "no cursor", -1)
	for _, err := range []error{tenant, platform} {
		var product *messages.ProductError
		if !errors.As(err, &product) || product.Code() != messages.ErrorAuditNotEnabled {
			t.Errorf("%v, want %s", err, messages.ErrorAuditNotEnabled)
		}
	}
}
