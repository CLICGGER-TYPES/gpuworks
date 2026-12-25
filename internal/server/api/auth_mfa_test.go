package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/auth"
	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/mfa"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// mfaRig is a router over a store that can seal second factors, whose
// codes are judged at a clock the test moves.
type mfaRig struct {
	st     *store.Store
	signer *auth.TokenSigner
	router http.Handler
	now    time.Time
	// remote, when set, gives each request a client address of its own,
	// so the throttle counts only the account's failures.
	remote func() string
}

func newMFARig(t *testing.T) *mfaRig {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "mfa.db"), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if _, _, _, err := st.EnsureAdmin("admin", testPassword); err != nil {
		t.Fatal(err)
	}
	box, err := auth.NewSecretbox("mfa-api-test-master")
	if err != nil {
		t.Fatal(err)
	}
	st.SetSecretbox(box)
	signer, err := auth.NewTokenSigner("mfa-test-secret", 24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	rig := &mfaRig{st: st, signer: signer, now: time.Date(2026, 12, 13, 8, 0, 0, 0, time.UTC)}
	rig.restart()
	return rig
}

// restart builds the router again over the same store, as a restarted
// server: sessions and factors stay, the login throttle's memory is new.
func (rig *mfaRig) restart() {
	rig.router = routerAt(Deps{Store: rig.st, Bus: rig.st.Bus, AuthSigner: rig.signer}, func() time.Time { return rig.now })
}

func (rig *mfaRig) do(method, path string, cookie *http.Cookie, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if rig.remote != nil {
		req.RemoteAddr = rig.remote()
	}
	if cookie != nil {
		req.AddCookie(cookie)
	}
	rec := httptest.NewRecorder()
	rig.router.ServeHTTP(rec, req)
	return rec
}

func (rig *mfaRig) login(body string) *httptest.ResponseRecorder {
	return rig.do(http.MethodPost, "/api/v1/auth/login", nil, body)
}

