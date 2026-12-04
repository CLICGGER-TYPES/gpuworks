//go:build tenantguard

package store

import (
	"errors"
	"testing"

	"gorm.io/gorm"
)

// Run with the tag that compiles the check in, as make test does:
//
//	CGO_ENABLED=0 go test -tags tenantguard -run TestTenantGuard ./internal/server/store/

// guardNote is a row with an association to an account, to join it by the
// association's name.
type guardNote struct {
	ID     uint
	UserID uint
	User   User
}

// guardHolder holds a note, to join the note's account through two
// associations.
type guardHolder struct {
	ID     uint
	NoteID uint
	Note   guardNote
}

// probe is a handle whose refusals come back as errors instead of ending the
// process, for the check's own tests.
func probe(t *testing.T, st *Store) (tenant1, tenant2 *TenantStore) {
	t.Helper()
	if err := st.DB().Create(&Tenant{ID: 2, Slug: "second", Name: "Second"}).Error; err != nil {
		t.Fatal(err)
	}
	return st.InTenant(DefaultTenantID), st.InTenant(2)
}

func refused(t *testing.T, what string, err error) {
	t.Helper()
	if !errors.Is(err, errTenantRefused) {
		t.Fatalf("%s = %v, want the tenant check's refusal", what, err)
	}
}

