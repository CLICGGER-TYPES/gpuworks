package inferencecatalog

import (
	"context"
	"slices"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
)

const copyID = tunedID + "-copy"

// cloned is a clone of the whole template under no given ID up to its
// package.
var cloned = []string{"lock", "model " + tunedID, "model " + copyID, readDocs, readAsset, "model " + draftID, "put"}

func TestCloneCopiesUnderANewIdentity(t *testing.T) {
	f := newLibraryFake(t)
	row := f.rows[tunedID]
	row.ID, row.Source = 3, "upstream"
	row.Specs[0].ID, row.Specs[0].ModelID = 4, 3
	f.rows[tunedID] = row
	created, err := f.library().Clone(context.Background(), CloneRequest{SourceModelID: tunedID, SpecSource: "user", SpecName: "fast"})
	if err != nil || created.ModelID != copyID || created.ID == 0 {
		t.Fatalf("created %+v: %v", created, err)
	}
	f.wantCalls(t, calls(cloned, []string{"import false " + copyID, "model " + copyID}, pruned)...)
	written := f.written[0]
	if written.Source != "user" || written.DisplayTitle != "Tuned Copy" || written.PackageDigest != storedDigest || len(written.Specs) != 1 ||
		written.Specs[0].ID != 0 || written.Specs[0].ModelID != 0 || written.Specs[0].PackageDigest != storedDigest {
		t.Fatalf("written %+v", written)
	}
	if source := f.rows[tunedID]; source.ID != 3 || source.Specs[0].ID != 4 || source.Specs[0].PackageDigest != specDigest {
		t.Fatalf("the source changed: %+v", source)
	}
	pkg, err := LoadPackage(f.put)
	if err != nil || !slices.ContainsFunc(pkg.Catalog.Models, func(m InferenceModel) bool { return m.ModelID == copyID }) {
		t.Fatalf("package %+v: %v", pkg, err)
	}

	// The next copy takes the next free ID; a given one is normalized.
	f.calls = nil
	if created, err = f.library().Clone(context.Background(), CloneRequest{SourceModelID: tunedID, ModelID: " ", DisplayTitle: " Mine "}); err != nil || created.ModelID != copyID+"-2" || created.DisplayTitle != "Mine" {
		t.Fatalf("created %+v: %v", created, err)
	}
	if want := []string{"lock", "model " + tunedID, "model " + copyID, "model " + copyID + "-2", readDocs}; !slices.Equal(f.calls[:len(want)], want) {
		t.Fatalf("calls = %q", f.calls)
	}
	f.calls = nil
	if created, err = f.library().Clone(context.Background(), CloneRequest{SourceModelID: tunedID, ModelID: " ACME/Mine "}); err != nil || created.ModelID != "acme/mine" {
		t.Fatalf("created %+v: %v", created, err)
	}
	f.wantCalls(t, calls([]string{"lock", "model " + tunedID, readDocs, readAsset, "model " + draftID, "put", "import false acme/mine", "model acme/mine"}, pruned)...)
}

func TestCloneWithoutFilesNeedsNoPackage(t *testing.T) {
	f := newLibraryFake(t)
	row := f.rows[tunedID]
	row.ReadmeEN, row.Specs[0].Assets = "", ""
	f.rows[tunedID] = row
	if _, err := f.withoutPackages().Clone(context.Background(), CloneRequest{SourceModelID: tunedID}); err != nil {
		t.Fatal(err)
	}
	f.wantCalls(t, "lock", "model "+tunedID, "model "+copyID, "import false "+copyID, "model "+copyID, "unlock")
	if f.written[0].PackageDigest != "" || f.written[0].Specs[0].PackageDigest != "" {
		t.Fatalf("written %+v", f.written[0])
	}
}

