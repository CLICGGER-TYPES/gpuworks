package placement

import (
	"fmt"
	"maps"
	"slices"
	"testing"
)

// describe writes one answer as NAME=[values], with a "+" for open ones.
func describe(answers []map[string]Values) []string {
	var out []string
	for _, answer := range answers {
		line := ""
		for _, name := range slices.Sorted(maps.Keys(answer)) {
			line += fmt.Sprintf("%s=%v", name, answer[name].Known)
			if answer[name].Open {
				line += "+"
			}
			line += " "
		}
		out = append(out, line)
	}
	slices.Sort(out)
	return out
}

func TestAnswersOfAResolver(t *testing.T) {
	for name, tc := range map[string]struct {
		body string
		want []string // nil when the answers are not known
	}{
		"each return": {`
    if gpu.count < 2:
        return reject("no")
    if gpu.count < 4:
        return accept(1, {"A": "x", "N": 2})
    return accept(gpu_memory_mib_per_device=1, variables={"A": "y"})`, []string{"A=[x] N=[1] ", "A=[y] "}},
		"no variables":  {`return accept(1)`, []string{""}},
		"numbers":       {`return {"A": 0, "B": gpu.count * 2, "C": "0.25", "D": "0", "E": len(gpu.names) - 1}`, []string{"A=[0] B=[0 1] C=[1] D=[0] E=[0 1] "}},
		"booleans":      {`return {"A": gpu.automatic, "B": gpu.count > 1, "C": not True, "D": False}`, []string{"A=[false true] B=[false true] C=[false true] D=[false] "}},
		"either value":  {`return {"A": "x" if gpu.count > 1 else "y", "B": gpu.count > 1 and "z" or "w"}`, []string{"A=[x y] B=[false true w z] "}},
		"later value":   {"\n    a = \"x\"\n    for i in range(2):\n        b = a\n        a = \"y\"\n    return {\"B\": b}", []string{"B=[x y] "}},
		"two at once":   {"\n    a, (b, c) = \"x\", (\"y\", \"z\")\n    return {\"A\": a, \"B\": b, \"C\": c}", []string{"A=[x] B=[y] C=[z] "}},
		"unpacked list": {"\n    p = [\"x\", \"y\"]\n    a, b = p\n    return {\"A\": a}", []string{"A=[x y] "}},
		"table":         {`return {"A": {24: "x", 48: "y"}[gpu.count], "B": ["z", "w"][0:1][0], "C": max("p", "q"), "D": min(["r", "s"])}`, []string{"A=[x y] B=[w z] C=[p q] D=[r s] "}},
		"entry set later": {"\n    v = {\"A\": \"x\"}\n    w = v\n    w[\"B\"] = \"y\"\n    return accept(1, variables=v)",
			[]string{"A=[x] B=[y] "}},
		"entries joined":  {`return {"A": "x"} | {"A": "y", "B": "z"}`, []string{"A=[x y] B=[z] "}},
		"keys of a table": {"\n    for k in {\"x\": 1}:\n        a = k\n    return {\"A\": a}", []string{"A=[x] "}},
		"named entry":     {"\n    k = \"A\"\n    return {k: \"x\"}", []string{"A=[x] "}},
		"text of cards":   {`return {"A": gpu.vendor, "B": gpu.names[0], "C": "x" if gpu.count > 1 else gpu.names[0]}`, []string{"A=[]+ B=[]+ C=[x]+ "}},
		"part of a text":  {`return {"A": "xyz"[1], "B": "xyz"[1:]}`, []string{"A=[]+ B=[xyz]+ "}},
		"list of the cards written to": {"\n    gpu.indexes[0] = \"x\"\n    return {\"A\": gpu.indexes[0], \"B\": gpu.indexes[0] + gpu.indexes[0]}",
			[]string{"A=[0 1 x] B=[]+ "}},
		"key of the cards":    {`return {gpu.names[0]: "x"}`, nil},
		"field of a value":    {"\n    a = accept(1, {\"A\": \"x\"})\n    a.variables[\"A\"] = \"y\"\n    return a", nil},
		"name given to gpu":   {"\n    g = gpu\n    return {\"A\": g.count}", nil},
		"function inside":     {"\n    def accept(a):\n        return a\n    return accept({\"A\": \"x\"})", nil},
		"name of a function":  {"\n    len = max\n    return {\"A\": len([\"x\"])}", nil},
		"arguments in a list": {"\n    a = [1, {\"A\": \"x\"}]\n    return accept(*a)", nil},
	} {
		answers, known := Answers("def resolve(gpu):\n    " + tc.body + "\n")
		if known != (tc.want != nil) || known && !slices.Equal(describe(answers), tc.want) {
			t.Errorf("%s: %q %v, want %q", name, describe(answers), known, tc.want)
		}
	}
}
