package inferencecatalog

import (
	"bytes"
	"errors"
	"io/fs"
	"log/slog"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
)

func TestUpdatePublishesWritesThenPrunesUnderOneLock(t *testing.T) {
	f := newLibraryFake(t)
	f.referenced = []string{modelDigest, storedDigest}
	files := fstest.MapFS{}
	models := []store.InferenceModel{{Specs: make([]store.InferenceSpecRow, 2)}, {}}
	err := f.library().Update(func(change *Change) error {
		if err := change.Put(files); err != nil {
			return err
		}
		if change.Digest != storedDigest || !change.Created {
			t.Fatalf("change = %+v", change)
		}
		change.Attach(models)
		return f.call("write")
	})
	if err != nil {
		t.Fatal(err)
	}
	f.wantCalls(t, "lock", "put", "write", "gc-references", "prune "+modelDigest+" "+storedDigest, "received-references", "prune-received original", "unlock")
	for _, model := range models {
		if model.PackageDigest != storedDigest {
			t.Fatalf("model not attached: %+v", model)
		}
		for _, spec := range model.Specs {
			if spec.PackageDigest != storedDigest {
				t.Fatalf("spec not attached: %+v", spec)
			}
		}
	}
}

// A change that fails takes back the package it stored, unless something
// refers to it or that cannot be told, and prunes nothing.
func TestUpdateDiscardsOnlyItsOwnUnreferencedPackage(t *testing.T) {
	for _, tc := range []struct {
		name string
		set  func(*libraryFake)
		want []string
	}{
		{"stored by this change", func(*libraryFake) {}, []string{"references", "remove " + storedDigest}},
		{"the removal fails", func(f *libraryFake) { f.fail["remove"] = errDisk }, []string{"references", "remove " + storedDigest}},
		{"already stored", func(f *libraryFake) { f.created = false }, nil},
		{"committed by another write", func(f *libraryFake) { f.referenced = []string{modelDigest, storedDigest} }, []string{"references"}},
		{"the references cannot be read", func(f *libraryFake) { f.fail["references"] = errDisk }, []string{"references"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newLibraryFake(t)
			tc.set(f)
			failed := errors.New("write failed")
			err := f.library().Update(func(change *Change) error {
				if err := change.Put(fstest.MapFS{}); err != nil {
					t.Fatal(err)
				}
				return failed
			})
			if err != failed {
				t.Fatalf("err = %v, want the write's own", err)
			}
			f.wantCalls(t, append(append([]string{"lock", "put"}, tc.want...), "unlock")...)
		})
	}
	t.Run("nothing stored", func(t *testing.T) {
		f := newLibraryFake(t)
		f.fail["put"] = errDisk
		if err := f.library().Update(func(change *Change) error { return change.Put(fstest.MapFS{}) }); err != errDisk {
			t.Fatalf("err = %v", err)
		}
		f.wantCalls(t, "lock", "put", "unlock")
	})
}

// The write has committed when the cleanup runs, so what stops the cleanup
// is logged and not answered.
func TestUpdateLogsWhatStopsThePrune(t *testing.T) {
	for _, tc := range []struct {
		name string
		set  func(*libraryFake)
		log  string
		want []string
	}{
		{"no references", func(f *libraryFake) { f.fail["gc-references"] = errDisk }, "list referenced inference catalog packages", []string{"lock", "gc-references", "received-references", "prune-received original", "unlock"}},
		{"no prune", func(f *libraryFake) { f.fail["prune"] = errDisk }, "prune inference catalog packages", []string{"lock", "gc-references", "prune", "received-references", "prune-received original", "unlock"}},
		{"pruned", func(f *libraryFake) { f.pruned = []string{"old"} }, "pruned unreferenced inference catalog packages", []string{"lock", "gc-references", "prune", "received-references", "prune-received original", "unlock"}},
		{"nothing to prune", func(*libraryFake) {}, "", []string{"lock", "gc-references", "prune", "received-references", "prune-received original", "unlock"}},
		{"missing originals list", func(f *libraryFake) { f.fail["received-references"] = errDisk }, "prune received market files", []string{"lock", "gc-references", "prune", "received-references", "unlock"}},
		{"failed original cleanup", func(f *libraryFake) { f.fail["prune-received"] = errDisk }, "prune received market files", []string{"lock", "gc-references", "prune", "received-references", "prune-received original", "unlock"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var logged bytes.Buffer
			for _, log := range []*slog.Logger{nil, slog.New(slog.NewTextHandler(&logged, nil))} {
				f := newLibraryFake(t)
				tc.set(f)
				if err := NewLibrary(f, f, f, time.Now, log).Update(func(*Change) error { return nil }); err != nil {
					t.Fatal(err)
				}
				f.wantCalls(t, tc.want...)
			}
			if (tc.log == "") != (logged.Len() == 0) || !strings.Contains(logged.String(), tc.log) {
				t.Fatalf("logged %q, want %q", logged.String(), tc.log)
			}
		})
	}
}