func TestCloneRefusals(t *testing.T) {
	failure := func(kind Kind, is error) func(*testing.T, error) {
		return func(t *testing.T, err error) { t.Helper(); wantFailure(t, err, kind, is) }
	}
	uncoded := func(kind Kind, text string) func(*testing.T, error) {
		return func(t *testing.T, err error) { t.Helper(); wantUncoded(t, err, kind, text) }
	}
	failing := func(name string, err error) func(*libraryFake) {
		return func(f *libraryFake) { f.fail[name] = err }
	}
	unlock := []string{"unlock"}
	written := calls(cloned, []string{"import false " + copyID})
	for _, tc := range []struct {
		name  string
		req   CloneRequest
		set   func(*libraryFake)
		check func(*testing.T, error)
		calls []string
	}{
		{"no such template", CloneRequest{SpecName: "half"}, func(f *libraryFake) { delete(f.rows, tunedID) }, failure(KindNotFound, store.ErrNotFound), calls(cloned[:2], unlock)},
		{"the template cannot be read", CloneRequest{}, failing("model", errDisk), failure(KindNotFound, errDisk), calls(cloned[:2], unlock)},
		{"half a choice", CloneRequest{SpecName: "fast", ModelID: "not valid"}, nil, func(t *testing.T, err error) {
			wantRefusal(t, err, KindInvalid, messages.ErrorTemplateExportSelection, "choose a spec and its source together", nil)
		}, calls(cloned[:2], unlock)},
		{"no such spec", CloneRequest{SpecSource: "user", SpecName: "slow"}, nil, failure(KindNotFound, store.ErrInferenceSpecNotFound), calls(cloned[:2], unlock)},
		{"a name of two specs", CloneRequest{}, func(f *libraryFake) {
			row := f.rows[tunedID]
			row.Specs = append(slices.Clone(row.Specs), row.Specs[0])
			f.rows[tunedID] = row
		}, func(t *testing.T, err error) {
			wantRefusal(t, err, KindConflict, messages.ErrorTemplateExportSelection, "select one spec when built-in and user specs share a name", nil)
		}, calls(cloned[:2], unlock)},
		{"a free ID cannot be told", CloneRequest{}, failing("model "+copyID, errDisk), failure(KindInternal, errDisk), calls(cloned[:3], unlock)},
		{"an ID no template can have", CloneRequest{ModelID: "not valid"}, nil, uncoded(KindInvalid, "requires a valid model_id"), calls(cloned[:2], unlock)},
		{"the documentation cannot be read", CloneRequest{}, failing("documentation", errDisk),
			uncoded(KindInternal, "read source template acme/tuned documentation README.en.md: disk I/O error"), calls(cloned[:4], unlock)},
		{"the asset cannot be read", CloneRequest{}, failing("asset", errDisk),
			uncoded(KindInternal, "read source template acme/tuned user asset assets/serve.py: disk I/O error"), calls(cloned[:5], unlock)},
		{"a row that does not decode", CloneRequest{}, func(f *libraryFake) { f.rows[tunedID].Specs[0].Args = "{" }, func(t *testing.T, err error) {
			if err == nil || KindOf(err) != KindInternal || !strings.Contains(err.Error(), "args") {
				t.Fatalf("err = %v", err)
			}
		}, calls(cloned[:5], unlock)},
		{"the mounted model cannot be read", CloneRequest{}, failing("model "+draftID, errDisk), failure(KindInternal, errDisk), calls(cloned[:6], unlock)},
		{"the package is not stored", CloneRequest{}, failing("put", errDisk),
			uncoded(KindInternal, "persist cloned inference catalog package: disk I/O error"), calls(cloned, unlock)},
		{"the specs exist", CloneRequest{}, failing("import", store.ErrInferenceCatalogConflict), failure(KindConflict, store.ErrInferenceCatalogConflict), calls(written, discarded)},
		{"the write fails", CloneRequest{}, failing("import", errDisk), failure(KindInvalid, errDisk), calls(written, discarded)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newLibraryFake(t)
			if tc.set != nil {
				tc.set(f)
			}
			tc.req.SourceModelID = tunedID
			created, err := f.library().Clone(context.Background(), tc.req)
			if created != nil || f.written != nil {
				t.Fatalf("a refusal answers %+v, wrote %+v", created, f.written)
			}
			tc.check(t, err)
			f.wantCalls(t, tc.calls...)
		})
	}

	t.Run("the copy does not read back", func(t *testing.T) {
		f := newLibraryFake(t)
		f.fail["model "+copyID], f.passes["model "+copyID] = errDisk, 1
		created, err := f.library().Clone(context.Background(), CloneRequest{SourceModelID: tunedID})
		wantFailure(t, err, KindInternal, errDisk)
		if created != nil || len(f.written) != 1 {
			t.Fatalf("created %+v, wrote %+v", created, f.written)
		}
		// It is committed, so its package stays.
		f.wantCalls(t, calls(written, []string{"model " + copyID}, pruned)...)
	})
	t.Run("no package storage", func(t *testing.T) {
		f := newLibraryFake(t)
		_, err := f.withoutPackages().Clone(context.Background(), CloneRequest{SourceModelID: tunedID})
		wantUncoded(t, err, KindInternal, "catalog package storage is unavailable")
		f.wantCalls(t, calls(cloned[:3], unlock)...)
	})
}
