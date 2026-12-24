package store

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"gorm.io/gorm"
)

// Migrations are merged in the order their changes land, not in numbering
// order: a build carried 266 without 265, and the next carried both. A
// database the first build opened records 266 and not 265 (GWKS-940). A
// member replaced by the second build must wait for the cluster upgrade, as
// for any schema behind its executable, and the window must apply 265; on
// master the member found the markers "incompatible" and exited, and the
// upgrade command, comparing highest versions, did not open a window.

// gapFixture is a store whose database a build without the fixture's first
// migration opened (it has the second), and the build that has both.
type gapFixture struct {
	st       *Store
	keys     []string
	earlier  clusterUpgrader // the build without the first fixture migration
	next     clusterUpgrader // the build with both
	appliedN int             // core markers the database records
}

func newGapFixture(t *testing.T) gapFixture {
	t.Helper()
	st := newTestStore(t)
	keys := admitUpgradeMembers(t, st)
	head := plainMigrations[len(plainMigrations)-1].Version
	below := migration{Version: head + 1, Name: "gap_fixture_below", Apply: func(tx *gorm.DB) error {
		return tx.Exec(`CREATE TABLE gap_fixture_below (id INTEGER PRIMARY KEY)`).Error
	}}
	above := migration{Version: head + 2, Name: "gap_fixture_above", Apply: func(tx *gorm.DB) error {
		return tx.Exec(`CREATE TABLE gap_fixture_above (id INTEGER PRIMARY KEY)`).Error
	}}
	earlier := append(append([]migration{}, plainMigrations...), above)
	next := append(append([]migration{}, plainMigrations...), below, above)
	if err := migrateDB(st.db, earlier); err != nil {
		t.Fatal(err)
	}
	return gapFixture{st: st, keys: keys, earlier: clusterUpgrader{s: st, list: earlier}, next: clusterUpgrader{s: st, list: next}, appliedN: len(earlier)}
}

func TestADatabaseMissingAMigrationBelowItsHighestIsBehindTheExecutable(t *testing.T) {
	f := newGapFixture(t)
	if pending, err := pendingMigrationsOf(f.st.db, f.earlier.list); err != nil || pending != 0 {
		t.Fatalf("the build that opened the database: pending = %d, %v; want 0", pending, err)
	}
	pending, err := pendingMigrationsOf(f.st.db, f.next.list)
	if err != nil || pending != 1 {
		t.Fatalf("the build with the migration below: pending = %d, %v; want 1", pending, err)
	}
	status, err := f.next.status(context.Background())
	if err != nil || status.Applied != f.appliedN || status.Known != f.appliedN+1 || status.Pending() != 1 {
		t.Fatalf("status = applied %d known %d pending %d, %v", status.Applied, status.Known, status.Pending(), err)
	}
	// Same count of markers and same highest as a database that has the
	// lower migration and lacks another: only the digest tells them apart.
	if !status.applied.equal(positionOf(f.earlier.list, nil)) {
		t.Fatalf("the database's position %+v is not the earlier build's %+v", status.applied, positionOf(f.earlier.list, nil))
	}
	if status.applied.equal(status.want) {
		t.Fatal("the database's position equals the newer build's")
	}
}

func TestTheUpgradeWindowAppliesAMigrationBelowTheHighestApplied(t *testing.T) {
	ctx := context.Background()
	f := newGapFixture(t)
	for _, key := range f.keys {
		if err := f.next.report(ctx, key); err != nil {
			t.Fatal(err)
		}
	}
	status, err := f.next.begin(ctx)
	if err != nil || status.Phase.Phase != MaintenanceUpgrading || status.Base != f.appliedN {
		t.Fatalf("begin = %+v base %d, %v; want upgrading at %d", status.Phase, status.Base, err, f.appliedN)
	}
	if status, err = f.next.migrate(ctx); err != nil || status.Pending() != 0 {
		t.Fatalf("migrate = pending %d, %v; want none", status.Pending(), err)
	}
	if !tableExists(t, f.st, "gap_fixture_below") {
		t.Fatal("the migration below the highest applied did not run")
	}
	if _, err := f.next.abort(ctx); !errors.Is(err, ErrClusterUpgradeRefused) {
		t.Fatalf("abort after the migration ran: %v; want a refusal", err)
	}
	if status, err = f.next.finish(ctx); err != nil || status.Phase.Phase != MaintenanceServing {
		t.Fatalf("finish = %+v, %v; want serving", status.Phase, err)
	}
	if pending, err := pendingMigrationsOf(f.st.db, f.next.list); err != nil || pending != 0 {
		t.Fatalf("after the window pending = %d, %v", pending, err)
	}
}

