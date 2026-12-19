package selfinstall

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/serverconfig"
)

func TestDefaultSystemdInstallRootOwnsDirAndBinary(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("systemd root-owned layout is Linux-only")
	}
	// Use a direct child of os.TempDir() instead of t.TempDir() (which nests
	// under a 0700 parent dir) so the root-mode DAC check running as uid 65534
	// can traverse into the fixture root and reach server-config/ and data/.
	rawRoot, err := os.MkdirTemp("", "gpuworks-root-layout-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(rawRoot) })
	root := mustEvalSymlinks(t, rawRoot)
	if err := os.Chmod(root, 0o755); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(root, "server")
	h := newHarness(t, dir)
	h.layout.UnitDir = filepath.Join(root, "units")
	h.layout.LaunchdDir = filepath.Join(root, "launchd")
	h.installer = New(h.layout, h.deps, h.io)
	h.installSelf("installed-binary-bytes")
	realPerm := permissionRunner{root}
	h.run.on = func(cmd Command) {
		switch cmd.Path {
		case "chown", "chmod", "find":
			if err := realPerm.Run(context.Background(), cmd); err != nil {
				t.Fatal(err)
			}
		}
	}

	req := h.quiet()
	req.ServiceUser = DefaultServiceUser
	report := h.mustInstall(req)

	// Install directory and binary must not be group/other writable or setgid.
	dirInfo, err := os.Lstat(h.layout.Dir)
	if err != nil {
		t.Fatal(err)
	}
	if dirInfo.Mode().Perm() != 0o755 || dirInfo.Mode()&os.ModeSetgid != 0 {
		t.Fatalf("install dir mode = %s (%#o), want 0755 without setgid", dirInfo.Mode(), dirInfo.Mode().Perm())
	}
	binInfo, err := os.Lstat(h.layout.Binary())
	if err != nil {
		t.Fatal(err)
	}
	if binInfo.Mode().Perm() != 0o755 || binInfo.Mode()&(os.ModeSetuid|os.ModeSetgid) != 0 {
		t.Fatalf("binary mode = %s (%#o), want 0755", binInfo.Mode(), binInfo.Mode().Perm())
	}

	// server.yaml must be isolated in server-config/ with a controlled relative symlink.
	aliasInfo, err := os.Lstat(serverconfig.Path(h.layout.Dir))
	if err != nil {
		t.Fatal(err)
	}
	if aliasInfo.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("server.yaml mode = %s, want controlled symlink", aliasInfo.Mode())
	}
	target, err := os.Readlink(serverconfig.Path(h.layout.Dir))
	if err != nil || target != sharedConfigAlias {
		t.Fatalf("server.yaml target = %q, %v; want %q", target, err, sharedConfigAlias)
	}
	if got := h.layout.ConfigPath(); got != h.layout.sharedConfigFile() {
		t.Fatalf("ConfigPath() = %q, want %q", got, h.layout.sharedConfigFile())
	}
	if !strings.Contains(h.unitFile(), "--config "+h.layout.sharedConfigFile()+"\n") {
		t.Fatalf("unit file does not reference isolated config:\n%s", h.unitFile())
	}

	// Service-owned runtime subdirectories keep 2775; install dir and binary are never
	// handed to the service account and are explicitly secured as 0:0 0755.
	for _, sub := range []string{h.layout.sharedConfigDir(), h.layout.DataDir, h.layout.LogsDir, h.layout.BackupsDir, h.layout.TmpDir()} {
		info, err := os.Stat(sub)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm()&0o070 != 0o070 || info.Mode()&os.ModeSetgid == 0 {
			t.Fatalf("service dir %s mode = %s, want 2775", sub, info.Mode())
		}
		if !h.run.ran("sudo chown -R " + DefaultServiceUser + ":" + DefaultServiceUser + " " + sub) {
			t.Fatalf("%s was not handed to service account: %v", sub, h.run.executed())
		}
	}
	if h.run.ran("sudo chown -R " + DefaultServiceUser + ":" + DefaultServiceUser + " " + h.layout.Dir) {
		t.Fatalf("install dir was handed to service account: %v", h.run.executed())
	}
	if h.run.ran("sudo chown -R " + DefaultServiceUser + ":" + DefaultServiceUser + " " + h.layout.Binary()) {
		t.Fatalf("binary was handed to service account: %v", h.run.executed())
	}
	if !h.run.ranInOrder("sudo chown -h 0:0 "+h.layout.Dir, "sudo chmod 00755 "+h.layout.Dir,
		"sudo chown -h 0:0 "+h.layout.Binary(), "sudo chmod 0755 "+h.layout.Binary()) {
		t.Fatalf("root ownership commands missing or out of order: %v", h.run.executed())
	}

	// Coded check results must report pass for dir, config isolation, and binary.
	assertHasLayoutCheck(t, report.LayoutChecks, CheckIDInstallDirOwnership, proto.CheckPass, messages.CheckInstallDirRootOwned)
	assertHasLayoutCheck(t, report.LayoutChecks, CheckIDInstallConfigIsolation, proto.CheckPass, messages.CheckInstallConfigIsolated)
	assertHasLayoutCheck(t, report.LayoutChecks, CheckIDInstallBinaryOwnership, proto.CheckPass, messages.CheckInstallBinaryRootOwned)

	// Prove an unprivileged service account cannot modify or replace the binary
	// or create files in the install dir, while still writing data/ and server-config/.
	assertServiceAccountCannotWriteRootDir(t, h.layout)
}

