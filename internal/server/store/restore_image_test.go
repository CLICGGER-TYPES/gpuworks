package store

import (
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/bus"
)

// restoreImageFixture returns a closed database image of the current schema
// that holds one node and two extension steps, as a backup's image does.
func restoreImageFixture(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	source, err := Open(filepath.Join(dir, "source.db"), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := source.CreateNodePending("in-the-image"); err != nil {
		t.Fatal(err)
	}
	image := filepath.Join(dir, "image.db")
	if err := source.SnapshotTo(image); err != nil {
		t.Fatal(err)
	}
	if err := source.Close(); err != nil {
		t.Fatal(err)
	}
	return image
}

// emptyRestoreTarget is a store on a database without any object, which is
// what a new private database member is before an image is loaded. Like
// every database the store opens, it is watched, so under the tenantguard
// tag the tenant check is installed on it.
func emptyRestoreTarget(t *testing.T) *Store {
	t.Helper()
	db := openTestSQLiteFile(t, filepath.Join(t.TempDir(), "target.db"), nil)
	watchDatabase(db)
	pool, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pool.Close() })
	return &Store{db: db, storeState: &storeState{}}
}

func alterImage(t *testing.T, image string, statements ...string) {
	t.Helper()
	db, err := sql.Open("sqlite", image)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, statement := range statements {
		if _, err := db.Exec(statement); err != nil {
			t.Fatalf("%s: %v", statement, err)
		}
	}
	// Leave the file as a backup holds it: everything in the main file.
	if _, err := db.Exec("PRAGMA wal_checkpoint(TRUNCATE)"); err != nil {
		t.Fatal(err)
	}
}

func targetObjects(t *testing.T, st *Store) int {
	t.Helper()
	var count int
	if err := st.db.Raw("SELECT count(*) FROM sqlite_schema").Scan(&count).Error; err != nil {
		t.Fatal(err)
	}
	return count
}

func TestRestoreDatabaseImageLoadsTheImageOnItsOwnSchema(t *testing.T) {
	image := restoreImageFixture(t)
	versions, err := ImageMigrationVersions(t.Context(), image)
	if err != nil || len(versions) != len(plainMigrations) || versions[len(versions)-1] != LatestMigration(false) {
		t.Fatalf("image markers = %d (last %v), %v", len(versions), versions[len(versions)-1:], err)
	}
	if extensions, err := ImageExtensionMigrationVersions(t.Context(), image); err != nil || extensions != nil {
		t.Fatalf("an image no extension opened reports %v, %v", extensions, err)
	}
	target := emptyRestoreTarget(t)
	if err := target.RestoreDatabaseImage(t.Context(), image); err != nil {
		t.Fatal(err)
	}
	var names []string
	if err := target.db.Raw("SELECT name FROM nodes ORDER BY id").Scan(&names).Error; err != nil || !reflect.DeepEqual(names, []string{"in-the-image"}) {
		t.Fatalf("restored nodes = %v, %v", names, err)
	}
	if err := checkCurrentSchema(target.db, false); err != nil {
		t.Fatalf("a current image restores to a schema this executable opens: %v", err)
	}
	var triggers int
	if err := target.db.Raw("SELECT count(*) FROM sqlite_schema WHERE type = 'trigger'").Scan(&triggers).Error; err != nil || triggers != 6 {
		t.Fatalf("restored triggers = %d, %v; the executable's six are replayed", triggers, err)
	}
	// The target is loaded once; a second image is never laid over it.
	if err := target.RestoreDatabaseImage(t.Context(), image); err == nil || !strings.Contains(err.Error(), "must be empty") {
		t.Fatalf("an image was loaded over existing objects: %v", err)
	}
}

