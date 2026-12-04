package extmodule

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/cli"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/selfinstall"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/version"
)

// acme is a separately built server that converts a SQLite single server's
// database with the service stopped, as the enterprise build does with its
// replicated database (docs/adr/0093, amendment of 2026-12-03). Its step and
// its error-code mapping reach the core only through cli.Options; the
// conversion itself is a stand-in: Apply archives gpuworks.db in an
// operation directory beside a new gpuworks.db.dqlite directory.

// acmeRefusal is the step refusing the conversion before anything changes.
type acmeRefusal struct{ Reason string }

func (e *acmeRefusal) Error() string { return "acme cannot convert this database: " + e.Reason }

// acmeConversionFailed is the conversion failing part way: the operation
// directory and its recovery.txt are left for the operator.
type acmeConversionFailed struct{ OperationDir string }

func (e *acmeConversionFailed) Error() string {
	return "acme conversion did not finish; follow " + filepath.Join(e.OperationDir, "recovery.txt")
}

// acmeConversion is the step. A file named acme-fail-apply in the data
// directory makes Apply fail after it started.
type acmeConversion struct{}

func (acmeConversion) Check(_ context.Context, _ selfinstall.Runner, layout selfinstall.Layout) (bool, error) {
	sqlite := exists(filepath.Join(layout.DataDir, "gpuworks.db"))
	replica := exists(filepath.Join(layout.DataDir, "gpuworks.db.dqlite"))
	switch {
	case sqlite && replica:
		return false, &acmeRefusal{Reason: "conflict"}
	case !sqlite:
		return false, nil
	case !exists(filepath.Join(layout.DataDir, "master.key")):
		return false, &acmeRefusal{Reason: "master_key_missing"}
	case exists(filepath.Join(layout.DataDir, "acme-schema-newer")):
		return false, &acmeRefusal{Reason: "schema_newer"}
	}
	return true, nil
}

func (acmeConversion) Apply(ctx context.Context, _ selfinstall.Runner, layout selfinstall.Layout, _ selfinstall.ServiceAccount) error {
	db := filepath.Join(layout.DataDir, "gpuworks.db")
	if !exists(db) {
		return nil
	}
	if exists(filepath.Join(layout.DataDir, acmeHoldApply)) {
		if err := acmeSlowMigration(ctx, layout, db); err != nil {
			return err
		}
	}
	op := filepath.Join(layout.DataDir, ".gpuworks-sqlite-import-acme")
	if err := os.MkdirAll(op, 0o700); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(op, "recovery.txt"), []byte("keep this directory\n"), 0o600); err != nil {
		return err
	}
	if exists(filepath.Join(layout.DataDir, "acme-fail-apply")) {
		return &acmeConversionFailed{OperationDir: op}
	}
	if err := os.Rename(db, filepath.Join(op, "original.db")); err != nil {
		return err
	}
	replica := filepath.Join(layout.DataDir, "gpuworks.db.dqlite")
	if err := os.MkdirAll(replica, 0o700); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(replica, "converted"), []byte("from the SQLite database\n"), 0o600)
}

// A conversion that takes long: with acme-hold-apply in the data directory,
// Apply first migrates the source in part, says it runs (acme-applying holds
// its pid, which is its process group's id), and waits for acme-continue,
// or for its context to be cancelled: SIGTERM to its process group cancels
// `service-stopped-steps apply`'s context, and then it stops where it is.
const (
	acmeHoldApply = "acme-hold-apply"
	acmeApplying  = "acme-applying"
	acmeContinue  = "acme-continue"
)

func acmeSlowMigration(ctx context.Context, layout selfinstall.Layout, db string) error {
	f, err := os.OpenFile(db, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		return err
	}
	_, err = f.WriteString("; migrated in part")
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(layout.DataDir, acmeApplying), []byte(strconv.Itoa(os.Getpid())), 0o600); err != nil {
		return err
	}
	deadline := time.After(time.Minute)
	for !exists(filepath.Join(layout.DataDir, acmeContinue)) {
		select {
		case <-ctx.Done():
			return &acmeConversionFailed{OperationDir: filepath.Join(layout.DataDir, ".gpuworks-sqlite-import-acme")}
		case <-deadline:
			return errors.New("acme-continue never came")
		case <-time.After(20 * time.Millisecond):
		}
	}
	return nil
}

