// Package accounts holds the rules for accounts reached through external
// identities (ADR 0085): which extension owns an identity source, what a sign-in
// through a source does (find the linked account, or create one when the site
// provisions accounts), and what an identity connector may do to the accounts
// of its sources. Administrators are out of a connector's reach; the store
// enforces that in the transaction that writes. The package keeps no state
// beyond the source owners its Registry records while the extensions start;
// reads and writes go through the narrow Store it declares.
package accounts

import (
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"gpuworks.ai/gpuworks/internal/server/displayname"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/serverconfig"
)

// TicketTTL is how long a sign-in ticket can be redeemed (ADR 0085 decision 3).
const TicketTTL = 60 * time.Second

// MaxPage bounds one page of Accounts.List.
const MaxPage = 500

// Profile is what an identity connector says about a user. It names no role:
// an external identity never makes anyone an administrator.
//
// DisplayName is what the person is called (ADR 0135): stored when the core
// creates the account, and written by Upsert when it changed ("" clears it).
// Surrounding white space is trimmed, and it is at most 128 characters of
// text without control characters (package displayname). It is never unique
// and never used to find an account. Email is checked and not stored.
type Profile struct {
	Username    string
	DisplayName string
	Email       string
}

// Account is one account linked through a source, as its connector sees it.
type Account struct {
	Subject  string
	UserID   uint
	Username string
	// DisplayName is the account's display name, "" for none.
	DisplayName string
	// Protected says the account is an administrator: the connector cannot
	// disable, enable, rename or sign it out.
	Protected bool
	Disabled  bool
}

// User is an account as the rules need it.
type User struct {
	ID          uint
	Username    string
	DisplayName string
	// Admin: role admin, the local administrators among them.
	Admin    bool
	Disabled bool
	// SignInRefusal is the product error a sign-in to the account is refused
	// with as it was read (USER_DISABLED, or ACCOUNT_LOCKED naming the lock,
	// ADR 0100 decision 1), nil when it may sign in. The store decides it;
	// the rules only pass it on.
	SignInRefusal error
}

// ErrNotLinked: no account is linked to the external identity.
var ErrNotLinked = errors.New("no account is linked to the external identity")

// Store is what the rules read and write, in one tenant: a source's subjects
// and the usernames are that tenant's (ADR 0094). LinkedAccount answers ErrNotLinked
// for an identity without a link; every other refusal is a
// *messages.ProductError carrying the code a connector reads
// (EXTERNAL_IDENTITY_NOT_FOUND, EXTERNAL_IDENTITY_TAKEN,
// EXTERNAL_IDENTITY_INVALID, IDENTITY_PROTECTED_USER or
// IDENTITY_USERNAME_TAKEN). A disabled or locked account is refused by
// SignIn with the User's SignInRefusal, not by the Store. The writes through a source refuse an administrator in the
// transaction that writes, so an account promoted a moment earlier is never
// written as an ordinary one.
type Store interface {
	// Tenant is the id of the tenant the store reads and writes in, and In
	// the same store in another tenant. In reads nothing: a tenant that does
	// not exist has no linked accounts, and CreateExternalUser refuses it.
	Tenant() uint
	In(tenant uint) Store
	LinkedAccount(source, subject string) (u User, linkID uint, err error)
	// CreateExternalUser creates the account with the display name, already
	// through displayname.Clean. A tenant that does not exist is
	// TENANT_NOT_FOUND and a disabled one TENANT_DISABLED, both decided in
	// the transaction that would create the account.
	CreateExternalUser(username, displayName, source, subject string) (u User, linkID uint, err error)
	RenameLinkedAccount(source, subject, username string) (User, error)
	// SetLinkedAccountDisplayName writes the linked account's display name,
	// already through displayname.Clean; an administrator is
	// IDENTITY_PROTECTED_USER, as for a rename.
	SetLinkedAccountDisplayName(source, subject, displayName string) (User, error)
	DisableLinkedAccount(source, subject string) (User, error)
	EnableLinkedAccount(source, subject string) (User, error)
	// LockLinkedAccount locks the linked account for reason (policy or
	// security) until until, or until it is unlocked when nil;
	// UnlockLinkedAccount unlocks it (ADR 0100 decision 6). A reason the
	// connector may not write, and a lock an administrator wrote, are
	// STATE_REASON_INVALID; an end not after now ACCOUNT_LOCK_UNTIL_INVALID.
	LockLinkedAccount(source, subject, reason string, until *time.Time) (User, error)
	UnlockLinkedAccount(source, subject string) (User, error)
	// RevokeLinkedAccountSessions answers the account and how many of its
	// sessions ended.
	RevokeLinkedAccountSessions(source, subject string) (u User, ended int, err error)
	// AccountsBySource pages through the accounts linked through source in
	// link order: those after the link id after, at most limit; next is the
	// after of the next page, 0 after the last.
	AccountsBySource(source string, after uint, limit int) (accounts []Account, next uint, err error)
	// IssueSignInTicket records the store's tenant in the ticket: redeeming it
	// signs in there.
	IssueSignInTicket(userID, linkID uint, source, handle string, ttl time.Duration) (string, error)
}

