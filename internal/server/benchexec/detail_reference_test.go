package benchexec

import (
	"path/filepath"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/pkg/bench/loadgen"
)

// A server-started run commits what Close answers. That is the published
// name alone, not the writing member's path, so a member whose data
// directory is elsewhere finds the same bytes under the same name in its own
// directory (ADR 0118 decision 12, GWKS-719).
//
//	go test -run '^TestDetailWriterAnswersThePublishedNameNotAPath$' ./internal/server/benchexec/
func TestDetailWriterAnswersThePublishedNameNotAPath(t *testing.T) {
	root := t.TempDir()
	d, err := NewDetailWriter(root, 9, 2, true, 1)
	if err != nil {
		t.Fatal(err)
	}
	d.Add(loadgen.Result{Text: "ok"})
	ref, err := d.Close()
	if err != nil {
		t.Fatal(err)
	}
	if filepath.Base(ref) != ref || !IsPublishedDetailName(ref) {
		t.Fatalf("reference %q, want the published file name alone", ref)
	}
	digest, err := fileSHA256(filepath.Join(root, ref))
	if err != nil || ref != "run-9-point-2-"+digest+".jsonl.gz" {
		t.Fatalf("reference %q names no file with that digest in the artifact directory: %v", ref, err)
	}
	if again, err := d.Close(); err != nil || again != ref {
		t.Fatalf("second Close = %q, %v; want %q", again, err, ref)
	}
}

// Every reader resolves a detail reference by its name in its own artifact
// directory, and only a name that is this point's detail resolves (ADR 0118
// decision 13).
//
//	go test -run '^TestDetailReferenceResolvesThePointsOwnNameOnly$' ./internal/server/benchexec/
func TestDetailReferenceResolvesThePointsOwnNameOnly(t *testing.T) {
	const digest = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	published := "run-9-point-2-" + digest + ".jsonl.gz"
	fixed := "run-9-point-2.jsonl.gz"
	root := filepath.Join(t.TempDir(), "reader", DetailArtifactDirName)
	for _, tc := range []struct {
		ref, name string
	}{
		{published, published},
		{fixed, fixed},
		{"/srv/writer/data/benchmark-artifacts/" + published, published},
		{"/srv/writer/data/benchmark-artifacts/" + fixed, fixed},
		{"data/benchmark-artifacts/" + published, published},
		{"benchmark-artifacts/" + fixed, fixed},
		// Does not resolve.
		{"", ""},
		{"run-9-point-3-" + digest + ".jsonl.gz", ""},
		{"run-8-point-2-" + digest + ".jsonl.gz", ""},
		{"run-09-point-2.jsonl.gz", ""},
		{"run-9-point-02.jsonl.gz", ""},
		{"run-9-point-2-" + strings.ToUpper(digest) + ".jsonl.gz", ""},
		{"run-9-point-2-" + digest[1:] + ".jsonl.gz", ""},
		{"run-9-point-2-" + digest + "0.jsonl.gz", ""},
		{"run-9-point-2-.jsonl.gz", ""},
		{"run-9-point-2.jsonl", ""},
		{"run-9-point-2.jsonl.gz.salvage-1", ""},
		{".run-9-point-2.partial", ""},
		{"tokenizer-shared.json", ""},
		{"/srv/writer/data/tokenizers/" + published, ""},
		{"/srv/writer/data/" + published, ""},
		{"/srv/writer/data/benchmark-artifacts/../benchmark-artifacts/" + published, ""},
		{"/srv/writer/data/benchmark-artifacts//" + published, ""},
		{"./" + published, ""},
		{"benchmark-artifacts\\" + published, ""},
		{published + "\x00", ""},
		{"/srv/writer/data/benchmark-artifacts/", ""},
	} {
		name, ok := DetailReferenceName(tc.ref, 9, 2)
		if ok != (tc.name != "") || name != tc.name {
			t.Errorf("DetailReferenceName(%q) = %q, %v; want %q", tc.ref, name, ok, tc.name)
		}
		path, ok := ResolveDetail(root, tc.ref, 9, 2)
		want := ""
		if tc.name != "" {
			want = filepath.Join(root, tc.name)
		}
		if path != want || ok != (want != "") {
			t.Errorf("ResolveDetail(%q) = %q, %v; want %q", tc.ref, path, ok, want)
		}
	}
}
