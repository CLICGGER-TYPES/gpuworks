package accounts

import (
	"bytes"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/serverconfig"
)

func code(err error) string {
	var pe *messages.ProductError
	if errors.As(err, &pe) {
		return pe.Code()
	}
	return ""
}

// A source belongs to the first owner that declares it: another owner's claim
// is refused with the source named and claims nothing, the same owner may
// declare again, and a name outside the grammar is refused.
func TestARegistryGivesEachSourceOneOwner(t *testing.T) {
	r := NewRegistry(nil, "", nil)
	if r.provision != serverconfig.ProvisionAuto {
		t.Fatalf("default provision = %q", r.provision)
	}
	if err := r.Declare("acme_sso", "acme"); err != nil {
		t.Fatal(err)
	}
	if err := r.Declare("acme_sso", "acme"); err != nil {
		t.Fatalf("declaring its own source again = %v", err)
	}
	var pe *messages.ProductError
	err := r.Declare("other", "beta", "acme")
	if !errors.As(err, &pe) || pe.Code() != messages.ErrorIdentitySourceConflict || pe.Params()["source"] != "acme" {
		t.Fatalf("claiming another owner's source = %v", err)
	}
	if r.Owns("other", "beta") {
		t.Fatal("a refused claim claimed the source declared before the conflict")
	}
	if err := r.Declare("other", "Bad-Name"); err == nil || code(err) != "" {
		t.Fatalf("a source outside the grammar = %v", err)
	}
	if !r.Owns("acme_sso", "acme") || r.Owns("other", "acme") {
		t.Fatal("ownership is not the first claim's")
	}
}

// Every operation refuses a source its owner did not declare before it reads
// or writes anything.
func TestAccountsRefuseAnotherOwnersSource(t *testing.T) {
	st := &fakeStore{}
	r := NewRegistry(st, "", nil)
	if err := r.Declare("first", "acme"); err != nil {
		t.Fatal(err)
	}
	a := r.For("second")
	calls := map[string]func() error{
		"sign-in": func() error {
			_, err := a.SignIn("acme", "s", Profile{Username: "u"}, strings.Repeat("a", 64))
			return err
		},
		"upsert":  func() error { _, err := a.Upsert("acme", "s", Profile{Username: "u"}); return err },
		"disable": func() error { return a.Disable("acme", "s") },
		"enable":  func() error { return a.Enable("acme", "s") },
		"revoke":  func() error { _, err := a.RevokeSessions("acme", "s"); return err },
		"list":    func() error { _, _, err := a.List("acme", 0, 10); return err },
	}
	for name, call := range calls {
		if got := code(call()); got != messages.ErrorIdentitySourceConflict {
			t.Fatalf("%s on another owner's source = %q", name, got)
		}
	}
	if len(st.calls) != 0 {
		t.Fatalf("the store was asked %v", st.calls)
	}
}

// A sign-in needs a handle the core minted and a username without
// surrounding spaces; both are refused before the store is asked.
func TestASignInChecksItsHandleAndProfileFirst(t *testing.T) {
	r := NewRegistry(nil, "", nil)
	if err := r.Declare("first", "acme"); err != nil {
		t.Fatal(err)
	}
	a := r.For("first")
	for _, h := range []string{"", strings.Repeat("a", 63), strings.Repeat("A", 64), strings.Repeat("g", 64)} {
		if _, err := a.SignIn("acme", "s", Profile{Username: "u"}, h); code(err) != messages.ErrorIdentityTicketInvalid {
			t.Fatalf("handle %q = %v", h, err)
		}
	}
	for _, p := range []Profile{{}, {Username: " u"}, {Username: strings.Repeat("x", 65)}, {Username: "u", Email: strings.Repeat("e", 255)}} {
		if _, err := a.SignIn("acme", "s", p, strings.Repeat("a", 64)); code(err) != messages.ErrorExternalIdentityInvalid {
			t.Fatalf("profile %+v = %v", p, err)
		}
	}
	for _, limit := range []int{0, -1, MaxPage + 1} {
		_, _, err := a.List("acme", 0, limit)
		var pe *messages.ProductError
		if !errors.As(err, &pe) || pe.Code() != messages.ErrorAccountsPageLimitInvalid || pe.Params()["limit"] != limit || pe.Params()["max"] != MaxPage {
			t.Fatalf("a page of %d = %v", limit, err)
		}
	}
}

