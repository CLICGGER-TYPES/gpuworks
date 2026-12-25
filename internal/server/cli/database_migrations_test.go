package cli

import (
	"encoding/json"
	"errors"
	"io"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/app"
	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/distribution"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/testenv/memdb"
)

// A cluster upgrade asks the installed and the new server which migrations
// they have, as one line of JSON; database-migration keeps printing the
// highest version only, which earlier upgrade commands read as a number.
func TestRunPrintsTheBuildsMigrations(t *testing.T) {
	code, out := runOutput(t, databaseMigrationsCommand, Options{})
	if code != 0 || strings.Count(out, "\n") != 1 {
		t.Fatalf("exit %d, output %q", code, out)
	}
	var inventory store.SchemaInventory
	if err := json.Unmarshal([]byte(out), &inventory); err != nil {
		t.Fatal(err)
	}
	want := store.SchemaInventoryOf(nil, false)
	if !slices.Equal(inventory.Core.Versions, want.Core.Versions) || inventory.Core.Digest != want.Core.Digest || inventory.Extensions != nil {
		t.Fatalf("inventory = %+v", inventory)
	}
	code, out = runOutput(t, "database-migration", Options{})
	if code != 0 || strings.TrimSpace(out) != strconv.Itoa(slices.Max(inventory.Core.Versions)) {
		t.Fatalf("database-migration: exit %d, output %q", code, out)
	}
}

// What a build prints is what its own database records, so a release index
// made from it never says that the release cannot open that database. A build
// that keeps audit events has a core migration the others do not.
func TestTheBuildsMigrationsAreTheOnesItsDatabaseRecords(t *testing.T) {
	printed := map[bool][]int{}
	for _, audit := range []bool{false, true} {
		build := Options{}
		if audit {
			build = auditBuild
		}
		st, err := store.OpenWith(memdb.DSN(t, "inventory"+strconv.FormatBool(audit)), bus.New(), store.OpenOptions{Audit: app.AuditEnabled(build.Extensions)})
		if err != nil {
			t.Fatal(err)
		}
		applied, err := st.AppliedMigrationVersions()
		if err := errors.Join(err, st.Close()); err != nil {
			t.Fatal(err)
		}
		var inventory store.SchemaInventory
		code, out := runOutput(t, databaseMigrationsCommand, build)
		if err := json.Unmarshal([]byte(out), &inventory); code != 0 || err != nil {
			t.Fatalf("audit %v: exit %d, %v, output %q", audit, code, err, out)
		}
		if !slices.Equal(inventory.Core.Versions, applied) {
			t.Errorf("audit %v: the build prints %v, its database records %v", audit, inventory.Core.Versions, applied)
		}
		if (distribution.ServerRelease{DatabaseMigrations: inventory.Core.Versions}).DowngradesSchema(applied) {
			t.Errorf("audit %v: the build's own release downgrades the schema of its database", audit)
		}
		if code, out := runOutput(t, "database-migration", build); code != 0 || strings.TrimSpace(out) != strconv.Itoa(slices.Max(applied)) {
			t.Errorf("audit %v: database-migration: exit %d, output %q, want %d", audit, code, out, slices.Max(applied))
		}
		printed[audit] = inventory.Core.Versions
	}
	if len(printed[true]) != len(printed[false])+1 {
		t.Errorf("a build with audit events prints %d migrations and one without %d, want one more", len(printed[true]), len(printed[false]))
	}
}

// runOutput runs one command of a build and returns its exit code and what it
// wrote to the standard output.
func runOutput(t *testing.T, command string, build Options) (int, string) {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout := os.Stdout
	os.Stdout = w
	code := Run(discardLog(), []string{command}, io.Discard, build)
	os.Stdout = stdout
	_ = w.Close()
	out, _ := io.ReadAll(r)
	return code, string(out)
}
