package main

import (
	"strings"
	"testing"
)

// baseRepo is a repository whose first commit is the baseline: one listed,
// marked site on master's registry.
func baseRepo(t *testing.T) (dir, base string) {
	t.Helper()
	dir = newRepo(t, map[string]string{
		linesFile:  masterLines,
		sitesFile:  "a/old.go readOld\n",
		"a/old.go": goMarked("readOld", "compat: until v26.11"),
		"a/new.go": "package a\n",
	})
	return dir, gitIn(t, dir, "rev-parse", "HEAD")
}

func TestDroppingASiteLineNeedsItsCodeGone(t *testing.T) {
	dir, base := baseRepo(t)
	commit(t, dir, map[string]string{sitesFile: noSites})
	wantFail(t, check(t, options{root: dir, baseline: base}), "\"a/old.go readOld\": removed from the list while the declaration still exists")

	commit(t, dir, map[string]string{"a/old.go": "package a\n"})
	wantPass(t, check(t, options{root: dir, baseline: base}))
}

// An uncommitted change is compared too: the working tree against the
// baseline, as a developer runs the check before committing.
func TestTheWorkingTreeIsCompared(t *testing.T) {
	dir, base := baseRepo(t)
	writeFiles(t, dir, map[string]string{sitesFile: noSites})
	wantFail(t, check(t, options{root: dir, baseline: base}), "removed from the list while the declaration still exists")
}

func TestRegisteredLinesAreAppendOnly(t *testing.T) {
	for _, tc := range []struct{ lines, want string }{
		{"v26.12\nbuilding: next\n", "\"v26.11\": registered at the baseline and missing here"},
		{"v26.11\nv26.13\nbuilding: next\n", "\"v26.12\": registered at the baseline and missing here"},
		{"v26.11\nv26.12\nv26.013\nbuilding: next\n", "\"v26.013\": not a release line"},
		{"v26.10\nv26.12\nbuilding: next\n", "\"v26.11\": registered at the baseline and missing here"},
	} {
		dir, base := baseRepo(t)
		commit(t, dir, map[string]string{linesFile: tc.lines})
		wantFail(t, check(t, options{root: dir, baseline: base}), tc.want)
	}
	// Appending passes, a second line of the year (v26.13) as a new year's
	// first; the marker that the new line expires goes with it.
	for _, next := range []string{"v26.13\n", "v27.1\n"} {
		dir, base := baseRepo(t)
		commit(t, dir, map[string]string{linesFile: masterLines + next, sitesFile: noSites, "a/old.go": "package a\n"})
		wantPass(t, check(t, options{root: dir, baseline: base}))
	}
}

func TestBuildingMovesOnlyFromNextToARegisteredLine(t *testing.T) {
	dir, base := baseRepo(t)
	commit(t, dir, map[string]string{linesFile: "v26.11\nv26.12\nbuilding: v26.12\n"})
	wantPass(t, check(t, options{root: dir, baseline: base}))

	branch := commit(t, dir, nil)
	commit(t, dir, map[string]string{linesFile: masterLines})
	wantFail(t, check(t, options{root: dir, baseline: branch}), "\"building: next\": building was \"v26.12\" at the baseline")

	commit(t, dir, map[string]string{linesFile: "v26.11\nv26.12\nbuilding: v26.11\n"})
	wantFail(t, check(t, options{root: dir, baseline: branch}), "\"building: v26.11\": building was \"v26.12\" at the baseline")
}

func TestDeletingTheRegistryFailsAgainstTheBaseline(t *testing.T) {
	dir, base := baseRepo(t)
	commit(t, dir, map[string]string{linesFile: ""})
	r := check(t, options{root: dir, baseline: base})
	wantFail(t, r, "scripts/release-lines.txt: the baseline has this file and this tree deleted it")
}

// Without a named baseline the check finds the merge base with origin/master.
func TestTheBaselineIsTheMergeBaseWithOriginMaster(t *testing.T) {
	dir, base := baseRepo(t)
	gitIn(t, dir, "update-ref", "refs/remotes/origin/master", base)
	commit(t, dir, map[string]string{sitesFile: noSites})
	wantFail(t, check(t, options{root: dir}), "removed from the list while the declaration still exists")
}

