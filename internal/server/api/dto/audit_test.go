package dto

import (
	"encoding/json"
	"reflect"
	"testing"
	"time"
)

func TestAuditEventWireJSON(t *testing.T) {
	at := time.Date(2026, 12, 24, 8, 0, 0, 123_000_000, time.UTC)
	before, after := 180, 0
	full := AuditEvent{
		At: &at, ActorKind: "session", ActorUserID: 7, ActorName: "admin", OnBehalfOf: "assistant",
		Action: "deployments.delete", ObjectKind: "deployment", ObjectID: "12", ObjectName: "chat",
		Result: "refused", Code: "ACTION_NOT_ALLOWED", RetentionDaysBefore: &before, RetentionDaysAfter: &after,
		RequestID: "r-1", ClientAddr: "192.0.2.7", CredentialRef: "s:77",
	}
	const fields = `"at":"2026-12-24T08:00:00.123Z","actor_kind":"session","actor_user_id":7,"actor_name":"admin","on_behalf_of":"assistant",` +
		`"action":"deployments.delete","object_kind":"deployment","object_id":"12","object_name":"chat","result":"refused","code":"ACTION_NOT_ALLOWED",` +
		`"retention_days_before":180,"retention_days_after":0,"request_id":"r-1","client_addr":"192.0.2.7","credential_ref":"s:77"`
	for _, c := range []struct {
		name string
		v    any
		want string
	}{
		{"a tenant's event", &full, "{" + fields + "}"},
		{"the platform's event", &PlatformAuditEvent{AuditEvent: full, TenantID: 3, PeerAddr: "198.51.100.9"}, "{" + fields + `,"tenant_id":3,"peer_addr":"198.51.100.9"}`},
		{"a tenant's event with nothing optional", &AuditEvent{ActorKind: "system", Action: "a.b", Result: "ok"},
			`{"actor_kind":"system","actor_name":"","action":"a.b","result":"ok"}`},
		{"the platform's event with nothing optional", &PlatformAuditEvent{AuditEvent: AuditEvent{ActorKind: "system", Action: "a.b", Result: "ok"}, TenantID: 1},
			`{"actor_kind":"system","actor_name":"","action":"a.b","result":"ok","tenant_id":1}`},
	} {
		raw, err := json.Marshal(c.v)
		if err != nil || string(raw) != c.want {
			t.Errorf("%s:\n got %s, %v\nwant %s", c.name, raw, err, c.want)
		}
		back := reflect.New(reflect.TypeOf(c.v).Elem()).Interface()
		if err := json.Unmarshal([]byte(c.want), back); err != nil || !reflect.DeepEqual(back, c.v) {
			t.Errorf("%s came back as %+v, %v", c.name, back, err)
		}
	}
}
