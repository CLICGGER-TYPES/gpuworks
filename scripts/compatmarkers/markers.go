package main

import (
	"bytes"
	"go/ast"
	"go/parser"
	"go/token"
	"regexp"
	"strings"
)

// markerPrefix starts every comment the check reads as a marker. A comment
// that starts with it and does not parse is a failure, never ignored.
const markerPrefix = "compat:"

// markerText is a well-formed marker: the latest release line that still
// depends on the code, then optionally a note on which peers rely on it.
var markerText = regexp.MustCompile(`^compat: until (v[0-9]{2}\.` + lineSeq + `)(?:\s.*)?$`)

// marker is one comment that starts with markerPrefix.
type marker struct {
	file string
	line int
	text string
	// until is the marker's release line; ok is false when the text is not
	// a well-formed marker.
	until releaseLine
	ok    bool
}

func newMarker(file string, line int, text string) marker {
	m := marker{file: file, line: line, text: text}
	if sub := markerText.FindStringSubmatch(text); sub != nil {
		m.until, m.ok = parseLine(sub[1])
	}
	return m
}

// commentLine is one line of comment text with its file line.
type commentLine struct {
	line int
	text string
}

// goCommentLines splits a Go comment into its lines, without the comment
// markers and surrounding blanks.
func goCommentLines(fset *token.FileSet, c *ast.Comment) []commentLine {
	line := fset.Position(c.Slash).Line
	if body, ok := strings.CutPrefix(c.Text, "//"); ok {
		return []commentLine{{line, strings.TrimSpace(body)}}
	}
	body := strings.TrimSuffix(strings.TrimPrefix(c.Text, "/*"), "*/")
	var out []commentLine
	for i, l := range strings.Split(body, "\n") {
		l = strings.TrimSpace(l)
		l = strings.TrimSpace(strings.TrimPrefix(l, "*"))
		out = append(out, commentLine{line + i, l})
	}
	return out
}

func markersIn(fset *token.FileSet, file string, groups ...*ast.CommentGroup) []marker {
	var out []marker
	for _, g := range groups {
		if g == nil {
			continue
		}
		for _, c := range g.List {
			for _, l := range goCommentLines(fset, c) {
				if strings.HasPrefix(l.text, markerPrefix) {
					out = append(out, newMarker(file, l.line, l.text))
				}
			}
		}
	}
	return out
}

// goFile is a parsed Go source file.
type goFile struct {
	fset *token.FileSet
	file *ast.File
}

func parseGo(name string, src []byte) (goFile, error) {
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, name, src, parser.ParseComments|parser.SkipObjectResolution)
	return goFile{fset, f}, err
}

// scanGo returns every marker in a Go file's comments.
func scanGo(name string, src []byte) ([]marker, error) {
	if !bytes.Contains(src, []byte(markerPrefix)) {
		return nil, nil
	}
	g, err := parseGo(name, src)
	if err != nil {
		return nil, err
	}
	return markersIn(g.fset, name, g.file.Comments...), nil
}

// receiverName is a method receiver's type name, without pointer or type
// parameters.
func receiverName(recv *ast.FieldList) string {
	if recv == nil || len(recv.List) == 0 {
		return ""
	}
	t := recv.List[0].Type
	for {
		switch x := t.(type) {
		case *ast.StarExpr:
			t = x.X
		case *ast.IndexExpr:
			t = x.X
		case *ast.IndexListExpr:
			t = x.X
		case *ast.Ident:
			return x.Name
		default:
			return ""
		}
	}
}

// goDecl finds the declaration name in a Go file (a function, a method as
// Type.Method, a type, or one constant or variable, alone or in a group) and
// returns the markers in its doc comment. A grouped constant or variable
// carries its own doc comment; a declaration that is not in parentheses may
// carry it on the keyword.
func (g goFile) goDecl(name string) (markers []marker, found bool) {
	file := g.fset.File(g.file.Pos()).Name()
	for _, d := range g.file.Decls {
		switch d := d.(type) {
		case *ast.FuncDecl:
			full := d.Name.Name
			if r := receiverName(d.Recv); r != "" {
				full = r + "." + full
			}
			if full == name {
				return markersIn(g.fset, file, d.Doc), true
			}
		case *ast.GenDecl:
			for _, s := range d.Specs {
				var names []*ast.Ident
				var doc *ast.CommentGroup
				switch s := s.(type) {
				case *ast.TypeSpec:
					names, doc = []*ast.Ident{s.Name}, s.Doc
				case *ast.ValueSpec:
					names, doc = s.Names, s.Doc
				}
				for _, id := range names {
					if id.Name != name {
						continue
					}
					groups := []*ast.CommentGroup{doc}
					if !d.Lparen.IsValid() {
						groups = append(groups, d.Doc)
					}
					return markersIn(g.fset, file, groups...), true
				}
			}
		}
	}
	return nil, false
}

// shellCommentLines returns a shell file's whole-line comments (a "#" that
// starts the line, not a "#!" interpreter line).
func shellCommentLines(src []byte) []commentLine {
	var out []commentLine
	for i, raw := range strings.Split(string(src), "\n") {
		t := strings.TrimSpace(raw)
		if !strings.HasPrefix(t, "#") || strings.HasPrefix(t, "#!") {
			continue
		}
		out = append(out, commentLine{i + 1, strings.TrimSpace(strings.TrimLeft(t, "#"))})
	}
	return out
}

// scanShell returns every marker in a shell file's whole-line comments.
func scanShell(name string, src []byte) []marker {
	var out []marker
	for _, l := range shellCommentLines(src) {
		if strings.HasPrefix(l.text, markerPrefix) {
			out = append(out, newMarker(name, l.line, l.text))
		}
	}
	return out
}

// shellDecl finds a shell function (`name()`, `function name`) or variable
// assignment (`name=`, optionally after readonly, export or local) and
// returns the markers in the comment lines directly above it.
func shellDecl(file string, src []byte, name string) (markers []marker, found bool) {
	q := regexp.QuoteMeta(name)
	decl := regexp.MustCompile(`^\s*(?:(?:function\s+` + q + `\b)|(?:` + q + `\s*\(\s*\))|(?:(?:readonly\s+|export\s+|local\s+)?` + q + `=))`)
	lines := strings.Split(string(src), "\n")
	for i, l := range lines {
		if !decl.MatchString(l) {
			continue
		}
		for j := i - 1; j >= 0; j-- {
			t := strings.TrimSpace(lines[j])
			if !strings.HasPrefix(t, "#") || strings.HasPrefix(t, "#!") {
				break
			}
			if text := strings.TrimSpace(strings.TrimLeft(t, "#")); strings.HasPrefix(text, markerPrefix) {
				markers = append(markers, newMarker(file, j+1, text))
			}
		}
		return markers, true
	}
	return nil, false
}
