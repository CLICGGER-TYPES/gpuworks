package store

import (
	"database/sql"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"strings"
	"testing"

	"gorm.io/gorm"
)

func TestReplicatedReadOnlyPoolRefusesWritesAndAllowsReads(t *testing.T) {
	st := replicatedOnSQLite(t)
	raw, err := st.db.DB()
	if err != nil {
		t.Fatal(err)
	}
	readDB, err := bindReplicated(&replicatedWriterPool{DB: raw, readOnly: true, guard: st.writerGuard})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.db.Exec("INSERT INTO things (n) VALUES (42)").Error; err != nil {
		t.Fatal(err)
	}
	var count int64
	if err := readDB.Raw("SELECT count(*) FROM things").Scan(&count).Error; err != nil || count != 1 {
		t.Fatalf("read pool SELECT = %d, %v; want 1", count, err)
	}
	if err := readDB.Transaction(func(tx *gorm.DB) error {
		return tx.Raw("SELECT count(*) FROM things").Scan(&count).Error
	}, &sql.TxOptions{ReadOnly: true}); err != nil || count != 1 {
		t.Fatalf("read pool read-only tx = %d, %v; want 1", count, err)
	}
	if err := readDB.Exec("INSERT INTO things (n) VALUES (99)").Error; !errors.Is(err, errWriteNeedsTransaction) {
		t.Fatalf("read pool Exec = %v, want errWriteNeedsTransaction", err)
	}
	if err := readDB.Transaction(func(tx *gorm.DB) error {
		return tx.Exec("INSERT INTO things (n) VALUES (99)").Error
	}); !errors.Is(err, errWriteNeedsTransaction) {
		t.Fatalf("read pool write tx = %v, want errWriteNeedsTransaction", err)
	}
	var returned int
	if err := readDB.Raw("INSERT INTO things (n) VALUES (99) RETURNING n").Scan(&returned).Error; !errors.Is(err, errWriteNeedsTransaction) {
		t.Fatalf("read pool write Query = %v, want errWriteNeedsTransaction", err)
	}
}

// Every transaction opened on a read-only pool (Store.reader(),
// TenantStore.reader(), ExtensionTables.reader, Store.readDB, Store.ReadDB(),
// Store.readinessDB, Store.readinessHandle(), Store.ReadinessDB()) must pass
// &sql.TxOptions{ReadOnly: true}. On replicated dqlite builds the dedicated
// read pools run through replicatedWriterPool{readOnly: true}, whose BeginTx
// rejects any transaction without ReadOnly: true with errWriteNeedsTransaction.
func TestStoreReaderTransactionsSpecifyReadOnly(t *testing.T) {
	paths, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	var violations []string
	var checked int
	for _, p := range paths {
		if strings.HasSuffix(p, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, p, nil, parser.SkipObjectResolution)
		if err != nil {
			t.Fatal(err)
		}
		found, v := findNonReadOnlyReaderTxCalls(fset, f)
		checked += found
		violations = append(violations, v...)
	}
	if checked == 0 {
		t.Fatal("found zero reader transaction calls; AST matcher is out of sync")
	}
	for _, v := range violations {
		t.Error(v)
	}

	// Self-test: the AST guard catches missing or false ReadOnly options across
	// direct calls, helper wrappers, readiness pools, var/multi-return aliases,
	// if/else merges, and capturing closures, without false positives on
	// sibling-block shadowing, parameter shadowing, or ReadOnly: true calls.
	const sample = `package store
func badCases() {
	_ = s.reader().Transaction(fn)
	_ = s.reader().WithContext(ctx).Transaction(fn, &sql.TxOptions{ReadOnly: false})
	_ = t.reader.Transaction(fn)
	_ = s.readDB.Begin()
	db := s.reader()
	_ = db.WithContext(ctx).Transaction(fn)
	var vdb = s.reader()
	_ = vdb.Transaction(fn)
	raw, err := s.reader().DB()
	_ = err
	_ = raw.Begin()
	_ = acrossTenants(s.reader()).db.Transaction(fn)
	_ = markTenant(s.reader(), id).Transaction(fn)
	_ = s.readinessHandle().Transaction(fn)
	_ = s.ReadDB().Transaction(fn)
	_ = s.readinessDB.Begin()
	_ = s.ReadinessDB().BeginTx(ctx, nil)
}

func ifElseReaderOrWriter() {
	var db *gorm.DB
	if cond {
		db = s.reader()
	} else {
		db = s.db
	}
	_ = db.Transaction(fn)
}

func closureCapturesReader() {
	db := s.reader()
	_ = func() error {
		return db.Transaction(fn)
	}
}

func siblingShadow() {
	if cond {
		db := s.reader()
		_ = db
	}
	db := s.db
	_ = db.Transaction(fn)
}

func outerWriterInnerShadow() {
	db := s.db
	if cond {
		db := s.reader()
		_ = db.Transaction(fn, &sql.TxOptions{ReadOnly: true})
	}
	_ = db.Transaction(fn)
}

func closureShadowsParam() {
	db := s.reader()
	_ = func(db *gorm.DB) error {
		return db.Transaction(fn)
	}
	_ = db.Transaction(fn, &sql.TxOptions{ReadOnly: true})
}

func validReads() {
	db := s.reader()
	_ = s.reader().Transaction(fn, &sql.TxOptions{ReadOnly: true})
	_ = t.reader.Transaction(fn, &sql.TxOptions{ReadOnly: true})
	_ = db.Transaction(fn, &sql.TxOptions{ReadOnly: true})
	_ = s.db.Transaction(fn)
}
`
	sampleFset := token.NewFileSet()
	sampleFile, err := parser.ParseFile(sampleFset, "sample.go", sample, parser.SkipObjectResolution)
	if err != nil {
		t.Fatal(err)
	}
	_, sampleViolations := findNonReadOnlyReaderTxCalls(sampleFset, sampleFile)
	if len(sampleViolations) != 15 {
		t.Fatalf("self-test violations = %d, want 15:\n%s", len(sampleViolations), strings.Join(sampleViolations, "\n"))
	}
}

