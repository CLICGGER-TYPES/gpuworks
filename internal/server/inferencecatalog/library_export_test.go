package inferencecatalog

import (
	"bytes"
	"io/fs"
	"maps"
	"slices"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
)

const (
	readDocs  = "documentation " + modelDigest + " " + tunedID + " " + tunedReadme
	readAsset = "asset " + specDigest + " " + tunedID + " " + tunedAsset
)

func TestSnapshotReadsEverythingUnderTheLock(t *testing.T) {
	for _, choice := range [][2]string{{"", ""}, {"user", "fast"}} {
		f := newLibraryFake(t)
		snapshot, err := f.library().Snapshot(tunedID, choice[0], choice[1])
		if err != nil {
			t.Fatal(err)
		}
		want := []string{"lock", "model " + tunedID, "model " + draftID, readDocs, readAsset, "unlock"}
		f.wantCalls(t, want...)
		if !maps.EqualFunc(snapshot.Files, tunedFiles(), bytes.Equal) {
			t.Fatalf("files = %q", snapshot.Files)
		}
		data, err := snapshot.Archive()
		if err != nil {
			t.Fatal(err)
		}
		f.wantCalls(t, want...)
		archive, err := ReadPackageArchive(bytes.NewReader(data))
		if err != nil || len(archive.Package.Catalog.Models) != 2 {
			t.Fatalf("archive %+v: %v", archive.Package, err)
		}
	}
}

func TestSnapshotRefusals(t *testing.T) {
	first := []string{"lock", "model " + tunedID, "unlock"}
	components := []string{"lock", "model " + tunedID, "model " + draftID, "unlock"}
	tuned := func(change func(*store.InferenceModel)) func(*libraryFake) {
		return func(f *libraryFake) {
			row := f.rows[tunedID]
			row.Specs = slices.Clone(row.Specs)
			change(&row)
			f.rows[tunedID] = row
		}
	}
	for _, tc := range []struct {
		name         string
		source, spec string
		set          func(*libraryFake)
		check        func(*testing.T, error)
		calls        []string
	}{
		{"no such template, whatever the choice", "elsewhere", "", func(f *libraryFake) { delete(f.rows, tunedID) },
			func(t *testing.T, err error) { wantFailure(t, err, KindNotFound, store.ErrNotFound) }, first},
		{"the template cannot be read", "", "", func(f *libraryFake) { f.fail["model "+tunedID] = errDisk },
			func(t *testing.T, err error) { wantFailure(t, err, KindInternal, errDisk) }, first},
		{"half a choice", "user", "", nil, func(t *testing.T, err error) {
			wantRefusal(t, err, KindInvalid, messages.ErrorTemplateExportSelection, "choose a spec and its source together", nil)
		}, first},
		{"a row that does not decode", "", "", tuned(func(row *store.InferenceModel) { row.Specs[0].Args = "{" }),
			func(t *testing.T, err error) { wantInvalidDocument(t, err, "args") }, first},
		{"the mounted model cannot be read", "", "", func(f *libraryFake) { f.fail["model "+draftID] = errDisk },
			func(t *testing.T, err error) { wantInvalidDocument(t, err, errDisk.Error()) }, components},
		{"the documentation cannot be read", "", "", func(f *libraryFake) { f.fail["documentation"] = errDisk },
			func(t *testing.T, err error) {
				wantInvalidDocument(t, err, "read source template acme/tuned documentation README.en.md: disk I/O error")
			}, slices.Insert(slices.Clone(components), 3, readDocs)},
		{"the asset cannot be read", "", "", func(f *libraryFake) { f.fail["asset"] = errDisk },
			func(t *testing.T, err error) {
				wantInvalidDocument(t, err, "read source template acme/tuned user asset assets/serve.py: disk I/O error")
			}, slices.Insert(slices.Clone(components), 3, readDocs, readAsset)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newLibraryFake(t)
			if tc.set != nil {
				tc.set(f)
			}
			snapshot, err := f.library().Snapshot(tunedID, tc.source, tc.spec)
			if snapshot != nil {
				t.Fatalf("a refusal answers %+v", snapshot)
			}
			tc.check(t, err)
			f.wantCalls(t, tc.calls...)
		})
	}

	f := newLibraryFake(t)
	for _, id := range []string{"", " "} {
		_, err := f.library().Snapshot(id, "elsewhere", "")
		wantRefusal(t, err, KindInvalid, messages.ErrorInferenceTemplateModelRequired, "model_id is required", nil)
	}
	f.wantCalls(t)
}

// A mounted model the server does not have is found when the archive is
// validated, not when its inputs are read.
func TestArchiveRefusesAnIncompleteTemplate(t *testing.T) {
	f := newLibraryFake(t)
	delete(f.rows, draftID)
	snapshot, err := f.library().Snapshot(tunedID, "", "")
	if err != nil {
		t.Fatal(err)
	}
	data, err := snapshot.Archive()
	if len(data) != 0 {
		t.Fatal("a refusal answers an archive")
	}
	wantInvalidDocument(t, err, "missing original model "+draftID)
}

