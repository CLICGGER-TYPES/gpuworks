package api

import (
	"encoding/json"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/auth"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// The console manifest's actions are what the caller is offered, so a
// platform token's are cut to its scope: for every action of the
// vocabulary the token is offered it exactly when its scope reaches what
// the action does (tokenAllows on its declared effect, actionEffectTable);
// a login session and a write token are offered all of them. The actions
// whose routes do not show that they write are not offered to a read or a
// recoverable token (named here by hand, GWKS-1021).
func TestConsoleManifestActionsStayWithinTheTokensScope(t *testing.T) {
	rig := newTokenRig(t)
	manifestActions := func(bearer string) []string {
		t.Helper()
		rec := rig.do(bearer, http.MethodGet, "/api/v1/console/manifest", "")
		var body struct {
			Actions []string `json:"actions"`
		}
		if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &body) != nil {
			t.Fatalf("manifest = %d %s", rec.Code, rec.Body)
		}
		return body.Actions
	}
	all := auth.AllActions()
	if session := manifestActions(rig.session); len(session) != len(all) {
		t.Fatalf("an administrator's session is offered %d of %d actions: %v", len(session), len(all), session)
	}
	for _, scope := range []string{store.PlatformTokenRead, store.PlatformTokenRecoverable, store.PlatformTokenWrite} {
		token := &store.PlatformToken{Scope: scope}
		got := manifestActions(rig.mint(scope))
		offered := 0
		for _, a := range all {
			reaches := tokenAllows(token, actionEffect(a))
			if slices.Contains(got, a.Name()) != reaches {
				t.Errorf("%s token: %s offered=%t, but its scope reaches the action's %s=%t", scope, a, !reaches, actionEffect(a), reaches)
			}
			if reaches {
				offered++
			}
		}
		if (scope == store.PlatformTokenWrite) != (offered == len(all)) {
			t.Errorf("%s token is offered %d of %d actions", scope, offered, len(all))
		}
		if scope == store.PlatformTokenWrite {
			continue
		}
		for _, name := range []string{"playground.use", "nodes.terminal", "batches.submit", "apikeys.manage_all",
			"tenants.manage", "held_actions.decide", "held_actions.collect", "held_actions.cancel"} {
			if slices.Contains(got, name) {
				t.Errorf("%s token is offered %s, which writes beyond what its routes show", scope, name)
			}
		}
	}
}

// offerExtension's every route answers, for each action the extension's
// routes take, whether the caller is offered it (auth.ClaimsFrom, then
// OffersExtension): what an extension's DTO action fields project.
type offerExtension struct{ routes []RouteSpec }

func (offerExtension) Name() string { return "acme" }
func (o offerExtension) Routes(m Mounter) {
	for _, spec := range o.routes {
		m.Handle(spec, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			claims, _ := auth.ClaimsFrom(r.Context())
			offers := map[string]bool{}
			for _, s := range o.routes {
				offers[s.Action] = claims.OffersExtension("acme", s.Action)
			}
			writeJSON(w, http.StatusOK, offers)
		}))
	}
}

