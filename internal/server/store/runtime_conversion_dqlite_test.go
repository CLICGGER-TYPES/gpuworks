//go:build linux && dqlite

package store

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/auth"
	"gpuworks.ai/gpuworks/internal/server/bus"
)

const conversionAdminPassword = "Conversion-admin-2026"

// sqliteInstallation lays down the data directory of a SQLite single node:
// master.key and a current-schema gpuworks.db holding an admin, a node and
// a cloud account whose credentials the master key sealed.
func sqliteInstallation(t *testing.T, key string) (dataDir, nodeUUID string) {
	t.Helper()
	ctx := dqliteTestContext(t)
	dataDir = t.TempDir()
	if err := os.Chmod(dataDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dataDir, "master.key"), []byte(key), 0o600); err != nil {
		t.Fatal(err)
	}
	st, err := OpenRuntime(ctx, filepath.Join(dataDir, "gpuworks.db"), bus.New(), RuntimeBackend{})
	if err != nil {
		t.Fatalf("open SQLite: %v", err)
	}
	if _, _, created, err := st.EnsureAdmin("admin", conversionAdminPassword); err != nil || !created {
		t.Fatalf("admin: created=%v err=%v", created, err)
	}
	nodeUUID = "d863dd5d296cc7d3c6f2ba805af60805"
	if _, err := st.RegisterNode(nodeUUID, "token-hash", "nested-mn-5-5-48"); err != nil {
		t.Fatalf("node: %v", err)
	}
	box, err := auth.NewSecretbox(key)
	if err != nil {
		t.Fatal(err)
	}
	sealed, err := box.Encrypt([]byte(`{"api_key":"cloud-secret"}`))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreateProvider(&Provider{Name: "cloud", Kind: "runpod", CredsCipher: sealed}); err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	return dataDir, nodeUUID
}