// fakeStore answers from linked (by subject) and records the calls it got;
// err, when set, is every write's answer. A write on an unlinked subject is
// refused as the core refuses it (EXTERNAL_IDENTITY_NOT_FOUND). raced holds
// the accounts another sign-in links while a create is refused with err;
// rereadErr, when set, is what a read after a refused create answers.
type fakeStore struct {
	linked    map[string]User
	raced     map[string]User
	err       error
	rereadErr error
	// linkErr fails every LinkedAccount read.
	linkErr error
	calls   []string
	// created is the display name of the last account created.
	created string
	// tenant is the store's tenant, 1 when unset, and others are its views
	// of other tenants.
	tenant uint
	others map[uint]*fakeStore
}

func (f *fakeStore) Tenant() uint { return max(f.tenant, 1) }

func (f *fakeStore) In(tenant uint) Store {
	if o := f.others[tenant]; o != nil {
		return o
	}
	return &fakeStore{tenant: tenant}
}

func (f *fakeStore) find(subject string) (User, error) {
	if f.err != nil {
		return User{}, f.err
	}
	u, ok := f.linked[subject]
	if !ok {
		return User{}, messages.NewProductError(messages.ErrorExternalIdentityNotFound, "no account is linked to this identity", nil)
	}
	return u, nil
}

func (f *fakeStore) LinkedAccount(_, subject string) (User, uint, error) {
	f.calls = append(f.calls, "linked")
	if f.linkErr != nil {
		return User{}, 0, f.linkErr
	}
	if f.rereadErr != nil && slices.Contains(f.calls, "create") {
		return User{}, 0, f.rereadErr
	}
	u, ok := f.linked[subject]
	if !ok {
		return User{}, 0, ErrNotLinked
	}
	return u, u.ID + 100, nil
}

func (f *fakeStore) CreateExternalUser(username, displayName, _, subject string) (User, uint, error) {
	f.calls = append(f.calls, "create")
	if f.err != nil {
		if u, ok := f.raced[subject]; ok {
			f.linked[subject] = u
		}
		return User{}, 0, f.err
	}
	f.created = displayName
	return User{ID: 9, Username: username, DisplayName: displayName}, 109, nil
}

// SetLinkedAccountDisplayName refuses an administrator, as the core does
// (IDENTITY_PROTECTED_USER), and otherwise answers the account renamed.
func (f *fakeStore) SetLinkedAccountDisplayName(_, subject, displayName string) (User, error) {
	f.calls = append(f.calls, "display_name:"+displayName)
	u, err := f.find(subject)
	if err != nil {
		return User{}, err
	}
	if u.Admin {
		return User{}, messages.NewProductError(messages.ErrorIdentityProtectedUser, "protected", nil)
	}
	u.DisplayName = displayName
	f.linked[subject] = u
	return u, nil
}

// RenameLinkedAccount refuses an administrator, as the core does
// (IDENTITY_PROTECTED_USER), and otherwise answers the account renamed.
func (f *fakeStore) RenameLinkedAccount(_, subject, username string) (User, error) {
	f.calls = append(f.calls, "rename")
	u, err := f.find(subject)
	if err != nil {
		return User{}, err
	}
	if u.Admin {
		return User{}, messages.NewProductError(messages.ErrorIdentityProtectedUser, "protected", nil)
	}
	u.Username = username
	f.linked[subject] = u
	return u, nil
}

func (f *fakeStore) DisableLinkedAccount(_, subject string) (User, error) {
	f.calls = append(f.calls, "disable")
	return f.find(subject)
}

