package store

import (
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"gorm.io/gorm"

	"gpuworks.ai/gpuworks/internal/server/bus"
)

const testHandle = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

// signInTicketsDB is a database at the shape before migration 253:
// user_identities without its per-source index, and no sign_in_tickets.
func signInTicketsDB(t *testing.T) *gorm.DB {
	t.Helper()
	db := userIdentitiesDB(t)
	if err := migrateDB(db, []migration{migrationByName(t, "user_identities_and_disabled")}); err != nil {
		t.Fatal(err)
	}
	// Migration 252 creates the table in its own frozen shape
	// (migration_account_shapes.go), without the per-source index.
	if db.Migrator().HasIndex("user_identities", legacyIdentitySourceIndex) {
		t.Fatalf("%s exists before migration 253", legacyIdentitySourceIndex)
	}
	return db
}

func TestSignInTicketsMigrationAddsTheTableAndIndex(t *testing.T) {
	db := signInTicketsDB(t)
	m := migrationByName(t, "sign_in_tickets")
	if m.Version != 253 || LatestMigration(false) < m.Version {
		t.Fatalf("sign_in_tickets is migration %d, want 253 at or before the head (%d)", m.Version, LatestMigration(false))
	}
	if err := migrateDB(db, []migration{m}); err != nil {
		t.Fatal(err)
	}
	if !db.Migrator().HasTable("sign_in_tickets") {
		t.Fatal("sign_in_tickets is missing")
	}
	for _, col := range []string{"token_hash", "user_id", "identity_id", "source", "handle", "expires_at"} {
		if !db.Migrator().HasColumn("sign_in_tickets", col) {
			t.Fatalf("sign_in_tickets.%s is missing", col)
		}
	}
	// A ticket lives a minute; no creation time is kept.
	if db.Migrator().HasColumn("sign_in_tickets", "created_at") {
		t.Fatal("sign_in_tickets.created_at exists")
	}
	// Migration 257 later replaces it with the index that leads with the
	// tenant (migration_tenants_test.go).
	if !db.Migrator().HasIndex("user_identities", legacyIdentitySourceIndex) {
		t.Fatalf("%s is missing", legacyIdentitySourceIndex)
	}
	if err := migrateDB(db, []migration{m}); err != nil {
		t.Fatal(err)
	}
	var markers int64
	if err := db.Model(&SchemaMigration{}).Where("version = ?", m.Version).Count(&markers).Error; err != nil || markers != 1 {
		t.Fatalf("markers=%d err=%v", markers, err)
	}
}

func TestSignInTicketsMigrationRollsBackItsStepAndMarker(t *testing.T) {
	db := signInTicketsDB(t)
	m := migrationByName(t, "sign_in_tickets")
	failing := m
	failing.Apply = func(tx *gorm.DB) error {
		if err := m.Apply(tx); err != nil {
			return err
		}
		return fmt.Errorf("injected failure after the schema change")
	}
	if err := migrateDB(db, []migration{failing}); err == nil {
		t.Fatal("the injected failure did not fail the migration")
	}
	if db.Migrator().HasTable("sign_in_tickets") {
		t.Fatal("sign_in_tickets survived the rollback")
	}
	if db.Migrator().HasIndex("user_identities", legacyIdentitySourceIndex) {
		t.Fatalf("%s survived the rollback", legacyIdentitySourceIndex)
	}
	var markers int64
	if err := db.Model(&SchemaMigration{}).Where("version = ?", m.Version).Count(&markers).Error; err != nil || markers != 0 {
		t.Fatalf("markers=%d err=%v, want 0", markers, err)
	}
	if err := migrateDB(db, []migration{m}); err != nil {
		t.Fatalf("the retried migration failed: %v", err)
	}
}

func linkedUser(t *testing.T, st *Store, username, source, subject string) (*User, *UserIdentity) {
	t.Helper()
	u, link, err := st.CreateExternalUser(username, source, subject)
	if err != nil {
		t.Fatal(err)
	}
	return u, link
}