// origin may be another host whose master shares no history with HEAD, or a
// fork whose master is behind: the nearest merge base is the baseline.
func TestTheBaselineIsTheNearestMergeBaseOfTheRemotes(t *testing.T) {
	dir, base := baseRepo(t)
	unrelated := gitIn(t, dir, "commit-tree", "-m", "unrelated", base+"^{tree}")
	gitIn(t, dir, "update-ref", "refs/remotes/origin/master", unrelated)
	if got, ok := resolveBaseline(dir, ""); ok {
		t.Fatalf("a master with no shared history is no baseline, got %s", got)
	}

	near := commit(t, dir, nil)
	commit(t, dir, nil)
	// Each order of the remotes' names, so neither the first nor the last wins.
	for _, remotes := range [][2]string{{"a", "z"}, {"z", "a"}} {
		gitIn(t, dir, "update-ref", "refs/remotes/"+remotes[0]+"/master", base)
		gitIn(t, dir, "update-ref", "refs/remotes/"+remotes[1]+"/master", near)
		if got, ok := resolveBaseline(dir, ""); !ok || got != near {
			t.Fatalf("baseline with %v: got %s %v, want the nearest merge base %s", remotes, got, ok, near)
		}
	}
}

func TestNoBaselineIsSkippedUnlessStrict(t *testing.T) {
	dir, _ := baseRepo(t)
	commit(t, dir, map[string]string{sitesFile: noSites, "a/old.go": "package a\n"})
	r := check(t, options{root: dir, baseline: "0123456789abcdef0123456789abcdef01234567"})
	wantPass(t, r)
	if !strings.Contains(r.stdout, "NOTE: no baseline commit") {
		t.Fatalf("a skipped comparison must say so: %s", r)
	}
	wantFail(t, check(t, options{root: dir, strict: true}), "no baseline commit (shallow clone, or no remote master that shares history with HEAD) to compare the lists with, and GPUWORKS_TEST_STRICT=1")
}

func TestPreviewListsWhatANewLineExpires(t *testing.T) {
	dir := newRepo(t, map[string]string{
		linesFile: "v26.11\nv26.12\nv27.1\nbuilding: next\n", sitesFile: noSites,
		"a/old.go": goMarked("readOld", "compat: until v26.12"),
		"a/new.go": goMarked("readNew", "compat: until v27.1"),
	})
	r := check(t, options{root: dir, preview: "v27.2"})
	wantPass(t, r)
	if !strings.Contains(r.stdout, "preview v27.2: the window becomes building next, v27.2, v27.1; 1 markers would expire\n  a/old.go:5: compat: until v26.12\n") || strings.Contains(r.stdout, "a/new.go") {
		t.Fatalf("preview: %s", r)
	}

	dir = newRepo(t, map[string]string{
		linesFile: masterLines, sitesFile: noSites, "a/old.go": goMarked("readOld", "compat: until v26.10"),
	})
	if r := check(t, options{root: dir, preview: "v27.1"}); r.code != 1 {
		t.Fatalf("-preview must not change the result: %s", r)
	}
	for _, line := range []string{"27.1", "v26.013", "v26.99999999999999999999"} {
		if r := check(t, options{root: dir, preview: line}); r.code != 2 || !strings.Contains(r.stderr, "-preview \""+line+"\" is not a release line") {
			t.Fatalf("a malformed -preview line %q is a usage error: %s", line, r)
		}
	}
}

// A release branch cut before the registry existed has no registry: the
// window and expiry are skipped and said to be, the rest still runs.
func TestNoRegistrySkipsTheWindowOnly(t *testing.T) {
	r := check(t, options{root: newRepo(t, map[string]string{
		sitesFile:  "a/old.go readOld\n",
		"a/old.go": goMarked("readOld", "compat: until v20.1") + "\n// compat: permanent\nvar x int\n",
	})})
	wantFail(t, r, "a/old.go:8: \"compat: permanent\": not a well-formed marker")
	if strings.Contains(r.stderr, "v20.1") || !strings.Contains(r.stdout, "NOTE: scripts/release-lines.txt does not exist in this tree") {
		t.Fatalf("without a registry only the format and list checks run: %s", r)
	}
}
