// Command compatmarkers checks the compatibility markers of ADR 0122
// (docs/adr/0122-compat-code-support-window.md): every comment that starts
// with the marker prefix is well formed and names a registered release line
// inside the support window, scripts/release-lines.txt is well formed, every
// declaration listed in scripts/compat-sites.txt exists and carries a marker,
// and, against the merge base with the remote's master, neither list lost a line it
// may not lose.
//
//	go run ./scripts/compatmarkers               # the check (make check-compat-markers)
//	go run ./scripts/compatmarkers -preview v27.1 # also list what registering v27.1 expires
//
// GPUWORKS_ARCH_BASELINE names the baseline commit as for
// scripts/check_architecture.sh; with GPUWORKS_TEST_STRICT=1 a missing
// baseline fails instead of being skipped.
package main

import (
	"bytes"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

const (
	linesFile = "scripts/release-lines.txt"
	sitesFile = "scripts/compat-sites.txt"
)

type options struct {
	root     string
	preview  string
	baseline string
	strict   bool
}

func main() {
	root := flag.String("root", ".", "repository root")
	preview := flag.String("preview", "", "also list the markers that registering this release line (vYY.M) would expire; the result is unchanged")
	flag.Parse()
	os.Exit(run(options{
		root:     *root,
		preview:  *preview,
		baseline: os.Getenv("GPUWORKS_ARCH_BASELINE"),
		strict:   os.Getenv("GPUWORKS_TEST_STRICT") == "1",
	}, os.Stdout, os.Stderr))
}

// run checks the tree at o.root and returns the exit code: 0 clean, 1 with
// failures, 2 when the check itself could not run.
func run(o options, stdout, stderr io.Writer) int {
	var preview releaseLine
	if o.preview != "" {
		l, ok := parseLine(o.preview)
		if !ok {
			fmt.Fprintf(stderr, "compatmarkers: -preview %q is not a release line vYY.M\n", o.preview)
			return 2
		}
		preview = l
	}
	var problems []problem

	reg, regExists, err := readRegistry(o.root)
	if err != nil {
		fmt.Fprintf(stderr, "compatmarkers: %v\n", err)
		return 2
	}
	if regExists {
		var p []problem
		reg, p = parseRegistry(linesFile, reg.raw)
		problems = append(problems, p...)
	} else {
		fmt.Fprintf(stdout, "NOTE: %s does not exist in this tree: the release-line, window and expiry checks are skipped; format and site checks still run\n", linesFile)
	}

	markers, err := scanTree(o.root)
	if err != nil {
		fmt.Fprintf(stderr, "compatmarkers: %v\n", err)
		return 2
	}
	oldest, hasWindow := reg.oldest()
	for _, m := range markers {
		switch {
		case !m.ok:
			problems = append(problems, problem{m.file, m.line, m.text, "not a well-formed marker: write `compat: until vYY.M` (two-digit year, then the line's sequence number in that year, 1 or more without a leading zero), optionally followed by a note; there is no permanent form"})
		case !regExists:
		case !reg.registered(m.until):
			problems = append(problems, problem{m.file, m.line, m.text, m.until.String() + " is not a release line registered in " + linesFile})
		case hasWindow && m.until.less(oldest):
			problems = append(problems, problem{m.file, m.line, m.text, fmt.Sprintf("expired: the support window is %s (oldest %s); remove this code, and its line in %s", reg.window(), oldest, sitesFile)})
		}
	}

	sites, p, err := readSites(o.root)
	if err != nil {
		fmt.Fprintf(stderr, "compatmarkers: %v\n", err)
		return 2
	}
	problems = append(problems, p...)
	problems = append(problems, checkSites(o.root, sitesFile, sites)...)

	if base, ok := resolveBaseline(o.root, o.baseline); !ok {
		if o.strict {
			problems = append(problems, problem{sitesFile, 0, "", "no baseline commit (shallow clone, or no remote master that shares history with HEAD) to compare the lists with, and GPUWORKS_TEST_STRICT=1"})
		} else {
			fmt.Fprintf(stdout, "NOTE: no baseline commit (shallow clone, or no remote master that shares history with HEAD): the comparison of %s and %s with the baseline is skipped\n", sitesFile, linesFile)
		}
	} else {
		if data, ok := fileAt(o.root, base, sitesFile); ok {
			baseSites, _ := parseSites(sitesFile, data)
			problems = append(problems, compareSites(o.root, baseSites, sites)...)
		}
		if data, ok := fileAt(o.root, base, linesFile); ok {
			baseReg, _ := parseRegistry(linesFile, data)
			problems = append(problems, compareRegistry(baseReg, reg, regExists)...)
		}
	}

	if o.preview != "" {
		printPreview(stdout, reg, regExists, preview, markers)
	}

	sort.SliceStable(problems, func(i, j int) bool {
		if problems[i].file != problems[j].file {
			return problems[i].file < problems[j].file
		}
		return problems[i].line < problems[j].line
	})
	for _, p := range problems {
		fmt.Fprintf(stderr, "FAIL: %s\n", p)
	}
	window := "not computed"
	if regExists && hasWindow {
		window = reg.window()
	}
	fmt.Fprintf(stdout, "compat markers: %d markers, %d listed sites, window: %s, %d failures\n", len(markers), len(sites), window, len(problems))
	if len(problems) > 0 {
		fmt.Fprintf(stderr, "compat marker rules: docs/adr/0122-compat-code-support-window.md\n")
		return 1
	}
	return 0
}

// readRegistry reads scripts/release-lines.txt; exists is false when the tree
// has none. The returned registry carries only the raw bytes.
func readRegistry(root string) (registry, bool, error) {
	data, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(linesFile)))
	if errors.Is(err, fs.ErrNotExist) {
		return registry{}, false, nil
	}
	if err != nil {
		return registry{}, false, err
	}
	return registry{raw: data}, true, nil
}

