package store

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/testenv/memdb"
)

// timestampLiteral matches the time literals of a dumped row: migration
// markers and seeded rows are stamped when the chain runs. The only other
// time-dependent seed is metering_periods.hour_ms, which is verified per
// database against its run window before comparing dumps.
var timestampLiteral = regexp.MustCompile(`'\d{4}-\d\d-\d\d \d\d:\d\d:\d\d[^']*'`)

func verifyMeteringAnchorInWindow(db *gorm.DB, label string, before, after time.Time) (int64, error) {
	if after.Before(before) {
		return 0, fmt.Errorf("%s run window is reversed: before=%s after=%s", label, before.UTC().Format(time.RFC3339Nano), after.UTC().Format(time.RFC3339Nano))
	}
	var hours []int64
	if err := uncheckedDB(db).Raw(`SELECT hour_ms FROM metering_periods ORDER BY hour_ms`).Scan(&hours).Error; err != nil {
		return 0, fmt.Errorf("read %s metering_periods: %w", label, err)
	}
	low, high := meteringAnchorMS(before), meteringAnchorMS(after)
	if len(hours) != 1 || hours[0] < low || hours[0] > high || hours[0]%time.Hour.Milliseconds() != 0 {
		return 0, fmt.Errorf("%s metering_periods = %v, want one whole-hour anchor in [%d, %d]", label, hours, low, high)
	}
	return hours[0], nil
}

// normalizeMeteringPeriodAnchor replaces only the verified hour_ms value of a
// dumped metering_periods INSERT statement so every other column and schema
// detail is still compared verbatim.
func normalizeMeteringPeriodAnchor(stmt string, anchor int64) (string, bool) {
	const prefix = `INSERT INTO "metering_periods" (`
	if !strings.HasPrefix(stmt, prefix) || !strings.HasSuffix(stmt, ")") {
		return stmt, false
	}
	body := strings.TrimSuffix(strings.TrimPrefix(stmt, prefix), ")")
	colsPart, valsPart, ok := strings.Cut(body, ") VALUES (")
	if !ok {
		return stmt, false
	}
	cols := strings.Split(colsPart, ", ")
	vals := strings.Split(valsPart, ", ")
	if len(cols) != len(vals) {
		return stmt, false
	}
	anchorCol := -1
	for i, c := range cols {
		if c == `"hour_ms"` {
			anchorCol = i
			break
		}
	}
	if anchorCol < 0 || vals[anchorCol] != strconv.FormatInt(anchor, 10) {
		return stmt, false
	}
	vals[anchorCol] = "<metering-anchor>"
	return prefix + colsPart + ") VALUES (" + strings.Join(vals, ", ") + ")", true
}

func normalizedDumpWithMeteringAnchor(db *gorm.DB, label string, anchor int64) ([]string, error) {
	stmts, err := dumpDatabase(db)
	if err != nil {
		return nil, fmt.Errorf("dump %s: %w", label, err)
	}
	out := make([]string, len(stmts))
	replaced := 0
	for i, s := range stmts {
		s = timestampLiteral.ReplaceAllString(s, "<time>")
		if norm, ok := normalizeMeteringPeriodAnchor(s, anchor); ok {
			s = norm
			replaced++
		}
		out[i] = s
	}
	if replaced != 1 {
		return nil, fmt.Errorf("%s dump had %d normalized metering_periods anchor rows, want 1", label, replaced)
	}
	return out, nil
}

// compareEmptyStoreWithRealMigration verifies that realDB and replayedDB each
// hold one valid metering_periods anchor for their own run window, and that
// every schema object and seeded row produced by the real migration chain
// (including every non-anchor column of metering_periods) is present in the
// replayed store.
func compareEmptyStoreWithRealMigration(
	realDB *gorm.DB, realBefore, realAfter time.Time,
	replayedDB *gorm.DB, replayBefore, replayAfter time.Time,
) error {
	realAnchor, err := verifyMeteringAnchorInWindow(realDB, "real", realBefore, realAfter)
	if err != nil {
		return err
	}
	replayedAnchor, err := verifyMeteringAnchorInWindow(replayedDB, "replayed", replayBefore, replayAfter)
	if err != nil {
		return err
	}
	want, err := normalizedDumpWithMeteringAnchor(realDB, "real", realAnchor)
	if err != nil {
		return err
	}
	got, err := normalizedDumpWithMeteringAnchor(replayedDB, "replayed", replayedAnchor)
	if err != nil {
		return err
	}
	if len(want) < len(plainMigrations) {
		return fmt.Errorf("real dump has %d statements, want at least one marker per migration (%d)", len(want), len(plainMigrations))
	}
	// Open seeds rows after migrating (terminal settings, deployment policy);
	// those come on top of the migrated state and are not part of the record.
	gotSet := make(map[string]bool, len(got))
	for _, s := range got {
		gotSet[s] = true
	}
	var missing []string
	for _, s := range want {
		if !gotSet[s] {
			missing = append(missing, s)
		}
	}
	if len(missing) > 0 {
		return fmt.Errorf("replayed store lacks %d statement(s), first: %s", len(missing), missing[0])
	}
	return nil
}

