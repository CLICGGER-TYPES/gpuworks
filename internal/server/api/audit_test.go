package api

import (
	"net/http"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/auditlog"
	"gpuworks.ai/gpuworks/internal/server/auditlog/auditlogtest"
	"gpuworks.ai/gpuworks/internal/server/auth"
	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/testenv/memdb"
)

// auditedStore is a store whose audit events are in the returned Memory.
func auditedStore(t *testing.T) (*store.Store, *auditlogtest.Memory) {
	t.Helper()
	memory := &auditlogtest.Memory{}
	st, err := store.OpenWith(memdb.DSN(t, ""), bus.New(), store.OpenOptions{Audit: true, AuditStorage: memory})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st, memory
}

// Each priority class route leaves one event that says who asked, by which
// kind of credential, for which action and in which request. That of a refused
// request says so and comes later (TestRefusedWritesAreRecorded).
func TestPriorityClassRoutesRecordWhoAsked(t *testing.T) {
	st, memory := auditedStore(t)
	rig := newTokenRigOn(t, st)
	claims, err := rig.signer.Verify(rig.session)
	if err != nil {
		t.Fatal(err)
	}
	token, _, err := rig.st.InTenant(store.DefaultTenantID).CreatePlatformToken(claims.UserID, "ci", store.PlatformTokenWrite, nil)
	if err != nil {
		t.Fatal(err)
	}
	written := func() (ok []auditlog.Event) {
		for _, e := range memory.Events() {
			if e.Result == auditlog.ResultOK {
				ok = append(ok, e)
			}
		}
		return ok
	}
	requests := map[string]bool{"": true}
	for _, c := range []struct {
		bearer, method, path, body string
		status                     int
		kind, object               string // "" for a refused request
	}{
		{rig.session, http.MethodPost, "", `{"name":"gold","value":30}`, http.StatusCreated, store.AuditActorSession, "gold"},
		{rig.session, http.MethodPost, "", `{"name":"gold","value":30}`, http.StatusConflict, "", ""},
		{token, http.MethodPut, "/gold", `{"display_name":"Gold"}`, http.StatusOK, store.AuditActorPlatformToken, "gold"},
		{rig.session, http.MethodPut, "/high/default", "", http.StatusOK, store.AuditActorSession, "high"},
		{token, http.MethodDelete, "/gold", "", http.StatusNoContent, store.AuditActorPlatformToken, "gold"},
		{rig.session, http.MethodDelete, "/gold", "", http.StatusNotFound, "", ""},
	} {
		had := len(written())
		if rec := rig.do(c.bearer, c.method, "/api/v1/priority-classes"+c.path, c.body); rec.Code != c.status {
			t.Fatalf("%s %s = %d %s, want %d", c.method, c.path, rec.Code, rec.Body, c.status)
		}
		left := written()[had:]
		if c.kind == "" {
			if len(left) != 0 {
				t.Errorf("%s %s was refused, but left %+v", c.method, c.path, left)
			}
			continue
		}
		if len(left) != 1 {
			t.Fatalf("%s %s left %+v, want one event", c.method, c.path, left)
		}
		got := left[0]
		if requests[got.RequestID] {
			t.Errorf("%s %s has the request id %q of another one", c.method, c.path, got.RequestID)
		}
		requests[got.RequestID] = true
		got.At, got.RequestID = 0, ""
		ref := auth.SessionRef(claims.SessionID)
		if c.kind == store.AuditActorPlatformToken {
			ref = tokenPrefix(t, st)
		}
		if want := (auditlog.Event{TenantID: 1, ActorKind: c.kind, ActorUserID: claims.UserID, ActorName: "admin", Action: "priority_classes.manage",
			ObjectKind: "priority_class", ObjectID: c.object, ObjectName: c.object, Result: auditlog.ResultOK,
			ClientAddr: "192.0.2.1", CredentialRef: ref}); got != want {
			t.Errorf("%s %s left %+v, want %+v", c.method, c.path, got, want)
		}
	}
}