func (f *fakeStore) EnableLinkedAccount(_, subject string) (User, error) {
	f.calls = append(f.calls, "enable")
	return f.find(subject)
}

// LockLinkedAccount refuses, as the core does, a reason a connector may
// not write (admin, or one outside the set) before it reads the link.
func (f *fakeStore) LockLinkedAccount(_, subject, reason string, _ *time.Time) (User, error) {
	f.calls = append(f.calls, "lock:"+reason)
	if reason != "policy" && reason != "security" {
		return User{}, messages.NewProductError(messages.ErrorStateReasonInvalid, "an extension locks with policy or security", map[string]any{"reason": reason})
	}
	return f.find(subject)
}

func (f *fakeStore) UnlockLinkedAccount(_, subject string) (User, error) {
	f.calls = append(f.calls, "unlock")
	return f.find(subject)
}

func (f *fakeStore) RevokeLinkedAccountSessions(_, subject string) (User, int, error) {
	f.calls = append(f.calls, "revoke")
	u, err := f.find(subject)
	if err != nil {
		return User{}, 0, err
	}
	return u, 2, nil
}

func (f *fakeStore) AccountsBySource(string, uint, int) ([]Account, uint, error) {
	f.calls = append(f.calls, "list")
	return nil, 0, f.err
}

func (f *fakeStore) IssueSignInTicket(_, _ uint, _, _ string, ttl time.Duration) (string, error) {
	f.calls = append(f.calls, "ticket")
	if ttl != TicketTTL {
		return "", errors.New("wrong lifetime")
	}
	return "ticket", nil
}

// A directory sync creates the account of an unlinked member whatever the
// provisioning policy, renames a linked one only when the name changed, and
// passes the store's refusal of an administrator on.
func TestAnUpsertCreatesOrRenames(t *testing.T) {
	st := &fakeStore{linked: map[string]User{"corp:1": {ID: 1, Username: "alice"}, "boss": {ID: 2, Username: "admin", Admin: true}}}
	r := NewRegistry(st, serverconfig.ProvisionExisting, nil)
	if err := r.Declare("m", "acme"); err != nil {
		t.Fatal(err)
	}
	a := r.For("m")
	if got, err := a.Upsert("acme", "corp:new", Profile{Username: "dave"}); err != nil || got.Username != "dave" || strings.Join(st.calls, ",") != "linked,create" {
		t.Fatalf("upsert of an unlinked member = %+v %v, calls %v", got, err, st.calls)
	}
	st.calls = nil
	if _, err := a.Upsert("acme", "corp:1", Profile{Username: "alice"}); err != nil || strings.Join(st.calls, ",") != "linked" {
		t.Fatalf("upsert without a change = %v, calls %v", err, st.calls)
	}
	st.calls = nil
	if got, err := a.Upsert("acme", "corp:1", Profile{Username: "alice.a"}); err != nil || got.Username != "alice.a" || strings.Join(st.calls, ",") != "linked,rename" {
		t.Fatalf("upsert with a new name = %+v %v, calls %v", got, err, st.calls)
	}
	if got, err := a.Upsert("acme", "boss", Profile{Username: "admin"}); err != nil || !got.Protected {
		t.Fatalf("an administrator's unchanged upsert = %+v %v", got, err)
	}
	protected := messages.NewProductError(messages.ErrorIdentityProtectedUser, "protected", nil)
	st.err = protected
	if _, err := a.Upsert("acme", "boss", Profile{Username: "renamed"}); !errors.Is(err, protected) {
		t.Fatalf("renaming an administrator = %v", err)
	}
}