// A ticket signs its account in once, only with its handle; a wrong handle,
// a second use and an expired ticket are all IDENTITY_TICKET_INVALID, and a
// ticket tried with the wrong handle is spent.
func TestSignInTicketsAreBoundOneTimeAndShortLived(t *testing.T) {
	st := openUserIdentitiesStore(t)
	u, link := linkedUser(t, st, "alice", "acme", "corp:42")

	ticket, err := st.InTenant(DefaultTenantID).IssueSignInTicket(u.ID, link.ID, "acme", testHandle, time.Minute)
	if err != nil || len(ticket) < 40 {
		t.Fatalf("ticket=%q err=%v", ticket, err)
	}
	var stored SignInTicket
	if err := st.DB().First(&stored).Error; err != nil {
		t.Fatal(err)
	}
	if stored.TokenHash == ticket || strings.Contains(stored.TokenHash, ticket) {
		t.Fatal("the ticket is stored in clear")
	}
	got, err := st.RedeemSignInTicket(ticket, "acme", testHandle)
	if err != nil || got.ID != u.ID {
		t.Fatalf("redeem = %+v %v", got, err)
	}
	var again SignInTicket
	if err := st.DB().First(&again).Error; !errors.Is(err, gorm.ErrRecordNotFound) {
		t.Fatalf("the redeemed ticket is still stored: %v", err)
	}
	var signedIn UserIdentity
	if err := st.DB().First(&signedIn, link.ID).Error; err != nil || signedIn.LastSignInAt == nil {
		t.Fatalf("last_sign_in_at not set: %+v %v", signedIn, err)
	}
	if _, err := st.RedeemSignInTicket(ticket, "acme", testHandle); !errors.Is(err, ErrSignInTicketInvalid) {
		t.Fatalf("a second redemption = %v, want ErrSignInTicketInvalid", err)
	}

	stolen, err := st.InTenant(DefaultTenantID).IssueSignInTicket(u.ID, link.ID, "acme", testHandle, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	other := strings.Repeat("f", 64)
	if _, err := st.RedeemSignInTicket(stolen, "acme", other); !errors.Is(err, ErrSignInTicketInvalid) {
		t.Fatalf("redemption with another browser's handle = %v", err)
	}
	if _, err := st.RedeemSignInTicket(stolen, "acme", testHandle); !errors.Is(err, ErrSignInTicketInvalid) {
		t.Fatalf("a ticket tried in another browser was not spent: %v", err)
	}

	// A browser that started a sign-in through another source does not
	// redeem this source's ticket, even with the right handle.
	crossed, err := st.InTenant(DefaultTenantID).IssueSignInTicket(u.ID, link.ID, "acme", testHandle, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.RedeemSignInTicket(crossed, "beta", testHandle); !errors.Is(err, ErrSignInTicketInvalid) {
		t.Fatalf("redemption for another source = %v", err)
	}

	expired, err := st.InTenant(DefaultTenantID).IssueSignInTicket(u.ID, link.ID, "acme", testHandle, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.DB().Model(&SignInTicket{}).Where("1 = 1").Update("expires_at", time.Now().UTC().Add(-time.Second)).Error; err != nil {
		t.Fatal(err)
	}
	if _, err := st.RedeemSignInTicket(expired, "acme", testHandle); !errors.Is(err, ErrSignInTicketInvalid) {
		t.Fatalf("an expired ticket = %v", err)
	}
	if _, err := st.RedeemSignInTicket("", "acme", testHandle); !errors.Is(err, ErrSignInTicketInvalid) {
		t.Fatalf("an empty ticket = %v", err)
	}
}

// A disabled account's ticket is refused as disabled; issuing sweeps the
// expired tickets, so the table holds only live ones.
func TestSignInTicketsRefuseDisabledAccountsAndAreSwept(t *testing.T) {
	st := openUserIdentitiesStore(t)
	u, link := linkedUser(t, st, "bob", "acme", "corp:7")
	ticket, err := st.InTenant(DefaultTenantID).IssueSignInTicket(u.ID, link.ID, "acme", testHandle, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.DisableUser(u.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := st.RedeemSignInTicket(ticket, "acme", testHandle); !errors.Is(err, ErrUserDisabled) {
		t.Fatalf("a disabled account's ticket = %v, want ErrUserDisabled", err)
	}
	if _, err := st.EnableUser(u.ID); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3; i++ {
		if _, err := st.InTenant(DefaultTenantID).IssueSignInTicket(u.ID, link.ID, "acme", testHandle, time.Minute); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.DB().Model(&SignInTicket{}).Where("1 = 1").Update("expires_at", time.Now().UTC().Add(-time.Second)).Error; err != nil {
		t.Fatal(err)
	}
	if _, err := st.InTenant(DefaultTenantID).IssueSignInTicket(u.ID, link.ID, "acme", testHandle, time.Minute); err != nil {
		t.Fatal(err)
	}
	var n int64
	if err := st.DB().Model(&SignInTicket{}).Count(&n).Error; err != nil || n != 1 {
		t.Fatalf("tickets after a sweep = %d %v, want 1", n, err)
	}
}

// An external account is created with role user and no password, never by
// matching a username; a taken username or a taken identity creates nothing.
func TestExternalAccountsAreCreatedLinkedAndPaged(t *testing.T) {
	st := openUserIdentitiesStore(t)
	u, _ := linkedUser(t, st, "carol", "acme", "corp:1")
	if u.Role != "user" || u.PasswordHash != "" || u.LocalAdmin {
		t.Fatalf("external user = %+v", u)
	}
	if _, err := st.AuthenticateUser("carol", ""); err == nil {
		t.Fatal("an external account signed in with an empty password")
	}
	if _, _, err := st.CreateExternalUser("admin", "acme", "corp:2"); !errors.Is(err, ErrUsernameTaken) {
		t.Fatalf("a taken username = %v", err)
	}
	if _, _, err := st.InTenant(DefaultTenantID).LinkedAccount("acme", "corp:2"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("a refused account left a link: %v", err)
	}
	if _, _, err := st.CreateExternalUser("carol2", "acme", "corp:1"); !errors.Is(err, ErrIdentityTaken) {
		t.Fatalf("a taken identity = %v", err)
	}
	if _, err := st.InTenant(DefaultTenantID).RenameLinkedAccount("acme", "corp:1", "admin"); !errors.Is(err, ErrUsernameTaken) {
		t.Fatalf("rename to a taken name = %v", err)
	}
	if got, err := st.InTenant(DefaultTenantID).RenameLinkedAccount("acme", "corp:1", "carol.c"); err != nil || got.Username != "carol.c" {
		t.Fatalf("rename = %+v %v", got, err)
	}
	for i := 2; i <= 5; i++ {
		linkedUser(t, st, fmt.Sprintf("user%d", i), "acme", fmt.Sprintf("corp:%d", i))
	}
	linkedUser(t, st, "elsewhere", "other", "x:1")
	var seen []string
	cursor := uint(0)
	for page := 0; ; page++ {
		rows, next, err := st.InTenant(DefaultTenantID).AccountsBySource("acme", cursor, 2)
		if err != nil {
			t.Fatal(err)
		}
		for _, r := range rows {
			seen = append(seen, r.Subject)
		}
		if next == 0 {
			break
		}
		if page > 5 {
			t.Fatal("paging does not end")
		}
		cursor = next
	}
	if strings.Join(seen, ",") != "corp:1,corp:2,corp:3,corp:4,corp:5" {
		t.Fatalf("pages = %v", seen)
	}
	if _, _, err := st.InTenant(DefaultTenantID).AccountsBySource("acme", 0, 0); !errors.Is(err, ErrInvalidIdentity) {
		t.Fatalf("limit 0 = %v", err)
	}
}

// Revoking a linked account's sessions ends them and nobody else's.
func TestRevokeLinkedAccountSessionsEndsOnlyThatAccountsSessions(t *testing.T) {
	st := openUserIdentitiesStore(t)
	u, _ := linkedUser(t, st, "dave", "acme", "corp:9")
	if _, _, err := st.CreateManagementSession(u, time.Hour, time.Hour); err != nil {
		t.Fatal(err)
	}
	var admin User
	if err := st.DB().Where("username = ?", "admin").First(&admin).Error; err != nil {
		t.Fatal(err)
	}
	if _, _, err := st.CreateManagementSession(&admin, time.Hour, time.Hour); err != nil {
		t.Fatal(err)
	}
	got, n, err := st.InTenant(DefaultTenantID).RevokeLinkedAccountSessions("acme", "corp:9")
	if err != nil || n != 1 || got.ID != u.ID {
		t.Fatalf("revoked %d %v, want 1", n, err)
	}
	var left int64
	if err := st.DB().Model(&ManagementSession{}).Count(&left).Error; err != nil || left != 1 {
		t.Fatalf("sessions left = %d %v, want the administrator's", left, err)
	}
}

// Concurrent creates of one new identity make one account: the writer
// connection serializes them, and every later one gets a typed error, never a
// raw constraint failure, which a first sign-in reads as "linked meanwhile"
// (extmodule TestConcurrentExternalSignUpsCreateOneAccount).
func TestConcurrentExternalCreatesAreRefusedWithTypedErrors(t *testing.T) {
	st := openUserIdentitiesStore(t)
	errs := make(chan error, 8)
	for i := 0; i < 8; i++ {
		go func() {
			_, _, err := st.CreateExternalUser("same", "acme", "corp:same")
			errs <- err
		}()
	}
	created := 0
	for i := 0; i < 8; i++ {
		switch err := <-errs; {
		case err == nil:
			created++
		case errors.Is(err, ErrIdentityTaken), errors.Is(err, ErrUsernameTaken):
		default:
			t.Fatalf("a racing sign-up failed with %v", err)
		}
	}
	if created != 1 {
		t.Fatalf("created %d accounts, want 1", created)
	}
}

// A username written past CreateExternalUser's read (another process sharing
// the database) meets the unique index, and the index's failure is read as
// ErrUsernameTaken, not passed on raw.
func TestTheUsernameIndexFailureIsATakenUsername(t *testing.T) {
	st := openUserIdentitiesStore(t)
	err := st.DB().Create(&User{TenantID: DefaultTenantID, Username: "admin", Role: "user"}).Error
	if err == nil {
		t.Fatal("a second account named admin was written")
	}
	if got := identityWriteError(err); !errors.Is(got, ErrIdentityTaken) {
		t.Fatalf("the index failure reads as %v", got)
	}
	// As CreateExternalUser calls it: inside the default tenant's handle.
	tenant := st.InTenant(DefaultTenantID)
	err = tenant.db().Transaction(func(tx *gorm.DB) error {
		return createExternalUserRow(tx, &User{TenantID: DefaultTenantID, Username: "admin", Role: "user"})
	})
	if !errors.Is(err, ErrUsernameTaken) {
		t.Fatalf("an account row meeting the username index = %v, want ErrUsernameTaken", err)
	}
}

// A connector's write reads the account's role in its own transaction: an
// account an administrator promoted after the connector last read it is
// refused, not written as an ordinary account.
func TestLinkedAccountWritesRefuseAnAccountPromotedMeanwhile(t *testing.T) {
	st := openUserIdentitiesStore(t)
	u, _ := linkedUser(t, st, "erin", "acme", "corp:3")
	if _, _, err := st.InTenant(DefaultTenantID).LinkedAccount("acme", "corp:3"); err != nil {
		t.Fatal(err)
	}
	if err := st.DB().Model(&User{}).Where("id = ?", u.ID).Update("role", "admin").Error; err != nil {
		t.Fatal(err)
	}
	if _, err := st.InTenant(DefaultTenantID).DisableLinkedAccount("acme", "corp:3"); !errors.Is(err, ErrProtectedAccount) {
		t.Fatalf("disable = %v, want ErrProtectedAccount", err)
	}
	if _, err := st.InTenant(DefaultTenantID).EnableLinkedAccount("acme", "corp:3"); !errors.Is(err, ErrProtectedAccount) {
		t.Fatalf("enable = %v, want ErrProtectedAccount", err)
	}
	if _, err := st.InTenant(DefaultTenantID).RenameLinkedAccount("acme", "corp:3", "erin.e"); !errors.Is(err, ErrProtectedAccount) {
		t.Fatalf("rename = %v, want ErrProtectedAccount", err)
	}
	if _, _, err := st.InTenant(DefaultTenantID).RevokeLinkedAccountSessions("acme", "corp:3"); !errors.Is(err, ErrProtectedAccount) {
		t.Fatalf("revoke sessions = %v, want ErrProtectedAccount", err)
	}
	got, err := st.UserByID(u.ID)
	if err != nil || got.DisabledAt != nil || got.Username != "erin" {
		t.Fatalf("the promoted account was written: %+v %v", got, err)
	}
	if _, err := st.InTenant(DefaultTenantID).DisableLinkedAccount("acme", "corp:none"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("disable without a link = %v, want ErrNotFound", err)
	}
}

// openSignInFileStore is a store on a database file, which has the read pool
// an in-memory store lacks, with an administrator and a linked user.
func openSignInFileStore(t *testing.T) (*Store, *User, *UserIdentity) {
	t.Helper()
	st, err := Open(filepath.Join(t.TempDir(), "gpuworks.db"), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if _, _, _, err := st.EnsureAdmin("admin", "gpuworks-test-password-2026"); err != nil {
		t.Fatal(err)
	}
	u, link := linkedUser(t, st, "carol", "acme", "corp:9")
	return st, u, link
}

// Two redemptions of one ticket at once: exactly one signs in, the other is
// IDENTITY_TICKET_INVALID, and the ticket is gone.
func TestConcurrentRedemptionsOfOneTicketSignInOnce(t *testing.T) {
	st, u, link := openSignInFileStore(t)
	for round := 0; round < 20; round++ {
		ticket, err := st.InTenant(DefaultTenantID).IssueSignInTicket(u.ID, link.ID, "acme", testHandle, time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		var wg sync.WaitGroup
		results := make([]error, 2)
		for i := range results {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				_, results[i] = st.RedeemSignInTicket(ticket, "acme", testHandle)
			}(i)
		}
		wg.Wait()
		ok, invalid := 0, 0
		for _, err := range results {
			switch {
			case err == nil:
				ok++
			case errors.Is(err, ErrSignInTicketInvalid):
				invalid++
			default:
				t.Fatalf("round %d: %v", round, err)
			}
		}
		if ok != 1 || invalid != 1 {
			t.Fatalf("round %d: %d sign-ins and %d refusals, want 1 and 1", round, ok, invalid)
		}
	}
	var left int64
	if err := st.DB().Model(&SignInTicket{}).Count(&left).Error; err != nil || left != 0 {
		t.Fatalf("tickets left = %d %v", left, err)
	}
}

// A ticket that does not exist is refused from the read pool: the redemption
// does not wait for the writer connection, which a long write holds.
func TestAnUnknownTicketDoesNotWaitForTheWriter(t *testing.T) {
	st, _, _ := openSignInFileStore(t)
	held := make(chan struct{})
	release := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- st.DB().Transaction(func(tx *gorm.DB) error {
			if err := tx.Exec("UPDATE users SET updated_at = updated_at").Error; err != nil {
				return err
			}
			close(held)
			<-release
			return nil
		})
	}()
	<-held
	// The writer is released after 3s whatever happens, so a redemption that
	// waits for it returns late instead of hanging the test.
	timer := time.AfterFunc(3*time.Second, func() { close(release) })
	start := time.Now()
	_, err := st.RedeemSignInTicket("no-such-ticket", "acme", testHandle)
	waited := time.Since(start)
	if timer.Stop() {
		close(release)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if !errors.Is(err, ErrSignInTicketInvalid) || waited > time.Second {
		t.Fatalf("unknown ticket = %v after %s, want ErrSignInTicketInvalid without waiting for the writer", err, waited)
	}
}

// A redemption whose ticket another redemption deleted after this one read it
// is refused: only the delete that removed the row signs in.
func TestARedemptionWhoseTicketWasDeletedMeanwhileIsRefused(t *testing.T) {
	st, u, link := openSignInFileStore(t)
	ticket, err := st.InTenant(DefaultTenantID).IssueSignInTicket(u.ID, link.ID, "acme", testHandle, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	st.signInRedeemHook = func(tx *gorm.DB) {
		if err := tx.Where("1 = 1").Delete(&SignInTicket{}).Error; err != nil {
			t.Error(err)
		}
	}
	if _, err := st.RedeemSignInTicket(ticket, "acme", testHandle); !errors.Is(err, ErrSignInTicketInvalid) {
		t.Fatalf("a ticket deleted meanwhile = %v, want ErrSignInTicketInvalid", err)
	}
	var signedIn UserIdentity
	if err := st.DB().First(&signedIn, link.ID).Error; err != nil || signedIn.LastSignInAt != nil {
		t.Fatalf("the refused redemption recorded a sign-in: %+v %v", signedIn, err)
	}
}

// A discarded ticket is gone, so it cannot be redeemed afterwards even in the
// browser it was bound to; discarding a ticket that does not exist is no
// error and reaches no row.
func TestADiscardedTicketCannotBeRedeemed(t *testing.T) {
	st, u, link := openSignInFileStore(t)
	ticket, err := st.InTenant(DefaultTenantID).IssueSignInTicket(u.ID, link.ID, "acme", testHandle, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	other, err := st.InTenant(DefaultTenantID).IssueSignInTicket(u.ID, link.ID, "acme", testHandle, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.DiscardSignInTicket(ticket); err != nil {
		t.Fatal(err)
	}
	if err := st.DiscardSignInTicket("no-such-ticket"); err != nil {
		t.Fatal(err)
	}
	if _, err := st.RedeemSignInTicket(ticket, "acme", testHandle); !errors.Is(err, ErrSignInTicketInvalid) {
		t.Fatalf("a discarded ticket redeems: %v", err)
	}
	if _, err := st.RedeemSignInTicket(other, "acme", testHandle); err != nil {
		t.Fatalf("another ticket was discarded with it: %v", err)
	}
}