func TestRestoreDatabaseImageKeepsAnEarlierReleasesSchema(t *testing.T) {
	// The image of the release before this one: the upgrade-rollback case.
	image := restoreImageFixture(t)
	alterImage(t, image, "DELETE FROM schema_migrations WHERE version = (SELECT max(version) FROM schema_migrations)")
	target := emptyRestoreTarget(t)
	if err := target.RestoreDatabaseImage(t.Context(), image); err != nil {
		t.Fatalf("an image one migration behind was refused: %v", err)
	}
	var markers int
	if err := target.db.Raw("SELECT count(*) FROM schema_migrations").Scan(&markers).Error; err != nil || markers != len(plainMigrations)-1 {
		t.Fatalf("restored markers = %d, %v; no migration runs during a restore", markers, err)
	}
	if err := checkCurrentSchema(target.db, false); !errors.Is(err, ErrSchemaIncompatible) {
		t.Fatalf("the restored database is the earlier release's, not this one's: %v", err)
	}
}

// A release without a migration merged out of numbering order records the
// migrations above it and not that one (GWKS-940); its image is restored as
// it is, and the cluster upgrade applies the missing migration afterwards.
func TestRestoreDatabaseImageKeepsASchemaMissingAMigrationBelowItsHighest(t *testing.T) {
	image := restoreImageFixture(t)
	below := plainMigrations[len(plainMigrations)-2].Version
	alterImage(t, image, fmt.Sprintf("DELETE FROM schema_migrations WHERE version = %d", below))
	target := emptyRestoreTarget(t)
	if err := target.RestoreDatabaseImage(t.Context(), image); err != nil {
		t.Fatalf("an image without migration %d was refused: %v", below, err)
	}
	if pending, err := pendingSchemaMigrations(target.db); err != nil || pending != 1 {
		t.Fatalf("restored schema: pending = %d, %v; want the one migration below the highest", pending, err)
	}
}

func TestRestoreDatabaseImageRefusals(t *testing.T) {
	cases := map[string]struct {
		alter []string
		want  error
		text  string
	}{
		"a marker this executable does not know": {alter: []string{"INSERT INTO schema_migrations(version, name) VALUES (99999, 'from_the_future')"}, want: ErrRestoreImageSchema},
		"a marker under another name":            {alter: []string{"UPDATE schema_migrations SET name = 'from_another_branch' WHERE version = (SELECT max(version) FROM schema_migrations)"}, want: ErrRestoreImageSchema},
		"no markers":                             {alter: []string{"DELETE FROM schema_migrations"}, want: ErrRestoreImageSchema},
		"a view":                                 {alter: []string{"CREATE VIEW sneaky AS SELECT 1"}, text: `unsupported SQLite object "sneaky"`},
		"a trigger with its own body":            {alter: []string{"CREATE TRIGGER sneaky AFTER INSERT ON nodes BEGIN DELETE FROM users; END"}, text: `unsupported SQLite object "sneaky"`},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			image := restoreImageFixture(t)
			alterImage(t, image, c.alter...)
			target := emptyRestoreTarget(t)
			err := target.RestoreDatabaseImage(t.Context(), image)
			if err == nil || (c.want != nil && !errors.Is(err, c.want)) || !strings.Contains(err.Error(), c.text) {
				t.Fatalf("restore = %v", err)
			}
			if objects := targetObjects(t, target); objects != 0 {
				t.Fatalf("a refused image left %d objects in the target", objects)
			}
		})
	}
	t.Run("a damaged file", func(t *testing.T) {
		image := restoreImageFixture(t)
		raw, err := os.ReadFile(image)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(image, raw[:len(raw)/2], 0600); err != nil {
			t.Fatal(err)
		}
		target := emptyRestoreTarget(t)
		if err := target.RestoreDatabaseImage(t.Context(), image); err == nil {
			t.Fatal("half an image was restored")
		}
		if objects := targetObjects(t, target); objects != 0 {
			t.Fatalf("a damaged image left %d objects in the target", objects)
		}
	})
	t.Run("not a regular file", func(t *testing.T) {
		if err := emptyRestoreTarget(t).RestoreDatabaseImage(t.Context(), t.TempDir()); err == nil || !strings.Contains(err.Error(), "regular file") {
			t.Fatalf("a directory was accepted as an image: %v", err)
		}
	})
}

