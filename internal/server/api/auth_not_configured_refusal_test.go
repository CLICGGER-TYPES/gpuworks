package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// A server built without its sign-in (no token signer, or no store) refuses
// a sign-in, its second step and a sign-out before any of them reads or
// writes anything: the registered refusals before work (POST
// /api/v1/auth/login, AUTH_NOT_CONFIGURED), (POST /api/v1/auth/login/mfa,
// AUTH_NOT_CONFIGURED) and (POST /api/v1/auth/logout, AUTH_NOT_CONFIGURED),
// answered 503 with the handler's ledger opened and nothing sent inside it
// (ADR 0147 decision 2).
func TestSignInWithoutAuthIsARefusalBeforeWork(t *testing.T) {
	st, _, _ := monitorTestToken(t)
	for _, tc := range []struct {
		name, route, path, body string
		deps                    Deps
	}{
		{"sign-in without a signer", "POST /api/v1/auth/login", "/api/v1/auth/login", `{"username":"admin","password":"gpuworks-test-password-2026"}`, Deps{Store: st}},
		{"sign-out without a store", "POST /api/v1/auth/logout", "/api/v1/auth/logout", "", Deps{}},
		{"second step without a signer", "POST /api/v1/auth/login/mfa", "/api/v1/auth/login/mfa", `{"ticket":"t","method":"totp","code":"123456"}`, Deps{Store: st}},
	} {
		watch := watchLedgers(t)
		req := httptest.NewRequest(http.MethodPost, tc.path, strings.NewReader(tc.body))
		if tc.body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		rec := httptest.NewRecorder()
		Router(tc.deps).ServeHTTP(rec, req)
		want := `{"code":"AUTH_NOT_CONFIGURED","error":"management auth is not configured","retry":false}`
		if rec.Code != http.StatusServiceUnavailable || strings.TrimSpace(rec.Body.String()) != want {
			t.Errorf("%s: %d %s, want 503 %s", tc.name, rec.Code, rec.Body, want)
		}
		if opened, _, _, inside, _ := watch.seen(); opened != 1 || len(inside) != 0 {
			t.Errorf("%s: ledgers opened %d, sent %v before the refusal", tc.name, opened, inside)
		}
		if !refusalsBeforeWork[tc.route]["AUTH_NOT_CONFIGURED"] {
			t.Errorf("(%s, AUTH_NOT_CONFIGURED) is not registered", tc.route)
		}
	}
}