func (rig *mfaRig) code(t *testing.T, secret string, steps int64) string {
	t.Helper()
	c, err := mfa.TOTPCode(secret, mfa.TOTPStep(rig.now)+steps)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func mfaSessionCookie(t *testing.T, rec *httptest.ResponseRecorder) *http.Cookie {
	t.Helper()
	for _, c := range rec.Result().Cookies() {
		if c.Name == managementCookie && c.Value != "" {
			return c
		}
	}
	t.Fatalf("no session cookie: %d %s", rec.Code, rec.Body)
	return nil
}

func wantAnswer(t *testing.T, what string, rec *httptest.ResponseRecorder, status int, body string) {
	t.Helper()
	if rec.Code != status || strings.TrimSpace(rec.Body.String()) != body {
		t.Fatalf("%s = %d %s\nwant %d %s", what, rec.Code, rec.Body, status, body)
	}
}

// The whole life of an authenticator app on the wire: enrolled with the
// password and a code, then required at every password sign-in, each code
// accepted once, and removed with the password and a code.
//
//	go test ./internal/server/api -run 'TestMFA'
func TestMFAEnrollSignInAndRemoveOnTheWire(t *testing.T) {
	rig := newMFARig(t)
	const passwordOnly = `{"username":"admin","password":"` + testPassword + `"}`
	cookie := mfaSessionCookie(t, rig.login(passwordOnly))

	wantAnswer(t, "status before", rig.do(http.MethodGet, "/api/v1/auth/mfa", cookie, ""), http.StatusOK,
		`{"methods":[{"method":"totp","enrolled":false,"enrolled_at":null,"last_used_at":null,"can_enroll":true,"can_remove":false}]}`)

	rec := rig.do(http.MethodPost, "/api/v1/auth/mfa/totp/enrollment", cookie, "")
	var e map[string]any
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &e) != nil || len(e) != 6 {
		t.Fatalf("enrollment = %d %s", rec.Code, rec.Body)
	}
	if rec.Header().Get("Cache-Control") != "no-store" {
		t.Fatal("an enrollment holding a secret may be cached")
	}
	secret, _ := e["secret"].(string)
	token, _ := e["token"].(string)
	uri, err := url.Parse(e["otpauth_uri"].(string))
	if err != nil || uri.Query().Get("secret") != secret || uri.Query().Get("issuer") != "GPUWorks" || uri.Path != "/GPUWorks:admin" ||
		e["digits"] != float64(6) || e["period_seconds"] != float64(30) || e["expires_at"] != rig.now.Add(store.MFAEnrollmentTTL).Format(time.RFC3339) {
		t.Fatalf("enrollment = %s", rec.Body)
	}
	enable := func(password, code string) *httptest.ResponseRecorder {
		raw, _ := json.Marshal(map[string]string{"token": token, "code": code, "current_password": password})
		return rig.do(http.MethodPost, "/api/v1/auth/mfa/totp", cookie, string(raw))
	}
	wantAnswer(t, "enable with a wrong password", enable("wrong-password", rig.code(t, secret, 0)), http.StatusBadRequest,
		`{"code":"CURRENT_PASSWORD_INVALID","error":"the current password is wrong"}`)
	wantAnswer(t, "enable with a wrong code", enable(testPassword, "000000"), http.StatusBadRequest,
		`{"code":"MFA_CODE_INVALID","error":"the second factor code is wrong","params":{"method":"totp"}}`)
	wantAnswer(t, "enable with an unknown key", rig.do(http.MethodPost, "/api/v1/auth/mfa/totp", cookie, `{"token":"x","code":"1","current_password":"p","secret":"mine"}`),
		http.StatusBadRequest, `{"code":"REQUEST_FIELD_UNKNOWN","error":"request body field secret is not part of this request","params":{"accepted":["code","current_password","token"],"field":"secret"}}`)
	enrolled := `{"methods":[{"method":"totp","enrolled":true,"enrolled_at":"2026-12-13T08:00:00Z","last_used_at":"2026-12-13T08:00:00Z","can_enroll":false,"can_remove":true}]}`
	wantAnswer(t, "enable", enable(testPassword, rig.code(t, secret, -1)), http.StatusOK, enrolled)
	wantAnswer(t, "enable again", enable(testPassword, rig.code(t, secret, 0)), http.StatusConflict,
		`{"code":"MFA_ALREADY_ENROLLED","error":"the account already has a second factor of this method","params":{"method":"totp"}}`)

	var me map[string]any
	if rec := rig.do(http.MethodGet, "/api/v1/auth/me", cookie, ""); json.Unmarshal(rec.Body.Bytes(), &me) != nil || fmt.Sprint(me["mfa_methods"]) != "[totp]" {
		t.Fatalf("me = %s", rec.Body)
	}

	// The password alone opens no session any more: it answers the next
	// step with a ticket; a wrong password still says only that.
	rig.restart()
	start := func() string {
		t.Helper()
		rec := rig.login(passwordOnly)
		var step map[string]any
		if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &step) != nil || len(step) != 4 ||
			step["next_step"] != "mfa" || fmt.Sprint(step["methods"]) != "[totp]" ||
			step["expires_at"] != rig.now.Add(store.MFAChallengeTTL).Format(time.RFC3339) {
			t.Fatalf("password sign-in = %d %s", rec.Code, rec.Body)
		}
		for _, c := range rec.Result().Cookies() {
			if c.Name == managementCookie && c.Value != "" {
				t.Fatal("the first step set a session cookie")
			}
		}
		return step["ticket"].(string)
	}
	ticket := start()
	wantAnswer(t, "a wrong password", rig.login(`{"username":"admin","password":"wrong"}`),
		http.StatusUnauthorized, `{"code":"INVALID_CREDENTIALS","error":"invalid username or password"}`)
	second := func(ticket, method, code string) *httptest.ResponseRecorder {
		raw, _ := json.Marshal(map[string]string{"ticket": ticket, "method": method, "code": code})
		return rig.do(http.MethodPost, "/api/v1/auth/login/mfa", nil, string(raw))
	}
	codeInvalid := func(method string) string {
		return `{"code":"MFA_CODE_INVALID","error":"the second factor code is wrong","params":{"method":"` + method + `"}}`
	}
	const challengeInvalid = `{"code":"MFA_CHALLENGE_INVALID","error":"the sign-in expired; sign in again"}`
	wantAnswer(t, "a wrong code", second(ticket, "totp", "000000"), http.StatusUnauthorized, codeInvalid("totp"))
	wantAnswer(t, "an unknown method", second(ticket, "sms", rig.code(t, secret, 0)), http.StatusUnauthorized, codeInvalid("sms"))
	wantAnswer(t, "an unknown ticket", second("no-such-ticket", "totp", rig.code(t, secret, 0)), http.StatusUnauthorized, challengeInvalid)
	wantAnswer(t, "an unknown key", rig.do(http.MethodPost, "/api/v1/auth/login/mfa", nil, `{"ticket":"x","code":"1","password":"p"}`), http.StatusBadRequest,
		`{"code":"REQUEST_FIELD_UNKNOWN","error":"request body field password is not part of this request","params":{"accepted":["code","method","tenant","ticket"],"field":"password"}}`)
	// The code that enabled the factor is used.
	wantAnswer(t, "the enabling code", second(ticket, "totp", rig.code(t, secret, -1)), http.StatusUnauthorized, codeInvalid("totp"))
	rig.restart()
	// The current code passes, once; an empty method is the account's
	// first, and the ticket is then spent.
	signedIn := second(ticket, "", rig.code(t, secret, 0))
	var body map[string]any
	if signedIn.Code != http.StatusOK || json.Unmarshal(signedIn.Body.Bytes(), &body) != nil || body["token"] == "" ||
		fmt.Sprint(body["user"]) != "map[id:1 role:admin username:admin]" {
		t.Fatalf("second step = %d %s", signedIn.Code, signedIn.Body)
	}
	session := mfaSessionCookie(t, signedIn)
	if rec := rig.do(http.MethodGet, "/api/v1/auth/me", session, ""); rec.Code != http.StatusOK {
		t.Fatalf("me with the new session = %d %s", rec.Code, rec.Body)
	}
	wantAnswer(t, "the spent ticket", second(ticket, "totp", rig.code(t, secret, 1)), http.StatusUnauthorized, challengeInvalid)
	wantAnswer(t, "the same code with a new ticket", second(start(), "totp", rig.code(t, secret, 0)), http.StatusUnauthorized, codeInvalid("totp"))
	// A ticket outlives nothing: past its expiry it is refused.
	expiring := start()
	rig.now = rig.now.Add(store.MFAChallengeTTL)
	wantAnswer(t, "an expired ticket", second(expiring, "totp", rig.code(t, secret, 0)), http.StatusUnauthorized, challengeInvalid)
	rig.now = rig.now.Add(-store.MFAChallengeTTL)

	rig.restart()
	remove := func(method, password, code string) *httptest.ResponseRecorder {
		raw, _ := json.Marshal(map[string]string{"code": code, "current_password": password})
		return rig.do(http.MethodPost, "/api/v1/auth/mfa/"+method+"/remove", session, string(raw))
	}
	wantAnswer(t, "remove an unknown method", remove("sms", testPassword, "123456"), http.StatusBadRequest,
		`{"code":"MFA_METHOD_UNKNOWN","error":"unknown second factor method","params":{"method":"sms"}}`)
	wantAnswer(t, "remove with a wrong password", remove("totp", "wrong-password", rig.code(t, secret, 1)), http.StatusBadRequest,
		`{"code":"CURRENT_PASSWORD_INVALID","error":"the current password is wrong"}`)
	wantAnswer(t, "remove with a used code", remove("totp", testPassword, rig.code(t, secret, 0)), http.StatusBadRequest,
		`{"code":"MFA_CODE_INVALID","error":"the second factor code is wrong","params":{"method":"totp"}}`)
	wantAnswer(t, "remove", remove("totp", testPassword, rig.code(t, secret, 1)), http.StatusOK,
		`{"methods":[{"method":"totp","enrolled":false,"enrolled_at":null,"last_used_at":null,"can_enroll":true,"can_remove":false}]}`)
	wantAnswer(t, "remove again", remove("totp", testPassword, rig.code(t, secret, 1)), http.StatusConflict,
		`{"code":"MFA_NOT_ENROLLED","error":"the account has no second factor of this method","params":{"method":"totp"}}`)
	if rec := rig.login(passwordOnly); rec.Code != http.StatusOK {
		t.Fatalf("password sign-in after the removal = %d %s", rec.Code, rec.Body)
	}
}

