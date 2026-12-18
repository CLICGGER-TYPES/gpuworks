package api

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"time"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/auth"
	"gpuworks.ai/gpuworks/internal/server/featuregate"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/server/usagereport"
)

// Sign-in through an identity connector (ADR 0085 decision 3). The browser
// starts at the core, which binds the sign-in to it with a one-time cookie
// and hands the connector a handle derived from the binding; the connector
// gets a ticket bound to that handle and sends the browser back to the core,
// which redeems the ticket only in the browser that holds the binding.

// SignInOption is a sign-in entry an extension offers (app.Host.OfferSignIn):
// Start is one of its AccessPublic GET routes marked SignIn, relative to
// /api/v1, and the entry follows that route's feature. The module marks the
// routes its identity source calls back SignIn too; those are what a platform
// limit keeps serving (RouteSpec.SignIn).
type SignInOption struct {
	Source string
	Label  string
	Icon   string
	Start  string
	Module string
}

// SignInRedeemer redeems a sign-in ticket for its account, spends one that
// cannot be redeemed here, and answers the keys that derive browser-binding
// handles and sign refusal cookies, both derived from the master key so
// every member of a cluster has the same.
type SignInRedeemer interface {
	RedeemSignInTicket(ticket, source, handle string) (*store.User, error)
	DiscardSignInTicket(ticket string) error
	BindingKey() []byte
	RefusalKey() []byte
}

const (
	// signInBindingCookie holds the browser binding of a sign-in in
	// progress, "<source>.<binding>", for /api/v1/auth only.
	signInBindingCookie = "gpuworks_sign_in"
	signInBindingPath   = "/api/v1/auth"
	signInBindingTTL    = 10 * time.Minute
	// signInFailurePath is the console page a refused sign-in lands on; the
	// refusal travels in the refusal cookie, never in the URL.
	signInFailurePath = "/login"
	// signInOptionsPerMinute and signInOptionsBurst are the per-address
	// budget of GET /auth/sign-in-options: 20 a second sustained, 600 at once.
	// One NAT address of a 2,000-seat office loading the sign-in page within
	// a few minutes stays inside it; the answer costs microseconds of memory
	// reads, so the limit only stops a runaway client.
	signInOptionsPerMinute = 1200
	signInOptionsBurst     = 600
)

// signInRoutes mounts the sign-in routes, unauthenticated.
func (a *apiHandlers) signInRoutes(mux interface {
	Get(string, http.HandlerFunc)
}) {
	// Anyone may call them, so each is limited per client address. The start
	// and the completion keep the public routes' rate: the completion
	// reaches the store. The options only read memory and every sign-in page
	// asks for them, and a whole office behind one NAT address loads that
	// page at once in the morning, so their budget is twenty times wider
	// (signInOptionsPerMinute).
	mux.Get("/auth/sign-in-options", a.publicLimit("core GET /auth/sign-in-options", signInOptionsPerMinute, signInOptionsBurst, http.HandlerFunc(a.signInOptions)).ServeHTTP)
	mux.Get("/auth/sign-in/start", a.publicLimit("core GET /auth/sign-in/start", 0, 0, http.HandlerFunc(a.signInStart)).ServeHTTP)
	mux.Get("/auth/complete", a.publicLimit("core GET /auth/complete", 0, 0, http.HandlerFunc(a.signInComplete)).ServeHTTP)
}

// signInAvailable reports whether o's start route's feature is available
// (full or read-only); a locked or hidden feature offers no sign-in. Every
// option's start route is a public GET (checkSignIns).
func (a *apiHandlers) signInAvailable(o SignInOption) bool {
	spec := a.publicRoutes[http.MethodGet+" /api/v1"+o.Start]
	if spec.Feature == "" {
		return true
	}
	access := a.d.Extensions.Features.Access(spec.Feature)
	return access == featuregate.Full || access == featuregate.ReadOnly
}

// signInEntry is source's option while it is available.
func (a *apiHandlers) signInEntry(source string) (SignInOption, bool) {
	for _, o := range a.d.Extensions.SignIns {
		if o.Source == source {
			return o, a.signInAvailable(o)
		}
	}
	return SignInOption{}, false
}

// Password form presentations of the sign-in options.
const (
	passwordFormShown  = "shown"
	passwordFormFolded = "folded"
)

