package auditlog

import (
	"errors"
	"reflect"
	"strings"
	"testing"
)

func validEvent() Event {
	return Event{
		At: 1_790_000_000_000, TenantID: 1, ActorKind: ActorSession, ActorUserID: 7, ActorName: "kim",
		Action: "deployments.delete", ObjectKind: "deployment", ObjectID: "12", ObjectName: "chat", Result: ResultOK,
	}
}

func TestNormalizeCleansAndCutsTextFromOutside(t *testing.T) {
	for _, c := range []struct {
		name, in, want string
	}{
		{"plain text", "chat 模型", "chat 模型"},
		{"invalid UTF-8, each byte", "a\xff\xfeb", "a\uFFFD\uFFFDb"},
		{"control characters", "a\x00b\nc\x7fd\u0085e", "a\uFFFDb\uFFFDc\uFFFDd\uFFFDe"},
		{"exactly the limit", strings.Repeat("a", MaxObjectName), strings.Repeat("a", MaxObjectName)},
		{"one byte over", strings.Repeat("a", MaxObjectName+1), strings.Repeat("a", MaxObjectName)},
		// 255 is 85 characters of three bytes; one letter in front moves
		// the limit into the middle of the last one.
		{"cut at a character", "a" + strings.Repeat("模", 85), "a" + strings.Repeat("模", 84)},
		// Each replacement is three bytes: cleaning comes before the cut.
		{"grown by cleaning", strings.Repeat("\x00", MaxObjectName), strings.Repeat("\uFFFD", 85)},
	} {
		e := validEvent()
		e.ObjectName = c.in
		if err := e.Normalize(); err != nil {
			t.Errorf("%s: %v", c.name, err)
		} else if e.ObjectName != c.want {
			t.Errorf("%s: %q, want %q", c.name, e.ObjectName, c.want)
		}
	}
}

func TestNormalizeCutsEachFieldAtItsLimit(t *testing.T) {
	long := strings.Repeat("x", 1000)
	e := validEvent()
	e.ActorName, e.OnBehalfOf, e.ObjectID, e.ObjectName = long, long, long, long
	e.RequestID, e.ClientAddr, e.PeerAddr, e.CredentialRef = long, long, long, long
	if err := e.Normalize(); err != nil {
		t.Fatal(err)
	}
	got := []int{
		len(e.ActorName), len(e.OnBehalfOf), len(e.ObjectID), len(e.ObjectName),
		len(e.RequestID), len(e.ClientAddr), len(e.PeerAddr), len(e.CredentialRef),
	}
	if want := []int{255, 64, 128, 255, 128, 64, 64, 64}; !reflect.DeepEqual(got, want) {
		t.Fatalf("lengths = %v, want %v", got, want)
	}
}

func TestNormalizeRefusesWhatTheCodeGotWrong(t *testing.T) {
	days := 30
	for name, change := range map[string]func(*Event){
		"no time":                          func(e *Event) { e.At = 0 },
		"no tenant":                        func(e *Event) { e.TenantID = 0 },
		"no actor kind":                    func(e *Event) { e.ActorKind = "" },
		"an unknown actor kind":            func(e *Event) { e.ActorKind = "robot" },
		"a user id on a system actor":      func(e *Event) { e.ActorKind = ActorSystem },
		"no action":                        func(e *Event) { e.Action = "" },
		"an action without a verb":         func(e *Event) { e.Action = "deployments" },
		"an action in capitals":            func(e *Event) { e.Action = "Deployments.delete" },
		"an action with a control byte":    func(e *Event) { e.Action = "deployments.delete\n" },
		"an action too long":               func(e *Event) { e.Action = "a." + strings.Repeat("b", MaxAction-1) },
		"an object kind with a space":      func(e *Event) { e.ObjectKind = "a node" },
		"an object kind too long":          func(e *Event) { e.ObjectKind = strings.Repeat("a", MaxObjectKind+1) },
		"no result":                        func(e *Event) { e.Result = "" },
		"an unknown result":                func(e *Event) { e.Result = "maybe" },
		"a code on ok":                     func(e *Event) { e.Code = "NOT_FOUND" },
		"refused without a code":           func(e *Event) { e.Result = ResultRefused },
		"failed with a sentence as code":   func(e *Event) { e.Result, e.Code = ResultFailed, "not found" },
		"a code too long":                  func(e *Event) { e.Result, e.Code = ResultFailed, strings.Repeat("A", MaxCode+1) },
		"retention days on another action": func(e *Event) { e.RetentionDaysAfter = &days },
		"retention days on a failed change": func(e *Event) {
			e.Action, e.Result, e.Code, e.RetentionDaysBefore = ActionRetentionSet, ResultFailed, "INTERNAL_ERROR", &days
		},
	} {
		e := validEvent()
		change(&e)
		e.ObjectName = "a\x00"
		before := e
		if err := e.Normalize(); !errors.Is(err, ErrInvalidEvent) {
			t.Errorf("an event with %s = %v, want ErrInvalidEvent", name, err)
		}
		if !reflect.DeepEqual(e, before) {
			t.Errorf("an event with %s was refused and changed", name)
		}
	}
}