func exists(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}

// acmeCodes is acme's error-code mapping: by type alone, wrapping the
// original so errors.As still finds it.
func acmeCodes(err error) error {
	var (
		refusal  *acmeRefusal
		failed   *acmeConversionFailed
		held     *selfinstall.UpgradeHeldError
		staged   *selfinstall.StagedStepsError
		target   *selfinstall.ReplicaTargetError
		required *store.SQLiteConversionRequiredError
	)
	switch {
	case errors.As(err, &held):
		return messages.WrapProductError("ACME_SERVER_UPGRADE_HELD", err.Error(), map[string]any{"release": held.Release, "backup": held.Backup}, err)
	case errors.As(err, &staged):
		return messages.WrapProductError("ACME_SERVER_UPGRADE_TARGET_CHECK_FAILED", err.Error(), map[string]any{"release": staged.Release}, err)
	case errors.As(err, &target):
		return messages.WrapProductError("ACME_SERVER_UPGRADE_TARGET_LACKS_REPLICA_SNAPSHOT", err.Error(), map[string]any{"release": target.Release}, err)
	case errors.As(err, &required):
		return messages.WrapProductError("ACME_DATABASE_CONVERSION_REQUIRED", err.Error(), map[string]any{"install_dir": required.InstallDir}, err)
	case errors.As(err, &refusal):
		return messages.WrapProductError("ACME_DATABASE_CONVERSION_"+strings.ToUpper(refusal.Reason), err.Error(), nil, err)
	case errors.As(err, &failed):
		return messages.WrapProductError("ACME_DATABASE_CONVERSION_FAILED", err.Error(), map[string]any{"operation_dir": failed.OperationDir}, err)
	}
	return err
}

// acmeOptions is acme's command line.
func acmeOptions() cli.Options {
	return cli.Options{
		Edition:             "acme",
		ServiceStoppedSteps: []selfinstall.ServiceStoppedStep{acmeConversion{}},
		ErrorCodes:          acmeCodes,
		Commands: []cli.Command{{Name: "acme-convert-status", Run: func(_ context.Context, env cli.Env, args []string) error {
			if len(args) == 1 {
				return &acmeRefusal{Reason: args[0]}
			}
			return nil
		}}},
	}
}

// runCLI runs the command line in this process and returns its exit
// status, what it printed on stdout, and its stderr and log. cli.Run writes
// the build's edition into version.Edition; it is put back afterwards, so
// the tests that follow see the community build again.
func runCLI(t *testing.T, opt cli.Options, args ...string) (int, string, string) {
	t.Helper()
	edition := version.Edition
	t.Cleanup(func() { version.Edition = edition })
	read, write, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout := os.Stdout
	os.Stdout = write
	var stderr bytes.Buffer
	code := cli.Run(slog.New(slog.NewTextHandler(&stderr, nil)), args, &stderr, opt)
	os.Stdout = stdout
	write.Close()
	out, _ := io.ReadAll(read)
	read.Close()
	return code, string(out), stderr.String()
}