// An extension's handler is offered an action of its namespace only when
// the request's token may make every route of that action: the projection
// and the token rule agree route by route. Every non-GET extension route is
// irreversible to the token rule (routeEffect: no extension route is
// listed), so a read or recoverable token is offered the extension's reads
// only, a write token and a login session everything.
func TestExtensionOffersAgreeWithTheTokenRuleRouteByRoute(t *testing.T) {
	routes := []RouteSpec{
		{Method: http.MethodGet, Pattern: "/x/acme/things", Action: "acme.read", Community: true},
		{Method: http.MethodPut, Pattern: "/x/acme/things", Action: "acme.set", Community: true},
		{Method: http.MethodGet, Pattern: "/x/acme/settings", Action: "acme.settings", Access: AccessAdmin, Community: true},
		{Method: http.MethodPost, Pattern: "/x/acme/settings", Action: "acme.settings_set", Access: AccessAdmin, Community: true},
		{Method: http.MethodDelete, Pattern: "/x/acme/things/{id}", Action: "acme.delete", Access: AccessAdmin, Community: true},
		// One action on a read and a write route: offered only where the
		// write is.
		{Method: http.MethodGet, Pattern: "/x/acme/mixed", Action: "acme.mixed", Community: true},
		{Method: http.MethodPatch, Pattern: "/x/acme/mixed", Action: "acme.mixed", Community: true},
		// Routes that need a login session refuse every token, so their
		// actions are offered to the session only.
		{Method: http.MethodPost, Pattern: "/x/acme/keys", Action: "acme.keys_set", Access: AccessAdminSession, Community: true},
		{Method: http.MethodGet, Pattern: "/x/acme/keys", Action: "acme.keys_read", Access: AccessAdminSession, Community: true},
	}
	rig := newTokenRig(t, func(d *Deps) {
		d.Extensions = ExtensionDeps{Extensions: []Extension{offerExtension{routes: routes}}}
	})
	callers := map[string]string{"session": rig.session}
	for _, scope := range []string{store.PlatformTokenRead, store.PlatformTokenRecoverable, store.PlatformTokenWrite} {
		callers[scope] = rig.mint(scope)
	}
	for caller, bearer := range callers {
		rec := rig.do(bearer, http.MethodGet, "/api/v1/x/acme/things", "")
		var offers map[string]bool
		if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &offers) != nil {
			t.Fatalf("%s: GET things = %d %s", caller, rec.Code, rec.Body)
		}
		// What the token rule does with each route of each action.
		passes := map[string]bool{}
		for _, spec := range routes {
			path := strings.Replace("/api/v1"+spec.Pattern, "{id}", "7", 1)
			rec := rig.do(bearer, spec.Method, path, "")
			refused := rec.Code == http.StatusForbidden && strings.Contains(rec.Body.String(), `"code":"PLATFORM_TOKEN_`)
			if ok, seen := passes[spec.Action]; !seen || ok {
				passes[spec.Action] = !refused
			}
		}
		for act, pass := range passes {
			if offers[act] != pass {
				t.Errorf("%s: %s offered=%t, but the token rule passes every route of it=%t", caller, act, offers[act], pass)
			}
		}
		wantWrites := caller == "session" || caller == store.PlatformTokenWrite
		if !offers["acme.read"] || offers["acme.set"] != wantWrites || offers["acme.mixed"] != wantWrites {
			t.Errorf("%s: offers %v, want reads and writes=%t", caller, offers, wantWrites)
		}
		if session := caller == "session"; offers["acme.keys_set"] != session || offers["acme.keys_read"] != session {
			t.Errorf("%s: offers %v, want the session-only actions=%t", caller, offers, session)
		}
	}
}

// Every core action a token is offered is one the token rule lets through
// on each of the action's routes, for each scope: Offers never shows a
// button whose request the token would be refused.
func TestCoreOffersNeverExceedTheTokenRule(t *testing.T) {
	for _, scope := range []string{store.PlatformTokenRead, store.PlatformTokenRecoverable, store.PlatformTokenWrite} {
		token := &store.PlatformToken{Scope: scope}
		claims := auth.Claims{Role: auth.RoleAdmin, Reach: newTokenReach(token, nil)}
		for key, act := range coreRouteActions {
			method, pattern, _ := strings.Cut(key, " ")
			if method == "*" || !claims.Offers(act) {
				continue
			}
			if e := routeEffect(method, pattern, nil); !tokenAllows(token, e) {
				t.Errorf("%s token is offered %s, but %s is %s", scope, act.Name(), key, e)
			}
		}
	}
}

