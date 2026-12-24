package main

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// sources is a tree's four lists, each with the given entries.
func sources(apiPending, memberPending, apiExempt, memberExempt []string) map[string]string {
	slice := func(name string, routes []string) string {
		var b strings.Builder
		b.WriteString("package p\n\nvar " + name + " = []string{\n")
		for _, r := range routes {
			b.WriteString("\t\"" + r + "\", // why\n")
		}
		return b.String() + "}\n"
	}
	table := func(name, element, value string, routes []string) string {
		var b strings.Builder
		b.WriteString("package p\n\nvar " + name + " = map[string]" + element + "{\n")
		for _, r := range routes {
			b.WriteString("\t\"" + r + "\": " + value + ",\n")
		}
		return b.String() + "}\n"
	}
	return map[string]string{
		lists[0].file: slice(lists[0].name, apiPending),
		lists[1].file: slice(lists[1].name, memberPending),
		lists[2].file: table(lists[2].name, "exemption", "{reason: \"POST /not/an/entry\"}", apiExempt),
		lists[3].file: table(lists[3].name, "string", "\"why\"", memberExempt),
		recordsFile:   "### audit_exempt_routes\n",
	}
}

func baseSources() map[string]string {
	return sources([]string{"POST /a", "PUT /b"}, []string{"* /local"}, []string{"POST /probe", "* /*"}, []string{"POST /_cluster/build"})
}

// baseRepo is a repository whose first commit has all four lists.
func baseRepo(t *testing.T) (dir, base string) {
	t.Helper()
	dir = t.TempDir()
	gitIn(t, dir, "init", "-q", "-b", "main")
	writeFiles(t, dir, baseSources())
	return dir, commit(t, dir)
}

func TestCountReadsTheEntriesOfBothLists(t *testing.T) {
	dir, _ := baseRepo(t)
	for kind, want := range map[string]string{pending: "3\n", exempt: "3\n"} {
		if code, out, errOut := check(dir, kind, ""); code != 0 || out != want {
			t.Errorf("-count %s = %d %q %q, want %q", kind, code, out, errOut, want)
		}
	}
	// A count that cannot be taken is no zero.
	for name, source := range map[string]string{
		"no such variable": "package p\n\nvar other = []string{}\n",
		"built by a call":  "package p\n\nvar auditRoutesPending = routes()\n",
		"a constant entry": "package p\n\nvar auditRoutesPending = []string{\"POST /a\", route}\n",
		"no Go":            "nothing",
	} {
		writeFiles(t, dir, map[string]string{lists[0].file: source})
		if code, out, _ := check(dir, pending, ""); code != 1 || out != "" {
			t.Errorf("%s: -count = %d %q, want a failure", name, code, out)
		}
	}
	if err := os.Remove(filepath.Join(dir, lists[0].file)); err != nil {
		t.Fatal(err)
	}
	if code, out, _ := check(dir, pending, ""); code != 1 || out != "" {
		t.Errorf("a missing list: -count = %d %q, want a failure", code, out)
	}
	if code, _, _ := check(dir, "", ""); code != 2 {
		t.Errorf("no mode = %d, want 2", code)
	}
}

func TestAnUnchangedTreeAndACoveredRoutePass(t *testing.T) {
	dir, base := baseRepo(t)
	wantPass(t, dir, base, "ok: no route is new on auditRoutesPending")
	files := baseSources()
	files[lists[0].file] = sources([]string{"PUT /b"}, nil, nil, nil)[lists[0].file]
	writeFiles(t, dir, files)
	wantPass(t, dir, base, "auditRoutesPending without a reason (1 routes)")
}

// The count stays the same when one route is covered and another added, so only
// the names show the new one.
func TestSwappingAPendingRouteForANewOneFails(t *testing.T) {
	dir, base := baseRepo(t)
	files := sources([]string{"POST /a", "POST /new"}, []string{"* /local"}, []string{"POST /probe", "* /*"}, []string{"POST /_cluster/build"})
	// A record is for exempt routes: it does not let a route be pending.
	files[recordsFile] += "- 豁免 `POST /new`（GWKS-1）：later\n"
	writeFiles(t, dir, files)
	if _, out, _ := check(dir, pending, ""); out != "3\n" {
		t.Fatalf("the count changed: %q", out)
	}
	wantFail(t, dir, base, `"POST /new" is new on auditRoutesPending`)

	writeFiles(t, dir, sources([]string{"POST /a", "PUT /b"}, []string{"POST /_cluster/new"}, []string{"POST /probe", "* /*"}, []string{"POST /_cluster/build"}))
	wantFail(t, dir, base, `"POST /_cluster/new" is new on memberRoutesPending`)
}

