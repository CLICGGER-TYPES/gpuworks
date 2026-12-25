package extmodule

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"reflect"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/api"
	"gpuworks.ai/gpuworks/internal/server/app"
	"gpuworks.ai/gpuworks/internal/server/auth"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// reachModule is a module whose list answers, beside its rows, why the
// caller's credential does not reach each of its actions: the refusal
// fields of a DTO, read from the request's claims
// (auth.Claims.ExtensionReachRefusal).
type reachModule struct{}

func (reachModule) Name() string { return "acme_reports" }

func (m reachModule) Init(_ context.Context, h *app.Host) error {
	h.MountAPI(m)
	return nil
}

// reachRefusal is a refusal as a DTO carries it and as a refused request's
// body carries it: the code and its parameters.
type reachRefusal struct {
	Code   string         `json:"code"`
	Params map[string]any `json:"params"`
}

// reachRoutes are the module's routes after its list: a write any
// administrator's credential may make, and a write and a read that need a
// login session.
var reachRoutes = []api.RouteSpec{
	{Method: http.MethodPost, Pattern: "/x/acme_reports/reports", Action: "acme_reports.write", Community: true},
	{Method: http.MethodPost, Pattern: "/x/acme_reports/signing-key", Action: "acme_reports.key_set", Access: api.AccessAdminSession, Community: true},
	{Method: http.MethodGet, Pattern: "/x/acme_reports/signing-key", Action: "acme_reports.key_read", Access: api.AccessAdminSession, Community: true},
}

func (reachModule) Routes(m api.Mounter) {
	m.Handle(api.RouteSpec{Method: http.MethodGet, Pattern: "/x/acme_reports/reports", Action: "acme_reports.read", Community: true},
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			claims, _ := auth.ClaimsFrom(r.Context())
			out := map[string]*reachRefusal{"acme_reports.read": nil}
			for _, spec := range reachRoutes {
				out[spec.Action] = nil
			}
			for action := range out {
				if refusal := claims.ExtensionReachRefusal("acme_reports", action); refusal != nil {
					out[action] = &reachRefusal{Code: refusal.Code(), Params: refusal.Params()}
				}
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(out)
		}))
	for _, spec := range reachRoutes {
		m.Handle(spec, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) }))
	}
}

// A module's handler learns from the request's claims why the caller's
// credential does not reach one of its actions, and the answer is the one
// the server gives that caller on the action's route. For a write any
// credential of enough scope may make: nothing for a login session and a
// write token, PLATFORM_TOKEN_READ_ONLY with the scope for a read token,
// PLATFORM_TOKEN_RECOVERABLE_ONLY with the scope and the effect for a
// recoverable token (a module's write is irreversible to the token rule,
// ADR 0133). For a route that needs a login session, write or read:
// nothing for the session, PLATFORM_TOKEN_NOT_ALLOWED with the scope for
// every token. The module's read is refused to nobody. The wanted answers
// are written out here and then compared, code and parameters, with what
// the real route answers the same caller.
//
//	go test -tags tenantguard -run TestAModuleReadsTheRefusalItsWriteRouteAnswers ./internal/testenv/extmodule/
func TestAModuleReadsTheRefusalItsWriteRouteAnswers(t *testing.T) {
	sv := newGateSite(t, reachModule{}).boot()
	st := sv.a.Store()
	var admin store.User
	if err := st.DB().Where("username = ?", "admin").First(&admin).Error; err != nil {
		t.Fatal(err)
	}
	mint := func(scope string) string {
		t.Helper()
		token, _, err := st.InTenant(store.DefaultTenantID).CreatePlatformToken(admin.ID, "ci-"+scope, scope, nil)
		if err != nil {
			t.Fatal(err)
		}
		return token
	}
	request := func(bearer, method, path string) (int, []byte) {
		t.Helper()
		var body io.Reader
		if method != http.MethodGet {
			body = strings.NewReader("{}")
		}
		req, _ := http.NewRequest(method, sv.url+"/api/v1"+path, body)
		req.Header.Set("Authorization", "Bearer "+bearer)
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		raw, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, raw
	}
	notAllowed := func(scope string) *reachRefusal {
		return &reachRefusal{Code: "PLATFORM_TOKEN_NOT_ALLOWED", Params: map[string]any{"scope": scope}}
	}

	for _, c := range []struct {
		caller, bearer string
		write, session *reachRefusal
	}{
		{"session", sv.admin, nil, nil},
		{"write token", mint(store.PlatformTokenWrite), nil, notAllowed("write")},
		{"read token", mint(store.PlatformTokenRead),
			&reachRefusal{Code: "PLATFORM_TOKEN_READ_ONLY", Params: map[string]any{"scope": "read"}}, notAllowed("read")},
		{"recoverable token", mint(store.PlatformTokenRecoverable),
			&reachRefusal{Code: "PLATFORM_TOKEN_RECOVERABLE_ONLY", Params: map[string]any{"scope": "recoverable", "effect": "irreversible"}}, notAllowed("recoverable")},
	} {
		status, raw := request(c.bearer, http.MethodGet, "/x/acme_reports/reports")
		var told map[string]*reachRefusal
		if status != http.StatusOK || json.Unmarshal(raw, &told) != nil || len(told) != 1+len(reachRoutes) {
			t.Fatalf("%s: GET = %d %s", c.caller, status, raw)
		}
		if told["acme_reports.read"] != nil {
			t.Errorf("%s: the read is refused %+v, want no refusal", c.caller, told["acme_reports.read"])
		}
		want := map[string]*reachRefusal{"acme_reports.write": c.write, "acme_reports.key_set": c.session, "acme_reports.key_read": c.session}
		for _, spec := range reachRoutes {
			if !reflect.DeepEqual(told[spec.Action], want[spec.Action]) {
				t.Errorf("%s: the module is told %+v for %s, want %+v", c.caller, told[spec.Action], spec.Action, want[spec.Action])
			}
			// What the action's route itself answers this caller.
			status, raw := request(c.bearer, spec.Method, spec.Pattern)
			var route *reachRefusal
			switch status {
			case http.StatusNoContent:
			case http.StatusForbidden:
				route = &reachRefusal{}
				if err := json.Unmarshal(raw, route); err != nil {
					t.Fatalf("%s: %s %s = 403 %s: %v", c.caller, spec.Method, spec.Pattern, raw, err)
				}
			default:
				t.Fatalf("%s: %s %s = %d %s", c.caller, spec.Method, spec.Pattern, status, raw)
			}
			if !reflect.DeepEqual(told[spec.Action], route) {
				t.Errorf("%s: the module is told %+v for %s, but %s %s answers %+v (%d %s)", c.caller, told[spec.Action], spec.Action, spec.Method, spec.Pattern, route, status, raw)
			}
		}
	}
}
