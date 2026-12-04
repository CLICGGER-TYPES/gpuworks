//go:build unix

package selfinstall

import (
	"context"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// A command run as an account sees only the fixed environment and starts in
// the directory it names, whatever the caller's environment holds.
func TestExecRunnerRunsAnAccountCommandWithTheFixedEnvironment(t *testing.T) {
	t.Setenv("GPUWORKS_DQLITE_BIN", "/elsewhere/gpuworks-dqlite")
	t.Setenv("GPUWORKS_MASTER_SECRET", "caller-secret")
	dir := t.TempDir()
	self := ServiceAccount{Name: "self", UID: uint32(os.Geteuid()), GID: uint32(os.Getegid())}

	out, err := ExecRunner{}.Output(context.Background(), Command{
		Path: "/bin/sh", Args: []string{"-c", "pwd; env"}, Dir: dir, As: &self,
	})
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(out, "\n")
	if got, _ := filepath.EvalSymlinks(lines[0]); got != mustEvalSymlinks(t, dir) {
		t.Fatalf("working directory = %q, want %q", lines[0], dir)
	}
	var env []string
	for _, line := range lines[1:] {
		// The shell adds its own bookkeeping variables.
		if name, _, _ := strings.Cut(line, "="); name == "PWD" || name == "SHLVL" || name == "_" || name == "OLDPWD" {
			continue
		}
		env = append(env, line)
	}
	slices.Sort(env)
	want := []string{"HOME=/", "LANG=C", "PATH=" + accountPath}
	if !slices.Equal(env, want) {
		t.Fatalf("environment = %q, want %q", env, want)
	}
}

// Not root and not the account: the command goes through sudo, naming the
// account by number so no name lookup can pick another user.
func TestExecRunnerRunsAnotherAccountThroughSudo(t *testing.T) {
	bin := t.TempDir()
	record := filepath.Join(t.TempDir(), "sudo-args")
	script := "#!/bin/sh\nprintf '%s\\n' \"$@\" > " + record + "\n"
	if err := os.WriteFile(filepath.Join(bin, "sudo"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	other := ServiceAccount{Name: "gpuworks", UID: 4242, GID: 4343}

	err := ExecRunner{Euid: func() int { return 1000 }}.Run(context.Background(), Command{
		Path: "/opt/gpuworks/server/gpuworks", Args: []string{"convert-sqlite", "--data-dir", "/opt/gpuworks/server/data"},
		Dir: t.TempDir(), As: &other,
	})
	if err != nil {
		t.Fatal(err)
	}
	got := strings.Fields(readFile(t, record))
	want := []string{"-n", "-u", "#4242", "--", "env", "-i", "PATH=" + accountPath, "HOME=/", "LANG=C",
		"/opt/gpuworks/server/gpuworks", "convert-sqlite", "--data-dir", "/opt/gpuworks/server/data"}
	if !slices.Equal(got, want) {
		t.Fatalf("sudo args = %q, want %q", got, want)
	}
}

// The account is resolved from the unit's user and group: the uid of the
// service user, the gid of the service group the unit runs with.
func TestServiceAccountIsTheUnitsUserAndGroup(t *testing.T) {
	h := newHarness(t, t.TempDir())
	account, err := h.installer.serviceAccount(h.installer.unitConfig(DefaultServiceUser, ModeSystemd))
	if err != nil {
		t.Fatal(err)
	}
	if account.Name != DefaultServiceUser || strconv.Itoa(int(account.UID)) != strconv.Itoa(os.Getuid()) || int(account.GID) != os.Getegid() {
		t.Fatalf("account = %+v", account)
	}
	detached, err := h.installer.serviceAccount(h.installer.unitConfig("", ModeNohup))
	if err != nil {
		t.Fatal(err)
	}
	if detached.UID != 1000 {
		t.Fatalf("a detached service runs as whoever runs install (euid 1000): %+v", detached)
	}
}

// The command for each identity: root sets the credentials with no
// supplementary groups; the account itself runs as is; anyone else goes
// through sudo -n with env -i and no -g (sudo gives the account its primary
// group; install hands the files to the service group afterwards).
func TestAccountCommandForEachIdentity(t *testing.T) {
	as := ServiceAccount{Name: "gpuworks", UID: 990, GID: 991}
	cmd := Command{Path: "/opt/gpuworks/server/gpuworks", Args: []string{"convert-sqlite"}, Dir: "/data", As: &as}

	root := accountCmd(context.Background(), 0, cmd, true)
	cred := root.SysProcAttr.Credential
	if root.Path != cmd.Path || cred == nil || cred.Uid != 990 || cred.Gid != 991 || cred.Groups == nil || len(cred.Groups) != 0 {
		t.Fatalf("root: %v %+v", root.Args, cred)
	}
	self := accountCmd(context.Background(), 990, cmd, true)
	if self.Path != cmd.Path || self.SysProcAttr.Credential != nil {
		t.Fatalf("self: %v %+v", self.Args, self.SysProcAttr)
	}
	other := accountCmd(context.Background(), 1000, cmd, true)
	want := []string{"sudo", "-n", "-u", "#990", "--", "env", "-i", "PATH=" + accountPath, "HOME=/", "LANG=C", cmd.Path, "convert-sqlite"}
	if !slices.Equal(other.Args, want) || other.SysProcAttr.Credential != nil {
		t.Fatalf("other: %q, want %q", other.Args, want)
	}
	// Every branch runs in a process group of its own, out of the
	// terminal's reach, and is cancelled with SIGTERM, not SIGKILL
	// (docs/adr/0093 amendment R2).
	for _, c := range []*exec.Cmd{root, self, other} {
		if c.Dir != "/data" || !slices.Equal(c.Env, accountEnv()) {
			t.Fatalf("dir %q env %q", c.Dir, c.Env)
		}
		if !c.SysProcAttr.Setpgid || c.Cancel == nil {
			t.Fatalf("%v: process group %v, cancel %v", c.Args, c.SysProcAttr.Setpgid, c.Cancel != nil)
		}
	}
	// Inside `service-stopped-steps apply` the steps' commands stay in
	// apply's group, the one an operator signals; still cancelled with
	// SIGTERM.
	kept := accountCmd(context.Background(), 990, cmd, false)
	if (kept.SysProcAttr != nil && kept.SysProcAttr.Setpgid) || kept.Cancel == nil {
		t.Fatalf("kept: %+v, cancel %v", kept.SysProcAttr, kept.Cancel != nil)
	}
}

// The owner-only pass, run for real: the native database and an operation
// directory end owner-only without setgid, and a link inside does not take
// chmod outside.
func TestKeepNativeDatabasePrivateSetsTheBits(t *testing.T) {
	dir := t.TempDir()
	layout := NewLayout(dir, "", "")
	native := filepath.Join(layout.DataDir, "gpuworks.db.dqlite")
	operation := filepath.Join(layout.DataDir, ".gpuworks-sqlite-import-1")
	outside := filepath.Join(t.TempDir(), "outside")
	writeFile(t, outside, "x", 0o664)
	// The umask may have narrowed the mode; set it so a chmod through the
	// link would show.
	if err := os.Chmod(outside, 0o664); err != nil {
		t.Fatal(err)
	}
	for _, d := range []string{native, operation} {
		if err := os.MkdirAll(d, 0o770); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(d, 0o2770); err != nil {
			t.Fatal(err)
		}
		writeFile(t, filepath.Join(d, "file"), "y", 0o660)
		if err := os.Symlink(outside, filepath.Join(d, "link")); err != nil {
			t.Fatal(err)
		}
	}
	inst := New(layout, Deps{Run: ExecRunner{Euid: func() int { return 0 }}}, &IO{Out: io.Discard, Err: io.Discard})
	if err := inst.keepNativeDatabasePrivate(context.Background()); err != nil {
		t.Fatal(err)
	}
	for _, d := range []string{native, operation} {
		if info, _ := os.Stat(d); info.Mode()&os.ModePerm != 0o700 || info.Mode()&os.ModeSetgid != 0 {
			t.Fatalf("%s mode %v", d, info.Mode())
		}
		if info, _ := os.Stat(filepath.Join(d, "file")); info.Mode().Perm() != 0o600 {
			t.Fatalf("%s/file mode %v", d, info.Mode())
		}
	}
	if info, _ := os.Stat(outside); info.Mode().Perm() != 0o664 {
		t.Fatalf("chmod followed a link: outside is %v", info.Mode())
	}
}

// A detached service runs as whoever runs install: its group comes from the
// injected effective gid, not the process's.
func TestServiceAccountOfADetachedServiceUsesTheInjectedGid(t *testing.T) {
	h := newHarness(t, t.TempDir())
	h.installer.deps.Egid = func() int { return 4321 }
	got, err := h.installer.serviceAccount(h.installer.unitConfig("", ModeNohup))
	if err != nil || got.UID != 1000 || got.GID != 4321 {
		t.Fatalf("account = %+v, %v", got, err)
	}
}