func TestANewExemptRouteNeedsItsRecord(t *testing.T) {
	dir, base := baseRepo(t)
	files := sources([]string{"POST /a", "PUT /b"}, []string{"* /local"}, []string{"POST /probe", "* /x/*"}, []string{"POST /_cluster/build"})
	for name, record := range map[string]string{
		"none":          "",
		"another route": "- 豁免 `* /x/`（GWKS-12）：a probe\n",
		"no ticket":     "- 豁免 `* /x/*`：a probe\n",
		"no reason":     "- 豁免 `* /x/*`（GWKS-12）：\n",
		"a placeholder": "- 豁免 `* /x/*`（GWKS-12）：<reason>\n",
		"not a line":    "see - 豁免 `* /x/*`（GWKS-12）：a probe\n",
	} {
		files[recordsFile] = "### audit_exempt_routes\n" + record
		writeFiles(t, dir, files)
		t.Run(name, func(t *testing.T) { wantFail(t, dir, base, `"* /x/*" is new on auditExemptRoutes without a record`) })
	}
	files[recordsFile] = "### audit_exempt_routes\n- 豁免 `* /x/*`（GWKS-12）：a probe\n"
	writeFiles(t, dir, files)
	wantPass(t, dir, base, "ok: no route is new on auditExemptRoutes")

	files[lists[3].file] = sources(nil, nil, nil, []string{"POST /_cluster/other"})[lists[3].file]
	writeFiles(t, dir, files)
	wantFail(t, dir, base, `"POST /_cluster/other" is new on memberProtocolRoutes without a record`)
}

func TestABaselineWithoutAListIsSkippedWithANote(t *testing.T) {
	dir := t.TempDir()
	gitIn(t, dir, "init", "-q", "-b", "main")
	files := baseSources()
	delete(files, lists[0].file)
	writeFiles(t, dir, files)
	base := commit(t, dir)
	writeFiles(t, dir, baseSources())
	commit(t, dir)
	wantPass(t, dir, base, "NOTE: the baseline has no "+lists[0].file)
	// The other lists are still compared.
	writeFiles(t, dir, sources([]string{"POST /a"}, []string{"* /other"}, []string{"POST /probe", "* /*"}, []string{"POST /_cluster/build"}))
	wantFail(t, dir, base, `"* /other" is new on memberRoutesPending`)
}

// Moving or renaming a list does not switch the comparison off.
func TestAListThatIsGoneFails(t *testing.T) {
	for i, l := range lists {
		dir, base := baseRepo(t)
		if err := os.Rename(filepath.Join(dir, l.file), filepath.Join(dir, "moved.go")); err != nil {
			t.Fatal(err)
		}
		commit(t, dir)
		wantFail(t, dir, base, "the baseline has it")

		dir, base = baseRepo(t)
		renamed := strings.Replace(baseSources()[lists[i].file], l.name, "renamed", 1)
		writeFiles(t, dir, map[string]string{l.file: renamed})
		wantFail(t, dir, base, "no variable "+l.name)
	}
}

func TestAnUnknownBaselineCannotBeCompared(t *testing.T) {
	dir, _ := baseRepo(t)
	if code, _, errOut := check(dir, "", strings.Repeat("0", 40)); code != 2 || errOut == "" {
		t.Errorf("an unknown baseline = %d %q, want 2 and why", code, errOut)
	}
}

// The lists of this repository are where the check looks for them.
func TestTheRepositorysListsAreRead(t *testing.T) {
	for _, kind := range []string{pending, exempt} {
		if code, out, errOut := check("../..", kind, ""); code != 0 || out == "0\n" {
			t.Errorf("-count %s = %d %q %q", kind, code, out, errOut)
		}
	}
}

func check(dir, count, baseline string) (code int, stdout, stderr string) {
	var out, errOut bytes.Buffer
	code = run(dir, count, baseline, &out, &errOut)
	return code, out.String(), errOut.String()
}

func wantPass(t *testing.T, dir, base, want string) {
	t.Helper()
	if code, out, errOut := check(dir, "", base); code != 0 || errOut != "" || !strings.Contains(out, want) {
		t.Errorf("exit %d, output %q, errors %q; want a pass with %q", code, out, errOut, want)
	}
}

func wantFail(t *testing.T, dir, base, want string) {
	t.Helper()
	if code, _, errOut := check(dir, "", base); code != 1 || strings.Count(errOut, "FAIL") != 1 || !strings.Contains(errOut, want) {
		t.Errorf("exit %d, errors %q; want one failure with %q", code, errOut, want)
	}
}

func writeFiles(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	for name, body := range files {
		path := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func commit(t *testing.T, dir string) string {
	t.Helper()
	gitIn(t, dir, "add", "-A")
	gitIn(t, dir, "commit", "-q", "--allow-empty", "-m", "c")
	return gitIn(t, dir, "rev-parse", "HEAD")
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
