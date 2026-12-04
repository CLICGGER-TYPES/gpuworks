package cli

import (
	"context"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/app"
	"gpuworks.ai/gpuworks/internal/server/selfinstall"
	"gpuworks.ai/gpuworks/internal/testenv/testport"
)

// The server's log is written by its own goroutine and the deferred closer
// does not run past os.Exit: the line that says why the server exits, and so
// why the next start rolls the upgrade back, must be in the log file by the
// time the process ends, along with what was logged before it.
func TestTheReasonForExitingAfterAFailedConsoleUpgradeIsInTheLogFile(t *testing.T) {
	// A loopback address nothing listens on.
	loopback := "http://" + testport.Address(t)

	dir := t.TempDir()
	logPath := filepath.Join(dir, "logs", "server.log")
	log, closeLog := serverLogger(logPath, "10MB", 2, slog.LevelInfo)
	defer closeLog()

	savedTimeout, savedExit := consoleUpgradeConfirmTimeout, exitProcess
	consoleUpgradeConfirmTimeout = 0
	t.Cleanup(func() { consoleUpgradeConfirmTimeout, exitProcess = savedTimeout, savedExit })
	exited, atExit := 0, ""
	exitProcess = func(code int) {
		exited = code
		data, _ := os.ReadFile(logPath)
		atExit = string(data)
	}

	for i := 0; i < 200; i++ {
		log.Info("what the server did before it gave up", "n", i)
	}
	layout := selfinstall.NewLayout(filepath.Join(dir, "config"), filepath.Join(dir, "data"), "")
	confirmConsoleUpgrade(context.Background(), log, layout, selfinstall.PendingUpgrade{From: "1.0.0", To: "1.0.1"}, loopback)

	if exited != 1 {
		t.Fatalf("exit code %d, want 1", exited)
	}
	if !strings.Contains(atExit, "console upgrade did not become healthy; exiting so the next start rolls back") {
		t.Fatalf("the log file lacked the reason when the process exited:\n%s", atExit)
	}
	if got := strings.Count(atExit, "what the server did before it gave up"); got != 200 {
		t.Fatalf("the log file had %d of the 200 records before the exit", got)
	}
}

// docs/adr/0108 decision 5: while a restore of the replicated database is
// half done (or the snapshot does not hold it yet), a guard error stops serve
// before the database is opened. Other guard errors are only logged.
func TestConsoleUpgradeGuardErrorsThatHoldTheDatabaseStopServe(t *testing.T) {
	dir := t.TempDir()
	dataDir := filepath.Join(dir, "data")
	if err := os.MkdirAll(filepath.Join(dir, "tmp"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		t.Fatal(err)
	}
	cfg := app.Config{ConfigPath: filepath.Join(dir, "server.yaml"), DataDir: dataDir}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))

	// An unreadable marker: logged, serve goes on.
	marker := filepath.Join(dir, "tmp", "upgrade-pending.json")
	if err := os.WriteFile(marker, []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := guardConsoleUpgrade(cfg, log, Options{}.startPolicy(cfg)); err != nil {
		t.Fatalf("an unreadable marker stopped serve: %v", err)
	}
	_ = os.Remove(marker)

	// A journaled restore whose snapshot is gone: serve stops.
	journal := filepath.Join(dataDir, selfinstall.RestorePendingFile)
	if err := os.WriteFile(journal, []byte(`{"kind":"upgrade-snapshot","archive":"`+filepath.Join(dir, "backups", "gone.tar.gz")+`"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := guardConsoleUpgrade(cfg, log, Options{}.startPolicy(cfg)); err == nil || !strings.Contains(err.Error(), "interrupted restore") {
		t.Fatalf("err = %v; serve must not open a database mid-restore", err)
	}
}
