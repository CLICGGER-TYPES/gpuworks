package placement

import (
	"maps"
	"math/big"
	"regexp"
	"slices"
	"strings"

	"go.starlark.net/syntax"
)

// Values are the values a resolver can give one variable, whatever cards it is
// asked about.
type Values struct {
	// Known are the values, sorted by type and text. A number is only told
	// apart by being zero (int64(0)) or not (int64(1)), and a text that reads
	// as a number is one.
	Known []any
	// Open reports that there are others: texts that come from the cards or
	// that the resolver cuts out of another text.
	Open bool
}

var numericText = regexp.MustCompile(`^[0-9]+(\.[0-9]+)?$`)

// ReadNumber reports whether a text reads as a number, and whether that is
// zero.
func ReadNumber(text string) (number, zero bool) {
	number = numericText.MatchString(text)
	return number, number && strings.Trim(text, "0.") == ""
}

// Answers lists the variables a resolver can answer with, one entry per
// dictionary it can accept with. It reads the source instead of running it, so
// it needs no cards and misses no branch: the entries hold every answer
// Resolve can give, and may hold values that never occur together. False
// means the source does something this reading does not follow; the answers
// are then unknown.
func Answers(source string) ([]map[string]Values, bool) {
	if validateProgram(source) != nil {
		return nil, false
	}
	file, err := syntax.LegacyFileOptions().Parse("placement.star", source, 0)
	if err != nil {
		return nil, false
	}
	r := &answerReader{vars: map[string]*flow{}, objects: map[any]*object{}}
	body := file.Stmts[0].(*syntax.DefStmt).Body
	// The order of the statements is ignored: a name holds everything that is
	// assigned to it anywhere. Each round can only add to that, from a finite
	// set, so the rounds end.
	for r.changed = true; r.changed && !r.lost; {
		r.changed = false
		r.answers = map[*object]bool{}
		for _, statement := range body {
			syntax.Walk(statement, r.visit)
		}
	}
	if r.lost {
		return nil, false
	}
	var out []map[string]Values
	for _, answer := range r.ordered {
		if !r.answers[answer] {
			continue
		}
		if answer.anyKey {
			return nil, false
		}
		variables := map[string]Values{}
		for name, held := range answer.entries {
			variables[name] = held.values()
		}
		out = append(out, variables)
	}
	return out, true
}

// flow is what an expression can evaluate to.
type flow struct {
	scalars map[any]bool // string, bool, int64(0) and int64(1)
	open    bool         // a text not known from the source
	objects map[*object]bool
}

// object is a list, a tuple, a dictionary or the result of accept, one for
// every place in the source that makes one.
type object struct {
	items     flow // the items of a list, the keys of a dictionary
	dict      bool
	entries   map[string]*flow // the entries of a dictionary under a text
	values    flow             // the entries of a dictionary under any key
	anyKey    bool             // a dictionary with entries under other keys
	variables flow             // what accept was given
}

func (f flow) values() Values {
	out := Values{Open: f.open}
	for _, value := range []any{int64(0), int64(1), false, true} {
		if f.scalars[value] {
			out.Known = append(out.Known, value)
		}
	}
	var texts []string
	for value := range f.scalars {
		if text, ok := value.(string); ok {
			texts = append(texts, text)
		}
	}
	slices.Sort(texts)
	for _, text := range texts {
		out.Known = append(out.Known, text)
	}
	return out
}

func scalar(values ...any) flow {
	out := flow{scalars: map[any]bool{}}
	for _, value := range values {
		out.scalars[value] = true
	}
	return out
}

func text(value string) flow {
	switch number, zero := ReadNumber(value); {
	case zero:
		return scalar(int64(0))
	case number:
		return scalar(int64(1))
	}
	return scalar(value)
}

func anyNumber() flow { return scalar(int64(0), int64(1)) }

func isNumber(f flow) bool {
	for value := range f.scalars {
		if _, ok := value.(string); ok {
			return false
		}
	}
	return !f.open && len(f.objects) == 0
}

type answerReader struct {
	vars    map[string]*flow
	objects map[any]*object // by the expression that makes it, or the name of the field of gpu
	ordered []*object       // objects, in the order they were met
	answers map[*object]bool
	changed bool
	lost    bool
}

// merge adds from to into.
func (r *answerReader) merge(into *flow, from flow) {
	if into.scalars == nil {
		into.scalars, into.objects = map[any]bool{}, map[*object]bool{}
	}
	before := len(into.scalars) + len(into.objects)
	maps.Copy(into.scalars, from.scalars)
	maps.Copy(into.objects, from.objects)
	if len(into.scalars)+len(into.objects) != before || from.open && !into.open {
		r.changed = true
	}
	into.open = into.open || from.open
}