// Wrong codes count as failed sign-ins of the account; sign-ins without a
// code count as nothing, so they cannot clear the failures between guesses.
func TestMFACodeGuessesAreThrottled(t *testing.T) {
	rig := newMFARig(t)
	e, err := rig.st.InTenant(store.DefaultTenantID).BeginTOTPEnrollment(1, rig.now)
	if err != nil {
		t.Fatal(err)
	}
	if err := rig.st.InTenant(store.DefaultTenantID).EnableTOTP(1, e.Token, rig.code(t, e.Secret, -1), rig.now); err != nil {
		t.Fatal(err)
	}
	ticket := func() string {
		rec := rig.login(`{"username":"admin","password":"` + testPassword + `"}`)
		var step map[string]any
		if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &step) != nil {
			t.Fatalf("first step = %d %s", rec.Code, rec.Body)
		}
		return step["ticket"].(string)
	}
	second := func(ticket, code string) *httptest.ResponseRecorder {
		return rig.do(http.MethodPost, "/api/v1/auth/login/mfa", nil, `{"ticket":"`+ticket+`","method":"totp","code":"`+code+`"}`)
	}
	// Each guess on a fresh ticket, with a right password between them:
	// the first steps judge nothing, so they clear none of the failures.
	for i := 0; i < loginFailureAllowance; i++ {
		if rec := second(ticket(), "000000"); rec.Code != http.StatusUnauthorized {
			t.Fatalf("guess %d = %d %s", i, rec.Code, rec.Body)
		}
	}
	rec := rig.login(`{"username":"admin","password":"` + testPassword + `"}`)
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("after %d wrong codes the password = %d %s, want throttled", loginFailureAllowance, rec.Code, rec.Body)
	}
}

