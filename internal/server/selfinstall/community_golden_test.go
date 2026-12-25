package selfinstall

import (
	"bytes"
	"context"
	"flag"
	"fmt"
	"os"
	"os/user"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// updateGolden rewrites the recorded community output under
// testdata/community/ instead of comparing with it.
var updateGolden = flag.Bool("update-golden", false, "rewrite testdata/community/*.golden")

// The command-line upgrade and the console staging of a build that registers
// no stopped-service step and no error-code mapping (the community build)
// must stay byte for byte what they were before the edition seam of
// docs/adr/0093 (amendment R7): the same commands against the staged binary,
// no helper taken out of the archive, no pending-install record, and the same
// output, install history and snapshot members. The golden files were
// recorded from the code before that seam existed.
//
//	go test ./internal/server/selfinstall/ -run TestCommunityUpgradeMatchesTheRecording [-update-golden]
func TestCommunityUpgradeMatchesTheRecording(t *testing.T) {
	cases := map[string]func(t *testing.T, h *harness) string{
		// A community archive, the ordinary case.
		"archive-community": func(t *testing.T, h *harness) string {
			archive := h.writeArchive("v2.0.0", []byte("new binary"))
			return h.recordUpgrade(t, archiveReq(archive))
		},
		// An enterprise archive carries the database helper beside the
		// binary; the community upgrade takes out the binary only.
		"archive-enterprise-allowed": func(t *testing.T, h *harness) string {
			archive := h.writeArchiveWith("v2.0.0", map[string]string{binaryName: "enterprise binary", "gpuworks-dqlite": "helper"})
			h.stagedEdition("enterprise")
			req := archiveReq(archive)
			req.AllowEditionChange = true
			return h.recordUpgrade(t, req)
		},
		"archive-enterprise-refused": func(t *testing.T, h *harness) string {
			archive := h.writeArchiveWith("v2.0.0", map[string]string{binaryName: "enterprise binary", "gpuworks-dqlite": "helper"})
			h.stagedEdition("enterprise")
			return h.recordUpgrade(t, archiveReq(archive))
		},
		// A community installation never has a replicated database, but one
		// placed beside it by hand meets no protocol gate.
		"archive-over-a-replica-protocol-1": func(t *testing.T, h *harness) string {
			h.replicaOnly()
			archive := h.writeArchive("v2.0.0", []byte("new binary"))
			h.run.output[h.installer.stagedBinary()+" "+ConsoleUpgradeProtocolCommand] = "1\n"
			return h.recordUpgrade(t, archiveReq(archive))
		},
		// A release that does not come up is rolled back from the snapshot,
		// and the history records why.
		"archive-rollback": func(t *testing.T, h *harness) string {
			archive := h.writeArchive("v2.0.0", []byte("new binary"))
			h.healthErr = fmt.Errorf("connection refused")
			return h.recordUpgrade(t, archiveReq(archive))
		},
		// A build that installs the database helper through a hook (as the
		// enterprise build does) and whose release does not come up: the
		// recording shows when the hook ran, what the snapshot holds and
		// what the rollback put back, helper included.
		"archive-rollback-with-a-helper-hook": func(t *testing.T, h *harness) string {
			writeFile(t, filepath.Join(h.layout.Dir, "gpuworks-dqlite"), "old helper", 0o755)
			h.run.on = func(cmd Command) {
				if cmd.Path == "install-helper" {
					writeFile(t, cmd.Args[1], cmd.Args[0], 0o755)
				}
			}
			h.installer.WithHooks(goldenHelperHook{})
			archive := h.writeArchive("v2.0.0", []byte("new binary"))
			h.healthErr = fmt.Errorf("connection refused")
			out := h.recordUpgrade(t, archiveReq(archive))
			return out + "helper after: " + readFile(t, filepath.Join(h.layout.Dir, "gpuworks-dqlite")) + "\n"
		},
		// install over an installation: a repair that keeps its data.
		"install-over-an-installation": func(t *testing.T, h *harness) string {
			h.installSelf("new binary")
			req := h.quiet()
			req.Addr, req.AddrSet = "", false
			report, err := h.installer.Install(context.Background(), req)
			return h.recording(t, fmt.Sprintf("report: %+v\nerror: %v\n", report, err))
		},
		// A console upgrade whose release never comes up: three starts, then
		// the fourth restores the snapshot.
		"console-guard-rollback": func(t *testing.T, h *harness) string {
			h.prepareInServiceDatabase()
			if _, err := h.installer.StageInService(context.Background(), "v1.0.0", openArchive(t, h.writeArchive("v2.0.0", []byte("new binary"))), writeSnapshot("live copy"), "admin"); err != nil {
				t.Fatal(err)
			}
			writeFile(t, filepath.Join(h.layout.DataDir, "gpuworks.db"), "migrated database", 0o600)
			var b strings.Builder
			for start := 1; start <= maxUpgradeStarts+1; start++ {
				guard, err := GuardStart(h.layout, "v2.0.0", ModeSystemd, h.now)
				fmt.Fprintf(&b, "start %d: rolled back %v, starts %v, error: %v\n", start, guard.RolledBack, guard.Pending != nil && guard.Pending.Starts == start, err)
			}
			return h.recording(t, b.String())
		},
		// The console stages a community archive that also holds a helper.
		"console-community": func(t *testing.T, h *harness) string {
			h.prepareInServiceDatabase()
			archive := h.writeArchiveWith("v2.0.0", map[string]string{binaryName: "new binary", "gpuworks-dqlite": "helper"})
			up, err := h.installer.StageSelectedInService(context.Background(), "v1.0.0", openArchive(t, archive),
				InServiceDatabase{Snapshot: writeSnapshot("live copy")}, "admin", "v2.0.0", "attempt-1")
			return h.recording(t, fmt.Sprintf("result: %+v\nerror: %v\n", up, err))
		},
	}
	// The operator install and upgrade record and add to the service group
	// is whoever runs them (currentUserName: SUDO_USER, else the invoking
	// account). It is fixed here, so the recording does not depend on the
	// account the suite runs as (TestCommunityRecordingIgnoresTheInvokingAccount).
	t.Setenv("SUDO_USER", goldenOperator)
	for name, run := range cases {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t, t.TempDir())
			h.writeExistingInstall("v1.0.0")
			h.offline()
			got := run(t, h)
			golden := filepath.Join("testdata", "community", name+".golden")
			if *updateGolden {
				if err := os.MkdirAll(filepath.Dir(golden), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(golden, []byte(got), 0o644); err != nil {
					t.Fatal(err)
				}
				return
			}
			want, err := os.ReadFile(golden)
			if err != nil {
				t.Fatalf("read %s (run with -update-golden to record it): %v", golden, err)
			}
			if got != string(want) {
				t.Fatalf("the community output changed from %s:\n--- got\n%s\n--- want\n%s", golden, got, want)
			}
		})
	}
}

