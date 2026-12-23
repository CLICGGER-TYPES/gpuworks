package store

import (
	"context"
	"errors"
	"testing"
	"time"
)

// secondTenant writes tenant 2: nothing creates tenants yet, so the test does.
func secondTenant(t *testing.T, st *Store) *TenantStore {
	t.Helper()
	if err := st.DB().Create(&Tenant{ID: 2, Slug: "second", Name: "Second"}).Error; err != nil {
		t.Fatal(err)
	}
	return st.InTenant(2)
}

// The same username and the same (source, subject) are two accounts in two
// tenants, and neither tenant's handle sees the other's.
func TestTenantsKeepTheirOwnAccountsAndIdentities(t *testing.T) {
	st := openUserIdentitiesStore(t)
	first := st.InTenant(DefaultTenantID)
	second := secondTenant(t, st)
	if first.Tenant() != DefaultTenantID || second.Tenant() != 2 {
		t.Fatalf("handles answer for %d and %d", first.Tenant(), second.Tenant())
	}

	carol1, link1, err := st.CreateExternalUser("carol", "acme", "corp:9")
	if err != nil {
		t.Fatal(err)
	}
	if carol1.TenantID != DefaultTenantID || link1.TenantID != DefaultTenantID {
		t.Fatalf("the Store's account is in tenant %d, its link in %d", carol1.TenantID, link1.TenantID)
	}
	carol2, link2, err := second.CreateExternalUser("carol", "acme", "corp:9")
	if err != nil {
		t.Fatalf("carol in the second tenant: %v", err)
	}
	if carol2.TenantID != 2 || link2.TenantID != 2 || carol2.ID == carol1.ID {
		t.Fatalf("second carol = %+v link %+v", carol2, link2)
	}
	if _, _, err := second.CreateExternalUser("carol", "acme", "corp:10"); !errors.Is(err, ErrUsernameTaken) {
		t.Fatalf("a second carol in one tenant = %v, want ErrUsernameTaken", err)
	}
	if _, _, err := second.CreateExternalUser("dave", "acme", "corp:9"); !errors.Is(err, ErrIdentityTaken) {
		t.Fatalf("a second acme corp:9 in one tenant = %v, want ErrIdentityTaken", err)
	}

	if u, err := first.FindUserByIdentity("acme", "corp:9"); err != nil || u.ID != carol1.ID {
		t.Fatalf("first tenant's acme corp:9 = %+v, %v", u, err)
	}
	if u, err := second.FindUserByIdentity("acme", "corp:9"); err != nil || u.ID != carol2.ID {
		t.Fatalf("second tenant's acme corp:9 = %+v, %v", u, err)
	}
	// An id of another tenant reads as missing, on every path that takes one.
	if _, err := first.UserByID(carol2.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("first tenant reading the second's account = %v, want ErrNotFound", err)
	}
	if _, err := first.DisableUser(carol2.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("first tenant disabling the second's account = %v, want ErrNotFound", err)
	}
	if _, err := first.EnableUser(carol2.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("first tenant enabling the second's account = %v, want ErrNotFound", err)
	}
	if _, err := first.LinkIdentity(carol2.ID, "acme", "corp:11"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("first tenant linking the second's account = %v, want ErrNotFound", err)
	}
	if _, err := first.UnlinkIdentity(carol2.ID, link2.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("first tenant unlinking the second's link = %v, want ErrNotFound", err)
	}
	if links, err := first.ExternalIdentities(carol2.ID); err != nil || len(links) != 0 {
		t.Fatalf("first tenant listing the second's links = %v, %v", links, err)
	}

	users1, err := first.ListUsers()
	if err != nil {
		t.Fatal(err)
	}
	users2, err := second.ListUsers()
	if err != nil {
		t.Fatal(err)
	}
	if len(users1) != 2 || len(users2) != 1 || users2[0].ID != carol2.ID {
		t.Fatalf("first tenant lists %d accounts, second %+v", len(users1), users2)
	}
	page, next, err := second.AccountsBySource("acme", 0, 10)
	if err != nil || next != 0 || len(page) != 1 || page[0].UserID != carol2.ID {
		t.Fatalf("second tenant's acme accounts = %+v next %d err %v", page, next, err)
	}

	// A connector's write in one tenant leaves the other tenant's person alone.
	if _, err := second.DisableLinkedAccount("acme", "corp:9"); err != nil {
		t.Fatal(err)
	}
	if _, err := first.FindUserByIdentity("acme", "corp:9"); err != nil {
		t.Fatalf("disabling in the second tenant reached the first: %v", err)
	}
	if _, err := second.FindUserByIdentity("acme", "corp:9"); !errors.Is(err, ErrUserDisabled) {
		t.Fatalf("second tenant's disabled account = %v, want ErrUserDisabled", err)
	}
	if _, err := second.RenameLinkedAccount("acme", "corp:9", "admin"); err != nil {
		t.Fatalf("renaming to a username only another tenant has: %v", err)
	}
	if _, err := first.AuthenticateUser("admin", "gpuworks-test-password-2026"); err != nil {
		t.Fatalf("the first tenant's admin no longer signs in: %v", err)
	}
	if _, err := second.AuthenticateUser("admin", "gpuworks-test-password-2026"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("the second tenant's admin (no password) signed in: %v", err)
	}
}

