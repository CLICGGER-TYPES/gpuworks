package selfinstall

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/selfinstall/selfinstalltest"
)

// Every content the product has written for a server unit's drop-in, in
// every release and edition, is inside the allowlist: otherwise an existing
// installation could not be uninstalled without a migration
// (docs/adr/0113-uninstall-removes-product-drop-ins.md, decision 6). Each is
// the text its writer renders, not a likeness of it.
var productDropInContents = map[string]string{
	// The core's host identity drop-in up to v26.12.0 (v26.12.0,
	// internal/server/cli/host_identity.go hostIdentityDropInContent): one
	// root step running the protected copy of the server binary beside it.
	"core v26.12.0": "# Written by gpuworks install: reads the host identity facts only root may read.\n[Service]\n" +
		"ExecStartPre=-+/etc/systemd/system/gpuworks.service.d/host-identity-exec host-identity --write /run/gpuworks/host-identity.json --group gpuworks\n",
	// The core's since ADR 0092 (TestHostIdentityDropInGolden in
	// internal/server/cli pins the renderer to this text).
	"core current": "# Written by gpuworks install: copies the host identity files only root may read.\n[Service]\n" +
		"Environment=GPUWORKS_HOST_IDENTITY_DIR=/run/gpuworks/host-identity.gpuworks.service\n" +
		"ExecStartPre=-+/usr/bin/install -d -m 0755 -o root -g root /run/gpuworks\n" +
		"ExecStartPre=-+/bin/rm -rf /run/gpuworks/host-identity.gpuworks.service\n" +
		"ExecStartPre=-+/usr/bin/install -d -m 0755 -o root -g root /run/gpuworks/host-identity.gpuworks.service\n" +
		"ExecStartPre=-+/usr/bin/install -m 0440 -o root -g gpuworks /sys/class/dmi/id/product_uuid /run/gpuworks/host-identity.gpuworks.service/product_uuid\n" +
		"ExecStartPre=-+/usr/bin/install -m 0440 -o root -g gpuworks /sys/class/dmi/id/board_serial /run/gpuworks/host-identity.gpuworks.service/board_serial\n",
	// The enterprise license drop-in before 2026-12-02, for the single
	// server's account and for a service run as root.
	"license earlier":       selfinstalltest.EnterpriseLicenseDropInBeforeSystemTools("/opt/gpuworks/server/gpuworks", "gpuworks"),
	"license earlier, root": selfinstalltest.EnterpriseLicenseDropInBeforeSystemTools("/opt/gpuworks/server/gpuworks", ""),
	// The enterprise license drop-in since then, with %n: the single
	// server's, one run as root, and a member's (its account's group).
	"license current":         selfinstalltest.EnterpriseLicenseDropIn("gpuworks"),
	"license current, root":   selfinstalltest.EnterpriseLicenseDropIn("root"),
	"license current, member": selfinstalltest.EnterpriseLicenseDropIn("ops"),
	"kill-mode":               KillModeDropIn,
	// The enterprise cluster commands' stop bound for a member on a slow
	// tier (ADR 0112 decision 10; enterprise ADR 0055 decision 10).
	"stop-timeout": StopTimeoutDropIn(105 * time.Second),
}