// A member that waits reports its whole list; two builds whose lists have
// the same count and the same highest migration but differ below it report
// different positions, and a step does not run for the pair.
func TestBuildsDifferingBelowTheirHighestMigrationReportDifferentPositions(t *testing.T) {
	head := plainMigrations[len(plainMigrations)-1].Version
	step := func(version int, name string) migration { return migration{Version: version, Name: name} }
	a := append(append([]migration{}, plainMigrations...), step(head+1, "only_in_a"), step(head+3, "shared_top"))
	b := append(append([]migration{}, plainMigrations...), step(head+2, "only_in_b"), step(head+3, "shared_top"))
	pa, pb := positionOf(a, nil), positionOf(b, nil)
	if pa.Markers != pb.Markers || pa.Last != pb.Last {
		t.Fatalf("fixture: %+v and %+v should share count and highest", pa, pb)
	}
	if pa.equal(pb) {
		t.Fatal("two different lists report the same position")
	}
	// A list's order does not change its position: the digest is of the set.
	reversed := append([]migration{}, a...)
	reversed[len(reversed)-1], reversed[len(reversed)-2] = reversed[len(reversed)-2], reversed[len(reversed)-1]
	if !positionOf(reversed, nil).equal(pa) {
		t.Fatal("the same markers in another order report another position")
	}
}

// Upgrade records written before the digest: a member's report without one
// never counts as this executable's, and a base without one is compared by
// count and highest migration, so a window begun by such a build can still
// be aborted before anything ran.
func TestUpgradeRecordsWithoutADigestAreReadAsBefore(t *testing.T) {
	ctx := context.Background()
	f := newUpgradeFixture(t)
	f.reportAll(t)
	if _, err := f.next.begin(ctx); err != nil {
		t.Fatal(err)
	}
	strip := func(key string) {
		t.Helper()
		var raw string
		if err := f.st.db.Raw(`SELECT value FROM settings WHERE key = ?`, key).Row().Scan(&raw); err != nil {
			t.Fatal(err)
		}
		var position schemaPosition
		if err := json.Unmarshal([]byte(raw), &position); err != nil || position.Digest == "" {
			t.Fatalf("record %s = %s, %v; want a digest", key, raw, err)
		}
		position.Digest = ""
		value, _ := json.Marshal(position)
		if strings.Contains(string(value), "digest") {
			t.Fatalf("stripped record still has a digest: %s", value)
		}
		if err := f.st.db.Exec(`UPDATE settings SET value = ? WHERE key = ?`, string(value), key).Error; err != nil {
			t.Fatal(err)
		}
	}
	memberKey, err := clusterUpgradeMemberKey(f.keys[0])
	if err != nil {
		t.Fatal(err)
	}
	strip(memberKey)
	if status, err := f.next.status(ctx); err != nil || status.Ready() {
		t.Fatalf("a report without a digest counted as this executable's: ready %v, %v", status.Ready(), err)
	}
	if err := f.next.report(ctx, f.keys[0]); err != nil {
		t.Fatal(err)
	}
	strip(clusterUpgradeBaseSetting)
	if status, err := f.next.abort(ctx); err != nil || status.Phase.Phase != MaintenanceServing {
		t.Fatalf("abort against a base without a digest = %+v, %v; want serving", status.Phase, err)
	}
}

