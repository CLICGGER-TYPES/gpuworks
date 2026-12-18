package extmodule

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/cli"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/selfinstall"
	"gpuworks.ai/gpuworks/internal/server/selfinstall/selfinstalltest"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/version"
)

// The binaries an upgrade stages and runs are this test binary, started
// through a script that names the build it plays and the release it is: the
// command line the core really dispatches, with acme's options or the
// community's (see TestMain).
const (
	buildEnv   = "GPUWORKS_EXTMODULE_BUILD"
	releaseEnv = "GPUWORKS_EXTMODULE_RELEASE"
)

func TestMain(m *testing.M) {
	if spec := os.Getenv(upgraderEnv); spec != "" && os.Getenv(buildEnv) == "" {
		// The binaries the upgrade runs must not be upgraders in turn.
		_ = os.Unsetenv(upgraderEnv)
		os.Exit(runUpgrader(spec))
	}
	if build := os.Getenv(buildEnv); build != "" {
		version.Version, version.Commit, version.BuildDate = os.Getenv(releaseEnv), "cafe1234", "2026-12-03T00:00:00Z"
		opt := cli.Options{}
		if build == "acme" {
			opt = acmeOptions()
		}
		os.Exit(cli.Main(os.Args[1:], opt))
	}
	os.Exit(m.Run())
}

// serverScript is a gpuworks binary of build at release.
func serverScript(t *testing.T, build, release string) string {
	t.Helper()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	return fmt.Sprintf("#!/bin/sh\n%s=%s %s=%s exec '%s' \"$@\"\n", buildEnv, build, releaseEnv, release, self)
}

