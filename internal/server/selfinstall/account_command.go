package selfinstall

import (
	"context"
	"io"
	"os/exec"
	"strconv"
)

// ServiceAccount is the user and group the service runs as: what a
// stopped-service step's work runs as, so that the files it creates belong to
// the service from the start.
type ServiceAccount struct {
	Name string
	UID  uint32
	GID  uint32
}

// accountPath is the PATH a command run as an account sees.
const accountPath = "/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"

// accountEnv is the whole environment of a command run as an account. It is
// fixed, so a command run by root directly and one run through sudo see the
// same environment, and nothing of the caller's (a GPUWORKS_DQLITE_BIN, a
// secret) reaches it.
func accountEnv() []string {
	return []string{"PATH=" + accountPath, "HOME=/", "LANG=C"}
}

// sudoAccountArgs are sudo's arguments for running path as account. -n:
// never ask for a password; the command runs outside the terminal's
// foreground process group, where a prompt would stop it for good. No -g:
// sudo then gives the account its primary group (and, by initgroups, its
// supplementary ones), which every sudoers rule allowing the account allows;
// a -g other than the primary group is refused by the usual (ALL) ALL rule.
// The files the command creates are owner-only, and install hands the tree
// to the service group afterwards. env -i drops the variables sudo adds.
func sudoAccountArgs(account ServiceAccount, path string, args []string) []string {
	out := []string{"-n", "-u", "#" + strconv.FormatUint(uint64(account.UID), 10), "--", "env", "-i"}
	out = append(out, accountEnv()...)
	out = append(out, path)
	return append(out, args...)
}

// accountCmd is the process that runs cmd as cmd.As for a caller whose
// effective uid is euid: as is when that already is the account, with the
// process credentials (no supplementary groups) when it is root, and
// otherwise through `sudo -n`, which fails instead of asking for a password
// (the command is out of the terminal's reach, see below). Cancelling it
// sends SIGTERM (terminateOnCancel).
//
// Unless group is false it runs in a process group of its own
// (ownProcessGroup): the work such a command does on the data outlives a
// Ctrl-C and a closed terminal, and an operator stops it by sending SIGTERM
// to that group. `service-stopped-steps apply` passes false for the
// commands of its steps, which then stay in apply's own group: one group
// to signal (docs/adr/0093 amendment R2).
func accountCmd(ctx context.Context, euid int, cmd Command, group bool) *exec.Cmd {
	as := *cmd.As
	var c *exec.Cmd
	switch {
	case euid == int(as.UID):
		c = exec.CommandContext(ctx, cmd.Path, cmd.Args...)
	case euid == 0:
		c = exec.CommandContext(ctx, cmd.Path, cmd.Args...)
		setCredential(c, as)
	default:
		c = exec.CommandContext(ctx, "sudo", sudoAccountArgs(as, cmd.Path, cmd.Args)...)
	}
	c.Dir = cmd.Dir
	c.Env = accountEnv()
	if group {
		ownProcessGroup(c)
	}
	terminateOnCancel(c)
	return c
}

// execAs runs cmd as cmd.As (see accountCmd).
func (r ExecRunner) execAs(ctx context.Context, cmd Command, stdout, stderr io.Writer) error {
	c := accountCmd(ctx, r.euid(), cmd, !r.KeepProcessGroup)
	c.Stdin = cmd.Stdin
	c.Stdout = stdout
	c.Stderr = stderr
	return c.Run()
}
