package store

import (
	"context"
	"errors"
	"path/filepath"
	"reflect"
	"testing"

	"gorm.io/gorm"

	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/store/pstate"
	"gpuworks.ai/gpuworks/pkg/extapi"
)

// A database whose pushed state tables predate the action restrictions
// gains their table once, with its marker, and a failure after the table
// rolls both back.
//
//	go test -tags tenantguard -run TestActionRestrictionMigration ./internal/server/store/
func TestActionRestrictionMigrationCreatesTheTableOnceAndRollsBackWhole(t *testing.T) {
	s := newTestStore(t)
	t.Cleanup(func() { _ = s.Close() })
	m := migrationByName(t, "pushed_state_action_restrictions")
	if m.Version <= migrationByName(t, "pushed_state_tables").Version || m.Version > LatestMigration(false) {
		t.Fatalf("version %d is not after the pushed state tables, or past the head", m.Version)
	}
	if err := s.db.Migrator().DropTable(&pstate.ActionRestriction{}); err != nil {
		t.Fatal(err)
	}
	if err := s.db.Exec("DELETE FROM schema_migrations WHERE version = ?", m.Version).Error; err != nil {
		t.Fatal(err)
	}

	boom := errors.New("after the table")
	failed := m
	failed.Apply = func(tx *gorm.DB) error {
		if err := m.Apply(tx); err != nil {
			return err
		}
		return boom
	}
	if err := applyMigration(s.db, failed); !errors.Is(err, boom) {
		t.Fatalf("failed apply = %v", err)
	}
	if s.db.Migrator().HasTable(&pstate.ActionRestriction{}) {
		t.Fatal("rolled back migration left the action restriction table")
	}
	var markers int64
	s.db.Model(&SchemaMigration{}).Where("version = ?", m.Version).Count(&markers)
	if markers != 0 {
		t.Fatal("rolled back migration left its marker")
	}

	for range 2 {
		if err := migrateDB(s.db, []migration{m}); err != nil {
			t.Fatal(err)
		}
	}
	s.db.Model(&SchemaMigration{}).Where("version = ? AND name = ?", m.Version, m.Name).Count(&markers)
	if markers != 1 {
		t.Fatalf("markers = %d, want 1", markers)
	}
	cols, err := s.db.Migrator().ColumnTypes(&pstate.ActionRestriction{})
	if err != nil {
		t.Fatal(err)
	}
	var names, keys []string
	for _, c := range cols {
		names = append(names, c.Name())
		if pk, _ := c.PrimaryKey(); pk {
			keys = append(keys, c.Name())
		}
		if nullable, ok := c.Nullable(); ok && nullable && c.Name() == "allow" {
			t.Error("the allowed set is nullable")
		}
	}
	if want := []string{"owner", "tenant_id", "user_id", "extension", "allow"}; !reflect.DeepEqual(names, want) {
		t.Fatalf("pstate_action_restriction columns = %v, want %v", names, want)
	}
	if want := []string{"owner", "tenant_id", "user_id", "extension"}; !reflect.DeepEqual(keys, want) {
		t.Fatalf("primary key = %v, want %v", keys, want)
	}
	dup := []pstate.ActionRestriction{{Owner: "acme", TenantID: 1, UserID: 7}, {Owner: "acme", TenantID: 1, UserID: 7}}
	if err := s.db.Create(&dup).Error; err == nil {
		t.Fatal("two rows of one owner's key were stored")
	}
}

func restrictionWrite(gen int64, rows ...pstate.ActionRestriction) pstate.TableWrite {
	const owner = "acme"
	w := pstate.TableWrite{Record: pstate.Owner{Owner: owner, Kind: extapi.KindActionRestrictions, Schema: 1, Generation: gen, Digest: "sha256:r"}, DeleteAll: true}
	for _, r := range rows {
		r.Owner = owner
		w.Insert.ActionRestrictions = append(w.Insert.ActionRestrictions, r)
	}
	return w
}