var sourceName = regexp.MustCompile(`^[a-z][a-z0-9_]{1,31}$`)

// Registry records which extension owns each identity source
// (user_identities.source) and hands each extension its Accounts. Sources are
// declared while the extensions start, before any request; afterwards the
// registry is only read, except for the sign-in pages of the entries
// (SetSignInTenants), which may change at any time.
type Registry struct {
	st          Store
	provision   string
	provisionFn func() string
	owner       map[string]string
	entries     []Offered
	pages       signInPages
	log         *slog.Logger
}

// NewRegistry is the registry of a server over st, which is in the tenant
// every Accounts starts in (the default tenant), whose site policy for unlinked
// identities is provision (server.yaml auth.external.provision; empty is
// serverconfig.ProvisionAuto). Every account a connector changes is logged to
// log (nil logs nothing).
func NewRegistry(st Store, provision string, log *slog.Logger) *Registry {
	if provision == "" {
		provision = serverconfig.ProvisionAuto
	}
	return &Registry{st: st, provision: provision, owner: map[string]string{}, log: log}
}

// SetProvisionReader supplies a live reader of auth.external.provision so a
// cluster member follows the replicated auth_policy setting without restart.
func (r *Registry) SetProvisionReader(read func() string) {
	r.provisionFn = read
}

func (r *Registry) currentProvision() string {
	if r.provisionFn != nil {
		if p := r.provisionFn(); p != "" {
			return p
		}
	}
	return r.provision
}

// Declare claims sources for owner. A name belongs to one owner; claiming one
// another owner claimed is IDENTITY_SOURCE_CONFLICT, and nothing is claimed.
func (r *Registry) Declare(owner string, sources ...string) error {
	for _, s := range sources {
		if !sourceName.MatchString(s) {
			return fmt.Errorf("extension %s: identity source %q does not match [a-z][a-z0-9_]{1,31}", owner, s)
		}
		if prev, ok := r.owner[s]; ok && prev != owner {
			return messages.NewProductError(messages.ErrorIdentitySourceConflict,
				fmt.Sprintf("identity source %s belongs to extension %s", s, prev), map[string]any{"source": s})
		}
	}
	for _, s := range sources {
		r.owner[s] = owner
	}
	return nil
}

// Declared reports whether any extension declared a source.
func (r *Registry) Declared() bool { return len(r.owner) > 0 }

// Owns reports whether owner declared source.
func (r *Registry) Owns(owner, source string) bool { return r.owner[source] == owner }

// For is owner's view of the accounts of its sources in the registry's
// tenant, the default one; Accounts.In is the view in another.
func (r *Registry) For(owner string) *Accounts { return &Accounts{owner: owner, r: r, st: r.st} }

// Accounts is one extension's view of the accounts linked through the identity
// sources it declared, in one tenant: the default tenant's from
// app.Host.Accounts, another's from In. Every operation takes a source and refuses one the
// extension does not own (IDENTITY_SOURCE_CONFLICT); none can make an
// administrator, and none can disable, enable, lock, unlock, rename or sign
// one out (IDENTITY_PROTECTED_USER). It is safe for concurrent use; its methods do I/O
// and must not be called from a hook.
type Accounts struct {
	owner string
	r     *Registry
	st    Store
}

// In is a's view in the tenant whose id is tenant (app.Host.TenantBySlug
// answers a tenant's id): every operation of the answer finds, creates and
// changes accounts of that tenant only, and a sign-in through it ends in that
// tenant, whichever tenant's page it began on (ADR 0136 decisions 4 and 6).
// The same subject may be linked to a separate account in each tenant.
//
// In reads nothing and refuses nothing. Creating an account checks the
// tenant in the transaction that writes it: TENANT_NOT_FOUND for an id no
// tenant has, 0 included, and TENANT_DISABLED for a disabled tenant. The
// other operations keep working in a disabled tenant, so a directory sync
// can still disable who left; a sign-in to one is refused.
func (a *Accounts) In(tenant uint) *Accounts {
	return &Accounts{owner: a.owner, r: a.r, st: a.st.In(tenant)}
}

