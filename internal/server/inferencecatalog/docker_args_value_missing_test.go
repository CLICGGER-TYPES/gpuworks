package inferencecatalog

import (
	"bytes"
	"errors"
	"testing"
	"testing/fstest"

	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// Every way of writing a template refuses docker_args that end with an option
// whose value is missing, and writes nothing: a package or a YAML document, a
// spec chosen from an online channel, a clone. A package stored with one stays
// readable.
func TestTemplateWritesRefuseADockerOptionWithoutItsValue(t *testing.T) {
	const stored = `["--init","--hostname"]`
	wantRefused := func(t *testing.T, err error) {
		t.Helper()
		var refusal *messages.ProductError
		if !errors.As(err, &refusal) || refusal.Code() != "DOCKER_ARG_VALUE_MISSING" || refusal.Params()["option"] != "--hostname" {
			t.Errorf("err = %v, want DOCKER_ARG_VALUE_MISSING for --hostname", err)
		}
	}
	wantNothingWritten := func(t *testing.T, f *libraryFake, err error) {
		t.Helper()
		if KindOf(err) != KindInvalid || f.written != nil || f.put != nil {
			t.Errorf("kind %d, wrote %+v, package %v", KindOf(err), f.written, f.put)
		}
	}
	t.Run("package", func(t *testing.T) {
		files := packageWithDockerArgs(t, "--init", "--hostname")
		var packed bytes.Buffer
		if err := PackPackage(&packed, files); err != nil {
			t.Fatal(err)
		}
		_, _, err := newLibraryFake(t).library().readDocument(packed.Bytes())
		wantRefused(t, err)
		digest, err := PackageDigest(files)
		if err != nil {
			t.Fatal(err)
		}
		archive, err := ReadPackageArchive(bytes.NewReader(packed.Bytes()))
		if err != nil {
			t.Fatal(err)
		}
		if fetched, err := PackageDigest(archive.FS); err != nil || fetched != digest {
			t.Errorf("fetched digest = %s, %v; want %s", fetched, err, digest)
		}
	})
	t.Run("document", func(t *testing.T) {
		document := flatFixture()
		document.Models[0].Specs[0].DockerArgs = []string{"--hostname"}
		yaml, err := MarshalYAML(document)
		if err != nil {
			t.Fatal(err)
		}
		_, _, err = newLibraryFake(t).library().readDocument(yaml)
		wantRefused(t, err)
	})
	t.Run("online", func(t *testing.T) {
		f := newLibraryFake(t)
		_, err := f.library().ImportOnline(OnlineSpec{Rows: []store.InferenceModel{{ModelID: "acme/online", Specs: []store.InferenceSpecRow{{Name: "fast", DockerArgs: stored}}}},
			Files: fstest.MapFS{}, Channel: "nightly", Version: "v1"}, true)
		wantRefused(t, err)
		wantNothingWritten(t, f, err)
	})
	t.Run("clone", func(t *testing.T) {
		f := newLibraryFake(t)
		f.rows[tunedID].Specs[0].DockerArgs = stored
		_, err := f.library().Clone(t.Context(), CloneRequest{SourceModelID: tunedID})
		wantRefused(t, err)
		wantNothingWritten(t, f, err)
	})
}