func migrationsWithMeteringAt(t *testing.T, now time.Time) []migration {
	t.Helper()
	list := append([]migration(nil), plainMigrations...)
	found := false
	for i := range list {
		if list[i].Name == "metering_facts" {
			list[i].Apply = func(tx *gorm.DB) error { return addMeteringFactsAt(tx, now) }
			found = true
			break
		}
	}
	if !found {
		t.Fatal("metering_facts migration not found")
	}
	return list
}

func openRawMemory(t *testing.T, name string) *gorm.DB {
	t.Helper()
	gdb, err := gorm.Open(sqlite.Open(memdb.DSN(t, name)), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatal(err)
	}
	pool, err := gdb.DB()
	if err != nil {
		t.Fatal(err)
	}
	pool.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = pool.Close() })
	return gdb
}

func TestAnEmptyInMemoryStoreMatchesTheRealMigrationChain(t *testing.T) {
	beforeReal := time.Now().UTC()
	real := openRawMemory(t, "snapshot_real_chain")
	if err := migrateDB(real, plainMigrations); err != nil {
		t.Fatalf("real migration chain: %v", err)
	}
	afterReal := time.Now().UTC()

	beforeReplay := time.Now().UTC()
	s := newTestStore(t)
	t.Cleanup(func() { _ = s.Close() })
	afterReplay := time.Now().UTC()

	if err := compareEmptyStoreWithRealMigration(real, beforeReal, afterReal, s.db, beforeReplay, afterReplay); err != nil {
		t.Fatal(err)
	}
	if v, err := s.CurrentMigration(); err != nil || v != plainMigrations[len(plainMigrations)-1].Version {
		t.Fatalf("CurrentMigration = %d, %v; want %d", v, err, plainMigrations[len(plainMigrations)-1].Version)
	}
}

