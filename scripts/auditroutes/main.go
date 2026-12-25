// Command auditroutes counts the routes that leave no audit event and compares
// their names with the baseline commit (docs/adr/0104-audit-events.md decision
// 4). A count alone would let one route be covered while another is added
// uncovered; with the names, a route that is new on a pending list always
// fails, and one that is new on an exempt list, or whose exemption allows
// something else than before, needs a record in scripts/arch-constraints.md.
// So does a read that is no longer audited. A record counts only in the change
// that adds it: one the baseline already has was for something else.
//
// A list is found at the baseline by the name of its variable, wherever its
// file was. One that is nowhere there counts as empty, unless the baseline is
// from before the budgets.
//
//	go run ./scripts/auditroutes -count pending    # the routes that do not record yet
//	go run ./scripts/auditroutes -count exempt     # the routes that never will
//	go run ./scripts/auditroutes -baseline <commit> # compare this tree with a commit
//
// scripts/check_architecture.sh runs all three. The lists themselves are held to
// the routes by TestEveryWriteRouteAppendsAuditEvent,
// TestEveryGetIsAuditedOrSaysWhyNot and TestMemberRouteSourcesAreClassified.
package main

import (
	"bytes"
	"errors"
	"flag"
	"fmt"
	"go/ast"
	"go/format"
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

const (
	recordsFile = "scripts/arch-constraints.md"
	budgetsFile = "scripts/arch-constraints.txt"
	// sourceDir is where the lists are, at the baseline too.
	sourceDir = "internal/server"
)

const (
	pending = "pending"
	exempt  = "exempt"
	audited = "audited" // reads that are audited all the same; not counted
)

// budgetKeys are the budgets that came with the lists of a kind.
var budgetKeys = map[string]string{pending: "audit_routes_pending", exempt: "audit_exempt_routes", audited: "audit_routes_pending"}

// routeList is a package-level variable whose string literals are routes: the
// elements of a slice, or the keys of a map.
type routeList struct{ kind, file, name string }

var lists = []routeList{
	{pending, "internal/server/api/audit_routes_pending_test.go", "auditRoutesPending"},
	{pending, "internal/server/app/member_route_audit_pending_test.go", "memberRoutesPending"},
	{exempt, "internal/server/api/audit_exempt.go", "auditExemptRoutes"},
	{exempt, "internal/server/app/member_route_audit_test.go", "memberProtocolRoutes"},
	{exempt, "internal/server/api/audit_gets_test.go", "auditUnrecordedGets"},
	{audited, "internal/server/api/audit_gets_test.go", "auditedReads"},
	{audited, "internal/server/api/audit_gets_test.go", "auditedGets"},
}

// entry is one route of a list and what it says beside its reason: field name
// to source text, for an entry that is a struct.
type entry struct {
	route  string
	fields map[string]string
}

func routesOf(entries []entry) []string {
	out := make([]string, len(entries))
	for i, e := range entries {
		out[i] = e.route
	}
	return out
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
	base, err := readBaseline(root, baseline)
	if err != nil {
		fmt.Fprintf(stderr, "auditroutes: %v\n", err)
		return 2
	}
	failures := 0
	for _, l := range lists {
		failures += l.compare(root, base, base.newRecords(string(recorded)), stdout, stderr)
	}
	if failures > 0 {
		return 1
	}
	return 0
}

// baselineTree is what the comparison reads of the baseline commit.
type baselineTree struct{ root, commit, records, budgets string }

func readBaseline(root, commit string) (baselineTree, error) {
	b := baselineTree{root: root, commit: commit}
	for file, into := range map[string]*string{recordsFile: &b.records, budgetsFile: &b.budgets} {
		if out, err := git(root, "ls-tree", "--name-only", commit, "--", file); err != nil || len(out) == 0 {
			if err != nil {
				return b, err
			}
			continue
		}
		text, err := git(root, "show", commit+":"+file)
		if err != nil {
			return b, err
		}
		*into = string(text)
	}
	return b, nil
}

// newRecords are the lines of records that the baseline does not have.
func (b baselineTree) newRecords(records string) string {
	had := strings.Split(b.records, "\n")
	return strings.Join(slices.DeleteFunc(strings.Split(records, "\n"), func(line string) bool {
		return slices.Contains(had, line)
	}), "\n")
}

// list is l at the baseline; known is false when the baseline is from before
// the budget of l.
func (b baselineTree) list(l routeList) (entries []entry, known bool, err error) {
	out, err := git(b.root, "grep", "-l", "-E", "^var "+l.name+"( |$)", b.commit, "--", sourceDir)
	var exit *exec.ExitError
	if err != nil && (!errors.As(err, &exit) || exit.ExitCode() != 1) {
		return nil, true, err
	}
	files := strings.Fields(string(out))
	switch len(files) {
	case 0:
		return nil, regexp.MustCompile("(?m)^" + budgetKeys[l.kind] + "\\s").MatchString(b.budgets), nil
	case 1:
	default:
		return nil, true, fmt.Errorf("%s is declared in several files: %s", l.name, strings.Join(files, ", "))
	}
	source, err := git(b.root, "show", files[0])
	if err != nil {
		return nil, true, err
	}
	entries, err = l.parse(source)
	return entries, true, err
}

// compare is how many failures l has against the baseline; records are the
// lines this change added.
func (l routeList) compare(root string, base baselineTree, records string, stdout, stderr io.Writer) int {
	fail := func(format string, args ...any) int {
		fmt.Fprintf(stderr, "  FAIL: "+format+"\n", args...)
		return 1
	}
	before, known, err := base.list(l)
	if err != nil {
		return fail("at the baseline, %v", err)
	}
	now, err := l.here(root)
	if err != nil {
		return fail("%v; a list that moves takes its entry in scripts/auditroutes with it", err)
	}
	if !known {
		fmt.Fprintf(stdout, "  NOTE: the baseline is from before the budget %s; the names of %s are not compared\n", budgetKeys[l.kind], l.name)
		return 0
	}
	const add = "add this line under audit_exempt_routes in " + recordsFile
	failures := 0
	if l.kind == audited {
		for _, was := range before {
			if !slices.Contains(routesOf(now), was.route) && !recordOf("不再审计", was.route).MatchString(records) {
				failures += fail("%q is no longer on %s; %s:\n    - 不再审计 `%s`（GWKS-<number>）：<reason>", was.route, l.name, add, was.route)
			}
		}
	} else {
		for _, e := range now {
			at := slices.Index(routesOf(before), e.route)
			switch {
			case l.kind == pending && at < 0:
				failures += fail("%q is new on %s: a new route records its audit event, and shows it in the coverage test", e.route, l.name)
			case l.kind == pending || recordOf("豁免", e.route).MatchString(records):
			case at < 0:
				failures += fail("%q is new on %s without a record; %s:\n    - 豁免 `%s`（GWKS-<number>）：<reason>", e.route, l.name, add, e.route)
			default:
				if changed := e.changedFrom(before[at]); len(changed) != 0 {
					failures += fail("the exemption of %q on %s changed its %s without a record; %s:\n    - 豁免 `%s`（GWKS-<number>）：<reason>",
						e.route, l.name, strings.Join(changed, ", "), add, e.route)
				}
			}
		}
	}
	if failures == 0 {
		fmt.Fprintf(stdout, "  ok: %s has no change without its reason (%d routes)\n", l.name, len(now))
	}
	return failures
}

// changedFrom are the fields of e that say something else than those of was.
// Its reason may be reworded, and a field may go away: without it the exemption
// allows less.
func (e entry) changedFrom(was entry) []string {
	var out []string
	for name, value := range e.fields {
		if name != "reason" && was.fields[name] != value {
			out = append(out, name)
		}
	}
	slices.Sort(out)
	return out
}

// recordOf matches the line that records why route became exempt, or is no
// longer audited.
func recordOf(what, route string) *regexp.Regexp {
	return regexp.MustCompile("(?m)^- " + what + " `" + regexp.QuoteMeta(route) + "`（GWKS-[0-9]+）：[^\\s<]")
}

func (l routeList) here(root string) ([]entry, error) {
	source, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(l.file)))
	if err != nil {
		return nil, err
	}
	return l.parse(source)
}