// Every account a connector changes is logged once, after the write, with the
// action, the extension, the source and the account, and never the subject;
// a read, an unchanged upsert, a sign-in of a linked account and a refused
// write log nothing.
func TestConnectorAccountChangesAreLoggedWithoutTheSubject(t *testing.T) {
	var buf bytes.Buffer
	log := slog.New(slog.NewTextHandler(&buf, nil))
	st := &fakeStore{linked: map[string]User{"corp:secret-1": {ID: 1, Username: "alice"}}}
	r := NewRegistry(st, serverconfig.ProvisionAuto, log)
	if err := r.Declare("acme_sso", "acme"); err != nil {
		t.Fatal(err)
	}
	a := r.For("acme_sso")
	handle := strings.Repeat("a", 64)
	lines := func() []string {
		out := strings.Split(strings.TrimSpace(buf.String()), "\n")
		buf.Reset()
		if len(out) == 1 && out[0] == "" {
			return nil
		}
		return out
	}
	expect := func(step, action string, target uint) {
		t.Helper()
		got := lines()
		want := fmt.Sprintf(`msg="account changed" action=%s actor_module=acme_sso source=acme target_user_id=%d tenant_id=1`, action, target)
		if len(got) != 1 || !strings.HasSuffix(got[0], want) {
			t.Fatalf("%s logged %q, want one line ending %q", step, got, want)
		}
	}

	if _, err := a.SignIn("acme", "corp:secret-new", Profile{Username: "carol"}, handle); err != nil {
		t.Fatal(err)
	}
	expect("a sign-in that creates an account", actionCreate, 9)
	if _, err := a.SignIn("acme", "corp:secret-1", Profile{Username: "alice"}, handle); err != nil {
		t.Fatal(err)
	}
	if got := lines(); got != nil {
		t.Fatalf("a linked sign-in logged %q", got)
	}
	if _, err := a.Upsert("acme", "corp:secret-2", Profile{Username: "dave"}); err != nil {
		t.Fatal(err)
	}
	expect("an upsert that creates", actionCreate, 9)
	if _, err := a.Upsert("acme", "corp:secret-1", Profile{Username: "alice.a"}); err != nil {
		t.Fatal(err)
	}
	expect("an upsert that renames", actionRename, 1)
	if _, err := a.Upsert("acme", "corp:secret-1", Profile{Username: "alice.a"}); err != nil {
		t.Fatal(err)
	}
	if got := lines(); got != nil {
		t.Fatalf("an unchanged upsert logged %q", got)
	}
	if err := a.Disable("acme", "corp:secret-1"); err != nil {
		t.Fatal(err)
	}
	expect("disable", actionDisable, 1)
	if err := a.Enable("acme", "corp:secret-1"); err != nil {
		t.Fatal(err)
	}
	expect("enable", actionEnable, 1)
	if _, err := a.RevokeSessions("acme", "corp:secret-1"); err != nil {
		t.Fatal(err)
	}
	expect("revoke sessions", actionRevokeSessions, 1)
	if _, _, err := a.List("acme", 0, 10); err != nil {
		t.Fatal(err)
	}
	st.err = messages.NewProductError(messages.ErrorIdentityProtectedUser, "protected", nil)
	if err := a.Disable("acme", "corp:secret-1"); err == nil {
		t.Fatal("the refusal did not reach the connector")
	}
	st.err = nil
	for name, call := range map[string]func() error{
		"disable": func() error { return a.Disable("acme", "corp:unlinked") },
		"enable":  func() error { return a.Enable("acme", "corp:unlinked") },
		"revoke":  func() error { _, err := a.RevokeSessions("acme", "corp:unlinked"); return err },
	} {
		if got := code(call()); got != messages.ErrorExternalIdentityNotFound {
			t.Fatalf("%s of an unlinked identity = %q", name, got)
		}
	}
	if got := lines(); got != nil {
		t.Fatalf("a list and a refused write logged %q", got)
	}
}

