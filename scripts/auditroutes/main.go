// Command auditroutes counts the routes that leave no audit event and compares
// their names with the baseline commit (docs/adr/0104-audit-events.md decision
// 4). A count alone would let one route be covered while another is added
// uncovered; with the names, a route that is new on a pending list always
// fails, and one that is new on an exempt list needs its reason recorded in
// scripts/arch-constraints.md.
//
//	go run ./scripts/auditroutes -count pending    # the routes that do not record yet
//	go run ./scripts/auditroutes -count exempt     # the routes that never will
//	go run ./scripts/auditroutes -baseline <commit> # compare this tree with a commit
//
// scripts/check_architecture.sh runs all three. The lists themselves are held to
// the routes by TestEveryWriteRouteAppendsAuditEvent and
// TestMemberRouteSourcesAreClassified.
package main

import (
	"bytes"
	"errors"
	"flag"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

const recordsFile = "scripts/arch-constraints.md"

const (
	pending = "pending"
	exempt  = "exempt"
)

// routeList is a package-level variable whose string literals are routes: the
// elements of a slice, or the keys of a map.
type routeList struct{ kind, file, name string }

var lists = []routeList{
	{pending, "internal/server/api/audit_routes_pending_test.go", "auditRoutesPending"},
	{pending, "internal/server/app/member_route_audit_pending_test.go", "memberRoutesPending"},
	{exempt, "internal/server/api/audit_exempt.go", "auditExemptRoutes"},
	{exempt, "internal/server/app/member_route_audit_test.go", "memberProtocolRoutes"},
}

func main() {
	root := flag.String("root", ".", "repository root")
	count := flag.String("count", "", "print how many routes are "+pending+" or "+exempt)
	baseline := flag.String("baseline", "", "the commit to compare the lists with")
	flag.Parse()
	os.Exit(run(*root, *count, *baseline, os.Stdout, os.Stderr))
}

// run returns the exit code: 0 clean, 1 with failures, 2 when the check itself
// could not run.
func run(root, count, baseline string, stdout, stderr io.Writer) int {
	if count != pending && count != exempt && (count != "" || baseline == "") {
		fmt.Fprintf(stderr, "auditroutes: use -count %s, -count %s or -baseline <commit>\n", pending, exempt)
		return 2
	}
	if count != "" {
		n := 0
		for _, l := range lists {
			if l.kind != count {
				continue
			}
			routes, err := l.here(root)
			if err != nil {
				fmt.Fprintf(stderr, "auditroutes: %v\n", err)
				return 1
			}
			n += len(routes)
		}
		fmt.Fprintln(stdout, n)
		return 0
	}
	if _, err := git(root, "cat-file", "-e", baseline+"^{commit}"); err != nil {
		fmt.Fprintf(stderr, "auditroutes: %v\n", err)
		return 2
	}
	recorded, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(recordsFile)))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		fmt.Fprintf(stderr, "auditroutes: %v\n", err)
		return 2
	}
	failures := 0
	for _, l := range lists {
		failures += l.compare(root, baseline, string(recorded), stdout, stderr)
	}
	if failures > 0 {
		return 1
	}
	return 0
}

// compare is how many failures l has against the baseline.
func (l routeList) compare(root, baseline, records string, stdout, stderr io.Writer) int {
	fail := func(format string, args ...any) int {
		fmt.Fprintf(stderr, "  FAIL: "+format+"\n", args...)
		return 1
	}
	source, err := git(root, "show", baseline+":"+l.file)
	if err != nil {
		if out, treeErr := git(root, "ls-tree", "--name-only", baseline, "--", l.file); treeErr != nil || len(out) != 0 {
			return fail("%s at the baseline cannot be read: %v", l.file, err)
		}
		fmt.Fprintf(stdout, "  NOTE: the baseline has no %s; the names of %s are not compared\n", l.file, l.name)
		return 0
	}
	before, err := l.parse(source)
	if err != nil {
		return fail("at the baseline, %v", err)
	}
	now, err := l.here(root)
	if err != nil {
		return fail("%v; the baseline has it, so it may not move or go away without a change of scripts/auditroutes", err)
	}
	failures := 0
	for _, route := range now {
		switch {
		case slices.Contains(before, route):
		case l.kind == pending:
			failures += fail("%q is new on %s: a new route records its audit event, and shows it in the coverage test", route, l.name)
		case !recordOf(route).MatchString(records):
			failures += fail("%q is new on %s without a record; add this line under audit_exempt_routes in %s:\n    - 豁免 `%s`（GWKS-<number>）：<reason>", route, l.name, recordsFile, route)
		}
	}
	if failures == 0 {
		fmt.Fprintf(stdout, "  ok: no route is new on %s without a reason (%d routes)\n", l.name, len(now))
	}
	return failures
}

// recordOf matches the line that records why route became exempt.
func recordOf(route string) *regexp.Regexp {
	return regexp.MustCompile("(?m)^- 豁免 `" + regexp.QuoteMeta(route) + "`（GWKS-[0-9]+）：[^\\s<]")
}

func (l routeList) here(root string) ([]string, error) {
	source, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(l.file)))
	if err != nil {
		return nil, err
	}
	return l.parse(source)
}

// parse is the routes of l in source. An entry that is not a string literal is
// an error: it could not be compared by name.
func (l routeList) parse(source []byte) ([]string, error) {
	file, err := parser.ParseFile(token.NewFileSet(), l.file, source, parser.SkipObjectResolution)
	if err != nil {
		return nil, err
	}
	for _, decl := range file.Decls {
		gen, ok := decl.(*ast.GenDecl)
		if !ok || gen.Tok != token.VAR {
			continue
		}
		for _, spec := range gen.Specs {
			value := spec.(*ast.ValueSpec)
			if len(value.Names) != 1 || value.Names[0].Name != l.name {
				continue
			}
			if len(value.Values) != 1 {
				return nil, fmt.Errorf("%s: %s is not one literal list", l.file, l.name)
			}
			literal, ok := value.Values[0].(*ast.CompositeLit)
			if !ok {
				return nil, fmt.Errorf("%s: %s is not one literal list", l.file, l.name)
			}
			return l.entries(literal)
		}
	}
	return nil, fmt.Errorf("%s: no variable %s", l.file, l.name)
}

func (l routeList) entries(literal *ast.CompositeLit) ([]string, error) {
	routes := make([]string, 0, len(literal.Elts))
	for _, element := range literal.Elts {
		if pair, ok := element.(*ast.KeyValueExpr); ok {
			element = pair.Key
		}
		lit, ok := element.(*ast.BasicLit)
		if !ok || lit.Kind != token.STRING {
			return nil, fmt.Errorf("%s: entry %d of %s is not a string literal", l.file, len(routes)+1, l.name)
		}
		route, err := strconv.Unquote(lit.Value)
		if err != nil {
			return nil, err
		}
		routes = append(routes, route)
	}
	return routes, nil
}

func git(root string, args ...string) ([]byte, error) {
	cmd := exec.Command("git", append([]string{"-C", root}, args...)...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}
	return out, nil
}
