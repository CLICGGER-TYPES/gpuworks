package placement

import (
	"maps"
	"regexp"
	"slices"
	"strings"

	"go.starlark.net/starlark"
	"go.starlark.net/syntax"
)

var (
	digitsText  = regexp.MustCompile(`^[0-9]+(,[0-9]+)*$`)
	decimalText = regexp.MustCompile(`^[0-9]+\.[0-9]+$`)
)

// NumbersOnly reports whether no variable a resolver answers with can hold a
// text, whatever cards it is asked about: only numbers, booleans and texts of
// digits, such as "0,1" or "0.25". An empty text is a text: in its place the
// texts around a reference join to what no number makes. It walks the source once and does not
// follow values. Everything a text could come from makes it false, and so does
// everything the walk does not know, so a false says nothing about a resolver.
func NumbersOnly(source string) bool {
	if validateProgram(source) != nil {
		return false
	}
	file, err := syntax.LegacyFileOptions().Parse("placement.star", source, 0)
	if err != nil {
		return false
	}
	w := &numberWalk{}
	// The items of a card's list can be replaced by texts, so what reads as
	// arithmetic may join decimals to an address.
	// A piece of a text with a separator can be the separator alone.
	// A slice of a text, or a text taken zero times, can be empty.
	return w.block(file.Stmts[0].(*syntax.DefStmt).Body) && !(w.decimal && w.joins) && !(w.separated && w.cuts) && !(w.text && w.empties)
}

type numberWalk struct {
	decimal, joins  bool // the source writes a decimal as a text, or has a "+" or "*"
	separated, cuts bool // it writes a text with a "." or ",", or may take a piece out of a text
	text, empties   bool // it writes a text as a value, or has a "*" or may slice a text
}

func (w *numberWalk) block(statements []syntax.Stmt) bool {
	return !slices.ContainsFunc(statements, func(s syntax.Stmt) bool { return !w.statement(s) })
}

func (w *numberWalk) statement(statement syntax.Stmt) bool {
	switch s := statement.(type) {
	case *syntax.AssignStmt:
		return w.target(s.LHS, s.RHS) && w.value(s.RHS)
	case *syntax.BranchStmt:
		return true
	case *syntax.ExprStmt:
		return w.value(s.X)
	case *syntax.ForStmt:
		_, name := s.Vars.(*syntax.Ident)
		return name && w.target(s.Vars, nil) && w.items(s.X) && w.block(s.Body)
	case *syntax.IfStmt:
		return w.value(s.Cond) && w.block(s.True) && w.block(s.False)
	case *syntax.ReturnStmt:
		return s.Result == nil || rejects(s.Result) || w.value(s.Result)
	}
	return false
}

// rejects recognizes reject("why"): the reason of a refusal is no variable.
func rejects(result syntax.Expr) bool {
	call, ok := result.(*syntax.CallExpr)
	if !ok || len(call.Args) != 1 {
		return false
	}
	function, ok := call.Fn.(*syntax.Ident)
	return ok && function.Name == "reject" && isText(call.Args[0])
}

func isText(e syntax.Expr) bool {
	literal, ok := e.(*syntax.Literal)
	return ok && (literal.Token == syntax.STRING || literal.Token == syntax.BYTES)
}

// target is the left side of an assignment of from.
func (w *numberWalk) target(target, from syntax.Expr) bool {
	switch t := target.(type) {
	case *syntax.Ident:
		return t.Name != "gpu" && !predefined(t.Name)
	case *syntax.IndexExpr:
		return w.value(t)
	}
	// Taking a dictionary apart gives its keys, so both sides have to be
	// written out.
	targets, ok := listed(target)
	values, written := listed(from)
	if !ok || !written || len(targets) != len(values) {
		return false
	}
	for i := range targets {
		if !w.target(targets[i], values[i]) {
			return false
		}
	}
	return true
}

func listed(e syntax.Expr) ([]syntax.Expr, bool) {
	switch e := e.(type) {
	case *syntax.ParenExpr:
		return listed(e.X)
	case *syntax.ListExpr:
		return e.List, true
	case *syntax.TupleExpr:
		return e.List, true
	}
	return nil, false
}

// predefined are the names the language gives a meaning. A resolver that uses
// one for something else is not read.
func predefined(name string) bool {
	return name == "accept" || name == "reject" || name == "resolve" || starlark.Universe.Has(name)
}