func TestNormalizeAcceptsEveryClosedValueAtItsLimit(t *testing.T) {
	days := 30
	for name, change := range map[string]func(*Event){
		"platform token":   func(e *Event) { e.ActorKind = ActorPlatformToken },
		"API key":          func(e *Event) { e.ActorKind = ActorAPIKey },
		"system":           func(e *Event) { e.ActorKind, e.ActorUserID = ActorSystem, 0 },
		"extension":        func(e *Event) { e.ActorKind, e.ActorUserID = ActorExtension, 0 },
		"enrollment token": func(e *Event) { e.ActorKind, e.ActorUserID = ActorEnrollmentToken, 0 },
		"cluster member":   func(e *Event) { e.ActorKind, e.ActorUserID = ActorClusterMember, 0 },
		"no object":        func(e *Event) { e.ObjectKind, e.ObjectID, e.ObjectName = "", "", "" },
		"extension names":  func(e *Event) { e.Action, e.ObjectKind = "quota.items.set", "quota.item" },
		"longest action":   func(e *Event) { e.Action = "a." + strings.Repeat("b", MaxAction-2) },
		"longest kind":     func(e *Event) { e.ObjectKind = strings.Repeat("a", MaxObjectKind) },
		"refused":          func(e *Event) { e.Result, e.Code = ResultRefused, "HTTP_409" },
		"longest code":     func(e *Event) { e.Result, e.Code = ResultFailed, strings.Repeat("A", MaxCode) },
		"retention changed": func(e *Event) {
			e.Action, e.RetentionDaysBefore, e.RetentionDaysAfter = ActionRetentionSet, &days, &days
		},
	} {
		e := validEvent()
		change(&e)
		if err := e.Normalize(); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestScopeSaysWhoseEvents(t *testing.T) {
	if id, one := Tenant(3).TenantID(); id != 3 || !one || Tenant(3).All() {
		t.Errorf("Tenant(3) = %d, %v, all %v", id, one, Tenant(3).All())
	}
	if _, one := AllTenants().TenantID(); one || !AllTenants().All() {
		t.Error("AllTenants is limited to one tenant")
	}
	for _, s := range []Scope{{}, Tenant(0)} {
		if _, one := s.TenantID(); one || s.All() {
			t.Errorf("%+v names somebody's events", s)
		}
	}
}

func TestValidateFillsInTheLimit(t *testing.T) {
	for limit, want := range map[int]int{0: DefaultLimit, 1: 1, MaxLimit: MaxLimit} {
		q := Query{Scope: Tenant(1), Limit: limit}
		if err := q.Validate(); err != nil || q.Limit != want {
			t.Errorf("limit %d becomes %d, %v; want %d", limit, q.Limit, err, want)
		}
	}
	q := Query{Scope: Tenant(1), Limit: -1}
	if err := q.Validate(); !errors.Is(err, ErrInvalidQuery) {
		t.Errorf("limit -1 = %v, want ErrInvalidQuery", err)
	}
}
