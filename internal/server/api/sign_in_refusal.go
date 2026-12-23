package api

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/url"
	"time"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/usagereport"
)

// A refused sign-in through an identity source lands on the sign-in page
// with its refusal in a one-time cookie, never in the URL (ADR 0085 decision
// 6): a link cannot make the page claim anything, and the refusal keeps its
// params. GET /api/v1/auth/sign-in-options reads the cookie into Refusal.

const (
	signInRefusalCookie = "gpuworks_sign_in_refusal"
	// signInRefusalTTL is how long the sign-in page can show a refusal. It
	// is not cleared on read, since a page may ask for its options twice;
	// the next start and a session clear it.
	signInRefusalTTL = 60 * time.Second
)

// signInRefusalValue is the signed content of the refusal cookie.
type signInRefusalValue struct {
	Code   string         `json:"c"`
	Params map[string]any `json:"p,omitempty"`
	// Callback: a connector's callback was refused. The browser did not send
	// it the binding cookie (signInBindingPath), so it landed on /login
	// whichever page the sign-in began on, and the options say where to
	// return (signInReturnPath) until that page was served
	// (endSignInReturn).
	Callback bool `json:"r,omitempty"`
	// Expires is a Unix time; the cookie's own Max-Age is a browser's
	// promise, this one the server's.
	Expires int64 `json:"e"`
}

// refuseSignIn sends the browser to landing, the sign-in page the sign-in
// began on, with code: a code outside messages.SignInRefusals is shown as
// SERVICE_UNAVAILABLE. landing is "" in a connector's callback, which cannot
// tell the page (signInRefusalValue.Callback).
func (a *apiHandlers) refuseSignIn(w http.ResponseWriter, r *http.Request, landing, code string, params map[string]any) {
	if !messages.IsSignInRefusal(code) {
		code, params = messages.ErrorServiceUnavailable, nil
	}
	if a.d.Extensions.Accounts != nil {
		a.setSignInRefusal(w, r, signInRefusalValue{Code: code, Params: boundedParams(params), Callback: landing == "",
			Expires: time.Now().UTC().Add(signInRefusalTTL).Unix()})
	}
	w.Header().Set("Cache-Control", "no-store")
	if landing == "" {
		landing = signInFailurePath
	}
	http.Redirect(w, r, landing, http.StatusFound)
}

// setSignInRefusal writes v, signed, to the refusal cookie until v.Expires.
func (a *apiHandlers) setSignInRefusal(w http.ResponseWriter, r *http.Request, v signInRefusalValue) {
	body, err := json.Marshal(v)
	if err != nil {
		return
	}
	value := base64.RawURLEncoding.EncodeToString(body) + "." + base64.RawURLEncoding.EncodeToString(a.refusalMAC(body))
	expires := time.Unix(v.Expires, 0).UTC()
	// Rounded up: a MaxAge of 0 would make it a session cookie.
	maxAge := int((time.Until(expires) + time.Second - 1) / time.Second)
	http.SetCookie(w, &http.Cookie{Name: signInRefusalCookie, Value: value, Path: signInBindingPath, HttpOnly: true,
		SameSite: http.SameSiteLaxMode, Secure: a.managementCookieSecure(r), MaxAge: max(maxAge, 1), Expires: expires})
}

// signInPagePath is the path of the sign-in page whose tenant has slug; ""
// and a slug no tenant has are /login. slug comes from a cookie, so it is
// looked up and never put into a path as it is.
func (a *apiHandlers) signInPagePath(r *http.Request, slug string) string {
	if slug == "" {
		return signInFailurePath
	}
	tenant, found, err := a.signInTenant(r.Context(), slug)
	if err != nil && a.d.Log != nil {
		a.d.Log.Error("the sign-in page a refused sign-in began on could not be read", "err", err)
	}
	if err != nil || !found {
		return signInFailurePath
	}
	return tenantSignInPath(tenant)
}

// signInReturnPath is where a browser that a refused callback left on /login
// began its sign-in: the path of the tenant's page its binding cookie names,
// "" when it began on /login. It is asked only next to such a refusal: the
// binding outlives an abandoned sign-in by minutes, and opening /login on
// purpose must show /login. endSignInReturn makes the return happen once.
func (a *apiHandlers) signInReturnPath(r *http.Request) string {
	c, err := r.Cookie(signInBindingCookie)
	if err != nil {
		return ""
	}
	_, _, slug, _ := splitSignInBinding(c.Value)
	if path := a.signInPagePath(r, slug); path != signInFailurePath {
		return path
	}
	return ""
}

// endSignInReturn takes the callback mark off the refusal v once the tenant's
// page the sign-in began on, slug's, is served with it: the browser is back,
// so opening /login on purpose stays there. The refusal keeps its time, so a
// reload of either page still shows it. The binding cookie is left alone:
// another tab may have begun a new sign-in since this request was sent, and
// expiring the cookie would break it.
func (a *apiHandlers) endSignInReturn(w http.ResponseWriter, r *http.Request, v signInRefusalValue, slug string) {
	c, err := r.Cookie(signInBindingCookie)
	if err != nil {
		return
	}
	if _, _, began, _ := splitSignInBinding(c.Value); began == "" || began != slug {
		return
	}
	v.Callback = false
	a.setSignInRefusal(w, r, v)
}