// releaseArchive is a release archive holding members under its versioned
// directory, as scripts/package_release.sh lays one out.
func releaseArchive(t *testing.T, release string, members map[string]string) string {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	dir := "gpuworks-" + release + "-linux-amd64/"
	names := make([]string, 0, len(members))
	for name := range members {
		names = append(names, name)
	}
	slices.Sort(names)
	for _, name := range names {
		body := members[name]
		if err := tw.WriteHeader(&tar.Header{Name: dir + name, Mode: 0o755, Size: int64(len(body)), Typeflag: tar.TypeReg}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "gpuworks-"+release+"-linux-amd64.tar.gz")
	if err := os.WriteFile(path, buf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

// upgradeRunner is a systemd host (selfinstalltest.Host) on which the
// gpuworks binaries really run, through the production runner
// (selfinstall.ExecRunner, with its process group and account handling).
// The process table holds no server; any other command fails.
type upgradeRunner struct {
	host *selfinstalltest.Host
	exec selfinstall.ExecRunner
	dir  string

	mu   sync.Mutex
	cmds []string
}

func (r *upgradeRunner) Run(ctx context.Context, cmd selfinstall.Command) error {
	_, err := r.run(ctx, cmd, false)
	return err
}

func (r *upgradeRunner) Output(ctx context.Context, cmd selfinstall.Command) (string, error) {
	return r.run(ctx, cmd, true)
}

func (r *upgradeRunner) run(ctx context.Context, cmd selfinstall.Command, output bool) (string, error) {
	r.mu.Lock()
	r.cmds = append(r.cmds, cmd.String())
	r.mu.Unlock()
	if strings.HasPrefix(cmd.Path, r.dir+string(filepath.Separator)) || isArchiveProbeBinary(cmd.Path) {
		if output {
			return r.exec.Output(ctx, cmd)
		}
		return "", r.exec.Run(ctx, cmd)
	}
	if out, handled, err := r.host.Exec(cmd.Path, cmd.Args, cmd.Stdin); handled {
		return strings.TrimSpace(out), err
	}
	if cmd.Path == "ps" {
		return "1 /sbin/init", nil
	}
	// install(1), as a hook runs it to put a file in place: carried out for
	// real when every path it names is the test's, without sudo.
	if cmd.Path == "install" && r.within(cmd.Args) {
		plain := cmd
		plain.Sudo = false
		if output {
			return r.exec.Output(ctx, plain)
		}
		return "", r.exec.Run(ctx, plain)
	}
	return "", fmt.Errorf("%s: not expected on this host", cmd)
}

// isArchiveProbeBinary reports whether path is the archive binary unpacked by
// selfinstall into a private temporary directory under os.TempDir() before
// staging into the install directory.
func isArchiveProbeBinary(path string) bool {
	if filepath.Base(path) != "gpuworks.new" {
		return false
	}
	parent := filepath.Dir(path)
	if !strings.HasPrefix(filepath.Base(parent), "gpuworks-archive-probe-") {
		return false
	}
	tempDir := filepath.Clean(os.TempDir())
	if filepath.Dir(parent) == tempDir {
		return true
	}
	if resolved, err := filepath.EvalSymlinks(tempDir); err == nil && filepath.Dir(parent) == filepath.Clean(resolved) {
		return true
	}
	return false
}

// within reports whether every absolute path in args is under the test's
// directory.
func (r *upgradeRunner) within(args []string) bool {
	for _, a := range args {
		if strings.HasPrefix(a, "/") && !strings.HasPrefix(a, r.dir+string(filepath.Separator)) {
			return false
		}
	}
	return true
}

func (r *upgradeRunner) ran(prefix string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, c := range r.cmds {
		if strings.HasPrefix(c, prefix) {
			return true
		}
	}
	return false
}

// conversionFixture is a community v1 single server on SQLite under systemd
// (a root unit), about to be upgraded with acme's v2 archive by acme's
// binary: the installer is the one cli.Options builds for acme (its steps
// and its error-code mapping), over a modelled host.
type conversionFixture struct {
	layout    selfinstall.Layout
	run       *upgradeRunner
	installer *selfinstall.Installer
	out, err  bytes.Buffer
	archive   string
	health    error
}

func newConversionFixture(t *testing.T, opt cli.Options) *conversionFixture {
	t.Helper()
	layout := acmeInstallation(t)
	// A root unit: the service account is whoever runs the upgrade.
	unit := selfinstall.RenderUnit(selfinstall.UnitConfig{Binary: layout.Binary(), ConfigPath: layout.ConfigPath(), DataDir: layout.DataDir})
	if err := os.WriteFile(layout.UnitPath(), []byte(unit), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(layout.Binary(), []byte(serverScript(t, "community", "v1.0.0")), 0o755); err != nil {
		t.Fatal(err)
	}
	archive := releaseArchive(t, "v2.0.0", map[string]string{
		"gpuworks":        serverScript(t, "acme", "v2.0.0"),
		"gpuworks-dqlite": "#!/bin/sh\necho acme database helper\n",
		"INSTALL.txt":     "install notes",
	})
	return conversionFixtureFor(layout, archive, opt)
}

// conversionFixtureFor is the fixture's host and installer for an
// installation laid out at layout: the installer is the one opt's install
// and upgrade run (cli.Options.Installer), over the modelled host.
func conversionFixtureFor(layout selfinstall.Layout, archive string, opt cli.Options) *conversionFixture {
	f := &conversionFixture{layout: layout, archive: archive}
	f.run = &upgradeRunner{
		host: selfinstalltest.NewHost(layout.UnitDir, selfinstall.ServiceName),
		exec: selfinstall.ExecRunner{Euid: os.Geteuid, Stderr: &f.err},
		dir:  filepath.Dir(layout.Dir),
	}
	deps := selfinstall.Deps{
		Run: f.run,
		// The running server's command line, as the unit above starts it:
		// a console upgrade starts the staged release with it once before
		// it stops this one (the start preflight, docs/adr/0040).
		ServeArgs:      []string{"serve", "--config", layout.ConfigPath()},
		Now:            func() time.Time { return time.Date(2026, 12, 3, 4, 5, 6, 0, time.UTC) },
		Sleep:          func(context.Context, time.Duration) {},
		Euid:           os.Geteuid,
		Egid:           os.Getegid,
		HasBinary:      func(string) bool { return true },
		SystemdRunning: func() bool { return true },
		LaunchdRunning: func() bool { return false },
		FreeBytes:      func(string) (uint64, error) { return 1 << 40, nil },
		Health: func(context.Context, string) (string, error) {
			if f.health != nil {
				return "", f.health
			}
			return "v2.0.0", nil
		},
		HealthTimeout: time.Second,
		StopTimeout:   time.Second,
	}
	streams := &selfinstall.IO{In: strings.NewReader(""), Out: &f.out, Err: &f.err, IsTerminal: func() bool { return false }}
	f.installer = opt.Installer(layout, deps, streams)
	return f
}

func (f *conversionFixture) upgrade(t *testing.T) (selfinstall.UpgradeReport, error) {
	t.Helper()
	return f.upgradeUnder(context.Background())
}

func (f *conversionFixture) upgradeUnder(ctx context.Context) (selfinstall.UpgradeReport, error) {
	return f.installer.Upgrade(ctx, selfinstall.UpgradeRequest{Archive: f.archive, AllowEditionChange: true, Keep: selfinstall.DefaultBackupKeep})
}

func read(t *testing.T, path string) string {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func history(t *testing.T, layout selfinstall.Layout) []selfinstall.HistoryEntry {
	t.Helper()
	entries, err := selfinstall.ReadHistory(layout.HistoryPath())
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	return entries
}

func snapshot(t *testing.T, path string) map[string]string {
	t.Helper()
	raw, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	gz, err := gzip.NewReader(raw)
	if err != nil {
		t.Fatal(err)
	}
	members := map[string]string{}
	tr := tar.NewReader(gz)
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return members
		}
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(tr)
		members[h.Name] = string(body)
	}
}

// acme's binary upgrades a community SQLite single server with acme's
// archive and converts it: the staged release's real subcommand is asked,
// its helper is put beside the binary, the conversion runs with the service
// stopped after a snapshot of the SQLite installation, and the new release
// starts on the converted database.
//
//	go test ./internal/testenv/extmodule/ -run TestAcmeUpgradeConvertsThroughTheSeam
func TestAcmeUpgradeConvertsThroughTheSeam(t *testing.T) {
	f := newConversionFixture(t, acmeOptions())
	report, err := f.upgrade(t)
	if err != nil {
		t.Fatalf("upgrade: %v\n%s", err, f.err.String())
	}
	if !exists(filepath.Join(f.layout.DataDir, "gpuworks.db.dqlite", "converted")) || exists(filepath.Join(f.layout.DataDir, "gpuworks.db")) {
		t.Fatal("the database was not converted")
	}
	if got := read(t, filepath.Join(f.layout.DataDir, ".gpuworks-sqlite-import-acme", "original.db")); got != sqliteDatabase(t) {
		t.Fatalf("archived source = %q", got)
	}
	if got := read(t, filepath.Join(f.layout.Dir, "gpuworks-dqlite")); !strings.Contains(got, "acme database helper") {
		t.Fatalf("helper = %q", got)
	}
	if !strings.Contains(read(t, f.layout.Binary()), "=acme") {
		t.Fatal("the binary is not acme's")
	}
	members := snapshot(t, report.Backup)
	if members["data/gpuworks.db"] != sqliteDatabase(t) || !strings.Contains(members["bin/gpuworks"], "=community") {
		t.Fatalf("snapshot = %v", members)
	}
	if entries := history(t, f.layout); len(entries) != 1 || entries[0].Result != "ok" || entries[0].ReleaseID != "v2.0.0" {
		t.Fatalf("history = %+v", entries)
	}
	if exists(filepath.Join(f.layout.DataDir, ".gpuworks-pending-install.json")) {
		t.Fatal("the pending-install record outlived the upgrade")
	}
}

// The conversion's failure modes, each through the real subcommand:
//   - the staged check refuses (a schema newer than the release, or a
//     replica beside the SQLite file): acme's code reaches the operator unchanged, and
//     nothing is changed;
//   - the conversion fails part way: the upgrade is held, not rolled back,
//     the service stays stopped, the error carries acme's held code with the
//     step's code under it, and the snapshot it names holds the SQLite
//     installation as it was, the way back by hand.
func TestAcmeUpgradeConversionFailures(t *testing.T) {
	t.Run("refused", func(t *testing.T) {
		for reason, setup := range map[string]func(selfinstall.Layout){
			// (A missing master.key is refused by the core's snapshot check
			// before the release is staged; the subcommand's own refusal of
			// it is in TestServiceStoppedStepsAnswersThroughTheSeam.)
			"SCHEMA_NEWER": func(l selfinstall.Layout) { os.WriteFile(filepath.Join(l.DataDir, "acme-schema-newer"), nil, 0o600) },
			"CONFLICT":     func(l selfinstall.Layout) { os.MkdirAll(filepath.Join(l.DataDir, "gpuworks.db.dqlite"), 0o700) },
		} {
			t.Run(reason, func(t *testing.T) {
				f := newConversionFixture(t, acmeOptions())
				setup(f.layout)
				_, err := f.upgrade(t)
				var product *messages.ProductError
				if !errors.As(err, &product) || product.Code() != "ACME_DATABASE_CONVERSION_"+reason || !strings.Contains(err.Error(), "nothing was changed") {
					t.Fatalf("err = %v", err)
				}
				if f.run.ran("sudo systemctl stop") || !strings.Contains(read(t, f.layout.Binary()), "=community") || read(t, filepath.Join(f.layout.DataDir, "gpuworks.db")) != sqliteDatabase(t) {
					t.Fatalf("a refused upgrade changed something: %v", f.run.cmds)
				}
				if backups, _ := filepath.Glob(filepath.Join(f.layout.BackupsDir, "*.tar.gz")); len(backups) != 0 {
					t.Fatalf("snapshots = %v", backups)
				}
			})
		}
	})
	t.Run("fails part way", func(t *testing.T) {
		f := newConversionFixture(t, acmeOptions())
		if err := os.WriteFile(filepath.Join(f.layout.DataDir, "acme-fail-apply"), nil, 0o600); err != nil {
			t.Fatal(err)
		}
		report, err := f.upgrade(t)
		var held *selfinstall.UpgradeHeldError
		if !errors.As(err, &held) || report.RolledBack {
			t.Fatalf("upgrade = %+v, %v", report, err)
		}
		mapped := acmeCodes(err)
		var outer, inner *messages.ProductError
		if !errors.As(mapped, &outer) || outer.Code() != "ACME_SERVER_UPGRADE_HELD" || outer.Params()["backup"] != report.Backup {
			t.Fatalf("mapped = %v", mapped)
		}
		if !errors.As(held.Err, &inner) || inner.Code() != "ACME_DATABASE_CONVERSION_FAILED" {
			t.Fatalf("the step's code is lost: %v", held.Err)
		}
		if !strings.Contains(err.Error(), "install --dir") || !strings.Contains(err.Error(), "recovery.txt") {
			t.Fatalf("err = %v", err)
		}
		if f.run.ran("sudo systemctl restart") {
			t.Fatalf("the service was started: %v", f.run.cmds)
		}
		members := snapshot(t, report.Backup)
		if members["data/gpuworks.db"] != sqliteDatabase(t) || members["data/master.key"] != "key" || !strings.Contains(members["bin/gpuworks"], "=community") {
			t.Fatalf("the snapshot named for the way back = %v", members)
		}
		entries := history(t, f.layout)
		if len(entries) != 1 || entries[0].Result != "failed" || entries[0].RolledBack || !strings.HasPrefix(entries[0].Error, "ACME_SERVER_UPGRADE_HELD: ") {
			t.Fatalf("history = %+v", entries)
		}
	})
}

// acme's binary upgrading with a community archive: the staged release does
// not know the subcommand, so nothing is converted and the upgrade is the
// one the community build runs, its rollback from the snapshot included.
func TestAcmeUpgradeToACommunityReleaseRollsBackAsBefore(t *testing.T) {
	f := newConversionFixture(t, acmeOptions())
	f.archive = releaseArchive(t, "v2.0.0", map[string]string{"gpuworks": serverScript(t, "community", "v2.0.0")})
	f.health = errors.New("connection refused")
	report, err := f.upgrade(t)
	if err == nil || !report.RolledBack {
		t.Fatalf("upgrade = %+v, %v", report, err)
	}
	if !strings.Contains(read(t, f.layout.Binary()), releaseEnv+"=v1.0.0") {
		t.Fatalf("binary after the rollback = %q", read(t, f.layout.Binary()))
	}
	if read(t, filepath.Join(f.layout.DataDir, "gpuworks.db")) != sqliteDatabase(t) || exists(filepath.Join(f.layout.DataDir, "gpuworks.db.dqlite")) {
		t.Fatal("the database changed")
	}
	if f.run.ran(f.layout.Binary() + " " + selfinstall.ServiceStoppedStepsCommand + " check") {
		t.Fatal("check was asked of a community release")
	}
}

// The community build's upgrade with acme's archive never asks the
// subcommand and never takes the helper out (docs/adr/0093 amendment R7).
func TestCommunityUpgradeWithAcmesArchiveAsksNothing(t *testing.T) {
	f := newConversionFixture(t, cli.Options{})
	f.health = errors.New("acme refuses the SQLite database")
	report, err := f.upgrade(t)
	if err == nil || !report.RolledBack {
		t.Fatalf("upgrade = %+v, %v", report, err)
	}
	for _, c := range f.run.cmds {
		if strings.Contains(c, selfinstall.ServiceStoppedStepsCommand) {
			t.Fatalf("the community upgrade asked %s", c)
		}
	}
	if exists(filepath.Join(f.layout.Dir, "gpuworks-dqlite")) || exists(filepath.Join(f.layout.TmpDir(), "gpuworks-dqlite")) {
		t.Fatal("the community upgrade took the helper out")
	}
}

// A console upload of acme's release on a SQLite single server: acme's
// first start refuses the database before it opens it, and the start guard
// puts the previous release back from the console snapshot at once,
// leaving the database as it was, with acme's code and the install hint in
// the history (docs/adr/0093 amendments R3 and R4). The policy is written
// out here as cli's startPolicy gives it for a build that serves the
// replicated database: only a build with the dqlite tag gives one, and
// TestReplicatedStartPolicyRefusesSQLite in cli checks that it does.
func TestAcmeConsoleUploadRollsBackFromTheSnapshotWithTheHint(t *testing.T) {
	f := newConversionFixture(t, acmeOptions())
	// The console has no flag for an edition change: the release staged is
	// acme's server of the installed edition, as a console upload on an
	// older acme SQLite server would stage it.
	f.archive = releaseArchive(t, "v2.0.0", map[string]string{"gpuworks": serverScript(t, "community", "v2.0.0")})
	archive, err := os.Open(f.archive)
	if err != nil {
		t.Fatal(err)
	}
	defer archive.Close()
	snapshot := func(dest string) error { return os.WriteFile(dest, []byte(sqliteDatabase(t)), 0o600) }
	up, err := f.installer.StageSelectedInService(context.Background(), "v1.0.0", archive, selfinstall.InServiceDatabase{Snapshot: snapshot}, "admin", "", "attempt-1")
	if err != nil {
		t.Fatalf("stage: %v", err)
	}
	if !f.run.ran(filepath.Join(f.layout.TmpDir(), "gpuworks.new") + " serve --config " + f.layout.ConfigPath()) {
		t.Fatalf("the staged release was not started once with the server's arguments: %q", f.run.cmds)
	}
	if err := os.WriteFile(filepath.Join(f.layout.DataDir, "gpuworks.db-wal"), []byte("written after staging"), 0o600); err != nil {
		t.Fatal(err)
	}
	policy := selfinstall.StartPolicy{
		RefuseSQLite: func(path string) error {
			return &store.SQLiteConversionRequiredError{Database: path, InstallDir: f.layout.Dir}
		},
		ErrorCodes: acmeCodes,
	}
	guard, err := selfinstall.GuardStartFor(f.layout, "v2.0.0", selfinstall.ModeSystemd, time.Now(), policy)
	var required *store.SQLiteConversionRequiredError
	if !errors.As(err, &required) || !guard.RolledBack {
		t.Fatalf("guard = %+v, %v", guard, err)
	}
	if !strings.Contains(err.Error(), "install --dir "+f.layout.Dir) || !strings.Contains(err.Error(), "upgrade --archive") {
		t.Fatalf("the refusal does not give the way forward: %v", err)
	}
	if read(t, filepath.Join(f.layout.DataDir, "gpuworks.db-wal")) != "written after staging" || read(t, filepath.Join(f.layout.DataDir, "gpuworks.db")) != sqliteDatabase(t) {
		t.Fatal("the rollback touched the database")
	}
	if !strings.Contains(read(t, f.layout.Binary()), releaseEnv+"=v1.0.0") {
		t.Fatalf("binary = %q", read(t, f.layout.Binary()))
	}
	entries := history(t, f.layout)
	if len(entries) != 1 || !entries[0].ConfirmedRollback() || entries[0].Backup != up.Backup ||
		!strings.HasPrefix(entries[0].Error, "ACME_DATABASE_CONVERSION_REQUIRED: ") {
		t.Fatalf("history = %+v", entries)
	}
}
