package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"gpuworks.ai/gpuworks/internal/server/aihelper"
	"gpuworks.ai/gpuworks/internal/server/auth"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// inventoryWrites is every non-GET /api/v1 route of the full inventory,
// "METHOD pattern".
func inventoryWrites(t *testing.T) map[string]bool {
	t.Helper()
	out := map[string]bool{}
	for _, line := range strings.Split(strings.TrimSpace(fullRouteInventory), "\n") {
		route, _, _ := strings.Cut(line, " [")
		method, pattern, _ := strings.Cut(route, " ")
		switch method {
		case http.MethodGet, http.MethodHead, http.MethodOptions, http.MethodConnect, http.MethodTrace:
			continue
		}
		if strings.HasPrefix(pattern, "/api/v1/") {
			out[route] = true
		}
	}
	return out
}

// Every write route has an effect, and every entry of the effect, kept and
// preview tables is a real route: a new route cannot reach a token's scope
// or the assistant unclassified, and a renamed one cannot leave a stale
// entry behind (ADR 0133 decision 1).
func TestEveryWriteRouteHasAnEffect(t *testing.T) {
	writes := inventoryWrites(t)
	if len(writes) < 200 {
		t.Fatalf("read %d write routes from the inventory; its format changed", len(writes))
	}
	for route := range writes {
		if _, ok := routeEffects[route]; !ok {
			t.Errorf("%s has no effect; classify it in routeEffects (route_effects.go)", route)
		}
	}
	for route, effect := range routeEffects {
		if !writes[route] {
			t.Errorf("routeEffects lists %s, which is not a route", route)
		}
		if !effect.Valid() {
			t.Errorf("%s: effect %q", route, effect)
		}
	}
	for route, why := range assistantKeptWrites {
		if _, ok := routeEffects[route]; !ok || why == "" {
			t.Errorf("assistantKeptWrites lists %s (%q), which is not a classified route", route, why)
		}
	}
	for route := range previewQueries {
		if _, ok := routeEffects[route]; !ok {
			t.Errorf("previewQueries lists %s, which is not a classified route", route)
		}
	}
}

// A route that needs a login session refuses every platform token; the
// assistant, which runs with the asker's session, must not reach it either,
// so each one is kept for the console.
func TestSessionOnlyWritesAreKeptFromTheAssistant(t *testing.T) {
	data, err := os.ReadFile(routeAnswersGolden)
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		fields := strings.Split(line, "\t")
		route := fields[0]
		if !inventoryWrites(t)[route] {
			continue
		}
		for _, f := range fields {
			if f == "write_token=403 PLATFORM_TOKEN_NOT_ALLOWED" {
				if _, kept := assistantKeptWrites[route]; !kept {
					t.Errorf("%s needs a login session but is not in assistantKeptWrites", route)
				}
			}
		}
	}
}

func TestRouteEffectReadsPreviewQueriesAndFailsClosed(t *testing.T) {
	for _, c := range []struct {
		method, pattern, query string
		want                   aihelper.Effect
	}{
		{"GET", "/api/v1/deployments/{id}", "", effectRead},
		{"GET", "/api/v1/deployments/{id}/draft", "", effectRecoverable},
		{"GET", "/api/v1/diagnostics/bundles/{id}/download", "", effectRecoverable},
		{"GET", "/api/v1/diagnostics/bundles/{id}", "", effectRead},
		{"HEAD", "/api/v1/nodes", "", effectRead},
		{"POST", "/api/v1/evaluate", "", effectRead},
		{"PUT", "/api/v1/deployments/{id}", "", effectRecoverable},
		{"PUT", "/api/v1/deployments/{id}", "dry_run=1", effectRead},
		{"PUT", "/api/v1/deployments/{id}", "dry_run=true", effectRead},
		{"PUT", "/api/v1/deployments/{id}", "dry_run=0", effectRecoverable},
		{"PUT", "/api/v1/deployments/{id}/replicas", "dry_run=1", effectRecoverable},
		{"DELETE", "/api/v1/deployments/{id}", "", effectIrreversible},
		{"POST", "/api/v1/providers/{id}/instances", "", effectIrreversible},
		{"POST", "/api/v1/no-such-route", "", effectIrreversible},
		{"PUT", "/api/v1/ext/{x}", "", effectIrreversible},
	} {
		q, _ := url.ParseQuery(c.query)
		if got := routeEffect(c.method, c.pattern, q); got != c.want {
			t.Errorf("%s %s?%s = %s, want %s", c.method, c.pattern, c.query, got, c.want)
		}
	}
}