func assertServiceAccountCannotWriteRootDir(t *testing.T, layout Layout) {
	t.Helper()
	if os.Geteuid() == 0 {
		// Real kernel DAC check as uid/gid 65534 (unprivileged service account):
		// give service subdirs to 65534 while keeping Dir and Binary 0:0 0755.
		const unpriv = 65534
		if err := os.Chown(layout.Dir, 0, 0); err != nil {
			t.Fatal(err)
		}
		if err := os.Chown(layout.Binary(), 0, 0); err != nil {
			t.Fatal(err)
		}
		for _, sub := range []string{layout.sharedConfigDir(), layout.sharedConfigFile(), layout.DataDir} {
			if err := os.Chown(sub, unpriv, unpriv); err != nil {
				t.Fatal(err)
			}
		}
		// Helper shell running as uid 65534 verifies writes to binary/dir fail
		// with EACCES while atomic config save and data write succeed.
		script := `
set -u
if touch "$1/pwn" 2>/dev/null; then echo "FAIL: created file in install dir"; exit 1; fi
if rm -f "$2" 2>/dev/null; then echo "FAIL: unlinked binary"; exit 1; fi
if sh -c 'echo bad >> "$1"' _ "$2" 2>/dev/null; then echo "FAIL: wrote to binary"; exit 1; fi
tmp="$3/server.yaml.tmp"
echo "updated: true" > "$tmp" || { echo "FAIL: write server-config tmp"; exit 1; }
mv "$tmp" "$3/server.yaml" || { echo "FAIL: atomic rename server.yaml"; exit 1; }
echo "ok" > "$4/probe" || { echo "FAIL: write data dir"; exit 1; }
`
		cmd := exec.Command("sh", "-c", script, "service-boundary", layout.Dir, layout.Binary(), layout.sharedConfigDir(), layout.DataDir)
		cmd.SysProcAttr = &syscall.SysProcAttr{
			Credential: &syscall.Credential{Uid: unpriv, Gid: unpriv},
		}
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("service account boundary check failed: %v\n%s", err, out)
		}
		return
	}
	// Non-root test process: verify via mode bits that neither group nor other
	// has write permission on Dir or Binary (so any non-root service account
	// gets EACCES from the kernel), while service subdirs allow group/owner write.
	for _, path := range []string{layout.Dir, layout.Binary()} {
		info, err := os.Lstat(path)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm()&0o022 != 0 {
			t.Fatalf("%s mode %04o grants group/other write", path, info.Mode().Perm())
		}
	}
}