// Removing a factor takes the password and a code: a right password with a
// wrong code is a failed sign-in of the account, so a session holder who
// knows the password cannot guess the code at will. The failures then hold
// back the password sign-in too, and a right password on a refused change
// (a password change to the same password) does not clear them on the way.
//
//	go test ./internal/server/api -run 'TestRemovingAFactorCountsWrongCodes'
func TestRemovingAFactorCountsWrongCodes(t *testing.T) {
	rig := newMFARig(t)
	cookie := mfaSessionCookie(t, rig.login(`{"username":"admin","password":"`+testPassword+`"}`))
	e, err := rig.st.InTenant(store.DefaultTenantID).BeginTOTPEnrollment(1, rig.now)
	if err != nil {
		t.Fatal(err)
	}
	if err := rig.st.InTenant(store.DefaultTenantID).EnableTOTP(1, e.Token, rig.code(t, e.Secret, -1), rig.now); err != nil {
		t.Fatal(err)
	}
	rig.restart()
	// Every request from another address: what holds the guesses back is
	// the account's count, which a right password must not clear.
	client := 0
	rig.remote = func() string { client++; return fmt.Sprintf("198.51.100.%d:1234", client) }
	remove := func(code string) *httptest.ResponseRecorder {
		raw, _ := json.Marshal(map[string]string{"code": code, "current_password": testPassword})
		return rig.do(http.MethodPost, "/api/v1/auth/mfa/totp/remove", cookie, string(raw))
	}
	const wrongCode = `{"code":"MFA_CODE_INVALID","error":"the second factor code is wrong","params":{"method":"totp"}}`
	for i := 0; i < loginFailureAllowance-1; i++ {
		wantAnswer(t, fmt.Sprintf("guess %d", i), remove("000000"), http.StatusBadRequest, wrongCode)
	}
	// A password change to the same password is refused with the password
	// right: it clears nothing on the way.
	raw, _ := json.Marshal(map[string]string{"current_password": testPassword, "new_password": testPassword})
	if rec := rig.do(http.MethodPost, "/api/v1/auth/password", cookie, string(raw)); rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), `"PASSWORD_UNCHANGED"`) {
		t.Fatalf("unchanged password = %d %s", rec.Code, rec.Body)
	}
	wantAnswer(t, fmt.Sprintf("guess %d", loginFailureAllowance-1), remove("000000"), http.StatusBadRequest, wrongCode)
	if rec := remove(rig.code(t, e.Secret, 0)); rec.Code != http.StatusTooManyRequests {
		t.Fatalf("remove after %d wrong codes = %d %s, want throttled", loginFailureAllowance, rec.Code, rec.Body)
	}
	if rec := rig.login(`{"username":"admin","password":"` + testPassword + `"}`); rec.Code != http.StatusTooManyRequests {
		t.Fatalf("password sign-in after %d wrong codes = %d %s, want throttled", loginFailureAllowance, rec.Code, rec.Body)
	}
	if got, err := rig.st.InTenant(store.DefaultTenantID).MFAMethods(1); err != nil || fmt.Sprint(got) != "[totp]" {
		t.Fatalf("factors after the guesses = %v, %v", got, err)
	}
}