func (r *answerReader) union(flows ...flow) flow {
	changed := r.changed
	var out flow
	for _, f := range flows {
		r.merge(&out, f)
	}
	r.changed = changed
	return out
}

func (r *answerReader) object(place any) *object {
	made, ok := r.objects[place]
	if !ok {
		made = &object{entries: map[string]*flow{}}
		r.objects[place] = made
		r.ordered = append(r.ordered, made)
		r.changed = true
	}
	return made
}

func (r *answerReader) set(dict *object, key string, value flow) {
	held, ok := dict.entries[key]
	if !ok {
		held = &flow{}
		dict.entries[key] = held
		r.changed = true
	}
	r.merge(held, value)
}

// store is target[key] = value.
func (r *answerReader) store(target *object, key, value flow) {
	if !target.dict {
		r.merge(&target.items, value)
		return
	}
	r.merge(&target.items, key)
	r.merge(&target.values, value)
	for known := range key.scalars {
		if name, ok := known.(string); ok {
			r.set(target, name, value)
		}
	}
	if key.open && !target.anyKey {
		target.anyKey, r.changed = true, true
	}
}

func (r *answerReader) visit(node syntax.Node) bool {
	switch n := node.(type) {
	case *syntax.DefStmt:
		r.lost = true
	case *syntax.AssignStmt:
		r.assignFrom(n.LHS, n.RHS)
	case *syntax.ForStmt:
		r.assign(n.Vars, r.itemsOf(r.eval(n.X)))
	case *syntax.ReturnStmt:
		if n.Result == nil {
			break
		}
		for returned := range r.eval(n.Result).objects {
			// The dictionary itself, or what accept was given.
			for answer := range r.union(holding(returned), returned.variables).objects {
				if answer.dict {
					r.answers[answer] = true
				}
			}
		}
	}
	return !r.lost
}

// assignFrom pairs the names of "a, b = x, y" with their own values.
func (r *answerReader) assignFrom(target, value syntax.Expr) {
	if targets, ok := listed(target); ok {
		if values, ok := listed(value); ok && len(values) == len(targets) {
			for i := range targets {
				r.assignFrom(targets[i], values[i])
			}
			return
		}
	}
	r.assign(target, r.eval(value))
}

func listed(expression syntax.Expr) ([]syntax.Expr, bool) {
	switch e := expression.(type) {
	case *syntax.ParenExpr:
		return listed(e.X)
	case *syntax.TupleExpr:
		return e.List, true
	case *syntax.ListExpr:
		return e.List, true
	}
	return nil, false
}

func (r *answerReader) assign(target syntax.Expr, value flow) {
	if targets, ok := listed(target); ok {
		for _, each := range targets {
			r.assign(each, r.itemsOf(value))
		}
		return
	}
	switch t := target.(type) {
	case *syntax.ParenExpr:
		r.assign(t.X, value)
	case *syntax.Ident:
		switch t.Name {
		case "gpu", "accept", "reject", "len", "min", "max", "range":
			// These names mean what the language gives them everywhere else.
			r.lost = true
			return
		}
		held, ok := r.vars[t.Name]
		if !ok {
			held = &flow{}
			r.vars[t.Name] = held
			r.changed = true
		}
		r.merge(held, value)
	case *syntax.IndexExpr:
		key := r.eval(t.Y)
		for object := range r.eval(t.X).objects {
			r.store(object, key, value)
		}
	default:
		r.lost = true
	}
}

// itemsOf is what iterating over f, or unpacking it, gives.
func (r *answerReader) itemsOf(f flow) flow {
	var out []flow
	for object := range f.objects {
		out = append(out, object.items)
	}
	return r.union(out...)
}

func (r *answerReader) eval(expression syntax.Expr) flow {
	switch e := expression.(type) {
	case *syntax.ParenExpr:
		return r.eval(e.X)
	case *syntax.Literal:
		switch value := e.Value.(type) {
		case string:
			return text(value)
		case int64:
			if value == 0 {
				return scalar(int64(0))
			}
			return scalar(int64(1))
		case *big.Int, float64:
			return anyNumber()
		}
	case *syntax.Ident:
		switch e.Name {
		case "True":
			return scalar(true)
		case "False":
			return scalar(false)
		case "None":
			return flow{}
		}
		if held, ok := r.vars[e.Name]; ok {
			return *held
		}
		return flow{} // nothing is assigned to it yet, or never
	case *syntax.ListExpr:
		return r.list(e, e.List)
	case *syntax.TupleExpr:
		return r.list(e, e.List)
	case *syntax.DictExpr:
		made := r.object(e)
		made.dict = true
		for _, item := range e.List {
			entry := item.(*syntax.DictEntry)
			r.store(made, r.eval(entry.Key), r.eval(entry.Value))
		}
		return holding(made)
	case *syntax.CondExpr:
		return r.union(r.eval(e.True), r.eval(e.False))
	case *syntax.UnaryExpr:
		if e.Op == syntax.NOT {
			return scalar(true, false)
		}
		return anyNumber()
	case *syntax.BinaryExpr:
		return r.binary(e)
	case *syntax.IndexExpr:
		held := r.eval(e.X)
		if held.open || !isNumber(flow{scalars: held.scalars}) {
			return flow{open: true}
		}
		var out []flow
		for object := range held.objects {
			if object.dict {
				out = append(out, object.values)
			} else {
				out = append(out, object.items)
			}
		}
		return r.union(out...)
	case *syntax.SliceExpr:
		held := r.eval(e.X)
		if held.open || !isNumber(flow{scalars: held.scalars}) {
			held = r.union(held, flow{open: true})
		}
		return held
	case *syntax.DotExpr:
		return r.field(e)
	case *syntax.CallExpr:
		return r.call(e)
	}
	r.lost = true
	return flow{}
}