// The floor of enabled local administrators counts the whole installation,
// and every local administrator is an account of the default tenant (ADR 0094
// decision 3), so the floor is counted there: another tenant's enabled
// administrator does not let the installation's only local administrator go.
func TestLocalAdministratorFloorIsTheDefaultTenants(t *testing.T) {
	st := openUserIdentitiesStore(t)
	second := secondTenant(t, st)
	var admin User
	if err := st.DB().Where("username = ?", "admin").First(&admin).Error; err != nil {
		t.Fatal(err)
	}
	other := &User{TenantID: 2, Username: "admin", PasswordHash: admin.PasswordHash, Role: "admin"}
	if err := st.DB().Create(other).Error; err != nil {
		t.Fatal(err)
	}
	if _, err := st.DisableUser(admin.ID); !errors.Is(err, ErrLastLocalAdmin) {
		t.Fatalf("disabling the installation's only local administrator = %v, want ErrLastLocalAdmin", err)
	}
	if _, err := second.DisableUser(other.ID); err != nil {
		t.Fatalf("disabling the second tenant's administrator, not a local one: %v", err)
	}
}

// A management session, platform token or sign-in ticket records its
// account's tenant and the account is read there (ADR 0094 decision 4): the
// second tenant's account signs in, holds a token and redeems a ticket in
// its own tenant, and a credential row that names another tenant than its
// account's reads as missing. An API key records its tenant too (ADR 0099
// decision 4), and its owner is read in the key's tenant.
func TestCredentialsReadTheirAccountInTheirOwnTenant(t *testing.T) {
	st := openUserIdentitiesStore(t)
	first := st.InTenant(DefaultTenantID)
	second := secondTenant(t, st)
	admin, err := st.AuthenticateUser("admin", "gpuworks-test-password-2026")
	if err != nil {
		t.Fatal(err)
	}
	credential, session, err := st.CreateManagementSession(admin, time.Hour, 2*time.Hour)
	if err != nil || session.TenantID != DefaultTenantID {
		t.Fatalf("a session for the default tenant's account = %+v, %v", session, err)
	}
	if got, _, err := st.ManagementSessionByHash(HashToken(credential)); err != nil || got.ID != admin.ID {
		t.Fatalf("the session's account = %+v, %v; want the admin", got, err)
	}

	carol, carolLink, err := second.CreateExternalUser("carol", "acme", "corp:9")
	if err != nil {
		t.Fatal(err)
	}
	credential, session, err = st.CreateManagementSession(carol, time.Hour, 2*time.Hour)
	if err != nil || session.TenantID != 2 {
		t.Fatalf("a session for the second tenant's account = %+v, %v; want one in tenant 2", session, err)
	}
	if got, _, err := st.ManagementSessionByHash(HashToken(credential)); err != nil || got.ID != carol.ID || got.TenantID != 2 {
		t.Fatalf("the second tenant's session reads %+v, %v; want carol of tenant 2", got, err)
	}
	if renewed, err := st.RenewManagementSession(HashToken(credential), time.Hour); err != nil || renewed.TenantID != 2 {
		t.Fatalf("renewing the second tenant's session = %+v, %v", renewed, err)
	}
	// A session row that names the default tenant for the second tenant's
	// account, as a writer that forgot the tenant would leave it: the
	// account is read in the row's tenant, where it is not.
	now := time.Now().UTC()
	if err := st.DB().Create(&ManagementSession{TokenHash: HashToken("carol-session"), TenantID: DefaultTenantID, UserID: carol.ID,
		ExpiresAt: now.Add(time.Hour), AbsoluteExpiresAt: now.Add(2 * time.Hour)}).Error; err != nil {
		t.Fatal(err)
	}
	if _, _, err := st.ManagementSessionByHash(HashToken("carol-session")); !errors.Is(err, ErrNotFound) {
		t.Fatalf("a session naming another tenant than its account's = %v, want ErrNotFound", err)
	}

	token, row, err := second.CreatePlatformToken(carol.ID, "ci", PlatformTokenRead, nil)
	if err != nil || row.TenantID != 2 {
		t.Fatalf("a token of the second tenant's account = %+v, %v", row, err)
	}
	if _, u, err := st.VerifyPlatformToken(token); err != nil || u.ID != carol.ID || u.TenantID != 2 {
		t.Fatalf("the second tenant's token verifies as %+v, %v; want carol of tenant 2", u, err)
	}
	if rows, err := first.ListPlatformTokens(carol.ID); err != nil || len(rows) != 0 {
		t.Fatalf("the default tenant lists the second tenant's tokens: %+v, %v", rows, err)
	}
	if _, err := first.DeletePlatformToken(carol.ID, row.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("the default tenant deleting the second tenant's token = %v, want ErrNotFound", err)
	}
	if rows, err := second.ListPlatformTokens(carol.ID); err != nil || len(rows) != 1 || rows[0].ID != row.ID {
		t.Fatalf("the second tenant's tokens = %+v, %v; want the one", rows, err)
	}

	// A ticket naming the default tenant for carol, as a writer that forgot
	// the tenant would leave it (the dynamic check refuses such a write from
	// the store). Redeeming it reads carol in the default tenant, where the
	// account is not, and touches no link.
	if err := st.DB().Create(&SignInTicket{TenantID: DefaultTenantID, TokenHash: HashToken("carol-ticket"), UserID: carol.ID,
		IdentityID: carolLink.ID, Source: "acme", Handle: testHandle, ExpiresAt: now.Add(time.Minute)}).Error; err != nil {
		t.Fatal(err)
	}
	if _, err := st.RedeemSignInTicket("carol-ticket", "acme", testHandle); !errors.Is(err, ErrSignInTicketInvalid) {
		t.Fatalf("a ticket naming another tenant than its account's = %v, want ErrSignInTicketInvalid", err)
	}
	if links, err := second.ExternalIdentities(carol.ID); err != nil || len(links) != 1 || links[0].LastSignInAt != nil {
		t.Fatalf("the refused ticket touched the second tenant's link: %+v, %v", links, err)
	}
	ticket, err := second.IssueSignInTicket(carol.ID, carolLink.ID, "acme", testHandle, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if u, err := st.RedeemSignInTicket(ticket, "acme", testHandle); err != nil || u.ID != carol.ID || u.TenantID != 2 {
		t.Fatalf("the second tenant's ticket redeems as %+v, %v; want carol of tenant 2", u, err)
	}
	if links, err := second.ExternalIdentities(carol.ID); err != nil || len(links) != 1 || links[0].LastSignInAt == nil {
		t.Fatalf("the redeemed ticket did not record the sign-in on its link: %+v, %v", links, err)
	}
	// An API key stores its tenant, its owner's (ADR 0099 decision 4): a key
	// of the second tenant's account is made in that tenant and resolves
	// there, with its owner read in it (the dynamic check refuses a key of
	// another tenant's account, TestTenantGuardChecksAPIKeyOwnersAndGrants).
	// A disabled owner refuses its key; a key whose
	// owner has no row in the key's tenant, and the user 0 keys, are not
	// refused.
	key, err := second.CreateAPIKey("carol-key", carol.ID)
	if err != nil {
		t.Fatal(err)
	}
	identity, err := st.ResolveAPIKey(key)
	if err != nil || identity.TenantID != 2 || identity.UserID != carol.ID {
		t.Fatalf("the second tenant's key resolved to %+v, %v; want carol in tenant 2", identity, err)
	}
	if _, err := apiKeyOwnerRefused(st.db, 2, carol.ID); err != nil {
		t.Fatalf("the key of the second tenant's enabled account = %v, want accepted", err)
	}
	if _, err := second.DisableUser(carol.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := apiKeyOwnerRefused(st.db, 2, carol.ID); !errors.Is(err, ErrInvalidAPIKey) || !errors.Is(err, ErrUserDisabled) {
		t.Fatalf("the key of the second tenant's disabled account = %v, want ErrInvalidAPIKey and ErrUserDisabled", err)
	}
	for _, owner := range []uint{0, carol.ID + 1000} {
		if _, err := apiKeyOwnerRefused(st.db, 2, owner); err != nil {
			t.Fatalf("the key of owner %d, which has no account = %v, want accepted", owner, err)
		}
	}
	if _, err := st.DisableUser(admin.ID); !errors.Is(err, ErrLastLocalAdmin) {
		t.Fatalf("disabling the only local administrator = %v", err)
	}
}

// Every method of the handle answers in its own tenant, the ones the test
// above does not reach included: run in tenant 2 beside the same person in
// the default tenant, each reads and changes only tenant 2's rows. Under the
// tenantguard tag the dynamic check also compares each statement's tenant
// with the handle's, which it cannot do while every statement carries 1.
func TestEveryHandleMethodStaysInItsTenant(t *testing.T) {
	st := openUserIdentitiesStore(t)
	first := st.InTenant(DefaultTenantID)
	second := secondTenant(t, st)
	carol1, _, err := first.CreateExternalUser("carol", "acme", "corp:9")
	if err != nil {
		t.Fatal(err)
	}
	carol2, link2, err := second.CreateExternalUser("carol", "acme", "corp:9")
	if err != nil {
		t.Fatal(err)
	}

	if u, err := second.UserByID(carol2.ID); err != nil || u.TenantID != 2 {
		t.Fatalf("second.UserByID = %+v, %v", u, err)
	}
	if u, l, err := second.LinkedAccount("acme", "corp:9"); err != nil || u.ID != carol2.ID || l.ID != link2.ID {
		t.Fatalf("second.LinkedAccount = %+v %+v %v", u, l, err)
	}
	extra, err := second.LinkIdentity(carol2.ID, "acme", "corp:10")
	if err != nil || extra.TenantID != 2 {
		t.Fatalf("second.LinkIdentity = %+v, %v", extra, err)
	}
	if _, err := first.LinkIdentity(carol1.ID, "acme", "corp:10"); err != nil {
		t.Fatalf("the same identity in the default tenant: %v", err)
	}
	if links, err := second.ExternalIdentities(carol2.ID); err != nil || len(links) != 2 {
		t.Fatalf("second.ExternalIdentities = %+v, %v", links, err)
	}
	if removed, err := second.UnlinkIdentity(carol2.ID, extra.ID); err != nil || removed.ID != extra.ID {
		t.Fatalf("second.UnlinkIdentity = %+v, %v", removed, err)
	}
	if links, err := first.ExternalIdentities(carol1.ID); err != nil || len(links) != 2 {
		t.Fatalf("unlinking in tenant 2 reached the default tenant's links: %+v, %v", links, err)
	}

	if err := second.setUserPassword("carol", "carol-test-password-2026", false); err != nil {
		t.Fatalf("second.setUserPassword: %v", err)
	}
	if u, err := second.AuthenticateUser("carol", "carol-test-password-2026"); err != nil || u.ID != carol2.ID {
		t.Fatalf("tenant 2's carol with her new password = %+v, %v", u, err)
	}
	if _, err := first.AuthenticateUser("carol", "carol-test-password-2026"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("the default tenant's carol took tenant 2's password: %v", err)
	}

	session, _, err := st.CreateManagementSession(carol1, time.Hour, 2*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if u, n, err := second.RevokeLinkedAccountSessions("acme", "corp:9"); err != nil || u.ID != carol2.ID || n != 0 {
		t.Fatalf("second.RevokeLinkedAccountSessions = %+v %d %v", u, n, err)
	}
	if _, _, err := st.ManagementSessionByHash(HashToken(session)); err != nil {
		t.Fatalf("signing tenant 2's carol out ended the default tenant's session: %v", err)
	}

	if _, err := second.DisableUser(carol2.ID); err != nil {
		t.Fatal(err)
	}
	if u, err := second.EnableUser(carol2.ID); err != nil || u.DisabledAt != nil {
		t.Fatalf("second.EnableUser = %+v, %v", u, err)
	}
	if _, err := second.DisableLinkedAccount("acme", "corp:9"); err != nil {
		t.Fatal(err)
	}
	if u, err := second.EnableLinkedAccount("acme", "corp:9"); err != nil || u.ID != carol2.ID {
		t.Fatalf("second.EnableLinkedAccount = %+v, %v", u, err)
	}

	var rows []User
	if err := st.DB().Order("id").Find(&rows).Error; err != nil {
		t.Fatal(err)
	}
	for _, u := range rows {
		want := DefaultTenantID
		if u.ID == carol2.ID {
			want = 2
		}
		if u.TenantID != want || u.DisabledAt != nil {
			t.Fatalf("after tenant 2's writes, account %d %q is in tenant %d (disabled %v); want tenant %d, enabled", u.ID, u.Username, u.TenantID, u.DisabledAt, want)
		}
	}
}

// An account is created only in a tenant that exists and is enabled, decided
// in the transaction that creates it: users.tenant_id has no foreign key, so
// nothing else would stop an account in no tenant. A refusal writes neither
// the account nor the link, and enabling the tenant lets it in.
//
//	go test -tags tenantguard ./internal/server/store -run TestAnExternalAccountNeedsAnOpenTenant
func TestAnExternalAccountNeedsAnOpenTenant(t *testing.T) {
	st := openUserIdentitiesStore(t)
	second := secondTenant(t, st)
	ctx := context.Background()
	if _, err := st.DisableTenant(ctx, 2, LockReasonAdmin); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		tenant TenantID
		want   error
	}{{0, ErrTenantNotFound}, {9, ErrTenantNotFound}, {2, ErrTenantDisabled}} {
		if _, _, err := st.InTenant(c.tenant).CreateNamedExternalUser("carol", "Carol", "acme", "corp:9"); !errors.Is(err, c.want) {
			t.Fatalf("an account in tenant %d = %v, want %v", c.tenant, err, c.want)
		}
	}
	var users, links int64
	if err := st.DB().Raw("SELECT count(*) FROM users WHERE username = 'carol'").Scan(&users).Error; err != nil {
		t.Fatal(err)
	}
	if err := st.DB().Raw("SELECT count(*) FROM user_identities").Scan(&links).Error; err != nil {
		t.Fatal(err)
	}
	if users != 0 || links != 0 {
		t.Fatalf("the refusals left %d accounts and %d links", users, links)
	}
	if _, err := st.EnableTenant(ctx, 2); err != nil {
		t.Fatal(err)
	}
	if u, _, err := second.CreateNamedExternalUser("carol", "Carol", "acme", "corp:9"); err != nil || u.TenantID != 2 {
		t.Fatalf("an account in the enabled tenant = %+v %v", u, err)
	}
}