// Actions an account change is logged with.
const (
	actionCreate         = "create"
	actionRename         = "rename"
	actionDisplayName    = "display_name"
	actionDisable        = "disable"
	actionEnable         = "enable"
	actionLock           = "lock"
	actionUnlock         = "unlock"
	actionRevokeSessions = "revoke_sessions"
)

// changed logs a change a connector made to an account, as the account
// administration logs an administrator's (api.logAccountChange): which
// extension, through which source, to which account of which tenant. The subject is never
// logged: it is an identity source's id for a person.
func (a *Accounts) changed(action, source string, target uint) {
	if a.r.log == nil {
		return
	}
	a.r.log.Info("account changed", "action", action, "actor_module", a.owner, "source", source, "target_user_id", target, "tenant_id", a.st.Tenant())
}

func (a *Accounts) owns(source string) error {
	if !a.r.Owns(a.owner, source) {
		return messages.NewProductError(messages.ErrorIdentitySourceConflict,
			fmt.Sprintf("extension %s does not own identity source %s", a.owner, source), map[string]any{"source": source})
	}
	return nil
}

// validProfile checks p and answers it with its display name as it is
// stored (displayname.Clean).
func validProfile(p Profile) (Profile, error) {
	if u := strings.TrimSpace(p.Username); u == "" || u != p.Username || utf8.RuneCountInString(u) > 64 {
		return Profile{}, messages.NewProductError(messages.ErrorExternalIdentityInvalid, "a profile needs a username of 1-64 characters without surrounding spaces", nil)
	}
	if utf8.RuneCountInString(p.Email) > 254 {
		return Profile{}, messages.NewProductError(messages.ErrorExternalIdentityInvalid, "the profile's email is too long", nil)
	}
	if !plainText(p.Username, true) {
		return Profile{}, messages.NewProductError(messages.ErrorExternalIdentityInvalid,
			"a profile's username must be valid text without control or invisible characters", nil)
	}
	if !plainText(p.Email, false) {
		return Profile{}, messages.NewProductError(messages.ErrorExternalIdentityInvalid,
			"a profile's email must be valid text without control characters", nil)
	}
	display, err := displayname.Clean(p.DisplayName)
	if err != nil {
		return Profile{}, messages.NewProductError(messages.ErrorExternalIdentityInvalid,
			fmt.Sprintf("a profile's display name must be valid text of at most %d characters without control characters", displayname.MaxRunes), nil)
	}
	p.DisplayName = display
	return p, nil
}

// plainText applies the character rules of every text field the console
// accepts (deployment.TextFieldError: valid UTF-8, no control characters).
// For a username it refuses invisible format characters too (zero-width
// spaces and joiners, direction marks), so a connector cannot create an
// account whose name looks like another's in the user list. A display name
// keeps them (package displayname): they are how combined emoji and some
// scripts (a Persian name's zero-width non-joiner) are written, and
// refusing them would keep those people from ever signing in.
func plainText(v string, username bool) bool {
	if !utf8.ValidString(v) {
		return false
	}
	for _, r := range v {
		if unicode.IsControl(r) || (username && unicode.Is(unicode.Cf, r)) {
			return false
		}
	}
	return true
}

// Outcome is SignIn's answer as a SignInOutcome: a ticket, or the
// refusal the sign-in page shows. A product error whose code is a sign-in refusal is
// shown as it is; any other error is shown as SERVICE_UNAVAILABLE.
func (a *Accounts) Outcome(source, subject string, p Profile, handle string) SignInOutcome {
	ticket, err := a.SignIn(source, subject, p, handle)
	return outcomeOf(source, ticket, err)
}

// OutcomeWithoutProvisioning is SignInWithoutProvisioning's answer as a
// SignInOutcome, for app.Host.FinishSignIn.
func (a *Accounts) OutcomeWithoutProvisioning(source, subject string, p Profile, handle string) SignInOutcome {
	ticket, err := a.SignInWithoutProvisioning(source, subject, p, handle)
	return outcomeOf(source, ticket, err)
}