// A profile is text: invalid UTF-8 and control characters are refused
// before the store is asked, and so are invisible characters in a username,
// the name the user list shows.
func TestAProfileIsPlainText(t *testing.T) {
	handle := strings.Repeat("a", 64)
	st := &fakeStore{}
	r := NewRegistry(st, serverconfig.ProvisionAuto, nil)
	if err := r.Declare("m", "acme"); err != nil {
		t.Fatal(err)
	}
	a := r.For("m")
	for name, p := range map[string]Profile{
		"invalid UTF-8 username":  {Username: "al\xffice"},
		"newline in the username": {Username: "alice\nadmin"},
		"zero-width in username":  {Username: "a\u200bdmin"},
		"direction mark in name":  {Username: "alice\u202e"},
		"newline in display name": {Username: "alice", DisplayName: "Alice\nAdmin"},
		"invalid UTF-8 display":   {Username: "alice", DisplayName: "Al\xffice"},
		"tab in the email":        {Username: "alice", Email: "alice@example.com\t"},
	} {
		if _, err := a.SignIn("acme", "corp:1", p, handle); code(err) != messages.ErrorExternalIdentityInvalid {
			t.Fatalf("sign-in with %s = %v", name, err)
		}
		if _, err := a.Upsert("acme", "corp:1", p); code(err) != messages.ErrorExternalIdentityInvalid {
			t.Fatalf("upsert with %s = %v", name, err)
		}
	}
	if len(st.calls) != 0 {
		t.Fatalf("the store was asked %v", st.calls)
	}
	if _, err := a.Upsert("acme", "corp:1", Profile{Username: "李雷", DisplayName: "Zoë Ångström"}); err != nil {
		t.Fatalf("a profile in other scripts was refused: %v", err)
	}
}

// A display name an identity source sends never keeps its person out:
// combined emoji (joined by U+200D) and names written with a zero-width
// non-joiner (U+200C, Persian) sign in.
func TestADisplayNameWithJoinersSignsIn(t *testing.T) {
	handle := strings.Repeat("a", 64)
	st := &fakeStore{linked: map[string]User{"corp:1": {ID: 1, Username: "alice"}}}
	r := NewRegistry(st, serverconfig.ProvisionAuto, nil)
	if err := r.Declare("m", "acme"); err != nil {
		t.Fatal(err)
	}
	for name, display := range map[string]string{
		"a ZWJ emoji": "Alice \U0001F469\u200D\U0001F4BB",
		"a ZWNJ name": "\u0645\u06CC\u200C\u062E\u0648\u0627\u0647\u0645",
	} {
		if _, err := r.For("m").SignIn("acme", "corp:1", Profile{Username: "alice", DisplayName: display}, handle); err != nil {
			t.Errorf("a display name with %s = %v", name, err)
		}
	}
}

// In is the owner's same view in another tenant: every operation reads and
// writes there and nowhere else, the log names that tenant, the sources it may
// act on stay the owner's, and the view it was asked of stays where it was.
func TestAccountsInATenantActOnlyThere(t *testing.T) {
	var buf bytes.Buffer
	second := &fakeStore{tenant: 2, linked: map[string]User{"corp:1": {ID: 21, Username: "alice"}}}
	first := &fakeStore{linked: map[string]User{"corp:1": {ID: 1, Username: "alice"}}, others: map[uint]*fakeStore{2: second}}
	r := NewRegistry(first, "", slog.New(slog.NewTextHandler(&buf, nil)))
	if err := r.Declare("m", "acme"); err != nil {
		t.Fatal(err)
	}
	def := r.For("m")
	in := def.In(2)
	handle := strings.Repeat("a", 64)
	if out := in.Outcome("acme", "corp:1", Profile{Username: "alice"}, handle); out.Ticket() == "" {
		t.Fatalf("a sign-in in tenant 2 = %+v", out)
	}
	if out := in.OutcomeWithoutProvisioning("acme", "corp:1", Profile{Username: "alice"}, handle); out.Ticket() == "" {
		t.Fatalf("a linked sign-in in tenant 2 = %+v", out)
	}
	for name, call := range map[string]func() error{
		"create":  func() error { _, err := in.Upsert("acme", "corp:2", Profile{Username: "bob"}); return err },
		"rename":  func() error { _, err := in.Upsert("acme", "corp:1", Profile{Username: "alice.a"}); return err },
		"disable": func() error { return in.Disable("acme", "corp:1") },
		"enable":  func() error { return in.Enable("acme", "corp:1") },
		"lock":    func() error { return in.Lock("acme", "corp:1", nil, "policy") },
		"unlock":  func() error { return in.Unlock("acme", "corp:1") },
		"revoke":  func() error { _, err := in.RevokeSessions("acme", "corp:1"); return err },
	} {
		buf.Reset()
		if err := call(); err != nil {
			t.Fatalf("%s in tenant 2 = %v", name, err)
		}
		if !strings.HasSuffix(strings.TrimSpace(buf.String()), " tenant_id=2") {
			t.Fatalf("%s in tenant 2 logged %q, want it to name the tenant", name, buf.String())
		}
	}
	if _, _, err := in.List("acme", 0, 10); err != nil {
		t.Fatal(err)
	}
	if len(first.calls) != 0 {
		t.Fatalf("operations in tenant 2 asked the default tenant's store %v", first.calls)
	}
	asked := len(second.calls)
	if err := in.Disable("beta", "corp:1"); code(err) != messages.ErrorIdentitySourceConflict {
		t.Fatalf("another owner's source in tenant 2 = %v", err)
	}
	if err := def.Disable("acme", "corp:1"); err != nil {
		t.Fatal(err)
	}
	if len(second.calls) != asked || strings.Join(first.calls, ",") != "disable" {
		t.Fatalf("the default view asked %v and tenant 2's store %v", first.calls, second.calls[asked:])
	}
}