type readerTxScanner struct {
	fset       *token.FileSet
	checked    int
	violations []string
}

func findNonReadOnlyReaderTxCalls(fset *token.FileSet, f *ast.File) (int, []string) {
	sc := &readerTxScanner{fset: fset}
	for _, decl := range f.Decls {
		switch d := decl.(type) {
		case *ast.FuncDecl:
			if d.Body != nil {
				sc.scanBlock(d.Body.List, nil, nil)
			}
		case *ast.GenDecl:
			for _, spec := range d.Specs {
				if vs, ok := spec.(*ast.ValueSpec); ok {
					for _, val := range vs.Values {
						sc.scanExpr(val, nil)
					}
				}
			}
		}
	}
	return sc.checked, sc.violations
}

func cloneBoolMap(src map[string]bool) map[string]bool {
	dst := make(map[string]bool, len(src))
	for k, v := range src {
		dst[k] = v
	}
	return dst
}

// scanBlock walks stmts in a lexical scope seeded from outerVars (plus any
// initial declarations/reader bindings in initDeclared/initReaders). It returns
// outerTainted: outer variables assigned a reader pool inside this block or any
// nested branch, so may-analysis preserves reader taint across if/else branches
// without leaking block-local := / var shadows to sibling blocks.
func (sc *readerTxScanner) scanBlock(stmts []ast.Stmt, outerVars map[string]bool, initDeclared map[string]bool) map[string]bool {
	readerVars := cloneBoolMap(outerVars)
	localDeclared := cloneBoolMap(initDeclared)
	outerTainted := map[string]bool{}
	for _, stmt := range stmts {
		sc.scanStmt(stmt, readerVars, localDeclared, outerTainted)
	}
	return outerTainted
}

func (sc *readerTxScanner) bindNames(names []*ast.Ident, rhs []ast.Expr, define bool, readerVars, localDeclared, outerTainted map[string]bool) {
	if len(rhs) == 0 {
		if define {
			for _, ident := range names {
				if ident.Name != "_" {
					localDeclared[ident.Name] = true
					delete(readerVars, ident.Name)
				}
			}
		}
		return
	}
	singleMulti := len(rhs) == 1 && len(names) > 1
	singleUsesReader := singleMulti && exprUsesReaderPool(rhs[0], readerVars)
	for i, ident := range names {
		if ident.Name == "_" {
			continue
		}
		var usesReader bool
		if singleMulti {
			usesReader = singleUsesReader
		} else if i < len(rhs) {
			usesReader = exprUsesReaderPool(rhs[i], readerVars)
		}
		if define {
			localDeclared[ident.Name] = true
			if usesReader {
				readerVars[ident.Name] = true
			} else {
				delete(readerVars, ident.Name)
			}
			continue
		}
		if usesReader {
			readerVars[ident.Name] = true
			if !localDeclared[ident.Name] {
				outerTainted[ident.Name] = true
			}
		} else {
			delete(readerVars, ident.Name)
		}
	}
}