func TestAJoinedMemberWaitsForAMigrationBelowTheHighestApplied(t *testing.T) {
	ctx := context.Background()
	st := newTestStore(t)
	expected := ClusterIdentity{ID: 1, ClusterID: strings.Repeat("d", 32), CAFingerprint: strings.Repeat("e", 64), Protocol: ClusterProtocolVersion}
	if err := st.db.Create(&expected).Error; err != nil {
		t.Fatal(err)
	}
	// As a database opened by a build that had the highest migration and
	// not the one below it.
	below := plainMigrations[len(plainMigrations)-2]
	if err := st.db.Exec(`DELETE FROM schema_migrations WHERE version = ?`, below.Version).Error; err != nil {
		t.Fatal(err)
	}
	if class, err := classifyJoinedSchemaClass(ctx, st.db, expected); err != nil || class != joinedSchemaPending {
		t.Fatalf("schema without migration %d: class %d, %v; want pending", below.Version, class, err)
	}
	if legacy, err := classifyJoinedSchema(ctx, st.db, expected); !errors.Is(err, ErrSchemaUpgradePending) || legacy {
		t.Fatalf("owner of the schema: legacy %v, %v; want ErrSchemaUpgradePending", legacy, err)
	}
	// A marker under another name is still not this executable's schema.
	if err := st.db.Exec(`UPDATE schema_migrations SET name = 'from_another_branch' WHERE version = ?`, plainMigrations[len(plainMigrations)-1].Version).Error; err != nil {
		t.Fatal(err)
	}
	if _, err := classifyJoinedSchemaClass(ctx, st.db, expected); !errors.Is(err, ErrSchemaIncompatible) {
		t.Fatalf("a marker under another name: %v; want ErrSchemaIncompatible", err)
	}
}

func TestMissingMarkers(t *testing.T) {
	known := []markerKey{{1, "a"}, {2, "b"}, {3, "c"}}
	cases := map[string]struct {
		applied []markerKey
		missing int
		err     string
	}{
		"all":                        {applied: known, missing: 0},
		"a prefix":                   {applied: known[:2], missing: 1},
		"a gap":                      {applied: []markerKey{{1, "a"}, {3, "c"}}, missing: 1},
		"an unknown version":         {applied: []markerKey{{1, "a"}, {4, "d"}}, err: "migration 4 is not one of"},
		"another name":               {applied: []markerKey{{1, "a"}, {2, "x"}}, err: "migration 2 differs"},
		"one version recorded twice": {applied: []markerKey{{1, "a"}, {1, "a"}}, err: "migration 1 is recorded twice"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			missing, err := missingMarkers(c.applied, known)
			if c.err != "" {
				if err == nil || !strings.Contains(err.Error(), c.err) {
					t.Fatalf("missingMarkers = %d, %v; want %q", missing, err, c.err)
				}
				return
			}
			if err != nil || missing != c.missing {
				t.Fatalf("missingMarkers = %d, %v; want %d", missing, err, c.missing)
			}
		})
	}
}

func TestSchemaInventoryListsEveryVersionWithTheDigest(t *testing.T) {
	set := MigrationSet{Namespace: "fixture", TablePrefix: "ee_fixture_", Migrations: []Migration{{Version: 1, Name: "one"}, {Version: 3, Name: "three"}}}
	inventory := SchemaInventoryOf([]MigrationSet{set, {Namespace: "empty", TablePrefix: "ee_empty_"}}, false)
	if got, want := len(inventory.Core.Versions), len(plainMigrations); got != want {
		t.Fatalf("core versions = %d, want %d", got, want)
	}
	if inventory.Core.Digest != positionOf(plainMigrations, nil).Digest || len(inventory.Core.Digest) != 32 {
		t.Fatalf("core digest = %q, want the reported position's", inventory.Core.Digest)
	}
	ext, ok := inventory.Extensions["fixture"]
	if !ok || len(inventory.Extensions) != 1 || len(ext.Versions) != 2 || ext.Versions[1] != 3 || ext.Digest != markersDigest(setMarkers(set)) {
		t.Fatalf("extensions = %+v", inventory.Extensions)
	}
	raw, err := json.Marshal(inventory)
	if err != nil || !strings.HasPrefix(string(raw), `{"core":{"versions":[`) || !strings.Contains(string(raw), `"extensions":{"fixture":{"versions":[1,3],"digest":"`) {
		t.Fatalf("wire = %s, %v", raw, err)
	}
}