func readSites(root string) ([]site, []problem, error) {
	data, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(sitesFile)))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, []problem{{sitesFile, 0, "", "missing: the list of known compatibility sites must exist (it may hold only comments)"}}, nil
	}
	if err != nil {
		return nil, nil, err
	}
	sites, problems := parseSites(sitesFile, data)
	return sites, problems, nil
}

// scanTree returns the markers in every tracked Go and shell file, outside
// testdata directories.
func scanTree(root string) ([]marker, error) {
	out, err := git(root, "ls-files", "-z")
	if err != nil {
		return nil, err
	}
	var markers []marker
	for _, path := range strings.Split(strings.TrimRight(string(out), "\x00"), "\x00") {
		if path == "" || inTestdata(path) {
			continue
		}
		ext := filepath.Ext(path)
		if ext != ".go" && ext != ".sh" && ext != "" {
			continue
		}
		full := filepath.Join(root, filepath.FromSlash(path))
		info, err := os.Lstat(full)
		if errors.Is(err, fs.ErrNotExist) {
			continue // deleted in the working tree, not yet staged
		}
		if err != nil {
			return nil, err
		}
		if !info.Mode().IsRegular() {
			continue // a symlink or a submodule
		}
		src, err := os.ReadFile(full)
		if err != nil {
			return nil, err
		}
		switch {
		case ext == ".go":
			m, err := scanGo(path, src)
			if err != nil {
				return nil, err
			}
			markers = append(markers, m...)
		case isShell(path, src):
			markers = append(markers, scanShell(path, src)...)
		}
	}
	return markers, nil
}

func inTestdata(path string) bool {
	for _, part := range strings.Split(path, "/") {
		if part == "testdata" {
			return true
		}
	}
	return false
}

// printPreview lists the markers that registering l would expire and that
// have not expired already.
func printPreview(w io.Writer, reg registry, regExists bool, l releaseLine, markers []marker) {
	if !regExists || reg.building == "" {
		fmt.Fprintf(w, "preview %s: no valid %s, nothing to compute\n", l, linesFile)
		return
	}
	now, _ := reg.oldest()
	next := reg.with(l)
	after, ok := next.oldest()
	if !ok {
		return
	}
	var buf bytes.Buffer
	n := 0
	for _, m := range markers {
		if !m.ok || !reg.registered(m.until) || m.until.less(now) || !m.until.less(after) {
			continue
		}
		n++
		fmt.Fprintf(&buf, "  %s:%d: %s\n", m.file, m.line, m.text)
	}
	fmt.Fprintf(w, "preview %s: the window becomes %s; %d markers would expire\n%s", l, next.window(), n, buf.String())
}