// outcomeOf is the outcome of a sign-in through source that answered ticket
// or err.
func outcomeOf(source, ticket string, err error) SignInOutcome {
	if err == nil {
		return SignInOutcome{source: source, ticket: ticket}
	}
	var pe *messages.ProductError
	if errors.As(err, &pe) && messages.IsSignInRefusal(pe.Code()) {
		return SignInOutcome{source: source, refusal: pe.Code(), params: pe.Params(), err: err}
	}
	return SignInOutcome{source: source, refusal: messages.ErrorServiceUnavailable, err: err}
}

// refused is the outcome of a sign-in the connector could not verify at its
// identity source: IDENTITY_SIGN_IN_FAILED, naming the source and the label
// the sign-in page shows for it.
func refused(source, label string, cause error) SignInOutcome {
	return SignInOutcome{source: source, refusal: messages.ErrorIdentitySignInFailed,
		params: map[string]any{"source": source, "label": label}, err: cause}
}

// SignIn is a verified sign-in through source: the core finds the account
// linked to subject, or creates one when the site provisions accounts
// (auth.external.provision: auto), and answers a one-time ticket bound to
// handle, the browser binding the core gave the connector's start route. The
// connector then sends the browser to /api/v1/auth/complete?ticket=<ticket>.
// An account is never found by username or email, and a sign-in never renames
// one: the username changes only through Upsert.
func (a *Accounts) SignIn(source, subject string, p Profile, handle string) (string, error) {
	return a.signIn(source, subject, p, handle, a.r.currentProvision() != serverconfig.ProvisionExisting)
}

// SignInWithoutProvisioning is SignIn for an identity that is linked
// already: an identity linked to no account is IDENTITY_NOT_PROVISIONED
// whatever auth.external.provision says, and nothing but the ticket is
// written (ADR 0135 decision 6). A connector ends in it when it must not
// create accounts now, such as while its availability is read-only; a
// linked account is served as SignIn serves it.
func (a *Accounts) SignInWithoutProvisioning(source, subject string, p Profile, handle string) (string, error) {
	return a.signIn(source, subject, p, handle, false)
}

// signIn is SignIn, creating the account of an identity linked to none only
// when provision is set.
func (a *Accounts) signIn(source, subject string, p Profile, handle string, provision bool) (string, error) {
	if err := a.owns(source); err != nil {
		return "", err
	}
	if !validHandle(handle) {
		return "", messages.NewProductError(messages.ErrorIdentityTicketInvalid, "the sign-in did not start at the core's sign-in route", nil)
	}
	p, err := validProfile(p)
	if err != nil {
		return "", err
	}
	u, link, err := a.st.LinkedAccount(source, subject)
	if errors.Is(err, ErrNotLinked) {
		if !provision {
			return "", messages.NewProductError(messages.ErrorIdentityNotProvisioned,
				"no account is linked to this identity, and none is created for it now", map[string]any{"source": source})
		}
		if u, link, err = a.st.CreateExternalUser(p.Username, p.DisplayName, source, subject); err == nil {
			a.changed(actionCreate, source, u.ID)
		} else if raced(err) {
			// A sign-in of the same person that arrived at the same time
			// created the link first: sign in to the account it made.
			// A read that fails is that failure, not the collision.
			switch again, againLink, againErr := a.st.LinkedAccount(source, subject); {
			case againErr == nil:
				u, link, err = again, againLink, nil
			case !errors.Is(againErr, ErrNotLinked):
				err = againErr
			}
		}
	}
	if err != nil {
		return "", err
	}
	if u.SignInRefusal != nil {
		return "", u.SignInRefusal
	}
	return a.st.IssueSignInTicket(u.ID, link, source, handle, TicketTTL)
}

// Upsert is a directory sync of one member: it creates the account linked to
// subject (whatever the provisioning policy says: the directory is the site's
// own) with p's username and display name, or brings the linked account to
// them: a rename when p.Username differs, then a new display name when
// p.DisplayName differs ("" clears it). Renaming an administrator is
// IDENTITY_PROTECTED_USER; an administrator's display name is left as it is,
// without failing the sync, so a directory that names its administrators
// keeps syncing them (ADR 0135 decision 3). Each write is its own
// transaction; when the second fails, the next Upsert finds the first done
// and repeats only the second.
func (a *Accounts) Upsert(source, subject string, p Profile) (Account, error) {
	if err := a.owns(source); err != nil {
		return Account{}, err
	}
	p, err := validProfile(p)
	if err != nil {
		return Account{}, err
	}
	u, _, err := a.st.LinkedAccount(source, subject)
	switch {
	case errors.Is(err, ErrNotLinked):
		if u, _, err = a.st.CreateExternalUser(p.Username, p.DisplayName, source, subject); err != nil {
			return Account{}, err
		}
		a.changed(actionCreate, source, u.ID)
	case err != nil:
		return Account{}, err
	default:
		if u.Username != p.Username {
			if u, err = a.st.RenameLinkedAccount(source, subject, p.Username); err != nil {
				return Account{}, err
			}
			a.changed(actionRename, source, u.ID)
		}
		if u.DisplayName != p.DisplayName && !u.Admin {
			if u, err = a.st.SetLinkedAccountDisplayName(source, subject, p.DisplayName); err != nil {
				return Account{}, err
			}
			a.changed(actionDisplayName, source, u.ID)
		}
	}
	return Account{Subject: subject, UserID: u.ID, Username: u.Username, DisplayName: u.DisplayName, Protected: u.Admin, Disabled: u.Disabled}, nil
}

