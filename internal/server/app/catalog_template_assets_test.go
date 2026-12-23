package app

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"reflect"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/deploy"
	"gpuworks.ai/gpuworks/internal/server/inferencecatalog"
	"gpuworks.ai/gpuworks/internal/server/inferencecatalog/packages"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/templateexport"
)

func TestCatalogTemplateIncludesPinnedAsset(t *testing.T) {
	f := newTemplateFixture(t)
	storage, err := packages.New(t.TempDir())
	mustCreateRow(t, err)
	const modelID = "allenai/olmo-2-0425-1b-instruct"
	const filename = "assets/serve.py"
	const key = "models/" + modelID + "/" + filename
	data := []byte("print('ready')\n")
	ref := inferencecatalog.Asset{File: filename, UnpackTo: "/opt/gpuworks/serve.py", SHA256: fmt.Sprintf("%x", sha256.Sum256(data))}
	model := inferencecatalog.InferenceModel{ModelID: modelID, Source: "user", Specs: []inferencecatalog.InferenceSpec{{
		Name: "runtime", Engine: "vllm", Image: "vllm:test", Assets: []inferencecatalog.Asset{ref},
		GPUs:    inferencecatalog.GPUSelector{Vendor: "nvidia"},
		Weights: inferencecatalog.Weights{Quantization: "bf16", Sources: []inferencecatalog.WeightSource{{Provider: "huggingface", RepoID: modelID}}},
	}}}
	tree, err := inferencecatalog.BuildPackageFS("2026-10-06T00:00:00Z", inferencecatalog.FlatCatalog{Models: []inferencecatalog.InferenceModel{model}}, map[string][]byte{key: data})
	mustCreateRow(t, err)
	digest, _, err := storage.Put(tree)
	mustCreateRow(t, err)

	// The current catalog fixture carries no files. The original deployment
	// still has the exact reference resolved when it was launched.
	selection := deploy.CatalogSelection{RuntimeAssets: []proto.RuntimeAsset{{
		ModelID: modelID, PackageDigest: digest, File: filename, UnpackTo: ref.UnpackTo, SHA256: ref.SHA256, SizeBytes: int64(len(data)),
	}}}
	f.installSnapshot(t, selection)
	f.persistRuntimeLaunch(t)
	var log bytes.Buffer
	exporter := catalogTemplates{store: f.st, packages: storage, log: slog.New(slog.NewTextHandler(&log, nil)), probe: func(_ context.Context, _ uint, instance, _ string, _ map[string]any) templateexport.ProbeReply {
		return templateexport.ProbeReply{HTTPStatus: 200, InstanceUUID: instance}
	}}
	out, err := exporter.Export(context.Background(), f.deployment.ID, nil, false, true)
	mustCreateRow(t, err)
	if !out.Saveable || !out.Verified || len(out.Package) == 0 {
		t.Fatal("running asset deployment did not produce a verified package")
	}
	archive, err := inferencecatalog.ReadPackageArchive(bytes.NewReader(out.Package))
	mustCreateRow(t, err)
	got, err := fs.ReadFile(archive.FS, key)
	mustCreateRow(t, err)
	spec := archive.Package.Catalog.Models[0].Specs[0]
	yamlCatalog, err := inferencecatalog.ParseYAML([]byte(out.YAML))
	mustCreateRow(t, err)
	if len(out.Checks) != 1 || spec.API == nil || len(spec.API.Operations) != 1 || spec.API.Operations[0].Endpoint != out.Checks[0].Params.Endpoint || !reflect.DeepEqual(spec.API, yamlCatalog.Models[0].Specs[0].API) {
		t.Fatal("packaged API differs from verified YAML")
	}
	if !bytes.Equal(got, data) || spec.Name != out.SpecName || len(spec.Assets) != 1 || spec.Assets[0].SHA256 != ref.SHA256 || spec.Assets[0].UnpackTo != ref.UnpackTo {
		t.Fatal("reimport changed the launch asset")
	}
	// A broken asset must be diagnosable on the server without exposing
	// storage paths or file contents to a deployment reader.
	assertFailure := func(stage string, err error) {
		t.Helper()
		var product *messages.ProductError
		if !errors.As(err, &product) || product.Code() != templateexport.ErrorUnavailable || product.Params()["reason"] != templateexport.ReasonTemplateAssets || len(product.Params()) != 1 {
			t.Fatalf("unexpected public failure %v", err)
		}
		for _, want := range []string{"stage=" + stage, fmt.Sprintf("deployment_id=%d", f.deployment.ID), filename, "error="} {
			if !strings.Contains(log.String(), want) {
				t.Errorf("missing %s from %s", want, log.String())
			}
		}
		if strings.Contains(log.String(), string(data)) || strings.Contains(product.Error(), filename) {
			t.Fatal("leaked internal file data")
		}
		log.Reset()
	}
	withoutStorage := exporter
	withoutStorage.packages = nil
	_, err = withoutStorage.Export(t.Context(), f.deployment.ID, nil, false, true)
	assertTemplateReason(t, err, templateexport.ReasonTemplateAssets)
	log.Reset()
	selection.RuntimeAssets[0].SHA256 = strings.Repeat("0", 64)
	f.installSnapshot(t, selection)
	f.persistRuntimeLaunch(t)
	_, err = exporter.Export(t.Context(), f.deployment.ID, nil, false, true)
	assertFailure("archive", err)
	mustCreateRow(t, storage.Remove(digest))
	_, err = exporter.Export(context.Background(), f.deployment.ID, nil, false, true)
	assertFailure("read", err)
}
