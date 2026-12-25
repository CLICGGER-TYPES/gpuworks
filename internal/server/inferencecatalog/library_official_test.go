package inferencecatalog

import (
	"reflect"
	"slices"
	"strings"
	"testing"
	"testing/fstest"

	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
)

func TestApplyOfficialReconcilesTheUpstreamCatalog(t *testing.T) {
	f := newLibraryFake(t)
	f.skipped = []Skipped{{ModelID: "acme/newer", Reason: "unknown field"}, {ModelID: tunedID, Spec: "newer", Reason: "unknown engine"}}
	applied, err := f.library().ApplyOfficial(tunedArchive(t))
	if err != nil {
		t.Fatal(err)
	}
	if want := (&OfficialApplied{Models: 2, PackageDigest: storedDigest, Version: "2026-12-01.stored-p", Skipped: f.skipped}); !reflect.DeepEqual(applied, want) {
		t.Fatalf("applied %+v, want %+v", applied, want)
	}
	f.wantCalls(t, calls([]string{"lock", "put-official", "reconcile " + tunedID + " " + draftID, "load " + storedDigest}, pruned)...)
	if want := []store.InferenceCatalogKeep{{ModelID: "acme/newer"}, {ModelID: tunedID, Spec: "newer"}}; !slices.Equal(f.kept, want) {
		t.Fatalf("kept %+v, want %+v", f.kept, want)
	}
	for _, model := range f.written {
		if model.Source != "upstream" || model.PackageDigest != storedDigest {
			t.Fatalf("written %+v", model)
		}
		for _, spec := range model.Specs {
			if spec.Source != "upstream" || spec.PackageDigest != storedDigest {
				t.Fatalf("written %+v", spec)
			}
		}
	}
}

func TestApplyOfficialRefusals(t *testing.T) {
	const packageRequired = "an official inference template catalog must be a .tar.gz catalog package"
	f := newLibraryFake(t)
	for _, raw := range []string{"", "\x1f", "models: []"} {
		// Told before the storage is looked at.
		_, err := f.withoutPackages().ApplyOfficial([]byte(raw))
		wantRefusal(t, err, KindInvalid, messages.ErrorOfficialCatalogPackageRequired, packageRequired, nil)
	}
	_, err := f.withoutPackages().ApplyOfficial([]byte("\x1f\x8b"))
	wantUncoded(t, err, KindUnreadable, "catalog package storage is unavailable")
	if _, err = f.library().ApplyOfficial([]byte("\x1f\x8bbroken")); err == nil || KindOf(err) != KindUnreadable || !strings.HasPrefix(err.Error(), "open inference catalog package gzip") {
		t.Fatalf("err = %v", err)
	}
	f.wantCalls(t)

	for _, tc := range []struct {
		name  string
		set   func(*libraryFake)
		kind  Kind
		calls []string
	}{
		{"the package is not stored", func(f *libraryFake) { f.fail["put-official"] = errDisk }, KindUnreadable, []string{"lock", "put-official", "unlock"}},
		{"a mounted model cannot be read", func(f *libraryFake) { f.official, f.fail["model"] = f.official[:1], errDisk }, KindUnreadable,
			calls([]string{"lock", "put-official", "model " + draftID}, discarded)},
		{"the catalog is not written", func(f *libraryFake) { f.fail["reconcile"] = errDisk }, KindInternal,
			calls([]string{"lock", "put-official", "reconcile " + tunedID + " " + draftID}, discarded)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newLibraryFake(t)
			tc.set(f)
			applied, err := f.library().ApplyOfficial(tunedArchive(t))
			wantFailure(t, err, tc.kind, errDisk)
			if applied != nil || f.written != nil {
				t.Fatalf("a refusal answers %+v, wrote %+v", applied, f.written)
			}
			f.wantCalls(t, tc.calls...)
		})
	}
}

func TestVersionNamesAPackage(t *testing.T) {
	f := newLibraryFake(t)
	if got := f.library().Version(""); got != "" {
		t.Fatalf("version of nothing = %q", got)
	}
	f.wantCalls(t)
	if got := f.withoutPackages().Version(storedDigest); got != "stored-p" {
		t.Fatalf("version without storage = %q", got)
	}
	f.fail["load"] = errDisk
	if got := f.library().Version(storedDigest); got != "stored-p" {
		t.Fatalf("version of an unreadable package = %q", got)
	}
	f.wantCalls(t, "load "+storedDigest)
}

func TestImportOnline(t *testing.T) {
	spec := func() OnlineSpec {
		return OnlineSpec{Rows: []store.InferenceModel{{ModelID: "acme/online", Specs: make([]store.InferenceSpecRow, 1)}, {ModelID: draftID}},
			Files: fstest.MapFS{}, Channel: "nightly", Version: "v1"}
	}
	write := []string{"lock", "put", "import-online true nightly v1 acme/online " + draftID}
	f := newLibraryFake(t)
	id, err := f.library().ImportOnline(spec(), true)
	if err != nil || id == 0 || id != f.written[0].ID {
		t.Fatalf("imported %d: %v", id, err)
	}
	f.wantCalls(t, calls(write, pruned)...)
	if f.written[0].PackageDigest != storedDigest || f.written[0].Specs[0].PackageDigest != storedDigest || f.written[1].PackageDigest != storedDigest {
		t.Fatalf("not attached: %+v", f.written)
	}

	for _, tc := range []struct {
		name  string
		fail  string
		err   error
		check func(*testing.T, error)
		calls []string
	}{
		{"the package is not stored", "put", errDisk, func(t *testing.T, err error) { wantFailure(t, err, KindInternal, errDisk) }, []string{"lock", "put", "unlock"}},
		{"a user spec has the name", "import-online", store.ErrInferenceCatalogConflict, func(t *testing.T, err error) {
			wantRefusal(t, err, KindConflict, messages.ErrorOnlineSpecConflict, "a user spec with this name already exists", nil)
		}, calls(write, discarded)},
		{"a private copy has the model ID", "import-online", store.ErrNotFound, func(t *testing.T, err error) {
			wantRefusal(t, err, KindConflict, "ONLINE_TEMPLATE_MODEL_ID_TAKEN", "a template outside the shared library already uses this model ID", nil)
		}, calls(write, discarded)},
		{"the write fails", "import-online", errDisk, func(t *testing.T, err error) { wantFailure(t, err, KindInternal, errDisk) }, calls(write, discarded)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newLibraryFake(t)
			f.fail[tc.fail] = tc.err
			id, err := f.library().ImportOnline(spec(), true)
			tc.check(t, err)
			if id != 0 || f.written != nil {
				t.Fatalf("a refusal answers %d, wrote %+v", id, f.written)
			}
			f.wantCalls(t, tc.calls...)
		})
	}
	f = newLibraryFake(t)
	_, err = f.withoutPackages().ImportOnline(spec(), true)
	wantFailure(t, err, KindInternal, errNoPackageStore)
	f.wantCalls(t, "lock", "unlock")
}