// An installation as the core's install leaves it, without a service user:
// server.yaml, a SQLite database and its master key.
func acmeInstallation(t *testing.T) selfinstall.Layout {
	t.Helper()
	layout, _ := systemdInstallation(t)
	for name, body := range map[string]string{"gpuworks.db": "sqlite database", "master.key": "key"} {
		if err := os.WriteFile(filepath.Join(layout.DataDir, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return layout
}

// The subcommand answers in its three ways, one line of JSON on stdout,
// and a refusal carries acme's code from its mapping; a usage it does not
// know is exit status 2. The community build does not know the subcommand
// at all (docs/adr/0093 amendment R7).
//
//	go test ./internal/testenv/extmodule/ -run TestServiceStoppedStepsAnswersThroughTheSeam
func TestServiceStoppedStepsAnswersThroughTheSeam(t *testing.T) {
	layout := acmeInstallation(t)
	check := []string{selfinstall.ServiceStoppedStepsCommand, "check", "--dir", layout.Dir}
	cases := []struct {
		name  string
		args  []string
		setup func()
		code  int
		line  string
	}{
		{name: "version", args: []string{selfinstall.ServiceStoppedStepsCommand, "version"}, code: 0, line: `{"protocol":1}`},
		{name: "pending", args: check, code: 0, line: `{"pending":true}`},
		{name: "refused", args: check, code: 1, setup: func() { os.Remove(filepath.Join(layout.DataDir, "master.key")) },
			line: `{"code":"ACME_DATABASE_CONVERSION_MASTER_KEY_MISSING","message":"acme cannot convert this database: master_key_missing"}`},
		{name: "applied", args: []string{selfinstall.ServiceStoppedStepsCommand, "apply", "--dir", layout.Dir, "--user", "root", "--uid", "0", "--gid", "0"},
			setup: func() {
				os.WriteFile(filepath.Join(layout.DataDir, "master.key"), []byte("key"), 0o600)
			}, code: 0, line: `{"done":true}`},
		{name: "nothing left", args: check, code: 0, line: `{"pending":false}`},
		{name: "unknown verb", args: []string{selfinstall.ServiceStoppedStepsCommand, "convert"}, code: 2},
		{name: "apply without an account", args: []string{selfinstall.ServiceStoppedStepsCommand, "apply", "--dir", layout.Dir}, code: 2},
		{name: "no verb", args: []string{selfinstall.ServiceStoppedStepsCommand}, code: 2},
	}
	for _, tc := range cases {
		if tc.setup != nil {
			tc.setup()
		}
		code, out, errOut := runCLI(t, acmeOptions(), tc.args...)
		if code != tc.code || strings.TrimSpace(out) != tc.line {
			t.Fatalf("%s: exit %d, stdout %q (stderr %s); want exit %d, %q", tc.name, code, out, errOut, tc.code, tc.line)
		}
	}
	if !exists(filepath.Join(layout.DataDir, "gpuworks.db.dqlite", "converted")) {
		t.Fatal("apply did not run the step")
	}

	code, out, errOut := runCLI(t, cli.Options{}, selfinstall.ServiceStoppedStepsCommand, "version")
	if code != 2 || out != "" || !strings.Contains(errOut, `unknown subcommand "service-stopped-steps"`) {
		t.Fatalf("community: exit %d, stdout %q, stderr %s", code, out, errOut)
	}
}

// The mapping adds acme's code to the line a failed command ends with, and
// changes nothing else: the exit status is the same, and without a
// mapping the line is the error alone, as it always was.
func TestErrorCodesOnlyAddACode(t *testing.T) {
	code, _, errOut := runCLI(t, acmeOptions(), "acme-convert-status", "conflict")
	if code != 1 || !strings.Contains(errOut, "code=ACME_DATABASE_CONVERSION_CONFLICT") {
		t.Fatalf("exit %d, log %s", code, errOut)
	}
	unmapped := acmeOptions()
	unmapped.ErrorCodes = nil
	code, _, errOut = runCLI(t, unmapped, "acme-convert-status", "conflict")
	if code != 1 || strings.Contains(errOut, "code=") || !strings.Contains(errOut, `err="acme cannot convert this database: conflict"`) {
		t.Fatalf("exit %d, log %s", code, errOut)
	}
	// errors.As still finds the type under the code.
	mapped := acmeCodes(&acmeRefusal{Reason: "conflict"})
	var refusal *acmeRefusal
	var product *messages.ProductError
	if !errors.As(mapped, &refusal) || !errors.As(mapped, &product) || product.Code() != "ACME_DATABASE_CONVERSION_CONFLICT" {
		t.Fatalf("mapped = %#v", mapped)
	}
	if other := errors.New("unrelated"); acmeCodes(other) != other {
		t.Fatal("an error the mapping does not know is changed")
	}
}