func (sc *readerTxScanner) mergeTainted(tainted, readerVars, localDeclared, outerTainted map[string]bool) {
	for name := range tainted {
		readerVars[name] = true
		if !localDeclared[name] {
			outerTainted[name] = true
		}
	}
}

func (sc *readerTxScanner) scanStmt(stmt ast.Stmt, readerVars, localDeclared, outerTainted map[string]bool) {
	if stmt == nil {
		return
	}
	switch s := stmt.(type) {
	case *ast.BlockStmt:
		tainted := sc.scanBlock(s.List, readerVars, nil)
		sc.mergeTainted(tainted, readerVars, localDeclared, outerTainted)
	case *ast.DeclStmt:
		gd, ok := s.Decl.(*ast.GenDecl)
		if !ok {
			return
		}
		for _, spec := range gd.Specs {
			vs, ok := spec.(*ast.ValueSpec)
			if !ok {
				continue
			}
			for _, val := range vs.Values {
				sc.scanExpr(val, readerVars)
			}
			sc.bindNames(vs.Names, vs.Values, true, readerVars, localDeclared, outerTainted)
		}
	case *ast.AssignStmt:
		for _, expr := range s.Lhs {
			sc.scanExpr(expr, readerVars)
		}
		for _, expr := range s.Rhs {
			sc.scanExpr(expr, readerVars)
		}
		idents := make([]*ast.Ident, 0, len(s.Lhs))
		for _, lhs := range s.Lhs {
			if id, ok := lhs.(*ast.Ident); ok {
				idents = append(idents, id)
			} else {
				idents = append(idents, &ast.Ident{Name: "_"})
			}
		}
		sc.bindNames(idents, s.Rhs, s.Tok == token.DEFINE, readerVars, localDeclared, outerTainted)
	case *ast.IfStmt:
		branchVars := cloneBoolMap(readerVars)
		branchDeclared := map[string]bool{}
		branchTainted := map[string]bool{}
		if s.Init != nil {
			sc.scanStmt(s.Init, branchVars, branchDeclared, branchTainted)
		}
		sc.scanExpr(s.Cond, branchVars)
		thenTainted := sc.scanBlock(s.Body.List, branchVars, nil)
		for k := range thenTainted {
			if !branchDeclared[k] {
				branchTainted[k] = true
			}
		}
		if s.Else != nil {
			elseVars := cloneBoolMap(branchVars)
			elseDeclared := cloneBoolMap(branchDeclared)
			elseTainted := map[string]bool{}
			sc.scanStmt(s.Else, elseVars, elseDeclared, elseTainted)
			for k := range elseTainted {
				if !branchDeclared[k] {
					branchTainted[k] = true
				}
			}
		}
		sc.mergeTainted(branchTainted, readerVars, localDeclared, outerTainted)
	case *ast.ForStmt:
		loopVars := cloneBoolMap(readerVars)
		loopDeclared := map[string]bool{}
		loopTainted := map[string]bool{}
		if s.Init != nil {
			sc.scanStmt(s.Init, loopVars, loopDeclared, loopTainted)
		}
		sc.scanExpr(s.Cond, loopVars)
		if s.Post != nil {
			sc.scanStmt(s.Post, loopVars, loopDeclared, loopTainted)
		}
		bodyTainted := sc.scanBlock(s.Body.List, loopVars, nil)
		for k := range bodyTainted {
			if !loopDeclared[k] {
				loopTainted[k] = true
			}
		}
		sc.mergeTainted(loopTainted, readerVars, localDeclared, outerTainted)
	case *ast.RangeStmt:
		loopVars := cloneBoolMap(readerVars)
		loopDeclared := map[string]bool{}
		loopTainted := map[string]bool{}
		sc.scanExpr(s.X, loopVars)
		if s.Tok == token.DEFINE {
			for _, expr := range []ast.Expr{s.Key, s.Value} {
				if id, ok := expr.(*ast.Ident); ok && id.Name != "_" {
					loopDeclared[id.Name] = true
					delete(loopVars, id.Name)
				}
			}
		}
		bodyTainted := sc.scanBlock(s.Body.List, loopVars, nil)
		for k := range bodyTainted {
			if !loopDeclared[k] {
				loopTainted[k] = true
			}
		}
		sc.mergeTainted(loopTainted, readerVars, localDeclared, outerTainted)
	case *ast.SwitchStmt:
		swVars := cloneBoolMap(readerVars)
		swDeclared := map[string]bool{}
		swTainted := map[string]bool{}
		if s.Init != nil {
			sc.scanStmt(s.Init, swVars, swDeclared, swTainted)
		}
		sc.scanExpr(s.Tag, swVars)
		for _, item := range s.Body.List {
			cc, ok := item.(*ast.CaseClause)
			if !ok {
				continue
			}
			for _, expr := range cc.List {
				sc.scanExpr(expr, swVars)
			}
			caseTainted := sc.scanBlock(cc.Body, swVars, nil)
			for k := range caseTainted {
				if !swDeclared[k] {
					swTainted[k] = true
				}
			}
		}
		sc.mergeTainted(swTainted, readerVars, localDeclared, outerTainted)
	case *ast.TypeSwitchStmt:
		swVars := cloneBoolMap(readerVars)
		swDeclared := map[string]bool{}
		swTainted := map[string]bool{}
		if s.Init != nil {
			sc.scanStmt(s.Init, swVars, swDeclared, swTainted)
		}
		sc.scanStmt(s.Assign, swVars, swDeclared, swTainted)
		for _, item := range s.Body.List {
			cc, ok := item.(*ast.CaseClause)
			if !ok {
				continue
			}
			caseTainted := sc.scanBlock(cc.Body, swVars, nil)
			for k := range caseTainted {
				if !swDeclared[k] {
					swTainted[k] = true
				}
			}
		}
		sc.mergeTainted(swTainted, readerVars, localDeclared, outerTainted)
	case *ast.SelectStmt:
		selTainted := map[string]bool{}
		for _, item := range s.Body.List {
			cc, ok := item.(*ast.CommClause)
			if !ok {
				continue
			}
			commVars := cloneBoolMap(readerVars)
			commDeclared := map[string]bool{}
			commTainted := map[string]bool{}
			if cc.Comm != nil {
				sc.scanStmt(cc.Comm, commVars, commDeclared, commTainted)
			}
			bodyTainted := sc.scanBlock(cc.Body, commVars, nil)
			for k := range bodyTainted {
				if !commDeclared[k] {
					commTainted[k] = true
				}
			}
			for k := range commTainted {
				selTainted[k] = true
			}
		}
		sc.mergeTainted(selTainted, readerVars, localDeclared, outerTainted)
	case *ast.ExprStmt:
		sc.scanExpr(s.X, readerVars)
	case *ast.ReturnStmt:
		for _, expr := range s.Results {
			sc.scanExpr(expr, readerVars)
		}
	case *ast.DeferStmt:
		sc.scanExpr(s.Call, readerVars)
	case *ast.GoStmt:
		sc.scanExpr(s.Call, readerVars)
	case *ast.SendStmt:
		sc.scanExpr(s.Chan, readerVars)
		sc.scanExpr(s.Value, readerVars)
	case *ast.LabeledStmt:
		sc.scanStmt(s.Stmt, readerVars, localDeclared, outerTainted)
	}
}

