package api

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/aihelper"
	"gpuworks.ai/gpuworks/internal/server/auditlog"
	"gpuworks.ai/gpuworks/internal/server/auth"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// The value of a request names the caller's own tenant, the default tenant for
// claims without one, and the credential by its reference.
func TestTheAuditValueNamesTheCaller(t *testing.T) {
	a := &apiHandlers{}
	for name, c := range map[string]struct {
		id   identity
		want auditlog.Event
	}{
		"a session of another tenant": {
			identity{claims: auth.Claims{UserID: 7, Username: "ann", TenantID: 2, SessionID: strings.Repeat("ab", 32)}},
			auditlog.Event{TenantID: 2, ActorKind: store.AuditActorSession, ActorUserID: 7, ActorName: "ann", CredentialRef: auth.SessionRef(strings.Repeat("ab", 32))},
		},
		"claims without a tenant": {
			identity{claims: auth.Claims{UserID: 1, Username: "admin"}},
			auditlog.Event{TenantID: uint(store.DefaultTenantID), ActorKind: store.AuditActorSession, ActorUserID: 1, ActorName: "admin"},
		},
		"a platform token of another tenant": {
			identity{claims: auth.Claims{UserID: 7, Username: "ann", TenantID: 2}, token: &store.PlatformToken{Prefix: "prefix-1"}},
			auditlog.Event{TenantID: 2, ActorKind: store.AuditActorPlatformToken, ActorUserID: 7, ActorName: "ann", CredentialRef: "prefix-1"},
		},
	} {
		r := httptest.NewRequest(http.MethodPost, "/", nil)
		r.RemoteAddr = "203.0.113.5:4000"
		r.Header.Set("X-Forwarded-For", "198.51.100.1") // no proxy is trusted
		c.want.ClientAddr = "203.0.113.5"
		by := a.audit(r.WithContext(context.WithValue(r.Context(), identityKey{}, c.id)))
		got := auditlog.Event{TenantID: uint(by.Tenant), ActorKind: by.ActorKind, ActorUserID: by.ActorUserID, ActorName: by.ActorName,
			OnBehalfOf: by.OnBehalfOf, Action: by.Action, RequestID: by.RequestID,
			ClientAddr: by.ClientAddr, PeerAddr: by.PeerAddr, CredentialRef: by.CredentialRef}
		if got != c.want {
			t.Errorf("%s: %+v, want %+v", name, got, c.want)
		}
	}
}

// changingAI is an assistant that sends one change while it answers.
type changingAI struct {
	*fakeAI
	resp aihelper.APIResponse
	err  error
}

func (c *changingAI) Ask(ctx context.Context, req aihelper.AskRequest) (aihelper.Result, error) {
	c.resp, c.err = req.API.(aihelper.APIWriter).Send(ctx, http.MethodDelete, "/api/v1/priority-classes/gold", nil, nil)
	return aihelper.Result{Answer: "done"}, nil
}

// What the assistant or an MCP client changes for a user is one event that
// names the agent beside the user, and has the id and the addresses of the
// request the user or client sent. No header of that request sets the agent.
func TestAgentWritesNameTheAgentAndTheOuterRequest(t *testing.T) {
	st, memory := auditedStore(t)
	proxies, invalid := auth.NewProxyTrust("192.0.2.10", nil)
	if len(invalid) != 0 {
		t.Fatal(invalid)
	}
	ai := &changingAI{fakeAI: &fakeAI{available: true}}
	rig := newTokenRigOn(t, st, func(d *Deps) { d.AI = ai })
	rig.h = Router(rig.deps, auth.SessionPolicy{Proxies: proxies})
	if rec := rig.do(rig.session, http.MethodPut, "/api/v1/mcp/settings", `{"enabled":true}`); rec.Code != http.StatusOK {
		t.Fatalf("turn MCP on = %d %s", rec.Code, rec.Body)
	}
	token := rig.mint("write")
	claims, err := rig.signer.Verify(rig.session)
	if err != nil {
		t.Fatal(err)
	}
	send := func(id, bearer, method, path, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.RemoteAddr = "192.0.2.10:4000"
		for k, v := range map[string]string{
			"Authorization": "Bearer " + bearer, "X-Forwarded-For": "198.51.100.9", "X-Request-ID": id,
			"On-Behalf-Of": "forged", "X-On-Behalf-Of": "forged",
		} {
			req.Header.Set(k, v)
		}
		rec := httptest.NewRecorder()
		rig.h.ServeHTTP(rec, req)
		return rec
	}
	for i, c := range []struct {
		agent, bearer, kind, ref string
		change                   func(id string) *httptest.ResponseRecorder
	}{
		{"", rig.session, store.AuditActorSession, auth.SessionRef(claims.SessionID), func(id string) *httptest.ResponseRecorder {
			return send(id, rig.session, http.MethodDelete, "/api/v1/priority-classes/gold", "")
		}},
		{"assistant", rig.session, store.AuditActorSession, auth.SessionRef(claims.SessionID), func(id string) *httptest.ResponseRecorder {
			rec := send(id, rig.session, http.MethodPost, "/api/v1/ai/ask", `{"task":"ask","question":"delete gold"}`)
			if ai.err != nil || ai.resp.Status != http.StatusNoContent {
				t.Fatalf("the assistant's change = %+v, %v (ask %d %s)", ai.resp, ai.err, rec.Code, rec.Body)
			}
			return rec
		}},
		{"mcp", token, store.AuditActorPlatformToken, tokenPrefix(t, st), func(id string) *httptest.ResponseRecorder {
			return send(id, token, http.MethodPost, "/api/v1/mcp", `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"change_api","arguments":{"method":"DELETE","path":"/api/v1/priority-classes/gold","reason":"cleanup"}}}`)
		}},
	} {
		if rec := rig.do(rig.session, http.MethodPost, "/api/v1/priority-classes", `{"name":"gold","value":30}`); rec.Code != http.StatusCreated {
			t.Fatalf("create = %d %s", rec.Code, rec.Body)
		}
		had, id := len(memory.Events()), fmt.Sprintf("outer-%d", i)
		if rec := c.change(id); rec.Code/100 != 2 {
			t.Fatalf("%q: %d %s", c.agent, rec.Code, rec.Body)
		}
		left := memory.Events()[had:]
		if len(left) != 1 {
			t.Fatalf("%q left %+v, want one event", c.agent, left)
		}
		got := left[0]
		got.At = 0
		if want := (auditlog.Event{TenantID: 1, ActorKind: c.kind, ActorUserID: claims.UserID, ActorName: "admin", OnBehalfOf: c.agent,
			Action: "priority_classes.manage", ObjectKind: "priority_class", ObjectID: "gold", ObjectName: "gold", Result: auditlog.ResultOK,
			RequestID: id, ClientAddr: "198.51.100.9", PeerAddr: "192.0.2.10", CredentialRef: c.ref}); got != want {
			t.Errorf("%q left %+v\nwant %+v", c.agent, got, want)
		}
	}
}

// tokenPrefix is the prefix of the one platform token.
func tokenPrefix(t *testing.T, st *store.Store) string {
	t.Helper()
	var row store.PlatformToken
	if err := st.DB().First(&row).Error; err != nil {
		t.Fatal(err)
	}
	return row.Prefix
}
