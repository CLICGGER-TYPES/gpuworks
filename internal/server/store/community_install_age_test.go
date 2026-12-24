package store

import (
	"path/filepath"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/bus"
)

func TestPredatesTemplateMarket(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "gpuworks.db")
	open := func() *Store {
		s, err := Open(path, bus.New())
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	expect := func(s *Store, want bool) {
		t.Helper()
		if got, err := s.PredatesTemplateMarket(ctx); err != nil || got != want {
			t.Fatalf("got %t, %v; want %t", got, err, want)
		}
	}
	s := open()
	expect(s, false)
	if _, _, _, err := s.EnsureAdmin("admin", "gpuworks-test-password-2026"); err != nil {
		t.Fatal(err)
	}
	expect(s, false)
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s = open()
	defer func() { _ = s.Close() }()
	expect(s, false)
	// An installation that already had an account when this version applied
	// the market's migration, whatever was created afterwards.
	var market SchemaMigration
	if err := s.db.First(&market, "name = ?", communityCatalogMarker).Error; err != nil {
		t.Fatal(err)
	}
	if err := s.db.Model(&User{}).Where("username = ?", "admin").Update("created_at", market.AppliedAt.Add(-time.Hour).In(time.FixedZone("", 8*3600))).Error; err != nil {
		t.Fatal(err)
	}
	expect(s, true)
	if _, err := s.InTenant(1).CreateLocalUser("later", "", "gpuworks-test-password-2026"); err != nil {
		t.Fatal(err)
	}
	expect(s, true)
}