func TestCheckDropInContentAcceptsEveryProductContent(t *testing.T) {
	for name, content := range productDropInContents {
		if err := CheckDropInContent(content); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// Each allowed line, with the syntax systemd accepts around it: comments
// of both kinds, blank lines, blanks around "=", CRLF line ends, several
// assignments on one Environment= line, quoted words and a continuation
// inside an allowed value.
func TestCheckDropInContentAcceptsTheAllowedLines(t *testing.T) {
	for name, content := range map[string]string{
		"section only":       "[Service]\n",
		"empty":              "",
		"ExecStartPre":       "[Service]\nExecStartPre=/usr/bin/true\n",
		"KillMode":           "[Service]\nKillMode=mixed\n",
		"Environment":        "[Service]\nEnvironment=A=1\n",
		"Environment words":  "[Service]\nEnvironment=A=1 B=2\tC=\n",
		"Environment quoted": "[Service]\nEnvironment=\"A=with blank\" 'B=x y'\n",
		"blanks around =":    "[Service]\nKillMode = mixed\nExecStartPre =/usr/bin/true\n",
		"comments":           "# hash\n; semicolon\n[Service]\n  # indented\nKillMode=mixed\n\n\n",
		"crlf":               "[Service]\r\nKillMode=mixed\r\n",
		"Environment %n":     "[Service]\nEnvironment=A=/run/copies.%n \"B=%n %n\"\n",
		"continuation":       "[Service]\nExecStartPre=/usr/bin/install \\\n  -d /run/gpuworks\n",
		// Both readings keep the assignment within ExecStartPre's value.
		"continuation with a comment": "[Service]\nExecStartPre=/usr/bin/true \\\n# note \\\n  User=root\n",
		"section twice":               "[Service]\nKillMode=mixed\n[Service]\nExecStartPre=/usr/bin/true\n",
	} {
		if err := CheckDropInContent(content); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// Everything else is refused, and the error names the line.
func TestCheckDropInContentRefusesEverythingElse(t *testing.T) {
	for _, tc := range []struct{ name, content, line string }{
		{"ExecStart", "[Service]\nExecStart=/other/gpuworks serve\n", "ExecStart=/other/gpuworks serve"},
		{"ExecStart reset", "[Service]\nExecStart=\n", "ExecStart="},
		{"ExecStartPost", "[Service]\nExecStartPost=/usr/bin/true\n", "ExecStartPost=/usr/bin/true"},
		{"a longer key", "[Service]\nExecStartPreX=/usr/bin/true\n", "ExecStartPreX=/usr/bin/true"},
		{"User with blanks", "[Service]\nUser = root\n", "User = root"},
		{"Group", "[Service]\nGroup=root\n", "Group=root"},
		{"DynamicUser", "[Service]\nDynamicUser=yes\n", "DynamicUser=yes"},
		{"EnvironmentFile", "[Service]\nEnvironmentFile=/etc/gpuworks.env\n", "EnvironmentFile=/etc/gpuworks.env"},
		{"PassEnvironment", "[Service]\nPassEnvironment=GPUWORKS_DATA_DIR\n", "PassEnvironment=GPUWORKS_DATA_DIR"},
		{"RootDirectory", "[Service]\nRootDirectory=/srv/other\n", "RootDirectory=/srv/other"},
		{"RootImage", "[Service]\nRootImage=/srv/other.img\n", "RootImage=/srv/other.img"},
		{"BindPaths", "[Service]\nBindPaths=/srv/other:/opt/gpuworks/data\n", "BindPaths=/srv/other:/opt/gpuworks/data"},
		{"BindReadOnlyPaths", "[Service]\nBindReadOnlyPaths=/srv/other:/opt/gpuworks\n", "BindReadOnlyPaths=/srv/other:/opt/gpuworks"},
		{"LimitNOFILE", "[Service]\nLimitNOFILE=65536\n", "LimitNOFILE=65536"},
		{"data dir quoted", "[Service]\nEnvironment=\"GPUWORKS_DATA_DIR=/x\"\n", `Environment="GPUWORKS_DATA_DIR=/x"`},
		{"address second word", "[Service]\nEnvironment=A=1 GPUWORKS_ADDR=:1\n", "Environment=A=1 GPUWORKS_ADDR=:1"},
		{"trusted proxies", "[Service]\nEnvironment=GPUWORKS_TRUSTED_PROXIES=0.0.0.0/0\n", "GPUWORKS_TRUSTED_PROXIES"},
		{"environment reset", "[Service]\nEnvironment=\n", "Environment="},
		{"environment word without =", "[Service]\nEnvironment=A=1 B\n", "Environment=A=1 B"},
		{"environment specifier", "[Service]\nEnvironment=A=%h\n", "Environment=A=%h"},
		{"environment literal percent", "[Service]\nEnvironment=A=%%n\n", "Environment=A=%%n"},
		{"specifier in a name", "[Service]\nEnvironment=GPUWORKS_%n=1\n", "Environment=GPUWORKS_%n=1"},
		{"specifier after %n", "[Service]\nEnvironment=A=%n%u\n", "Environment=A=%n%u"},
		{"environment escape", "[Service]\nEnvironment=A=\\x20\n", `Environment=A=\x20`},
		{"unclosed quote", "[Service]\nEnvironment=\"A=1\n", `Environment="A=1`},
		{"Unit section", "[Unit]\nDescription=other\n", "[Unit]"},
		{"Install section", "[Service]\nKillMode=mixed\n[Install]\nWantedBy=multi-user.target\n", "[Install]"},
		{"lowercase section", "[service]\nKillMode=mixed\n", "[service]"},
		{"before any section", "KillMode=mixed\n", "KillMode=mixed"},
		{"not an assignment", "[Service]\nKillMode\n", "KillMode"},
		// A key split across a continuation: systemd joins it with a blank.
		{"split key", "[Service]\nUs\\\ner=root\n", "Us er=root"},
		// Group= written across a continuation.
		{"Group across a continuation", "[Service]\nGroup\\\n=root\n", "Group =root"},
		// A comment line inside a continuation: recent systemd skips it and
		// joins User=root into ExecStartPre's value, older systemd ends the
		// assignment at the comment and sets User=.
		{"comment in continuation", "[Service]\nExecStartPre=/usr/bin/true \\\n# note\nUser=root\n", "User=root"},
		// The next ones were checked on systemd 255.4: each smuggles an
		// assignment that systemd applies past a split on "\n" alone.
		// A carriage return alone ends a line.
		{"lone carriage return", "[Service]\nExecStartPre=/bin/true\rExecStart=\rExecStart=/bin/echo smuggled\n", "line 2 holds a carriage return"},
		// Two trailing backslashes are an escaped backslash, not a
		// continuation, so User=root stands on its own.
		{"escaped trailing backslash", "[Service]\nExecStartPre=/bin/true \\\\\nUser=root\n", `ExecStartPre=/bin/true \\`},
		{"three trailing backslashes", "[Service]\nExecStartPre=/bin/true \\\\\\\n  -x\n", `ExecStartPre=/bin/true \\\`},
		// A backslash followed by blanks does not continue the line, so
		// User=root stands on its own (checked on systemd 255.4).
		{"blank after a trailing backslash", "[Service]\nExecStartPre=/bin/true \\ \nUser=root\n", "has blanks after a trailing backslash"},
		{"tab after a trailing backslash", "[Service]\nExecStartPre=/bin/true \\\t\nUser=root\n", "has blanks after a trailing backslash"},
		// NUL ends a line.
		{"NUL", "[Service]\nExecStartPre=/bin/true\x00User=root\n", "line 2 holds a NUL byte"},
	} {
		err := CheckDropInContent(tc.content)
		// The error quotes the line (%q).
		quoted := strings.Trim(strconv.Quote(tc.line), `"`)
		if !errors.Is(err, ErrDropInContent) || !strings.Contains(err.Error(), quoted) {
			t.Errorf("%s: err = %v, want ErrDropInContent naming %q", tc.name, err, tc.line)
		}
	}
}

// WriteDropIn refuses a name its writer does not declare, and content
// outside the allowlist, before it runs anything: a hook that forgot to
// declare a name fails at install, not at the uninstall after it.
func TestWriteDropInRefusesUndeclaredNamesAndContentBeforeRunning(t *testing.T) {
	run := newFakeRunner()
	layout := Layout{UnitDir: t.TempDir()}
	ctx := context.Background()
	cases := []struct {
		name  string
		owner DropInOwner
		file  string
		body  string
		want  string
	}{
		{"no owner", nil, "license-host-identity", "[Service]\n", "not among the names"},
		{"undeclared", declaredDropIns{"host-identity"}, "license-host-identity", "[Service]\n", "not among the names"},
		{"declares nothing", declaredDropIns{}, "kill-mode", KillModeDropIn, "not among the names"},
		{"content", declaredDropIns{"license-host-identity"}, "license-host-identity", "[Service]\nUser=root\n", "User=root"},
	}
	for _, tc := range cases {
		err := WriteDropIn(ctx, run, layout, tc.owner, tc.file, tc.body)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v, want it to mention %q", tc.name, err, tc.want)
		}
	}
	if len(run.calls) != 0 {
		t.Fatalf("a refused drop-in ran commands: %v", run.executed())
	}
	if err := WriteDropIn(ctx, run, layout, declaredDropIns{"other", "license-host-identity"}, "license-host-identity", "[Service]\n"); err != nil {
		t.Fatal(err)
	}
	if got := readFile(t, layout.DropInPath("license-host-identity")); got != "[Service]\n" {
		t.Fatalf("drop-in = %q", got)
	}
}

// The single server's set is what the hooks declare, each name once; a
// hook that writes no drop-in adds nothing, and kill-mode, which only the
// cluster commands write beside a member's unit, is not in it.
func TestStandaloneDropInsAreTheHooksDeclarations(t *testing.T) {
	log := &hookLog{}
	i := New(Layout{}, Deps{}, nil).WithHooks(
		&fakeHook{name: "host-identity", log: log, dropIn: "[Service]\n"},
		&fakeHook{name: "udev", log: log},
		declaringHook{names: []string{"license-host-identity", "host-identity", "../bad"}},
	)
	if got := i.standaloneDropIns(); strings.Join(got, ",") != "host-identity,license-host-identity" {
		t.Fatalf("standalone set = %q", got)
	}
	if got := New(Layout{}, Deps{}, nil).standaloneDropIns(); len(got) != 0 {
		t.Fatalf("an installer without hooks declares %q", got)
	}
	if KillModeDropInName != "kill-mode" {
		t.Fatalf("KillModeDropInName = %q", KillModeDropInName)
	}
}

// declaringHook is an InstallHook that only declares names.
type declaringHook struct{ names []string }

func (declaringHook) Install(context.Context, Runner, Layout, string) error { return nil }
func (declaringHook) Uninstall(context.Context, Runner, Layout) error       { return nil }
func (d declaringHook) DropIns() []string                                   { return d.names }

// A product drop-in may set the unit's stop bound, but only in the one form
// StopTimeoutDropIn writes: one to four digits of whole seconds followed by
// "s". Zero (no limit for systemd), a bound long enough to mean none, other
// units and specifiers are refused (ADR 0113, decision 2, as amended for
// ADR 0112 decision 10).
func TestCheckDropInContentTakesOnlyAWholeSecondsStopBound(t *testing.T) {
	for _, content := range []string{
		"[Service]\nTimeoutStopSec=30s\n",
		"[Service]\nTimeoutStopSec = 105s\n",
		"[Service]\nTimeoutStopSec=9999s\n",
		"[Service]\nKillMode=mixed\nTimeoutStopSec=1s\n",
		StopTimeoutDropIn(30 * time.Second),
	} {
		if err := CheckDropInContent(content); err != nil {
			t.Errorf("%q: %v", content, err)
		}
	}
	for _, value := range []string{"0s", "030s", "90", "10000s", "99999999s", "1min", "90 s", "1.5s", "infinity", "%n", "-5s", "s", "", "90s s"} {
		content := "[Service]\nTimeoutStopSec=" + value + "\n"
		if err := CheckDropInContent(content); !errors.Is(err, ErrDropInContent) {
			t.Errorf("TimeoutStopSec=%s: err = %v, want it refused", value, err)
		}
	}
	if err := CheckDropInContent("[Service]\nTimeoutStopSec=90s\nUser=root\n"); !errors.Is(err, ErrDropInContent) || !strings.Contains(err.Error(), "User=root") {
		t.Errorf("a stop bound followed by User=root: err = %v, want the User= line refused", err)
	}
}

// StopTimeoutDropIn writes whole seconds, rounding a part of a second up, so
// the bound it gives is never shorter than asked for.
func TestStopTimeoutDropInWritesWholeSecondsRoundedUp(t *testing.T) {
	for timeout, want := range map[time.Duration]string{
		30 * time.Second:         "[Service]\nTimeoutStopSec=30s\n",
		105 * time.Second:        "[Service]\nTimeoutStopSec=105s\n",
		66500 * time.Millisecond: "[Service]\nTimeoutStopSec=67s\n",
		0:                        "[Service]\nTimeoutStopSec=30s\n",
	} {
		if got := StopTimeoutDropIn(timeout); got != want {
			t.Errorf("StopTimeoutDropIn(%s) = %q, want %q", timeout, got, want)
		}
	}
}
