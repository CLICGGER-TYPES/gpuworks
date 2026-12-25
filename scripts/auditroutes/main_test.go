package main

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// sources is a tree's lists, those of the write routes with the given entries.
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
	gets := strings.TrimSuffix(table(lists[4].name, "string", "\"why\"", []string{"GET /id"}), "\n") +
		"\n\nvar " + lists[5].name + " = []string{\"GET /download\"}\n\nvar " + lists[6].name + " = []string{\n\t\"GET /terminal\",\n}\n"
	return map[string]string{
		lists[4].file: gets,
		budgetsFile:   "audit_routes_pending\t3\tmax\naudit_exempt_routes\t4\tmax\n",
		lists[0].file: slice(lists[0].name, apiPending),
		lists[1].file: slice(lists[1].name, memberPending),
		lists[2].file: table(lists[2].name, "exemption", "{category: probe, writes: []string{\"rows\"},\n\t\treason: \"POST /not/an/entry\"}", apiExempt),
		lists[3].file: table(lists[3].name, "string", "\"why\"", memberExempt),
		recordsFile:   "### audit_exempt_routes\n",
	}
}

func baseSources() map[string]string {
	return sources([]string{"POST /a", "PUT /b"}, []string{"* /local"}, []string{"POST /probe", "* /*"}, []string{"POST /_cluster/build"})
}

// baseRepo is a repository whose first commit has all the lists.
func baseRepo(t *testing.T) (dir, base string) {
	t.Helper()
	dir = t.TempDir()
	gitIn(t, dir, "init", "-q", "-b", "main")
	writeFiles(t, dir, baseSources())
	return dir, commit(t, dir)
}