// items is something whose items are taken one by one. It must not be a
// dictionary, whose items are its keys.
func (w *numberWalk) items(e syntax.Expr) bool {
	switch e := e.(type) {
	case *syntax.ListExpr, *syntax.TupleExpr, *syntax.DotExpr:
		return w.value(e)
	case *syntax.ParenExpr:
		return w.items(e.X)
	case *syntax.CallExpr:
		function, ok := e.Fn.(*syntax.Ident)
		return ok && function.Name == "range" && w.value(e)
	}
	return false
}

func (w *numberWalk) values(list ...syntax.Expr) bool {
	return !slices.ContainsFunc(list, func(e syntax.Expr) bool { return e != nil && !w.value(e) })
}

func (w *numberWalk) value(expression syntax.Expr) bool {
	switch e := expression.(type) {
	case *syntax.Literal:
		if !isText(e) {
			return true
		}
		text, _ := e.Value.(string)
		decimal := decimalText.MatchString(text)
		w.text = true
		w.decimal = w.decimal || decimal
		w.separated = w.separated || strings.ContainsAny(text, ".,")
		return decimal || digitsText.MatchString(text)
	case *syntax.Ident:
		return e.Name == "True" || e.Name == "False" || e.Name == "None" || e.Name != "gpu" && !predefined(e.Name)
	case *syntax.ParenExpr:
		return w.value(e.X)
	case *syntax.ListExpr:
		return w.values(e.List...)
	case *syntax.TupleExpr:
		return w.values(e.List...)
	case *syntax.DictExpr:
		return !slices.ContainsFunc(e.List, func(item syntax.Expr) bool {
			entry, ok := item.(*syntax.DictEntry)
			return !ok || !w.key(entry.Key) || !w.value(entry.Value)
		})
	case *syntax.IndexExpr:
		_, name := variableName(e.Y)
		w.cuts = w.cuts || !name && !holdsItems(e.X)
		return w.value(e.X) && w.key(e.Y)
	case *syntax.SliceExpr:
		w.cuts = true
		w.empties = w.empties || !holdsItems(e.X)
		return w.values(e.X, e.Lo, e.Hi, e.Step)
	case *syntax.CondExpr:
		return w.values(e.Cond, e.True, e.False)
	case *syntax.UnaryExpr:
		return (e.Op == syntax.NOT || e.Op == syntax.PLUS || e.Op == syntax.MINUS) && w.value(e.X)
	case *syntax.BinaryExpr:
		return w.binary(e)
	case *syntax.DotExpr:
		root, ok := e.X.(*syntax.Ident)
		return ok && root.Name == "gpu" && slices.Contains(numberFields, e.Name.Name)
	case *syntax.CallExpr:
		return w.call(e)
	}
	return false
}

// holdsItems reports whether e is sure to be no text: an index of it gives a
// whole item. Every field of gpu that can be indexed is a list.
func holdsItems(e syntax.Expr) bool {
	if paren, ok := e.(*syntax.ParenExpr); ok {
		return holdsItems(paren.X)
	}
	_, table := e.(*syntax.DictExpr)
	_, list := listed(e)
	return table || list || cardField(e)
}

// key is a key of a dictionary. The name of a variable is no value: the walk
// refuses all that takes the keys out of a dictionary.
func (w *numberWalk) key(e syntax.Expr) bool {
	if name, ok := variableName(e); ok {
		return placementVariableName.MatchString(name)
	}
	return w.value(e)
}

func variableName(e syntax.Expr) (string, bool) {
	if !isText(e) {
		return "", false
	}
	name, _ := e.(*syntax.Literal).Value.(string)
	return name, name != "" && !digitsText.MatchString(name)
}

func (w *numberWalk) binary(e *syntax.BinaryExpr) bool {
	switch e.Op {
	case syntax.EQL, syntax.NEQ, syntax.LT, syntax.GT, syntax.LE, syntax.GE, syntax.IN, syntax.NOT_IN:
		// The result is a boolean, whatever is compared.
		return !slices.ContainsFunc([]syntax.Expr{e.X, e.Y}, func(side syntax.Expr) bool {
			return !isText(side) && !cardField(side) && !w.value(side)
		})
	case syntax.PLUS, syntax.STAR:
		w.joins = true
		w.empties = w.empties || e.Op == syntax.STAR
	case syntax.MINUS, syntax.SLASH, syntax.SLASHSLASH, syntax.PERCENT, syntax.AND, syntax.OR, syntax.PIPE:
	default:
		return false
	}
	return w.values(e.X, e.Y)
}

