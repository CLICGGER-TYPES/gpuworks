package inferencecatalog

import (
	"context"
	"errors"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
)

const signedYAML = "# flitai-release: v1 signature\n" + plainYAML

// A signed release decodes as an ordinary document whose signature is a
// comment, so every way in must refuse it before it is decoded.
func TestSignedReleaseGoesToTheMarketplaceImport(t *testing.T) {
	f := newLibraryFake(t)
	if imported, err := f.library().Import(context.Background(), []byte(signedYAML), true, f.ask); imported != nil || !errors.Is(err, ErrMarketEnvelope) || KindOf(err) != KindInvalid {
		t.Fatalf("imported %+v: %v", imported, err)
	}
	if got := f.library().Evaluate([]byte(signedYAML), true); !got.Signed || got.Errors != nil || got.Warnings != nil {
		t.Fatalf("evaluated %+v", got)
	}
	if applied, err := f.library().ApplyOfficial([]byte(signedYAML)); applied != nil || !errors.Is(err, ErrMarketEnvelope) || KindOf(err) != KindInvalid {
		t.Fatalf("applied %+v: %v", applied, err)
	}
	if _, _, err := f.library().ReadOneSpec([]byte(signedYAML)); !errors.Is(err, store.ErrCommunityConflict) {
		t.Fatalf("read: %v", err)
	}
	f.wantCalls(t)
}

func TestImportRefusesWhatIsNotTheCallers(t *testing.T) {
	f := newLibraryFake(t)
	f.fail["import"] = store.ErrCommunityReadOnly
	_, err := f.library().Import(context.Background(), []byte(plainYAML), true, nil)
	wantRefusal(t, err, KindConflict, messages.ErrorCommunityManaged, "select a single managed copy", nil)
	_, err = f.library().Clone(context.Background(), CloneRequest{SourceModelID: tunedID})
	wantRefusal(t, err, KindConflict, messages.ErrorCommunityManaged, "select a single managed copy", nil)

	f.fail["import"] = store.ErrNotFound
	_, err = f.library().Import(context.Background(), []byte(plainYAML), true, nil)
	wantFailure(t, err, KindNotFound, store.ErrNotFound)
}

// The copy does not take the ID of a template the caller cannot see, is
// written with the source it was read from, and names the model it came from.
func TestCloneSkipsHiddenIDsAndKeepsItsModel(t *testing.T) {
	f := newLibraryFake(t)
	f.hidden = []string{copyID}
	row := f.rows[tunedID]
	row.ID = 3
	f.rows[tunedID] = row
	created, err := f.library().Clone(context.Background(), CloneRequest{SourceModelID: tunedID})
	if err != nil || created.ModelID != copyID+"-2" || created.CloneModelKey != tunedID || f.copied.ID != 3 {
		t.Fatalf("created %+v from %+v: %v", created, f.copied, err)
	}
	// A copy of a user's copy names the same model as the first copy.
	row.Source, row.CloneModelKey = "user", "acme/base"
	f.rows[tunedID] = row
	again, err := f.library().Clone(context.Background(), CloneRequest{SourceModelID: tunedID})
	if err != nil || again.CloneModelKey != "acme/base" {
		t.Fatalf("created %+v: %v", again, err)
	}
}

func TestPrivateCopyReadsTheOriginal(t *testing.T) {
	const signed = "signed-original"
	release := store.CommunityRelease{TemplateID: 3, ReceivedFileSHA: signed, PackageDigest: specDigest, OriginalSpecName: "fast", LocalSpecName: "fast@acme"}
	fixture := func(t *testing.T) *libraryFake {
		f := newLibraryFake(t)
		row := f.rows[tunedID]
		row.ID = 3
		row.Specs[0].Source, row.Specs[0].Name = store.CommunitySpecSource, release.LocalSpecName
		f.rows[tunedID] = row
		catalog := tunedCatalog()
		catalog.Models = catalog.Models[:1]
		catalog.Models[0].Specs[0].Components, catalog.Models[0].Specs[0].Env = nil, nil
		tree, err := BuildPackageFS("2026-12-01T00:00:00Z", catalog, tunedFiles())
		if err != nil {
			t.Fatal(err)
		}
		var archive strings.Builder
		if err := PackPackage(&archive, tree); err != nil {
			t.Fatal(err)
		}
		f.files[signed] = []byte(archive.String())
		return f
	}
	copyOf := func(f *libraryFake, rel store.CommunityRelease) (*store.InferenceModel, error) {
		var model *store.InferenceModel
		err := f.library().Update(func(change *Change) (err error) {
			model, err = f.library().PrivateCopy(change, rel, 99)
			return err
		})
		return model, err
	}

	f := fixture(t)
	model, err := copyOf(f, release)
	if err != nil || model.ModelID != copyID || model.Source != "user" || model.DisplayTitle != "Tuned Copy" || model.ReadmeEN != "" ||
		len(model.Specs) != 1 || model.Specs[0].Name != "fast" || model.Specs[0].PackageDigest != storedDigest {
		t.Fatalf("copy %+v: %v", model, err)
	}
	if f.calls[1] != "received "+signed+" 99" {
		t.Fatalf("calls = %q", f.calls)
	}

	for name, change := range map[string]func(*store.CommunityRelease){
		"another spec":    func(rel *store.CommunityRelease) { rel.OriginalSpecName = "slow" },
		"no longer there": func(rel *store.CommunityRelease) { rel.LocalSpecName = "gone" },
		"other package":   func(rel *store.CommunityRelease) { rel.PackageDigest = "other" },
	} {
		rel := release
		change(&rel)
		if model, err := copyOf(fixture(t), rel); model != nil || !errors.Is(err, store.ErrCommunityConflict) {
			t.Fatalf("%s: %+v %v", name, model, err)
		}
	}
	f = fixture(t)
	f.fail["received"] = errDisk
	if _, err := copyOf(f, release); !errors.Is(err, errDisk) {
		t.Fatalf("err = %v", err)
	}
}