func TestTokenScopesAllowByEffect(t *testing.T) {
	scopes := map[string][3]bool{ // read, recoverable, irreversible
		"read":        {true, false, false},
		"recoverable": {true, true, false},
		"write":       {true, true, true},
		"":            {true, false, false}, // an unknown scope is read-only
	}
	for scope, want := range scopes {
		tok := &store.PlatformToken{Scope: scope}
		for i, e := range []aihelper.Effect{effectRead, effectRecoverable, effectIrreversible} {
			if got := tokenAllows(tok, e); got != want[i] {
				t.Errorf("%q token, %s: %v", scope, e, got)
			}
		}
	}
	if !tokenAllows(nil, effectIrreversible) {
		t.Fatal("a login session is bounded by its role, not a scope")
	}
	if actionEffect(auth.ActionDeploymentsDelete) != effectIrreversible || actionEffect(auth.ActionDeploymentsOperate) != effectRecoverable {
		t.Fatalf("action effects: delete %s, operate %s", actionEffect(auth.ActionDeploymentsDelete), actionEffect(auth.ActionDeploymentsOperate))
	}
}

// A token's scope is applied to the route the request matched, with its
// query: an edit preview is a read, the edit itself recoverable.
func TestTokenScopeGatesTheMatchedRoute(t *testing.T) {
	rig := newTokenRig(t)
	t.Cleanup(func() { _ = rig.st.Close() })
	read, recoverable := rig.mint("read"), rig.mint("recoverable")
	for _, c := range []struct {
		token, method, path string
		refused             string // the scope refusal, or "" when the route's own answer comes back
	}{
		{read, "PUT", "/api/v1/deployments/999999?dry_run=1", ""},
		{read, "PUT", "/api/v1/deployments/999999", "PLATFORM_TOKEN_READ_ONLY"},
		{read, "POST", "/api/v1/evaluate", ""},
		{recoverable, "PUT", "/api/v1/deployments/999999", ""},
		{recoverable, "POST", "/api/v1/deployments/999999/stop", ""},
		{recoverable, "DELETE", "/api/v1/deployments/999999", "PLATFORM_TOKEN_RECOVERABLE_ONLY"},
		{recoverable, "POST", "/api/v1/nodes/install", "PLATFORM_TOKEN_RECOVERABLE_ONLY"},
	} {
		rec := rig.do(c.token, c.method, c.path, `{}`)
		body := rec.Body.String()
		switch {
		case c.refused != "" && (rec.Code != http.StatusForbidden || !strings.Contains(body, `"code":"`+c.refused+`"`)):
			t.Errorf("%s %s: %d %s, want %s", c.method, c.path, rec.Code, body, c.refused)
		case c.refused == "" && strings.Contains(body, "PLATFORM_TOKEN_"):
			t.Errorf("%s %s: refused by scope: %d %s", c.method, c.path, rec.Code, body)
		}
	}
	rec := rig.do(recoverable, "DELETE", "/api/v1/deployments/999999", "")
	if strings.TrimSpace(rec.Body.String()) != `{"code":"PLATFORM_TOKEN_RECOVERABLE_ONLY","error":"a recoverable token cannot make irreversible changes","params":{"effect":"irreversible","scope":"recoverable"}}` {
		t.Fatalf("refusal wire = %s", rec.Body)
	}
}

