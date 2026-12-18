package api

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/auth"
	"gpuworks.ai/gpuworks/internal/server/messages"
)

// A server that lost the key it seals second factors with refuses every
// change or check of a factor before it writes anything: the enrollment
// finished with the password and a code, a factor removed with them, and a
// sign-in's second step, each a registered refusal before work answered 503
// MFA_UNAVAILABLE without Retry-After, with the handler's ledger opened and
// nothing sent inside it (ADR 0147 decision 2). The account keeps its factor
// and the ticket stays open.
//
//	CGO_ENABLED=0 go test -tags tenantguard -run TestSecondFactorsWithoutTheKeyAreRefusalsBeforeWork ./internal/server/api/
func TestSecondFactorsWithoutTheKeyAreRefusalsBeforeWork(t *testing.T) {
	rig := newMFARig(t)
	const passwordOnly = `{"username":"admin","password":"` + testPassword + `"}`
	cookie := mfaSessionCookie(t, rig.login(passwordOnly))
	rec := rig.do(http.MethodPost, "/api/v1/auth/mfa/totp/enrollment", cookie, "")
	var e struct{ Secret, Token string }
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &e) != nil {
		t.Fatalf("enrollment = %d %s", rec.Code, rec.Body)
	}
	jsonBody := func(fields map[string]string) string {
		raw, _ := json.Marshal(fields)
		return string(raw)
	}
	if rec := rig.do(http.MethodPost, "/api/v1/auth/mfa/totp", cookie, jsonBody(map[string]string{
		"token": e.Token, "code": rig.code(t, e.Secret, 0), "current_password": testPassword,
	})); rec.Code != http.StatusOK {
		t.Fatalf("enable = %d %s", rec.Code, rec.Body)
	}
	rig.restart()
	step := rig.login(passwordOnly)
	var next struct{ Ticket string }
	if step.Code != http.StatusOK || json.Unmarshal(step.Body.Bytes(), &next) != nil || next.Ticket == "" {
		t.Fatalf("password sign-in = %d %s", step.Code, step.Body)
	}

	rig.st.SetSecretbox(nil)
	watch := watchLedgers(t)
	for _, tc := range []struct {
		name, route, path, body string
		withSession             bool
		fallback                string
	}{
		{"finish an enrollment", "POST /api/v1/auth/mfa/totp", "/api/v1/auth/mfa/totp",
			jsonBody(map[string]string{"token": e.Token, "code": rig.code(t, e.Secret, 1), "current_password": testPassword}), true,
			"the server cannot seal second factors"},
		{"remove a factor", "POST /api/v1/auth/mfa/{method}/remove", "/api/v1/auth/mfa/totp/remove",
			jsonBody(map[string]string{"code": rig.code(t, e.Secret, 1), "current_password": testPassword}), true,
			"the server cannot seal second factors"},
		{"a sign-in's second step", "POST /api/v1/auth/login/mfa", "/api/v1/auth/login/mfa",
			jsonBody(map[string]string{"ticket": next.Ticket, "method": "totp", "code": rig.code(t, e.Secret, 1)}), false,
			"the server cannot check second factors"},
	} {
		session := cookie
		if !tc.withSession {
			session = nil
		}
		rec := rig.do(http.MethodPost, tc.path, session, tc.body)
		want := `{"code":"MFA_UNAVAILABLE","error":"` + tc.fallback + `","retry":false}`
		if rec.Code != http.StatusServiceUnavailable || strings.TrimSpace(rec.Body.String()) != want || rec.Header().Get("Retry-After") != "" {
			t.Fatalf("%s without the key = %d %s (Retry-After %q), want 503 %s", tc.name, rec.Code, rec.Body, rec.Header().Get("Retry-After"), want)
		}
		expectRefusalBeforeWork(t, watch, tc.route, messages.ErrorMFAUnavailable)
	}

	// Nothing changed: with the key back the factor is there, and the
	// ticket finishes the sign-in with the code the refusals were sent.
	box, err := auth.NewSecretbox("mfa-api-test-master")
	if err != nil {
		t.Fatal(err)
	}
	rig.st.SetSecretbox(box)
	if rec := rig.do(http.MethodGet, "/api/v1/auth/mfa", cookie, ""); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"enrolled":true`) {
		t.Fatalf("status after the refusals = %d %s, want the factor still enrolled", rec.Code, rec.Body)
	}
	if rec := rig.do(http.MethodPost, "/api/v1/auth/login/mfa", nil, jsonBody(map[string]string{
		"ticket": next.Ticket, "method": "totp", "code": rig.code(t, e.Secret, 1),
	})); rec.Code != http.StatusOK {
		t.Fatalf("second step after the refusals = %d %s, want the ticket still open", rec.Code, rec.Body)
	}
}
