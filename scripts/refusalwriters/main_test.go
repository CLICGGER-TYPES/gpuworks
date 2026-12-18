package main

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

// fixtureWant is the places of testdata/writers marked "// counted", in the
// files the build with tags compiles.
func fixtureWant(t *testing.T, files ...string) []string {
	t.Helper()
	var want []string
	for _, file := range files {
		src, err := os.ReadFile(filepath.Join("testdata", "writers", file))
		if err != nil {
			t.Fatal(err)
		}
		for i, line := range strings.Split(string(src), "\n") {
			if strings.HasSuffix(line, "// counted") {
				want = append(want, fmt.Sprintf("testdata/writers/%s:%d", file, i+1))
			}
		}
	}
	sort.Strings(want)
	return want
}

// The budget cluster_refusal_writers counts each place that sets Retry-After
// or X-Gpuworks-Refusal on a response, by value through a constant and in
// either case, and not a request's headers, a client's response, a name that
// is not a constant or a test file (ADR 0147 decision 2). A place only a
// tagged build compiles counts when the tags are given.
//
// go test ./scripts/refusalwriters
func TestCountFindsTheResponsesRefusalHeaders(t *testing.T) {
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	got, err := count(wd, []string{"./testdata/writers"}, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	if want := fixtureWant(t, "writers.go"); fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("untagged = %v, want %v", got, want)
	}
	got, err = count(wd, []string{"./testdata/writers"}, "fixturetag", nil)
	if err != nil {
		t.Fatal(err)
	}
	if want := fixtureWant(t, "writers.go", "tagged.go"); fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("with the tag = %v, want %v", got, want)
	}
}

// One more place that sets the header on a response is one more in the
// count (ADR 0147, verification of the budgets).
func TestOneMoreWriterCountsOneMore(t *testing.T) {
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	before, err := count(wd, []string{"./testdata/writers"}, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	added := filepath.Join(wd, "testdata", "writers", "added.go")
	overlay := map[string][]byte{added: []byte(`package writers

import "net/http"

func added(w http.ResponseWriter) {
	w.Header().Set(refusalHeader, "stopping")
}
`)}
	after, err := count(wd, []string{"./testdata/writers"}, "", overlay)
	if err != nil {
		t.Fatal(err)
	}
	if len(after) != len(before)+1 || !strings.Contains(fmt.Sprint(after), "testdata/writers/added.go:6") {
		t.Fatalf("with one more writer = %v, was %v: want one more, at added.go:6", after, before)
	}
}

// A package that does not type-check is an error, not a count.
func TestABrokenPackageIsAnError(t *testing.T) {
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	broken := filepath.Join(wd, "testdata", "writers", "broken.go")
	overlay := map[string][]byte{broken: []byte("package writers\n\nfunc broken() { undefined() }\n")}
	if got, err := count(wd, []string{"./testdata/writers"}, "", overlay); err == nil {
		t.Fatalf("a package that does not type-check counted %v", got)
	}
}