func (a *apiHandlers) signInOptions(w http.ResponseWriter, r *http.Request) {
	page, ok := a.signInPageTenant(w, r)
	if !ok {
		return
	}
	local := a.currentSessionPolicy().LocalPassword
	out := dto.SignInOptions{LocalPassword: local, PasswordForm: passwordFormShown, Entries: []dto.SignInEntry{},
		Refusal: a.signInRefusal(r), Tenant: page}
	for _, o := range a.d.Extensions.SignIns {
		if !a.signInAvailable(o) {
			continue
		}
		out.Entries = append(out.Entries, dto.SignInEntry{Source: o.Source, Label: o.Label, Icon: o.Icon,
			URL: "/api/v1/auth/sign-in/start?source=" + url.QueryEscape(o.Source)})
	}
	// Only local administrators use a password, and everyone else has a
	// source to sign in through: the form folds behind their link.
	// With no source available, the form stays open for them, and the page
	// says why nobody else has a way in: waiting helps when sources are
	// offered and withdrawn for now, not when none is offered at all.
	if local == auth.LocalPasswordLocalAdmin && len(out.Entries) > 0 {
		out.PasswordForm = passwordFormFolded
	} else if local == auth.LocalPasswordLocalAdmin && len(a.d.Extensions.SignIns) > 0 {
		out.Notice = &dto.ProductMessage{Code: messages.ErrorIdentitySourcesUnavailable,
			Message: "only local administrators can sign in with a password, and no identity source can sign anyone in now"}
	} else if local == auth.LocalPasswordLocalAdmin {
		out.Notice = &dto.ProductMessage{Code: messages.ErrorIdentitySourcesNotConfigured,
			Message: "only local administrators can sign in with a password, and this server offers no identity source"}
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, out)
}

// signInStart binds a new sign-in through source to this browser and sends it
// to the connector's start route. It never redirects anywhere but a declared
// start route of an available entry.
func (a *apiHandlers) signInStart(w http.ResponseWriter, r *http.Request) {
	source := r.URL.Query().Get("source")
	o, ok := a.signInEntry(source)
	if !ok {
		// A top-level navigation from the sign-in page: the refusal goes to
		// the page, like every other refusal, never anywhere else. A source
		// nobody offers is not named back; one whose feature is withdrawn is.
		// Only a known source's failure counts as a failed sign-in, so
		// requests for made-up sources cannot inflate the count.
		var params map[string]any
		if a.signInSourceKnown(source) {
			params = map[string]any{"source": source}
			a.usageCounters().Inc(usagereport.KindLogin, "failed")
		}
		a.refuseSignIn(w, r, messages.ErrorIdentitySourceUnavailable, params)
		return
	}
	var raw [32]byte
	if _, err := rand.Read(raw[:]); err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	binding := hex.EncodeToString(raw[:])
	// A new sign-in starts with no refusal of an earlier one on the page.
	a.clearSignInRefusal(w, r)
	http.SetCookie(w, &http.Cookie{Name: signInBindingCookie, Value: o.Source + "." + binding, Path: signInBindingPath, HttpOnly: true,
		SameSite: http.SameSiteLaxMode, Secure: a.managementCookieSecure(r), MaxAge: int(signInBindingTTL / time.Second),
		Expires: time.Now().UTC().Add(signInBindingTTL)})
	target := url.URL{Path: "/api/v1" + o.Start, RawQuery: url.Values{"handle": {a.signInHandle(o.Source, binding)}}.Encode()}
	w.Header().Set("Cache-Control", "no-store")
	http.Redirect(w, r, target.String(), http.StatusFound)
}

// signInHandle is the handle of a binding for source: an HMAC under the
// binding key, so it cannot be turned back into the binding, and a handle made
// for one source is no handle of another.
func (a *apiHandlers) signInHandle(source, binding string) string {
	mac := hmac.New(sha256.New, a.d.Extensions.Accounts.BindingKey())
	mac.Write([]byte(source))
	mac.Write([]byte{0})
	mac.Write([]byte(binding))
	return hex.EncodeToString(mac.Sum(nil))
}

