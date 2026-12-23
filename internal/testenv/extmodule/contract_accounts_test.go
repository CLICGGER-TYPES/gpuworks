package extmodule

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/accounts"
	"gpuworks.ai/gpuworks/internal/server/api"
	"gpuworks.ai/gpuworks/internal/server/app"
	"gpuworks.ai/gpuworks/internal/server/featuregate"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/serverconfig"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/testenv"
)

// fakeIdentity is an identity connector without an external identity
// provider: its start route signs in the subject named in the query at once
// and sends the browser to the core's completion, the way a real connector
// does after its callback. hold keeps the ticket URL instead of redirecting,
// so a test can carry it to another browser.
type fakeIdentity struct {
	name           string
	sources        []string
	provide        atomic.Uint32
	host           *app.Host
	accounts       *accounts.Accounts
	sharesFeatures bool
	// declareErr is what DeclareIdentitySources answered.
	declareErr error
	lastURL    atomic.Pointer[string]
	// lastHandle is the handle the core sent its start route.
	lastHandle atomic.Pointer[string]
	// lastTenant is the slug of the page the sign-in began on, as the core
	// sent it to the start route; "" for none.
	lastTenant atomic.Pointer[string]
}

func (m *fakeIdentity) Name() string { return m.name }

func (m *fakeIdentity) Init(_ context.Context, h *app.Host) error {
	m.host, m.accounts = h, h.Accounts()
	if m.declareErr = h.DeclareIdentitySources(m.sources...); m.declareErr != nil {
		// Kept, not returned: the exclusivity test needs a server that starts
		// so it can read the refusal. The module then starts with no routes
		// and no sign-in entry.
		return nil //nolint:nilerr // the refusal is what the test reads
	}
	h.DeclareFeatures(featuregate.Feature{Key: m.feature()})
	// A server has one feature source; a second connector's feature is
	// answered by the first's.
	if !m.sharesFeatures {
		if err := h.ProvideFeatures(fakeAccess{m}); err != nil {
			return err
		}
	}
	h.MountAPI(fakeIdentityRoutes{m})
	return h.OfferSignIn(app.SignInEntry{Source: m.sources[0], Label: "Acme ID", Start: "/x/" + m.name + "/start"})
}

// feature gates the module's start route and so its sign-in entry.
func (m *fakeIdentity) feature() featuregate.Key { return featuregate.Key(m.name + ".sign_in") }

func newFakeIdentity(name string, sources ...string) *fakeIdentity {
	if len(sources) == 0 {
		sources = []string{"acme"}
	}
	m := &fakeIdentity{name: name, sources: sources}
	m.provide.Store(uint32(featuregate.Full))
	return m
}

type fakeAccess struct{ m *fakeIdentity }

func (a fakeAccess) Availability(featuregate.Key) featuregate.Availability {
	return featuregate.Availability{Access: featuregate.Access(a.m.provide.Load())}
}

type fakeIdentityRoutes struct{ m *fakeIdentity }

func (r fakeIdentityRoutes) Name() string { return r.m.name }

func (r fakeIdentityRoutes) Routes(mt api.Mounter) {
	ok := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })
	// The identity source posts its answer back (a SAML response): part of
	// signing in, so marked SignIn like the start.
	mt.Handle(api.RouteSpec{Method: http.MethodPost, Pattern: "/x/" + r.m.name + "/callback", Access: api.AccessPublic,
		Action: r.m.name + ".callback", Feature: r.m.feature(), SignIn: true}, ok)
	// A public write that is not part of signing in.
	mt.Handle(api.RouteSpec{Method: http.MethodPost, Pattern: "/x/" + r.m.name + "/hook", Access: api.AccessPublic,
		Action: r.m.name + ".hook", Feature: r.m.feature()}, ok)
	mt.Handle(api.RouteSpec{Method: http.MethodGet, Pattern: "/x/" + r.m.name + "/start", Access: api.AccessPublic,
		Action: r.m.name + ".start", Feature: r.m.feature(), SignIn: true}, http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		q := req.URL.Query()
		handle := q.Get("handle")
		r.m.lastHandle.Store(&handle)
		tenant := q.Get("tenant")
		r.m.lastTenant.Store(&tenant)
		if q.Get("refuse") != "" {
			// The identity source said no: the connector refuses through
			// the core, for its own source or, to test the core, for the
			// one the query names.
			source := r.m.sources[0]
			if other := q.Get("refuse_as"); other != "" {
				source = other
			}
			r.m.host.RefuseSignIn(w, req, source, errors.New("the identity source refused"))
			return
		}
		profile := accounts.Profile{Username: q.Get("username"), DisplayName: q.Get("display_name")}
		if in := q.Get("in"); in != "" {
			// A connector that picks the tenant (its id) itself.
			tenant, err := strconv.ParseUint(in, 10, 32)
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			acc := r.m.accounts.In(uint(tenant))
			outcome := acc.Outcome
			if q.Get("linked_only") != "" {
				outcome = acc.OutcomeWithoutProvisioning
			}
			r.m.host.FinishSignIn(w, req, r.m.sources[0], outcome(r.m.sources[0], q.Get("subject"), profile, handle))
			return
		}
		if q.Get("linked_only") != "" {
			// A connector that must not create accounts now.
			r.m.host.FinishSignIn(w, req, r.m.sources[0], r.m.accounts.OutcomeWithoutProvisioning(r.m.sources[0], q.Get("subject"), profile, handle))
			return
		}
		if as := q.Get("finish_as"); as != "" {
			// To test the core: its own source's outcome, finished as the
			// source the query names.
			r.m.host.FinishSignIn(w, req, as, r.m.accounts.Outcome(r.m.sources[0], q.Get("subject"), profile, handle))
			return
		}
		if q.Get("zero_outcome") != "" {
			// To test the core: the only outcome a module can make itself.
			r.m.host.FinishSignIn(w, req, r.m.sources[0], accounts.SignInOutcome{})
			return
		}
		if q.Get("hold") == "" {
			r.m.host.CompleteSignIn(w, req, r.m.sources[0], q.Get("subject"), profile, handle)
			return
		}
		// Held: keep the ticket URL for the test to carry elsewhere.
		ticket, err := r.m.accounts.SignIn(r.m.sources[0], q.Get("subject"), profile, handle)
		if err != nil {
			http.Error(w, err.Error(), http.StatusForbidden)
			return
		}
		target := "/api/v1/auth/complete?ticket=" + url.QueryEscape(ticket)
		r.m.lastURL.Store(&target)
		w.WriteHeader(http.StatusNoContent)
	}))
}

