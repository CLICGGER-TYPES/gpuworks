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

// A database whose pushed state tables predate the count limits gains their
// table once, with its marker, and a failure after the table rolls both
// back.
//
//	go test -tags tenantguard -run 'TestCountLimit' ./internal/server/store/
func TestCountLimitMigrationCreatesTheTableOnceAndRollsBackWhole(t *testing.T) {
	s := newTestStore(t)
	t.Cleanup(func() { _ = s.Close() })
	m := migrationByName(t, "pushed_state_count_limits")
	if m.Version <= migrationByName(t, "pushed_state_action_restrictions").Version || m.Version > LatestMigration(false) {
		t.Fatalf("version %d is not after the action restrictions, or past the head", m.Version)
	}
	if err := s.db.Migrator().DropTable(&pstate.CountLimit{}); err != nil {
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
	if s.db.Migrator().HasTable(&pstate.CountLimit{}) {
		t.Fatal("rolled back migration left the count limit table")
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
	cols, err := s.db.Migrator().ColumnTypes(&pstate.CountLimit{})
	if err != nil {
		t.Fatal(err)
	}
	var names, keys []string
	for _, c := range cols {
		names = append(names, c.Name())
		if pk, _ := c.PrimaryKey(); pk {
			keys = append(keys, c.Name())
		}
		if nullable, ok := c.Nullable(); ok && nullable && (c.Name() == "max" || c.Name() == "notice_code") {
			t.Errorf("%s is nullable", c.Name())
		}
	}
	if want := []string{"owner", "tenant_id", "dimension", "gpu_model", "max", "notice_code"}; !reflect.DeepEqual(names, want) {
		t.Fatalf("pstate_count_limit columns = %v, want %v", names, want)
	}
	if want := []string{"owner", "tenant_id", "dimension", "gpu_model"}; !reflect.DeepEqual(keys, want) {
		t.Fatalf("primary key = %v, want %v", keys, want)
	}
	dup := []pstate.CountLimit{{Owner: "acme", TenantID: 1, Dimension: "cards", Max: 1}, {Owner: "acme", TenantID: 1, Dimension: "cards", Max: 2}}
	if err := s.db.Create(&dup).Error; err == nil {
		t.Fatal("two rows of one owner's key were stored")
	}
}

func countLimitWrite(gen int64, all bool, deleted []string, rows ...pstate.CountLimit) pstate.TableWrite {
	const owner = "acme"
	w := pstate.TableWrite{Record: pstate.Owner{Owner: owner, Kind: extapi.KindCountLimits, Schema: 1, Generation: gen, Digest: "sha256:c"},
		DeleteAll: all, DeleteEntries: deleted}
	for _, r := range rows {
		r.Owner = owner
		w.Insert.CountLimits = append(w.Insert.CountLimits, r)
	}
	return w
}

func storedCountLimits(t *testing.T, s *Store) ([]pstate.CountLimit, []pstate.NoticeParam) {
	t.Helper()
	snap, err := s.LoadPushedState(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return snap.Rows.CountLimits, snap.Rows.Params
}

// A push replaces only the rows whose entries changed, each with its
// notice's parameters; the rows survive a restart in key order and go
// with a clear and with their owner. An entry that is not a limit's key
// fails the write rather than delete the wrong rows.
func TestCountLimitsAreReplacedByEntryAndSurviveAReopen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "gpuworks.db")
	s, err := Open(path, bus.New())
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	branch := "east"
	first := countLimitWrite(1, true, nil,
		pstate.CountLimit{TenantID: 1, Dimension: "cards", Max: 8},
		pstate.CountLimit{TenantID: 1, Dimension: "cards", GPUModel: "A100-SXM4-80GB", Max: 4, NoticeCode: "ACME_SHARE"},
		pstate.CountLimit{TenantID: 2, Dimension: "deployments", Max: 3})
	first.Insert.Params = []pstate.NoticeParam{{Owner: "acme", Kind: extapi.KindCountLimits, Entry: "1/cards/A100-SXM4-80GB", Slot: pstate.SlotLimit, Key: "branch", Str: &branch}}
	if _, err := s.WritePushedState(ctx, &pstate.Batch{Tables: []pstate.TableWrite{first}}); err != nil {
		t.Fatal(err)
	}
	// The second push lowers the model's row (and drops its notice) and
	// removes tenant 2's row; tenant 1's cards row is not written.
	second := countLimitWrite(2, false, []string{"1/cards/A100-SXM4-80GB", "2/deployments/"},
		pstate.CountLimit{TenantID: 1, Dimension: "cards", GPUModel: "A100-SXM4-80GB", Max: 2})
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
	want := []pstate.CountLimit{
		{Owner: "acme", TenantID: 1, Dimension: "cards", Max: 8},
		{Owner: "acme", TenantID: 1, Dimension: "cards", GPUModel: "A100-SXM4-80GB", Max: 2},
	}
	got, params := storedCountLimits(t, s)
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("after reopen = %+v, want %+v", got, want)
	}
	if len(params) != 0 {
		t.Fatalf("the replaced row's notice parameters stayed: %+v", params)
	}
	bad := countLimitWrite(3, false, []string{"cards"})
	if _, err := s.WritePushedState(ctx, &pstate.Batch{Tables: []pstate.TableWrite{bad}}); err == nil {
		t.Fatal("an entry that names no limit was written")
	}
	if got, _ := storedCountLimits(t, s); !reflect.DeepEqual(got, want) {
		t.Fatalf("a refused write changed the rows: %+v", got)
	}
	if _, err := s.WritePushedState(ctx, &pstate.Batch{Clear: []pstate.OwnerKind{{Owner: "acme", Kind: extapi.KindCountLimits}}}); err != nil {
		t.Fatal(err)
	}
	if got, _ := storedCountLimits(t, s); len(got) != 0 {
		t.Fatalf("a clear left %+v", got)
	}
	if _, err := s.WritePushedState(ctx, &pstate.Batch{Tables: []pstate.TableWrite{countLimitWrite(1, true, nil, pstate.CountLimit{TenantID: 1, Dimension: "cards", Max: 1})}}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.WritePushedState(ctx, &pstate.Batch{Uninstall: []string{"acme"}}); err != nil {
		t.Fatal(err)
	}
	if got, _ := storedCountLimits(t, s); len(got) != 0 {
		t.Fatalf("uninstall left %+v", got)
	}
}
