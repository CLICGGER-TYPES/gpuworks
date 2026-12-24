package inferencecatalog

import (
	"bytes"
	"context"
	"reflect"
	"slices"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/modelmeta"
	"gpuworks.ai/gpuworks/internal/server/store"
)

const (
	filesNeedPackage = "catalog assets and documentation require a .gpuworks-catalog.tar.gz package, or overwrite of an existing packaged model"
	plainYAML        = `models:
- model_id: acme/plain
  source: user
  specs:
  - name: asked
    engine: vllm
    image: vllm:test
    weights: {quantization: bf16, sources: [{modelscope: acme/away}, {huggingface: {repo_id: acme/plain, revision: main, subfolder: bf16}}, {huggingface: acme/later}]}
    gpus: {vendor: nvidia}
  - name: stated
    engine: vllm
    image: vllm:test
    weight_bytes: 9
    weights: {quantization: bf16, sources: [{huggingface: acme/plain}]}
    gpus: {vendor: nvidia}
`
)

// tunedArchive is tunedCatalog as a package archive.
func tunedArchive(t *testing.T) []byte {
	t.Helper()
	tree, err := BuildPackageFS("2026-12-01T00:00:00Z", tunedCatalog(), tunedFiles())
	if err != nil {
		t.Fatal(err)
	}
	var archive bytes.Buffer
	if err := PackPackage(&archive, tree); err != nil {
		t.Fatal(err)
	}
	return archive.Bytes()
}

// tunedDocument is the installed template as the editor gives it: alone,
// naming files and a mounted model it does not carry.
func tunedDocument(t *testing.T, f *libraryFake) []byte {
	t.Helper()
	document, err := EditableYAML(f.rows[tunedID], "")
	if err != nil {
		t.Fatal(err)
	}
	return document
}

func calls(groups ...[]string) []string { return slices.Concat(groups...) }

var (
	pruned    = []string{"gc-references", "prune", "received-references", "prune-received original", "unlock"}
	discarded = []string{"references", "remove " + storedDigest, "unlock"}
	// edited is an overwrite with tunedDocument up to its package: the
	// document is checked before the lock.
	edited = []string{"model " + draftID, "lock", "model " + tunedID, readDocs, readAsset, "model " + draftID, "put"}
)

// ask is a site that knows acme/plain and acme/later, recorded among the
// library's calls.
func (f *libraryFake) ask(ctx context.Context, source, repo, revision, subfolder, sourceURL string) (*modelmeta.Meta, error) {
	if err := f.call("ask", source, repo, revision, subfolder, sourceURL); err != nil {
		return nil, err
	}
	if repo == "acme/away" {
		return nil, ctx.Err()
	}
	return &modelmeta.Meta{WeightBytes: 12}, nil
}

func TestImportAsksForSizesBeforeTheLock(t *testing.T) {
	asked := []string{"ask modelscope acme/away   ", "ask huggingface acme/plain main bf16 "}
	written := calls([]string{"lock", "import false acme/plain"}, pruned)
	for _, tc := range []struct {
		name  string
		fetch func(*libraryFake) FetchModelMeta
		size  int64
		calls []string
	}{
		{"asked in the sources' order", func(f *libraryFake) FetchModelMeta { return f.ask }, 12, calls(asked, written)},
		{"nobody answers", func(f *libraryFake) FetchModelMeta { f.fail["ask"] = errDisk; return f.ask }, 0,
			calls(asked, []string{"ask huggingface acme/later   "}, written)},
		{"nobody to ask", func(*libraryFake) FetchModelMeta { return nil }, 0, written},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newLibraryFake(t)
			imported, err := f.library().Import(context.Background(), []byte(plainYAML), false, tc.fetch(f))
			if err != nil || !reflect.DeepEqual(imported, &Imported{Models: 1}) {
				t.Fatalf("imported %+v: %v", imported, err)
			}
			f.wantCalls(t, tc.calls...)
			specs := f.written[0].Specs
			if len(specs) != 2 || specs[0].WeightBytes != tc.size || specs[1].WeightBytes != 9 {
				t.Fatalf("written %+v", specs)
			}
		})
	}

	// The sizes are asked for before the document is refused for its files.
	f := newLibraryFake(t)
	document := strings.Replace(plainYAML, "  source: user\n", "  source: user\n  readme_en: README.en.md\n", 1)
	_, err := f.library().Import(context.Background(), []byte(document), false, f.ask)
	wantRefusal(t, err, KindInvalid, messages.ErrorCatalogPackageRequiredForFiles, filesNeedPackage, nil)
	f.wantCalls(t, asked...)
}