func fileSum(t *testing.T, path string) string {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

// A SQLite single node is converted in place once: the source is archived in
// the operation directory, the same admin and node are read back through the
// replicated database, and a second run has nothing to do.
func TestConvertRuntimeSQLiteImportsAnInstallationOnce(t *testing.T) {
	ctx := dqliteTestContext(t)
	dataDir, nodeUUID := sqliteInstallation(t, "the-original-master-key")
	dbPath := filepath.Join(dataDir, "gpuworks.db")
	before := fileSum(t, dbPath)

	pending, err := InspectRuntimeSQLite(dataDir)
	if err != nil || !pending {
		t.Fatalf("inspect = %v, %v; want pending", pending, err)
	}
	result, err := ConvertRuntimeSQLite(ctx, dataDir)
	if err != nil {
		t.Fatalf("convert: %v", err)
	}
	if result.Outcome != RuntimeConversionConverted || result.OperationDir == "" {
		t.Fatalf("result = %+v", result)
	}
	if _, err := os.Stat(dbPath); !os.IsNotExist(err) {
		t.Fatalf("the SQLite source is still at %s: %v", dbPath, err)
	}
	if got := fileSum(t, filepath.Join(result.OperationDir, "original.db")); got != before {
		t.Fatalf("archived source sha256 = %s, want %s", got, before)
	}
	if _, err := os.Stat(dbPath + ".maintenance"); !os.IsNotExist(err) {
		t.Fatalf("maintenance marker left behind: %v", err)
	}
	// Activated, the operation directory says it may go once the new
	// release runs, and where the way back is (docs/adr/0093 amendment R5).
	recovery, err := os.ReadFile(filepath.Join(result.OperationDir, "recovery.txt"))
	if err != nil || string(recovery) != activatedRecovery ||
		!strings.Contains(string(recovery), "may be deleted") || !strings.Contains(string(recovery), "backups/") {
		t.Fatalf("recovery.txt after activation = %q, %v", recovery, err)
	}
	info, err := os.Stat(dbPath + ".dqlite")
	if err != nil || info.Mode().Perm() != 0o700 {
		t.Fatalf("native directory = %v %v, want owner-only", info, err)
	}

	st, err := OpenRuntime(ctx, dbPath, bus.New(), ReplicatedBackend())
	if err != nil {
		t.Fatalf("open the converted database: %v", err)
	}
	if _, ok := st.VerifyUser("admin", conversionAdminPassword); !ok {
		t.Fatal("the admin does not sign in on the converted database")
	}
	node, err := st.NodeByUUID(nodeUUID)
	if err != nil || node.Hostname != "nested-mn-5-5-48" {
		t.Fatalf("node = %+v, %v", node, err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}

	pending, err = InspectRuntimeSQLite(dataDir)
	if err != nil || pending {
		t.Fatalf("inspect after conversion = %v, %v; want nothing to do", pending, err)
	}
	again, err := ConvertRuntimeSQLite(ctx, dataDir)
	if err != nil || again.Outcome != RuntimeConversionNative || again.OperationDir != "" {
		t.Fatalf("second run = %+v, %v; want native and no new operation", again, err)
	}
	if ops, _ := filepath.Glob(filepath.Join(dataDir, ".gpuworks-sqlite-import-*")); len(ops) != 1 {
		t.Fatalf("operation directories = %v, want the first run's only", ops)
	}
}

// A failure in the middle of the conversion (after the staged copy is
// written, before the source is archived) leaves the source byte for byte
// where it was, publishes no native directory, and makes the next attempt
// refuse until the interrupted operation is inspected.
func TestConvertRuntimeSQLiteLeavesTheSourceWhenItFailsMidway(t *testing.T) {
	ctx := dqliteTestContext(t)
	dataDir, _ := sqliteInstallation(t, "the-original-master-key")
	dbPath := filepath.Join(dataDir, "gpuworks.db")
	before := fileSum(t, dbPath)
	// Another key: the imported credentials cannot be decrypted.
	if err := os.WriteFile(filepath.Join(dataDir, "master.key"), []byte("a-different-key"), 0o600); err != nil {
		t.Fatal(err)
	}

	_, err := ConvertRuntimeSQLite(ctx, dataDir)
	var failed *RuntimeConversionError
	if !errors.As(err, &failed) || failed.Database != dbPath || failed.OperationDir == "" || failed.Migrated {
		t.Fatalf("err = %v, want a RuntimeConversionError naming the database and the operation", err)
	}
	if got := fileSum(t, dbPath); got != before {
		t.Fatalf("source sha256 = %s, want it untouched (%s)", got, before)
	}
	if _, err := os.Stat(dbPath + ".dqlite"); !os.IsNotExist(err) {
		t.Fatalf("a native directory was published: %v", err)
	}
	// Not activated: the instructions still say to keep everything.
	if recovery, err := os.ReadFile(filepath.Join(failed.OperationDir, "recovery.txt")); err != nil ||
		!strings.Contains(string(recovery), "Never delete the backup directory") || string(recovery) == activatedRecovery {
		t.Fatalf("recovery instructions before activation = %q, %v", recovery, err)
	}

	var interrupted *RuntimeConversionInterruptedError
	if _, err := InspectRuntimeSQLite(dataDir); !errors.As(err, &interrupted) || interrupted.Marker != dbPath+".maintenance" {
		t.Fatalf("inspect after the failure = %v, want the interrupted operation", err)
	}
	if _, err := ConvertRuntimeSQLite(ctx, dataDir); !errors.As(err, &interrupted) {
		t.Fatalf("convert after the failure = %v, want the interrupted operation", err)
	}
	if got := fileSum(t, dbPath); got != before {
		t.Fatal("the refused retry changed the source")
	}
}

// Each predictable failure is refused by the read-only inspection, before
// install replaces anything, and leaves the directory as it was.
func TestInspectRuntimeSQLiteRefusesWhatWouldFailTheConversion(t *testing.T) {
	t.Run("no master key", func(t *testing.T) {
		dataDir, _ := sqliteInstallation(t, "the-original-master-key")
		if err := os.Remove(filepath.Join(dataDir, "master.key")); err != nil {
			t.Fatal(err)
		}
		var refused *RuntimeConversionPreconditionError
		if _, err := InspectRuntimeSQLite(dataDir); !errors.As(err, &refused) || refused.Reason != ConversionMasterKeyMissing || refused.Path != filepath.Join(dataDir, "master.key") {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("audit events", func(t *testing.T) {
		dataDir, _ := sqliteInstallation(t, "the-original-master-key")
		path := filepath.Join(dataDir, "gpuworks.db")
		openAuditStore(t, path)
		if _, err := InspectRuntimeSQLite(dataDir); refusalCode(err) != "AUDIT_REQUIRED" {
			t.Fatalf("err = %v, want AUDIT_REQUIRED", err)
		}
	})
	t.Run("newer schema", func(t *testing.T) {
		dataDir, _ := sqliteInstallation(t, "the-original-master-key")
		ctx := dqliteTestContext(t)
		st, err := OpenRuntime(ctx, filepath.Join(dataDir, "gpuworks.db"), bus.New(), RuntimeBackend{})
		if err != nil {
			t.Fatal(err)
		}
		latest := LatestMigration(false)
		if err := st.db.Exec("INSERT INTO schema_migrations (version) VALUES (?)", latest+1).Error; err != nil {
			t.Fatal(err)
		}
		if err := st.Close(); err != nil {
			t.Fatal(err)
		}
		var refused *RuntimeConversionPreconditionError
		_, err = InspectRuntimeSQLite(dataDir)
		if !errors.As(err, &refused) || refused.Reason != ConversionSchemaNewer || refused.Version != latest+1 || refused.Current != latest {
			t.Fatalf("err = %v (%+v)", err, refused)
		}
	})
	t.Run("disk space", func(t *testing.T) {
		dataDir, _ := sqliteInstallation(t, "the-original-master-key")
		saved := conversionFreeBytes
		conversionFreeBytes = func(string) (uint64, error) { return 1 << 10, nil }
		t.Cleanup(func() { conversionFreeBytes = saved })
		var refused *RuntimeConversionPreconditionError
		_, err := InspectRuntimeSQLite(dataDir)
		if !errors.As(err, &refused) || refused.Reason != ConversionDiskSpace || refused.Free != 1<<10 {
			t.Fatalf("err = %v (%+v)", err, refused)
		}
		info, _ := os.Stat(filepath.Join(dataDir, "gpuworks.db"))
		if refused.Need < uint64(3*info.Size()) {
			t.Fatalf("need = %d for a %d-byte database, want at least three times its size", refused.Need, info.Size())
		}
	})
	t.Run("both databases", func(t *testing.T) {
		dataDir, _ := sqliteInstallation(t, "the-original-master-key")
		if err := os.Mkdir(filepath.Join(dataDir, "gpuworks.db.dqlite"), 0o700); err != nil {
			t.Fatal(err)
		}
		var conflict *RuntimeConversionConflictError
		if _, err := InspectRuntimeSQLite(dataDir); !errors.As(err, &conflict) || conflict.Native != filepath.Join(dataDir, "gpuworks.db.dqlite") {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("restore in progress", func(t *testing.T) {
		dataDir, _ := sqliteInstallation(t, "the-original-master-key")
		marker := filepath.Join(dataDir, ".restore-in-progress")
		if err := os.WriteFile(marker, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		var interrupted *RuntimeConversionInterruptedError
		if _, err := InspectRuntimeSQLite(dataDir); !errors.As(err, &interrupted) || interrupted.Marker != marker {
			t.Fatalf("err = %v", err)
		}
	})
}

// A data directory with nothing to convert: a fresh one, or one that is
// already native.
func TestInspectRuntimeSQLiteHasNoWorkForAFreshOrNativeDirectory(t *testing.T) {
	ctx := dqliteTestContext(t)
	fresh := t.TempDir()
	if pending, err := InspectRuntimeSQLite(fresh); err != nil || pending {
		t.Fatalf("fresh = %v, %v", pending, err)
	}
	if result, err := ConvertRuntimeSQLite(ctx, fresh); err != nil || result.Outcome != RuntimeConversionEmpty {
		t.Fatalf("convert fresh = %+v, %v", result, err)
	}
	if entries, _ := os.ReadDir(fresh); len(entries) != 0 {
		t.Fatalf("converting an empty directory wrote %v", entries)
	}
}

// The replicated runtime refuses a SQLite main database with a typed error
// that names the command converting it.
func TestReplicatedRuntimeRefusalNamesInstall(t *testing.T) {
	ctx := dqliteTestContext(t)
	dataDir, _ := sqliteInstallation(t, "the-original-master-key")
	dbPath := filepath.Join(dataDir, "gpuworks.db")
	before := fileSum(t, dbPath)

	_, err := OpenRuntime(ctx, dbPath, bus.New(), ReplicatedBackend())
	var required *SQLiteConversionRequiredError
	if !errors.As(err, &required) || required.Database != dbPath {
		t.Fatalf("err = %v, want SQLiteConversionRequiredError", err)
	}
	if !strings.Contains(err.Error(), "install --dir") {
		t.Fatalf("err = %v, want it to name install --dir", err)
	}
	if got := fileSum(t, dbPath); got != before {
		t.Fatal("the refusal changed the source")
	}
}

// The conversion runs as the service account: a data directory owned by
// another user is refused before anything changes, since the service could
// not open the native files it would create.
func TestConvertRuntimeSQLiteRefusesAnotherOwner(t *testing.T) {
	ctx := dqliteTestContext(t)
	dataDir, _ := sqliteInstallation(t, "the-original-master-key")
	before := fileSum(t, filepath.Join(dataDir, "gpuworks.db"))
	saved := conversionEuid
	conversionEuid = func() uint32 { return uint32(os.Geteuid()) + 1 }
	t.Cleanup(func() { conversionEuid = saved })

	_, err := ConvertRuntimeSQLite(ctx, dataDir)
	var refused *RuntimeConversionPreconditionError
	if !errors.As(err, &refused) || refused.Reason != ConversionOwner || refused.Owner != uint32(os.Geteuid()) || refused.Account != uint32(os.Geteuid())+1 {
		t.Fatalf("err = %v (%+v)", err, refused)
	}
	if got := fileSum(t, filepath.Join(dataDir, "gpuworks.db")); got != before {
		t.Fatal("the refusal changed the source")
	}
	if ops, _ := filepath.Glob(filepath.Join(dataDir, ".gpuworks-sqlite-import-*")); len(ops) != 0 {
		t.Fatalf("the refusal started an operation: %v", ops)
	}
}

// A database written by an older release (its newest migration not applied
// yet) is migrated in place first, then converted: the import alone accepts
// only the current schema.
func TestConvertRuntimeSQLiteMigratesAnOlderSchemaFirst(t *testing.T) {
	ctx := dqliteTestContext(t)
	dataDir, nodeUUID := sqliteInstallation(t, "the-original-master-key")
	dbPath := filepath.Join(dataDir, "gpuworks.db")
	st, err := OpenRuntime(ctx, dbPath, bus.New(), RuntimeBackend{})
	if err != nil {
		t.Fatal(err)
	}
	// Undo migration 253 (sign_in_tickets), its effect as well as its
	// marker, so the source really lacks it whatever came after, and the
	// marker of 310, which gives the table its tenant: both run again.
	if !st.db.Migrator().HasTable(&SignInTicket{}) {
		t.Fatal("the current schema has no sign-in ticket table to undo")
	}
	if err := st.db.Migrator().DropTable(&SignInTicket{}); err != nil {
		t.Fatal(err)
	}
	if err := st.db.Exec("DELETE FROM schema_migrations WHERE version IN (253, 310)").Error; err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	if missing, err := sqliteMissingMigrations(dbPath); err != nil || missing != 2 {
		t.Fatalf("fixture misses %d migrations (%v); want 2", missing, err)
	}

	result, err := ConvertRuntimeSQLite(ctx, dataDir)
	if err != nil || result.Outcome != RuntimeConversionConverted {
		t.Fatalf("convert an older schema = %+v, %v", result, err)
	}
	native, err := OpenRuntime(ctx, dbPath, bus.New(), ReplicatedBackend())
	if err != nil {
		t.Fatalf("open the converted database: %v", err)
	}
	defer native.Close()
	if node, err := native.NodeByUUID(nodeUUID); err != nil || node.Hostname != "nested-mn-5-5-48" {
		t.Fatalf("node = %+v, %v", node, err)
	}
	if !native.db.Migrator().HasColumn(&SignInTicket{}, "tenant_id") {
		t.Fatal("the converted database lacks the table migrations 253 and 310 make")
	}
}

// An import that fails after the in-place migration says the source was
// migrated, so going back restores the database as well as the binary.
func TestConvertRuntimeSQLiteSaysTheSourceWasMigratedWhenItFails(t *testing.T) {
	ctx := dqliteTestContext(t)
	dataDir, _ := sqliteInstallation(t, "the-original-master-key")
	dbPath := filepath.Join(dataDir, "gpuworks.db")
	st, err := OpenRuntime(ctx, dbPath, bus.New(), RuntimeBackend{})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.db.Migrator().DropTable(&SignInTicket{}); err != nil {
		t.Fatal(err)
	}
	if err := st.db.Exec("DELETE FROM schema_migrations WHERE version IN (253, 310)").Error; err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dataDir, "master.key"), []byte("a-different-key"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err = ConvertRuntimeSQLite(ctx, dataDir)
	var failed *RuntimeConversionError
	if !errors.As(err, &failed) || !failed.Migrated || !strings.Contains(err.Error(), "restore it from the snapshot with the binary") {
		t.Fatalf("err = %v", err)
	}
}
