package templateexport

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/inferencecatalog"
	"gpuworks.ai/gpuworks/internal/server/inferencecatalog/packages"
	"gpuworks.ai/gpuworks/internal/server/memberdata"
	"gpuworks.ai/gpuworks/internal/server/messages"
)

type missingPackageHolder struct{}

func (missingPackageHolder) Hold(context.Context, string, string, int64) error { return nil }
func (missingPackageHolder) Keep(context.Context, string, string, int64) error { return nil }
func (missingPackageHolder) Fetch(context.Context, string, int64, string) error {
	return &memberdata.NotHeldError{Tried: 2}
}
func (missingPackageHolder) FetchPackage(context.Context, string) error {
	return &memberdata.NotHeldError{Tried: 2}
}

// A missing runtime-asset package on a cluster member must propagate its
// retryable 503 MATERIAL_NOT_ON_THIS_MEMBER Refusal unchanged instead of being
// swallowed into a 409 TEMPLATE_EXPORT_UNAVAILABLE error (ADR 0148 decision 5).
func TestTemplatePackagePropagatesMaterialRefusalUnchanged(t *testing.T) {
	pkgStore, err := packages.New(filepath.Join(t.TempDir(), "packages"))
	if err != nil {
		t.Fatal(err)
	}
	pkgStore.SetMaterials(memberdata.NewMaterials(missingPackageHolder{}))

	digest := strings.Repeat("e", 64)
	exp := Exporter{Packages: pkgStore}
	_, err = exp.templatePackage(
		t.Context(),
		7,
		inferencecatalog.InferenceModel{ModelID: "acme/demo"},
		[]proto.RuntimeAsset{{
			File: "assets/patch.py", SHA256: strings.Repeat("1", 64), SizeBytes: 5,
			UnpackTo: "/tmp/patch.py", PackageDigest: digest, ModelID: "acme/demo",
		}},
	)
	var refusal *messages.Refusal
	if !errors.As(err, &refusal) || refusal.Code() != messages.ErrorMaterialNotOnThisMember ||
		refusal.Params()["class"] != string(memberdata.ClassRuntimeAsset) || refusal.Params()["digest"] != digest {
		t.Fatalf("templatePackage err = %v, want MATERIAL_NOT_ON_THIS_MEMBER (runtime-asset, %s)", err, digest)
	}
}
