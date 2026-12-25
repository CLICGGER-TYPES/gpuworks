package placement

import (
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"

	"go.starlark.net/starlark"
)

func resolverOf(body string) string { return "def resolve(gpu):\n    " + body + "\n" }

func TestNumbersOnly(t *testing.T) {
	for name, tc := range map[string]struct {
		body string
		want bool
	}{
		"numbers":              {`return accept(1024 * gpu.count, variables={"A": gpu.count, "B": 0, "C": -1, "D": gpu.count > 1}, prefer=2)`, true},
		"text of digits":       {`return {"A": "0", "B": "0,1", "D": "0.25"}`, true},
		"refusal":              {"\n    if gpu.count < 2:\n        return reject(\"needs two cards\")\n    return {\"A\": 1}", true},
		"compared text":        {`return {"A": 1 if gpu.vendor == "nvidia" else 2, "B": "x" in gpu.names}`, true},
		"table":                {`return {"A": {24: 1, 48: 2}[gpu.count], "B": [1, 2][0], "C": min(1, gpu.count), "D": max([1, 2])}`, true},
		"text from a table":    {"\n    v = {\"B\": \"0.25\"}\n    return {\"A\": {24: \"0,1\"}[gpu.count] if gpu.memories_gib[0] > 1 else v[\"B\"]}", true},
		"piece of digits":      {`return {"A": "01"[0], "B": gpu.indexes[0:1][0]}`, true},
		"entry set later":      {"\n    v = {}\n    v[\"A\"] = gpu.indexes[0]\n    return {\"B\": v[\"A\"]} | v", true},
		"loop":                 {"\n    a, b = 0, 1\n    for i in range(gpu.count):\n        if i in [1, 2]:\n            continue\n        a = i\n    return {\"A\": a, \"B\": b}", true},
		"numbers put together": {`return {"A": gpu.count * 2 + len(gpu.indexes)}`, true},

		"text":                             {`return {"A": "x"}`, false},
		"empty text":                       {`return {"A": 1 if gpu.count < 2 else ""}`, false},
		"empty piece of digits":            {`return {"A": "01"[0:0]}`, false},
		"empty piece behind a name":        {"\n    a = \"01\"\n    return {\"A\": a[gpu.count:]}", false},
		"card's item taken zero times":     {"\n    gpu.indexes[0] = \"1\"\n    return {\"A\": gpu.indexes[0] * 0}", false},
		"text in lower case":               {`return {"A": 1, "b": 2}`, false},
		"address":                          {`return {"A": "10.0.0.1"}`, false},
		"piece of a decimal":               {`return {"A": "0.25"[1:2] if gpu.count > 1 else 1}`, false},
		"character of a list of digits":    {`return {"A": "0,1"[1]}`, false},
		"character behind a name":          {"\n    a = {24: \"0,1\"}\n    return {\"A\": a[24][gpu.count]}", false},
		"decimals put together":            {"\n    gpu.indexes[0] = \"10.0\"\n    return {\"A\": gpu.indexes[0] + gpu.indexes[0]}", false},
		"bytes":                            {`return {"A": len(b"x")}`, false},
		"behind an index of a mixed value": {`return {"A": [1, ["x"]][gpu.count][0]}`, false},
		"behind a comparison":              {`return {"A": gpu.count == 1 and "x"}`, false},
		"beside a comparison":              {`return {"A": gpu.vendor in ["nvidia", "amd"]}`, false},
		"reassigned False":                 {"\n    False = \"x\"\n    return {\"A\": False}", false},
		"reassigned function":              {"\n    accept = min\n    return accept(1, 2)", false},
		"function as a value":              {`return {"A": max(1, 2, key=len)}`, false},
		"text only from names":             {`return {"A": gpu.names[0]}`, false},
		"text only from the vendor":        {`return {"A": gpu.vendor}`, false},
		"unknown field":                    {`return {"A": gpu.driver}`, false},
		"gpu itself":                       {"\n    g = gpu\n    return {\"A\": g.count}", false},
		"gpu assigned":                     {"\n    gpu = 1\n    return {\"A\": 1}", false},
		"reason read back":                 {`return {"A": reject("x").reason}`, false},
		"reason kept":                      {"\n    a = reject(\"x\")\n    return a", false},
		"reason beside another answer":     {`return reject("x") if gpu.count < 2 else {"A": 1}`, false},
		"key taken by a loop":              {"\n    a = 1\n    d = {\"KEY\": 1}\n    for k in d:\n        a = k\n    return {\"A\": a}", false},
		"key taken by a literal's loop":    {"\n    a = 1\n    for k in {\"KEY\": 1}:\n        a = k\n    return {\"A\": a}", false},
		"key taken apart":                  {"\n    a, b = {\"X\": 1, \"Y\": 2}\n    return {\"A\": a}", false},
		"key taken apart by a loop":        {"\n    for a, b in [{\"X\": 1, \"Y\": 2}]:\n        c = a\n    return {\"A\": c}", false},
		"key taken by max":                 {"\n    d = {\"KEY\": 1}\n    return {\"A\": max(d)}", false},
		"keys as arguments":                {"\n    d = {\"X\": 1, \"Y\": 2}\n    return {\"A\": max(*d)}", false},
		"key of an answer":                 {"\n    for k in accept(1, {\"KEY\": 1}).variables:\n        a = k\n    return {\"A\": a}", false},
		"function inside":                  {"\n    def f():\n        return 1\n    return {\"A\": 1}", false},
		"lambda":                           {"\n    f = lambda: 1\n    return {\"A\": 1}", false},
		"text without use":                 {"\"about\"\n    return {\"A\": 1}", false},
		"does not parse":                   {`return {`, false},
	} {
		if got := NumbersOnly(resolverOf(tc.body)); got != tc.want {
			t.Errorf("%s: %t, want %t", name, got, tc.want)
		}
	}
	chain := "a0 = \"x\"\n"
	for i := range 200 {
		chain += fmt.Sprintf("    a%d = a%d\n", i+1, i)
	}
	if NumbersOnly(resolverOf(chain + "    return {\"A\": a200}")) {
		t.Error("a text behind a long chain of assignments is missed")
	}
}