func TestLegacyDedicatedInstallMigratesToRootOwnedOnUpgradeAndRepair(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("systemd migration is Linux-only")
	}
	for _, tc := range []struct {
		name       string
		action     string
		failHealth bool
	}{
		{name: "upgrade", action: "upgrade"},
		{name: "upgrade-rollback", action: "upgrade", failHealth: true},
		{name: "upgrade-check-only", action: "check"},
		{name: "repair-install", action: "install"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := mustEvalSymlinks(t, t.TempDir())
			if err := os.Chmod(root, 0o755); err != nil {
				t.Fatal(err)
			}
			dir := filepath.Join(root, "server")
			h := newHarness(t, dir)
			h.layout.UnitDir = filepath.Join(root, "units")
			h.layout.LaunchdDir = filepath.Join(root, "launchd")
			h.installer = New(h.layout, h.deps, h.io)
			setupLegacyDedicatedInstall(t, h, "v1.0.0")
			h.useSite("v2.0.0", []byte("new-trusted-binary"))
			if tc.failHealth {
				h.deps.Health = func(context.Context, string) (string, error) { return "", errors.New("connection refused") }
				h.installer = New(h.layout, h.deps, h.io)
			}
			realPerm := permissionRunner{root}
			h.run.on = func(cmd Command) {
				switch cmd.Path {
				case "chown", "chmod", "find":
					if err := realPerm.Run(context.Background(), cmd); err != nil {
						t.Fatal(err)
					}
				}
			}

			switch tc.action {
			case "check":
				req := h.upgradeReq()
				req.Check = true
				report, err := h.installer.Upgrade(context.Background(), req)
				if err != nil {
					t.Fatalf("upgrade --check: %v", err)
				}
				if !report.Checked || report.From != "v1.0.0" || report.To != "v2.0.0" {
					t.Fatalf("check report = %+v", report)
				}
				// Untrusted binary must NEVER be executed as root even during --check.
				if h.run.ran(h.layout.Binary()+" version") || h.run.ran(h.layout.Binary()+" edition") {
					t.Fatalf("untrusted binary was executed during --check: %v", h.run.executed())
				}
				// --check is read-only: dir stays legacy 2775 until an actual upgrade runs.
				info, err := os.Lstat(h.layout.Dir)
				if err != nil {
					t.Fatal(err)
				}
				if info.Mode()&os.ModeSetgid == 0 {
					t.Fatalf("check-only mutated legacy install dir mode to %s", info.Mode())
				}
				assertHasLayoutCheck(t, report.LayoutChecks, CheckIDInstallBinaryOwnership, proto.CheckWarn, messages.CheckInstallBinaryUntrusted)
				return

			case "upgrade":
				report, err := h.installer.Upgrade(context.Background(), h.upgradeReq())
				if tc.failHealth {
					if err == nil || !report.RolledBack {
						t.Fatalf("expected rollback, got report=%+v err=%v", report, err)
					}
				} else if err != nil {
					t.Fatalf("upgrade: %v (stderr: %s)", err, h.errOut.String())
				}
				// Critical security property: root NEVER executed the legacy writable binary!
				if h.run.ran(h.layout.Binary()+" version") || h.run.ran(h.layout.Binary()+" edition") {
					t.Fatalf("untrusted legacy binary was executed as root: %v", h.run.executed())
				}
				if !strings.Contains(h.errOut.String(), "skipping edition check") {
					t.Fatalf("expected warning when skipping edition check on untrusted binary:\n%s", h.errOut.String())
				}
				if tc.failHealth {
					assertHasLayoutCheck(t, report.LayoutChecks, CheckIDInstallBinaryOwnership, proto.CheckWarn, messages.CheckInstallBinaryUntrusted)
					if !strings.Contains(h.errOut.String(), "was NOT marked root-owned") {
						t.Fatalf("rollback of untrusted legacy binary did not warn operator:\n%s", h.errOut.String())
					}
				} else {
					assertHasLayoutCheck(t, report.LayoutChecks, CheckIDInstallBinaryOwnership, proto.CheckPass, messages.CheckInstallBinaryOwnershipMigrated)
				}
				assertHasLayoutCheck(t, report.LayoutChecks, CheckIDInstallDirOwnership, proto.CheckPass, messages.CheckInstallDirOwnershipMigrated)
				assertHasLayoutCheck(t, report.LayoutChecks, CheckIDInstallConfigIsolation, proto.CheckPass, messages.CheckInstallConfigIsolated)

				// Both success and rollback keep the migrated root-owned directory.
				dirInfo, err := os.Lstat(h.layout.Dir)
				if err != nil {
					t.Fatal(err)
				}
				if dirInfo.Mode().Perm() != 0o755 || dirInfo.Mode()&os.ModeSetgid != 0 {
					t.Fatalf("install dir mode after upgrade = %s, want 0755 without setgid", dirInfo.Mode())
				}
				binInfo, err := os.Lstat(h.layout.Binary())
				if err != nil {
					t.Fatal(err)
				}
				if tc.failHealth {
					// Untrusted legacy binary restored on rollback must NOT be blessed as 0755.
					if binInfo.Mode().Perm()&0o020 == 0 {
						t.Fatalf("rollback silently blessed untrusted legacy binary to mode %04o", binInfo.Mode().Perm())
					}
					if got := readFile(t, h.layout.Binary()); got != "old-legacy-binary" {
						t.Fatalf("rollback binary = %q", got)
					}
				} else {
					if binInfo.Mode().Perm() != 0o755 {
						t.Fatalf("binary mode after upgrade = %04o, want 0755", binInfo.Mode().Perm())
					}
					if got := readFile(t, h.layout.Binary()); got != "new-trusted-binary" {
						t.Fatalf("upgraded binary = %q", got)
					}
				}
				if !strings.Contains(h.unitFile(), "--config "+h.layout.sharedConfigFile()+"\n") {
					t.Fatalf("unit file was not updated to isolated config:\n%s", h.unitFile())
				}

				// History must contain ActionLayout audit entries covering dir and
				// config isolation (plus binary_owner on successful replacement).
				entries, err := ReadHistory(h.layout.HistoryPath())
				if err != nil {
					t.Fatal(err)
				}
				var kinds []string
				var histChecks []LayoutCheckResult
				for _, entry := range entries {
					if entry.Action != ActionLayout {
						continue
					}
					for _, c := range entry.LayoutChanges {
						kinds = append(kinds, c.Kind)
					}
					histChecks = append(histChecks, entry.LayoutChecks...)
				}
				if len(kinds) == 0 {
					t.Fatalf("no ActionLayout history entry found: %+v", entries)
				}
				wantKinds := []string{LayoutChangeInstallRootOwner, LayoutChangeSharedConfigMoved}
				if !tc.failHealth {
					wantKinds = append(wantKinds, LayoutChangeBinaryOwner)
				}
				for _, want := range wantKinds {
					found := false
					for _, got := range kinds {
						if got == want {
							found = true
							break
						}
					}
					if !found {
						t.Fatalf("layout history kinds = %v, missing %q", kinds, want)
					}
				}
				if len(histChecks) == 0 {
					t.Fatal("layout history entry missing LayoutChecks")
				}

			case "install":
				h.installSelf("repaired-binary")
				req := h.quiet()
				req.ServiceUser = DefaultServiceUser
				report := h.mustInstall(req)
				if h.run.ran(h.layout.Binary()+" version") || h.run.ran(h.layout.Binary()+" edition") {
					t.Fatalf("untrusted legacy binary was executed during repair install: %v", h.run.executed())
				}
				dirInfo, err := os.Lstat(h.layout.Dir)
				if err != nil {
					t.Fatal(err)
				}
				if dirInfo.Mode().Perm() != 0o755 || dirInfo.Mode()&os.ModeSetgid != 0 {
					t.Fatalf("install dir mode after repair = %s, want 0755 without setgid", dirInfo.Mode())
				}
				binInfo, err := os.Lstat(h.layout.Binary())
				if err != nil {
					t.Fatal(err)
				}
				if binInfo.Mode().Perm() != 0o755 {
					t.Fatalf("binary mode after repair = %04o, want 0755", binInfo.Mode().Perm())
				}
				assertHasLayoutCheck(t, report.LayoutChecks, CheckIDInstallDirOwnership, proto.CheckPass, messages.CheckInstallDirOwnershipMigrated)
				assertHasLayoutCheck(t, report.LayoutChecks, CheckIDInstallConfigIsolation, proto.CheckPass, messages.CheckInstallConfigIsolated)
			}
		})
	}
}

