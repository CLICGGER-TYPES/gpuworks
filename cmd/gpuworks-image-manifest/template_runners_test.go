package main

import (
	"reflect"
	"strings"
	"testing"
)

func TestTemplatePrebuiltVersionsUseDeclaredSources(t *testing.T) {
	const tag = "cuda13.0-sglang0.5.23.dsv41.h20-r2"
	digest := "sha256:" + strings.Repeat("1", 64)
	unlisted := false
	matrix := matrixFile{Items: []matrixItem{{
		ID: "cuda13.0-sglang0.5.23.dsv41.h20", Revision: "r2", Builder: "prebuilt",
		Artifact: "quay.io/gpuworks/gpuworks-runner@" + digest, Catalog: &unlisted, Platforms: []string{"linux/amd64"},
	}}}
	main := DefaultRegistry + ":" + tag
	quay := "quay.io/" + main
	other := "mirror.example.org/runner"
	refs := [][]string{
		{main + "@" + digest, quay + "@" + digest},
		{quay + "@" + digest, other + "@" + digest},
	}
	if _, err := templatePrebuiltVersions(matrix, [][]string{{main}}); err == nil {
		t.Fatal("unpinned primary reference escaped template verification")
	}
	versions, err := templatePrebuiltVersions(matrix, refs)
	if err != nil || len(versions) != 1 {
		t.Fatalf("versions=%+v, err=%v", versions, err)
	}
	version := versions[0]
	if version.ImageRef != main || version.RegistryDigest != digest ||
		!reflect.DeepEqual(version.RegistrySources, []string{quay, other + "@" + digest}) {
		t.Fatalf("unexpected verification inputs %+v", version)
	}
	for _, invalid := range []string{quay, quay + "@sha256:" + strings.Repeat("2", 64)} {
		if _, err := templatePrebuiltVersions(matrix, [][]string{{main + "@" + digest, invalid}}); err == nil {
			t.Fatalf("accepted mirror without matching digest: %s", invalid)
		}
	}
}
