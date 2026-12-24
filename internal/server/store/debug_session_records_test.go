package store

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"testing"
	"time"

	"gorm.io/gorm"
)

// The debug session records' table is created once with its marker, and a
// failure after the table rolls both back.
//
//	go test -run 'TestDebugSessionRecord' ./internal/server/store/
func TestDebugSessionRecordsMigrationCreatesTheTableOnceAndRollsBackWhole(t *testing.T) {
	s := newTestStore(t)
	t.Cleanup(func() { _ = s.Close() })
	m := migrationByName(t, "debug_session_records")
	if m.Version <= migrationByName(t, "instance_replaces").Version || m.Version > LatestMigration(false) {
		t.Fatalf("version %d is not after instance_replaces, or past the head", m.Version)
	}
	if err := s.db.Migrator().DropTable(&DebugSessionRecord{}); err != nil {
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
	if s.db.Migrator().HasTable(&DebugSessionRecord{}) {
		t.Fatal("rolled back migration left the table")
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
	cols, err := s.db.Migrator().ColumnTypes(&DebugSessionRecord{})
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, c := range cols {
		names = append(names, c.Name())
	}
	if want := []string{"id", "started_by", "started_at", "until", "ended", "ended_at"}; !reflect.DeepEqual(names, want) {
		t.Fatalf("columns = %v, want %v", names, want)
	}
}

// A record is opened once, ended once (a later end keeps the first reason),
// the open ones but the kept one are ended together, and the last is the
// latest started.
func TestDebugSessionRecordsOpenEndAndLast(t *testing.T) {
	s := newTestStore(t)
	t.Cleanup(func() { _ = s.Close() })
	ctx := context.Background()
	if _, ok, err := s.LastDebugSession(ctx); ok || err != nil {
		t.Fatalf("last of none = %v, %v", ok, err)
	}
	base := time.Date(2026, 12, 9, 10, 0, 0, 0, time.FixedZone("CST", 8*3600))
	for i, id := range []string{"a", "b", "c"} {
		at := base.Add(time.Duration(i) * time.Minute)
		if err := s.OpenDebugSession(ctx, DebugSessionRecord{ID: id, StartedBy: "admin", StartedAt: at, Until: at.Add(10 * time.Minute), Ended: "stopped"}); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.OpenDebugSession(ctx, DebugSessionRecord{ID: "a", StartedAt: base}); err == nil {
		t.Fatal("a session was recorded twice")
	}
	last, ok, err := s.LastDebugSession(ctx)
	if err != nil || !ok || last.ID != "c" || last.Ended != "" || last.EndedAt != nil || !last.StartedAt.Equal(base.Add(2*time.Minute)) {
		t.Fatalf("last = %+v, %v, %v", last, ok, err)
	}
	if err := s.EndDebugSession(ctx, "a", "deadline", base.Add(10*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if err := s.EndDebugSession(ctx, "a", "leader_change", base.Add(11*time.Minute)); err != nil {
		t.Fatal(err)
	}
	ended, err := s.EndOpenDebugSessions(ctx, "c", "leader_change", base.Add(12*time.Minute))
	if err != nil || !reflect.DeepEqual(ended, []string{"b"}) {
		t.Fatalf("ended open = %v, %v", ended, err)
	}
	want := map[string]string{"a": "deadline", "b": "leader_change", "c": ""}
	for id, reason := range want {
		var rec DebugSessionRecord
		if err := s.db.First(&rec, "id = ?", id).Error; err != nil {
			t.Fatal(err)
		}
		if rec.Ended != reason || (reason == "") != (rec.EndedAt == nil) {
			t.Fatalf("%s = %+v, want ended %q", id, rec, reason)
		}
	}
	if ended, err := s.EndOpenDebugSessions(ctx, "", "server_stopped", base.Add(13*time.Minute)); err != nil || !reflect.DeepEqual(ended, []string{"c"}) {
		t.Fatalf("ended open with none kept = %v, %v", ended, err)
	}
}

// Only the latest records are kept.
func TestDebugSessionRecordsKeepTheLatest(t *testing.T) {
	s := newTestStore(t)
	t.Cleanup(func() { _ = s.Close() })
	ctx := context.Background()
	base := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)
	for i := range debugSessionRecordsKept + 3 {
		at := base.Add(time.Duration(i) * time.Minute)
		if err := s.OpenDebugSession(ctx, DebugSessionRecord{ID: fmt.Sprintf("s%03d", i), StartedAt: at, Until: at.Add(time.Minute)}); err != nil {
			t.Fatal(err)
		}
	}
	var n int64
	s.db.Model(&DebugSessionRecord{}).Count(&n)
	if n != debugSessionRecordsKept {
		t.Fatalf("records = %d, want %d", n, debugSessionRecordsKept)
	}
	var oldest DebugSessionRecord
	if err := s.db.Order("started_at").First(&oldest).Error; err != nil || oldest.ID != "s003" {
		t.Fatalf("oldest kept = %+v, %v", oldest, err)
	}
}