func setupLegacyDedicatedInstall(t *testing.T, h *harness, version string) {
	t.Helper()
	for _, d := range []string{h.layout.Dir, h.layout.DataDir, h.layout.LogsDir, h.layout.BackupsDir, h.layout.TmpDir()} {
		if err := os.MkdirAll(d, 0o775); err != nil {
			t.Fatal(err)
		}
	}
	// Legacy dedicated install had 2775 on Dir and 0775 on Binary, with direct server.yaml.
	if err := os.Chmod(h.layout.Dir, os.ModeSetgid|0o775); err != nil {
		t.Fatal(err)
	}
	writeFile(t, h.layout.Binary(), "old-legacy-binary", 0o775)
	if err := os.Chmod(h.layout.Binary(), 0o775); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(h.layout.DataDir, "gpuworks.db"), "old database", 0o660)
	writeFile(t, filepath.Join(h.layout.DataDir, "master.key"), "old key", 0o660)
	cfg := serverconfig.File{
		Listen:  serverconfig.Listen{Console: []string{h.freeAddr()}},
		DataDir: h.layout.DataDir,
		Log:     serverconfig.Log{File: h.layout.LogFile(), MaxSize: DefaultLogMaxSize, Keep: DefaultLogKeep},
	}
	if err := serverconfig.Write(serverconfig.Path(h.layout.Dir), cfg, 0o664); err != nil {
		t.Fatal(err)
	}
	unit := RenderUnit(UnitConfig{
		Binary:      h.layout.Binary(),
		ConfigPath:  serverconfig.Path(h.layout.Dir),
		DataDir:     h.layout.DataDir,
		ServiceUser: DefaultServiceUser,
	})
	writeFile(t, h.layout.UnitPath(), unit, 0o644)
	// Record prior release in install-history.jsonl so upgrade knows the
	// installed version without executing the untrusted binary.
	if err := AppendHistory(h.layout.HistoryPath(), HistoryEntry{
		Action:    ActionInstall,
		Result:    "ok",
		ReleaseID: version,
		Mode:      ModeSystemd,
		By:        "operator",
		At:        h.deps.now().UTC().Format(time.RFC3339),
	}, 0o660); err != nil {
		t.Fatal(err)
	}
}