func TestImageExtensionMigrationVersions(t *testing.T) {
	image := restoreImageFixture(t)
	alterImage(t, image,
		"CREATE TABLE namespace_migrations (namespace TEXT, version INTEGER, name TEXT, applied_at DATETIME, PRIMARY KEY (namespace, version))",
		"INSERT INTO namespace_migrations(namespace, version, name) VALUES ('license', 1, 'a'), ('license', 2, 'b'), ('quota', 1, 'c')")
	got, err := ImageExtensionMigrationVersions(t.Context(), image)
	if err != nil || !reflect.DeepEqual(got, map[string][]int{"license": {1, 2}, "quota": {1}}) {
		t.Fatalf("extension markers = %v, %v", got, err)
	}
}

func TestRevokeOtherClusterAdmissions(t *testing.T) {
	st, id, admissions := membershipFixture(t)
	keep := admissions[1].KeyFingerprint
	revision := func() int64 {
		t.Helper()
		var value int64
		if err := st.db.Raw("SELECT revision FROM cluster_authorizations WHERE id = 1").Scan(&value).Error; err != nil {
			t.Fatal(err)
		}
		return value
	}
	before := revision()
	if _, _, err := st.RevokeOtherClusterAdmissions(t.Context(), id.ClusterID, strings.Repeat("9", 64)); !errors.Is(err, ErrClusterAdmissionRejected) {
		t.Fatalf("a key without an admission kept nothing: %v", err)
	}
	if got := revision(); got != before {
		t.Fatalf("a refused revocation moved the authorization revision %d -> %d", before, got)
	}
	if admission, err := st.ClusterAdmissionForVerifiedKey(t.Context(), id.ClusterID, admissions[0].KeyFingerprint); err != nil || admission.RevokedAt != nil {
		t.Fatalf("a refused revocation revoked the seed: %+v %v", admission, err)
	}
	addresses, revoked, err := st.RevokeOtherClusterAdmissions(t.Context(), id.ClusterID, keep)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"peer-1.example:9010", "seed.example:9010"}; !reflect.DeepEqual(addresses, want) {
		t.Fatalf("revoked addresses = %v, want %v", addresses, want)
	}
	if want := []string{admissions[0].KeyFingerprint, admissions[2].KeyFingerprint}; !reflect.DeepEqual(revoked, want) {
		t.Fatalf("revoked keys = %v, want %v in key order", revoked, want)
	}
	if got := revision(); got != before+1 {
		t.Fatalf("authorization revision %d -> %d, want one step", before, got)
	}
	if _, err := st.ClusterAdmissionForVerifiedKey(t.Context(), id.ClusterID, keep); err != nil {
		t.Fatalf("the restoring member lost its admission: %v", err)
	}
	// The same call again reports the same policy input and changes nothing.
	addresses, revoked, err = st.RevokeOtherClusterAdmissions(t.Context(), id.ClusterID, keep)
	if err != nil || len(addresses) != 0 || len(revoked) != 2 || revision() != before+1 {
		t.Fatalf("repeat = %v %v %v revision %d", addresses, revoked, err, revision())
	}
	// A revoked address can be claimed again by a member that joins anew.
	_, token, err := st.IssueClusterInvitation(t.Context(), id.ClusterID, 1, 60e9)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.ClaimClusterInvitation(t.Context(), id.ClusterID, token, strings.Repeat("7", 64), "seed.example:9010"); err != nil {
		t.Fatalf("a revoked member's address cannot be joined again: %v", err)
	}
}

