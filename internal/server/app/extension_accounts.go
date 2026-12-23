package app

import (
	"errors"
	"net/http"
	"time"

	"gpuworks.ai/gpuworks/internal/server/accounts"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// SignInEntry is a sign-in option a module offers on the sign-in page:
// a button that sends the browser through the core's
// /api/v1/auth/sign-in/start to Start, one of the module's AccessPublic GET
// routes marked SignIn. The routes its identity source calls back are the
// module's AccessPublic routes marked SignIn too: a platform limit keeps them
// served. Label is shown as is. Icon is reserved: it is passed through to the
// sign-in options, and the console does not show it.
type SignInEntry struct {
	Source string
	Label  string
	Icon   string
	Start  string
}

// Accounts is the module's handle on the accounts of the identity sources it
// declared (package accounts), in the default tenant; Accounts().In(tenant)
// is the same handle in another tenant. It may be called at any time; its operations
// refuse sources the module did not declare while Init ran.
func (h *Host) Accounts() *accounts.Accounts { return h.reg.accounts.For(h.name) }

// CompleteSignIn ends a connector's callback for a sign-in it verified: the
// core finds or creates the account (Accounts().SignIn), then sends the
// browser to the core's completion with the ticket, or to the sign-in page
// with the refusal, which the page shows (ADR 0085 decision 6). The browser
// ends where FinishSignIn of Accounts().Outcome sends it. A callback ends in
// exactly one of CompleteSignIn, FinishSignIn or RefuseSignIn and writes
// nothing after it. It signs in to the default tenant; a sign-in to another
// ends in FinishSignIn with the outcome of Accounts().In(tenant).
func (h *Host) CompleteSignIn(w http.ResponseWriter, r *http.Request, source, subject string, p accounts.Profile, handle string) {
	h.finishSignIn(w, r, source, h.Accounts().Outcome(source, subject, p, handle))
}

// FinishSignIn ends a connector's callback with an outcome the core computed
// for the module: Accounts().Outcome, which creates the account of an
// unlinked identity when the site provisions accounts, or
// Accounts().OutcomeWithoutProvisioning, which never does (ADR 0135 decision
// 6), each in the tenant of the handle it was asked of: the outcome of
// Accounts().In(tenant).Outcome signs in to that tenant (ADR 0136 decision
// 6). The browser goes to the core's completion with the ticket, or to the
// sign-in page it began on with the refusal, as CompleteSignIn sends it. A connector
// that must not create accounts now, such as while its availability is
// read-only, picks the outcome by the availability it reads; the core does
// not judge that for it. A callback ends in exactly one of CompleteSignIn,
// FinishSignIn or RefuseSignIn and writes nothing after it.
//
// Only package accounts makes an outcome, so its ticket, refusal and params
// are the core's. An outcome computed for another source than source, the
// zero outcome, or a source the module did not declare is logged, and the
// browser lands on the sign-in page with SERVICE_UNAVAILABLE, naming no
// source.
func (h *Host) FinishSignIn(w http.ResponseWriter, r *http.Request, source string, out accounts.SignInOutcome) {
	if !h.reg.accounts.Owns(h.name, source) || out.Source() != source {
		if h.log != nil {
			h.log.Error("an extension finished a sign-in with an outcome that is not its source's",
				"source", source, "outcome_source", out.Source())
		}
		out = accounts.SignInOutcome{}
	}
	h.finishSignIn(w, r, source, out)
}

// RefuseSignIn ends a connector's callback for a sign-in its identity source
// refused or that did not check out (a state that does not match, an error
// from the source): the browser lands on the sign-in page with
// IDENTITY_SIGN_IN_FAILED, naming the entry's label. cause is logged.
//
// A module refuses only for a source it declared, as every Accounts
// operation does; for another's source the refusal is logged and the browser
// lands on the sign-in page with SERVICE_UNAVAILABLE, naming no source.
func (h *Host) RefuseSignIn(w http.ResponseWriter, r *http.Request, source string, cause error) {
	out, owned := h.reg.accounts.Refusal(h.name, source, cause)
	if h.log != nil {
		switch {
		case !owned:
			// The outcome carries no error, so the finisher does not log the
			// same event again as a failed sign-in.
			h.log.Error("an extension refused a sign-in through an identity source it did not declare", "source", source, "err", cause)
		case cause != nil:
			h.log.Info("an identity source refused a sign-in", "source", source, "err", cause)
		}
	}
	h.finishSignIn(w, r, source, out)
}

func (h *Host) finishSignIn(w http.ResponseWriter, r *http.Request, source string, out accounts.SignInOutcome) {
	finish := h.reg.finish
	if finish == nil {
		// No sign-in source was declared, so the router has no finisher.
		http.Error(w, "this server offers no sign-in through an identity source", http.StatusNotFound)
		return
	}
	finish(w, r, source, out.Ticket(), out.Refusal(), out.Params(), out.Err())
}

// DeclareIdentitySources claims identity source names (user_identities.source)
// for this module. A name belongs to one module; claiming one another module
// claimed is IDENTITY_SOURCE_CONFLICT.
func (h *Host) DeclareIdentitySources(sources ...string) error {
	if h.reg.closed {
		return ErrHostClosed
	}
	return h.reg.accounts.Declare(h.name, sources...)
}

// OfferSignIn puts a sign-in entry on the sign-in page. Its source must be one
// the module declared, Start one of its own AccessPublic GET routes, and the
// entry follows the feature of that route: it is left out while the feature is
// locked or hidden. A source has at most one entry, on every tenant's sign-in
// page unless SetSignInTenants narrows it.
func (h *Host) OfferSignIn(e SignInEntry) error {
	if h.reg.closed {
		return ErrHostClosed
	}
	return h.reg.accounts.Offer(h.name, accounts.Entry{Source: e.Source, Label: e.Label, Icon: e.Icon, Start: e.Start})
}

// SetSignInTenants puts the sign-in entry of source on the sign-in pages of
// the tenants with these slugs only (ADR 0136 decision 4); "default" is
// /login. Until it is called the entry is on every tenant's page; called with
// no slug, it is on none, for a source people reach only from their
// application's home. It may be called at any time, in Init or while serving,
// and replaces what the last call for source said. Each cluster member keeps
// its own answer, so a module calls it on every member, as it does from Init.
//
// It takes slugs because a slug is what a page is named by and never changes:
// one no tenant has yet shows the entry nowhere until the tenant is created.
// It narrows where the button is shown, not who may sign in where: a sign-in
// that starts from a link, or is under way, goes on, and its ticket decides
// the tenant.
//
// A source the module did not declare is IDENTITY_SOURCE_CONFLICT.
func (h *Host) SetSignInTenants(source string, slugs ...string) error {
	return h.reg.accounts.SetSignInTenants(h.name, source, slugs...)
}

// accountStore adapts one tenant of the server store to accounts.Store: the store's rows
// become accounts.User and accounts.Account, a missing link on a read is
// accounts.ErrNotLinked, and the store's refusals become the product codes a
// connector reads.
type accountStore struct {
	all *store.Store
	st  *store.TenantStore
}

// newAccountStore is the account store in the default tenant, where a
// module's Accounts starts.
func newAccountStore(st *store.Store) accountStore {
	return accountStore{all: st, st: st.InTenant(store.DefaultTenantID)}
}

func (s accountStore) Tenant() uint { return uint(s.st.Tenant()) }

func (s accountStore) In(tenant uint) accounts.Store {
	return accountStore{all: s.all, st: s.all.InTenant(store.TenantID(tenant))}
}

// accountUser is u as the account rules see it, its state read once at now
// through the store's one decision (ADR 0100 decision 7).
func accountUser(u *store.User) accounts.User {
	now := time.Now().UTC()
	state := store.AccountStateOf(u, now)
	out := accounts.User{ID: u.ID, Username: u.Username, DisplayName: u.DisplayName, Admin: u.IsAdmin(), Disabled: state.State == store.AccountDisabled}
	if pe, refused := store.AccountRefusalError(store.AccountRefusalWithLock(u, store.AccountUseSignIn, now)); refused {
		out.SignInRefusal = pe
	}
	return out
}

func (s accountStore) LinkedAccount(source, subject string) (accounts.User, uint, error) {
	u, link, err := s.st.LinkedAccount(source, subject)
	if errors.Is(err, store.ErrNotFound) {
		return accounts.User{}, 0, accounts.ErrNotLinked
	}
	if err != nil {
		return accounts.User{}, 0, err
	}
	return accountUser(u), link.ID, nil
}

func (s accountStore) CreateExternalUser(username, displayName, source, subject string) (accounts.User, uint, error) {
	u, link, err := s.st.CreateNamedExternalUser(username, displayName, source, subject)
	if err != nil {
		return accounts.User{}, 0, accountError(err, username)
	}
	return accountUser(u), link.ID, nil
}

func (s accountStore) RenameLinkedAccount(source, subject, username string) (accounts.User, error) {
	u, err := s.st.RenameLinkedAccount(source, subject, username)
	if err != nil {
		return accounts.User{}, accountError(err, username)
	}
	return accountUser(u), nil
}

func (s accountStore) SetLinkedAccountDisplayName(source, subject, displayName string) (accounts.User, error) {
	u, err := s.st.SetLinkedAccountDisplayName(source, subject, displayName)
	if err != nil {
		return accounts.User{}, accountError(err, "")
	}
	return accountUser(u), nil
}

func (s accountStore) DisableLinkedAccount(source, subject string) (accounts.User, error) {
	u, err := s.st.DisableLinkedAccount(source, subject)
	if err != nil {
		return accounts.User{}, accountError(err, "")
	}
	return accountUser(u), nil
}

func (s accountStore) EnableLinkedAccount(source, subject string) (accounts.User, error) {
	u, err := s.st.EnableLinkedAccount(source, subject)
	if err != nil {
		return accounts.User{}, accountError(err, "")
	}
	return accountUser(u), nil
}

func (s accountStore) LockLinkedAccount(source, subject, reason string, until *time.Time) (accounts.User, error) {
	u, err := s.st.LockLinkedAccount(source, subject, reason, until)
	if err != nil {
		return accounts.User{}, accountLockError(err, reason, until)
	}
	return accountUser(u), nil
}

func (s accountStore) UnlockLinkedAccount(source, subject string) (accounts.User, error) {
	u, err := s.st.UnlockLinkedAccount(source, subject)
	if err != nil {
		return accounts.User{}, accountLockError(err, "", nil)
	}
	return accountUser(u), nil
}

// accountLockError is accountError with the codes of a lock: a reason the
// extension may not write, a lock an administrator wrote, an end not after
// now.
func accountLockError(err error, reason string, until *time.Time) error {
	switch {
	case errors.Is(err, store.ErrAdminLockInForce):
		return messages.WrapProductError(messages.ErrorStateReasonInvalid,
			"an administrator locked this account; an extension cannot change that lock", map[string]any{"reason": store.LockReasonAdmin}, err)
	case errors.Is(err, store.ErrStateReasonInvalid):
		return messages.WrapProductError(messages.ErrorStateReasonInvalid,
			"an extension locks with policy or security", map[string]any{"reason": reason}, err)
	case errors.Is(err, store.ErrLockUntilInvalid):
		return messages.WrapProductError(messages.ErrorAccountLockUntilInvalid,
			"until must be after now", map[string]any{"until": until.UTC().Format(time.RFC3339Nano)}, err)
	}
	return accountError(err, "")
}

func (s accountStore) RevokeLinkedAccountSessions(source, subject string) (accounts.User, int, error) {
	u, n, err := s.st.RevokeLinkedAccountSessions(source, subject)
	if err != nil {
		return accounts.User{}, 0, accountError(err, "")
	}
	return accountUser(u), n, nil
}

func (s accountStore) AccountsBySource(source string, after uint, limit int) ([]accounts.Account, uint, error) {
	rows, next, err := s.st.AccountsBySource(source, after, limit)
	if err != nil {
		return nil, 0, accountError(err, "")
	}
	out := make([]accounts.Account, len(rows))
	for i, r := range rows {
		out[i] = accounts.Account{Subject: r.Subject, UserID: r.UserID, Username: r.Username, DisplayName: r.DisplayName, Protected: r.Protected, Disabled: r.Disabled}
	}
	return out, next, nil
}

func (s accountStore) IssueSignInTicket(userID, linkID uint, source, handle string, ttl time.Duration) (string, error) {
	// The ticket records the tenant, where its redemption signs in.
	return s.st.IssueSignInTicket(userID, linkID, source, handle, ttl)
}

// accountError turns the store's account errors into the product errors a
// connector reads; other errors pass through.
func accountError(err error, username string) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, store.ErrTenantDisabled):
		return messages.TenantDisabled()
	case errors.Is(err, store.ErrTenantNotFound):
		return messages.WrapProductError(messages.ErrorTenantNotFound, "no tenant has this id", nil, err)
	case errors.Is(err, store.ErrNotFound):
		return messages.WrapProductError(messages.ErrorExternalIdentityNotFound, "no account is linked to this identity", nil, err)
	case errors.Is(err, store.ErrProtectedAccount):
		return messages.WrapProductError(messages.ErrorIdentityProtectedUser,
			"an identity connector cannot disable, enable, lock, unlock, rename, set the display name of or sign out an administrator", nil, err)
	case errors.Is(err, store.ErrUsernameTaken):
		return messages.WrapProductError(messages.ErrorIdentityUsernameTaken, "another account already has this username",
			map[string]any{"username": username}, err)
	case errors.Is(err, store.ErrIdentityTaken):
		return messages.WrapProductError(messages.ErrorExternalIdentityTaken, "the external identity is already linked", nil, err)
	case errors.Is(err, store.ErrInvalidIdentity):
		return messages.WrapProductError(messages.ErrorExternalIdentityInvalid, "the source or subject is not a valid external identity", nil, err)
	case errors.Is(err, store.ErrDisplayNameInvalid):
		return messages.WrapProductError(messages.ErrorExternalIdentityInvalid, "the profile's display name is not a valid display name", nil, err)
	}
	return err
}