// An extension action no mounted route takes (a dynamic plugin's, or a
// misspelled name) is irreversible to the reach, as an unlisted route is to
// the token rule: a read or recoverable token is never offered it, a write
// token and a login session are - even when the map knows the extension's
// other actions as reads.
func TestAnExtensionActionNoRouteTakesIsNotOfferedToANarrowToken(t *testing.T) {
	known := &extensionRules{actions: map[extensionActionKey]extensionRule{{"acme", "acme.read"}: {scoped: true, effect: effectRead}}}
	for _, tc := range []struct {
		caller string
		reach  auth.ActionReach
		want   bool
	}{
		{"read token", newTokenReach(&store.PlatformToken{Scope: store.PlatformTokenRead}, known), false},
		{"recoverable token", newTokenReach(&store.PlatformToken{Scope: store.PlatformTokenRecoverable}, known), false},
		{"write token", newTokenReach(&store.PlatformToken{Scope: store.PlatformTokenWrite}, known), true},
		{"session", nil, true},
	} {
		claims := auth.Claims{Role: auth.RoleAdmin, Reach: tc.reach}
		if got := claims.OffersExtension("acme", "acme.unmounted"); got != tc.want {
			t.Errorf("%s: an action no route takes offered=%t, want %t", tc.caller, got, tc.want)
		}
		if !claims.OffersExtension("acme", "acme.read") {
			t.Errorf("%s: a mounted read is not offered", tc.caller)
		}
	}
}

// refusalExtension's every route answers, for each action the extension's
// routes take, why the caller's credential does not reach it
// (auth.ClaimsFrom, then ExtensionReachRefusal): what an extension's DTO
// refusal fields project. JSON null is no refusal.
type refusalExtension struct{ routes []RouteSpec }

type wireRefusal struct {
	Code   string         `json:"code"`
	Params map[string]any `json:"params"`
}

func (refusalExtension) Name() string { return "acme" }
func (o refusalExtension) Routes(m Mounter) {
	for _, spec := range o.routes {
		m.Handle(spec, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			claims, _ := auth.ClaimsFrom(r.Context())
			refusals := map[string]*wireRefusal{}
			for _, s := range append([]RouteSpec{{Action: "acme.unmounted"}}, o.routes...) {
				refusals[s.Action] = nil
				if refusal := claims.ExtensionReachRefusal("acme", s.Action); refusal != nil {
					refusals[s.Action] = &wireRefusal{Code: refusal.Code(), Params: refusal.Params()}
				}
			}
			writeJSON(w, http.StatusOK, refusals)
		}))
	}
}

