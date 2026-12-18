//go:build linux && dqlite

package app

import (
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// materialPassStepFiles are the files of a replication pass's own steps: the
// pass, its transfers and publication, the probe, the restart and periodic
// self-checks, and the sender's view of the member list.
var materialPassStepFiles = []string{
	"material_replication.go",
	"material_replication_batch.go",
	"material_replication_cycle.go",
	"material_replication_membership.go",
	"material_replication_restart.go",
	"material_replication_wait.go",
	"material_sender_members.go",
	"../store/material_manifest.go",
}

// untypedMaterialPassFailures is every failure those steps build without a
// type or a wrapped cause, so that materialPassOutcomeOf finds it
// unclassified and it closes the member. Each one is decided here, with why
// closing is right. A new one fails TestEveryUntypedFailureOfAPassStepIsDecided
// until it either gets a type that the outcome set decides, or a row here:
// a member list that changes during a step is the next pass's work, never
// one of these (ADR 0095 decision 16).
var untypedMaterialPassFailures = map[string]string{
	"material receipt does not match inventory size":                  "a peer acknowledged other bytes than were sent",
	"published material manifest differs from current sender":         "this member's own publication names another key or cluster",
	"local material origin did not stabilize after registration":      "this member's own origin is not in the list after it registered it",
	"material restart inventory differs from published bytes":         "this member's bytes differ from its own publication",
	"material restart requires the current source and peers":          "the check was started without this member in its list",
	"material restart membership differs from observation":            "the grant returned no revision, so it observed no list",
	"material restart pointer differs from current source":            "this member's own publication names another key or cluster",
	"local %s material is unavailable: %v":                            "a file this member is sending is gone from its disk",
	"periodic material check observed a different installed manifest": "the installed manifest is not this member's publication",
	"material replication requires a local member identity":           "this member has no identity to replicate with",
	"material replication requires the local live member":             "this member has no live database route",
	"material replication requires a parsed local certificate":        "this member's certificate does not parse",
	"local material sender differs from live membership":              "this member's route ID holds another key: it is gone from the list",
	"material source has no local HTTPS identity":                     "this member has no origin of its own to register",
	"material manifest requires a source, digest and size":            "the publication was built without its inputs",
	"material manifest source is not a live admitted member":          "this member is gone from the list",
	"material manifest lists a verified peer twice":                   "the pass verified one peer twice",
	"material manifest source bytes are unavailable":                  "this member's manifest is gone from its disk",
	"material manifest source size differs":                           "this member's manifest changed on its disk",
	"material manifest lacks a matching remote receipt":               "a verified peer has no receipt for these bytes",
}

// GWKS-453 review: the outcome set decided its constants, but a failure a
// step built with errors.New fell silently into unclassified and closed the
// member; two list changes inside a pass did exactly that. Every such
// failure of a pass's own steps is now listed and decided, and a new one
// fails here. Sentinels declared at package level are not listed: the
// outcome set classifies them by identity.
func TestEveryUntypedFailureOfAPassStepIsDecided(t *testing.T) {
	found := map[string]string{}
	fset := token.NewFileSet()
	for _, name := range materialPassStepFiles {
		file, err := parser.ParseFile(fset, filepath.FromSlash(name), nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, decl := range file.Decls {
			if _, ok := decl.(*ast.FuncDecl); !ok {
				continue
			}
			ast.Inspect(decl, func(node ast.Node) bool {
				call, ok := node.(*ast.CallExpr)
				if !ok || len(call.Args) == 0 {
					return true
				}
				selector, ok := call.Fun.(*ast.SelectorExpr)
				if !ok {
					return true
				}
				pkg, ok := selector.X.(*ast.Ident)
				if !ok || !(pkg.Name == "errors" && selector.Sel.Name == "New" || pkg.Name == "fmt" && selector.Sel.Name == "Errorf") {
					return true
				}
				literal, ok := call.Args[0].(*ast.BasicLit)
				if !ok {
					t.Errorf("%s: %s.%s with a format that is not a literal", fset.Position(call.Pos()), pkg.Name, selector.Sel.Name)
					return true
				}
				format, err := strconv.Unquote(literal.Value)
				if err != nil {
					t.Fatal(err)
				}
				if strings.Contains(format, "%w") {
					return true
				}
				found[format] = fset.Position(call.Pos()).String()
				return true
			})
		}
	}
	for format, at := range found {
		if _, decided := untypedMaterialPassFailures[format]; !decided {
			t.Errorf("%s: %q closes the member as unclassified and is not decided: give it a type the outcome set decides, or a row in untypedMaterialPassFailures", at, format)
		}
	}
	for format := range untypedMaterialPassFailures {
		if _, ok := found[format]; !ok {
			t.Errorf("decided failure %q is no longer built by a pass step: remove its row", format)
		}
	}
	for _, failure := range []string{"material member %d changed during manifest transfer", "material manifest verified peer differs from live membership", "material manifest needs another live member", "live material member %d has no HTTPS origin", "material restart phase or pointer changed"} {
		if _, decided := untypedMaterialPassFailures[failure]; decided {
			t.Errorf("%q is a classified transition and must not close as unclassified (decision 16)", failure)
		}
	}
}