func holding(made *object) flow { return flow{objects: map[*object]bool{made: true}} }

func (r *answerReader) list(place any, items []syntax.Expr) flow {
	made := r.object(place)
	for _, item := range items {
		r.merge(&made.items, r.eval(item))
	}
	return holding(made)
}

func (r *answerReader) binary(e *syntax.BinaryExpr) flow {
	left, right := r.eval(e.X), r.eval(e.Y)
	switch e.Op {
	case syntax.AND, syntax.OR:
		return r.union(left, right)
	case syntax.EQL, syntax.NEQ, syntax.LT, syntax.GT, syntax.LE, syntax.GE, syntax.IN, syntax.NOT_IN:
		return scalar(true, false)
	case syntax.PIPE:
		if len(left.objects)+len(right.objects) == 0 {
			return anyNumber()
		}
		made := r.object(e)
		made.dict = true
		for object := range r.union(left, right).objects {
			r.merge(&made.items, object.items)
			r.merge(&made.values, object.values)
			for key, value := range object.entries {
				r.set(made, key, *value)
			}
			if object.anyKey && !made.anyKey {
				made.anyKey, r.changed = true, true
			}
		}
		return holding(made)
	}
	if len(left.objects)+len(right.objects) > 0 {
		r.lost = true
	}
	if !isNumber(left) || !isNumber(right) {
		// A list of the cards' numbers can be written to, so what reads as
		// arithmetic may put texts together.
		return flow{open: true}
	}
	return anyNumber()
}

// field is a field of gpu; no other value has one a resolver can use.
func (r *answerReader) field(e *syntax.DotExpr) flow {
	if root, ok := e.X.(*syntax.Ident); !ok || root.Name != "gpu" {
		r.lost = true
		return flow{}
	}
	switch name := e.Name.Name; name {
	case "count", "nnodes", "min_memory_gib", "tensor_parallel", "pipeline_parallel", "data_parallel":
		return anyNumber()
	case "automatic":
		return scalar(true, false)
	case "indexes", "memories_gib":
		made := r.object("gpu." + name)
		r.merge(&made.items, anyNumber())
		return holding(made)
	case "names":
		made := r.object("gpu." + name)
		r.merge(&made.items, flow{open: true})
		return holding(made)
	}
	return flow{open: true}
}

func (r *answerReader) call(e *syntax.CallExpr) flow {
	var positional []flow
	named := map[string]flow{}
	for _, arg := range e.Args {
		switch a := arg.(type) {
		case *syntax.UnaryExpr:
			if a.Op == syntax.STAR || a.Op == syntax.STARSTAR {
				r.lost = true
				return flow{}
			}
		case *syntax.BinaryExpr:
			if name, ok := a.X.(*syntax.Ident); ok && a.Op == syntax.EQ {
				if name.Name != "key" {
					named[name.Name] = r.eval(a.Y)
				}
				continue
			}
		}
		positional = append(positional, r.eval(arg))
	}
	switch e.Fn.(*syntax.Ident).Name {
	case "len":
		return anyNumber()
	case "range":
		made := r.object(e)
		r.merge(&made.items, anyNumber())
		return holding(made)
	case "min", "max":
		// The largest of its arguments, or of the items of its only one.
		out := slices.Clone(positional)
		for _, arg := range positional {
			out = append(out, r.itemsOf(arg))
		}
		return r.union(out...)
	case "accept":
		made := r.object(e)
		variables, ok := named["variables"]
		if !ok && len(positional) > 1 {
			variables, ok = positional[1], true
		}
		if !ok {
			none := r.object(e.Fn)
			none.dict = true
			variables = holding(none)
		}
		r.merge(&made.variables, variables)
		return holding(made)
	}
	return flow{} // reject
}
