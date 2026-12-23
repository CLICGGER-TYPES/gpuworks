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

// A database whose pushed state tables predate the tenant capacity gains
// its table once, with its marker, and a failure after the table rolls both
// back.
//
//	go test -tags tenantguard -run 'TestTenantCapacity' ./internal/server/store/
func TestTenantCapacityMigrationCreatesTheTableOnceAndRollsBackWhole(t *testing.T) {
	s := newTestStore(t)
	t.Cleanup(func() { _ = s.Close() })
	m := migrationByName(t, "pushed_state_tenant_capacity")
	if m.Version <= migrationByName(t, "pushed_state_count_limits").Version || m.Version > LatestMigration(false) {
		t.Fatalf("version %d is not after the count limits, or past the head", m.Version)
	}
	if err := s.db.Migrator().DropTable(&pstate.TenantCapacity{}); err != nil {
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
	if s.db.Migrator().HasTable(&pstate.TenantCapacity{}) {
		t.Fatal("rolled back migration left the tenant capacity table")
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
	cols, err := s.db.Migrator().ColumnTypes(&pstate.TenantCapacity{})
	if err != nil {
		t.Fatal(err)
	}
	var names, keys []string
	for _, c := range cols {
		names = append(names, c.Name())
		if pk, _ := c.PrimaryKey(); pk {
			keys = append(keys, c.Name())
		}
		nullable, ok := c.Nullable()
		if ok && nullable == (c.Name() == "refuse_code") {
			t.Errorf("%s nullable = %t", c.Name(), nullable)
		}
	}
	if want := []string{"owner", "max_tenants", "refuse_code"}; !reflect.DeepEqual(names, want) {
		t.Fatalf("pstate_tenant_capacity columns = %v, want %v", names, want)
	}
	if want := []string{"owner"}; !reflect.DeepEqual(keys, want) {
		t.Fatalf("primary key = %v, want %v", keys, want)
	}
	dup := []pstate.TenantCapacity{{Owner: "acme", RefuseCode: "ACME_FULL"}, {Owner: "acme", RefuseCode: "ACME_FULL"}}
	if err := s.db.Create(&dup).Error; err == nil {
		t.Fatal("two rows of one owner were stored")
	}
}

func tenantCapacityWrite(gen int64, max *int64, code string) pstate.TableWrite {
	const owner = "acme"
	return pstate.TableWrite{Record: pstate.Owner{Owner: owner, Kind: extapi.KindTenantCapacity, Schema: 1, Generation: gen, Digest: "sha256:t"},
		DeleteAll: true, Insert: pstate.Rows{TenantCapacity: []pstate.TenantCapacity{{Owner: owner, MaxTenants: max, RefuseCode: code}}}}
}

func storedTenantCapacity(t *testing.T, s *Store) ([]pstate.TenantCapacity, []pstate.NoticeParam) {
	t.Helper()
	snap, err := s.LoadPushedState(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return snap.Rows.TenantCapacity, snap.Rows.Params
}

// A push replaces the owner's one row, its refusal's parameters with it, a
// capacity of none stored as NULL; the row survives a restart and goes
// with a clear and with its owner.
func TestTenantCapacityIsReplacedWholeAndSurvivesAReopen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "gpuworks.db")
	s, err := Open(path, bus.New())
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	three, plan := int64(3), "basic"
	first := tenantCapacityWrite(1, &three, "ACME_FULL")
	first.Insert.Params = []pstate.NoticeParam{{Owner: "acme", Kind: extapi.KindTenantCapacity, Entry: "", Slot: pstate.SlotRefuse, Key: "plan", Str: &plan}}
	if _, err := s.WritePushedState(ctx, &pstate.Batch{Tables: []pstate.TableWrite{first}}); err != nil {
		t.Fatal(err)
	}
	if got, params := storedTenantCapacity(t, s); len(got) != 1 || got[0].MaxTenants == nil || *got[0].MaxTenants != 3 || len(params) != 1 || *params[0].Str != "basic" {
		t.Fatalf("first push = %+v, %+v", got, params)
	}
	// The second push sets no capacity and drops the parameters.
	if _, err := s.WritePushedState(ctx, &pstate.Batch{Tables: []pstate.TableWrite{tenantCapacityWrite(2, nil, "ACME_FULL")}}); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if s, err = Open(path, bus.New()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	want := []pstate.TenantCapacity{{Owner: "acme", RefuseCode: "ACME_FULL"}}
	got, params := storedTenantCapacity(t, s)
	if !reflect.DeepEqual(got, want) || len(params) != 0 {
		t.Fatalf("after reopen = %+v, %+v, want %+v and no parameters", got, params, want)
	}
	// A write of an older generation is stale and changes nothing.
	res, err := s.WritePushedState(ctx, &pstate.Batch{Tables: []pstate.TableWrite{tenantCapacityWrite(2, &three, "ACME_FULL")}})
	if err != nil || len(res.Stale) != 1 {
		t.Fatalf("stale write = %+v, %v", res, err)
	}
	if got, _ := storedTenantCapacity(t, s); !reflect.DeepEqual(got, want) {
		t.Fatalf("a stale write changed the row: %+v", got)
	}
	if _, err := s.WritePushedState(ctx, &pstate.Batch{Clear: []pstate.OwnerKind{{Owner: "acme", Kind: extapi.KindTenantCapacity}}}); err != nil {
		t.Fatal(err)
	}
	if got, _ := storedTenantCapacity(t, s); len(got) != 0 {
		t.Fatalf("a clear left %+v", got)
	}
	if _, err := s.WritePushedState(ctx, &pstate.Batch{Tables: []pstate.TableWrite{tenantCapacityWrite(1, &three, "ACME_FULL")}}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.WritePushedState(ctx, &pstate.Batch{Uninstall: []string{"acme"}}); err != nil {
		t.Fatal(err)
	}
	if got, _ := storedTenantCapacity(t, s); len(got) != 0 {
		t.Fatalf("uninstall left %+v", got)
	}
}