// admissionRow reads one admission, a tombstone included, which the
// admission reads that answer members skip.
func admissionRow(t *testing.T, st *Store, key string) ClusterAdmission {
	t.Helper()
	var row ClusterAdmission
	if err := st.db.Where("key_fingerprint = ?", key).First(&row).Error; err != nil {
		t.Fatal(err)
	}
	return row
}

// A backup taken on a member that joined by invitation restores that member
// as the seed of the restored cluster: it starts without a join directory,
// and the seed admission is what such a member qualifies with when it
// restarts among members that joined it again (GWKS-683).
func TestRevokeOtherClusterAdmissionsMakesAnInvitedMemberTheSeed(t *testing.T) {
	st, id, admissions := membershipFixture(t)
	seed, invited, other := admissions[0], admissions[1], admissions[2]
	if invited.InvitationHash == "" || seed.InvitationHash != "" {
		t.Fatalf("fixture roles: seed %q invited %q", seed.InvitationHash, invited.InvitationHash)
	}
	if _, _, err := st.RevokeOtherClusterAdmissions(t.Context(), id.ClusterID, invited.KeyFingerprint); err != nil {
		t.Fatal(err)
	}
	kept := admissionRow(t, st, invited.KeyFingerprint)
	if kept.InvitationHash != "" || kept.RevokedAt != nil || kept.Address != invited.Address {
		t.Fatalf("restored member = %+v, want the live seed at its own address", kept)
	}
	previous := admissionRow(t, st, seed.KeyFingerprint)
	if previous.RevokedAt == nil || previous.InvitationHash != invited.InvitationHash {
		t.Fatalf("previous seed = %+v, want a tombstone holding invitation %s", previous, invited.InvitationHash)
	}
	if row := admissionRow(t, st, other.KeyFingerprint); row.RevokedAt == nil || row.InvitationHash != other.InvitationHash {
		t.Fatalf("other member = %+v, want its own revoked invitation admission", row)
	}
	all, err := st.ClusterTransportAdmissions(t.Context(), id.ClusterID)
	if err != nil || len(all) != 3 {
		t.Fatalf("transport admissions after the restore = %+v, %v; want one seed among three", all, err)
	}
	// The explicit offline seed operation recognizes the restored member.
	if again, err := st.InitializeClusterSeedAdmission(t.Context(), id.ClusterID, invited.KeyFingerprint, invited.Address); err != nil || again.KeyFingerprint != invited.KeyFingerprint {
		t.Fatalf("seed admission of the restored member = %+v, %v", again, err)
	}
	// Repeating the restore step changes nothing.
	var before int64
	if err := st.db.Raw("SELECT revision FROM cluster_authorizations WHERE id = 1").Scan(&before).Error; err != nil {
		t.Fatal(err)
	}
	if addresses, revoked, err := st.RevokeOtherClusterAdmissions(t.Context(), id.ClusterID, invited.KeyFingerprint); err != nil || len(addresses) != 0 || len(revoked) != 2 {
		t.Fatalf("repeat = %v %v %v", addresses, revoked, err)
	}
	var after int64
	if err := st.db.Raw("SELECT revision FROM cluster_authorizations WHERE id = 1").Scan(&after).Error; err != nil || after != before {
		t.Fatalf("a repeated restore step moved the revision %d -> %d, %v", before, after, err)
	}
	if row := admissionRow(t, st, invited.KeyFingerprint); row.InvitationHash != "" {
		t.Fatalf("a repeated restore step moved the seed: %+v", row)
	}
}

// The original seed's backup keeps its own seed admission untouched.
func TestRevokeOtherClusterAdmissionsKeepsTheSeed(t *testing.T) {
	st, id, admissions := membershipFixture(t)
	if _, _, err := st.RevokeOtherClusterAdmissions(t.Context(), id.ClusterID, admissions[0].KeyFingerprint); err != nil {
		t.Fatal(err)
	}
	for _, admission := range admissions {
		if row := admissionRow(t, st, admission.KeyFingerprint); row.InvitationHash != admission.InvitationHash {
			t.Fatalf("admission %s invitation %q -> %q", admission.KeyFingerprint, admission.InvitationHash, row.InvitationHash)
		}
	}
}