// An administrator resets another account's second factors on the wire;
// their own is refused, and the account list shows the methods and the
// action.
func TestResetUserMFAOnTheWire(t *testing.T) {
	rig := newMFARig(t)
	tenant := rig.st.InTenant(store.DefaultTenantID)
	bob, err := tenant.CreateLocalUser("bob", "", "bob-test-password-2026")
	if err != nil {
		t.Fatal(err)
	}
	e, err := tenant.BeginTOTPEnrollment(bob.ID, rig.now)
	if err != nil {
		t.Fatal(err)
	}
	if err := tenant.EnableTOTP(bob.ID, e.Token, rig.code(t, e.Secret, 0), rig.now); err != nil {
		t.Fatal(err)
	}
	cookie := mfaSessionCookie(t, rig.login(`{"username":"admin","password":"`+testPassword+`"}`))

	var list struct {
		Items []map[string]any `json:"items"`
	}
	rec := rig.do(http.MethodGet, "/api/v1/users", cookie, "")
	if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil {
		t.Fatalf("list = %d %s", rec.Code, rec.Body)
	}
	got := map[string]string{}
	for _, u := range list.Items {
		got[u["username"].(string)] = fmt.Sprint(u["mfa_methods"], u["actions"].(map[string]any)["can_reset_mfa"])
	}
	if got["admin"] != "[] false" || got["bob"] != "[totp] true" {
		t.Fatalf("listed second factors = %v", got)
	}

	wantAnswer(t, "own", rig.do(http.MethodPost, "/api/v1/users/1/mfa/reset", cookie, ""), http.StatusConflict,
		`{"code":"OWN_MFA_RESET","error":"remove your own second factor with a current code (POST /api/v1/auth/mfa/{method}/remove)"}`)
	rec = rig.do(http.MethodPost, fmt.Sprintf("/api/v1/users/%d/mfa/reset", bob.ID), cookie, "")
	var u map[string]any
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &u) != nil || fmt.Sprint(u["mfa_methods"]) != "[]" ||
		u["actions"].(map[string]any)["can_reset_mfa"] != false {
		t.Fatalf("reset = %d %s", rec.Code, rec.Body)
	}
	if rec := rig.login(`{"username":"bob","password":"bob-test-password-2026"}`); rec.Code != http.StatusOK {
		t.Fatalf("bob's password sign-in after the reset = %d %s", rec.Code, rec.Body)
	}
	wantAnswer(t, "a missing account", rig.do(http.MethodPost, "/api/v1/users/999/mfa/reset", cookie, ""), http.StatusNotFound,
		`{"code":"USER_NOT_FOUND","error":"no account has this id","params":{"id":999}}`)
}