// boundedParams keeps the string and number params of a refusal. They are
// bounded where they are made: a username of at most 64 runes (the profile
// rule), an entry's label of at most 64 runes and a source name of at most 32
// bytes, so the cookie stays small and no text is cut.
func boundedParams(params map[string]any) map[string]any {
	if len(params) == 0 {
		return nil
	}
	out := make(map[string]any, len(params))
	for k, v := range params {
		switch x := v.(type) {
		case string:
			out[k] = x
		case int, int64, uint, float64:
			out[k] = x
		}
	}
	return out
}

func (a *apiHandlers) refusalMAC(body []byte) []byte {
	mac := hmac.New(sha256.New, a.d.Extensions.Accounts.RefusalKey())
	mac.Write(body)
	return mac.Sum(nil)
}

// clearSignInRefusal removes the refusal cookie, if the browser has one.
func (a *apiHandlers) clearSignInRefusal(w http.ResponseWriter, r *http.Request) {
	if _, err := r.Cookie(signInRefusalCookie); err != nil {
		return
	}
	http.SetCookie(w, &http.Cookie{Name: signInRefusalCookie, Value: "", Path: signInBindingPath, HttpOnly: true,
		SameSite: http.SameSiteLaxMode, Secure: a.managementCookieSecure(r), MaxAge: -1, Expires: time.Unix(0, 0)})
}

// signInRefusal is the refusal the browser's cookie carries, or nil when it
// has none, it is not this server's signature, it expired, or its code is
// not a sign-in refusal; v is the cookie's content, zero with no refusal.
func (a *apiHandlers) signInRefusal(r *http.Request) (refusal *dto.ProductMessage, v signInRefusalValue) {
	c, err := r.Cookie(signInRefusalCookie)
	if err != nil || a.d.Extensions.Accounts == nil {
		return nil, signInRefusalValue{}
	}
	encBody, encMAC, ok := cut(c.Value)
	if !ok {
		return nil, signInRefusalValue{}
	}
	body, err1 := base64.RawURLEncoding.DecodeString(encBody)
	sum, err2 := base64.RawURLEncoding.DecodeString(encMAC)
	if err1 != nil || err2 != nil || !hmac.Equal(sum, a.refusalMAC(body)) {
		return nil, signInRefusalValue{}
	}
	if json.Unmarshal(body, &v) != nil || !messages.IsSignInRefusal(v.Code) || time.Now().UTC().Unix() >= v.Expires {
		return nil, signInRefusalValue{}
	}
	// SERVICE_UNAVAILABLE is a generic code: the console shows its own
	// category text and adds the message as English detail, so it carries
	// none.
	message := signInRefusalFallback[v.Code]
	if v.Code == messages.ErrorServiceUnavailable {
		message = ""
	}
	return &dto.ProductMessage{Code: v.Code, Params: v.Params, Message: message}, v
}

func cut(s string) (string, string, bool) {
	for i := len(s) - 1; i >= 0; i-- {
		if s[i] == '.' {
			return s[:i], s[i+1:], i > 0 && i < len(s)-1
		}
	}
	return "", "", false
}

// signInRefusalFallback is the English text of each sign-in refusal.
var signInRefusalFallback = map[string]string{
	messages.ErrorIdentityTicketInvalid:     "this sign-in could not be completed; it may have expired or been started in another browser",
	messages.ErrorIdentitySourceUnavailable: "signing in through this identity source is not available now",
	messages.ErrorTenantDisabled:            "this tenant is disabled",
	messages.ErrorUserDisabled:              "this account is disabled",
	messages.ErrorAccountLocked:             "this account is locked",
	messages.ErrorIdentityNotProvisioned:    "no account is linked to this identity, and none is created for it now",
	messages.ErrorIdentityUsernameTaken:     "another account already has this username",
	messages.ErrorIdentitySignInFailed:      "the identity source did not confirm this sign-in",
}

// SignInFinisher sends a browser on from a connector's callback: to the
// core's completion with ticket, or to the sign-in page with refusal (one of
// messages.SignInRefusals) and its params. cause is what the sign-in
// answered, for the log. It is the one place a sign-in's outcome
// (accounts.SignInOutcome) becomes the browser's next stop; compiled modules
// reach it through app.Host, and a plugin package's response would go through
// the same.
type SignInFinisher func(w http.ResponseWriter, r *http.Request, source, ticket, refusal string, params map[string]any, cause error)

// signInFinisher is the router's finisher; Router hands it to
// ExtensionDeps.Finish.
func signInFinisher(a *apiHandlers) SignInFinisher {
	return func(w http.ResponseWriter, r *http.Request, source, ticket, refusal string, params map[string]any, cause error) {
		if ticket != "" && refusal == "" {
			w.Header().Set("Cache-Control", "no-store")
			http.Redirect(w, r, "/api/v1/auth/complete?ticket="+url.QueryEscape(ticket), http.StatusFound)
			return
		}
		if cause != nil && a.d.Log != nil && (refusal == messages.ErrorServiceUnavailable || !messages.IsSignInRefusal(refusal)) {
			a.d.Log.Error("sign-in through an identity source failed", "step", "connector sign-in", "source", source, "err", cause)
		}
		a.usageCounters().Inc(usagereport.KindLogin, "failed")
		a.refuseSignIn(w, r, "", refusal, params)
	}
}