// goldenHelperHook installs a new database helper beside the binary through
// the runner, as the enterprise build's helper hook does.
type goldenHelperHook struct{}

func (goldenHelperHook) Install(ctx context.Context, run Runner, layout Layout, _ string) error {
	return run.Run(ctx, Command{Path: "install-helper", Args: []string{"new helper", filepath.Join(layout.Dir, "gpuworks-dqlite")}, Sudo: true})
}

func (goldenHelperHook) Uninstall(context.Context, Runner, Layout) error { return nil }

// goldenOperator is the operator the recordings were made for.
const goldenOperator = "operator"

// The recordings hold the fixed operator, never the account the suite runs
// as: the CI runner, a developer, root, and nobody all record the same bytes
// (the comparison above was also run as nobody, through `sudo -u nobody env -u
// SUDO_USER` on the test binary).
func TestCommunityRecordingIgnoresTheInvokingAccount(t *testing.T) {
	accounts := []string{"runner"}
	// When the suite runs as root, "root" legitimately appears in LayoutChecks
	// prose ("owned by root (0755)", "root-owned (0755)"); check root only in
	// operator-account positions below rather than banning the word outright.
	if u, err := user.Current(); err == nil && u.Username != goldenOperator && u.Username != "root" {
		accounts = append(accounts, u.Username)
	}
	rootAsOperator := regexp.MustCompile(`(GroupHint:root\b|id -nG root\b|usermod[^\n]*\broot\b|\broot was added to the\b|"by":"root")`)
	matches, err := filepath.Glob(filepath.Join("testdata", "community", "*.golden"))
	if err != nil || len(matches) == 0 {
		t.Fatalf("goldens = %v, %v", matches, err)
	}
	for _, golden := range matches {
		raw, err := os.ReadFile(golden)
		if err != nil {
			t.Fatal(err)
		}
		for _, account := range accounts {
			if regexp.MustCompile(`(^|[^A-Za-z0-9_.-])` + regexp.QuoteMeta(account) + `([^A-Za-z0-9_.-]|$)`).Match(raw) {
				t.Errorf("%s names the account %q the suite runs as", golden, account)
			}
		}
		if rootAsOperator.Match(raw) {
			t.Errorf("%s names root as the invoking operator account", golden)
		}
	}
}