func (sc *readerTxScanner) scanExpr(expr ast.Expr, readerVars map[string]bool) {
	if expr == nil {
		return
	}
	ast.Inspect(expr, func(n ast.Node) bool {
		if fnLit, ok := n.(*ast.FuncLit); ok {
			closureVars := cloneBoolMap(readerVars)
			closureDeclared := map[string]bool{}
			if fnLit.Type != nil && fnLit.Type.Params != nil {
				for _, field := range fnLit.Type.Params.List {
					for _, name := range field.Names {
						closureDeclared[name.Name] = true
						delete(closureVars, name.Name)
					}
				}
			}
			if fnLit.Body != nil {
				sc.scanBlock(fnLit.Body.List, closureVars, closureDeclared)
			}
			return false
		}
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		sel, ok := call.Fun.(*ast.SelectorExpr)
		if !ok {
			return true
		}
		method := sel.Sel.Name
		if method != "Transaction" && method != "Begin" && method != "BeginTx" {
			return true
		}
		if !exprUsesReaderPool(sel.X, readerVars) {
			return true
		}
		sc.checked++
		if !callPassesReadOnlyTxOption(method, call.Args) {
			pos := sc.fset.Position(call.Pos())
			sc.violations = append(sc.violations, fmt.Sprintf("%s:%d: read-pool %s call must pass &sql.TxOptions{ReadOnly: true}", pos.Filename, pos.Line, method))
		}
		return true
	})
}