func storedRestrictions(t *testing.T, s *Store) []pstate.ActionRestriction {
	t.Helper()
	snap, err := s.LoadPushedState(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return snap.Rows.ActionRestrictions
}

// The rows are replaced with their table, read back in key order with
// their sets (an empty set as none), survive a restart, and go with a
// clear and with their owner.
//
//	go test -tags tenantguard -run TestActionRestrictionsAreWrittenWhole ./internal/server/store/
func TestActionRestrictionsAreWrittenWholeAndSurviveAReopen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "gpuworks.db")
	s, err := Open(path, bus.New())
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	first := restrictionWrite(1,
		pstate.ActionRestriction{TenantID: 1, UserID: 7, Allow: pstate.ActionSet{"deployments.read"}},
		pstate.ActionRestriction{TenantID: 1, Allow: pstate.ActionSet{"deployments.read", "nodes.read"}})
	if _, err := s.WritePushedState(ctx, &pstate.Batch{Tables: []pstate.TableWrite{first}}); err != nil {
		t.Fatal(err)
	}
	second := restrictionWrite(2,
		pstate.ActionRestriction{TenantID: 1, UserID: 7, Extension: "acme_reports", Allow: pstate.ActionSet{"acme_reports.read"}},
		pstate.ActionRestriction{TenantID: 2},
		pstate.ActionRestriction{TenantID: 1, Allow: pstate.ActionSet{"nodes.read"}})
	if _, err := s.WritePushedState(ctx, &pstate.Batch{Tables: []pstate.TableWrite{second}}); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if s, err = Open(path, bus.New()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	want := []pstate.ActionRestriction{
		{Owner: "acme", TenantID: 1, Allow: pstate.ActionSet{"nodes.read"}},
		{Owner: "acme", TenantID: 1, UserID: 7, Extension: "acme_reports", Allow: pstate.ActionSet{"acme_reports.read"}},
		{Owner: "acme", TenantID: 2},
	}
	if got := storedRestrictions(t, s); !reflect.DeepEqual(got, want) {
		t.Fatalf("after reopen = %+v, want %+v", got, want)
	}
	var raw string
	if err := s.db.Raw("SELECT allow FROM pstate_action_restriction WHERE tenant_id = 2").Scan(&raw).Error; err != nil || raw != "[]" {
		t.Fatalf("an empty set is stored as %q, %v", raw, err)
	}
	if _, err := s.WritePushedState(ctx, &pstate.Batch{Clear: []pstate.OwnerKind{{Owner: "acme", Kind: extapi.KindActionRestrictions}}}); err != nil {
		t.Fatal(err)
	}
	if got := storedRestrictions(t, s); len(got) != 0 {
		t.Fatalf("a clear left %+v", got)
	}
	if _, err := s.WritePushedState(ctx, &pstate.Batch{Tables: []pstate.TableWrite{restrictionWrite(1, pstate.ActionRestriction{TenantID: 1})}}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.WritePushedState(ctx, &pstate.Batch{Uninstall: []string{"acme"}}); err != nil {
		t.Fatal(err)
	}
	if got := storedRestrictions(t, s); len(got) != 0 {
		t.Fatalf("uninstall left %+v", got)
	}
}

// A stored set that is not a JSON array of names does not load: pushed
// state refuses to start rather than read a restriction it cannot.
func TestAnUnreadableActionSetFailsTheLoad(t *testing.T) {
	s := newTestStore(t)
	t.Cleanup(func() { _ = s.Close() })
	if err := s.db.Exec("INSERT INTO pstate_action_restriction (owner, tenant_id, user_id, extension, allow) VALUES ('acme', 1, 0, '', '{')").Error; err != nil {
		t.Fatal(err)
	}
	if _, err := s.LoadPushedState(context.Background()); err == nil {
		t.Fatal("an unreadable action set loaded")
	}
}