// Reproduces the open-write-fd attack on a legacy writable binary: holding an
// open O_WRONLY fd before permission remediation must NOT allow modifying the
// hardened binary afterward, because remediation replaces it with a new inode.
func TestEnsureRootOwnedBinarySeversOpenWriteFDWithNewInode(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("inode replacement check is Linux-only")
	}
	root := mustEvalSymlinks(t, t.TempDir())
	if err := os.Chmod(root, 0o755); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(root, "server")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	h := newHarness(t, dir)
	realPerm := permissionRunner{root}
	h.run.on = func(cmd Command) {
		switch cmd.Path {
		case "chown", "chmod", "find":
			if err := realPerm.Run(context.Background(), cmd); err != nil {
				t.Fatal(err)
			}
		}
	}

	bin := h.layout.Binary()
	writeFile(t, bin, "legitimate-v1", 0o775)
	if err := os.Chmod(bin, 0o775); err != nil {
		t.Fatal(err)
	}
	oldInfo, err := os.Lstat(bin)
	if err != nil {
		t.Fatal(err)
	}

	// Attacker (service account) holds an open write fd before root fixes permissions.
	heldFD, err := os.OpenFile(bin, os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer heldFD.Close()

	if err := h.installer.ensureRootOwnedBinary(context.Background(), bin); err != nil {
		t.Fatalf("ensureRootOwnedBinary: %v", err)
	}

	newInfo, err := os.Lstat(bin)
	if err != nil {
		t.Fatal(err)
	}
	if os.SameFile(oldInfo, newInfo) {
		t.Fatal("ensureRootOwnedBinary mutated the old inode in place instead of replacing with a new inode")
	}
	if newInfo.Mode().Perm() != 0o755 {
		t.Fatalf("new binary mode = %04o, want 0755", newInfo.Mode().Perm())
	}

	// Writing through the previously-opened fd must NOT reach the hardened binary.
	if _, err := heldFD.WriteString("-ATTACKER-BYTES"); err != nil {
		t.Fatalf("write to held fd: %v", err)
	}
	if err := heldFD.Sync(); err != nil {
		t.Fatalf("sync held fd: %v", err)
	}
	if got := readFile(t, bin); got != "legitimate-v1" {
		t.Fatalf("hardened binary was modified via pre-existing open write fd: got %q", got)
	}

	assertHasLayoutCheck(t, h.installer.layoutChecks, CheckIDInstallBinaryOwnership, proto.CheckPass, messages.CheckInstallBinaryOwnershipMigrated)
}