func TestImportPackage(t *testing.T) {
	f := newLibraryFake(t)
	imported, err := f.library().Import(context.Background(), tunedArchive(t), true, f.ask)
	if err != nil || !reflect.DeepEqual(imported, &Imported{Models: 2, PackageDigest: storedDigest}) {
		t.Fatalf("imported %+v: %v", imported, err)
	}
	f.wantCalls(t, calls([]string{"lock", "put", "import true " + draftID + " " + tunedID}, pruned)...)
	for _, model := range f.written {
		if model.PackageDigest != storedDigest || len(model.Specs) > 0 && model.Specs[0].PackageDigest != storedDigest {
			t.Fatalf("not attached: %+v", model)
		}
	}
}

func TestImportEditsAPackagedTemplate(t *testing.T) {
	f := newLibraryFake(t)
	document := tunedDocument(t, f)
	// A user spec the document does not name stays in the package.
	row := f.rows[tunedID]
	other := row.Specs[0]
	other.Name, other.Assets = "other", ""
	builtin := other
	builtin.Name, builtin.Source = "builtin", "upstream"
	row.Specs = append(slices.Clone(row.Specs), other, builtin)
	f.rows[tunedID] = row
	imported, err := f.library().Import(context.Background(), document, true, nil)
	if err != nil || imported.Models != 1 || imported.PackageDigest != storedDigest {
		t.Fatalf("imported %+v: %v", imported, err)
	}
	f.wantCalls(t, calls(edited, []string{"load " + storedDigest, "model " + draftID, "import true " + tunedID}, pruned)...)
	var names []string
	for _, spec := range f.written[0].Specs {
		names = append(names, spec.Name)
	}
	slices.Sort(names)
	if !slices.Equal(names, []string{"fast", "other"}) || f.written[0].ReadmeEN != tunedReadme {
		t.Fatalf("written %v %+v", names, f.written[0])
	}

	// The documentation of an upstream model stays with its own package.
	f = newLibraryFake(t)
	row = f.rows[tunedID]
	row.Source = "upstream"
	f.rows[tunedID] = row
	if _, err := f.library().Import(context.Background(), document, true, nil); err != nil {
		t.Fatal(err)
	}
	if slices.Contains(f.calls, readDocs) || f.written[0].ReadmeEN != "" {
		t.Fatalf("calls %q, written %+v", f.calls, f.written[0])
	}
}