// When the real migration chain and the in-memory snapshot replay execute on
// opposite sides of a UTC hour boundary, each database anchors metering_periods
// at its own next whole UTC hour (one hour apart) while every other schema
// object, row, and column matches.
func TestAnEmptyInMemoryStoreMatchesTheRealMigrationChainAcrossAnHourBoundary(t *testing.T) {
	realAt := time.Date(2026, 12, 19, 14, 59, 59, 0, time.UTC)
	replayAt := time.Date(2026, 12, 19, 15, 0, 1, 0, time.UTC)

	real := openRawMemory(t, "snapshot_real_cross_hour")
	if err := migrateDB(real, migrationsWithMeteringAt(t, realAt)); err != nil {
		t.Fatalf("real migration chain: %v", err)
	}
	stmts, err := dumpDatabase(real)
	if err != nil {
		t.Fatalf("dump real: %v", err)
	}

	replayed := openRawMemory(t, "snapshot_replayed_cross_hour")
	if err := uncheckedDB(replayed).Transaction(func(tx *gorm.DB) error {
		return replayMigratedSchema(tx, stmts, replayAt)
	}); err != nil {
		t.Fatalf("replay migrated schema: %v", err)
	}

	var realHours, replayedHours []int64
	if err := real.Raw(`SELECT hour_ms FROM metering_periods`).Scan(&realHours).Error; err != nil {
		t.Fatal(err)
	}
	if err := replayed.Raw(`SELECT hour_ms FROM metering_periods`).Scan(&replayedHours).Error; err != nil {
		t.Fatal(err)
	}
	if len(realHours) != 1 || len(replayedHours) != 1 || replayedHours[0]-realHours[0] != time.Hour.Milliseconds() {
		t.Fatalf("anchors real=%v replayed=%v, want one hour apart", realHours, replayedHours)
	}

	if err := compareEmptyStoreWithRealMigration(real, realAt, realAt, replayed, replayAt, replayAt); err != nil {
		t.Fatalf("cross-hour comparison failed: %v", err)
	}
	// A run whose own bracket straddles the UTC hour boundary also passes.
	if err := compareEmptyStoreWithRealMigration(real, realAt, replayAt, replayed, replayAt, replayAt); err != nil {
		t.Fatalf("straddling-window comparison failed: %v", err)
	}
	// A reversed run window must be rejected even within the same UTC hour.
	if err := compareEmptyStoreWithRealMigration(real, realAt, realAt.Add(-time.Second), replayed, replayAt, replayAt); err == nil {
		t.Fatal("reversed same-hour run window was accepted; want error")
	}

	// A replayed database that kept the stale anchor from before the hour
	// boundary must be rejected.
	stale := openRawMemory(t, "snapshot_stale_cross_hour")
	if err := uncheckedDB(stale).Transaction(func(tx *gorm.DB) error {
		for _, stmt := range stmts {
			if err := tx.Exec(stmt).Error; err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("replay stale snapshot: %v", err)
	}
	if err := compareEmptyStoreWithRealMigration(real, realAt, realAt, stale, replayAt, replayAt); err == nil {
		t.Fatal("stale replayed anchor was accepted; want error")
	}

	// Non-anchor columns of metering_periods must still be compared strictly.
	if err := replayed.Exec(`UPDATE metering_periods SET card_samples = 1`).Error; err != nil {
		t.Fatal(err)
	}
	if err := compareEmptyStoreWithRealMigration(real, realAt, realAt, replayed, replayAt, replayAt); err == nil {
		t.Fatal("tampered metering_periods.card_samples was accepted; want error")
	}
}

// The record is made once per process, so a test run that crosses an hour
// boundary replays it after the hour its metering anchor was picked in. The
// replayed anchor is the hour a migration running now would pick, not the
// record's.
func TestAReplayAfterAnHourBoundaryAnchorsMeteringAtTheNextHour(t *testing.T) {
	recorded := time.Date(2026, 12, 16, 7, 59, 59, 0, time.UTC)
	stale := openRawMemory(t, "snapshot_anchor_record")
	if err := migrateDB(stale, plainMigrations); err != nil {
		t.Fatal(err)
	}
	if err := stale.Exec(`UPDATE metering_periods SET hour_ms = ?`, meteringAnchorMS(recorded)).Error; err != nil {
		t.Fatal(err)
	}
	stmts, err := dumpDatabase(stale)
	if err != nil {
		t.Fatal(err)
	}
	replayed := openRawMemory(t, "snapshot_anchor_replay")
	now := recorded.Add(2 * time.Second) // 08:00:01, past the boundary
	if err := uncheckedDB(replayed).Transaction(func(tx *gorm.DB) error { return replayMigratedSchema(tx, stmts, now) }); err != nil {
		t.Fatal(err)
	}
	var hours []int64
	if err := replayed.Raw(`SELECT hour_ms FROM metering_periods`).Scan(&hours).Error; err != nil {
		t.Fatal(err)
	}
	want := time.Date(2026, 12, 16, 9, 0, 0, 0, time.UTC).UnixMilli()
	if len(hours) != 1 || hours[0] != want {
		t.Fatalf("replayed metering periods = %v, want the one anchor %d (09:00 UTC)", hours, want)
	}
}

func TestReplayedSchemaKeepsAutoincrementAndUniqueness(t *testing.T) {
	s := newTestStore(t)
	t.Cleanup(func() { _ = s.Close() })
	var schemaSQL []string
	if err := s.db.Raw(`SELECT sql FROM sqlite_master WHERE type = 'index' AND sql IS NOT NULL`).Scan(&schemaSQL).Error; err != nil {
		t.Fatal(err)
	}
	if len(schemaSQL) == 0 {
		t.Fatal("replayed store has no indexes")
	}
	if _, err := s.RegisterNode("uuid-a", HashToken("a"), "host-a"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.RegisterNode("uuid-a", HashToken("b"), "host-b"); err == nil {
		t.Fatal("a second node with the same UUID was accepted; unique index missing after replay")
	}
}

func TestAnInMemoryStoreThatAlreadyHasTablesRunsTheRealChain(t *testing.T) {
	// Make sure the process-wide record exists before this database is
	// opened, so markers stamped later can only come from a real run.
	if _, err := migratedSchemas.statements(false); err != nil {
		t.Fatal(err)
	}
	keep := openRawMemory(t, "snapshot_nonempty")
	// A database left at an early version: only the first migration applied.
	if err := migrateDB(keep, plainMigrations[:1]); err != nil {
		t.Fatal(err)
	}
	before := time.Now().UTC()
	s, err := Open(memdb.DSN(t, "snapshot_nonempty"), bus.New())
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	var markers []SchemaMigration
	if err := s.db.Order("version").Find(&markers).Error; err != nil {
		t.Fatal(err)
	}
	if len(markers) != len(plainMigrations) {
		t.Fatalf("markers = %d, want %d", len(markers), len(plainMigrations))
	}
	for _, m := range markers[1:] {
		if m.AppliedAt.Before(before) {
			t.Fatalf("migration %d applied at %v, before Open started at %v: it came from the record, not the real chain", m.Version, m.AppliedAt, before)
		}
	}
}
