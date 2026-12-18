package accounts

import (
	"errors"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/serverconfig"
)

// A sign-in signs the linked account in without renaming it, creates an
// account for an unlinked identity only when the site provisions accounts,
// refuses a disabled or locked account with the refusal the store read, and
// passes a store refusal on unchanged.
func TestASignInFindsOrCreatesTheAccountAndNeverRenamesIt(t *testing.T) {
	handle := strings.Repeat("a", 64)
	st := &fakeStore{linked: map[string]User{"corp:1": {ID: 1, Username: "alice"}, "corp:2": {ID: 2, Username: "bob", Disabled: true, SignInRefusal: messages.UserDisabled()},
		"corp:3": {ID: 3, Username: "dan", SignInRefusal: messages.AccountLocked("security", nil)}}}
	r := NewRegistry(st, serverconfig.ProvisionAuto, nil)
	if err := r.Declare("m", "acme"); err != nil {
		t.Fatal(err)
	}
	a := r.For("m")
	if _, err := a.SignIn("acme", "corp:1", Profile{Username: "alice.renamed"}, handle); err != nil {
		t.Fatal(err)
	}
	if strings.Join(st.calls, ",") != "linked,ticket" {
		t.Fatalf("a linked sign-in asked the store %v, want no rename", st.calls)
	}
	st.calls = nil
	if _, err := a.SignIn("acme", "corp:new", Profile{Username: "carol"}, handle); err != nil || strings.Join(st.calls, ",") != "linked,create,ticket" {
		t.Fatalf("an unlinked sign-in under auto = %v, calls %v", err, st.calls)
	}
	st.calls = nil
	if _, err := a.SignIn("acme", "corp:2", Profile{Username: "bob"}, handle); code(err) != messages.ErrorUserDisabled || strings.Join(st.calls, ",") != "linked" {
		t.Fatalf("a disabled account's sign-in = %v, calls %v", err, st.calls)
	}
	st.calls = nil
	var pe *messages.ProductError
	if _, err := a.SignIn("acme", "corp:3", Profile{Username: "dan"}, handle); !errors.As(err, &pe) || pe.Code() != messages.ErrorAccountLocked ||
		pe.Params()["reason"] != "security" || strings.Join(st.calls, ",") != "linked" {
		t.Fatalf("a locked account's sign-in = %v, calls %v", err, st.calls)
	}

	refusal := messages.NewProductError(messages.ErrorIdentityUsernameTaken, "taken", map[string]any{"username": "carol"})
	st.err, st.calls = refusal, nil
	if _, err := a.SignIn("acme", "corp:new2", Profile{Username: "carol"}, handle); !errors.Is(err, refusal) {
		t.Fatalf("a store refusal became %v", err)
	}

	existing := NewRegistry(&fakeStore{}, serverconfig.ProvisionExisting, nil)
	if err := existing.Declare("m", "acme"); err != nil {
		t.Fatal(err)
	}
	if _, err := existing.For("m").SignIn("acme", "corp:new", Profile{Username: "carol"}, handle); code(err) != messages.ErrorIdentityNotProvisioned {
		t.Fatalf("an unlinked sign-in under existing = %v", err)
	}

	// A live provision reader overrides the startup value so a cluster member
	// enforces a replicated auth_policy change without restart.
	mode := serverconfig.ProvisionAuto
	live := NewRegistry(&fakeStore{linked: map[string]User{}}, serverconfig.ProvisionAuto, nil)
	live.SetProvisionReader(func() string { return mode })
	if err := live.Declare("m", "acme"); err != nil {
		t.Fatal(err)
	}
	if _, err := live.For("m").SignIn("acme", "corp:live1", Profile{Username: "dave"}, handle); err != nil {
		t.Fatalf("live auto = %v", err)
	}
	mode = serverconfig.ProvisionExisting
	if _, err := live.For("m").SignIn("acme", "corp:live2", Profile{Username: "eve"}, handle); code(err) != messages.ErrorIdentityNotProvisioned {
		t.Fatalf("live switched to existing = %v", err)
	}
}

// Two first sign-ins of one person that arrive together both sign in: the
// one whose create is refused because the other linked the identity (or took
// its username) meanwhile signs in to the account the other created.
func TestAFirstSignInThatLosesARaceSignsInToTheWinnersAccount(t *testing.T) {
	handle := strings.Repeat("a", 64)
	for _, lost := range []string{messages.ErrorExternalIdentityTaken, messages.ErrorIdentityUsernameTaken} {
		st := &fakeStore{
			linked: map[string]User{},
			raced:  map[string]User{"corp:new": {ID: 7, Username: "carol"}},
			err:    messages.NewProductError(lost, "taken", map[string]any{"username": "carol"}),
		}
		r := NewRegistry(st, serverconfig.ProvisionAuto, nil)
		if err := r.Declare("m", "acme"); err != nil {
			t.Fatal(err)
		}
		if _, err := r.For("m").SignIn("acme", "corp:new", Profile{Username: "carol"}, handle); err != nil {
			t.Fatalf("a sign-in that lost the race with %s = %v", lost, err)
		}
		if got := strings.Join(st.calls, ","); got != "linked,create,linked,ticket" {
			t.Fatalf("a sign-in that lost the race with %s asked the store %s", lost, got)
		}
	}
}

