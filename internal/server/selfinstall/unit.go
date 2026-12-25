package selfinstall

import (
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"gpuworks.ai/gpuworks/internal/launchd"
)

// UnitConfig is everything the rendered systemd unit needs. Every setting of
// the server itself lives in server.yaml; the unit only says where it is.
type UnitConfig struct {
	Binary       string
	ConfigPath   string
	DataDir      string // for RequiresMountsFor
	ServiceUser  string
	ServiceGroup string
	// SupplementaryGroups are extra groups the service runs with, which
	// install hooks ask for (ServiceGroups); systemd only.
	SupplementaryGroups []string
	StderrLog           string // launchd's StandardErrorPath; systemd has the journal
	// StopTimeout is the unit's TimeoutStopSec, in whole seconds rounded up;
	// zero is defaultStopTimeout. A cluster member on a tier slower than
	// slow-storage is given a longer one (app.MemberStopTimeout, ADR 0112
	// decision 10). systemd only: launchd's ExitTimeOut does not change.
	StopTimeout time.Duration
}

// defaultStopTimeout is the unit's TimeoutStopSec when UnitConfig gives none.
const defaultStopTimeout = 30 * time.Second

// StopTimeoutDropIn is a drop-in that gives a cluster member's unit the stop
// bound timeout, in whole seconds rounded up, for a unit rendered with
// another (zero is defaultStopTimeout). The cluster commands write it beside
// a member's unit when they install, upgrade or retime the member, since an
// upgrade does not rewrite the unit; its one line is the only form of
// TimeoutStopSec= a product drop-in may hold
// (docs/adr/0113-uninstall-removes-product-drop-ins.md, decision 2).
func StopTimeoutDropIn(timeout time.Duration) string {
	return "[Service]\nTimeoutStopSec=" + strconv.FormatInt(stopTimeoutSeconds(timeout), 10) + "s\n"
}

// stopTimeoutSeconds is timeout in whole seconds rounded up, so a bound is
// never shorter than asked for; zero is defaultStopTimeout.
func stopTimeoutSeconds(timeout time.Duration) int64 {
	if timeout <= 0 {
		timeout = defaultStopTimeout
	}
	return int64((timeout + time.Second - 1) / time.Second)
}

// KillModeDropIn is a drop-in that gives the server's unit KillMode=mixed,
// the line RenderUnit writes, for a unit rendered before it did. The cluster
// upgrade writes it into every member's unit before stopping the member, since
// that upgrade does not rewrite the unit itself.
const KillModeDropIn = "[Service]\n" + killModeLine

// KillModeDropInName is the name (without ".conf") of the drop-in carrying
// KillModeDropIn beside a cluster member's unit. It belongs to the member
// set of product drop-ins the cluster commands declare, never to the
// single server's (docs/adr/0113-uninstall-removes-product-drop-ins.md).
const KillModeDropInName = "kill-mode"

// killModeLine is the unit's KillMode, the same in RenderUnit and in
// KillModeDropIn.
const killModeLine = "KillMode=mixed\n"