func TestImportRefusals(t *testing.T) {
	uncoded := func(text string) func(*testing.T, error) {
		return func(t *testing.T, err error) { t.Helper(); wantUncoded(t, err, KindInvalid, text) }
	}
	invalidWith := func(text string) func(*testing.T, error) {
		return func(t *testing.T, err error) { t.Helper(); wantInvalidDocument(t, err, text) }
	}
	failure := func(kind Kind, is error) func(*testing.T, error) {
		return func(t *testing.T, err error) { t.Helper(); wantFailure(t, err, kind, is) }
	}
	failing := func(name string, err error) func(*libraryFake) {
		return func(f *libraryFake) { f.fail[name] = err }
	}
	draftReads := func(passes int) func(*libraryFake) {
		return func(f *libraryFake) { f.fail["model "+draftID], f.passes["model "+draftID] = errDisk, passes }
	}
	specs := func(change func(f *libraryFake, second *store.InferenceSpecRow)) func(*libraryFake) {
		return func(f *libraryFake) {
			row := f.rows[tunedID]
			second := row.Specs[0]
			second.Name = "second"
			change(f, &second)
			row.Specs = append(slices.Clone(row.Specs), second)
			f.rows[tunedID] = row
		}
	}
	archive := func(t *testing.T, _ *libraryFake) []byte { return tunedArchive(t) }
	plain := func(*testing.T, *libraryFake) []byte { return []byte(plainYAML) }
	text := func(raw string) func(*testing.T, *libraryFake) []byte {
		return func(*testing.T, *libraryFake) []byte { return []byte(raw) }
	}
	archiveWrite := []string{"lock", "put", "import true " + draftID + " " + tunedID}
	unlock := []string{"unlock"}
	for _, tc := range []struct {
		name  string
		raw   func(*testing.T, *libraryFake) []byte
		set   func(*libraryFake)
		check func(*testing.T, error)
		calls []string
	}{
		{"an unreadable archive", text("\x1f\x8bbroken"), nil, invalidWith("open inference catalog package gzip"), nil},
		{"an unreadable document", text("models: {"), nil, invalidWith("parse inference catalog YAML"), nil},
		{"no model", text("models: []"), nil, invalidWith("inference catalog requires at least one model"), nil},
		{"the mounted model cannot be read", tunedDocument, draftReads(0), invalidWith(errDisk.Error()), edited[:1]},
		{"the package is not stored", archive, failing("put", errDisk), invalidWith(errDisk.Error()), []string{"lock", "put", "unlock"}},
		{"a user spec exists", archive, failing("import", store.ErrInferenceCatalogConflict), failure(KindConflict, store.ErrInferenceCatalogConflict), calls(archiveWrite, discarded)},
		{"the write fails", archive, failing("import", errDisk), failure(KindInvalid, errDisk), calls(archiveWrite, discarded)},
		{"the write of a document without files fails", plain, failing("import", errDisk), failure(KindInvalid, errDisk), []string{"lock", "import true acme/plain", "unlock"}},

		{"no template to edit", tunedDocument, func(f *libraryFake) { delete(f.rows, tunedID) },
			uncoded("model acme/tuned has local files but no existing packaged template: " + store.ErrNotFound.Error()), calls(edited[:3], unlock)},
		{"the template to edit cannot be read", tunedDocument, failing("model "+tunedID, errDisk),
			uncoded("model acme/tuned has local files but no existing packaged template: disk I/O error"), calls(edited[:3], unlock)},
		{"another spec of it does not decode", tunedDocument, specs(func(_ *libraryFake, second *store.InferenceSpecRow) { second.Args = "{" }),
			func(t *testing.T, err error) {
				if err == nil || KindOf(err) != KindInvalid || !strings.Contains(err.Error(), "args") {
					t.Fatalf("err = %v", err)
				}
			}, calls(edited[:3], unlock)},
		{"its documentation cannot be read", tunedDocument, failing("documentation", errDisk),
			uncoded("read source template acme/tuned documentation README.en.md: disk I/O error"), calls(edited[:4], unlock)},
		{"its asset cannot be read", tunedDocument, failing("asset", errDisk),
			uncoded("read source template acme/tuned user asset assets/serve.py: disk I/O error"), calls(edited[:5], unlock)},
		{"an asset of a spec that is not the user's", tunedDocument, func(f *libraryFake) { f.rows[tunedID].Specs[0].Source = "upstream" },
			uncoded("model acme/tuned spec fast asset assets/serve.py is not present in an existing user package; import a .gpuworks-catalog.tar.gz package"), calls(edited[:4], unlock)},
		{"two specs with other content at one path", tunedDocument, specs(func(f *libraryFake, second *store.InferenceSpecRow) {
			second.PackageDigest = "second-package"
			f.files["second-package "+tunedID+" "+tunedAsset] = []byte("other")
		}), uncoded("model acme/tuned user specs use different content at assets/serve.py; give each spec a unique asset path"),
			// The spec the document does not name comes first.
			calls(edited[:4], []string{"asset second-package " + tunedID + " " + tunedAsset, readAsset, "unlock"})},
		{"the mounted model cannot be read for the package", tunedDocument, draftReads(1), failure(KindInvalid, errDisk), calls(edited[:6], unlock)},
		{"the edited package is not stored", tunedDocument, failing("put", errDisk),
			uncoded("persist edited inference catalog package: disk I/O error"), calls(edited, unlock)},
		{"the edited package does not load", tunedDocument, failing("load", errDisk), failure(KindInvalid, errDisk),
			calls(edited, []string{"load " + storedDigest}, discarded)},
		{"the mounted model cannot be read for the rows", tunedDocument, draftReads(2), invalidWith(errDisk.Error()),
			calls(edited, []string{"load " + storedDigest, "model " + draftID}, discarded)},
		{"the write of the edit fails", tunedDocument, failing("import", errDisk), failure(KindInvalid, errDisk),
			calls(edited, []string{"load " + storedDigest, "model " + draftID, "import true " + tunedID}, discarded)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newLibraryFake(t)
			raw := tc.raw(t, f)
			if tc.set != nil {
				tc.set(f)
			}
			imported, err := f.library().Import(context.Background(), raw, true, nil)
			if imported != nil || f.written != nil {
				t.Fatalf("a refusal answers %+v, wrote %+v", imported, f.written)
			}
			tc.check(t, err)
			f.wantCalls(t, tc.calls...)
		})
	}

	t.Run("no package storage", func(t *testing.T) {
		f := newLibraryFake(t)
		document := tunedDocument(t, f)
		_, err := f.withoutPackages().Import(context.Background(), []byte("\x1f\x8b"), true, nil)
		wantInvalidDocument(t, err, "catalog package storage is unavailable")
		f.wantCalls(t)
		_, err = f.withoutPackages().Import(context.Background(), document, true, nil)
		wantUncoded(t, err, KindInvalid, "catalog package storage is required to edit template documentation or assets")
		f.wantCalls(t, "model "+draftID, "lock", "unlock")
	})
}