// Disable disables the account linked to subject (ADR 0085 decision 7).
func (a *Accounts) Disable(source, subject string) error {
	if err := a.owns(source); err != nil {
		return err
	}
	u, err := a.st.DisableLinkedAccount(source, subject)
	if err != nil {
		return err
	}
	a.changed(actionDisable, source, u.ID)
	return nil
}

// Enable enables the account linked to subject again.
func (a *Accounts) Enable(source, subject string) error {
	if err := a.owns(source); err != nil {
		return err
	}
	u, err := a.st.EnableLinkedAccount(source, subject)
	if err != nil {
		return err
	}
	a.changed(actionEnable, source, u.ID)
	return nil
}

// Lock locks the account linked to subject (ADR 0100 decision 6): its
// sessions end and its sign-in and platform tokens are refused with
// ACCOUNT_LOCKED until until, or until it is unlocked when until is nil,
// while its inference API keys keep working. reason is policy (a site rule)
// or security (suspected leaked credentials); admin says an administrator
// locked the account, so a connector writing it is STATE_REASON_INVALID.
// An administrator is IDENTITY_PROTECTED_USER, as for Disable.
func (a *Accounts) Lock(source, subject string, until *time.Time, reason string) error {
	if err := a.owns(source); err != nil {
		return err
	}
	u, err := a.st.LockLinkedAccount(source, subject, reason, until)
	if err != nil {
		return err
	}
	a.changed(actionLock, source, u.ID)
	return nil
}

// Unlock unlocks the account linked to subject. A lock an administrator
// wrote (reason admin) is the administrator's: unlocking it, or locking
// over it with Lock, is STATE_REASON_INVALID with reason admin.
func (a *Accounts) Unlock(source, subject string) error {
	if err := a.owns(source); err != nil {
		return err
	}
	u, err := a.st.UnlockLinkedAccount(source, subject)
	if err != nil {
		return err
	}
	a.changed(actionUnlock, source, u.ID)
	return nil
}

// RevokeSessions ends every management session of the account linked to
// subject, as a sign-out at the identity source asks. It answers how many
// ended.
func (a *Accounts) RevokeSessions(source, subject string) (int, error) {
	if err := a.owns(source); err != nil {
		return 0, err
	}
	u, n, err := a.st.RevokeLinkedAccountSessions(source, subject)
	if err != nil {
		return 0, err
	}
	a.changed(actionRevokeSessions, source, u.ID)
	return n, nil
}

// List pages through the accounts linked through source, for a full
// directory sync's reconciliation. cursor is 0 for the first page and then
// the next List answered; next is 0 after the last page.
func (a *Accounts) List(source string, cursor uint, limit int) (accounts []Account, next uint, err error) {
	if err := a.owns(source); err != nil {
		return nil, 0, err
	}
	if limit <= 0 || limit > MaxPage {
		return nil, 0, messages.NewProductError(messages.ErrorAccountsPageLimitInvalid,
			fmt.Sprintf("a page of accounts holds 1 to %d accounts, not %d", MaxPage, limit), map[string]any{"limit": limit, "max": MaxPage})
	}
	return a.st.AccountsBySource(source, cursor, limit)
}

// raced reports whether a create was refused because the link, or the
// username it asked for, came into being meanwhile.
func raced(err error) bool {
	var pe *messages.ProductError
	return errors.As(err, &pe) && (pe.Code() == messages.ErrorExternalIdentityTaken || pe.Code() == messages.ErrorIdentityUsernameTaken)
}

// validHandle: a handle the core minted is 64 lowercase hex characters.
func validHandle(h string) bool {
	if len(h) != 64 {
		return false
	}
	for i := 0; i < len(h); i++ {
		c := h[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}
