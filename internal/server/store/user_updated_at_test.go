package store

import (
	"testing"
	"time"
)

// An account a write answers is the row as written: updated_at is the time
// the write stored, not the value read before it. Disable, enable and a
// connector's rename each move updated_at, and what they return equals what
// a later read finds.
func TestAccountWritesAnswerTheUpdatedAtTheyStored(t *testing.T) {
	st := openUserIdentitiesStore(t)
	u, _, err := st.CreateExternalUser("frank", "acme", "u-frank")
	if err != nil {
		t.Fatal(err)
	}
	old := time.Date(2026, 11, 2, 9, 0, 0, 0, time.UTC)
	backdate := func() {
		t.Helper()
		if err := st.DB().Exec("UPDATE users SET updated_at = ? WHERE id = ?", old, u.ID).Error; err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		name  string
		write func() (*User, error)
	}{
		{"disable", func() (*User, error) { return st.DisableUser(u.ID) }},
		{"enable", func() (*User, error) { return st.EnableUser(u.ID) }},
		{"disable linked", func() (*User, error) { return st.InTenant(DefaultTenantID).DisableLinkedAccount("acme", "u-frank") }},
		{"enable linked", func() (*User, error) { return st.InTenant(DefaultTenantID).EnableLinkedAccount("acme", "u-frank") }},
		{"rename linked", func() (*User, error) {
			return st.InTenant(DefaultTenantID).RenameLinkedAccount("acme", "u-frank", "frank2")
		}},
	} {
		backdate()
		got, err := tc.write()
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		stored, err := st.UserByID(u.ID)
		if err != nil {
			t.Fatal(err)
		}
		if !stored.UpdatedAt.After(old) {
			t.Fatalf("%s did not move updated_at: %v", tc.name, stored.UpdatedAt)
		}
		if !got.UpdatedAt.Equal(stored.UpdatedAt) {
			t.Fatalf("%s answered updated_at %v, the row has %v", tc.name, got.UpdatedAt, stored.UpdatedAt)
		}
	}
	// A write that changes nothing leaves updated_at, and answers it.
	backdate()
	got, err := st.EnableUser(u.ID)
	if err != nil {
		t.Fatal(err)
	}
	if stored, _ := st.UserByID(u.ID); !got.UpdatedAt.Equal(old) || !stored.UpdatedAt.Equal(old) {
		t.Fatalf("enabling an enabled account answered %v, the row has %v; want both %v", got.UpdatedAt, stored.UpdatedAt, old)
	}
}