// When the read after a lost race fails, the sign-in fails with that read's
// error (shown as SERVICE_UNAVAILABLE), not with the collision it followed.
func TestAFailedReadAfterALostRaceIsThatFailure(t *testing.T) {
	broken := errors.New("database is locked")
	st := &fakeStore{
		linked:    map[string]User{},
		err:       messages.NewProductError(messages.ErrorIdentityUsernameTaken, "taken", map[string]any{"username": "carol"}),
		rereadErr: broken,
	}
	r := NewRegistry(st, serverconfig.ProvisionAuto, nil)
	if err := r.Declare("m", "acme"); err != nil {
		t.Fatal(err)
	}
	_, err := r.For("m").SignIn("acme", "corp:new", Profile{Username: "carol"}, strings.Repeat("a", 64))
	if !errors.Is(err, broken) {
		t.Fatalf("a failed read after a lost race = %v, want the read's error", err)
	}
	if out := outcomeOf("acme", "", err); out.Refusal() != messages.ErrorServiceUnavailable {
		t.Fatalf("the sign-in page shows %s", out.Refusal())
	}
}

// A sign-in without provisioning asks the store for the link and a ticket
// only: an unlinked identity is IDENTITY_NOT_PROVISIONED naming the source
// even when the site provisions accounts, and nothing is created; a linked
// account is served, and refused, as SignIn serves it; the checks of SignIn
// come first (ADR 0135 decision 6).
//
//	go test -tags tenantguard ./internal/server/accounts -run TestASignInWithoutProvisioningOnlyAdmitsALinkedIdentity
func TestASignInWithoutProvisioningOnlyAdmitsALinkedIdentity(t *testing.T) {
	handle := strings.Repeat("a", 64)
	st := &fakeStore{linked: map[string]User{"corp:1": {ID: 1, Username: "alice", DisplayName: "Alice"},
		"corp:2": {ID: 2, Username: "bob", Disabled: true, SignInRefusal: messages.UserDisabled()},
		"boss":   {ID: 3, Username: "admin", Admin: true}}}
	r := NewRegistry(st, serverconfig.ProvisionAuto, nil)
	if err := r.Declare("m", "acme"); err != nil {
		t.Fatal(err)
	}
	a := r.For("m")

	var pe *messages.ProductError
	_, err := a.SignInWithoutProvisioning("acme", "corp:new", Profile{Username: "carol", DisplayName: "Carol"}, handle)
	if !errors.As(err, &pe) || pe.Code() != messages.ErrorIdentityNotProvisioned || pe.Params()["source"] != "acme" || strings.Join(st.calls, ",") != "linked" {
		t.Fatalf("an unlinked sign-in without provisioning = %v, calls %v", err, st.calls)
	}
	if out := a.OutcomeWithoutProvisioning("acme", "corp:new", Profile{Username: "carol"}, handle); out.Refusal() != messages.ErrorIdentityNotProvisioned || out.Params()["source"] != "acme" || out.Ticket() != "" || out.Source() != "acme" {
		t.Fatalf("its outcome = %+v", out)
	}
	if len(st.created) != 0 {
		t.Fatalf("an account was created: %v", st.created)
	}

	for _, subject := range []string{"corp:1", "boss"} {
		st.calls = nil
		if ticket, err := a.SignInWithoutProvisioning("acme", subject, Profile{Username: "renamed", DisplayName: "Renamed"}, handle); err != nil || ticket == "" ||
			strings.Join(st.calls, ",") != "linked,ticket" {
			t.Fatalf("a linked sign-in of %s = %q %v, calls %v; want no write but the ticket", subject, ticket, err, st.calls)
		}
	}
	if u := st.linked["corp:1"]; u.Username != "alice" || u.DisplayName != "Alice" {
		t.Fatalf("the linked account became %+v", u)
	}
	st.calls = nil
	if _, err := a.SignInWithoutProvisioning("acme", "corp:2", Profile{Username: "bob"}, handle); code(err) != messages.ErrorUserDisabled || strings.Join(st.calls, ",") != "linked" {
		t.Fatalf("a disabled account = %v, calls %v", err, st.calls)
	}

	st.calls = nil
	if _, err := a.SignInWithoutProvisioning("other", "corp:1", Profile{Username: "alice"}, handle); code(err) != messages.ErrorIdentitySourceConflict {
		t.Fatalf("another source = %v", err)
	}
	if _, err := a.SignInWithoutProvisioning("acme", "corp:1", Profile{Username: "alice"}, "short"); code(err) != messages.ErrorIdentityTicketInvalid {
		t.Fatalf("a bad handle = %v", err)
	}
	if _, err := a.SignInWithoutProvisioning("acme", "corp:1", Profile{Username: "alice", DisplayName: "A\x00"}, handle); code(err) != messages.ErrorExternalIdentityInvalid {
		t.Fatalf("a bad profile = %v", err)
	}
	if len(st.calls) != 0 {
		t.Fatalf("refused before the store, the store was asked %v", st.calls)
	}

	failing := errors.New("database is locked")
	st.linkErr, st.calls = failing, nil
	if _, err := a.SignInWithoutProvisioning("acme", "corp:new", Profile{Username: "carol"}, handle); !errors.Is(err, failing) || strings.Join(st.calls, ",") != "linked" {
		t.Fatalf("a failing read = %v, want it passed on", err)
	}
}