func TestChangePutsAnOfficialPackage(t *testing.T) {
	f := newLibraryFake(t)
	f.skipped = []Skipped{{ModelID: "acme/newer", Reason: "unknown field"}}
	if err := f.library().Update(func(change *Change) error {
		pkg, skipped, err := change.PutOfficial(fstest.MapFS{})
		if err != nil || len(pkg.Catalog.Models) != 2 || len(skipped) != 1 || change.Digest != storedDigest || !change.Created {
			t.Fatalf("official: %+v %+v %+v %v", pkg, skipped, change, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	f = newLibraryFake(t)
	f.fail["put-official"] = errDisk
	if err := f.library().Update(func(change *Change) error {
		_, _, err := change.PutOfficial(fstest.MapFS{})
		if change.Digest != "" || change.Created {
			t.Fatalf("a refused package was taken: %+v", change)
		}
		return err
	}); err != errDisk {
		t.Fatalf("err = %v", err)
	}
	f.wantCalls(t, "lock", "put-official", "unlock")
}

func TestLibraryWithoutPackageStorage(t *testing.T) {
	f := newLibraryFake(t)
	library := f.withoutPackages()
	for name, put := range map[string]func(*Change) error{
		"put":          func(c *Change) error { return c.Put(fstest.MapFS{}) },
		"put official": func(c *Change) error { _, _, err := c.PutOfficial(fstest.MapFS{}); return err },
	} {
		if err := library.Update(put); err == nil || err.Error() != "catalog package store is unavailable" {
			t.Fatalf("%s: %v", name, err)
		}
	}
	if err := library.DeleteTemplate(tunedID); err != nil {
		t.Fatal(err)
	}
	// Nothing is removed or pruned, so no reference is read either.
	f.wantCalls(t, "lock", "unlock", "lock", "unlock", "lock", "delete-template "+tunedID, "unlock")
	row := f.rows[tunedID]
	const unavailable = "catalog package storage is unavailable"
	if _, err := library.ReadDocumentation(row, tunedReadme); err == nil || err.Error() != unavailable {
		t.Fatalf("documentation: %v", err)
	}
	if _, err := library.ReadSpecAsset(row, row.Specs[0], tunedAsset); err == nil || err.Error() != unavailable {
		t.Fatalf("asset: %v", err)
	}
	if _, _, err := library.PersistPackage(tunedCatalog(), tunedFiles(), "edited"); err == nil || err.Error() != "persist edited inference catalog package: catalog package store is unavailable" {
		t.Fatalf("package: %v", err)
	}
}

func TestDeleteRefusals(t *testing.T) {
	inUse := &store.InUseError{Code: messages.ErrorInferenceTemplateDeploymentReference, Fallback: "deployments a still use this template", Err: store.ErrInferenceSpecInUse}
	mounted := messages.WrapProductError(messages.ErrorInferenceTemplateComponentReference, "mounted", nil, store.ErrInferenceModelReferenced)
	mixed := messages.WrapProductError(messages.ErrorInferenceTemplateMixedSources, "mixed", nil, store.ErrInferenceTemplateMixedSources)
	for _, tc := range []struct {
		name string
		err  error
		kind Kind
	}{
		{"no such template", store.ErrNotFound, KindNotFound},
		{"no such spec", store.ErrInferenceSpecNotFound, KindNotFound},
		{"pinned by a deployment", inUse, KindConflict},
		{"pinned, without the list", store.ErrInferenceSpecInUse, KindConflict},
		{"mounted by another template", mounted, KindConflict},
		{"specs of both sources", mixed, KindConflict},
		{"a failed write", errDisk, KindInternal},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newLibraryFake(t)
			f.fail["delete-template"], f.fail["delete-spec"] = tc.err, tc.err
			wantFailure(t, f.library().DeleteTemplate(tunedID), tc.kind, tc.err)
			f.wantCalls(t, "lock", "delete-template "+tunedID, "unlock")
			f.calls = nil
			modelDeleted, err := f.library().DeleteSpec(tunedID, "fast")
			wantFailure(t, err, tc.kind, tc.err)
			if modelDeleted {
				t.Fatal("a refusal reports a deleted model")
			}
			f.wantCalls(t, "lock", "delete-spec "+tunedID+" fast", "unlock")
			var refused *store.InUseError
			if errors.As(tc.err, &refused) != errors.As(err, &refused) {
				t.Fatal("the users of the template are lost")
			}
		})
	}

	// What names nothing is refused before the lock.
	f := newLibraryFake(t)
	for _, id := range []string{"", " "} {
		wantRefusal(t, f.library().DeleteTemplate(id), KindInvalid, messages.ErrorInferenceTemplateModelRequired, "model_id is required", nil)
	}
	for _, target := range [][2]string{{"", ""}, {tunedID, " "}, {" ", "fast"}} {
		_, err := f.library().DeleteSpec(target[0], target[1])
		wantRefusal(t, err, KindInvalid, messages.ErrorInferenceSpecTargetRequired, "model_id and spec are required", nil)
	}
	f.wantCalls(t)
}

func TestDeletePrunesAfterTheWrite(t *testing.T) {
	f := newLibraryFake(t)
	if err := f.library().DeleteTemplate(tunedID); err != nil {
		t.Fatal(err)
	}
	f.wantCalls(t, "lock", "delete-template "+tunedID, "gc-references", "prune", "received-references", "prune-received original", "unlock")
	f.calls = nil
	if modelDeleted, err := f.library().DeleteSpec(tunedID, "fast"); err != nil || !modelDeleted {
		t.Fatalf("last spec: %t %v", modelDeleted, err)
	}
	f.wantCalls(t, "lock", "delete-spec "+tunedID+" fast", "gc-references", "prune", "received-references", "prune-received original", "unlock")
	if modelDeleted, err := f.library().DeleteSpec("acme/several", "one"); err != nil || modelDeleted {
		t.Fatalf("one of several specs: %t %v", modelDeleted, err)
	}
}

// tunedFiles are the files of tunedCatalog by their path in a package.
func tunedFiles() map[string][]byte {
	return map[string][]byte{
		"models/" + tunedID + "/" + tunedReadme: []byte("# Tuned\n"),
		"models/" + tunedID + "/" + tunedAsset:  tunedAssetData,
	}
}

func TestPersistPackageCarriesTheModelsItMounts(t *testing.T) {
	alone := FlatCatalog{Models: tunedCatalog().Models[:1]}
	f := newLibraryFake(t)
	digest, created, err := f.library().PersistPackage(alone, tunedFiles(), "cloned")
	if err != nil || digest != storedDigest || !created {
		t.Fatalf("persisted %q %t %v", digest, created, err)
	}
	f.wantCalls(t, "model "+draftID, "put")
	pkg, err := LoadPackage(f.put)
	if err != nil || len(pkg.Catalog.Models) != 2 || len(alone.Models) != 1 {
		t.Fatalf("package %+v: %v", pkg, err)
	}
	if manifest, err := fs.ReadFile(f.put, "manifest.yaml"); err != nil || !strings.Contains(string(manifest), "2026-12-22T00:00:00Z") {
		t.Fatalf("published at the caller's time in UTC: %s %v", manifest, err)
	}

	for _, tc := range []struct {
		name  string
		set   func(*libraryFake)
		files map[string][]byte
		text  string
		is    error
		calls []string
	}{
		{"the mounted model cannot be read", func(f *libraryFake) { f.fail["model"] = errDisk }, tunedFiles(), "disk I/O error", errDisk, []string{"model " + draftID}},
		{"the mounted model does not exist", func(f *libraryFake) { delete(f.rows, draftID) }, tunedFiles(), "assemble cloned inference catalog package: ", nil, []string{"model " + draftID}},
		{"a file is missing", func(*libraryFake) {}, nil, "assemble cloned inference catalog package: ", nil, []string{"model " + draftID}},
		{"the package is not stored", func(f *libraryFake) { f.fail["put"] = errDisk }, tunedFiles(), "persist cloned inference catalog package: disk I/O error", errDisk, []string{"model " + draftID, "put"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newLibraryFake(t)
			tc.set(f)
			digest, created, err := f.library().PersistPackage(alone, tc.files, "cloned")
			if err == nil || digest != "" || created || !strings.HasPrefix(err.Error(), tc.text) || tc.is != nil && !errors.Is(err, tc.is) {
				t.Fatalf("persisted %q %t: %v", digest, created, err)
			}
			f.wantCalls(t, tc.calls...)
		})
	}
}