// parse is the routes of l in source. An entry that is not a string literal is
// an error: it could not be compared by name.
func (l routeList) parse(source []byte) ([]entry, error) {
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

func (l routeList) entries(literal *ast.CompositeLit) ([]entry, error) {
	out := make([]entry, 0, len(literal.Elts))
	for _, element := range literal.Elts {
		var e entry
		if pair, ok := element.(*ast.KeyValueExpr); ok {
			element = pair.Key
			if value, ok := pair.Value.(*ast.CompositeLit); ok {
				fields, err := literalFields(value)
				if err != nil {
					return nil, fmt.Errorf("%s: entry %d of %s %w", l.file, len(out)+1, l.name, err)
				}
				e.fields = fields
			}
		}
		lit, ok := element.(*ast.BasicLit)
		if !ok || lit.Kind != token.STRING {
			return nil, fmt.Errorf("%s: entry %d of %s is not a string literal", l.file, len(out)+1, l.name)
		}
		route, err := strconv.Unquote(lit.Value)
		if err != nil {
			return nil, err
		}
		e.route = route
		out = append(out, e)
	}
	return out, nil
}

// literalFields are the fields of a struct literal as source text. A list is
// written out, so that it cannot change without its entry.
func literalFields(value *ast.CompositeLit) (map[string]string, error) {
	fields := map[string]string{}
	for _, element := range value.Elts {
		pair, ok := element.(*ast.KeyValueExpr)
		if !ok {
			return nil, errors.New("does not name its fields")
		}
		written := true
		ast.Inspect(pair.Value, func(n ast.Node) bool {
			switch n := n.(type) {
			case nil, *ast.BasicLit, *ast.ArrayType:
			case *ast.CompositeLit:
				for _, item := range n.Elts {
					_, literal := item.(*ast.BasicLit)
					written = written && literal
				}
			case *ast.Ident:
			default:
				written = false
			}
			return true
		})
		var text bytes.Buffer
		if err := format.Node(&text, token.NewFileSet(), pair.Value); err != nil {
			return nil, err
		}
		name := fmt.Sprint(pair.Key)
		if !written {
			return nil, fmt.Errorf("has a %s that is not written out", name)
		}
		fields[name] = text.String()
	}
	return fields, nil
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