// The assistant's writer classifies what it may change, refuses what is
// kept for the console or unknown, and makes the request as the asker.
func TestAssistantWriterClassifiesAndSendsAsTheAsker(t *testing.T) {
	rig := newTokenRig(t)
	t.Cleanup(func() { _ = rig.st.Close() })
	a := &apiHandlers{mux: rig.h.(*chi.Mux), d: Deps{Store: rig.st}}
	askAs := func(bearer string) aihelper.APIWriter {
		ask := httptest.NewRequest(http.MethodPost, "/api/v1/ai/ask", nil)
		ask.Header.Set("Authorization", "Bearer "+bearer)
		return a.apiReaderFor(ask, store.AuditByAssistant).(aihelper.APIWriter)
	}
	w := askAs(rig.session)
	q, _ := url.ParseQuery("dry_run=1")
	if pattern, effect, err := w.Classify("PUT", "/api/v1/deployments/12", q); err != nil || pattern != "/api/v1/deployments/{id}" || effect != effectRead {
		t.Fatalf("dry run = %s %s %v", pattern, effect, err)
	}
	if _, effect, err := w.Classify("DELETE", "/api/v1/deployments/12", nil); err != nil || effect != effectIrreversible {
		t.Fatalf("delete = %s %v", effect, err)
	}
	for _, c := range [][2]string{{"POST", "/api/v1/apikeys"}, {"POST", "/api/v1/platform-tokens"}, {"POST", "/api/v1/nope"}, {"PATCH", "/api/v1/nodes"}} {
		if _, _, err := w.Classify(c[0], c[1], nil); !errors.Is(err, aihelper.ErrNotChangeable) {
			t.Errorf("%s %s: %v", c[0], c[1], err)
		}
	}
	if _, err := w.Send(context.Background(), "POST", "/api/v1/apikeys", nil, []byte(`{"name":"x"}`)); !errors.Is(err, aihelper.ErrNotChangeable) {
		t.Fatalf("send kept route: %v", err)
	}
	routes := w.WriteRoutes()
	if routes["PUT /api/v1/deployments/{id}/replicas"] != effectRecoverable || routes["DELETE /api/v1/deployments/{id}"] != effectIrreversible {
		t.Fatalf("write routes miss deployment changes")
	}
	if _, kept := routes["POST /api/v1/apikeys"]; kept {
		t.Fatal("write routes list a route kept for the console")
	}
	// The request is the asker's: a preview with a JSON body runs, and a
	// recoverable token's scope still bounds what the assistant sends.
	resp, err := w.Send(context.Background(), "POST", "/api/v1/evaluate", nil, []byte(`{}`))
	if err != nil || resp.Status != http.StatusOK || resp.Shape != "" {
		t.Fatalf("evaluate = %+v %v", resp, err)
	}
	resp, err = askAs(rig.mint("recoverable")).Send(context.Background(), "DELETE", "/api/v1/deployments/999999", nil, nil)
	if err != nil || resp.Status != http.StatusForbidden || !strings.Contains(string(resp.Body), "PLATFORM_TOKEN_RECOVERABLE_ONLY") {
		t.Fatalf("recoverable token delete = %+v %v", resp, err)
	}
}

// MCP lists change_api only to a token whose scope reaches a change, marks
// it as not read-only, and the token's scope bounds what it changes.
func TestMCPOffersChangesByTokenScope(t *testing.T) {
	rig := newTokenRig(t)
	t.Cleanup(func() { _ = rig.st.Close() })
	rig.do(rig.session, "PUT", "/api/v1/mcp/settings", `{"enabled":true}`)
	listed := func(token string) map[string]map[string]any {
		out := map[string]map[string]any{}
		list := rig.rpc(token, `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`)
		for _, tool := range list["result"].(map[string]any)["tools"].([]any) {
			tm := tool.(map[string]any)
			out[tm["name"].(string)] = tm["annotations"].(map[string]any)
		}
		return out
	}
	read, recoverable := rig.mint("read"), rig.mint("recoverable")
	if _, ok := listed(read)[aihelper.ChangeToolName]; ok {
		t.Fatal("a read token was offered change_api")
	}
	ann, ok := listed(recoverable)[aihelper.ChangeToolName]
	if !ok || ann["readOnlyHint"] != false || ann["destructiveHint"] != true {
		t.Fatalf("recoverable token change_api = %v %v", ok, ann)
	}
	status := rig.do(read, "GET", "/api/v1/mcp/status", "")
	if strings.Contains(status.Body.String(), aihelper.ChangeToolName) {
		t.Fatalf("read token status lists change_api: %s", status.Body)
	}
	call := func(token, args string) (string, bool) {
		out := rig.rpc(token, `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"change_api","arguments":`+args+`}}`)
		res := out["result"].(map[string]any)
		text := res["content"].([]any)[0].(map[string]any)["text"].(string)
		isErr, _ := res["isError"].(bool)
		return text, isErr
	}
	if text, isErr := call(recoverable, `{"method":"DELETE","path":"/api/v1/deployments/999999","reason":"cleanup"}`); !isErr || !strings.Contains(text, "PLATFORM_TOKEN_RECOVERABLE_ONLY") {
		t.Fatalf("recoverable token delete through MCP = %v %s", isErr, text)
	}
	if text, isErr := call(recoverable, `{"method":"POST","path":"/api/v1/deployments/999999/stop","reason":"stop it"}`); !isErr || !strings.Contains(text, "HTTP 404") {
		t.Fatalf("recoverable stop reaches the route = %v %s", isErr, text)
	}
	if out := rig.rpc(read, `{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"change_api","arguments":{}}}`); out["error"] == nil {
		raw, _ := json.Marshal(out)
		t.Fatalf("read token called change_api: %s", raw)
	}
}

