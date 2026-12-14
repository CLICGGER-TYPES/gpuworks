package main

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// The cases follow the verification list of ADR 0122. Each builds a
// repository in a temporary directory, because the check reads the tracked
// files (git ls-files) and compares the lists with a baseline commit.

const (
	masterLines = "v26.11\nv26.12\nbuilding: next\n"
	noSites     = "# path declaration\n"
)

// goMarked is a Go file with one marked function, named name, carrying text.
func goMarked(name, text string) string {
	return "package p\n\n// " + name + " reads an older peer's form.\n//\n// " + text + "\nfunc " + name + "() {}\n"
}

func writeFiles(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	for name, body := range files {
		path := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if body == "" {
			if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
				t.Fatal(err)
			}
			continue
		}
		if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func gitIn(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir, "-c", "user.name=t", "-c", "user.email=t@example.invalid", "-c", "commit.gpgsign=false"}, args...)...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// newRepo commits files (an empty body deletes a file) in a new repository
// and returns its directory.
func newRepo(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	gitIn(t, dir, "init", "-q", "-b", "main")
	commit(t, dir, files)
	return dir
}

func commit(t *testing.T, dir string, files map[string]string) string {
	t.Helper()
	writeFiles(t, dir, files)
	gitIn(t, dir, "add", "-A")
	gitIn(t, dir, "commit", "-q", "--allow-empty", "-m", "c")
	return gitIn(t, dir, "rev-parse", "HEAD")
}

type result struct {
	code           int
	stdout, stderr string
}

func check(t *testing.T, o options) result {
	t.Helper()
	var stdout, stderr bytes.Buffer
	code := run(o, &stdout, &stderr)
	return result{code, stdout.String(), stderr.String()}
}

func (r result) String() string {
	return "exit " + string(rune('0'+r.code)) + "\nstdout:\n" + r.stdout + "stderr:\n" + r.stderr
}

func wantPass(t *testing.T, r result) {
	t.Helper()
	if r.code != 0 {
		t.Fatalf("want a pass, got %s", r)
	}
}

func wantFail(t *testing.T, r result, parts ...string) {
	t.Helper()
	if r.code != 1 {
		t.Fatalf("want a failure, got %s", r)
	}
	for _, p := range parts {
		if !strings.Contains(r.stderr, p) {
			t.Fatalf("want %q in the failures, got %s", p, r)
		}
	}
}

func TestAListedDeclarationWithoutAMarkerFails(t *testing.T) {
	dir := newRepo(t, map[string]string{
		linesFile:  masterLines,
		sitesFile:  "a/old.go readOld\n",
		"a/old.go": "package a\n\n// readOld reads an older peer's form.\nfunc readOld() {}\n",
	})
	wantFail(t, check(t, options{root: dir}), "a/old.go: \"readOld\": listed in scripts/compat-sites.txt but its doc comment has no `compat: until vYY.M` marker")
}

func TestAMarkerExpiresWhenANewLineIsRegistered(t *testing.T) {
	files := map[string]string{
		linesFile:  masterLines,
		sitesFile:  "a/old.go readOld\na/old.go readNewer\n",
		"a/old.go": "package a\n\n// compat: until v26.11 agents that send lower_snake codes\nfunc readOld() {}\n\n// compat: until v26.12\nfunc readNewer() {}\n",
	}
	wantPass(t, check(t, options{root: newRepo(t, files)}))

	files[linesFile] = "v26.11\nv26.12\nv27.1\nbuilding: next\n"
	r := check(t, options{root: newRepo(t, files)})
	wantFail(t, r, "a/old.go:3: \"compat: until v26.11 agents that send lower_snake codes\": expired: the support window is building next, v27.1, v26.12 (oldest v26.12)")
	if strings.Contains(r.stderr, "readNewer") || strings.Contains(r.stderr, "until v26.12") {
		t.Fatalf("until v26.12 is still inside the window: %s", r)
	}
}