func TestEnsureRootOwnedBinaryRefusesHardLink(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("hard-link check is Linux-only")
	}
	root := mustEvalSymlinks(t, t.TempDir())
	if err := os.Chmod(root, 0o755); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(root, "server")
	if err := os.MkdirAll(filepath.Join(dir, "data"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	h := newHarness(t, dir)
	bin := h.layout.Binary()
	writeFile(t, bin, "binary", 0o775)
	if err := os.Chmod(bin, 0o775); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(bin, filepath.Join(dir, "data", "hardlink-alias")); err != nil {
		t.Fatal(err)
	}

	err := h.installer.ensureRootOwnedBinary(context.Background(), bin)
	var pe *messages.ProductError
	if !errors.As(err, &pe) || pe.Code() != messages.CheckInstallBinaryUntrusted {
		t.Fatalf("err = %v, want ProductError(%s)", err, messages.CheckInstallBinaryUntrusted)
	}
	if pe.Params()["reason"] != "hard_links" {
		t.Fatalf("params = %+v, want reason=hard_links", pe.Params())
	}
	assertHasLayoutCheck(t, h.installer.layoutChecks, CheckIDInstallBinaryOwnership, proto.CheckFail, messages.CheckInstallBinaryUntrusted)
}

func TestRootOwnedLayoutRefusalsAndHelperHardening(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("systemd root-owned layout is Linux-only")
	}
	t.Run("world-writable-dir-refused", func(t *testing.T) {
		root := mustEvalSymlinks(t, t.TempDir())
		if err := os.Chmod(root, 0o755); err != nil {
			t.Fatal(err)
		}
		dir := filepath.Join(root, "server")
		if err := os.MkdirAll(dir, 0o777); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(dir, 0o777); err != nil {
			t.Fatal(err)
		}
		h := newHarness(t, dir)
		err := h.installer.migrateLegacyInstallRoot(context.Background(), ModeSystemd, DefaultServiceUser)
		var pe *messages.ProductError
		if !errors.As(err, &pe) || pe.Code() != messages.CheckInstallDirUntrusted {
			t.Fatalf("err = %v, want ProductError(%s)", err, messages.CheckInstallDirUntrusted)
		}
		if h.run.ran("sudo chmod") || h.run.ran("sudo chown") {
			t.Fatalf("mutated world-writable directory: %v", h.run.executed())
		}
	})

	t.Run("missing-privilege-refused", func(t *testing.T) {
		root := mustEvalSymlinks(t, t.TempDir())
		if err := os.Chmod(root, 0o755); err != nil {
			t.Fatal(err)
		}
		dir := filepath.Join(root, "server")
		if err := os.MkdirAll(dir, 0o775); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(dir, os.ModeSetgid|0o775); err != nil {
			t.Fatal(err)
		}
		h := newHarness(t, dir)
		h.binaries[SudoProgram] = false
		h.deps.Euid = func() int { return 1000 }
		h.installer = New(h.layout, h.deps, h.io)
		err := h.installer.migrateLegacyInstallRoot(context.Background(), ModeSystemd, DefaultServiceUser)
		var pe *messages.ProductError
		if !errors.As(err, &pe) || pe.Code() != messages.CheckInstallLayoutNeedsPrivilege {
			t.Fatalf("err = %v, want ProductError(%s)", err, messages.CheckInstallLayoutNeedsPrivilege)
		}
		if _, ok := pe.Params()["binary"]; !ok {
			t.Fatalf("missing binary param: %+v", pe.Params())
		}
	})

	t.Run("helper-binary-hardened-on-new-inode", func(t *testing.T) {
		root := mustEvalSymlinks(t, t.TempDir())
		if err := os.Chmod(root, 0o755); err != nil {
			t.Fatal(err)
		}
		dir := filepath.Join(root, "server")
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		h := newHarness(t, dir)
		realPerm := permissionRunner{root}
		h.run.on = func(cmd Command) {
			switch cmd.Path {
			case "chown", "chmod", "find":
				if err := realPerm.Run(context.Background(), cmd); err != nil {
					t.Fatal(err)
				}
			}
		}
		writeFile(t, h.layout.Binary(), "server-bin", 0o755)
		helper := h.layout.helperPath()
		writeFile(t, helper, "dqlite-helper", 0o775)
		if err := os.Chmod(helper, 0o775); err != nil {
			t.Fatal(err)
		}
		oldHelper, err := os.Lstat(helper)
		if err != nil {
			t.Fatal(err)
		}
		if err := h.installer.ensureRootOwnedBinaries(context.Background()); err != nil {
			t.Fatalf("ensureRootOwnedBinaries: %v", err)
		}
		newHelper, err := os.Lstat(helper)
		if err != nil {
			t.Fatal(err)
		}
		if os.SameFile(oldHelper, newHelper) {
			t.Fatal("writable helper binary was not replaced on a new inode")
		}
		if newHelper.Mode().Perm() != 0o755 {
			t.Fatalf("helper mode = %04o, want 0755", newHelper.Mode().Perm())
		}
		if !h.run.ranInOrder("sudo chown -h 0:0 "+helper, "sudo chmod 0755 "+helper) {
			t.Fatalf("helper was not secured as root: %v", h.run.executed())
		}
	})
}