// The subject of an identity is never in the log, whatever the write.
func TestConnectorAccountLogsNeverNameTheSubject(t *testing.T) {
	var buf bytes.Buffer
	st := &fakeStore{linked: map[string]User{"corp:secret-1": {ID: 1, Username: "alice"}}}
	r := NewRegistry(st, serverconfig.ProvisionAuto, slog.New(slog.NewJSONHandler(&buf, nil)))
	if err := r.Declare("acme_sso", "acme"); err != nil {
		t.Fatal(err)
	}
	a := r.For("acme_sso")
	_, _ = a.SignIn("acme", "corp:secret-new", Profile{Username: "carol"}, strings.Repeat("a", 64))
	_, _ = a.Upsert("acme", "corp:secret-1", Profile{Username: "alice.a"})
	_ = a.Disable("acme", "corp:secret-1")
	_ = a.Enable("acme", "corp:secret-1")
	_, _ = a.RevokeSessions("acme", "corp:secret-1")
	if n := strings.Count(buf.String(), "account changed"); n != 5 {
		t.Fatalf("logged %d changes, want 5:\n%s", n, buf.String())
	}
	if strings.Contains(buf.String(), "secret") {
		t.Fatalf("a subject reached the log:\n%s", buf.String())
	}
}

// A sign-in's outcome is a ticket, a sign-in refusal shown as it is with its
// params, or SERVICE_UNAVAILABLE for any other error, including a profile the
// connector built wrong; each names the source it was computed for, and the
// zero outcome reads as SERVICE_UNAVAILABLE for no source.
func TestASignInOutcomeIsATicketOrARefusalThePageCanShow(t *testing.T) {
	if out := outcomeOf("acme", "t", nil); out.Ticket() != "t" || out.Refusal() != "" || out.Source() != "acme" {
		t.Fatalf("a ticket = %+v", out)
	}
	taken := messages.NewProductError(messages.ErrorIdentityUsernameTaken, "taken", map[string]any{"username": "alice"})
	if out := outcomeOf("acme", "", taken); out.Refusal() != messages.ErrorIdentityUsernameTaken || out.Params()["username"] != "alice" || out.Err() != taken || out.Source() != "acme" {
		t.Fatalf("a taken username = %+v", out)
	}
	for _, err := range []error{
		messages.NewProductError(messages.ErrorExternalIdentityInvalid, "bad profile", nil),
		messages.NewProductError(messages.ErrorIdentitySourceConflict, "not yours", map[string]any{"source": "x"}),
		errors.New("database is locked"),
	} {
		if out := outcomeOf("acme", "", err); out.Refusal() != messages.ErrorServiceUnavailable || out.Params() != nil || out.Err() != err {
			t.Fatalf("%v = %+v, want SERVICE_UNAVAILABLE", err, out)
		}
	}
	for _, code := range []string{messages.ErrorIdentityNotProvisioned, messages.ErrorUserDisabled, messages.ErrorIdentityTicketInvalid} {
		if out := outcomeOf("acme", "", messages.NewProductError(code, code, nil)); out.Refusal() != code {
			t.Fatalf("%s = %+v", code, out)
		}
	}
	var zero SignInOutcome
	if zero.Refusal() != messages.ErrorServiceUnavailable || zero.Ticket() != "" || zero.Source() != "" || zero.Params() != nil || zero.Err() != nil {
		t.Fatalf("the zero outcome = %+v", zero)
	}
}