// Every way a statement on a tenant-owned table can leave its tenant is
// refused before it runs; the scoped forms pass. probeTenantGuard has the
// check treat each statement as store code's: without it, a statement a test
// file issues on the store's raw handle is test setup, left alone. Without the callbacks every
// refused statement here would run, and each one would read or change rows
// of another tenant or of no tenant.
func TestTenantGuardRefusesStatementsThatLeaveTheirTenant(t *testing.T) {
	st := openUserIdentitiesStore(t)
	first, second := probe(t, st)
	carol, _, err := second.CreateExternalUser("carol", "acme", "corp:9")
	if err != nil {
		t.Fatal(err)
	}
	h := probeTenantGuard(first.db())
	var u User
	var n int64

	// The scoped forms pass, an OR that GORM puts in parentheses included.
	if err := first.users(h).Where("username = ? OR username = ?", "admin", "nobody").Find(&[]User{}).Error; err != nil {
		t.Fatalf("a scoped read with a parenthesised OR was refused: %v", err)
	}
	if err := first.users(h).Where("username = ?", "admin").First(&u).Error; err != nil {
		t.Fatalf("a scoped read was refused: %v", err)
	}
	if err := acrossTenants(probeTenantGuard(st.db)).users().Count(&n).Error; err != nil || n != 2 {
		t.Fatalf("the cross-tenant handle counted %d (%v), want 2", n, err)
	}

	// A statement on a tenant-owned table from no handle at all.
	refused(t, "a read from the store's own handle", probeTenantGuard(st.db).Where("username = ?", "admin").First(&u).Error)
	refused(t, "a count from the store's own handle", probeTenantGuard(st.db).Model(&UserIdentity{}).Count(&n).Error)

	// From a tenant handle, but without its tenant, with another tenant's,
	// or with a predicate an OR undoes.
	refused(t, "a read without tenant_id", h.Model(&User{}).Where("username = ?", "admin").First(&u).Error)
	refused(t, "a read of another tenant's rows", second.users(probeTenantGuard(first.db())).First(&User{}, carol.ID).Error)
	refused(t, "a read with tenant_id under an OR", h.Model(&User{}).Where("tenant_id = ? OR username = ?", DefaultTenantID, "carol").Find(&[]User{}).Error)
	refused(t, "a read widened by Or", first.users(h).Or("username = ?", "carol").Find(&[]User{}).Error)
	refused(t, "a read widened by an OR after a newline", first.users(h).Where("id = ?\nOR 1 = 1", carol.ID).Find(&[]User{}).Error)
	refused(t, "a read widened by an OR after a tab", first.users(h).Where("id = ?\tor 1 = 1", carol.ID).Find(&[]User{}).Error)
	refused(t, "a read that only selects tenant_id", h.Model(&User{}).Select("tenant_id").Find(&[]User{}).Error)
	refused(t, "an update that moves a row without the predicate", h.Model(&User{}).Where("id = ?", carol.ID).Update("tenant_id", DefaultTenantID).Error)
	refused(t, "a delete without the predicate", h.Where("id = ?", carol.ID).Delete(&UserIdentity{}).Error)

	// Joins, subqueries and raw SQL reach a tenant-owned table the outer
	// predicate does not scope.
	refused(t, "a join onto users", first.identities(h).Joins("JOIN users ON users.id = user_identities.user_id").Find(&[]UserIdentity{}).Error)
	refused(t, "a subquery on users", h.Model(&ManagementSession{}).Where("user_id IN (?)", h.Model(&User{}).Select("id")).Find(&[]ManagementSession{}).Error)
	refused(t, "a WHERE naming users", h.Model(&ManagementSession{}).Where("user_id IN (SELECT id FROM users WHERE role = 'admin')").Find(&[]ManagementSession{}).Error)
	refused(t, "a raw read", h.Raw("SELECT count(*) FROM users").Scan(&n).Error)
	refused(t, "a raw comma join", h.Raw("SELECT * FROM sign_in_tickets, users WHERE users.id = 1").Scan(&[]User{}).Error)
	refused(t, "a raw INSERT ... SELECT", h.Exec("INSERT INTO users (tenant_id, username) SELECT 1, username || '2' FROM users").Error)
	if err := st.DB().Exec("CREATE TABLE guard_notes (id integer PRIMARY KEY, user_id integer)").Error; err != nil {
		t.Fatal(err)
	}
	refused(t, "a join of an association on users", h.Joins("User").Find(&[]guardNote{}).Error)
	if err := st.DB().Exec("CREATE TABLE guard_holders (id integer PRIMARY KEY, note_id integer)").Error; err != nil {
		t.Fatal(err)
	}
	refused(t, "a join of a nested association on users", h.Joins("Note.User").Find(&[]guardHolder{}).Error)
	refused(t, "an inner join of a nested association on users", h.InnerJoins("Note.User").Find(&[]guardHolder{}).Error)
	passed(t, "a join of an association on a platform table", h.Joins("Note").Find(&[]guardHolder{}).Error)
	refused(t, "a join onto a subquery on users", h.Model(&ManagementSession{}).Joins("JOIN (?) AS u ON u.id = management_sessions.user_id", h.Model(&User{}).Select("id")).Find(&[]ManagementSession{}).Error)

	// A table expression: GORM takes the alias for the table, or leaves the
	// table empty for a quoted name it cannot parse, so neither escapes the
	// check through Statement.Table.
	refused(t, "a read of users under an alias", first.mark(probeTenantGuard(st.db)).Table("users AS u").Where("tenant_id = ?", DefaultTenantID).Find(&[]User{}).Error)
	refused(t, "a count of users under a bare alias", h.Table("users u").Count(&n).Error)
	refused(t, "a count of quoted users from the store's own handle", probeTenantGuard(st.db).Table("`users`").Count(&n).Error)
	refused(t, "a count of quoted users without the predicate", h.Table("`users`").Count(&n).Error)
	if err := h.Table("`users`").Where("tenant_id = ?", DefaultTenantID).Count(&n).Error; err != nil {
		t.Fatalf("a scoped count of quoted users was refused: %v", err)
	}
	refused(t, "a read from a subquery on users", h.Table("(?) AS u", h.Model(&User{})).Find(&[]User{}).Error)
	refused(t, "a map row on quoted users of another tenant", h.Table("`users`").Create(map[string]any{"tenant_id": 2, "username": "q", "role": "user"}).Error)

	// Inserts: from a tenant handle, with that tenant on every row.
	refused(t, "an insert from the store's own handle", probeTenantGuard(st.db).Create(&User{TenantID: DefaultTenantID, Username: "x", Role: "user"}).Error)
	refused(t, "an insert of another tenant's row", h.Create(&User{TenantID: 2, Username: "x", Role: "user"}).Error)
	refused(t, "an insert that forgets its tenant", h.Create(&User{Username: "x", Role: "user"}).Error)
	batch := []User{{TenantID: DefaultTenantID, Username: "y", Role: "user"}, {TenantID: 2, Username: "z", Role: "user"}}
	refused(t, "a batch with one row of another tenant", h.Create(&batch).Error)
	// Rows given as maps, on the model or on the table alone.
	refused(t, "a map row of another tenant", h.Model(&User{}).Create(map[string]any{"tenant_id": 2, "username": "m", "role": "user"}).Error)
	refused(t, "a map row on the table of another tenant", h.Table("users").Create(map[string]any{"TenantID": TenantID(2), "username": "m", "role": "user"}).Error)
	refused(t, "a map row without its tenant", h.Table("users").Create(map[string]any{"username": "m", "role": "user"}).Error)
	refused(t, "a map row with a nil tenant", h.Table("users").Create(map[string]any{"tenant_id": nil, "username": "m", "role": "user"}).Error)
	refused(t, "a batch of map rows with one of another tenant", h.Table("users").Create([]map[string]any{
		{"tenant_id": 1, "username": "m1", "role": "user"}, {"tenant_id": 2, "username": "m2", "role": "user"},
	}).Error)
	refused(t, "a map row from the store's own handle", probeTenantGuard(st.db).Table("users").Create(map[string]any{"tenant_id": 1, "username": "m", "role": "user"}).Error)
	if err := h.Table("users").Create(map[string]any{"tenant_id": 1, "username": "mara", "role": "user", "local_admin": false}).Error; err != nil {
		t.Fatalf("a map row of the handle's own tenant was refused: %v", err)
	}
	refused(t, "an insert through the cross-tenant handle", acrossTenants(probeTenantGuard(st.db)).db.Create(&User{TenantID: DefaultTenantID, Username: "w", Role: "user"}).Error)
	if err := h.Create(&User{TenantID: DefaultTenantID, Username: "dora", Role: "user"}).Error; err != nil {
		t.Fatalf("an insert of the handle's own tenant was refused: %v", err)
	}

	// An identity link carries its user's tenant.
	link := UserIdentity{UserID: carol.ID, TenantID: DefaultTenantID, Source: "acme", Subject: "corp:10"}
	refused(t, "a link in another tenant than its user's", first.mark(probeTenantGuard(st.db)).Create(&link).Error)
	refused(t, "a map link in another tenant than its user's", first.mark(probeTenantGuard(st.db)).Table("user_identities").Create(map[string]any{
		"user_id": carol.ID, "tenant_id": 1, "source": "acme", "subject": "corp:11",
	}).Error)

	// A table that is not tenant-owned is not checked.
	if err := probeTenantGuard(st.db).Model(&Node{}).Count(&n).Error; err != nil {
		t.Fatalf("a read of another table was refused: %v", err)
	}
}