// browser is a client with its own cookies that stops at the console or the
// sign-in page.
func browser(t *testing.T) *http.Client {
	t.Helper()
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	return &http.Client{Jar: jar, CheckRedirect: func(req *http.Request, _ []*http.Request) error {
		if req.URL.Path == "/" || req.URL.Path == "/login" {
			return http.ErrUseLastResponse
		}
		return nil
	}}
}

// refusalOf is the refusal the sign-in page shows c now, read from the sign-in
// options as the page reads it; "" for none.
func refusalOf(t *testing.T, e *testenv.Env, c *http.Client) (code string, params map[string]any) {
	t.Helper()
	resp, err := c.Get(e.URL() + "/api/v1/auth/sign-in-options")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var o struct {
		Refusal *struct {
			Code   string         `json:"code"`
			Params map[string]any `json:"params"`
		} `json:"refusal"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&o); err != nil {
		t.Fatal(err)
	}
	if o.Refusal == nil {
		return "", nil
	}
	return o.Refusal.Code, o.Refusal.Params
}

// get answers the status, the Location and the body of a GET.
func get(t *testing.T, c *http.Client, raw string) (int, string, string) {
	t.Helper()
	resp, err := c.Get(raw)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, resp.Header.Get("Location"), string(body)
}

// signedIn reports whether c holds a session the server accepts.
func signedIn(t *testing.T, e *testenv.Env, c *http.Client) bool {
	t.Helper()
	status, _, _ := get(t, c, e.URL()+"/api/v1/auth/me")
	return status == http.StatusOK
}

func identityEnv(t *testing.T, m *fakeIdentity, configure func(*app.Config)) *testenv.Env {
	t.Helper()
	return testenv.NewOnDiskConfigured(t, func(cfg *app.Config) {
		cfg.Extensions = app.Extensions{Modules: []app.Module{m}}
		if configure != nil {
			configure(cfg)
		}
	})
}

// A module cannot disable, enable, rename or sign out an administrator, even
// one an administrator linked to its source, and cannot act on a source it
// did not declare; it can on an ordinary user of its source.
func TestAModuleCannotActOnAdministratorsOrOtherSources(t *testing.T) {
	m := newFakeIdentity("fakeid")
	e := identityEnv(t, m, nil)
	var admin store.User
	if err := e.Store().DB().Where("username = ?", "admin").First(&admin).Error; err != nil {
		t.Fatal(err)
	}
	if _, err := e.Store().LinkIdentity(admin.ID, "acme", "boss"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := e.Store().CreateManagementSession(&admin, time.Hour, time.Hour); err != nil {
		t.Fatal(err)
	}
	acc := m.accounts
	isCode := func(err error, code string) bool {
		var pe *messages.ProductError
		return errors.As(err, &pe) && pe.Code() == code
	}
	if err := acc.Disable("acme", "boss"); !isCode(err, messages.ErrorIdentityProtectedUser) {
		t.Fatalf("disable an administrator = %v", err)
	}
	if err := acc.Enable("acme", "boss"); !isCode(err, messages.ErrorIdentityProtectedUser) {
		t.Fatalf("enable an administrator = %v", err)
	}
	if _, err := acc.RevokeSessions("acme", "boss"); !isCode(err, messages.ErrorIdentityProtectedUser) {
		t.Fatalf("sign out an administrator = %v", err)
	}
	if _, err := acc.Upsert("acme", "boss", accounts.Profile{Username: "renamed"}); !isCode(err, messages.ErrorIdentityProtectedUser) {
		t.Fatalf("rename an administrator = %v", err)
	}
	if got, err := e.Store().UserByID(admin.ID); err != nil || got.Username != "admin" || got.DisabledAt != nil {
		t.Fatalf("administrator after the refusals = %+v %v", got, err)
	}
	var sessions int64
	if err := e.Store().DB().Model(&store.ManagementSession{}).Where("user_id = ?", admin.ID).Count(&sessions).Error; err != nil || sessions == 0 {
		t.Fatalf("administrator's sessions = %d %v", sessions, err)
	}
	if _, err := acc.Upsert("acme", "boss", accounts.Profile{Username: "admin"}); err != nil {
		t.Fatalf("an upsert that changes nothing on an administrator = %v", err)
	}

	if _, err := acc.Upsert("other", "x", accounts.Profile{Username: "x"}); !isCode(err, messages.ErrorIdentitySourceConflict) {
		t.Fatalf("upsert in a source the module does not own = %v", err)
	}
	if err := acc.Disable("other", "x"); !isCode(err, messages.ErrorIdentitySourceConflict) {
		t.Fatalf("disable in a source the module does not own = %v", err)
	}
	if _, _, err := acc.List("other", 0, 10); !isCode(err, messages.ErrorIdentitySourceConflict) {
		t.Fatalf("list a source the module does not own = %v", err)
	}

	if _, err := acc.Upsert("acme", "corp:1", accounts.Profile{Username: "erin"}); err != nil {
		t.Fatal(err)
	}
	if err := acc.Disable("acme", "corp:1"); err != nil {
		t.Fatalf("disable an ordinary user = %v", err)
	}
	if _, err := acc.Upsert("acme", "corp:1", accounts.Profile{Username: "erin.e"}); err != nil {
		t.Fatalf("rename an ordinary user = %v", err)
	}
	page, next, err := acc.List("acme", 0, 10)
	if err != nil || next != 0 || len(page) != 2 || !page[0].Protected || page[1].Protected || !page[1].Disabled || page[1].Username != "erin.e" {
		t.Fatalf("list = %+v next=%d err=%v", page, next, err)
	}
	if err := acc.Enable("acme", "corp:1"); err != nil {
		t.Fatal(err)
	}
}

// A source belongs to one module; a module that declares another's source is
// refused, and the sign-in of an unlinked identity is refused when the site
// creates no accounts.
func TestIdentitySourcesAreExclusiveAndProvisioningIsTheSites(t *testing.T) {
	first := newFakeIdentity("fakeid")
	second := newFakeIdentity("otherid")
	testenv.NewOnDiskConfigured(t, func(cfg *app.Config) {
		cfg.Extensions = app.Extensions{Modules: []app.Module{first, second}}
	})
	var pe *messages.ProductError
	if !errors.As(second.declareErr, &pe) || pe.Code() != messages.ErrorIdentitySourceConflict {
		t.Fatalf("a second module declaring acme = %v", second.declareErr)
	}
	if err := first.host.DeclareIdentitySources("late"); !errors.Is(err, app.ErrHostClosed) {
		t.Fatalf("declaring after Init = %v, want ErrHostClosed", err)
	}

	m := newFakeIdentity("fakeid")
	e := identityEnv(t, m, func(cfg *app.Config) { cfg.AuthExternalProvision = serverconfig.ProvisionExisting })
	c := browser(t)
	c.CheckRedirect = func(req *http.Request, _ []*http.Request) error {
		if strings.HasSuffix(req.URL.Path, "/x/fakeid/start") {
			q := req.URL.Query()
			q.Set("subject", "stranger")
			q.Set("username", "stranger")
			req.URL.RawQuery = q.Encode()
		}
		if req.URL.Path == "/login" {
			return http.ErrUseLastResponse
		}
		return nil
	}
	status, location, _ := get(t, c, e.URL()+"/api/v1/auth/sign-in/start?source=acme")
	if status != http.StatusFound || location != "/login" {
		t.Fatalf("an unlinked sign-in under provision: existing = %d %q", status, location)
	}
	if code, _ := refusalOf(t, e, c); code != messages.ErrorIdentityNotProvisioned {
		t.Fatalf("the sign-in page shows %q under provision: existing", code)
	}
	if _, _, err := e.Store().InTenant(store.DefaultTenantID).LinkedAccount("acme", "stranger"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("an account was created: %v", err)
	}
}