func TestAReleaseBranchKeepsItsOwnWindow(t *testing.T) {
	lines := "v26.11\nv26.12\nv27.1\nbuilding: v27.1\n"
	wantPass(t, check(t, options{root: newRepo(t, map[string]string{
		linesFile: lines, sitesFile: noSites, "a/old.go": goMarked("readOld", "compat: until v26.11"),
	})}))
	wantFail(t, check(t, options{root: newRepo(t, map[string]string{
		linesFile: lines, sitesFile: noSites, "a/old.go": goMarked("readOld", "compat: until v26.10"),
	})}), "v26.10 is not a release line registered in scripts/release-lines.txt")
	wantFail(t, check(t, options{root: newRepo(t, map[string]string{
		linesFile: "v26.11\nv26.12\nv27.1\nbuilding: next\n", sitesFile: noSites, "a/old.go": goMarked("readOld", "compat: until v26.11"),
	})}), "expired")
}

// Between cutting release/27.1 and merging its notes, the line is
// registered and a marker may name it; the release notes are not read.
func TestALineIsUsableOnceRegistered(t *testing.T) {
	wantPass(t, check(t, options{root: newRepo(t, map[string]string{
		linesFile: "v26.11\nv26.12\nv27.1\nbuilding: next\n", sitesFile: noSites,
		"a/new.go":                goMarked("readNew", "compat: until v27.1"),
		"docs/releases/README.md": "| [v26.12.0](v26.12.0.md) |\n",
	})}))
}

func TestNewestIsByVersionNotFileOrder(t *testing.T) {
	for _, lines := range []string{"v26.11\nv26.12\nv27.1\nbuilding: next\n", "v27.1\nv26.11\nbuilding: next\nv26.12\n"} {
		r := check(t, options{root: newRepo(t, map[string]string{
			linesFile: lines, sitesFile: noSites,
			"a/old.go": goMarked("readOld", "compat: until v26.11"),
			"a/new.go": goMarked("readNew", "compat: until v26.12"),
		})})
		wantFail(t, r, "a/old.go:5", "(oldest v26.12)")
		if strings.Contains(r.stderr, "a/new.go") {
			t.Fatalf("lines %q: %s", lines, r)
		}
	}
}

// A second line cut in a year takes the previous sequence number plus one,
// past 12 (ADR 0122, revision of 2026-12-11): v26.13 is a release line, it
// sorts after v26.12 and before v27.1 whatever the file order, and the
// window and expiry follow that order.
func TestASequenceNumberPastTwelveIsALine(t *testing.T) {
	v2612, _ := parseLine("v26.12")
	v2613, ok := parseLine("v26.13")
	v271, _ := parseLine("v27.1")
	if !ok || v2613.String() != "v26.13" || !v2612.less(v2613) || !v2613.less(v271) || v2613.less(v2612) || v271.less(v2613) {
		t.Fatalf("v26.13 = %v (ok %v): want a line after v26.12 and before v27.1", v2613, ok)
	}

	marked := map[string]string{
		"a/old.go": goMarked("readOld", "compat: until v26.12"),
		"a/new.go": goMarked("readNew", "compat: until v26.13"),
	}
	repo := func(lines string) string {
		files := map[string]string{linesFile: lines, sitesFile: noSites}
		for k, v := range marked {
			files[k] = v
		}
		return newRepo(t, files)
	}
	// On master with v26.13 registered the window is v26.13 and v26.12.
	r := check(t, options{root: repo("v26.11\nv26.12\nv26.13\nbuilding: next\n")})
	wantPass(t, r)
	if !strings.Contains(r.stdout, "window: building next, v26.13, v26.12,") {
		t.Fatalf("window: %s", r)
	}
	// v27.1 moves it past v26.12, in any file order.
	for _, lines := range []string{"v26.11\nv26.12\nv26.13\nv27.1\nbuilding: next\n", "v27.1\nv26.13\nv26.11\nbuilding: next\nv26.12\n"} {
		r := check(t, options{root: repo(lines)})
		wantFail(t, r, "a/old.go:5: \"compat: until v26.12\": expired: the support window is building next, v27.1, v26.13 (oldest v26.13)")
		if strings.Contains(r.stderr, "a/new.go") {
			t.Fatalf("lines %q: until v26.13 is inside the window: %s", lines, r)
		}
	}
	// release/26.13 keeps the two lines before it, whatever master registers.
	r = check(t, options{root: repo("v26.11\nv26.12\nv26.13\nv27.1\nbuilding: v26.13\n")})
	wantPass(t, r)
	if !strings.Contains(r.stdout, "window: building v26.13, v26.12, v26.11,") {
		t.Fatalf("release branch window: %s", r)
	}
	// -preview takes the line too.
	r = check(t, options{root: repo(masterLines), preview: "v26.13"})
	if r.code != 1 || !strings.Contains(r.stdout, "preview v26.13: the window becomes building next, v26.13, v26.12; 0 markers would expire") {
		t.Fatalf("preview v26.13: %s", r)
	}
}