// A seed removed before the backup leaves only its tombstone in the seed
// slot; the restored invited member still takes it.
func TestRevokeOtherClusterAdmissionsTakesARemovedSeedsSlot(t *testing.T) {
	st, id, admissions := membershipFixture(t)
	if _, err := st.RevokeClusterAdmission(t.Context(), id.ClusterID, admissions[0].KeyFingerprint); err != nil {
		t.Fatal(err)
	}
	keep := admissions[2]
	if _, _, err := st.RevokeOtherClusterAdmissions(t.Context(), id.ClusterID, keep.KeyFingerprint); err != nil {
		t.Fatal(err)
	}
	if row := admissionRow(t, st, keep.KeyFingerprint); row.InvitationHash != "" || row.RevokedAt != nil {
		t.Fatalf("restored member = %+v, want the live seed", row)
	}
	if row := admissionRow(t, st, admissions[0].KeyFingerprint); row.InvitationHash != keep.InvitationHash || row.RevokedAt == nil {
		t.Fatalf("removed seed = %+v, want a tombstone holding invitation %s", row, keep.InvitationHash)
	}
	if _, err := st.ClusterTransportAdmissions(t.Context(), id.ClusterID); err != nil {
		t.Fatalf("transport admissions: %v", err)
	}
}

// GWKS-764: a restored member keeps only the index of the copies its archive
// gave it, at its own paths, and no receipt or manifest pointer of the
// members the image was taken among; the index and the revocation commit
// together or not at all.
func TestTakeRestoredImageReplacesTheMaterialIndex(t *testing.T) {
	st, id, admissions := membershipFixture(t)
	keep := admissions[1].KeyFingerprint
	digest, other := strings.Repeat("a", 64), strings.Repeat("b", 64)
	now := time.Now().UTC()
	for _, row := range []any{
		&MaterialReplica{Digest: digest, MemberID: 7, Path: "/previous-seed/material-replicas/aa/" + digest, RecordedAt: now},
		&MaterialReplica{Digest: other, MemberID: 8, Path: "/other/material-replicas/bb/" + other, RecordedAt: now},
		&MaterialRemoteReceipt{Digest: digest, MemberID: 8, Bytes: 3, RecordedAt: now},
		&MaterialManifestRecord{SourceMemberID: 7, ClusterID: id.ClusterID, SourceKey: admissions[0].KeyFingerprint, Digest: digest, Bytes: 3, RecordedAt: now},
	} {
		if err := st.db.Create(row).Error; err != nil {
			t.Fatal(err)
		}
	}
	unchanged := func(t *testing.T, name string) {
		t.Helper()
		replicas, receipts, pointers := materialIndexCounts(t, st)
		if replicas != 2 || receipts != 1 || pointers != 1 {
			t.Fatalf("%s: a refused restore changed the index: %d replicas, %d receipts, %d pointers", name, replicas, receipts, pointers)
		}
		if admission, err := st.ClusterAdmissionForVerifiedKey(t.Context(), id.ClusterID, admissions[0].KeyFingerprint); err != nil || admission.RevokedAt != nil {
			t.Fatalf("%s: a refused restore revoked the seed: %+v %v", name, admission, err)
		}
	}
	want := "/restored/material-replicas/aa/" + digest
	for name, call := range map[string]func() error{
		"no member": func() error {
			_, _, _, err := st.TakeRestoredImage(t.Context(), id.ClusterID, keep, RestoredMaterialIndex{Paths: map[string]string{digest: want}}, 0)
			return err
		},
		"bad digest": func() error {
			_, _, _, err := st.TakeRestoredImage(t.Context(), id.ClusterID, keep, RestoredMaterialIndex{MemberID: 7, Paths: map[string]string{"x": "/data/x"}}, 0)
			return err
		},
		"relative path": func() error {
			_, _, _, err := st.TakeRestoredImage(t.Context(), id.ClusterID, keep, RestoredMaterialIndex{MemberID: 7, Paths: map[string]string{digest: "material-replicas/aa/" + digest}}, 0)
			return err
		},
		"empty path": func() error {
			_, _, _, err := st.TakeRestoredImage(t.Context(), id.ClusterID, keep, RestoredMaterialIndex{MemberID: 7, Paths: map[string]string{digest: ""}}, 0)
			return err
		},
		// Fails inside the transaction, after the index was replaced: the
		// replacement must roll back with it.
		"key without an admission": func() error {
			_, _, _, err := st.TakeRestoredImage(t.Context(), id.ClusterID, strings.Repeat("9", 64), RestoredMaterialIndex{MemberID: 7, Paths: map[string]string{digest: want}}, 0)
			if !errors.Is(err, ErrClusterAdmissionRejected) {
				t.Fatalf("a key without an admission: %v", err)
			}
			return err
		},
		"another cluster": func() error {
			_, _, _, err := st.TakeRestoredImage(t.Context(), strings.Repeat("c", 32), keep, RestoredMaterialIndex{MemberID: 7, Paths: map[string]string{digest: want}}, 0)
			return err
		},
	} {
		if err := call(); err == nil {
			t.Fatalf("%s: restore accepted", name)
		}
		unchanged(t, name)
	}
	// Revoking alone leaves the material facts as they are.
	if _, _, err := st.RevokeOtherClusterAdmissions(t.Context(), id.ClusterID, strings.Repeat("9", 64)); !errors.Is(err, ErrClusterAdmissionRejected) {
		t.Fatal(err)
	}
	unchanged(t, "revocation alone")

	if _, _, _, err := st.TakeRestoredImage(t.Context(), id.ClusterID, keep, RestoredMaterialIndex{MemberID: 7, Paths: map[string]string{digest: want}}, 0); err != nil {
		t.Fatal(err)
	}
	var replicas []MaterialReplica
	if err := st.db.Find(&replicas).Error; err != nil {
		t.Fatal(err)
	}
	if len(replicas) != 1 || replicas[0].Digest != digest || replicas[0].MemberID != 7 || replicas[0].Path != want {
		t.Fatalf("restored index = %+v, want only %s for member 7", replicas, want)
	}
	if _, receipts, pointers := materialIndexCounts(t, st); receipts != 0 || pointers != 0 {
		t.Fatalf("restored image keeps %d receipts and %d pointers", receipts, pointers)
	}
	var previous ClusterAdmission
	if err := st.db.Where("key_fingerprint = ?", admissions[0].KeyFingerprint).Take(&previous).Error; err != nil || previous.RevokedAt == nil {
		t.Fatalf("the previous seed after the restore: %+v %v; want it revoked in the same transaction", previous, err)
	}
}