// The refusal an extension's handler reads for an action is the server's
// own answer on the action's routes, for every caller: none exactly when
// every route of the action lets the credential through (and the action is
// offered), and otherwise the code and parameters of the 403 written on the
// action's write route - or, when that route passes, on the route that
// refuses. A route that needs a login session refuses every token,
// PLATFORM_TOKEN_NOT_ALLOWED, the write token included; a public route has
// no rule for a credential; an action no route takes is refused like an
// irreversible one.
func TestExtensionReachRefusalIsWhatTheTokenRuleAnswers(t *testing.T) {
	routes := []RouteSpec{
		{Method: http.MethodGet, Pattern: "/x/acme/things", Action: "acme.read", Community: true},
		{Method: http.MethodPut, Pattern: "/x/acme/things", Action: "acme.set", Community: true},
		{Method: http.MethodPost, Pattern: "/x/acme/settings", Action: "acme.settings_set", Access: AccessAdmin, Community: true},
		{Method: http.MethodDelete, Pattern: "/x/acme/things/{id}", Action: "acme.delete", Access: AccessAdmin, Community: true},
		// One action on a read and a write route: refused as its write is.
		{Method: http.MethodGet, Pattern: "/x/acme/mixed", Action: "acme.mixed", Community: true},
		{Method: http.MethodPatch, Pattern: "/x/acme/mixed", Action: "acme.mixed", Community: true},
		// Routes that need a login session, a write and a read.
		{Method: http.MethodPost, Pattern: "/x/acme/keys", Action: "acme.keys_set", Access: AccessAdminSession, Community: true},
		{Method: http.MethodGet, Pattern: "/x/acme/keys", Action: "acme.keys_read", Access: AccessAdminSession, Community: true},
		// One action whose write needs a session and whose read does not:
		// refused as its write is.
		{Method: http.MethodGet, Pattern: "/x/acme/seal", Action: "acme.seal", Community: true},
		{Method: http.MethodPost, Pattern: "/x/acme/seal", Action: "acme.seal", Access: AccessAdminSession, Community: true},
		// One action whose read needs a session and whose write does not:
		// a narrow token is refused as its write is, a write token as its
		// read is.
		{Method: http.MethodGet, Pattern: "/x/acme/vault", Action: "acme.vault", Access: AccessAdminSession, Community: true},
		{Method: http.MethodPost, Pattern: "/x/acme/vault", Action: "acme.vault", Access: AccessAdmin, Community: true},
		// A public write: no credential is read, so none is refused.
		{Method: http.MethodPost, Pattern: "/x/acme/hook", Action: "acme.hook", Access: AccessPublic, Community: true},
	}
	rig := newTokenRig(t, func(d *Deps) {
		d.Extensions = ExtensionDeps{Extensions: []Extension{refusalExtension{routes: routes}}}
	})
	callers := map[string]string{"session": rig.session}
	for _, scope := range []string{store.PlatformTokenRead, store.PlatformTokenRecoverable, store.PlatformTokenWrite} {
		callers[scope] = rig.mint(scope)
	}
	scopeRule := map[string]*wireRefusal{
		"session":                      nil,
		store.PlatformTokenWrite:       nil,
		store.PlatformTokenRead:        {Code: ErrorPlatformTokenReadOnly, Params: map[string]any{"scope": "read"}},
		store.PlatformTokenRecoverable: {Code: ErrorPlatformTokenRecoverableOnly, Params: map[string]any{"scope": "recoverable", "effect": "irreversible"}},
	}
	sessionRule := map[string]*wireRefusal{"session": nil}
	for _, scope := range []string{store.PlatformTokenRead, store.PlatformTokenRecoverable, store.PlatformTokenWrite} {
		sessionRule[scope] = &wireRefusal{Code: ErrorPlatformTokenNotAllowed, Params: map[string]any{"scope": scope}}
	}
	for caller, bearer := range callers {
		rec := rig.do(bearer, http.MethodGet, "/api/v1/x/acme/things", "")
		var told map[string]*wireRefusal
		if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &told) != nil {
			t.Fatalf("%s: GET things = %d %s", caller, rec.Code, rec.Body)
		}
		// What each route of each action answers: the refusal of the
		// action's write route, of another route when the write passes,
		// none when they all pass.
		ruled := map[string]*wireRefusal{}
		writeRefused := map[string]bool{}
		for _, spec := range routes {
			path := strings.Replace("/api/v1"+spec.Pattern, "{id}", "7", 1)
			rec := rig.do(bearer, spec.Method, path, "")
			if _, seen := ruled[spec.Action]; !seen {
				ruled[spec.Action] = nil
			}
			if rec.Code == http.StatusForbidden && strings.Contains(rec.Body.String(), `"code":"PLATFORM_TOKEN_`) {
				refusal := &wireRefusal{}
				if err := json.Unmarshal(rec.Body.Bytes(), refusal); err != nil {
					t.Fatalf("%s: %s %s = %s: %v", caller, spec.Method, path, rec.Body, err)
				}
				if write := spec.Method != http.MethodGet; write || !writeRefused[spec.Action] {
					ruled[spec.Action] = refusal
					writeRefused[spec.Action] = writeRefused[spec.Action] || write
				}
			}
		}
		for act, rule := range ruled {
			if !reflect.DeepEqual(told[act], rule) {
				t.Errorf("%s: %s: the handler is told %+v, but its routes answer %+v", caller, act, told[act], rule)
			}
		}
		for _, act := range []string{"acme.read", "acme.hook"} {
			if told[act] != nil {
				t.Errorf("%s: %s is refused %+v, want no refusal", caller, act, told[act])
			}
		}
		for _, act := range []string{"acme.set", "acme.settings_set", "acme.delete", "acme.mixed", "acme.unmounted"} {
			if !reflect.DeepEqual(told[act], scopeRule[caller]) {
				t.Errorf("%s: %s refusal = %+v, want %+v", caller, act, told[act], scopeRule[caller])
			}
		}
		for _, act := range []string{"acme.keys_set", "acme.keys_read", "acme.seal"} {
			if !reflect.DeepEqual(told[act], sessionRule[caller]) {
				t.Errorf("%s: %s refusal = %+v, want %+v", caller, act, told[act], sessionRule[caller])
			}
		}
		wantVault := scopeRule[caller]
		if caller == store.PlatformTokenWrite {
			wantVault = sessionRule[caller]
		}
		if !reflect.DeepEqual(told["acme.vault"], wantVault) {
			t.Errorf("%s: acme.vault refusal = %+v, want %+v", caller, told["acme.vault"], wantVault)
		}
	}
}