// An extension offers one entry per source it declared, with a label and a
// start under its own /x/<name>; nothing else is recorded.
func TestAnEntryIsOfferedOnlyForTheOwnersSource(t *testing.T) {
	r := NewRegistry(&fakeStore{}, "", nil)
	if err := r.Declare("m", "acme", "corp"); err != nil {
		t.Fatal(err)
	}
	if err := r.Declare("other", "theirs"); err != nil {
		t.Fatal(err)
	}
	ok := Entry{Source: "acme", Label: "Acme ID", Start: "/x/m/start"}
	if err := r.Offer("m", ok); err != nil {
		t.Fatal(err)
	}
	for name, e := range map[string]Entry{
		"another's source":  {Source: "theirs", Label: "Theirs", Start: "/x/m/start"},
		"no label":          {Source: "corp", Label: " ", Start: "/x/m/start"},
		"a long label":      {Source: "corp", Label: strings.Repeat("x", 65), Start: "/x/m/start"},
		"another's start":   {Source: "corp", Label: "Corp", Start: "/x/mm/start"},
		"a start elsewhere": {Source: "corp", Label: "Corp", Start: "https://example.com/start"},
		"a second entry":    {Source: "acme", Label: "Again", Start: "/x/m/again"},
	} {
		if err := r.Offer("m", e); err == nil {
			t.Fatalf("an entry with %s was offered", name)
		}
	}
	if code(r.Offer("m", Entry{Source: "theirs", Label: "T", Start: "/x/m"})) != messages.ErrorIdentitySourceConflict {
		t.Fatal("another's source is not IDENTITY_SOURCE_CONFLICT")
	}
	if got := r.Entries(); len(got) != 1 || got[0].Entry != ok || got[0].Module != "m" {
		t.Fatalf("entries = %+v", got)
	}
}

// A refusal names the entry's label (the source's name without an entry); a
// refusal for another extension's source is SERVICE_UNAVAILABLE, naming no
// source and carrying no cause to log again.
func TestARefusalNamesTheEntryOfTheOwnersSource(t *testing.T) {
	r := NewRegistry(&fakeStore{}, "", nil)
	if err := r.Declare("m", "acme", "corp"); err != nil {
		t.Fatal(err)
	}
	if err := r.Offer("m", Entry{Source: "acme", Label: "Acme ID", Start: "/x/m/start"}); err != nil {
		t.Fatal(err)
	}
	cause := errors.New("state does not match")
	for source, label := range map[string]string{"acme": "Acme ID", "corp": "corp"} {
		out, owned := r.Refusal("m", source, cause)
		if !owned || out.Refusal() != messages.ErrorIdentitySignInFailed || out.Params()["label"] != label || out.Params()["source"] != source || out.Err() != cause || out.Source() != source {
			t.Fatalf("refusal through %s = %+v %v", source, out, owned)
		}
	}
	out, owned := r.Refusal("other", "acme", cause)
	if owned || out.Refusal() != messages.ErrorServiceUnavailable || out.Params() != nil || out.Err() != nil || out.Source() != "" {
		t.Fatalf("a refusal for another's source = %+v %v", out, owned)
	}
}