func assertHasLayoutCheck(t *testing.T, checks []LayoutCheckResult, id, status, code string) {
	t.Helper()
	for _, c := range checks {
		if c.ID == id && c.Status == status && c.Code == code {
			return
		}
	}
	t.Fatalf("layout checks %+v missing {ID:%s Status:%s Code:%s}", checks, id, status, code)
}

// Blocker 2 regression: --archive on a legacy service-owned <dir> probes the
// archive inside a private 0700 temp dir outside <dir> and never creates
// <dir>/.upgrade-staging until migrateLegacyInstallRoot locks <dir> to 0755.
func TestArchiveUpgradeOnLegacyDirProbesOutsideAndStagesAfterMigration(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("systemd root-owned layout is Linux-only")
	}
	t.Run("check-never-touches-legacy-dir", func(t *testing.T) {
		root := mustEvalSymlinks(t, t.TempDir())
		if err := os.Chmod(root, 0o755); err != nil {
			t.Fatal(err)
		}
		dir := filepath.Join(root, "server")
		h := newHarness(t, dir)
		h.layout.UnitDir = filepath.Join(root, "units")
		h.layout.LaunchdDir = filepath.Join(root, "launchd")
		h.installer = New(h.layout, h.deps, h.io)
		setupLegacyDedicatedInstall(t, h, "v1.0.0")
		archive := h.writeArchive("v2.0.0", []byte("archive-binary"))

		req := archiveReq(archive)
		req.Check = true
		report, err := h.installer.Upgrade(context.Background(), req)
		if err != nil {
			t.Fatalf("archive --check on legacy dir: %v", err)
		}
		if !report.Checked || report.To != "v2.0.0" {
			t.Fatalf("report = %+v", report)
		}
		if _, err := os.Lstat(h.layout.upgradeStagingDir()); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("archive --check created .upgrade-staging under legacy dir: %v", err)
		}
		if !h.run.ran("<archive-probe>/" + binaryName + ".new version") {
			t.Fatalf("archive probe did not run in private probe dir: %v", h.run.executed())
		}
		if h.run.ran(h.layout.Binary() + " version") {
			t.Fatalf("untrusted legacy binary was executed: %v", h.run.executed())
		}
	})

	t.Run("upgrade-migrates-before-staging", func(t *testing.T) {
		root := mustEvalSymlinks(t, t.TempDir())
		if err := os.Chmod(root, 0o755); err != nil {
			t.Fatal(err)
		}
		dir := filepath.Join(root, "server")
		h := newHarness(t, dir)
		h.layout.UnitDir = filepath.Join(root, "units")
		h.layout.LaunchdDir = filepath.Join(root, "launchd")
		h.installer = New(h.layout, h.deps, h.io)
		setupLegacyDedicatedInstall(t, h, "v1.0.0")
		archive := h.writeArchive("v2.0.0", []byte("archive-binary"))
		realPerm := permissionRunner{root}
		h.run.on = func(cmd Command) {
			switch cmd.Path {
			case "chown", "chmod", "find":
				if err := realPerm.Run(context.Background(), cmd); err != nil {
					t.Fatal(err)
				}
			}
		}

		// Calling upgradeStagingDirectory directly while <dir> is still 2775 must refuse.
		h.installer.stagePrivate = true
		if _, err := h.installer.upgradeStagingDirectory(); err == nil || !strings.Contains(err.Error(), "untrusted install directory") {
			t.Fatalf("upgradeStagingDirectory on legacy 2775 dir = %v, want refusal", err)
		}
		h.installer.stagePrivate = false

		report, err := h.installer.Upgrade(context.Background(), archiveReq(archive))
		if err != nil {
			t.Fatalf("archive upgrade on legacy dir: %v (stderr: %s)", err, h.errOut.String())
		}
		if report.To != "v2.0.0" || readFile(t, h.layout.Binary()) != "archive-binary" {
			t.Fatalf("report = %+v, binary = %q", report, readFile(t, h.layout.Binary()))
		}
		if !h.run.ranInOrder("<archive-probe>/"+binaryName+".new version",
			"sudo chown -h 0:0 "+h.layout.Dir,
			"sudo chmod 00755 "+h.layout.Dir,
			"sudo systemctl stop gpuworks",
			"sudo chown -h 0:0 "+filepath.Join(h.layout.upgradeStagingDir(), binaryName+".new"),
			"sudo chown -h 0:0 "+h.layout.Binary()) {
			t.Fatalf("archive upgrade order violated migration-before-staging: %v", h.run.executed())
		}
	})

	t.Run("tampered-staged-binary-refused-before-exec", func(t *testing.T) {
		root := mustEvalSymlinks(t, t.TempDir())
		if err := os.Chmod(root, 0o755); err != nil {
			t.Fatal(err)
		}
		dir := filepath.Join(root, "server")
		h := newHarness(t, dir)
		h.writeExistingInstall("v1.0.0")
		archive := h.writeArchive("v2.0.0", []byte("good-binary"))
		h.installer.stagePrivate = true
		staged, err := h.installer.stageUpgradeBinary(archive)
		if err != nil {
			t.Fatal(err)
		}
		defer h.installer.removeUpgradeStaging()
		// Tamper with staged binary after unpacking.
		writeFile(t, staged, "tampered-binary", 0o755)
		if err := h.installer.checkEdition(context.Background(), staged, "v2.0.0", false, false, false); err == nil {
			t.Fatal("checkEdition executed a tampered staged binary")
		}
		if _, err := h.installer.binaryBuild(context.Background(), staged); err == nil {
			t.Fatal("binaryBuild executed a tampered staged binary")
		}
		if h.run.ran(staged+" edition") || h.run.ran(staged+" version") {
			t.Fatalf("tampered staged binary was executed: %v", h.run.executed())
		}
	})
}