func cardField(e syntax.Expr) bool {
	field, ok := e.(*syntax.DotExpr)
	if !ok {
		return false
	}
	root, ok := field.X.(*syntax.Ident)
	return ok && root.Name == "gpu"
}

func (w *numberWalk) call(e *syntax.CallExpr) bool {
	function, ok := e.Fn.(*syntax.Ident)
	if !ok {
		return false
	}
	switch function.Name {
	case "min", "max":
		// The only argument is searched for its items.
		if len(e.Args) == 1 {
			return w.items(e.Args[0])
		}
	case "accept", "len", "range":
	default:
		return false
	}
	for _, arg := range e.Args {
		if named, ok := arg.(*syntax.BinaryExpr); ok && named.Op == syntax.EQ {
			if function.Name != "accept" {
				return false
			}
			arg = named.Y
		}
		if !w.value(arg) {
			return false
		}
	}
	return true
}

// VariableNames are the names a resolver's source writes as the key of a
// dictionary, or as an item of the loop whose variable is the key: no variable
// has another name, unless all is false because a key is computed or the source
// does not parse.
func VariableNames(source string) (names []string, all bool) {
	file, err := syntax.LegacyFileOptions().Parse("placement.star", source, 0)
	if err != nil {
		return nil, false
	}
	all = true
	loops := textLoops(file)
	var key func(e syntax.Expr)
	key = func(e syntax.Expr) {
		if name, ok := e.(*syntax.Ident); ok && len(loops[name.Name]) > 0 {
			for _, item := range loops[name.Name] {
				key(item)
			}
			return
		}
		literal, ok := e.(*syntax.Literal)
		if !ok {
			all = false
			return
		}
		if name, ok := literal.Value.(string); ok && placementVariableName.MatchString(name) && !slices.Contains(names, name) {
			names = append(names, name)
		}
	}
	assigned := func(target syntax.Expr) {
		syntax.Walk(target, func(node syntax.Node) bool {
			if index, ok := node.(*syntax.IndexExpr); ok {
				key(index.Y)
			}
			return true
		})
	}
	syntax.Walk(file, func(node syntax.Node) bool {
		switch n := node.(type) {
		case *syntax.DictEntry:
			key(n.Key)
		case *syntax.AssignStmt:
			assigned(n.LHS)
		case *syntax.ForStmt:
			assigned(n.Vars)
		}
		return true
	})
	return names, all
}

// textLoops are the names that only ever hold an item of a list written out in
// the source, with those items: the variables of loops over such lists. A name
// that anything else in the source gives a value is not among them, whatever
// function it is in.
func textLoops(file *syntax.File) map[string][]syntax.Expr {
	loops, others := map[string][]syntax.Expr{}, map[string]bool{}
	var bound func(target syntax.Expr)
	bound = func(target syntax.Expr) {
		if name, ok := target.(*syntax.Ident); ok {
			others[name.Name] = true
		} else if paren, ok := target.(*syntax.ParenExpr); ok {
			bound(paren.X)
		} else if targets, ok := listed(target); ok {
			for _, t := range targets {
				bound(t)
			}
		}
	}
	parameters := func(list []syntax.Expr) {
		for _, parameter := range list {
			syntax.Walk(parameter, func(node syntax.Node) bool {
				if name, ok := node.(*syntax.Ident); ok {
					others[name.Name] = true
				}
				return true
			})
		}
	}
	syntax.Walk(file, func(node syntax.Node) bool {
		switch n := node.(type) {
		case *syntax.ForStmt:
			name, single := n.Vars.(*syntax.Ident)
			items, written := listed(n.X)
			if !single || !written || slices.ContainsFunc(items, func(item syntax.Expr) bool { return !isText(item) }) {
				bound(n.Vars)
				break
			}
			loops[name.Name] = append(loops[name.Name], items...)
		case *syntax.AssignStmt:
			bound(n.LHS)
		case *syntax.ForClause:
			bound(n.Vars)
		case *syntax.DefStmt:
			bound(n.Name)
			parameters(n.Params)
		case *syntax.LambdaExpr:
			parameters(n.Params)
		case *syntax.LoadStmt:
			for _, name := range n.To {
				bound(name)
			}
		}
		return true
	})
	maps.DeleteFunc(loops, func(name string, _ []syntax.Expr) bool { return others[name] })
	return loops
}