// A path the router would match as one route but a request would serve as
// another - a fragment hides the rest of the path from the request, not from
// the match - is refused before it is classified, read or sent.
func TestAssistantRefusesPathsThatAreNotPlain(t *testing.T) {
	for path, want := range map[string]bool{
		"/api/v1/deployments/5/wake-waiting":     true,
		"/api/v1/deployments/5#/wake-waiting":    false,
		"/api/v1/images/import#/nodes/u/inspect": false,
		"/api/v1/deployments/5%2Fstop":           false,
		"/api/v1/deployments/../nodes/x":         false,
		"/api/v1/deployments/./5":                false,
		"/api/v1/deployments/5?dry_run=1":        false,
		`/api/v1/deployments\5`:                  false,
		"api/v1/deployments/5":                   false,
	} {
		if got := cleanAPIPath(path); got != want {
			t.Errorf("cleanAPIPath(%q) = %v, want %v", path, got, want)
		}
	}
	rig := newTokenRig(t)
	t.Cleanup(func() { _ = rig.st.Close() })
	a := &apiHandlers{mux: rig.h.(*chi.Mux), d: Deps{Store: rig.st}}
	ask := httptest.NewRequest(http.MethodPost, "/api/v1/ai/ask", nil)
	ask.Header.Set("Authorization", "Bearer "+rig.session)
	reader := a.apiReaderFor(ask, store.AuditByAssistant)
	w := reader.(aihelper.APIWriter)
	if _, _, err := w.Classify(http.MethodDelete, "/api/v1/deployments/5#/wake-waiting", nil); !errors.Is(err, aihelper.ErrNotChangeable) {
		t.Fatalf("classify with a fragment: %v", err)
	}
	if _, err := w.Send(context.Background(), http.MethodPost, "/api/v1/images/import#/nodes/u/inspect", nil, []byte(`{}`)); !errors.Is(err, aihelper.ErrNotChangeable) {
		t.Fatalf("send with a fragment: %v", err)
	}
	if _, _, err := reader.Get(context.Background(), "/api/v1/nodes#/x", nil); err == nil {
		t.Fatal("a read with a fragment was served")
	}
}

// Writes that mint a join credential or decide where the platform's traffic
// and images go are irreversible and kept from the assistant.
func TestCredentialAndTrafficWritesAreIrreversibleAndKept(t *testing.T) {
	for _, route := range []string{
		"POST /api/v1/nodes", "POST /api/v1/kube/clusters", "POST /api/v1/slurm/clusters",
		"POST /api/v1/pull/proxies", "PUT /api/v1/pull/proxies/{id}", "PUT /api/v1/pull/proxies/order", "DELETE /api/v1/pull/proxies/{id}",
		"POST /api/v1/pull/source-rules", "PUT /api/v1/pull/source-rules/{id}", "PUT /api/v1/pull/source-rules/order", "DELETE /api/v1/pull/source-rules/{id}",
	} {
		if routeEffects[route] != effectIrreversible {
			t.Errorf("%s = %s, want irreversible", route, routeEffects[route])
		}
		if _, kept := assistantKeptWrites[route]; !kept {
			t.Errorf("%s is not kept from the assistant", route)
		}
	}
}