// An archive with no copies leaves an empty index.
func TestTakeRestoredImageWithNoCopies(t *testing.T) {
	st, id, admissions := membershipFixture(t)
	if err := st.db.Create(&MaterialReplica{Digest: strings.Repeat("a", 64), MemberID: 7, Path: "/previous-seed/x", RecordedAt: time.Now()}).Error; err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := st.TakeRestoredImage(t.Context(), id.ClusterID, admissions[1].KeyFingerprint, RestoredMaterialIndex{MemberID: 7}, 0); err != nil {
		t.Fatal(err)
	}
	if left, _, _ := materialIndexCounts(t, st); left != 0 {
		t.Fatalf("an archive with no copies left %d index rows", left)
	}
}

func materialIndexCounts(t *testing.T, st *Store) (replicas, receipts, pointers int64) {
	t.Helper()
	for _, count := range []struct {
		model any
		n     *int64
	}{{&MaterialReplica{}, &replicas}, {&MaterialRemoteReceipt{}, &receipts}, {&MaterialManifestRecord{}, &pointers}} {
		if err := st.db.Model(count.model).Count(count.n).Error; err != nil {
			t.Fatal(err)
		}
	}
	return replicas, receipts, pointers
}

// A restore writes the restored cluster's generation in the membership
// transaction: one above the image's, or the caller's floor when that is
// higher; a second restore of the same image goes above the first's floor
// only when given a higher one (docs/adr/0137).
func TestTakeRestoredImageWritesTheClusterGeneration(t *testing.T) {
	st, id, admissions := membershipFixture(t)
	keep := admissions[1].KeyFingerprint
	generation := func() uint64 {
		t.Helper()
		value, err := st.ClusterGeneration(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		return value
	}
	if got := generation(); got != 0 {
		t.Fatalf("a cluster never restored is generation %d", got)
	}
	_, _, written, err := st.TakeRestoredImage(t.Context(), id.ClusterID, keep, RestoredMaterialIndex{MemberID: 7}, 0)
	if err != nil || written != 1 || generation() != 1 {
		t.Fatalf("restore without a floor wrote %d (stored %d) err=%v, want 1", written, generation(), err)
	}
	_, _, written, err = st.TakeRestoredImage(t.Context(), id.ClusterID, keep, RestoredMaterialIndex{MemberID: 7}, 1765000000000)
	if err != nil || written != 1765000000000 || generation() != 1765000000000 {
		t.Fatalf("restore with a higher floor wrote %d (stored %d) err=%v", written, generation(), err)
	}
	_, _, written, err = st.TakeRestoredImage(t.Context(), id.ClusterID, keep, RestoredMaterialIndex{MemberID: 7}, 5)
	if err != nil || written != 1765000000001 {
		t.Fatalf("restore with a lower floor wrote %d err=%v, want one above the image's", written, err)
	}
	// A refused restore leaves the generation as it was.
	if _, _, _, err := st.TakeRestoredImage(t.Context(), id.ClusterID, strings.Repeat("9", 64), RestoredMaterialIndex{MemberID: 7}, 1865000000000); !errors.Is(err, ErrClusterAdmissionRejected) {
		t.Fatal(err)
	}
	if got := generation(); got != 1765000000001 {
		t.Fatalf("a refused restore changed the generation to %d", got)
	}
	// Revoking alone writes no generation.
	if _, _, err := st.RevokeOtherClusterAdmissions(t.Context(), id.ClusterID, keep); err != nil {
		t.Fatal(err)
	}
	if got := generation(); got != 1765000000001 {
		t.Fatalf("revocation alone changed the generation to %d", got)
	}
}

// An image whose schema predates the generation column is restored without
// one: nothing is written and nothing fails.
func TestTakeRestoredImageWithoutTheGenerationColumn(t *testing.T) {
	st, id, admissions := membershipFixture(t)
	if err := st.db.Exec("ALTER TABLE cluster_identities DROP COLUMN generation").Error; err != nil {
		t.Fatal(err)
	}
	_, _, written, err := st.TakeRestoredImage(t.Context(), id.ClusterID, admissions[1].KeyFingerprint, RestoredMaterialIndex{MemberID: 7}, 1765000000000)
	if err != nil || written != 0 {
		t.Fatalf("restore of an older image wrote generation %d err=%v, want none", written, err)
	}
	// The identity reads as it did, and the generation reads as 0.
	identity, err := st.ClusterIdentity(t.Context())
	if err != nil || identity.ClusterID != id.ClusterID {
		t.Fatalf("identity of an older image = %+v err=%v", identity, err)
	}
	if generation, err := st.ClusterGeneration(t.Context()); err != nil || generation != 0 {
		t.Fatalf("generation of an older image = %d err=%v", generation, err)
	}
}
