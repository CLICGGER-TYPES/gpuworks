package inferencecatalog

import (
	"bytes"
	"errors"
	"testing"
	"testing/fstest"

	"gpuworks.ai/gpuworks/internal/server/deploy"
	"gpuworks.ai/gpuworks/internal/server/messages"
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