// signInComplete redeems a ticket in the browser that started the sign-in:
// it looks only at the binding cookie, not at Sec-Fetch-Site or Origin,
// because the return from the identity source is a cross-site top-level GET
// (ADR 0085 decision 3). The ticket must have been issued for the source the
// browser started with. It answers by redirect, to the console on success and
// otherwise to the sign-in page, with the refusal in the refusal cookie.
func (a *apiHandlers) signInComplete(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	// The binding is spent whatever happens next.
	http.SetCookie(w, &http.Cookie{Name: signInBindingCookie, Value: "", Path: signInBindingPath, HttpOnly: true,
		SameSite: http.SameSiteLaxMode, Secure: a.managementCookieSecure(r), MaxAge: -1, Expires: time.Unix(0, 0)})
	fail := func(code string, params map[string]any) {
		a.usageCounters().Inc(usagereport.KindLogin, "failed")
		a.refuseSignIn(w, r, code, params)
	}
	// Accounts is nil only when no extension declared an identity source:
	// nothing can complete.
	if a.d.Extensions.Accounts == nil {
		fail(messages.ErrorIdentityTicketInvalid, nil)
		return
	}
	ticket := r.URL.Query().Get("ticket")
	// A ticket presented here is spent whether or not it reaches redemption:
	// one carried in a browser without the binding (a link someone was sent)
	// must not stay redeemable in the browser it was bound to.
	spend := func() {
		if err := a.d.Extensions.Accounts.DiscardSignInTicket(ticket); err != nil && a.d.Log != nil {
			a.d.Log.Error("sign-in through an identity source failed", "step", "discard a sign-in ticket", "err", err)
		}
	}
	cookie, err := r.Cookie(signInBindingCookie)
	if err != nil {
		spend()
		fail(messages.ErrorIdentityTicketInvalid, nil)
		return
	}
	source, binding, ok := strings.Cut(cookie.Value, ".")
	if !ok || source == "" || binding == "" {
		spend()
		fail(messages.ErrorIdentityTicketInvalid, nil)
		return
	}
	// The source's sign-in may have been withdrawn (its feature locked)
	// since the ticket was issued; asked before redeeming, so a withdrawn
	// source records no sign-in on the link.
	if _, ok := a.signInEntry(source); !ok {
		spend()
		// Named only when it is a source this server offers, as at the start.
		var params map[string]any
		if a.signInSourceKnown(source) {
			params = map[string]any{"source": source}
		}
		fail(messages.ErrorIdentitySourceUnavailable, params)
		return
	}
	u, err := a.d.Extensions.Accounts.RedeemSignInTicket(ticket, source, a.signInHandle(source, binding))
	// Disabled, or locked with the lock named (ADR 0100 decision 1).
	if pe, refused := store.AccountRefusalError(err); refused {
		fail(pe.Code(), pe.Params())
		return
	}
	switch {
	case errors.Is(err, store.ErrSignInTicketInvalid):
		fail(messages.ErrorIdentityTicketInvalid, nil)
		return
	case err != nil:
		a.signInFault(fail, "redeem a sign-in ticket", source, err)
		return
	}
	policy := a.currentSessionPolicy()
	credential, session, err := a.d.Store.CreateManagementSession(u, policy.IdleTimeout, policy.MaxLifetime)
	// Disabled or locked between the redemption and the session: the same
	// refusal the redemption would have given.
	if pe, refused := store.AccountRefusalError(err); refused {
		fail(pe.Code(), pe.Params())
		return
	}
	if err != nil {
		a.signInFault(fail, "create the session of a sign-in", source, err)
		return
	}
	a.setManagementCookie(w, r, credential, session.AbsoluteExpiresAt)
	noteCredential(w, auth.SessionRef(session.TokenHash), true)
	a.clearSignInRefusal(w, r)
	a.usageCounters().Inc(usagereport.KindLogin, "ok")
	http.Redirect(w, r, "/", http.StatusFound)
}

// signInFault is a completion the server could not carry out: it is logged and
// the browser lands on the sign-in page with SERVICE_UNAVAILABLE, as a password
// sign-in answers 503 when the store fails.
func (a *apiHandlers) signInFault(fail func(string, map[string]any), step, source string, err error) {
	if a.d.Log != nil {
		a.d.Log.Error("sign-in through an identity source failed", "step", step, "source", source, "err", err)
	}
	fail(messages.ErrorServiceUnavailable, nil)
}

// signInSourceKnown reports whether some extension offers a sign-in through
// source, available or not.
func (a *apiHandlers) signInSourceKnown(source string) bool {
	for _, o := range a.d.Extensions.SignIns {
		if o.Source == source {
			return true
		}
	}
	return false
}
