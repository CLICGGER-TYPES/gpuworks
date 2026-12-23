package inferencecatalog

import (
	"bytes"
	"errors"
	"testing"
	"testing/fstest"

	"gpuworks.ai/gpuworks/internal/server/deploy"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// packageWithDockerArgs is packageFixture with its spec's docker_args.
func packageWithDockerArgs(t *testing.T, args ...string) fstest.MapFS {
	t.Helper()
	files := packageFixture(t)
	model, err := parseModelYAML(files["models/org/model/model.yaml"].Data)
	if err != nil {
		t.Fatal(err)
	}
	model.Specs[0].DockerArgs = args
	data, err := MarshalModelYAML(model)
	if err != nil {
		t.Fatal(err)
	}
	files["models/org/model/model.yaml"] = &fstest.MapFile{Data: data}
	return files
}

// Importing and checking a template refuse a managed option wherever in a row
// it is written, in a package as in a YAML document.
func TestImportRefusesAManagedOptionInsideARow(t *testing.T) {
	var packed bytes.Buffer
	if err := PackPackage(&packed, packageWithDockerArgs(t, "--init --network=host")); err != nil {
		t.Fatal(err)
	}
	document := flatFixture()
	document.Models[0].Specs[0].DockerArgs = []string{"--init --network=host"}
	yaml, err := MarshalYAML(document)
	if err != nil {
		t.Fatal(err)
	}
	for name, raw := range map[string][]byte{"package": packed.Bytes(), "document": yaml} {
		library := newLibraryFake(t).library()
		_, _, err := library.readDocument(raw)
		var refusal *messages.ProductError
		if !errors.As(err, &refusal) || refusal.Code() != deploy.ErrorDockerArgPlatformManaged {
			t.Errorf("%s: %v, want %s", name, err, deploy.ErrorDockerArgPlatformManaged)
		}
	}
}

// A package stored before the checks read a whole row stays readable, so a
// member can still fetch, digest and serve it. An option that begins its row
// is still refused (TestSpecDockerArgsRejectsManagedOptions).
func TestAStoredPackageWithAnOptionInsideARowStaysReadable(t *testing.T) {
	stored := packageWithDockerArgs(t, "--init --network=host")
	digest, err := PackageDigest(stored)
	if err != nil {
		t.Fatal(err)
	}
	var packed bytes.Buffer
	if err := PackPackage(&packed, stored); err != nil {
		t.Fatal(err)
	}
	archive, err := ReadPackageArchive(bytes.NewReader(packed.Bytes()))
	if err != nil {
		t.Fatal(err)
	}
	if fetched, err := PackageDigest(archive.FS); err != nil || fetched != digest {
		t.Fatalf("fetched digest = %s, %v; want %s", fetched, err, digest)
	}
}

// Importing and checking a template refuse an argument that is neither an
// option nor the value of one, and a package stored with one stays readable.
func TestImportRefusesADockerArgThatIsNoOption(t *testing.T) {
	stored := packageWithDockerArgs(t, "--ulimit", "stack=67108864", "tool")
	var packed bytes.Buffer
	if err := PackPackage(&packed, stored); err != nil {
		t.Fatal(err)
	}
	document := flatFixture()
	document.Models[0].Specs[0].DockerArgs = []string{"--"}
	yaml, err := MarshalYAML(document)
	if err != nil {
		t.Fatal(err)
	}
	for name, raw := range map[string][]byte{"package": packed.Bytes(), "document": yaml} {
		library := newLibraryFake(t).library()
		_, _, err := library.readDocument(raw)
		var refusal *messages.ProductError
		if !errors.As(err, &refusal) || refusal.Code() != "DOCKER_ARG_NOT_AN_OPTION" {
			t.Errorf("%s: %v, want DOCKER_ARG_NOT_AN_OPTION", name, err)
		}
	}
	digest, err := PackageDigest(stored)
	if err != nil {
		t.Fatal(err)
	}
	archive, err := ReadPackageArchive(bytes.NewReader(packed.Bytes()))
	if err != nil {
		t.Fatal(err)
	}
	if fetched, err := PackageDigest(archive.FS); err != nil || fetched != digest {
		t.Fatalf("fetched digest = %s, %v; want %s", fetched, err, digest)
	}
}

// A spec chosen from an online channel, a cloned template and the copy of a
// market release or of a deployment's export are written as a user's own, so they are judged like an import although what they come from
// was read as stored. Nothing is written for a refused one.
func TestWritingAUsersTemplateRefusesADockerArgThatIsNoOption(t *testing.T) {
	const args = `["--init tool"]`
	wantRefused := func(t *testing.T, f *libraryFake, err error) {
		t.Helper()
		var refusal *messages.ProductError
		if !errors.As(err, &refusal) || refusal.Code() != "DOCKER_ARG_NOT_AN_OPTION" || refusal.Params()["argument"] != "tool" || KindOf(err) != KindInvalid {
			t.Errorf("err = %v (kind %d), want DOCKER_ARG_NOT_AN_OPTION of kind %d", err, KindOf(err), KindInvalid)
		}
		if f.written != nil || f.put != nil {
			t.Errorf("wrote %+v, package %v", f.written, f.put)
		}
	}
	t.Run("online", func(t *testing.T) {
		f := newLibraryFake(t)
		_, err := f.library().ImportOnline(OnlineSpec{Rows: []store.InferenceModel{{ModelID: "acme/online", Specs: []store.InferenceSpecRow{{Name: "fast", DockerArgs: args}}}},
			Files: fstest.MapFS{}, Channel: "nightly", Version: "v1"}, true)
		wantRefused(t, f, err)
	})
	t.Run("clone", func(t *testing.T) {
		f := newLibraryFake(t)
		f.rows[tunedID].Specs[0].DockerArgs = args
		created, err := f.library().Clone(t.Context(), CloneRequest{SourceModelID: tunedID})
		wantRefused(t, f, err)
		if created != nil {
			t.Errorf("created %+v", created)
		}
	})
	catalog := tunedCatalog()
	catalog.Models = catalog.Models[:1]
	catalog.Models[0].ReadmeEN = ""
	spec := &catalog.Models[0].Specs[0]
	spec.Components, spec.Env, spec.Assets, spec.DockerArgs = nil, nil, nil, []string{"--init tool"}
	document, err := MarshalYAML(catalog)
	if err != nil {
		t.Fatal(err)
	}
	t.Run("market release", func(t *testing.T) {
		f := newLibraryFake(t)
		row := f.rows[tunedID]
		row.ID = 3
		row.Specs[0].Source, row.Specs[0].Name, row.Specs[0].PackageDigest = store.CommunitySpecSource, "fast@acme", ""
		f.rows[tunedID] = row
		f.files["signed-original"] = document
		var model *store.InferenceModel
		err := f.library().Update(func(change *Change) (err error) {
			model, err = f.library().PrivateCopy(change, store.CommunityRelease{TemplateID: 3, ReceivedFileSHA: "signed-original", OriginalSpecName: "fast", LocalSpecName: "fast@acme"}, 1<<20)
			return err
		})
		wantRefused(t, f, err)
		if model != nil {
			t.Errorf("copied %+v", model)
		}
	})
	t.Run("deployment export", func(t *testing.T) {
		f := newLibraryFake(t)
		_, _, err := f.library().ReadOneSpec(document)
		wantRefused(t, f, err)
	})
}