func isReaderMethod(name string) bool {
	switch name {
	case "reader", "ReadDB", "readinessHandle", "ReadinessDB":
		return true
	}
	return false
}

func isReaderField(name string) bool {
	switch name {
	case "reader", "readDB", "ReadDB", "readinessDB", "ReadinessDB":
		return true
	}
	return false
}

// isGORMClauseMethod reports query-clause methods whose arguments may contain
// subqueries on a reader pool even when the receiver itself is the writer pool.
func isGORMClauseMethod(name string) bool {
	switch name {
	case "Where", "Or", "Not", "Having", "Joins", "Raw", "Exec", "Select":
		return true
	}
	return false
}

func exprUsesReaderPool(e ast.Expr, readerVars map[string]bool) bool {
	switch x := e.(type) {
	case *ast.Ident:
		return readerVars[x.Name]
	case *ast.CallExpr:
		switch fn := x.Fun.(type) {
		case *ast.SelectorExpr:
			if isReaderMethod(fn.Sel.Name) && len(x.Args) == 0 {
				return true
			}
			if exprUsesReaderPool(fn.X, readerVars) {
				return true
			}
			if !isGORMClauseMethod(fn.Sel.Name) {
				for _, arg := range x.Args {
					if _, isLit := arg.(*ast.FuncLit); !isLit && exprUsesReaderPool(arg, readerVars) {
						return true
					}
				}
			}
			return false
		case *ast.Ident:
			for _, arg := range x.Args {
				if _, isLit := arg.(*ast.FuncLit); !isLit && exprUsesReaderPool(arg, readerVars) {
					return true
				}
			}
			return false
		default:
			return false
		}
	case *ast.SelectorExpr:
		if isReaderField(x.Sel.Name) {
			return true
		}
		return exprUsesReaderPool(x.X, readerVars)
	case *ast.ParenExpr:
		return exprUsesReaderPool(x.X, readerVars)
	case *ast.UnaryExpr:
		return exprUsesReaderPool(x.X, readerVars)
	case *ast.StarExpr:
		return exprUsesReaderPool(x.X, readerVars)
	default:
		return false
	}
}

func callPassesReadOnlyTxOption(method string, args []ast.Expr) bool {
	start := 0
	if method == "Transaction" || method == "BeginTx" {
		start = 1
	}
	for _, arg := range args[min(start, len(args)):] {
		if isReadOnlyTxOptionsExpr(arg) {
			return true
		}
	}
	return false
}

func isReadOnlyTxOptionsExpr(e ast.Expr) bool {
	if u, ok := e.(*ast.UnaryExpr); ok && u.Op == token.AND {
		e = u.X
	}
	lit, ok := e.(*ast.CompositeLit)
	if !ok {
		return false
	}
	sel, ok := lit.Type.(*ast.SelectorExpr)
	if !ok || sel.Sel.Name != "TxOptions" {
		return false
	}
	for _, elt := range lit.Elts {
		kv, ok := elt.(*ast.KeyValueExpr)
		if !ok {
			continue
		}
		key, ok := kv.Key.(*ast.Ident)
		if !ok || key.Name != "ReadOnly" {
			continue
		}
		val, ok := kv.Value.(*ast.Ident)
		if ok && val.Name == "true" {
			return true
		}
	}
	return false
}