func TestCountReadsTheEntriesOfBothLists(t *testing.T) {
	dir, _ := baseRepo(t)
	for kind, want := range map[string]string{pending: "3\n", exempt: "4\n"} {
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
	wantPass(t, dir, base, "ok: auditRoutesPending has no change without its reason")
	files := baseSources()
	files[lists[0].file] = sources([]string{"PUT /b"}, nil, nil, nil)[lists[0].file]
	writeFiles(t, dir, files)
	wantPass(t, dir, base, "auditRoutesPending has no change without its reason (1 routes)")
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
	wantPass(t, dir, base, "ok: auditExemptRoutes has no change without its reason")

	files[lists[3].file] = sources(nil, nil, nil, []string{"POST /_cluster/other"})[lists[3].file]
	writeFiles(t, dir, files)
	wantFail(t, dir, base, `"POST /_cluster/other" is new on memberProtocolRoutes without a record`)
}

// An exemption that allows something else than before needs a record of its own.
func TestAnExemptionThatChangesNeedsItsRecord(t *testing.T) {
	const old, record = `"POST /probe": {category: probe, writes: []string{"rows"},`, "- 豁免 `POST /probe`（GWKS-12）：it reports nodes now\n"
	for name, c := range map[string]struct{ entry, want string }{
		"reason":           {strings.Replace(old, "{", "{ /* same */ ", 1), ""},
		"narrower":         {`"POST /probe": {category: probe,`, ""},
		"category":         {strings.Replace(old, "probe,", "telemetry,", 1), "changed its category"},
		"writes":           {strings.Replace(old, `"rows"`, `"rows", "nodes"`, 1), "changed its writes"},
		"another field":    {strings.Replace(old, "writes", "fetches: true, writes", 1), "changed its fetches"},
		"a list elsewhere": {strings.Replace(old, `[]string{"rows"}`, "tables()", 1), "has a writes that is not written out"},
		"a constant in it": {strings.Replace(old, `{"rows"}`, "{rows}", 1), "has a writes that is not written out"},
	} {
		t.Run(name, func(t *testing.T) {
			dir, base := baseRepo(t)
			files := baseSources()
			changed := strings.Replace(files[lists[2].file], old, c.entry, 1)
			if changed == files[lists[2].file] {
				t.Fatal("the fixture did not change")
			}
			files[lists[2].file] = changed
			writeFiles(t, dir, files)
			if c.want == "" {
				wantPass(t, dir, base, "ok: auditExemptRoutes")
				return
			}
			wantFail(t, dir, base, c.want)
			if strings.Contains(c.want, "written out") {
				return
			}
			files[recordsFile] += record
			writeFiles(t, dir, files)
			wantPass(t, dir, base, "ok: auditExemptRoutes")
		})
	}
}

// A record the baseline has already let its own change in.
func TestAnOldRecordCoversNoNewChange(t *testing.T) {
	dir := t.TempDir()
	gitIn(t, dir, "init", "-q", "-b", "main")
	files := baseSources()
	files[recordsFile] += "- 豁免 `POST /probe`（GWKS-12）：a probe\n"
	writeFiles(t, dir, files)
	base := commit(t, dir)
	files[lists[2].file] = strings.Replace(files[lists[2].file], `"rows"`, `"nodes"`, 1)
	writeFiles(t, dir, files)
	wantFail(t, dir, base, "changed its writes without a record")
}

// An audited read leaves its list only with a record.
func TestAnAuditedReadThatLeavesNeedsItsRecord(t *testing.T) {
	for _, route := range []string{"GET /download", "GET /terminal"} {
		dir, base := baseRepo(t)
		files := baseSources()
		files[lists[5].file] = strings.Replace(files[lists[5].file], `"`+route+`"`, `"GET /other"`, 1)
		writeFiles(t, dir, files)
		wantFail(t, dir, base, `"`+route+`" is no longer on audited`)
		files[recordsFile] += "- 不再审计 `" + route + "`（GWKS-12）：the route is gone\n"
		writeFiles(t, dir, files)
		wantPass(t, dir, base, "ok: auditedGets")
	}
	// Moving it to the GETs that say why they leave no event needs that
	// list's record too.
	dir, base := baseRepo(t)
	files := baseSources()
	files[lists[4].file] = strings.Replace(files[lists[4].file], `"GET /id"`, `"GET /new"`, 1)
	writeFiles(t, dir, files)
	wantFail(t, dir, base, `"GET /new" is new on auditUnrecordedGets without a record`)
}

// Only a baseline from before the budgets is not compared.
func TestABaselineFromBeforeTheBudgetsIsSkippedWithANote(t *testing.T) {
	dir := t.TempDir()
	gitIn(t, dir, "init", "-q", "-b", "main")
	writeFiles(t, dir, map[string]string{budgetsFile: "other\t1\tmax\n"})
	before := commit(t, dir)
	files := baseSources()
	delete(files, lists[0].file)
	writeFiles(t, dir, files)
	without := commit(t, dir)
	writeFiles(t, dir, baseSources())
	commit(t, dir)
	wantPass(t, dir, before, "NOTE: the baseline is from before the budget audit_routes_pending; the names of auditRoutesPending")
	// With the budget, a list that was not there was empty.
	if code, _, errOut := check(dir, "", without); code != 1 || !strings.Contains(errOut, `"POST /a" is new on auditRoutesPending`) {
		t.Errorf("a list the baseline lacks = %d %q, want its routes to be new", code, errOut)
	}
}

// A list that is gone fails, and so does one that is renamed.
func TestAListThatIsGoneFails(t *testing.T) {
	for _, l := range lists {
		dir, base := baseRepo(t)
		renamed := strings.Replace(baseSources()[l.file], "var "+l.name+" ", "var renamed ", 1)
		writeFiles(t, dir, map[string]string{l.file: renamed})
		wantFail(t, dir, base, "no variable "+l.name)
	}
	dir, base := baseRepo(t)
	if err := os.Rename(filepath.Join(dir, lists[0].file), filepath.Join(dir, "moved.go")); err != nil {
		t.Fatal(err)
	}
	commit(t, dir)
	wantFail(t, dir, base, "a list that moves takes its entry")
}

// Moving a list together with its entry in this command, or renaming both,
// does not switch the comparison off.
func TestAMovedListIsStillCompared(t *testing.T) {
	original := lists[0]
	t.Cleanup(func() { lists[0] = original })
	files := baseSources()
	delete(files, original.file)
	swapped := sources([]string{"POST /a", "POST /new"}, nil, nil, nil)[original.file]
	unchanged := baseSources()[original.file]
	moved := "internal/server/api/moved_test.go"

	for name, c := range map[string]struct {
		list          routeList
		source, fails string
	}{
		"moved":             {routeList{pending, moved, original.name}, unchanged, ""},
		"moved and swapped": {routeList{pending, moved, original.name}, swapped, `"POST /new" is new on auditRoutesPending`},
		"renamed":           {routeList{pending, original.file, "renamed"}, strings.Replace(unchanged, original.name, "renamed", 1), `"POST /a" is new on renamed`},
	} {
		t.Run(name, func(t *testing.T) {
			lists[0] = original
			dir, base := baseRepo(t)
			if err := os.Remove(filepath.Join(dir, original.file)); err != nil {
				t.Fatal(err)
			}
			lists[0] = c.list
			writeFiles(t, dir, files)
			writeFiles(t, dir, map[string]string{c.list.file: c.source})
			code, out, errOut := check(dir, "", base)
			if (code == 0) != (c.fails == "") || !strings.Contains(errOut, c.fails) || strings.Contains(out, "NOTE") {
				t.Errorf("exit %d, output %q, errors %q; want %q", code, out, errOut, c.fails)
			}
		})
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