// Lock and Unlock act only on the module's own sources, pass the store's
// refusals on unchanged (an admin reason, an administrator, an unlinked
// identity) and log what they changed.
func TestLockAndUnlockActOnTheModulesSourcesOnly(t *testing.T) {
	var logs strings.Builder
	st := &fakeStore{linked: map[string]User{"corp:1": {ID: 1, Username: "alice"}}}
	r := NewRegistry(st, serverconfig.ProvisionAuto, slog.New(slog.NewTextHandler(&logs, nil)))
	if err := r.Declare("m", "acme"); err != nil {
		t.Fatal(err)
	}
	a := r.For("m")
	if err := a.Lock("other", "corp:1", nil, "policy"); code(err) != messages.ErrorIdentitySourceConflict {
		t.Fatalf("lock in another source = %v", err)
	}
	if err := a.Unlock("other", "corp:1"); code(err) != messages.ErrorIdentitySourceConflict {
		t.Fatalf("unlock in another source = %v", err)
	}
	if len(st.calls) != 0 {
		t.Fatalf("a refused source reached the store: %v", st.calls)
	}
	if err := a.Lock("acme", "corp:1", nil, "admin"); code(err) != messages.ErrorStateReasonInvalid {
		t.Fatalf("lock with admin = %v", err)
	}
	if err := a.Lock("acme", "nobody", nil, "policy"); code(err) != messages.ErrorExternalIdentityNotFound {
		t.Fatalf("lock an unlinked identity = %v", err)
	}
	until := time.Now().Add(time.Hour)
	if err := a.Lock("acme", "corp:1", &until, "security"); err != nil {
		t.Fatal(err)
	}
	if err := a.Unlock("acme", "corp:1"); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(st.calls, ","); got != "lock:admin,lock:policy,lock:security,unlock" {
		t.Fatalf("calls = %s", got)
	}
	if !strings.Contains(logs.String(), "action=lock") || !strings.Contains(logs.String(), "action=unlock") || strings.Contains(logs.String(), "corp:1") {
		t.Fatalf("logs = %s", logs.String())
	}
}

// A source's entry is on every tenant's sign-in page until its owner narrows
// it to the tenants it names; the last call counts, no slug means no page, one
// source's pages say nothing of another's, and only the owner decides.
func TestASourcesEntryIsOnThePagesItsOwnerNames(t *testing.T) {
	r := NewRegistry(nil, "", nil)
	if err := r.Declare("m", "acme", "beta"); err != nil {
		t.Fatal(err)
	}
	expect := func(step, source string, want map[string]bool) {
		t.Helper()
		for slug, on := range want {
			if got := r.OnPage(source, slug); got != on {
				t.Fatalf("%s: %s on %s's page = %v, want %v", step, source, slug, got, on)
			}
		}
	}
	expect("never narrowed", "acme", map[string]bool{"default": true, "second": true})
	if err := r.SetSignInTenants("other", "acme", "second"); code(err) != messages.ErrorIdentitySourceConflict {
		t.Fatalf("another owner narrowing acme = %v", err)
	}
	expect("another owner's call", "acme", map[string]bool{"default": true, "second": true})
	slugs := []string{"second", "third"}
	if err := r.SetSignInTenants("m", "acme", slugs...); err != nil {
		t.Fatal(err)
	}
	slugs[0] = "default" // the caller's slice is its own again
	expect("narrowed to two", "acme", map[string]bool{"default": false, "second": true, "third": true})
	expect("narrowing acme", "beta", map[string]bool{"default": true, "second": true})
	if err := r.SetSignInTenants("m", "acme", "default"); err != nil {
		t.Fatal(err)
	}
	expect("narrowed again", "acme", map[string]bool{"default": true, "second": false, "third": false})
	if err := r.SetSignInTenants("m", "acme"); err != nil {
		t.Fatal(err)
	}
	expect("on no page", "acme", map[string]bool{"default": false, "second": false})
}