func TestEvaluateNeitherLocksNorWrites(t *testing.T) {
	valid := Evaluation{}
	invalid := func(text string) Evaluation {
		return Evaluation{Errors: []messages.Issue{{Warning: messages.Warning{Code: messages.ErrorCatalogInvalid, Params: map[string]any{"detail": text}}, Error: text}}}
	}
	needsPackage := Evaluation{Errors: []messages.Issue{{Warning: messages.Warning{Code: messages.ErrorCatalogPackageRequiredForFiles}, Error: filesNeedPackage}}}
	draft := "model " + draftID
	f := newLibraryFake(t)
	document, archive := tunedDocument(t, f), tunedArchive(t)
	for _, tc := range []struct {
		name      string
		raw       []byte
		overwrite bool
		passes    int // of the mounted model's reads, before one fails; -1: none does
		want      Evaluation
		calls     []string
	}{
		{"a package", archive, false, -1, valid, nil},
		{"a document", []byte(plainYAML), false, -1, valid, nil},
		{"an edit", document, true, -1, valid, []string{draft, draft}},
		{"files without a package", document, false, -1, needsPackage, []string{draft}},
		{"no model", []byte("models: []"), false, -1, invalid("inference catalog requires at least one model"), nil},
		{"the mounted model cannot be read", document, false, 0, invalid(errDisk.Error()), []string{draft}},
		{"nor for the rows", document, true, 1, invalid(errDisk.Error()), []string{draft, draft}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newLibraryFake(t)
			if tc.passes >= 0 {
				f.fail[draft], f.passes[draft] = errDisk, tc.passes
			}
			// It needs no package storage either.
			if got := f.withoutPackages().Evaluate(tc.raw, tc.overwrite); !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("evaluated %+v, want %+v", got, tc.want)
			}
			f.wantCalls(t, tc.calls...)
		})
	}
	if got := f.library().Evaluate([]byte("\x1f\x8bbroken"), false); len(got.Errors) != 1 || got.Errors[0].Code != messages.ErrorCatalogInvalid || !strings.HasPrefix(got.Errors[0].Error, "open inference catalog package gzip") {
		t.Fatalf("evaluated %+v", got)
	}
}

// An import and its evaluation leave the author the same things to check.
func TestImportAndEvaluateWarnAlike(t *testing.T) {
	document := []byte(strings.Replace(plainYAML, "  - name: asked\n", "  - name: asked\n    display_profile: old\n", 1))
	f := newLibraryFake(t)
	found := f.library().Evaluate(document, false)
	if len(found.Errors) != 0 || len(found.Warnings) != 1 || found.Warnings[0].Code != messages.WarningCatalogDisplayProfileRetired ||
		!reflect.DeepEqual(found.Warnings[0].Params, map[string]any{"model_id": "acme/plain", "spec": "asked"}) || found.Warnings[0].Error == "" {
		t.Fatalf("evaluated %+v", found)
	}
	imported, err := f.library().Import(context.Background(), document, false, nil)
	if err != nil || !reflect.DeepEqual(imported.Warnings, found.Warnings) {
		t.Fatalf("imported %+v: %v", imported, err)
	}
}