// The store's account methods pass the check in a second tenant too: every
// statement they issue carries the tenant of the handle they run on. A
// method that wrote the default tenant's 1 instead would be refused here,
// and on the default tenant alone such a mistake is invisible.
func TestTenantGuardPassesTheAccountMethodsInASecondTenant(t *testing.T) {
	st := openUserIdentitiesStore(t)
	_, second := probe(t, st)
	carol, link, err := second.CreateExternalUser("carol", "acme", "corp:9")
	if err != nil {
		t.Fatal(err)
	}
	if carol.TenantID != 2 || link.TenantID != 2 {
		t.Fatalf("carol is in tenant %d, her link in %d; want 2", carol.TenantID, link.TenantID)
	}
	if _, err := second.UserByID(carol.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := second.ListUsers(); err != nil {
		t.Fatal(err)
	}
	if _, err := second.FindUserByIdentity("acme", "corp:9"); err != nil {
		t.Fatal(err)
	}
	if _, err := second.LinkIdentity(carol.ID, "acme", "corp:10"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := second.AccountsBySource("acme", 0, 10); err != nil {
		t.Fatal(err)
	}
	if _, err := second.RenameLinkedAccount("acme", "corp:9", "carol2"); err != nil {
		t.Fatal(err)
	}
	if _, err := second.DisableLinkedAccount("acme", "corp:9"); err != nil {
		t.Fatal(err)
	}
	if _, err := second.EnableLinkedAccount("acme", "corp:9"); err != nil {
		t.Fatal(err)
	}
	if _, err := second.UnlinkIdentity(carol.ID, link.ID); err != nil {
		t.Fatal(err)
	}
}

// A statement a test file issues on the store's raw handle is test setup: the
// check lets it through. Without this, every test that writes a fixture
// account with st.DB() would end the process.
func TestTenantGuardLeavesATestFilesOwnStatementsAlone(t *testing.T) {
	st := openUserIdentitiesStore(t)
	var u User
	if err := st.DB().Where("username = ?", "admin").First(&u).Error; err != nil {
		t.Fatalf("a test file's read on Store.DB(): %v", err)
	}
	if err := st.DB().Create(&User{TenantID: DefaultTenantID, Username: "fixture", Role: "user"}).Error; err != nil {
		t.Fatalf("a test file's insert on Store.DB(): %v", err)
	}
	var n int64
	if err := st.DB().Raw("SELECT count(*) FROM users").Scan(&n).Error; err != nil || n != 2 {
		t.Fatalf("a test file's raw count on Store.DB() = %d (%v), want 2", n, err)
	}
}

// A mark takes a db that has not started a statement, so the tagged mark (a
// Session) and the untagged one (db itself) behave the same: the store's
// db, a transaction and another mark are accepted, a db carrying conditions
// is refused.
func TestTenantMarksTakeOnlyAFreshDB(t *testing.T) {
	st := openUserIdentitiesStore(t)
	mustPanic := func(what string, mark func()) {
		t.Helper()
		defer func() {
			if recover() == nil {
				t.Errorf("%s did not panic", what)
			}
		}()
		mark()
	}
	_ = markTenant(st.db, DefaultTenantID)
	_ = markParentIDs(markTenant(st.reader(), DefaultTenantID), "users", "id = ?", 1)
	if err := st.db.Transaction(func(tx *gorm.DB) error {
		_ = markAcrossTenants(tx)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	mustPanic("markTenant on a chain", func() { markTenant(st.db.Where("id = ?", 1), DefaultTenantID) })
	mustPanic("markAcrossTenants on a model", func() { markAcrossTenants(st.db.Model(&User{})) })
	mustPanic("markParentIDs on a table", func() { markParentIDs(st.db.Table("users"), "users", "id = ?", 1) })
}