// Major 3 regression: when an upgrade of an installation with an untrusted
// legacy binary aborts before replacement (e.g. backup or stop fails), the
// untrusted old binary must NOT be blessed as root:root 0755.
func TestUpgradeAbortWithUntrustedBinaryDoesNotBlessOldBinary(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("systemd root-owned layout is Linux-only")
	}
	root := mustEvalSymlinks(t, t.TempDir())
	if err := os.Chmod(root, 0o755); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(root, "server")
	h := newHarness(t, dir)
	h.layout.UnitDir = filepath.Join(root, "units")
	h.layout.LaunchdDir = filepath.Join(root, "launchd")
	h.installer = New(h.layout, h.deps, h.io)
	setupLegacyDedicatedInstall(t, h, "v1.0.0")
	h.useSite("v2.0.0", []byte("new-trusted-binary"))
	realPerm := permissionRunner{root}
	h.run.on = func(cmd Command) {
		switch cmd.Path {
		case "chown", "chmod", "find":
			if err := realPerm.Run(context.Background(), cmd); err != nil {
				t.Fatal(err)
			}
		}
	}
	// Abort upgrade at systemctl stop, right after chownTree ran and before
	// backup/replacement.
	h.run.fail["sudo systemctl stop gpuworks"] = errors.New("stop failed")

	_, err := h.installer.Upgrade(context.Background(), h.upgradeReq())
	if err == nil || !strings.Contains(err.Error(), "stop failed") {
		t.Fatalf("err = %v, want stop failure", err)
	}
	if h.run.ran("sudo chown -h 0:0 "+h.layout.Binary()) || h.run.ran("sudo chmod 0755 "+h.layout.Binary()) {
		t.Fatalf("aborted upgrade blessed untrusted legacy binary as root-owned 0755: %v", h.run.executed())
	}
	binInfo, err := os.Lstat(h.layout.Binary())
	if err != nil {
		t.Fatal(err)
	}
	if binInfo.Mode().Perm() != 0o775 {
		t.Fatalf("aborted upgrade changed untrusted legacy binary mode to %04o, want 0775", binInfo.Mode().Perm())
	}
	// A subsequent trust check must still classify the old binary as untrusted.
	trusted, check := h.installer.checkInstalledBinaryTrust(ModeSystemd, DefaultServiceUser)
	if trusted || check.Code != messages.CheckInstallBinaryUntrusted {
		t.Fatalf("subsequent trust check = (%v, %+v), want untrusted", trusted, check)
	}
}