// Every field of gpu is a number, or a list of them, or known to be text. A
// new field counts as text until it is listed.
func TestEveryCardFieldIsClassified(t *testing.T) {
	text := []string{"names", "vendor"}
	gpu := GPU{Count: 1, Vendor: "nvidia", Names: []string{"card"}, MemoriesGiB: []float64{24}, MinMemoryGiB: 24, Indexes: []int{0}, NNodes: 1}
	value := gpuValue(gpu).(starlark.HasAttrs)
	var holdsText func(v starlark.Value) bool
	holdsText = func(v starlark.Value) bool {
		switch v := v.(type) {
		case starlark.Int, starlark.Float, starlark.Bool:
			return false
		case *starlark.List:
			if v.Len() == 0 {
				t.Fatal("give the sample an item")
			}
			return holdsText(v.Index(0))
		}
		return true
	}
	for _, name := range value.AttrNames() {
		field, err := value.Attr(name)
		if err != nil {
			t.Fatal(err)
		}
		if listed := slices.Contains(numberFields, name); listed == slices.Contains(text, name) || listed && holdsText(field) {
			t.Errorf("gpu.%s: list it in numberFields if it only holds numbers and booleans, else here", name)
		}
		if NumbersOnly(resolverOf("return {\"A\": gpu."+name+"}")) != slices.Contains(numberFields, name) {
			t.Errorf("gpu.%s is not read as it is listed", name)
		}
	}
	if len(value.AttrNames()) != len(numberFields)+len(text) {
		t.Errorf("a listed field no longer exists: %v", value.AttrNames())
	}
}

func TestVariableNames(t *testing.T) {
	for body, want := range map[string]string{
		`return {"A": 1, "GPUWORKS_B": 2}`:                   "A GPUWORKS_B true",
		"v = {}\n    v[\"\\x41\"] = 1\n    return v":         "A true",
		"v, w = {}, 1\n    v[\"A\"], w = 1, 2\n    return v": "A true",
		"k = \"A\"\n    return {k: 1}":                       "false",
		"v = {}\n    v[gpu.names[0]] = 1\n    return v":      "false",
		`return reject("A")`:                                 "true",

		// The items of a loop over written-out texts are the only names.
		"v = {}\n    for k in [\"A\", \"B\"]:\n        v[k] = 1\n    return v":                                     "A B true",
		"v = {}\n    for k in (\"A\", \"B\"):\n        v = v | {k: 1}\n    return v":                               "A B true",
		"v = {}\n    for k in [\"A\"]:\n        v[k] = 1\n    for k in [\"B\"]:\n        v[k] = 1\n    return v":   "A B true",
		"v = {}\n    for k in [\"A\", gpu.names[0]]:\n        v[k] = 1\n    return v":                              "false",
		"v = {}\n    for k in gpu.names:\n        v[k] = 1\n    return v":                                          "false",
		"v, l = {}, [\"A\"]\n    for k in l:\n        v[k] = 1\n    return v":                                      "false",
		"v = {}\n    for k in {\"A\": 1}:\n        v[k] = 1\n    return v":                                         "A false",
		"v = {}\n    for k in [\"A\"]:\n        v[k] = 1\n    for k in gpu.names:\n        v[k] = 1\n    return v": "false",
		"v = {}\n    for k in [\"A\"]:\n        k = gpu.vendor\n        v[k] = 1\n    return v":                    "false",
		"v = {}\n    for k in [\"A\"]:\n        (k, n) = (gpu.vendor, 1)\n        v[k] = 1\n    return v":          "false",
		"v = {}\n    for k, n in [(\"A\", 1)]:\n        v[k] = 1\n    return v":                                    "false",
		"v = {}\n    for k in [\"AB\"]:\n        v[k[0]] = 1\n    return v":                                        "false",
		"v = {}\n    for k in [\"AB\"]:\n        v[k[1:]] = 1\n    return v":                                       "false",
		"v = {}\n    for k in [\"A\"]:\n        v[k + \"B\"] = 1\n    return v":                                    "false",
		"v = {}\n    for k in [\"A\"]:\n        v[k * 2] = 1\n    return v":                                        "false",
		"v = {}\n    for k in [\"A%s\"]:\n        v[k % gpu.vendor] = 1\n    return v":                             "false",
		"v = {}\n    for gpu in [\"A\"]:\n        v[gpu] = 1\n    return v":                                        "false",
		"def f(k):\n        return {k: 1}\n    for k in [\"A\"]:\n        v = f(gpu.vendor)\n    return v":         "false",
		"f = lambda k: {k: 1}\n    for k in [\"A\"]:\n        v = f(gpu.vendor)\n    return v":                     "false",
		"v = [{k: 1} for k in gpu.names][0]\n    for k in [\"A\"]:\n        v[k] = 1\n    return v":                "false",
	} {
		names, all := VariableNames(resolverOf(body))
		if got := strings.TrimSpace(strings.Join(append(names, fmt.Sprint(all)), " ")); !reflect.DeepEqual(got, want) {
			t.Errorf("%s: %q, want %q", body, got, want)
		}
	}
}