// writeArchiveWith is writeArchive with the members a release archive holds
// under its versioned directory, besides INSTALL.txt.
func (h *harness) writeArchiveWith(releaseID string, members map[string]string) string {
	h.t.Helper()
	dir := fmt.Sprintf("gpuworks-%s-linux-amd64", releaseID)
	content := map[string]string{dir + "/INSTALL.txt": "install notes"}
	for name, body := range members {
		content[dir+"/"+name] = body
	}
	path := filepath.Join(h.t.TempDir(), dir+".tar.gz")
	writeFile(h.t, path, string(tarGz(h.t, content)), 0o644)
	h.stagedReports("gpuworks " + releaseID + " (cafe1234, 2026-10-08T00:00:00Z)\n")
	return path
}

// recordUpgrade runs an upgrade and records what it did.
func (h *harness) recordUpgrade(t *testing.T, req UpgradeRequest) string {
	t.Helper()
	report, err := h.installer.Upgrade(context.Background(), req)
	return h.recording(t, fmt.Sprintf("report: %+v\nerror: %v\n", report, err))
}

// recording is what a run left behind, with the paths and ports of this
// test's fixture replaced by placeholders: the commands, the output, the
// install history, every snapshot's members, the files of the installation
// and of its staging directory.
func (h *harness) recording(t *testing.T, result string) string {
	t.Helper()
	var b strings.Builder
	b.WriteString(result)
	b.WriteString("commands:\n")
	for _, cmd := range h.run.executed() {
		b.WriteString("  " + cmd + "\n")
	}
	b.WriteString("stdout:\n" + indent(h.out.String()))
	b.WriteString("stderr:\n" + indent(h.errOut.String()))
	b.WriteString("history:\n")
	if raw, err := os.ReadFile(h.layout.HistoryPath()); err == nil {
		b.WriteString(indent(string(raw)))
	}
	backups, _ := filepath.Glob(filepath.Join(h.layout.BackupsDir, "*"))
	slices.Sort(backups)
	for _, backup := range backups {
		fmt.Fprintf(&b, "snapshot %s:\n", filepath.Base(backup))
		members := readArchive(t, backup)
		names := make([]string, 0, len(members))
		for name := range members {
			names = append(names, name)
		}
		slices.Sort(names)
		for _, name := range names {
			fmt.Fprintf(&b, "  %s = %q\n", name, members[name])
		}
	}
	b.WriteString("files:\n")
	_ = filepath.WalkDir(h.layout.Dir, func(path string, entry os.DirEntry, err error) error {
		if err != nil || path == h.layout.Dir {
			return err
		}
		rel, _ := filepath.Rel(h.layout.Dir, path)
		if entry.IsDir() {
			b.WriteString("  " + rel + "/\n")
			return nil
		}
		b.WriteString("  " + rel + "\n")
		return nil
	})
	return h.normalize(b.String())
}

var loopbackAddr = regexp.MustCompile(`127\.0\.0\.1:[0-9]+`)

// normalize replaces this fixture's directories and ports.
func (h *harness) normalize(s string) string {
	replacements := []string{h.layout.Dir, "<dir>", h.layout.UnitDir, "<units>", h.layout.LaunchdDir, "<launchd>"}
	for _, path := range h.searchPaths {
		replacements = append(replacements, path, "<search>")
	}
	s = strings.NewReplacer(replacements...).Replace(s)
	s = regexp.MustCompile(`/[^ \n"]*/gpuworks-v2\.0\.0-linux-amd64\.tar\.gz`).ReplaceAllString(s, "<archive>")
	s = archiveProbeRe.ReplaceAllString(s, "<archive-probe>/")
	s = strings.ReplaceAll(s, `"by":"`+currentUserName()+`"`, `"by":"<user>"`)
	return loopbackAddr.ReplaceAllString(s, "<addr>")
}

func indent(s string) string {
	if s == "" {
		return ""
	}
	var b bytes.Buffer
	for _, line := range strings.SplitAfter(strings.TrimSuffix(s, "\n"), "\n") {
		b.WriteString("  " + strings.TrimSuffix(line, "\n") + "\n")
	}
	return b.String()
}