func TestMalformedMarkersFail(t *testing.T) {
	for _, text := range []string{"compat: until 26.12", "compat: until v26.012", "compat: until v26.013", "compat: until v26.0", "compat: until v2026.13", "compat: until v26.99999999999999999999", "compat: permanent", "compat: until v26.01", "compat: until v26.12x", "compat:until v26.12"} {
		r := check(t, options{root: newRepo(t, map[string]string{
			linesFile: masterLines, sitesFile: noSites, "a/old.go": goMarked("readOld", text),
		})})
		wantFail(t, r, "a/old.go:5: \""+text+"\": not a well-formed marker")
	}
}

func TestMalformedRegistriesFail(t *testing.T) {
	for _, tc := range []struct{ lines, want string }{
		{"v26.11\nv26.11\nbuilding: next\n", "scripts/release-lines.txt:2: \"v26.11\": v26.11 is already registered on line 1"},
		{"v26.11\n26.12\nbuilding: next\n", "scripts/release-lines.txt:2: \"26.12\": not a release line"},
		{"v26.11\nv26.012\nbuilding: next\n", "scripts/release-lines.txt:2: \"v26.012\": not a release line"},
		{"v26.11\nv26.013\nbuilding: next\n", "scripts/release-lines.txt:2: \"v26.013\": not a release line"},
		{"v26.11\nv26.0\nbuilding: next\n", "scripts/release-lines.txt:2: \"v26.0\": not a release line"},
		{"v26.11\nv2026.13\nbuilding: next\n", "scripts/release-lines.txt:2: \"v2026.13\": not a release line"},
		{"v26.11\nv26.99999999999999999999\nbuilding: next\n", "scripts/release-lines.txt:2: \"v26.99999999999999999999\": not a release line"},
		{"v26.11\nv26.12\n", "no building line: add `building: next` on master"},
		{"v26.11\nbuilding: next\nbuilding: v26.11\n", "scripts/release-lines.txt:3: \"building: v26.11\": a second building line (the first is on line 2)"},
		{"v26.11\nbuilding: v26.12\n", "scripts/release-lines.txt:2: \"building: v26.12\": building must be `next` or a registered release line"},
		{"v26.11\nbuilding: master\n", "building must be `next` or a registered release line"},
	} {
		wantFail(t, check(t, options{root: newRepo(t, map[string]string{linesFile: tc.lines, sitesFile: noSites})}), tc.want)
	}
}

// Without a building line the window is not computed, and in particular not
// as master's: a marker that would be expired on master is not reported.
func TestNoBuildingLineIsNotReadAsMaster(t *testing.T) {
	r := check(t, options{root: newRepo(t, map[string]string{
		linesFile: "v26.11\nv26.12\nv27.1\n", sitesFile: noSites, "a/old.go": goMarked("readOld", "compat: until v26.11"),
	})})
	wantFail(t, r, "no building line")
	if strings.Contains(r.stderr, "expired") {
		t.Fatalf("expiry computed without a building line: %s", r)
	}
}

func TestAnUnregisteredLineFails(t *testing.T) {
	wantFail(t, check(t, options{root: newRepo(t, map[string]string{
		linesFile: masterLines, sitesFile: noSites, "a/new.go": goMarked("readNew", "compat: until v27.2"),
	})}), "v27.2 is not a release line registered")
}

