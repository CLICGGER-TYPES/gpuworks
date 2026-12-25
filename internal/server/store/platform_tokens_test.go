package store

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/glebarez/sqlite"
	"gorm.io/gorm"

	"gpuworks.ai/gpuworks/internal/server/auth"
	"gpuworks.ai/gpuworks/internal/testenv/memdb"
)

func TestPlatformTokenLifecycle(t *testing.T) {
	s := newTestStore(t)
	if _, _, _, err := s.EnsureAdmin("admin", "gpuworks-test-password-2026"); err != nil {
		t.Fatal(err)
	}
	var admin User
	if err := s.db.Where("username = ?", "admin").First(&admin).Error; err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.InTenant(DefaultTenantID).CreatePlatformToken(admin.ID, "bad", "admin", nil); err == nil {
		t.Fatal("an unknown scope was accepted")
	}
	full, row, err := s.InTenant(DefaultTenantID).CreatePlatformToken(admin.ID, "ci", PlatformTokenRead, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(full, "gwp_") || len(full) != 47 || row.Prefix != full[:12] || strings.Contains(row.Hash, full) || row.Hash == "" {
		t.Fatalf("token %q row %+v", full, row)
	}
	got, user, err := s.VerifyPlatformToken(full)
	if err != nil || got.ID != row.ID || got.Scope != PlatformTokenRead || user.Username != "admin" || got.LastUsedAt == nil {
		t.Fatalf("verify = %+v %+v %v", got, user, err)
	}
	// last_used_at is written at most once a minute.
	first := *got.LastUsedAt
	again, _, _ := s.VerifyPlatformToken(full)
	if again.LastUsedAt == nil || !again.LastUsedAt.Equal(first) {
		t.Fatalf("last used moved within the minute: %v -> %v", first, again.LastUsedAt)
	}
	for _, bad := range []string{"", "gw-" + full[4:], full + "x", full[:len(full)-1]} {
		if tok, user, err := s.VerifyPlatformToken(bad); !errors.Is(err, ErrInvalidPlatformToken) || tok != nil || user != nil {
			t.Fatalf("%q = %+v %+v %v, want ErrInvalidPlatformToken", bad, tok, user, err)
		}
	}

	past := time.Now().Add(-time.Minute)
	expired, _, err := s.InTenant(DefaultTenantID).CreatePlatformToken(admin.ID, "old", PlatformTokenWrite, &past)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.VerifyPlatformToken(expired); !errors.Is(err, ErrInvalidPlatformToken) {
		t.Fatalf("an expired token = %v, want ErrInvalidPlatformToken", err)
	}
	rows, err := s.InTenant(DefaultTenantID).ListPlatformTokens(admin.ID)
	if err != nil || len(rows) != 2 || rows[0].Name != "old" {
		t.Fatalf("list = %+v %v", rows, err)
	}
	if others, _ := s.InTenant(DefaultTenantID).ListPlatformTokens(admin.ID + 1); len(others) != 0 {
		t.Fatalf("another user sees %d tokens", len(others))
	}
	if _, err := s.InTenant(DefaultTenantID).DeletePlatformToken(admin.ID+1, row.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("another user's revoke = %v", err)
	}
	if _, err := s.InTenant(DefaultTenantID).DeletePlatformToken(admin.ID, row.ID); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.VerifyPlatformToken(full); !errors.Is(err, ErrInvalidPlatformToken) {
		t.Fatalf("a revoked token = %v, want ErrInvalidPlatformToken", err)
	}

	// A token acts with its user as they are: a role changed or a user
	// deleted outside the store is picked up once the cached check lapses.
	full, _, _ = s.InTenant(DefaultTenantID).CreatePlatformToken(admin.ID, "role", PlatformTokenWrite, nil)
	if _, user, err := s.VerifyPlatformToken(full); err != nil || user.Role != "admin" {
		t.Fatalf("before the role change: %+v %v", user, err)
	}
	if err := s.db.Model(&User{}).Where("id = ?", admin.ID).Update("role", "user").Error; err != nil {
		t.Fatal(err)
	}
	if _, user, _ := s.VerifyPlatformToken(full); user.Role != "admin" {
		t.Fatalf("a cached check re-read the user: %+v", user)
	}
	s.platformTokens.forget(auth.HashPlatformToken(full))
	if _, user, err := s.VerifyPlatformToken(full); err != nil || user.Role != "user" {
		t.Fatalf("after the role change: %+v %v", user, err)
	}
	if err := s.db.Delete(&User{}, admin.ID).Error; err != nil {
		t.Fatal(err)
	}
	s.platformTokens.forget(auth.HashPlatformToken(full))
	if _, _, err := s.VerifyPlatformToken(full); !errors.Is(err, ErrInvalidPlatformToken) {
		t.Fatalf("a deleted user's token = %v, want ErrInvalidPlatformToken", err)
	}
}

// A revoke that lands while another request is reading the token must win:
// the read may not put the revoked token back into the cache.
func TestPlatformTokenRevokeRacingAVerifyIsNotCached(t *testing.T) {
	s := newTestStore(t)
	full, row, err := s.InTenant(DefaultTenantID).CreatePlatformToken(1, "race", PlatformTokenRead, nil)
	if err != nil {
		t.Fatal(err)
	}
	hash := auth.HashPlatformToken(full)
	generation := s.platformTokens.snapshot() // a verifier starts reading
	if _, err := s.InTenant(DefaultTenantID).DeletePlatformToken(1, row.ID); err != nil {
		t.Fatal(err)
	}
	s.platformTokens.remember(generation, hash, verifiedPlatformToken{token: *row, until: time.Now().Add(time.Hour)})
	if _, ok := s.platformTokens.lookup(hash, time.Now()); ok {
		t.Fatal("a read that raced the revoke was cached")
	}
	if _, _, err := s.VerifyPlatformToken(full); !errors.Is(err, ErrInvalidPlatformToken) {
		t.Fatalf("a revoked token = %v, want ErrInvalidPlatformToken", err)
	}
}

func TestPlatformTokensMigration(t *testing.T) {
	open := func(name string) *gorm.DB {
		db, err := gorm.Open(sqlite.Open(memdb.DSN(t, name)), &gorm.Config{})
		if err != nil {
			t.Fatal(err)
		}
		if err := db.AutoMigrate(&SchemaMigration{}); err != nil {
			t.Fatal(err)
		}
		return db
	}
	m := migrationByVersion(t, 137)
	db := open("platform-tokens")
	if err := migrateDB(db, []migration{m}); err != nil {
		t.Fatal(err)
	}
	for _, column := range []string{"UserID", "Name", "Prefix", "Hash", "Scope", "ExpiresAt", "LastUsedAt", "CreatedAt"} {
		if !db.Migrator().HasColumn(&PlatformToken{}, column) {
			t.Fatalf("platform_tokens lacks %s", column)
		}
	}
	if !db.Migrator().HasIndex(&PlatformToken{}, "Hash") {
		t.Fatal("platform_tokens.hash is not indexed")
	}
	var marker SchemaMigration
	if err := db.First(&marker, 137).Error; err != nil || marker.Name != "platform_tokens" {
		t.Fatalf("marker = %+v err=%v", marker, err)
	}
	if err := migrateDB(db, []migration{m}); err != nil {
		t.Fatalf("not idempotent: %v", err)
	}

	rollback := open("platform-tokens-rollback")
	want := errors.New("injected platform_tokens failure")
	failing := migration{Version: m.Version, Name: m.Name, Apply: func(tx *gorm.DB) error {
		if err := m.Apply(tx); err != nil {
			return err
		}
		return want
	}}
	if err := applyMigration(rollback, failing); !errors.Is(err, want) {
		t.Fatalf("error = %v", err)
	}
	if rollback.Migrator().HasTable(&PlatformToken{}) {
		t.Fatal("the table survived the failed migration")
	}
	if err := migrateDB(rollback, []migration{m}); err != nil || !rollback.Migrator().HasTable(&PlatformToken{}) {
		t.Fatalf("restart after rollback: err=%v", err)
	}
}

// Revoking a token announces it after the delete commits, so open streams
// re-check at once; a revoke that finds nothing or fails announces nothing.
func TestPlatformTokenRevokePublishesOnlyOnSuccess(t *testing.T) {
	s := newTestStore(t)
	_, row, err := s.InTenant(DefaultTenantID).CreatePlatformToken(1, "stream", PlatformTokenRead, nil)
	if err != nil {
		t.Fatal(err)
	}
	sub := s.Bus.Subscribe(4, "management-session")
	defer sub.Close()
	noEvent := func(what string) {
		t.Helper()
		select {
		case event := <-sub.C():
			t.Fatalf("%s published %+v", what, event)
		default:
		}
	}

	if _, err := s.InTenant(DefaultTenantID).DeletePlatformToken(2, row.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("another user's revoke = %v", err)
	}
	if _, err := s.InTenant(DefaultTenantID).DeletePlatformToken(1, row.ID+100); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown token revoke = %v", err)
	}
	noEvent("a revoke of nothing")

	want := errors.New("injected platform token delete failure")
	if err := s.db.Callback().Delete().Before("gorm:delete").Register("fail_platform_token_delete", func(tx *gorm.DB) {
		if tx.Statement.Table == "platform_tokens" {
			tx.AddError(want)
		}
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.InTenant(DefaultTenantID).DeletePlatformToken(1, row.ID); !errors.Is(err, want) {
		t.Fatalf("failing revoke = %v", err)
	}
	noEvent("a failed revoke")
	if err := s.db.Callback().Delete().Remove("fail_platform_token_delete"); err != nil {
		t.Fatal(err)
	}

	if _, err := s.InTenant(DefaultTenantID).DeletePlatformToken(1, row.ID); err != nil {
		t.Fatal(err)
	}
	select {
	case event := <-sub.C():
		if event.Key != strconv.FormatUint(uint64(row.ID), 10) || event.Reason != "platform-token-revoked" {
			t.Fatalf("event=%+v", event)
		}
	default:
		t.Fatal("a successful revoke published nothing")
	}
	noEvent("one revoke")
}

func TestVerifyPlatformTokenAt(t *testing.T) {
	s := newTestStore(t)
	if _, _, _, err := s.EnsureAdmin("admin", "gpuworks-test-password-2026"); err != nil {
		t.Fatal(err)
	}
	u, ok := s.VerifyUser("admin", "gpuworks-test-password-2026")
	if !ok {
		t.Fatal("verify")
	}
	// Token expires 30 s ago on the local wall clock, representing a token
	// still valid at a leader whose clock is 112 s behind this follower.
	base := time.Now().UTC()
	expiresAt := base.Add(-30 * time.Second)
	full, _, err := s.InTenant(DefaultTenantID).CreatePlatformToken(u.ID, "skewed", PlatformTokenRead, &expiresAt)
	if err != nil {
		t.Fatal(err)
	}
	// Local wall clock rejects it as expired.
	if _, _, err := s.VerifyPlatformTokenContext(context.Background(), full); !errors.Is(err, ErrInvalidPlatformToken) {
		t.Fatalf("local now err=%v, want ErrInvalidPlatformToken", err)
	}
	// Leader-adjusted time (base - 112 s < base - 30 s) accepts it.
	if tok, owner, err := s.VerifyPlatformTokenAt(context.Background(), full, base.Add(-112*time.Second)); err != nil || tok == nil || owner.ID != u.ID {
		t.Fatalf("leader-adjusted valid time: tok=%v owner=%v err=%v", tok, owner, err)
	}
	// Once leader-adjusted time reaches expiry, the cached entry is still rejected.
	if _, _, err := s.VerifyPlatformTokenAt(context.Background(), full, expiresAt); !errors.Is(err, ErrInvalidPlatformToken) {
		t.Fatalf("at leader expiry err=%v, want ErrInvalidPlatformToken", err)
	}
}
