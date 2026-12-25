package outbound

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// unmarkedReaders are the outbound clients that may send without a
// transport that marks the request's write ledger (SafeTransport, or
// rpccontext.MarkingTransport): with no client handed in they fall back on
// net/http's own. That is safe only while they send nothing that changes
// anything, so each must build reads alone (ADR 0147 decision 3 B: every
// outbound call that is not a read is marked before it is sent).
var unmarkedReaders = []string{"../modelmeta", "../distribution"}

// A client on the list that starts building a request that is not a read
// fails here: wrap its transport first, then take it off the list.
func TestClientsWithoutAMarkingTransportSendOnlyReads(t *testing.T) {
	for _, dir := range unmarkedReaders {
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatal(err)
		}
		requests := 0
		for _, e := range entries {
			name := e.Name()
			if e.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
				continue
			}
			path := filepath.Join(dir, name)
			fset := token.NewFileSet()
			file, err := parser.ParseFile(fset, path, nil, 0)
			if err != nil {
				t.Fatal(err)
			}
			ast.Inspect(file, func(n ast.Node) bool {
				call, ok := n.(*ast.CallExpr)
				if !ok {
					return true
				}
				sel, ok := call.Fun.(*ast.SelectorExpr)
				if !ok {
					return true
				}
				switch sel.Sel.Name {
				case "NewRequest", "NewRequestWithContext":
					requests++
					method := call.Args[0]
					if sel.Sel.Name == "NewRequestWithContext" {
						method = call.Args[1]
					}
					if m, ok := method.(*ast.SelectorExpr); !ok || (m.Sel.Name != "MethodGet" && m.Sel.Name != "MethodHead") {
						t.Errorf("%s: a request whose method is not http.MethodGet or http.MethodHead", fset.Position(call.Pos()))
					}
				case "Post", "PostForm":
					t.Errorf("%s: %s sends a request that is not a read", fset.Position(call.Pos()), sel.Sel.Name)
				}
				return true
			})
		}
		if requests == 0 {
			t.Errorf("%s builds no request: the scan no longer sees it", dir)
		}
	}
}