// What a module reads from a refusal in process is what the wire carries:
// the parameters are plain strings, not the server's own types.
func TestReachRefusalParamsArePlainStrings(t *testing.T) {
	rules := &extensionRules{actions: map[extensionActionKey]extensionRule{}}
	rules.note("acme", RouteSpec{Method: http.MethodPost, Pattern: "/x/acme/things", Action: "acme.set"})
	rules.note("acme", RouteSpec{Method: http.MethodPost, Pattern: "/x/acme/keys", Action: "acme.keys_set", Access: AccessAdminSession})
	for _, c := range []struct{ scope, action, code string }{
		{store.PlatformTokenRead, "acme.set", ErrorPlatformTokenReadOnly},
		{store.PlatformTokenRecoverable, "acme.set", ErrorPlatformTokenRecoverableOnly},
		{store.PlatformTokenWrite, "acme.keys_set", ErrorPlatformTokenNotAllowed},
	} {
		refusal := newTokenReach(&store.PlatformToken{Scope: c.scope}, rules).ExtensionRefusal("acme", c.action)
		if refusal == nil || refusal.Code() != c.code {
			t.Fatalf("%s token, %s: refusal = %v, want %s", c.scope, c.action, refusal, c.code)
		}
		if scope, ok := refusal.Params()["scope"].(string); !ok || scope != c.scope {
			t.Errorf("%s: params[scope] = %#v, want the string %q", c.code, refusal.Params()["scope"], c.scope)
		}
		effect, has := refusal.Params()["effect"]
		if has != (c.code == ErrorPlatformTokenRecoverableOnly) {
			t.Errorf("%s: params = %v", c.code, refusal.Params())
		}
		if s, ok := effect.(string); has && (!ok || s != "irreversible") {
			t.Errorf("%s: params[effect] = %#v, want the string \"irreversible\"", c.code, effect)
		}
	}
}

// Whether a token is offered an extension's action is asked for every
// action field of every row of a list, so the answer allocates nothing,
// taken or refused, for a scope or for a session.
func TestTakesExtensionAllocatesNothing(t *testing.T) {
	rules := &extensionRules{actions: map[extensionActionKey]extensionRule{}}
	rules.note("acme", RouteSpec{Method: http.MethodGet, Pattern: "/x/acme/things", Action: "acme.read"})
	rules.note("acme", RouteSpec{Method: http.MethodPost, Pattern: "/x/acme/things", Action: "acme.set"})
	rules.note("acme", RouteSpec{Method: http.MethodPost, Pattern: "/x/acme/keys", Action: "acme.keys_set", Access: AccessAdminSession})
	claims := auth.Claims{Role: auth.RoleAdmin, Reach: newTokenReach(&store.PlatformToken{Scope: store.PlatformTokenRead}, rules)}
	var read, set, keys, unmounted bool
	if n := testing.AllocsPerRun(200, func() {
		read = claims.OffersExtension("acme", "acme.read")
		set = claims.OffersExtension("acme", "acme.set")
		keys = claims.OffersExtension("acme", "acme.keys_set")
		unmounted = claims.OffersExtension("acme", "acme.unmounted")
	}); n != 0 {
		t.Errorf("OffersExtension allocates %v times per four answers, want none", n)
	}
	if !read || set || keys || unmounted {
		t.Fatalf("a read token is offered read=%t set=%t keys_set=%t unmounted=%t, want the read only", read, set, keys, unmounted)
	}
}