// RenderUnit produces the systemd unit for an installed control plane.
//
// Notes on the settings that are deliberate rather than copied from the agent
// unit:
//
//   - No setting and no password appears here: the server reads server.yaml,
//     and the unit file is world-readable, so the bootstrap password travels
//     through <data>/initial-credentials instead.
//   - KillMode=mixed: systemctl stop sends SIGTERM to the server alone, which
//     stops its children in its own order (requests drained, plugins stopped,
//     a member withdrawn, its database helper last); once the server has
//     exited, or TimeoutStopSec runs out, systemd sends SIGKILL to whatever is
//     left in the unit's cgroup, the delegated subtree included. So no child
//     outlives the server, as under the default control-group, but none is
//     signalled before the server has stopped it: under control-group the
//     helper received SIGTERM together with the server and quit first, and the
//     server then exited 1 without its graceful close. A long-lived child the
//     server starts is either stopped on the server's close path or survives
//     SIGKILL. The agent's unit differs again (KillMode=process): it must not
//     kill the inference containers it started.
//   - RestartPreventExitStatus=3 stops systemd from looping Restart=always
//     when the server exits with status 3 for an unrecoverable condition that
//     needs operator intervention rather than blind restarts.
//   - TimeoutStopSec gives graceful shutdown room to finish in-flight model and
//     image syncs before systemd escalates to SIGKILL: 30 seconds, longer for
//     a cluster member on a tier slower than slow-storage (StopTimeout).
//   - Delegate=yes hands the unit's cgroup to the server, which moves itself
//     into a leaf of it and gives each plugin a cgroup with memory, CPU and
//     process limits.
//   - LimitCORE=0 sets RLIMIT_CORE to zero for the service and its children
//     (including the gpuworks-dqlite database helper), so a crash does not
//     write in-memory credentials or the replicated database to a file core
//     dump. Operators troubleshooting a crash can override it in a systemd
//     drop-in together with GPUWORKS_DQLITE_ALLOW_CORE=1.
//
// The command-line install writes this unit, and every command-line upgrade
// under systemd writes it again before it stops the service, with the
// RenderUnit of the binary that runs the upgrade (reapplyInstallHooks: the
// server's own build always has an install hook). So the first upgrade onto a
// release that changed a line here, run by the old binary, still stops the
// service under the old unit; the next command-line upgrade or install writes
// the new one. A console upgrade does not rewrite the unit: an installation
// upgraded only that way keeps the unit it had, and without Delegate=yes its
// plugins share the server's cgroup, with the RSS watchdog bounding their
// memory.
func RenderUnit(cfg UnitConfig) string {
	var b strings.Builder
	b.WriteString("[Unit]\n")
	b.WriteString("Description=gpuworks control plane\n")
	b.WriteString("Documentation=https://flitai.io/docs/gpuworks\n")
	b.WriteString("After=network-online.target\n")
	fmt.Fprintf(&b, "RequiresMountsFor=%s\n", systemdQuote(cfg.DataDir))
	b.WriteString("\n[Service]\n")
	b.WriteString("Type=simple\n")
	if user := strings.TrimSpace(cfg.ServiceUser); user != "" {
		fmt.Fprintf(&b, "User=%s\n", user)
	}
	if group := strings.TrimSpace(cfg.ServiceGroup); group != "" {
		fmt.Fprintf(&b, "Group=%s\n", group)
	}
	if len(cfg.SupplementaryGroups) > 0 {
		fmt.Fprintf(&b, "SupplementaryGroups=%s\n", systemdArgs(cfg.SupplementaryGroups))
	}
	fmt.Fprintf(&b, "ExecStart=%s\n", systemdArgs(append([]string{cfg.Binary}, serveArgs(cfg)...)))
	fmt.Fprintf(&b, "ExecStartPre=/usr/bin/test -x %s\n", systemdQuote(cfg.Binary))
	b.WriteString("Restart=always\n")
	b.WriteString("RestartSec=3\n")
	b.WriteString("RestartPreventExitStatus=3\n")
	fmt.Fprintf(&b, "TimeoutStopSec=%d\n", stopTimeoutSeconds(cfg.StopTimeout))
	b.WriteString(killModeLine)
	b.WriteString("Delegate=yes\n")
	b.WriteString("LimitCORE=0\n")
	b.WriteString("\n[Install]\n")
	b.WriteString("WantedBy=multi-user.target\n")
	return b.String()
}

// LaunchdEnv marks a server launchd runs. Its plist is KeepAlive, so the
// server may restart by exiting, as under systemd (INVOCATION_ID).
const LaunchdEnv = "GPUWORKS_LAUNCHD"

// RenderPlist produces the launch daemon plist for an installed control plane
// on macOS: the unit's counterpart, with the same command line. It runs as
// the account that installed it (UserName), from boot, and launchd starts it
// again 3 s after it exits (KeepAlive, ThrottleInterval) like Restart=always
// with RestartSec=3. Its children stop with it, and ExitTimeOut gives graceful
// shutdown the unit's 30 s. The plist holds no secret: it is world-readable.
func RenderPlist(cfg UnitConfig) string {
	return string(launchd.Spec{
		Label:       launchd.ServerLabel,
		User:        strings.TrimSpace(cfg.ServiceUser),
		Args:        append([]string{cfg.Binary}, serveArgs(cfg)...),
		Env:         map[string]string{LaunchdEnv: "1"},
		WorkingDir:  filepath.Dir(cfg.Binary),
		StderrPath:  cfg.StderrLog,
		ExitTimeout: 30,
	}.Plist())
}

// systemdQuote renders one argument or assignment value. systemd splits on
// whitespace unless a value is quoted, expands %-specifiers, and treats the
// first "=" of an Environment line as the separator, so all three need care.
func systemdQuote(value string) string {
	if value == "" {
		return `""`
	}
	if !strings.ContainsAny(value, " \t\"'\\%") {
		return value
	}
	var b strings.Builder
	b.WriteByte('"')
	for _, r := range value {
		switch r {
		case '"', '\\':
			b.WriteByte('\\')
			b.WriteRune(r)
		case '%':
			// "%%" is a literal percent sign in a unit file.
			b.WriteString("%%")
		default:
			b.WriteRune(r)
		}
	}
	b.WriteByte('"')
	return b.String()
}

// SystemdCommandLine is args as an Exec*= line of a unit or drop-in, each
// argument quoted the way the server's own ExecStart is.
func SystemdCommandLine(args []string) string { return systemdArgs(args) }

func systemdArgs(args []string) string {
	quoted := make([]string, 0, len(args))
	for _, arg := range args {
		quoted = append(quoted, systemdQuote(arg))
	}
	return strings.Join(quoted, " ")
}

// serveArgs is the command line of the server in every service mode: only
// the configuration file, so there is one place to read what it runs with.
func serveArgs(cfg UnitConfig) []string {
	return []string{"serve", "--config", cfg.ConfigPath}
}

// supervisedServeArgs is the nohup mode's command line: the supervisor in
// front of serveArgs, which starts the server again after it exits as the
// unit's Restart=always does.
func supervisedServeArgs(cfg UnitConfig) []string {
	return []string{"serve", "--" + SuperviseFlag, "--config", cfg.ConfigPath}
}