func TestSelectPortableSpecs(t *testing.T) {
	specs := func(named ...string) *store.InferenceModel {
		row := &store.InferenceModel{}
		for _, name := range named {
			source, spec, _ := strings.Cut(name, "/")
			row.Specs = append(row.Specs, store.InferenceSpecRow{Source: source, Name: spec})
		}
		return row
	}
	const together, one = "choose a spec and its source together", "select one spec when built-in and user specs share a name"
	for _, tc := range []struct {
		source, spec string
		row          *store.InferenceModel
		kind         Kind
		text         string
		left         []string
	}{
		{"", "", specs("upstream/a", "user/b"), 0, "", []string{"upstream/a", "user/b"}},
		{"user", "a", specs("upstream/a", "user/a"), 0, "", []string{"user/a"}},
		{"upstream", "a", specs("upstream/a", "user/a"), 0, "", []string{"upstream/a"}},
		{"", "", specs("upstream/a", "user/a"), KindConflict, one, nil},
		{"user", "", specs("user/a"), KindInvalid, together, nil},
		{"", "a", specs("user/a"), KindInvalid, together, nil},
		{"elsewhere", "a", specs("elsewhere/a"), KindInvalid, together, nil},
		{"user", "a", specs("upstream/a"), KindNotFound, "", nil},
	} {
		before := slices.Clone(tc.row.Specs)
		err := SelectPortableSpecs(tc.row, tc.source, tc.spec)
		switch {
		case tc.left != nil:
			if err != nil {
				t.Fatalf("%q %q: %v", tc.source, tc.spec, err)
			}
			before = specs(tc.left...).Specs
		case tc.text != "":
			wantRefusal(t, err, tc.kind, messages.ErrorTemplateExportSelection, tc.text, nil)
		default:
			wantFailure(t, err, tc.kind, store.ErrInferenceSpecNotFound)
		}
		if !slices.EqualFunc(tc.row.Specs, before, func(a, b store.InferenceSpecRow) bool { return a.Source == b.Source && a.Name == b.Name }) {
			t.Fatalf("%q %q leaves %+v", tc.source, tc.spec, tc.row.Specs)
		}
	}
}

func TestTemplateFilesNameTheNewModelAndRefuseTwoContents(t *testing.T) {
	f := newLibraryFake(t)
	row := f.rows[tunedID]
	files, err := f.library().TemplateFiles(row, "acme/copy")
	if err != nil || len(files) != 2 || files["models/acme/copy/"+tunedReadme] == nil || files["models/acme/copy/"+tunedAsset] == nil {
		t.Fatalf("files = %q, %v", files, err)
	}

	// A spec that names no package reads the model's.
	other := row.Specs[0]
	other.Name, other.PackageDigest = "other", ""
	row.Specs = append(slices.Clone(row.Specs), other)
	f.files[modelDigest+" "+tunedID+" "+tunedAsset] = tunedAssetData
	if files, err := f.library().TemplateFiles(row, tunedID); err != nil || len(files) != 2 {
		t.Fatalf("the same content twice: %q %v", files, err)
	}
	f.files[modelDigest+" "+tunedID+" "+tunedAsset] = []byte("print('other')\n")
	const conflict = "catalog sources for acme/tuned use different content at assets/serve.py; give each user spec a unique asset path"
	if files, err := f.library().TemplateFiles(row, tunedID); err == nil || files != nil || err.Error() != conflict {
		t.Fatalf("two contents at one path: %q %v", files, err)
	}

	f.files = nil
	if _, err := f.library().ReadDocumentation(row, tunedReadme); err != fs.ErrNotExist {
		t.Fatalf("no documentation: %v", err)
	}
	if _, err := f.library().ReadSpecAsset(row, row.Specs[0], tunedAsset); err != fs.ErrNotExist {
		t.Fatalf("no asset: %v", err)
	}
	row.Specs[0].Assets = "{"
	row.ReadmeEN = ""
	if _, err := f.library().TemplateFiles(row, tunedID); err == nil || !strings.HasPrefix(err.Error(), "decode source template acme/tuned/fast assets: ") {
		t.Fatalf("unreadable assets: %v", err)
	}
}

func TestDocumentsResolveTheModelsTheServerHas(t *testing.T) {
	alone := func() FlatCatalog { return FlatCatalog{Models: tunedCatalog().Models[:1]} }
	f := newLibraryFake(t)
	document := alone()
	if err := f.library().ValidateDocument(&document); err != nil || len(document.Models) != 1 {
		t.Fatalf("validated %+v: %v", document.Models, err)
	}
	rows, err := f.library().StoreModels(alone())
	if err != nil || len(rows) != 1 || rows[0].ModelID != tunedID {
		t.Fatalf("rows %+v: %v", rows, err)
	}
	// Reading them takes no lock, and a model the document carries is not read.
	f.wantCalls(t, "model "+draftID, "model "+draftID)
	f.calls = nil
	if rows, err := f.library().StoreModels(tunedCatalog()); err != nil || len(rows) != 2 {
		t.Fatalf("rows %+v: %v", rows, err)
	}
	f.wantCalls(t)

	f.fail["model"] = errDisk
	document = alone()
	if err := f.library().ValidateDocument(&document); err != errDisk {
		t.Fatalf("validation without the store: %v", err)
	}
	if _, err := f.library().StoreModels(alone()); err != errDisk {
		t.Fatalf("rows without the store: %v", err)
	}
	delete(f.fail, "model")
	delete(f.rows, draftID)
	if err := f.library().ValidateDocument(&document); err == nil || !strings.Contains(err.Error(), "missing original model "+draftID) {
		t.Fatalf("an unknown mounted model: %v", err)
	}
	if _, err := f.library().StoreModels(alone()); err == nil || !strings.Contains(err.Error(), "missing original model "+draftID) {
		t.Fatalf("an unknown mounted model: %v", err)
	}

	kept := ModelsNamedIn(tunedCatalog(), FlatCatalog{Models: []InferenceModel{{ModelID: " ACME/Draft "}}})
	if len(kept.Models) != 1 || kept.Models[0].ModelID != draftID {
		t.Fatalf("kept %+v", kept.Models)
	}
}
