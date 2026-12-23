package accounts

import (
	"bytes"
	"log/slog"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/serverconfig"
)

// The core stores a connector's display name, trimmed, when it creates an
// account, at a sign-in or a sync; a sign-in to a linked account never
// writes it; a sync writes it when it changed and clears it with an empty
// one; an administrator's is left as it is, without failing the sync, and
// an unchanged one is not written (ADR 0135 decision 3).
//
//	go test -tags tenantguard ./internal/server/accounts -run TestAConnectorsDisplayNameIsStoredOnCreateAndSync
func TestAConnectorsDisplayNameIsStoredOnCreateAndSync(t *testing.T) {
	handle := strings.Repeat("a", 64)
	st := &fakeStore{linked: map[string]User{
		"corp:1": {ID: 1, Username: "alice", DisplayName: "Alice"},
		"boss":   {ID: 2, Username: "admin", DisplayName: "Site Admin", Admin: true},
	}}
	r := NewRegistry(st, serverconfig.ProvisionAuto, nil)
	if err := r.Declare("m", "acme"); err != nil {
		t.Fatal(err)
	}
	a := r.For("m")
	if _, err := a.SignIn("acme", "corp:new", Profile{Username: "carol", DisplayName: "  Carol Zhang "}, handle); err != nil {
		t.Fatal(err)
	}
	if strings.Join(st.calls, ",") != "linked,create,ticket" || st.created != "Carol Zhang" {
		t.Fatalf("a creating sign-in asked %v, created with %q", st.calls, st.created)
	}
	st.calls = nil
	got, err := a.Upsert("acme", "corp:new2", Profile{Username: "dave", DisplayName: "Dave "})
	if err != nil || got.DisplayName != "Dave" {
		t.Fatalf("a creating sync = %+v, %v; want the trimmed display name", got, err)
	}

	st.calls = nil
	if _, err := a.SignIn("acme", "corp:1", Profile{Username: "alice", DisplayName: "Alice Smith"}, handle); err != nil || strings.Join(st.calls, ",") != "linked,ticket" {
		t.Fatalf("a linked sign-in = %v, asked %v; want no write", err, st.calls)
	}
	st.calls = nil
	if got, err := a.Upsert("acme", "corp:1", Profile{Username: "alice", DisplayName: " Alice "}); err != nil || got.DisplayName != "Alice" || strings.Join(st.calls, ",") != "linked" {
		t.Fatalf("an unchanged sync = %+v %v, asked %v", got, err, st.calls)
	}
	st.calls = nil
	if got, err := a.Upsert("acme", "corp:1", Profile{Username: "alice.s", DisplayName: "Alice Smith"}); err != nil ||
		got.Username != "alice.s" || got.DisplayName != "Alice Smith" || strings.Join(st.calls, ",") != "linked,rename,display_name:Alice Smith" {
		t.Fatalf("a sync with a new name = %+v %v, asked %v", got, err, st.calls)
	}
	st.calls = nil
	if got, err := a.Upsert("acme", "corp:1", Profile{Username: "alice.s"}); err != nil || got.DisplayName != "" || strings.Join(st.calls, ",") != "linked,display_name:" {
		t.Fatalf("a sync without a display name = %+v %v, asked %v; want it cleared", got, err, st.calls)
	}

	if got, err := a.Upsert("acme", "boss", Profile{Username: "admin", DisplayName: "Site Admin"}); err != nil || !got.Protected || got.DisplayName != "Site Admin" {
		t.Fatalf("an administrator's unchanged sync = %+v %v", got, err)
	}
	st.calls = nil
	if got, err := a.Upsert("acme", "boss", Profile{Username: "admin", DisplayName: "Not the admin"}); err != nil || !got.Protected ||
		got.DisplayName != "Site Admin" || strings.Join(st.calls, ",") != "linked" {
		t.Fatalf("an administrator's sync with another display name = %+v %v, asked %v; want it kept without a write", got, err, st.calls)
	}
	if _, err := a.Upsert("acme", "boss", Profile{Username: "admin.renamed", DisplayName: "Not the admin"}); code(err) != messages.ErrorIdentityProtectedUser {
		t.Fatalf("renaming an administrator = %v", err)
	}
	if st.linked["boss"].DisplayName != "Site Admin" {
		t.Fatalf("the administrator's display name became %q", st.linked["boss"].DisplayName)
	}
	for name, bad := range map[string]string{"too long": strings.Repeat("名", 129), "control": "A\x07"} {
		st.calls = nil
		if _, err := a.Upsert("acme", "corp:1", Profile{Username: "alice.s", DisplayName: bad}); code(err) != messages.ErrorExternalIdentityInvalid || len(st.calls) != 0 {
			t.Fatalf("a %s display name = %v, asked %v", name, err, st.calls)
		}
	}
}

// A display name a connector changes is logged as display_name, never with
// the value.
func TestAConnectorsDisplayNameChangeIsLoggedWithoutTheName(t *testing.T) {
	var buf bytes.Buffer
	st := &fakeStore{linked: map[string]User{"corp:1": {ID: 1, Username: "alice", DisplayName: "Alice"}}}
	r := NewRegistry(st, serverconfig.ProvisionAuto, slog.New(slog.NewTextHandler(&buf, nil)))
	if err := r.Declare("acme_sso", "acme"); err != nil {
		t.Fatal(err)
	}
	if _, err := r.For("acme_sso").Upsert("acme", "corp:1", Profile{Username: "alice", DisplayName: "Secret Name"}); err != nil {
		t.Fatal(err)
	}
	line := strings.TrimSpace(buf.String())
	if !strings.HasSuffix(line, `msg="account changed" action=display_name actor_module=acme_sso source=acme target_user_id=1 tenant_id=1`) || strings.Contains(line, "Secret") {
		t.Fatalf("logged %q", line)
	}
}