func TestWellFormedMarkersInGoAndShell(t *testing.T) {
	dir := newRepo(t, map[string]string{
		linesFile: masterLines,
		sitesFile: strings.Join([]string{
			"a/old.go readOld",
			"a/old.go conn.readHeader",
			"a/old.go legacyCode",
			"a/old.go legacyLevel",
			"a/old.go oldShape",
			"scripts/get.sh migrate_old_layout",
			"deploy/hooks/upgrade.sh OLD_ROOT",
			"scripts/githooks/post-checkout old_hook",
		}, "\n") + "\n",
		"a/old.go": `package a

// compat: until v26.11
func readOld() {}

type conn struct{}

/*
compat: until v26.12 servers that send one path
*/
func (c *conn) readHeader() {}

const (
	current = "X"
	// legacyCode is an older agent's code.
	// compat: until v26.11
	legacyCode = "x"
)

var (
	// compat: until v26.12
	legacyLevel, otherLevel = "warning", "error"
)

// compat: until v26.11
type oldShape struct{}
`,
		"scripts/get.sh":                 "#!/bin/sh\n# compat: until v26.11 installs from the older installer\nmigrate_old_layout() {\n  :\n}\n",
		"deploy/hooks/upgrade.sh":        "#!/bin/bash\n#   compat: until v26.12\nreadonly OLD_ROOT=/opt/old\n",
		"scripts/githooks/post-checkout": "#!/usr/bin/env bash\n## compat: until v26.12\nfunction old_hook {\n  :\n}\n",
	})
	r := check(t, options{root: dir})
	wantPass(t, r)
	if !strings.Contains(r.stdout, "8 markers, 8 listed sites") {
		t.Fatalf("every marker should be read: %s", r)
	}
}

// A marker on another declaration, or one inside a function body, does not
// mark a listed declaration.
func TestAMarkerMarksOnlyItsDeclaration(t *testing.T) {
	r := check(t, options{root: newRepo(t, map[string]string{
		linesFile: masterLines,
		sitesFile: "a/old.go readOld\na/old.go grouped\n",
		"a/old.go": `package a

// compat: until v26.11
func other() {}

func readOld() {
	// compat: until v26.11
}

// compat: until v26.11
const (
	grouped = "x"
)
`,
	})})
	wantFail(t, r, "a/old.go: \"readOld\": listed", "a/old.go: \"grouped\": listed")
}

func TestAListedDeclarationThatIsGoneFails(t *testing.T) {
	wantFail(t, check(t, options{root: newRepo(t, map[string]string{
		linesFile:  masterLines,
		sitesFile:  "a/old.go readOld\na/gone.go readGone\n",
		"a/old.go": "package a\n",
	})}), "scripts/compat-sites.txt:1: \"a/old.go readOld\": the declaration no longer exists", "scripts/compat-sites.txt:2: \"a/gone.go readGone\": the declaration no longer exists")
}

func TestMalformedSiteListsFail(t *testing.T) {
	wantFail(t, check(t, options{root: newRepo(t, map[string]string{
		linesFile:  masterLines,
		sitesFile:  "a/old.go\na/old.go readOld\na/old.go readOld\n",
		"a/old.go": goMarked("readOld", "compat: until v26.11"),
	})}), "scripts/compat-sites.txt:1: \"a/old.go\": write a repository-relative file path and one declaration name", "scripts/compat-sites.txt:3: \"a/old.go readOld\": already listed on line 2")
	wantFail(t, check(t, options{root: newRepo(t, map[string]string{linesFile: masterLines})}), "scripts/compat-sites.txt: missing")
}

func TestTestdataIsNotScanned(t *testing.T) {
	wantPass(t, check(t, options{root: newRepo(t, map[string]string{
		linesFile: masterLines, sitesFile: noSites,
		"scripts/x/testdata/bad.go": goMarked("readOld", "compat: permanent"),
		"a/testdata/bad.sh":         "# compat: permanent\n",
	})}))
}

func TestAnUntrackedFileIsNotScanned(t *testing.T) {
	dir := newRepo(t, map[string]string{linesFile: masterLines, sitesFile: noSites})
	writeFiles(t, dir, map[string]string{"a/scratch.go": goMarked("readOld", "compat: permanent")})
	wantPass(t, check(t, options{root: dir}))
}
